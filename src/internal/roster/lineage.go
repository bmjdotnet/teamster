package roster

import (
	"context"

	"github.com/bmjdotnet/teamster/internal/lineage"
	"github.com/bmjdotnet/teamster/internal/store"
)

// LineageReader is the slice of store.Store LineageRoot needs.
type LineageReader interface {
	GetRosterEntry(ctx context.Context, rosterID string) (store.RosterEntry, error)
}

// LineageRoot follows start's parent_ref chain to its root using
// lineage.Root, the same walk ctop applies client-side (broken chain stops at
// the last resolvable ancestor, cycle returns start, capped at
// lineage.MaxHops).
func LineageRoot(ctx context.Context, r LineageReader, start store.RosterEntry) store.RosterEntry {
	rows := map[string]store.RosterEntry{start.RosterID: start}
	root := lineage.Root(start.RosterID, func(id string) (string, bool) {
		e, ok := rows[id]
		if !ok || e.ParentRef == nil || *e.ParentRef == "" {
			return "", false
		}
		pid := *e.ParentRef
		if _, seen := rows[pid]; !seen {
			parent, err := r.GetRosterEntry(ctx, pid)
			if err != nil {
				return "", false
			}
			rows[pid] = parent
		}
		return pid, true
	})
	return rows[root]
}
