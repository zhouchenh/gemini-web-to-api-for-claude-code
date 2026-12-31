package providers

// WebChannel (processSession) transport for Gemini Web's current chat protocol.
// Adapted from github.com/zexadev/gemini-web2api-go (internal/app/webchannel.go).
// Uplink carries the same inner array as StreamGenerate; downlink frames are
// re-wrapped into legacy "wrb.fr" lines so parseResponse works unchanged.

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	wcEndpoint   = "https://geminiweb-pa.clients6.google.com/v1/processSession"
	wcAckWait    = 3 * time.Second
	wcPromptGap  = 500 * time.Millisecond
	wcKeyTTL     = 30 * time.Minute
	wcUserAgent  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
	wcMaxTimeout = 8 * time.Minute
)

type webChannelGenerateRequest struct {
	Inner       []interface{}
	Prompt      string
	HexID       string
	Mode        int
	Think       int
	Cookie      string
	SAPISID     string
	AuthUser    string
	Language    string
	ServerToken string
	OnLine      func(line string)
}

type wcStatusError struct {
	Code int
	Msg  string
}

func (e *wcStatusError) Error() string {
	return fmt.Sprintf("processSession status %d: %s", e.Code, e.Msg)
}

func (e *wcStatusError) httpStatus() int {
	switch e.Code {
	case 16:
		return http.StatusUnauthorized
	case 7:
		return http.StatusForbidden
	case 400:
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

// UpstreamPermissionError reports Gemini Web rejecting the session credentials
// (e.g. stale __Secure-1PSIDTS) with PERMISSION_DENIED.
type UpstreamPermissionError struct{ Msg string }

func (e *UpstreamPermissionError) Error() string { return e.Msg }

var (
	wcKeyRe         = regexp.MustCompile(`"d2zJAe"\s*:\s*"(AIza[0-9A-Za-z_-]{35})"`)
	wcServerTokenRe = regexp.MustCompile(`"PI9W0b"\s*:\s*("(?:[^"\\]|\\.)*")`)
)

var (
	wcKeyMu       sync.Mutex
	wcKey         string
	wcServerToken string
	wcKeyAt       time.Time
)

func invalidateWebChannelConfig() {
	wcKeyMu.Lock()
	wcKey = ""
	wcServerToken = ""
	wcKeyAt = time.Time{}
	wcKeyMu.Unlock()
}

func wcBrowserHeaders(req *http.Request) {
	req.Header.Set("User-Agent", wcUserAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-CH-UA", `"Google Chrome";v="159", "Chromium";v="159", "Not_A Brand";v="24"`)
	req.Header.Set("Sec-CH-UA-Mobile", "?0")
	req.Header.Set("Sec-CH-UA-Platform", `"macOS"`)
}

func wcHTTPClient() *http.Client {
	return &http.Client{Transport: http.DefaultTransport}
}

func fetchWCConfig(ctx context.Context, cookieHeader, authUser string) (string, string, error) {
	wcKeyMu.Lock()
	defer wcKeyMu.Unlock()
	if wcKey != "" && time.Since(wcKeyAt) < wcKeyTTL {
		return wcKey, wcServerToken, nil
	}

	pageURL := geminiAccountURL("https://gemini.google.com/app", authUser)
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, pageURL, nil)
	if err != nil {
		return "", "", err
	}
	wcBrowserHeaders(req)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}
	resp, err := wcHTTPClient().Do(req)
	if err != nil {
		if wcKey != "" {
			return wcKey, wcServerToken, nil
		}
		return "", "", fmt.Errorf("fetch Gemini app page for processSession config: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		if wcKey != "" {
			return wcKey, wcServerToken, nil
		}
		return "", "", fmt.Errorf("fetch Gemini app page status %d: %w", resp.StatusCode, err)
	}
	m := wcKeyRe.FindSubmatch(body)
	if m == nil {
		if wcKey != "" {
			return wcKey, wcServerToken, nil
		}
		return "", "", errors.New("processSession API key d2zJAe not found on Gemini app page")
	}
	wcKey = string(m[1])
	if tm := wcServerTokenRe.FindSubmatch(body); tm != nil {
		_ = json.Unmarshal(tm[1], &wcServerToken)
	}
	wcKeyAt = time.Now()
	return wcKey, wcServerToken, nil
}

func wcModelHeaderBin(hexID, language string, mode, think int) string {
	if language == "" {
		language = "en"
	}
	b := make([]byte, 0, 64)
	b = append(b, 0x08, 0x01)
	if hexID != "" {
		b = append(b, 0x2a)
		b = appendVarint(b, uint64(len(hexID)))
		b = append(b, hexID...)
	}
	if language != "" {
		b = append(b, 0x3a) // field 7 (JSPB index 6): language
		b = appendVarint(b, uint64(len(language)))
		b = append(b, language...)
	}
	if mode > 0 {
		b = append(b, 0x78) // field 15 (JSPB index 14): mode / model number
		b = appendVarint(b, uint64(mode))
	}
	if think > 0 {
		b = append(b, 0x80, 0x01) // field 16 (JSPB index 15): thinking level
		b = appendVarint(b, uint64(think))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func appendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func wcHTTPHeaders(apiKey string, r webChannelGenerateRequest) string {
	var b strings.Builder
	add := func(k, v string) { b.WriteString(k + ":" + v + "\r\n") }
	add("X-Goog-Api-Key", apiKey)
	if r.ServerToken != "" {
		add("X-Server-Token", r.ServerToken)
	}
	add("x-goog-ext-525001261-bin", wcModelHeaderBin(r.HexID, r.Language, r.Mode, r.Think))
	add("x-goog-ext-73010989-bin", "CAA=")
	add("x-goog-ext-73010990-bin", "CAAQABgA")
	add("X-WebChannel-Content-Type", "application/json+protobuf")
	if r.Cookie != "" && r.SAPISID != "" {
		add("Authorization", makeSAPISIDHash(r.SAPISID))
		authUser := r.AuthUser
		if authUser == "" {
			authUser = "0"
		}
		add("X-Goog-AuthUser", authUser)
	}
	return b.String()
}

func makeSAPISIDHash(sapisid string) string {
	ts := time.Now().Unix()
	h := sha1.Sum([]byte(fmt.Sprintf("%d %s https://gemini.google.com", ts, sapisid)))
	return fmt.Sprintf("SAPISIDHASH %d_%s", ts, hex.EncodeToString(h[:]))
}

func sapISIDFromCookie(header string) string {
	if v := cookieHeaderValue(header, "SAPISID"); v != "" {
		return v
	}
	return cookieHeaderValue(header, "__Secure-3PAPISID")
}

func wcZX() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	for i := range b {
		b[i] = chars[rand.Intn(len(chars))]
	}
	return string(b)
}

type wcResp struct {
	status    int
	cookies   []*http.Cookie
	sessionID string
	body      io.ReadCloser
}

func wcSend(ctx context.Context, method, u, body, cookie string) (*wcResp, error) {
	headers := map[string]string{
		"Accept":          "*/*",
		"Accept-Language": "en-US,en;q=0.9",
		"Origin":          "https://gemini.google.com",
		"Referer":         "https://gemini.google.com/",
	}
	var rd io.Reader
	if method == http.MethodPost {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	wcBrowserHeaders(req)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := wcHTTPClient().Do(req)
	if err != nil {
		return nil, wcRedactErr(err)
	}
	return &wcResp{status: resp.StatusCode, cookies: resp.Cookies(), sessionID: resp.Header.Get("X-HTTP-Session-Id"), body: resp.Body}, nil
}

func wcRedactErr(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	cp := *ue
	if i := strings.IndexByte(cp.URL, '?'); i >= 0 {
		cp.URL = cp.URL[:i] + "?<redacted>"
	}
	return &cp
}

type wcItem struct {
	ID      int64
	Payload json.RawMessage
}

func wcReadFrames(r io.Reader, fn func(wcItem) bool) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	for {
		var n json.Number
		if err := dec.Decode(&n); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var frame []json.RawMessage
		if err := dec.Decode(&frame); err != nil {
			return err
		}
		for _, it := range frame {
			var pair []json.RawMessage
			if json.Unmarshal(it, &pair) != nil || len(pair) < 2 {
				continue
			}
			id, _ := strconv.ParseInt(string(pair[0]), 10, 64)
			if !fn(wcItem{ID: id, Payload: pair[1]}) {
				return nil
			}
		}
	}
}

type wcEvent struct {
	Line string
	Ack  bool
	Done bool
	End  bool
	Err  *wcStatusError
}

func wcClassify(p json.RawMessage) wcEvent {
	s := strings.TrimSpace(string(p))
	switch s {
	case `["noop"]`:
		return wcEvent{}
	case `["close"]`:
		return wcEvent{End: true}
	}
	if strings.HasPrefix(s, "{") {
		if e := wcParseStatus(p); e != nil {
			return wcEvent{Err: e}
		}
		return wcEvent{}
	}
	var msgs []json.RawMessage
	if json.Unmarshal(p, &msgs) != nil || len(msgs) == 0 {
		return wcEvent{}
	}
	msg := strings.TrimSpace(string(msgs[0]))
	switch msg {
	case `[null,null,null,[]]`:
		return wcEvent{End: true}
	case `[[]]`:
		return wcEvent{Ack: true}
	}
	var top []json.RawMessage
	if json.Unmarshal([]byte(msg), &top) != nil || len(top) < 2 {
		return wcEvent{}
	}
	var body []json.RawMessage
	if json.Unmarshal(top[1], &body) != nil || len(body) < 7 {
		return wcEvent{}
	}
	var cands [][]json.RawMessage
	if json.Unmarshal(body[6], &cands) != nil || len(cands) == 0 || len(cands[0]) < 4 {
		return wcEvent{}
	}
	ev := wcEvent{Done: strings.TrimSpace(string(cands[0][0])) == "1"}
	var wrap []json.RawMessage
	if json.Unmarshal(cands[0][3], &wrap) != nil || len(wrap) < 4 {
		return ev
	}
	inner := strings.TrimSpace(string(wrap[3]))
	if inner == "" || inner == "null" {
		return ev
	}
	line, _ := json.Marshal([]interface{}{[]interface{}{"wrb.fr", nil, inner}})
	ev.Line = string(line)
	return ev
}

func wcParseStatus(p json.RawMessage) *wcStatusError {
	var sm struct {
		SM struct {
			Status [][]json.RawMessage `json:"status"`
		} `json:"__sm__"`
	}
	if json.Unmarshal(p, &sm) != nil || len(sm.SM.Status) == 0 || len(sm.SM.Status[0]) == 0 {
		return nil
	}
	first := sm.SM.Status[0][0]
	var tuple []json.RawMessage
	if json.Unmarshal(first, &tuple) == nil && len(tuple) >= 1 {
		e := &wcStatusError{}
		_ = json.Unmarshal(tuple[0], &e.Code)
		if len(tuple) >= 2 {
			_ = json.Unmarshal(tuple[1], &e.Msg)
		}
		return e
	}
	var obj struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(first, &obj) == nil && obj.Error.Code != 0 {
		return &wcStatusError{Code: obj.Error.Code, Msg: obj.Error.Message}
	}
	return &wcStatusError{Code: 2, Msg: wcTruncate(string(p), 200)}
}

// recoverWebChannelSession replaces the session cookie header after processSession
// returns PERMISSION_DENIED (code 7). It prefers fresh cookies directly from the
// local Chrome browser cookie jar via CDP (Chrome maintains a valid cookie set),
// and falls back to session token refresh when CDP is unavailable. Concurrent
// callers serialize on wcRecoverMu so parallel agents trigger only one recovery.
func (c *Client) recoverWebChannelSession(ctx context.Context, failedCookieHdr string) (string, error) {
	c.wcRecoverMu.Lock()
	defer c.wcRecoverMu.Unlock()

	c.mu.RLock()
	cur := c.cookieHeader
	c.mu.RUnlock()
	if cur != "" && cur != failedCookieHdr &&
		cookieHeaderValue(cur, "SAPISID") == cookieHeaderValue(failedCookieHdr, "SAPISID") {
		invalidateWebChannelConfig()
		return cur, nil
	}

	invalidateWebChannelConfig()
	cdpURL := c.chromeDebugURL
	if cdpURL == "" {
		cdpURL = os.Getenv("CHROME_DEBUG_URL")
	}
	if cdpURL == "" {
		cdpURL = "http://127.0.0.1:9222"
	}
	browserHdr, cdpErr := fetchChromeCookiesViaCDP(ctx, cdpURL)
	if cdpErr != nil {
		ensureDebugChrome(ctx, cdpURL)
		browserHdr, cdpErr = fetchChromeCookiesViaCDP(ctx, cdpURL)
	}
	if cdpErr == nil && cookieHeaderValue(browserHdr, "__Secure-1PSID") != "" && cookieHeaderValue(browserHdr, "__Secure-1PSIDTS") != "" {
		// Validate and swap through UpdateCookies when possible; even if it
		// returns a Noop (same 1PSIDTS) or rejects, force-install the clean
		// browser cookie header so drifted extra/missing cookies are replaced.
		_, updErr := c.UpdateCookies(ctx, browserHdr, nil)
		if updErr != nil {
			c.log.Warn("UpdateCookies with browser cookies returned error; applying header directly", zap.Error(updErr))
		}
		c.mu.Lock()
		c.cookieHeader = browserHdr
		c.configuredCookieHeader = browserHdr
		c.healthy = true
		c.mu.Unlock()
		c.cookies.mu.Lock()
		c.cookies.Secure1PSID = cookieHeaderValue(browserHdr, "__Secure-1PSID")
		c.cookies.Secure1PSIDTS = cookieHeaderValue(browserHdr, "__Secure-1PSIDTS")
		c.cookies.mu.Unlock()
		invalidateWebChannelConfig()
		return browserHdr, nil
	}

	c.log.Warn("Chrome CDP cookie fetch unavailable during recovery; falling back to token refresh", zap.Error(cdpErr))
	refreshCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := c.refreshSessionTokenCompat(refreshCtx); err != nil {
		return "", err
	}
	c.mu.RLock()
	fresh := c.cookieHeader
	c.mu.RUnlock()
	return fresh, nil
}

func wcTruncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func wcInnerWithoutPrompt(inner []interface{}) []interface{} {
	out := append([]interface{}(nil), inner...)
	if first, ok := out[0].([]interface{}); ok && len(first) > 0 {
		f := append([]interface{}(nil), first...)
		f[0] = ""
		out[0] = f
	}
	return out
}

// applyWebChannelTextSlots sets the slots Gemini Web requires on paid accounts
// so Neon / Hydrogen do not stall without BotGuard tokens. inner must already be
// at least geminiWebClientInnerLength long.
func applyWebChannelTextSlots(inner []interface{}, model geminiModel, thinkingLevel int) {
	mode := model.ModelNumber
	if mode == 8 {
		inner[6] = []interface{}{1}
		inner[30] = []interface{}{}
		inner[49] = 40
		inner[68] = 2
		inner[83] = 1
		inner[91] = 1
		inner[96] = 1
		inner[98] = 1
	} else {
		inner[91] = 0
		if thinkingLevel != 1 {
			inner[96] = 1
		} else {
			inner[96] = 0
		}
		if mode == 3 {
			inner[49] = 40
		} else if (mode == 1 || mode == 6) && model.Capacity > 1 && thinkingLevel == 1 {
			inner[49] = 40
		}
	}
}

func ensureInner99(in []interface{}) []interface{} {
	if len(in) >= geminiWebClientInnerLength {
		return in
	}
	out := make([]interface{}, geminiWebClientInnerLength)
	copy(out, in)
	return out
}

func doWebChannelRequest(ctx context.Context, r webChannelGenerateRequest) (int, []byte, []*http.Cookie, error) {
	ctx, cancel := context.WithTimeout(ctx, wcMaxTimeout)
	defer cancel()

	apiKey, serverToken, err := fetchWCConfig(ctx, r.Cookie, r.AuthUser)
	if err != nil {
		return 0, nil, nil, err
	}
	if r.ServerToken == "" {
		r.ServerToken = serverToken
	}

	var cookiesMu sync.Mutex
	var allCookies []*http.Cookie
	collectCookies := func(cs []*http.Cookie) {
		if len(cs) == 0 {
			return
		}
		cookiesMu.Lock()
		allCookies = append(allCookies, cs...)
		cookiesMu.Unlock()
	}
	result := func(status int, body []byte, err error) (int, []byte, []*http.Cookie, error) {
		cookiesMu.Lock()
		defer cookiesMu.Unlock()
		return status, body, allCookies, err
	}

	rid := int64(10000 + rand.Intn(80000))
	hsURL := fmt.Sprintf("%s?VER=8&RID=%d&CVER=22&X-HTTP-Session-Id=gsessionid&$httpHeaders=%s&zx=%s&t=1",
		wcEndpoint, rid, url.QueryEscape(wcHTTPHeaders(apiKey, r)), wcZX())
	rid++
	hs, err := wcSend(ctx, http.MethodPost, hsURL, "count=0", r.Cookie)
	if err != nil {
		return result(0, nil, err)
	}
	collectCookies(hs.cookies)
	hsBody, _ := io.ReadAll(io.LimitReader(hs.body, 1<<20))
	hs.body.Close()
	if hs.status != http.StatusOK {
		if hs.status == http.StatusBadRequest || hs.status == http.StatusUnauthorized || hs.status == http.StatusForbidden {
			invalidateWebChannelConfig()
		}
		return result(hs.status, hsBody, nil)
	}
	var sid string
	_ = wcReadFrames(strings.NewReader(string(hsBody)), func(it wcItem) bool {
		var arr []interface{}
		if json.Unmarshal(it.Payload, &arr) == nil && len(arr) >= 2 && arr[0] == "c" {
			sid, _ = arr[1].(string)
			return false
		}
		return true
	})
	gsid := hs.sessionID
	if sid == "" || gsid == "" {
		return result(http.StatusBadGateway, []byte("processSession handshake returned no session: "+wcTruncate(string(hsBody), 200)), nil)
	}
	sess := fmt.Sprintf("gsessionid=%s&SID=%s", url.QueryEscape(gsid), url.QueryEscape(sid))

	var lastID atomic.Int64
	events := make(chan wcEvent, 64)
	getErr := make(chan error, 1)
	getReady := make(chan struct{})
	var readyOnce sync.Once
	go func() {
		defer close(events)
		for ctx.Err() == nil {
			gURL := fmt.Sprintf("%s?%s&VER=8&RID=rpc&AID=%d&CI=0&TYPE=xmlhttp&zx=%s&t=1",
				wcEndpoint, sess, lastID.Load(), wcZX())
			g, err := wcSend(ctx, http.MethodGet, gURL, "", r.Cookie)
			if err != nil {
				if ctx.Err() == nil {
					getErr <- err
				}
				return
			}
			collectCookies(g.cookies)
			if g.status != http.StatusOK {
				b, _ := io.ReadAll(io.LimitReader(g.body, 4096))
				g.body.Close()
				if ctx.Err() == nil {
					getErr <- fmt.Errorf("processSession downlink HTTP %d: %s", g.status, wcTruncate(string(b), 200))
				}
				return
			}
			readyOnce.Do(func() { close(getReady) })
			ended := false
			rerr := wcReadFrames(g.body, func(it wcItem) bool {
				if it.ID > lastID.Load() {
					lastID.Store(it.ID)
				}
				ev := wcClassify(it.Payload)
				if ev.Line == "" && !ev.Done && !ev.End && !ev.Ack && ev.Err == nil {
					return true
				}
				select {
				case events <- ev:
				case <-ctx.Done():
					return false
				}
				if ev.End || ev.Err != nil {
					ended = true
					return false
				}
				return true
			})
			g.body.Close()
			if ended || ctx.Err() != nil {
				return
			}
			if rerr != nil {
				getErr <- rerr
				return
			}
		}
	}()

	var ofsRID int64 = rid
	post := func(ofs int, data interface{}) error {
		j, err := json.Marshal(data)
		if err != nil {
			return err
		}
		n := atomic.AddInt64(&ofsRID, 1) - 1
		pURL := fmt.Sprintf("%s?VER=8&%s&RID=%d&AID=%d&zx=%s&t=1", wcEndpoint, sess, n, lastID.Load(), wcZX())
		resp, err := wcSend(ctx, http.MethodPost, pURL,
			fmt.Sprintf("count=1&ofs=%d&req0___data__=%s", ofs, url.QueryEscape(string(j))), r.Cookie)
		if err != nil {
			return err
		}
		collectCookies(resp.cookies)
		b, _ := io.ReadAll(io.LimitReader(resp.body, 4096))
		resp.body.Close()
		if resp.status != http.StatusOK {
			return fmt.Errorf("processSession uplink ofs=%d HTTP %d: %s", ofs, resp.status, wcTruncate(string(b), 200))
		}
		return nil
	}
	meta := []interface{}{1, r.HexID, "en", uuid.NewString()}
	if r.Language != "" {
		meta[2] = r.Language
	}
	innerNoPrompt := ensureInner99(wcInnerWithoutPrompt(r.Inner))
	ofs0 := []interface{}{[]interface{}{meta, 0, nil, nil, nil, nil, nil,
		[]interface{}{nil, nil, nil, nil, []interface{}{innerNoPrompt, nil, nil, 1}}}}
	ofs1 := []interface{}{nil, []interface{}{1, nil, nil, nil, nil, nil, nil, nil, []interface{}{r.Prompt}}}
	ofs2 := []interface{}{nil, nil, nil, []interface{}{1}}

	select {
	case <-getReady:
	case e := <-getErr:
		return result(0, nil, e)
	case <-ctx.Done():
		return result(0, nil, ctx.Err())
	}
	if err := post(0, ofs0); err != nil {
		return result(0, nil, err)
	}

	var raw strings.Builder
	closing := false
	promptSent := false
	sendPrompt := func() error {
		promptSent = true
		select {
		case <-time.After(wcPromptGap):
		case <-ctx.Done():
			return ctx.Err()
		}
		return post(1, ofs1)
	}
	ackTimer := time.NewTimer(wcAckWait)
	defer ackTimer.Stop()
	for {
		select {
		case <-ackTimer.C:
			if !promptSent {
				if err := sendPrompt(); err != nil {
					return result(0, nil, err)
				}
			}
		case ev, ok := <-events:
			if !ok {
				select {
				case e := <-getErr:
					return result(0, []byte(raw.String()), e)
				default:
				}
				if ctx.Err() != nil {
					return result(0, []byte(raw.String()), ctx.Err())
				}
				return result(http.StatusOK, []byte(raw.String()), nil)
			}
			if ev.Err != nil {
				st := ev.Err.httpStatus()
				if st == http.StatusBadRequest || st == http.StatusUnauthorized || st == http.StatusForbidden {
					invalidateWebChannelConfig()
				}
				return result(st, []byte(ev.Err.Error()), nil)
			}
			if ev.Ack && !promptSent {
				if err := sendPrompt(); err != nil {
					return result(0, nil, err)
				}
			}
			if ev.Line != "" {
				raw.WriteString(ev.Line)
				raw.WriteByte('\n')
				if r.OnLine != nil {
					r.OnLine(ev.Line)
				}
			}
			if ev.Done && !closing {
				closing = true
				go func() { _ = post(2, ofs2) }()
			}
			if ev.End {
				return result(http.StatusOK, []byte(raw.String()), nil)
			}
		case <-ctx.Done():
			return result(0, []byte(raw.String()), ctx.Err())
		}
	}
}
