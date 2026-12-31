package claude

import (
	"encoding/base64"
	"strings"
	"testing"

	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/claude/dto"

	"go.uber.org/zap"
)

func TestLongHistoryGoesAsAttachmentNotInline(t *testing.T) {
	svc := &ClaudeService{log: zap.NewNop()}
	big := strings.Repeat("line of source code and context payload\n", 20000) // ~740KB
	req := dto.MessageRequest{
		Model:    "gemini-4-neon",
		System:   dto.AnthropicSystemContent{Text: "Be concise."},
		Messages: []models.Message{{Role: "user", Content: big}, {Role: "assistant", Content: "ok"}, {Role: "user", Content: "What is the latest change?"}},
	}
	converted := svc.toOpenAIRequest(req)
	if len(converted.Messages) != 1 {
		t.Fatalf("expected single attachment message, got %d", len(converted.Messages))
	}
	m := converted.Messages[0]
	if len(m.Content) > 20000 {
		t.Fatalf("inline prompt too large: %d bytes", len(m.Content))
	}
	if !strings.Contains(m.Content, "What is the latest change?") {
		t.Fatal("latest user request missing from inline prompt")
	}
	if len(m.Attachments) != 1 || m.Attachments[0].MimeType != "text/plain" {
		t.Fatalf("missing text attachment: %+v", m.Attachments)
	}
	decoded, err := base64.StdEncoding.DecodeString(m.Attachments[0].Data)
	if err != nil || !strings.Contains(string(decoded), big) || !strings.Contains(string(decoded), "System: Be concise.") {
		t.Fatalf("attachment content mismatch: len=%d err=%v", len(decoded), err)
	}
}

func TestShortPromptStaysInline(t *testing.T) {
	svc := &ClaudeService{log: zap.NewNop()}
	req := dto.MessageRequest{Model: "gemini-4-neon", Messages: []models.Message{{Role: "user", Content: "hi"}}}
	converted := svc.toOpenAIRequest(req)
	if len(converted.Messages) != 1 || len(converted.Messages[0].Attachments) != 0 {
		t.Fatalf("short prompt unexpectedly converted to attachment: %+v", converted.Messages)
	}
}
