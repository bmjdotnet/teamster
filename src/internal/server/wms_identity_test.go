package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/observability"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/wms"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	wmsLead = "sess-lead-0001"
	wmsPane = "sess-pane-0002"
)

// newWMSIdentityServer wires hookd the way New does for WMS: one store for
// observability and WMS, and an engine whose status changes POST back to this
// server's own /event, as in production.
func newWMSIdentityServer(t *testing.T) *Server {
	t.Helper()
	st, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	f, err := os.CreateTemp(t.TempDir(), "hookd-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	s := &Server{
		cfg:      config.Config{Host: "testhost"},
		logFile:  f,
		metrics:  observability.NewMetrics(prometheus.NewRegistry()),
		sessions: observability.NewSessionTracker("testhost", 5*time.Minute, 30*time.Second, nil),
		obsStore: st,
		wmsStore: st,
	}
	s.bus.subscribers = make(map[uint64]chan ssePayload)
	self := httptest.NewServer(http.HandlerFunc(s.handleEvent))
	t.Cleanup(self.Close)
	s.wmsEng = wms.NewEngine(st, nil)
	s.wmsEng.AddObserver(wms.NewHookObserver(self.URL, "testhost"))

	ctx := context.Background()
	if err := st.CreateOutcome(ctx, &wms.Outcome{ID: "oc-1", Title: "outcome", Status: wms.StatusActive}); err != nil {
		t.Fatalf("create outcome: %v", err)
	}
	for _, id := range []string{"wu-lead", "wu-pane", "wu-x"} {
		if err := st.CreateWorkUnit(ctx, &wms.WorkUnit{ID: id, Title: id, OutcomeID: "oc-1", Status: wms.StatusPending}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	return s
}

func wmsPreToolUse(t *testing.T, s *Server, session, toolUseID, tool, wu string, extra map[string]interface{}) {
	t.Helper()
	ev := map[string]interface{}{
		"hook_event_name": "PreToolUse",
		"session_id":      session,
		"tool_name":       "mcp__wms__" + tool,
		"tool_use_id":     toolUseID,
		"tool_input":      map[string]interface{}{"id": wu},
	}
	for k, v := range extra {
		ev[k] = v
	}
	postEvent(t, s, ev)
}

func paneIdentity() map[string]interface{} {
	return map[string]interface{}{
		"agent_type":         "general-purpose",
		"_agent_name":        "@chunk-a",
		"_agent_name_src":    "argv",
		"_parent_session_id": wmsLead,
	}
}

func wmsCall(t *testing.T, s *Server, tool string, args, meta map[string]interface{}) map[string]interface{} {
	t.Helper()
	params := map[string]interface{}{"name": tool, "arguments": args}
	if meta != nil {
		params["_meta"] = meta
	}
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	rec := httptest.NewRecorder()
	s.handleMCPWMS(rec, httptest.NewRequest("POST", "/mcp/wms", bytes.NewReader(body)))
	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rpc response %q: %v", rec.Body.String(), err)
	}
	return resp
}

func rpcError(resp map[string]interface{}) (int, string) {
	e, ok := resp["error"].(map[string]interface{})
	if !ok {
		return 0, ""
	}
	code, _ := e["code"].(float64)
	msg, _ := e["message"].(string)
	return int(code), msg
}

func waitFocus(t *testing.T, s *Server, session, agent, wantEntity string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		ref, ok, err := s.obsStore.FocusEntityAt(context.Background(), session, agent, time.Now())
		if err == nil && ok && ref.EntityID == wantEntity {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("focus for (%s, %q) = %+v ok=%v err=%v, want %s", session, agent, ref, ok, err, wantEntity)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestWMSIdentity_ConcurrentClaimsLandOnClaimer is the regression for the
// 2026-11-03 misattribution: two sessions claim at once while the host-wide
// ~/.claude/current-session-id names the OTHER session. Each claim must open
// its focus interval under its own session and resolved name — the lead as "",
// the pane teammate as its spawn name, never "general-purpose".
func TestWMSIdentity_ConcurrentClaimsLandOnClaimer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "current-session-id"), []byte(wmsPane), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newWMSIdentityServer(t)

	wmsPreToolUse(t, s, wmsLead, "toolu_lead", "wms_claimWorkUnit", "wu-lead", nil)
	wmsPreToolUse(t, s, wmsPane, "toolu_pane", "wms_claimWorkUnit", "wu-pane", paneIdentity())

	var wg sync.WaitGroup
	for _, c := range []struct{ wu, toolUse string }{{"wu-lead", "toolu_lead"}, {"wu-pane", "toolu_pane"}} {
		wg.Add(1)
		go func(wu, toolUse string) {
			defer wg.Done()
			resp := wmsCall(t, s, "wms_claimWorkUnit", map[string]interface{}{"id": wu},
				map[string]interface{}{"claudecode/toolUseId": toolUse})
			if code, msg := rpcError(resp); code != 0 {
				t.Errorf("claim %s: %d %s", wu, code, msg)
			}
		}(c.wu, c.toolUse)
	}
	wg.Wait()

	waitFocus(t, s, wmsLead, "", "wu-lead")
	waitFocus(t, s, wmsPane, "@chunk-a", "wu-pane")
	if ref, ok, _ := s.obsStore.FocusEntityAt(context.Background(), wmsPane, "@general-purpose", time.Now()); ok {
		t.Fatalf("pane claim keyed to its harness type: %+v", ref)
	}
	wu, err := s.wmsStore.GetWorkUnit(context.Background(), "wu-pane")
	if err != nil {
		t.Fatal(err)
	}
	if wu.AgentID != "chunk-a" {
		t.Fatalf("wu-pane claimed_by = %q, want chunk-a", wu.AgentID)
	}
}

func TestWMSIdentity_MutatingWithoutIdentityRefused(t *testing.T) {
	s := newWMSIdentityServer(t)
	for _, tc := range []struct {
		name string
		meta map[string]interface{}
	}{
		{"no _meta at all", nil},
		{"toolUseId with no PreToolUse", map[string]interface{}{"claudecode/toolUseId": "toolu_never"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := wmsCall(t, s, "wms_claimWorkUnit", map[string]interface{}{"id": "wu-x"}, tc.meta)
			code, msg := rpcError(resp)
			if code != -32001 || !strings.Contains(msg, "wms_claimWorkUnit") {
				t.Fatalf("got %d %q, want -32001 naming the tool", code, msg)
			}
			wu, err := s.wmsStore.GetWorkUnit(context.Background(), "wu-x")
			if err != nil || wu.Status != wms.StatusPending {
				t.Fatalf("refused claim still wrote: %+v err=%v", wu, err)
			}
		})
	}
}

func TestWMSIdentity_ExpiredStashNamesTheCause(t *testing.T) {
	s := newWMSIdentityServer(t)
	s.mailboxIdents.put("toolu_old", mailboxIdent{SessionID: wmsLead}, time.Now().Add(-2*mailboxStashTTL))
	resp := wmsCall(t, s, "wms_claimWorkUnit", map[string]interface{}{"id": "wu-x"},
		map[string]interface{}{"claudecode/toolUseId": "toolu_old"})
	if code, msg := rpcError(resp); code != -32001 || !strings.Contains(msg, "expired") {
		t.Fatalf("got %d %q, want -32001 naming expiry", code, msg)
	}
}

func TestWMSIdentity_ReadsPassWithOrWithoutIdentity(t *testing.T) {
	s := newWMSIdentityServer(t)
	if code, msg := rpcError(wmsCall(t, s, "wms_listWorkUnits", map[string]interface{}{"outcomeID": "oc-1"}, nil)); code != 0 {
		t.Fatalf("read with no identity refused: %d %s", code, msg)
	}
	if code, msg := rpcError(wmsCall(t, s, "wms_listWorkUnits", map[string]interface{}{"outcomeID": "oc-1"},
		map[string]interface{}{"claudecode/toolUseId": "toolu_unknown"})); code != 0 {
		t.Fatalf("read with an unmatched toolUseId refused: %d %s", code, msg)
	}
}

func TestWMSIdentity_ForgedAgentNameStripped(t *testing.T) {
	s := newWMSIdentityServer(t)
	wmsPreToolUse(t, s, wmsPane, "toolu_forge", "wms_claimWorkUnit", "wu-x", paneIdentity())
	resp := wmsCall(t, s, "wms_claimWorkUnit", map[string]interface{}{"id": "wu-x"},
		map[string]interface{}{"claudecode/toolUseId": "toolu_forge", "agent_name": "someone-else"})
	if code, msg := rpcError(resp); code != 0 {
		t.Fatalf("claim: %d %s", code, msg)
	}
	wu, _ := s.wmsStore.GetWorkUnit(context.Background(), "wu-x")
	if wu.AgentID != "chunk-a" {
		t.Fatalf("claimed_by = %q, want the hook-resolved chunk-a", wu.AgentID)
	}
}

func TestWMSIdentity_ExplicitSessionTrusted(t *testing.T) {
	s := newWMSIdentityServer(t)
	resp := wmsCall(t, s, "wms_setFocus", map[string]interface{}{"entityType": "outcome", "entityID": "oc-1", "focus": "f"},
		map[string]interface{}{"session_id": "script-session"})
	if code, msg := rpcError(resp); code != 0 {
		t.Fatalf("explicit session refused: %d %s", code, msg)
	}
}

// TestWMSIdentity_StatusChangeReachesHookd pins the observer wiring: an HTTP
// claim must produce the WMSStatusChange that opens the claimer's focus
// interval. Before it, hookd's engine only bumped counters, so remote (HTTP)
// claims never opened one.
func TestWMSIdentity_StatusChangeReachesHookd(t *testing.T) {
	s := newWMSIdentityServer(t)
	wmsPreToolUse(t, s, wmsLead, "toolu_1", "wms_claimWorkUnit", "wu-x", map[string]interface{}{"agent_type": "worker"})
	if code, msg := rpcError(wmsCall(t, s, "wms_claimWorkUnit", map[string]interface{}{"id": "wu-x"},
		map[string]interface{}{"claudecode/toolUseId": "toolu_1"})); code != 0 {
		t.Fatalf("claim: %d %s", code, msg)
	}
	waitFocus(t, s, wmsLead, "@worker", "wu-x")
}

// TestWMSIdentity_PaneSetFocusKeyedOnSpawnName: a pane teammate's wms_setFocus
// opens its interval under @<spawn name> in its own session, and the
// focus-absent nudge, which checks that same key, stays quiet afterwards.
func TestWMSIdentity_PaneSetFocusKeyedOnSpawnName(t *testing.T) {
	s := newWMSIdentityServer(t)
	ev := map[string]interface{}{
		"hook_event_name": "PreToolUse",
		"session_id":      wmsPane,
		"tool_name":       "mcp__wms__wms_setFocus",
		"tool_use_id":     "toolu_focus",
		"tool_input":      map[string]interface{}{"entityType": "workunit", "entityID": "wu-pane", "focus": "f"},
	}
	for k, v := range paneIdentity() {
		ev[k] = v
	}
	postEvent(t, s, ev)

	waitFocus(t, s, wmsPane, "@chunk-a", "wu-pane")
	if ref, ok, _ := s.obsStore.FocusEntityAt(context.Background(), wmsPane, "@general-purpose", time.Now()); ok {
		t.Fatalf("setFocus keyed to the harness type: %+v", ref)
	}

	bash := map[string]interface{}{
		"hook_event_name": "PreToolUse",
		"session_id":      wmsPane,
		"tool_name":       "Bash",
		"tool_input":      map[string]interface{}{"command": "ls"},
	}
	for k, v := range paneIdentity() {
		bash[k] = v
	}
	if ctx, _ := postEvent(t, s, bash)["additionalContext"].(string); strings.Contains(ctx, "unattributed") {
		t.Fatalf("pane teammate with focus was nudged: %q", ctx)
	}
}

func rosterCall(t *testing.T, s *Server, tool string, args, meta map[string]interface{}) map[string]interface{} {
	t.Helper()
	params := map[string]interface{}{"name": tool, "arguments": args}
	if meta != nil {
		params["_meta"] = meta
	}
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	rec := httptest.NewRecorder()
	s.handleMCPRoster(rec, httptest.NewRequest("POST", "/mcp/roster", bytes.NewReader(body)))
	var resp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode rpc response %q: %v", rec.Body.String(), err)
	}
	return resp
}

// TestCallerIdentity_RosterRegisterPeerBindsOwnSession: two leads register a
// team at once over HTTP, with the shared current-session-id naming the other.
// Each binds its own session; one with no identity is refused.
func TestCallerIdentity_RosterRegisterPeerBindsOwnSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".claude", "current-session-id"), []byte(wmsPane), 0o644)
	s := newWMSIdentityServer(t)

	for _, c := range []struct{ sess, toolUse, team string }{{wmsLead, "toolu_rl", "alpha"}, {wmsPane, "toolu_rp", "beta"}} {
		postEvent(t, s, map[string]interface{}{
			"hook_event_name": "PreToolUse", "session_id": c.sess, "tool_name": "mcp__roster__registerPeer",
			"tool_use_id": c.toolUse, "tool_input": map[string]interface{}{"team_name": c.team},
		})
	}
	// The PreToolUse is each session's first event here, so hookd registers
	// the lead row asynchronously; let that land first, as a live session's
	// earlier events would have, so registerPeer updates it rather than racing
	// its insert.
	waitLeadRows(t, s, wmsLead, wmsPane)
	var wg sync.WaitGroup
	for _, c := range []struct{ toolUse, team string }{{"toolu_rl", "alpha"}, {"toolu_rp", "beta"}} {
		wg.Add(1)
		go func(toolUse, team string) {
			defer wg.Done()
			resp := rosterCall(t, s, "registerPeer",
				map[string]interface{}{"agent_name": "", "runtime": "claude_code", "relationship": "lead", "team_name": team},
				map[string]interface{}{"claudecode/toolUseId": toolUse})
			if code, msg := rpcError(resp); code != 0 {
				t.Errorf("registerPeer %s: %d %s", team, code, msg)
			}
		}(c.toolUse, c.team)
	}
	wg.Wait()
	for sess, team := range map[string]string{wmsLead: "alpha", wmsPane: "beta"} {
		id, err := s.obsStore.ResolveRosterID(context.Background(), sess, "")
		if err != nil {
			t.Fatalf("%s: no lead row bound: %v", sess, err)
		}
		if e, _ := s.obsStore.GetRosterEntry(context.Background(), id); e.TeamName != team {
			t.Fatalf("%s bound team %q, want %q", sess, e.TeamName, team)
		}
	}

	resp := rosterCall(t, s, "registerPeer",
		map[string]interface{}{"agent_name": "@stray", "runtime": "claude_code", "relationship": "teammate"}, nil)
	if code, _ := rpcError(resp); code != -32001 {
		t.Fatalf("unidentified registerPeer: code %d, want -32001", code)
	}
}

func waitLeadRows(t *testing.T, s *Server, sessions ...string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for _, sess := range sessions {
		for {
			if _, err := s.obsStore.ResolveRosterID(context.Background(), sess, ""); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("hookd never registered the lead row for %s", sess)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// codexMeta is the _meta Codex sends on every tools/call: its session in
// x-codex-turn-metadata, no session_id, no Claude Code toolUseId.
func codexMeta(session string) map[string]interface{} {
	return map[string]interface{}{"x-codex-turn-metadata": map[string]interface{}{"session_id": session, "model": "gpt-6-sol"}}
}

// TestCallerIdentity_CodexTurnMetadataOverHTTP: a remote Codex reaches hookd's
// /mcp/wms over HTTP with only its turn metadata. Its writes must run as that
// session, with runtime codex, and a forged agent_name must still be dropped.
func TestCallerIdentity_CodexTurnMetadataOverHTTP(t *testing.T) {
	s := newWMSIdentityServer(t)
	const sess = "codex-sess-0003"

	if code, msg := rpcError(wmsCall(t, s, "wms_setFocus",
		map[string]interface{}{"entityType": "outcome", "entityID": "oc-1", "focus": "f"}, codexMeta(sess))); code != 0 {
		t.Fatalf("Codex wms_setFocus refused: %d %s", code, msg)
	}

	meta := codexMeta(sess)
	meta["agent_name"] = "forged"
	if code, msg := rpcError(wmsCall(t, s, "wms_createOutcome",
		map[string]interface{}{"id": "oc-codex", "title": "codex outcome"}, meta)); code != 0 {
		t.Fatalf("Codex wms_createOutcome refused: %d %s", code, msg)
	}
	ctx := context.Background()
	o, err := s.wmsStore.GetOutcome(ctx, "oc-codex")
	if err != nil {
		t.Fatalf("get outcome: %v", err)
	}
	if o.OriginSession != sess {
		t.Errorf("origin_session = %q, want the Codex session %q", o.OriginSession, sess)
	}
	tags, err := s.wmsStore.GetEntityTags(ctx, wms.EntityOutcome, "oc-codex")
	if err != nil {
		t.Fatalf("get tags: %v", err)
	}
	runtime := ""
	for _, tg := range tags {
		if tg.TagKey == "runtime" {
			runtime = tg.TagValue
		}
	}
	if runtime != "codex" {
		t.Errorf("runtime tag = %q, want codex", runtime)
	}

	out, refused := s.injectCallerIdentity(json.RawMessage(`{"name":"wms_setFocus","_meta":{"agent_name":"forged","x-codex-turn-metadata":{"session_id":"`+sess+`"}}}`),
		0, func(string, map[string]interface{}) bool { return true })
	if refused != nil || strings.Contains(string(out), "forged") || !strings.Contains(string(out), `"session_id":"`+sess+`"`) {
		t.Errorf("inject = %s refused=%v, want session_id %s and no agent_name", out, refused, sess)
	}
}

// TestCallerIdentity_CodexRegisterPeerOverHTTP: registerPeer from a Codex
// session over HTTP binds that session, and runtime defaults to codex.
func TestCallerIdentity_CodexRegisterPeerOverHTTP(t *testing.T) {
	s := newWMSIdentityServer(t)
	const sess = "codex-sess-0004"
	resp := rosterCall(t, s, "registerPeer",
		map[string]interface{}{"agent_name": "", "relationship": "lead", "team_name": "codexers"}, codexMeta(sess))
	if code, msg := rpcError(resp); code != 0 {
		t.Fatalf("Codex registerPeer refused: %d %s", code, msg)
	}
	id, err := s.obsStore.ResolveRosterID(context.Background(), sess, "")
	if err != nil {
		t.Fatalf("no roster row for the Codex session: %v", err)
	}
	e, _ := s.obsStore.GetRosterEntry(context.Background(), id)
	if e.Runtime != "codex" || e.TeamName != "codexers" {
		t.Errorf("roster entry runtime=%q team=%q, want codex/codexers", e.Runtime, e.TeamName)
	}
}

// TestCallerIdentity_CodexMetadataWithoutSessionRefused: turn metadata with
// no session_id is no identity; the -32001 refusal stands.
func TestCallerIdentity_CodexMetadataWithoutSessionRefused(t *testing.T) {
	s := newWMSIdentityServer(t)
	empty := map[string]interface{}{"x-codex-turn-metadata": map[string]interface{}{"model": "gpt-6-sol"}}
	if code, _ := rpcError(wmsCall(t, s, "wms_claimWorkUnit", map[string]interface{}{"id": "wu-x"}, empty)); code != -32001 {
		t.Errorf("wms claim with session-less metadata: code %d, want -32001", code)
	}
	if code, _ := rpcError(rosterCall(t, s, "registerPeer",
		map[string]interface{}{"agent_name": "@x", "runtime": "codex", "relationship": "teammate"}, empty)); code != -32001 {
		t.Errorf("registerPeer with session-less metadata: code %d, want -32001", code)
	}
}
