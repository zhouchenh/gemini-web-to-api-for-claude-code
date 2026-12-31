package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"gemini-web-to-api/internal/commons/configs"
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
	openai        openAIService
	log           *zap.Logger
	autoFastRoute bool

	sessionsMu sync.Mutex
	sessions   *claudeSessionStore
}

func NewClaudeService(openaiSvc *openai.OpenAIService, cfg *configs.Config, log *zap.Logger) *ClaudeService {
	svc := &ClaudeService{
		openai:   openaiSvc,
		log:      log,
		sessions: newClaudeSessionStore(""),
	}
	if cfg != nil {
		svc.autoFastRoute = cfg.Gemini.AutoRouteSimple
	}
	return svc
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
	if plain := common.BuildPromptFromMessages(req.Messages, req.System.Text); len(plain) > maxHistoryAttachBytes {
		return fmt.Errorf("conversation payload exceeds maximum supported size; compact the conversation")
	}
	return s.openai.ValidateChatCompletion(s.toOpenAIRequest(req))
}

const (
	// Gemini Web silently drops inline prompt bodies above ~750KB on Ultra.
	// 600KB is a conservative threshold above which full-history prompts go
	// as a text attachment instead of inline prompt text.
	maxInlinePromptBytes  = 600000
	maxHistoryAttachBytes = 5000000
)

// toOpenAIRequest translates an Anthropic Messages request onto the OpenAI
// chat completions request handled by OpenAIService.
func (s *ClaudeService) toOpenAIRequest(req dto.MessageRequest) openai_dto.ChatCompletionRequest {
	if plain := common.BuildPromptFromMessages(req.Messages, req.System.Text); len(plain) > maxInlinePromptBytes && len(plain) <= maxHistoryAttachBytes {
		latest := ""
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if strings.EqualFold(req.Messages[i].Role, "user") && strings.TrimSpace(req.Messages[i].Content) != "" {
				latest = req.Messages[i].Content
				break
			}
		}
		inlineText := "Continue from the latest state in the attached `conversation_history.txt`. Treat it as the current conversation and answer the latest user request directly.\n"
		if latest != "" && len(latest) <= 16000 {
			inlineText += "\nLatest user request:\n" + latest
		} else {
			inlineText += "\nThe latest user request is at the end of `conversation_history.txt`; read it from there and answer it directly."
		}
		attMsg := []openai_dto.ChatCompletionMessage{{
			Role:    "user",
			Content: inlineText,
			Attachments: []models.Attachment{{
				Name:     "conversation_history.txt",
				MimeType: "text/plain",
				Data:     base64.StdEncoding.EncodeToString([]byte(plain)),
			}},
		}}
		out := openai_dto.ChatCompletionRequest{
			Model:     req.Model,
			Messages:  attMsg,
			Stream:    req.Stream,
			MaxTokens: max(req.MaxTokens, 0),
		}
		if req.Temperature != nil {
			out.Temperature = *req.Temperature
		}
		out.Tools, out.ToolChoiceRaw, out.ReasoningEffort = s.toolFieldsFromRequest(req)
		return out
	}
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
	out.Tools, out.ToolChoiceRaw, out.ReasoningEffort = s.toolFieldsFromRequest(req)
	return out
}

func (s *ClaudeService) toolFieldsFromRequest(req dto.MessageRequest) ([]openai_dto.ToolDefinition, json.RawMessage, string) {
	var tools []openai_dto.ToolDefinition
	effort := ""
	var choiceRaw json.RawMessage
	if req.Thinking != nil {
		switch strings.ToLower(strings.TrimSpace(req.Thinking.Type)) {
		case "enabled", "adaptive":
			if req.Thinking.BudgetTokens >= 32768 {
				effort = "high"
			} else {
				effort = "low"
			}
		case "disabled":
			effort = "low"
		}
	}

	for _, t := range req.Tools {
		tools = append(tools, openai_dto.ToolDefinition{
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
			choiceRaw = json.RawMessage(`"auto"`)
		case "any", "required":
			choiceRaw = json.RawMessage(`"required"`)
		case "none":
			choiceRaw = json.RawMessage(`"none"`)
		case "tool", "function":
			if name := strings.TrimSpace(req.ToolChoice.Name); name != "" {
				raw, _ := json.Marshal(openai_dto.ToolChoiceObject{
					Type:     "function",
					Function: openai_dto.ToolChoiceFunction{Name: name},
				})
				choiceRaw = raw
			}
		}
	}
	return tools, choiceRaw, effort
}

// applyFastRoute maps Claude Haiku names and (when enabled) small tool-free
// Neon turns onto Helium for much faster answers.
func (s *ClaudeService) applyFastRoute(req dto.MessageRequest) dto.MessageRequest {
	base := strings.ToLower(strings.TrimSpace(req.Model))
	if strings.Contains(base, "haiku") {
		req.Model = "gemini-4-helium"
		return req
	}
	if s.autoFastRoute && len(req.Tools) == 0 {
		isNeon := strings.Contains(base, "neon") || base == "gemini-deeper-analysis"
		if isNeon {
			chars := 0
			for _, m := range req.Messages {
				chars += len([]rune(m.Content))
			}
			if chars < 8000 {
				s.log.Info("Routing simple tool-free turn to fast Helium model", zap.String("requested_model", req.Model))
				req.Model = "gemini-4-helium"
			}
		}
	}
	return req
}

func (s *ClaudeService) prepareTurn(req dto.MessageRequest) (lease *sessionLease, sendReq dto.MessageRequest, meta *providers.SessionMetadata, turn int, cont bool) {
	store := s.getSessions()
	lease = store.acquire(s.conversationKey(req), req.Model, req.Messages)
	if lease.continuation {
		deltaReq := req
		deltaReq.Messages = req.Messages[lease.deltaStart:]
		deltaReq.System = dto.AnthropicSystemContent{}
		return lease, deltaReq, lease.prevMeta, lease.prevTurn, true
	}
	return lease, req, nil, 0, false
}

func (s *ClaudeService) GenerateMessage(ctx context.Context, req dto.MessageRequest) (*dto.MessageResponse, error) {
	req = s.applyFastRoute(req)
	if err := s.ValidateMessage(req); err != nil {
		return nil, err
	}

	lease, sendReq, meta, turn, isCont := s.prepareTurn(req)
	defer lease.release()

	if isCont {
		resp, err := s.generateFromOpenAIWithContinuation(ctx, sendReq, meta, turn)
		if err == nil && ctx.Err() == nil {
			lease.finish(resp.SessionMeta, req.Messages, turn+1, resp)
			cid := ""
			if resp.SessionMeta != nil {
				cid = resp.SessionMeta.ConversationID
			}
			s.log.Info("Claude message completed", zap.Bool("continuation", true), zap.String("gemini_cid", cid), zap.Int("gemini_turn", turn+1), zap.String("model", resp.Model))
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
	return buildAnthropicResponse(resp, requestedModel)
}

func buildAnthropicResponse(resp *openai_dto.ChatCompletionResponse, requestedModel string) (*dto.MessageResponse, error) {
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
// GenerateMessageStream streams text and thinking deltas live as Gemini
// produces them, then appends tool_use blocks and closes with final usage.
func (s *ClaudeService) GenerateMessageStream(ctx context.Context, req dto.MessageRequest, onEvent func(dto.StreamEvent) bool) error {
	req = s.applyFastRoute(req)
	if err := s.ValidateMessage(req); err != nil {
		return err
	}

	lease, contReq, contMeta, contTurn, isCont := s.prepareTurn(req)
	defer lease.release()

	msgID := "msg_" + uuid.NewString()
	if !onEvent(dto.StreamEvent{
		Type: "message_start",
		Message: &dto.MessageResponse{
			ID:      msgID,
			Type:    "message",
			Role:    "assistant",
			Model:   req.Model,
			Content: []dto.ConfigContent{},
			Usage:   dto.Usage{InputTokens: s.CountTokens(req), OutputTokens: 0},
		},
	}) {
		return ctx.Err()
	}

	var nextIdx, openIdx int
	curType := ""
	var streamedText, streamedThink strings.Builder

	closeCur := func() {
		if curType != "" {
			onEvent(dto.StreamEvent{Type: "content_block_stop", Index: openIdx})
			curType = ""
		}
	}
	openBlock := func(typ string, block *dto.ConfigContent) {
		if curType == typ {
			return
		}
		closeCur()
		openIdx = nextIdx
		nextIdx++
		curType = typ
		b := *block
		b.Type = typ
		onEvent(dto.StreamEvent{Type: "content_block_start", Index: openIdx, ContentBlock: &b})
	}

	onDelta := func(textDelta, thinkDelta string) {
		if thinkDelta != "" {
			openBlock("thinking", &dto.ConfigContent{Type: "thinking"})
			streamedThink.WriteString(thinkDelta)
			onEvent(dto.StreamEvent{
				Type: "content_block_delta", Index: openIdx,
				DeltaField: &models.Delta{Type: "thinking_delta", Thinking: thinkDelta},
			})
		}
		if textDelta != "" {
			openBlock("text", &dto.ConfigContent{Type: "text"})
			streamedText.WriteString(textDelta)
			onEvent(dto.StreamEvent{
				Type: "content_block_delta", Index: openIdx,
				DeltaField: &models.Delta{Type: "text_delta", Text: textDelta},
			})
		}
	}

	extractor := &bridgeStreamExtractor{}
	call := func(m dto.MessageRequest, meta *providers.SessionMetadata, turn int) (*dto.MessageResponse, error) {
		openReq := s.toOpenAIRequest(m)
		if meta != nil && meta.ConversationID != "" {
			openReq.Continuation = meta
			openReq.TurnIndex = turn
		}
		openReq.OnTextDelta = onDelta
		openReq.OnRawBridgeDelta = func(d string) {
			if clean := extractor.add(d); clean != "" {
				onDelta(clean, "")
			}
		}
		raw, err := s.openai.CreateChatCompletion(ctx, openReq)
		if err != nil {
			return nil, err
		}
		return buildAnthropicResponse(raw, m.Model)
	}

	var response *dto.MessageResponse
	usedTurn := 1
	if isCont {
		resp, err := call(contReq, contMeta, contTurn)
		if err == nil {
			response = resp
			usedTurn = contTurn + 1
		} else if ctx.Err() != nil || nextIdx > 0 {
			closeCur()
			return err
		} else {
			s.log.Warn("Streaming continuation failed before output; starting fresh chat", zap.Error(err))
		}
	}
	if response == nil {
		resp, err := call(req, nil, 0)
		if err != nil {
			closeCur()
			return err
		}
		response = resp
		usedTurn = 1
	}
	closeCur()

	lease.finish(response.SessionMeta, req.Messages, usedTurn, response)

	emitFullBlock := func(c dto.ConfigContent) {
		idx := nextIdx
		nextIdx++
		start := &dto.ConfigContent{Type: c.Type}
		if c.Type == "tool_use" {
			start.ID, start.Name = c.ID, c.Name
		}
		onEvent(dto.StreamEvent{Type: "content_block_start", Index: idx, ContentBlock: start})
		switch c.Type {
		case "thinking":
			onEvent(dto.StreamEvent{Type: "content_block_delta", Index: idx, DeltaField: &models.Delta{Type: "thinking_delta", Thinking: c.Thinking}})
		case "text":
			onEvent(dto.StreamEvent{Type: "content_block_delta", Index: idx, DeltaField: &models.Delta{Type: "text_delta", Text: c.Text}})
		case "tool_use":
			in := c.Input
			if in == nil {
				in = map[string]interface{}{}
			}
			b, _ := json.Marshal(in)
			onEvent(dto.StreamEvent{Type: "content_block_delta", Index: idx, DeltaField: &models.Delta{Type: "input_json_delta", PartialJSON: string(b)}})
		}
		onEvent(dto.StreamEvent{Type: "content_block_stop", Index: idx})
	}

	for _, c := range response.Content {
		switch c.Type {
		case "thinking":
			if streamedThink.Len() > 0 {
				continue // thinking summaries were already streamed live
			}
			if strings.TrimSpace(c.Thinking) != "" {
				emitFullBlock(c)
			}
		case "text":
			lcp := commonPrefixLen(c.Text, streamedText.String())
			rest := c.Text[lcp:]
			if rest != "" {
				emitFullBlock(dto.ConfigContent{Type: "text", Text: rest})
			}
		case "tool_use":
			emitFullBlock(c)
		}
	}
	if nextIdx == 0 {
		emitFullBlock(dto.ConfigContent{Type: "text", Text: ""})
	}

	usage := response.Usage
	onEvent(dto.StreamEvent{
		Type:       "message_delta",
		DeltaField: &models.Delta{StopReason: response.StopReason},
		UsageField: &usage,
	})
	onEvent(dto.StreamEvent{Type: "message_stop"})
	cid := ""
	if response.SessionMeta != nil {
		cid = response.SessionMeta.ConversationID
	}
	s.log.Info("Claude stream completed", zap.Bool("continuation", usedTurn > 1), zap.String("gemini_cid", cid), zap.Int("gemini_turn", usedTurn), zap.String("model", response.Model))
	return nil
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
