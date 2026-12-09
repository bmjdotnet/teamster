package server

import (
	"testing"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// A teammate spawn is an Agent-tool call too, so it queued a (session,
// subagent_type) FIFO entry carrying the teammate's name. Nothing ever consumed
// it: an in-process teammate's SubagentStart carries its nickname as agent_type,
// and a pane teammate never fires SubagentStart in the lead's session. The next
// same-type Agent-tool subagent of the lead then popped that entry and was
// registered under the teammate's name.

func leadAgentCall(s *Server, input map[string]interface{}) {
	s.resolveSubagentName(hook.HookEvent{HookEventName: "PreToolUse", SessionID: "L", ToolName: "Agent", ToolInput: input}, map[string]interface{}{})
}

func leadSubagentStart(s *Server, agentType, agentID string) {
	ev := hook.HookEvent{HookEventName: "SubagentStart", SessionID: "L", AgentType: agentType, AgentID: agentID}
	data := map[string]interface{}{}
	s.resolveSubagentName(ev, data)
	s.dispatchObservability(ev, data)
}

func assertSubagentName(t *testing.T, s *Server, agentID, want string) {
	t.Helper()
	s.regMu.Lock()
	got := s.instanceRegistry["L|"+agentID].name
	s.regMu.Unlock()
	if got != want {
		t.Fatalf("subagent %s registered as %q, want %q (a teammate's leftover spawn entry named it)", agentID, got, want)
	}
}

func TestTeammateSpawnDoesNotNameLaterSubagent(t *testing.T) {
	cases := []struct {
		name  string
		spawn map[string]interface{}
		start func(s *Server)
	}{
		{"in-process teammate", map[string]interface{}{"name": "store", "team_name": "crew"},
			func(s *Server) { leadSubagentStart(s, "store", "a-store") }},
		{"in-process teammate spawned without team_name", map[string]interface{}{"name": "store"},
			func(s *Server) { leadSubagentStart(s, "store", "a-store") }},
		{"pane teammate", map[string]interface{}{"name": "store", "team_name": "crew"},
			func(s *Server) {
				ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "pane-store", AgentType: "general-purpose", ToolName: "Read"}
				data := map[string]interface{}{"_agent_name": "@store", "_agent_name_src": "argv", "_parent_session_id": "L"}
				s.resolveSubagentName(ev, data)
				s.dispatchObservability(ev, data)
				waitForRosterEntry(t, s.obsStore, "pane-store", "@store")
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newModelCaptureTestServer(t)
			registerLead(t, s, "L")
			leadAgentCall(s, tc.spawn)
			tc.start(s)

			leadAgentCall(s, map[string]interface{}{"description": "look around"})
			leadSubagentStart(s, "general-purpose", "a-sub")
			assertSubagentName(t, s, "a-sub", "@general-purpose")
		})
	}
}

// The spawn entry a teammate consumes must be its own: a queued subagent spawn
// of the same type still names its subagent.
func TestTeammateSpawnLeavesOtherEntriesQueued(t *testing.T) {
	s := newModelCaptureTestServer(t)
	registerLead(t, s, "L")
	leadAgentCall(s, map[string]interface{}{"name": "scout", "description": "scout around"})
	leadAgentCall(s, map[string]interface{}{"name": "store"})
	leadSubagentStart(s, "store", "a-store")

	leadSubagentStart(s, "general-purpose", "a-scout")
	assertSubagentName(t, s, "a-scout", "@scout")
}
