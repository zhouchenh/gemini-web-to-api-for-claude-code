package claude

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

const maxErrorRecords = 1000

type localErrorRecord struct {
	ErrorID     string `json:"error_id"`
	Time        string `json:"time"`
	HTTPStatus  int    `json:"http_status"`
	ErrorType   string `json:"error_type"`
	Model       string `json:"model,omitempty"`
	InternalMsg string `json:"internal_error"`
}

// boundedErrorStore keeps recent errors in RAM only (zero extra disk writes).
type boundedErrorStore struct {
	mu    sync.RWMutex
	byID  map[string]localErrorRecord
	order []string
}

var sharedErrorStore = &boundedErrorStore{byID: make(map[string]localErrorRecord)}

func (s *boundedErrorStore) add(rec localErrorRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[rec.ErrorID]; !exists {
		s.order = append(s.order, rec.ErrorID)
	}
	s.byID[rec.ErrorID] = rec
	if len(s.order) > maxErrorRecords {
		drop := s.order[0]
		s.order = s.order[1:]
		delete(s.byID, drop)
	}
}

func (s *boundedErrorStore) get(id string) (localErrorRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.byID[id]
	return rec, ok
}

func (s *boundedErrorStore) recent(limit int) []localErrorRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.order) {
		limit = len(s.order)
	}
	out := make([]localErrorRecord, 0, limit)
	for i := len(s.order) - limit; i < len(s.order); i++ {
		out = append(out, s.byID[s.order[i]])
	}
	return out
}

func newErrorID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "err_" + hex.EncodeToString([]byte(time.Now().Format("150405.000"))[:12])
	}
	return "err_" + hex.EncodeToString(b[:])
}

func recordInternalError(h *ClaudeController, status int, errType, model string, err error) string {
	id := newErrorID()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	sharedErrorStore.add(localErrorRecord{
		ErrorID:     id,
		Time:        time.Now().Format(time.RFC3339Nano),
		HTTPStatus:  status,
		ErrorType:   errType,
		Model:       model,
		InternalMsg: msg,
	})
	h.log.Error("Request failed (see local error store)",
		zap.String("error_id", id),
		zap.Int("http_status", status),
		zap.String("model", model),
		zap.String("internal_error", msg),
	)
	return id
}

func (h *ClaudeController) failJSON(c fiber.Ctx, status int, errType, model string, err error) error {
	id := recordInternalError(h, status, errType, model, err)
	return c.Status(status).JSON(fiber.Map{
		"type": "error",
		"error": fiber.Map{
			"type":    errType,
			"message": "Request failed. Reference error ID: " + id,
		},
	})
}

// HandleGetError returns the locally stored internal error detail for one ID.
func (h *ClaudeController) HandleGetError(c fiber.Ctx) error {
	id := c.Params("error_id")
	rec, ok := sharedErrorStore.get(id)
	if !ok {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"type":  "error",
			"error": fiber.Map{"type": "not_found_error", "message": "Error record not found (may have been evicted or server restarted)"},
		})
	}
	return c.JSON(rec)
}

// HandleListErrors returns the most recent locally stored errors (default 50).
func (h *ClaudeController) HandleListErrors(c fiber.Ctx) error {
	limit := 50
	if q := c.Query("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			limit = n
		}
	}
	return c.JSON(fiber.Map{"data": sharedErrorStore.recent(limit)})
}
