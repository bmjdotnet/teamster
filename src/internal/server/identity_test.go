package server

import (
	"testing"

	"github.com/bmjdotnet/teamster/internal/hook"
)

func TestResolveIdentity_SharedSession(t *testing.T) {
	id := resolveIdentity(hook.HookEvent{SessionID: "lead-1", AgentType: "scout"}, map[string]interface{}{})
	if id.Backend != BackendInProcess || id.Relationship != "teammate" || id.AgentName != "@scout" {
		t.Fatalf("got %+v", id)
	}
}

func TestResolveIdentity_SeparateSession(t *testing.T) {
	id := resolveIdentity(hook.HookEvent{SessionID: "pane-2", AgentType: "scout"},
		map[string]interface{}{"_parent_session_id": "lead-1"})
	if id.Backend != BackendPane || id.Relationship != "teammate" || id.Source != "argv" {
		t.Fatalf("got %+v", id)
	}
}

func TestResolveIdentity_Lead(t *testing.T) {
	id := resolveIdentity(hook.HookEvent{SessionID: "lead-1"}, map[string]interface{}{})
	if id.Backend != BackendLead || id.Relationship != "lead" || id.AgentName != "" {
		t.Fatalf("got %+v", id)
	}
}

func TestResolveIdentity_Subagent(t *testing.T) {
	id := resolveIdentity(hook.HookEvent{SessionID: "lead-1", AgentType: "general-purpose"},
		map[string]interface{}{"_spawner_type": "scout"})
	if id.Backend != BackendSubagent || id.Relationship != "subagent" || id.ParentAgent != "@scout" {
		t.Fatalf("got %+v", id)
	}
}

func TestResolveIdentity_NonDegeneracy(t *testing.T) {
	a := resolveIdentity(hook.HookEvent{SessionID: "lead-1", AgentType: "scout"}, map[string]interface{}{})
	b := resolveIdentity(hook.HookEvent{SessionID: "lead-1", AgentType: "builder"}, map[string]interface{}{})
	if a.AgentName == b.AgentName {
		t.Fatalf("two teammates resolved to same name %q", a.AgentName)
	}
}

func TestResolveIdentity_LeadWithParentSessionID(t *testing.T) {
	id := resolveIdentity(hook.HookEvent{SessionID: "lead-1"},
		map[string]interface{}{"_parent_session_id": "other-session"})
	if id.Backend != BackendLead || id.Relationship != "lead" {
		t.Fatalf("lead with stray _parent_session_id misclassified: %+v", id)
	}
}

func TestResolveIdentity_DualFixtureContract(t *testing.T) {
	ip := resolveIdentity(hook.HookEvent{SessionID: "lead-1", AgentType: "scout"}, map[string]interface{}{})
	pane := resolveIdentity(hook.HookEvent{SessionID: "pane-2", AgentType: "scout"},
		map[string]interface{}{"_parent_session_id": "lead-1"})
	if ip.Relationship != "teammate" || pane.Relationship != "teammate" {
		t.Fatalf("relationship mismatch: %+v %+v", ip, pane)
	}
	if ip.Backend != BackendInProcess || pane.Backend != BackendPane {
		t.Fatalf("backend mismatch: %+v %+v", ip, pane)
	}
	if ip.AgentName != pane.AgentName {
		t.Fatalf("name mismatch: %q vs %q", ip.AgentName, pane.AgentName)
	}
}
