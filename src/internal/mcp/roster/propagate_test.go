package roster_test

import (
	"context"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

func putRosterRow(t *testing.T, s store.Store, id, session, agent, team, parent string) {
	t.Helper()
	sid := session
	e := store.RosterEntry{
		RosterID: id, SessionID: &sid, AgentName: agent, Host: "h", Runtime: "claude_code",
		Relationship: "teammate", TeamName: team, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if agent == "" {
		e.Relationship = "lead"
	}
	if parent != "" {
		e.ParentRef = &parent
	}
	if err := s.UpsertRosterEntry(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertSession(context.Background(), store.Session{
		SessionID: session, AgentName: agent, Host: "h", Username: "u",
		Status: store.SessionStatusActive, Runtime: "claude_code",
	}); err != nil {
		t.Fatal(err)
	}
}

// registerPeer naming the lead's team must reach separate-session teammates
// reached only through parent_ref (macOS), replacing the harness's auto name,
// and must leave an unrelated lead's team alone.
func TestRegisterPeerPropagatesTeamToParentRefDescendants(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	putRosterRow(t, s, "r-lead", "sess-lead", "", "", "")
	putRosterRow(t, s, "r-mate", "sess-mate", "@warden", "session-ef421d59", "r-lead")
	putRosterRow(t, s, "r-sub", "sess-sub", "@sub", "session-ef421d59", "r-mate") // two hops
	putRosterRow(t, s, "r-other", "sess-other", "@other", "keep-me", "")          // unrelated

	if _, cerr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name": "", "runtime": "claude_code", "relationship": "lead",
		"team_name": "brainwright", "session_id": "sess-lead",
	}); cerr != nil {
		t.Fatalf("registerPeer: %v", cerr)
	}

	for id, want := range map[string]string{
		"r-lead": "brainwright", "r-mate": "brainwright", "r-sub": "brainwright", "r-other": "keep-me",
	} {
		e, err := s.GetRosterEntry(ctx, id)
		if err != nil || e.TeamName != want {
			t.Errorf("%s team_name = %q err=%v, want %q", id, e.TeamName, err, want)
		}
	}
	for _, c := range []struct{ sid, agent, want string }{
		{"sess-lead", "", "brainwright"}, {"sess-mate", "@warden", "brainwright"},
		{"sess-sub", "@sub", "brainwright"}, {"sess-other", "@other", ""},
	} {
		got, err := s.GetSession(ctx, store.SessionKey{SessionID: c.sid, AgentName: c.agent})
		if err != nil || got.TeamName != c.want {
			t.Errorf("session (%s,%q) team_name = %q err=%v, want %q", c.sid, c.agent, got.TeamName, err, c.want)
		}
	}
	// Other columns on the descendant must be untouched by the propagation.
	if e, _ := s.GetRosterEntry(ctx, "r-mate"); e.ParentRef == nil || *e.ParentRef != "r-lead" || e.Relationship != "teammate" {
		t.Errorf("descendant row changed beyond team_name: %+v", e)
	}
}
