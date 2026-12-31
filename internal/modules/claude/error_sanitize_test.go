package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func TestErrorRingBufferLookupAndNoDiskWrites(t *testing.T) {
	workDir := t.TempDir()
	prevWd, _ := os.Getwd()
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(prevWd)

	app := fiber.New()
	ctrl := &ClaudeController{log: zap.NewNop()}
	secretInternal := errors.New("processSession status 7: The caller does not have permission (Google Gemini Web upstream detail)")

	app.Post("/fail", func(c fiber.Ctx) error {
		return ctrl.failJSON(c, 500, "api_error", "model-x", secretInternal)
	})
	app.Get("/errors/:error_id", ctrl.HandleGetError)
	ctrl.Register(app.Group("/claude/v1"))

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/fail", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	lower := strings.ToLower(body)

	for _, forbidden := range []string{"google", "gemini", "web", "processSession", "permission", "caller does not have"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("client error body leaked %q: %s", forbidden, body)
		}
	}

	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	id := strings.TrimPrefix(parsed.Error.Message, "Request failed. Reference error ID: ")
	if id == parsed.Error.Message || !strings.HasPrefix(id, "err_") {
		t.Fatalf("unexpected message: %s", parsed.Error.Message)
	}

	// In-memory lookup via local endpoint returns full internal error by ID.
	lookup, err := app.Test(httptest.NewRequest(http.MethodGet, "/claude/v1/errors/"+id, nil))
	if err != nil {
		t.Fatal(err)
	}
	lookupRaw, _ := io.ReadAll(lookup.Body)
	lookup.Body.Close()
	if lookup.StatusCode != http.StatusOK || !strings.Contains(string(lookupRaw), secretInternal.Error()) {
		t.Fatalf("lookup by error ID failed: %d %s", lookup.StatusCode, lookupRaw)
	}

	// No error_records.jsonl (or any file) created in working directory.
	entries, err := os.ReadDir(workDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected zero disk files written on error, found: %v (err=%v)", entries, err)
	}
}

func TestBoundedErrorStoreEvictsOldest(t *testing.T) {
	st := &boundedErrorStore{byID: make(map[string]localErrorRecord)}
	for i := 0; i < maxErrorRecords+50; i++ {
		st.add(localErrorRecord{ErrorID: fmt.Sprintf("err_%d", i), InternalMsg: "x"})
	}
	if len(st.byID) != maxErrorRecords || len(st.order) != maxErrorRecords {
		t.Fatalf("store size = %d, want cap %d", len(st.byID), maxErrorRecords)
	}
	if _, ok := st.get("err_0"); ok {
		t.Fatal("oldest record should have been evicted")
	}
	if _, ok := st.get(fmt.Sprintf("err_%d", maxErrorRecords+49)); !ok {
		t.Fatal("newest record should be present")
	}
}
