package providers

import (
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestWCClassifyWrapsContentIntoWrbFrLine(t *testing.T) {
	x := `[null,["c_1","r_2"],null,null,[["rc_3",["Hello from Neon"],null,null,null,null,null,null,[1],"en"]],` +
		`null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,` +
		`"797f3d0293f288ad"]`
	payload := `[[null,["5",null,null,null,null,null,[[1,["r_2"],null,[null,null,null,` + x + `]]]]]]`
	ev := wcClassify([]byte(payload))
	if !ev.Done || ev.Line == "" {
		t.Fatalf("expected done line event, got %+v", ev)
	}
	if !strings.Contains(ev.Line, `"wrb.fr"`) || !strings.Contains(ev.Line, "Hello from Neon") {
		t.Fatalf("unexpected wrb.fr line: %s", ev.Line)
	}
	if !wcClassify([]byte(`[[[]]]`)).Ack {
		t.Fatal("[[[]]] should be ack")
	}
	if !wcClassify([]byte(`[[null,null,null,[]]]`)).End {
		t.Fatal("[[null,null,null,[]]] should be End")
	}
	if ev := wcClassify([]byte(`{"__sm__":{"status":[[[16,"missing auth"]]]}}`)); ev.Err == nil || ev.Err.Code != 16 || ev.Err.httpStatus() != 401 {
		t.Fatalf("status error not parsed: %+v", ev)
	}
}

func TestWCModelHeaderBinAndSAPISIDHash(t *testing.T) {
	raw, err := base64.StdEncoding.DecodeString(wcModelHeaderBin("797f3d0293f288ad", "en", 3, 1))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.HasPrefix(s, "\x08\x01\x2a") || !strings.Contains(s, "797f3d0293f288ad") {
		t.Fatalf("model header missing hex id: %x", raw)
	}
	// field 15 tag 0x78 value 3 (mode), field 16 tag 0x80 0x01 value 1 (think)
	if !strings.Contains(s, "\x78\x03\x80\x01\x01") {
		t.Fatalf("model header missing mode/think fields: %x", raw)
	}
	hash := makeSAPISIDHash("test-sapisid")
	if !strings.HasPrefix(hash, "SAPISIDHASH ") || len(hash) < len("SAPISIDHASH 0000000000_0000000000000000000000000000000000000000") {
		t.Fatalf("invalid SAPISIDHASH format: %s", hash)
	}
}

func TestApplyWebChannelTextSlotsForNeon(t *testing.T) {
	inner := ensureInner99([]interface{}{"prompt"})
	applyWebChannelTextSlots(inner, geminiModel{ModelNumber: 3, Capacity: 4}, 1)
	if inner[49] != 40 {
		t.Fatalf("Neon mode 3 requires inner[49]=40, got %v", inner[49])
	}
}

func TestStatus7MapsToForbiddenAndSessionRecoveryReusesFreshHeader(t *testing.T) {
	e := &wcStatusError{Code: 7, Msg: "The caller does not have permission"}
	if e.httpStatus() != 403 {
		t.Fatalf("status 7 httpStatus = %d, want 403", e.httpStatus())
	}

	ctx := context.Background()
	c := &Client{
		log:              zap.NewNop(),
		chromeDebugURL:   "http://127.0.0.1:1",
		cookieHeader:     "__Secure-1PSID=p1; __Secure-1PSIDTS=stale; SAPISID=s1",
		cookies:          &CookieStore{Secure1PSID: "p1", Secure1PSIDTS: "stale"},
		sessionValidator: func(context.Context, string) error { return nil },
	}
	c.rotateFn = func() error {
		c.cookies.mu.Lock()
		c.cookies.Secure1PSIDTS = "fresh"
		c.cookies.mu.Unlock()
		return nil
	}
	c.refreshSessionTokenFn = func(context.Context) error {
		c.mu.Lock()
		c.cookieHeader = "__Secure-1PSID=p1; __Secure-1PSIDTS=fresh; SAPISID=s1; NID=n1"
		c.mu.Unlock()
		return nil
	}

	fresh, err := c.recoverWebChannelSession(ctx, c.cookieHeader)
	if err != nil || !strings.Contains(fresh, "__Secure-1PSIDTS=fresh") {
		t.Fatalf("recoverWebChannelSession failed: hdr=%q err=%v", fresh, err)
	}
	// Second concurrent caller with the old failed header reuses the refreshed one
	// without invoking refreshSessionTokenFn again.
	c.refreshSessionTokenFn = func(context.Context) error {
		t.Fatal("unexpected second refresh for same failed header")
		return nil
	}
	again, err := c.recoverWebChannelSession(ctx, "__Secure-1PSID=p1; __Secure-1PSIDTS=stale; SAPISID=s1")
	if err != nil || again != fresh {
		t.Fatalf("expected cached fresh header reuse, got %q err=%v", again, err)
	}
}

func liveWCTestsEnabled() bool { return os.Getenv("GEMINI_LIVE_WC_RECOVERY") == "1" }
