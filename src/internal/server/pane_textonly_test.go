package server

import (
	"context"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// Live runs T67264783, Td960031c, Tcfad1d1b (chunk, 2026-11-08): a pane
// teammate whose turn was text only produced Stop and TeammateIdle and nothing
// else, so it never got a roster or sessions row. Those payloads need not carry
// agent_type.
func TestPaneTeammateTextOnlyTurnRegisters(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentType string
	}{{"with agent_type", "general-purpose"}, {"without agent_type", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newContractFixture(t, "separate")
			sid := paneSession("store")
			stop := hook.HookEvent{HookEventName: "Stop", SessionID: sid, AgentType: tc.agentType}
			paneEvent(f, stop, paneArgv("store"))
			idle := hook.HookEvent{HookEventName: "TeammateIdle", SessionID: sid, AgentType: tc.agentType, TeammateName: "store"}
			paneEvent(f, idle, paneArgv("store"))

			id, _ := contractIdentityOf(t, f, sid, "@store")
			want := contractIdentity{Name: "@store", Relationship: "teammate", ParentIsLead: true, Team: "crew"}
			if id != want {
				t.Fatalf("identity = %+v, want %+v", id, want)
			}
			e := waitForRosterEntry(t, f.s.obsStore, sid, "@store")
			if e.Backend != BackendPane {
				t.Fatalf("backend = %q, want pane", e.Backend)
			}
		})
	}
}

// Only a vouched pane main thread registers on Stop: a lead's or an
// in-process teammate's Stop with no prior event does not invent a row.
func TestStopWithoutArgvDoesNotRegister(t *testing.T) {
	f := newContractFixture(t, "shared")
	paneEvent(f, hook.HookEvent{HookEventName: "Stop", SessionID: "other"}, nil)
	paneEvent(f, hook.HookEvent{HookEventName: "Stop", SessionID: contractLead, AgentType: "store"}, nil)
	time.Sleep(100 * time.Millisecond)
	ctx := context.Background()
	if _, err := f.s.obsStore.ResolveRosterID(ctx, "other", ""); err == nil {
		t.Error("a bare Stop registered a lead row")
	}
	if _, err := f.s.obsStore.ResolveRosterID(ctx, contractLead, "@store"); err == nil {
		t.Error("an in-process Stop registered a teammate row")
	}
}

func contractIdentityOf(t *testing.T, f *contractFixture, session, agent string) (contractIdentity, string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		id, backend := f.identity(session, agent)
		if id.Team != "" || time.Now().After(deadline) {
			return id, backend
		}
		time.Sleep(10 * time.Millisecond)
	}
}
