package hook

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/redact"
)

type stopBlockFixture struct {
	StopBlock []struct{ Name, Reason, Want string } `json:"stop_block"`
	Redact    []struct{ Name, In, Want string }     `json:"redact"`
}

func loadStopBlockFixture(t *testing.T) stopBlockFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/stop_block_parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var f stopBlockFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.StopBlock) == 0 || len(f.Redact) == 0 {
		t.Fatal("empty fixture")
	}
	return f
}

func TestStopBlockOutputParity(t *testing.T) {
	for _, c := range loadStopBlockFixture(t).StopBlock {
		if got := stopBlockOutput(c.Reason); got != c.Want {
			t.Errorf("%s:\n got %s\nwant %s", c.Name, got, c.Want)
		}
	}
}

func TestRedactParity_MessagingKeys(t *testing.T) {
	for _, c := range loadStopBlockFixture(t).Redact {
		if got := redact.Redact(c.In); got != c.Want {
			t.Errorf("%s:\n got %q\nwant %q", c.Name, got, c.Want)
		}
	}
}

func hookdReplying(t *testing.T, body string, posted *map[string]interface{}) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if posted != nil {
			_ = json.NewDecoder(r.Body).Decode(posted)
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func runStop(t *testing.T, hookdBody string) string {
	t.Helper()
	url := hookdReplying(t, hookdBody, nil)
	ev := HookEvent{HookEventName: "Stop", SessionID: "stopsess0001"}
	return ProcessEvent(ev, map[string]interface{}{"hook_event_name": "Stop", "session_id": "stopsess0001"}, url, t.TempDir(), false)
}

func TestStop_BlockDecisionPrintsExactStdout(t *testing.T) {
	reason := `mailbox: 3 item(s) waiting — call mailbox_checkin(agent="store")`
	got := runStop(t, `{"status":"ok","decision":"block","reason":`+mustJSON(reason)+`}`)
	if want := stopBlockOutput(reason); got != want || !strings.HasPrefix(got, `{"decision":"block","reason":`) {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestStop_NoDecisionPrintsNothing(t *testing.T) {
	for _, body := range []string{
		`{"status":"ok"}`,
		`{"status":"ok","decision":"block"}`,
		`{"status":"ok","decision":"approve","reason":"x"}`,
		`{"status":"ok","reason":"x"}`,
		``,
	} {
		if got := runStop(t, body); got != "" {
			t.Errorf("body %q: got %q, want empty", body, got)
		}
	}
}

func TestStop_BlockIgnoredOnOtherEvents(t *testing.T) {
	url := hookdReplying(t, `{"status":"ok","decision":"block","reason":"x"}`, nil)
	ev := HookEvent{HookEventName: "PostToolUse", SessionID: "stopsess0002"}
	if got := ProcessEvent(ev, map[string]interface{}{"hook_event_name": "PostToolUse", "session_id": "stopsess0002"}, url, t.TempDir(), false); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestClaudePID_PostedWhenFound_AbsentOtherwise(t *testing.T) {
	old := ownerPID
	t.Cleanup(func() { ownerPID = old })

	var posted map[string]interface{}
	url := hookdReplying(t, `{"status":"ok"}`, &posted)
	ev := HookEvent{HookEventName: "PostToolUse", SessionID: "pidsess00001"}

	ownerPID = func() (int, bool) { return 4242, true }
	ProcessEvent(ev, map[string]interface{}{"hook_event_name": "PostToolUse", "session_id": "pidsess00001"}, url, t.TempDir(), false)
	if v, ok := posted["_claude_pid"].(float64); !ok || int(v) != 4242 {
		t.Fatalf("_claude_pid = %v, want 4242", posted["_claude_pid"])
	}

	posted = nil
	ownerPID = func() (int, bool) { return 0, false }
	ProcessEvent(ev, map[string]interface{}{"hook_event_name": "PostToolUse", "session_id": "pidsess00001"}, url, t.TempDir(), false)
	if _, ok := posted["_claude_pid"]; ok || posted == nil {
		t.Fatalf("_claude_pid present or nothing posted: %v", posted)
	}
}

func TestWalkOwnerPID_Shapes(t *testing.T) {
	lead := fakeProc{
		20: proc("/bin/sh -c /home/user/teamster/bin/teamster", 10),
		10: proc("/home/user/.local/share/claude/versions/2.1.317", 5),
	}
	if pid, ok := walkOwnerPID(lead.reader(), 20); !ok || pid != 10 {
		t.Errorf("lead shape: got (%d,%v)", pid, ok)
	}
	pane := fakeProc{
		20: proc("/bin/sh -c teamster", 10),
		10: proc("claude --agent-name x --parent-session-id y", 5),
	}
	if pid, ok := walkOwnerPID(pane.reader(), 20); !ok || pid != 10 {
		t.Errorf("pane shape: got (%d,%v)", pid, ok)
	}
	none := fakeProc{
		20: proc("/bin/sh -c teamster", 10),
		10: proc("/usr/bin/tmux", 1),
	}
	if pid, ok := walkOwnerPID(none.reader(), 20); ok {
		t.Errorf("no claude ancestor: got pid %d", pid)
	}
}

func TestNoMessagingKeysOnTheWire(t *testing.T) {
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", "/run/user/1000/cc-socks/x.sock")
	t.Setenv("CLAUDE_CODE_MESSAGING_TOKEN", "tok")
	var posted map[string]interface{}
	url := hookdReplying(t, `{"status":"ok"}`, &posted)
	ev := HookEvent{HookEventName: "PreToolUse", SessionID: "wiresess0001", ToolName: "Read"}
	ProcessEvent(ev, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "wiresess0001"}, url, t.TempDir(), false)
	if posted == nil {
		t.Fatal("nothing posted")
	}
	body, _ := json.Marshal(posted)
	if strings.Contains(string(body), "MESSAGING") || strings.Contains(string(body), "cc-socks") {
		t.Fatalf("wire body leaks messaging env: %s", body)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestStopBlockMarker_OnStopOnly(t *testing.T) {
	for _, c := range []struct {
		event string
		want  bool
	}{{"Stop", true}, {"PreToolUse", false}, {"PostToolUse", false}, {"UserPromptSubmit", false}, {"SubagentStop", false}} {
		var posted map[string]interface{}
		url := hookdReplying(t, `{"status":"ok"}`, &posted)
		ev := HookEvent{HookEventName: c.event, SessionID: "markersess01"}
		// A payload-supplied marker must not survive on non-Stop events.
		ProcessEvent(ev, map[string]interface{}{"hook_event_name": c.event, "session_id": "markersess01", "_stop_block": 1}, url, t.TempDir(), false)
		v, present := posted["_stop_block"]
		if present != c.want || (present && v != float64(1)) {
			t.Errorf("%s: _stop_block = %v (present=%v), want present=%v", c.event, v, present, c.want)
		}
	}
}
