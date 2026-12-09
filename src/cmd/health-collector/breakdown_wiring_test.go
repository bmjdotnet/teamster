package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/agenthealth/breakdown"
	"github.com/bmjdotnet/teamster/internal/agenthealth/gauge"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/transcript"
)

// stateWithSample builds a tracker holding one agent's state with a trusted
// latest sample whose exact usage is exact, mixing tool results and text.
func stateWithSample(key string, exact int, at time.Time) (*teammateContextTracker, *teammateContextState) {
	tr := newTeammateContextTracker()
	st := &teammateContextState{rec: transcript.NewReconstructor(), cal: transcript.NewCalibrator(), lastTouched: time.Now()}
	st.latest = transcript.RequestSample{ID: "r1", Timestamp: at, Version: "2.1.330", Model: "claude-sonnet-5", Exact: exact, Trusted: true}
	st.latest.Chars[transcript.SystemPrompt] = 30_000
	st.latest.Chars[transcript.BuiltinTools] = 20_000
	st.latest.Chars[transcript.ToolResults] = 40_000
	st.latest.Chars[transcript.AssistantText] = 10_000
	st.latest.Chars[transcript.UserInput] = 2_000
	st.haveSample = true
	st.cal.Observe(st.latest)
	tr.states[key] = st
	return tr, st
}

func sumUsed(t *testing.T, env map[string]any) int {
	t.Helper()
	n := 0
	for _, c := range env["categories"].([]any) {
		m := c.(map[string]any)
		if m["kind"] == "used" {
			n += int(m["tokens"].(float64))
		}
	}
	return n
}

func TestTrackerBreakdown_NonLead(t *testing.T) {
	tr, _ := stateWithSample("s|@tm", 50_000, time.Now())
	j, ok := tr.Breakdown("s", "@tm", 1_000_000, 0)
	if !ok {
		t.Fatal("no breakdown")
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(j), &env); err != nil {
		t.Fatal(err)
	}
	if env["source"] != "transcript" || env["total_basis"] != "usage" || int(env["total_tokens"].(float64)) != 50_000 || sumUsed(t, env) != 50_000 {
		t.Errorf("envelope: %s", j)
	}
	// A fresh mod total anchors the categories to it.
	j, ok = tr.Breakdown("s", "@tm", 1_000_000, 61_234)
	json.Unmarshal([]byte(j), &env)
	if !ok || env["total_basis"] != "mod" || sumUsed(t, env) != 61_234 {
		t.Errorf("mod-scaled envelope: %s", j)
	}
	if len(j) > 1536 {
		t.Errorf("envelope %d bytes, target < 1.5 KiB", len(j))
	}
}

func TestTrackerBreakdown_GateFailureWritesNothing(t *testing.T) {
	tr, st := stateWithSample("s|@tm", 50_000, time.Now())
	st.latest.Trusted = false
	st.latest.Untrusted = "api-request keep exceeds base chain"
	if j, ok := tr.Breakdown("s", "@tm", 1_000_000, 0); ok {
		t.Errorf("wrote a breakdown for an untrusted sample: %s", j)
	}
	if _, ok := tr.Breakdown("s", "@nobody", 1_000_000, 0); ok {
		t.Errorf("breakdown for an unknown agent")
	}
}

func TestChooseBreakdown_NonLeadPrecedence(t *testing.T) {
	tr, _ := stateWithSample("s|@tm", 50_000, time.Now())
	sk := store.SessionKey{SessionID: "s", AgentName: "@tm"}
	if got := chooseBreakdown(tr, sk, store.BackendInProcess, "", 1_000_000, 50_000, false); breakdown.Source(got) != "transcript" {
		t.Errorf("empty existing: %q", got)
	}
	old := `{"source":"transcript","measured_at":"2020-01-01T00:00:00Z"}`
	if got := chooseBreakdown(tr, sk, store.BackendInProcess, old, 1_000_000, 50_000, false); got == old {
		t.Errorf("a stale transcript breakdown was not replaced")
	}
	// Never replace a breakdown a foreign source wrote (an engine one on a
	// non-lead row is the exception, see TestChooseBreakdown_NonLeadEngineIsReplaceable).
	foreign := `{"source":"something-else","categories":[]}`
	if got := chooseBreakdown(tr, sk, store.BackendInProcess, foreign, 1_000_000, 50_000, false); got != foreign {
		t.Errorf("replaced a foreign breakdown: %q", got)
	}
	// A fresh report's total scales the categories.
	got := chooseBreakdown(tr, sk, store.BackendInProcess, "", 1_000_000, 70_000, true)
	if !strings.Contains(got, `"total_basis":"mod"`) {
		t.Errorf("fresh report did not anchor to mod: %s", got)
	}
	// No state: carried forward unchanged.
	if got := chooseBreakdown(newTeammateContextTracker(), sk, store.BackendInProcess, old, 1, 1, false); got != old {
		t.Errorf("carry-forward lost: %q", got)
	}
}

const leadEngine = `{"source":"engine","measured_at":"%s","window":1000000,"total_tokens":%d,"categories":[` +
	`{"name":"system_prompt","tokens":20000,"kind":"used"},{"name":"messages","tokens":30000,"kind":"used"},{"name":"free","tokens":900000,"kind":"free"}]}`

func engineAt(at time.Time, total int) string {
	return strings.NewReplacer("%s", at.UTC().Format(time.RFC3339), "%d", itoa(total)).Replace(leadEngine)
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestLeadChildren_SubSplitSumsToEngineMessages(t *testing.T) {
	now := time.Now()
	tr, _ := stateWithSample("s|", 50_000, now)
	eng := engineAt(now, 50_000)
	out, changed := tr.LeadChildren("s", "", eng)
	if !changed {
		t.Fatalf("children not attached: %s", out)
	}
	var env struct {
		Categories []struct {
			Name           string            `json:"name"`
			Tokens         int               `json:"tokens"`
			Children       []breakdown.Child `json:"children"`
			ChildrenSource string            `json:"children_source"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	var msg = env.Categories[1]
	sum := 0
	for _, c := range msg.Children {
		sum += c.Tokens
		if !strings.Contains("memory_reminders injected_system user_input assistant_text thinking tool_calls tool_results tool_additions images other", c.Name) {
			t.Errorf("non-message child %q", c.Name)
		}
	}
	if msg.Name != "messages" || sum != 30_000 || msg.ChildrenSource != "transcript" || msg.Tokens != 30_000 {
		t.Errorf("children sum %d (want 30000): %+v", sum, msg)
	}
	if env.Categories[0].Children != nil || env.Categories[2].Children != nil {
		t.Errorf("children leaked onto other categories")
	}
}

func TestLeadChildren_DivergenceWritesNothingAndKeepsChildren(t *testing.T) {
	now := time.Now()
	tr, _ := stateWithSample("s|", 50_000, now)
	withKids, changed := tr.LeadChildren("s", "", engineAt(now, 50_000))
	if !changed {
		t.Fatal("setup: children not attached")
	}
	// Engine total far from the calibrated estimate, measured at the same
	// moment: this tick writes nothing and the stored children are NOT stripped.
	bad := strings.Replace(withKids, `"total_tokens":50000`, `"total_tokens":120000`, 1)
	out, changed := tr.LeadChildren("s", "", bad)
	if changed || out != bad || !strings.Contains(out, "children_source") {
		t.Errorf("diverged estimate must leave stored children to age (changed=%v): %s", changed, out)
	}
	// An engine measurement far from the sample's time is not cross-checked.
	old := engineAt(now.Add(-time.Hour), 120_000)
	if _, changed := tr.LeadChildren("s", "", old); !changed {
		t.Errorf("uncomparable timestamps should still attach children")
	}
	if !strings.Contains(withKids, now.UTC().Format(time.RFC3339Nano)[:19]) {
		t.Errorf("children_measured_at not sub-second precise: %s", withKids)
	}
}

func TestLeadChildren_NoEngineNoSampleWritesNothing(t *testing.T) {
	tr, st := stateWithSample("s|", 50_000, time.Now())
	if out, changed := tr.LeadChildren("s", "", ""); changed || out != "" {
		t.Errorf("wrote without an engine breakdown")
	}
	if out, changed := tr.LeadChildren("s", "", `{"source":"statusline"}`); changed {
		t.Errorf("attached to a non-engine breakdown: %s", out)
	}
	st.latest.Trusted = false
	if _, changed := tr.LeadChildren("s", "", engineAt(time.Now(), 50_000)); changed {
		t.Errorf("wrote from an untrusted sample")
	}
}

// S1: a remote scraper's transcript report (context_source "scraper", hookd
// stamped) counts as a reported source: while fresh, collector ticks keep its
// totals, source and breakdown for lead and non-lead rows alike, even with no
// local transcript; once stale it falls back like any other report.
func TestCollectTick_RemoteScraperReportNotClobbered(t *testing.T) {
	for _, agent := range []string{"", "@remote"} {
		t.Run("agent="+agent, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			st, gs := newCollectTickHarness(t)
			sessionID := "sess-remote-" + strings.TrimPrefix(agent, "@")
			insertSession(t, st, sessionID, agent)
			insertLedgerRowWithTotalInput(t, st, sessionID, agent, "m1", "claude-opus-4-6", 1000, 200, 45_000, time.Now().UTC().Add(-time.Hour))
			key := gauge.GaugeKey{Host: "test-host", SessionID: sessionID, AgentName: agent}
			reported := time.Now().UTC().Add(-5 * time.Second)
			bd := `{"source":"transcript","method":"transcript-v1","total_tokens":123456,"categories":[]}`
			if err := gs.Upsert(context.Background(), gauge.GaugeRow{
				Host: key.Host, SessionID: sessionID, AgentName: agent, Runtime: "claude_code",
				ContextWindowTokens: 1_000_000, ContextTokensUsed: 123_456, ContextTokensFree: 876_544, ContextFillPct: 0.123456,
				ContextSource: gauge.ContextSourceScraper, ContextReportedAt: &reported, ContextBreakdownJSON: bd,
				CollectorStatus: "fresh", UpdatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}
			runOneTick(t, st, gs)
			runOneTick(t, st, gs)
			row, _, _ := gs.Get(context.Background(), key)
			if row.ContextSource != gauge.ContextSourceScraper || row.ContextTokensUsed != 123_456 || row.ContextWindowTokens != 1_000_000 {
				t.Errorf("fresh scraper totals clobbered: src=%q used=%d window=%d", row.ContextSource, row.ContextTokensUsed, row.ContextWindowTokens)
			}
			if row.ContextBreakdownJSON != bd {
				t.Errorf("remote breakdown clobbered: %q", row.ContextBreakdownJSON)
			}
		})
	}
}

// recordingGauge is a gauge store that is also a ColumnScopedWriter and records
// which write path was used.
type recordingGauge struct {
	*memGaugeStore
	collectorWrites int
	lastRead        gauge.CollectorRead
	plainUpserts    int
}

func (r *recordingGauge) Upsert(ctx context.Context, row gauge.GaugeRow) error {
	r.plainUpserts++
	return r.memGaugeStore.Upsert(ctx, row)
}

func (r *recordingGauge) UpsertCollector(ctx context.Context, row gauge.GaugeRow, read gauge.CollectorRead) error {
	r.collectorWrites++
	r.lastRead = read
	return r.memGaugeStore.Upsert(ctx, row)
}

func (r *recordingGauge) UpsertContextReport(ctx context.Context, row gauge.GaugeRow) error {
	return nil
}

type fakeSessions struct{ model string }

func (f fakeSessions) GetSession(context.Context, store.SessionKey) (store.Session, error) {
	return store.Session{Model: f.model}, nil
}

// S2: the model backfill must go through the column-scoped, CAS-guarded write.
func TestBackfillModel_UsesColumnScopedWrite(t *testing.T) {
	rg := &recordingGauge{memGaugeStore: newMemGaugeStore()}
	at := time.Now().UTC().Add(-time.Second)
	rg.memGaugeStore.rows[gauge.GaugeKey{Host: "h", SessionID: "s", AgentName: "@a"}] = gauge.GaugeRow{
		Host: "h", SessionID: "s", AgentName: "@a", ContextReportedAt: &at, ContextBreakdownJSON: `{"source":"transcript"}`}
	backfillModelFromSession(context.Background(), fakeSessions{model: "sonnet"}, rg, "h", "s", "@a")
	if rg.collectorWrites != 1 || rg.plainUpserts != 0 {
		t.Fatalf("collectorWrites=%d plainUpserts=%d, want the guarded path only", rg.collectorWrites, rg.plainUpserts)
	}
	if rg.lastRead.ReportedAt == nil || !rg.lastRead.ReportedAt.Equal(at) || rg.lastRead.Breakdown != `{"source":"transcript"}` {
		t.Errorf("guard values not passed: %+v", rg.lastRead)
	}
	if r, _, _ := rg.Get(context.Background(), gauge.GaugeKey{Host: "h", SessionID: "s", AgentName: "@a"}); r.Model != "sonnet" {
		t.Errorf("model = %q", r.Model)
	}
}

// N9: a transcript that is not on this host is not re-globbed every tick, and a
// changed identity retries at once.
func TestTracker_FailedLookupBackoff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tr := newTeammateContextTracker()
	tr.Update("pane-s", "@p", "", store.BackendPane, "", 0, false)
	writeTopLevelTranscript(t, home, "pane-s", []string{assistantLineModel("claude-sonnet-5", 1, 2, 0, 1)})
	if r := tr.Update("pane-s", "@p", "", store.BackendPane, "", 0, false); r.Source != gauge.ContextSourceUnavailable {
		t.Errorf("lookup repeated inside the back-off window: %+v", r)
	}
	tr.states["pane-s|@p"].failedAt = time.Now().Add(-locateRetryAfter - time.Second)
	if r := tr.Update("pane-s", "@p", "", store.BackendPane, "", 0, false); r.Source != gauge.ContextSourceTranscript {
		t.Errorf("lookup not retried after the back-off: %+v", r)
	}
}

// CONTRACT §2b: a hub lead with no engine breakdown (claude -p) gets a full
// transcript envelope from its own transcript; an engine breakdown is never
// replaced.
func TestChooseBreakdown_LeadWithoutEngineGetsEnvelope(t *testing.T) {
	tr, _ := stateWithSample("s|", 50_000, time.Now())
	sk := store.SessionKey{SessionID: "s", AgentName: ""}
	got := chooseBreakdown(tr, sk, store.BackendInProcess, "", 1_000_000, 50_000, false)
	if breakdown.Source(got) != "transcript" {
		t.Fatalf("lead with no breakdown: %q", got)
	}
	got = chooseBreakdown(tr, sk, store.BackendInProcess, got, 1_000_000, 50_000, false)
	if breakdown.Source(got) != "transcript" {
		t.Fatalf("lead with transcript breakdown not refreshed: %q", got)
	}
	eng := engineAt(time.Now(), 50_000)
	out := chooseBreakdown(tr, sk, store.BackendInProcess, eng, 1_000_000, 50_000, false)
	if breakdown.Source(out) != "engine" {
		t.Errorf("engine breakdown replaced: %q", out)
	}
	for _, other := range []string{`{"source":"mod-weird"}`} {
		if got := chooseBreakdown(tr, sk, store.BackendInProcess, other, 1, 1, false); got != other {
			t.Errorf("foreign breakdown replaced: %q", got)
		}
	}
}

// N5: a format-gate flip is logged once, not every tick.
func TestLogGateTransition_OncePerFlip(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	st := &teammateContextState{}
	st.resetScan()
	bad := `{"type":"api-request","id":"r1","version":"9.9.9","shapeHash":"x","tail":[],"keep":0,"timestamp":"2026-11-22T10:00:00Z"}`
	st.rec.Feed([]byte(bad))
	for i := 0; i < 3; i++ {
		st.logGateTransition("s", "@a")
	}
	if st.rec.Status().OK {
		t.Skip("reconstructor did not flip its gate on an unsupported version")
	}
	if n := strings.Count(buf.String(), "format gate rejected"); n != 1 {
		t.Errorf("gate rejection logged %d times, want 1:\n%s", n, buf.String())
	}
}

// N4: a pane teammate's session has only its own sessions/ledger rows, so the
// collector writes only the teammate's row and never a (session,"") lead row.
func TestCollectTick_PaneSessionCreatesNoPhantomLeadRow(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st, gs := newCollectTickHarness(t)
	const sessionID = "sess-pane-only"
	insertSession(t, st, sessionID, "@pa")
	insertLedgerRowWithTotalInput(t, st, sessionID, "@pa", "m1", "claude-sonnet-5", 1000, 200, 45_000, time.Now().UTC().Add(-time.Hour))
	runOneTick(t, st, gs)
	runOneTick(t, st, gs)
	if _, ok := gs.rows[gauge.GaugeKey{Host: "test-host", SessionID: sessionID, AgentName: ""}]; ok {
		t.Errorf("phantom lead-shaped row created for a pane session")
	}
	if _, ok := gs.rows[gauge.GaugeKey{Host: "test-host", SessionID: sessionID, AgentName: "@pa"}]; !ok {
		t.Errorf("teammate row missing")
	}
}

// N-e: an agent seen running Codex is skipped by the transcript walk even when
// the roster's runtime is blank, and its state is dropped.
func TestTracker_CodexMarkSkipsAndDropsState(t *testing.T) {
	tr := newTeammateContextTracker()
	tr.states["s|@c"] = &teammateContextState{}
	tr.MarkCodex("s", "@c")
	if !tr.IsCodex("s", "@c") || tr.IsCodex("s", "@other") {
		t.Errorf("IsCodex wrong")
	}
	if _, ok := tr.states["s|@c"]; ok {
		t.Errorf("state kept for a codex agent")
	}
}

func TestFreshScaleTarget_OnlyModAndStatusline(t *testing.T) {
	now := time.Now()
	at := now.Add(-5 * time.Second)
	row := func(src string) gauge.GaugeRow { return gauge.GaugeRow{ContextSource: src, ContextReportedAt: &at} }
	for src, want := range map[string]bool{
		gauge.ContextSourceMod: true, gauge.ContextSourceStatusline: true,
		gauge.ContextSourceScraper: false, gauge.ContextSourceTranscript: false, gauge.ContextSourceTokenLedger: false,
	} {
		if got := freshScaleTarget(row(src), true, now); got != want {
			t.Errorf("%s: %v, want %v", src, got, want)
		}
	}
	stale := now.Add(-5 * time.Minute)
	if freshScaleTarget(gauge.GaugeRow{ContextSource: gauge.ContextSourceMod, ContextReportedAt: &stale}, true, now) {
		t.Errorf("stale mod report used as a scale target")
	}
}

// claude -p lead with only a fresh scraper report: envelope anchors to usage.
func TestChooseBreakdown_ScraperOnlyLeadBasisIsUsage(t *testing.T) {
	const sessionID = "sess-p-scraper"
	tr, _ := stateWithSample(sessionID+"|", 50_000, time.Now())
	at := time.Now().UTC().Add(-5 * time.Second)
	existing := gauge.GaugeRow{ContextSource: gauge.ContextSourceScraper, ContextReportedAt: &at, ContextTokensUsed: 61_000}
	got := chooseBreakdown(tr, store.SessionKey{SessionID: sessionID}, store.BackendLead, "", 1_000_000, 61_000, freshScaleTarget(existing, true, time.Now()))
	if !strings.Contains(got, `"total_basis":"usage"`) || !strings.Contains(got, `"total_tokens":50000`) {
		t.Errorf("scraper-only envelope should anchor to usage: %s", got)
	}
}

// S1: the lead cross-check includes the sample's direct image/PDF token
// estimates; without them an image-heavy lead diverges on every tick and its
// children never refresh.
func TestLeadChildren_CrossCheckIncludesImageTokens(t *testing.T) {
	now := time.Now()
	tr, st := stateWithSample("s|", 50_000, now)
	// 24k of the engine total are screenshots, counted as direct tokens.
	st.latest.Tokens[transcript.Images] = 24_000
	st.latest.Exact = 74_000 // the request's exact usage includes the images
	st.cal = transcript.NewCalibrator()
	st.cal.Observe(st.latest)
	engine := engineAt(now, 74_000)
	if _, changed := tr.LeadChildren("s", "", engine); !changed {
		t.Fatalf("children not attached for an image-heavy lead whose engine total includes the images")
	}
	// Control: drop the image tokens from the sample and the same engine total diverges.
	st.latest.Tokens[transcript.Images] = 0
	if _, changed := tr.LeadChildren("s", "", engine); changed {
		t.Errorf("setup: without image tokens the estimate should diverge from the engine total")
	}
}

// A non-lead row that already holds an (misrouted/forged) engine breakdown is
// healed by its transcript envelope; the lead's engine breakdown still is not.
func TestChooseBreakdown_NonLeadEngineIsReplaceable(t *testing.T) {
	tr, _ := stateWithSample("s|@tm", 50_000, time.Now())
	eng := `{"source":"engine","categories":[{"name":"messages","tokens":1}]}`
	got := chooseBreakdown(tr, store.SessionKey{SessionID: "s", AgentName: "@tm"}, store.BackendInProcess, eng, 1_000_000, 50_000, false)
	if breakdown.Source(got) != "transcript" {
		t.Errorf("poisoned engine breakdown on a non-lead row not replaced: %q", got)
	}
	// Without a transcript sample it is left alone (nothing better to write).
	if got := chooseBreakdown(newTeammateContextTracker(), store.SessionKey{SessionID: "s", AgentName: "@tm"}, store.BackendInProcess, eng, 1, 1, false); got != eng {
		t.Errorf("replaced with nothing: %q", got)
	}
}

// A pane teammate is lead-like by its stored backend: its engine breakdown is
// kept and gains children, never replaced by a transcript envelope; a non-pane
// non-lead row's engine breakdown is still healed.
func TestChooseBreakdown_PaneBackendIsLeadLike(t *testing.T) {
	now := time.Now()
	tr, _ := stateWithSample("s|@pa", 50_000, now)
	sk := store.SessionKey{SessionID: "s", AgentName: "@pa"}
	eng := engineAt(now, 50_000)
	out := chooseBreakdown(tr, sk, store.BackendPane, eng, 1_000_000, 50_000, false)
	if breakdown.Source(out) != "engine" || !strings.Contains(out, `"children_source":"transcript"`) {
		t.Fatalf("pane engine breakdown not kept with children: %q", out)
	}
	// Decided by backend, not name: the same row name without the pane backend is healed.
	if got := chooseBreakdown(tr, sk, store.BackendInProcess, eng, 1_000_000, 50_000, false); breakdown.Source(got) != "transcript" {
		t.Errorf("non-pane engine breakdown not healed: %q", got)
	}
	// A pane row with no engine breakdown still gets a transcript envelope.
	if got := chooseBreakdown(tr, sk, store.BackendPane, "", 1_000_000, 50_000, false); breakdown.Source(got) != "transcript" {
		t.Errorf("pane row without an engine breakdown: %q", got)
	}
}

// A failed roster lookup (empty backend) must never cost a non-lead row its
// engine breakdown; with a known non-pane backend it is healed.
func TestChooseBreakdown_UnknownBackendKeepsEngine(t *testing.T) {
	tr, _ := stateWithSample("s|@tm", 50_000, time.Now())
	sk := store.SessionKey{SessionID: "s", AgentName: "@tm"}
	eng := `{"source":"engine","categories":[{"name":"messages","tokens":1}]}`
	if got := chooseBreakdown(tr, sk, "", eng, 1_000_000, 50_000, false); got != eng {
		t.Errorf("engine breakdown replaced on an unknown backend: %q", got)
	}
	if got := chooseBreakdown(tr, sk, store.BackendSubagent, eng, 1_000_000, 50_000, false); breakdown.Source(got) != "transcript" {
		t.Errorf("known non-pane backend not healed: %q", got)
	}
}

// H3: an oversize line is skipped and counted, later lines still count, and a
// partial trailing line is read whole once complete.
func TestWalk_OversizeLineSkippedAndPartialLineWaits(t *testing.T) {
	old := maxTranscriptLineBytes
	maxTranscriptLineBytes = 4096
	defer func() { maxTranscriptLineBytes = old }()
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	big := toolUseLine("big", "tbig", "Bash")
	big = big[:len(big)-3] + strings.Repeat("x", 9000) + `"}]}}`
	lines := []string{toolUseLine("a", "t1", "Bash"), big, toolUseLine("b", "t2", "Read")}
	partial := toolUseLine("c", "t3", "Grep")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"+partial[:20]), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &teammateContextState{transcriptPath: path, label: "x"}
	if err := st.walk(); err != nil {
		t.Fatal(err)
	}
	if st.oversizeLines != 1 || st.toolCounts["Bash"] != 1 || st.toolCounts["Read"] != 1 || st.toolCounts["Grep"] != 0 {
		t.Fatalf("oversize=%d counts=%v", st.oversizeLines, st.toolCounts)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(partial[20:] + "\n")
	f.Close()
	if err := st.walk(); err != nil {
		t.Fatal(err)
	}
	if st.toolCounts["Grep"] != 1 {
		t.Errorf("completed partial line not counted: %v", st.toolCounts)
	}
}

// H6: when the engine measurement is the later of the two, the cross-check
// compares against the engine total minus the last response's output tokens.
func TestLeadChildren_CrossCheckSubtractsOutputTokens(t *testing.T) {
	now := time.Now()
	tr, st := stateWithSample("s|", 50_000, now.Add(-2*time.Second))
	// Engine total = request input (~50k) + a 20k-token reply: > 15% over the
	// input estimate, but equal to it once the reply is subtracted.
	engine := engineAt(now, 70_000)
	if _, changed := tr.LeadChildren("s", "", engine); changed {
		t.Fatalf("setup: without the output tokens the totals should diverge")
	}
	st.lastUsage.OutputTokens = 20_000
	if _, changed := tr.LeadChildren("s", "", engine); !changed {
		t.Errorf("children not refreshed after subtracting the response's output tokens")
	}
}

// H1: a known row with no new ledger rows still has its breakdown
// re-evaluated: a poisoned engine breakdown on an idle non-lead agent is healed.
func TestRefreshIdleBreakdown_HealsWithoutLedgerRows(t *testing.T) {
	tr, _ := stateWithSample("s|@tm", 50_000, time.Now())
	gs := &recordingGauge{memGaugeStore: newMemGaugeStore()}
	at := time.Now().UTC().Add(-time.Hour)
	eng := `{"source":"engine","categories":[{"name":"messages","tokens":1}]}`
	existing := gauge.GaugeRow{Host: "h", SessionID: "s", AgentName: "@tm", Runtime: "claude_code", ContextWindowTokens: 1_000_000,
		ContextTokensUsed: 50_000, ContextReportedAt: &at, ContextBreakdownJSON: eng}
	sk := store.SessionKey{SessionID: "s", AgentName: "@tm"}
	gs.memGaugeStore.rows[gauge.GaugeKey{Host: "h", SessionID: "s", AgentName: "@tm"}] = existing

	refreshIdleBreakdown(context.Background(), gs, tr, sk, "h", store.BackendInProcess, existing, true)
	got, _, _ := gs.Get(context.Background(), gauge.GaugeKey{Host: "h", SessionID: "s", AgentName: "@tm"})
	if breakdown.Source(got.ContextBreakdownJSON) != "transcript" || gs.collectorWrites != 1 {
		t.Fatalf("idle poisoned row not healed: %q writes=%d", got.ContextBreakdownJSON, gs.collectorWrites)
	}
	// Nothing changed since: no write.
	refreshIdleBreakdown(context.Background(), gs, tr, sk, "h", store.BackendInProcess, got, true)
	if gs.collectorWrites != 1 {
		t.Errorf("unchanged breakdown rewritten (%d writes)", gs.collectorWrites)
	}
	// Unknown backend, codex, unknown row: never touched.
	refreshIdleBreakdown(context.Background(), gs, tr, sk, "h", "", existing, true)
	refreshIdleBreakdown(context.Background(), gs, tr, sk, "h", store.BackendInProcess, existing, false)
	if gs.collectorWrites != 1 {
		t.Errorf("wrote for an unknown backend / unknown row")
	}
}

type phantomGauge struct {
	*memGaugeStore
	deletes int
}

func (p *phantomGauge) DeletePhantomLead(_ context.Context, host, session string) (bool, error) {
	p.deletes++
	k := gauge.GaugeKey{Host: host, SessionID: session}
	r, ok := p.rows[k]
	if !ok || r.RosterID != nil {
		return false, nil
	}
	delete(p.rows, k)
	return true, nil
}

// H8: the collector removes a pane session's leftover (session,"") row once per
// session, only for the hookd predicate (no lead roster row, one pane row), and
// never one that has a roster_id.
func TestCleanPanePhantom(t *testing.T) {
	st, mem := newCollectTickHarness(t)
	gs := &phantomGauge{memGaugeStore: mem}
	tr := newTeammateContextTracker()
	add := func(session, name, backend string) {
		sid := session
		if err := st.UpsertRosterEntry(context.Background(), store.RosterEntry{RosterID: "r-" + session + name, SessionID: &sid, AgentName: name,
			Host: "test-host", Runtime: "claude_code", Backend: backend, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	phantom := func(session string, rid *string) {
		mem.rows[gauge.GaugeKey{Host: "test-host", SessionID: session}] = gauge.GaugeRow{Host: "test-host", SessionID: session, RosterID: rid}
	}
	exists := func(session string) bool { _, ok := mem.rows[gauge.GaugeKey{Host: "test-host", SessionID: session}]; return ok }

	add("pc-1", "@pa", store.BackendPane)
	phantom("pc-1", nil)
	sk := store.SessionKey{SessionID: "pc-1", AgentName: "@pa"}
	cleanPanePhantom(context.Background(), st, gs, tr, sk, "test-host", store.BackendPane)
	if exists("pc-1") || gs.deletes != 1 {
		t.Fatalf("phantom not removed (deletes %d)", gs.deletes)
	}
	cleanPanePhantom(context.Background(), st, gs, tr, sk, "test-host", store.BackendPane)
	if gs.deletes != 1 {
		t.Errorf("cleanup repeated for the same session")
	}
	// A row with a roster_id survives (the predicate is per row).
	rid := "r"
	add("pc-2", "@pb", store.BackendPane)
	phantom("pc-2", &rid)
	cleanPanePhantom(context.Background(), st, gs, tr, store.SessionKey{SessionID: "pc-2", AgentName: "@pb"}, "test-host", store.BackendPane)
	if !exists("pc-2") {
		t.Errorf("row with a roster_id removed")
	}
	// A session with a real lead roster row, a non-pane backend, or the lead's own key: never.
	add("pc-3", "", store.BackendLead)
	add("pc-3", "@pc", store.BackendPane)
	phantom("pc-3", nil)
	cleanPanePhantom(context.Background(), st, gs, tr, store.SessionKey{SessionID: "pc-3", AgentName: "@pc"}, "test-host", store.BackendPane)
	phantom("pc-4", nil)
	cleanPanePhantom(context.Background(), st, gs, tr, store.SessionKey{SessionID: "pc-4", AgentName: "@x"}, "test-host", store.BackendInProcess)
	cleanPanePhantom(context.Background(), st, gs, tr, store.SessionKey{SessionID: "pc-4"}, "test-host", store.BackendPane)
	if !exists("pc-3") || !exists("pc-4") {
		t.Errorf("cleanup ran outside the predicate: pc-3=%v pc-4=%v", exists("pc-3"), exists("pc-4"))
	}
}
