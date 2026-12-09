package health_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	mcphealth "github.com/bmjdotnet/teamster/internal/mcp/health"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
)

func openMainStore(t *testing.T) store.Store {
	t.Helper()
	s, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// memGaugeStore is a trivial in-memory gauge.GaugeStore for testing.
type memGaugeStore struct {
	mu   sync.Mutex
	rows map[gauge.GaugeKey]gauge.GaugeRow
}

func newMemGaugeStore() *memGaugeStore {
	return &memGaugeStore{rows: make(map[gauge.GaugeKey]gauge.GaugeRow)}
}

func (m *memGaugeStore) Upsert(_ context.Context, row gauge.GaugeRow) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := gauge.GaugeKey{Host: row.Host, SessionID: row.SessionID, AgentName: row.AgentName}
	m.rows[key] = row
	return nil
}

func (m *memGaugeStore) Get(_ context.Context, key gauge.GaugeKey) (gauge.GaugeRow, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[key]
	return row, ok, nil
}

func (m *memGaugeStore) List(_ context.Context, filter gauge.GaugeFilter) ([]gauge.GaugeRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []gauge.GaugeRow
	for _, row := range m.rows {
		if filter.Host != "" && row.Host != filter.Host {
			continue
		}
		if filter.Runtime != "" && row.Runtime != filter.Runtime {
			continue
		}
		if filter.RosterID != "" && (row.RosterID == nil || *row.RosterID != filter.RosterID) {
			continue
		}
		if filter.MinUpdatedAt != nil && row.UpdatedAt.Before(*filter.MinUpdatedAt) {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

func (m *memGaugeStore) SweepOffline(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, row := range m.rows {
		if row.UpdatedAt.Before(cutoff) {
			delete(m.rows, k)
			n++
		}
	}
	return n, nil
}

func (m *memGaugeStore) UpdateActivity(_ context.Context, key gauge.GaugeKey, display, tool string, ts time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.rows[key]
	row.LastActivityDisplay = display
	row.LastActivityTool = tool
	row.LastActivityTs = &ts
	m.rows[key] = row
	return nil
}

// call dispatches a tools/call with no _meta (anonymous caller). Points HOME
// at an isolated empty temp dir first — this host's own CLAUDE.md notes it
// constantly has a real ~/.claude/current-session-id from an active Claude
// session, which would otherwise leak into resolveSessionID's fallback and
// make caller-team-scoping non-deterministic in tests. See
// internal/mcp/wms/identity_test.go for the same pattern.
func call(t *testing.T, mainStore store.Store, gaugeStore gauge.GaugeStore, toolName string, args map[string]interface{}) (mcphealth.Result, *mcphealth.CallError) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	params := map[string]interface{}{
		"name":      toolName,
		"arguments": args,
	}
	raw, _ := json.Marshal(params)
	return mcphealth.HandleToolCall(mainStore, gaugeStore, nil, raw)
}

// callAs dispatches a tools/call with an explicit _meta identity, so tests
// can exercise caller-team-scoping deterministically.
func callAs(t *testing.T, mainStore store.Store, gaugeStore gauge.GaugeStore, sessionID, agentType, toolName string, args map[string]interface{}) (mcphealth.Result, *mcphealth.CallError) {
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
	return mcphealth.HandleToolCall(mainStore, gaugeStore, nil, raw)
}

func seedGaugeRow(t *testing.T, gs gauge.GaugeStore, host, sessID, agentName, runtime, model, pressure string, rosterID *string, fillPct float64) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	row := gauge.GaugeRow{
		Host:            host,
		SessionID:       sessID,
		AgentName:       agentName,
		RosterID:        rosterID,
		Runtime:         runtime,
		Model:           model,
		PressureLevel:   pressure,
		CollectorStatus: "fresh",
		ContextFillPct:  fillPct,
		UpdatedAt:       now,
		LastActivityTs:  &now,
	}
	if err := gs.Upsert(ctx, row); err != nil {
		t.Fatalf("seed gauge: %v", err)
	}
}

func seedRosterEntry(t *testing.T, ms store.Store, rosterID, sessID, agentName, teamName, relationship string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	sid := sessID
	entry := store.RosterEntry{
		RosterID:     rosterID,
		SessionID:    &sid,
		AgentName:    agentName,
		Host:         "host-a",
		Runtime:      "claude_code",
		Relationship: relationship,
		TeamName:     teamName,
		CreatedAt:    now,
		BoundAt:      &now,
	}
	if err := ms.CreateRosterEntry(ctx, entry); err != nil {
		t.Fatalf("seed roster: %v", err)
	}
	// Also create a session so liveness can be computed.
	sess := store.Session{
		SessionID: sessID,
		AgentName: agentName,
		Host:      "host-a",
		LastSeen:  now,
		Status:    store.SessionStatusActive,
	}
	_ = ms.UpsertSession(ctx, sess)
}

func TestListAgentsReturnsGaugeRows(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rid := "r-1"
	seedRosterEntry(t, ms, "r-1", "sess-1", "@scout", "ops", "teammate")
	seedGaugeRow(t, gs, "host-a", "sess-1", "@scout", "claude_code", "opus", "ok", &rid, 25.0)

	result, callErr := call(t, ms, gs, "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}

	var views []struct {
		RosterID       *string `json:"roster_id"`
		AgentName      string  `json:"agent_name"`
		Liveness       string  `json:"liveness"`
		ContextFillPct float64 `json:"context_fill_pct"`
		TeamName       string  `json:"team_name"`
	}
	parseResult(t, result, &views)

	if len(views) == 0 {
		t.Fatal("expected at least 1 agent")
	}
	v := views[0]
	if v.RosterID == nil || *v.RosterID != "r-1" {
		t.Fatalf("roster_id = %v, want r-1", v.RosterID)
	}
	if v.AgentName != "@scout" {
		t.Fatalf("agent_name = %s, want @scout", v.AgentName)
	}
	if v.TeamName != "ops" {
		t.Fatalf("team_name = %s, want ops", v.TeamName)
	}
	if v.ContextFillPct != 25.0 {
		t.Fatalf("context_fill_pct = %.1f, want 25.0", v.ContextFillPct)
	}
}

func TestListAgentsSurfacesAgentIDAndDescription(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rid := "r-desc"
	sid := "sess-desc"
	now := time.Now().UTC()
	if err := ms.UpsertRosterEntry(context.Background(), store.RosterEntry{
		RosterID: rid, SessionID: &sid, AgentName: "@Explore-5", Host: "host-a",
		Runtime: "claude_code", Relationship: "subagent", AgentID: "a1b2c3",
		Description: "Scout macOS identity pipeline", CreatedAt: now, BoundAt: &now,
	}); err != nil {
		t.Fatalf("seed roster: %v", err)
	}
	seedGaugeRow(t, gs, "host-a", sid, "@Explore-5", "claude_code", "opus", "ok", &rid, 10.0)

	result, callErr := call(t, ms, gs, "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}
	var views []struct {
		AgentName   string `json:"agent_name"`
		AgentID     string `json:"agent_id"`
		Description string `json:"description"`
	}
	parseResult(t, result, &views)
	if len(views) == 0 {
		t.Fatal("expected at least 1 agent")
	}
	if views[0].AgentID != "a1b2c3" || views[0].Description != "Scout macOS identity pipeline" {
		t.Fatalf("agent_id/description = %q/%q", views[0].AgentID, views[0].Description)
	}
}

// TestListAgentsSurfacesLastActivityTag confirms the health API exposes
// last_activity_tag from gauge.GaugeRow.LastActivityTool — see that field's
// doc comment: it's misleadingly named "tool" but has held the display's
// color tag (READ/EDIT/GOAL/...) since server.go's activityFromData wiring.
// This is what lets ctop color an idle agent's fallback activity text by its
// canonical tag instead of dim grey.
func TestListAgentsSurfacesLastActivityTag(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()
	t.Setenv("HOME", t.TempDir())

	ctx := context.Background()
	now := time.Now().UTC()
	if err := gs.Upsert(ctx, gauge.GaugeRow{
		Host:                "host-a",
		SessionID:           "sess-1",
		AgentName:           "@scout",
		Runtime:             "claude_code",
		CollectorStatus:     "fresh",
		UpdatedAt:           now,
		LastActivityTs:      &now,
		LastActivityDisplay: "editing __foo.go__",
		LastActivityTool:    "EDIT",
	}); err != nil {
		t.Fatalf("seed gauge: %v", err)
	}

	result, callErr := call(t, ms, gs, "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}

	var views []struct {
		AgentName           string `json:"agent_name"`
		LastActivityDisplay string `json:"last_activity_display"`
		LastActivityTag     string `json:"last_activity_tag"`
	}
	parseResult(t, result, &views)

	if len(views) == 0 {
		t.Fatal("expected at least 1 agent")
	}
	v := views[0]
	if v.LastActivityDisplay != "editing __foo.go__" {
		t.Fatalf("last_activity_display = %q, want %q", v.LastActivityDisplay, "editing __foo.go__")
	}
	if v.LastActivityTag != "EDIT" {
		t.Fatalf("last_activity_tag = %q, want %q", v.LastActivityTag, "EDIT")
	}
}

// TestListAgentsSurfacesIsProcessing confirms is_processing is sourced from
// the caller-supplied TurnStateLookup (hookd's in-memory turnStateTracker in
// production) rather than anything stored in the gauge row or roster entry.
func TestListAgentsSurfacesIsProcessing(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()
	t.Setenv("HOME", t.TempDir())

	rid := "r-1"
	seedRosterEntry(t, ms, rid, "sess-1", "@scout", "ops", "teammate")
	seedGaugeRow(t, gs, "host-a", "sess-1", "@scout", "claude_code", "opus", "ok", &rid, 25.0)

	turnLookup := func(sessionID, agentName string) bool {
		return sessionID == "sess-1" && agentName == "@scout"
	}

	params := map[string]interface{}{
		"name":      "health_listAgents",
		"arguments": map[string]interface{}{},
	}
	raw, _ := json.Marshal(params)
	result, callErr := mcphealth.HandleToolCall(ms, gs, turnLookup, raw)
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}

	var views []struct {
		AgentName    string `json:"agent_name"`
		IsProcessing bool   `json:"is_processing"`
	}
	parseResult(t, result, &views)

	if len(views) != 1 || !views[0].IsProcessing {
		t.Fatalf("views = %+v, want 1 view with is_processing=true", views)
	}
}

// TestListAgentsSurfacesSessionCost confirms session_cost_usd (statusLine's
// cost.total_cost_usd, written via POST /context) flows through to the
// agent-facing view — not just stored, but visible to callers.
func TestListAgentsSurfacesSessionCost(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rid := "r-cost"
	seedRosterEntry(t, ms, rid, "sess-cost", "@lead", "ops", "lead")
	now := time.Now().UTC()
	if err := gs.Upsert(context.Background(), gauge.GaugeRow{
		Host:            "host-a",
		SessionID:       "sess-cost",
		AgentName:       "@lead",
		RosterID:        &rid,
		Runtime:         "claude_code",
		Model:           "opus",
		PressureLevel:   "ok",
		CollectorStatus: "fresh",
		SessionCostUSD:  12.34,
		UpdatedAt:       now,
		LastActivityTs:  &now,
	}); err != nil {
		t.Fatalf("seed gauge: %v", err)
	}

	result, callErr := call(t, ms, gs, "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}

	var views []struct {
		AgentName      string  `json:"agent_name"`
		SessionCostUSD float64 `json:"session_cost_usd"`
	}
	parseResult(t, result, &views)

	if len(views) != 1 || views[0].SessionCostUSD != 12.34 {
		t.Fatalf("views = %+v, want 1 view with session_cost_usd=12.34", views)
	}
}

func TestGetAgentSnapshot(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rid := "r-snap"
	seedRosterEntry(t, ms, rid, "sess-snap", "@lead", "team-x", "lead")
	ctx := context.Background()
	now := time.Now().UTC()
	comp := `{"system":10000,"user":5000}`
	if err := gs.Upsert(ctx, gauge.GaugeRow{
		Host:                "host-a",
		SessionID:           "sess-snap",
		AgentName:           "@lead",
		RosterID:            &rid,
		Runtime:             "claude_code",
		Model:               "opus",
		ContextWindowTokens: 200000,
		ContextTokensUsed:   80000,
		ContextTokensFree:   120000,
		ContextFillPct:      40.0,
		LongContextActive:   true,
		PressureLevel:       "warning",
		CollectorStatus:     "fresh",
		CompositionJSON:     &comp,
		TokensInTotal:       50000,
		TokensOutTotal:      30000,
		UpdatedAt:           now,
	}); err != nil {
		t.Fatal(err)
	}

	result, callErr := call(t, ms, gs, "health_getAgentSnapshot", map[string]interface{}{
		"roster_id": rid,
	})
	if callErr != nil {
		t.Fatalf("health_getAgentSnapshot: %v", callErr)
	}

	var snap struct {
		ContextWindowTokens int64   `json:"context_window_tokens"`
		ContextTokensUsed   int64   `json:"context_tokens_used"`
		ContextFillPct      float64 `json:"context_fill_pct"`
		LongContextActive   bool    `json:"long_context_active"`
		PressureLevel       string  `json:"pressure_level"`
		CompositionJSON     *string `json:"composition_json"`
	}
	parseResult(t, result, &snap)

	if snap.ContextWindowTokens != 200000 {
		t.Fatalf("context_window_tokens = %d, want 200000", snap.ContextWindowTokens)
	}
	if snap.ContextTokensUsed != 80000 {
		t.Fatalf("context_tokens_used = %d, want 80000", snap.ContextTokensUsed)
	}
	if !snap.LongContextActive {
		t.Fatal("expected long_context_active=true")
	}
	if snap.PressureLevel != "warning" {
		t.Fatalf("pressure_level = %s, want warning", snap.PressureLevel)
	}
	if snap.CompositionJSON == nil || *snap.CompositionJSON != comp {
		t.Fatal("composition_json mismatch")
	}
}

func TestGetAgentSnapshotNotFound(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	_, callErr := call(t, ms, gs, "health_getAgentSnapshot", map[string]interface{}{
		"roster_id": "nonexistent",
	})
	if callErr == nil {
		t.Fatal("expected NOT_FOUND")
	}
	if callErr.Reason != "NOT_FOUND" {
		t.Fatalf("reason = %s, want NOT_FOUND", callErr.Reason)
	}
}

func TestGetPressureAlerts(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	r1 := "r-ok"
	r2 := "r-warn"
	r3 := "r-crit"
	seedGaugeRow(t, gs, "host-a", "s1", "", "claude_code", "opus", "ok", &r1, 10.0)
	seedGaugeRow(t, gs, "host-a", "s2", "@peer", "codex", "o3-pro", "warning", &r2, 75.0)
	seedGaugeRow(t, gs, "host-b", "s3", "", "claude_code", "opus", "critical", &r3, 95.0)

	result, callErr := call(t, ms, gs, "health_getPressureAlerts", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_getPressureAlerts: %v", callErr)
	}

	var alerts []struct {
		PressureLevel string `json:"pressure_level"`
		AgentName     string `json:"agent_name"`
	}
	parseResult(t, result, &alerts)

	if len(alerts) != 2 {
		t.Fatalf("expected 2 alerts, got %d", len(alerts))
	}

	levels := make(map[string]bool)
	for _, a := range alerts {
		levels[a.PressureLevel] = true
	}
	if !levels["warning"] || !levels["critical"] {
		t.Fatalf("expected warning and critical, got %v", levels)
	}
}

func TestGetTeamSummary(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	r1 := "r-t1"
	r2 := "r-t2"
	seedRosterEntry(t, ms, "r-t1", "s-t1", "@a", "alpha", "teammate")
	seedRosterEntry(t, ms, "r-t2", "s-t2", "@b", "alpha", "teammate")
	seedGaugeRow(t, gs, "host-a", "s-t1", "@a", "claude_code", "opus", "ok", &r1, 30.0)
	seedGaugeRow(t, gs, "host-a", "s-t2", "@b", "claude_code", "sonnet", "warning", &r2, 70.0)

	result, callErr := call(t, ms, gs, "health_getTeamSummary", map[string]interface{}{
		"team_name": "alpha",
	})
	if callErr != nil {
		t.Fatalf("health_getTeamSummary: %v", callErr)
	}

	var summary struct {
		TeamName       string  `json:"team_name"`
		AgentCount     int     `json:"agent_count"`
		AvgContextFill float64 `json:"avg_context_fill_pct"`
		WarningCount   int     `json:"warning_count"`
	}
	parseResult(t, result, &summary)

	if summary.TeamName != "alpha" {
		t.Fatalf("team_name = %s, want alpha", summary.TeamName)
	}
	if summary.AgentCount != 2 {
		t.Fatalf("agent_count = %d, want 2", summary.AgentCount)
	}
	if summary.AvgContextFill != 50.0 {
		t.Fatalf("avg_context_fill = %.1f, want 50.0", summary.AvgContextFill)
	}
	if summary.WarningCount != 1 {
		t.Fatalf("warning_count = %d, want 1", summary.WarningCount)
	}
}

func TestUnknownTool(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	_, callErr := call(t, ms, gs, "nonexistent_tool", map[string]interface{}{})
	if callErr == nil {
		t.Fatal("expected error")
	}
	if callErr.Code != -32601 {
		t.Fatalf("expected code -32601, got %d", callErr.Code)
	}
}

func TestListAgentsScopedToCallerTeam(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rA1 := "r-a1"
	rA2 := "r-a2"
	rB1 := "r-b1"
	seedRosterEntry(t, ms, rA1, "sess-alpha", "@a1", "alpha", "teammate")
	seedRosterEntry(t, ms, rA2, "sess-alpha", "@a2", "alpha", "teammate")
	seedRosterEntry(t, ms, rB1, "sess-beta", "@b1", "beta", "lead")
	seedGaugeRow(t, gs, "host-a", "sess-alpha", "@a1", "claude_code", "opus", "ok", &rA1, 10.0)
	seedGaugeRow(t, gs, "host-a", "sess-alpha", "@a2", "claude_code", "opus", "ok", &rA2, 20.0)
	seedGaugeRow(t, gs, "host-b", "sess-beta", "@b1", "claude_code", "opus", "ok", &rB1, 30.0)

	result, callErr := callAs(t, ms, gs, "sess-alpha", "@a1", "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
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

// TestListAgentsUnknownCallerPassesThrough: a session_id with no roster entry
// sees the unscoped hub view rather than an empty list that reads as an outage.
func TestListAgentsUnknownCallerPassesThrough(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rA := "r-a1"
	rB := "r-b1"
	seedRosterEntry(t, ms, rA, "sess-alpha", "@a1", "alpha", "teammate")
	seedRosterEntry(t, ms, rB, "sess-beta", "@b1", "beta", "lead")
	seedGaugeRow(t, gs, "host-a", "sess-alpha", "@a1", "claude_code", "opus", "ok", &rA, 10.0)
	seedGaugeRow(t, gs, "host-b", "sess-beta", "@b1", "claude_code", "opus", "ok", &rB, 30.0)

	result, callErr := callAs(t, ms, gs, "sess-ghost", "@ghost", "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}
	var views []struct {
		AgentName string `json:"agent_name"`
	}
	parseResult(t, result, &views)
	if len(views) != 2 {
		t.Fatalf("expected unknown caller to see both agents unscoped, got %+v", views)
	}
}

// TestListAgentsNoSessionNoFilePassesThrough: no _meta session_id and no
// fallback file (HOME is an empty temp dir in call) means unscoped.
func TestListAgentsNoSessionNoFilePassesThrough(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rA := "r-a1"
	rB := "r-b1"
	seedRosterEntry(t, ms, rA, "sess-alpha", "@a1", "alpha", "teammate")
	seedRosterEntry(t, ms, rB, "sess-beta", "@b1", "beta", "lead")
	seedGaugeRow(t, gs, "host-a", "sess-alpha", "@a1", "claude_code", "opus", "ok", &rA, 10.0)
	seedGaugeRow(t, gs, "host-b", "sess-beta", "@b1", "claude_code", "opus", "ok", &rB, 30.0)

	result, callErr := call(t, ms, gs, "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}
	var views []struct {
		AgentName string `json:"agent_name"`
	}
	parseResult(t, result, &views)
	if len(views) != 2 {
		t.Fatalf("expected anonymous caller to see both agents, got %+v", views)
	}
}

// TestListAgentsSessionFileNeverScopes: see the roster twin. The shared
// ~/.claude/current-session-id names whichever session wrote last, so it
// scopes neither transport; a caller that identifies itself is scoped by its
// own session, which is how two concurrent sessions each see their own team.
func TestListAgentsSessionFileNeverScopes(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rA := "r-a1"
	rB := "r-b1"
	seedRosterEntry(t, ms, rA, "sess-alpha", "", "alpha", "lead")
	seedRosterEntry(t, ms, rB, "sess-beta", "", "beta", "lead")
	seedGaugeRow(t, gs, "host-a", "sess-alpha", "", "claude_code", "opus", "ok", &rA, 10.0)
	seedGaugeRow(t, gs, "host-b", "sess-beta", "", "claude_code", "opus", "ok", &rB, 30.0)

	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "current-session-id"), []byte("sess-alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]interface{}{
		"name":      "health_listAgents",
		"arguments": map[string]interface{}{},
	})

	count := func(handle func(store.Store, gauge.GaugeStore, mcphealth.TurnStateLookup, json.RawMessage) (mcphealth.Result, *mcphealth.CallError)) int {
		t.Helper()
		result, callErr := handle(ms, gs, nil, raw)
		if callErr != nil {
			t.Fatalf("health_listAgents: %v", callErr)
		}
		var views []struct {
			AgentName string `json:"agent_name"`
		}
		parseResult(t, result, &views)
		return len(views)
	}

	if n := count(mcphealth.HandleToolCall); n != 2 {
		t.Fatalf("stdio caller was scoped by the shared session file: got %d agents, want 2", n)
	}
	if n := count(mcphealth.HandleToolCallHTTP); n != 2 {
		t.Fatalf("HTTP caller was scoped by the shared session file: got %d agents, want 2", n)
	}

	// Two sessions asking at once, the file naming alpha: each identified
	// caller sees only its own team.
	for _, sess := range []string{"sess-beta", "sess-alpha"} {
		raw, _ := json.Marshal(map[string]interface{}{
			"name": "health_listAgents", "arguments": map[string]interface{}{},
			"_meta": map[string]interface{}{"session_id": sess},
		})
		result, callErr := mcphealth.HandleToolCallHTTP(ms, gs, nil, raw)
		if callErr != nil {
			t.Fatalf("%s: %v", sess, callErr)
		}
		var views []struct {
			SessionID string `json:"session_id"`
		}
		parseResult(t, result, &views)
		if len(views) != 1 || views[0].SessionID != sess {
			t.Fatalf("%s saw %+v, want only its own team's row", sess, views)
		}
	}
}

func TestGetTeamSummaryRejectsOtherTeam(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	seedRosterEntry(t, ms, "r-alpha", "sess-alpha", "@a", "alpha", "lead")

	_, callErr := callAs(t, ms, gs, "sess-alpha", "@a", "health_getTeamSummary", map[string]interface{}{
		"team_name": "beta",
	})
	if callErr == nil {
		t.Fatal("expected error requesting another team's summary, got none")
	}
	if callErr.Reason != "FORBIDDEN" {
		t.Fatalf("reason = %s, want FORBIDDEN", callErr.Reason)
	}
}

func TestGetTeamSummaryDefaultsToCallerTeam(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	r1 := "r-t1"
	seedRosterEntry(t, ms, r1, "sess-alpha", "@a", "alpha", "lead")
	seedGaugeRow(t, gs, "host-a", "sess-alpha", "@a", "claude_code", "opus", "ok", &r1, 40.0)

	result, callErr := callAs(t, ms, gs, "sess-alpha", "@a", "health_getTeamSummary", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_getTeamSummary: %v", callErr)
	}

	var summary struct {
		TeamName string `json:"team_name"`
	}
	parseResult(t, result, &summary)
	if summary.TeamName != "alpha" {
		t.Fatalf("team_name = %s, want alpha (defaulted from caller)", summary.TeamName)
	}
}

func TestGetPressureAlertsScopedToCallerTeam(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	rA := "r-a-warn"
	rB := "r-b-crit"
	seedRosterEntry(t, ms, rA, "sess-alpha", "@a", "alpha", "teammate")
	seedRosterEntry(t, ms, rB, "sess-beta", "@b", "beta", "teammate")
	seedGaugeRow(t, gs, "host-a", "sess-alpha", "@a", "claude_code", "opus", "warning", &rA, 75.0)
	seedGaugeRow(t, gs, "host-b", "sess-beta", "@b", "claude_code", "opus", "critical", &rB, 95.0)

	result, callErr := callAs(t, ms, gs, "sess-alpha", "@a", "health_getPressureAlerts", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_getPressureAlerts: %v", callErr)
	}

	var alerts []struct {
		AgentName string `json:"agent_name"`
	}
	parseResult(t, result, &alerts)

	if len(alerts) != 1 || alerts[0].AgentName != "@a" {
		t.Fatalf("expected only @a's alert visible, got %+v", alerts)
	}
}

// --- helpers ---

func parseResult(t *testing.T, result mcphealth.Result, dest interface{}) {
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

func rawText(t *testing.T, result mcphealth.Result) string {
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
// class as #34). Covers the MCP tools and the DashboardJSON path that backs
// /health/api/agents and /health/api/alerts, which share these handlers.
func TestListTools_EmptyResultIsEmptyArrayNotNull(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()

	for _, tool := range []string{"health_listAgents", "health_getPressureAlerts"} {
		res, cerr := call(t, ms, gs, tool, map[string]interface{}{})
		if cerr != nil {
			t.Fatalf("%s: %v", tool, cerr)
		}
		if got := rawText(t, res); got != "[]" {
			t.Errorf("%s with nothing to report = %s, want []", tool, got)
		}

		payload, cerr := mcphealth.DashboardJSON(ms, gs, nil, tool, map[string]interface{}{})
		if cerr != nil {
			t.Fatalf("DashboardJSON %s: %v", tool, cerr)
		}
		if got := string(payload); got != "[]" {
			t.Errorf("DashboardJSON %s with nothing to report = %s, want []", tool, got)
		}
	}

	// Scoped away: a gauge row exists but the registered caller's team excludes
	// it. The caller's own roster entry may still surface via the roster
	// fallback, so assert the other team's row is absent rather than [].
	seedRosterEntry(t, ms, "r-me", "sess-me", "@me", "my-team", "lead")
	r := "r-other"
	seedRosterEntry(t, ms, r, "sess-other", "@o", "other-team", "lead")
	seedGaugeRow(t, gs, "host-a", "sess-other", "@o", "claude_code", "opus", "critical", &r, 95.0)
	for _, tool := range []string{"health_listAgents", "health_getPressureAlerts"} {
		res, cerr := callAs(t, ms, gs, "sess-me", "@me", tool, map[string]interface{}{})
		if cerr != nil {
			t.Fatalf("%s (scoped-away caller): %v", tool, cerr)
		}
		if got := rawText(t, res); strings.Contains(got, "r-other") {
			t.Errorf("%s leaked another team's row to a registered caller: %s", tool, got)
		}
	}
}

func TestGetAgentSnapshotContextBreakdown(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()
	ctx := context.Background()

	seed := func(rid, sess, bd string) {
		seedRosterEntry(t, ms, rid, sess, "@lead", "team-x", "lead")
		if err := gs.Upsert(ctx, gauge.GaugeRow{
			Host: "host-a", SessionID: sess, AgentName: "@lead", RosterID: &rid,
			Runtime: "claude_code", ContextSource: gauge.ContextSourceMod,
			ContextBreakdownJSON: bd, UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("r-bd", "sess-bd", `{"source":"engine","window":1000,"categories":[{"name":"messages","tokens":5},{"name":"brand_new","tokens":1}]}`)
	seed("r-nobd", "sess-nobd", "")
	seed("r-bad", "sess-bad", "{not json")

	get := func(rid string) map[string]json.RawMessage {
		res, cerr := call(t, ms, gs, "health_getAgentSnapshot", map[string]interface{}{"roster_id": rid})
		if cerr != nil {
			t.Fatal(cerr)
		}
		var m map[string]json.RawMessage
		parseResult(t, res, &m)
		return m
	}
	m := get("r-bd")
	if string(m["context_source"]) != `"mod"` {
		t.Errorf("context_source = %s", m["context_source"])
	}
	var bd struct {
		Categories []struct{ Name string } `json:"categories"`
	}
	if err := json.Unmarshal(m["context_breakdown"], &bd); err != nil || len(bd.Categories) != 2 || bd.Categories[1].Name != "brand_new" {
		t.Errorf("breakdown not passed through verbatim: %s (%v)", m["context_breakdown"], err)
	}
	for _, rid := range []string{"r-nobd", "r-bad"} {
		if _, ok := get(rid)["context_breakdown"]; ok {
			t.Errorf("%s: context_breakdown should be omitted", rid)
		}
	}
}

func TestGetAgentSnapshotBreakdownKeepsChildrenAndEnvelopeKeys(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()
	ctx := context.Background()
	lead := `{"source":"engine","window":1000,"categories":[{"name":"messages","tokens":300,"kind":"used","children_source":"transcript","children_measured_at":"2026-11-22T20:00:00Z","children":[{"name":"tool_results","tokens":300,"kind":"used"}]}]}`
	sub := `{"source":"transcript","method":"transcript-v1","total_basis":"mod","chars_per_token":3.4,"accuracy_pct":1.4,"cc_version":"2.1.320","future_key":true,"window":1000,"total_tokens":10,"categories":[{"name":"tool_results","tokens":10,"kind":"used"}]}`
	for rid, bd := range map[string]string{"r-lead": lead, "r-sub": sub} {
		seedRosterEntry(t, ms, rid, "sess-"+rid, "@x", "team-x", "lead")
		r := rid
		if err := gs.Upsert(ctx, gauge.GaugeRow{
			Host: "host-a", SessionID: "sess-" + rid, AgentName: "@x", RosterID: &r,
			Runtime: "claude_code", ContextSource: gauge.ContextSourceMod,
			ContextBreakdownJSON: bd, UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for rid, want := range map[string]string{"r-lead": lead, "r-sub": sub} {
		res, cerr := call(t, ms, gs, "health_getAgentSnapshot", map[string]interface{}{"roster_id": rid})
		if cerr != nil {
			t.Fatal(cerr)
		}
		var m map[string]json.RawMessage
		parseResult(t, res, &m)
		var got, exp interface{}
		if err := json.Unmarshal(m["context_breakdown"], &got); err != nil {
			t.Fatalf("%s: %v", rid, err)
		}
		_ = json.Unmarshal([]byte(want), &exp)
		if !reflect.DeepEqual(got, exp) {
			t.Errorf("%s: breakdown altered:\n got %s\nwant %s", rid, m["context_breakdown"], want)
		}
	}
}

func TestGetAgentSnapshotToolCountsScope(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()
	ctx := context.Background()
	for rid, scope := range map[string]string{"r-agent": "agent", "r-host": "host", "r-old": ""} {
		seedRosterEntry(t, ms, rid, "sess-"+rid, "@x", "team-x", "lead")
		r := rid
		counts := `{"Read":3}`
		if err := gs.Upsert(ctx, gauge.GaugeRow{
			Host: "host-a", SessionID: "sess-" + rid, AgentName: "@x", RosterID: &r,
			Runtime: "claude_code", ContextSource: gauge.ContextSourceMod,
			ToolCallCountsJSON: &counts, ToolCountsScope: scope, UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for rid, want := range map[string]string{"r-agent": `"agent"`, "r-host": `"host"`, "r-old": ""} {
		res, cerr := call(t, ms, gs, "health_getAgentSnapshot", map[string]interface{}{"roster_id": rid})
		if cerr != nil {
			t.Fatal(cerr)
		}
		var m map[string]json.RawMessage
		parseResult(t, res, &m)
		if got := string(m["tool_counts_scope"]); got != want {
			t.Errorf("%s: tool_counts_scope = %q want %q", rid, got, want)
		}
		if string(m["tool_call_counts_json"]) == "" {
			t.Errorf("%s: counts dropped", rid)
		}
	}
}

func TestGetAgentSnapshotPendingWhenOnlyRosterExists(t *testing.T) {
	ms := openMainStore(t)
	gs := newMemGaugeStore()
	seedRosterEntry(t, ms, "r-new", "sess-new", "@fresh", "team-x", "teammate")
	res, cerr := call(t, ms, gs, "health_getAgentSnapshot", map[string]interface{}{"roster_id": "r-new"})
	if cerr != nil {
		t.Fatalf("roster-only agent must not 404: %v", cerr)
	}
	var m map[string]json.RawMessage
	parseResult(t, res, &m)
	if string(m["collector_status"]) != `"pending"` || string(m["agent_name"]) != `"@fresh"` || string(m["session_id"]) != `"sess-new"` {
		t.Errorf("pending snapshot wrong: %s", res.Content)
	}
	if _, ok := m["context_breakdown"]; ok {
		t.Error("a pending snapshot carries no gauge fields")
	}
	if _, cerr := call(t, ms, gs, "health_getAgentSnapshot", map[string]interface{}{"roster_id": "nope"}); cerr == nil {
		t.Error("an unknown roster_id must still be not-found")
	}
}

func seedSessionWithFirstSeen(t *testing.T, ms store.Store, sessID, agentName string, firstSeen time.Time) {
	t.Helper()
	if err := ms.UpsertSession(context.Background(), store.Session{
		SessionID: sessID,
		AgentName: agentName,
		Host:      "host-a",
		FirstSeen: firstSeen,
		LastSeen:  time.Now().UTC(),
		Status:    store.SessionStatusActive,
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

func listRaw(t *testing.T, ms store.Store, gs gauge.GaugeStore) []map[string]interface{} {
	t.Helper()
	result, callErr := call(t, ms, gs, "health_listAgents", map[string]interface{}{})
	if callErr != nil {
		t.Fatalf("health_listAgents: %v", callErr)
	}
	var views []map[string]interface{}
	parseResult(t, result, &views)
	return views
}

func TestListAgentsSurfacesSessionFirstSeen(t *testing.T) {
	first := time.Date(2026, 12, 5, 6, 30, 15, 0, time.FixedZone("x", 3600)).UTC()
	want := first.Format("2006-01-02T15:04:05Z")

	t.Run("gauge row", func(t *testing.T) {
		ms := openMainStore(t)
		gs := newMemGaugeStore()
		rid := "r-1"
		seedSessionWithFirstSeen(t, ms, "sess-1", "@scout", first)
		seedRosterEntry(t, ms, "r-1", "sess-1", "@scout", "ops", "teammate")
		seedGaugeRow(t, gs, "host-a", "sess-1", "@scout", "claude_code", "opus", "ok", &rid, 25.0)
		views := listRaw(t, ms, gs)
		if len(views) == 0 || views[0]["session_first_seen"] != want {
			t.Fatalf("session_first_seen = %v, want %q (views=%v)", views, want, views)
		}
	})

	t.Run("roster fallback", func(t *testing.T) {
		ms := openMainStore(t)
		gs := newMemGaugeStore()
		seedSessionWithFirstSeen(t, ms, "sess-2", "@scout", first)
		seedRosterEntry(t, ms, "r-2", "sess-2", "@scout", "ops", "teammate")
		views := listRaw(t, ms, gs)
		if len(views) == 0 {
			t.Fatal("expected the roster-fallback row")
		}
		if views[0]["session_first_seen"] != want {
			t.Fatalf("roster-fallback session_first_seen = %v, want %q", views[0]["session_first_seen"], want)
		}
	})

	t.Run("no session omits the key", func(t *testing.T) {
		ms := openMainStore(t)
		gs := newMemGaugeStore()
		t.Setenv("HOME", t.TempDir())
		seedGaugeRow(t, gs, "host-a", "sess-3", "@scout", "claude_code", "opus", "ok", nil, 25.0)
		views := listRaw(t, ms, gs)
		if len(views) == 0 {
			t.Fatal("expected a row")
		}
		if _, present := views[0]["session_first_seen"]; present {
			t.Fatalf("session_first_seen present without a session: %v", views[0])
		}
	})
}
