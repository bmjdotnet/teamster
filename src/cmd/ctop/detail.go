package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/bmjdotnet/teamster/internal/tui"
)

type detailMode int

const (
	detailAlerts detailMode = iota
	detailSnapshot
)

// detailModel is the Detail-or-Alerts sub-model (§2.6). Default view is
// Alerts; selecting an agent in the grid switches to Snapshot.
type detailModel struct {
	mode        detailMode
	alerts      []Agent
	rosterID    string // "" when nothing selected -> Alerts view
	selectedRow *Agent // fallback grid-row fields when the agent has no roster_id
	snapshot    *Snapshot
	snapshotErr error

	// scroll is the body's row offset while the content is taller than the
	// pane (PgUp/PgDn); reset whenever the selected agent changes.
	scroll int
	// nick is the selected agent's salted @nickname colour, set by the fleet
	// view before rendering (the detail model has no lineage index).
	nick    [3]int
	hasNick bool
}

func (d *detailModel) setAlerts(alerts []Agent) {
	sort.SliceStable(alerts, func(i, j int) bool {
		return pressureRank(alerts[i].PressureLevel) < pressureRank(alerts[j].PressureLevel)
	})
	d.alerts = alerts
}

// selectAgent switches to Snapshot mode for row. If row has no roster_id,
// there is nothing to fetch — show the grid row's own fields.
func (d *detailModel) selectAgent(row Agent) {
	d.mode = detailSnapshot
	rowCopy := row
	d.selectedRow = &rowCopy
	d.snapshot = nil
	d.snapshotErr = nil
	d.scroll = 0
	if row.RosterID != nil && *row.RosterID != "" {
		d.rosterID = *row.RosterID
	} else {
		d.rosterID = ""
	}
}

func (d *detailModel) clear() {
	d.mode = detailAlerts
	d.rosterID = ""
	d.selectedRow = nil
	d.snapshot = nil
	d.snapshotErr = nil
	d.scroll = 0
}

func (d *detailModel) setSnapshot(snap *Snapshot, err error) {
	d.snapshot = snap
	d.snapshotErr = err
}

// View renders the panel at the given content width/height. No bordered
// box any more — a 1-line title band (see agents.go's titleBand doc
// comment) replaces it, so the outer rendered size is exactly width x
// height, matching what model.go budgets per panel.
func (d *detailModel) View(width, height int, focused, colorize bool) string {
	bodyH := height - 1 // title band row
	if bodyH < 0 {
		bodyH = 0
	}
	var title, right, body string
	if d.mode == detailSnapshot && d.selectedRow != nil {
		title = "detail · @" + displayAgentName(d.selectedRow.AgentName)
		res := d.render(width, bodyH, time.Now(), lipgloss.ColorProfile())
		body = strings.Join(res.lines, "\n")
		right = roleLabel.Render("esc close")
		if res.overflow {
			right = roleLabel.Render("PgDn more · esc close")
		}
	} else {
		title = "alerts (" + humanizeCount(len(d.alerts)) + ")"
		body = d.viewAlerts(width, bodyH)
	}

	left := lipgloss.NewStyle().Bold(true).Foreground(tui.ColorAccent).Render(title)
	band := renderTitleBand(left, right, width, focused, colorize)
	return band + "\n" + body
}

// render lays the snapshot body out for a width x bodyH area.
func (d *detailModel) render(width, bodyH int, now time.Time, profile termenv.Profile) detailResult {
	return renderDetail(detailInput{
		row:      d.selectedRow,
		rosterID: d.rosterID,
		snap:     d.snapshot,
		snapErr:  d.snapshotErr,
	}, width, bodyH, detailCtx{now: now, profile: profile, scroll: d.scroll, nick: d.nick, hasNick: d.hasNick})
}

// pageScroll moves the body by one page (dir +1 / -1), clamped to the content
// height at the given geometry.
func (d *detailModel) pageScroll(dir, width, bodyH int) {
	res := d.render(width, bodyH, time.Now(), lipgloss.ColorProfile())
	if !res.overflow {
		d.scroll = 0
		return
	}
	d.scroll = clampInt(d.scroll+dir*res.page, 0, res.maxScroll)
}

func (d *detailModel) viewAlerts(width, height int) string {
	if len(d.alerts) == 0 {
		msg := lipgloss.NewStyle().Foreground(tui.ColorDim).Render("all agents ok")
		return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, msg)
	}
	var lines []string
	for _, a := range d.alerts {
		if len(lines) >= height {
			break
		}
		since := relativeTime(parseRFC3339(strOrEmpty(a.LastActivityTs)))
		line := fmt.Sprintf("%s @%-14s %-20s %3.0f%%  since %s  %s",
			pressureBadge(a.PressureLevel), a.AgentName, a.Host+"/"+a.TeamName,
			a.ContextFillPct*100, since, a.CurrentFocus)
		lines = append(lines, padTrunc(line, width))
	}
	return strings.Join(padRows(lines, height), "\n")
}

func fallbackDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func thousands(n int64) string {
	s := fmt.Sprintf("%d", n)
	if n < 0 {
		return s
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return string(out)
}

// displayAgentName strips any leading "@" (roster names already carry one)
// and names the unnamed main-conversation agent "lead".
func displayAgentName(name string) string {
	name = strings.TrimPrefix(name, "@")
	if name == "" {
		return "lead"
	}
	return name
}
