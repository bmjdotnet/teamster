package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/charmbracelet/lipgloss"
)

func headerFixture(team, sid, user, host, focus string, collapsed bool, nMembers int) fleetRow {
	first := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	lead := Agent{SessionID: sid, TeamName: team, Runtime: "claude_code", Liveness: "live", Username: user, Host: host, SessionFirstSeen: &first}
	members := []Agent{lead}
	for i := 1; i < nMembers; i++ {
		members = append(members, Agent{SessionID: sid, AgentName: fmt.Sprintf("m%d", i), TeamName: team, Liveness: "live"})
	}
	return fleetRow{isHeader: true, agent: lead, label: "#" + team, sessionID: sid, focus: focus, members: members, collapsed: collapsed}
}

func headerFixtures() []fleetRow {
	return []fleetRow{
		headerFixture("deskweaver", "a9a8f6db-1111", "amy", "desktop", "Ship desk window menus and live-windows fixes for the whole fleet view", true, 9),
		headerFixture("misterclean", "cf29aebf-2222", "amy", "node", "ctop + Grafana polish batch on release/v0.3.2", false, 1),
		headerFixture("x", "0123abcd-3333", "alice", "workstation-long", "", true, 2),
	}
}

func TestFleetHeaderColumnsAlignAndFitWidth(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	for _, width := range []int{80, 120, 160} {
		cs := fleetColumnsForWidth(width)
		cs, _ = fleetLayoutFor(width, 8, cs)
		rows := headerFixtures()
		hl := fleetHeaderCols(rows)
		var out []string
		for _, fr := range rows {
			out = append(out, display.StripANSI(v.renderTeamHeaderRow(fr, false, cs, hl, width)))
		}
		for i, ln := range out {
			if w := lipgloss.Width(ln); w > width {
				t.Errorf("width %d header %d is %d wide: %q", width, i, w, ln)
			}
		}
		// hash and $ columns line up on every header
		hashCols := map[int]bool{}
		for i, ln := range out {
			h := runeIndex(ln, sessionPrefix8(rows[i].sessionID))
			if h < 0 {
				t.Fatalf("width %d header %d lacks session hash: %q", width, i, ln)
			}
			hashCols[h] = true
		}
		if len(hashCols) != 1 {
			t.Errorf("width %d: hash columns differ %v\n%s", width, hashCols, strings.Join(out, "\n"))
		}
		// (user@host) column
		uh := map[int]bool{}
		for _, ln := range out {
			uh[runeIndex(ln, "(")] = true
		}
		if len(uh) != 1 {
			t.Errorf("width %d: (user@host) columns differ %v\n%s", width, uh, strings.Join(out, "\n"))
		}
		// goal sits between (u@h) and the hash
		if width >= 120 {
			g := runeIndex(out[1], "ctop + Grafana")
			if g < runeIndex(out[1], ")") || g > runeIndex(out[1], "cf29aebf") {
				t.Errorf("width %d: goal not between (u@h) and hash: %q", width, out[1])
			}
		}
	}
}

func TestFleetHeaderCollapsedAndExpandedShareColumns(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	a := headerFixture("same", "deadbeef-1", "amy", "node", "goal", true, 3)
	b := a
	b.collapsed = false
	hl := fleetHeaderCols([]fleetRow{a, b})
	la := display.StripANSI(v.renderTeamHeaderRow(a, false, cs, hl, 160))
	lb := display.StripANSI(v.renderTeamHeaderRow(b, false, cs, hl, 160))
	if runeIndex(la, "deadbeef") != runeIndex(lb, "deadbeef") {
		t.Errorf("hash column moved between collapsed and expanded:\n%q\n%q", la, lb)
	}
	if !strings.Contains(la, "3 agents") || strings.Contains(lb, "agents") {
		t.Errorf("count only on collapsed:\n%q\n%q", la, lb)
	}
	if lipgloss.Width(la) != lipgloss.Width(lb) {
		t.Errorf("widths differ")
	}
}

func TestFleetHeaderGoalGreedyEllipsis(t *testing.T) {
	m := model{width: 120, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(120)
	fr := headerFixture("t", "abcd1234-9", "amy", "node", strings.Repeat("goal words ", 30), false, 1)
	out := display.StripANSI(v.renderTeamHeaderRow(fr, false, cs, fleetHeaderCols([]fleetRow{fr}), 120))
	if !strings.Contains(out, "…") {
		t.Errorf("long goal should be ellipsised: %q", out)
	}
	if lipgloss.Width(out) != 120 {
		t.Errorf("row width = %d, want exactly 120: %q", lipgloss.Width(out), out)
	}
}

func TestFleetHeaderUserHostColours(t *testing.T) {
	m := model{width: 160, colorize: true}
	v := fleetView{m: &m}
	cs := fleetColumnsForWidth(160)
	mk := func(sid string) string {
		fr := headerFixture("t", sid, "amy", "node", "", false, 1)
		return v.renderTeamHeaderRow(fr, false, cs, fleetHeaderCols([]fleetRow{fr}), 160)
	}
	u, h := display.EntityColor("amy", ""), display.EntityColor("node", "")
	for _, sid := range []string{"aaaaaaaa-1", "bbbbbbbb-2"} {
		raw := mk(sid)
		if !strings.Contains(raw, display.RGB(u[0], u[1], u[2])+"amy") {
			t.Errorf("user not coloured EntityColor(user,\"\") for session %s: %q", sid, raw)
		}
		if !strings.Contains(raw, display.RGB(h[0], h[1], h[2])+"node") {
			t.Errorf("host not coloured EntityColor(host,\"\") for session %s: %q", sid, raw)
		}
	}
}

func TestFleetHeaderWideRunesStayInColumns(t *testing.T) {
	m := model{width: 120, colorize: true}
	v := fleetView{m: &m}
	for _, width := range []int{80, 120} {
		cs := fleetColumnsForWidth(width)
		cs, _ = fleetLayoutFor(width, 8, cs)
		rows := []fleetRow{
			headerFixture("deskweaver", "a9a8f6db-1111", "amy", "desktop", "🚀 Ship 🚀 desk window menus and live-windows fixes 🚀 for the whole fleet", true, 3),
			headerFixture("团队名称", "cf29aebf-2222", "用户", "主机名", "全部中文的目标说明文字全部中文的目标说明文字全部中文的目标说明文字全部中文", false, 1),
			headerFixture("plain", "0123abcd-3333", "amy", "node", "ascii goal", false, 1),
		}
		hl := fleetHeaderCols(rows)
		cols := map[int]bool{}
		for i, fr := range rows {
			ln := display.StripANSI(v.renderTeamHeaderRow(fr, false, cs, hl, width))
			if w := lipgloss.Width(ln); w > width {
				t.Errorf("width %d header %d overflows (%d cells): %q", width, i, w, ln)
			}
			// the hash column, measured in CELLS, must be identical
			idx := strings.Index(ln, sessionPrefix8(fr.sessionID))
			cols[lipgloss.Width(ln[:idx])] = true
		}
		if len(cols) != 1 {
			t.Errorf("width %d: hash cell-columns differ %v", width, cols)
		}
	}
}

func TestPadTruncIsCellAccurate(t *testing.T) {
	for _, in := range []string{"🚀🚀🚀🚀🚀🚀", "全部中文全部中文", "ab🚀cd🚀ef", display.RGB(1, 2, 3) + "🚀🚀🚀🚀🚀🚀" + display.RESET} {
		for w := 1; w <= 12; w++ {
			if got := lipgloss.Width(padTrunc(in, w)); got != w {
				t.Errorf("padTrunc(%q,%d) = %d cells", in, w, got)
			}
			if got := lipgloss.Width(padRight(in, w)); got != w {
				t.Errorf("padRight(%q,%d) = %d cells", in, w, got)
			}
		}
	}
}

func TestFleetForestGoalComesOnlyFromSessionGoal(t *testing.T) {
	lead := treeAgent("", "L", "", "lead")
	lead.TeamName = "t"
	lead.CurrentFocus = "free text focus"
	lead.SessionGoal = "Outcome Title"
	g := agentGroup{sessionID: "sess-g", rows: []Agent{lead}}
	got := fleetForestRows([]agentGroup{g}, nil, false)
	if got[0].focus != "Outcome Title" {
		t.Errorf("team header goal = %q, want the session_goal", got[0].focus)
	}
	lead.SessionGoal = ""
	got = fleetForestRows([]agentGroup{{sessionID: "sess-g", rows: []Agent{lead}}}, nil, false)
	if got[0].focus != "" {
		t.Errorf("without session_goal the goal must be blank, never the focus text; got %q", got[0].focus)
	}
	// teamless multi-agent sessions get a goal column too
	l2 := treeAgent("", "L2", "", "lead")
	l2.SessionGoal = "Teamless goal"
	m := treeAgent("m", "M", "L2", "teammate")
	got = fleetForestRows([]agentGroup{{sessionID: "sess-h", rows: []Agent{l2, m}}}, nil, false)
	if got[0].focus != "Teamless goal" {
		t.Errorf("teamless multi-agent goal = %q", got[0].focus)
	}
}
