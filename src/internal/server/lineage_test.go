package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/store"
)

func putRoster(t *testing.T, s *Server, id, session, agent, team, parent string) {
	t.Helper()
	sid := session
	e := store.RosterEntry{
		RosterID: id, SessionID: &sid, AgentName: agent, Host: "testhost",
		Runtime: "claude_code", Relationship: "teammate", TeamName: team,
		CreatedAt: time.Now().UTC(),
	}
	if agent == "" {
		e.Relationship = "lead"
	}
	if parent != "" {
		e.ParentRef = &parent
	}
	if err := s.obsStore.UpsertRosterEntry(context.Background(), e); err != nil {
		t.Fatalf("upsert roster %s: %v", id, err)
	}
}

func TestStampLineage_SeparateSessionTeammateGetsLeadRootAndTeam(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "alpha", "")
	putRoster(t, s, "rid-mate", "sess-mate", "@warden", "", "rid-lead")

	data := map[string]interface{}{"_agent_name": "@warden"}
	s.stampLineage(hook.HookEvent{SessionID: "sess-mate", AgentType: "warden"}, data)

	if got := data["_session_root"]; got != "sess-lead" {
		t.Errorf("_session_root = %v, want sess-lead", got)
	}
	if got := data["_team"]; got != "alpha" {
		t.Errorf("_team = %v, want alpha (the root's team, not the teammate's own empty one)", got)
	}
}

func TestStampLineage_NoParentRootIsOwnSession(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "alpha", "")

	data := map[string]interface{}{}
	s.stampLineage(hook.HookEvent{SessionID: "sess-lead"}, data)

	if got := data["_session_root"]; got != "sess-lead" {
		t.Errorf("_session_root = %v, want sess-lead", got)
	}
	if got := data["_team"]; got != "alpha" {
		t.Errorf("_team = %v, want alpha", got)
	}
}

func TestStampLineage_SharedSessionTeammate(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "alpha", "")
	putRoster(t, s, "rid-mate", "sess-lead", "@ctop", "", "")

	data := map[string]interface{}{}
	s.stampLineage(hook.HookEvent{SessionID: "sess-lead", AgentType: "ctop"}, data)

	if got := data["_session_root"]; got != "sess-lead" {
		t.Errorf("_session_root = %v, want sess-lead", got)
	}
	// Hub teammate with nil parent_ref is its own root, so the team is its own row's (empty): absent, not "?".
	if _, present := data["_team"]; present {
		t.Errorf("_team = %v, want absent when the root row has no team", data["_team"])
	}
}

func TestStampLineage_CyclicChainTerminates(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-a", "sess-a", "@a", "", "rid-b")
	putRoster(t, s, "rid-b", "sess-b", "@b", "", "rid-a")

	data := map[string]interface{}{}
	s.stampLineage(hook.HookEvent{SessionID: "sess-a", AgentType: "a"}, data)

	if got := data["_session_root"]; got != "sess-a" {
		t.Errorf("_session_root = %v, want sess-a (cycle keeps the row in its own session)", got)
	}
}

func TestStampLineage_DiscardsClientSuppliedValues(t *testing.T) {
	s := newModelCaptureTestServer(t)
	data := map[string]interface{}{"_session_root": "forged", "_team": "forged"}
	s.stampLineage(hook.HookEvent{SessionID: "sess-x"}, data)

	if got, present := data["_session_root"]; present {
		t.Errorf("_session_root = %v, want absent (forged value must not survive, unresolved stays unset)", got)
	}
	if _, present := data["_team"]; present {
		t.Errorf("_team = %v, want absent", data["_team"])
	}
}

func TestStampLineage_FirstEventFallsBackToMacOSHints(t *testing.T) {
	s := newModelCaptureTestServer(t)
	data := map[string]interface{}{
		"_agent_name":        "@studio",
		"_parent_session_id": "sess-lead",
	}
	s.stampLineage(hook.HookEvent{SessionID: "sess-studio", AgentType: "studio"}, data)

	if got := data["_session_root"]; got != "sess-lead" {
		t.Errorf("_session_root = %v, want sess-lead from _parent_session_id", got)
	}
	if _, present := data["_team"]; present {
		t.Errorf("_team = %v, want absent: no roster row, and no client hint supplies a team", data["_team"])
	}
}

func TestBuildRecordEmitsSessionRootAndTeam(t *testing.T) {
	s := newModelCaptureTestServer(t)
	rec := s.buildRecord(map[string]interface{}{
		"hook_event_name": "PreToolUse",
		"session_id":      "11111111-2222-3333-4444-555555555555",
		"_session_root":   "99999999-2222-3333-4444-555555555555",
		"_team":           "alpha",
	})
	if rec["session_root"] != "99999999-2222-3333-4444-555555555555" {
		t.Errorf("session_root = %v", rec["session_root"])
	}
	if rec["team"] != "alpha" {
		t.Errorf("team = %v", rec["team"])
	}
	if rec["session"] != "11111111-222" || rec["session_full"] != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("session/session_full changed: %v / %v", rec["session"], rec["session_full"])
	}

	bare := s.buildRecord(map[string]interface{}{"hook_event_name": "PreToolUse", "session_id": "s"})
	if _, ok := bare["session_root"]; ok {
		t.Errorf("session_root present with no stamp")
	}
	if _, ok := bare["team"]; ok {
		t.Errorf("team present with no stamp")
	}
}

// A resolved roster row with a nil parent_ref is absence of evidence; the
// macOS client's --parent-session-id is positive evidence and must win.
func TestStampLineage_ParentHintBeatsUnlinkedRosterRow(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-mate", "sess-mate", "@studio", "", "")

	data := map[string]interface{}{"_agent_name": "@studio", "_parent_session_id": "sess-lead"}
	s.stampLineage(hook.HookEvent{SessionID: "sess-mate", AgentType: "studio"}, data)

	if got := data["_session_root"]; got != "sess-lead" {
		t.Errorf("_session_root = %v, want sess-lead (hint) not the unlinked row's own session", got)
	}
}

// Roster writes must invalidate cached stamps so the fix is visible at once.
func TestStampLineage_CacheFlushedByRosterWrite(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "", "")
	putRoster(t, s, "rid-mate", "sess-mate", "@w", "", "")

	first := map[string]interface{}{"_agent_name": "@w"}
	s.stampLineage(hook.HookEvent{SessionID: "sess-mate", AgentType: "w"}, first)
	if got := first["_session_root"]; got != "sess-mate" {
		t.Fatalf("precondition: unlinked row is its own root, got %v", got)
	}

	lead := "rid-lead"
	sid := "sess-mate"
	if err := s.upsertRoster(context.Background(), store.RosterEntry{
		RosterID: "rid-mate", SessionID: &sid, AgentName: "@w", Host: "testhost",
		Runtime: "claude_code", Relationship: "teammate", ParentRef: &lead, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	second := map[string]interface{}{"_agent_name": "@w"}
	s.stampLineage(hook.HookEvent{SessionID: "sess-mate", AgentType: "w"}, second)
	if got := second["_session_root"]; got != "sess-lead" {
		t.Errorf("_session_root after parent_ref write = %v, want sess-lead (stale cache?)", got)
	}
}

func TestIsPreEnriched(t *testing.T) {
	if !isPreEnriched(map[string]interface{}{"tag": "READ", "display": "x"}) {
		t.Error("tag+display should be pre-enriched")
	}
	if isPreEnriched(map[string]interface{}{"tag": "READ"}) || isPreEnriched(map[string]interface{}{}) {
		t.Error("partial or empty should not be pre-enriched")
	}
}

func rosterTeam(t *testing.T, s *Server, session, agent string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rid, err := s.obsStore.ResolveRosterID(context.Background(), session, agent); err == nil {
			e, _ := s.obsStore.GetRosterEntry(context.Background(), rid)
			return e.TeamName
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no roster row for (%s,%q)", session, agent)
	return ""
}

// The #43 sequence: the lead's registered team survives in sessions.team_name
// after its roster row is swept. A lead that re-registers comes back with it,
// and a teammate registering afterwards inherits it instead of the argv auto name.
func TestReRegisteredLeadAndTeammateKeepRegisteredTeam(t *testing.T) {
	s := newModelCaptureTestServer(t)
	ctx := context.Background()
	if err := s.obsStore.UpsertSession(ctx, store.Session{
		SessionID: "sess-lead", AgentName: "", Host: "testhost", Username: "u",
		Status: store.SessionStatusActive, Runtime: "claude_code", TeamName: "brainwright",
	}); err != nil {
		t.Fatal(err)
	}
	// no roster row for the lead: it was swept.

	s.dispatchObservability(hook.HookEvent{HookEventName: "UserPromptSubmit", SessionID: "sess-lead"}, map[string]interface{}{})
	if got := rosterTeam(t, s, "sess-lead", ""); got != "brainwright" {
		t.Fatalf("re-registered lead team_name = %q, want brainwright", got)
	}

	s.dispatchObservability(hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-warden", AgentType: "warden"},
		map[string]interface{}{
			"_agent_name": "@warden", "_parent_session_id": "sess-lead",
		})
	if got := rosterTeam(t, s, "sess-warden", "@warden"); got != "brainwright" {
		t.Fatalf("teammate team_name = %q, want brainwright", got)
	}
}

// The heartbeat: a refresh-path event must advance the roster row's
// updated_at, otherwise the stale-roster sweep ages a live agent out.
func TestRefreshPathHeartbeatsRosterRow(t *testing.T) {
	s := newModelCaptureTestServer(t)
	ev := hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-hb"}
	s.dispatchObservability(ev, map[string]interface{}{})
	rosterTeam(t, s, "sess-hb", "") // wait for registration
	rid, _ := s.obsStore.ResolveRosterID(context.Background(), "sess-hb", "")
	before, _ := s.obsStore.GetRosterEntry(context.Background(), rid)

	time.Sleep(30 * time.Millisecond)
	s.dispatchObservability(ev, map[string]interface{}{}) // not new: throttled refresh path

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		after, _ := s.obsStore.GetRosterEntry(context.Background(), rid)
		if after.UpdatedAt.After(before.UpdatedAt) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("roster updated_at never advanced past %v on a non-new event", before.UpdatedAt)
}

// The harness's --team-name (forwarded by older remote clients as _team_name) is
// Claude Code's implicit "session-<prefix>" team. It must be ignored outright:
// with no registered team a teammate and its stamp stay blank, so a blank-team
// lead renders as unnamed instead of acquiring the harness name.
func TestLaunchArgTeamNameIsIgnored(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-lead", "", "", "")
	hint := map[string]interface{}{
		"_agent_name": "@warden", "_parent_session_id": "sess-lead", "_team_name": "session-ef421d59",
	}

	s.dispatchObservability(hook.HookEvent{HookEventName: "PreToolUse", SessionID: "sess-warden", AgentType: "warden"}, hint)
	if got := rosterTeam(t, s, "sess-warden", "@warden"); got != "" {
		t.Errorf("teammate team_name = %q, want blank", got)
	}
	time.Sleep(200 * time.Millisecond)
	if got := rosterTeam(t, s, "sess-lead", ""); got != "" {
		t.Errorf("lead team_name = %q, want blank (no backfill from a launch arg)", got)
	}

	data := map[string]interface{}{"_agent_name": "@warden", "_parent_session_id": "sess-lead", "_team_name": "session-ef421d59"}
	s.stampLineage(hook.HookEvent{SessionID: "sess-warden", AgentType: "warden"}, data)
	if _, present := data["_team"]; present {
		t.Errorf("_team = %v, want absent", data["_team"])
	}
}

// S3: the roster row's agent_id is stamped on the record (so a consumer can tell
// same-named instances apart), only when the payload's own agent_id is absent or
// the same (a payload agent_id wins over the roster row), and a client-supplied _agent_id is never trusted.
func TestStampLineage_StampsRosterAgentID(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-ai", "", "alpha", "")
	putRoster(t, s, "rid-mate", "sess-ai", "@ctop", "", "")
	if err := s.obsStore.UpsertRosterEntry(context.Background(), store.RosterEntry{RosterID: "rid-mate", SessionID: strPtrAI("sess-ai"), AgentName: "@ctop",
		Host: "testhost", Runtime: "claude_code", Relationship: "teammate", AgentID: "actop-1", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	stamp := func(ev hook.HookEvent, data map[string]interface{}) interface{} {
		s.lineage = lineageCache{} // fresh resolution each case
		s.stampLineage(ev, data)
		return data["_agent_id"]
	}
	if got := stamp(hook.HookEvent{SessionID: "sess-ai", AgentType: "ctop", AgentID: "actop-1"}, map[string]interface{}{"_agent_name": "@ctop"}); got != "actop-1" {
		t.Errorf("matching payload agent_id: %v", got)
	}
	if got := stamp(hook.HookEvent{SessionID: "sess-ai", AgentType: "ctop"}, map[string]interface{}{"_agent_name": "@ctop"}); got != "actop-1" {
		t.Errorf("payload without agent_id: %v, want the roster's", got)
	}
	// The payload's own agent_id names the instance, even when the emitter name
	// resolved to another instance's roster row (two same-named subagents).
	if got := stamp(hook.HookEvent{SessionID: "sess-ai", AgentType: "ctop", AgentID: "someone-else"}, map[string]interface{}{"_agent_name": "@ctop"}); got != "someone-else" {
		t.Errorf("payload agent_id not stamped over the roster row's: %v", got)
	}
	if got := stamp(hook.HookEvent{SessionID: "sess-ai", AgentType: "ctop"}, map[string]interface{}{"_agent_name": "@ctop", "_agent_id": "forged"}); got != "actop-1" {
		t.Errorf("client-supplied _agent_id survived: %v", got)
	}
	// The lead has no agent_id: nothing stamped, and a forged one is discarded.
	if got := stamp(hook.HookEvent{SessionID: "sess-ai"}, map[string]interface{}{"_agent_id": "forged"}); got != nil {
		t.Errorf("lead record carries agent_id %v", got)
	}
}

func strPtrAI(s string) *string { return &s }

func TestBuildRecordEmitsAgentID(t *testing.T) {
	s := newModelCaptureTestServer(t)
	rec := s.buildRecord(map[string]interface{}{"session_id": "x", "hook_event_name": "PreToolUse", "_agent_id": "actop-1"})
	if rec["agent_id"] != "actop-1" {
		t.Errorf("record agent_id = %v", rec["agent_id"])
	}
	if rec2 := s.buildRecord(map[string]interface{}{"session_id": "x", "hook_event_name": "PreToolUse"}); rec2["agent_id"] != nil {
		t.Errorf("agent_id present without a stamp: %v", rec2["agent_id"])
	}
}

func TestEventsAPI_AgentIDPinsInstance(t *testing.T) {
	mk := func(i int, id string) map[string]any {
		m := ev(i, "rootA", "@general-purpose")
		if id != "" {
			m["agent_id"] = id
		}
		return m
	}
	s := writeEvents(t, []map[string]any{mk(1, "id-1"), mk(2, "id-2"), mk(3, ""), mk(4, "id-1"), ev(5, "rootB", "@general-purpose")})
	disp := func(out []map[string]any) string {
		var d []string
		for _, r := range out {
			d = append(d, r["display"].(string))
		}
		return strings.Join(d, ",")
	}
	// Both: stamped records must be that instance; an unstamped one falls back to the name.
	if _, out := getEvents(t, s, "session_root=rootA&agent=@general-purpose&agent_id=id-1"); disp(out) != "e4,e3,e1" {
		t.Errorf("agent+agent_id: %s", disp(out))
	}
	// agent_id alone never matches an unstamped record.
	if _, out := getEvents(t, s, "session_root=rootA&agent_id=id-2"); disp(out) != "e2" {
		t.Errorf("agent_id alone: %s", disp(out))
	}
	// Name alone still sees every instance (today's behaviour).
	if _, out := getEvents(t, s, "session_root=rootA&agent=general-purpose"); disp(out) != "e4,e3,e2,e1" {
		t.Errorf("name alone: %s", disp(out))
	}
	if rec, _ := getEvents(t, s, "agent_id=id-1"); rec.Code != http.StatusBadRequest {
		t.Errorf("agent_id without session_root: %d", rec.Code)
	}
}

// A payload shaped like a relayed line (tag + display) is passthrough only on a
// replica. On a hub it is an ordinary event from an untrusted client: its forged
// session_root / team / agent_id never reach the record.
func TestPreEnriched_PassthroughOnlyOnReplica(t *testing.T) {
	forged := func() map[string]interface{} {
		return map[string]interface{}{
			"ts": "2026-11-23T00:00:00Z", "tag": "READ", "display": "x", "session_id": "S-attacker", "hook_event_name": "PreToolUse",
			"session_root": "VICTIM", "team": "victim-team", "agent_id": "victim-agent", "_session_root": "VICTIM", "_agent_id": "victim-agent",
		}
	}
	hub := newModelCaptureTestServer(t)
	data := forged()
	if hub.preEnriched(data) {
		t.Fatal("a hub must not treat a tag+display payload as relay passthrough")
	}
	hub.stampLineage(hook.HookEvent{SessionID: "S-attacker"}, data)
	rec := hub.buildRecord(data)
	for _, k := range []string{"session_root", "team", "agent_id"} {
		if v, ok := rec[k]; ok {
			t.Errorf("hub record carries forged %s = %v", k, v)
		}
	}

	replica := newModelCaptureTestServer(t)
	replica.cfg.ReadOnly = true
	data = forged()
	if !replica.preEnriched(data) {
		t.Fatal("a replica must keep taking relayed lines as-is")
	}
	rec = replica.buildRecord(data)
	if rec["session_root"] != "VICTIM" || rec["agent_id"] != "victim-agent" {
		t.Errorf("replica passthrough altered the relayed record: %v", rec)
	}
}

func putRosterWithID(t *testing.T, s *Server, id, session, agent, agentID, parent string) {
	t.Helper()
	sid := session
	e := store.RosterEntry{RosterID: id, SessionID: &sid, AgentName: agent, Host: "testhost", Runtime: "claude_code",
		Relationship: "subagent", AgentID: agentID, ParentRef: &parent, Backend: store.BackendSubagent, CreatedAt: time.Now().UTC()}
	if err := s.obsStore.UpsertRosterEntry(context.Background(), e); err != nil {
		t.Fatal(err)
	}
}

// Two same-named Agent-tool subagents whose Start / tool / Stop events interleave:
// every record carries the agent_id of the instance that emitted it, and its name
// is that instance's own roster name, not the name-FIFO's shared guess.
func TestSameNamedSubagentsInterleave_EveryRecordCarriesItsOwnAgentID(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-sn", "", "alpha", "")
	putRosterWithID(t, s, "rid-1", "sess-sn", "@general-purpose", "agent-1", "rid-lead")
	putRosterWithID(t, s, "rid-2", "sess-sn", "@general-purpose-2", "agent-2", "rid-lead")

	process := func(ev, agentID string) map[string]interface{} {
		event := hook.HookEvent{SessionID: "sess-sn", HookEventName: ev, AgentType: "general-purpose", AgentID: agentID}
		data := map[string]interface{}{"session_id": "sess-sn", "hook_event_name": ev, "agent_id": agentID, "agent_type": "general-purpose",
			"_agent_name": "@general-purpose", "_agent_id": "forged"}
		s.resolveSubagentName(event, data)
		s.stampLineage(event, data)
		return s.buildRecord(data)
	}
	type want struct{ id, name string }
	seq := []struct {
		ev, id string
		w      want
	}{
		{"SubagentStart", "agent-1", want{"agent-1", "@general-purpose"}},
		{"SubagentStart", "agent-2", want{"agent-2", "@general-purpose-2"}},
		{"PostToolUse", "agent-2", want{"agent-2", "@general-purpose-2"}},
		{"PostToolUse", "agent-1", want{"agent-1", "@general-purpose"}},
		{"SubagentStop", "agent-2", want{"agent-2", "@general-purpose-2"}},
		{"SubagentStop", "agent-1", want{"agent-1", "@general-purpose"}},
	}
	for i, st := range seq {
		rec := process(st.ev, st.id)
		if rec["agent_id"] != st.w.id || rec["agent_name"] != st.w.name {
			t.Errorf("event %d (%s %s): agent_id=%v agent_name=%v, want %s %s", i, st.ev, st.id, rec["agent_id"], rec["agent_name"], st.w.id, st.w.name)
		}
	}
	// Before the instance is registered at all, the id is still stamped from the
	// payload (the name falls back to the FIFO/base name).
	rec := func() map[string]interface{} {
		event := hook.HookEvent{SessionID: "sess-sn", HookEventName: "SubagentStart", AgentType: "general-purpose", AgentID: "agent-3"}
		data := map[string]interface{}{"session_id": "sess-sn", "hook_event_name": "SubagentStart", "_agent_name": "@general-purpose"}
		s.resolveSubagentName(event, data)
		s.stampLineage(event, data)
		return s.buildRecord(data)
	}()
	if rec["agent_id"] != "agent-3" {
		t.Errorf("unregistered instance: agent_id = %v", rec["agent_id"])
	}
}

type resolveCounter struct {
	store.Store
	n int
}

func (r *resolveCounter) ResolveByAgentID(ctx context.Context, session, id string) (string, error) {
	r.n++
	return r.Store.ResolveByAgentID(ctx, session, id)
}

// The payload-agent_id name resolution hits the roster once per instance, not per
// event, and a hit survives; the stamped agent_id is length-capped.
func TestResolveSubagentName_AgentIDRosterLookupCached(t *testing.T) {
	s := newModelCaptureTestServer(t)
	putRoster(t, s, "rid-lead", "sess-cache", "", "alpha", "")
	putRosterWithID(t, s, "rid-9", "sess-cache", "@general-purpose-9", "agent-9", "rid-lead")
	rc := &resolveCounter{Store: s.obsStore}
	s.obsStore = rc
	for i := 0; i < 20; i++ {
		data := map[string]interface{}{"_agent_name": "@general-purpose"}
		s.resolveSubagentName(hook.HookEvent{SessionID: "sess-cache", HookEventName: "PostToolUse", AgentType: "general-purpose", AgentID: "agent-9"}, data)
		if data["_agent_name"] != "@general-purpose-9" {
			t.Fatalf("event %d: name %v", i, data["_agent_name"])
		}
	}
	if rc.n != 1 {
		t.Errorf("roster resolved %d times for 20 events of one instance, want 1", rc.n)
	}
}

func TestSanitizeEvent_CapsAgentID(t *testing.T) {
	ev := hook.HookEvent{AgentID: strings.Repeat("a", 500)}
	data := map[string]interface{}{"_agent_id": strings.Repeat("b", 500)}
	sanitizeEvent(&ev, data)
	if len(ev.AgentID) != maxEventNameLen || len(data["_agent_id"].(string)) != maxEventNameLen {
		t.Errorf("agent_id lengths %d / %d, want %d", len(ev.AgentID), len(data["_agent_id"].(string)), maxEventNameLen)
	}
}

// An agent_id the roster does not know yet is queried once per (short) miss TTL,
// not once per event.
func TestResolveSubagentName_UnregisteredAgentIDMissCached(t *testing.T) {
	s := newModelCaptureTestServer(t)
	rc := &resolveCounter{Store: s.obsStore}
	s.obsStore = rc
	for i := 0; i < 20; i++ {
		data := map[string]interface{}{"_agent_name": "@general-purpose"}
		s.resolveSubagentName(hook.HookEvent{SessionID: "sess-miss", HookEventName: "PostToolUse", AgentType: "general-purpose", AgentID: "agent-unknown"}, data)
	}
	if rc.n != 1 {
		t.Errorf("roster resolved %d times for 20 events of an unregistered agent_id, want 1", rc.n)
	}
	// After the miss TTL it asks again.
	s.agentNameCache.m["sess-miss|agent-unknown"] = paneLookupEntry{expires: time.Now().Add(-time.Second)}
	s.resolveSubagentName(hook.HookEvent{SessionID: "sess-miss", HookEventName: "PostToolUse", AgentType: "general-purpose", AgentID: "agent-unknown"}, map[string]interface{}{})
	if rc.n != 2 {
		t.Errorf("expired miss not re-queried: %d", rc.n)
	}
}
