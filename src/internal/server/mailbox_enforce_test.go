package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/mailbox"
	mailboxsqlite "github.com/bmjdotnet/teamster/internal/mailbox/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/store"
)

// newEnforceServer seeds lead session L with an in-process teammate @store, a
// pane teammate @pane1 (own session P, parented to the lead), an Agent-tool
// subagent @explore, and an in-process @foreign under another lead X.
func newEnforceServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	s.obsStore = openTestObsStore(t)
	ms, err := mailboxsqlite.New(filepath.Join(t.TempDir(), "mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ms.Close() })
	s.mailboxStore = ms

	ctx := context.Background()
	str := func(v string) *string { return &v }
	for _, e := range []store.RosterEntry{
		{RosterID: "r-lead", SessionID: str("L"), AgentName: "", Backend: store.BackendLead},
		{RosterID: "r-store", SessionID: str("L"), AgentName: "@store", Backend: store.BackendInProcess, ParentRef: str("r-lead")},
		{RosterID: "r-pane", SessionID: str("P"), AgentName: "@pane1", Backend: store.BackendPane, ParentRef: str("r-lead")},
		{RosterID: "r-explore", SessionID: str("L"), AgentName: "@explore", Backend: store.BackendSubagent, ParentRef: str("r-lead")},
		{RosterID: "r-xlead", SessionID: str("X"), AgentName: "", Backend: store.BackendLead},
		{RosterID: "r-foreign", SessionID: str("X"), AgentName: "@foreign", Backend: store.BackendInProcess, ParentRef: str("r-xlead")},
	} {
		e.Host, e.Runtime, e.CreatedAt = "testhost", "claude_code", time.Now()
		if err := s.obsStore.UpsertRosterEntry(ctx, e); err != nil {
			t.Fatalf("seed %s: %v", e.RosterID, err)
		}
	}
	return s
}

func sendNote(t *testing.T, s *Server, session, to string, msg interface{}) string {
	t.Helper()
	resp := postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "SendMessage", "session_id": session,
		"tool_input": map[string]interface{}{"to": to, "message": msg},
	})
	if d, ok := resp["permissionDecision"]; ok {
		t.Fatalf("SendMessage must never be blocked, got permissionDecision=%v", d)
	}
	ctx, _ := resp["additionalContext"].(string)
	return mailboxNoteOf(ctx)
}

// mailboxNoteOf keeps only the mailbox send note out of a combined
// additionalContext; the focus and orphan-dispatch nudges share the field.
func mailboxNoteOf(ctx string) string {
	var keep []string
	for _, p := range strings.Split(ctx, "\n\n") {
		if strings.HasPrefix(p, "Your SendMessage to @") || strings.Contains(p, "already has an unread poke") ||
			strings.Contains(p, "isn't registered in your team yet") {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "\n\n")
}

func poke(to string) string { return `[mailbox] check in: mailbox_checkin(agent="` + to + `")` }

func TestMailboxSendNote_ContentToTeammate(t *testing.T) {
	s := newEnforceServer(t)
	for _, to := range []string{"store", "@Store", "pane1"} {
		got := sendNote(t, s, "L", to, "please fix the bug in store.go")
		name := strings.TrimLeft(to, "@")
		if got != mailboxContentNote(name) {
			t.Errorf("content to %q: got %q, want %q", to, got, mailboxContentNote(name))
		}
		if !strings.Contains(got, `mailbox_queue(to="`+name+`", body=...)`) {
			t.Errorf("note must name mailbox_queue for %q: %q", to, got)
		}
	}
}

func TestMailboxSendNote_ContentToLead(t *testing.T) {
	s := newEnforceServer(t)
	resp := postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "SendMessage", "session_id": "P",
		"_parent_session_id": "L", "_agent_name": "@pane1", "_agent_name_src": "argv",
		"tool_input": map[string]interface{}{"to": "team-lead", "message": "done, see commit abc"},
	})
	if got, _ := resp["additionalContext"].(string); mailboxNoteOf(got) != mailboxContentNote("team-lead") {
		t.Errorf("teammate content to team-lead: got %q", got)
	}
}

func TestMailboxSendNote_PokeAndDuplicate(t *testing.T) {
	s := newEnforceServer(t)
	if got := sendNote(t, s, "L", "store", poke("store")); got != "" {
		t.Fatalf("first exact poke must get no note, got %q", got)
	}
	waitPoked(t, s, "L", "store")
	if got := sendNote(t, s, "L", "store", poke("store")); got != mailboxDuplicatePokeNote("store") {
		t.Fatalf("unread duplicate poke: got %q, want %q", got, mailboxDuplicatePokeNote("store"))
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := s.mailboxStore.Checkin(context.Background(), "L", "store", 0); err != nil {
		t.Fatal(err)
	}
	if got := sendNote(t, s, "L", "store", poke("store")); got != "" {
		t.Fatalf("poke after a checkin must get no note, got %q", got)
	}
}

func waitPoked(t *testing.T, s *Server, root, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if res, err := s.mailboxStore.Inspect(context.Background(), root, name); err == nil && len(res) > 0 && res[0].LastPokeAt != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("poke to %s was not stamped", name)
}

func TestMailboxSendNote_Exemptions(t *testing.T) {
	s := newEnforceServer(t)
	cases := []struct {
		name, to string
		msg      interface{}
	}{
		{"shutdown request object", "store", map[string]interface{}{"type": "shutdown_request"}},
		{"plan approval object", "pane1", map[string]interface{}{"type": "plan_approval_response", "request_id": "x", "approve": true}},
		{"main", "main", "result text"},
		{"broadcast", "*", "hello all"},
		{"subagent", "explore", "continue with step 2"},
		{"other lead's teammate", "foreign", "hi"},
		{"cross-session peer", "worker [3fa9c1]", "hi"},
		{"unknown name", "nobody", "hi"},
		{"lead to itself", "team-lead", "note to self"},
	}
	for _, c := range cases {
		if got := sendNote(t, s, "L", c.to, c.msg); got != "" {
			t.Errorf("%s: want no note, got %q", c.name, got)
		}
	}
}

func TestMailboxSendNote_LookupFailureAndOff(t *testing.T) {
	s := newEnforceServer(t)
	s.obsStore.Close() //nolint:errcheck
	if got := sendNote(t, s, "L", "store", "content"); got != "" {
		t.Errorf("roster lookup failure must stay silent, got %q", got)
	}

	s = newEnforceServer(t)
	s.cfg.Mailbox.Enforce = config.MailboxEnforceOff
	if got := sendNote(t, s, "L", "store", "content"); got != "" {
		t.Errorf("enforce=off must stay silent, got %q", got)
	}
	s.cfg.Mailbox.Enforce = config.MailboxEnforceWarn
	if got := sendNote(t, s, "L", "store", "content"); got == "" {
		t.Error("enforce=warn must note content to a teammate")
	}
}

func queueMail(t *testing.T, s *Server, root, to string) {
	t.Helper()
	if _, _, err := s.mailboxStore.Queue(context.Background(), &mailbox.Mail{SessionRoot: root, ToName: to, FromName: "team-lead", Class: mailbox.ClassNormal, Body: "your brief"}); err != nil {
		t.Fatal(err)
	}
}

// A teammate dispatched before its peer is spawned pokes a name with no roster
// row yet; its queued mail is safe, and the poke may reach another session.
func TestMailboxSendNote_UnregisteredWithQueuedMail(t *testing.T) {
	s := newEnforceServer(t)
	queueMail(t, s, "L", "pizzahut")
	for _, c := range []struct{ to, msg string }{
		{"PizzaHut", poke("PizzaHut")},
		{"@pizzahut", "here is the recipe"},
	} {
		name := strings.TrimLeft(c.to, "@")
		if got := sendNote(t, s, "L", c.to, c.msg); got != mailboxUnregisteredNote(name) {
			t.Errorf("to %q: got %q, want %q", c.to, got, mailboxUnregisteredNote(name))
		}
	}
	resp := postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "SendMessage", "session_id": "P",
		"agent_type": "pane1", "_parent_session_id": "L",
		"tool_input": map[string]interface{}{"to": "pizzahut", "message": poke("pizzahut")},
	})
	if got := mailboxNoteOf(resp["additionalContext"].(string)); got != mailboxUnregisteredNote("pizzahut") {
		t.Errorf("from a pane teammate of the same root: got %q", got)
	}

	if _, err := s.mailboxStore.Checkin(context.Background(), "L", "pizzahut", 0); err != nil {
		t.Fatal(err)
	}
	if got := sendNote(t, s, "L", "PizzaHut", poke("PizzaHut")); got != "" {
		t.Errorf("no undelivered mail left: want no note, got %q", got)
	}
}

func TestMailboxSendNote_UnregisteredExemptions(t *testing.T) {
	s := newEnforceServer(t)
	for _, n := range []string{"pizzahut", "explore", "main"} {
		queueMail(t, s, "L", n)
	}
	queueMail(t, s, "X", "ghost")
	cases := []struct {
		name, session, to string
		msg               interface{}
	}{
		{"no queued mail (cross-session peer)", "L", "worker", "hi"},
		{"queued only in another root", "L", "ghost", "hi"},
		{"other lead's root has no mail for it", "X", "pizzahut", "hi"},
		{"Agent-tool subagent", "L", "explore", "continue"},
		{"main", "L", "main", "result"},
		{"protocol object", "L", "pizzahut", map[string]interface{}{"type": "shutdown_request"}},
	}
	for _, c := range cases {
		if got := sendNote(t, s, c.session, c.to, c.msg); got != "" {
			t.Errorf("%s: want no note, got %q", c.name, got)
		}
	}

	s = newEnforceServer(t)
	queueMail(t, s, "L", "pizzahut")
	s.cfg.Mailbox.Enforce = config.MailboxEnforceOff
	if got := sendNote(t, s, "L", "pizzahut", "hi"); got != "" {
		t.Errorf("enforce=off: want no note, got %q", got)
	}
	s.cfg.Mailbox.Enforce = config.MailboxEnforceWarn
	s.obsStore.Close() //nolint:errcheck
	if got := sendNote(t, s, "L", "pizzahut", "hi"); got != "" {
		t.Errorf("roster lookup failure: want no note, got %q", got)
	}
}
