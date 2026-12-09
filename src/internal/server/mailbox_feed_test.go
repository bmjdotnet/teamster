package server

import (
	"context"
	"testing"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/store"
)

// Hubhost, pizzalab team sieve-slingers (2026-11-08): MailboxEvent feed lines
// carried the mailbox address ("pizzahut", "team-lead") as agent_name and no
// team, while the same session's hook events carried "@PizzaHut" and the team.

func mailboxIngest(f *contractFixture, session string, fields map[string]interface{}) map[string]interface{} {
	data := map[string]interface{}{"_tool_tag": "MAIL", "_tool_display": "queue to __@pizzadude__"}
	for k, v := range fields {
		data[k] = v
	}
	ev := hook.HookEvent{HookEventName: "MailboxEvent", SessionID: session}
	f.s.resolveSubagentName(ev, data)
	f.s.canonicalMailboxEmitter(ev, data)
	f.s.stampLineage(ev, data)
	return data
}

func TestMailboxEventRendersLikeHookEvents(t *testing.T) {
	f := newContractFixture(t, "separate")
	pane := f.spawnTeammate("PizzaHut")
	hookEv := paneEvent(f, hook.HookEvent{HookEventName: "PreToolUse", SessionID: pane, AgentType: "general-purpose", ToolName: "Read"}, paneArgv("PizzaHut"))

	cases := []struct {
		name     string
		session  string
		fields   map[string]interface{}
		wantName string
	}{
		{"pane teammate", pane, map[string]interface{}{"_agent_name": "pizzahut", "mailbox_agent_name": "PizzaHut", "mailbox_agent_id": "", "mailbox_agent_type": "general-purpose"}, "@PizzaHut"},
		{"lead", contractLead, map[string]interface{}{"_agent_name": "team-lead", "mailbox_agent_name": "", "mailbox_agent_id": "", "mailbox_agent_type": ""}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mailboxIngest(f, tc.session, tc.fields)
			if got["_agent_name"] != tc.wantName {
				t.Errorf("agent_name = %v, want %q", got["_agent_name"], tc.wantName)
			}
			if got["_team"] != "crew" || got["_session_root"] != contractLead {
				t.Errorf("team/root = %v/%v, want crew/%s", got["_team"], got["_session_root"], contractLead)
			}
		})
	}
	if hookEv["_agent_name"] != "@PizzaHut" || hookEv["_team"] != "crew" {
		t.Fatalf("precondition: the hook event itself = %v/%v", hookEv["_agent_name"], hookEv["_team"])
	}
}

// A numbered teammate's mail carries its roster name, resolved by agent_id,
// not its spawn name.
func TestMailboxEventNumberedTeammateByAgentID(t *testing.T) {
	f := newContractFixture(t, "shared")
	sid := contractLead
	if err := f.s.obsStore.UpsertRosterEntry(context.Background(), store.RosterEntry{
		RosterID: "r-store-2", SessionID: &sid, AgentName: "@store-2", Host: "testhost", Runtime: "claude_code",
		Relationship: "teammate", Backend: BackendInProcess, AgentID: "a-store-2", TeamName: "crew",
	}); err != nil {
		t.Fatal(err)
	}
	got := mailboxIngest(f, contractLead, map[string]interface{}{"_agent_name": "store", "mailbox_agent_name": "store", "mailbox_agent_id": "a-store-2", "mailbox_agent_type": "store"})
	if got["_agent_name"] != "@store-2" || got["_team"] != "crew" {
		t.Fatalf("agent_name/team = %v/%v, want @store-2/crew", got["_agent_name"], got["_team"])
	}
}

// A poster that forwards no identity is left as it is.
func TestMailboxEventWithoutIdentityUntouched(t *testing.T) {
	f := newContractFixture(t, "shared")
	got := mailboxIngest(f, contractLead, map[string]interface{}{"_agent_name": "store"})
	if got["_agent_name"] != "store" {
		t.Fatalf("agent_name = %v, want untouched store", got["_agent_name"])
	}
}

// Mail from a remote host's agent is stamped with that host, not hookd's own:
// the mailbox posts from inside hookd. Unknown callers keep the posted host.
func TestMailboxEventCarriesCallerHost(t *testing.T) {
	f := newContractFixture(t, "shared")
	sid := contractLead
	ctx := context.Background()
	for _, e := range []store.RosterEntry{
		{RosterID: "r-remote-lead", SessionID: &sid, AgentName: "", Host: "studio", Runtime: "claude_code", Relationship: "lead", Backend: BackendLead},
		{RosterID: "r-remote-tm", SessionID: &sid, AgentName: "@dough", Host: "studio", Runtime: "claude_code", Relationship: "teammate", Backend: BackendInProcess},
	} {
		if err := f.s.obsStore.UpsertRosterEntry(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		fields map[string]interface{}
		want   string
	}{
		{"teammate", map[string]interface{}{"mailbox_agent_name": "dough", "mailbox_agent_id": "", "mailbox_agent_type": "dough"}, "studio"},
		{"lead", map[string]interface{}{"mailbox_agent_name": "", "mailbox_agent_id": "", "mailbox_agent_type": ""}, "studio"},
		{"unknown caller", map[string]interface{}{"mailbox_agent_name": "nobody", "mailbox_agent_id": "", "mailbox_agent_type": ""}, "hubhost"},
	} {
		fields := map[string]interface{}{"_host": "hubhost"}
		for k, v := range tc.fields {
			fields[k] = v
		}
		if got := mailboxIngest(f, contractLead, fields)["_host"]; got != tc.want {
			t.Errorf("%s: _host = %v, want %s", tc.name, got, tc.want)
		}
	}
}
