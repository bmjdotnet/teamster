// Package pane holds the one predicate deciding that a session belongs to a
// pane-backend teammate, shared by hookd (re-attributing a lead-shaped report)
// and health-collector (cleaning up the phantom row such reports left).
package pane

import "github.com/bmjdotnet/teamster/internal/store"

// TeammateName returns the roster name of the pane teammate that owns a
// session, given every roster row bound to it: there must be no row with an
// empty agent_name (a real lead) and exactly one with stored backend "pane";
// other rows (subagents the pane teammate spawned, which register under its
// session id) are ignored. Identity comes only from the stored backend, never a
// guess from names.
func TeammateName(entries []store.RosterEntry) (string, bool) {
	name, panes := "", 0
	for _, e := range entries {
		switch {
		case e.AgentName == "":
			return "", false
		case e.Backend == store.BackendPane:
			name = e.AgentName
			panes++
		}
	}
	if panes != 1 {
		return "", false
	}
	return name, true
}
