package server

import (
	"context"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store"
)

// A remote Codex lead reaches /mcp/roster with only x-codex-turn-metadata and
// no session_id argument. registerPeer must be accepted and must name the team
// on the lead's existing roster row, keeping runtime codex, without adding a
// second row, and must write sessions.team_name.
func TestRegisterPeer_CodexTurnMetadataNamesExistingLead(t *testing.T) {
	s := newRosterModelServer(t)
	ctx := context.Background()
	const sess = "codex-sess-team-0001"

	if err := s.obsStore.UpsertSession(ctx, store.Session{
		SessionID: sess, Host: "winbox", Runtime: "codex",
		FirstSeen: time.Now(), LastSeen: time.Now(),
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	leadID, err := roster.CreatePeer(ctx, s.obsStore, roster.RegisterOpts{
		SessionID: sess, AgentName: "", Host: "winbox", Runtime: "codex", Relationship: "lead",
	})
	if err != nil {
		t.Fatalf("seed lead row: %v", err)
	}

	resp := rosterCall(t, s, "registerPeer", map[string]interface{}{
		"agent_name": "", "runtime": "codex", "relationship": "lead", "team_name": "homing-pigeon",
	}, codexMeta(sess))
	if code, msg := rpcError(resp); code != 0 {
		t.Fatalf("Codex registerPeer refused: %d %s", code, msg)
	}

	entry, err := s.obsStore.GetRosterEntry(ctx, leadID)
	if err != nil {
		t.Fatalf("get lead row: %v", err)
	}
	if entry.TeamName != "homing-pigeon" {
		t.Errorf("lead team_name = %q, want homing-pigeon", entry.TeamName)
	}
	if entry.Runtime != "codex" {
		t.Errorf("lead runtime = %q, want codex", entry.Runtime)
	}
	all, err := s.obsStore.ListRosterEntries(ctx, store.RosterFilter{})
	if err != nil {
		t.Fatalf("list roster: %v", err)
	}
	n := 0
	for _, e := range all {
		if e.SessionID != nil && *e.SessionID == sess {
			n++
		}
	}
	if n != 1 {
		t.Errorf("roster rows for the session = %d, want 1 (no duplicate lead)", n)
	}
	sessRow, err := s.obsStore.GetSession(ctx, store.SessionKey{SessionID: sess, Host: "winbox", AgentName: ""})
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sessRow.TeamName != "homing-pigeon" {
		t.Errorf("sessions.team_name = %q, want homing-pigeon", sessRow.TeamName)
	}
}

// Without the Codex metadata and without a session_id argument the call is
// unattributable and must still be refused, so the test above cannot pass
// vacuously.
func TestRegisterPeer_NoIdentityStillRefused(t *testing.T) {
	s := newRosterModelServer(t)
	resp := rosterCall(t, s, "registerPeer", map[string]interface{}{
		"agent_name": "", "runtime": "codex", "relationship": "lead", "team_name": "x-team",
	}, nil)
	if code, _ := rpcError(resp); code == 0 {
		t.Fatal("registerPeer with no identity was accepted")
	}
}
