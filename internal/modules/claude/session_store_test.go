package claude

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/claude/dto"
	openai_dto "gemini-web-to-api/internal/modules/openai/dto"
	"gemini-web-to-api/internal/modules/providers"

	"go.uber.org/zap"
)

func TestSessionStoreBranchesAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store := newClaudeSessionStore(path)

	m1 := models.Message{Role: "user", Content: "topic A"}
	l1 := store.acquire("uid:u1", "gemini-4-neon", []models.Message{m1})
	if l1.continuation {
		t.Fatal("first turn must not continue")
	}
	r1 := &dto.MessageResponse{Content: []dto.ConfigContent{{Type: "text", Text: "reply A1"}}}
	l1.finish(&providers.SessionMetadata{ConversationID: "c_A", ResponseID: "r_A1", ChoiceID: "rc_A1"}, []models.Message{m1}, 1, r1)

	// Same user_id, different assistant reply -> separate branch (parallel agent).
	lDiff := store.acquire("uid:u1", "gemini-4-neon", []models.Message{
		m1,
		{Role: "assistant", Content: "some other agent's reply"},
		{Role: "user", Content: "topic B"},
	})
	if lDiff.continuation {
		t.Fatal("branch with different assistant reply must not hijack branch A")
	}
	lDiff.release()

	// Matching branch continues branch A with delta messages only.
	l2 := store.acquire("uid:u1", "gemini-4-neon", []models.Message{
		m1, {Role: "assistant", Content: "reply A1"}, {Role: "user", Content: "follow up"},
	})
	if !l2.continuation || l2.prevMeta.ConversationID != "c_A" {
		t.Fatalf("expected continuation on c_A, got %+v", l2)
	}
	l2.release()

	// Persisted sessions reload with their Gemini conversation IDs.
	reloaded := newClaudeSessionStore(path)
	l3 := reloaded.acquire("uid:u1", "gemini-4-neon", []models.Message{
		m1, {Role: "assistant", Content: "reply A1"}, {Role: "user", Content: "another turn"},
	})
	if !l3.continuation || l3.prevMeta.ConversationID != "c_A" {
		t.Fatalf("persisted session not resumed: %+v", l3)
	}
	l3.release()
}

type parallelFakeOpenAI struct {
	mu          sync.Mutex
	nextID      int
	active      int32
	maxActive   int32
	cidByPrompt map[string]string
}

func (f *parallelFakeOpenAI) ListModels() []providers.ModelInfo { return nil }
func (f *parallelFakeOpenAI) ResolveModel(model string) (providers.ModelInfo, error) {
	return providers.ModelInfo{ID: model}, nil
}
func (f *parallelFakeOpenAI) ValidateChatCompletion(req openai_dto.ChatCompletionRequest) error {
	return nil
}
func (f *parallelFakeOpenAI) CreateChatCompletion(ctx context.Context, req openai_dto.ChatCompletionRequest) (*openai_dto.ChatCompletionResponse, error) {
	cur := atomic.AddInt32(&f.active, 1)
	for {
		m := atomic.LoadInt32(&f.maxActive)
		if cur <= m || atomic.CompareAndSwapInt32(&f.maxActive, m, cur) {
			break
		}
	}
	time.Sleep(40 * time.Millisecond)
	atomic.AddInt32(&f.active, -1)

	f.mu.Lock()
	f.nextID++
	n := f.nextID
	f.mu.Unlock()

	cid := ""
	if req.Continuation != nil {
		cid = req.Continuation.ConversationID
	} else {
		cid = fmt.Sprintf("c_parallel_%d", n)
	}
	return &openai_dto.ChatCompletionResponse{
		Model: "gemini-4-neon",
		Choices: []openai_dto.Choice{{
			Message:      openai_dto.ChatCompletionResponseMessage{Content: fmt.Sprintf("answer-%s", cid)},
			FinishReason: "stop",
		}},
		SessionMeta: &providers.SessionMetadata{ConversationID: cid, ResponseID: fmt.Sprintf("r_%d", n), ChoiceID: "rc"},
	}, nil
}

func TestParallelMultiAgentIsolationAndConcurrency(t *testing.T) {
	fake := &parallelFakeOpenAI{}
	svc := &ClaudeService{
		openai:   fake,
		log:      zap.NewNop(),
		sessions: newClaudeSessionStore(filepath.Join(t.TempDir(), "sessions.json")),
	}

	const agents = 8
	var wg sync.WaitGroup
	results := make([][]string, agents)
	for i := 0; i < agents; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// All agents intentionally share the same user_id (like Claude Code subagents).
			meta := map[string]interface{}{"user_id": "shared-agent-pool-id"}
			prompt0 := fmt.Sprintf("secret-%d", i)
			hist := []models.Message{{Role: "user", Content: prompt0}}
			out := make([]string, 0, 3)
			for turn := 0; turn < 3; turn++ {
				resp, err := svc.GenerateMessage(context.Background(), dto.MessageRequest{
					Model: "gemini-4-neon", Messages: hist, Metadata: meta,
				})
				if err != nil {
					t.Errorf("agent %d turn %d err: %v", i, turn, err)
					return
				}
				out = append(out, resp.Content[len(resp.Content)-1].Text)
				hist = append(hist,
					models.Message{Role: "assistant", Content: resp.Content[len(resp.Content)-1].Text},
					models.Message{Role: "user", Content: fmt.Sprintf("next-%d-%d", i, turn)},
				)
			}
			results[i] = out
		}(i)
	}
	wg.Wait()

	seen := map[string]bool{}
	for i, out := range results {
		if len(out) != 3 {
			t.Fatalf("agent %d incomplete results: %v", i, out)
		}
		cid := out[0][len("answer-"):]
		for _, s := range out {
			if s != "answer-"+cid {
				t.Fatalf("agent %d mixed conversation IDs across turns: %v", i, out)
			}
		}
		if seen[cid] {
			t.Fatalf("two parallel agents shared Gemini chat %s: %v", cid, out)
		}
		seen[cid] = true
	}
	if atomic.LoadInt32(&fake.maxActive) < 4 {
		t.Fatalf("expected concurrent upstream execution, max active = %d", fake.maxActive)
	}
}
