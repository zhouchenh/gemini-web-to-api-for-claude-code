package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"gemini-web-to-api/internal/commons/models"
	common "gemini-web-to-api/internal/commons/utils"
	"gemini-web-to-api/internal/modules/claude/dto"
	"gemini-web-to-api/internal/modules/openai"
	openai_dto "gemini-web-to-api/internal/modules/openai/dto"
	"gemini-web-to-api/internal/modules/providers"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type openAIService interface {
	ListModels() []providers.ModelInfo
	ResolveModel(model string) (providers.ModelInfo, error)
	ValidateChatCompletion(req openai_dto.ChatCompletionRequest) error
	CreateChatCompletion(ctx context.Context, req openai_dto.ChatCompletionRequest) (*openai_dto.ChatCompletionResponse, error)
}

type ClaudeService struct {
	openai openAIService
	log    *zap.Logger

	sessionsMu sync.Mutex
	sessions   *claudeSessionStore
}

func NewClaudeService(openaiSvc *openai.OpenAIService, log *zap.Logger) *ClaudeService {
	return &ClaudeService{
		openai:   openaiSvc,
		log:      log,
		sessions: newClaudeSessionStore(""),
	}
}

func (s *ClaudeService) getSessions() *claudeSessionStore {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if s.sessions == nil {
		s.sessions = newClaudeSessionStore("")
	}
	return s.sessions
}

// ListChats returns active and persisted chat branches for inspection.
func (s *ClaudeService) ListChats() []chatSessionInfo {
	return s.getSessions().list()
}

func (s *ClaudeService) ListModels() []providers.ModelInfo {
	return s.openai.ListModels()
}

func (s *ClaudeService) ResolveModel(model string) (providers.ModelInfo, error) {
	return s.openai.ResolveModel(model)
}

func (s *ClaudeService) ValidateMessage(req dto.MessageRequest) error {
	if err := common.ValidateMessages(req.Messages); err != nil {
		return err
	}
	return s.openai.ValidateChatCompletion(s.toOpenAIRequest(req))
}

// toOpenAIRequest translates an Anthropic Messages request onto the OpenAI
// chat completions request handled by OpenAIService.
func (s *ClaudeService) toOpenAIRequest(req dto.MessageRequest) openai_dto.ChatCompletionRequest {
	messages := make([]openai_dto.ChatCompletionMessage, 0, len(req.Messages)+1)
	if system := strings.TrimSpace(req.System.Text); system != "" {
		messages = append(messages, openai_dto.ChatCompletionMessage{Role: "system", Content: system})
	}
	for _, m := range req.Messages {
		role := m.Role
		if strings.EqualFold(role, "model") {
			role = "assistant"
		}
		messages = append(messages, openai_dto.ChatCompletionMessage{
			Role:        role,
			Content:     m.Content,
			Attachments: m.Attachments,
		})
	}

	out := openai_dto.ChatCompletionRequest{
		Model:     req.Model,
		Messages:  messages,
		Stream:    req.Stream,
		MaxTokens: max(req.MaxTokens, 0),
	}
	if req.Temperature != nil {
		out.Temperature = *req.Temperature
	}

	if req.Thinking != nil {
		switch strings.ToLower(strings.TrimSpace(req.Thinking.Type)) {
		case "enabled", "adaptive":
			if req.Thinking.BudgetTokens >= 32768 {
				out.ReasoningEffort = "high"
			} else {
				out.ReasoningEffort = "low"
			}
		case "disabled":
			out.ReasoningEffort = "low"
		}
	}

	for _, t := range req.Tools {
		out.Tools = append(out.Tools, openai_dto.ToolDefinition{
			Type: "function",
			Function: openai_dto.ToolFunctionDefinition{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
			},
		})
	}

	if req.ToolChoice != nil {
		switch strings.ToLower(strings.TrimSpace(req.ToolChoice.Type)) {
		case "auto":
			out.ToolChoiceRaw = json.RawMessage(`"auto"`)
		case "any", "required":
			out.ToolChoiceRaw = json.RawMessage(`"required"`)
		case "none":
			out.ToolChoiceRaw = json.RawMessage(`"none"`)
		case "tool", "function":
			if name := strings.TrimSpace(req.ToolChoice.Name); name != "" {
				raw, _ := json.Marshal(openai_dto.ToolChoiceObject{
					Type:     "function",
					Function: openai_dto.ToolChoiceFunction{Name: name},
				})
				out.ToolChoiceRaw = raw
			}
		}
	}
	return out
}

func (s *ClaudeService) GenerateMessage(ctx context.Context, req dto.MessageRequest) (*dto.MessageResponse, error) {
	if err := s.ValidateMessage(req); err != nil {
		return nil, err
	}

	store := s.getSessions()
	lease := store.acquire(s.conversationKey(req), req.Model, req.Messages)
	defer lease.release()

	if lease.continuation {
		deltaMessages := req.Messages[lease.deltaStart:]
		deltaReq := req
		deltaReq.Messages = deltaMessages
		deltaReq.System = dto.AnthropicSystemContent{}
		resp, err := s.generateFromOpenAIWithContinuation(ctx, deltaReq, lease.prevMeta, lease.prevTurn)
		if err == nil && ctx.Err() == nil {
			lease.finish(resp.SessionMeta, req.Messages, lease.prevTurn+1, resp)
			cid := ""
			if resp.SessionMeta != nil {
				cid = resp.SessionMeta.ConversationID
			}
			s.log.Info("Claude message completed", zap.Bool("continuation", true), zap.String("gemini_cid", cid), zap.Int("gemini_turn", lease.prevTurn+1), zap.String("model", resp.Model))
			return resp, nil
		}
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		s.log.Warn("Gemini conversation continuation failed; starting a fresh chat", zap.Error(err))
	}

	resp, err := s.generateFromOpenAIWithContinuation(ctx, req, nil, 0)
	if err != nil {
		return nil, err
	}
	lease.finish(resp.SessionMeta, req.Messages, 1, resp)
	cid := ""
	if resp.SessionMeta != nil {
		cid = resp.SessionMeta.ConversationID
	}
	s.log.Info("Claude message completed", zap.Bool("continuation", false), zap.String("gemini_cid", cid), zap.Int("gemini_turn", 1), zap.String("model", resp.Model))
	return resp, nil
}

func (s *ClaudeService) generateFromOpenAIWithContinuation(ctx context.Context, req dto.MessageRequest, meta *providers.SessionMetadata, turn int) (*dto.MessageResponse, error) {
	openReq := s.toOpenAIRequest(req)
	if meta != nil && meta.ConversationID != "" {
		openReq.Continuation = meta
		openReq.TurnIndex = turn
	}
	return s.generateFromOpenAIRequest(ctx, openReq, req.Model)
}

func (s *ClaudeService) generateFromOpenAI(ctx context.Context, req dto.MessageRequest) (*dto.MessageResponse, error) {
	return s.generateFromOpenAIWithContinuation(ctx, req, nil, 0)
}

func (s *ClaudeService) generateFromOpenAIRequest(ctx context.Context, openReq openai_dto.ChatCompletionRequest, requestedModel string) (*dto.MessageResponse, error) {
	resp, err := s.openai.CreateChatCompletion(ctx, openReq)
	if err != nil {
		var modelErr *providers.ModelSelectionError
		if errors.As(err, &modelErr) {
			return nil, modelErr
		}
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("openai pipeline returned no choices")
	}

	choice := resp.Choices[0]
	content := make([]dto.ConfigContent, 0, len(choice.Message.ToolCalls)+2)
	if thinking := strings.TrimSpace(choice.Message.ReasoningContent); thinking != "" {
		content = append(content, dto.ConfigContent{Type: "thinking", Thinking: thinking})
	}
	if text := choice.Message.Content; strings.TrimSpace(text) != "" {
		content = append(content, dto.ConfigContent{Type: "text", Text: text})
	}
	for _, tc := range choice.Message.ToolCalls {
		id := strings.TrimSpace(tc.ID)
		if id == "" {
			id = fmt.Sprintf("toolu_%s", uuid.NewString())
		} else if strings.HasPrefix(id, "call_") {
			id = "toolu_" + strings.TrimPrefix(id, "call_")
		}
		input := map[string]interface{}{}
		args := strings.TrimSpace(tc.Function.Arguments)
		if args != "" {
			if err := json.Unmarshal([]byte(args), &input); err != nil {
				input = map[string]interface{}{"_raw": args}
			}
		}
		content = append(content, dto.ConfigContent{
			Type:  "tool_use",
			ID:    id,
			Name:  tc.Function.Name,
			Input: input,
		})
	}
	if len(content) == 0 {
		content = append(content, dto.ConfigContent{Type: "text", Text: ""})
	}

	stopReason := "end_turn"
	switch {
	case choice.FinishReason == "tool_calls" || hasToolUse(content):
		stopReason = "tool_use"
	case choice.FinishReason == "length":
		stopReason = "max_tokens"
	case choice.FinishReason == "content_filter":
		stopReason = "stop_sequence"
	}

	model := resp.Model
	if model == "" {
		model = requestedModel
	}
	return &dto.MessageResponse{
		ID:          "msg_" + uuid.NewString(),
		Type:        "message",
		Role:        "assistant",
		Model:       model,
		Content:     content,
		StopReason:  stopReason,
		Usage:       dto.Usage{InputTokens: resp.Usage.PromptTokens, OutputTokens: resp.Usage.CompletionTokens},
		SessionMeta: resp.SessionMeta,
	}, nil
}

func hasToolUse(content []dto.ConfigContent) bool {
	for _, block := range content {
		if block.Type == "tool_use" {
			return true
		}
	}
	return false
}

// CountTokens estimates the input tokens of req, including tool definitions.
func (s *ClaudeService) CountTokens(req dto.MessageRequest) int {
	return common.EstimateTokens(s.buildPrompt(req))
}

// buildPrompt builds the text representation of req used for token estimation.
func (s *ClaudeService) buildPrompt(req dto.MessageRequest) string {
	prompt := common.BuildPromptFromMessages(req.Messages, req.System.Text)
	if prompt != "" && len(req.Tools) > 0 {
		var b strings.Builder
		b.WriteString(prompt)
		b.WriteString("\n\nAvailable tools:\n")
		for _, t := range req.Tools {
			b.WriteString("- ")
			b.WriteString(t.Name)
			if t.Description != "" {
				b.WriteString(": ")
				b.WriteString(t.Description)
			}
			if len(t.InputSchema) > 0 {
				b.WriteString(" schema: ")
				b.Write(t.InputSchema)
			}
			b.WriteString("\n")
		}
		return b.String()
	}
	return prompt
}

// GenerateMessageStream produces a complete Anthropic message and replays it as
// Anthropic SSE events in Claude's expected wire format.
func (s *ClaudeService) GenerateMessageStream(ctx context.Context, req dto.MessageRequest, onEvent func(dto.StreamEvent) bool) error {
	response, err := s.GenerateMessage(ctx, req)
	if err != nil {
		return err
	}
	return s.streamMessage(ctx, response, onEvent)
}

// streamMessage replays a finished message as Claude stream events.
func (s *ClaudeService) streamMessage(ctx context.Context, response *dto.MessageResponse, onEvent func(dto.StreamEvent) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !onEvent(dto.StreamEvent{
		Type: "message_start",
		Message: &dto.MessageResponse{
			ID:       response.ID,
			Type:     "message",
			Role:     "assistant",
			Model:    response.Model,
			Content:  []dto.ConfigContent{},
			Usage:    response.Usage,
			Canvases: response.Canvases,
		},
	}) {
		return nil
	}

	for i, content := range response.Content {
		if err := ctx.Err(); err != nil {
			return err
		}
		startEv := dto.StreamEvent{
			Type:         "content_block_start",
			Index:        i,
			ContentBlock: &dto.ConfigContent{Type: content.Type},
		}
		if content.Type == "tool_use" {
			startEv.ContentBlock.ID = content.ID
			startEv.ContentBlock.Name = content.Name
		}
		if !onEvent(startEv) {
			return nil
		}

		switch content.Type {
		case "thinking":
			for _, chunk := range common.SplitResponseIntoChunks(content.Thinking, 200) {
				if !onEvent(dto.StreamEvent{
					Type:  "content_block_delta",
					Index: i,
					DeltaField: &models.Delta{
						Type:     "thinking_delta",
						Thinking: chunk,
					},
				}) {
					return nil
				}
			}
		case "text":
			for _, chunk := range common.SplitResponseIntoChunks(content.Text, 200) {
				if !onEvent(dto.StreamEvent{
					Type:  "content_block_delta",
					Index: i,
					DeltaField: &models.Delta{
						Type: "text_delta",
						Text: chunk,
					},
				}) {
					return nil
				}
			}
		case "tool_use":
			input := content.Input
			if input == nil {
				input = map[string]interface{}{}
			}
			inputJSON, err := json.Marshal(input)
			if err != nil {
				s.log.Error("Failed to marshal tool input", zap.Error(err))
				return fmt.Errorf("failed to marshal tool input: %w", err)
			}
			if !onEvent(dto.StreamEvent{
				Type:  "content_block_delta",
				Index: i,
				DeltaField: &models.Delta{
					Type:        "input_json_delta",
					PartialJSON: string(inputJSON),
				},
			}) {
				return nil
			}
		}

		if !onEvent(dto.StreamEvent{
			Type:  "content_block_stop",
			Index: i,
		}) {
			return nil
		}
	}

	if !onEvent(dto.StreamEvent{
		Type: "message_delta",
		DeltaField: &models.Delta{
			StopReason: response.StopReason,
		},
		UsageField: &response.Usage,
	}) {
		return nil
	}

	onEvent(dto.StreamEvent{Type: "message_stop"})
	return nil
}

// parseToolBridgeOutput parses a standalone JSON tool bridge reply.
func (s *ClaudeService) parseToolBridgeOutput(req dto.MessageRequest, text string) ([]dto.ConfigContent, string) {
	text = common.StripAutoLinkedURLs(text)
	cleaned := common.StripCodeFence(text)
	if cleaned == "" {
		return nil, ""
	}

	var payload struct {
		Status    string `json:"status"`
		ToolCalls []struct {
			ID    string                 `json:"id"`
			Name  string                 `json:"name"`
			Input map[string]interface{} `json:"input"`
		} `json:"tool_calls"`
		Content string `json:"content"`
	}

	if err := json.Unmarshal([]byte(cleaned), &payload); err != nil {
		if err := json.Unmarshal([]byte(common.EscapeJSONStringControlChars(cleaned)), &payload); err != nil {
			obj := common.ExtractFirstJSONObject(text)
			if obj == "" || (json.Unmarshal([]byte(obj), &payload) != nil &&
				json.Unmarshal([]byte(common.EscapeJSONStringControlChars(obj)), &payload) != nil) {
				return nil, text
			}
		}
	}

	if payload.Status == "tool_use" && len(payload.ToolCalls) > 0 {
		uses := make([]dto.ConfigContent, 0, len(payload.ToolCalls))
		for _, tc := range payload.ToolCalls {
			id := tc.ID
			if id == "" {
				id = fmt.Sprintf("toolu_%s", uuid.NewString())
			}
			uses = append(uses, dto.ConfigContent{
				Type:  "tool_use",
				ID:    id,
				Name:  tc.Name,
				Input: tc.Input,
			})
		}
		return uses, ""
	}

	return nil, payload.Content
}
