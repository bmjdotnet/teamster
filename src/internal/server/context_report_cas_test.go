package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	healthbd "github.com/bmjdotnet/teamster/internal/agenthealth/breakdown"
	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	gaugemysql "github.com/bmjdotnet/teamster/internal/agenthealth/gauge/mysql"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/storetest"
)

// realGaugeStore returns a MySQL-backed gauge store on a fresh migrated schema.
func realGaugeStore(t *testing.T) *gaugemysql.Store {
	t.Helper()
	st := storetest.Open(t, "teamster_test_ctxcas")
	var schema string
	storetest.QueryRow(t, context.Background(), st, "SELECT DATABASE()", nil, &schema)
	dsn := storetest.RequireDSN(t)
	rest := strings.TrimPrefix(dsn, "mysql://")
	creds, hostpath, _ := strings.Cut(rest, "@")
	hostport, _, _ := strings.Cut(hostpath, "/")
	drv := fmt.Sprintf("%s@tcp(%s)/%s?parseTime=true&loc=UTC&time_zone=%%27%%2B00%%3A00%%27", creds, hostport, schema)
	db, err := sql.Open("mysql", drv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return gaugemysql.New(db)
}

const casEngine = `{"source":"engine","measured_at":"2026-11-22T10:00:00Z","window":1000000,"total_tokens":65000,"categories":[` +
	`{"name":"system_prompt","tokens":20000,"kind":"used"},{"name":"messages","tokens":45000,"kind":"used"},{"name":"free","tokens":935000,"kind":"free"}]}`

func casEnvelope(total int) string {
	return fmt.Sprintf(`{"source":"transcript","method":"transcript-v1","measured_at":"2026-11-22T10:00:05Z","window":1000000,"total_tokens":%d,"total_basis":"usage","chars_per_token":2.6,"cc_version":"2.1.330","categories":[`+
		`{"name":"system_prompt","tokens":%d,"kind":"used"},{"name":"tool_results","tokens":%d,"kind":"used"},{"name":"assistant_text","tokens":%d,"kind":"used"},{"name":"free","tokens":%d,"kind":"free"}]}`,
		total, total/2, total/3, total-total/2-total/3, 1_000_000-total)
}

func postTranscript(t *testing.T, s *Server, session, agent string, total int) *httptest.ResponseRecorder {
	t.Helper()
	return postContextReport(t, s, map[string]interface{}{
		"session_id": session, "host": "hub01", "agent_name": agent, "context_window_size": 1_000_000,
		"used_percentage": float64(total) / 10_000, "total_input_tokens": total, "source": "transcript",
		"context_breakdown": json.RawMessage(casEnvelope(total)),
	})
}

func seedRow(t *testing.T, gs *gaugemysql.Store, session, agent, source string, reportedAgo time.Duration, breakdown string, used int64) {
	t.Helper()
	at := time.Now().UTC().Add(-reportedAgo).Truncate(time.Microsecond)
	if err := gs.Upsert(context.Background(), gauge.GaugeRow{Host: "hub01", SessionID: session, AgentName: agent, Runtime: "claude_code",
		ContextWindowTokens: 1_000_000, ContextTokensUsed: used, ContextTokensFree: 1_000_000 - used, ContextFillPct: float64(used) / 1e6,
		ContextSource: source, ContextReportedAt: &at, ContextBreakdownJSON: breakdown, CollectorStatus: "fresh", UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
}

func getReal(t *testing.T, gs *gaugemysql.Store, session, agent string) gauge.GaugeRow {
	t.Helper()
	r, ok, err := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: session, AgentName: agent})
	if err != nil || !ok {
		t.Fatalf("get: %v %v", ok, err)
	}
	return r
}

// §3b: an engine breakdown is kept and gains children; a fresh mod report keeps
// its totals/source/reported_at.
func TestTranscriptReport_EngineKeptFreshModTotalsKept(t *testing.T) {
	gs := realGaugeStore(t)
	seedRow(t, gs, "s1", "", gauge.ContextSourceMod, 5*time.Second, casEngine, 65_000)
	before := getReal(t, gs, "s1", "")
	if rec := postTranscript(t, &Server{gaugeStore: gs}, "s1", "", 99_000); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	got := getReal(t, gs, "s1", "")
	if got.ContextSource != gauge.ContextSourceMod || got.ContextTokensUsed != 65_000 || !got.ContextReportedAt.Equal(*before.ContextReportedAt) {
		t.Errorf("fresh mod totals overwritten: %s %d %v", got.ContextSource, got.ContextTokensUsed, got.ContextReportedAt)
	}
	if healthbd.Source(got.ContextBreakdownJSON) != "engine" || !strings.Contains(got.ContextBreakdownJSON, `"children_source":"transcript"`) {
		t.Fatalf("engine not kept with children: %s", got.ContextBreakdownJSON)
	}
	var env struct {
		Categories []struct {
			Name     string `json:"name"`
			Tokens   int    `json:"tokens"`
			Children []struct {
				Name   string `json:"name"`
				Tokens int    `json:"tokens"`
			} `json:"children"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(got.ContextBreakdownJSON), &env); err != nil {
		t.Fatal(err)
	}
	sum := 0
	for _, c := range env.Categories[1].Children {
		sum += c.Tokens
		if c.Name == "system_prompt" || c.Name == "free" {
			t.Errorf("non-message child %s", c.Name)
		}
	}
	if env.Categories[1].Name != "messages" || sum != 45_000 {
		t.Errorf("children sum %d, want 45000", sum)
	}
}

// Stale mod report: totals are written with source transcript, engine breakdown
// still kept (children attached). Absent or transcript breakdown: replaced.
func TestTranscriptReport_StaleTotalsWrittenAndReplaceRules(t *testing.T) {
	gs := realGaugeStore(t)
	seedRow(t, gs, "s2", "", gauge.ContextSourceMod, 5*time.Minute, casEngine, 65_000)
	postTranscript(t, &Server{gaugeStore: gs}, "s2", "", 99_000)
	got := getReal(t, gs, "s2", "")
	if got.ContextSource != gauge.ContextSourceScraper || got.ContextTokensUsed != 99_000 {
		t.Errorf("stale totals not replaced: %s %d", got.ContextSource, got.ContextTokensUsed)
	}
	if healthbd.Source(got.ContextBreakdownJSON) != "engine" {
		t.Errorf("engine breakdown replaced")
	}

	seedRow(t, gs, "s3", "@a", gauge.ContextSourceScraper, time.Hour, `{"source":"transcript","total_tokens":1}`, 1)
	postTranscript(t, &Server{gaugeStore: gs}, "s3", "@a", 77_000)
	if g := getReal(t, gs, "s3", "@a"); !strings.Contains(g.ContextBreakdownJSON, `"total_tokens":77000`) || g.ContextTokensUsed != 77_000 {
		t.Errorf("transcript breakdown not replaced: %s", g.ContextBreakdownJSON)
	}
	// Brand new row.
	postTranscript(t, &Server{gaugeStore: gs}, "s4", "@new", 12_000)
	if g := getReal(t, gs, "s4", "@new"); g.ContextSource != gauge.ContextSourceScraper || !strings.Contains(g.ContextBreakdownJSON, `"total_tokens":12000`) {
		t.Errorf("new row: %+v", g)
	}
}

// interleaver runs a mod post against the real store right after the first n
// reads, i.e. between hookd's Get and its compare-and-set write.
type interleaver struct {
	*gaugemysql.Store
	n    int
	hook func()
}

func (i *interleaver) Get(ctx context.Context, k gauge.GaugeKey) (gauge.GaugeRow, bool, error) {
	r, ok, err := i.Store.Get(ctx, k)
	if i.n > 0 {
		i.n--
		i.hook()
	}
	return r, ok, err
}

func TestTranscriptReport_InterleavedModPostIsNeverReverted(t *testing.T) {
	gs := realGaugeStore(t)
	seedRow(t, gs, "s5", "", gauge.ContextSourceMod, 30*time.Second, "", 10_000)
	modPost := func() {
		now := time.Now().UTC()
		if err := gs.UpsertContextReport(context.Background(), gauge.GaugeRow{Host: "hub01", SessionID: "s5", Runtime: "claude_code",
			ContextWindowTokens: 1_000_000, ContextTokensUsed: 70_000, ContextTokensFree: 930_000, ContextFillPct: 0.07,
			ContextSource: gauge.ContextSourceMod, ContextBreakdownJSON: casEngine, ContextReportedAt: &now, CollectorStatus: "fresh", UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	// One conflict: the retry re-reads, sees the fresh mod report + engine
	// breakdown, and applies on top of it.
	s := &Server{gaugeStore: &interleaver{Store: gs, n: 1, hook: modPost}}
	if rec := postTranscript(t, s, "s5", "", 99_000); rec.Code != http.StatusOK {
		t.Fatalf("one conflict should retry to success: %d %s", rec.Code, rec.Body.String())
	}
	got := getReal(t, gs, "s5", "")
	if got.ContextSource != gauge.ContextSourceMod || got.ContextTokensUsed != 70_000 || healthbd.Source(got.ContextBreakdownJSON) != "engine" ||
		!strings.Contains(got.ContextBreakdownJSON, "children_source") {
		t.Fatalf("mod post reverted or engine lost: %s %d %s", got.ContextSource, got.ContextTokensUsed, got.ContextBreakdownJSON)
	}
	// A mod post landing on both attempts: give up with 409, mod data intact.
	seedRow(t, gs, "s6", "", gauge.ContextSourceMod, 30*time.Second, "", 10_000)
	s = &Server{gaugeStore: &interleaver{Store: gs, n: 2, hook: func() {
		now := time.Now().UTC().Add(time.Millisecond)
		_ = gs.UpsertContextReport(context.Background(), gauge.GaugeRow{Host: "hub01", SessionID: "s6", ContextWindowTokens: 1_000_000, ContextTokensUsed: 80_000,
			ContextSource: gauge.ContextSourceMod, ContextReportedAt: &now, CollectorStatus: "fresh", UpdatedAt: now})
	}}}
	if rec := postTranscript(t, s, "s6", "", 99_000); rec.Code != http.StatusConflict {
		t.Fatalf("persistent conflict: %d, want 409", rec.Code)
	}
	if g := getReal(t, gs, "s6", ""); g.ContextTokensUsed != 80_000 || g.ContextSource != gauge.ContextSourceMod {
		t.Errorf("mod post lost on conflict: %+v", g)
	}
}

func rosterRow(t *testing.T, st store.Store, session, name, backend, rel string) {
	t.Helper()
	sid := session
	if err := st.UpsertRosterEntry(context.Background(), store.RosterEntry{RosterID: "r-" + session + "-" + name, SessionID: &sid, AgentName: name,
		Host: "hub01", Runtime: "claude_code", Relationship: rel, Backend: backend, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("roster: %v", err)
	}
}

// N4: a lead-shaped report (agent_name "", no agent_id) posted under a pane
// teammate's own session lands on the teammate's row, not a phantom (session,"")
// row; a real lead, an unknown session and ambiguous sessions are unchanged.
func TestContextReport_PaneSessionReportLandsOnTeammateRow(t *testing.T) {
	st := storetest.Open(t, "teamster_test_pane")
	rosterRow(t, st, "pane-sess-1", "@pa", store.BackendPane, "teammate")
	rosterRow(t, st, "lead-sess-1", "", store.BackendLead, "lead")
	rosterRow(t, st, "lead-sess-1", "@inproc", store.BackendInProcess, "teammate")
	rosterRow(t, st, "multi-sess-1", "@x", store.BackendPane, "teammate")
	rosterRow(t, st, "multi-sess-1", "@y", store.BackendPane, "teammate")
	rosterRow(t, st, "inproc-sess-1", "@z", store.BackendInProcess, "teammate")
	rosterRow(t, st, "pane-sub-sess-1", "@pb", store.BackendPane, "teammate")
	rosterRow(t, st, "pane-sub-sess-1", "@pb-helper", store.BackendSubagent, "subagent")

	gs := newFakeGaugeStore()
	s := &Server{gaugeStore: gs, obsStore: st}
	post := func(session string) {
		t.Helper()
		if rec := postContextReport(t, s, map[string]interface{}{"session_id": session, "host": "hub01", "context_window_size": 200_000,
			"used_percentage": 5.0, "total_input_tokens": 10_000}); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", session, rec.Code, rec.Body.String())
		}
	}
	has := func(session, name string) bool {
		_, ok := gs.rows[gauge.GaugeKey{Host: "hub01", SessionID: session, AgentName: name}]
		return ok
	}
	post("pane-sess-1")
	if !has("pane-sess-1", "@pa") || has("pane-sess-1", "") {
		t.Errorf("pane session: teammate row %v phantom %v", has("pane-sess-1", "@pa"), has("pane-sess-1", ""))
	}
	// Q2: a subagent the pane teammate spawned registers under the pane's session
	// and must not stop the attribution.
	post("pane-sub-sess-1")
	if !has("pane-sub-sess-1", "@pb") || has("pane-sub-sess-1", "") || has("pane-sub-sess-1", "@pb-helper") {
		t.Errorf("pane session with a subagent row: teammate %v phantom %v", has("pane-sub-sess-1", "@pb"), has("pane-sub-sess-1", ""))
	}
	post("lead-sess-1")
	if !has("lead-sess-1", "") || has("lead-sess-1", "@inproc") {
		t.Errorf("real lead must land on (session,\"\")")
	}
	post("unknown-sess-1")
	if !has("unknown-sess-1", "") {
		t.Errorf("unknown session must keep today's behaviour")
	}
	post("multi-sess-1")
	if !has("multi-sess-1", "") || has("multi-sess-1", "@x") || has("multi-sess-1", "@y") {
		t.Errorf("ambiguous session must not be guessed")
	}
	post("inproc-sess-1")
	if !has("inproc-sess-1", "") {
		t.Errorf("non-pane backend must not be attributed")
	}
	// An explicit agent_id / name is never rewritten.
	if rec := postContextReport(t, s, map[string]interface{}{"session_id": "pane-sess-1", "host": "hub01", "agent_name": "@other", "context_window_size": 1, "total_input_tokens": 1}); rec.Code != http.StatusOK || !has("pane-sess-1", "@other") {
		t.Errorf("explicit agent_name rewritten")
	}
}

func engineWithKids(total, messages int, kidsAt time.Time, kids ...healthbd.Child) string {
	raw := fmt.Sprintf(`{"source":"engine","measured_at":"2026-11-22T10:00:00Z","window":1000000,"total_tokens":%d,"categories":[`+
		`{"name":"system_prompt","tokens":%d,"kind":"used"},{"name":"messages","tokens":%d,"kind":"used"},{"name":"free","tokens":%d,"kind":"free"}]}`,
		total, total-messages, messages, 1_000_000-total)
	if len(kids) == 0 {
		return raw
	}
	out, _ := healthbd.SetMessageChildren(raw, kids, kidsAt.UTC().Format(time.RFC3339Nano))
	return out
}

func messagesOf(t *testing.T, raw string) (tokens int, kids []healthbd.Child, measuredAt string) {
	t.Helper()
	var env struct {
		Categories []struct {
			Name       string           `json:"name"`
			Tokens     int              `json:"tokens"`
			Children   []healthbd.Child `json:"children"`
			MeasuredAt string           `json:"children_measured_at"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatal(err)
	}
	for _, c := range env.Categories {
		if c.Name == "messages" {
			return c.Tokens, c.Children, c.MeasuredAt
		}
	}
	t.Fatalf("no messages row: %s", raw)
	return
}

func postEngine(t *testing.T, s *Server, session, bd string) {
	t.Helper()
	if rec := postContextReport(t, s, map[string]interface{}{"session_id": session, "host": "hub01", "context_window_size": 1_000_000,
		"used_percentage": 1.0, "total_input_tokens": 10_000, "source": "mod", "context_breakdown": json.RawMessage(bd)}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// Lead children flicker: a new engine post keeps the stored, still-fresh
// children rescaled to its messages tokens with their original measured-at;
// stale children, or no messages row, leave the post as it is.
func TestEngineReport_CarriesFreshChildrenRescaled(t *testing.T) {
	gs := realGaugeStore(t)
	s := &Server{gaugeStore: gs}
	kids := []healthbd.Child{{Name: "tool_results", Tokens: 6000, Kind: "used"}, {Name: "assistant_text", Tokens: 3000, Kind: "used"}}
	at := time.Now().UTC().Add(-10 * time.Second)
	seedRow(t, gs, "e1", "", gauge.ContextSourceMod, time.Second, engineWithKids(65_000, 9_000, at, kids...), 65_000)

	postEngine(t, s, "e1", engineWithKids(70_000, 12_000, time.Time{}))
	tokens, got, measured := messagesOf(t, getReal(t, gs, "e1", "").ContextBreakdownJSON)
	sum := 0
	for _, k := range got {
		sum += k.Tokens
	}
	if tokens != 12_000 || sum != 12_000 || len(got) != 2 || got[0].Name != "tool_results" {
		t.Fatalf("children not carried/rescaled: messages=%d sum=%d kids=%v", tokens, sum, got)
	}
	if measured != at.Format(time.RFC3339Nano) {
		t.Errorf("children_measured_at = %q, want the original %q", measured, at.Format(time.RFC3339Nano))
	}
	if !strings.Contains(getReal(t, gs, "e1", "").ContextBreakdownJSON, `"total_tokens":70000`) {
		t.Errorf("new engine envelope not stored")
	}

	// Stale children are not carried.
	seedRow(t, gs, "e2", "", gauge.ContextSourceMod, time.Second, engineWithKids(65_000, 9_000, time.Now().Add(-3*time.Minute), kids...), 65_000)
	postEngine(t, s, "e2", engineWithKids(70_000, 12_000, time.Time{}))
	if _, got, _ := messagesOf(t, getReal(t, gs, "e2", "").ContextBreakdownJSON); len(got) != 0 {
		t.Errorf("stale children carried: %v", got)
	}
	// No stored breakdown / a new envelope without a messages row: as today.
	postEngine(t, s, "e3", engineWithKids(70_000, 12_000, time.Time{}))
	if _, got, _ := messagesOf(t, getReal(t, gs, "e3", "").ContextBreakdownJSON); len(got) != 0 {
		t.Errorf("children invented: %v", got)
	}
	noMsgs := `{"source":"engine","total_tokens":1,"categories":[{"name":"system_prompt","tokens":1,"kind":"used"}]}`
	seedRow(t, gs, "e4", "", gauge.ContextSourceMod, time.Second, engineWithKids(65_000, 9_000, at, kids...), 65_000)
	postEngine(t, s, "e4", noMsgs)
	if getReal(t, gs, "e4", "").ContextBreakdownJSON != noMsgs {
		t.Errorf("envelope without a messages row was modified")
	}
}

// A collector write of fresher children between hookd's read and write is not
// reverted: the compare-and-set on the breakdown fails once and the retry
// carries the newer children.
func TestEngineReport_InterleavedCollectorChildrenWin(t *testing.T) {
	gs := realGaugeStore(t)
	old := []healthbd.Child{{Name: "tool_results", Tokens: 9000, Kind: "used"}}
	newer := []healthbd.Child{{Name: "thinking", Tokens: 9000, Kind: "used"}}
	seedRow(t, gs, "e5", "", gauge.ContextSourceMod, time.Second, engineWithKids(65_000, 9_000, time.Now().Add(-30*time.Second), old...), 65_000)
	newerBD := engineWithKids(65_000, 9_000, time.Now().Add(-time.Second), newer...)
	s := &Server{gaugeStore: &interleaver{Store: gs, n: 1, hook: func() {
		now := time.Now().UTC()
		if err := gs.UpsertContextReport(context.Background(), gauge.GaugeRow{Host: "hub01", SessionID: "e5", Runtime: "claude_code",
			ContextWindowTokens: 1_000_000, ContextTokensUsed: 65_000, ContextSource: gauge.ContextSourceMod, ContextBreakdownJSON: newerBD,
			ContextReportedAt: &now, CollectorStatus: "fresh", UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}}}
	postEngine(t, s, "e5", engineWithKids(70_000, 12_000, time.Time{}))
	_, got, _ := messagesOf(t, getReal(t, gs, "e5", "").ContextBreakdownJSON)
	if len(got) != 1 || got[0].Name != "thinking" || got[0].Tokens != 12_000 {
		t.Errorf("newer children lost to a stale carry: %v", got)
	}
}

func TestPaneLookupCache_BoundedPerServerShortMiss(t *testing.T) {
	var c paneLookupCache
	now := time.Now()
	c.put("miss", "", false, now)
	if _, ok := c.get("miss", now.Add(time.Second)); !ok {
		t.Errorf("miss expired too early")
	}
	if _, ok := c.get("miss", now.Add(paneLookupMissTTL+time.Second)); ok {
		t.Errorf("miss cached beyond its short TTL (phantom window)")
	}
	c.put("hit", "@pa", true, now)
	if e, ok := c.get("hit", now.Add(30*time.Second)); !ok || e.name != "@pa" {
		t.Errorf("hit expired too early")
	}
	for i := 0; i < paneLookupMax*3; i++ {
		c.put(fmt.Sprintf("s%d", i), "", false, now)
	}
	if len(c.m) > paneLookupMax {
		t.Errorf("cache grew to %d, cap %d", len(c.m), paneLookupMax)
	}
	var other paneLookupCache
	if _, ok := other.get("hit", now); ok {
		t.Errorf("cache shared across instances")
	}
}

func casEnvelopeW(total, window int) string {
	return fmt.Sprintf(`{"source":"transcript","method":"transcript-v1","measured_at":"2026-11-22T10:00:05Z","window":%d,"total_tokens":%d,"total_basis":"usage","chars_per_token":2.6,"cc_version":"2.1.330","categories":[`+
		`{"name":"system_prompt","tokens":%d,"kind":"used"},{"name":"tool_results","tokens":%d,"kind":"used"},{"name":"free","tokens":%d,"kind":"free"}]}`,
		window, total, total/2, total-total/2, window-total)
}

func postScraper(t *testing.T, s *Server, session, agent string, total, window int) {
	t.Helper()
	if rec := postContextReport(t, s, map[string]interface{}{"session_id": session, "host": "hub01", "agent_name": agent, "context_window_size": window,
		"used_percentage": float64(total) / float64(window) * 100, "total_input_tokens": total, "source": "transcript",
		"context_breakdown": json.RawMessage(casEnvelopeW(total, window))}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func envWindowFree(t *testing.T, raw string) (window, free, total int) {
	t.Helper()
	var env struct {
		Window      int `json:"window"`
		TotalTokens int `json:"total_tokens"`
		Categories  []struct {
			Kind   string `json:"kind"`
			Tokens int    `json:"tokens"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatal(err)
	}
	for _, c := range env.Categories {
		if c.Kind == "free" {
			free = c.Tokens
		}
	}
	return env.Window, free, env.TotalTokens
}

// A scraper that only knows the static 200k table must not shrink a window the
// mod/statusline reported; a brand-new subagent row inherits its lead's; with
// neither, the posted value stands. The stored envelope stays self-consistent.
func TestScraperReport_WindowNeverShrinks(t *testing.T) {
	gs := realGaugeStore(t)
	s := &Server{gaugeStore: gs}

	// Mod-era 1M row (stale, any age counts), then a scraper post saying 200k.
	seedRow(t, gs, "w1", "@sub", gauge.ContextSourceMod, 10*time.Minute, "", 10_000)
	postScraper(t, s, "w1", "@sub", 30_000, 200_000)
	got := getReal(t, gs, "w1", "@sub")
	if got.ContextWindowTokens != 1_000_000 || got.ContextTokensUsed != 30_000 || got.ContextTokensFree != 970_000 || got.LongContextActive != true {
		t.Errorf("window shrank: %d free %d long %v", got.ContextWindowTokens, got.ContextTokensFree, got.LongContextActive)
	}
	if got.ContextFillPct < 0.0299 || got.ContextFillPct > 0.0301 {
		t.Errorf("fill = %v, want 0.03 (against 1M)", got.ContextFillPct)
	}
	if w, f, tot := envWindowFree(t, got.ContextBreakdownJSON); w != 1_000_000 || f != 970_000 || tot != 30_000 {
		t.Errorf("envelope inconsistent: window %d free %d total %d", w, f, tot)
	}
	if got.ContextSource != gauge.ContextSourceScraper {
		t.Errorf("source = %s", got.ContextSource)
	}

	// New subagent row inherits the lead's reported 1M.
	seedRow(t, gs, "w2", "", gauge.ContextSourceMod, 5*time.Second, "", 5_000)
	postScraper(t, s, "w2", "@newsub", 20_000, 200_000)
	got = getReal(t, gs, "w2", "@newsub")
	if got.ContextWindowTokens != 1_000_000 {
		t.Errorf("subagent did not inherit the lead window: %d", got.ContextWindowTokens)
	}
	if w, f, _ := envWindowFree(t, got.ContextBreakdownJSON); w != 1_000_000 || f != 980_000 {
		t.Errorf("inherited envelope window %d free %d", w, f)
	}

	// No lead row: the posted value.
	postScraper(t, s, "w3", "@lonely", 20_000, 200_000)
	got = getReal(t, gs, "w3", "@lonely")
	if got.ContextWindowTokens != 200_000 || got.ContextFillPct < 0.0999 || got.ContextFillPct > 0.1001 {
		t.Errorf("posted window not used: %d fill %v", got.ContextWindowTokens, got.ContextFillPct)
	}
	if w, f, _ := envWindowFree(t, got.ContextBreakdownJSON); w != 200_000 || f != 180_000 {
		t.Errorf("posted envelope window %d free %d", w, f)
	}
}

func TestWithWindowRewritesWindowAndFree(t *testing.T) {
	out, ok := healthbd.WithWindow(casEnvelopeW(30_000, 200_000), 1_000_000)
	if w, f, tot := envWindowFree(t, out); !ok || w != 1_000_000 || f != 970_000 || tot != 30_000 {
		t.Errorf("%v %s", ok, out)
	}
	out, _ = healthbd.WithWindow(`{"source":"transcript","total_tokens":50,"categories":[{"name":"x","tokens":50,"kind":"used"}]}`, 100)
	if _, f, _ := envWindowFree(t, out); f != 50 {
		t.Errorf("free row not added: %s", out)
	}
	if _, ok := healthbd.WithWindow(`{"total_tokens":1}`, 0); ok {
		t.Errorf("non-positive window accepted")
	}
}

// N4 self-heal: the phantom (session,"") row an early report created before the
// pane's roster registration is removed on the first attributed report; a row
// with a roster_id, and a real lead's session, are never touched.
func TestContextReport_PhantomLeadRowSelfHeals(t *testing.T) {
	gs := realGaugeStore(t)
	st := storetest.Open(t, "teamster_test_phantom")
	post := func(s *Server, session string) {
		t.Helper()
		if rec := postContextReport(t, s, map[string]interface{}{"session_id": session, "host": "hub01", "context_window_size": 200_000,
			"used_percentage": 5.0, "total_input_tokens": 10_000}); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
	exists := func(session, name string) bool {
		_, ok, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "hub01", SessionID: session, AgentName: name})
		return ok
	}

	// Early post, roster not registered yet: phantom created (today's behaviour).
	post(&Server{gaugeStore: gs, obsStore: st}, "ph-1")
	if !exists("ph-1", "") {
		t.Fatal("setup: early report should have created the (session,\"\") row")
	}
	rosterRow(t, st, "ph-1", "@pa", store.BackendPane, "teammate")
	post(&Server{gaugeStore: gs, obsStore: st}, "ph-1") // fresh cache
	if exists("ph-1", "") || !exists("ph-1", "@pa") {
		t.Errorf("phantom not removed / teammate row missing: phantom=%v teammate=%v", exists("ph-1", ""), exists("ph-1", "@pa"))
	}

	// A row with a roster_id is never removed.
	rid := "r-real"
	at := time.Now().UTC().Truncate(time.Microsecond)
	if err := gs.Upsert(context.Background(), gauge.GaugeRow{Host: "hub01", SessionID: "ph-2", Runtime: "claude_code", RosterID: &rid, CollectorStatus: "fresh", UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	rosterRow(t, st, "ph-2", "@pb", store.BackendPane, "teammate")
	post(&Server{gaugeStore: gs, obsStore: st}, "ph-2")
	if !exists("ph-2", "") {
		t.Errorf("a gauge row with a roster_id was deleted")
	}

	// A real lead's session never triggers the cleanup.
	rosterRow(t, st, "ph-3", "", store.BackendLead, "lead")
	post(&Server{gaugeStore: gs, obsStore: st}, "ph-3")
	post(&Server{gaugeStore: gs, obsStore: st}, "ph-3")
	if !exists("ph-3", "") {
		t.Errorf("real lead's row removed")
	}
}

// Engine breakdowns belong to top-level agents: a mod report carrying one for
// an agent_id-resolved or explicitly named row keeps its totals but drops the
// breakdown; a lead-shaped report keeps it, and so does one re-attributed to a
// pane teammate (its own session, measured by its own mod).
func TestEngineBreakdownAcceptedOnlyForLead(t *testing.T) {
	st := storetest.Open(t, "teamster_test_engine_lead")
	rosterRow(t, st, "el-pane", "@pa", store.BackendPane, "teammate")
	gs := realGaugeStore(t)
	s := &Server{gaugeStore: gs, obsStore: st}
	eng := engineWithKids(65_000, 9_000, time.Time{})
	post := func(body map[string]interface{}) *httptest.ResponseRecorder {
		t.Helper()
		body["host"], body["context_window_size"], body["used_percentage"], body["total_input_tokens"] = "hub01", 1_000_000, 1.0, 10_000
		body["source"], body["context_breakdown"] = "mod", json.RawMessage(eng)
		return postContextReport(t, s, body)
	}
	dropped := func(rec *httptest.ResponseRecorder) bool {
		return rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"breakdown":"dropped_engine_not_lead"`)
	}
	// Lead-shaped: accepted.
	if rec := post(map[string]interface{}{"session_id": "el-lead"}); dropped(rec) || getReal(t, gs, "el-lead", "").ContextBreakdownJSON == "" {
		t.Errorf("lead engine breakdown dropped: %s", rec.Body.String())
	}
	// Named non-lead: dropped, totals stored.
	rec := post(map[string]interface{}{"session_id": "el-named", "agent_name": "@worker"})
	if g := getReal(t, gs, "el-named", "@worker"); !dropped(rec) || g.ContextBreakdownJSON != "" || g.ContextTokensUsed != 10_000 {
		t.Errorf("named non-lead: %s / %+v", rec.Body.String(), g)
	}
	// Lead-shaped report re-attributed to a pane teammate: a pane teammate is its
	// own top-level session measured by its own mod, so its engine breakdown is kept.
	rec = post(map[string]interface{}{"session_id": "el-pane"})
	if g := getReal(t, gs, "el-pane", "@pa"); dropped(rec) || healthbd.Source(g.ContextBreakdownJSON) != "engine" || g.ContextTokensUsed != 10_000 {
		t.Errorf("pane teammate engine breakdown: %s / %+v", rec.Body.String(), g)
	}
	// agent_id-resolved: dropped.
	s2 := &Server{gaugeStore: gs, obsStore: agentIDResolver{names: map[string]string{"el-id|a9": "@resolved"}}}
	rec = postContextReport(t, s2, map[string]interface{}{"session_id": "el-id", "host": "hub01", "agent_id": "a9", "context_window_size": 1_000_000,
		"used_percentage": 1.0, "total_input_tokens": 10_000, "source": "mod", "context_breakdown": json.RawMessage(eng)})
	if g := getReal(t, gs, "el-id", "@resolved"); !dropped(rec) || g.ContextBreakdownJSON != "" {
		t.Errorf("agent_id-resolved: %s / %+v", rec.Body.String(), g)
	}
}

// §3b scraper path: a stored engine breakdown is kept (children attached) on the
// lead and on a pane teammate, but REPLACED by the posted envelope on any other
// row (a remote row poisoned before hookd refused forged engine breakdowns).
func TestScraperReport_EngineBreakdownByRowKind(t *testing.T) {
	st := storetest.Open(t, "teamster_test_scraper_engine")
	rosterRow(t, st, "sc-pane", "@pa", store.BackendPane, "teammate")
	rosterRow(t, st, "sc-sub", "@sub", store.BackendSubagent, "teammate")
	rosterRow(t, st, "sc-lead", "", store.BackendLead, "lead")
	gs := realGaugeStore(t)
	s := &Server{gaugeStore: gs, obsStore: st}
	for _, c := range []struct {
		session, agent string
		wantEngine     bool
	}{
		{"sc-lead", "", true},
		{"sc-pane", "@pa", true},
		{"sc-sub", "@sub", false},
	} {
		seedRow(t, gs, c.session, c.agent, gauge.ContextSourceMod, 10*time.Minute, casEngine, 65_000)
		postScraper(t, s, c.session, c.agent, 99_000, 1_000_000)
		got := getReal(t, gs, c.session, c.agent).ContextBreakdownJSON
		if c.wantEngine {
			if healthbd.Source(got) != "engine" || !strings.Contains(got, `"children_source":"transcript"`) {
				t.Errorf("%s/%s: engine not kept with children: %s", c.session, c.agent, got)
			}
		} else if healthbd.Source(got) != "transcript" || !strings.Contains(got, `"total_tokens":99000`) {
			t.Errorf("%s/%s: poisoned engine breakdown not replaced: %s", c.session, c.agent, got)
		}
	}
}

// rosterCounter counts roster listings so a test can prove none ran.
type rosterCounter struct {
	store.Store
	lists int
}

func (r *rosterCounter) ListRosterEntries(ctx context.Context, f store.RosterFilter) ([]store.RosterEntry, error) {
	r.lists++
	return r.Store.ListRosterEntries(ctx, f)
}

// The engineCapable roster query runs only when the stored breakdown is an
// engine one.
func TestScraperReport_RosterQueryOnlyForStoredEngineBreakdown(t *testing.T) {
	st := &rosterCounter{Store: storetest.Open(t, "teamster_test_scraper_rq")}
	rosterRow(t, st, "rq-sub", "@sub", store.BackendSubagent, "teammate")
	gs := realGaugeStore(t)
	s := &Server{gaugeStore: gs, obsStore: st}
	// New row, stored transcript breakdown, stored nothing: no roster query.
	postScraper(t, s, "rq-sub", "@sub", 10_000, 1_000_000)
	postScraper(t, s, "rq-sub", "@sub", 11_000, 1_000_000) // stored is now a transcript envelope
	if st.lists != 0 {
		t.Fatalf("roster listed %d times with no stored engine breakdown", st.lists)
	}
	// Stored engine breakdown: the query runs.
	seedRow(t, gs, "rq-sub", "@sub", gauge.ContextSourceMod, 10*time.Minute, casEngine, 65_000)
	postScraper(t, s, "rq-sub", "@sub", 12_000, 1_000_000)
	if st.lists == 0 {
		t.Errorf("roster not consulted for a stored engine breakdown")
	}
}
