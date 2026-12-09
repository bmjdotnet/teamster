package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/store"
)

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}

func TestSanitizeEvent_StripsAndCaps(t *testing.T) {
	ev := hook.HookEvent{SessionID: "s\x1b1", AgentType: "wor\x07ker", TeammateName: strings.Repeat("n", 200), AgentID: "a\x00b"}
	data := map[string]interface{}{
		"_agent_name": "@x\x1b]0;PWN\x07y", "_host": "h\x1bost", "_tool_tag": "\x1bREAD", "_tool_display": "do\x1b[2J it\n", "_model": "m\x9bm",
		"_bash_cmd": "go test ./...\ngo vet ./...\r\n\tmake", "_thought": "step one\nstep two\x1b[31m!", "_focus": "a\tb",
		"tool_input": map[string]interface{}{"command": "line1\nline2"},
	}
	sanitizeEvent(&ev, data)
	if ev.SessionID != "s1" || ev.AgentType != "worker" || len(ev.TeammateName) != maxEventNameLen || ev.AgentID != "ab" {
		t.Errorf("event fields: %+v", ev)
	}
	if data["_agent_name"] != "@x]0;PWNy" || data["_host"] != "host" || data["_tool_tag"] != "READ" || data["_tool_display"] != "do[2J it " || data["_model"] != "mm" {
		t.Errorf("payload fields: %v", data)
	}
	if data["_bash_cmd"] != "go test ./... go vet ./...  make" || data["_thought"] != "step one step two[31m!" || data["_focus"] != "a b" {
		t.Errorf("multi-line display text glued or mangled: %q %q %q", data["_bash_cmd"], data["_thought"], data["_focus"])
	}
	// Tool input is not touched here (multi-line commands stay intact).
	if data["tool_input"].(map[string]interface{})["command"] != "line1\nline2" {
		t.Errorf("tool_input altered")
	}
}

// A forged _agent_name with ESC bytes never becomes a roster row or a JSONL
// record with control characters.
func TestHandleEvent_ControlBytesNeverReachRosterOrJSONL(t *testing.T) {
	s := newModelCaptureTestServer(t)
	logPath := filepath.Join(t.TempDir(), "events.jsonl")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s.logFile = f
	s.cfg.LogFile = logPath
	s.bus.subscribers = make(map[uint64]chan ssePayload)

	body, _ := json.Marshal(map[string]interface{}{
		"hook_event_name": "PreToolUse", "session_id": "sess-ctl-evt", "tool_name": "Read",
		"agent_type": "wor\x1b[31mker", "_agent_name": "@esc\x1b]0;PWN3\x07evil", "_host": "ho\x1bst", "_tool_tag": "RE\x1bAD", "_tool_display": "read \x1b[2Jfile",
		"tool_input": map[string]interface{}{"file_path": "/tmp/x"},
	})
	rec := httptest.NewRecorder()
	s.handleEvent(rec, httptest.NewRequest(http.MethodPost, "/event", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}

	deadline := time.Now().Add(3 * time.Second)
	var names []string
	for time.Now().Before(deadline) {
		entries, _ := s.obsStore.ListRosterEntries(context.Background(), store.RosterFilter{SessionID: "sess-ctl-evt"})
		names = names[:0]
		for _, e := range entries {
			names = append(names, e.AgentName)
		}
		if len(names) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, n := range names {
		if hasControl(n) {
			t.Errorf("roster name with control bytes: %q", n)
		}
	}
	found := false
	for _, n := range names {
		found = found || n == "@esc]0;PWN3evil"
	}
	if !found {
		t.Errorf("sanitized forged name not registered, roster names = %q", names)
	}
	data, _ := os.ReadFile(logPath)
	if len(data) == 0 || bytes.ContainsAny(data, "\x1b\x07") || strings.Contains(string(data), `\u001b`) || strings.Contains(string(data), `\u0007`) {
		t.Errorf("events.jsonl holds control bytes or is empty: %q", data)
	}
}

// Caps count characters, like the VARCHAR columns: a 40-character non-ASCII name
// (80 bytes) survives whole, and an over-long one is cut to 64 runes.
func TestSanitizeEvent_CapsCountRunes(t *testing.T) {
	name := "@" + strings.Repeat("é", 39)
	ev := hook.HookEvent{AgentType: name, TeammateName: "@" + strings.Repeat("日", 100)}
	data := map[string]interface{}{"_agent_name": name}
	sanitizeEvent(&ev, data)
	if ev.AgentType != name || data["_agent_name"] != name {
		t.Errorf("40-character name clipped: %q / %q", ev.AgentType, data["_agent_name"])
	}
	if got := len([]rune(ev.TeammateName)); got != maxEventNameLen {
		t.Errorf("long name = %d runes, want %d", got, maxEventNameLen)
	}
}
