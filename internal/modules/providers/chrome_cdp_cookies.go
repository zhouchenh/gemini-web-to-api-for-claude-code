package providers

// Minimal stdlib CDP client to read fresh cookies from the local debug Chrome.
// No external dependencies; talks HTTP /json/list then WebSocket Network.getCookies.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ensureDebugChrome starts the configured Chrome profile via `open` when the
// debug port is not reachable, and waits until CDP responds.
func ensureDebugChrome(ctx context.Context, debugBaseURL string) {
	if os.Getenv("GEMINI_CHROME_AUTO_OPEN") != "1" {
		return
	}
	profileDir := os.Getenv("GEMINI_CHROME_PROFILE_DIR")
	if profileDir == "" {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	req, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(debugBaseURL, "/")+"/json/version", nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		cancel()
		return
	}
	cancel()

	u, err := url.Parse(debugBaseURL)
	port := "9222"
	if err == nil && u.Port() != "" {
		port = u.Port()
	}
	cmd := exec.Command("open", "-na", "Google Chrome", "--args",
		"--user-data-dir="+profileDir,
		"--remote-debugging-port="+port,
		"--no-first-run", "--no-default-browser-check",
		"https://gemini.google.com")
	_ = cmd.Run()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return
		}
		pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
		r, e := http.NewRequestWithContext(pctx, http.MethodGet, strings.TrimRight(debugBaseURL, "/")+"/json/version", nil)
		if e == nil {
			resp, err := http.DefaultClient.Do(r)
			if err == nil {
				resp.Body.Close()
				pcancel()
				return
			}
		}
		pcancel()
	}
}

type cdpTargetInfo struct {
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func fetchChromeCookiesViaCDP(ctx context.Context, debugBaseURL string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(debugBaseURL), "/")
	if base == "" {
		base = "http://127.0.0.1:9222"
	}
	httpCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(httpCtx, http.MethodGet, base+"/json/list", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var targets []cdpTargetInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&targets); err != nil {
		return "", err
	}
	var wsURL string
	for _, t := range targets {
		if t.Type == "page" && strings.Contains(t.URL, "gemini.google.com") && t.WebSocketDebuggerURL != "" {
			wsURL = t.WebSocketDebuggerURL
			break
		}
	}
	if wsURL == "" {
		for _, t := range targets {
			if t.Type == "page" && t.WebSocketDebuggerURL != "" {
				wsURL = t.WebSocketDebuggerURL
				break
			}
		}
	}
	if wsURL == "" {
		return "", fmt.Errorf("no debuggable page target on %s", base)
	}

	u, err := url.Parse(wsURL)
	if err != nil {
		return "", err
	}
	dialer := net.Dialer{Timeout: 8 * time.Second}
	conn, err := dialer.DialContext(httpCtx, "tcp", u.Host)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(12 * time.Second))

	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	handshake := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", path, u.Host, wsKey)
	if _, err := io.WriteString(conn, handshake); err != nil {
		return "", err
	}
	reader := bufio.NewReader(conn)
	hreq, _ := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if hreq == nil || hreq.StatusCode != http.StatusSwitchingProtocols {
		code := 0
		if hreq != nil {
			code = hreq.StatusCode
		}
		return "", fmt.Errorf("CDP websocket handshake failed (HTTP %d)", code)
	}

	cmd := []byte(`{"id":1,"method":"Network.getCookies","params":{"urls":["https://gemini.google.com/"]}}`)
	if err := writeWSClientFrame(conn, cmd); err != nil {
		return "", err
	}
	for {
		payload, err := readWSServerFrame(reader)
		if err != nil {
			return "", err
		}
		var msg struct {
			ID     int `json:"id"`
			Result struct {
				Cookies []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"cookies"`
			} `json:"result"`
		}
		if json.Unmarshal(payload, &msg) == nil && msg.ID == 1 {
			var parts []string
			for _, c := range msg.Result.Cookies {
				parts = append(parts, c.Name+"="+c.Value)
			}
			if len(parts) == 0 {
				return "", fmt.Errorf("CDP returned zero cookies")
			}
			return strings.Join(parts, "; "), nil
		}
	}
}

func writeWSClientFrame(w io.Writer, payload []byte) error {
	header := []byte{0x81}
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(0x80|n))
	case n < 65536:
		header = append(header, byte(0x80|126), byte(n>>8), byte(n))
	default:
		header = append(header, byte(0x80|127), 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	header = append(header, mask[:]...)
	masked := make([]byte, n)
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(masked)
	return err
}

func readWSServerFrame(r io.Reader) ([]byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	opcode := head[0] & 0x0F
	masked := head[1]&0x80 != 0
	n := int64(head[1] & 0x7F)
	if n == 126 {
		var b [2]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, err
		}
		n = int64(b[0])<<8 | int64(b[1])
	} else if n == 127 {
		var b [8]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, err
		}
		for _, v := range b {
			n = (n << 8) | int64(v)
		}
	}
	if n > 16<<20 {
		return nil, fmt.Errorf("websocket frame too large")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(r, maskKey[:]); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	if masked {
		for i := range buf {
			buf[i] ^= maskKey[i%4]
		}
	}
	if opcode == 0x8 {
		return nil, fmt.Errorf("websocket closed")
	}
	if opcode != 0x1 {
		return readWSServerFrame(r)
	}
	return buf, nil
}
