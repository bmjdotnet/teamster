package server

import (
	"testing"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// Regressions from the chunk live runs R3 and R5 (2026-11-08, build 0ab26a2).

func paneEvent(f *contractFixture, ev hook.HookEvent, data map[string]interface{}) map[string]interface{} {
	if data == nil {
		data = map[string]interface{}{}
	}
	f.s.resolveSubagentName(ev, data)
	f.s.stampLineage(ev, data)
	f.s.learnSessionRoot(ev.SessionID, data)
	f.s.dispatchObservability(ev, data)
	return data
}

// R5: a pane teammate's named Agent call is refused by Claude Code ("Teammates
// cannot spawn other teammates"), and the model retries without a name. The
// refused call's queued entry must not name the subagent the retry spawns.
func TestFailedAgentCallDoesNotNameNextSpawn(t *testing.T) {
	f := newContractFixture(t, "separate")
	sid := f.spawnTeammate("probe")
	named := map[string]interface{}{"name": "helper-probe", "subagent_type": "general-purpose", "description": "Probe helper"}
	unnamed := map[string]interface{}{"subagent_type": "general-purpose", "description": "Probe helper"}

	paneEvent(f, hook.HookEvent{HookEventName: "PreToolUse", SessionID: sid, AgentType: "general-purpose", ToolName: "Agent", ToolInput: named}, paneArgv("probe"))
	paneEvent(f, hook.HookEvent{HookEventName: "PostToolUseFailure", SessionID: sid, AgentType: "general-purpose", ToolName: "Agent", ToolInput: named}, paneArgv("probe"))
	paneEvent(f, hook.HookEvent{HookEventName: "PreToolUse", SessionID: sid, AgentType: "general-purpose", ToolName: "Agent", ToolInput: unnamed}, paneArgv("probe"))
	paneEvent(f, hook.HookEvent{HookEventName: "SubagentStart", SessionID: sid, AgentType: "general-purpose", AgentID: "a-helper"}, nil)

	f.s.regMu.Lock()
	got := f.s.instanceRegistry[sid+"|a-helper"].name
	f.s.regMu.Unlock()
	if got != "@general-purpose" {
		t.Fatalf("subagent registered as %q, want @general-purpose (the refused named call's entry named it)", got)
	}
	e := waitForRosterEntry(t, f.s.obsStore, sid, "@general-purpose")
	if e.ParentRef == nil {
		t.Fatal("subagent lost its parent: the retry's own entry must still resolve the spawner")
	}
}

// R3: the first event of a pane teammate's subagent is its SubagentStart. The
// argv guard rightly refuses to lend it the teammate's identity, and it has no
// roster row yet, so it carried no session_root. The teammate's own earlier
// events already proved the session's root.
func TestPaneSubagentFirstEventCarriesLeadRoot(t *testing.T) {
	f := newContractFixture(t, "separate")
	sid := paneSession("store")
	first := paneEvent(f, hook.HookEvent{HookEventName: "PreToolUse", SessionID: sid, AgentType: "general-purpose", ToolName: "Read"}, paneArgv("store"))
	if first["_session_root"] != contractLead {
		t.Fatalf("precondition: teammate event root = %v, want %s", first["_session_root"], contractLead)
	}

	start := paneEvent(f, hook.HookEvent{HookEventName: "SubagentStart", SessionID: sid, AgentType: "general-purpose", AgentID: "a-helper"}, nil)
	if start["_session_root"] != contractLead {
		t.Fatalf("subagent SubagentStart root = %v, want the lead %s", start["_session_root"], contractLead)
	}
}
