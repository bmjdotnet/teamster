package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
)

const orphanDispatchWarning = "no WMS task — orphan dispatch"

const orphanDispatchLookupTimeout = 250 * time.Millisecond

// sessionHasWMSContext reports whether sessionID is working under a WMS entity,
// which is what makes a SendMessage from it a tracked dispatch rather than an
// orphan. Session-wide on purpose: an in-process teammate shares the lead's
// session, and a reply or a poke about an existing work unit is covered by
// whichever agent in the session holds focus.
//
// The in-memory tracker alone is not a sound answer. Its refs are dropped when
// the sweeper evicts a (session, agent) key idle past SessionTimeout (5m by
// default, a normal wait for a lead between teammate reports) and on hookd
// restart, and wms_claimWorkUnit never writes them at all. The durable focus
// intervals survive all three, so a tracker miss falls through to the store.
// A store error answers true: a warning that can't be backed by evidence is
// noise, and noise is the defect being fixed.
func (s *Server) sessionHasWMSContext(ctx context.Context, sessionID string, at time.Time) bool {
	for _, r := range s.sessions.GetEntityRefsForSession(sessionID) {
		if len(r.OutcomeIDs) > 0 || len(r.WorkunitIDs) > 0 {
			return true
		}
	}
	if s.obsStore == nil || sessionID == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, orphanDispatchLookupTimeout)
	defer cancel()
	_, ok, err := s.obsStore.FocusEntityInSession(ctx, sessionID, at)
	if err != nil {
		slog.Warn("orphan dispatch: focus lookup failed, not warning", "session", sessionID, "error", err)
		return true
	}
	return ok
}

// dispatchHasWMSContext extends sessionHasWMSContext to a pane teammate, which
// runs in its own session: a teammate working under a lead who holds focus is
// a tracked dispatch even before it claims anything, the same answer an
// in-process teammate gets by sharing the lead's session. The root comes from
// the argv-walk hint on this event, else a root learned from the session's
// earlier lineage-stamped events — the mailbox's own scope sources, minus the
// stamped _session_root, which is not set until after this check.
func (s *Server) dispatchHasWMSContext(ctx context.Context, event hook.HookEvent, data map[string]interface{}, at time.Time) bool {
	if s.sessionHasWMSContext(ctx, event.SessionID, at) {
		return true
	}
	root, _ := data["_parent_session_id"].(string)
	if root == "" {
		root, _ = s.learnedRoots.get(event.SessionID, at)
	}
	return root != "" && root != event.SessionID && s.sessionHasWMSContext(ctx, root, at)
}
