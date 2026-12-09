package main

import (
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/display"
	"github.com/bmjdotnet/teamster/internal/render"
)

const (
	leadSessionID     = "11111111-aaaa-4bbb-8ccc-000000000001"
	teammateSessionID = "22222222-aaaa-4bbb-8ccc-000000000002"
)

func splitSessionFleet() []Agent {
	leadRoster, tmRoster := "roster-lead", "roster-tm"
	return []Agent{
		{RosterID: &leadRoster, SessionID: leadSessionID, AgentName: "", TeamName: "crew", Liveness: "live", Relationship: "lead"},
		{RosterID: &tmRoster, SessionID: teammateSessionID, AgentName: "@warden", TeamName: "crew", Liveness: "live", Relationship: "teammate", ParentRef: &leadRoster},
	}
}

func treeRowOut(t *testing.T, m *model, name string) string {
	t.Helper()
	cs := fleetColumnsForWidth(160)
	cs, layout := fleetLayoutFor(160, 8, cs)
	v := fleetView{m: m}
	for _, fr := range fleetTreeRows(m.agents.allRows, false) {
		if !fr.isHeader && fleetDisplayName(fr.agent) == name {
			return v.renderAgentRow(fr, false, cs, layout, 160)
		}
	}
	t.Fatalf("tree row %s not found", name)
	return ""
}

// A teammate whose own session differs from its lead's must hash to the same
// colour on the tree and the activity pane, whether the hub stamped
// session_root or ctop had to resolve it from the health snapshot.
func TestIdentitySalt_TeammateWithDistinctSession_PanesAgree(t *testing.T) {
	m := model{width: 160, colorize: true}
	m.agents.setRows(splitSessionFleet())
	m.activity.lin = m.agents.lin

	want := display.EntityColor("@warden", leadSessionID)
	wantRGB := display.RGB(want[0], want[1], want[2])
	if own := display.EntityColor("@warden", teammateSessionID); own == want {
		t.Fatal("test fixture degenerate: colours coincide")
	}
	if out := treeRowOut(t, &m, "@warden"); !strings.Contains(out, wantRGB+"@warden") {
		t.Errorf("tree row not salted with root session: %q", out)
	}

	cases := map[string]render.Record{
		"hub-stamped":   {Session: teammateSessionID[:12], SessionFull: teammateSessionID, SessionRoot: leadSessionID, Team: "crew", AgentName: "@warden", Tag: "READ", Display: "x"},
		"fallback":      {Session: teammateSessionID[:12], AgentName: "@warden", Tag: "READ", Display: "x"},
		"fallback-full": {Session: teammateSessionID[:12], SessionFull: teammateSessionID, AgentName: "@warden", Tag: "READ", Display: "x"},
	}
	for name, rec := range cases {
		am := newActivityModel()
		am.lin = m.agents.lin
		am.append(rec)
		out := am.View(160, 3, true, true)
		if !strings.Contains(out, wantRGB+"@warden") {
			t.Errorf("%s: activity agent colour not salted with root session: %q", name, out)
		}
		tc := teamTintRGB(agentGroup{sessionID: leadSessionID, rows: splitSessionFleet()}) // the tree-side implementation (issue #20), not a restatement
		if !strings.Contains(out, display.RGB(tc[0], tc[1], tc[2])+"#crew") {
			t.Errorf("%s: #crew not coloured with the tree-header team convention: %q", name, out)
		}
		plain := display.StripANSI(out)
		if !strings.Contains(plain, "#crew") {
			t.Errorf("%s: session column should read #crew, got %q", name, plain)
		}
	}
}

// Fields absent and nothing in the snapshot: degrade to the record's own
// session, 8-char prefix label.
func TestIdentitySalt_NoParentNoSnapshot_Degrades(t *testing.T) {
	rec := render.Record{Session: leadSessionID[:12], AgentName: "@solo", Tag: "READ", Display: "x"}
	am := newActivityModel()
	am.append(rec)
	out := am.View(160, 3, true, true)
	want := display.EntityColor("@solo", leadSessionID[:12])
	if !strings.Contains(out, display.RGB(want[0], want[1], want[2])) {
		t.Errorf("unresolved record should salt with its own session: %q", out)
	}
	if !strings.Contains(display.StripANSI(out), leadSessionID[:8]) {
		t.Errorf("session column should show the 8-char prefix: %q", out)
	}
}

// No parent_ref: root is the agent itself, so tree and activity (hub-stamped
// session_root == session_full) agree.
func TestIdentitySalt_NoParent_RootIsSelf(t *testing.T) {
	lead := splitSessionFleet()[:1]
	m := model{width: 160, colorize: true}
	m.agents.setRows(lead)
	if got := m.agents.rootSession(lead[0]); got != leadSessionID {
		t.Errorf("rootSession = %q, want %q", got, leadSessionID)
	}
	rec := render.Record{Session: leadSessionID[:12], SessionFull: leadSessionID, SessionRoot: leadSessionID, Team: "crew", Tag: "READ", Display: "x"}
	lines := render.FormatLine(rec, nil, 8, 8, noTeam)
	want := display.EntityColor("@lead", leadSessionID)
	if !strings.Contains(strings.Join(lines, ""), display.RGB(want[0], want[1], want[2])) {
		t.Errorf("lead colour mismatch: %q", lines)
	}
	if out := treeRowOut(t, &m, "@lead"); !strings.Contains(out, display.RGB(want[0], want[1], want[2])) {
		t.Errorf("tree lead colour mismatch: %q", out)
	}
}

// The lineage index must come from the complete, unfiltered snapshot:
// under --team the lead (empty team_name here) is filtered out of the rows
// shown, but the tree must still resolve the teammate's root to the lead so it
// agrees with the hub-stamped session_root the activity pane trusts.
func TestIdentitySalt_TeamFilterDropsLead_PanesStillAgree(t *testing.T) {
	fleet := splitSessionFleet()
	fleet[0].TeamName = ""
	m := model{width: 160, colorize: true, team: "crew"}
	next, _ := m.Update(agentsResultMsg{rows: fleet})
	m = next.(model)
	if len(m.agents.allRows) != 1 {
		t.Fatalf("fixture: expected the lead to be filtered out, got %d rows", len(m.agents.allRows))
	}

	want := display.EntityColor("@warden", leadSessionID)
	wantSeq := display.RGB(want[0], want[1], want[2]) + "@warden"
	if out := treeRowOut(t, &m, "@warden"); !strings.Contains(out, wantSeq) {
		t.Errorf("tree salted on a filtered view, not the lead's session: %q", out)
	}

	rec := render.Record{Session: teammateSessionID[:12], SessionFull: teammateSessionID, SessionRoot: leadSessionID, AgentName: "@warden", Tag: "READ", Display: "x"}
	m.activity.append(rec)
	if out := m.activity.View(160, 3, true, true); !strings.Contains(out, wantSeq) {
		t.Errorf("activity colour disagrees: %q", out)
	}
}

// Records appended before the first health poll measured unresolved labels;
// installing the snapshot must re-fit the session column.
func TestActivitySetLineage_RefitsSessionWidth(t *testing.T) {
	am := newActivityModel()
	am.append(render.Record{Session: teammateSessionID[:12], SessionFull: teammateSessionID, AgentName: "@warden", Tag: "READ", Display: "x"})
	if am.sessionWidth != render.SessionColMin {
		t.Fatalf("pre-snapshot width = %d, want %d", am.sessionWidth, render.SessionColMin)
	}
	fleet := splitSessionFleet()
	for i := range fleet {
		fleet[i].TeamName = "longcrewname"
	}
	am.setLineage(newLineageIndex(fleet))
	if want := len("#longcrewname"); am.sessionWidth != want {
		t.Errorf("width = %d after resolution to #longcrewname, want %d", am.sessionWidth, want)
	}
}

// GitHub #43: lead with no team_name, teammates carrying an auto-generated
// "session-<prefix8>" team. The activity column must not surface the member's
// own auto-team; it degrades to the root session prefix8.
func TestIdentitySalt_LeadWithoutTeam_DoesNotAdoptMemberAutoTeam(t *testing.T) {
	fleet := splitSessionFleet()
	fleet[0].TeamName = ""
	fleet[1].TeamName = "session-" + leadSessionID[:8]
	am := newActivityModel()
	am.lin = newLineageIndex(fleet)
	am.append(render.Record{Session: teammateSessionID[:12], SessionFull: teammateSessionID, AgentName: "@warden", Tag: "READ", Display: "x"})
	plain := display.StripANSI(am.View(160, 3, true, true))
	if strings.Contains(plain, "#session-") {
		t.Errorf("member auto-team leaked into the session column: %q", plain)
	}
	if !strings.Contains(plain, leadSessionID[:8]) {
		t.Errorf("session column should show the root prefix8: %q", plain)
	}
}
