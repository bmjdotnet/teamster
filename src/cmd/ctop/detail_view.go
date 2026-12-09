package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

// detailCtx carries everything the renderers would otherwise read from the
// environment, so they stay pure and golden-testable.
type detailCtx struct {
	now     time.Time
	profile termenv.Profile
	scroll  int
	nick    [3]int
	hasNick bool
}

// detailInput is what the pane shows.
type detailInput struct {
	row      *Agent
	rosterID string
	snap     *Snapshot
	snapErr  error
}

// detailResult is a rendered body: exactly height lines, each exactly width
// cells wide.
type detailResult struct {
	lines     []string
	overflow  bool // content taller than the body even after collapsing
	maxScroll int
	page      int
	step      int // last collapse step applied (0 = none), for tests
}

// collapse is the cumulative set of height-saving steps (spec section 1.7).
type collapse struct {
	toolMax       int // -1 = all
	childMax      int // -1 = all
	mergeDeferred bool
	mergeSmall    bool
	noChildren    bool
	toolsOneLine  bool
	slimGrid      bool
	noMix         bool
}

const (
	detailSideBySideMin = 120
	detailToolSideW     = 51
	detailBdNameMax     = 24
	detailBdNameMin     = 12
	detailBdBarMax      = 56
	detailBdBarMin      = 8

	// breakdownScaleShareOfUsed picks the used-row bar scale: share of used
	// context (true) or relative to the largest row (false). One switch, so
	// the operator can flip it after seeing it live.
	breakdownScaleShareOfUsed = true
)

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func dw(s string) int { return lipgloss.Width(s) }

// fitCell pads s to w cells or truncates it with an ellipsis. Unstyled text is
// cut directly: display.TruncateLine always appends a RESET, which would leave
// an escape in no-colour output.
func fitCell(s string, w int) string {
	if w <= 0 {
		return ""
	}
	n := dw(s)
	if n <= w {
		return s + strings.Repeat(" ", w-n)
	}
	out := ansi.Truncate(s, w, "…")
	if strings.ContainsRune(out, 0x1b) {
		out += "\x1b[0m"
	}
	if m := dw(out); m < w {
		out += strings.Repeat(" ", w-m)
	}
	return out
}

func padL(s string, w int) string { return fitCell(s, w) }

// padR right-aligns s in w cells, clipping by cells like fitCell.
func padR(s string, w int) string {
	if w <= 0 {
		return ""
	}
	n := dw(s)
	if n <= w {
		return strings.Repeat(" ", w-n) + s
	}
	return fitCell(s, w)
}

// renderDetail builds the snapshot body for a width x height area.
func renderDetail(in detailInput, width, height int, ctx detailCtx) detailResult {
	in = detailInput{
		row:      sanitizedAgent(in.row),
		rosterID: stripControl(in.rosterID),
		snap:     sanitizedSnapshot(in.snap),
		snapErr:  in.snapErr,
	}
	if width < 1 {
		width = 1
	}
	if height < 0 {
		height = 0
	}
	o := collapse{toolMax: -1, childMax: -1}
	lines := buildDetail(in, width, ctx, o)
	step := 0
	if len(lines) > height {
		lines, o, step = collapseToFit(in, width, height, ctx, o)
	}
	res := detailResult{step: step}
	if len(lines) > height {
		res.overflow = true
		res.page = height - 2
		if res.page < 1 {
			res.page = 1
		}
		res.maxScroll = len(lines) - height
		off := clampInt(ctx.scroll, 0, res.maxScroll)
		hiddenAbove := off
		hiddenBelow := len(lines) - off - height
		vis := append([]string(nil), lines[off:off+height]...)
		if hiddenAbove > 0 && len(vis) > 0 {
			vis[0] = " " + roleLabel.Render(fmt.Sprintf(" ↑ %d more lines · PgUp", hiddenAbove))
		}
		if hiddenBelow > 0 && len(vis) > 0 {
			vis[len(vis)-1] = " " + roleLabel.Render(fmt.Sprintf(" ↓ %d more lines · PgDn", hiddenBelow))
		}
		lines = vis
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	for i := range lines {
		lines[i] = fitCell(lines[i], width)
	}
	res.lines = lines
	return res
}

func collapseToFit(in detailInput, width, height int, ctx detailCtx, o collapse) ([]string, collapse, int) {
	try := func(o collapse) ([]string, bool) {
		l := buildDetail(in, width, ctx, o)
		return l, len(l) <= height
	}
	// largestToolMax finds the largest toolMax in [3, n] that fits, or 0. Fit is
	// monotone in toolMax, so a binary search needs only a few builds.
	largestToolMax := func(o collapse, n int) (int, []string) {
		lo, hi, best := 3, n, 0
		var bestLines []string
		for lo <= hi {
			mid := (lo + hi) / 2
			o.toolMax = mid
			if l, ok := try(o); ok {
				best, bestLines = mid, l
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		return best, bestLines
	}
	stacked := !detailSideBySide(in, width)
	n := detailToolCount(in)
	// Step 1: tool rows (stacked layout only).
	if n > 3 && stacked {
		if tm, l := largestToolMax(o, n); tm > 0 {
			o.toolMax = tm
			return l, o, 1
		}
		o.toolMax = 3
	}
	// regrow gives back every tool row the later steps freed.
	regrow := func(o collapse) ([]string, collapse) {
		if o.toolMax == 3 && n > 3 && stacked {
			if tm, l := largestToolMax(o, n); tm > 0 {
				o.toolMax = tm
				return l, o
			}
			o.toolMax = 3
		}
		l, _ := try(o)
		return l, o
	}
	steps := []func(*collapse){
		2: func(o *collapse) { o.childMax = 3 },
		3: func(o *collapse) { o.mergeDeferred = true },
		4: func(o *collapse) { o.mergeSmall = true },
		5: func(o *collapse) { o.noChildren = true },
		6: func(o *collapse) { o.toolsOneLine = true },
		7: func(o *collapse) { o.slimGrid = true },
		8: func(o *collapse) { o.noMix = true },
	}
	for i := 2; i < len(steps); i++ {
		steps[i](&o)
		if _, ok := try(o); ok {
			l, o2 := regrow(o)
			return l, o2, i
		}
	}
	l, o2 := regrow(o)
	return l, o2, 8
}

// --- summary grid ---

type gridCell struct {
	label string
	val   string
}

func dash() string { return roleUnit.Render("—") }

func orDash(s string, st lipgloss.Style) string {
	if s == "" {
		return dash()
	}
	return st.Render(s)
}

func numUnit(n string, unit string) string {
	return roleNum.Render(n) + " " + roleUnit.Render(unit)
}

func (c detailCtx) nameStyle() lipgloss.Style {
	if !c.hasNick {
		return roleValue.Bold(true)
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(rgbHex(c.nick))).Bold(true)
}

// toolTotal is the one tool-call number the pane shows: the sum of the
// per-tool counts when there are any (so the grid and the table can never
// disagree), else the row's tool_calls_total.
func toolTotal(s *Snapshot) int64 {
	var t int64
	for _, e := range toolEntries(s.ToolCallCountsJSON) {
		t = addSat(t, e.count)
	}
	if t > 0 {
		return t
	}
	return s.ToolCallsTotal
}

func gridCells(in detailInput, ctx detailCtx, slim bool) []gridCell {
	var s Snapshot
	if in.snap != nil {
		s = *in.snap
	} else if in.row != nil {
		s.Agent = *in.row
	}
	name := "@" + displayAgentName(s.AgentName)
	collector := roleValue.Render(s.CollectorStatus)
	if s.CollectorStatus == "" {
		collector = dash()
	} else if s.CollectorStatus != "fresh" {
		collector = roleWarn.Render(s.CollectorStatus)
	}
	cost := roleNum.Render(fmtCost(s.SessionCostUSD))
	if s.SessionTotalCostUSD > 0 && fmtCost(s.SessionTotalCostUSD) != fmtCost(s.SessionCostUSD) {
		cost += roleUnit.Render(" · ") + roleNum.Render(fmtCost(s.SessionTotalCostUSD)) + " " + roleUnit.Render("session")
	}
	team := dash()
	if s.TeamName != "" {
		team = roleValue.Render("#" + s.TeamName)
	}
	liveness := livenessBadge(s.Liveness)
	cells := []gridCell{
		{"agent", ctx.nameStyle().Render(name)},
		{"model", orDash(modelShort(s.Model), roleValue)},
		{"liveness", liveness},
		{"relation", orDash(s.Relationship, roleValue)},
		{"runtime", orDash(s.Runtime, roleValue)},
		{"pressure", pressureBadge(s.PressureLevel)},
		{"roster", orDash(in.rosterID, roleValueDim)},
		{"host", orDash(s.Host, roleValue)},
		{"collector", collector},
		{"session", orDash(s.SessionID, roleValueDim)},
		{"parent", orDash(strOrEmpty(s.ParentRef), roleValueDim)},
		{"cost", cost},
		{"tokens", numUnit(humanTok(s.TokensInTotal), "in") + roleUnit.Render(" · ") + numUnit(humanTok(s.TokensOutTotal), "out")},
		{"tools", numUnit(humanTok(toolTotal(&s)), "calls")},
		{"team", team},
	}
	if !slim {
		return cells
	}
	out := cells[:0:0]
	for _, c := range cells {
		switch c.label {
		case "roster", "session", "parent":
			continue
		}
		out = append(out, c)
	}
	return out
}

func gridLines(in detailInput, width int, ctx detailCtx, slim bool) []string {
	per := 1
	switch {
	case width >= 100:
		per = 3
	case width >= 64:
		per = 2
	}
	cells := gridCells(in, ctx, slim)
	cellW := (width - 1) / per
	valW := cellW - 12
	if valW < 4 {
		valW = 4
	}
	var lines []string
	for i := 0; i < len(cells); i += per {
		var b strings.Builder
		b.WriteString(" ")
		for j := i; j < i+per && j < len(cells); j++ {
			c := cells[j]
			b.WriteString(roleLabel.Render(fmt.Sprintf("%-9s", c.label)))
			b.WriteString(" ")
			v := c.val
			if dw(v) > valW {
				vw := valW
				if (c.label == "roster" || c.label == "session" || c.label == "parent") && vw < 9 {
					vw = 9
				}
				v = fitCell(v, vw)
			}
			b.WriteString(padL(v, cellW-10))
		}
		lines = append(lines, b.String())
	}
	var s Snapshot
	if in.snap != nil {
		s = *in.snap
	} else if in.row != nil {
		s.Agent = *in.row
	}
	full := func(label, val string) string {
		return " " + roleLabel.Render(fmt.Sprintf("%-9s", label)) + " " + val
	}
	lines = append(lines, full("focus", orDash(s.CurrentFocus, roleValue)))
	if !slim && in.snap != nil && in.snap.StatuslineJSON != nil {
		if label, val := lastReq(*in.snap.StatuslineJSON); val != "" {
			lines = append(lines, full(label, val))
		}
	}
	return lines
}

type kvNum struct {
	k string
	v float64
}

func sortedKV(kvs []kvNum) {
	sort.SliceStable(kvs, func(i, j int) bool {
		if kvs[i].v != kvs[j].v {
			return kvs[i].v > kvs[j].v
		}
		return kvs[i].k < kvs[j].k
	})
}

// numericObject parses a flat JSON object into its positive numeric entries.
func numericObject(raw string) (nums []kvNum, strs map[string]string, ok bool) {
	var m map[string]interface{}
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil, nil, false
	}
	strs = map[string]string{}
	for k, v := range m {
		switch t := v.(type) {
		case float64:
			if t > 0 {
				nums = append(nums, kvNum{stripControl(k), math.Min(t, maxCount)})
			}
		case string:
			strs[stripControl(k)] = stripControl(t)
		}
	}
	sortedKV(nums)
	return nums, strs, true
}

var lastReqKnown = []struct{ key, text string }{
	{"input_tokens", "in"},
	{"cache_read_input_tokens", "cache read"},
	{"cache_creation_input_tokens", "cache write"},
	{"output_tokens", "out"},
}

// lastReq renders statusline_json as the single "last req" row: the known
// usage keys in fixed order, then every other positive numeric key. A string
// "status" turns the row into "status <value>".
func lastReq(raw string) (label, val string) {
	nums, strs, ok := numericObject(raw)
	if !ok {
		return "", ""
	}
	if st := strs["status"]; st != "" {
		return "status", roleValue.Render(st)
	}
	byKey := map[string]float64{}
	for _, n := range nums {
		byKey[n.k] = n.v
	}
	var parts []string
	known := map[string]bool{}
	for _, k := range lastReqKnown {
		known[k.key] = true
		if v, ok := byKey[k.key]; ok {
			parts = append(parts, numUnit(humanTok(int64(v)), k.text))
		}
	}
	for _, n := range nums {
		if known[n.k] {
			continue
		}
		parts = append(parts, numUnit(humanTok(int64(n.v)), strings.ReplaceAll(n.k, "_", " ")))
	}
	if len(parts) == 0 {
		return "", ""
	}
	return "last req", strings.Join(parts, roleUnit.Render(" · "))
}

// --- context + output mix lines ---

// contextFill is the window fill (0..1) the context line shows.
func contextFill(s *Snapshot) float64 {
	fill := s.ContextFillPct
	if s.ContextWindowTokens > 0 {
		fill = float64(s.ContextTokensUsed) / float64(s.ContextWindowTokens)
	}
	return clamp01(fill)
}

// contextTail is everything right of the context bar.
func contextTail(s *Snapshot, width int, ctx detailCtx) string {
	st := fg(fillColor(ctx.profile, contextFill(s)))
	var tail strings.Builder
	tail.WriteString("  " + st.Bold(true).Render(fmt.Sprintf("%5.1f%%", contextFill(s)*100)))
	tail.WriteString("   " + roleNum.Render(humanTok(s.ContextTokensUsed)) + roleUnit.Render(" / ") + roleNum.Render(humanTok(s.ContextWindowTokens)))
	if width >= 90 {
		tail.WriteString("   " + roleNum.Render(humanTok(s.ContextTokensFree)) + " " + roleUnit.Render("free"))
		if s.ContextSource != "" {
			tail.WriteString("   " + roleUnit.Render("via "+stripControl(s.ContextSource)))
			if t, ok := parseTS(strOrEmpty(s.ContextReportedAt)); ok {
				tail.WriteString(roleUnit.Render(" · ") + ageText(ctx.now, t))
			}
		}
	}
	if s.LongContextActive {
		tail.WriteString("   " + roleChip.Render("[1m]"))
	}
	if s.ContextResetSuspected {
		tail.WriteString("   " + roleWarnBold.Render("[reset?]"))
	}
	return tail.String()
}

const summaryPrefixW = 11 // " " + 9-cell label + " "

// summaryBarW is the one bar width the context line and the output line share,
// so the two summary bars always start and end in the same columns: the
// largest width both lines can afford, within 10..40.
func summaryBarW(s *Snapshot, comp *compositionJSON, width int, ctx detailCtx) int {
	room := width - summaryPrefixW - dw(contextTail(s, width, ctx))
	if comp != nil {
		if r := width - summaryPrefixW - 3 - dw(mixLegend(comp, width)); r < room {
			room = r
		}
	}
	return clampInt(room, 10, 40)
}

func contextLine(s *Snapshot, bd *contextBreakdown, width, barW int, ctx detailCtx) string {
	window := s.ContextWindowTokens
	fill := contextFill(s)
	st := fg(fillColor(ctx.profile, fill))
	var buf int64
	if bd != nil {
		for _, c := range bd.Categories {
			if classify(c) == gBuffer {
				buf += c.Tokens
			}
		}
	}
	prefix := " " + roleLabel.Render(fmt.Sprintf("%-9s", "context")) + " "
	full, part := eighthCells(fill, barW)
	cells := strings.Repeat("█", full)
	n := full
	if part != 0 {
		cells += string(part)
		n++
	}
	bar := paint(st, cells)
	if buf > 0 && window > 0 && n < barW {
		bn := int(math.Round(float64(buf) / float64(window) * float64(barW)))
		if bn < 1 {
			bn = 1
		}
		if n+bn > barW {
			bn = barW - n
		}
		bar += roleBuffer.Render(strings.Repeat("▒", bn))
		n += bn
	}
	if n < barW {
		bar += roleTrack.Render(strings.Repeat("░", barW-n))
	}
	return prefix + bar + contextTail(s, width, ctx)
}

func largestRemainder(fr []float64, cells int) []int {
	out := make([]int, len(fr))
	type rem struct {
		i int
		f float64
	}
	var rems []rem
	given := 0
	sum := 0.0
	for _, f := range fr {
		sum += f
	}
	if sum <= 0 {
		return out
	}
	for i, f := range fr {
		exact := f / sum * float64(cells)
		out[i] = int(exact)
		given += out[i]
		rems = append(rems, rem{i, exact - float64(out[i])})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].f > rems[b].f })
	for k := 0; given < cells && k < len(rems); k++ {
		out[rems[k].i]++
		given++
	}
	return out
}

func mixPcts(comp *compositionJSON) []float64 {
	return []float64{clamp01(comp.TextPct), clamp01(comp.ToolUsePct), clamp01(comp.ThinkingPct), clamp01(comp.ReadingPct)}
}

var mixStyles = []lipgloss.Style{roleValue, roleAccent, roleWarn, roleChip}

// mixLegend is "name NN% · ...": each name is painted in its bar segment's
// colour (identity), each percentage in the gradient for its share (magnitude).
func mixLegend(comp *compositionJSON, width int) string {
	return mixLegendP(comp, width, termenv.Ascii)
}

func mixLegendP(comp *compositionJSON, width int, p termenv.Profile) string {
	names := []string{"text", "tool_use", "thinking", "reading"}
	if width < 100 {
		names = []string{"text", "tool", "think", "read"}
	}
	pcts := mixPcts(comp)
	var leg []string
	for i := range pcts {
		leg = append(leg, mixStyles[i].Render(names[i])+" "+fg(gradColor(p, pcts[i])).Bold(true).Render(fmt.Sprintf("%.0f%%", pcts[i]*100)))
	}
	return strings.Join(leg, roleUnit.Render(" · "))
}

func mixLine(comp *compositionJSON, width, barW int, ctx detailCtx) string {
	pcts := mixPcts(comp)
	cells := largestRemainder(pcts, barW)
	var bar []string
	for i := range pcts {
		bar = append(bar, paint(mixStyles[i], strings.Repeat("▓", cells[i])))
	}
	return " " + roleLabel.Render(fmt.Sprintf("%-9s", "output")) + " " + strings.Join(bar, "") + "   " + mixLegendP(comp, width, ctx.profile)
}

// --- context breakdown ---

const (
	gUsed = iota
	gBuffer
	gFree
	gDeferred
	gUnknown
)

func classify(c breakdownCategory) int {
	switch {
	case c.Kind == "free" || c.Name == "free":
		return gFree
	case c.Kind == "buffer" || c.Name == "autocompact_buffer":
		return gBuffer
	case c.Kind == kindDeferred:
		return gDeferred
	case c.Kind == "" || c.Kind == "used":
		return gUsed
	}
	return gUnknown
}

func sortCats(cats []breakdownCategory) {
	sort.SliceStable(cats, func(i, j int) bool {
		if cats[i].Tokens != cats[j].Tokens {
			return cats[i].Tokens > cats[j].Tokens
		}
		return cats[i].Name < cats[j].Name
	})
}

func tokCell(n int64) string {
	s := thousands(n)
	if len(s) > 9 {
		return humanTok(n)
	}
	return s
}

func pctStr(num, den int64) string {
	if den <= 0 {
		return "0.0%"
	}
	return fmt.Sprintf("%.1f%%", float64(num)/float64(den)*100)
}

type bdLayout struct {
	wn, wb  int
	showWin bool
	showBar bool
}

func (l bdLayout) width() int {
	w := 1 + l.wn + 2 + 9 + 2 + 6
	if l.showBar {
		w += 2 + l.wb
	}
	if l.showWin {
		w += 2 + 6
	}
	return w
}

func layoutBreakdown(W, longest int) bdLayout {
	wn := clampInt(longest, detailBdNameMin, detailBdNameMax)
	l := bdLayout{wn: wn, showWin: true, showBar: true}
	if W >= wn+detailBdBarMin+30 {
		l.wb = clampInt(W-wn-30, detailBdBarMin, detailBdBarMax)
		return l
	}
	l.showWin = false
	if W >= wn+detailBdBarMin+22 {
		l.wb = clampInt(W-wn-22, detailBdBarMin, detailBdBarMax)
		return l
	}
	l.wn = clampInt(W-detailBdBarMin-22, detailBdNameMin, wn)
	if W >= l.wn+detailBdBarMin+22 {
		l.wb = detailBdBarMin
		return l
	}
	l.showBar = false
	l.wn = clampInt(W-20, 6, wn)
	return l
}

func (l bdLayout) row(name, tok, used, bar, win string) string {
	line := " " + padL(name, l.wn) + "  " + padR(tok, 9) + "  " + padR(used, 6)
	if l.showBar {
		line += "  " + padL(bar, l.wb)
	}
	if l.showWin {
		line += "  " + padR(win, 6)
	}
	return line
}

func breakdownBadge(b *contextBreakdown) string {
	var badge, via string
	switch b.Source {
	case "engine":
		badge, via = roleExact.Render("[exact]"), "via mod"
	case "transcript":
		if b.AccuracyPct != nil {
			badge = roleEstBold.Render(fmt.Sprintf("[est ±%.1f%%]", *b.AccuracyPct))
		} else {
			badge = roleEstBold.Render("[est]")
		}
		via = "via transcript"
	default:
		badge = roleLabel.Render("[" + fallbackDash(b.Source) + "]")
	}
	out := badge
	if via != "" {
		out += " " + roleUnit.Render(via)
	}
	if b.TotalBasis == "mod" {
		out += roleUnit.Render(" · mod total")
	}
	return out
}

func renderBreakdown(b *contextBreakdown, W int, ctx detailCtx, o collapse) (lines []string, tableW int) {
	var used, buffer, free, deferred, unknown []breakdownCategory
	for _, c := range b.Categories {
		switch classify(c) {
		case gUsed:
			used = append(used, c)
		case gBuffer:
			buffer = append(buffer, c)
		case gFree:
			free = append(free, c)
		case gDeferred:
			deferred = append(deferred, c)
		default:
			unknown = append(unknown, c)
		}
	}
	for _, g := range [][]breakdownCategory{used, buffer, free, deferred, unknown} {
		sortCats(g)
	}
	var usedTotal, maxTok int64
	for _, c := range used {
		usedTotal += c.Tokens
		if c.Tokens > maxTok {
			maxTok = c.Tokens
		}
	}
	window := b.Window
	if window <= 0 {
		for _, g := range [][]breakdownCategory{used, buffer, free} {
			for _, c := range g {
				window += c.Tokens
			}
		}
	}
	longest := 0
	for _, c := range b.Categories {
		if n := dw(c.Name); n > longest {
			longest = n
		}
		for _, ch := range c.Children {
			if n := dw(ch.Name) + 4; n > longest {
				longest = n
			}
		}
	}
	l := layoutBreakdown(W, longest)
	tableW = l.width()
	scale := func(tok int64) float64 {
		if breakdownScaleShareOfUsed {
			if usedTotal <= 0 {
				return 0
			}
			return float64(tok) / float64(usedTotal)
		}
		if maxTok <= 0 {
			return 0
		}
		return float64(tok) / float64(maxTok)
	}

	// Header.
	left := " " + roleHeading.Render("CONTEXT BREAKDOWN") + "  " + breakdownBadge(b)
	if t, ok := parseTS(b.MeasuredAt); ok {
		left += roleUnit.Render(" · ") + ageText(ctx.now, t)
	} else if b.MeasuredAt != "" {
		left += roleUnit.Render(" · " + b.MeasuredAt)
	}
	right := roleNum.Render(thousands(usedTotal)) + roleUnit.Render(" used")
	if gap := tableW - dw(left) - dw(right); gap >= 1 {
		lines = append(lines, left+strings.Repeat(" ", gap)+right)
	} else {
		lines = append(lines, left)
	}
	hdr := l.row(roleColhead.Render("category"), roleColhead.Render("tokens"), roleColhead.Render("used"),
		roleColhead.Render("share of used"), roleColhead.Render("window"))
	lines = append(lines, hdr)

	// provenanceNote is the "~ split est. via transcript" marker for a parent
	// whose children are transcript estimates, with the children's age when
	// they are more than a minute older than the envelope.
	provenanceNote := func(p breakdownCategory) string {
		note := roleEst.Render("~ split est. via transcript")
		if t1, ok1 := parseTS(p.ChildrenMeasuredAt); ok1 {
			if t0, ok0 := parseTS(b.MeasuredAt); ok0 && t0.Sub(t1) > time.Minute {
				note += roleUnit.Render(" · ") + ageText(ctx.now, t1)
			}
		}
		return note
	}
	// provenance is the note placed after the parent's window column when it
	// fits there; the caller falls back to a line of its own, so a wider
	// terminal never shows less.
	provenance := func(p breakdownCategory) string {
		suffix := "  " + provenanceNote(p)
		if tableW+dw(suffix) > W {
			return ""
		}
		return suffix
	}
	usedRow := func(c breakdownCategory, label string) string {
		share := scale(c.Tokens)
		numSt := fg(gradColor(ctx.profile, share))
		name := roleValue.Render(ellipsize(label, l.wn))
		return l.row(name, numSt.Bold(true).Render(tokCell(c.Tokens)), numSt.Render(pctStr(c.Tokens, usedTotal)),
			usedBar(ctx.profile, share, l.wb), numSt.Render(pctStr(c.Tokens, window)))
	}
	childRow := func(name string, tok int64, withBar bool) string {
		nm := roleEst.Render("  ~ ") + roleLabel.Render(ellipsize(name, l.wn-4))
		bar := ""
		if withBar {
			bar = childBar(ctx.profile, scale(tok), l.wb)
		}
		numSt := fg(gradColor(ctx.profile, scale(tok)))
		return l.row(nm, numSt.Render("~"+tokCell(tok)), numSt.Render(pctStr(tok, usedTotal)), bar, "")
	}

	// Used rows (with merge of the sub-1% tail).
	var small []breakdownCategory
	shown := used
	if o.mergeSmall {
		cut := len(used)
		for cut > 0 && usedTotal > 0 && float64(used[cut-1].Tokens)/float64(usedTotal) < 0.01 {
			cut--
		}
		if len(used)-cut >= 2 {
			shown, small = used[:cut], used[cut:]
		}
	}
	for _, c := range shown {
		kids := append([]breakdownCategory(nil), c.Children...)
		sortCats(kids)
		label := c.Name
		if o.noChildren && len(kids) > 0 {
			label = ellipsize(c.Name, l.wn-2) + " ▸"
		}
		line := usedRow(c, label)
		ownLine := ""
		if len(kids) > 0 && !o.noChildren {
			if suffix := provenance(c); suffix != "" {
				line += suffix
			} else if o.childMax < 0 {
				ownLine = "   " + provenanceNote(c)
			}
		}
		lines = append(lines, line)
		if o.noChildren {
			continue
		}
		if ownLine != "" {
			lines = append(lines, ownLine)
		}
		extra := kids
		if o.childMax >= 0 && len(kids) > o.childMax {
			extra = kids[:o.childMax]
			var rest int64
			for _, k := range kids[o.childMax:] {
				rest += k.Tokens
			}
			for _, k := range extra {
				lines = append(lines, childRow(k.Name, k.Tokens, true))
			}
			lines = append(lines, l.row(roleEst.Render("  ~ ")+roleLabel.Render(fmt.Sprintf("+%d more", len(kids)-o.childMax)),
				fg(gradColor(ctx.profile, scale(rest))).Render("~"+tokCell(rest)), fg(gradColor(ctx.profile, scale(rest))).Render(pctStr(rest, usedTotal)), "", ""))
			continue
		}
		for _, k := range extra {
			lines = append(lines, childRow(k.Name, k.Tokens, true))
		}
	}
	if len(small) > 0 {
		var sum int64
		for _, c := range small {
			sum += c.Tokens
		}
		lines = append(lines, usedRow(breakdownCategory{Tokens: sum}, fmt.Sprintf("+%d smaller", len(small))))
	}

	// Rule + window-scale rows.
	if len(buffer)+len(free)+len(deferred)+len(unknown) > 0 {
		lines = append(lines, " "+roleRule.Render(strings.Repeat("─", tableW-1)))
	}
	for _, c := range buffer {
		frac := 0.0
		if window > 0 {
			frac = float64(c.Tokens) / float64(window)
		}
		lines = append(lines, l.row(roleLabel.Render(ellipsize(c.Name, l.wn)), roleValueDim.Render(tokCell(c.Tokens)), "",
			bufferBar(frac, l.wb), roleUnit.Render(pctStr(c.Tokens, window))))
	}
	for _, c := range free {
		fill, frac := 0.0, 0.0
		if window > 0 {
			frac = float64(c.Tokens) / float64(window)
			fill = 1 - frac
		}
		st := fg(fillColor(ctx.profile, fill))
		lines = append(lines, l.row(roleValue.Render(ellipsize(c.Name, l.wn)), st.Bold(true).Render(tokCell(c.Tokens)), "",
			flatBar(st, frac, l.wb), st.Bold(true).Render(pctStr(c.Tokens, window))))
	}
	dimRow := func(name string, tok int64, tag string) string {
		return l.row(roleUnit.Render(ellipsize(name, l.wn)), roleUnit.Render(tokCell(tok)), "", roleUnit.Render(tag), "")
	}
	if o.mergeDeferred && len(deferred) > 1 {
		var sum int64
		for _, c := range deferred {
			sum += c.Tokens
		}
		lines = append(lines, dimRow(fmt.Sprintf("deferred (%d)", len(deferred)), sum, "not loaded"))
	} else {
		for _, c := range deferred {
			lines = append(lines, dimRow(c.Name, c.Tokens, "not loaded"))
		}
	}
	for _, c := range unknown {
		lines = append(lines, dimRow(c.Name, c.Tokens, c.Kind))
	}
	return lines, tableW
}

// --- tool calls ---

type toolEntry struct {
	name  string
	count int64
}

func toolEntries(raw *string) []toolEntry {
	if raw == nil {
		return nil
	}
	nums, _, ok := numericObject(*raw)
	if !ok {
		return nil
	}
	out := make([]toolEntry, 0, len(nums))
	for _, n := range nums {
		out = append(out, toolEntry{n.k, int64(n.v)})
	}
	return out
}

func detailToolCount(in detailInput) int {
	if in.snap == nil {
		return 0
	}
	return len(toolEntries(in.snap.ToolCallCountsJSON))
}

func detailSideBySide(in detailInput, width int) bool {
	if width < detailSideBySideMin || in.snap == nil {
		return false
	}
	return parseContextBreakdown(in.snap.ContextBreakdown) != nil && detailToolCount(in) > 0
}

// shortToolName splits an MCP tool name into a shortened server and tool.
func shortToolName(raw string) (server, tool string) {
	if !strings.HasPrefix(raw, "mcp__") {
		return "", raw
	}
	rest := strings.TrimPrefix(raw, "mcp__")
	i := strings.Index(rest, "__")
	if i < 0 {
		return "", rest
	}
	server, tool = rest[:i], rest[i+2:]
	server = strings.TrimPrefix(server, "claude_ai_")
	if strings.HasPrefix(server, "plugin_") {
		if j := strings.Index(server[len("plugin_"):], "_"); j >= 0 {
			server = server[len("plugin_")+j+1:]
		}
	}
	// "wms·wms_setFocus" -> "wms·setFocus": drop a tool prefix that repeats
	// the server.
	if server != "" && strings.HasPrefix(tool, server+"_") && len(tool) > len(server)+1 && tool[len(server)+1] != '_' {
		tool = tool[len(server)+1:]
	}
	return server, tool
}

// toolNameCell fits "server·tool" into w cells. The server is shortened first,
// down to 4 cells plus an ellipsis, so the tool name stays intact; if even that
// cannot hold the tool, the server is dropped and the tool alone is clipped.
// Never both halves.
func toolNameCell(raw string, w int) string {
	server, tool := shortToolName(raw)
	if server == "" {
		return roleValue.Render(ellipsize(tool, w))
	}
	tl := dw(tool)
	if dw(server)+1+tl <= w {
		return roleLabel.Render(server+"·") + roleValue.Render(tool)
	}
	if budget := w - 1 - tl; budget >= 5 {
		return roleLabel.Render(ellipsize(server, budget)+"·") + roleValue.Render(tool)
	}
	return roleValue.Render(ellipsize(tool, w))
}

func toolScopeLabel(scope string) string {
	if scope == "host" {
		return roleWarn.Render("host-wide · since hookd start")
	}
	return roleUnit.Render("this session")
}

// toolColumns sizes the tool table from the width available to it: the name
// column grows (up to 32) before the bar does (up to 12).
func toolColumns(avail int, side bool) (nameW, barW int, showBar bool) {
	minName, minBar := 24, 12
	if side {
		minName, minBar = 20, 8
	}
	showBar = avail >= 60 || side
	if !showBar {
		return clampInt(avail-15, 12, 32), 0, false
	}
	nameW = clampInt(avail-17-minBar, minName, 32)
	barW = clampInt(avail-17-nameW, minBar, 12)
	return nameW, barW, true
}

func renderTools(entries []toolEntry, scope string, avail int, side bool, maxLines int, o collapse, p termenv.Profile) []string {
	nameW, barW, showBar := toolColumns(avail, side)
	var total int64
	for _, e := range entries {
		total = addSat(total, e.count)
	}
	title := " " + roleHeading.Render("TOOL CALLS") + "  " + toolScopeLabel(scope)
	if callsStart := 1 + nameW + 2; dw(title) < callsStart {
		title += strings.Repeat(" ", callsStart-dw(title)) + roleColhead.Render("calls")
		if showBar {
			title += strings.Repeat(" ", 2+barW+2) + roleColhead.Render("share")
		}
	}
	lines := []string{title}
	n := len(entries)
	rows := n
	withMore := false
	if o.toolMax >= 0 && o.toolMax < n {
		rows, withMore = o.toolMax, true
	}
	if maxLines > 0 {
		need := 1 + n
		if n >= 2 {
			need++
		}
		if need > maxLines {
			rows = maxLines - 2
			if rows < 3 {
				rows = 3
			}
			if rows > n {
				rows = n
			}
			withMore = rows < n
		}
	}
	shareOf := func(c int64) float64 {
		if total <= 0 {
			return 0
		}
		return float64(c) / float64(total)
	}
	for _, e := range entries[:rows] {
		share := shareOf(e.count)
		numSt := fg(gradColor(p, share))
		line := " " + padL(toolNameCell(e.name, nameW), nameW) + "  " + padR(numSt.Bold(true).Render(tokCell(e.count)), 5)
		if showBar {
			line += "  " + usedBar(p, share, barW)
		}
		line += "  " + padR(numSt.Render(fmt.Sprintf("%d%%", int(math.Round(share*100)))), 5)
		lines = append(lines, line)
	}
	if withMore {
		var rest int64
		for _, e := range entries[rows:] {
			rest = addSat(rest, e.count)
		}
		share := shareOf(rest)
		numSt := fg(gradColor(p, share))
		line := " " + padL(roleLabel.Render(fmt.Sprintf("+%d more", n-rows)), nameW) + "  " + padR(numSt.Bold(true).Render(tokCell(rest)), 5)
		if showBar {
			line += "  " + strings.Repeat(" ", barW)
		}
		line += "  " + padR(numSt.Render(fmt.Sprintf("%d%%", int(math.Round(share*100)))), 5)
		lines = append(lines, line)
	}
	if rows+boolInt(withMore) >= 2 && !withMore && o.toolMax < 0 {
		lines = append(lines, " "+padL(roleLabel.Render("total"), nameW)+"  "+padR(roleNum.Render(tokCell(total)), 5))
	}
	return lines
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// plainToolName is the unclipped "server·tool" form for one-line lists.
func plainToolName(raw string) string {
	server, tool := shortToolName(raw)
	if server == "" {
		return roleValue.Render(tool)
	}
	return roleLabel.Render(server+"·") + roleValue.Render(tool)
}

func toolsOneLine(entries []toolEntry, width int) string {
	var parts []string
	prefix := " " + roleLabel.Render(fmt.Sprintf("%-9s", "tools")) + " "
	avail := width - dw(prefix)
	used := 0
	for i, e := range entries {
		part := plainToolName(e.name) + " " + roleNum.Render(tokCell(e.count))
		more := ""
		if rest := len(entries) - i - 1; rest > 0 {
			more = roleUnit.Render(" · ") + roleLabel.Render(fmt.Sprintf("+%d more", rest))
		}
		sep := 0
		if len(parts) > 0 {
			sep = 3
		}
		if used+sep+dw(part)+dw(more) > avail && len(parts) > 0 {
			parts = append(parts, roleLabel.Render(fmt.Sprintf("+%d more", len(entries)-i)))
			break
		}
		parts = append(parts, part)
		used += sep + dw(part)
	}
	return prefix + strings.Join(parts, roleUnit.Render(" · "))
}

// --- assembly ---

func buildDetail(in detailInput, width int, ctx detailCtx, o collapse) []string {
	var lines []string
	if in.snapErr != nil {
		lines = append(lines, " "+roleError.Render("snapshot fetch failed: "+stripControl(in.snapErr.Error())))
	}
	lines = append(lines, gridLines(in, width, ctx, o.slimGrid)...)
	if in.rosterID == "" || in.snap == nil {
		lines = append(lines, "")
		msg := "loading snapshot…"
		if in.rosterID == "" {
			msg = "no snapshot: agent has no roster binding"
		}
		lines = append(lines, " "+roleUnit.Render(msg))
		return lines
	}
	s := in.snap
	bd := parseContextBreakdown(s.ContextBreakdown)
	comp := parseComposition(s.CompositionJSON)
	barW := summaryBarW(s, comp, width, ctx)
	lines = append(lines, contextLine(s, bd, width, barW, ctx))
	if comp != nil && !o.noMix {
		lines = append(lines, mixLine(comp, width, barW, ctx))
	}
	lines = append(lines, "")

	entries := toolEntries(s.ToolCallCountsJSON)
	side := detailSideBySide(in, width)
	W := width
	if side {
		W = width - 2 - detailToolSideW
	}
	var bdLines []string
	bdW := 0
	if bd != nil {
		bdLines, bdW = renderBreakdown(bd, W, ctx, o)
		for _, l := range bdLines {
			if n := dw(l); n > bdW {
				bdW = n // a provenance note can extend a row past the table
			}
		}
	} else if s.ContextSource != "" {
		bdLines = []string{" " + roleLabel.Render("context source") + " " + roleValue.Render(stripControl(s.ContextSource))}
	}

	scope := s.ToolCountsScope
	switch {
	case len(entries) == 0:
		lines = append(lines, bdLines...)
	case o.toolsOneLine:
		lines = append(lines, bdLines...)
		lines = append(lines, toolsOneLine(entries, width))
	case side:
		tl := renderTools(entries, scope, width-bdW-2, true, len(bdLines), o, ctx.profile)
		n := len(bdLines)
		if len(tl) > n {
			n = len(tl)
		}
		for i := 0; i < n; i++ {
			l, r := "", ""
			if i < len(bdLines) {
				l = bdLines[i]
			}
			if i < len(tl) {
				r = tl[i]
			}
			lines = append(lines, padL(l, bdW)+"  "+r)
		}
	default:
		lines = append(lines, bdLines...)
		if len(bdLines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, renderTools(entries, scope, width, false, 0, o, ctx.profile)...)
	}
	if s.FidelityNotes != nil && *s.FidelityNotes != "" {
		lines = append(lines, " "+roleUnit.Render("~ "+stripControl(*s.FidelityNotes)))
	}
	return lines
}
