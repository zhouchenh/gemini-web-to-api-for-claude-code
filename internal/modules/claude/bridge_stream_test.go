package claude

import "testing"

func TestBridgeStreamExtractorContentOnly(t *testing.T) {
	b := &bridgeStreamExtractor{}
	chunks := []string{
		"```json\n{\"con",
		"tent\": \"Hello",
		" world\\n",
		"next \\u0041",
		"\"}\n```",
	}
	var out string
	for _, c := range chunks {
		out += b.add(c)
	}
	if out != "Hello world\nnext A" {
		t.Fatalf("extracted = %q, want %q", out, "Hello world\nnext A")
	}

	// tool_calls envelope must never emit text.
	tb := &bridgeStreamExtractor{}
	if got := tb.add(`{"tool_calls":[{"name":"Read","arguments":{"file_path":"x`); got != "" {
		t.Fatalf("tool_calls envelope leaked text: %q", got)
	}
}

func TestBridgeStreamDoesNotSplitSurrogateOrUTF8(t *testing.T) {
	b := &bridgeStreamExtractor{}
	var out string
	for _, c := range []string{`{"content":"emoji \uD83D`, `\uDE00`, ` done"}`} {
		out += b.add(c)
	}
	if out != "emoji 😀 done" {
		t.Fatalf("surrogate handling got %q", out)
	}
}
