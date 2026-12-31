package claude

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/claude/dto"
	"gemini-web-to-api/internal/modules/providers"
)

const (
	sessionIdleTTL    = 4 * time.Hour
	maxBranchesPerKey = 64
	maxStoredSessions = 2000
)

// claudeSession is one branch of a conversation mapped to a Gemini Web chat
// (cid/rid/rcid). Multiple branches can share one client session key when
// parallel agents share metadata.user_id; each branch holds its own Gemini chat.
type claudeSession struct {
	key         string
	model       string
	meta        *providers.SessionMetadata
	turn        int
	userFPs     []string
	lastReplyFP string
	updatedAt   time.Time
	inUse       bool
}

type claudeSessionStore struct {
	mu          sync.Mutex
	sessions    map[string][]*claudeSession
	persistPath string
}

type sessionLease struct {
	branch       *claudeSession
	store        *claudeSessionStore
	prevMeta     *providers.SessionMetadata
	prevTurn     int
	deltaStart   int
	continuation bool
	once         sync.Once
}

type chatSessionInfo struct {
	Key       string `json:"key"`
	Model     string `json:"model"`
	GeminiCID string `json:"gemini_cid,omitempty"`
	Turn      int    `json:"turn"`
	InUse     bool   `json:"in_use"`
	UserTurns int    `json:"user_turns"`
	UpdatedAt string `json:"updated_at"`
}

func newClaudeSessionStore(persistPath string) *claudeSessionStore {
	if persistPath == "" {
		persistPath = os.Getenv("CLAUDE_SESSIONS_FILE")
		if persistPath == "" {
			persistPath = filepath.Join(".cookies", "claude-sessions.json")
		}
	}
	st := &claudeSessionStore{
		sessions:    make(map[string][]*claudeSession),
		persistPath: persistPath,
	}
	st.load()
	return st
}

type persistedSession struct {
	Key         string                     `json:"key"`
	Model       string                     `json:"model"`
	Meta        *providers.SessionMetadata `json:"meta"`
	Turn        int                        `json:"turn"`
	UserFPs     []string                   `json:"user_fps"`
	LastReplyFP string                     `json:"last_reply_fp"`
	UpdatedAt   time.Time                  `json:"updated_at"`
}

func (st *claudeSessionStore) load() {
	data, err := os.ReadFile(st.persistPath)
	if err != nil {
		return
	}
	var list []persistedSession
	if json.Unmarshal(data, &list) != nil {
		return
	}
	now := time.Now()
	for _, p := range list {
		if now.Sub(p.UpdatedAt) > sessionIdleTTL || p.Meta == nil || p.Meta.ConversationID == "" {
			continue
		}
		st.sessions[p.Key] = append(st.sessions[p.Key], &claudeSession{
			key: p.Key, model: p.Model, meta: p.Meta, turn: p.Turn,
			userFPs: p.UserFPs, lastReplyFP: p.LastReplyFP, updatedAt: p.UpdatedAt,
		})
	}
}

// persist serializes active branches and atomically writes the state file.
func (st *claudeSessionStore) persist(list []persistedSession) {
	if len(list) > maxStoredSessions {
		list = list[len(list)-maxStoredSessions:]
	}
	data, err := json.Marshal(list)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(st.persistPath), 0o700); err != nil {
		return
	}
	tmp := st.persistPath + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, st.persistPath)
	}
}

// acquire leases an idle branch for this request, or creates a fresh branch
// when no existing branch's conversation history matches. Only the lease
// holder uses the branch until finish/release is called, so distinct chats run
// concurrently without global serialization.
func (st *claudeSessionStore) acquire(key, model string, msgs []models.Message) *sessionLease {
	userFPs := userFingerprints(msgs)
	st.mu.Lock()
	defer st.mu.Unlock()

	st.evictExpiredLocked(time.Now())
	branches := st.sessions[key]
	var best *claudeSession
	for _, b := range branches {
		if b.inUse || b.model != model || b.meta == nil || b.meta.ConversationID == "" {
			continue
		}
		if !branchMatches(b, msgs, userFPs) {
			continue
		}
		if best == nil || len(b.userFPs) > len(best.userFPs) {
			best = b
		}
	}
	if best != nil {
		best.inUse = true
		start := sessionDeltaStart(msgs, len(best.userFPs))
		metaCopy := *best.meta
		return &sessionLease{
			branch: best, store: st, prevMeta: &metaCopy, prevTurn: best.turn,
			deltaStart: start, continuation: true,
		}
	}

	// Bound branches per key to keep memory flat.
	if len(branches) >= maxBranchesPerKey {
		// Drop the least recently updated idle branch.
		oldestIdx := -1
		var oldest time.Time
		for i, b := range branches {
			if !b.inUse && (oldestIdx == -1 || b.updatedAt.Before(oldest)) {
				oldestIdx, oldest = i, b.updatedAt
			}
		}
		if oldestIdx >= 0 {
			branches = append(branches[:oldestIdx], branches[oldestIdx+1:]...)
		}
	}
	b := &claudeSession{key: key, model: model, inUse: true, updatedAt: time.Now()}
	st.sessions[key] = append(branches, b)
	return &sessionLease{branch: b, store: st, deltaStart: 0, continuation: false}
}

func (l *sessionLease) finish(meta *providers.SessionMetadata, msgs []models.Message, nextTurn int, resp *dto.MessageResponse) {
	l.once.Do(func() {
		l.store.release(l.branch, meta, userFingerprints(msgs), nextTurn, assistantReplyFP(resp))
	})
}

func (l *sessionLease) release() {
	l.once.Do(func() {
		st := l.store
		st.mu.Lock()
		l.branch.inUse = false
		l.branch.updatedAt = time.Now()
		list := st.persistListLocked()
		st.mu.Unlock()
		st.persist(list)
	})
}

func (st *claudeSessionStore) release(b *claudeSession, meta *providers.SessionMetadata, fps []string, nextTurn int, replyFP string) {
	st.mu.Lock()
	if meta != nil && meta.ConversationID != "" {
		b.meta = meta
	}
	if len(fps) > 0 {
		b.userFPs = append([]string(nil), fps...)
	}
	if nextTurn > b.turn {
		b.turn = nextTurn
	}
	if replyFP != "" {
		b.lastReplyFP = replyFP
	}
	b.updatedAt = time.Now()
	b.inUse = false
	list := st.persistListLocked()
	st.mu.Unlock()
	st.persist(list)
}

func (st *claudeSessionStore) evictExpiredLocked(now time.Time) {
	for k, branches := range st.sessions {
		kept := branches[:0]
		for _, b := range branches {
			if b.inUse || now.Sub(b.updatedAt) <= sessionIdleTTL {
				kept = append(kept, b)
			}
		}
		if len(kept) == 0 {
			delete(st.sessions, k)
		} else {
			st.sessions[k] = kept
		}
	}
}

func (st *claudeSessionStore) persistListLocked() []persistedSession {
	var out []persistedSession
	for _, branches := range st.sessions {
		for _, b := range branches {
			if b.meta == nil || b.meta.ConversationID == "" || b.inUse {
				continue
			}
			out = append(out, persistedSession{
				Key: b.key, Model: b.model, Meta: b.meta, Turn: b.turn,
				UserFPs: b.userFPs, LastReplyFP: b.lastReplyFP, UpdatedAt: b.updatedAt,
			})
		}
	}
	return out
}

func (st *claudeSessionStore) list() []chatSessionInfo {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := []chatSessionInfo{}
	for _, branches := range st.sessions {
		for _, b := range branches {
			info := chatSessionInfo{
				Key: b.key, Model: b.model, Turn: b.turn, InUse: b.inUse,
				UserTurns: len(b.userFPs), UpdatedAt: b.updatedAt.Format(time.RFC3339),
			}
			if b.meta != nil {
				info.GeminiCID = b.meta.ConversationID
			}
			out = append(out, info)
		}
	}
	return out
}

// branchMatches verifies that msgs is a strict extension of the branch's prior
// user turns AND that the assistant turns in between are the ones this branch
// produced. Parallel subagents sharing metadata.user_id with different work
// will not hijack each other's Gemini chat.
func branchMatches(b *claudeSession, msgs []models.Message, fps []string) bool {
	if len(fps) <= len(b.userFPs) {
		return false
	}
	for i, fp := range b.userFPs {
		if fps[i] != fp {
			return false
		}
	}
	start := sessionDeltaStart(msgs, len(b.userFPs))
	// Messages from start up to the first new user message are the prior
	// assistant reply(ies); find the next user message.
	end := start
	for end < len(msgs) && !strings.EqualFold(msgs[end].Role, "user") {
		end++
	}
	historyFP := assistantMessagesFP(msgs[start:end])
	return historyFP == b.lastReplyFP
}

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

func messageFingerprintText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

func messageFingerprint(m models.Message) string {
	return messageFingerprintText(fmt.Sprintf("%s\x00%d\x00%s", strings.ToLower(m.Role), len(m.Attachments), m.Content))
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

func assistantMessagesFP(msgs []models.Message) string {
	var parts []string
	for _, m := range msgs {
		if strings.EqualFold(m.Role, "assistant") || strings.EqualFold(m.Role, "model") {
			parts = append(parts, m.Content)
		}
	}
	return messageFingerprintText("assistant\x00" + strings.Join(parts, "\n"))
}

// assistantReplyFP builds the same text representation models.Message builds
// for an assistant turn containing text and tool_use blocks (thinking blocks
// are omitted by both sides).
func assistantReplyFP(resp *dto.MessageResponse) string {
	if resp == nil {
		return ""
	}
	var parts []string
	for _, c := range resp.Content {
		switch c.Type {
		case "text":
			if strings.TrimSpace(c.Text) != "" {
				parts = append(parts, c.Text)
			}
		case "tool_use":
			b, _ := json.Marshal(c.Input)
			parts = append(parts, fmt.Sprintf("[Call Tool: %s with ID %s and Input: %s]", c.Name, c.ID, string(b)))
		}
	}
	return messageFingerprintText("assistant\x00" + strings.Join(parts, "\n"))
}

func (s *ClaudeService) conversationKey(req dto.MessageRequest) string {
	if cid, ok := req.Metadata["conversation_id"].(string); ok && strings.TrimSpace(cid) != "" {
		return "conv:" + strings.TrimSpace(cid)
	}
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
