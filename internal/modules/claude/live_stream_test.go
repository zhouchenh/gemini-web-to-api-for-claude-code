package claude

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/claude/dto"
	openai_dto "gemini-web-to-api/internal/modules/openai/dto"
	"gemini-web-to-api/internal/modules/providers"

	"go.uber.org/zap"
)

type liveDeltaFakeOpenAI struct {
	parts []string
	final string
	tool  bool
}

func (f *liveDeltaFakeOpenAI) ListModels() []providers.ModelInfo { return nil }
func (f *liveDeltaFakeOpenAI) ResolveModel(m string) (providers.ModelInfo, error) {
	return providers.ModelInfo{ID: m}, nil
}
func (f *liveDeltaFakeOpenAI) ValidateChatCompletion(r openai_dto.ChatCompletionRequest) error {
	return nil
}
func (f *liveDeltaFakeOpenAI) CreateChatCompletion(ctx context.Context, req openai_dto.ChatCompletionRequest) (*openai_dto.ChatCompletionResponse, error) {
	if req.OnTextDelta != nil {
		for _, p := range f.parts {
			req.OnTextDelta(p, "")
		}
	}
	msg := openai_dto.ChatCompletionResponseMessage{Role: "assistant"}
	finish := "stop"
	if f.tool {
		msg.ToolCalls = []openai_dto.ChatCompletionToolCall{{
			ID: "call_1", Type: "function",
			Function: openai_dto.ChatCompletionToolCallFunction{Name: "Read", Arguments: `{"file_path":"x"}`},
		}}
		finish = "tool_calls"
	} else {
		msg.Content = f.final
	}
	return &openai_dto.ChatCompletionResponse{
		Model: "gemini-4-neon", Choices: []openai_dto.Choice{{Message: msg, FinishReason: finish}},
	}, nil
}

func TestLiveStreamEmitsDeltasWithoutDuplication(t *testing.T) {
	svc := &ClaudeService{
		openai:   &liveDeltaFakeOpenAI{parts: []string{"Hello", " world"}, final: "Hello world"},
		log:      zap.NewNop(),
		sessions: newClaudeSessionStore(t.TempDir() + "/s.json"),
	}
	var events []dto.StreamEvent
	err := svc.GenerateMessageStream(context.Background(), dto.MessageRequest{
		Model: "gemini-4-neon", MaxTokens: 256, Stream: true,
		Messages: []models.Message{{Role: "user", Content: "say hello world"}},
	}, func(ev dto.StreamEvent) bool {
		events = append(events, ev)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	types := []string{}
	for _, ev := range events {
		types = append(types, ev.Type)
		if ev.Type == "content_block_delta" && ev.DeltaField != nil && ev.DeltaField.Type == "text_delta" {
			text += ev.DeltaField.Text
		}
		if _, err := json.Marshal(ev); err != nil {
			t.Fatalf("unmarshalable event: %v", err)
		}
	}
	if text != "Hello world" {
		t.Fatalf("streamed text = %q, want exactly %q without duplication", text, "Hello world")
	}
	if events[0].Type != "message_start" || events[len(events)-1].Type != "message_stop" {
		t.Fatalf("bad envelope: %v", types)
	}
	joined := strings.Join(types, ",")
	want := "message_start,content_block_start,content_block_delta,content_block_delta,content_block_stop,message_delta,message_stop"
	if joined != want {
		t.Fatalf("events = %s, want %s", joined, want)
	}
}

func TestLiveStreamAppendsToolUseAfterText(t *testing.T) {
	svc := &ClaudeService{
		openai:   &liveDeltaFakeOpenAI{parts: []string{"Let me read."}, tool: true},
		log:      zap.NewNop(),
		sessions: newClaudeSessionStore(t.TempDir() + "/s.json"),
	}
	var events []dto.StreamEvent
	err := svc.GenerateMessageStream(context.Background(), dto.MessageRequest{
		Model: "gemini-4-neon", MaxTokens: 256, Stream: true,
		Messages: []models.Message{{Role: "user", Content: "read x"}},
	}, func(ev dto.StreamEvent) bool {
		events = append(events, ev)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	var toolStarts int
	for _, ev := range events {
		if ev.Type == "content_block_start" && ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
			toolStarts++
		}
	}
	if toolStarts != 1 {
		t.Fatalf("expected exactly 1 tool_use block start, got %d", toolStarts)
	}
}
