package main

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/bmjdotnet/teamster/internal/display"
)

func TestCtxGradientAnchorsExact(t *testing.T) {
	for _, a := range ctxGradientAnchors {
		if got := ctxGradientRGB(a.pos); got != a.rgb {
			t.Errorf("ctxGradientRGB(%v) = %v, want anchor %v", a.pos, got, a.rgb)
		}
	}
	if got := ctxGradientRGB(-0.5); got != ctxGradientAnchors[0].rgb {
		t.Errorf("below-range fill = %v, want first anchor", got)
	}
	if got := ctxGradientRGB(1.5); got != errorRGB {
		t.Errorf("above-range fill = %v, want red", got)
	}
}

func TestCtxGradientShiftsGreenToRed(t *testing.T) {
	low := ctxGradientRGB(0.05)
	high := ctxGradientRGB(0.95)
	if !(low[1] > low[0]) {
		t.Errorf("low fill %v should read green (G > R)", low)
	}
	if !(high[0] > high[1]) {
		t.Errorf("high fill %v should read red (R > G)", high)
	}
}

func TestFleetCtxBarFillAndUnreliable(t *testing.T) {
	if got := display.StripANSI(fleetCtxBar(1.5, dimNone)); !strings.Contains(got, "--") {
		t.Errorf("fill > 1.0 should render the dim -- placeholder, got %q", got)
	}
	full := display.StripANSI(fleetCtxBar(1.0, dimNone))
	if strings.Count(full, "█") != fleetCtxBarCells {
		t.Errorf("full bar = %q, want %d filled cells", full, fleetCtxBarCells)
	}
	empty := display.StripANSI(fleetCtxBar(0, dimNone))
	if strings.Count(empty, "░") != fleetCtxBarCells {
		t.Errorf("empty bar = %q, want %d empty cells", empty, fleetCtxBarCells)
	}
	half := display.StripANSI(fleetCtxBar(0.5, dimNone))
	if strings.Count(half, "█") != fleetCtxBarCells/2 {
		t.Errorf("half bar = %q, want %d filled cells", half, fleetCtxBarCells/2)
	}
}

func TestFleetModelAbbrev(t *testing.T) {
	cases := map[string]string{
		"claude-opus-4-6":     "opus-4-6",
		"claude-opus-4-6[1m]": "opus-4-6",
		"claude-sonnet-5":     "sonnet-5",
		"claude-haiku-4-5":    "haiku-4-5", // fits in full at fleetModelW (16) — was cutting to "haiku-4-" at the old width 8
		"claude-fable-5":      "fable-5",
		"":                    "--",
		"gpt-6.2-astra":       "astra-6.2",
		"gpt-6.1-terra":       "terra-6.1",
		"gpt-6.2-sol":         "sol-6.2",
		"gpt-5.1-codex":       "codex-5.1",
		"gpt-6.2-astra[1m]":   "astra-6.2",
		"gpt-5.1":             "gpt-5.1",          // no name field: passes through
		"codex-auto-review":   "codex-auto-revie", // sentinel: passes through, hard-truncated
		"gpt-5.1-codex-max":   "codex-max-5.1",    // fits whole at fleetModelW (16)
		"gpt-5.1-codex-mini":  "codex-mini-5.1",
		"gpt-5-mini":          "mini-5",
	}
	for in, want := range cases {
		if got := fleetModelAbbrev(in); got != want {
			t.Errorf("fleetModelAbbrev(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestFleetModelAbbrevNeverSplitsVersionNumber pins the truncation
// backoff itself (operator report: "haiku-4-5" cutting to "haiku-4-" —
// fleetModelW's widening to 9 already fixes every current model name, but
// this guards any future longer one): a hard cut that would land on a
// bare trailing "-" or split a multi-digit number in half backs off to
// the last "-" boundary instead of showing a half-finished version field.
func TestFleetModelAbbrevNeverSplitsVersionNumber(t *testing.T) {
	if got := fleetModelAbbrev("xxxxxxxxxxxxxxx-123-456"); got != "xxxxxxxxxxxxxxx" {
		t.Errorf("fleetModelAbbrev(%q) = %q, want %q (digit-split backoff)", "xxxxxxxxxxxxxxx-123-456", got, "xxxxxxxxxxxxxxx")
	}
	if got := fleetModelAbbrev("gpt-6.12-longname"); got != "longname-6.12" {
		t.Errorf("fleetModelAbbrev(gpt-6.12-longname) = %q", got)
	}
	if got := fleetModelAbbrev("xxxxxxxxx-12-34-5"); got != "xxxxxxxxx-12-34" {
		t.Errorf("fleetModelAbbrev(%q) = %q, want %q (trailing-dash backoff)", "xxxxxxxxx-12-34-5", got, "xxxxxxxxx-12-34")
	}
}

func TestFleetCursorReconcile(t *testing.T) {
	var a fleetModel
	rows := []fleetRow{
		{agent: Agent{SessionID: "s1", AgentName: "echo"}},
		{agent: Agent{SessionID: "s1", AgentName: "tonka"}},
	}
	a.setCursor(rows, 1)
	// Rows reorder: cursor should follow tonka to index 0.
	reordered := []fleetRow{rows[1], rows[0]}
	if got := a.reconcile(reordered); got != 0 {
		t.Errorf("reconcile after reorder = %d, want 0", got)
	}
	// Cursor row vanishes entirely: falls back to the stored index, clamped.
	if got := a.reconcile([]fleetRow{rows[0]}); got != 0 {
		t.Errorf("reconcile after removal = %d, want 0 (clamped)", got)
	}
}

// TestHandleKeyDispatchesToFleetView is the regression for ctop's single-view
// simplification: handleKey no longer switches between views (there's only
// ever fleetView) — it forwards any key it doesn't itself claim (quit, help)
// straight to fleetView's own Update.
func TestHandleKeyDispatchesToFleetView(t *testing.T) {
	m := model{}
	tm, _ := m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	got := tm.(model)
	if !got.fleet.flat {
		t.Fatal("'t' should reach fleetView.Update and toggle fleet.flat")
	}
	v := fleetView{m: &got}
	if v.Title() != "fleet" {
		t.Fatalf("Title() = %q, want fleet", v.Title())
	}
}

func TestFleetViewRendersRows(t *testing.T) {
	m := model{width: 120, height: 20, colorize: true}
	agoTs := strPtr(time.Now().Add(-2 * time.Minute).Format(time.RFC3339))
	m.agents.setRows([]Agent{
		{SessionID: "s1", AgentName: "", TeamName: "medic", Liveness: "live", Model: "claude-opus-4-6", ContextFillPct: 0.42, SessionCostUSD: 12.3, TokensInTotal: 39000, TokensOutTotal: 40000, CurrentFocus: "ship view 4", LastActivityTs: agoTs},
		{SessionID: "s1", AgentName: "echo", Liveness: "live", Model: "claude-sonnet-5", ContextFillPct: 0.11, SessionCostUSD: 0, TokensInTotal: 13000, TokensOutTotal: 17000, LastActivityTs: agoTs},
	})
	v := fleetView{m: &m}
	out := display.StripANSI(v.View(120, 18))

	for _, want := range []string{"@echo", "sonnet-5", "opus-4-6", "TOTAL", "AGENT", "CTX", "AGE", "ACTIVITY", "Agents:", "2 agents", "42%", "11%", "2m"} {
		if !strings.Contains(out, want) {
			t.Errorf("fleet view output missing %q\n%s", want, out)
		}
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 18 {
		t.Errorf("fleet view rendered %d lines, want 18", len(lines))
	}
	for i, l := range lines {
		if w := len([]rune(l)); w != 120 {
			t.Errorf("line %d width = %d, want 120: %q", i, w, l)
		}
	}
}

// TestFleetViewColumnOrderAndEconomicsAlignment is the regression for the
// operator-specified reorder: dots lead, AGE sits before ACTIVITY text, PRJ
// is gone, and — the tricky part — the CTX/economics block on ACTIVITY's
// right must land at the SAME column across rows despite ACTIVITY being a
// ragged variable-width field in the middle of the row now (mirrors the
// AGENT view's own AGE-column right-anchor fix; see rightAnchorTrailing).
func TestFleetViewColumnOrderAndEconomicsAlignment(t *testing.T) {
	m := model{width: 160, height: 20, colorize: true}
	ts := strPtr(time.Now().Add(-2 * time.Minute).Format(time.RFC3339))
	m.agents.setRows([]Agent{
		{SessionID: "s1", AgentName: "short", Liveness: "live", Model: "claude-sonnet-5", ContextFillPct: 0.42, LastActivityDisplay: "idle", LastActivityTs: ts},
		{SessionID: "s1", AgentName: "long", Liveness: "live", Model: "claude-sonnet-5", ContextFillPct: 0.11, LastActivityDisplay: "a much longer activity description here", LastActivityTs: ts},
	})
	v := fleetView{m: &m}
	out := display.StripANSI(v.View(160, 18))
	lines := strings.Split(out, "\n")
	if len(lines) < 4 {
		t.Fatalf("fleet view output too short: %q", out)
	}

	header := lines[1]
	if strings.Contains(header, "PRJ") {
		t.Errorf("header %q, want no PRJ column (dropped)", header)
	}
	ageIdx := strings.Index(header, "AGE")
	activityIdx := strings.Index(header, "ACTIVITY")
	if ageIdx == -1 || activityIdx == -1 {
		t.Fatalf("header %q missing AGE or ACTIVITY", header)
	}
	if ageIdx >= activityIdx {
		t.Errorf("header %q, want AGE before ACTIVITY", header)
	}

	// lines[2] is the session's v2 team-header row; agents start at 3.
	rowShort, rowLong := lines[3], lines[4]
	if !strings.Contains(rowShort, "idle") {
		t.Fatalf("rowShort %q missing activity text", rowShort)
	}
	if !strings.Contains(rowLong, "a much longer activity description here") {
		t.Fatalf("rowLong %q missing activity text", rowLong)
	}
	if strings.Contains(rowShort, "--") || strings.Contains(rowLong, "--") {
		t.Errorf("rows contain %q, want no PRJ placeholder (dropped)", "--")
	}

	// runeIndex, not strings.Index: rowShort's cursor marker "▸" is a
	// multi-byte UTF-8 rune (rowLong's cursor-less leading cell is a plain
	// 1-byte space), so a byte offset comparison between the two rows would
	// be off by the marker's extra bytes even when the two rows are
	// genuinely aligned on a visible-column basis.
	ctxIdxShort := runeIndex(rowShort, "42%")
	ctxIdxLong := runeIndex(rowLong, "11%")
	if ctxIdxShort == -1 || ctxIdxLong == -1 {
		t.Fatalf("missing CTX value: rowShort=%q rowLong=%q", rowShort, rowLong)
	}
	if ctxIdxShort != ctxIdxLong {
		t.Errorf("CTX column not aligned: short-activity row has it at column %d, long-activity row at column %d (want equal — ACTIVITY is a fixed-width budgeted column, see fleetLayoutFor)", ctxIdxShort, ctxIdxLong)
	}
}

// TestFleetLayoutForBudgetIsExact is the regression for the column-width
// management rework (replacing rightAnchorTrailing): every width from
// fleetLayoutFor must sum EXACTLY back to the panel width — totalFixed +
// activityW == width — for every column to land at a real, predictable
// screen position rather than an anchored-from-the-right approximation.
func TestFleetLayoutForBudgetIsExact(t *testing.T) {
	for _, w := range []int{220, 160, 100, 90, 85, 81, 80, 79, 70, 65} {
		cs := fleetColumnsForWidth(w)
		_, layout := fleetLayoutFor(w, 8, cs)
		if got := layout.totalFixed + layout.activityW; got != w {
			t.Errorf("fleetLayoutFor(%d): totalFixed(%d)+activityW(%d) = %d, want %d", w, layout.totalFixed, layout.activityW, got, w)
		}
	}
}

// TestFleetLayoutForSqueezesBarBeforeActivityGoesTooNarrow covers the
// squeeze priority: fleetColumnsForWidth alone would keep the CTX bar at
// width 85 (its own w>=80 threshold), but that leaves only 10 cells for
// ACTIVITY — below fleetMinActivityW — so fleetLayoutFor must drop the bar
// itself to free up room, rather than rendering an almost-unreadable
// activity column just because the bar's own threshold was technically met.
func TestFleetLayoutForSqueezesBarBeforeActivityGoesTooNarrow(t *testing.T) {
	cs := fleetColumnsForWidth(85)
	if !cs.bar {
		t.Fatal("fleetColumnsForWidth(85).bar = false, want true (precondition: bar's own threshold is met here)")
	}
	got, layout := fleetLayoutFor(85, 8, cs)
	if got.bar {
		t.Error("fleetLayoutFor(85) kept the bar, want it dropped (activityW would be below fleetMinActivityW otherwise)")
	}
	if layout.activityW < fleetMinActivityW {
		t.Errorf("activityW = %d, want >= %d after the bar-drop squeeze", layout.activityW, fleetMinActivityW)
	}
}

// TestFleetLayoutForClampsAtZeroForPathologicallyNarrowWidth ensures a
// terminal too narrow for even the fixed columns degrades to activityW=0
// rather than going negative (which would panic strings.Repeat elsewhere).
func TestFleetLayoutForClampsAtZeroForPathologicallyNarrowWidth(t *testing.T) {
	cs := fleetColumnsForWidth(10)
	_, layout := fleetLayoutFor(10, 8, cs)
	if layout.activityW != 0 {
		t.Errorf("activityW = %d, want 0 (clamped, fixed columns alone already exceed width 10)", layout.activityW)
	}
}

// TestFleetRenderAgentRowTruncatesOverlongActivityWithEllipsis covers the
// truncate-to-budget behavior itself (not just the layout math): an
// ACTIVITY string longer than its budget must be cut down to exactly that
// width, ellipsis included (padTrunc/display.TruncateLine's convention),
// not silently overflow into the economics block.
func TestFleetRenderAgentRowTruncatesOverlongActivityWithEllipsis(t *testing.T) {
	m := model{width: 60, colorize: true}
	row := Agent{SessionID: "s1", AgentName: "a", Liveness: "live", Model: "claude-sonnet-5", LastActivityDisplay: strings.Repeat("x", 200)}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(60)
	cs, layout := fleetLayoutFor(60, 8, cs)
	out := display.StripANSI(v.renderAgentRow(fleetRow{agent: row}, false, cs, layout, 60))
	if w := len([]rune(out)); w != 60 {
		t.Errorf("row width = %d, want exactly 60", w)
	}
	if !strings.Contains(out, "…") {
		t.Errorf("row = %q, want an ellipsis marking the truncated activity text", out)
	}
}

// runeIndex returns sub's index within s in RUNES, not bytes (unlike
// strings.Index) — needed when comparing horizontal column positions across
// lines that may contain multi-byte glyphs (dots, bars) at different counts.
func runeIndex(s, sub string) int {
	byteIdx := strings.Index(s, sub)
	if byteIdx == -1 {
		return -1
	}
	return len([]rune(s[:byteIdx]))
}

// fleetDotStripper removes the activity dot (and its trailing space) so
// assertions can pin the tree connector abutting the @name.
var fleetDotStripper = strings.NewReplacer("◉ ", "", "○ ", "")

func TestFleetRenderAgentRowActivityDotBeforeName(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	cs, layout := fleetLayoutFor(160, 8, cs)
	row := Agent{SessionID: "s1", AgentName: "a", Liveness: "live", Runtime: "claude_code", PressureLevel: "ok", Model: "gpt-6.2-astra"}
	out := display.StripANSI(v.renderAgentRow(fleetRow{agent: row, prefix: "├─"}, false, cs, layout, 160))
	r := []rune(out)
	if string(r[1]) != "a" {
		t.Errorf("column 1 = %q, want the model's first rune (no runtime glyph column): %q", string(r[1]), out)
	}
	if !strings.Contains(out, "├─◉ @a") && !strings.Contains(out, "├─○ @a") {
		t.Errorf("activity dot not between connector and @name: %q", out)
	}
	if strings.Index(out, "astra-6.2") > strings.Index(out, "@a") {
		t.Errorf("model should precede the agent cell: %q", out)
	}
}

// TestFleetRenderAgentRowHasNoRuntimeColumn: the runtime glyph column is
// gone from agent rows (it lives on the session header row only), so the
// model leads right after the cursor marker for every runtime.
func TestFleetRenderAgentRowHasNoRuntimeColumn(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	cs, layout := fleetLayoutFor(160, 8, cs)
	for _, runtime := range []string{"claude_code", "codex", "", "gemini"} {
		row := Agent{SessionID: "s1", AgentName: "a", Liveness: "live", Runtime: runtime, PressureLevel: "ok", Model: "gpt-6.2-astra"}
		out := display.StripANSI(v.renderAgentRow(fleetRow{agent: row}, false, cs, layout, 160))
		if !strings.HasPrefix(out, " astra-6.2") {
			t.Errorf("runtime %q: row should start with the model: %q", runtime, out)
		}
		for _, g := range []string{claudeGlyph, codexGlyph, unknownGlyph} {
			if strings.Contains(out, g) {
				t.Errorf("runtime %q: row still carries runtime glyph %q: %q", runtime, g, out)
			}
		}
		if lipgloss.Width(out) > 160 {
			t.Errorf("runtime %q: row width %d > 160", runtime, lipgloss.Width(out))
		}
	}
}

// TestFleetRenderAgentRowColorSaltedBySession is the regression for GitHub
// #16: the Fleet view's agent-name color must match feed's convention
// (internal/render.FormatLine, EntityColor(agent, session)) — salted by
// session ID — rather than hashing the bare name. Before the fix, ctop
// passed an empty salt, so the same @name colored identically across every
// session instead of matching feed's per-session color.
func TestFleetRenderAgentRowColorSaltedBySession(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	cs, layout := fleetLayoutFor(160, 8, cs)

	rowA := Agent{SessionID: "session-a", AgentName: "@scout", Liveness: "live", PressureLevel: "ok"}
	rowB := Agent{SessionID: "session-b", AgentName: "@scout", Liveness: "live", PressureLevel: "ok"}

	outA := v.renderAgentRow(fleetRow{agent: rowA}, false, cs, layout, 160)
	outB := v.renderAgentRow(fleetRow{agent: rowB}, false, cs, layout, 160)

	wantA := display.EntityColor("@scout", "session-a")
	wantB := display.EntityColor("@scout", "session-b")
	if !strings.Contains(outA, display.RGB(wantA[0], wantA[1], wantA[2])) {
		t.Errorf("renderAgentRow(session-a) missing feed-matching color %v for @scout", wantA)
	}
	if !strings.Contains(outB, display.RGB(wantB[0], wantB[1], wantB[2])) {
		t.Errorf("renderAgentRow(session-b) missing feed-matching color %v for @scout", wantB)
	}
	if wantA == wantB {
		t.Fatal("test fixture invalid: session-a and session-b must hash @scout to different colors")
	}
}

// TestFleetRenderAgentRowLeadColorMatchesNormalizedName is the regression
// for the lead-row half of GitHub #16: a lead's Agent.AgentName is "", but
// feed's FormatLine normalizes it to "@lead" before hashing
// (internal/render/render.go). renderAgentRow must hash the same
// normalized "@lead" string (via fleetRowName), not the raw empty
// AgentName, or the lead's row color still wouldn't match feed.
func TestFleetRenderAgentRowLeadColorMatchesNormalizedName(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	cs, layout := fleetLayoutFor(160, 8, cs)

	lead := Agent{SessionID: "session-a", AgentName: "", Liveness: "live", PressureLevel: "ok"}
	out := v.renderAgentRow(fleetRow{agent: lead}, false, cs, layout, 160)

	want := display.EntityColor("@lead", "session-a")
	if !strings.Contains(out, display.RGB(want[0], want[1], want[2])) {
		t.Errorf("renderAgentRow(lead) missing feed-matching color %v for normalized \"@lead\"", want)
	}
	if got := display.EntityColor("", "session-a"); strings.Contains(out, display.RGB(got[0], got[1], got[2])) && got != want {
		t.Errorf("renderAgentRow(lead) used raw empty AgentName hash %v instead of normalized \"@lead\" hash %v", got, want)
	}
}

// TestFleetCostCellBoldForLeadOnly covers the lead-vs-teammate cost weight
// distinction directly. Uses display.RGB/display.BOLD (raw ANSI, always
// emitted) rather than lipgloss.NewStyle()'s GetBold()-style comparison —
// unlike lipgloss, which silently no-ops styling outside a real TTY (as
// under go test — see several other tests' comments on the same quirk),
// fleetCostCell's raw escapes are always present, so a direct substring
// check is reliable here.
func TestFleetCostCellBoldForLeadOnly(t *testing.T) {
	leadCell := fleetCostCell(12.34, 0, true, dimNone)
	teammateCell := fleetCostCell(12.34, 12.34, false, dimNone)
	if !strings.Contains(leadCell, display.BOLD) {
		t.Errorf("lead cost cell = %q, want it to contain the bold escape %q", leadCell, display.BOLD)
	}
	if strings.Contains(teammateCell, display.BOLD) {
		t.Errorf("teammate cost cell = %q, want no bold escape", teammateCell)
	}
	if got, want := display.StripANSI(leadCell), display.StripANSI(teammateCell); got != want {
		t.Errorf("stripped content differs: lead=%q teammate=%q, want identical visible text", got, want)
	}
}

// TestFleetRenderAgentRowCostNeverBold: under v2 the bold cost weight
// belongs to the TEAM HEADER's authoritative total (per-agent cost since
// 039f718) — every member row, the lead included, renders normal weight
// (operator decision 2026-07-13). The header side of this rule is covered
// by TestFleetTeamHeaderTotalsBoldAndAligned.
func TestFleetRenderAgentRowCostNeverBold(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	cs, layout := fleetLayoutFor(160, 8, cs)

	for _, r := range []Agent{
		{SessionID: "s1", AgentName: "", Liveness: "live", SessionCostUSD: 12.34},
		{SessionID: "s1", AgentName: "echo", Liveness: "live", SessionCostUSD: 12.34},
	} {
		out := v.renderAgentRow(fleetRow{agent: r}, false, cs, layout, 160)
		if strings.Contains(out, display.BOLD) {
			t.Errorf("member row (name=%q) = %q, want no bold escape anywhere", r.AgentName, out)
		}
	}
}

// --- spawn-tree hierarchy (fleetTreeRows) ---

// treeAgent builds a hierarchy-test fixture row.
func treeAgent(name, rosterID, parentRef, relationship string) Agent {
	a := Agent{SessionID: "s1", AgentName: name, Relationship: relationship, Liveness: "live"}
	if rosterID != "" {
		a.RosterID = strPtr(rosterID)
	}
	if parentRef != "" {
		a.ParentRef = strPtr(parentRef)
	}
	return a
}

// names flattens a fleetRow list to "prefix+name" strings for compact
// order+connector assertions.
func names(rows []fleetRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.prefix + r.agent.AgentName + r.suffix
	}
	return out
}

// TestFleetTreeRowsTeammatesOfLeadNest is the current no-regression
// guarantee (operator correction 2026-07-14, superseding the prior
// "stays flat" pin): under the current hookd heuristic (every non-lead is
// "teammate" with parent_ref → the session lead), those teammates now nest
// beneath the lead — dash-less connectors ("├"/"└") since they're durable
// members, not ephemeral spawns — in tree mode, and pick up the "↳lead"
// suffix in flat mode.
func TestFleetTreeRowsTeammatesOfLeadNest(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("ux-design", "U", "L", "teammate"),
	}
	got := names(fleetTreeRows(rows, false))
	want := []string{"", "├collector", "└ux-design"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("flat=false row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}

	gotFlat := names(fleetTreeRows(rows, true))
	wantFlat := []string{"", "collector ↳lead", "ux-design ↳lead"}
	for i := range wantFlat {
		if gotFlat[i] != wantFlat[i] {
			t.Errorf("flat=true row %d = %q, want %q (full: %v)", i, gotFlat[i], wantFlat[i], gotFlat)
		}
	}
}

// TestFleetTreeRowsNestsSpawns covers the core tree: teammates nest under
// the lead with dash-less connectors ├/└, their own subagent spawns nest
// deeper still with dashed connectors ├─/└─ and a │ guide-line tracking
// whether the owning teammate has more siblings below.
func TestFleetTreeRowsNestsSpawns(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("Explore", "E", "C", "subagent"),
		treeAgent("grep-bot", "G", "E", "subagent"),
		treeAgent("doc-scan", "D", "C", "subagent"),
		treeAgent("ux-design", "U", "L", "teammate"),
	}
	got := names(fleetTreeRows(rows, false))
	want := []string{"", "├collector", "│ ├─Explore", "│ │ └─grep-bot", "│ └─doc-scan", "└ux-design"}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestFleetTreeRowsSubagentUnderLeadNests: a lead's own direct Agent-tool
// spawn is still a child, not a teammate — relationship=="subagent" nests
// even when the visible parent is the lead.
func TestFleetTreeRowsSubagentUnderLeadNests(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("Explore", "E", "L", "subagent"),
	}
	got := names(fleetTreeRows(rows, false))
	if got[1] != "└─Explore" {
		t.Errorf("lead's subagent = %q, want nested └─Explore (full: %v)", got[1], got)
	}
}

// TestFleetTreeRowsOrphanPromoted: a subagent whose parent_ref doesn't
// resolve to a visible row is promoted to top level with the ↳ marker,
// after the lead's own (now-nesting) subtree — never dropped.
func TestFleetTreeRowsOrphanPromoted(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("grep-bot", "G", "GONE", "subagent"),
		treeAgent("ux-design", "U", "L", "teammate"),
	}
	got := names(fleetTreeRows(rows, false))
	want := []string{"", "└ux-design", "↳grep-bot"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
	// Flat mode: unresolvable parent keeps the ↳ prefix too (no name to
	// annotate with).
	gotFlat := names(fleetTreeRows(rows, true))
	if gotFlat[1] != "↳grep-bot" {
		t.Errorf("flat orphan = %q, want ↳grep-bot", gotFlat[1])
	}
}

// TestFleetTreeRowsCycleStillRendersAllRows: mutually-referencing
// parent_refs (bad data) must not drop rows or hang — the cycle is broken
// by promoting its first member as an orphan and nesting the rest under it.
func TestFleetTreeRowsCycleStillRendersAllRows(t *testing.T) {
	rows := []Agent{
		treeAgent("a", "A", "B", "subagent"),
		treeAgent("b", "B", "A", "subagent"),
	}
	got := names(fleetTreeRows(rows, false))
	want := []string{"↳a", "└─b"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("cycle rows = %v, want %v", got, want)
	}
}

// TestFleetTreeRowsDepthCapped: a spawn chain deeper than
// fleetMaxTreeDepth renders at the cap — the prefix stops growing — so
// names can't be pushed out of the AGENT column.
func TestFleetTreeRowsDepthCapped(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("d1", "A", "L", "subagent"),
		treeAgent("d2", "B", "A", "subagent"),
		treeAgent("d3", "C", "B", "subagent"),
		treeAgent("d4", "D", "C", "subagent"),
		treeAgent("d5", "E", "D", "subagent"),
	}
	got := fleetTreeRows(rows, false)
	capW := lipgloss.Width(got[3].prefix) // d3 — at the cap (depth 3)
	for _, i := range []int{4, 5} {       // d4, d5 — beyond the cap
		if w := lipgloss.Width(got[i].prefix); w != capW {
			t.Errorf("depth-%d prefix %q width = %d, want capped at %d", i, got[i].prefix, w, capW)
		}
	}
}

// TestFleetTreeRowsFlatModeAnnotatesLineage: flat mode keeps input order
// and swaps indentation for a ↳parent suffix on nested-eligible rows.
func TestFleetTreeRowsFlatModeAnnotatesLineage(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("Explore", "E", "C", "subagent"),
		treeAgent("probe", "P", "L", "subagent"),
	}
	got := names(fleetTreeRows(rows, true))
	want := []string{"", "collector ↳lead", "Explore ↳collector", "probe ↳lead"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("flat row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestFleetAgentColWidthAccountsForPrefixAndCapsAt18: the width calc must
// include the connector prefix (else nested names truncate) and still cap.
func TestFleetAgentColWidthAccountsForPrefixAndCapsAt18(t *testing.T) {
	rows := []fleetRow{
		{agent: Agent{AgentName: "echo"}, prefix: "│ └─"}, // 4 + 5 ("@echo") = 9
	}
	if got := fleetAgentColWidth(rows); got != 9 {
		t.Errorf("fleetAgentColWidth = %d, want 9 (prefix 4 + @echo 5)", got)
	}
	wide := []fleetRow{{agent: Agent{AgentName: "a-very-long-agent-name"}, prefix: "│ └─"}}
	if got := fleetAgentColWidth(wide); got != 18 {
		t.Errorf("fleetAgentColWidth(wide) = %d, want cap 18", got)
	}
}

// TestFleetTKeyTogglesFlatAndCursorFollowsAgent: "t" flips modes and the
// cursor stays on the SAME agent across the reorder (reconcile by key, not
// index).
func TestFleetTKeyTogglesFlatAndCursorFollowsAgent(t *testing.T) {
	m := model{width: 160, height: 20, colorize: true}
	m.agents.setRows([]Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("Explore", "E", "C", "subagent"),
		treeAgent("zeta", "Z", "L", "teammate"),
	})
	v := fleetView{m: &m}

	// Forest order: header, └@lead, ├@collector, │ └─@Explore, └@zeta.
	// Three j's from the header land on Explore.
	v.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	v.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	v.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	treeRows := v.fleetRowsFor()
	if got := treeRows[m.fleet.reconcile(treeRows)].agent.AgentName; got != "Explore" {
		t.Fatalf("cursor before toggle on %q, want Explore", got)
	}

	v.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	if !m.fleet.flat {
		t.Fatal("flat = false after t, want true")
	}
	flatRows := v.fleetRowsFor()
	if got := flatRows[m.fleet.reconcile(flatRows)].agent.AgentName; got != "Explore" {
		t.Errorf("cursor after toggle on %q, want still Explore", got)
	}

	v.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	if m.fleet.flat {
		t.Error("flat = true after second t, want false (round-trip)")
	}
}

// TestFleetViewRendersTree: full View() integration — nested connectors
// visible in output, and every line still exactly panel-width.
func TestFleetViewRendersTree(t *testing.T) {
	m := model{width: 140, height: 20, colorize: true}
	m.agents.setRows([]Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("Explore", "E", "C", "subagent"),
		treeAgent("doc-scan", "D", "C", "subagent"),
	})
	v := fleetView{m: &m}
	out := display.StripANSI(v.View(140, 18))

	for _, want := range []string{"├─@Explore", "└─@doc-scan", "@collector", "4 agents"} {
		if !strings.Contains(fleetDotStripper.Replace(out), want) {
			t.Errorf("tree view output missing %q\n%s", want, out)
		}
	}
	for i, l := range strings.Split(out, "\n") {
		if w := len([]rune(l)); w != 140 {
			t.Errorf("line %d width = %d, want 140: %q", i, w, l)
		}
	}
}

// --- v2 forest (team header rows) ---

// forestNames flattens forest rows into compact assertion strings:
// headers as "H:<label>", agents as prefix+displayname+suffix.
func forestNames(rows []fleetRow) []string {
	out := make([]string, len(rows))
	for i, fr := range rows {
		if fr.isHeader {
			out[i] = "H:" + fr.label
			continue
		}
		out[i] = fr.prefix + fleetRowName(fr) + fr.suffix
	}
	return out
}

// medicGroup builds the operator's mockup-A team as an agentGroup fixture:
// lead + two teammates, two spawns under @collector, one grandchild.
func medicGroup() agentGroup {
	lead := treeAgent("", "L", "", "lead")
	lead.TeamName = "medic"
	lead.SessionGoal = "ship fleet view multi-team hierarchy"
	return agentGroup{sessionID: "sess-medic", rows: []Agent{
		lead,
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("Explore", "E", "C", "subagent"),
		treeAgent("grep-bot", "G", "E", "subagent"),
		treeAgent("doc-scan", "D", "C", "subagent"),
		treeAgent("ux-design", "U", "L", "teammate"),
	}}
}

// TestFleetForestRowsNestsTeammatesUnderLead pins the full v2 connector
// grammar (operator correction 2026-07-14, superseding mockup A's flat
// members list): the lead is the tree's sole root and gets the header's
// dash-less connector, every teammate nests one level beneath it with its
// own dash-less connector plus a flat leading space marking the nest, and
// Agent-tool spawns nest deeper still under a │/blank guide, dashed to
// mark them as ephemeral rather than durable members.
func TestFleetForestRowsNestsTeammatesUnderLead(t *testing.T) {
	got := forestNames(fleetForestRows([]agentGroup{medicGroup()}, nil, false))
	want := []string{
		"H:#medic",
		"└@lead",
		"  ├@collector",
		"  │ ├─@Explore",
		"  │ │ └─@grep-bot",
		"  │ └─@doc-scan",
		"  └@ux-design",
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestFleetTeamMemberRowsGuidesOrphanedSubtree covers the case
// fleetTreeRows' single-root cont=nil walk can't see on its own: a second
// header-level root (a subagent whose parent_ref is unresolvable) means
// the lead is no longer the header's only child, so the lead's OWN
// subtree (collector, and collector's own spawn) needs a "│ " guide
// re-threaded onto every descendant to show the header has more coming
// after it — otherwise collector reads as a peer of lead rather than its
// child, and a deeper spawn detaches from the guide chain entirely.
func TestFleetTeamMemberRowsGuidesOrphanedSubtree(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("Explore", "E", "C", "subagent"),
		treeAgent("orphan", "O", "GONE", "subagent"),
	}
	got := forestNames(fleetTeamMemberRows(rows))
	want := []string{"├@lead", "│ └@collector", "│   └─@Explore", "└↳@orphan"}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestFleetTeamMemberRowsGuidesStrayTeammateSubtree: same guide-reflow
// requirement, but the second header-level root is a TEAMMATE with an
// unresolvable parent_ref (a plain root, not the ↳-marked orphan a
// subagent gets) rather than a subagent — the lead's subtree still needs
// its "│ " guide.
func TestFleetTeamMemberRowsGuidesStrayTeammateSubtree(t *testing.T) {
	rows := []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("stray", "S", "MISSING", "teammate"),
	}
	got := forestNames(fleetTeamMemberRows(rows))
	want := []string{"├@lead", "│ └@collector", "└@stray"}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestFleetForestRowsBareSoloGetsHeader: a teamless single-agent session
// now gets a header too (operator correction 2026-07-13: every session is
// a grouping unit) — one header row labeled solo·<prefix8>, with the lead
// nested beneath as an ordinary single-member row.
func TestFleetForestRowsBareSoloGetsHeader(t *testing.T) {
	g := agentGroup{sessionID: "82f1c9d0-dead-beef", rows: []Agent{treeAgent("", "S", "", "lead")}}
	got := fleetForestRows([]agentGroup{g}, nil, false)
	if len(got) != 2 {
		t.Fatalf("rows = %v, want header + one lead member row", forestNames(got))
	}
	if !got[0].isHeader || got[0].label != "solo·82f1c9d0" {
		t.Errorf("header = %+v, want isHeader with label solo·82f1c9d0", got[0])
	}
	if got[1].isHeader || fleetRowName(got[1]) != "@lead" {
		t.Errorf("member row = %q, want a non-header @lead row", fleetRowName(got[1]))
	}
}

// TestFleetForestRowsTeamlessMultiAgentGetsHeader: with members to anchor
// and totals to show, a teamless multi-agent session DOES get a header,
// labeled via sessionAlias's fallback chain.
func TestFleetForestRowsTeamlessMultiAgentGetsHeader(t *testing.T) {
	g := agentGroup{sessionID: "abcd1234-x", rows: []Agent{
		treeAgent("", "L", "", "lead"),
		treeAgent("echo", "W", "L", "teammate"),
	}}
	got := fleetForestRows([]agentGroup{g}, nil, false)
	if len(got) != 3 || !got[0].isHeader {
		t.Fatalf("rows = %v, want header + 2 members", forestNames(got))
	}
	if got[0].label != "?·abcd1234" {
		t.Errorf("teamless header label = %q, want ?·abcd1234 (sessionAlias fallback)", got[0].label)
	}
}

// TestFleetForestRowsDuplicateTeamNamesDisambiguated: two sessions sharing
// a team name, grouped by the real groupBySession path (no parent_refs
// between them), get ·<prefix8> on the second onward.
func TestFleetForestRowsDuplicateTeamNamesDisambiguated(t *testing.T) {
	l1 := treeAgent("", "L1", "", "lead")
	l1.SessionID, l1.TeamName = "sess1-medic", "medic"
	l2 := treeAgent("", "L2", "", "lead")
	l2.SessionID, l2.TeamName = "sess2-medic", "medic"
	groups := groupBySession([]Agent{l1, l2})
	if len(groups) != 2 {
		t.Fatalf("groupBySession = %d groups, want 2", len(groups))
	}
	got := fleetForestRows(groups, nil, false)
	var labels []string
	for _, fr := range got {
		if fr.isHeader {
			labels = append(labels, fr.label)
		}
	}
	if len(labels) != 2 || labels[0] != "#medic" || labels[1] != "#medic·sess2-me" {
		t.Errorf("labels = %v, want [#medic #medic·sess2-me]", labels)
	}
}

// TestFleetForestRowsCollapsedTeam: a collapsed team is exactly its header
// row, flagged so the renderer can show the member count.
func TestFleetForestRowsCollapsedTeam(t *testing.T) {
	got := fleetForestRows([]agentGroup{medicGroup()}, map[string]bool{"sess-medic": true}, false)
	if len(got) != 1 || !got[0].isHeader || !got[0].collapsed {
		t.Fatalf("rows = %v, want single collapsed header", forestNames(got))
	}
	if len(got[0].members) != 6 {
		t.Errorf("header members = %d, want 6 (aggregates still cover the hidden rows)", len(got[0].members))
	}
}

// TestFleetForestRowsFlatModeHasNoHeaders: flat mode bypasses the forest —
// no headers, v1 flat annotations.
func TestFleetForestRowsFlatModeHasNoHeaders(t *testing.T) {
	got := fleetForestRows([]agentGroup{medicGroup()}, nil, true)
	if len(got) != 6 {
		t.Fatalf("flat rows = %v, want 6", forestNames(got))
	}
	for _, fr := range got {
		if fr.isHeader {
			t.Fatalf("flat rows contain a header: %v", forestNames(got))
		}
	}
	names := forestNames(got)
	if names[2] != "@Explore ↳collector" {
		t.Errorf("flat spawn = %q, want @Explore ↳collector", names[2])
	}
}

// TestFleetEnterTogglesCollapse drives the Update path: enter on a header
// folds the team (cursor stays on the header), enter again reopens; enter
// on an agent row is a no-op.
func TestFleetEnterTogglesCollapse(t *testing.T) {
	m := model{width: 160, height: 24, colorize: true}
	g := medicGroup()
	m.agents.setRows(g.rows)
	v := fleetView{m: &m}

	press := func(k string) {
		var msg tea.KeyMsg
		if k == "enter" {
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		} else {
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		v.Update(msg)
	}

	rows := v.fleetRowsFor()
	if !rows[0].isHeader {
		t.Fatalf("row 0 = %v, want header", forestNames(rows))
	}
	sid := rows[0].sessionID

	press("enter")
	if !m.fleet.collapsed[sid] {
		t.Fatal("team not collapsed after enter on header")
	}
	rows = v.fleetRowsFor()
	if len(rows) != 1 {
		t.Fatalf("collapsed rows = %v, want header only", forestNames(rows))
	}
	if got := m.fleet.reconcile(rows); got != 0 || rows[got].selectionKey() != "session:"+sid {
		t.Errorf("cursor after collapse = %d (%q), want the header", got, rows[got].selectionKey())
	}

	press("enter")
	if m.fleet.collapsed[sid] {
		t.Fatal("team still collapsed after second enter")
	}

	// enter on an agent row: no-op.
	press("j")
	press("enter")
	if m.fleet.collapsed[sid] {
		t.Error("enter on an agent row collapsed the team")
	}
}

// TestFleetTeamHeaderTotalsBoldAndAligned renders the full View and checks
// the header's economics: cost sourced from the lead's durable
// SessionTotalCostUSD (token_ledger session total, operator decision
// 2026-07-13 — deliberately NOT sum(SessionCostUSD) across visible gauge
// rows, since that drops swept/closed teammates), bold on the header total
// ONLY, and the header's $ landing in the same screen column as member
// rows' $ (which still show their own per-agent SessionCostUSD, unchanged).
func TestFleetTeamHeaderTotalsBoldAndAligned(t *testing.T) {
	m := model{width: 140, height: 20, colorize: true}
	g := medicGroup()
	g.rows = g.rows[:2] // lead + collector, simpler sums
	g.rows[0].SessionCostUSD, g.rows[0].TokensInTotal, g.rows[0].TokensOutTotal = 12.3, 39000, 40000
	// Deliberately different from sum(SessionCostUSD) below (12.3+4.6=16.9)
	// so the assertions can prove the header reads THIS field, not a sum.
	g.rows[0].SessionTotalCostUSD = 30.5
	g.rows[1].SessionCostUSD, g.rows[1].TokensInTotal, g.rows[1].TokensOutTotal = 4.6, 13000, 17000
	m.agents.setRows(g.rows)
	v := fleetView{m: &m}

	raw := strings.Split(v.View(140, 18), "\n")
	header, leadRow := raw[2], raw[3]
	if !strings.Contains(header, display.BOLD) {
		t.Errorf("header = %q, want bold escape on its cost total", header)
	}
	if strings.Contains(leadRow, display.BOLD) {
		t.Errorf("lead row = %q, want no bold", leadRow)
	}

	sHeader, sLead := display.StripANSI(header), display.StripANSI(leadRow)
	if !strings.Contains(sHeader, "$31") {
		t.Fatalf("header = %q, want lead's SessionTotalCostUSD $31 (30.5 rounded), not the gauge-row sum $17", sHeader)
	}
	if !strings.Contains(sLead, "$12") {
		t.Fatalf("lead row = %q, want its own SessionCostUSD $12 unchanged", sLead)
	}
	if !strings.Contains(sHeader, "#medic") || !strings.Contains(sHeader, "ship fleet view multi-team hierarchy") {
		t.Errorf("header = %q, want #medic label + goal text", sHeader)
	}
	ci, cj := runeIndex(sHeader, "$31"), runeIndex(sLead, "$12")
	if ci == -1 || cj == -1 || ci != cj {
		t.Errorf("cost column misaligned: header $ at %d, lead $ at %d\nheader=%q\nlead=%q", ci, cj, sHeader, sLead)
	}
	// IN sums: 39k+13k = 52k on the header, 39k on the lead — both 3 chars
	// right-aligned in the same 5-cell column, so equal rune offsets.
	ii, ij := runeIndex(sHeader, "52k"), runeIndex(sLead, "39k")
	if ii == -1 || ij == -1 || ii != ij {
		t.Errorf("IN column misaligned: header at %d, lead at %d\nheader=%q\nlead=%q", ii, ij, sHeader, sLead)
	}
}

// TestFleetLeadRendersAtLead: operator decision 5 — the lead is a member
// row named "@lead", and (2026-07-14) the tree's sole root, so its own
// connector is always "└" rather than a peer "├".
func TestFleetLeadRendersAtLead(t *testing.T) {
	m := model{width: 140, height: 20, colorize: true}
	m.agents.setRows(medicGroup().rows)
	v := fleetView{m: &m}
	out := fleetDotStripper.Replace(display.StripANSI(v.View(140, 18)))
	if !strings.Contains(out, "└@lead") {
		t.Errorf("view output missing └@lead:\n%s", out)
	}
}

// TestFleetForestRowsGrandchildSpawnNestsUnderTeammate pins the exact
// scenario from the operator's bug report: a teammate's own Agent-tool
// spawn (a "sub-subagent" two levels below the lead) must keep nesting
// correctly now that the teammate itself sits one level deeper than
// before. Shape: #aka-crew — @lead (root), @wms-engine and @docs as its
// teammates, @wms-child as wms-engine's own spawn.
func TestFleetForestRowsGrandchildSpawnNestsUnderTeammate(t *testing.T) {
	lead := treeAgent("", "L", "", "lead")
	lead.TeamName = "aka-crew"
	g := agentGroup{sessionID: "sess-aka", rows: []Agent{
		lead,
		treeAgent("wms-engine", "W", "L", "teammate"),
		treeAgent("wms-child", "X", "W", "subagent"),
		treeAgent("docs", "D", "L", "teammate"),
	}}
	got := forestNames(fleetForestRows([]agentGroup{g}, nil, false))
	want := []string{
		"H:#aka-crew",
		"└@lead",
		"  ├@wms-engine",
		"  │ └─@wms-child",
		"  └@docs",
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

// TestFleetForestRowsDepthCapUnderTeammate: fleetMaxTreeDepth still caps a
// spawn chain rooted under a TEAMMATE (not just one rooted directly under
// the lead, which TestFleetTreeRowsDepthCapped already covers) — teammate
// nesting spends one level of the same budget, so this exercises the cap
// through the team-header path (fleetTreeBuild's team-root mode, where the
// header connector is level one of the continuation chain).
func TestFleetForestRowsDepthCapUnderTeammate(t *testing.T) {
	lead := treeAgent("", "L", "", "lead")
	lead.TeamName = "deep-crew"
	g := agentGroup{sessionID: "sess-deep", rows: []Agent{
		lead,
		treeAgent("collector", "C", "L", "teammate"),
		treeAgent("d1", "A", "C", "subagent"),
		treeAgent("d2", "B", "A", "subagent"),
		treeAgent("d3", "D3", "B", "subagent"),
		treeAgent("d4", "D4", "D3", "subagent"),
	}}
	got := fleetForestRows([]agentGroup{g}, nil, false)
	// index 0 = header, 1 = lead, 2 = collector, 3 = d1, 4 = d2, 5 = d3, 6 = d4.
	// collector itself already spends one level of the cont budget (unlike
	// TestFleetTreeRowsDepthCapped's chain, which hangs directly off the
	// root lead), so d2 — not d3 — is the one that lands exactly at the cap.
	capW := lipgloss.Width(got[4].prefix) // d2 — at the cap (cont length 3)
	for _, i := range []int{5, 6} {       // d3, d4 — beyond the cap
		if w := lipgloss.Width(got[i].prefix); w != capW {
			t.Errorf("row %d prefix %q width = %d, want capped at %d (d2's %q)", i, got[i].prefix, w, capW, got[4].prefix)
		}
	}
}

func TestFleetRenderAgentRowSubagentDescription(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	cs, layout := fleetLayoutFor(160, 30, cs)
	render := func(a Agent) string {
		return display.StripANSI(v.renderAgentRow(fleetRow{agent: a}, false, cs, layout, 160))
	}
	base := Agent{SessionID: "s1", AgentName: "@Explore-5", Liveness: "live", Model: "claude-sonnet-5"}

	sub := base
	sub.Relationship = "subagent"
	sub.Description = "Scout macOS"
	if out := render(sub); !strings.Contains(out, "@Explore-5 Scout macOS") {
		t.Errorf("subagent row = %q, want description after name", out)
	}

	tm := sub
	tm.Relationship = "teammate"
	if out := render(tm); strings.Contains(out, "Scout macOS") {
		t.Errorf("teammate row = %q, must not show description", out)
	}

	long := sub
	long.Description = strings.Repeat("d", 200)
	out := render(long)
	if !strings.Contains(out, "…") || strings.Contains(out, strings.Repeat("d", 100)) {
		t.Errorf("long description row = %q, want truncated with ellipsis", out)
	}
	if w := len([]rune(out)); w != 160 {
		t.Errorf("row width = %d, want 160", w)
	}

	empty := base
	empty.Relationship = "subagent"
	withEmpty := render(empty)
	if withEmpty != render(base) {
		t.Errorf("empty-description subagent row differs from plain row:\n%q\n%q", withEmpty, render(base))
	}
}

func TestGPTLabelsKeepVersionAndStayDistinct(t *testing.T) {
	ids := []string{
		"gpt-5.1-codex", "gpt-5.2-codex", "gpt-5.1-codex-max", "gpt-5.1-codex-mini",
		"gpt-5-mini", "gpt-5.1-mini", "gpt-5-codex-mini", "gpt-6.1-astra", "gpt-6.2-astra", "gpt-6.1-terra", "gpt-6.2-terra", "gpt-6.1-sol", "gpt-6.2-sol",
	}
	for name, abbrev := range map[string]func(string) string{"fleet": fleetModelAbbrev, "grid": modelAbbrev} {
		seen := map[string]string{}
		for _, id := range ids {
			got := abbrev(id)
			_, ver, _ := gptParts(id)
			if name == "fleet" && got != func() string { n, v, _ := gptParts(id); return n + "-" + v }() {
				t.Errorf("fleet: %q -> %q, want the full name-first label", id, got)
			}
			if !strings.Contains(got, ver) {
				t.Errorf("%s: %q -> %q lost version %s", name, id, got, ver)
			}
			if prev, dup := seen[got]; dup {
				t.Errorf("%s: %q and %q both render %q", name, prev, id, got)
			}
			seen[got] = id
		}
	}
}

func TestRuntimeStatePrecedence(t *testing.T) {
	cases := []struct {
		name            string
		liveness, press string
		inactive        bool
		want            runtimeState
	}{
		{"live ok", "live", "ok", false, rtNormal},
		{"no liveness (old hub)", "", "", false, rtNormal},
		{"idle liveness", "idle", "ok", false, rtIdle},
		{"stale liveness", "stale", "", false, rtIdle},
		{"inactive", "live", "ok", true, rtIdle},
		{"warning", "live", "warning", false, rtWarn},
		{"critical", "live", "critical", false, rtProblem},
		{"critical beats idle", "idle", "critical", true, rtProblem},
		{"warning beats idle", "idle", "warning", true, rtWarn},
		{"closed is never a problem", "closed", "critical", false, rtIdle},
	}
	for _, c := range cases {
		if got := runtimeStateFor(c.liveness, c.press, c.inactive); got != c.want {
			t.Errorf("%s: runtimeStateFor = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestRenderRuntimeGlyphBlinksOnlyForProblem(t *testing.T) {
	even := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	odd := even.Add(time.Second)
	for _, st := range []runtimeState{rtIdle, rtNormal, rtWarn} {
		for _, now := range []time.Time{even, odd} {
			if got := display.StripANSI(renderRuntimeGlyph("codex", st, now)); got != codexGlyph {
				t.Errorf("state %d at %v = %q, want steady %q", st, now.Second(), got, codexGlyph)
			}
		}
	}
	if got := display.StripANSI(renderRuntimeGlyph("codex", rtProblem, even)); got != codexGlyph {
		t.Errorf("problem on even second = %q, want glyph", got)
	}
	if got := display.StripANSI(renderRuntimeGlyph("codex", rtProblem, odd)); got != " " {
		t.Errorf("problem on odd second = %q, want blank (blink)", got)
	}
}

func TestTeamHeaderShowsTeamAgeAndWorstMemberState(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	old := time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	young := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	lead := Agent{SessionID: "abcdef123456", AgentName: "", TeamName: "t", Runtime: "claude_code", Liveness: "live", SessionFirstSeen: &young}
	member := Agent{SessionID: "abcdef123456", AgentName: "m", TeamName: "t", Runtime: "claude_code", Liveness: "live", PressureLevel: "warning", SessionFirstSeen: &old}
	fr := fleetRow{isHeader: true, agent: lead, label: "#t", sessionID: "abcdef123456", members: []Agent{lead, member}}
	out := display.StripANSI(v.renderTeamHeaderRow(fr, false, cs, fleetHeaderCols([]fleetRow{fr}), 160))
	if !strings.Contains(out, "3h") {
		t.Errorf("header lacks team age 3h (earliest member): %q", out)
	}
	fr.members = []Agent{lead}
	fr.agent.SessionFirstSeen = nil
	fr.members[0].SessionFirstSeen = nil
	out = display.StripANSI(v.renderTeamHeaderRow(fr, false, cs, fleetHeaderCols([]fleetRow{fr}), 160))
	if strings.Contains(out, "3h") || strings.Contains(out, "—") {
		t.Errorf("header without first_seen should omit age: %q", out)
	}
}

func TestTeamRuntimeStateWorstMemberWins(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	live := Agent{AgentName: "lead", Liveness: "live", PressureLevel: "ok"}
	cases := []struct {
		name    string
		lead    Agent
		members []Agent
		want    runtimeState
	}{
		{"live lead, warning member", live, []Agent{live, {AgentName: "m", Liveness: "live", PressureLevel: "warning"}}, rtWarn},
		{"critical member", live, []Agent{live, {AgentName: "m", Liveness: "live", PressureLevel: "critical"}}, rtProblem},
		{"closed member with critical is not red", live, []Agent{live, {AgentName: "m", Liveness: "closed", PressureLevel: "critical"}}, rtNormal},
		{"all idle", Agent{Liveness: "idle"}, []Agent{{Liveness: "idle"}, {Liveness: "closed", PressureLevel: "critical"}}, rtIdle},
		{"all healthy", live, []Agent{live}, rtNormal},
	}
	for _, c := range cases {
		if got := v.teamRuntimeState(fleetRow{isHeader: true, agent: c.lead, members: c.members}); got != c.want {
			t.Errorf("%s: state = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestFleetMailCell(t *testing.T) {
	cases := []struct {
		depth int
		stop  bool
		want  string
	}{
		{0, false, "    "}, {0, true, "    "}, {3, false, "   3"}, {12, false, "  12"},
		{3, true, "  3!"}, {100, false, " 99+"}, {150, true, "99+!"},
	}
	for _, c := range cases {
		got := display.StripANSI(fleetMailCell(c.depth, c.stop, dimNone))
		if got != c.want {
			t.Errorf("fleetMailCell(%d,%v) = %q, want %q", c.depth, c.stop, got, c.want)
		}
		if w := len([]rune(got)); w != fleetMailW {
			t.Errorf("fleetMailCell(%d,%v) width %d, want %d", c.depth, c.stop, w, fleetMailW)
		}
	}
}

func TestFleetMailColumnRowsAlignWithHeaderAndTotal(t *testing.T) {
	m := model{width: 160, height: 20, colorize: true}
	a := treeAgent("", "L", "", "lead")
	a.MailboxDepth, a.MailboxHasStop = 2, true
	b := treeAgent("collector", "C", "L", "teammate")
	b.MailboxDepth = 5
	m.agents.setRows([]Agent{a, b})
	v := fleetView{m: &m}
	lines := strings.Split(display.StripANSI(v.View(160, 18)), "\n")
	col := -1
	var sawLead, sawColl, sawTotal bool
	for _, l := range lines {
		if i := strings.Index(l, "MAIL"); i >= 0 {
			col = len([]rune(l[:i]))
		}
	}
	if col < 0 {
		t.Fatalf("no MAIL header in view:\n%s", strings.Join(lines, "\n"))
	}
	cellAt := func(l string) string {
		r := []rune(l)
		if len(r) < col+fleetMailW {
			return ""
		}
		return strings.TrimSpace(string(r[col : col+fleetMailW]))
	}
	for _, l := range lines {
		switch {
		case strings.Contains(l, "@lead"):
			sawLead = cellAt(l) == "2!"
		case strings.Contains(l, "@collector"):
			sawColl = cellAt(l) == "5"
		case strings.Contains(l, "TOTAL"):
			sawTotal = cellAt(l) == "7!"
		}
	}
	if !sawLead || !sawColl || !sawTotal {
		t.Errorf("MAIL cells misaligned/wrong (lead=%v collector=%v total=%v):\n%s", sawLead, sawColl, sawTotal, strings.Join(lines, "\n"))
	}
}
