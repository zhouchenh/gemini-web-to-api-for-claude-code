package claude

import (
	"testing"

	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/providers"
)

func TestSessionContinuationAndDelta(t *testing.T) {
	store := newClaudeSessionStore()
	sess := store.get("uid:s1")
	m1 := models.Message{Role: "user", Content: "hello"}
	m2 := models.Message{Role: "assistant", Content: "[Call Tool: Read with ID toolu_1 and Input: {}]"}
	m3 := models.Message{Role: "user", Content: "[Tool Result for ID toolu_1]: file body"}

	fps1 := userFingerprints([]models.Message{m1})
	if sess.canContinue("gemini-4-neon", fps1) {
		t.Fatal("must not continue before first turn is recorded")
	}
	sess.record("gemini-4-neon", fps1, &providers.SessionMetadata{ConversationID: "c_123", ResponseID: "r_1", ChoiceID: "rc_1"}, 1)

	fps2 := userFingerprints([]models.Message{m1, m2, m3})
	if !sess.canContinue("gemini-4-neon", fps2) {
		t.Fatal("expected continuation on follow-up user turn")
	}
	start := sessionDeltaStart([]models.Message{m1, m2, m3}, len(sess.userFPs))
	delta := []models.Message{m1, m2, m3}[start:]
	if len(delta) != 2 || delta[1].Content != "[Tool Result for ID toolu_1]: file body" {
		t.Fatalf("unexpected delta messages: %+v", delta)
	}

	// Different opening message (history rewritten / compacted) must not continue.
	other := models.Message{Role: "user", Content: "completely new topic"}
	if sess.canContinue("gemini-4-neon", userFingerprints([]models.Message{other})) {
		t.Fatal("rewritten history must start a new Gemini chat")
	}
	sess.record("gemini-4-neon", fps2, &providers.SessionMetadata{ConversationID: "c_123", ResponseID: "r_2", ChoiceID: "rc_2"}, 2)
	if sess.canContinue("gemini-4-neon", fps2) {
		t.Fatal("same message count (no new user turn) must not continue")
	}
}
