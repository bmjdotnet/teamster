package main

import (
	"encoding/json"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestParseContextBreakdown(t *testing.T) {
	raw := json.RawMessage(`{"source":"engine","window":200000,"categories":[{"name":"messages","tokens":100},{"name":"weird_new","tokens":5}]}`)
	b := parseContextBreakdown(raw)
	if b == nil || len(b.Categories) != 2 || b.Categories[1].Name != "weird_new" {
		t.Fatalf("unknown category not preserved: %+v", b)
	}
	for _, bad := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`{bad`), json.RawMessage(`{"categories":[]}`)} {
		if parseContextBreakdown(bad) != nil {
			t.Errorf("expected nil for %q", bad)
		}
	}
}

func TestFleetDetailKeyOpensBreakdown(t *testing.T) {
	rid := "r1"
	m := model{width: 120, height: 50}
	m.agents.setRows([]Agent{{SessionID: "s1", AgentName: "echo", RosterID: &rid, Liveness: "live"}})
	key := func(k string) {
		fleetView{m: &m}.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
	}
	key("j") // land on an agent row (row 0 may be a team header)
	key("d")
	if !m.fleet.detailOpen {
		// cursor may sit on a header; move once more
		key("j")
		key("d")
	}
	if !m.fleet.detailOpen || m.detail.rosterID != rid {
		t.Fatalf("d did not open detail for the agent: open=%v roster=%q", m.fleet.detailOpen, m.detail.rosterID)
	}
	m.detail.setSnapshot(&Snapshot{ContextBreakdown: json.RawMessage(`{"source":"engine","window":1000,"categories":[{"name":"messages","tokens":400}]}`)}, nil)
	out := fleetView{m: &m}.View(120, 50)
	if !strings.Contains(out, "CONTEXT BREAKDOWN") {
		t.Errorf("fleet view does not render the breakdown when detail is open:\n%s", out)
	}
	key("d")
	if m.fleet.detailOpen {
		t.Error("second d should close detail")
	}
}

func TestAgentSanitizeAndActivity(t *testing.T) {
	a := Agent{AgentName: "@x\u001b]0;t\u0007", CurrentFocus: "f\u001b[31m", Model: "m\u009b"}
	a.sanitize()
	if strings.ContainsAny(a.AgentName+a.CurrentFocus+a.Model, "\u001b\u0007\u009b") {
		t.Errorf("agent not sanitized: %+v", a)
	}
	if got := sanitizeActivity("a\u001b[31mb\tc"); strings.ContainsRune(got, 0x1b) || got != "a[31mb c" {
		t.Errorf("sanitizeActivity = %q", got)
	}
}
