package main

import (
	"strings"
	"testing"

	"github.com/bmjdotnet/teamster/internal/display"
)

// treeLines renders each team member row as the on-screen "prefix+@name"
// with ANSI stripped, the string whose rune columns the operator sees.
func treeLines(rows []fleetRow) []string {
	var out []string
	for _, fr := range rows {
		if fr.isHeader {
			continue
		}
		out = append(out, display.StripANSI(fr.prefix+fleetRowName(fr)))
	}
	return out
}

func TestFleetTreeLeaders(t *testing.T) {
	L := treeAgent("", "L", "", "lead")
	tests := []struct {
		name string
		rows []Agent
		want []string
	}{
		{"lead only", []Agent{L}, []string{"└@lead"}},
		{"lead with teammates", []Agent{L,
			treeAgent("a", "a", "L", "teammate"), treeAgent("b", "b", "L", "teammate")},
			[]string{"└@lead", "  ├@a", "  └@b"}},
		{"teammate with subagents", []Agent{L,
			treeAgent("t", "t", "L", "teammate"),
			treeAgent("s1", "s1", "t", "subagent"), treeAgent("s2", "s2", "t", "subagent"),
			treeAgent("u", "u", "L", "teammate")},
			[]string{"└@lead", "  ├@t", "  │ ├─@s1", "  │ └─@s2", "  └@u"}},
		{"subagent of subagent", []Agent{L,
			treeAgent("t", "t", "L", "teammate"),
			treeAgent("s1", "s1", "t", "subagent"), treeAgent("ss1", "ss1", "s1", "subagent")},
			[]string{"└@lead", "  └@t", "    └─@s1", "      └─@ss1"}},
		{"beyond the depth cap rows clamp but keep the outer guide while a sibling follows", []Agent{L,
			treeAgent("t1", "t1", "L", "teammate"),
			treeAgent("s1", "s1", "t1", "subagent"), treeAgent("ss1", "ss1", "s1", "subagent"),
			treeAgent("sss1", "sss1", "ss1", "subagent"), treeAgent("ssss1", "ssss1", "sss1", "subagent"),
			treeAgent("t2", "t2", "L", "teammate")},
			[]string{"└@lead", "  ├@t1", "  │ └─@s1", "  │   └─@ss1", "  │   └─@sss1", "  │   └─@ssss1", "  └@t2"}},
		{"screenshot: NULL-parent teammates nest under the lead", []Agent{L,
			treeAgent("lab-4", "a", "L", "teammate"), treeAgent("test-harness", "b", "L", "teammate"),
			treeAgent("lab-review-2", "d", "", "teammate"), treeAgent("lab-5", "f", "", "teammate")},
			[]string{"└@lead", "  ├@lab-4", "  ├@test-harness", "  ├@lab-review-2", "  └@lab-5"}},
		{"unresolvable parent_ref stays a second root; lead guide continues", []Agent{L,
			treeAgent("a", "a", "L", "teammate"),
			treeAgent("stray", "g", "MISSING", "teammate")},
			[]string{"├@lead", "│ └@a", "└@stray"}},
		{"orphan subagent first and last", []Agent{
			treeAgent("o1", "o1", "GONE", "subagent"), L, treeAgent("a", "a", "L", "teammate"),
			treeAgent("o2", "o2", "GONE2", "subagent")},
			[]string{"├↳@o1", "├@lead", "│ └@a", "└↳@o2"}},
		{"subagents keep their parent: spawn directly under lead", []Agent{L,
			treeAgent("x", "x", "L", "subagent"), treeAgent("t", "t", "", "teammate")},
			[]string{"└@lead", "  ├─@x", "  └@t"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := treeLines(fleetTeamMemberRows(tc.rows))
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
			assertGuideContinuity(t, got)
		})
	}
}

// assertGuideContinuity: every "│" must sit in a column where the nearest
// non-blank cell above it is a "├" or "│" (a guide never floats free).
func assertGuideContinuity(t *testing.T, lines []string) {
	t.Helper()
	for i, ln := range lines {
		for col, r := range []rune(ln) {
			if r != '│' {
				continue
			}
			ok := false
			for j := i - 1; j >= 0; j-- {
				up := []rune(lines[j])
				if col >= len(up) || up[col] == ' ' {
					continue
				}
				ok = up[col] == '├' || up[col] == '│'
				break
			}
			if !ok {
				t.Errorf("row %d %q: guide at col %d has no parent branch above", i, ln, col)
			}
		}
	}
}

func TestFleetTreeLeadersCollapsedAndFiltered(t *testing.T) {
	lead := func(team string) Agent { a := treeAgent("", "L", "", "lead"); a.TeamName = team; return a }
	g1 := agentGroup{sessionID: "s-one", rows: []Agent{lead("one"),
		treeAgent("t", "t", "L", "teammate"), treeAgent("q", "q", "", "teammate")}}
	g2 := agentGroup{sessionID: "s-two", rows: []Agent{lead("two"), treeAgent("u", "u", "L", "teammate")}}

	t.Run("collapsed header contributes no member rows; expanded sibling is independent", func(t *testing.T) {
		got := fleetForestRows([]agentGroup{g1, g2}, map[string]bool{"s-one": true}, false)
		want := []string{"H:#one", "H:#two", "└@lead", "  └@u"}
		if strings.Join(forestNames(got), "|") != strings.Join(want, "|") {
			t.Errorf("got %v want %v", forestNames(got), want)
		}
	})
	t.Run("expanded", func(t *testing.T) {
		got := fleetForestRows([]agentGroup{g1}, nil, false)
		want := []string{"H:#one", "└@lead", "  ├@t", "  └@q"}
		if strings.Join(forestNames(got), "|") != strings.Join(want, "|") {
			t.Errorf("got %v want %v", forestNames(got), want)
		}
	})
	t.Run("filtered: hidden parent promotes its child", func(t *testing.T) {
		rows := []Agent{lead("f"), treeAgent("t", "t", "L", "teammate"), treeAgent("s", "s", "t", "subagent")}
		visible := rows[:1:1]
		visible = append(visible, rows[2]) // teammate filtered out; subagent's parent_ref dangles
		got := treeLines(fleetTeamMemberRows(visible))
		want := []string{"├@lead", "└↳@s"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("got %v want %v", got, want)
		}
	})
}

func TestFleetNullParentFallbackStaysInLeadSession(t *testing.T) {
	L := treeAgent("", "L", "", "lead")
	L.SessionID = "s1"
	same := treeAgent("same", "a", "", "teammate")
	same.SessionID = "s1"
	other := treeAgent("other", "b", "", "teammate")
	other.SessionID = "s2"
	got := treeLines(fleetTeamMemberRows([]Agent{L, same, other}))
	want := []string{"├@lead", "│ └@same", "└@other"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %v want %v", got, want)
	}
}
