package roster_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcproster "github.com/bmjdotnet/teamster/internal/mcp/roster"
	rosterutil "github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
)

func openTestStore(t *testing.T) store.Store {
	t.Helper()
	s, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// call dispatches a tools/call with no _meta (anonymous caller). Points HOME
// at an isolated empty temp dir first — this host's own CLAUDE.md notes it
// constantly has a real ~/.claude/current-session-id from an active Claude
// session, which would otherwise leak into resolveSessionID's fallback and
// make caller-team-scoping non-deterministic in tests. See
// internal/mcp/wms/identity_test.go for the same pattern.
func call(t *testing.T, s store.Store, toolName string, args map[string]interface{}) (mcproster.Result, *mcproster.CallError) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	params := map[string]interface{}{
		"name":      toolName,
		"arguments": args,
	}
	raw, _ := json.Marshal(params)
	return mcproster.HandleToolCall(s, raw)
}

// callAs dispatches a tools/call with an explicit _meta identity, so tests
// can exercise caller-team-scoping deterministically.
func callAs(t *testing.T, s store.Store, sessionID, agentType, toolName string, args map[string]interface{}) (mcproster.Result, *mcproster.CallError) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	params := map[string]interface{}{
		"name":      toolName,
		"arguments": args,
		"_meta": map[string]interface{}{
			"session_id": sessionID,
			"agent_type": agentType,
		},
	}
	raw, _ := json.Marshal(params)
	return mcproster.HandleToolCall(s, raw)
}

// assertNoTokenIssued fails if registerPeer's response carries a credential or
// the store holds any token for rosterID. Both halves matter: a response with
// no field could still have minted one, and a store with no row could still
// have returned one that was never stored. Its red is reachable: the tests in
// this file registered peers through a path that mints, and the count below
// is read from agent_tokens itself.
func assertNoTokenIssued(t *testing.T, s store.Store, result mcproster.Result, rosterID string) {
	t.Helper()
	var raw map[string]interface{}
	parseResult(t, result, &raw)
	for k := range raw {
		if strings.Contains(strings.ToLower(k), "token") {
			t.Fatalf("registerPeer returned a credential field %q", k)
		}
	}
	rx, ok := s.(store.RawExecutor)
	if !ok {
		t.Fatal("store has no RawExecutor; cannot count agent_tokens")
	}
	rows, err := rx.QueryRaw(context.Background(), "SELECT COUNT(*) FROM agent_tokens WHERE roster_id = ?", rosterID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	if !rows.Next() {
		t.Fatal("no count row")
	}
	if err := rows.Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("registerPeer minted %d token(s) for %s", n, rosterID)
	}
}

func TestRegisterAndVerify(t *testing.T) {
	s := openTestStore(t)

	// Register a peer.
	result, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@scout",
		"runtime":      "claude_code",
		"model":        "sonnet",
		"host":         "hub01",
		"relationship": "teammate",
		"session_id":   "sess-1",
	})
	if callErr != nil {
		t.Fatalf("registerPeer: %v", callErr)
	}

	var reg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &reg)
	if reg.RosterID == "" {
		t.Fatal("expected non-empty roster_id")
	}
	assertNoTokenIssued(t, s, result, reg.RosterID)

	// verifyToken stays for compatibility: a token minted by the library (the
	// tool no longer mints) still verifies.
	token, err := rosterutil.MintToken(context.Background(), s, reg.RosterID)
	if err != nil {
		t.Fatal(err)
	}
	result, callErr = call(t, s, "verifyToken", map[string]interface{}{
		"token": token,
	})
	if callErr != nil {
		t.Fatalf("verifyToken: %v", callErr)
	}

	var verify struct {
		Valid        bool    `json:"valid"`
		RosterID     string  `json:"roster_id"`
		SessionID    *string `json:"session_id"`
		AgentName    string  `json:"agent_name"`
		Relationship string  `json:"relationship"`
	}
	parseResult(t, result, &verify)
	if !verify.Valid {
		t.Fatal("expected valid=true")
	}
	if verify.RosterID != reg.RosterID {
		t.Fatalf("roster_id mismatch: %s vs %s", verify.RosterID, reg.RosterID)
	}
	if verify.SessionID == nil || *verify.SessionID != "sess-1" {
		t.Fatalf("session_id = %v, want sess-1", verify.SessionID)
	}
}

func TestVerifyGarbageToken(t *testing.T) {
	s := openTestStore(t)

	result, callErr := call(t, s, "verifyToken", map[string]interface{}{
		"token": "garbage-token-value",
	})
	if callErr != nil {
		t.Fatalf("unexpected call error: %v", callErr)
	}

	var verify struct {
		Valid bool `json:"valid"`
	}
	parseResult(t, result, &verify)
	if verify.Valid {
		t.Fatal("expected valid=false for garbage token")
	}
}

func TestResolveID(t *testing.T) {
	s := openTestStore(t)

	result, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@worker",
		"runtime":      "codex",
		"relationship": "peer",
		"session_id":   "sess-resolve",
	})
	if callErr != nil {
		t.Fatalf("registerPeer: %v", callErr)
	}
	var reg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &reg)

	result, callErr = call(t, s, "roster_resolveId", map[string]interface{}{
		"session_id": "sess-resolve",
		"agent_name": "@worker",
	})
	if callErr != nil {
		t.Fatalf("roster_resolveId: %v", callErr)
	}
	var resolve struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &resolve)
	if resolve.RosterID != reg.RosterID {
		t.Fatalf("resolved roster_id = %s, want %s", resolve.RosterID, reg.RosterID)
	}
}

func TestListAgentsDefaultScope(t *testing.T) {
	s := openTestStore(t)

	// Register a bound peer (will be live/idle/stale depending on timing).
	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@live",
		"runtime":      "claude_code",
		"relationship": "teammate",
		"session_id":   "sess-live",
	})

	// Register an unbound peer.
	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@unbound",
		"runtime":      "codex",
		"relationship": "peer",
	})

	result, callErr := call(t, s, "roster_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("roster_listAgents: %v", callErr)
	}

	var views []struct {
		AgentName string `json:"agent_name"`
		Liveness  string `json:"liveness"`
	}
	parseResult(t, result, &views)

	if len(views) < 2 {
		t.Fatalf("expected at least 2 agents, got %d", len(views))
	}

	// Both should be in the default scope (unbound is included).
	names := make(map[string]string)
	for _, v := range views {
		names[v.AgentName] = v.Liveness
	}
	if _, ok := names["@unbound"]; !ok {
		t.Fatal("unbound agent should be in default scope")
	}
}

func TestListAgentsLivenessFilter(t *testing.T) {
	s := openTestStore(t)

	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@peer",
		"runtime":      "codex",
		"relationship": "peer",
	})

	// Filter for only "unbound".
	result, callErr := call(t, s, "roster_listAgents", map[string]interface{}{
		"liveness": "unbound",
	})
	if callErr != nil {
		t.Fatalf("roster_listAgents: %v", callErr)
	}

	var views []struct {
		Liveness string `json:"liveness"`
	}
	parseResult(t, result, &views)
	for _, v := range views {
		if v.Liveness != "unbound" {
			t.Fatalf("expected only unbound, got %s", v.Liveness)
		}
	}

	// Filter for array of liveness values.
	result, callErr = call(t, s, "roster_listAgents", map[string]interface{}{
		"liveness": []interface{}{"unbound", "stale"},
	})
	if callErr != nil {
		t.Fatalf("roster_listAgents array filter: %v", callErr)
	}
	parseResult(t, result, &views)
	for _, v := range views {
		if v.Liveness != "unbound" && v.Liveness != "stale" {
			t.Fatalf("expected unbound or stale, got %s", v.Liveness)
		}
	}
}

func TestBindSession(t *testing.T) {
	s := openTestStore(t)

	result, _ := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@binder",
		"runtime":      "codex",
		"relationship": "peer",
	})
	var reg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &reg)

	result, callErr := call(t, s, "roster_bindSession", map[string]interface{}{
		"roster_id":  reg.RosterID,
		"session_id": "codex-sess-1",
	})
	if callErr != nil {
		t.Fatalf("roster_bindSession: %v", callErr)
	}

	var bind struct {
		RosterID string `json:"roster_id"`
		Bound    bool   `json:"bound"`
	}
	parseResult(t, result, &bind)
	if !bind.Bound {
		t.Fatal("expected bound=true")
	}

	// Rebind with different session_id should fail.
	_, callErr = call(t, s, "roster_bindSession", map[string]interface{}{
		"roster_id":  reg.RosterID,
		"session_id": "different-sess",
	})
	if callErr == nil {
		t.Fatal("expected error on rebind with different session_id")
	}
	if callErr.Reason != "CONFLICT" {
		t.Fatalf("expected CONFLICT reason, got %s", callErr.Reason)
	}
}

func TestGetRosterEntry(t *testing.T) {
	s := openTestStore(t)

	result, _ := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@entry",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-entry",
		"bus_team":     "team-alpha",
	})
	var reg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &reg)

	// Get by roster_id.
	result, callErr := call(t, s, "getRosterEntry", map[string]interface{}{
		"roster_id": reg.RosterID,
	})
	if callErr != nil {
		t.Fatalf("getRosterEntry by id: %v", callErr)
	}
	var view struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &view)
	if view.RosterID != reg.RosterID {
		t.Fatalf("roster_id = %s, want %s", view.RosterID, reg.RosterID)
	}

	// Get by bus_team.
	result, callErr = call(t, s, "getRosterEntry", map[string]interface{}{
		"bus_team": "team-alpha",
	})
	if callErr != nil {
		t.Fatalf("getRosterEntry by bus_team: %v", callErr)
	}
	var views []struct {
		BusTeam string `json:"bus_team"`
	}
	parseResult(t, result, &views)
	if len(views) == 0 {
		t.Fatal("expected at least 1 entry for bus_team")
	}
}

func TestRegisterPeerValidation(t *testing.T) {
	s := openTestStore(t)

	// Missing agent_name.
	_, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"runtime":      "codex",
		"relationship": "peer",
	})
	if callErr == nil {
		t.Fatal("expected validation error for missing agent_name")
	}
	if callErr.Reason != "VALIDATION_ERROR" {
		t.Fatalf("expected VALIDATION_ERROR, got %s", callErr.Reason)
	}

	// Missing runtime.
	_, callErr = call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@test",
		"relationship": "peer",
	})
	if callErr == nil {
		t.Fatal("expected validation error for missing runtime")
	}

	// Bad parent_ref.
	_, callErr = call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@test",
		"runtime":      "codex",
		"relationship": "peer",
		"parent_ref":   "nonexistent-id",
	})
	if callErr == nil {
		t.Fatal("expected error for bad parent_ref")
	}
	if callErr.Reason != "PARENT_NOT_FOUND" {
		t.Fatalf("expected PARENT_NOT_FOUND, got %s", callErr.Reason)
	}
}

func TestUnknownTool(t *testing.T) {
	s := openTestStore(t)

	_, callErr := call(t, s, "nonexistent_tool", map[string]interface{}{})
	if callErr == nil {
		t.Fatal("expected error for unknown tool")
	}
	if callErr.Code != -32601 {
		t.Fatalf("expected code -32601, got %d", callErr.Code)
	}
}

func TestGetAgentNotFound(t *testing.T) {
	s := openTestStore(t)

	_, callErr := call(t, s, "roster_getAgent", map[string]interface{}{
		"roster_id": "nonexistent",
	})
	if callErr == nil {
		t.Fatal("expected error for nonexistent roster_id")
	}
	if callErr.Reason != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND, got %s", callErr.Reason)
	}
}

func TestListAgentsScopedToCallerTeam(t *testing.T) {
	s := openTestStore(t)

	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@alpha-lead",
		"runtime":      "claude_code",
		"relationship": "lead",
		"team_name":    "alpha",
		"session_id":   "sess-alpha",
	})
	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@alpha-mate",
		"runtime":      "claude_code",
		"relationship": "teammate",
		"team_name":    "alpha",
		"session_id":   "sess-alpha",
	})
	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@beta-lead",
		"runtime":      "claude_code",
		"relationship": "lead",
		"team_name":    "beta",
		"session_id":   "sess-beta",
	})

	// Caller is @alpha-lead on sess-alpha — should see only team alpha.
	result, callErr := callAs(t, s, "sess-alpha", "@alpha-lead", "roster_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("roster_listAgents: %v", callErr)
	}

	var views []struct {
		AgentName string `json:"agent_name"`
		TeamName  string `json:"team_name"`
	}
	parseResult(t, result, &views)

	if len(views) != 2 {
		t.Fatalf("expected 2 agents scoped to team alpha, got %d: %+v", len(views), views)
	}
	for _, v := range views {
		if v.TeamName != "alpha" {
			t.Fatalf("leaked non-alpha agent into scoped list: %+v", v)
		}
	}
}

func TestListAgentsScopedToCallerSessionWhenNoTeam(t *testing.T) {
	s := openTestStore(t)

	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@solo",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-solo",
	})
	call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@other",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-other",
	})

	// Caller has no team_name (never called registerPeer with one) — falls
	// back to session-scoping, so only its own session's agent is visible.
	result, callErr := callAs(t, s, "sess-solo", "@solo", "roster_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("roster_listAgents: %v", callErr)
	}

	var views []struct {
		AgentName string `json:"agent_name"`
	}
	parseResult(t, result, &views)

	if len(views) != 1 || views[0].AgentName != "@solo" {
		t.Fatalf("expected only @solo in solo scope, got %+v", views)
	}
}

// TestListAgentsUnknownCallerPassesThrough: a session_id with no roster
// entry (probe, harness, not-yet-registered remote) is not scoped to itself,
// which would read as an outage; it sees the hub's unscoped view.
func TestListAgentsUnknownCallerPassesThrough(t *testing.T) {
	s := openTestStore(t)

	for _, a := range []struct{ name, sess, team string }{
		{"@alpha-lead", "sess-alpha", "alpha"},
		{"@beta-lead", "sess-beta", "beta"},
	} {
		call(t, s, "registerPeer", map[string]interface{}{
			"agent_name":   a.name,
			"runtime":      "claude_code",
			"relationship": "lead",
			"team_name":    a.team,
			"session_id":   a.sess,
		})
	}

	result, callErr := callAs(t, s, "sess-ghost", "@ghost", "roster_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("roster_listAgents: %v", callErr)
	}
	var views []struct {
		AgentName string `json:"agent_name"`
	}
	parseResult(t, result, &views)
	if len(views) != 2 {
		t.Fatalf("expected unknown caller to see both agents unscoped, got %+v", views)
	}
}

// TestListAgentsNoSessionNoFilePassesThrough: an HTTP-style caller with no
// _meta session_id and no ~/.claude/current-session-id file (HOME is an empty
// temp dir in call) is unscoped.
func TestListAgentsNoSessionNoFilePassesThrough(t *testing.T) {
	s := openTestStore(t)

	for _, a := range []struct{ name, sess, team string }{
		{"@alpha-lead", "sess-alpha", "alpha"},
		{"@beta-lead", "sess-beta", "beta"},
	} {
		call(t, s, "registerPeer", map[string]interface{}{
			"agent_name":   a.name,
			"runtime":      "claude_code",
			"relationship": "lead",
			"team_name":    a.team,
			"session_id":   a.sess,
		})
	}

	result, callErr := call(t, s, "roster_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("roster_listAgents: %v", callErr)
	}
	var views []struct {
		AgentName string `json:"agent_name"`
	}
	parseResult(t, result, &views)
	if len(views) != 2 {
		t.Fatalf("expected anonymous caller to see both agents, got %+v", views)
	}
}

// TestListAgentsSessionFileNeverScopes: ~/.claude/current-session-id names
// whichever session last wrote it, so neither transport is scoped by it; a
// caller with no session id of its own sees the roster unscoped.
func TestListAgentsSessionFileNeverScopes(t *testing.T) {
	s := openTestStore(t)

	for _, a := range []struct{ name, sess, team string }{
		{"@alpha-lead", "sess-alpha", "alpha"},
		{"@beta-lead", "sess-beta", "beta"},
	} {
		call(t, s, "registerPeer", map[string]interface{}{
			"agent_name":   a.name,
			"runtime":      "claude_code",
			"relationship": "lead",
			"team_name":    a.team,
			"session_id":   a.sess,
		})
	}

	writeSessionFile(t, "sess-alpha")
	raw, _ := json.Marshal(map[string]interface{}{
		"name":      "roster_listAgents",
		"arguments": map[string]interface{}{},
		"_meta":     map[string]interface{}{"agent_type": "@alpha-lead"},
	})

	for name, handle := range map[string]func(store.Store, json.RawMessage) (mcproster.Result, *mcproster.CallError){
		"stdio": mcproster.HandleToolCall, "http": mcproster.HandleToolCallHTTP,
	} {
		result, callErr := handle(s, raw)
		if callErr != nil {
			t.Fatalf("%s roster_listAgents: %v", name, callErr)
		}
		var views []struct {
			AgentName string `json:"agent_name"`
		}
		parseResult(t, result, &views)
		if len(views) != 2 {
			t.Fatalf("%s caller was scoped by the shared session file: got %d agents, want 2", name, len(views))
		}
	}
}

func writeSessionFile(t *testing.T, sessionID string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "current-session-id"), []byte(sessionID+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRegisterPeer_ConcurrentSessionsNeverBindTheFileSession is the roster
// form of the 2026-11-03 race: two leads register at once while the shared
// file names the OTHER one. A registration carrying its own identity binds its
// own session; one with none is refused instead of binding the file's session.
func TestRegisterPeer_ConcurrentSessionsNeverBindTheFileSession(t *testing.T) {
	s := openTestStore(t)
	writeSessionFile(t, "sess-beta")

	reg := func(meta map[string]interface{}, name string) (mcproster.Result, *mcproster.CallError) {
		raw, _ := json.Marshal(map[string]interface{}{
			"name": "registerPeer",
			"arguments": map[string]interface{}{
				"agent_name": name, "runtime": "claude_code", "relationship": "lead", "team_name": "alpha",
			},
			"_meta": meta,
		})
		if ce := mcproster.CheckStdioIdentity(raw); ce != nil {
			return mcproster.Result{}, ce
		}
		return mcproster.HandleToolCall(s, raw)
	}

	if _, ce := reg(map[string]interface{}{"session_id": "sess-alpha"}, ""); ce != nil {
		t.Fatalf("identified registration refused: %v", ce)
	}
	id, err := s.ResolveRosterID(context.Background(), "sess-alpha", "")
	if err != nil {
		t.Fatalf("alpha lead not bound to its own session: %v", err)
	}
	if e, _ := s.GetRosterEntry(context.Background(), id); e.TeamName != "alpha" {
		t.Fatalf("alpha lead team = %q", e.TeamName)
	}

	_, ce := reg(map[string]interface{}{"claudecode/toolUseId": "toolu_x"}, "@stray")
	if ce == nil || ce.Code != -32001 {
		t.Fatalf("unidentified registerPeer: got %v, want -32001", ce)
	}
	if _, err := s.ResolveRosterID(context.Background(), "sess-beta", "@stray"); err == nil {
		t.Fatal("unidentified registration was bound to the shared file's session")
	}
}

func TestCheckStdioIdentity_Roster(t *testing.T) {
	params := func(name string, args, meta map[string]interface{}) json.RawMessage {
		raw, _ := json.Marshal(map[string]interface{}{"name": name, "arguments": args, "_meta": meta})
		return raw
	}
	noSess := map[string]interface{}{"agent_name": "", "runtime": "claude_code", "relationship": "lead"}
	withSess := map[string]interface{}{"agent_name": "", "runtime": "claude_code", "relationship": "lead", "session_id": "s-1"}
	cases := []struct {
		name    string
		raw     json.RawMessage
		runtime string
		refused bool
	}{
		{"registerPeer without any identity", params("registerPeer", noSess, nil), "", true},
		{"registerPeer with explicit session_id arg", params("registerPeer", withSess, nil), "", false},
		{"registerPeer with _meta.session_id", params("registerPeer", noSess, map[string]interface{}{"session_id": "s-1"}), "", false},
		{"registerPeer from Codex turn", params("registerPeer", noSess, map[string]interface{}{"x-codex-turn-metadata": map[string]interface{}{"session_id": "c-1"}}), "", false},
		{"registerPeer under TEAMSTER_RUNTIME=codex", params("registerPeer", noSess, nil), "codex", false},
		{"read without identity", params("roster_listAgents", map[string]interface{}{}, nil), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEAMSTER_RUNTIME", tc.runtime)
			if ce := mcproster.CheckStdioIdentity(tc.raw); (ce != nil) != tc.refused {
				t.Fatalf("refused = %v (%v), want %v", ce != nil, ce, tc.refused)
			}
		})
	}
}

// TestRegisterPeerPropagatesTeamNameToSession confirms registerPeer's
// team_name propagates onto the underlying sessions row (sessions.team_name
// is unscoped by agent_name — see store.SetSessionTeam) so that auto-
// registered teammates joining later inherit it (internal/server's
// dispatchObservability early-upsert reads the lead's session row).
func TestRegisterPeerPropagatesTeamNameToSession(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Seed the lead's session row as hookd's auto-registration would have
	// already created it before /teamster:bootstrap calls registerPeer.
	// SetSessionTeam is UPDATE-only (see store.SetSessionTeam), so there
	// must be an existing row for propagation to have anything to update.
	if err := s.CreateSession(ctx, store.Session{
		SessionID: "sess-1",
		AgentName: "",
		Host:      "host-a",
		Status:    store.SessionStatusActive,
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	_, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@lead",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-1",
		"team_name":    "ops",
	})
	if callErr != nil {
		t.Fatalf("registerPeer: %v", callErr)
	}

	sess, err := s.GetSession(ctx, store.SessionKey{SessionID: "sess-1", AgentName: ""})
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.TeamName != "ops" {
		t.Fatalf("session team_name = %q, want ops", sess.TeamName)
	}
}

// TestRegisterPeerPropagatesTeamNameToSiblingRosterEntries confirms that
// registering a peer with a team_name updates every other agent_roster entry
// already bound to the same session_id — covering the ordering where a
// teammate auto-registered (empty team_name) before the lead's
// /teamster:bootstrap call named the team.
func TestRegisterPeerPropagatesTeamNameToSiblingRosterEntries(t *testing.T) {
	s := openTestStore(t)

	result, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@scout",
		"runtime":      "claude_code",
		"relationship": "teammate",
		"session_id":   "sess-1",
	})
	if callErr != nil {
		t.Fatalf("registerPeer @scout: %v", callErr)
	}
	var scoutReg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &scoutReg)

	_, callErr = call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@lead",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-1",
		"team_name":    "ops",
	})
	if callErr != nil {
		t.Fatalf("registerPeer lead: %v", callErr)
	}

	scoutEntry, err := s.GetRosterEntry(context.Background(), scoutReg.RosterID)
	if err != nil {
		t.Fatalf("GetRosterEntry: %v", err)
	}
	if scoutEntry.TeamName != "ops" {
		t.Fatalf("@scout roster team_name = %q, want ops (propagated from lead's registerPeer)", scoutEntry.TeamName)
	}
}

// TestRegisterPeerDedupsExistingSessionAgent confirms that calling
// registerPeer for a (session_id, agent_name) pair that hookd already
// auto-registered updates the existing roster entry in place — rather than
// creating a second entry — and still mints a fresh bearer token.
func TestRegisterPeerDedupsExistingSessionAgent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Simulate hookd's auto-registration of the lead (empty agent_name) on
	// the first hook event, before /teamster:bootstrap runs.
	autoResult, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-dedup",
	})
	if callErr != nil {
		t.Fatalf("registerPeer (auto): %v", callErr)
	}
	var autoReg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, autoResult, &autoReg)
	assertNoTokenIssued(t, s, autoResult, autoReg.RosterID)

	// Bootstrap now calls registerPeer with the same session_id + agent_name
	// to name the team.
	bootResult, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-dedup",
		"team_name":    "dedup-team",
	})
	if callErr != nil {
		t.Fatalf("registerPeer (bootstrap): %v", callErr)
	}
	var bootReg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, bootResult, &bootReg)

	if bootReg.RosterID != autoReg.RosterID {
		t.Fatalf("expected dedup to reuse roster_id %q, got new roster_id %q", autoReg.RosterID, bootReg.RosterID)
	}
	// The dedup path used to mint a fresh token for an EXISTING entry, so anyone
	// who knew a session id could obtain a credential for it. It must not.
	assertNoTokenIssued(t, s, bootResult, bootReg.RosterID)

	entries, err := s.ListRosterEntries(ctx, store.RosterFilter{})
	if err != nil {
		t.Fatalf("ListRosterEntries: %v", err)
	}
	var matches int
	for _, e := range entries {
		if e.SessionID != nil && *e.SessionID == "sess-dedup" && e.AgentName == "" {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("expected exactly 1 roster entry for (sess-dedup, \"\"), got %d", matches)
	}

	entry, err := s.GetRosterEntry(ctx, bootReg.RosterID)
	if err != nil {
		t.Fatalf("GetRosterEntry: %v", err)
	}
	if entry.TeamName != "dedup-team" {
		t.Fatalf("entry.TeamName = %q, want dedup-team", entry.TeamName)
	}
}

// TestRegisterPeerAutoPopulatesSessionIDFromMeta confirms that when a caller
// omits session_id from registerPeer's arguments (the normal case — the
// agent shouldn't need to know it), the dispatch layer fills it in from the
// already-resolved _meta.session_id, so the existing dedup logic finds and
// updates the hookd-auto-registered entry instead of creating an orphan.
func TestRegisterPeerAutoPopulatesSessionIDFromMeta(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Simulate hookd's auto-registration of the lead (empty agent_name) on
	// the first hook event.
	autoResult, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "",
		"runtime":      "claude_code",
		"relationship": "lead",
		"session_id":   "sess-autometa",
	})
	if callErr != nil {
		t.Fatalf("registerPeer (auto): %v", callErr)
	}
	var autoReg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, autoResult, &autoReg)

	// Agent calls registerPeer WITHOUT session_id in arguments — only in
	// _meta, as the MCP transport supplies it. Dispatch must fill it in so
	// the dedup path fires.
	bootResult, callErr := callAs(t, s, "sess-autometa", "", "registerPeer", map[string]interface{}{
		"agent_name":   "",
		"runtime":      "claude_code",
		"relationship": "lead",
		"team_name":    "meta-team",
	})
	if callErr != nil {
		t.Fatalf("registerPeer (no explicit session_id): %v", callErr)
	}
	var bootReg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, bootResult, &bootReg)

	if bootReg.RosterID != autoReg.RosterID {
		t.Fatalf("expected dedup via meta session_id to reuse roster_id %q, got new roster_id %q", autoReg.RosterID, bootReg.RosterID)
	}

	entries, err := s.ListRosterEntries(ctx, store.RosterFilter{})
	if err != nil {
		t.Fatalf("ListRosterEntries: %v", err)
	}
	var matches int
	for _, e := range entries {
		if e.SessionID != nil && *e.SessionID == "sess-autometa" && e.AgentName == "" {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("expected exactly 1 roster entry for (sess-autometa, \"\"), got %d — auto-fill did not prevent an orphan", matches)
	}
}

// TestRegisterPeerExplicitSessionIDOverridesMeta confirms that when a caller
// DOES pass session_id explicitly in arguments, it takes precedence over
// _meta.session_id — preserving prior behavior for callers that already
// supply it (or a caller whose meta session differs from the target).
func TestRegisterPeerExplicitSessionIDOverridesMeta(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	autoResult, callErr := call(t, s, "registerPeer", map[string]interface{}{
		"agent_name":   "@worker",
		"runtime":      "codex",
		"relationship": "peer",
		"session_id":   "sess-real",
	})
	if callErr != nil {
		t.Fatalf("registerPeer (auto): %v", callErr)
	}
	var autoReg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, autoResult, &autoReg)

	// _meta carries a DIFFERENT session_id, but arguments explicitly pass
	// "sess-real" — the explicit argument must win.
	result, callErr := callAs(t, s, "sess-other", "@worker", "registerPeer", map[string]interface{}{
		"agent_name":   "@worker",
		"runtime":      "codex",
		"relationship": "peer",
		"session_id":   "sess-real",
	})
	if callErr != nil {
		t.Fatalf("registerPeer (explicit session_id): %v", callErr)
	}
	var reg struct {
		RosterID string `json:"roster_id"`
	}
	parseResult(t, result, &reg)

	if reg.RosterID != autoReg.RosterID {
		t.Fatalf("expected explicit session_id to dedup against sess-real entry (roster_id %q), got new roster_id %q", autoReg.RosterID, reg.RosterID)
	}

	entries, err := s.ListRosterEntries(ctx, store.RosterFilter{})
	if err != nil {
		t.Fatalf("ListRosterEntries: %v", err)
	}
	var matches int
	for _, e := range entries {
		if e.AgentName == "@worker" {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("expected exactly 1 roster entry for @worker, got %d", matches)
	}
}

// --- helpers ---

func parseResult(t *testing.T, result mcproster.Result, dest interface{}) {
	t.Helper()
	if len(result.Content) == 0 {
		t.Fatal("empty result content")
	}
	text, ok := result.Content[0]["text"].(string)
	if !ok {
		t.Fatal("result content[0] has no text field")
	}
	if err := json.Unmarshal([]byte(text), dest); err != nil {
		t.Fatalf("unmarshal result: %v (text: %s)", err, text)
	}
}

func rawText(t *testing.T, result mcproster.Result) string {
	t.Helper()
	if len(result.Content) == 0 {
		t.Fatal("empty result content")
	}
	text, ok := result.Content[0]["text"].(string)
	if !ok {
		t.Fatal("result content[0] has no text field")
	}
	return text
}

// A "found nothing" list must be the JSON array [], never null (#43, same
// class as #34): null is indistinguishable from an error or a filtered result,
// and a caller that reads it reports a wrong model of the system.
func TestListTools_EmptyResultIsEmptyArrayNotNull(t *testing.T) {
	s := openTestStore(t)

	res, cerr := call(t, s, "roster_listAgents", map[string]interface{}{})
	if cerr != nil {
		t.Fatalf("roster_listAgents: %v", cerr)
	}
	if got := rawText(t, res); got != "[]" {
		t.Errorf("roster_listAgents on an empty roster = %s, want []", got)
	}

	res, cerr = callAs(t, s, "remote-unknown-0000", "", "roster_listAgents", map[string]interface{}{})
	if cerr != nil {
		t.Fatalf("roster_listAgents (unknown caller): %v", cerr)
	}
	if got := rawText(t, res); got != "[]" {
		t.Errorf("roster_listAgents scoped to nothing = %s, want []", got)
	}

	res, cerr = call(t, s, "getRosterEntry", map[string]interface{}{"bus_team": "no-such-team"})
	if cerr != nil {
		t.Fatalf("getRosterEntry bus_team: %v", cerr)
	}
	if got := rawText(t, res); got != "[]" {
		t.Errorf("getRosterEntry(bus_team) with no match = %s, want []", got)
	}
}

// The harness's implicit per-session team name (session-<8 hex>) is a
// different namespace from a registered team name and must be refused at the
// write boundary, on both registerPeer write paths, leaving the roster and
// sessions rows blank (#43). Refusing loudly, not silently blanking, is
// deliberate: the caller needs to learn what to pass instead.
func TestRegisterPeerRejectsHarnessAutoTeamName(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const sid = "sess-auto"
	const auto = "session-8aec830c"

	if err := s.CreateSession(ctx, store.Session{SessionID: sid, AgentName: "", Host: "host-a", Status: store.SessionStatusActive}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	args := func(team string) map[string]interface{} {
		a := map[string]interface{}{"agent_name": "@lead", "runtime": "claude_code", "relationship": "lead", "session_id": sid}
		if team != "" {
			a["team_name"] = team
		}
		return a
	}
	assertBlank := func(where string) {
		t.Helper()
		sess, err := s.GetSession(ctx, store.SessionKey{SessionID: sid, AgentName: ""})
		if err != nil {
			t.Fatalf("%s: GetSession: %v", where, err)
		}
		if sess.TeamName != "" {
			t.Errorf("%s: sessions.team_name = %q, want blank", where, sess.TeamName)
		}
		entries, err := s.ListRosterEntries(ctx, store.RosterFilter{})
		if err != nil {
			t.Fatalf("%s: ListRosterEntries: %v", where, err)
		}
		for _, e := range entries {
			if e.TeamName != "" {
				t.Errorf("%s: roster %s team_name = %q, want blank", where, e.RosterID, e.TeamName)
			}
		}
	}

	// Fresh-registration path: no roster row exists yet.
	_, cerr := call(t, s, "registerPeer", args(auto))
	if cerr == nil {
		t.Fatal("fresh path: registerPeer accepted the harness's auto team name")
	}
	if !strings.Contains(cerr.Message, "implicit") || !strings.Contains(cerr.Message, "omit team_name") || !strings.Contains(cerr.Message, "Do not invent") {
		t.Errorf("error should name the rule and what to pass instead, got %q", cerr.Message)
	}
	assertBlank("fresh path")

	// Dedup path: a row for (session, agent) already exists.
	if _, cerr := call(t, s, "registerPeer", args("")); cerr != nil {
		t.Fatalf("registerPeer without team_name: %v", cerr)
	}
	if _, cerr := call(t, s, "registerPeer", args(auto)); cerr == nil {
		t.Fatal("dedup path: registerPeer accepted the harness's auto team name")
	}
	assertBlank("dedup path")

	// A real name still registers and propagates.
	if _, cerr := call(t, s, "registerPeer", args("ops")); cerr != nil {
		t.Fatalf("registerPeer with a real team name: %v", cerr)
	}
	sess, err := s.GetSession(ctx, store.SessionKey{SessionID: sid, AgentName: ""})
	if err != nil || sess.TeamName != "ops" {
		t.Errorf("real team name should still propagate, got %q (%v)", sess.TeamName, err)
	}
}

// TestListAgents_ScopedByInjectedAgentName: hookd injects the bare resolved
// name; a pane teammate whose agent_type is "general-purpose" still finds its
// "@"-named roster row and is scoped to its own team.
func TestListAgents_ScopedByInjectedAgentName(t *testing.T) {
	s := openTestStore(t)
	for _, a := range []struct{ name, sess, team string }{
		{"@chunk-a", "sess-pane", "alpha"},
		{"@beta-lead", "sess-beta", "beta"},
	} {
		call(t, s, "registerPeer", map[string]interface{}{
			"agent_name": a.name, "runtime": "claude_code", "relationship": "teammate",
			"team_name": a.team, "session_id": a.sess,
		})
	}
	raw, _ := json.Marshal(map[string]interface{}{
		"name": "roster_listAgents", "arguments": map[string]interface{}{},
		"_meta": map[string]interface{}{"session_id": "sess-pane", "agent_type": "general-purpose", "agent_name": "chunk-a"},
	})
	result, callErr := mcproster.HandleToolCallHTTP(s, raw)
	if callErr != nil {
		t.Fatal(callErr)
	}
	var views []struct {
		AgentName string `json:"agent_name"`
	}
	parseResult(t, result, &views)
	if len(views) != 1 || views[0].AgentName != "@chunk-a" {
		t.Fatalf("pane teammate saw %+v, want only its own team (@chunk-a)", views)
	}
}
