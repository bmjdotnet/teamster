package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/bmjdotnet/teamster/internal/tui"
)

// mailAgeFull is the age at which the Age counter reaches full red.
const mailAgeFull = 30 * time.Minute

// mailModel is the `m` pane: the selected agent's undelivered mail, oldest
// first. It is a read-only peek over GET /health/api/agents/{id}/mail; nothing
// here can mark mail delivered.
type mailModel struct {
	rosterID    string
	selectedRow *Agent
	data        *AgentMail
	err         error
	scroll      int
	// salt is the selected agent's root session, set by the fleet view before
	// rendering so a sender hashes to the colour the tree shows.
	salt string
}

func (d *mailModel) selectAgent(row Agent) {
	rowCopy := row
	d.selectedRow = &rowCopy
	d.data = nil
	d.err = nil
	d.scroll = 0
	d.rosterID = ""
	if row.RosterID != nil {
		d.rosterID = *row.RosterID
	}
}

func (d *mailModel) clear() {
	d.rosterID = ""
	d.selectedRow = nil
	d.data = nil
	d.err = nil
	d.scroll = 0
}

func (d *mailModel) setMail(am *AgentMail, err error) {
	d.data = am
	d.err = err
}

type mailResult struct {
	lines     []string
	overflow  bool
	maxScroll int
	page      int
}

// mailSenderName is the name the fleet tree shows for a mailbox sender, so
// the From colour can match the tree's: the lead is "team-lead" in a mailbox
// and "@lead" in the tree, everyone else "@name".
func mailSenderName(from string) string {
	n := strings.ToLower(strings.TrimLeft(strings.TrimSpace(from), "@ "))
	if n == "" || n == "team-lead" {
		return "@lead"
	}
	return "@" + n
}

func mailAge(it MailItem, now time.Time) time.Duration {
	if t, err := time.Parse(time.RFC3339Nano, it.At); err == nil {
		if d := now.Sub(t); d > 0 {
			return d
		}
		return 0
	}
	return time.Duration(it.AgeS) * time.Second
}

// mailClock renders an age as "14m 07s" / "2h 05m 09s" / "3d 04h".
func mailClock(d time.Duration) string {
	s := int(d.Seconds())
	switch {
	case s >= 86400:
		return fmt.Sprintf("%dd %02dh", s/86400, s%86400/3600)
	case s >= 3600:
		return fmt.Sprintf("%dh %02dm %02ds", s/3600, s%3600/60, s%60)
	case s >= 60:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	}
	return fmt.Sprintf("%ds", s)
}

func rgbStyle(c [3]int) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(lipgloss.Color(fmt.Sprintf("#%02x%02x%02x", c[0], c[1], c[2])))
}

// wrapBody word-wraps plain text to width cells, keeping the author's line
// breaks. Tabs become spaces so a tab cannot shift the line past width.
func wrapBody(body string, width int) []string {
	if width < 1 {
		width = 1
	}
	var out []string
	for _, ln := range strings.Split(strings.ReplaceAll(body, "\t", "    "), "\n") {
		if ln == "" {
			out = append(out, "")
			continue
		}
		out = append(out, strings.Split(ansi.Wrap(ln, width, ""), "\n")...)
	}
	return out
}

func mailPlaceholder(msg string, width, bodyH int) mailResult {
	body := lipgloss.Place(width, bodyH, lipgloss.Center, lipgloss.Center, roleValueDim.Render(msg))
	out := strings.Split(body, "\n")
	for len(out) < bodyH {
		out = append(out, strings.Repeat(" ", width))
	}
	return mailResult{lines: out[:bodyH]}
}

// renderMail lays the mail list out for a width x bodyH area. Pure: all
// inputs are explicit, so it is testable without a model. It returns exactly
// bodyH lines of exactly width cells.
func renderMail(row *Agent, rosterID string, am *AgentMail, merr error, salt string, scroll, width, bodyH int, now time.Time) mailResult {
	if bodyH < 1 {
		return mailResult{}
	}
	name := "agent"
	if row != nil {
		name = fleetDisplayName(*row)
	}
	switch {
	case rosterID == "":
		return mailPlaceholder("no roster entry for "+name+" - mail unavailable", width, bodyH)
	case merr != nil:
		var ae *apiError
		if errors.As(merr, &ae) && (ae.status == 404 || ae.status == 405) {
			return mailPlaceholder("mail view needs a newer hub", width, bodyH)
		}
		return mailPlaceholder("mail unavailable: "+ellipsize(stripControl(merr.Error()), width-20), width, bodyH)
	case am == nil:
		return mailPlaceholder("loading mail...", width, bodyH)
	case len(am.Mail) == 0:
		return mailPlaceholder("no pending mail for "+name, width, bodyH)
	}

	inner := width - 2
	if inner < 1 {
		inner = 1
	}
	label := func(s string) string { return roleLabel.Render(fmt.Sprintf("%-7s", s)) }
	thin := " " + roleRule.Render(strings.Repeat("─", inner))
	thick := roleRule.Render(strings.Repeat("━", width))

	var all []string
	for i, it := range am.Mail {
		if i > 0 {
			all = append(all, thick)
		}
		from := mailSenderName(it.From)
		nc := display.EntityColor(from, salt)
		sender := display.RGB(nc[0], nc[1], nc[2]) + from + display.RESET
		all = append(all, " "+label("From:")+sender)
		date := "?"
		if t, err := time.Parse(time.RFC3339Nano, it.At); err == nil {
			date = t.UTC().Format("Mon 2006-01-02 15:04:05 UTC")
		}
		all = append(all, " "+label("Date:")+roleAccent.Render(date))
		age := mailAge(it, now)
		line := " " + label("Age:") + rgbStyle(grad(float64(age)/float64(mailAgeFull))).Render(mailClock(age))
		if it.Class == "stop" {
			line += "  " + roleError.Bold(true).Render("[STOP]")
		} else if it.Class != "" && it.Class != "normal" {
			line += "  " + roleLabel.Render("["+strings.ToUpper(it.Class)+"]")
		}
		if it.WuID != nil && *it.WuID != "" {
			line += "  " + roleLabel.Render("WU:") + " " + roleEst.Render(*it.WuID)
		}
		all = append(all, line)
		all = append(all, thin)
		switch {
		case it.Body != nil:
			// A dim gutter no header line uses, so a body that imitates
			// "From:" / a rule cannot pass for a header block.
			for _, ln := range wrapBody(*it.Body, inner-2) {
				all = append(all, " "+roleRule.Render("│")+" "+roleValue.Render(ln))
			}
		case it.BodyWithheld:
			all = append(all, " "+roleValueDim.Render("[body withheld]"))
		case it.Purged:
			all = append(all, " "+roleValueDim.Render("[body purged]"))
		default:
			all = append(all, " "+roleValueDim.Render("[no body]"))
		}
	}

	res := mailResult{page: bodyH - 1}
	if res.page < 1 {
		res.page = 1
	}
	if len(all) > bodyH {
		res.overflow = true
		res.maxScroll = len(all) - bodyH
	}
	start := clampInt(scroll, 0, res.maxScroll)
	end := start + bodyH
	if end > len(all) {
		end = len(all)
	}
	for _, ln := range all[start:end] {
		if w := lipgloss.Width(ln); w < width {
			ln += strings.Repeat(" ", width-w)
		} else if w > width {
			ln = ansi.Truncate(ln, width, "")
		}
		res.lines = append(res.lines, ln)
	}
	for len(res.lines) < bodyH {
		res.lines = append(res.lines, strings.Repeat(" ", width))
	}
	return res
}

func (d *mailModel) render(width, bodyH int, now time.Time) mailResult {
	return renderMail(d.selectedRow, d.rosterID, d.data, d.err, d.salt, d.scroll, width, bodyH, now)
}

// pageScroll moves the list by one page (dir +1 / -1), clamped.
func (d *mailModel) pageScroll(dir, width, bodyH int) {
	res := d.render(width, bodyH, time.Now())
	if !res.overflow {
		d.scroll = 0
		return
	}
	d.scroll = clampInt(d.scroll+dir*res.page, 0, res.maxScroll)
}

// View renders the pane: a title band plus the body, exactly width x height.
func (d *mailModel) View(width, height int, focused, colorize bool) string {
	bodyH := height - 1
	if bodyH < 0 {
		bodyH = 0
	}
	name := "agent"
	if d.selectedRow != nil {
		name = fleetDisplayName(*d.selectedRow)
	}
	title := "mail · " + name
	if d.data != nil {
		title += fmt.Sprintf(" (%d)", d.data.Depth)
	}
	res := d.render(width, bodyH, time.Now())
	right := roleLabel.Render("esc close")
	if res.overflow {
		right = roleLabel.Render("PgDn more · esc close")
	}
	left := lipgloss.NewStyle().Bold(true).Foreground(tui.ColorAccent).Render(title)
	return renderTitleBand(left, right, width, focused, colorize) + "\n" + strings.Join(res.lines, "\n")
}
