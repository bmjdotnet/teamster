package mailbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoSessionFileFallback: a call that names no session is refused, even
// with ~/.claude/current-session-id present. That file names whichever session
// on the host wrote it last, so reading it would scope this caller's mail to
// another session's assembly.
func TestNoSessionFileFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "current-session-id"), []byte("sess-other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newStore(t)
	raw, _ := json.Marshal(map[string]interface{}{
		"name":      "mailbox_depth",
		"arguments": map[string]interface{}{},
		"_meta":     map[string]interface{}{"claudecode/toolUseId": "toolu_1"},
	})
	for name, handle := range map[string]func(json.RawMessage) (Result, *CallError){
		"stdio": func(r json.RawMessage) (Result, *CallError) { return HandleToolCall(s, r) },
		"http":  func(r json.RawMessage) (Result, *CallError) { return HandleToolCallHTTP(s, r) },
	} {
		_, ce := handle(raw)
		if ce == nil || !strings.Contains(ce.Message, "cannot determine caller session") {
			t.Fatalf("%s: got %v, want a refusal for want of a session", name, ce)
		}
	}
}
