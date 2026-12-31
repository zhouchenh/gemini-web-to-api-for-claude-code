package claude

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/claude/dto"
	"gemini-web-to-api/internal/modules/providers"
)

type claudeSession struct {
	mu      sync.Mutex
	model   string
	meta    *providers.SessionMetadata
	turn    int
	userFPs []string
}

type claudeSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*claudeSession
}

func newClaudeSessionStore() *claudeSessionStore {
	return &claudeSessionStore{sessions: make(map[string]*claudeSession)}
}

func (st *claudeSessionStore) get(key string) *claudeSession {
	st.mu.Lock()
	defer st.mu.Unlock()
	if s, ok := st.sessions[key]; ok {
		return s
	}
	s := &claudeSession{}
	st.sessions[key] = s
	return s
}

func (s *claudeSession) canContinue(model string, fps []string) bool {
	if s.meta == nil || s.meta.ConversationID == "" || s.model != model || len(fps) <= len(s.userFPs) {
		return false
	}
	for i, fp := range s.userFPs {
		if fps[i] != fp {
			return false
		}
	}
	return true
}

func (s *claudeSession) record(model string, fps []string, meta *providers.SessionMetadata, nextTurn int) {
	if meta == nil || meta.ConversationID == "" {
		// Keep prior continuation handle if the response omitted IDs.
		if s.meta == nil {
			return
		}
	} else {
		if s.meta == nil || nextTurn <= 1 || s.meta.ConversationID != meta.ConversationID {
			s.meta = meta
		} else {
			merged := *s.meta
			if meta.ResponseID != "" {
				merged.ResponseID = meta.ResponseID
			}
			if meta.ChoiceID != "" {
				merged.ChoiceID = meta.ChoiceID
			}
			if meta.Extra != nil {
				merged.Extra = meta.Extra
			}
			s.meta = &merged
		}
	}
	s.model = model
	s.userFPs = append([]string(nil), fps...)
	s.turn = nextTurn
}

func (s *ClaudeService) conversationKey(req dto.MessageRequest) string {
	if uid, ok := req.Metadata["user_id"].(string); ok && strings.TrimSpace(uid) != "" {
		return "uid:" + strings.TrimSpace(uid)
	}
	for _, m := range req.Messages {
		if strings.EqualFold(m.Role, "user") {
			return "first:" + req.Model + ":" + messageFingerprint(m)
		}
	}
	return "model:" + req.Model
}

func messageFingerprint(m models.Message) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", strings.ToLower(m.Role), len(m.Attachments), m.Content)))
	return hex.EncodeToString(sum[:12])
}

func userFingerprints(msgs []models.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if strings.EqualFold(m.Role, "user") {
			out = append(out, messageFingerprint(m))
		}
	}
	return out
}

// sessionDeltaStart returns the index of the first message after the previously
// sent last user message, so only new turns are sent to Gemini.
func sessionDeltaStart(msgs []models.Message, prevUserCount int) int {
	cnt := 0
	for i, m := range msgs {
		if strings.EqualFold(m.Role, "user") {
			cnt++
			if cnt == prevUserCount {
				return i + 1
			}
		}
	}
	return len(msgs)
}
