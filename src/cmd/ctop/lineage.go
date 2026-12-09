package main

import (
	"strings"

	"github.com/bmjdotnet/teamster/internal/lineage"
	"github.com/bmjdotnet/teamster/internal/render"
)

// INVARIANT: a lineageIndex is always built from the complete, unfiltered
// health snapshot. Filtering (--team, age, any future narrowing) is a display
// concern and must never change identity resolution; a filtered index drops
// leads (e.g. one with an empty team_name) and makes the tree resolve a
// different root than the hub-stamped session_root the activity pane trusts.
//
// lineageIndex resolves an agent to the root of its parent_ref chain (a
// roster_id into the same snapshot). It is the single implementation behind
// fleet grouping, the canonical colour salt and the activity pane's
// client-side fallback, so the three can never disagree about who the lead is.
type lineageIndex struct {
	rows     []Agent
	byRoster map[string]Agent
}

func newLineageIndex(rows []Agent) lineageIndex {
	byRoster := make(map[string]Agent, len(rows))
	for _, r := range rows {
		if r.RosterID != nil && *r.RosterID != "" {
			byRoster[*r.RosterID] = r
		}
	}
	return lineageIndex{rows: rows, byRoster: byRoster}
}

// parent reports id's resolvable parent roster id, for lineage.Root.
func (l lineageIndex) parent(id string) (string, bool) {
	r, ok := l.byRoster[id]
	if !ok || r.ParentRef == nil || *r.ParentRef == "" {
		return "", false
	}
	if _, ok := l.byRoster[*r.ParentRef]; !ok {
		return "", false
	}
	return *r.ParentRef, true
}

// rootOf resolves r's lineage root row with the same walk the hub uses for
// session_root (lineage.Root). A row with no roster_id has no id to key the
// walk on, so it starts from its parent_ref instead (a keyless row cannot be
// part of a cycle); with no resolvable parent it is its own root.
func (l lineageIndex) rootOf(r Agent) Agent {
	start := ""
	switch {
	case r.RosterID != nil && *r.RosterID != "":
		start = *r.RosterID
	case r.ParentRef != nil && *r.ParentRef != "":
		start = *r.ParentRef
	}
	if _, ok := l.byRoster[start]; !ok {
		return r
	}
	return l.byRoster[lineage.Root(start, l.parent)]
}

// rootSession is the full session id of r's lineage root: the canonical
// colour salt for every @name rendered for r.
func (l lineageIndex) rootSession(r Agent) string {
	return l.rootOf(r).SessionID
}

// teamOf is the lineage root's team name only. A member's own team_name is
// deliberately not a fallback: when the lead's roster entry has lost its name,
// members can carry an auto-generated "session-<prefix8>" team that reads like
// a real team but isn't (GitHub #43); the root prefix8 is honestly opaque.
func (l lineageIndex) teamOf(r Agent) string {
	return l.rootOf(r).TeamName
}

// match finds the roster row an event record came from: same display name
// and a session id equal to the record's full id (or, when only the 12-char
// prefix is known, starting with it). A row matching on session alone is the
// fallback, since a hub teammate shares its lead's session. That fallback is
// positional (first match in snapshot order), which is safe only because every
// row sharing a session id walks to the same root, so any of them yields the
// same root session and team.
func (l lineageIndex) match(rec render.Record) (Agent, bool) {
	sid := rec.SessionFull
	if sid == "" {
		sid = rec.Session
	}
	if sid == "" {
		return Agent{}, false
	}
	name := fleetDisplayName(Agent{AgentName: rec.AgentName})
	var bySession *Agent
	for i := range l.rows {
		r := &l.rows[i]
		if !strings.HasPrefix(r.SessionID, sid) {
			continue
		}
		if fleetDisplayName(*r) == name {
			return *r, true
		}
		if bySession == nil {
			bySession = r
		}
	}
	if bySession != nil {
		return *bySession, true
	}
	return Agent{}, false
}

// resolveRecord fills a record's SessionRoot and Team from the health
// snapshot when the hub did not stamp them. Fields the hub did stamp are
// kept: a stamped value is the server's answer and is never overridden by the
// client's. Note this precedence is activity-pane only. The tree renders roster
// rows, which carry no stamped value, so the two panes agree because the index
// is built from the complete, unfiltered snapshot (see the lineageIndex
// invariant), not because of this precedence. Residual for session_root: a
// lead absent from the snapshot altogether (no gauge row and a roster row
// older than the health API's fallback window) leaves a teammate's tree row
// salted on its own session while this pane uses the stamped root, until the
// snapshot heals; resolution is render-time, so buffered lines repair
// themselves.
//
// A stamped team is the lineage root's registered team_name (hookd never takes
// a team from the harness's launch-arg --team-name, which is Claude Code's own
// implicit "session-<prefix>" namespace), so it and the snapshot's root team
// are the same value once both exist; a root with no registered team is
// simply absent on both sides.
//
// An unmatched record is returned unchanged and Record.RootSession degrades
// to session_full, then to the 12-char session.
func (l lineageIndex) resolveRecord(rec render.Record) render.Record {
	if rec.SessionRoot != "" && rec.Team != "" {
		return rec
	}
	a, ok := l.match(rec)
	if !ok {
		return rec
	}
	if rec.SessionRoot == "" {
		rec.SessionRoot = l.rootSession(a)
	}
	if rec.Team == "" {
		rec.Team = l.teamOf(a)
	}
	return rec
}
