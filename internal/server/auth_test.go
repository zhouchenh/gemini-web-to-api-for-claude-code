package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gemini-web-to-api/internal/commons/configs"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func TestAPIKeyAuthProtectsProtocolRoutes(t *testing.T) {
	cfg := &configs.Config{}
	cfg.Server.APIKey = "test-secret-key"
	cfg.RateLimit.Enabled = false
	app := NewGeminiWebToAPI(zap.NewNop(), cfg)
	okHandler := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) }
	app.Post("/claude/v1/messages", okHandler)
	app.Post("/v1/messages", okHandler)
	app.Post("/openai/v1/chat/completions", okHandler)
	app.Get("/v1/chats", okHandler)
	app.Get("/v1/errors/:error_id", okHandler)

	cases := []struct {
		name   string
		path   string
		header map[string]string
		want   int
	}{
		{"missing key", "/claude/v1/messages", nil, http.StatusUnauthorized},
		{"wrong bearer", "/claude/v1/messages", map[string]string{"Authorization": "Bearer wrong"}, http.StatusUnauthorized},
		{"bearer accepted", "/claude/v1/messages", map[string]string{"Authorization": "Bearer test-secret-key"}, http.StatusOK},
		{"x-api-key accepted", "/v1/messages", map[string]string{"x-api-key": "test-secret-key"}, http.StatusOK},
		{"openai protected", "/openai/v1/chat/completions", nil, http.StatusUnauthorized},
		{"root v1 protected", "/v1/messages", nil, http.StatusUnauthorized},
		{"health public", "/health", nil, http.StatusOK},
		{"chats protected without key", "/v1/chats", nil, http.StatusUnauthorized},
		{"chats with bearer key", "/v1/chats", map[string]string{"Authorization": "Bearer test-secret-key"}, http.StatusOK},
		{"error record without key denied", "/v1/errors/err_abc", nil, http.StatusUnauthorized},
		{"error record with bearer key", "/v1/errors/err_abc", map[string]string{"Authorization": "Bearer test-secret-key"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			if tc.path == "/health" || tc.path == "/v1/chats" || strings.HasPrefix(tc.path, "/v1/errors") {
				req.Method = http.MethodGet
			}
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}
