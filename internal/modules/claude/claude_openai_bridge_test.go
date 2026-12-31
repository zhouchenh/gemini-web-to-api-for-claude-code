package claude

import (
	"context"
	"encoding/json"
	"testing"

	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/claude/dto"
	openai_dto "gemini-web-to-api/internal/modules/openai/dto"
	"gemini-web-to-api/internal/modules/providers"

	"go.uber.org/zap"
)

type fakeOpenAIService struct {
	gotReq openai_dto.ChatCompletionRequest
	resp   *openai_dto.ChatCompletionResponse
}

func (f *fakeOpenAIService) ListModels() []providers.ModelInfo { return nil }
func (f *fakeOpenAIService) ResolveModel(model string) (providers.ModelInfo, error) {
	return providers.ModelInfo{ID: model}, nil
}
func (f *fakeOpenAIService) ValidateChatCompletion(req openai_dto.ChatCompletionRequest) error {
	f.gotReq = req
	return nil
}
func (f *fakeOpenAIService) CreateChatCompletion(ctx context.Context, req openai_dto.ChatCompletionRequest) (*openai_dto.ChatCompletionResponse, error) {
	f.gotReq = req
	return f.resp, nil
}

func TestClaudeOpenAIBridgeConvertsToolChoiceAndThinking(t *testing.T) {
	bridge := &ClaudeService{log: zap.NewNop()}
	temp := float32(0.7)
	req := dto.MessageRequest{
		Model:       "neon[1m]",
		MaxTokens:   64000,
		Temperature: &temp,
		System:      dto.AnthropicSystemContent{Text: "Be concise"},
		Messages: []models.Message{
			{Role: "user", Content: "Read a.txt"},
			{Role: "assistant", Content: "[Call Tool: Read with ID call_1 and Input: {\"file_path\":\"a.txt\"}]"},
			{Role: "user", Content: "[Tool Result for ID call_1]: contents"},
		},
		Tools: []dto.Tool{{
			Name:        "Read",
			Description: "Read a file",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}`),
		}},
		ToolChoice: &dto.ToolChoice{Type: "tool", Name: "Read"},
		Thinking:   &dto.ThinkingConfig{Type: "enabled", BudgetTokens: 32000},
	}

	converted := bridge.toOpenAIRequest(req)
	if converted.Model != "neon[1m]" || converted.ReasoningEffort != "high" || converted.Temperature != 0.7 {
		t.Fatalf("unexpected converted scalar fields: %+v", converted)
	}
	if len(converted.Messages) != 4 || converted.Messages[0].Role != "system" {
		t.Fatalf("system prompt not forwarded: %+v", converted.Messages)
	}
	if converted.ToolChoiceMode() != "function" || converted.ForcedToolName() != "Read" {
		t.Fatalf("tool_choice not mapped: mode=%s name=%s", converted.ToolChoiceMode(), converted.ForcedToolName())
	}
	if len(converted.Tools) != 1 || converted.Tools[0].Function.Name != "Read" {
		t.Fatalf("tools not mapped: %+v", converted.Tools)
	}
}

func TestClaudeOpenAIBridgeMapsCompletionToAnthropic(t *testing.T) {
	fake := &fakeOpenAIService{resp: &openai_dto.ChatCompletionResponse{
		Model: "gemini-4-neon",
		Choices: []openai_dto.Choice{{
			Message: openai_dto.ChatCompletionResponseMessage{
				ReasoningContent: "Need to read the file first.",
				ToolCalls: []openai_dto.ChatCompletionToolCall{{
					ID:   "call_123_0",
					Type: "function",
					Function: openai_dto.ChatCompletionToolCallFunction{
						Name:      "Read",
						Arguments: `{"file_path":"a.txt"}`,
					},
				}},
			},
			FinishReason: "tool_calls",
		}},
		Usage: models.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120},
	}}
	svc := &ClaudeService{openai: fake, log: zap.NewNop()}
	resp, err := svc.GenerateMessage(context.Background(), dto.MessageRequest{
		Model:    "neon",
		Messages: []models.Message{{Role: "user", Content: "Read a.txt"}},
		Tools:    []dto.Tool{{Name: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != "tool_use" || resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 20 {
		t.Fatalf("unexpected response metadata: %+v", resp)
	}
	if len(resp.Content) != 2 || resp.Content[0].Type != "thinking" || resp.Content[1].Type != "tool_use" {
		t.Fatalf("unexpected content blocks: %+v", resp.Content)
	}
	tu := resp.Content[1]
	if tu.Name != "Read" || tu.Input["file_path"] != "a.txt" || tu.ID == "" {
		t.Fatalf("tool_use block malformed: %+v", tu)
	}
}
