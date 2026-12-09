package main

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/bmjdotnet/teamster/internal/render"
)

func evt(session, root, agent string, n int) render.Record {
	return render.Record{
		Session: session[:min(12, len(session))], SessionFull: session, SessionRoot: root,
		AgentName: agent, Tag: "READ", Display: fmt.Sprintf("read file-%d", n), Team: "t",
	}
}

func TestStatusBarShowsDAndFAndDropsClosedWarnCrit(t *testing.T) {
	for _, w := range []int{80, 120, 160} {
		m := model{width: w, height: 40, server: "http://hubhost:9125"}
		rid := "r1"
		m.agents.setRows([]Agent{{SessionID: "s1", AgentName: "a", RosterID: &rid, Liveness: "live", PressureLevel: "critical"}})
		m.detail.setAlerts([]Agent{{PressureLevel: "warning"}, {PressureLevel: "critical"}})
		for _, filtered := range []bool{false, true} {
			if filtered {
				m.activity.setAgentFilter(agentFilter{active: true, root: "s1", name: "@a"})
			}
			bar := display.StripANSI(m.statusBar())
			if dw(bar) != w {
				t.Errorf("w=%d: bar is %d cells", w, dw(bar))
			}
			for _, want := range []string{"d detail", "f filter", "q quit", "? help", "visible", "active"} {
				if !strings.Contains(bar, want) {
					t.Errorf("w=%d filtered=%v: missing %q in %q", w, filtered, want, bar)
				}
			}
			for _, bad := range []string{"closed", "WARN", "CRIT"} {
				if strings.Contains(bar, bad) {
					t.Errorf("w=%d: %q must be gone: %q", w, bad, bar)
				}
			}
			if filtered && w >= 80 && !strings.Contains(bar, "filter @a") {
				t.Errorf("w=%d: active filter not shown: %q", w, bar)
			}
		}
		m.activity.clearAgentFilter()
	}
}

func TestAgentFilterBackfillsLiveAndClears(t *testing.T) {
	a := newActivityModel()
	// 60 events, interleaved; the target agent has 20 of them, far more than any
	// visible window would hold.
	for i := 0; i < 60; i++ {
		agent := "@other"
		if i%3 == 0 {
			agent = "@target"
		}
		a.append(evt("sess-aaaaaaaaaaaa", "root-a", agent, i))
	}
	if len(a.filtered()) != 60 {
		t.Fatalf("unfiltered = %d", len(a.filtered()))
	}
	a.setAgentFilter(agentFilter{active: true, root: "root-a", name: "@target"})
	got := a.filtered()
	if len(got) != 20 {
		t.Fatalf("backfill: filtered = %d want all 20 of the agent's events", len(got))
	}
	for _, e := range got {
		if e.rec.AgentName != "@target" {
			t.Fatalf("foreign event in filtered log: %+v", e.rec)
		}
	}
	// A short pane is re-filled with that agent's rows, not left sparse.
	view := display.StripANSI(a.View(100, 8, false, false))
	if n := strings.Count(view, "target"); n < 7 {
		t.Errorf("a 7-row pane should be full of the agent's rows, got %d:\n%s", n, view)
	}
	if !strings.Contains(view, "activity · @target") {
		t.Errorf("title must name the filter:\n%s", view)
	}
	// live events keep flowing for the agent only
	a.append(evt("sess-aaaaaaaaaaaa", "root-a", "@target", 100))
	a.append(evt("sess-aaaaaaaaaaaa", "root-a", "@other", 101))
	if got := a.filtered(); len(got) != 21 || !strings.Contains(got[0].rec.Display, "file-100") {
		t.Errorf("live event for the agent must appear first; len=%d", len(got))
	}
	a.clearAgentFilter()
	if len(a.filtered()) != 62 || strings.Contains(a.View(100, 8, false, false), "(f clears)") {
		t.Error("clearing must restore the full log")
	}
}

func TestAgentFilterDoesNotMixSameNameAcrossSessions(t *testing.T) {
	a := newActivityModel()
	for i := 0; i < 10; i++ {
		a.append(evt("sess-aaaaaaaaaaaa", "root-a", "@worker", i))
		a.append(evt("sess-bbbbbbbbbbbb", "root-b", "@worker", 100+i))
	}
	a.setAgentFilter(agentFilter{active: true, root: "root-a", name: "@worker"})
	got := a.filtered()
	if len(got) != 10 {
		t.Fatalf("filtered = %d want 10", len(got))
	}
	for _, e := range got {
		if e.rec.SessionRoot != "root-a" {
			t.Fatalf("event from another session leaked: %+v", e.rec)
		}
	}
	// an unstamped record resolves through the health snapshot index
	rows := []Agent{{SessionID: "sess-aaaaaaaaaaaa", AgentName: "@worker"}, {SessionID: "sess-bbbbbbbbbbbb", AgentName: "@worker"}}
	a.setLineage(newLineageIndex(rows))
	a.append(render.Record{Session: "sess-aaaaaaaa", SessionFull: "sess-aaaaaaaaaaaa", AgentName: "@worker", Tag: "READ", Display: "unstamped-a"})
	a.append(render.Record{Session: "sess-bbbbbbbb", SessionFull: "sess-bbbbbbbbbbbb", AgentName: "@worker", Tag: "READ", Display: "unstamped-b"})
	var sawA, sawB bool
	for _, e := range a.filtered() {
		sawA = sawA || e.rec.Display == "unstamped-a"
		sawB = sawB || e.rec.Display == "unstamped-b"
	}
	if sawB {
		t.Error("an unstamped event from the other same-named agent leaked through")
	}
	_ = sawA
}

func TestFKeyFiltersSelectedAgentAndInteractsWithDetail(t *testing.T) {
	ridA, ridB := "ra", "rb"
	m := model{width: 120, height: 50}
	m.agents.setRows([]Agent{
		{SessionID: "sess-aaaaaaaaaaaa", AgentName: "@worker", RosterID: &ridA, Liveness: "live"},
		{SessionID: "sess-bbbbbbbbbbbb", AgentName: "@worker", RosterID: &ridB, Liveness: "live"},
	})
	key := func(k string) {
		var msg tea.KeyMsg
		if k == "esc" {
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		} else {
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		fleetView{m: &m}.Update(msg)
	}
	for i := 0; i < 20; i++ {
		m.activity.append(evt("sess-aaaaaaaaaaaa", "", "@worker", i))
		m.activity.append(evt("sess-bbbbbbbbbbbb", "", "@worker", 100+i))
	}
	m.activity.setLineage(m.agents.lin)
	key("j")
	cur := func() Agent {
		rows := fleetView{m: &m}.fleetRowsFor()
		return rows[m.fleet.reconcile(rows)].agent
	}
	if cur().RosterID == nil {
		key("j")
	}
	first := cur()
	key("f")
	if !m.activity.agentFilter.active || m.activity.agentFilter.root != m.agents.rootSession(first) {
		t.Fatalf("f did not pin the agent under the cursor: %+v", m.activity.agentFilter)
	}
	for _, e := range m.activity.filtered() {
		if !strings.HasPrefix(e.rec.SessionFull, first.SessionID[:10]) {
			t.Fatalf("other session's event in the filtered log: %+v", e.rec)
		}
	}
	// the pin stays when the cursor moves
	pinned := m.activity.agentFilter
	key("j")
	if m.activity.agentFilter != pinned {
		t.Error("filter must stay on the chosen agent while the cursor moves")
	}
	// d replaces the log; esc closes d and returns to the still-filtered log
	rows := fleetView{m: &m}.fleetRowsFor()
	for i, r := range rows {
		if !r.isHeader {
			m.fleet.setCursor(rows, i)
			break
		}
	}
	key("d")
	if !m.fleet.detailOpen {
		t.Fatal("d did not open detail")
	}
	key("esc")
	if m.fleet.detailOpen || !m.activity.agentFilter.active {
		t.Errorf("first esc closes detail only: open=%v filter=%v", m.fleet.detailOpen, m.activity.agentFilter.active)
	}
	key("esc")
	if m.activity.agentFilter.active {
		t.Error("second esc clears the filter")
	}
	key("f")
	if !m.activity.agentFilter.active {
		t.Fatal("f should pin again")
	}
	key("f")
	if m.activity.agentFilter.active {
		t.Error("f again clears")
	}
}

func TestFOnTeamHeaderIsIgnored(t *testing.T) {
	m := model{width: 120, height: 50}
	rid := "ra"
	m.agents.setRows([]Agent{{SessionID: "s1", AgentName: "@a", TeamName: "t", RosterID: &rid, Liveness: "live"}, {SessionID: "s1", AgentName: "@b", TeamName: "t", Liveness: "live"}})
	rows := fleetView{m: &m}.fleetRowsFor()
	for i, r := range rows {
		if r.isHeader {
			m.fleet.setCursor(rows, i)
			fleetView{m: &m}.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("f")})
			if m.activity.agentFilter.active {
				t.Error("f on a header must not pin anything")
			}
			return
		}
	}
}

func TestAgentFilterIsInstanceExactWithAgentID(t *testing.T) {
	a := newActivityModel()
	mk := func(id string, n int) render.Record {
		r := evt("sess-aaaaaaaaaaaa", "root-a", "@worker", n)
		r.AgentID = id
		return r
	}
	for i := 0; i < 5; i++ {
		a.append(mk("id-one", i))
		a.append(mk("id-two", 10+i)) // same session, same name, different instance
	}
	a.append(evt("sess-aaaaaaaaaaaa", "root-a", "@worker", 99)) // old hub: no agent_id
	a.setAgentFilter(agentFilter{active: true, root: "root-a", name: "@worker", agentID: "id-one"})
	got := a.filtered()
	for _, e := range got {
		if e.rec.AgentID == "id-two" {
			t.Fatalf("a different instance of the same name leaked: %+v", e.rec)
		}
	}
	if len(got) != 6 { // 5 exact + the unstamped record falls back to the name
		t.Errorf("filtered = %d want 6", len(got))
	}
	// a pin without an id (older hub / roster without agent_id) falls back to root+name
	a.setAgentFilter(agentFilter{active: true, root: "root-a", name: "@worker"})
	if n := len(a.filtered()); n != 11 {
		t.Errorf("name fallback = %d want 11", n)
	}
	// the pin the f key builds carries the row's agent_id
	m := model{width: 120, height: 50}
	m.agents.setRows([]Agent{{SessionID: "sess-aaaaaaaaaaaa", AgentName: "@worker", AgentID: "id-one", Liveness: "live"}})
	rows := fleetView{m: &m}.fleetRowsFor()
	for i, r := range rows {
		if !r.isHeader {
			m.fleet.setCursor(rows, i)
		}
	}
	fleetView{m: &m}.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("f")})
	if m.activity.agentFilter.agentID != "id-one" {
		t.Errorf("pin lost the agent_id: %+v", m.activity.agentFilter)
	}
}
