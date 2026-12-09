package main

import (
	"sort"
	"strings"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/bmjdotnet/teamster/internal/render"
)

const activityBufCap = 1000

// noTeam is the teamFor argument for callers that resolve Record.Team up
// front instead of accumulating team state from the stream.
func noTeam(string) string { return "" }

// activityEntry holds one buffered record. Identity (lineage-root session and
// team) is resolved at render time, not stored, so a later health poll can
// repair rows that arrived before their roster row did.
type activityEntry struct {
	rec render.Record
}

// activityModel is the Activity feed sub-model: ring buffer, lineage resolver,
// filter, viewOffset, paused (§2.7).
type activityModel struct {
	buf          []activityEntry // newest first, like cmd/feed
	lin          lineageIndex    // health-snapshot fallback for records the hub did not stamp with session_root/team
	viewOffset   int
	paused       bool
	agentWidth   int
	sessionWidth int

	// agentFilter, when active, restricts the log to one agent (the `f` key).
	agentFilter agentFilter
	// historyLoading / historyErr describe the pinned agent's hub history
	// fetch: loading until it answers, err when it failed (the buffer-only
	// result stays on screen with a small hint).
	historyLoading bool
	historyErr     bool
}

// agentFilter pins the log to one agent by resolved identity: the lineage-root
// session plus the normalised display name, never a bare name, so two agents
// with the same name in different sessions cannot mix.
type agentFilter struct {
	active  bool
	root    string
	name    string // fleetDisplayName form, e.g. "@lead"
	agentID string // the instance id, when the roster has one
}

func (f agentFilter) key() string { return f.root + "\x00" + f.name + "\x00" + f.agentID }

func (m *activityModel) setAgentFilter(f agentFilter) {
	m.agentFilter = f
	m.viewOffset = 0
	m.historyLoading = f.active
	m.historyErr = false
}

func (m *activityModel) clearAgentFilter() {
	m.agentFilter = agentFilter{}
	m.viewOffset = 0
	m.historyLoading = false
	m.historyErr = false
}

// recordSig identifies one event for de-duplication between the live stream
// and the hub's history of the same JSONL log.
func recordSig(r render.Record) string {
	sid := r.SessionFull
	if sid == "" {
		sid = r.Session
	}
	return strings.Join([]string{r.TS, sid, r.AgentName, r.Event, r.Tool, r.Tag, r.Display, r.Focus, r.BashCmd, r.WarnMsg}, "\x00")
}

// mergeHistory folds the hub's history for the pinned agent into the buffer:
// events already held (by signature) are skipped, anything that does not match
// the pinned identity is ignored (never trust the hub's filter alone), and the
// result stays newest first by timestamp, buffer order breaking ties.
func (m *activityModel) mergeHistory(recs []render.Record) {
	have := make(map[string]struct{}, len(m.buf))
	for _, e := range m.buf {
		have[recordSig(e.rec)] = struct{}{}
	}
	added := false
	for _, r := range recs {
		r = sanitizeRecord(r)
		if !render.IsDisplayable(r) || !m.passesAgentFilter(r) {
			continue
		}
		sig := recordSig(r)
		if _, dup := have[sig]; dup {
			continue
		}
		have[sig] = struct{}{}
		m.buf = append(m.buf, activityEntry{rec: r})
		added = true
	}
	if !added {
		return
	}
	sort.SliceStable(m.buf, func(i, j int) bool { return m.buf[i].rec.TS > m.buf[j].rec.TS })
	m.trimBuf()
	if max := m.maxOffset(); m.viewOffset > max {
		m.viewOffset = max
	}
}

// trimBuf enforces the buffer cap, keeping the pinned agent's events beyond it
// (up to a cap of their own) so a fetched history is not evicted by the very
// next live event.
func (m *activityModel) trimBuf() {
	if len(m.buf) <= activityBufCap {
		return
	}
	if !m.agentFilter.active {
		m.buf = m.buf[:activityBufCap]
		return
	}
	out := m.buf[:0:0]
	pinned := 0
	for i, e := range m.buf {
		switch {
		case i < activityBufCap:
			out = append(out, e)
		case pinned < activityBufCap && m.passesAgentFilter(e.rec):
			out = append(out, e)
			pinned++
		}
	}
	m.buf = out
}

// passesAgentFilter reports whether r belongs to the pinned agent instance. The
// record's resolved lineage root (hookd-stamped, else the health-snapshot
// index, else the session) must equal the pin's, and then the instance: by
// agent_id when both the record and the pin carry one (exact, so a respawned
// or same-named agent in the same session never mixes), else by normalised
// agent name (the pair the activity pane salts @nickname colours with).
func (m *activityModel) passesAgentFilter(r render.Record) bool {
	f := m.agentFilter
	if !f.active {
		return true
	}
	if m.lin.resolveRecord(r).RootSession() != f.root {
		return false
	}
	if r.AgentID != "" && f.agentID != "" {
		return r.AgentID == f.agentID
	}
	return fleetDisplayName(Agent{AgentName: r.AgentName}) == f.name
}

func newActivityModel() activityModel {
	return activityModel{
		agentWidth:   5,
		sessionWidth: render.SessionColMin,
	}
}

// append adds one incoming record and tracks column widths.
func (m *activityModel) append(r render.Record) {
	r = sanitizeRecord(r)
	agent := r.AgentName
	if agent == "" {
		agent = "@lead"
	}
	label, _ := render.SessionLabel(m.lin.resolveRecord(r), noTeam)
	if len(agent) > m.agentWidth {
		m.agentWidth = len(agent)
	}
	if lw := len(label); lw > m.sessionWidth && lw <= render.SessionColMax {
		m.sessionWidth = lw
	}

	if !render.IsDisplayable(r) {
		return
	}

	e := activityEntry{rec: r}
	m.buf = append([]activityEntry{e}, m.buf...)
	m.trimBuf()

	// Frozen view (manual scroll or paused): keep showing the same rows by
	// advancing the offset past the newly-inserted entry (matches cmd/feed's
	// scrolled-viewport behavior, main.go:317-322).
	if (m.paused || m.viewOffset > 0) && m.passesAgentFilter(r) {
		m.viewOffset++
		if max := m.maxOffset(); m.viewOffset > max {
			m.viewOffset = max
		}
	}
}

// setLineage installs a fresh health-snapshot resolver and re-derives the
// session column width over the buffer, since records appended before the
// snapshot arrived measured their unresolved (8-char) labels.
func (m *activityModel) setLineage(lin lineageIndex) {
	m.lin = lin
	w := render.SessionColMin
	for _, e := range m.buf {
		label, _ := render.SessionLabel(m.lin.resolveRecord(e.rec), noTeam)
		if lw := len(label); lw > w && lw <= render.SessionColMax {
			w = lw
		}
	}
	m.sessionWidth = w
}

func (m *activityModel) maxOffset() int {
	n := len(m.filtered()) - 1
	if n < 0 {
		return 0
	}
	return n
}

func (m *activityModel) togglePause() {
	m.paused = !m.paused
}

func (m *activityModel) scrollUp(n int) {
	m.viewOffset += n
	if max := m.maxOffset(); m.viewOffset > max {
		m.viewOffset = max
	}
}

func (m *activityModel) scrollDown(n int) {
	m.viewOffset -= n
	if m.viewOffset < 0 {
		m.viewOffset = 0
	}
}

func (m *activityModel) resumeFollow() {
	m.viewOffset = 0
}

// filtered returns the buffer entries matching the current filter, newest
// first — filtering happens at render time over the full buffer (§2.7).
func (m *activityModel) filtered() []activityEntry {
	if !m.agentFilter.active {
		return m.buf
	}
	out := make([]activityEntry, 0, len(m.buf))
	for _, e := range m.buf {
		if m.passesAgentFilter(e.rec) {
			out = append(out, e)
		}
	}
	return out
}

// View renders the panel at the given content width/height. No bordered box
// any more — a 1-line title band (see agents.go's titleBand doc comment)
// replaces it, so the outer rendered size is exactly width x height,
// matching what model.go budgets per panel.
func (m *activityModel) View(width, height int, focused, colorize bool) string {
	bodyH := height - 1 // title band row
	if bodyH < 0 {
		bodyH = 0
	}

	title := "activity"
	if m.agentFilter.active {
		title += " · " + m.agentFilter.name + " (f clears)"
		switch {
		case m.historyErr:
			title += " · history unavailable"
		case m.historyLoading:
			title += " · loading history…"
		}
	}
	if m.paused {
		title += " · paused (p)"
	}

	entries := m.filtered()
	scrolled := m.viewOffset > 0

	start := m.viewOffset
	if start > len(entries) {
		start = len(entries)
	}
	end := start + bodyH
	if end > len(entries) {
		end = len(entries)
	}
	window := entries[start:end]

	var body []string
	for _, e := range window {
		lines := render.FormatLine(m.lin.resolveRecord(e.rec), nil, m.agentWidth, m.sessionWidth, noTeam)
		for _, l := range lines {
			body = append(body, display.TruncateLine(l, width))
		}
	}
	if len(body) > bodyH {
		body = body[:bodyH]
	}
	body = padRows(body, bodyH)

	if scrolled {
		title += "  ◂ scrolled (End)"
	}

	band := plainTitleBand(title, width, focused, colorize)
	return band + "\n" + strings.Join(body, "\n")
}
