package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

func withProfile(t *testing.T, p termenv.Profile) {
	t.Helper()
	old := lipgloss.ColorProfile()
	oldDark := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(p)
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(old)
		lipgloss.SetHasDarkBackground(oldDark)
	})
}

func renderSnap(s *Snapshot, w, h int, p termenv.Profile) detailResult {
	return renderDetail(inputFor(s), w, h, fixtureCtx(p))
}

func plainRender(s *Snapshot, w, h int) []string {
	res := renderSnap(s, w, h, termenv.Ascii)
	return strings.Split(strings.TrimSuffix(plain(res.lines), "\n"), "\n")
}

// --- goldens ---

func checkGolden(t *testing.T, name string, lines []string) {
	t.Helper()
	got := strings.Join(lines, "\n") + "\n"
	path := filepath.Join("testdata", "detail", name+".golden")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("missing golden %s (run with UPDATE_GOLDEN=1): %v", path, err)
	}
	if string(want) != got {
		t.Errorf("golden %s mismatch\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func noRosterInput() detailInput {
	row := leadSnapshot().Agent
	row.RosterID = nil
	return detailInput{row: &row}
}

func loadingInput() detailInput {
	s := leadSnapshot()
	in := inputFor(s)
	in.snap = nil
	return in
}

func TestDetailGoldens(t *testing.T) {
	lines := func(in detailInput, w, h int) []string {
		res := renderDetail(in, w, h, fixtureCtx(termenv.Ascii))
		return strings.Split(strings.TrimSuffix(plain(res.lines), "\n"), "\n")
	}
	noBD := leadSnapshot()
	noBD.ContextBreakdown = nil
	noBD.ToolCallCountsJSON = nil
	unk := leadSnapshot()
	unk.ContextBreakdown = json.RawMessage(`{"source":"engine","window":1000,"categories":[
{"name":"weird_new_thing","tokens":300,"kind":"used"},{"name":"messages","tokens":100,"kind":"used"},
{"name":"odd","tokens":50,"kind":"sideways"},{"name":"free","tokens":550,"kind":"free"}]}`)
	zeroWin := leadSnapshot()
	zeroWin.ContextBreakdown = json.RawMessage(`{"source":"transcript","window":0,"categories":[
{"name":"messages","tokens":300,"kind":"used"},{"name":"system_prompt","tokens":100,"kind":"used"}]}`)

	checkGolden(t, "lead-120x44", lines(inputFor(leadSnapshot()), 120, 44))
	checkGolden(t, "teammate-120x30", lines(inputFor(teammateSnapshot()), 120, 30))
	checkGolden(t, "lead-100x44-stacked", lines(inputFor(leadSnapshot()), 100, 44))
	checkGolden(t, "lead-80x40", lines(inputFor(leadSnapshot()), 80, 40))
	checkGolden(t, "lead-60x30", lines(inputFor(leadSnapshot()), 60, 30))
	checkGolden(t, "no-breakdown-100x20", lines(inputFor(noBD), 100, 20))
	checkGolden(t, "no-roster-100x12", lines(noRosterInput(), 100, 12))
	checkGolden(t, "loading-100x12", lines(loadingInput(), 100, 12))
	checkGolden(t, "unknown-name-kind-100x30", lines(inputFor(unk), 100, 30))
	checkGolden(t, "window-zero-100x30", lines(inputFor(zeroWin), 100, 30))
}

// --- geometry invariants ---

func TestDetailGeometryEverywhere(t *testing.T) {
	fixtures := map[string]detailInput{
		"lead": inputFor(leadSnapshot()), "teammate": inputFor(teammateSnapshot()),
		"noroster": noRosterInput(), "loading": loadingInput(),
	}
	for name, in := range fixtures {
		for _, w := range []int{60, 80, 100, 120, 160} {
			for _, h := range []int{12, 20, 26, 40} {
				res := renderDetail(in, w, h, fixtureCtx(termenv.TrueColor))
				if len(res.lines) != h {
					t.Fatalf("%s %dx%d: %d lines", name, w, h, len(res.lines))
				}
				for i, l := range res.lines {
					if got := dw(l); got != w {
						t.Fatalf("%s %dx%d line %d is %d cells: %q", name, w, h, i, got, stripANSIForTest(l))
					}
				}
			}
		}
	}
}

func TestBreakdownColumnsAlign(t *testing.T) {
	for _, w := range []int{100, 120} {
		lines := plainRender(leadSnapshot(), w, 60)
		hdr := -1
		for i, l := range lines {
			if strings.HasPrefix(l, " category") {
				hdr = i
				break
			}
		}
		if hdr < 0 {
			t.Fatal("no column header")
		}
		rs := []rune(lines[hdr])
		endOf := func(word string) int {
			i := strings.Index(lines[hdr], word)
			return len([]rune(lines[hdr][:i])) + len([]rune(word))
		}
		tokEnd, usedEnd, winEnd := endOf("tokens"), endOf("used"), endOf("window")
		_ = rs
		for _, l := range lines[hdr+1:] {
			if strings.TrimSpace(l) == "" {
				break
			}
			r := []rune(l)
			if len(r) < winEnd || strings.Contains(l, "─") || strings.HasPrefix(l, "   ~ split") || strings.TrimSpace(l) == "" || strings.Contains(l, "TOOL") {
				continue
			}
			if !strings.Contains(l, "%") && !strings.ContainsAny(l[:min(len(l), 40)], "0123456789") {
				continue
			}
			if r[tokEnd-1] == ' ' || r[tokEnd] != ' ' {
				if strings.Contains(l, "more") && false {
					continue
				}
				t.Errorf("w=%d tokens column misaligned: %q", w, l)
			}
			if r[usedEnd-1] == '%' {
				continue
			}
			if strings.Contains(string(r[usedEnd-6:usedEnd]), "%") {
				t.Errorf("w=%d used column misaligned: %q", w, l)
			}
		}
	}
}

// --- ordering, determinism, no cap ---

func TestDeterministicOrderWithTies(t *testing.T) {
	s := leadSnapshot()
	s.ToolCallCountsJSON = strp(`{"b":5,"a":5,"d":5,"c":5,"zz":1,"Zz":1}`)
	s.ContextBreakdown = json.RawMessage(`{"source":"engine","window":1000,"categories":[
{"name":"y","tokens":100,"kind":"used"},{"name":"x","tokens":100,"kind":"used"},{"name":"w","tokens":100,"kind":"used"},
{"name":"free","tokens":700,"kind":"free"}]}`)
	first := strings.Join(plainRender(s, 100, 40), "\n")
	for i := 0; i < 50; i++ {
		if got := strings.Join(plainRender(s, 100, 40), "\n"); got != first {
			t.Fatalf("render %d differs", i)
		}
	}
	tools := first[strings.Index(first, "TOOL CALLS"):]
	for _, order := range [][]string{{" a ", " b ", " c ", " d "}, {" Zz ", " zz "}} {
		last := -1
		for _, name := range order {
			i := strings.Index(tools, name)
			if i < 0 || i < last {
				t.Fatalf("tie order broken for %q in\n%s", name, first)
			}
			last = i
		}
	}
	bdSec := first[strings.Index(first, "CONTEXT BREAKDOWN"):strings.Index(first, "TOOL CALLS")]
	last := -1
	for _, name := range []string{" w ", " x ", " y "} {
		i := strings.Index(bdSec, name)
		if i < 0 || i < last {
			t.Fatalf("breakdown tie order broken for %q in\n%s", name, bdSec)
		}
		last = i
	}
}

func TestToolCallsNoCap(t *testing.T) {
	var parts []string
	for i := 0; i < 12; i++ {
		parts = append(parts, fmt.Sprintf(`"tool%02d":%d`, i, 100-i))
	}
	s := leadSnapshot()
	s.ToolCallCountsJSON = strp("{" + strings.Join(parts, ",") + "}")
	s.ContextBreakdown = nil
	out := strings.Join(plainRender(s, 100, 60), "\n")
	for i := 0; i < 12; i++ {
		if !strings.Contains(out, fmt.Sprintf("tool%02d", i)) {
			t.Errorf("tool%02d missing (capped?)", i)
		}
	}
	if strings.Contains(out, " more") && strings.Contains(out, "+") && regexp.MustCompile(`\+\d+ more`).MatchString(out) {
		t.Errorf("collapsed although there was room:\n%s", out)
	}
	if !strings.Contains(out, "total") {
		t.Error("total row missing when all rows shown")
	}
}

func TestToolCallsCollapseToPlusMore(t *testing.T) {
	var parts []string
	for i := 0; i < 12; i++ {
		parts = append(parts, fmt.Sprintf(`"tool%02d":%d`, i, 100-i))
	}
	s := leadSnapshot()
	s.ToolCallCountsJSON = strp("{" + strings.Join(parts, ",") + "}")
	s.ContextBreakdown = nil
	s.CompositionJSON = nil
	res := renderSnap(s, 100, 17, termenv.Ascii)
	out := plain(res.lines)
	if res.step != 1 {
		t.Fatalf("want step 1 (tool rows), got %d\n%s", res.step, out)
	}
	if !regexp.MustCompile(`\+\d+ more`).MatchString(out) || strings.Contains(out, "total") {
		t.Errorf("expected +k more and no total:\n%s", out)
	}
	if !strings.Contains(out, "tool00") || !strings.Contains(out, "tool02") {
		t.Errorf("top tools must stay:\n%s", out)
	}
}

// --- collapse order and scroll ---

func TestCollapseStepsEachApply(t *testing.T) {
	in := inputFor(leadSnapshot())
	ctx := fixtureCtx(termenv.Ascii)
	base := collapse{toolMax: -1, childMax: -1}
	full := plain(buildDetail(in, 100, ctx, base))
	steps := []struct {
		name string
		mut  func(*collapse)
		has  []string
		not  []string
	}{
		{"tools", func(o *collapse) { o.toolMax = 3 }, []string{"+11 more"}, []string{" total "}},
		{"children", func(o *collapse) { o.childMax = 3 }, []string{"~ +4 more"}, []string{"~ assistant_text"}},
		{"deferred", func(o *collapse) { o.mergeDeferred = true }, []string{"deferred (2)"}, []string{"system_tools_deferred"}},
		{"small", func(o *collapse) { o.mergeSmall = true }, []string{"+2 smaller"}, []string{"custom_agents"}},
		{"nochildren", func(o *collapse) { o.noChildren = true }, []string{"messages ▸"}, []string{"~ tool_results"}},
		{"oneline", func(o *collapse) { o.toolsOneLine = true }, []string{"tools     "}, []string{"TOOL CALLS"}},
		{"slimgrid", func(o *collapse) { o.slimGrid = true }, nil, []string{"roster", "last req"}},
		{"nomix", func(o *collapse) { o.noMix = true }, nil, []string{"output "}},
	}
	for _, s := range steps {
		if len(s.not) > 0 && !strings.Contains(full, s.not[0]) {
			t.Errorf("%s: baseline lacks %q (test would be vacuous)", s.name, s.not[0])
		}
		o := base
		s.mut(&o)
		out := plain(buildDetail(in, 100, ctx, o))
		for _, h := range s.has {
			if !strings.Contains(out, h) {
				t.Errorf("%s: missing %q\n%s", s.name, h, out)
			}
		}
		for _, n := range s.not {
			if strings.Contains(out, n) {
				t.Errorf("%s: still has %q", s.name, n)
			}
		}
	}
}

func TestCollapseStepsAreMonotonicInHeight(t *testing.T) {
	in := inputFor(leadSnapshot())
	last := 0
	seen := map[int]bool{}
	for h := 80; h >= 6; h-- {
		res := renderDetail(in, 100, h, fixtureCtx(termenv.Ascii))
		if res.step < last {
			t.Fatalf("height %d: step %d after %d", h, res.step, last)
		}
		last = res.step
		seen[res.step] = true
	}
	for _, st := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8} {
		if !seen[st] {
			t.Errorf("step %d never the last applied across heights 80..6", st)
		}
	}
}

func TestScrollHintsClampAndReset(t *testing.T) {
	in := inputFor(leadSnapshot())
	ctx := fixtureCtx(termenv.Ascii)
	h := 8
	top := renderDetail(in, 100, h, ctx)
	if !top.overflow || top.maxScroll <= 0 {
		t.Fatalf("expected overflow at height %d: %+v", h, top.step)
	}
	topTxt := plain(top.lines)
	if !strings.Contains(topTxt, "more lines · PgDn") || strings.Contains(topTxt, "PgUp") {
		t.Errorf("top of content must show only a PgDn hint:\n%s", topTxt)
	}
	ctx.scroll = 1 << 20
	end := renderDetail(in, 100, h, ctx)
	endTxt := plain(end.lines)
	if !strings.Contains(endTxt, "more lines · PgUp") || strings.Contains(endTxt, "PgDn") {
		t.Errorf("bottom of content must show only a PgUp hint:\n%s", endTxt)
	}
	ctx.scroll = end.maxScroll / 2
	mid := plain(renderDetail(in, 100, h, ctx).lines)
	if !strings.Contains(mid, "PgUp") || !strings.Contains(mid, "PgDn") {
		t.Errorf("middle must show both hints:\n%s", mid)
	}

	d := detailModel{mode: detailSnapshot, rosterID: "r", snapshot: leadSnapshot(), selectedRow: &Agent{AgentName: "x"}}
	d.pageScroll(1, 100, h)
	if d.scroll != top.page {
		t.Errorf("one PgDn = %d rows, want page %d", d.scroll, top.page)
	}
	for i := 0; i < 50; i++ {
		d.pageScroll(1, 100, h)
	}
	if d.scroll != top.maxScroll {
		t.Errorf("PgDn must clamp at %d, got %d", top.maxScroll, d.scroll)
	}
	d.pageScroll(-1, 100, h)
	if d.scroll != top.maxScroll-top.page {
		t.Errorf("PgUp from the end = %d", d.scroll)
	}
	d.selectAgent(Agent{AgentName: "other"})
	if d.scroll != 0 {
		t.Error("scroll must reset when the selected agent changes")
	}
	title := d.View(100, 9, true, false)
	_ = title
}

func TestTitleBandShowsPgDnOnlyWhenOverflowing(t *testing.T) {
	d := detailModel{mode: detailSnapshot, rosterID: "r", snapshot: leadSnapshot(), selectedRow: &Agent{AgentName: "x"}}
	small := stripANSIForTest(d.View(100, 9, true, false))
	big := stripANSIForTest(d.View(100, 60, true, false))
	if !strings.Contains(strings.SplitN(small, "\n", 2)[0], "PgDn more · esc close") {
		t.Errorf("overflow band: %q", strings.SplitN(small, "\n", 2)[0])
	}
	first := strings.SplitN(big, "\n", 2)[0]
	if !strings.Contains(first, "esc close") || strings.Contains(first, "PgDn") {
		t.Errorf("fitting band: %q", first)
	}
}

// --- arithmetic ---

func TestUsedPercentagesSumAndChildrenMatchParent(t *testing.T) {
	b := parseContextBreakdown(json.RawMessage(leadEngineJSON))
	var usedTotal, parent, kids int64
	for _, c := range b.Categories {
		if classify(c) == gUsed {
			usedTotal += c.Tokens
		}
		if c.Name == "messages" {
			parent = c.Tokens
			for _, k := range c.Children {
				kids += k.Tokens
			}
		}
	}
	if usedTotal != 60530 || kids != parent {
		t.Fatalf("fixture drifted: used %d kids %d parent %d", usedTotal, kids, parent)
	}
	sum := 0.0
	for _, c := range b.Categories {
		if classify(c) == gUsed {
			var f float64
			fmt.Sscanf(pctStr(c.Tokens, usedTotal), "%f%%", &f)
			sum += f
		}
	}
	if sum < 99.7 || sum > 100.3 {
		t.Errorf("used%% sums to %.2f", sum)
	}
}

func TestEighthCellsTable(t *testing.T) {
	cases := []struct {
		frac  float64
		width int
		full  int
		part  rune
	}{
		{0, 10, 0, 0},
		{0.0001, 10, 0, '▏'},
		{0.5, 10, 5, 0},
		{0.55, 10, 5, '▌'},
		{0.99999, 10, 9, '▉'},
		{1, 10, 10, 0},
		{0.125, 8, 1, 0},
		{0.1875, 8, 1, '▌'},
	}
	for _, c := range cases {
		full, part := eighthCells(c.frac, c.width)
		if full != c.full || part != c.part {
			t.Errorf("eighthCells(%v,%d) = %d,%q want %d,%q", c.frac, c.width, full, part, c.full, c.part)
		}
	}
	if f, h := halfCells(0.0001, 10); f != 0 || !h {
		t.Error("tiny child must draw a half cell")
	}
	if f, h := halfCells(1, 10); f != 10 || h {
		t.Errorf("full child bar = %d,%v", f, h)
	}
}

func TestGradAnchorsAndFillColor(t *testing.T) {
	if grad(0) != gradG0 || grad(0.5) != gradG1 || grad(1) != gradG2 {
		t.Errorf("anchors: %v %v %v", grad(0), grad(0.5), grad(1))
	}
	if grad(0) == grad(1) {
		t.Error("degenerate gradient")
	}
	for fill, u := range map[float64]float64{0: 0, 0.4: 0, 0.65: 0.5, 0.75: 0.67, 0.9: 1, 1: 1} {
		if got := fillU(fill); got < u-1e-9 || got > u+1e-9 {
			t.Errorf("fillU(%v)=%v want %v", fill, got, u)
		}
	}
	prev := -1.0
	for f := 0.0; f <= 1.0001; f += 0.01 {
		if u := fillU(f); u < prev-1e-12 {
			t.Fatalf("fillU not monotone at %v", f)
		} else {
			prev = u
		}
	}
}

func TestHumanTokBoundaries(t *testing.T) {
	for in, want := range map[int64]string{
		0: "0", 999: "999", 1000: "1.0k", 99_949: "99.9k", 99_950: "100k",
		999_499: "999k", 999_500: "1.0M", 1_000_000: "1.0M", 60_530: "60.5k", 906_470: "906k",
		99_949_999: "99.9M", 99_950_000: "100M", 999_499_999: "999M", 999_500_000: "1.0G",
		99_950_000_000: "100G", 999_500_000_000: "1.0T", 99_950_000_000_000: "100T",
		999_499_999_999_999: "999T", 999_500_000_000_000: ">999T", 1e15: ">999T",
		math.MaxInt64: ">999T",
	} {
		if got := humanTok(in); got != want {
			t.Errorf("humanTok(%d) = %q want %q", in, got, want)
		}
	}
	for in, want := range map[int64]string{
		-1: "-1", -1500: "-1.5k", -999_499_999_999_999: "-999T", -999_500_000_000_000: "<-999T",
		math.MinInt64: "<-999T", math.MinInt64 + 1: "<-999T",
	} {
		if got := humanTok(in); got != want {
			t.Errorf("humanTok(%d) = %q want %q", in, got, want)
		}
	}
}

func TestClampedNumbersRenderTheMarker(t *testing.T) {
	s := leadSnapshot()
	s.ToolCallCountsJSON = strp(`{"Read":1e19,"Bash":3}`)
	s.StatuslineJSON = strp(`{"input_tokens":1e300}`)
	for _, p := range []termenv.Profile{termenv.Ascii, termenv.TrueColor} {
		out := plain(renderSnap(s, 100, 60, p).lines)
		if strings.Count(out, ">999T") < 3 { // table row, table total, grid tools, last req
			t.Errorf("profile %v: over-range marker missing:\n%s", p, out)
		}
		if strings.Contains(out, "000000000.0M") || strings.Contains(out, "1000000") {
			t.Errorf("raw clamped number leaked:\n%s", out)
		}
	}
	// the clamp boundary itself: the largest number the pane accepts maps to the marker.
	nums, _, _ := numericObject(`{"a":1e19,"b":1e15,"c":999499999999999}`)
	got := map[string]string{}
	for _, n := range nums {
		got[n.k] = humanTok(int64(n.v))
	}
	if got["a"] != ">999T" || got["b"] != ">999T" || got["c"] != "999T" {
		t.Errorf("clamp boundary: %v", got)
	}
}

func TestShortToolName(t *testing.T) {
	for in, want := range map[string][2]string{
		"Read":                          {"", "Read"},
		"mcp__activity__reportActivity": {"activity", "reportActivity"},
		"mcp__claude_ai_Google_Drive__search_files": {"Google_Drive", "search_files"},
		"mcp__plugin_teamster_wms__wms_setFocus":    {"wms", "setFocus"},
		"mcp__nodelimiter":                          {"", "nodelimiter"},
		"mcp__github__github__x":                    {"github", "github__x"},
		"mcp__wms__wms_setFocus":                    {"wms", "setFocus"},
		"mcp__mailbox__mailbox_checkin":             {"mailbox", "checkin"},
		"mcp__wms__wms_":                            {"wms", "wms_"},
		"mcp__wms__other":                           {"wms", "other"},
	} {
		s, tl := shortToolName(in)
		if s != want[0] || tl != want[1] {
			t.Errorf("shortToolName(%q) = %q,%q want %v", in, s, tl, want)
		}
	}
}

func TestStalenessThresholds(t *testing.T) {
	now := fixtureNow
	for _, c := range []struct {
		age  time.Duration
		want string
	}{
		{59 * time.Second, "59s ago"}, {60 * time.Second, "1m ago"},
		{9*time.Minute + 59*time.Second, "9m ago"}, {10 * time.Minute, "stale 10m"}, {14 * time.Minute, "stale 14m"},
	} {
		if got := stripANSIForTest(ageText(now, now.Add(-c.age))); got != c.want {
			t.Errorf("age %v: %q want %q", c.age, got, c.want)
		}
	}
	withProfile(t, termenv.TrueColor)
	unit := ageText(now, now.Add(-59*time.Second))
	warn := ageText(now, now.Add(-60*time.Second))
	stale := ageText(now, now.Add(-11*time.Minute))
	if sgr(unit) == sgr(warn) || sgr(warn) == sgr(stale) || sgr(unit) == sgr(stale) {
		t.Errorf("age colours not distinct: %q %q %q", sgr(unit), sgr(warn), sgr(stale))
	}
}

func TestLastReqRules(t *testing.T) {
	l, v := lastReq(`{"output_tokens":302,"input_tokens":6,"zeta":5,"alpha":5,"zero":0,"nested":{"a":1},"note":"x"}`)
	got := stripANSIForTest(v)
	if l != "last req" || got != "6 in · 302 out · 5 alpha · 5 zeta" {
		t.Errorf("last req = %q %q", l, got)
	}
	l, v = lastReq(`{"status":"working","input_tokens":3}`)
	if l != "status" || stripANSIForTest(v) != "working" {
		t.Errorf("status row = %q %q", l, v)
	}
	if _, v = lastReq(`{"a":0}`); v != "" {
		t.Error("all-zero must hide the row")
	}
	if _, v = lastReq(`not json`); v != "" {
		t.Error("bad json must hide the row")
	}
}

func TestToolsScopeLabel(t *testing.T) {
	s := teammateSnapshot()
	s.ToolCountsScope = "host"
	if out := strings.Join(plainRender(s, 100, 40), "\n"); !strings.Contains(out, "host-wide · since hookd start") {
		t.Errorf("host scope label missing:\n%s", out)
	}
	for _, scope := range []string{"agent", ""} {
		s.ToolCountsScope = scope
		if out := strings.Join(plainRender(s, 100, 40), "\n"); !strings.Contains(out, "this session") || strings.Contains(out, "host-wide") {
			t.Errorf("scope %q must read this session:\n%s", scope, out)
		}
	}
}

func TestChildrenRenderRules(t *testing.T) {
	lines := plainRender(leadSnapshot(), 100, 60)
	out := strings.Join(lines, "\n")
	if !strings.Contains(out, "~ tool_results") || !strings.Contains(out, "~18,445") {
		t.Errorf("child rows missing:\n%s", out)
	}
	i, j := strings.Index(out, "~ tool_results"), strings.Index(out, "~ memory_reminders")
	if i < 0 || j < i {
		t.Errorf("children must be tokens desc")
	}
	if strings.Contains(out, " est.\n") {
		t.Errorf("per-child est. suffix must be gone")
	}
	short := leadSnapshot()
	short.ContextBreakdown = json.RawMessage(`{"source":"engine","measured_at":"2026-11-23T11:59:56Z","window":1000,"categories":[
{"name":"msgs","tokens":600,"kind":"used","children_source":"transcript","children_measured_at":"2026-11-23T11:59:50Z","children":[{"name":"a","tokens":400},{"name":"b","tokens":200}]},
{"name":"sys","tokens":100,"kind":"used"},{"name":"free","tokens":300,"kind":"free"}]}`)
	wide := strings.Join(plainRender(short, 117, 60), "\n")
	if !strings.Contains(wide, "~ split est. via transcript") || strings.Contains(wide, "· 6s ago") {
		t.Errorf("provenance on the parent row missing:\n%s", wide)
	}
	short.ContextBreakdown = json.RawMessage(strings.Replace(string(short.ContextBreakdown), `"children_measured_at":"2026-11-23T11:59:50Z"`, `"children_measured_at":"2026-11-23T11:55:00Z"`, 1))
	if out := strings.Join(plainRender(short, 117, 60), "\n"); !strings.Contains(out, "split est. via transcript · 5m ago") {
		t.Errorf("stale children age missing:\n%s", out)
	}
}

func TestBreakdownHeaderBadges(t *testing.T) {
	cases := map[string]string{
		`{"source":"engine","categories":[{"name":"a","tokens":1}]}`:                                                "[exact] via mod",
		`{"source":"transcript","accuracy_pct":1.44,"categories":[{"name":"a","tokens":1}]}`:                        "[est ±1.4%] via transcript",
		`{"source":"transcript","total_basis":"mod","categories":[{"name":"a","tokens":1}]}`:                        "[est] via transcript · mod total",
		`{"source":"transcript","total_basis":"usage","categories":[{"name":"a","tokens":1}]}`:                      "[est] via transcript",
		`{"source":"weird","categories":[{"name":"a","tokens":1}]}`:                                                 "[weird]",
		`{"source":"engine","measured_at":"garbage","categories":[{"name":"a","tokens":1}]}`:                        "· garbage",
		`{"source":"engine","measured_at":"2026-11-23T11:59:56.123456789Z","categories":[{"name":"a","tokens":1}]}`: "· 4s ago",
		`{"source":"engine","measured_at":"2026-11-23T11:45:00Z","categories":[{"name":"a","tokens":1}]}`:           "· stale 15m",
	}
	for raw, want := range cases {
		s := leadSnapshot()
		s.ContextBreakdown = json.RawMessage(raw)
		if out := strings.Join(plainRender(s, 100, 60), "\n"); !strings.Contains(out, want) {
			t.Errorf("%s: missing %q\n%s", raw, want, out)
		}
	}
}

func TestControlCharsStrippedEverywhere(t *testing.T) {
	s := leadSnapshot()
	s.ContextBreakdown = json.RawMessage(`{"source":"tr\u001bansc","window":100,"categories":[{"name":"ev\u001b[2Jil\u009b","tokens":5,"kind":"used","children":[{"name":"k\u0007id","tokens":2}]}]}`)
	s.ToolCallCountsJSON = strp(`{"to\u001bol":3}`)
	s.StatuslineJSON = strp(`{"ke\u001by":3}`)
	s.FidelityNotes = strp("no\u001bte")
	s.ContextSource = "mo\u001bd"
	res := renderDetail(inputFor(s), 100, 60, fixtureCtx(termenv.Ascii))
	for _, r := range plain(res.lines) {
		if r == 0x1b || r == 0x07 || (r >= 0x80 && r <= 0x9f) {
			t.Fatalf("control rune %U survived:\n%s", r, plain(res.lines))
		}
	}
}

// --- colour ---

var fgRe = regexp.MustCompile(`\x1b\[([0-9;]*)m`)

// sgr returns the first foreground SGR parameter string found in s.
func sgr(s string) string {
	for _, m := range fgRe.FindAllStringSubmatch(s, -1) {
		if strings.HasPrefix(m[1], "38;") || strings.Contains(m[1], ";38;") {
			return m[1]
		}
	}
	return ""
}

// fgSeq lists every foreground colour parameter in order of appearance.
func fgSeq(s string) []string {
	var out []string
	re := regexp.MustCompile(`38;(?:2;\d+;\d+;\d+|5;\d+)|\x1b\[3[0-7]m|\x1b\[9[0-7]m`)
	for _, m := range re.FindAllString(s, -1) {
		out = append(out, m)
	}
	return out
}

// rgbSeq is the SGR parameter lipgloss emits for c under the current profile
// (its hex conversion can differ from plain integer RGB by one).
func rgbSeq(c [3]int) string {
	return fgSeq(lipgloss.NewStyle().Foreground(lipgloss.Color(rgbHex(c))).Render("x"))[0]
}

func TestUsedBarGradientEndsCarryG0AndG2(t *testing.T) {
	withProfile(t, termenv.TrueColor)
	const w = 20
	seq := fgSeq(usedBar(termenv.TrueColor, 1, w))
	if len(seq) != w {
		t.Fatalf("expected %d coloured cells, got %d", w, len(seq))
	}
	first, last := rgbSeq(grad(0.5/w)), rgbSeq(grad((w-0.5)/w))
	if seq[0] != first || seq[w-1] != last {
		t.Errorf("ends = %q,%q want %q,%q", seq[0], seq[w-1], first, last)
	}
	if first == last {
		t.Error("non-degeneracy: gradient ends are the same colour")
	}
	// ends are near the stops
	if d := grad(0.5 / w); d[0]-gradG0[0] > 10 || d[1]-gradG0[1] > 10 {
		t.Errorf("first cell %v far from g0 %v", d, gradG0)
	}
}

func TestFreeRowIsFlatAndMatchesContextLine(t *testing.T) {
	withProfile(t, termenv.TrueColor)
	s := leadSnapshot()
	s.ContextWindowTokens, s.ContextTokensUsed, s.ContextTokensFree = 1000, 800, 200
	s.ContextBreakdown = json.RawMessage(`{"source":"engine","window":1000,"categories":[
{"name":"messages","tokens":800,"kind":"used"},{"name":"free","tokens":200,"kind":"free"}]}`)
	res := renderSnap(s, 100, 40, termenv.TrueColor)
	want := rgbSeq(grad(fillU(0.8)))
	if want == rgbSeq(gradG0) {
		t.Fatal("non-degeneracy: fill colour equals green")
	}
	var freeLine, ctxLine string
	for _, l := range res.lines {
		p := stripANSIForTest(l)
		if strings.HasPrefix(p, " free ") {
			freeLine = l
		}
		if strings.HasPrefix(p, " context ") {
			ctxLine = l
		}
	}
	if freeLine == "" || ctxLine == "" {
		t.Fatalf("lines not found:\n%s", plain(res.lines))
	}
	track := rgbSeq([3]int{0x30, 0x36, 0x3d})
	distinct := map[string]bool{}
	for _, c := range fgSeq(freeLine) {
		if c != track && !strings.Contains(stripANSIForTest(freeLine), "") {
			continue
		}
		distinct[c] = true
	}
	delete(distinct, track)
	// name is value-coloured; everything fill-coloured must be the single want
	fillCols := 0
	for _, c := range fgSeq(freeLine) {
		if c == want {
			fillCols++
		}
	}
	if fillCols < 3 {
		t.Errorf("free row should carry the fill colour on tokens, bar and window%%: %d", fillCols)
	}
	if !strings.Contains(ctxLine, want) {
		t.Errorf("context line must use the same fill colour %q", want)
	}
	// the bar's filled cells never vary
	barPart := freeLine[strings.Index(freeLine, "█"):]
	if cut := strings.Index(barPart, track[:len(track)]); cut > 0 {
		barPart = barPart[:cut]
	}
	for _, c := range fgSeq(barPart) {
		if c != want {
			t.Errorf("free bar cell colour %q differs from %q", c, want)
		}
	}
}

func TestLabelAndValueColoursDiffer(t *testing.T) {
	withProfile(t, termenv.TrueColor)
	lines := renderDetail(inputFor(leadSnapshot()), 100, 40, fixtureCtx(termenv.TrueColor)).lines
	row := lines[0]
	lbl := sgr(row[strings.Index(row, "model")-20:])
	i := strings.Index(row, "fable-5-2")
	val := sgr(row[i-40 : i])
	_ = lbl
	label := fgSeq(roleLabel.Render("model"))
	value := fgSeq(roleValue.Render("fable"))
	if len(label) == 0 || len(value) == 0 || label[0] == value[0] {
		t.Errorf("label %v and value %v must differ", label, value)
	}
	if !strings.Contains(row, label[0]) || !strings.Contains(row, value[0]) {
		t.Errorf("grid row should carry both the label and value colours (val %q)", val)
	}
}

func TestLowerProfilesUseOnlyBandColours(t *testing.T) {
	for _, tc := range []struct {
		p     termenv.Profile
		bands []string
	}{
		{termenv.ANSI256, grad256Bands},
		{termenv.ANSI, grad16Bands},
	} {
		withProfile(t, tc.p)
		bar := usedBar(tc.p, 1, 40)
		allowed := map[string]bool{}
		for _, b := range tc.bands {
			if tc.p == termenv.ANSI256 {
				allowed["38;5;"+b] = true
			} else {
				n := b[0] - '0'
				allowed[fmt.Sprintf("\x1b[3%dm", n)] = true
			}
		}
		for _, c := range fgSeq(bar) {
			if !allowed[c] {
				t.Errorf("profile %v: colour %q is not a band colour", tc.p, c)
			}
		}
		if len(fgSeq(bar)) == 0 {
			t.Errorf("profile %v produced no colours", tc.p)
		}
		distinct := map[string]bool{}
		for _, c := range fgSeq(bar) {
			distinct[c] = true
		}
		if len(distinct) < 2 {
			t.Errorf("profile %v: non-degeneracy, only %d band(s) used", tc.p, len(distinct))
		}
	}
}

func TestAsciiProfileHasNoEscapesAndEqualsStripped(t *testing.T) {
	withProfile(t, termenv.Ascii)
	res := renderSnap(leadSnapshot(), 120, 44, termenv.Ascii)
	for _, l := range res.lines {
		if strings.ContainsRune(l, 0x1b) {
			t.Fatalf("escape in ascii profile: %q", l)
		}
	}
	withProfile(t, termenv.TrueColor)
	col := renderSnap(leadSnapshot(), 120, 44, termenv.TrueColor)
	if plain(col.lines) != plain(res.lines) {
		t.Error("colour and no-colour renders must have identical text")
	}
	if !strings.ContainsRune(strings.Join(col.lines, ""), 0x1b) {
		t.Error("non-degeneracy: the colour render has no escapes")
	}
}

func TestDetailViewIntegrationAlignsWithBand(t *testing.T) {
	withProfile(t, termenv.Ascii)
	d := detailModel{mode: detailSnapshot, rosterID: "r", snapshot: leadSnapshot(), selectedRow: &Agent{AgentName: ""}}
	out := d.View(120, 40, true, false)
	lines := strings.Split(out, "\n")
	if len(lines) != 40 {
		t.Fatalf("View produced %d lines want 40", len(lines))
	}
	for i, l := range lines {
		if dw(l) != 120 {
			t.Errorf("line %d width %d", i, dw(l))
		}
	}
	if !strings.Contains(lines[0], "detail · @lead") {
		t.Errorf("title band: %q", lines[0])
	}
}

func TestBreakdownNarrowFallbacksInOrder(t *testing.T) {
	// full -> no window -> shrunk name -> no bar; numbers always survive.
	full := layoutBreakdown(100, 23)
	if !full.showWin || !full.showBar {
		t.Fatalf("wide layout lost a column: %+v", full)
	}
	noWin := layoutBreakdown(23+8+22, 23)
	if noWin.showWin || !noWin.showBar || noWin.wn != 23 {
		t.Errorf("step 1 must drop only the window column: %+v", noWin)
	}
	shrunk := layoutBreakdown(23+8+22-5, 23)
	if shrunk.showWin || !shrunk.showBar || shrunk.wn >= 23 || shrunk.wn < detailBdNameMin {
		t.Errorf("step 2 must shrink the name column: %+v", shrunk)
	}
	noBar := layoutBreakdown(30, 23)
	if noBar.showBar || noBar.showWin {
		t.Errorf("step 3 must drop the bar: %+v", noBar)
	}
	for _, w := range []int{40, 50, 60} {
		out := strings.Join(plainRender(leadSnapshot(), w, 80), "\n")
		if !strings.Contains(out, "27,391") || !strings.Contains(out, "906,470") {
			t.Errorf("width %d lost the numbers:\n%s", w, out)
		}
	}
}

func TestOneLineToolsUseShortNames(t *testing.T) {
	in := inputFor(leadSnapshot())
	o := collapse{toolMax: -1, childMax: -1, toolsOneLine: true}
	out := plain(buildDetail(in, 100, fixtureCtx(termenv.Ascii), o))
	if !strings.Contains(out, "activity·reportActivity 41") || strings.Contains(out, "mcp__") {
		t.Errorf("one-line tools:\n%s", out)
	}
}

func TestGridToolsMatchTableTotal(t *testing.T) {
	s := leadSnapshot() // tool_calls_total 130, per-tool counts sum to 166
	out := strings.Join(plainRender(s, 100, 60), "\n")
	if !strings.Contains(out, "tools     166 calls") || !regexp.MustCompile(`total +166`).MatchString(out) {
		t.Errorf("grid and table must show the same total:\n%s", out)
	}
	s.ToolCallCountsJSON = nil
	if out := strings.Join(plainRender(s, 100, 60), "\n"); !strings.Contains(out, "tools     130 calls") {
		t.Errorf("without counts the grid falls back to tool_calls_total:\n%s", out)
	}
}

func TestToolNameCellNeverClipsBothHalves(t *testing.T) {
	for _, raw := range []string{"mcp__claude_ai_Google_Drive__search_files", "mcp__mailbox__mailbox_checkin", "mcp__activity__reportActivity"} {
		for w := 6; w <= 30; w++ {
			cell := stripANSIForTest(toolNameCell(raw, w))
			if strings.Count(cell, "…") > 1 {
				t.Errorf("%s at %d: both halves clipped: %q", raw, w, cell)
			}
			if dw(cell) > w {
				t.Errorf("%s at %d: %q too wide", raw, w, cell)
			}
		}
	}
	if got := stripANSIForTest(toolNameCell("mcp__claude_ai_Google_Drive__search_files", 20)); got != "Google…·search_files" {
		t.Errorf("server must shrink first: %q", got)
	}
	if got := stripANSIForTest(toolNameCell("mcp__mailbox__mailbox_checkin", 15)); got != "mailbox·checkin" {
		t.Errorf("repeat prefix dropped: %q", got)
	}
}

func TestToolTableUsesAllRowsBeforeCollapsing(t *testing.T) {
	// 80x40: children and deferred collapse, but freed rows go back to tools.
	res := renderDetail(inputFor(leadSnapshot()), 80, 40, fixtureCtx(termenv.Ascii))
	lines := strings.Split(strings.TrimSuffix(plain(res.lines), "\n"), "\n")
	if strings.TrimSpace(lines[len(lines)-1]) == "" {
		t.Errorf("blank rows left while tools are collapsed:\n%s", strings.Join(lines, "\n"))
	}
	if n := len(regexp.MustCompile(`(?m)^ (activity|Read|Bash|Edit|Grep|Write|Glob|Agent|WebFetch|mailbox|wms|Google)`).FindAllString(strings.Join(lines, "\n"), -1)); n < 4 {
		t.Errorf("only %d tool rows shown", n)
	}
}

func TestToolTableGrowsWithAvailableWidth(t *testing.T) {
	n120, _, _ := toolColumns(51, true)
	n160, b160, _ := toolColumns(72, true)
	if n160 <= n120 || n160 > 32 || b160 < 8 || b160 > 12 {
		t.Errorf("name %d -> %d, bar %d", n120, n160, b160)
	}
	out := strings.Join(plainRender(leadSnapshot(), 120, 44), "\n")
	if !strings.Contains(out, "activity·reportActivity") || !strings.Contains(out, "Google_Drive·search_files") {
		t.Errorf("names must not be mangled at 120 cols:\n%s", out)
	}
}

func TestProvenanceNoteSurvivesAtEveryWidth(t *testing.T) {
	for _, w := range []int{80, 100, 117, 120, 140, 160, 200} {
		out := strings.Join(plainRender(leadSnapshot(), w, 70), "\n")
		if !strings.Contains(out, "~ split est. via transcript") {
			t.Errorf("width %d: provenance note missing:\n%s", w, out)
		}
	}
}

func TestBreakdownUsesExtraWidth(t *testing.T) {
	barLen := func(w int) int {
		for _, l := range plainRender(leadSnapshot(), w, 70) {
			if strings.HasPrefix(l, " free ") {
				return strings.Count(l, "█") + strings.Count(l, "░")
			}
		}
		t.Fatalf("no free row at %d", w)
		return 0
	}
	if a, b := barLen(120), barLen(160); b <= a {
		t.Errorf("breakdown bar must grow with the terminal: %d at 120, %d at 160", a, b)
	}
}

// --- polish: shared bar width, gradient numbers ---

func barRun(line string) (start, n int) {
	r := []rune(line)
	start = 11
	for i := start; i < len(r) && strings.ContainsRune("█▏▎▍▌▋▊▉▒░▓", r[i]); i++ {
		n++
	}
	return start, n
}

func TestContextAndOutputBarsShareWidthAtEveryWidth(t *testing.T) {
	for _, w := range []int{60, 80, 90, 100, 120, 160, 200} {
		lines := plainRender(leadSnapshot(), w, 60)
		var ctxL, outL string
		for _, l := range lines {
			switch {
			case strings.HasPrefix(l, " context "):
				ctxL = l
			case strings.HasPrefix(l, " output "):
				outL = l
			}
		}
		if ctxL == "" || outL == "" {
			t.Fatalf("w=%d: summary lines missing", w)
		}
		cs, cn := barRun(ctxL)
		os, on := barRun(outL)
		if cs != os || cn != on || cn < 10 {
			t.Errorf("w=%d: context bar %d cells, output bar %d cells\n%s\n%s", w, cn, on, ctxL, outL)
		}
	}
}

func TestToolRowsCarryTheShareGradient(t *testing.T) {
	withProfile(t, termenv.TrueColor)
	s := leadSnapshot()
	s.ContextBreakdown = nil
	res := renderSnap(s, 100, 60, termenv.TrueColor)
	var first, last string
	for _, l := range res.lines {
		p := stripANSIForTest(l)
		if strings.HasPrefix(p, " activity·reportActivity") {
			first = l
		}
		if strings.HasPrefix(p, " WebFetch") {
			last = l
		}
	}
	if first == "" || last == "" {
		t.Fatalf("tool rows not found:\n%s", plain(res.lines))
	}
	big, small := rgbSeq(grad(41.0/166)), rgbSeq(grad(1.0/166))
	if big == small {
		t.Fatal("non-degeneracy: both shares map to one colour")
	}
	if n := strings.Count(first, big); n < 2 { // count and share number (bar cells use positional colours)
		t.Errorf("busiest tool: count and share must carry its share colour, found %d\n%q", n, first)
	}
	if n := strings.Count(last, small); n < 2 {
		t.Errorf("rare tool: count and share must carry its share colour, found %d\n%q", n, last)
	}
	if strings.Contains(first, small) && !strings.Contains(first, big) {
		t.Error("colours swapped")
	}
	// the bar itself is the positional gradient: first cell is green-ish, same as breakdown bars
	if !strings.Contains(first, rgbSeq(grad(0.5/12))) {
		t.Errorf("tool bar must use the positional gradient:\n%q", first)
	}
}

func TestOutputLegendNumbersCarryGradientNamesKeepIdentity(t *testing.T) {
	withProfile(t, termenv.TrueColor)
	res := renderSnap(leadSnapshot(), 120, 60, termenv.TrueColor)
	var line string
	for _, l := range res.lines {
		if strings.HasPrefix(stripANSIForTest(l), " output ") {
			line = l
		}
	}
	if line == "" {
		t.Fatal("no output line")
	}
	text, thinking := rgbSeq(grad(0.13)), rgbSeq(grad(0.54))
	if text == thinking {
		t.Fatal("non-degeneracy")
	}
	if !strings.Contains(line, text) || !strings.Contains(line, thinking) {
		t.Errorf("percentages must carry the gradient:\n%q", line)
	}
	// names keep the segment identity colour (accent for tool_use, warn for thinking)
	ident := map[string]string{"tool_use": fgSeq(roleAccent.Render("x"))[0], "thinking": fgSeq(roleWarn.Render("x"))[0]}
	for name, seq := range ident {
		i := strings.Index(line, name)
		if i < 0 || !strings.Contains(line[:i], seq) {
			t.Errorf("%s must be painted in its segment colour %q", name, seq)
		}
	}
}

func TestBreakdownRowNumbersShareOneGradientColour(t *testing.T) {
	withProfile(t, termenv.TrueColor)
	res := renderSnap(leadSnapshot(), 100, 60, termenv.TrueColor)
	want := rgbSeq(grad(27391.0 / 60530))
	for _, l := range res.lines {
		if strings.HasPrefix(stripANSIForTest(l), " messages") {
			if n := strings.Count(l, want); n < 3 {
				t.Errorf("tokens, used%% and window%% must carry the row colour, found %d\n%q", n, l)
			}
			return
		}
	}
	t.Fatal("messages row not found")
}

func TestPolishedLinesReadWithoutColour(t *testing.T) {
	out := strings.Join(plainRender(leadSnapshot(), 100, 60), "\n")
	for _, want := range []string{"text 13%", "tool_use 24%", "thinking 54%", "reading 9%", "41", "25%"} {
		if !strings.Contains(out, want) {
			t.Errorf("NO_COLOR output lost %q", want)
		}
	}
}
