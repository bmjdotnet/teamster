package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/store"
)

// An Agent-Teams in-process teammate's first hook event is SubagentStart. The
// lead's Agent-tool FIFO is keyed by subagent_type ("general-purpose") while
// the teammate's events carry its nickname, so the pop misses, and its sidecar
// carries taskKind in_process_teammate with no parentAgentId. Claude Code 2.1.319
// wrote that sidecar 16-36 s after SubagentStart, so both orderings must end
// with parent_ref pointing at the lead.

func inProcessTeammateSidecar() subagentMeta {
	return subagentMeta{TaskKind: taskKindInProcessTeammate, SpawnDepth: 0}
}

func registerLead(t *testing.T, s *Server, sessionID string) string {
	t.Helper()
	s.dispatchObservability(hook.HookEvent{HookEventName: "UserPromptSubmit", SessionID: sessionID}, map[string]interface{}{})
	return waitForRosterEntry(t, s.obsStore, sessionID, "").RosterID
}

func spawnInProcessTeammate(s *Server, sessionID, name string) {
	s.resolveSubagentName(hook.HookEvent{
		HookEventName: "PreToolUse", SessionID: sessionID, ToolName: "Agent",
		ToolInput: map[string]interface{}{"name": name, "team_name": "t", "description": name},
	}, map[string]interface{}{})
}

func waitParentRef(t *testing.T, s *Server, rosterID string) store.RosterEntry {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var e store.RosterEntry
	for time.Now().Before(deadline) {
		e, _ = s.obsStore.GetRosterEntry(context.Background(), rosterID)
		if e.ParentRef != nil {
			return e
		}
		time.Sleep(10 * time.Millisecond)
	}
	return e
}

func TestInProcessTeammateParent_SidecarBeforeSubagentStart(t *testing.T) {
	s := newModelCaptureTestServer(t)
	leadID := registerLead(t, s, "L")
	dir := t.TempDir()
	child := filepath.Join(dir, "L")
	writeSidecar(t, child, "astore", inProcessTeammateSidecar())
	spawnInProcessTeammate(s, "L", "store")

	s.dispatchObservability(hook.HookEvent{
		HookEventName: "SubagentStart", SessionID: "L", AgentType: "store", AgentID: "astore",
		TranscriptPath: child + ".jsonl",
	}, map[string]interface{}{})

	e := waitForRosterEntry(t, s.obsStore, "L", "@store")
	if e.ParentRef == nil || *e.ParentRef != leadID {
		t.Fatalf("ParentRef = %v, want lead %q", e.ParentRef, leadID)
	}
	if e.Relationship != "teammate" || e.Backend != BackendInProcess {
		t.Fatalf("rel/backend = %q/%q, want teammate/%s", e.Relationship, e.Backend, BackendInProcess)
	}
}

func TestInProcessTeammateParent_SidecarAfterSubagentStart(t *testing.T) {
	old := selfHealMinSpacing
	selfHealMinSpacing = 0
	t.Cleanup(func() { selfHealMinSpacing = old })
	s := newModelCaptureTestServer(t)
	leadID := registerLead(t, s, "L")
	dir := t.TempDir()
	child := filepath.Join(dir, "L")
	spawnInProcessTeammate(s, "L", "store")

	start := hook.HookEvent{
		HookEventName: "SubagentStart", SessionID: "L", AgentType: "store", AgentID: "astore",
		TranscriptPath: child + ".jsonl",
	}
	s.dispatchObservability(start, map[string]interface{}{})
	e := waitForRosterEntry(t, s.obsStore, "L", "@store")
	if e.ParentRef != nil {
		t.Fatalf("precondition: ParentRef = %q before the sidecar exists, want nil", *e.ParentRef)
	}

	// A busy teammate burns more heal launches than selfHealMaxAttempts before
	// Claude Code writes the sidecar. Those misses must not exhaust the budget.
	tool := start
	tool.HookEventName = "PreToolUse"
	tool.ToolName = "Read"
	key := "L|astore"
	for i := 0; i < selfHealMaxAttempts+3; i++ {
		s.selfHealParentRef(context.Background(), tool, key)
	}
	if n := healAttempts(s, key); n >= selfHealMaxAttempts {
		t.Fatalf("healAttempts = %d after sidecar misses, want refunded below %d", n, selfHealMaxAttempts)
	}

	writeSidecar(t, child, "astore", inProcessTeammateSidecar())
	s.resolveSubagentName(tool, map[string]interface{}{})

	got := waitParentRef(t, s, e.RosterID)
	if got.ParentRef == nil || *got.ParentRef != leadID {
		t.Fatalf("ParentRef after late sidecar = %v, want lead %q", got.ParentRef, leadID)
	}
	if got.Relationship != "teammate" || got.Backend != BackendInProcess {
		t.Fatalf("rel/backend = %q/%q, want unchanged teammate/%s", got.Relationship, got.Backend, BackendInProcess)
	}
}

// A genuine Agent-tool subagent whose sidecar names no parent and is not an
// in-process teammate keeps the honest nil: no guessing.
func TestInProcessTeammateParent_DoesNotGuessForSubagents(t *testing.T) {
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	dir := t.TempDir()
	child := filepath.Join(dir, "L")
	writeSidecar(t, child, "aexp", subagentMeta{SpawnDepth: 1})

	s.dispatchObservability(hook.HookEvent{
		HookEventName: "SubagentStart", SessionID: "L", AgentType: "Explore", AgentID: "aexp",
		TranscriptPath: child + ".jsonl",
	}, map[string]interface{}{})
	e := waitForRosterEntry(t, s.obsStore, "L", "@Explore")
	if e.ParentRef != nil {
		t.Fatalf("ParentRef = %q, want nil for a subagent with no parent signal", *e.ParentRef)
	}

	for _, meta := range []subagentMeta{
		{TaskKind: taskKindInProcessTeammate, SpawnDepth: 1},
		{TaskKind: taskKindInProcessTeammate, ParentAgentID: "aother"},
		{TaskKind: "local_agent"},
	} {
		m := meta
		if _, ok := s.inProcessTeammateParent(context.Background(), "L", &m); ok {
			t.Errorf("inProcessTeammateParent(%+v) resolved a parent, want none", m)
		}
	}
	if _, ok := s.inProcessTeammateParent(context.Background(), "L", nil); ok {
		t.Error("inProcessTeammateParent(nil) resolved a parent, want none")
	}
}

// Refunds are bounded: once selfHealMaxSidecarMisses is spent, misses count.
func TestSelfHealParentRef_SidecarMissRefundBounded(t *testing.T) {
	old := selfHealMaxSidecarMisses
	selfHealMaxSidecarMisses = 2
	t.Cleanup(func() { selfHealMaxSidecarMisses = old })
	s := newModelCaptureTestServer(t)
	ev := hook.HookEvent{HookEventName: "SubagentStart", SessionID: "S", AgentType: "worker", AgentID: "aw",
		TranscriptPath: filepath.Join(t.TempDir(), "nope") + ".jsonl"}
	s.dispatchObservability(ev, map[string]interface{}{})
	waitForRosterEntry(t, s.obsStore, "S", "@worker")
	key := "S|aw"
	for i := 0; i < selfHealMaxAttempts+selfHealMaxSidecarMisses+4; i++ {
		s.selfHealParentRef(context.Background(), ev, key)
	}
	s.regMu.Lock()
	inst := s.instanceRegistry[key]
	s.regMu.Unlock()
	if inst.sidecarMisses != selfHealMaxSidecarMisses || inst.healAttempts != selfHealMaxAttempts {
		t.Fatalf("sidecarMisses=%d healAttempts=%d, want %d/%d", inst.sidecarMisses, inst.healAttempts,
			selfHealMaxSidecarMisses, selfHealMaxAttempts)
	}
}
