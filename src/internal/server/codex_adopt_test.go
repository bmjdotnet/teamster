package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

const adoptThread = "01a2453a-4385-72a3-bd8e-8812f726ecac"

func postCodexSession(t *testing.T, s *Server, row SessionRow) {
	t.Helper()
	b, _ := json.Marshal(row)
	rec := httptest.NewRecorder()
	s.handleSession(rec, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(b)))
	if rec.Code != http.StatusOK {
		t.Fatalf("session: %d %s", rec.Code, rec.Body.String())
	}
}

func codexSubagentRow(sid, name, agentID string) SessionRow {
	return SessionRow{SessionID: sid, AgentName: name, Host: "winbox", Runtime: "codex",
		Relationship: "subagent", AgentID: agentID}
}

func codexRosterNames(t *testing.T, s *Server, sid string) map[string]string {
	t.Helper()
	entries, err := s.obsStore.ListRosterEntries(context.Background(), store.RosterFilter{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		out[e.AgentName] = e.AgentID
	}
	return out
}

func waitRosterName(t *testing.T, s *Server, sid, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := codexRosterNames(t, s, sid)[name]; ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("roster row %q never appeared for %s: %v", name, sid, codexRosterNames(t, s, sid))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func codexToolEvent(sid, agentType, agentID string) map[string]interface{} {
	return map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Bash", "session_id": sid,
		"agent_id": agentID, "agent_type": agentType, "_runtime": "codex", "_host": "winbox",
	}
}

func TestCodexAdopt_HookFirstThenSession(t *testing.T) {
	s := newOrphanTestServer(t)
	sid := "root-hf"
	postHookEvent(t, s, codexToolEvent(sid, "lan_builder", adoptThread))
	waitRosterName(t, s, sid, "@lan_builder")
	roleID, _ := s.obsStore.ResolveRosterID(context.Background(), sid, "@lan_builder")

	postCodexSession(t, s, codexSubagentRow(sid, "@Pauli", adoptThread))

	names := codexRosterNames(t, s, sid)
	if _, still := names["@lan_builder"]; still {
		t.Fatalf("role row survived adoption: %v", names)
	}
	if names["@Pauli"] != adoptThread {
		t.Fatalf("nickname row missing or wrong agent_id: %v", names)
	}
	if rid, _ := s.obsStore.ResolveRosterID(context.Background(), sid, "@Pauli"); rid != roleID {
		t.Fatalf("roster_id changed on adoption: %q -> %q", roleID, rid)
	}
	if _, err := s.obsStore.GetSession(context.Background(), store.SessionKey{SessionID: sid, AgentName: "@lan_builder"}); err == nil {
		t.Fatal("role sessions row survived adoption")
	}

	postHookEvent(t, s, codexToolEvent(sid, "lan_builder", adoptThread))
	time.Sleep(200 * time.Millisecond)
	if _, ok := codexRosterNames(t, s, sid)["@lan_builder"]; ok {
		t.Fatalf("a later hook event re-created the role row: %v", codexRosterNames(t, s, sid))
	}
}

func TestCodexAdopt_SessionFirstThenHook(t *testing.T) {
	s := newOrphanTestServer(t)
	sid := "root-sf"
	postCodexSession(t, s, codexSubagentRow(sid, "@Pauli", adoptThread))
	postHookEvent(t, s, codexToolEvent(sid, "lan_builder", adoptThread))
	time.Sleep(300 * time.Millisecond)
	names := codexRosterNames(t, s, sid)
	if _, ok := names["@lan_builder"]; ok {
		t.Fatalf("hook path created a second row for a registered agent_id: %v", names)
	}
	if names["@Pauli"] != adoptThread {
		t.Fatalf("nickname row lost: %v", names)
	}
}

func TestCodexAdopt_MissCacheRaceDoesNotCreateSecondRow(t *testing.T) {
	s := newOrphanTestServer(t)
	sid := "root-race"
	s.agentNameCache.put(sid+"|"+adoptThread, "", false, time.Now())
	postCodexSession(t, s, codexSubagentRow(sid, "@Pauli", adoptThread))
	s.agentNameCache.put(sid+"|"+adoptThread, "", false, time.Now())
	postHookEvent(t, s, codexToolEvent(sid, "lan_builder", adoptThread))
	time.Sleep(300 * time.Millisecond)
	if _, ok := codexRosterNames(t, s, sid)["@lan_builder"]; ok {
		t.Fatalf("stale miss cache produced a duplicate role row: %v", codexRosterNames(t, s, sid))
	}
}

func TestCodexAdopt_NeverAdoptsAnotherAgentIDsRow(t *testing.T) {
	s := newOrphanTestServer(t)
	sid := "root-other"
	postHookEvent(t, s, codexToolEvent(sid, "lan_specialist", "thread-A"))
	waitRosterName(t, s, sid, "@lan_specialist")

	postCodexSession(t, s, codexSubagentRow(sid, "@Bohr", "thread-B"))

	names := codexRosterNames(t, s, sid)
	if names["@lan_specialist"] != "thread-A" || names["@Bohr"] != "thread-B" {
		t.Fatalf("rows crossed: %v", names)
	}
}

func TestCodexAdopt_ExistingNicknameRowReleasesRoleBinding(t *testing.T) {
	s := newOrphanTestServer(t)
	sid := "root-both"
	ctx := context.Background()
	now := time.Now().UTC()
	for i, name := range []string{"@lan_test", "@McClintock"} {
		created := now.Add(time.Duration(i) * time.Second)
		rid := "r-" + name
		if err := s.obsStore.UpsertRosterEntry(ctx, store.RosterEntry{
			RosterID: rid, SessionID: &sid, AgentName: name, Host: "winbox", Runtime: "codex",
			Relationship: "subagent", AgentID: adoptThread, CreatedAt: created, BoundAt: &created,
		}); err != nil {
			t.Fatal(err)
		}
	}
	postCodexSession(t, s, codexSubagentRow(sid, "@McClintock", adoptThread))
	if name, err := s.obsStore.ResolveByAgentID(ctx, sid, adoptThread); err != nil || name != "@McClintock" {
		t.Fatalf("ResolveByAgentID = %q, %v; want @McClintock", name, err)
	}
}

func TestCodexAdopt_ClaudeSessionsUntouched(t *testing.T) {
	s := newOrphanTestServer(t)
	sid := "root-claude"
	postHookEvent(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Bash", "session_id": sid,
		"agent_id": "cc-agent-1", "agent_type": "worker", "_host": "hubhost",
	})
	waitRosterName(t, s, sid, "@worker")
	row := codexSubagentRow(sid, "@Other", "cc-agent-1")
	row.Runtime = "claude_code"
	postCodexSession(t, s, row)
	if _, ok := codexRosterNames(t, s, sid)["@worker"]; !ok {
		t.Fatalf("a non-codex /session must not rename a hook row: %v", codexRosterNames(t, s, sid))
	}
}

func TestCodexAdopt_SubagentStartFirstKeepsNicknameAfterAdoption(t *testing.T) {
	s := newOrphanTestServer(t)
	sid := "root-ss"
	postHookEvent(t, s, map[string]interface{}{"hook_event_name": "UserPromptSubmit", "session_id": sid, "_runtime": "codex", "_host": "winbox"})
	waitSession(t, s, sid)
	postHookEvent(t, s, map[string]interface{}{"hook_event_name": "SubagentStart", "session_id": sid,
		"agent_id": adoptThread, "agent_type": "lan_builder", "_runtime": "codex", "_host": "winbox"})
	waitRosterName(t, s, sid, "@lan_builder")

	postCodexSession(t, s, codexSubagentRow(sid, "@Pauli", adoptThread))

	s.regMu.Lock()
	got := s.instanceRegistry[sid+"|"+adoptThread].name
	s.regMu.Unlock()
	if got != "@Pauli" {
		t.Fatalf("instanceRegistry name = %q, want @Pauli", got)
	}
	s.rosterLastSeen.mu.Lock()
	s.rosterLastSeen.state = nil
	s.rosterLastSeen.mu.Unlock()
	postHookEvent(t, s, codexToolEvent(sid, "lan_builder", adoptThread))
	postHookEvent(t, s, map[string]interface{}{"hook_event_name": "SubagentStart", "session_id": sid,
		"agent_id": adoptThread, "agent_type": "lan_builder", "_runtime": "codex", "_host": "winbox"})
	time.Sleep(400 * time.Millisecond)
	if _, err := s.obsStore.GetSession(context.Background(), store.SessionKey{SessionID: sid, AgentName: "@lan_builder"}); err == nil {
		t.Fatal("role sessions row re-created after adoption")
	}
	if _, ok := codexRosterNames(t, s, sid)["@lan_builder"]; ok {
		t.Fatalf("role roster row re-created: %v", codexRosterNames(t, s, sid))
	}
}
