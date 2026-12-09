package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"encoding/json"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	"github.com/bmjdotnet/teamster/internal/store"
)

func TestRuntimeFromData(t *testing.T) {
	cases := []struct {
		name string
		data map[string]interface{}
		want string
	}{
		{"codex marker", map[string]interface{}{"_runtime": "codex"}, "codex"},
		{"absent", map[string]interface{}{}, "claude_code"},
		{"explicit claude", map[string]interface{}{"_runtime": "claude_code"}, "claude_code"},
		{"unknown", map[string]interface{}{"_runtime": "gemini"}, "claude_code"},
		{"wrong type", map[string]interface{}{"_runtime": 7}, "claude_code"},
		{"nil map", nil, "claude_code"},
	}
	for _, c := range cases {
		if got := runtimeFromData(c.data); got != c.want {
			t.Errorf("%s: runtimeFromData = %q, want %q", c.name, got, c.want)
		}
	}
}

func postHookEvent(t *testing.T, s *Server, body map[string]interface{}) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/event", bytes.NewReader(b))
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	s.handleEvent(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("event: %d %s", rec.Code, rec.Body.String())
	}
}

func waitSession(t *testing.T, s *Server, sid string) store.Session {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		sess, err := s.obsStore.GetSession(context.Background(), store.SessionKey{SessionID: sid})
		if err == nil {
			return sess
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s never appeared: %v", sid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func rosterRuntime(t *testing.T, s *Server, sid string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, err := s.obsStore.ListRosterEntries(context.Background(), store.RosterFilter{SessionID: sid})
		if err == nil && len(entries) > 0 {
			return entries[0].Runtime
		}
		if time.Now().After(deadline) {
			t.Fatalf("no roster entry for %s: %v", sid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHookEvent_CodexMarkerStampsSessionAndRosterCodex(t *testing.T) {
	s := newOrphanTestServer(t)
	postHookEvent(t, s, map[string]interface{}{
		"hook_event_name": "UserPromptSubmit", "session_id": "thr-codex", "_runtime": "codex", "_host": "winbox",
	})
	if got := waitSession(t, s, "thr-codex").Runtime; got != "codex" {
		t.Fatalf("sessions.runtime = %q, want codex", got)
	}
	if got := rosterRuntime(t, s, "thr-codex"); got != "codex" {
		t.Fatalf("agent_roster.runtime = %q, want codex", got)
	}
}

func TestHookEvent_UnmarkedEventStaysClaudeCode(t *testing.T) {
	s := newOrphanTestServer(t)
	postHookEvent(t, s, map[string]interface{}{
		"hook_event_name": "UserPromptSubmit", "session_id": "sess-claude", "_host": "hubhost",
	})
	if got := waitSession(t, s, "sess-claude").Runtime; got != "claude_code" {
		t.Fatalf("sessions.runtime = %q, want claude_code", got)
	}
}

func TestHookEvent_DoesNotOverwriteCodexFromSessionEndpoint(t *testing.T) {
	s := newOrphanTestServer(t)
	body, _ := json.Marshal(SessionRow{SessionID: "thr-x", Host: "winbox", Runtime: "codex", Model: "gpt-6.1-terra"})
	rec := httptest.NewRecorder()
	s.handleSession(rec, httptest.NewRequest(http.MethodPost, "/session", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("session: %d %s", rec.Code, rec.Body.String())
	}
	postHookEvent(t, s, map[string]interface{}{
		"hook_event_name": "PreToolUse", "tool_name": "Bash", "session_id": "thr-x", "_runtime": "codex", "_host": "winbox",
	})
	time.Sleep(200 * time.Millisecond)
	if got := waitSession(t, s, "thr-x").Runtime; got != "codex" {
		t.Fatalf("sessions.runtime after hook event = %q, want codex", got)
	}
	if got := rosterRuntime(t, s, "thr-x"); got != "codex" {
		t.Fatalf("agent_roster.runtime after hook event = %q, want codex", got)
	}
}

func seedRoster(t *testing.T, s *Server, sid, agent, rid string) {
	t.Helper()
	now := time.Now().UTC()
	if err := s.obsStore.UpsertRosterEntry(context.Background(), store.RosterEntry{
		RosterID: rid, SessionID: &sid, AgentName: agent, Host: "hub01", Runtime: "codex",
		Relationship: "lead", CreatedAt: now, BoundAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHandleContextReport_LinksRosterIDOnFirstReport(t *testing.T) {
	s := newOrphanTestServer(t)
	gs := newFakeGaugeStore()
	s.gaugeStore = gs
	seedRoster(t, s, "thr-1", "", "rid-1")
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "thr-1", "host": "hub01", "runtime": "codex", "context_source": "codex_appserver",
		"context_window_size": 258_400, "used_percentage": 10.0, "total_input_tokens": 25_840,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	row, found, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "thr-1"})
	if !found || row.RosterID == nil || *row.RosterID != "rid-1" {
		t.Fatalf("roster_id = %v (found=%v), want rid-1", row.RosterID, found)
	}
}

func TestHandleContextReport_NoRosterYetLinksOnALaterReport(t *testing.T) {
	s := newOrphanTestServer(t)
	gs := newFakeGaugeStore()
	s.gaugeStore = gs
	report := map[string]interface{}{
		"session_id": "thr-2", "host": "hub01",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
	}
	postContextReport(t, s, report)
	row, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "thr-2"})
	if row.RosterID != nil {
		t.Fatalf("roster_id = %v before any roster row, want nil", *row.RosterID)
	}
	seedRoster(t, s, "thr-2", "", "rid-2")
	postContextReport(t, s, report)
	row, _, _ = gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "thr-2"})
	if row.RosterID == nil || *row.RosterID != "rid-2" {
		t.Fatalf("roster_id = %v after the roster row appeared, want rid-2", row.RosterID)
	}
}

func TestHandleContextReport_KeepsExistingRosterID(t *testing.T) {
	s := newOrphanTestServer(t)
	gs := newFakeGaugeStore()
	s.gaugeStore = gs
	seedRoster(t, s, "thr-3", "", "rid-new")
	old := "rid-old"
	if err := gs.Upsert(context.Background(), gauge.GaugeRow{
		Host: "hub01", SessionID: "thr-3", Runtime: "codex", RosterID: &old, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	postContextReport(t, s, map[string]interface{}{
		"session_id": "thr-3", "host": "hub01",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
	})
	row, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "thr-3"})
	if row.RosterID == nil || *row.RosterID != "rid-old" {
		t.Fatalf("roster_id = %v, want rid-old kept", row.RosterID)
	}
}

func TestHandleContextReport_NoObsStoreStillWrites(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "thr-4", "host": "hub01",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
}

// A roster row swept and recreated under a new roster_id must not have its dead
// predecessor's id stamped from the link cache, whether the re-registration goes
// through upsertRoster (invalidation) or the entry simply ages out (TTL).
func TestHandleContextReport_RosterLinkNotStaleAfterSweepAndResume(t *testing.T) {
	s := newOrphanTestServer(t)
	gs := newFakeGaugeStore()
	s.gaugeStore = gs
	ctx := context.Background()
	seedRoster(t, s, "thr-sw", "", "rid-old")
	report := func(host string) {
		postContextReport(t, s, map[string]interface{}{
			"session_id": "thr-sw", "host": host,
			"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
		})
	}
	ridOf := func(host string) string {
		row, _, _ := gs.Get(ctx, gauge.GaugeKey{Host: host, SessionID: "thr-sw"})
		if row.RosterID == nil {
			return ""
		}
		return *row.RosterID
	}
	report("hub01")
	if got := ridOf("hub01"); got != "rid-old" {
		t.Fatalf("first link = %q, want rid-old", got)
	}

	raw := s.obsStore.(store.RawExecutor)
	if _, err := raw.ExecRaw(ctx, `DELETE FROM agent_roster WHERE session_id = ?`, "thr-sw"); err != nil {
		t.Fatal(err)
	}
	sid := "thr-sw"
	now := time.Now().UTC()
	if err := s.upsertRoster(ctx, store.RosterEntry{
		RosterID: "rid-new", SessionID: &sid, Host: "hub01", Runtime: "codex",
		Relationship: "lead", CreatedAt: now, BoundAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	report("hub02")
	if got := ridOf("hub02"); got != "rid-new" {
		t.Fatalf("after sweep and re-register roster_id = %q, want rid-new", got)
	}

	if _, err := raw.ExecRaw(ctx, `DELETE FROM agent_roster WHERE session_id = ?`, "thr-sw"); err != nil {
		t.Fatal(err)
	}
	if err := s.obsStore.UpsertRosterEntry(ctx, store.RosterEntry{
		RosterID: "rid-newer", SessionID: &sid, Host: "hub01", Runtime: "codex",
		Relationship: "lead", CreatedAt: now, BoundAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	s.gaugeRosterIDs.Store(rosterLinkKey("thr-sw", ""), cachedRosterID{rid: "rid-new", at: time.Now().Add(-2 * rosterLinkTTL)})
	report("hub03")
	if got := ridOf("hub03"); got != "rid-newer" {
		t.Fatalf("after TTL expiry roster_id = %q, want rid-newer", got)
	}
}

func TestHookEvent_CodexSubagentStartRuntime(t *testing.T) {
	s := newOrphanTestServer(t)
	postHookEvent(t, s, map[string]interface{}{
		"hook_event_name": "UserPromptSubmit", "session_id": "thr-sub", "_runtime": "codex", "_host": "winbox",
	})
	waitSession(t, s, "thr-sub")
	postHookEvent(t, s, map[string]interface{}{
		"hook_event_name": "SubagentStart", "session_id": "thr-sub", "agent_id": "a1", "agent_type": "worker",
		"_runtime": "codex", "_host": "winbox",
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, _ := s.obsStore.ListRosterEntries(context.Background(), store.RosterFilter{SessionID: "thr-sub"})
		if len(entries) >= 2 {
			for _, e := range entries {
				if e.Runtime != "codex" {
					t.Fatalf("roster %q runtime = %q, want codex", e.AgentName, e.Runtime)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("subagent roster row never appeared: %+v", entries)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, e := range func() []store.RosterEntry {
		es, _ := s.obsStore.ListRosterEntries(context.Background(), store.RosterFilter{SessionID: "thr-sub"})
		return es
	}() {
		sess, err := s.obsStore.GetSession(context.Background(), store.SessionKey{SessionID: "thr-sub", AgentName: e.AgentName})
		if err == nil && sess.Runtime != "codex" {
			t.Fatalf("session %q runtime = %q, want codex", e.AgentName, sess.Runtime)
		}
	}
}
