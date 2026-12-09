package gauge_test

import (
	"context"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
)

func scopedWriter(t *testing.T) (gauge.GaugeStore, gauge.ColumnScopedWriter) {
	t.Helper()
	s := openTestStore(t)
	cw, ok := s.(gauge.ColumnScopedWriter)
	if !ok {
		t.Fatalf("mysql gauge store does not implement ColumnScopedWriter")
	}
	return s, cw
}

// TestN3CollectorCannotRevertNewerReport interleaves the two writers exactly as
// the race does: the collector reads the row, hookd writes a /context report,
// then the collector writes its (stale-based) row. Before column scoping the
// collector's wholesale upsert reverted hookd's window, source and breakdown.
func TestN3CollectorCannotRevertNewerReport(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "s1", AgentName: "tm"}
	t0 := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)

	base := gauge.GaugeRow{Host: "h", SessionID: "s1", AgentName: "tm", Runtime: "claude_code",
		ContextWindowTokens: 200000, ContextTokensUsed: 1000, ContextSource: gauge.ContextSourceHeuristic,
		ContextReportedAt: &t0, CollectorStatus: "fresh", UpdatedAt: t0}
	if err := s.Upsert(ctx, base); err != nil {
		t.Fatal(err)
	}

	// Collector reads.
	read, ok, err := s.Get(ctx, key)
	if err != nil || !ok {
		t.Fatalf("get: %v %v", err, ok)
	}

	// hookd writes a newer report in between.
	t1 := time.Now().UTC().Truncate(time.Microsecond)
	bd := `{"source":"engine","total_tokens":42}`
	sl := `{"k":1}`
	err = cw.UpsertContextReport(ctx, gauge.GaugeRow{Host: "h", SessionID: "s1", AgentName: "tm",
		Model: "m-new", ContextWindowTokens: 1000000, ContextTokensUsed: 42, ContextTokensFree: 999958,
		ContextFillPct: 0.000042, LongContextActive: true, ContextSource: gauge.ContextSourceMod,
		ContextBreakdownJSON: bd, StatuslineJSON: &sl, ContextReportedAt: &t1,
		CollectorStatus: "fresh", UpdatedAt: t1})
	if err != nil {
		t.Fatal(err)
	}

	// Collector writes a row built from its stale read, with new collector columns.
	stale := read
	stale.ContextTokensUsed = 1234
	stale.ContextSource = gauge.ContextSourceTranscript
	stale.ContextBreakdownJSON = `{"source":"transcript"}`
	stale.TokensInTotal = 777
	stale.SessionCostUSD = 1.5
	stale.UpdatedAt = time.Now().UTC()
	if err := cw.UpsertCollector(ctx, stale, gauge.CollectorRead{ReportedAt: read.ContextReportedAt, Breakdown: read.ContextBreakdownJSON}); err != nil {
		t.Fatal(err)
	}

	got, _, _ := s.Get(ctx, key)
	if got.ContextWindowTokens != 1000000 || got.ContextTokensUsed != 42 || got.ContextSource != gauge.ContextSourceMod {
		t.Errorf("collector reverted report: window=%d used=%d source=%s", got.ContextWindowTokens, got.ContextTokensUsed, got.ContextSource)
	}
	if got.ContextBreakdownJSON != bd || got.StatuslineJSON == nil || *got.StatuslineJSON != sl || got.Model != "m-new" {
		t.Errorf("collector reverted breakdown/statusline/model: %q %v %q", got.ContextBreakdownJSON, got.StatuslineJSON, got.Model)
	}
	if got.ContextReportedAt == nil || !got.ContextReportedAt.Equal(t1) {
		t.Errorf("context_reported_at reverted: %v want %v", got.ContextReportedAt, t1)
	}
	if got.TokensInTotal != 777 || got.SessionCostUSD != 1.5 {
		t.Errorf("collector-owned columns not written: in=%d cost=%v", got.TokensInTotal, got.SessionCostUSD)
	}

	// Next tick reads the fresh row: the CAS now passes and the breakdown lands.
	read2, _, _ := s.Get(ctx, key)
	next := read2
	next.ContextBreakdownJSON = `{"source":"engine","total_tokens":42,"x":1}`
	if err := cw.UpsertCollector(ctx, next, gauge.CollectorRead{ReportedAt: read2.ContextReportedAt, Breakdown: read2.ContextBreakdownJSON}); err != nil {
		t.Fatal(err)
	}
	got, _, _ = s.Get(ctx, key)
	if got.ContextBreakdownJSON != next.ContextBreakdownJSON {
		t.Errorf("uncontended collector write dropped: %q", got.ContextBreakdownJSON)
	}
}

// TestN3ReportDoesNotTouchCollectorColumns: the hookd write must leave
// collector-owned columns alone and keep stored values for omitted fields.
func TestN3ReportDoesNotTouchCollectorColumns(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "s2", AgentName: ""}
	t0 := time.Now().UTC().Truncate(time.Microsecond)
	sl := `{"a":1}`
	if err := s.Upsert(ctx, gauge.GaugeRow{Host: "h", SessionID: "s2", Runtime: "codex", Model: "keep-me",
		TokensInTotal: 9, SessionCostUSD: 3, PressureLevel: "warn", ContextBreakdownJSON: `{"source":"engine"}`,
		StatuslineJSON: &sl, CollectorStatus: "fresh", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Second)
	if err := cw.UpsertContextReport(ctx, gauge.GaugeRow{Host: "h", SessionID: "s2",
		ContextWindowTokens: 200000, ContextSource: gauge.ContextSourceStatusline,
		ContextReportedAt: &t1, CollectorStatus: "fresh", UpdatedAt: t1}); err != nil {
		t.Fatal(err)
	}
	got, _, _ := s.Get(ctx, key)
	if got.TokensInTotal != 9 || got.SessionCostUSD != 3 || got.PressureLevel != "warn" {
		t.Errorf("collector columns touched: %+v", got)
	}
	if got.Runtime != "codex" || got.Model != "keep-me" || got.ContextBreakdownJSON != `{"source":"engine"}` || got.StatuslineJSON == nil {
		t.Errorf("omitted fields not kept: runtime=%s model=%s bd=%q", got.Runtime, got.Model, got.ContextBreakdownJSON)
	}
	// New row path.
	if err := cw.UpsertContextReport(ctx, gauge.GaugeRow{Host: "h", SessionID: "s3", ContextWindowTokens: 5,
		ContextSource: gauge.ContextSourceMod, ContextReportedAt: &t1, CollectorStatus: "fresh", UpdatedAt: t1}); err != nil {
		t.Fatal(err)
	}
	n, found, _ := s.Get(ctx, gauge.GaugeKey{Host: "h", SessionID: "s3"})
	if !found || n.Runtime != "claude_code" || n.ContextWindowTokens != 5 {
		t.Errorf("seed row: %+v found=%v", n, found)
	}
}

// S4: the breakdown column is guarded on its own prior value, so a totals-only
// report between the collector's read and write voids the totals guard but not
// the breakdown update; a breakdown that really changed is still protected.
func TestS4BreakdownCASKeysOnBreakdownNotReportedAt(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "s4", AgentName: ""}
	t0 := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	eng := `{"source":"engine","categories":[{"name":"messages","tokens":5}]}`
	if err := s.Upsert(ctx, gauge.GaugeRow{Host: "h", SessionID: "s4", Runtime: "claude_code", ContextWindowTokens: 1000, ContextTokensUsed: 10,
		ContextSource: gauge.ContextSourceMod, ContextReportedAt: &t0, ContextBreakdownJSON: eng, CollectorStatus: "fresh", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	read, _, _ := s.Get(ctx, key)

	// A totals-only statusline refresh: reported_at moves, breakdown untouched.
	t1 := time.Now().UTC().Truncate(time.Microsecond)
	if err := cw.UpsertContextReport(ctx, gauge.GaugeRow{Host: "h", SessionID: "s4", ContextWindowTokens: 1000, ContextTokensUsed: 50,
		ContextSource: gauge.ContextSourceStatusline, ContextReportedAt: &t1, CollectorStatus: "fresh", UpdatedAt: t1}); err != nil {
		t.Fatal(err)
	}
	withKids := `{"source":"engine","categories":[{"name":"messages","tokens":5,"children":[{"name":"user_input","tokens":5,"kind":"used"}]}]}`
	w := read
	w.ContextBreakdownJSON = withKids
	w.ContextTokensUsed = 10
	if err := cw.UpsertCollector(ctx, w, gauge.CollectorRead{ReportedAt: read.ContextReportedAt, Breakdown: read.ContextBreakdownJSON}); err != nil {
		t.Fatal(err)
	}
	got, _, _ := s.Get(ctx, key)
	if got.ContextBreakdownJSON != withKids {
		t.Errorf("breakdown update voided by a totals-only refresh: %q", got.ContextBreakdownJSON)
	}
	if got.ContextTokensUsed != 50 || got.ContextSource != gauge.ContextSourceStatusline {
		t.Errorf("totals reverted: %d %s", got.ContextTokensUsed, got.ContextSource)
	}

	// A breakdown that changed since the read is protected.
	newer := `{"source":"engine","categories":[{"name":"messages","tokens":9}]}`
	t2 := time.Now().UTC().Truncate(time.Microsecond)
	if err := cw.UpsertContextReport(ctx, gauge.GaugeRow{Host: "h", SessionID: "s4", ContextWindowTokens: 1000, ContextTokensUsed: 60,
		ContextSource: gauge.ContextSourceMod, ContextBreakdownJSON: newer, ContextReportedAt: &t2, CollectorStatus: "fresh", UpdatedAt: t2}); err != nil {
		t.Fatal(err)
	}
	w.ContextBreakdownJSON = `{"source":"engine","stale":true}`
	if err := cw.UpsertCollector(ctx, w, gauge.CollectorRead{ReportedAt: read.ContextReportedAt, Breakdown: withKids}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.Get(ctx, key); got.ContextBreakdownJSON != newer {
		t.Errorf("newer breakdown reverted: %q", got.ContextBreakdownJSON)
	}
}

// S3: the collector never moves last_activity_* backwards past hookd's
// UpdateActivity, and takes newer values.
func TestS3LastActivityMonotonic(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "s3a", AgentName: "@x"}
	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	if err := s.Upsert(ctx, gauge.GaugeRow{Host: "h", SessionID: "s3a", AgentName: "@x", Runtime: "claude_code",
		LastActivityTs: &t0, LastActivityTool: "READ", LastActivityDisplay: "old", CollectorStatus: "fresh", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	read, _, _ := s.Get(ctx, key)
	tHook := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.UpdateActivity(ctx, key, "hookd newer", "EDIT", tHook); err != nil {
		t.Fatal(err)
	}
	stale := read
	stale.UpdatedAt = time.Now().UTC()
	if err := cw.UpsertCollector(ctx, stale, gauge.CollectorRead{ReportedAt: read.ContextReportedAt}); err != nil {
		t.Fatal(err)
	}
	got, _, _ := s.Get(ctx, key)
	if got.LastActivityDisplay != "hookd newer" || got.LastActivityTool != "EDIT" || got.LastActivityTs == nil || !got.LastActivityTs.Equal(tHook) {
		t.Errorf("collector reverted hookd's activity: %q %q %v", got.LastActivityDisplay, got.LastActivityTool, got.LastActivityTs)
	}
	newer := read
	tNew := tHook.Add(time.Minute)
	newer.LastActivityTs, newer.LastActivityTool, newer.LastActivityDisplay = &tNew, "GREP", "collector newer"
	if err := cw.UpsertCollector(ctx, newer, gauge.CollectorRead{ReportedAt: read.ContextReportedAt}); err != nil {
		t.Fatal(err)
	}
	got, _, _ = s.Get(ctx, key)
	if got.LastActivityDisplay != "collector newer" || got.LastActivityTool != "GREP" || !got.LastActivityTs.Equal(tNew) {
		t.Errorf("newer collector activity not applied: %q %q %v", got.LastActivityDisplay, got.LastActivityTool, got.LastActivityTs)
	}
}

// R2: a scraper report stays fresh for ScraperFreshFor (it posts ~every 60 s),
// mod/statusline for ReportFreshFor.
func TestFreshReportPerSourceWindow(t *testing.T) {
	now := time.Now()
	row := func(src string, age time.Duration) gauge.GaugeRow {
		at := now.Add(-age)
		return gauge.GaugeRow{ContextSource: src, ContextReportedAt: &at}
	}
	cases := []struct {
		src   string
		age   time.Duration
		fresh bool
	}{
		{gauge.ContextSourceMod, 59 * time.Second, true},
		{gauge.ContextSourceMod, 61 * time.Second, false},
		{gauge.ContextSourceStatusline, 61 * time.Second, false},
		{gauge.ContextSourceScraper, 61 * time.Second, true},
		{gauge.ContextSourceScraper, 149 * time.Second, true},
		{gauge.ContextSourceScraper, 151 * time.Second, false},
		{gauge.ContextSourceTranscript, time.Second, false},
	}
	for _, c := range cases {
		if got := gauge.FreshReport(row(c.src, c.age), true, now); got != c.fresh {
			t.Errorf("%s age %v: fresh=%v, want %v", c.src, c.age, got, c.fresh)
		}
	}
}

// N-a: breakdown CAS comparisons are binary, so two breakdowns differing only
// by case (equal under a case-insensitive collation) do not match.
func TestBreakdownCASIsCaseSensitive(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "bin", AgentName: ""}
	t0 := time.Now().UTC().Truncate(time.Microsecond)
	if err := s.Upsert(ctx, gauge.GaugeRow{Host: "h", SessionID: "bin", Runtime: "claude_code", ContextBreakdownJSON: `{"source":"engine","n":"ABC"}`,
		ContextReportedAt: &t0, CollectorStatus: "fresh", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	w := gauge.GaugeRow{Host: "h", SessionID: "bin", Runtime: "claude_code", ContextBreakdownJSON: `{"new":true}`, ContextReportedAt: &t0, CollectorStatus: "fresh", UpdatedAt: t0}
	if err := cw.UpsertCollector(ctx, w, gauge.CollectorRead{ReportedAt: &t0, Breakdown: `{"source":"engine","n":"abc"}`}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Get(ctx, key); got.ContextBreakdownJSON != `{"source":"engine","n":"ABC"}` {
		t.Errorf("collector CAS matched a case-different breakdown: %q", got.ContextBreakdownJSON)
	}
	cond, ok := s.(gauge.ConditionalReportWriter)
	if !ok {
		t.Fatal("no ConditionalReportWriter")
	}
	applied, err := cond.UpsertContextReportIf(ctx, w, true, &t0, `{"source":"engine","n":"abc"}`)
	if err != nil || applied {
		t.Errorf("UpsertContextReportIf matched a case-different breakdown: applied=%v err=%v", applied, err)
	}
	if applied, err = cond.UpsertContextReportIf(ctx, w, true, &t0, `{"source":"engine","n":"ABC"}`); err != nil || !applied {
		t.Errorf("exact match must apply: applied=%v err=%v", applied, err)
	}
}

// tool_counts_scope is collector-owned: written by Upsert/UpsertCollector,
// read back by Get/List, untouched by hookd's report writes.
func TestToolCountsScopeIsCollectorOwned(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "ts1", AgentName: "@a"}
	t0 := time.Now().UTC().Truncate(time.Microsecond)
	js := `{"Bash":2}`
	base := gauge.GaugeRow{Host: "h", SessionID: "ts1", AgentName: "@a", Runtime: "claude_code", ToolCallCountsJSON: &js, ToolCallsTotal: 2,
		ToolCountsScope: gauge.ToolCountsScopeAgent, CollectorStatus: "fresh", UpdatedAt: t0}
	if err := s.Upsert(ctx, base); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Get(ctx, key); got.ToolCountsScope != "agent" {
		t.Fatalf("Upsert/Get scope = %q", got.ToolCountsScope)
	}
	now := time.Now().UTC()
	if err := cw.UpsertContextReport(ctx, gauge.GaugeRow{Host: "h", SessionID: "ts1", AgentName: "@a", ContextWindowTokens: 1000,
		ContextSource: gauge.ContextSourceMod, ContextReportedAt: &now, CollectorStatus: "fresh", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Get(ctx, key); got.ToolCountsScope != "agent" {
		t.Errorf("hookd report touched the scope: %q", got.ToolCountsScope)
	}
	base.ToolCountsScope = gauge.ToolCountsScopeHost
	if err := cw.UpsertCollector(ctx, base, gauge.CollectorRead{ReportedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Get(ctx, key); got.ToolCountsScope != "host" {
		t.Errorf("UpsertCollector scope = %q", got.ToolCountsScope)
	}
	rows, _ := s.List(ctx, gauge.GaugeFilter{})
	if len(rows) != 1 || rows[0].ToolCountsScope != "host" {
		t.Errorf("List scope: %+v", rows)
	}
	// A report-created row defaults to '' (reads as agent).
	if err := cw.UpsertContextReport(ctx, gauge.GaugeRow{Host: "h", SessionID: "ts2", ContextWindowTokens: 1, ContextReportedAt: &now, CollectorStatus: "fresh", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.Get(ctx, gauge.GaugeKey{Host: "h", SessionID: "ts2"}); got.ToolCountsScope != "" {
		t.Errorf("new report row scope = %q", got.ToolCountsScope)
	}
}

func strp(s string) *string { return &s }

func rosterIDOf(t *testing.T, s gauge.GaugeStore, key gauge.GaugeKey) *string {
	t.Helper()
	row, ok, err := s.Get(context.Background(), key)
	if err != nil || !ok {
		t.Fatalf("get: %v %v", err, ok)
	}
	return row.RosterID
}

func reportRow(rid *string, used int64) gauge.GaugeRow {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return gauge.GaugeRow{Host: "h", SessionID: "s-rid", AgentName: "", Runtime: "codex",
		RosterID: rid, ContextWindowTokens: 1000, ContextTokensUsed: used, ContextTokensFree: 1000 - used,
		ContextSource: gauge.ContextSourceCodexAppserver, ContextReportedAt: &now,
		CollectorStatus: "fresh", UpdatedAt: now}
}

// A /context report links a row to its roster entry on first write and fills a
// NULL roster_id, but never replaces one that is set; the collector never
// erases a link it has no id for.
func TestReportLinksRosterIDFirstWins(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "s-rid", AgentName: ""}

	if err := cw.UpsertContextReport(ctx, reportRow(strp("rid-a"), 10)); err != nil {
		t.Fatal(err)
	}
	if got := rosterIDOf(t, s, key); got == nil || *got != "rid-a" {
		t.Fatalf("insert path roster_id = %v, want rid-a", got)
	}
	if err := cw.UpsertContextReport(ctx, reportRow(strp("rid-b"), 20)); err != nil {
		t.Fatal(err)
	}
	if got := rosterIDOf(t, s, key); got == nil || *got != "rid-a" {
		t.Fatalf("a set roster_id was replaced: %v, want rid-a", got)
	}
	if err := cw.UpsertContextReport(ctx, reportRow(nil, 30)); err != nil {
		t.Fatal(err)
	}
	if got := rosterIDOf(t, s, key); got == nil || *got != "rid-a" {
		t.Fatalf("a report without an id cleared roster_id: %v", got)
	}
}

func TestReportFillsNullRosterID(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "s-rid", AgentName: ""}
	if err := cw.UpsertContextReport(ctx, reportRow(nil, 10)); err != nil {
		t.Fatal(err)
	}
	if got := rosterIDOf(t, s, key); got != nil {
		t.Fatalf("roster_id = %v, want NULL", *got)
	}
	if err := cw.UpsertContextReport(ctx, reportRow(strp("rid-a"), 20)); err != nil {
		t.Fatal(err)
	}
	if got := rosterIDOf(t, s, key); got == nil || *got != "rid-a" {
		t.Fatalf("roster_id = %v, want rid-a", got)
	}
}

func TestConditionalReportLinksRosterID(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	cond, ok := s.(gauge.ConditionalReportWriter)
	if !ok {
		t.Fatal("store lacks ConditionalReportWriter")
	}
	key := gauge.GaugeKey{Host: "h", SessionID: "s-rid", AgentName: ""}

	applied, err := cond.UpsertContextReportIfBreakdown(ctx, reportRow(strp("rid-a"), 10), false, "")
	if err != nil || !applied {
		t.Fatalf("insert: applied=%v err=%v", applied, err)
	}
	if got := rosterIDOf(t, s, key); got == nil || *got != "rid-a" {
		t.Fatalf("conditional insert roster_id = %v, want rid-a", got)
	}
	if err := cw.UpsertContextReport(ctx, reportRow(nil, 15)); err != nil {
		t.Fatal(err)
	}
	key2 := gauge.GaugeKey{Host: "h", SessionID: "s-rid2", AgentName: ""}
	r2 := reportRow(nil, 10)
	r2.SessionID = "s-rid2"
	if err := cw.UpsertContextReport(ctx, r2); err != nil {
		t.Fatal(err)
	}
	r2.RosterID = strp("rid-z")
	applied, err = cond.UpsertContextReportIfBreakdown(ctx, r2, true, "")
	if err != nil || !applied {
		t.Fatalf("update: applied=%v err=%v", applied, err)
	}
	if got := rosterIDOf(t, s, key2); got == nil || *got != "rid-z" {
		t.Fatalf("conditional update roster_id = %v, want rid-z", got)
	}
	r2.RosterID = strp("rid-other")
	r2.ContextTokensUsed, r2.ContextTokensFree = 99, 901
	if applied, err = cond.UpsertContextReportIfBreakdown(ctx, r2, true, ""); err != nil || !applied {
		t.Fatalf("second update: applied=%v err=%v", applied, err)
	}
	if got := rosterIDOf(t, s, key2); got == nil || *got != "rid-z" {
		t.Fatalf("conditional update replaced a set roster_id: %v", got)
	}
}

func TestCollectorKeepsReportLinkedRosterID(t *testing.T) {
	ctx := context.Background()
	s, cw := scopedWriter(t)
	key := gauge.GaugeKey{Host: "h", SessionID: "s-rid", AgentName: ""}
	if err := cw.UpsertContextReport(ctx, reportRow(strp("rid-a"), 10)); err != nil {
		t.Fatal(err)
	}
	read, _, _ := s.Get(ctx, key)
	col := read
	col.RosterID = nil
	if err := cw.UpsertCollector(ctx, col, gauge.CollectorRead{ReportedAt: read.ContextReportedAt, Breakdown: read.ContextBreakdownJSON}); err != nil {
		t.Fatal(err)
	}
	if got := rosterIDOf(t, s, key); got == nil || *got != "rid-a" {
		t.Fatalf("collector without an id erased the link: %v", got)
	}
	col.RosterID = strp("rid-c")
	if err := cw.UpsertCollector(ctx, col, gauge.CollectorRead{ReportedAt: read.ContextReportedAt, Breakdown: read.ContextBreakdownJSON}); err != nil {
		t.Fatal(err)
	}
	if got := rosterIDOf(t, s, key); got == nil || *got != "rid-c" {
		t.Fatalf("collector's resolved id did not take: %v", got)
	}
}
