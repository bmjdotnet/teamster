package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	"github.com/bmjdotnet/teamster/internal/store"
)

func postContextReport(t *testing.T, s *Server, body map[string]interface{}) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/context", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	s.handleContextReport(rec, req)
	return rec
}

func TestHandleContextReport_CreatesNewGaugeRow(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}

	rec := postContextReport(t, s, map[string]interface{}{
		"session_id":          "sess-1",
		"agent_name":          "",
		"host":                "hub01",
		"context_window_size": 1_000_000,
		"used_percentage":     26.5,
		"total_input_tokens":  265343,
		"session_cost_usd":    12.34,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}

	row, found, err := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: ""})
	if err != nil || !found {
		t.Fatalf("expected gauge row to exist: found=%v err=%v", found, err)
	}
	// session_cost_usd in the request is decoded but ignored — health-collector
	// alone owns this field now (per-agent token_ledger sum, no double-counting
	// of teammate spend the way statusLine's own figure did). A brand-new row
	// (health-collector hasn't polled yet) has no cost data, so it stays 0.
	if row.SessionCostUSD != 0 {
		t.Fatalf("session_cost_usd = %v, want 0 (request's session_cost_usd is ignored)", row.SessionCostUSD)
	}
	if row.ContextWindowTokens != 1_000_000 {
		t.Fatalf("context_window_tokens = %d, want 1000000", row.ContextWindowTokens)
	}
	if row.ContextTokensUsed != 265343 {
		t.Fatalf("context_tokens_used = %d, want 265343", row.ContextTokensUsed)
	}
	if row.ContextTokensFree != 1_000_000-265343 {
		t.Fatalf("context_tokens_free = %d, want %d", row.ContextTokensFree, 1_000_000-265343)
	}
	if row.ContextFillPct != 0.265 {
		t.Fatalf("context_fill_pct = %v, want 0.265", row.ContextFillPct)
	}
	if !row.LongContextActive {
		t.Fatal("expected long_context_active = true for a 1M window")
	}
	if row.ContextSource != gauge.ContextSourceStatusline {
		t.Fatalf("context_source = %q, want %q", row.ContextSource, gauge.ContextSourceStatusline)
	}
}

func TestHandleContextReport_PreservesNonContextFields(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}

	// Simulate health-collector having already written model/token/cost totals.
	now := time.Now().UTC()
	if err := gs.Upsert(context.Background(), gauge.GaugeRow{
		Host:            "hub01",
		SessionID:       "sess-1",
		AgentName:       "",
		Runtime:         "claude_code",
		Model:           "claude-opus-4-6",
		TokensInTotal:   999,
		TokensOutTotal:  111,
		SessionCostUSD:  5.67,
		PressureLevel:   "warning",
		CollectorStatus: "fresh",
		ContextSource:   gauge.ContextSourceHeuristic,
		UpdatedAt:       now,
	}); err != nil {
		t.Fatalf("seed gauge row: %v", err)
	}

	rec := postContextReport(t, s, map[string]interface{}{
		"session_id":          "sess-1",
		"agent_name":          "",
		"host":                "hub01",
		"context_window_size": 200_000,
		"used_percentage":     50.0,
		"total_input_tokens":  100_000,
		"session_cost_usd":    99.99, // must be ignored — see assertion below
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}

	row, found, err := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: ""})
	if err != nil || !found {
		t.Fatalf("expected gauge row to exist: found=%v err=%v", found, err)
	}
	// Untouched by the context report — owned by health-collector.
	if row.Model != "claude-opus-4-6" {
		t.Fatalf("model = %q, want preserved claude-opus-4-6", row.Model)
	}
	if row.TokensInTotal != 999 || row.TokensOutTotal != 111 {
		t.Fatalf("tokens_in/out = %d/%d, want preserved 999/111", row.TokensInTotal, row.TokensOutTotal)
	}
	if row.PressureLevel != "warning" {
		t.Fatalf("pressure_level = %q, want preserved warning", row.PressureLevel)
	}
	if row.SessionCostUSD != 5.67 {
		t.Fatalf("session_cost_usd = %v, want preserved 5.67 (request's 99.99 must be ignored)", row.SessionCostUSD)
	}
	// Updated by the context report.
	if row.ContextWindowTokens != 200_000 || row.ContextTokensUsed != 100_000 {
		t.Fatalf("context fields not updated: %+v", row)
	}
	if row.ContextSource != gauge.ContextSourceStatusline {
		t.Fatalf("context_source = %q, want %q", row.ContextSource, gauge.ContextSourceStatusline)
	}
}

// TestHandleContextReport_ModelOverride_SubagentSourced confirms a request
// carrying a model (subagentStatusLine's authoritative per-task model)
// overrides whatever token_ledger-derived value health-collector wrote —
// the whole point of the addendum (token_ledger's per-teammate model
// attribution is the thing being replaced).
func TestHandleContextReport_ModelOverride_SubagentSourced(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}

	now := time.Now().UTC()
	if err := gs.Upsert(context.Background(), gauge.GaugeRow{
		Host:      "hub01",
		SessionID: "sess-1",
		AgentName: "@scout",
		Runtime:   "claude_code",
		Model:     "claude-opus-4-6", // wrong — token_ledger misattributed this teammate's model
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed gauge row: %v", err)
	}

	rec := postContextReport(t, s, map[string]interface{}{
		"session_id":          "sess-1",
		"agent_name":          "@scout",
		"host":                "hub01",
		"context_window_size": 1_000_000,
		"used_percentage":     26.5,
		"total_input_tokens":  265343,
		"model":               "claude-sonnet-5",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}

	row, found, err := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: "@scout"})
	if err != nil || !found {
		t.Fatalf("expected gauge row to exist: found=%v err=%v", found, err)
	}
	if row.Model != "claude-sonnet-5" {
		t.Fatalf("model = %q, want claude-sonnet-5 (authoritative override)", row.Model)
	}
}

// TestHandleContextReport_StatuslineJSON_Stored confirms the pre-encoded
// blob round-trips into the gauge row untouched.
func TestHandleContextReport_StatuslineJSON_Stored(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}

	blob := `{"cache_read_input_tokens":2000,"cache_creation_input_tokens":5000,"output_tokens":1200}`
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id":          "sess-1",
		"agent_name":          "",
		"host":                "hub01",
		"context_window_size": 200_000,
		"used_percentage":     10.0,
		"total_input_tokens":  20_000,
		"statusline_json":     blob,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rec.Code, rec.Body.String())
	}

	row, found, err := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: ""})
	if err != nil || !found {
		t.Fatalf("expected gauge row to exist: found=%v err=%v", found, err)
	}
	if row.StatuslineJSON == nil || *row.StatuslineJSON != blob {
		t.Fatalf("statusline_json = %v, want %q", row.StatuslineJSON, blob)
	}
}

func TestHandleContextReport_NilGaugeStore_ReturnsServiceUnavailable(t *testing.T) {
	s := &Server{gaugeStore: nil}
	rec := postContextReport(t, s, map[string]interface{}{"session_id": "s1", "host": "hub01"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestHandleContextReport_MissingSessionID_BadRequest(t *testing.T) {
	s := &Server{gaugeStore: newFakeGaugeStore()}
	rec := postContextReport(t, s, map[string]interface{}{"host": "hub01"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestHandleContextReport_WrongMethod(t *testing.T) {
	s := &Server{gaugeStore: newFakeGaugeStore()}
	req := httptest.NewRequest(http.MethodGet, "/context", nil)
	rec := httptest.NewRecorder()
	s.handleContextReport(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleContextReport_CodexSeedsRuntimeAndSource(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}

	rec := postContextReport(t, s, map[string]interface{}{
		"session_id":          "thread-1",
		"host":                "hub01",
		"context_window_size": 258_400,
		"used_percentage":     25.0,
		"total_input_tokens":  64_600,
		"runtime":             "codex",
		"context_source":      "codex_appserver",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	row, found, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "thread-1"})
	if !found {
		t.Fatal("row not created")
	}
	if row.Runtime != "codex" || row.ContextSource != gauge.ContextSourceCodexAppserver {
		t.Fatalf("runtime/source = %q/%q, want codex/codex_appserver", row.Runtime, row.ContextSource)
	}
	if row.ContextWindowTokens != 258_400 || row.ContextFillPct != 0.25 || row.LongContextActive {
		t.Fatalf("window/fill/long = %d/%v/%v", row.ContextWindowTokens, row.ContextFillPct, row.LongContextActive)
	}
}

func TestHandleContextReport_AbsentFieldsDefaultClaude(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-2", "host": "hub01",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
	})
	row, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-2"})
	if row.Runtime != "claude_code" || row.ContextSource != gauge.ContextSourceStatusline {
		t.Fatalf("runtime/source = %q/%q, want claude_code/statusline", row.Runtime, row.ContextSource)
	}
}

func TestHandleContextReport_ExistingRuntimePreserved(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	if err := gs.Upsert(context.Background(), gauge.GaugeRow{
		Host: "hub01", SessionID: "thread-3", Runtime: "codex", UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	postContextReport(t, s, map[string]interface{}{
		"session_id": "thread-3", "host": "hub01",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
	})
	row, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "thread-3"})
	if row.Runtime != "codex" {
		t.Fatalf("runtime = %q, want codex preserved", row.Runtime)
	}
}

func TestHandleContextReport_RejectsBadInput(t *testing.T) {
	s := &Server{gaugeStore: newFakeGaugeStore()}
	base := func() map[string]interface{} {
		return map[string]interface{}{
			"session_id": "t", "host": "hub01", "runtime": "codex", "context_source": "codex_appserver",
			"context_window_size": 258_400, "used_percentage": 25.0, "total_input_tokens": 1,
		}
	}
	for name, mut := range map[string]func(map[string]interface{}){
		"zero window":                  func(m map[string]interface{}) { m["context_window_size"] = 0 },
		"codex runtime, no source":     func(m map[string]interface{}) { delete(m, "context_source") },
		"codex runtime, statusline":    func(m map[string]interface{}) { m["context_source"] = "statusline" },
		"codex source, no runtime":     func(m map[string]interface{}) { delete(m, "runtime") },
		"codex source, claude runtime": func(m map[string]interface{}) { m["runtime"] = "claude_code" },
		"unknown runtime":              func(m map[string]interface{}) { m["runtime"] = "gemini" },
		"unknown source":               func(m map[string]interface{}) { m["context_source"] = "bogus" },
	} {
		m := base()
		mut(m)
		if rec := postContextReport(t, s, m); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", name, rec.Code)
		}
	}
}

func TestHandleContextReport_CodexClampsPercentage(t *testing.T) {
	for name, tc := range map[string]struct {
		pct  float64
		fill float64
	}{"over 100": {103, 1.0}, "negative": {-5, 0}} {
		gs := newFakeGaugeStore()
		s := &Server{gaugeStore: gs}
		rec := postContextReport(t, s, map[string]interface{}{
			"session_id": "t", "host": "hub01", "runtime": "codex", "context_source": "codex_appserver",
			"context_window_size": 258_400, "used_percentage": tc.pct, "total_input_tokens": 270_000,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body: %s", name, rec.Code, rec.Body.String())
		}
		row, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "t"})
		if row.ContextFillPct != tc.fill {
			t.Fatalf("%s: fill = %v, want %v", name, row.ContextFillPct, tc.fill)
		}
		if row.ContextTokensFree != 0 {
			t.Fatalf("%s: free = %d, want 0", name, row.ContextTokensFree)
		}
	}
}

type agentIDResolver struct {
	store.Store
	names map[string]string
}

func (r agentIDResolver) ResolveByAgentID(_ context.Context, sessionID, agentID string) (string, error) {
	if n, ok := r.names[sessionID+"|"+agentID]; ok {
		return n, nil
	}
	return "", store.ErrNotFound
}

func (r agentIDResolver) ResolveRosterID(context.Context, string, string) (string, error) {
	return "", store.ErrNotFound
}

func getRow(t *testing.T, gs *fakeGaugeStore, name string) gauge.GaugeRow {
	t.Helper()
	row, found, err := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: name})
	if err != nil || !found {
		t.Fatalf("row %q: found=%v err=%v", name, found, err)
	}
	return row
}

func TestHandleContextReport_AgentIDResolvesRosterName(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs, obsStore: agentIDResolver{names: map[string]string{"sess-1|a123": "@worker-2"}}}
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-1", "host": "hub01", "agent_name": "@worker", "agent_id": "a123",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000, "source": "mod",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	row := getRow(t, gs, "@worker-2")
	if row.ContextSource != gauge.ContextSourceMod {
		t.Fatalf("source = %q, want mod", row.ContextSource)
	}
	if _, found, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: "@worker"}); found {
		t.Fatal("row must be keyed by the roster name, not the posted name")
	}
}

func TestHandleContextReport_UnresolvedAgentIDIsSkippedEvenWithPostedName(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs, obsStore: agentIDResolver{names: map[string]string{}}}
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-1", "host": "hub01", "agent_name": "@worker", "agent_id": "unknown", "source": "mod",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"skipped"`) {
		t.Fatalf("status/body = %d %s, want 200 skipped", rec.Code, rec.Body.String())
	}
	if _, found, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: "@worker"}); found {
		t.Fatal("an unresolved agent_id must not be stored under the posted name")
	}
}

// A second same-name instance (roster name @x-2) whose agent_id is not registered
// yet must not write onto the existing @x row.
func TestHandleContextReport_SecondSameNameInstanceNeverWritesFirstRow(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs, obsStore: agentIDResolver{names: map[string]string{"sess-1|afirst": "@x"}}}
	post := func(id string) *httptest.ResponseRecorder {
		return postContextReport(t, s, map[string]interface{}{
			"session_id": "sess-1", "host": "hub01", "agent_name": "@x", "agent_id": id, "source": "mod",
			"context_window_size": 200_000, "used_percentage": 50.0, "total_input_tokens": 100_000, "model": "m-" + id,
		})
	}
	if rec := post("afirst"); rec.Code != http.StatusOK {
		t.Fatalf("first: %d", rec.Code)
	}
	before := getRow(t, gs, "@x")
	rec := post("asecond")
	if !strings.Contains(rec.Body.String(), `"skipped"`) {
		t.Fatalf("second instance body = %s, want skipped", rec.Body.String())
	}
	after := getRow(t, gs, "@x")
	if after.Model != before.Model || after.ContextTokensUsed != before.ContextTokensUsed || !after.ContextReportedAt.Equal(*before.ContextReportedAt) {
		t.Fatalf("the first instance's row was overwritten: before %+v after %+v", before, after)
	}
}

func TestHandleContextReport_AgentIDWithNoStoreIsSkipped(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-1", "host": "hub01", "agent_name": "@worker", "agent_id": "a1",
		"context_window_size": 200_000, "used_percentage": 1.0, "total_input_tokens": 2_000,
	})
	if !strings.Contains(rec.Body.String(), `"skipped"`) {
		t.Fatalf("body = %s, want skipped", rec.Body.String())
	}
}

// Legacy posts without agent_id keep keying by the posted name.
func TestHandleContextReport_NoAgentIDKeepsNameKeying(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs, obsStore: agentIDResolver{names: map[string]string{}}}
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-1", "host": "hub01", "agent_name": "@worker",
		"context_window_size": 200_000, "used_percentage": 10.0, "total_input_tokens": 20_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if row := getRow(t, gs, "@worker"); row.ContextSource != gauge.ContextSourceStatusline {
		t.Fatalf("source = %q, want statusline", row.ContextSource)
	}
}

func TestHandleContextReport_BreakdownStoredVerbatimAndUnknownCategoriesKept(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	bd := `{"source":"engine","measured_at":"2026-11-22T18:00:00Z","window":200000,"categories":[{"name":"system_prompt","tokens":4581},{"name":"brand_new_category","tokens":7}]}`
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-1", "host": "hub01", "context_window_size": 200_000, "used_percentage": 5.0,
		"total_input_tokens": 10_000, "source": "mod", "context_breakdown": json.RawMessage(bd),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := getRow(t, gs, "").ContextBreakdownJSON; got != bd {
		t.Fatalf("breakdown = %q, want verbatim %q", got, bd)
	}
}

func TestHandleContextReport_BreakdownPreservedWhenLaterReportOmitsIt(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	base := map[string]interface{}{"session_id": "sess-1", "host": "hub01", "context_window_size": 200_000, "used_percentage": 5.0, "total_input_tokens": 10_000}
	first := map[string]interface{}{"context_breakdown": json.RawMessage(`{"categories":[]}`)}
	for k, v := range base {
		first[k] = v
	}
	postContextReport(t, s, first)
	postContextReport(t, s, base)
	if got := getRow(t, gs, "").ContextBreakdownJSON; got != `{"categories":[]}` {
		t.Fatalf("breakdown = %q, want preserved", got)
	}
}

func TestHandleContextReport_BadBreakdownDropsOnlyTheBreakdown(t *testing.T) {
	big := `{"x":"` + strings.Repeat("a", maxContextBreakdownBytes) + `"}`
	cases := []struct {
		name, raw, want string
	}{
		{"array", `[1,2]`, "dropped_invalid"},
		{"string", `"hi"`, "dropped_invalid"},
		{"scalar", `42`, "dropped_invalid"},
		{"too large", big, "dropped_too_large"},
	}
	for _, c := range cases {
		gs := newFakeGaugeStore()
		s := &Server{gaugeStore: gs}
		rec := postContextReport(t, s, map[string]interface{}{
			"session_id": "sess-1", "host": "hub01", "context_window_size": 200_000, "used_percentage": 7.0,
			"total_input_tokens": 14_000, "source": "mod", "context_breakdown": json.RawMessage(c.raw),
		})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"breakdown":"`+c.want+`"`) || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
			t.Errorf("%s: %d %s, want 200 ok with breakdown %s", c.name, rec.Code, rec.Body.String(), c.want)
			continue
		}
		row := getRow(t, gs, "")
		if row.ContextTokensUsed != 14_000 || row.ContextWindowTokens != 200_000 || row.ContextSource != gauge.ContextSourceMod {
			t.Errorf("%s: totals not stored: %+v", c.name, row)
		}
		if row.ContextBreakdownJSON != "" {
			t.Errorf("%s: breakdown stored despite being dropped: %q", c.name, row.ContextBreakdownJSON)
		}
	}
}

func TestHandleContextReport_DroppedBreakdownKeepsPreviousBreakdown(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	body := func(bd json.RawMessage) map[string]interface{} {
		return map[string]interface{}{"session_id": "sess-1", "host": "hub01", "context_window_size": 200_000, "used_percentage": 5.0, "total_input_tokens": 10_000, "context_breakdown": bd}
	}
	postContextReport(t, s, body(json.RawMessage(`{"categories":[]}`)))
	postContextReport(t, s, body(json.RawMessage(`[1]`)))
	if got := getRow(t, gs, "").ContextBreakdownJSON; got != `{"categories":[]}` {
		t.Fatalf("breakdown = %q, want the previous one kept", got)
	}
}

func TestHandleContextReport_RejectsBadSource(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	cases := map[string]map[string]interface{}{
		"bad source":                 {"source": "bogus"},
		"mod on codex":               {"source": "mod", "runtime": "codex", "context_source": "codex_appserver"},
		"transcript on codex":        {"source": "transcript", "runtime": "codex", "context_source": "codex_appserver"},
		"source with context_source": {"source": "mod", "context_source": "statusline"},
	}
	for name, extra := range cases {
		body := map[string]interface{}{"session_id": "sess-1", "host": "hub01", "context_window_size": 200_000, "used_percentage": 1.0, "total_input_tokens": 1}
		for k, v := range extra {
			body[k] = v
		}
		if rec := postContextReport(t, s, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
	if rec := postContextReport(t, s, map[string]interface{}{"session_id": "sess-1", "host": "hub01", "context_window_size": 1, "context_breakdown": nil}); rec.Code != http.StatusOK {
		t.Errorf("null breakdown: status = %d, want 200", rec.Code)
	}
}

type blockingResolver struct{ store.Store }

func (blockingResolver) ResolveByAgentID(ctx context.Context, _, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// A stalled store call must not hang the request: the handler answers within
// its deadline (a store error on an agent_id report is a skip).
func TestHandleContextReport_StalledStoreHonoursRequestDeadline(t *testing.T) {
	old := contextReportDeadline
	contextReportDeadline = 100 * time.Millisecond
	t.Cleanup(func() { contextReportDeadline = old })
	s := &Server{gaugeStore: newFakeGaugeStore(), obsStore: blockingResolver{}}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- postContextReport(t, s, map[string]interface{}{
			"session_id": "sess-1", "host": "hub01", "agent_id": "a1", "agent_name": "@w",
			"context_window_size": 1, "used_percentage": 1.0, "total_input_tokens": 1,
		})
	}()
	select {
	case rec := <-done:
		if !strings.Contains(rec.Body.String(), `"skipped"`) {
			t.Fatalf("body = %s, want skipped after the deadline", rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return within the request deadline")
	}
}

func TestHandleContextReport_UnresolvedNamelessAgentNeverWritesLeadRow(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs, obsStore: agentIDResolver{names: map[string]string{}}}
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-1", "host": "hub01", "agent_name": "", "agent_id": "anew", "source": "mod",
		"context_window_size": 200_000, "used_percentage": 1.0, "total_input_tokens": 2_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if _, found, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: "sess-1", AgentName: ""}); found {
		t.Fatal("a nameless unresolved agent report must not create or touch the lead row")
	}
}

func TestHandleContextReport_TranscriptSource(t *testing.T) {
	post := func(gs *fakeGaugeStore, bd string) *httptest.ResponseRecorder {
		body := map[string]interface{}{"session_id": "sess-1", "host": "hub01", "agent_name": "tm", "context_window_size": 200_000,
			"used_percentage": 10.0, "total_input_tokens": 20_000, "source": "transcript"}
		if bd != "" {
			body["context_breakdown"] = json.RawMessage(bd)
		}
		return postContextReport(t, &Server{gaugeStore: gs}, body)
	}
	good := `{"source":"transcript","method":"transcript-v1","total_tokens":20000,"categories":[]}`
	gs := newFakeGaugeStore()
	if rec := post(gs, good); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "breakdown") {
		t.Fatalf("good: %d %s", rec.Code, rec.Body.String())
	}
	row := getRow(t, gs, "tm")
	if row.ContextSource != gauge.ContextSourceScraper || breakdownSourceIs([]byte(row.ContextBreakdownJSON), "transcript") == false || envelopeWindow(row.ContextBreakdownJSON) != 200_000 || row.ContextTokensUsed != 20_000 {
		t.Errorf("row = %+v", row)
	}
	for name, bd := range map[string]string{"engine source": `{"source":"engine"}`, "no source": `{"categories":[]}`} {
		gs := newFakeGaugeStore()
		rec := post(gs, bd)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"breakdown":"dropped_source_mismatch"`) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		r := getRow(t, gs, "tm")
		if r.ContextBreakdownJSON != "" || r.ContextSource != gauge.ContextSourceScraper || r.ContextTokensUsed != 20_000 {
			t.Errorf("%s: totals not kept / breakdown stored: %+v", name, r)
		}
	}
	// A mod report's breakdown source is not constrained.
	gs = newFakeGaugeStore()
	postContextReport(t, &Server{gaugeStore: gs}, map[string]interface{}{"session_id": "sess-1", "host": "hub01", "context_window_size": 1, "source": "mod", "context_breakdown": json.RawMessage(`{"source":"engine"}`)})
	if getRow(t, gs, "").ContextBreakdownJSON != `{"source":"engine"}` {
		t.Errorf("mod engine breakdown rejected")
	}
}

// H2: terminal control characters in /context free text never reach the gauge.
func TestHandleContextReport_StripsControlCharacters(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	rec := postContextReport(t, s, map[string]interface{}{
		"session_id": "sess-ctl", "host": "hub01", "agent_name": "@wo\x1brker", "model": "claude\x1b]0;PWN3\x07-x",
		"context_window_size": 200_000, "used_percentage": 5.0, "total_input_tokens": 10_000, "source": "mod",
		"statusline_json":   `{"status":"ok\u001b[2J","n":1e19}`,
		"context_breakdown": json.RawMessage(`{"source":"custom","categories":[{"name":"mes\u001bsages","tokens":5,"kind":"used"}]}`),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	row, ok := gs.rows[gauge.GaugeKey{Host: "hub01", SessionID: "sess-ctl", AgentName: "@worker"}]
	if !ok {
		t.Fatalf("row not keyed by the sanitized name: %v", gs.rows)
	}
	if row.Model != "claude]0;PWN3-x" {
		t.Errorf("model = %q", row.Model)
	}
	if row.StatuslineJSON == nil || strings.ContainsAny(*row.StatuslineJSON, "\x1b") || strings.Contains(*row.StatuslineJSON, `\u001b`) || !strings.Contains(*row.StatuslineJSON, "1e19") {
		t.Errorf("statusline_json = %v", row.StatuslineJSON)
	}
	if strings.Contains(row.ContextBreakdownJSON, `\u001b`) || !strings.Contains(row.ContextBreakdownJSON, `"messages"`) {
		t.Errorf("breakdown = %q", row.ContextBreakdownJSON)
	}
}

// S1: cleaning never falls back to the raw value: a breakdown whose cleaned form
// overflows the cap is dropped, and non-JSON statusline text is cleaned as text.
func TestHandleContextReport_SanitizeNeverStoresRaw(t *testing.T) {
	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs}
	// 2000 U+2028 (3 bytes raw, 6 once re-encoded as  ) plus a control byte
	// that forces re-encoding: under the cap raw, over it cleaned.
	hostile := `{"source":"custom","x":"` + strings.Repeat(" ", 2000) + `\u001b"}`
	if len(hostile) > maxContextBreakdownBytes {
		t.Fatalf("setup: raw payload %d bytes must fit the cap", len(hostile))
	}
	rec := postContextReport(t, s, map[string]interface{}{"session_id": "s-raw", "host": "hub01", "context_window_size": 200_000,
		"used_percentage": 1.0, "total_input_tokens": 10, "source": "mod", "context_breakdown": json.RawMessage(hostile),
		"statusline_json": "not json \x1b]0;PWN\x07 text"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"breakdown":"dropped_too_large"`) {
		t.Fatalf("overflowing cleaned breakdown: %d %s", rec.Code, rec.Body.String())
	}
	row := gs.rows[gauge.GaugeKey{Host: "hub01", SessionID: "s-raw"}]
	if row.ContextBreakdownJSON != "" || row.ContextTokensUsed != 10 {
		t.Errorf("breakdown stored raw or totals lost: %+v", row)
	}
	if row.StatuslineJSON == nil || strings.ContainsAny(*row.StatuslineJSON, "\x1b\x07") || *row.StatuslineJSON != "not json ]0;PWN text" {
		t.Errorf("non-JSON statusline text = %v", row.StatuslineJSON)
	}
}
