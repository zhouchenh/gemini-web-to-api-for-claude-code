package providers

import (
	"context"
	"strings"
	"testing"
	"time"

	"gemini-web-to-api/internal/commons/configs"

	"gemini-web-to-api/pkg/logger"
	"github.com/joho/godotenv"
)

// Live end-to-end fault-injection test against real Gemini Web, skipped unless enabled.
func TestLiveWebChannelStatus7SelfHeal(t *testing.T) {
	if testing.Short() || !liveWCTestsEnabled() {
		t.Skip("set GEMINI_LIVE_WC_RECOVERY=1 to run live recovery test")
	}
	kv, err := godotenv.Read("../../../.runtime-4984/.env")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_COOKIES", kv["GEMINI_COOKIES"])
	t.Setenv("GEMINI_WEBCHANNEL", "true")
	cfg, err := configs.New()
	if err != nil {
		t.Fatal(err)
	}
	log, _ := logger.New("debug")
	c := NewClient(cfg, log)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	if err := c.Init(ctx); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	defer c.Close()

	// Corrupt __Secure-1PSIDTS in live header, configured header, and cookie store.
	c.cookies.mu.RLock()
	oldTS := c.cookies.Secure1PSIDTS
	c.cookies.mu.RUnlock()
	c.mu.Lock()
	c.cookieHeader = strings.ReplaceAll(c.cookieHeader, oldTS, "9999999999_corrupted_stale_ts")
	c.configuredCookieHeader = strings.ReplaceAll(c.configuredCookieHeader, oldTS, "9999999999_corrupted_stale_ts")
	c.mu.Unlock()
	// Also drop NID and add a junk cookie to simulate clients6 cookie drift.
	c.cookieHeader = c.cookieHeader + "; NID_REMOVED_TEST=1; EXTRA_DRIFT_COOKIE=abc"
	c.cookies.mu.Lock()
	c.cookies.Secure1PSIDTS = "9999999999_corrupted_stale_ts"
	c.cookies.mu.Unlock()

	// Do NOT call Init again: generateContent sees stale cookie header and must self-heal on status 7/permission error.
	res, err := c.GenerateContent(ctx, "Reply with exactly: SELFHEAL_OK", WithModel("gemini-4-neon"))
	if err != nil {
		t.Fatalf("self-heal failed: %v", err)
	}
	t.Logf("Self-heal succeeded: text=%q model=%s", res.Text, res.Model)
	if strings.TrimSpace(res.Text) == "" {
		t.Fatal("empty response text")
	}
}
