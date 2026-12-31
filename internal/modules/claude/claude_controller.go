package claude

import (
	"bufio"
	"context"
	"errors"
	"time"

	common "gemini-web-to-api/internal/commons/utils"
	"gemini-web-to-api/internal/modules/claude/dto"
	"gemini-web-to-api/internal/modules/providers"
	"gemini-web-to-api/internal/server"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

type ClaudeController struct {
	service *ClaudeService
	log     *zap.Logger
}

func NewClaudeController(service *ClaudeService, log *zap.Logger) *ClaudeController {
	return &ClaudeController{
		service: service,
		log:     log,
	}
}

// SetLogger sets the logger for this handler
func (h *ClaudeController) SetLogger(log *zap.Logger) {
	h.log = log
}

// HandleModels returns a list of Claude models
// @Summary List Claude Models
// @Description Returns a list of available Claude models
// @Tags Claude
// @Accept json
// @Produce json
// @Success 200 {object} map[string]interface{}
// @Router /claude/v1/models [get]
func (h *ClaudeController) HandleModels(c fiber.Ctx) error {
	models := h.service.ListModels()
	data := []fiber.Map{}
	for _, m := range models {
		data = append(data, fiber.Map{
			"id":           m.ID,
			"type":         "model",
			"created_at":   m.Created,
			"display_name": m.DisplayName,
		})
	}
	return c.JSON(fiber.Map{
		"data": data,
	})
}

// HandleModelByID returns a specific Claude model by ID
// @Summary Get Claude Model
// @Description Get details of a specific Claude model
// @Tags Claude
// @Accept json
// @Produce json
// @Param model_id path string true "Model ID"
// @Success 200 {object} map[string]interface{}
// @Router /claude/v1/models/{model_id} [get]
func (h *ClaudeController) HandleModelByID(c fiber.Ctx) error {
	modelID := c.Params("model_id")
	model, err := h.service.ResolveModel(modelID)
	if err != nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"type": "error", "error": fiber.Map{"type": "not_found_error", "message": err.Error()},
		})
	}
	return c.JSON(fiber.Map{
		"id":           model.ID,
		"type":         "model",
		"created_at":   model.Created,
		"display_name": model.DisplayName,
	})
}

// HandleMessages handles the main chat endpoint
// @Summary Send Message (Claude)
// @Description Sends a message to the Claude model. Supports both standard JSON response and streaming (SSE) response.
// @Tags Claude
// @Accept json
// @Produce json
// @Produce text/event-stream
// @Param request body dto.MessageRequest true "Message Request"
// @Success 200 {object} dto.MessageResponse
// @Success 200 {string} string "SSE stream of dto.StreamEvent JSON objects"
// @Failure 400 {object} map[string]interface{}
// @Failure 500 {object} map[string]interface{}
// @Router /claude/v1/messages [post]
func (h *ClaudeController) HandleMessages(c fiber.Ctx) error {
	var req dto.MessageRequest
	if err := c.Bind().Body(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"type":  "error",
			"error": fiber.Map{"type": "invalid_request_error", "message": "Invalid JSON body"},
		})
	}
	if req.Metadata == nil {
		req.Metadata = map[string]interface{}{}
	}
	if cid := c.Get("X-Conversation-Id"); cid != "" {
		if _, exists := req.Metadata["conversation_id"]; !exists {
			req.Metadata["conversation_id"] = cid
		}
	}
	if _, exists := req.Metadata["user_id"]; !exists {
		if sid := c.Get("X-Claude-Code-Session-Id"); sid != "" {
			req.Metadata["user_id"] = "claude-session:" + sid
		} else if sid := c.Get("X-Session-Id"); sid != "" {
			req.Metadata["user_id"] = "session:" + sid
		}
	}
	if err := h.service.ValidateMessage(req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"type": "error", "error": fiber.Map{"type": "invalid_request_error", "message": err.Error()},
		})
	}

	if req.Stream {
		c.Set("Content-Type", "text/event-stream")
		c.Set("Cache-Control", "no-cache")
		c.Set("Connection", "keep-alive")
		c.Set("X-Accel-Buffering", "no")

		server.SetBodyStreamWriter(c, func(w *bufio.Writer) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			err := h.service.GenerateMessageStream(ctx, req, func(ev dto.StreamEvent) bool {
				return common.SendSSEChunk(w, h.log, ev.Type, ev) == nil
			})
			if err != nil {
				h.log.Error("GenerateMessageStream failed", zap.Error(err), zap.String("model", req.Model))
				errEv := dto.StreamEvent{
					Type: "error",
					Error: &dto.Error{
						Type:    "api_error",
						Message: err.Error(),
					},
				}
				_ = common.SendSSEChunk(w, h.log, "error", errEv)
			}
		})

		return nil
	}

	// Non-streaming mode; cancel upstream work if the client disconnects.
	ctx, cancel := context.WithTimeout(c.Context(), 5*time.Minute)
	defer cancel()

	response, err := h.service.GenerateMessage(ctx, req)
	if err != nil {
		h.log.Error("GenerateMessage failed", zap.Error(err), zap.String("model", req.Model))
		var modelErr *providers.ModelSelectionError
		if errors.As(err, &modelErr) {
			status := fiber.StatusBadRequest
			if modelErr.Unavailable {
				status = fiber.StatusServiceUnavailable
			}
			return c.Status(status).JSON(fiber.Map{
				"type":  "error",
				"error": fiber.Map{"type": "invalid_request_error", "message": modelErr.Error()},
			})
		}
		var permErr *providers.UpstreamPermissionError
		if errors.As(err, &permErr) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
				"type":  "error",
				"error": fiber.Map{"type": "permission_error", "message": permErr.Error()},
			})
		}
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"type":  "error",
			"error": fiber.Map{"type": "api_error", "message": err.Error()},
		})
	}

	return c.JSON(response)
}

// HandleCountTokens handles token counting
// @Summary Count Tokens (Claude)
// @Description Estimates the number of tokens for a request
// @Tags Claude
// @Accept json
// @Produce json
// @Param request body dto.MessageRequest true "Message Request"
// @Success 200 {object} map[string]interface{}
// @Router /claude/v1/messages/count_tokens [post]
func (h *ClaudeController) HandleCountTokens(c fiber.Ctx) error {
	var req dto.MessageRequest
	if err := c.Bind().Body(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"type":  "error",
			"error": fiber.Map{"type": "invalid_request_error", "message": "Invalid JSON body"},
		})
	}

	return c.JSON(fiber.Map{
		"input_tokens": h.service.CountTokens(req),
	})
}

// HandleListChats returns active multi-chat sessions mapped to Gemini chat IDs.
func (h *ClaudeController) HandleListChats(c fiber.Ctx) error {
	return c.JSON(fiber.Map{"data": h.service.ListChats()})
}

// Register registers the Claude routes onto the provided group
func (c *ClaudeController) Register(group fiber.Router) {
	group.Get("/models", c.HandleModels)
	group.Get("/models/:model_id", c.HandleModelByID)
	group.Get("/chats", c.HandleListChats)
	group.Post("/messages", c.HandleMessages)
	group.Post("/messages/count_tokens", c.HandleCountTokens)
}
