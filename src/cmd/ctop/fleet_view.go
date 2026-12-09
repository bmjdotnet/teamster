package main

import (
	"fmt"
	"math"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/bmjdotnet/teamster/internal/tui"
)

// fleetModel is the Fleet view's own state: its cursor over the derived
// forest row list (see fleetForestRows — team header rows plus their
// nested members), independent of the health view's own session
// collapse/expand state. AGE reads straight from
// agentsModel.activityTsFor (see renderAgentRow) — no separate first-seen
// tracking of its own. flat toggles the whole forest off ("t" key): the
// pure AgentAF flat list, headers gone, lineage kept as a dim ↳parent
// suffix. collapsed tracks which teams the operator has folded to just
// their header row ("enter"), keyed by sessionID — default (absent) is
// expanded, per operator decision 2026-07-13.
type fleetModel struct {
	cursor    int
	cursorKey string // fleetRow.selectionKey() under the cursor, reconciled against row reorders
	flat      bool   // "t" toggle: true = no headers/indentation, ↳parent suffix instead
	collapsed map[string]bool
	// detailOpen: "d" replaces the activity log with the snapshot detail
	// (context breakdown etc.) of the agent row under the cursor.
	detailOpen bool
	// mailOpen: "m" replaces the activity log with the agent's pending mail
	// (read-only peek). Mutually exclusive with detailOpen.
	mailOpen bool
}

// tallPane reports whether an alternate pane (detail or mail) replaces the log.
func (a *fleetModel) tallPane() bool { return a.detailOpen || a.mailOpen }

// reconcile returns the cursor index for the current row order: the row
// matching cursorKey if it still exists, else the stored index clamped.
func (a *fleetModel) reconcile(rows []fleetRow) int {
	if a.cursorKey != "" {
		for i, r := range rows {
			if r.selectionKey() == a.cursorKey {
				return i
			}
		}
	}
	if a.cursor >= len(rows) {
		return 0
	}
	return a.cursor
}

// setCursor commits a new cursor position, re-deriving cursorKey so the
// selection survives the next poll's reordering.
func (a *fleetModel) setCursor(rows []fleetRow, idx int) {
	a.cursor = idx
	if idx >= 0 && idx < len(rows) {
		a.cursorKey = rows[idx].selectionKey()
	} else {
		a.cursorKey = ""
	}
}

// --- spawn-tree derivation ---

// fleetRow is one display line of the Fleet view's derived forest: a team
// header, or an agent with its lineage decoration. For agent rows, prefix
// is the plain uncolored connector ("├" member, "│ ├─" spawn, "↳" orphan)
// and suffix is flat mode's " ↳parent" annotation — both render dim
// inside the AGENT cell; at most one is ever set. Header rows carry the
// team identity and their visible members for aggregate rendering; agent
// is the group's lead there (runtime-icon source).
type fleetRow struct {
	agent       Agent
	prefix      string
	suffix      string
	teamMaxCost float64 // agent rows only: highest SessionCostUSD among this row's group, for the COST column's per-group green gradient

	isHeader  bool
	sessionID string  // header only: collapse key + cursor identity
	label     string  // header only: "#team" (·prefix8-disambiguated) or sessionAlias fallback
	focus     string  // header only: objective text, "" to omit the bracket
	members   []Agent // header only: visible member rows, for aggregates
	collapsed bool    // header only
}

// selectionKey is the cursor identity for a row: headers key by session
// (View 1's "session:<id>" convention), agents by their SelectionKey — so
// the cursor survives polls, collapses, and tree/flat toggles.
func (fr fleetRow) selectionKey() string {
	if fr.isHeader {
		return "session:" + fr.sessionID
	}
	return fr.agent.SelectionKey()
}

// fleetMaxTreeDepth caps the indentation depth: rows nested deeper keep
// their branch glyph but render at this depth, so a runaway spawn chain
// can't push names out of the AGENT column.
const fleetMaxTreeDepth = 3

// fleetIsLead reports whether a is a session lead — by roster relationship
// when labeled, else by the lead's defining empty agent_name.
func fleetIsLead(a Agent) bool {
	return a.Relationship == "lead" || a.AgentName == ""
}

// fleetWantsNest reports whether r should nest beneath its spawner rather
// than sit top-level. Labeling-robust by design: relationship=="subagent"
// nests wherever hookd's Gate 1 refinement labels one; any row whose
// parent_ref resolves to a visible row nests beneath it (operator
// correction 2026-07-14 — a teammate's parent being the lead no longer
// exempts it from nesting: the lead is the tree's sole root, every
// teammate and its own Agent-tool spawns nest beneath it).
func fleetWantsNest(r Agent, parent *Agent) bool {
	if r.Relationship == "subagent" {
		return true
	}
	return parent != nil
}

// fleetConnector renders the plain tree-lineage prefix for a nested row.
// cont holds one continuation flag per ancestor level (true = that
// ancestor has more siblings below it, so its guide line "│" continues).
// Depth beyond maxDepth drops the INNER continuation cells (those
// between the outermost maxDepth-1 ancestors and the row itself): the
// outer guides must survive so a later sibling of an outer ancestor still
// has its "│" drawn, and the row keeps its own branch glyph. dashed picks the
// branch glyph style: team members (lead/teammates) render dash-less
// ("├"/"└") regardless of nesting depth, Agent-tool spawns render dashed
// ("├─"/"└─") — the glyph is how the view tells a durable team member
// from an ephemeral spawn, independent of how deep either is nested.
func fleetConnector(cont []bool, orphan, dashed bool, maxDepth int) string {
	if orphan {
		return "↳"
	}
	if len(cont) == 0 {
		return ""
	}
	if len(cont) > maxDepth {
		clamped := append([]bool{}, cont[:maxDepth-1]...)
		cont = append(clamped, cont[len(cont)-1])
	}
	var b strings.Builder
	for _, c := range cont[:len(cont)-1] {
		if c {
			b.WriteString("│ ")
		} else {
			b.WriteString("  ")
		}
	}
	branch := "└"
	if cont[len(cont)-1] {
		branch = "├"
	}
	if dashed {
		branch += "─"
	}
	b.WriteString(branch)
	return b.String()
}

// fleetTreeRows derives the Fleet view's display list from the
// already-sorted flat agent list. Tree mode (flat=false): top-level rows
// (leads, teammates, peers — anything that doesn't nest per
// fleetWantsNest) keep the input's sort order; each parent's children are
// pulled up directly beneath it, ordered among themselves by that same
// sort. A row that should nest but whose parent_ref doesn't resolve to a
// visible row is promoted to top level with the "↳" orphan marker — a
// child never disappears just because its parent did. Rows unreachable
// from any top-level root (a parent_ref cycle — bad data) are promoted
// the same way rather than dropped or looped on. Flat mode: input order
// untouched, nested-eligible rows annotated with a " ↳parent" suffix
// instead.
func fleetTreeRows(rows []Agent, flat bool) []fleetRow {
	return fleetTreeBuild(rows, flat, false)
}

// fleetTreeBuild is fleetTreeRows with an optional team-header mode. With
// teamRoot, every top-level row is the header's direct child: it renders
// the header connector ("├"/"└", plus "↳" for an orphaned subagent) as
// level one of the SAME continuation-flag chain its descendants use, so a
// non-last root's guide lands in the root's own branch column and the
// tree is built in one pass with a single unit (a 2-cell guide cell).
func fleetTreeBuild(rows []Agent, flat, teamRoot bool) []fleetRow {
	byRoster := make(map[string]int, len(rows))
	for i, r := range rows {
		if r.RosterID != nil && *r.RosterID != "" {
			byRoster[*r.RosterID] = i
		}
	}
	parentIdx := func(r Agent) (int, bool) {
		if r.ParentRef == nil || *r.ParentRef == "" {
			return 0, false
		}
		i, ok := byRoster[*r.ParentRef]
		return i, ok
	}

	if flat {
		out := make([]fleetRow, 0, len(rows))
		for _, r := range rows {
			var parent *Agent
			if pi, ok := parentIdx(r); ok {
				parent = &rows[pi]
			}
			switch {
			case !fleetWantsNest(r, parent):
				out = append(out, fleetRow{agent: r})
			case parent == nil:
				out = append(out, fleetRow{agent: r, prefix: "↳"})
			default:
				pname := strings.TrimPrefix(parent.AgentName, "@")
				if pname == "" {
					pname = "lead"
				}
				out = append(out, fleetRow{agent: r, suffix: " ↳" + pname})
			}
		}
		return out
	}

	children := make(map[int][]int)
	orphan := make(map[int]bool)
	var roots []int
	for i, r := range rows {
		pi, ok := parentIdx(r)
		var parent *Agent
		if ok {
			parent = &rows[pi]
		}
		switch {
		case !fleetWantsNest(r, parent):
			roots = append(roots, i)
		case parent == nil:
			orphan[i] = true
			roots = append(roots, i)
		default:
			children[pi] = append(children[pi], i)
		}
	}

	out := make([]fleetRow, 0, len(rows))
	emitted := make(map[int]bool, len(rows))
	maxDepth := fleetMaxTreeDepth
	if teamRoot {
		maxDepth++
	}
	var walk func(i int, cont []bool)
	walk = func(i int, cont []bool) {
		if emitted[i] {
			return
		}
		emitted[i] = true
		var prefix string
		if teamRoot && len(cont) == 1 {
			prefix = fleetConnector(cont, false, false, maxDepth)
			if orphan[i] {
				prefix += "↳"
			}
		} else {
			prefix = fleetConnector(cont, orphan[i], rows[i].Relationship == "subagent", maxDepth)
		}
		out = append(out, fleetRow{agent: rows[i], prefix: prefix})
		kids := children[i]
		for k, ci := range kids {
			next := append(append([]bool{}, cont...), k < len(kids)-1)
			walk(ci, next)
		}
	}
	rootCont := func(more bool) []bool {
		if teamRoot {
			return []bool{more}
		}
		return nil
	}
	for k, i := range roots {
		walk(i, rootCont(k < len(roots)-1))
	}
	for i := range rows { // cycle fallback — see doc comment
		if !emitted[i] {
			orphan[i] = true
			walk(i, rootCont(false))
		}
	}
	return out
}

// fleetDisplayName is the AGENT-cell name for a row — shared by
// renderAgentRow and fleetAgentColWidth so the width calc can never
// disagree with the render. The lead renders "@lead" (operator decision
// 2026-07-13): under the v2 forest it's a member row among members, and
// the @ keeps the member column visually uniform.
func fleetDisplayName(r Agent) string {
	if r.AgentName == "" {
		return "@lead"
	}
	if !strings.HasPrefix(r.AgentName, "@") {
		return "@" + r.AgentName
	}
	return r.AgentName
}

// fleetRowName is fleetDisplayName applied to a row's agent.
func fleetRowName(fr fleetRow) string {
	return fleetDisplayName(fr.agent)
}

// fleetAgentColWidth sizes the AGENT column for the derived row list:
// widest prefix+name+suffix among agent rows (headers are free-flow and
// don't participate), floor 8, cap 18 (up from the AGENT view's 12 — tree
// indentation needs the extra room; ACTIVITY absorbs the difference via
// fleetLayoutFor's remainder budgeting).
func fleetAgentColWidth(rows []fleetRow) int {
	w := 8
	for _, fr := range rows {
		if fr.isHeader {
			continue
		}
		n := lipgloss.Width(fr.prefix) + lipgloss.Width(fleetRowName(fr)) + lipgloss.Width(fr.suffix)
		if n > w {
			w = n
		}
	}
	if w > 18 {
		w = 18
	}
	return w
}

// --- team forest derivation (v2) ---

// fleetTeamMemberRows converts one team's v1 spawn tree into member-level
// rows for the v2 header display. The lead is the header's child and every
// teammate and its Agent-tool spawns nest beneath it via fleetTreeBuild's
// team-root mode: the header connector is level one of the same
// continuation chain as the descendants, so guides are column-continuous
// and an outer ancestor's guide survives past the depth cap.
//
// Display-only fallback: a teammate with NO parent_ref (in-process
// teammates are registered that way) is treated as a child of the lead
// rather than a second header-level root. Subagents keep their real
// parent, and a parent_ref that is set but unresolvable still promotes
// the row (a "↳" orphan for subagents). The input slice is not mutated.
func fleetTeamMemberRows(rows []Agent) []fleetRow {
	return fleetTreeBuild(fleetNestNullParentTeammates(rows), false, true)
}

// fleetNestNullParentTeammates returns rows with every NULL-parent
// teammate of the lead's own session re-parented (in a copy) to the lead. No-op when the
// lead is absent or has no roster id to point at.
func fleetNestNullParentTeammates(rows []Agent) []Agent {
	var leadRef *string
	var leadSession string
	for _, r := range rows {
		if fleetIsLead(r) && r.RosterID != nil && *r.RosterID != "" {
			leadRef, leadSession = r.RosterID, r.SessionID
			break
		}
	}
	if leadRef == nil {
		return rows
	}
	out := make([]Agent, len(rows))
	copy(out, rows)
	for i, r := range out {
		if r.Relationship == "teammate" && r.SessionID == leadSession && (r.ParentRef == nil || *r.ParentRef == "") && r.RosterID != leadRef {
			out[i].ParentRef = leadRef
		}
	}
	return out
}

// fleetTeamAggregates sums the header row's token totals across a team's
// visible members. Cost is NOT summed here (operator decision 2026-07-13):
// summing per-agent SessionCostUSD across only the currently-VISIBLE gauge
// rows silently drops any teammate swept for going idle >2h, or closed
// before a pricing-table fix ever re-priced their frozen row — see
// renderTeamHeaderRow, which instead reads the lead's SessionTotalCostUSD
// (a durable token_ledger SUM covering every agent_name for the session,
// swept or not).
func fleetTeamAggregates(members []Agent) (in, out int64) {
	for _, r := range members {
		in += r.TokensInTotal
		out += r.TokensOutTotal
	}
	return in, out
}

// maxSessionCost returns the highest SessionCostUSD among rows — the COST
// column gradient's comparison ceiling within a team (see fleetRow.teamMaxCost).
func maxSessionCost(rows []Agent) float64 {
	var max float64
	for _, r := range rows {
		if r.SessionCostUSD > max {
			max = r.SessionCostUSD
		}
	}
	return max
}

// teamRuntimeState is the header glyph's state: the worst state among the
// lead and its members (critical > warning > normal > idle), so a team is
// grey only when every member is idle or closed.
func (v fleetView) teamRuntimeState(fr fleetRow) runtimeState {
	state := runtimeStateFor(fr.agent.Liveness, fr.agent.PressureLevel, v.m.agents.isInactive(fr.agent))
	for _, a := range fr.members {
		if st := runtimeStateFor(a.Liveness, a.PressureLevel, v.m.agents.isInactive(a)); st > state {
			state = st
		}
	}
	return state
}

// fleetForestRows derives the v2 display list: one header row per session
// (recency-ordered — groups arrive already sorted by agentsModel), its
// members and spawns nested beneath unless collapsed. EVERY session gets a
// header (operator correction 2026-07-13: every session is a grouping unit,
// including a bare single-agent one — the earlier "solo sessions get no
// header" rule was wrong) — a teamless solo session is labeled
// "solo·<prefix8>" with its own focus in the bracket, a teamless
// MULTI-agent session is labeled via sessionAlias's fallback chain (whose
// label already embeds a truncated focus, so no separate bracket). Two
// sessions sharing a team name are disambiguated with a ·<prefix8> label
// suffix from the second onward. Flat mode bypasses the forest entirely:
// v1's flat list over every visible agent, in group order.
func fleetForestRows(groups []agentGroup, collapsed map[string]bool, flat bool) []fleetRow {
	if flat {
		// No team boundaries survive the flatten, so the COST gradient's
		// comparison group widens to every visible agent.
		visible := fleetVisibleRows(flattenGroups(groups))
		maxCost := maxSessionCost(visible)
		rows := fleetTreeRows(visible, true)
		for i := range rows {
			rows[i].teamMaxCost = maxCost
		}
		return rows
	}

	seenTeam := make(map[string]int)
	var out []fleetRow
	for _, g := range groups {
		rows := fleetVisibleRows(g.rows)
		if len(rows) == 0 {
			continue
		}
		lead := rows[0] // lead-first per sortGroupMembers/pinLeadsFirst
		maxCost := maxSessionCost(rows)

		team := lead.TeamName
		var label, focus string
		switch {
		case team != "":
			label = "#" + team
			if seenTeam[team] > 0 {
				label += "·" + sessionPrefix8(g.sessionID)
			}
			seenTeam[team]++
		case len(rows) > 1:
			label = sessionAlias("", g.sessionID, true, lead.CurrentFocus)
		default:
			label = sessionAlias("", g.sessionID, false, lead.CurrentFocus)
		}
		// The goal column is the hub-resolved strategic outcome title only
		// (R8) — never the free-text focus, which sessionAlias may already
		// have folded into the label.
		focus = sanitizeActivity(lead.SessionGoal)

		out = append(out, fleetRow{
			agent:     lead,
			isHeader:  true,
			sessionID: g.sessionID,
			label:     label,
			focus:     focus,
			members:   rows,
			collapsed: collapsed[g.sessionID],
		})
		if !collapsed[g.sessionID] {
			members := fleetTeamMemberRows(rows)
			for i := range members {
				members[i].teamMaxCost = maxCost
			}
			out = append(out, members...)
		}
	}
	return out
}

// --- CTX gradient ---

// ctxGradientAnchors are the interpolation stops for the Fleet view's CTX
// temperature ramp: green at low fill through yellow and orange to red at
// high fill. Hues match the tui palette (ColorSuccess / #e3b341 /
// GitHub-orange / ColorError) rather than pure RGB primaries, so the view
// stays in-family with the rest of ctop.
var ctxGradientAnchors = []struct {
	pos float64
	rgb [3]int
}{
	{0.00, successRGB},               // #3fb950 green
	{0.45, [3]int{0xe3, 0xb3, 0x41}}, // #e3b341 yellow
	{0.70, [3]int{0xf0, 0x88, 0x3e}}, // #f0883e orange
	{0.90, errorRGB},                 // #f85149 red
}

// ctxGradientRGB interpolates the CTX ramp at fill (0..1, clamped). Unlike
// the health view's stepped ctxPctColor, this is a continuous truecolor
// blend — the Fleet view's percentage and bar shift smoothly from green
// toward red as pressure rises.
func ctxGradientRGB(fill float64) [3]int {
	if fill <= ctxGradientAnchors[0].pos {
		return ctxGradientAnchors[0].rgb
	}
	last := ctxGradientAnchors[len(ctxGradientAnchors)-1]
	if fill >= last.pos {
		return last.rgb
	}
	for i := 1; i < len(ctxGradientAnchors); i++ {
		lo, hi := ctxGradientAnchors[i-1], ctxGradientAnchors[i]
		if fill > hi.pos {
			continue
		}
		t := (fill - lo.pos) / (hi.pos - lo.pos)
		return [3]int{
			lo.rgb[0] + int(math.Round(t*float64(hi.rgb[0]-lo.rgb[0]))),
			lo.rgb[1] + int(math.Round(t*float64(hi.rgb[1]-lo.rgb[1]))),
			lo.rgb[2] + int(math.Round(t*float64(hi.rgb[2]-lo.rgb[2]))),
		}
	}
	return last.rgb
}

// --- AGE gradient ---

// fleetAgeTerminalRGB is the AGE column's color for a row that is NOT
// actively processing (idle/closed): a flat brown/dim-amber regardless of
// elapsed time — an idle agent's age isn't an urgency signal the way a
// long-running active turn's is, so it deliberately doesn't ramp.
var fleetAgeTerminalRGB = [3]int{139, 90, 43}

// fleetAgeGradientAnchors are the interpolation stops for the AGE column's
// active-state ramp, keyed on elapsed minutes rather than a 0..1 fraction
// (unlike ctxGradientAnchors): dim green while a turn is fresh, escalating
// through yellow and orange to red as it runs long. Same hue family as the
// CTX ramp, anchored at 5/10/15 minutes per operator spec.
var fleetAgeGradientAnchors = []struct {
	mins float64
	rgb  [3]int
}{
	{0, halveRGB(successRGB)},     // dim green
	{5, [3]int{0xe3, 0xb3, 0x41}}, // #e3b341 yellow
	{10, [3]int{0xf0, 0x88, 0x3e}}, // #f0883e orange
	{15, errorRGB},                // #f85149 red
}

// fleetAgeColor picks the AGE column's text color: fleetAgeTerminalRGB when
// the row isn't actively processing right now (see agentsModel.midTurnFor —
// the same signal the ACTIVITY dot's own blink keys on), else a continuous
// truecolor blend along fleetAgeGradientAnchors so a long-running active
// turn visibly heats up from green through red.
func fleetAgeColor(age time.Duration, isProcessing bool) [3]int {
	if !isProcessing {
		return fleetAgeTerminalRGB
	}
	mins := age.Minutes()
	if mins <= fleetAgeGradientAnchors[0].mins {
		return fleetAgeGradientAnchors[0].rgb
	}
	last := fleetAgeGradientAnchors[len(fleetAgeGradientAnchors)-1]
	if mins >= last.mins {
		return last.rgb
	}
	for i := 1; i < len(fleetAgeGradientAnchors); i++ {
		lo, hi := fleetAgeGradientAnchors[i-1], fleetAgeGradientAnchors[i]
		if mins > hi.mins {
			continue
		}
		t := (mins - lo.mins) / (hi.mins - lo.mins)
		return [3]int{
			lo.rgb[0] + int(math.Round(t*float64(hi.rgb[0]-lo.rgb[0]))),
			lo.rgb[1] + int(math.Round(t*float64(hi.rgb[1]-lo.rgb[1]))),
			lo.rgb[2] + int(math.Round(t*float64(hi.rgb[2]-lo.rgb[2]))),
		}
	}
	return last.rgb
}

// fleetCtxBarCells is the Fleet view's context-fill bar width.
const fleetCtxBarCells = 12

// fleetCtxBar renders the Fleet view's horizontal fill bar: each filled cell
// colored by the gradient at that cell's own position (so a hot bar reads
// green→red along its length), empty cells dim. Follows fillBar's
// convention for untrustworthy data: fill > 1.0 renders as a dim "--"
// instead of asserting a wrong number.
func fleetCtxBar(fill float64, dim rowDim) string {
	if fill > 1.0 {
		return padTrunc(unreliableFill(), fleetCtxBarCells)
	}
	if fill < 0 {
		fill = 0
	}
	filled := int(math.Round(fill * fleetCtxBarCells))
	var b strings.Builder
	for i := 0; i < filled; i++ {
		p := (float64(i) + 0.5) / fleetCtxBarCells
		b.WriteString(renderDim(ctxGradientRGB(p), "█", dim))
	}
	if filled < fleetCtxBarCells {
		b.WriteString(renderDim(dimGreyRGB, strings.Repeat("░", fleetCtxBarCells-filled), dim))
	}
	return b.String()
}

// fleetCtxBarFor greys out the bar when context is unavailable or stale.
func fleetCtxBarFor(fill float64, state telemetryState, dim rowDim) string {
	if state == telemetryFresh {
		return fleetCtxBar(fill, dim)
	}
	return renderDim(dimGreyRGB, strings.Repeat("░", fleetCtxBarCells), dim)
}

// fleetCostCellFor renders a member row's COST cell per telemetry state.
func fleetCostCellFor(r Agent, maxCost float64, state telemetryState, dim rowDim) string {
	if state == telemetryFresh {
		return fleetCostCell(r.SessionCostUSD, maxCost, false, dim)
	}
	return telemetryCell(state, metricRGB, fmtCost(r.SessionCostUSD), fleetCostW, dim)
}

// fleetModelAbbrev is the Fleet view's MODEL column: strip the "claude-"
// prefix only — no family-letter/version abbreviation — "claude-opus-4-6"
// -> "opus-4-6", "claude-sonnet-5" -> "sonnet-5" — and reorder Codex's
// "gpt-6.2-astra" to the same name-first shape, "astra-6.2". fleetModelW (16)
// fits every current name in full (longest, "codex-mini-5.1", is 14); anything longer hard-truncates (no
// ellipsis) but never mid-version-number (see truncModel). A "[1m]" suffix
// is dropped, the empty model and the codex-auto-review sentinel aside:
// empty renders "--", unrecognized shapes pass through as-is.
func fleetModelAbbrev(model string) string {
	if model == "" {
		return "--"
	}
	base := model
	if i := strings.Index(base, "[1m]"); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimPrefix(base, "claude-")
	if name, ver, ok := gptParts(base); ok {
		return gptFit(name, ver, fleetModelW)
	}
	return truncModel(base, fleetModelW)
}

// isDigit reports whether r is an ASCII digit — fleetModelAbbrev's and
// truncModel's only use, kept local rather than pulling in unicode for one check.
func isDigit(r rune) bool {
	return r >= '0' && r <= '9'
}

// --- view ---

// fleetHeaderTintDivisor darkens a team's EntityColor hash down to a
// background tint — dark enough to stay out of the way, but each team's
// own hue still shows through faintly so headers read as distinct rows
// rather than a single flat grey shared with (and easily confused for) the
// CTX bar's own dim grey (operator report 2026-07-13). /9 read as too dark
// to tell hues apart at a glance — human color perception loses saturation
// fast near-black — so this was raised to /6 (still subtle, per operator's
// own suggested range of /7-/6) for a visibly-tinted rather than
// visibly-grey header row. Raised again to /4 (operator request: colorize
// the team header better) so the header reads as a distinct band.
const fleetHeaderTintDivisor = 4

// fleetHeaderTintRGB derives a team header row's background tint from the
// same colorSrc that drives its label's foreground hash (see
// renderTeamHeaderRow) — correlating the two means a team's header
// background and its label color are always the same hue family, just at
// very different brightness.
func fleetHeaderTintRGB(colorSrc string) string {
	c := display.EntityColor(colorSrc, "")
	return display.BGRGB(uint8(c[0]/fleetHeaderTintDivisor), uint8(c[1]/fleetHeaderTintDivisor), uint8(c[2]/fleetHeaderTintDivisor))
}

// fleetView is View 4 — ctop's default screen (operator decision
// 2026-07-13): the multi-team fleet overview (v2 forest) — a slim global
// stats band, then one collapsible tree per session — a header row
// (runtime icon, session label + objective, BOLD durable session cost
// total) with its members (lead first, "├"/"└") and their Agent-tool spawns
// ("├─"/"└─", "│ " guides) nested beneath, every session getting a header
// including a bare solo one — a grand TOTAL footer, and a flowing activity
// log beneath it all (see fleetBodyHeights/View). It reads entirely from
// the root model's agents/activity data (m.agents.groups, m.activity) — no
// fetching of its own.
type fleetView struct{ m *model }

func (v fleetView) Title() string { return "fleet" }

func (v fleetView) KeyBindings() string {
	return "FLEET\n" +
		"  j/k, ↓/↑         move cursor\n" +
		"  g / G            first / last row\n" +
		"  enter            collapse/expand the team under the cursor\n" +
		"  s                cycle sort (pressure → fill → name → last-activity)\n" +
		"  r                cycle max-age filter\n" +
		"  t                toggle team tree / flat (↳parent) lineage\n" +
		"  d                toggle agent detail (context breakdown) in place of the log; esc closes\n" +
		"  PgUp / PgDn      scroll the open detail pane when it is taller than the pane\n" +
		"  m                show the agent's pending mail (read-only, oldest first) in place of the log;\n" +
		"                   PgUp / PgDn scroll, esc closes; viewing never marks mail delivered\n" +
		"  f                filter the activity log to the agent under the cursor (stays on it while\n" +
		"                   the cursor moves; f again or esc clears; esc first closes an open detail)\n" +
		"\n" +
		"ACTIVITY LOG (bottom) always follows live — switch to health (1) to scroll/pause/filter it"
}

// fleetRowsFor derives the view's current display list — the single
// derivation both Update (cursor math) and View (rendering) go through, so
// the two can never disagree about row order or membership.
func (v fleetView) fleetRowsFor() []fleetRow {
	return fleetForestRows(v.m.agents.groups, v.m.fleet.collapsed, v.m.fleet.flat)
}

func (v fleetView) Update(msg tea.Msg) (view, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return v, nil
	}
	rows := v.fleetRowsFor()
	idx := v.m.fleet.reconcile(rows)
	switch key.String() {
	case "j", "down":
		if idx < len(rows)-1 {
			idx++
		}
	case "k", "up":
		if idx > 0 {
			idx--
		}
	case "g":
		idx = 0
	case "G":
		if len(rows) > 0 {
			idx = len(rows) - 1
		}
	case "s":
		v.m.agents.cycleSort()
		rows = v.fleetRowsFor()
	case "r":
		v.m.agents.cycleAgePreset()
		rows = v.fleetRowsFor()
	case "t":
		v.m.fleet.flat = !v.m.fleet.flat
		rows = v.fleetRowsFor()
		// Re-reconcile by cursorKey so the highlight follows the SAME agent
		// to its new position in the reordered list, not the same index.
		idx = v.m.fleet.reconcile(rows)
	case "enter":
		// Collapse/expand the team header under the cursor. No-op on agent
		// rows and in flat mode (no headers to fold there).
		if idx < 0 || idx >= len(rows) || !rows[idx].isHeader {
			return v, nil
		}
		if v.m.fleet.collapsed == nil {
			v.m.fleet.collapsed = make(map[string]bool)
		}
		sid := rows[idx].sessionID
		v.m.fleet.collapsed[sid] = !v.m.fleet.collapsed[sid]
		rows = v.fleetRowsFor()
		idx = v.m.fleet.reconcile(rows)
	case "d":
		if idx < 0 || idx >= len(rows) || rows[idx].isHeader {
			return v, nil
		}
		if v.m.fleet.detailOpen {
			v.m.fleet.detailOpen = false
			v.m.detail.clear()
			return v, nil
		}
		v.m.fleet.closeMail(&v.m.mail)
		v.m.fleet.detailOpen = true
	case "m":
		if idx < 0 || idx >= len(rows) || rows[idx].isHeader {
			return v, nil
		}
		if v.m.fleet.mailOpen {
			v.m.fleet.closeMail(&v.m.mail)
			return v, nil
		}
		if v.m.fleet.detailOpen {
			v.m.fleet.detailOpen = false
			v.m.detail.clear()
		}
		v.m.fleet.mailOpen = true
	case "pgup", "pgdown":
		dir := 1
		if key.String() == "pgup" {
			dir = -1
		}
		if v.m.fleet.detailOpen {
			_, logH := fleetBodyHeightsFor(v.m.height-1, len(rows), true)
			v.m.detail.pageScroll(dir, v.m.width, logH-1)
		} else if v.m.fleet.mailOpen {
			_, logH := fleetBodyHeightsFor(v.m.height-1, len(rows), true)
			v.m.mail.pageScroll(dir, v.m.width, logH-1)
		}
		return v, nil
	case "f":
		// Pin the activity log to the agent under the cursor (or unpin). The
		// pin stays on that agent while the cursor moves: following the cursor
		// would make the log jump on every j/k, which is exactly when you are
		// scanning for the agent you want to read.
		if v.m.activity.agentFilter.active {
			v.m.activity.clearAgentFilter()
			return v, nil
		}
		if idx < 0 || idx >= len(rows) || rows[idx].isHeader {
			return v, nil
		}
		r := rows[idx].agent
		pin := agentFilter{active: true, root: v.m.agents.rootSession(r), name: fleetDisplayName(r), agentID: r.AgentID}
		v.m.activity.setAgentFilter(pin)
		// Backfill from the hub so the log refills even right after startup;
		// the buffer-only result is already on screen meanwhile.
		return v, v.m.agentHistoryCmd(pin)
	case "esc":
		// esc closes the detail pane first (back to the, possibly filtered,
		// log); a second esc clears the agent filter.
		if v.m.fleet.detailOpen {
			v.m.fleet.detailOpen = false
			v.m.detail.clear()
			return v, nil
		}
		if v.m.fleet.mailOpen {
			v.m.fleet.closeMail(&v.m.mail)
			return v, nil
		}
		if v.m.activity.agentFilter.active {
			v.m.activity.clearAgentFilter()
		}
		return v, nil
	default:
		return v, nil
	}
	if idx >= len(rows) {
		idx = 0
	}
	v.m.fleet.setCursor(rows, idx)
	return v, tea.Batch(v.syncDetail(rows, idx), v.syncMail(rows, idx))
}

// syncDetail points the open detail pane at the agent under the cursor and
// returns the snapshot fetch for it; a no-op when closed or on a header row.
func (v fleetView) syncDetail(rows []fleetRow, idx int) tea.Cmd {
	if !v.m.fleet.detailOpen || idx < 0 || idx >= len(rows) || rows[idx].isHeader {
		return nil
	}
	a := rows[idx].agent
	if v.m.detail.selectedRow != nil && v.m.detail.selectedRow.SelectionKey() == a.SelectionKey() {
		return nil
	}
	v.m.detail.selectAgent(a)
	if v.m.detail.rosterID == "" {
		return nil
	}
	return v.m.fetchSnapshotCmd(v.m.detail.rosterID)
}

// syncMail points the open mail pane at the agent under the cursor and returns
// its fetch; a no-op when closed or on a header row.
func (v fleetView) syncMail(rows []fleetRow, idx int) tea.Cmd {
	if !v.m.fleet.mailOpen || idx < 0 || idx >= len(rows) || rows[idx].isHeader {
		return nil
	}
	a := rows[idx].agent
	if v.m.mail.selectedRow != nil && v.m.mail.selectedRow.SelectionKey() == a.SelectionKey() {
		return nil
	}
	v.m.mail.selectAgent(a)
	if v.m.mail.rosterID == "" {
		return nil
	}
	return v.m.fetchMailCmd(v.m.mail.rosterID)
}

// closeMail shuts the mail pane and drops its data.
func (a *fleetModel) closeMail(mm *mailModel) {
	a.mailOpen = false
	mm.clear()
}

// fleetVisibleRows drops the "@" ghost agent — an unnamed subagent spawn
// with no real identity, all-zero metrics — from the Fleet view's flat
// agent list. Fleet-view scoped only (a filtered copy, not a mutation of
// m.agents.rows): the AGENT view's session-grouped grid is unaffected.
func fleetVisibleRows(rows []Agent) []Agent {
	out := make([]Agent, 0, len(rows))
	for _, r := range rows {
		if r.AgentName == "@" {
			continue
		}
		out = append(out, r)
	}
	return out
}

// headerBand renders the view's full-width top strip — GLOBAL stats only
// (agent count, dispatch count, burn rate): team identity and focus moved
// into the in-grid team header rows (v2 forest), so repeating them here
// would be dead weight. Plain foreground colors on the default terminal
// background.
func (v fleetView) headerBand(width int, now time.Time) string {
	m := v.m
	rows := fleetVisibleRows(m.agents.rows)

	active, dispatched := 0, 0
	for _, r := range rows {
		if r.Liveness == "live" || r.Liveness == "idle" {
			active++
		}
		if m.agents.midTurnFor(r, now) {
			dispatched++
		}
	}

	dStyle := lipgloss.NewStyle().Foreground(tui.ColorDim)
	if dispatched > 0 {
		dStyle = lipgloss.NewStyle().Bold(true).Foreground(tui.ColorSuccess)
	}
	parts := []string{
		lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#e3b341")).Render("fleet"),
		fmt.Sprintf("Agents: %d of %d", active, len(rows)),
		dStyle.Render(fmt.Sprintf("D:%d", dispatched)),
	}

	burn := "C:—/hr"
	if rate, ok := burnRate(m.costHistory, now); ok {
		burn = fmt.Sprintf("C:$%.2f/hr", rate)
	}
	right := lipgloss.NewStyle().Foreground(tui.ColorMetric).Render(burn)

	left := " " + strings.Join(parts, "  ")
	gap := width - lipgloss.Width(left) - lipgloss.Width(right) - 1
	if gap < 1 {
		gap = 1
	}
	line := display.TruncateLine(left+strings.Repeat(" ", gap)+right+" ", width)
	return padTrunc(line, width)
}

// fleetColSet is the Fleet view's width-degradation ladder: the CTX bar drops
// first — the dots/model/name/age/activity/economics core survives down to
// model.View's own 40-col floor.
type fleetColSet struct {
	bar  bool
	mail bool
}

func fleetColumnsForWidth(w int) fleetColSet {
	return fleetColSet{bar: w >= 80, mail: w >= 80}
}

const (
	fleetActivityDotW = 2 // activityGlyph's glyph + its own baked-in trailing space
	fleetModelW       = 16 // the freed runtime-glyph column went to the model; fits every real model in full
	fleetCtxW         = 4
	fleetCostW        = 5
	fleetTokW         = 5
	fleetAgeW         = 4
	fleetMailW        = 4 // queued-mail count: up to 3 digits plus a STOP flag
)

// fleetMinActivityW is the floor ACTIVITY is allowed to shrink to (see
// fleetLayoutFor's squeeze step) before the CTX bar gets dropped to free up
// more room — below this, a truncated activity string reads as noise, not
// information.
const fleetMinActivityW = 20

// fleetLayout is the Fleet view's per-render column-width budget: every
// column is fixed except ACTIVITY, whose width is whatever's left over
// after every other column and gap is subtracted from the panel width —
// computed once per View() call and threaded into the header/row/total
// renderers so they can never disagree about where ACTIVITY ends and the
// economics block begins.
type fleetLayout struct {
	agentW     int // AGENT column — agentsModel.agentColWidth()'s existing dynamic sizing
	activityW  int // ACTIVITY text budget — the remainder after fixed columns+gaps
	totalFixed int // sum of every fixed column+gap (excludes ACTIVITY) — width - totalFixed == activityW, clamped at 0
}

// fleetFixedWidth sums every column and gap in one row EXCEPT the ACTIVITY
// text — literally the same separators fleetAssemble concatenates, so the
// two must be kept in sync by construction.
func fleetFixedWidth(agentW int, bar, mail bool) int {
	w := 1 /* marker */ + fleetModelW + 1 /* sep */ +
		fleetActivityDotW + agentW + 2 /* sep */ +
		fleetAgeW + 2 /* sep before activity */ + 2 /* sep after activity */ +
		fleetCtxW + 2 /* sep */ + fleetCostW + 1 /* sep */ + fleetTokW + 1 /* sep */ + fleetTokW
	if bar {
		w += 1 + fleetCtxBarCells // " " + bar
	}
	if mail {
		w += 1 + fleetMailW // " " + mail
	}
	return w
}

// fleetLayoutFor computes the ACTIVITY-column budget for one render pass.
// cs is already width-gated by fleetColumnsForWidth on entry; if the
// resulting activityW would fall below fleetMinActivityW, this drops the
// CTX bar too (freeing fleetCtxBarCells+1 cells) and recomputes once more
// before finally clamping activityW at 0 for a pathologically narrow
// terminal — the header/row/total renderers all still degrade gracefully
// at 0 (padTrunc of anything to width 0 is just "").
func fleetLayoutFor(width, agentW int, cs fleetColSet) (fleetColSet, fleetLayout) {
	fixed := fleetFixedWidth(agentW, cs.bar, cs.mail)
	activityW := width - fixed
	if activityW < fleetMinActivityW && cs.bar {
		cs.bar = false
		fixed = fleetFixedWidth(agentW, cs.bar, cs.mail)
		activityW = width - fixed
	}
	if activityW < fleetMinActivityW && cs.mail {
		cs.mail = false
		fixed = fleetFixedWidth(agentW, cs.bar, cs.mail)
		activityW = width - fixed
	}
	if activityW < 0 {
		activityW = 0
	}
	return cs, fleetLayout{agentW: agentW, activityW: activityW, totalFixed: fixed}
}

// fleetAssemble joins one row's already-padded, FIXED-width cells with the
// view's fixed gaps — shared by the column header, every data row, and the
// TOTAL row so their columns can never drift apart. Column order: marker,
// MDL (the runtime glyph lives on the session header row only), AGENT (tree connector, activity dot, name — the dot
// sits directly before the @name, its own baked-in trailing space being
// fleetActivityDotW), AGE, MAIL, ACTIVITY text, then the CTX/[bar]/$/IN/OUT
// economics block. ACTIVITY sits in the MIDDLE of
// the row (operator-specified reorder) but is no longer variable-width
// itself — callers padTrunc it to fleetLayout.activityW first (see
// fleetLayoutFor) — so this is a plain concatenation, same as every other
// column; nothing needs to anchor to the panel's far edge separately.
func fleetAssemble(marker, model, name, age, mail, activity, ctx, bar, cost, in, out string, cs fleetColSet) string {
	var b strings.Builder
	b.WriteString(marker + model + " " + name + "  " + age)
	if cs.mail {
		b.WriteString(" " + mail)
	}
	b.WriteString("  " + activity + "  " + ctx)
	if cs.bar {
		b.WriteString(" " + bar)
	}
	b.WriteString("  " + cost + " " + in + " " + out)
	return b.String()
}

// fleetCostGradientLowRGB/fleetCostGradientHighRGB are the COST column's
// per-group gradient endpoints: dim green for a spend near zero relative to
// the group's biggest spender, vivid green for the biggest spender itself —
// makes the highest-cost agent in a team pop at a glance.
var (
	fleetCostGradientLowRGB  = halveRGB(successRGB)
	fleetCostGradientHighRGB = [3]int{110, 255, 130}
)

// fleetCostGradientRGB scales cost's color from dim to vivid green relative
// to maxCost (fleetRow.teamMaxCost — the group's highest member cost), on a
// log scale so a $1-vs-$5 spread still reads clearly even when a $100
// outlier is also in the group (a linear scale would compress everything
// below it near zero). cost<=0 or maxCost<=0 — nothing to compare against —
// renders the dim floor.
func fleetCostGradientRGB(cost, maxCost float64) [3]int {
	if cost <= 0 || maxCost <= 0 {
		return fleetCostGradientLowRGB
	}
	t := math.Log(cost+1) / math.Log(maxCost+1)
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	lo, hi := fleetCostGradientLowRGB, fleetCostGradientHighRGB
	return [3]int{
		lo[0] + int(math.Round(t*float64(hi[0]-lo[0]))),
		lo[1] + int(math.Round(t*float64(hi[1]-lo[1]))),
		lo[2] + int(math.Round(t*float64(hi[2]-lo[2]))),
	}
}

// fleetCostCell renders the COST column's value: bold and a fixed metric
// color for the team header row, where cost is the lead's durable
// SessionTotalCostUSD (see renderTeamHeaderRow) rather than a per-agent
// figure — maxCost is ignored there. Every member row, lead
// included, renders normal weight, colored by fleetCostGradientRGB against
// maxCost instead — each agent now shows its OWN recomputed cost
// (health-collector sums it per-agent from token_ledger, see
// cost_test.go/main.go on the collector side), so the gradient makes the
// team's biggest spender visually pop instead of just a flat "no longer the
// aggregate" anchor. Both dim-halved like every other economics cell when
// the row itself is dimmed. Uses display.RGB/display.BOLD directly (not
// lipgloss.NewStyle) so the bold distinction survives outside a real TTY
// the same way every other color in this file does — lipgloss silently
// no-ops styling under go test (see TestFleetCostCellBoldForLeadOnly's
// comment for how tests verify this).
func fleetCostCell(cost, maxCost float64, isHeader bool, dim rowDim) string {
	rgb := metricRGB
	if !isHeader {
		rgb = fleetCostGradientRGB(cost, maxCost)
	}
	if dim == dimHalve {
		rgb = halveRGB(rgb)
	}
	text := padRightNoTrunc(fmtCost(cost), fleetCostW)
	prefix := display.RGB(rgb[0], rgb[1], rgb[2])
	if isHeader {
		prefix = display.BOLD + prefix
	}
	return prefix + text + display.RESET
}

// headerLine renders the dim bold column-label row.
func (v fleetView) headerLine(width int, cs fleetColSet, layout fleetLayout) string {
	line := fleetAssemble(
		" ",
		padTrunc("MDL", fleetModelW),
		padTrunc("AGENT", layout.agentW+fleetActivityDotW),
		padRight("AGE", fleetAgeW),
		padRight("MAIL", fleetMailW),
		padTrunc("ACTIVITY", layout.activityW),
		padRight("CTX", fleetCtxW),
		padTrunc("", fleetCtxBarCells),
		padRight("$", fleetCostW),
		padRight("IN", fleetTokW),
		padRight("OUT", fleetTokW),
		cs,
	)
	return lipgloss.NewStyle().Bold(true).Foreground(tui.ColorDim).Render(padTrunc(line, width))
}

// renderAgentRow renders one agent's line. fr carries the lineage
// decoration fleetTreeRows derived: a dim connector prefix (tree mode) or
// a dim ↳parent suffix (flat mode), both inside the AGENT cell so the
// child's own EntityColor-hashed name stays the loud part.
func (v fleetView) renderAgentRow(fr fleetRow, isCursor bool, cs fleetColSet, layout fleetLayout, width int) string {
	m := v.m
	r := fr.agent
	inactive := m.agents.isInactive(r)
	dim := rowDimLevel(r.Liveness, inactive)

	marker := " "
	if isCursor {
		marker = lipgloss.NewStyle().Bold(true).Foreground(tui.ColorAccent).Render("▸")
	}

	// Salted with the session ID and hashed on the normalized display name
	// (fleetRowName, so the lead's "" also becomes "@lead" here) to match
	// feed's convention (internal/render.FormatLine) — an @name must hash
	// to the same color in ctop as it does in feed for the same session
	// (GitHub #16).
	name := fleetRowName(fr)
	nc := display.EntityColor(name, m.agents.rootSession(r))
	if dim == dimHalve {
		nc = halveRGB(nc)
	}
	dimStyle := lipgloss.NewStyle().Foreground(tui.ColorDim)
	activityDot, activityText := m.agents.activityGlyphAndTextFor(r)
	cell := activityDot + display.RGB(nc[0], nc[1], nc[2]) + name + display.RESET
	if fr.prefix != "" {
		cell = dimStyle.Render(fr.prefix) + cell
	}
	if fr.suffix != "" {
		cell += dimStyle.Render(fr.suffix)
	}
	if r.Relationship == "subagent" && r.Description != "" {
		if room := layout.agentW + fleetActivityDotW - lipgloss.Width(cell) - 1; room > 1 {
			cell += " " + dimStyle.Render(display.TruncateLine(r.Description, room))
		}
	}
	nameCell := padTrunc(cell, layout.agentW+fleetActivityDotW)

	fill := r.ContextFillPct
	now := time.Now()
	ctxState := r.contextState(now)
	costState := r.costState(now)
	var ctxCell string
	if ctxState == telemetryUnavailable {
		ctxCell = telemetryCell(ctxState, metricRGB, "", fleetCtxW, dim)
	} else if fill > 1.0 {
		ctxCell = padRight(unreliableFill(), fleetCtxW)
	} else {
		clamped := fill
		if clamped < 0 {
			clamped = 0
		}
		ctxCell = telemetryCell(ctxState, ctxGradientRGB(clamped), fmt.Sprintf("%.0f%%", clamped*100), fleetCtxW, dim)
	}

	ageText := "—"
	var ageDur time.Duration
	if ts := m.agents.activityTsFor(r); !ts.IsZero() {
		ageDur = now.Sub(ts)
		ageText = relativeTime(ts)
	}
	ageCell := renderDim(fleetAgeColor(ageDur, m.agents.midTurnFor(r, now)), padRight(ageText, fleetAgeW), dim)

	// Model text through the same entity-color hasher as agent names, so
	// different models read as distinct colors at a glance (operator
	// request) — "opus-4-6" and "sonnet-5" never collide the way two
	// dim-grey model strings would.
	mc := display.EntityColor(r.Model, "")
	if dim == dimHalve {
		mc = halveRGB(mc)
	}
	modelCell := padTrunc(display.RGB(mc[0], mc[1], mc[2])+fleetModelAbbrev(r.Model)+display.RESET, fleetModelW)

	line := fleetAssemble(
		marker,
		modelCell,
		nameCell,
		ageCell,
		fleetMailCell(r.MailboxDepth, r.MailboxHasStop, dim),
		padTrunc(activityText, layout.activityW),
		ctxCell,
		fleetCtxBarFor(fill, ctxState, dim),
		// Never bold on member rows — the lead included (operator decision
		// 2026-07-13): cost is per-agent since 039f718, and the bold weight
		// moved to the team header's authoritative total. Colored by
		// fr.teamMaxCost's gradient (operator request) so the group's
		// biggest spender pops.
		fleetCostCellFor(r, fr.teamMaxCost, costState, dim),
		telemetryCell(costState, metricRGB, humanizeTokens(r.TokensInTotal), fleetTokW, dim),
		telemetryCell(costState, metricRGB, humanizeTokens(r.TokensOutTotal), fleetTokW, dim),
		cs,
	)

	if dim == dimFlat {
		line = lipgloss.NewStyle().Foreground(tui.ColorDim).Render(display.StripANSI(line))
	}
	return display.TruncateLine(line, width)
}

// fleetMailCell renders the MAIL column: blank for an empty mailbox, an
// amber count when mail is waiting, and a bold red count with a trailing "!"
// when a STOP is among it. Counts above 99 clamp to "99+" so the cell never
// outgrows fleetMailW.
func fleetMailCell(depth int, stop bool, dim rowDim) string {
	if depth <= 0 {
		return strings.Repeat(" ", fleetMailW)
	}
	text := fmt.Sprintf("%d", depth)
	if depth > 99 {
		text = "99+"
	}
	if stop {
		text += "!"
		return lipgloss.NewStyle().Foreground(tui.ColorError).Bold(true).Render(padRight(text, fleetMailW))
	}
	return renderDim(warnRGB, padRight(text, fleetMailW), dim)
}

// fleetMailTotalCell is the TOTAL row's MAIL cell: the sum, bold, in the
// metric colour (warning red when any STOP is pending).
func fleetMailTotalCell(total int, stop bool) string {
	if total <= 0 {
		return strings.Repeat(" ", fleetMailW)
	}
	text := fmt.Sprintf("%d", total)
	if total > 99 {
		text = "99+"
	}
	if stop {
		return lipgloss.NewStyle().Foreground(tui.ColorError).Bold(true).Render(padRight(text+"!", fleetMailW))
	}
	return metricStyle.Render(padRight(text, fleetMailW))
}

// fleetEconTailWidth is the visible width of everything fleetAssemble
// renders AFTER the ACTIVITY cell — the "  "+CTX [+" "+bar] +"  "+$+" "+
// IN+" "+OUT block. The team header row is free-flow on its left side but
// must land its economics cells in exactly the columns agent rows use, so
// its label region is padded to width minus this. Kept in sync with
// fleetAssemble/fleetFixedWidth by construction (same constants, same
// separators); TestFleetTeamHeaderEconomicsAligned pins it.
func fleetEconTailWidth(cs fleetColSet) int {
	w := 2 + fleetCtxW + 2 + fleetCostW + 1 + fleetTokW + 1 + fleetTokW
	if cs.bar {
		w += 1 + fleetCtxBarCells
	}
	return w
}

// fleetHeaderGoalFloor is the narrowest the greedy goal column may get
// before the header sheds other columns to make room for it.
const fleetHeaderGoalFloor = 10

// fleetHeaderLabelCap / fleetHeaderUHCap bound the two content-sized header
// columns so one pathological label or host can't starve the goal column.
const (
	fleetHeaderLabelCap = 20
	fleetHeaderUHCap    = 28
	fleetHeaderHashW    = 8
)

// fleetHeaderLayout holds the per-render column widths shared by every
// session header, so label, age, (user@host), goal, hash and count start at
// the same x on every header, collapsed or expanded.
type fleetHeaderLayout struct {
	labelW, ageW, uhW, countW int
}

func fleetHeaderUHText(a Agent) string {
	switch {
	case a.Username != "" && a.Host != "":
		return "(" + a.Username + "@" + a.Host + ")"
	case a.Host != "":
		return "(" + a.Host + ")"
	}
	return ""
}

func fleetHeaderCountText(fr fleetRow) string {
	if !fr.collapsed {
		return ""
	}
	return "· " + agentCountLabel(len(fr.members))
}

// fleetHeaderAge is the team age text (earliest member session_first_seen).
func fleetHeaderAge(fr fleetRow) string {
	var firstSeen time.Time
	for _, a := range append([]Agent{fr.agent}, fr.members...) {
		if ts := parseTelemetryTs(a.SessionFirstSeen); !ts.IsZero() && (firstSeen.IsZero() || ts.Before(firstSeen)) {
			firstSeen = ts
		}
	}
	if firstSeen.IsZero() {
		return ""
	}
	return relativeTime(firstSeen)
}

// fleetHeaderCols sizes the header columns from the data of EVERY header
// row (collapsed or not — a header's members being hidden doesn't change
// its own fields).
func fleetHeaderCols(rows []fleetRow) fleetHeaderLayout {
	var hl fleetHeaderLayout
	for _, fr := range rows {
		if !fr.isHeader {
			continue
		}
		hl.labelW = max(hl.labelW, lipgloss.Width(fr.label))
		hl.ageW = max(hl.ageW, lipgloss.Width(fleetHeaderAge(fr)))
		hl.uhW = max(hl.uhW, lipgloss.Width(fleetHeaderUHText(fr.agent)))
		hl.countW = max(hl.countW, lipgloss.Width(fleetHeaderCountText(fr)))
	}
	hl.labelW = min(hl.labelW, fleetHeaderLabelCap)
	hl.uhW = min(hl.uhW, fleetHeaderUHCap)
	return hl
}

// goalWidth is the greedy goal column's width at leftW (the header's width
// left of the econ tail): everything else is fixed, goal takes the rest.
func (hl fleetHeaderLayout) goalWidth(leftW int) int {
	fixed := 3 /* marker, glyph, sep */ + hl.labelW + 1 + hl.ageW + 1 + hl.uhW + 1 + 1 + fleetHeaderHashW
	if hl.countW > 0 {
		fixed += 1 + hl.countW
	}
	return leftW - fixed
}

// fit sheds columns on a narrow terminal until the goal column reaches its
// floor: the collapsed-count cell first, then (user@host), then the label.
func (hl fleetHeaderLayout) fit(leftW int) fleetHeaderLayout {
	if hl.goalWidth(leftW) < fleetHeaderGoalFloor {
		hl.countW = 0
	}
	if hl.goalWidth(leftW) < fleetHeaderGoalFloor {
		hl.uhW = max(0, hl.uhW-(fleetHeaderGoalFloor-hl.goalWidth(leftW)))
	}
	if hl.goalWidth(leftW) < fleetHeaderGoalFloor {
		hl.labelW = max(4, hl.labelW-(fleetHeaderGoalFloor-hl.goalWidth(leftW)))
	}
	return hl
}

// renderTeamHeaderRow renders one team's header line as aligned columns:
// the lead's runtime glyph (state-coloured, worst member wins), the team
// label in its EntityColor hash, the team age, the lead's (user@host) with
// dim punctuation and user and host each in their own EntityColor(x,""),
// the greedy GOAL column (the session's strategic outcome title, supplied
// by the hub in session_goal; ellipsised), the short session id (dim),
// the collapsed-count cell, then blank CTX/bar cells and the BOLD team cost
// total + token sums, aligned to the same economics columns every agent row
// uses (see fleetEconTailWidth). Column widths come from hl so every header
// lines up. The glyph carries the team's worst member state.
func (v fleetView) renderTeamHeaderRow(fr fleetRow, isCursor bool, cs fleetColSet, hl fleetHeaderLayout, width int) string {
	marker := " "
	if isCursor {
		marker = lipgloss.NewStyle().Bold(true).Foreground(tui.ColorAccent).Render("▸")
	}

	colorSrc := strings.TrimPrefix(fr.label, "#")
	if fr.agent.TeamName == "" {
		colorSrc = fr.sessionID
	}
	lc := display.EntityColor(colorSrc, "")
	dimStyle := lipgloss.NewStyle().Foreground(tui.ColorDim)

	leftW := width - fleetEconTailWidth(cs)
	if leftW < 1 {
		leftW = 1
	}
	hl = hl.fit(leftW)
	goalW := max(0, hl.goalWidth(leftW))

	now := time.Now()
	state := v.teamRuntimeState(fr)

	left := marker + renderRuntimeGlyph(fr.agent.Runtime, state, now) + " " +
		padTrunc(lipgloss.NewStyle().Bold(true).Render(display.RGB(lc[0], lc[1], lc[2])+fr.label+display.RESET), hl.labelW)

	ageCell := ""
	if age := fleetHeaderAge(fr); age != "" {
		ac := fleetAgeColor(0, false)
		ageCell = display.RGB(ac[0], ac[1], ac[2]) + age + display.RESET
	}
	left += " " + padRight(ageCell, hl.ageW)

	left += " " + padTrunc(fleetHeaderUHCell(fr.agent, dimStyle), hl.uhW)

	goal := ""
	if fr.focus != "" {
		gc := display.TagColor("GOAL")
		goal = display.RGB(gc[0], gc[1], gc[2]) + fr.focus + display.RESET
	}
	left += " " + padTrunc(goal, goalW)

	left += " " + dimStyle.Render(sessionPrefix8(fr.sessionID))
	if hl.countW > 0 {
		cell := ""
		if t := fleetHeaderCountText(fr); t != "" {
			cell = dimStyle.Render(t)
		}
		left += " " + padTrunc(cell, hl.countW)
	}

	in, out := fleetTeamAggregates(fr.members)
	// Durable token_ledger session total (see fleetTeamAggregates' doc
	// comment) — fr.agent is the lead, the only row this field is
	// populated on.
	cost := fr.agent.SessionTotalCostUSD
	var tail strings.Builder
	tail.WriteString("  " + padRight("", fleetCtxW))
	if cs.bar {
		tail.WriteString(" " + padTrunc("", fleetCtxBarCells))
	}
	tail.WriteString("  " + fleetCostCell(cost, 0, true, dimNone) +
		" " + metricStyle.Render(padRight(humanizeTokens(in), fleetTokW)) +
		" " + metricStyle.Render(padRight(humanizeTokens(out), fleetTokW)))

	line := padTrunc(left, leftW) + tail.String()
	line = applyRowTint(line, fleetHeaderTintRGB(colorSrc), width)
	return display.TruncateLine(line, width)
}

// fleetHeaderUHCell renders "(user@host)": dim parens and "@", user and
// host each in the shared colour hash with an empty salt (a user or host is
// a global identity, not session-scoped).
func fleetHeaderUHCell(a Agent, dimStyle lipgloss.Style) string {
	col := func(name string) string {
		c := display.EntityColor(name, "")
		return display.RGB(c[0], c[1], c[2]) + name + display.RESET
	}
	switch {
	case a.Username != "" && a.Host != "":
		return dimStyle.Render("(") + col(a.Username) + dimStyle.Render("@") + col(a.Host) + dimStyle.Render(")")
	case a.Host != "":
		return dimStyle.Render("(") + col(a.Host) + dimStyle.Render(")")
	}
	return ""
}

// totalRow renders the bold aggregate footer: summed cost/in/out plus the
// agent count in the ACTIVITY slot.
func (v fleetView) totalRow(cs fleetColSet, layout fleetLayout, width int) string {
	rows := fleetVisibleRows(v.m.agents.rows)
	var cost float64
	var in, out int64
	var totMail int
	var totStop bool
	for _, r := range rows {
		totMail += r.MailboxDepth
		totStop = totStop || r.MailboxHasStop
		cost += r.SessionCostUSD
		in += r.TokensInTotal
		out += r.TokensOutTotal
	}
	line := fleetAssemble(
		" ",
		padTrunc("", fleetModelW),
		padTrunc("TOTAL", layout.agentW+fleetActivityDotW),
		padRight("", fleetAgeW),
		fleetMailTotalCell(totMail, totStop),
		padTrunc(agentCountLabel(len(rows)), layout.activityW),
		padRight("", fleetCtxW),
		padTrunc("", fleetCtxBarCells),
		metricStyle.Render(padRightNoTrunc(fmtCost(cost), fleetCostW)),
		metricStyle.Render(padRight(humanizeTokens(in), fleetTokW)),
		metricStyle.Render(padRight(humanizeTokens(out), fleetTokW)),
		cs,
	)
	return lipgloss.NewStyle().Bold(true).Render(display.TruncateLine(line, width))
}

// fleetGridMaxFrac caps the grid's content-driven height at this fraction of
// the view's total height, so the activity log (operator request
// 2026-07-13, mirrors the health view's own Activity panel) always gets a
// meaningful share of the screen even when the grid has few rows to show.
// fleetLogMinH is the log's own floor — a title band plus at least two
// content lines — protected even when the grid's natural content would
// otherwise want the whole view (many teams on a short terminal).
const (
	fleetGridMaxFrac = 0.75
	fleetLogMinH     = 3
)

// fleetBodyHeights splits the view's total height between the grid (top)
// and the activity log (bottom). The grid takes exactly what its content
// needs — band + column header + one line per row + TOTAL — capped at
// fleetGridMaxFrac of height, then capped further so the log never drops
// below fleetLogMinH while there's room to spare.
// fleetDetailMinH is the height the detail pane tries to keep (title band,
// summary lines and a full context breakdown) when open.
const fleetDetailMinH = 26

// fleetBodyHeightsFor is fleetBodyHeights with the detail pane's minimum
// height applied when it is open — the one place both View and the PgUp/PgDn
// handler get the pane's geometry from.
func fleetBodyHeightsFor(height, rowCount int, detailOpen bool) (gridH, logH int) {
	gridH, logH = fleetBodyHeights(height, rowCount)
	if detailOpen {
		if gridH > height-fleetDetailMinH {
			gridH = height - fleetDetailMinH
		}
		if gridH < 4 {
			gridH = 4
		}
		logH = height - gridH
		if logH < 0 {
			logH = 0
		}
	}
	return gridH, logH
}

func fleetBodyHeights(height, rowCount int) (gridH, logH int) {
	natural := rowCount + 3 // band + column header + TOTAL
	if max := int(float64(height)*fleetGridMaxFrac + 0.5); natural > max {
		natural = max
	}
	gridH = natural
	if gridH > height-fleetLogMinH {
		gridH = height - fleetLogMinH
	}
	if gridH < 1 {
		gridH = 1
	}
	logH = height - gridH
	if logH < 0 {
		logH = 0
	}
	return gridH, logH
}

// View renders the Fleet view body: header band, column labels, one row per
// agent (scrolled to keep the cursor visible), the TOTAL row, then a
// flowing activity log below (operator request 2026-07-13) — the same
// SSE-fed m.activity buffer and render.FormatLine-based rendering the
// health view's Activity panel uses (see health_view.go), so both views
// show identical event formatting. Newest events land at the top, pushing
// older ones down (issue #21), always auto-following: the fleet view has no
// tab/focus concept of its own
// to scroll or pause the log the way the health view's Activity panel can,
// so it's rendered unfocused (dimmer title band) and always caught up.
func (v fleetView) View(width, height int) string {
	m := v.m
	now := time.Now()
	rows := v.fleetRowsFor()
	cs := fleetColumnsForWidth(width)
	agentW := fleetAgentColWidth(rows)
	hl := fleetHeaderCols(rows)
	cs, layout := fleetLayoutFor(width, agentW, cs)
	cursor := m.fleet.reconcile(rows)

	gridH, logH := fleetBodyHeightsFor(height, len(rows), m.fleet.tallPane())

	out := make([]string, 0, gridH)
	out = append(out, v.headerBand(width, now))
	out = append(out, v.headerLine(width, cs, layout))

	rowsAvail := gridH - 3 // band + column header + TOTAL
	if rowsAvail < 1 {
		rowsAvail = 1
	}

	if len(rows) == 0 {
		// rowsAvail+1 — the TOTAL row's slot too; nothing to sum, so the
		// placeholder takes the whole remaining grid budget.
		msg := lipgloss.NewStyle().Foreground(tui.ColorDim).Render("no agents in scope")
		out = append(out, lipgloss.Place(width, rowsAvail+1, lipgloss.Center, lipgloss.Center, msg))
	} else {
		start := 0
		if cursor >= rowsAvail {
			start = cursor - rowsAvail + 1
		}
		end := start + rowsAvail
		if end > len(rows) {
			end = len(rows)
		}
		for i := start; i < end; i++ {
			if rows[i].isHeader {
				out = append(out, v.renderTeamHeaderRow(rows[i], i == cursor, cs, hl, width))
			} else {
				out = append(out, v.renderAgentRow(rows[i], i == cursor, cs, layout, width))
			}
		}
		for len(out) < gridH-1 {
			out = append(out, "")
		}
		out = append(out, v.totalRow(cs, layout, width))
	}

	// Same exact-width padding rule as the agents grid (see agents.View):
	// with no bordered box, nothing else pads short lines for us.
	for i := range out {
		if w := lipgloss.Width(out[i]); w < width {
			out[i] += strings.Repeat(" ", width-w)
		}
	}
	grid := strings.Join(out, "\n")
	log := m.activity.View(width, logH, false, m.colorize)
	if m.fleet.detailOpen {
		if r := m.detail.selectedRow; r != nil {
			m.detail.nick = display.EntityColor(fleetDisplayName(*r), m.agents.rootSession(*r))
			m.detail.hasNick = true
		}
		log = m.detail.View(width, logH, true, m.colorize)
	}
	if m.fleet.mailOpen {
		if r := m.mail.selectedRow; r != nil {
			m.mail.salt = m.agents.rootSession(*r)
		}
		log = m.mail.View(width, logH, true, m.colorize)
	}
	// JoinVertical (same technique health_view.go's multi-panel join
	// relies on) pads the log's own blank filler lines (activityModel.View
	// leaves them "", relying on its caller for exact-width) out to match
	// the grid's already-full-width lines, rather than leaving them short.
	return lipgloss.JoinVertical(lipgloss.Left, grid, log)
}
