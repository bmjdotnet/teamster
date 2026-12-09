package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// Live run U1 (chunk, T4d050ccb, 2026-11-08): the lead spawned a name-only
// teammate 'store' and then an unnamed general-purpose subagent; the subagent
// registered as @store, and the lead's unnamed async subagents registered as
// teammates. The Agent call's own result (teammate_spawned / async_launched +
// agentId) is the signal both fixes use.

func agentPost(s *Server, session string, input map[string]interface{}, status, id string) {
	data := map[string]interface{}{"_agent_spawn_status": status}
	if id != "" {
		data["_agent_spawn_id"] = id
	}
	s.resolveSubagentName(hook.HookEvent{HookEventName: "PostToolUse", SessionID: session, ToolName: "Agent", ToolInput: input}, data)
}

func registered(t *testing.T, s *Server, session, agentID string) (string, string) {
	t.Helper()
	s.regMu.Lock()
	inst := s.instanceRegistry[session+"|"+agentID]
	s.regMu.Unlock()
	if inst.rosterID == "" {
		t.Fatalf("%s not registered", agentID)
	}
	e, err := s.obsStore.GetRosterEntry(context.Background(), inst.rosterID)
	if err != nil {
		t.Fatal(err)
	}
	return inst.name, e.Relationship
}

func TestSpawnOutcome_NameOnlyTeammateThenUnnamedSubagent(t *testing.T) {
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	store := map[string]interface{}{"name": "store", "subagent_type": "general-purpose"}
	race := map[string]interface{}{"subagent_type": "general-purpose", "description": "race probe"}

	leadAgentCall(s, store)
	agentPost(s, "L", store, hook.AgentSpawnTeammate, "")
	leadAgentCall(s, race)
	agentPost(s, "L", race, hook.AgentSpawnAsync, "a-race")
	leadSubagentStart(s, "general-purpose", "a-race")

	name, rel := registered(t, s, "L", "a-race")
	if name != "@general-purpose" || rel != "subagent" {
		t.Fatalf("race probe = %s/%s, want @general-purpose/subagent (not the teammate's name)", name, rel)
	}
}

// Binding is by agent_id, not queue order: two named async subagents whose
// SubagentStarts arrive in the opposite order still get their own names.
func TestSpawnOutcome_AsyncBindingByAgentID(t *testing.T) {
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	x := map[string]interface{}{"name": "x", "subagent_type": "general-purpose"}
	y := map[string]interface{}{"name": "y", "subagent_type": "general-purpose"}
	leadAgentCall(s, x)
	leadAgentCall(s, y)
	agentPost(s, "L", y, hook.AgentSpawnAsync, "a-y")
	agentPost(s, "L", x, hook.AgentSpawnAsync, "a-x")
	leadSubagentStart(s, "general-purpose", "a-y")
	leadSubagentStart(s, "general-purpose", "a-x")

	if name, rel := registered(t, s, "L", "a-y"); name != "@y" || rel != "subagent" {
		t.Errorf("a-y = %s/%s, want @y/subagent", name, rel)
	}
	if name, _ := registered(t, s, "L", "a-x"); name != "@x" {
		t.Errorf("a-x = %s, want @x", name)
	}
}

// A SubagentStart that beats its PostToolUse registers through the queue as
// before, and the late result must not steal a sibling's queued entry.
func TestSpawnOutcome_LateResultDoesNotStealSiblingEntry(t *testing.T) {
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	a := map[string]interface{}{"name": "a", "subagent_type": "general-purpose"}
	b := map[string]interface{}{"name": "a", "subagent_type": "general-purpose"}
	leadAgentCall(s, a)
	leadAgentCall(s, b)
	leadSubagentStart(s, "general-purpose", "id-1")
	agentPost(s, "L", a, hook.AgentSpawnAsync, "id-1")
	leadSubagentStart(s, "general-purpose", "id-2")
	if name, _ := registered(t, s, "L", "id-2"); name != "@a-2" {
		t.Fatalf("second spawn = %s, want @a-2 from its own queued entry", name)
	}
}

// A lead's subagent that the queue predicted is a subagent at registration,
// even though the lead's spawner type is empty.
func TestSpawnOutcome_LeadSubagentIsSubagentAtRegistration(t *testing.T) {
	s := newModelCaptureTestServer(t)
	leadID := registerLead(t, s, "L")
	leadAgentCall(s, map[string]interface{}{"subagent_type": "general-purpose", "description": "sync"})
	leadSubagentStart(s, "general-purpose", "a-sync")
	name, rel := registered(t, s, "L", "a-sync")
	if name != "@general-purpose" || rel != "subagent" {
		t.Fatalf("lead subagent = %s/%s, want @general-purpose/subagent", name, rel)
	}
	e := waitForRosterEntry(t, s.obsStore, "L", "@general-purpose")
	if e.ParentRef == nil || *e.ParentRef != leadID || e.Backend != BackendSubagent {
		t.Fatalf("parent/backend = %v/%s, want lead %s/%s", e.ParentRef, e.Backend, leadID, BackendSubagent)
	}
}

// An unpredicted spawn (no queued Agent call, e.g. after a hookd restart) is
// registered as a teammate; its sidecar's spawnDepth corrects it.
func TestSpawnOutcome_UnpredictedLeadSubagentRelationshipHeals(t *testing.T) {
	old := selfHealMinSpacing
	selfHealMinSpacing = 0
	t.Cleanup(func() { selfHealMinSpacing = old })
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	dir := t.TempDir()
	child := filepath.Join(dir, "L")
	ev := hook.HookEvent{HookEventName: "SubagentStart", SessionID: "L", AgentType: "general-purpose", AgentID: "a-sync", TranscriptPath: child + ".jsonl"}
	s.resolveSubagentName(ev, map[string]interface{}{})
	s.dispatchObservability(ev, map[string]interface{}{})
	if _, rel := registered(t, s, "L", "a-sync"); rel != "teammate" {
		t.Fatalf("precondition: rel = %s before the sidecar, want teammate (the bug being healed)", rel)
	}

	writeSidecar(t, child, "a-sync", subagentMeta{SpawnDepth: 1, Description: "sync"})
	s.selfHealParentRef(context.Background(), hook.HookEvent{HookEventName: "PreToolUse", SessionID: "L", AgentType: "general-purpose", AgentID: "a-sync", ToolName: "Read", TranscriptPath: child + ".jsonl"}, "L|a-sync")
	if _, rel := registered(t, s, "L", "a-sync"); rel != "subagent" {
		t.Fatalf("rel after sidecar = %s, want subagent", rel)
	}
}

// The T4d050ccb sequence with a client that forwards no spawn result (an older
// or remote client): the queue alone must not hand the teammate's name to the
// unnamed subagent.
func TestSpawnOutcome_NameOnlyTeammateThenUnnamedSubagent_NoResultSignal(t *testing.T) {
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	leadAgentCall(s, map[string]interface{}{"name": "store", "subagent_type": "general-purpose"})
	leadAgentCall(s, map[string]interface{}{"subagent_type": "general-purpose", "description": "race probe"})
	leadSubagentStart(s, "general-purpose", "a-race")
	if name, rel := registered(t, s, "L", "a-race"); name != "@general-purpose" || rel != "subagent" {
		t.Fatalf("race probe = %s/%s, want @general-purpose/subagent", name, rel)
	}
}

// A genuine in-process teammate whose nickname equals a queued subagent_type
// is first taken for a subagent; its sidecar puts it back.
func TestSpawnOutcome_InProcessTeammateWithTypeLikeNicknameHeals(t *testing.T) {
	old := selfHealMinSpacing
	selfHealMinSpacing = 0
	t.Cleanup(func() { selfHealMinSpacing = old })
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	dir := t.TempDir()
	child := filepath.Join(dir, "L")
	leadAgentCall(s, map[string]interface{}{"subagent_type": "Explore"})
	ev := hook.HookEvent{HookEventName: "SubagentStart", SessionID: "L", AgentType: "Explore", AgentID: "a-tm", TranscriptPath: child + ".jsonl"}
	s.resolveSubagentName(ev, map[string]interface{}{})
	s.dispatchObservability(ev, map[string]interface{}{})
	writeSidecar(t, child, "a-tm", subagentMeta{TaskKind: taskKindInProcessTeammate, Description: "x"})
	s.selfHealParentRef(context.Background(), hook.HookEvent{HookEventName: "PreToolUse", SessionID: "L", AgentType: "Explore", AgentID: "a-tm", ToolName: "Read", TranscriptPath: child + ".jsonl"}, "L|a-tm")
	if _, rel := registered(t, s, "L", "a-tm"); rel != "teammate" {
		t.Fatalf("rel after in-process sidecar = %s, want teammate", rel)
	}
}

// T4d050ccb: an async subagent's SubagentStart in the lead's session arrives
// before its roster row exists and carried no session_root.
func TestSpawnOutcome_LeadSessionSubagentFirstEventRooted(t *testing.T) {
	f := newContractFixture(t, "shared")
	data := map[string]interface{}{}
	ev := hook.HookEvent{HookEventName: "SubagentStart", SessionID: contractLead, AgentType: "general-purpose", AgentID: "a-bg"}
	f.s.resolveSubagentName(ev, data)
	f.s.stampLineage(ev, data)
	if data["_session_root"] != contractLead || data["_team"] != "crew" {
		t.Fatalf("root/team = %v/%v, want %s/crew", data["_session_root"], data["_team"], contractLead)
	}
}
