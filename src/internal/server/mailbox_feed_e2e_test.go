package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mailboxsqlite "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	mcpmailbox "github.com/bmjdotnet/teamster/internal/mcp/mailbox"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
)

// End to end on the live path: hook events register the lead and a pane
// teammate, the teammate's mailbox_queue goes through hookd's identity
// injection and the mailbox MCP, and the MailboxEvent the mailbox posts back to
// /event lands in the feed under the teammate's name and team.
func TestMailboxEventFeedLineEndToEnd(t *testing.T) {
	s := newTestServer(t)
	obs, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { obs.Close() })
	s.obsStore = obs
	ms, err := mailboxsqlite.New(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ms.Close() })
	s.mailboxStore = ms
	hookd := httptest.NewServer(http.HandlerFunc(s.handleEvent))
	t.Cleanup(hookd.Close)
	mcpmailbox.SetObserver(mcpmailbox.NewObserver(hookd.URL, "testhost"))
	t.Cleanup(func() { mcpmailbox.SetObserver(nil) })

	postEvent(t, s, map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": "L"})
	lead := waitForRosterEntry(t, obs, "L", "")
	if err := obs.SetRosterTeamName(context.Background(), lead.RosterID, "sieve-slingers"); err != nil {
		t.Fatal(err)
	}
	argv := func(ev map[string]interface{}) map[string]interface{} {
		ev["_agent_name"], ev["_agent_name_src"], ev["_parent_session_id"] = "@PizzaHut", "argv", "L"
		ev["session_id"], ev["agent_type"] = "P", "general-purpose"
		return ev
	}
	postEvent(t, s, argv(map[string]interface{}{"hook_event_name": "PreToolUse", "tool_name": "Read"}))
	waitForRosterEntry(t, obs, "P", "@PizzaHut")
	postEvent(t, s, argv(map[string]interface{}{"hook_event_name": "PreToolUse", "tool_name": "mcp__mailbox__mailbox_queue", "tool_use_id": "tu-1"}))

	queue := func(toolUseID string) {
		out := mailboxRPC(t, s, "tools/call", map[string]interface{}{
			"name": "mailbox_queue", "arguments": map[string]interface{}{"to": "pizzadude", "body": "hi"},
			"_meta": map[string]interface{}{"claudecode/toolUseId": toolUseID},
		})
		if out["error"] != nil {
			t.Fatalf("mailbox_queue: %v", out)
		}
	}
	mailLines := func(want int) []map[string]interface{} {
		deadline := time.Now().Add(3 * time.Second)
		for {
			var recs []map[string]interface{}
			raw, _ := os.ReadFile(s.logFile.Name())
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				var rec map[string]interface{}
				if json.Unmarshal([]byte(line), &rec) == nil && rec["event"] == "MailboxEvent" {
					recs = append(recs, rec)
				}
			}
			if len(recs) >= want || time.Now().After(deadline) {
				return recs
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	queue("tu-1")
	recs := mailLines(1)
	if len(recs) != 1 {
		t.Fatal("no MailboxEvent reached the feed")
	}
	if r := recs[0]; r["agent_name"] != "@PizzaHut" || r["team"] != "sieve-slingers" || r["session_root"] != "L" {
		t.Fatalf("teammate MailboxEvent agent_name/team/root = %v/%v/%v, want @PizzaHut/sieve-slingers/L", r["agent_name"], r["team"], r["session_root"])
	}

	// The lead's hook events carry no agent_name; its mail must not say "team-lead".
	postEvent(t, s, map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "L", "tool_name": "mcp__mailbox__mailbox_queue", "tool_use_id": "tu-2"})
	queue("tu-2")
	recs = mailLines(2)
	if len(recs) != 2 {
		t.Fatal("the lead's MailboxEvent never reached the feed")
	}
	if r := recs[1]; r["agent_name"] != nil && r["agent_name"] != "" || r["team"] != "sieve-slingers" {
		t.Fatalf("lead MailboxEvent agent_name/team = %v/%v, want empty/sieve-slingers", r["agent_name"], r["team"])
	}
}
