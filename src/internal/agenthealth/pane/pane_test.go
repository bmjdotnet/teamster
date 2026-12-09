package pane

import (
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
)

func TestTeammateName(t *testing.T) {
	e := func(name, backend string) store.RosterEntry {
		return store.RosterEntry{AgentName: name, Backend: backend}
	}
	cases := []struct {
		name    string
		entries []store.RosterEntry
		want    string
		ok      bool
	}{
		{"sole pane row", []store.RosterEntry{e("@pa", store.BackendPane)}, "@pa", true},
		{"pane plus its subagent", []store.RosterEntry{e("@pa", store.BackendPane), e("@h", store.BackendSubagent)}, "@pa", true},
		{"a lead row disqualifies", []store.RosterEntry{e("", store.BackendLead), e("@pa", store.BackendPane)}, "", false},
		{"two pane rows are ambiguous", []store.RosterEntry{e("@a", store.BackendPane), e("@b", store.BackendPane)}, "", false},
		{"no pane row", []store.RosterEntry{e("@z", store.BackendInProcess)}, "", false},
		{"no rows", nil, "", false},
	}
	for _, c := range cases {
		if got, ok := TeammateName(c.entries); got != c.want || ok != c.ok {
			t.Errorf("%s: %q %v, want %q %v", c.name, got, ok, c.want, c.ok)
		}
	}
}
