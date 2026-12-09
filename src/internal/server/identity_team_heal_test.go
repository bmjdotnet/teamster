package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// The lead's team can be registered after its teammates and their subagents
// already registered (registerPeer runs whenever the lead gets to it). Every
// row that registered blank must pick the team up afterwards, not only the
// pane teammate that backfillTeammateParent heals.

func waitTeam(t *testing.T, f *contractFixture, session, agent, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		got = waitForRosterEntry(t, f.s.obsStore, session, agent).TeamName
		if got == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s in %s: team_name = %q, want %q", agent, session, got, want)
}

func newLateTeamFixture(t *testing.T, shape string) *contractFixture {
	t.Helper()
	old := selfHealMinSpacing
	selfHealMinSpacing = 0
	t.Cleanup(func() { selfHealMinSpacing = old })
	f := &contractFixture{t: t, s: newModelCaptureTestServer(t), dir: t.TempDir(), shape: shape}
	f.feed(hook.HookEvent{HookEventName: "UserPromptSubmit", SessionID: contractLead}, nil)
	waitForRosterEntry(t, f.s.obsStore, contractLead, "")
	return f
}

func (f *contractFixture) nameTeamLate() {
	lead := waitForRosterEntry(f.t, f.s.obsStore, contractLead, "")
	if err := f.s.obsStore.SetRosterTeamName(context.Background(), lead.RosterID, "crew"); err != nil {
		f.t.Fatalf("set lead team: %v", err)
	}
}

func TestIdentityTeamHeal_LateLeadTeam(t *testing.T) {
	for _, shape := range []string{"shared", "separate"} {
		t.Run(shape, func(t *testing.T) {
			f := newLateTeamFixture(t, shape)
			tmSession := f.spawnTeammate("store")
			subSession := f.spawnSubagent("store", "Explore", "a-exp")
			if got := waitForRosterEntry(t, f.s.obsStore, subSession, "@Explore").TeamName; got != "" {
				t.Fatalf("precondition: subagent team = %q before the lead named its team, want blank", got)
			}

			f.nameTeamLate()

			// The teammate heals on its own next event: a pane teammate through
			// backfillTeammateParent's throttled refresh, an in-process one
			// through self-heal.
			if shape == "separate" {
				f.s.backfillTeammateParent(context.Background(), tmSession, "@store", contractLead)
			} else {
				f.feed(hook.HookEvent{HookEventName: "PreToolUse", SessionID: contractLead, AgentType: "store",
					AgentID: "a-store", ToolName: "Read", TranscriptPath: f.transcript(contractLead)}, nil)
			}
			waitTeam(t, f, tmSession, "@store", "crew")

			// The subagent heals on its own next tool event.
			f.feed(hook.HookEvent{HookEventName: "PreToolUse", SessionID: subSession, AgentType: "Explore",
				AgentID: "a-exp", ToolName: "Read", TranscriptPath: filepath.Join(f.dir, subSession) + ".jsonl"}, nil)
			waitTeam(t, f, subSession, "@Explore", "crew")
		})
	}
}

// A session that never gets a team stops trying once the refund budget is
// spent, like any other heal.
func TestIdentityTeamHeal_BoundedWhenNoTeamEver(t *testing.T) {
	old := selfHealMaxTeamMisses
	selfHealMaxTeamMisses = 2
	t.Cleanup(func() { selfHealMaxTeamMisses = old })
	f := newLateTeamFixture(t, "shared")
	f.spawnSubagent("", "Explore", "a-exp")
	key := contractLead + "|a-exp"
	f.s.markDescKnown(key)
	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: contractLead, AgentType: "Explore", AgentID: "a-exp",
		ToolName: "Read", TranscriptPath: f.transcript(contractLead)}
	for i := 0; i < selfHealMaxAttempts+selfHealMaxTeamMisses+4; i++ {
		f.s.selfHealParentRef(context.Background(), ev, key)
	}
	f.s.regMu.Lock()
	inst := f.s.instanceRegistry[key]
	f.s.regMu.Unlock()
	if inst.teamMisses != selfHealMaxTeamMisses || inst.healAttempts != selfHealMaxAttempts {
		t.Fatalf("teamMisses=%d healAttempts=%d, want %d/%d", inst.teamMisses, inst.healAttempts, selfHealMaxTeamMisses, selfHealMaxAttempts)
	}
}
