package server

import (
	"context"
	"testing"
	"time"
)

func newRosterModelServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	s.obsStore = openTestObsStore(t)
	return stopHealsOnCleanup(t, s)
}

// waitRosterModel polls the roster row's model (written from detached
// goroutines) until it equals want or a 2s deadline elapses.
func waitRosterModel(t *testing.T, s *Server, sessionID, agent, want string) {
	t.Helper()
	ctx := context.Background()
	var got string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if id, err := s.obsStore.ResolveRosterID(ctx, sessionID, agent); err == nil {
			if e, err := s.obsStore.GetRosterEntry(ctx, id); err == nil {
				got = e.Model
				if got == want {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("roster (%s, %s) model = %q, want %q", sessionID, agent, got, want)
}

func spawnTeammate(t *testing.T, s *Server, leadSession, name, model string) {
	t.Helper()
	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Agent", "session_id": leadSession, "_model": "claude-sonnet-5-5",
		"tool_input": map[string]interface{}{"name": name, "team_name": "doughlab", "model": model, "prompt": "go"},
	})
}

func TestRosterModel_LeadFromOwnEvents(t *testing.T) {
	s := newRosterModelServer(t)
	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "UserPromptSubmit", "session_id": "L", "_model": "claude-sonnet-5-5",
	})
	waitRosterModel(t, s, "L", "", "claude-sonnet-5-5")
}

// A pane teammate is its own session, so its events' _model is its own. Its
// first event may predate any assistant turn: the spawn-time alias holds the
// row until a full id arrives, and a later empty value does not clear it.
func TestRosterModel_PaneTeammate(t *testing.T) {
	s := newRosterModelServer(t)
	spawnTeammate(t, s, "L", "PizzaHut", "opus")
	pane := func(model string) {
		body := map[string]interface{}{
			"hook_event_name": "PreToolUse", "tool_name": "Bash", "session_id": "P",
			"agent_type": "PizzaHut", "_parent_session_id": "L",
			"_agent_name": "@PizzaHut", "_agent_name_src": "argv",
		}
		if model != "" {
			body["_model"] = model
		}
		postRaw(t, s, body)
	}
	pane("")
	waitRosterModel(t, s, "P", "@PizzaHut", "opus")
	pane("claude-opus-5-5")
	waitRosterModel(t, s, "P", "@PizzaHut", "claude-opus-5-5")
	s.rosterLastSeen.clearAgent("P", "@PizzaHut")
	pane("")
	time.Sleep(100 * time.Millisecond)
	waitRosterModel(t, s, "P", "@PizzaHut", "claude-opus-5-5")
}

// An in-process teammate shares the lead's session and transcript, so its
// tool events carry the lead's model; only its SubagentStart speaks for it.
func TestRosterModel_InProcessTeammateIgnoresLeadModel(t *testing.T) {
	s := newRosterModelServer(t)
	spawnTeammate(t, s, "L", "chunk", "haiku")
	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Bash", "session_id": "L",
		"agent_type": "chunk", "agent_id": "a-chunk", "_model": "claude-sonnet-5-5",
	})
	waitRosterModel(t, s, "L", "@chunk", "haiku")

	s.rosterLastSeen.clearAgent("L", "@chunk")
	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Bash", "session_id": "L",
		"agent_type": "chunk", "agent_id": "a-chunk", "_model": "claude-sonnet-5-5",
	})
	time.Sleep(100 * time.Millisecond)
	waitRosterModel(t, s, "L", "@chunk", "haiku")

	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "SubagentStart", "session_id": "L",
		"agent_type": "chunk", "agent_id": "a-chunk", "_model": "claude-haiku-5-5",
	})
	waitRosterModel(t, s, "L", "@chunk", "claude-haiku-5-5")
}

// Without a spawn alias or SubagentStart, an in-process teammate's row stays
// empty rather than taking the lead's model.
func TestRosterModel_InProcessNoAliasStaysEmpty(t *testing.T) {
	s := newRosterModelServer(t)
	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Bash", "session_id": "L",
		"agent_type": "scout", "_model": "claude-sonnet-5-5",
	})
	e := waitForRosterEntry(t, s.obsStore, "L", "@scout")
	if e.Model != "" {
		t.Fatalf("in-process teammate took the lead's model %q", e.Model)
	}
}

func TestRosterModel_SubagentStartRecordsChildModel(t *testing.T) {
	s := newRosterModelServer(t)
	postRaw(t, s, map[string]interface{}{
		"hook_event_name": "SubagentStart", "session_id": "L",
		"agent_type": "Explore", "agent_id": "a-x", "_model": "claude-haiku-5-5",
	})
	waitRosterModel(t, s, "L", "@Explore", "claude-haiku-5-5")
}
