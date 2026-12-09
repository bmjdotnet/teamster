package server

import (
	"context"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"

	"github.com/bmjdotnet/teamster/internal/hook"
)

func rosterParent(t *testing.T, s *Server, session, agent string) *string {
	t.Helper()
	rid, err := s.obsStore.ResolveRosterID(context.Background(), session, agent)
	if err != nil {
		return nil
	}
	e, _ := s.obsStore.GetRosterEntry(context.Background(), rid)
	return e.ParentRef
}

func waitParent(t *testing.T, s *Server, session, agent string) *string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p := rosterParent(t, s, session, agent); p != nil {
			return p
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

// A tmux teammate with the producer working gets BOTH parent_ref and the
// lead's registered team from its very first event.
func TestTmuxTeammateRegistersNestedUnderLead(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "brainwright", "")

	s.dispatchObservability(hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-tm", AgentType: "claude"},
		map[string]interface{}{"_agent_name": "@installer", "_parent_session_id": "sess-lead"})

	p := waitParent(t, s, "sess-tm", "@installer")
	if p == nil || *p != "rid-lead" {
		t.Fatalf("parent_ref = %v, want rid-lead", p)
	}
	if got := rosterTeam(t, s, "sess-tm", "@installer"); got != "brainwright" {
		t.Fatalf("team_name = %q, want brainwright", got)
	}
}

// One missed hint on the first event must not orphan the teammate forever:
// a later main-thread event carrying the hint heals it.
func TestMissedFirstHintIsBackfilledOnLaterEvent(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "brainwright", "")
	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-tm", AgentType: "claude"}

	s.dispatchObservability(ev, map[string]interface{}{"_agent_name": "@claude"}) // producer missed
	rosterTeam(t, s, "sess-tm", "@claude")                                        // wait for registration
	if p := rosterParent(t, s, "sess-tm", "@claude"); p != nil {
		t.Fatalf("precondition: parent_ref = %v, want nil after a missed hint", *p)
	}

	time.Sleep(30 * time.Millisecond)
	s.rosterLastSeen.clearAgent("sess-tm", "@claude")
	s.dispatchObservability(ev, map[string]interface{}{"_agent_name": "@claude", "_parent_session_id": "sess-lead"})

	p := waitParent(t, s, "sess-tm", "@claude")
	if p == nil || *p != "rid-lead" {
		t.Fatalf("parent_ref = %v after backfill, want rid-lead", p)
	}
	if got := rosterTeam(t, s, "sess-tm", "@claude"); got != "brainwright" {
		t.Fatalf("team_name = %q after backfill, want brainwright", got)
	}
}

// The backfill never rewrites an existing parent_ref, and never fires for a
// nested agent's event (non-empty agent_id): its hint, if any, describes an
// ancestor.
func TestBackfillDoesNotOverwriteOrFireForNestedAgents(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "brainwright", "")
	putRoster(t, s, "rid-other", "sess-other", "", "", "")
	putRoster(t, s, "rid-tm", "sess-tm", "@claude", "", "rid-other")

	s.backfillTeammateParent(context.Background(), "sess-tm", "@claude", "sess-lead")
	if p := rosterParent(t, s, "sess-tm", "@claude"); p == nil || *p != "rid-other" {
		t.Fatalf("existing parent_ref overwritten: %v", p)
	}

	putRoster(t, s, "rid-sub", "sess-tm", "@reader", "", "")
	s.sessions.Upsert("sess-tm", "reader") // already registered: take the refresh path, not the registration block
	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-tm", AgentType: "general-purpose", AgentID: "a123"}
	s.dispatchObservability(ev, map[string]interface{}{"_agent_name": "@reader", "_parent_session_id": "sess-lead"})
	s.rosterLastSeen.clearAgent("sess-tm", "@reader")
	s.dispatchObservability(ev, map[string]interface{}{"_agent_name": "@reader", "_parent_session_id": "sess-lead"})
	time.Sleep(300 * time.Millisecond)
	if p := rosterParent(t, s, "sess-tm", "@reader"); p != nil {
		t.Fatalf("nested agent got parent_ref %v from an ancestor's hint", *p)
	}
}

// The operator's real configuration: a general-purpose teammate that spawns
// general-purpose subagents. The Agent-tool FIFO is keyed on (session,
// agent_type), which the teammate shares with those subagents, so a resolved
// subagent name must not replace the teammate's argv-derived name.
func TestFIFOPeekDoesNotClobberArgvName(t *testing.T) {
	s := newModelCaptureTestServer(t)
	spawn := hook.HookEvent{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "sess-tm", AgentType: "general-purpose",
		ToolInput: map[string]interface{}{"name": "reader", "subagent_type": "general-purpose"}}
	s.resolveSubagentName(spawn, map[string]interface{}{})
	// The subagent genuinely starts: SubagentStart pops the FIFO and leaves the
	// sticky resolved name keyed on (session, agent_type) that the teammate
	// shares with it. No hand-set state.
	s.dispatchObservability(hook.HookEvent{HookEventName: "SubagentStart", SessionID: "sess-tm", AgentType: "general-purpose", AgentID: "a3120074ce0e76e32"}, map[string]interface{}{})
	if n, _ := s.subagentNames.peek("sess-tm", "general-purpose"); n == "" {
		t.Fatal("collision precondition not reached: no sticky resolved name after SubagentStart")
	}

	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-tm", AgentType: "general-purpose"}

	clobbered := map[string]interface{}{"_agent_name": "@general-purpose"}
	s.resolveSubagentName(ev, clobbered)
	if clobbered["_agent_name"] != "@reader" {
		t.Fatalf("precondition: FIFO peek should rename an unmarked main-thread event, got %v", clobbered["_agent_name"])
	}

	argv := map[string]interface{}{"_agent_name": "@installer", "_agent_name_src": "argv"}
	s.resolveSubagentName(ev, argv)
	if argv["_agent_name"] != "@installer" {
		t.Fatalf("argv-derived name replaced by FIFO peek: %v", argv["_agent_name"])
	}
}

// Alternate payload shape: the harness stamps the teammate's own id on its
// main-thread events. The Go client vouches for the hint with the argv marker,
// so the server backfill must still run (an AgentID == "" gate would not).
func TestBackfillRunsForArgvVouchedEventWithOwnAgentID(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "brainwright", "")
	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-tm", AgentType: "claude", AgentID: "installer@session-sess-lead"}

	s.dispatchObservability(ev, map[string]interface{}{"_agent_name": "@installer"})
	rosterTeam(t, s, "sess-tm", "@installer")
	s.rosterLastSeen.clearAgent("sess-tm", "@installer")
	s.dispatchObservability(ev, map[string]interface{}{"_agent_name": "@installer", "_agent_name_src": "argv", "_parent_session_id": "sess-lead"})

	if p := waitParent(t, s, "sess-tm", "@installer"); p == nil || *p != "rid-lead" {
		t.Fatalf("parent_ref = %v, want rid-lead", p)
	}
}

// A marker with no name must not suppress the peek: the fail-safe closes the
// one way the marker could do harm.
func TestFIFOPeekStillRunsWhenMarkerHasNoName(t *testing.T) {
	s := newModelCaptureTestServer(t)
	spawn := hook.HookEvent{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "sess-tm", AgentType: "general-purpose",
		ToolInput: map[string]interface{}{"name": "reader", "subagent_type": "general-purpose"}}
	s.resolveSubagentName(spawn, map[string]interface{}{})
	s.subagentNames.popWithDescription("sess-tm", "general-purpose")

	data := map[string]interface{}{"_agent_name_src": "argv"}
	s.resolveSubagentName(hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-tm", AgentType: "general-purpose"}, data)
	if data["_agent_name"] != "@reader" {
		t.Fatalf("marker without a name suppressed the peek: _agent_name = %v", data["_agent_name"])
	}
}

// A subagent of a tmux teammate resolves its parent through the Agent-tool FIFO
// by the spawner's roster NAME. Before this change the teammate's row was named
// after its agent_type, so the FIFO's recorded spawner type matched it; with the
// argv-derived name ("@installer") the spawner recorded must be that name, or a
// lineage link that works today silently breaks.
func TestSubagentOfTmuxTeammateKeepsItsParent(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "brainwright", "")
	putRoster(t, s, "rid-tm", "sess-tm", "@installer", "brainwright", "rid-lead")

	spawn := hook.HookEvent{HookEventName: "PreToolUse", ToolName: "Agent", SessionID: "sess-tm", AgentType: "claude",
		ToolInput: map[string]interface{}{"name": "reader", "subagent_type": "general-purpose", "description": "read things"}}
	s.resolveSubagentName(spawn, map[string]interface{}{"_agent_name": "@installer", "_agent_name_src": "argv"})

	start := hook.HookEvent{HookEventName: "SubagentStart", SessionID: "sess-tm", AgentType: "general-purpose", AgentID: "a3120074ce0e76e32"}
	s.dispatchObservability(start, map[string]interface{}{})

	var name string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, err := s.obsStore.ResolveByAgentID(context.Background(), "sess-tm", "a3120074ce0e76e32"); err == nil {
			name = n
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if name == "" {
		t.Fatal("subagent never registered")
	}
	if p := waitParent(t, s, "sess-tm", name); p == nil || *p != "rid-tm" {
		t.Fatalf("subagent %s parent_ref = %v, want rid-tm (its teammate)", name, p)
	}
}

// The backfill's read-modify-write must carry every column through. The roster
// upsert overwrites model, relationship and bus_team unconditionally, so a
// partial entry would blank them.
func TestBackfillPreservesUnconditionalColumns(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "brainwright", "")
	sid := "sess-tm"
	if err := s.obsStore.UpsertRosterEntry(context.Background(), store.RosterEntry{
		RosterID: "rid-tm", SessionID: &sid, AgentName: "@installer", Host: "testhost", Runtime: "claude_code",
		Model: "claude-sonnet-5-5", Relationship: "teammate", BusTeam: "bus-a", AgentID: "installer@session-x",
		Description: "fix the installer", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	s.backfillTeammateParent(context.Background(), "sess-tm", "@installer", "sess-lead")

	e, err := s.obsStore.GetRosterEntry(context.Background(), "rid-tm")
	if err != nil {
		t.Fatal(err)
	}
	if e.ParentRef == nil || *e.ParentRef != "rid-lead" || e.TeamName != "brainwright" {
		t.Fatalf("backfill did not apply: parent=%v team=%q", e.ParentRef, e.TeamName)
	}
	if e.Model != "claude-sonnet-5-5" || e.Relationship != "teammate" || e.BusTeam != "bus-a" ||
		e.AgentID != "installer@session-x" || e.Description != "fix the installer" {
		t.Fatalf("backfill clobbered columns: %+v", e)
	}
}

// A teammate that carries its OWN agent_id and has an instanceRegistry entry
// (SubagentStart re-fires on a resume) must keep its argv name: the registry
// branch would otherwise rename it to inst.name = agentNameFor(agentType).
func TestArgvNameSurvivesInstanceRegistryBranch(t *testing.T) {
	s := newModelCaptureTestServer(t)
	const aid = "installer@session-sess-lead"
	s.instanceRegistry = map[string]instanceEntry{"sess-tm|" + aid: {name: "@general-purpose", rosterID: "rid-x"}}

	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-tm", AgentType: "general-purpose", AgentID: aid}
	marked := map[string]interface{}{"_agent_name": "@installer", "_agent_name_src": "argv"}
	s.resolveSubagentName(ev, marked)
	if marked["_agent_name"] != "@installer" {
		t.Fatalf("registry branch clobbered the argv name: %v", marked["_agent_name"])
	}

	unmarked := map[string]interface{}{"_agent_name": "@installer"}
	s.resolveSubagentName(ev, unmarked)
	if unmarked["_agent_name"] != "@general-purpose" {
		t.Fatalf("precondition: unmarked event should take inst.name, got %v", unmarked["_agent_name"])
	}
}
