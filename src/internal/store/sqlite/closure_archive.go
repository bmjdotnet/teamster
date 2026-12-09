package sqlite

import (
	"context"
	"log/slog"

	"github.com/bmjdotnet/teamster/internal/store"
)

// archiveOutcomeTrueCostRollup mirrors mysql v80's idempotent rename of
// outcome_true_cost_rollup to archived_v3_outcome_true_cost_rollup: rename only
// when the source exists and the destination does not; any other state is
// logged and left alone, never dropped or overwritten.
func archiveOutcomeTrueCostRollup(ctx context.Context, x store.Execer) error {
	exists := func(name string) (bool, error) {
		rows, err := x.Query(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name)
		if err != nil {
			return false, err
		}
		defer rows.Close() //nolint:errcheck
		var n int
		if rows.Next() {
			if err := rows.Scan(&n); err != nil {
				return false, err
			}
		}
		return n > 0, rows.Err()
	}
	src, err := exists("outcome_true_cost_rollup")
	if err != nil {
		return err
	}
	dst, err := exists("archived_v3_outcome_true_cost_rollup")
	if err != nil {
		return err
	}
	switch {
	case !src:
		slog.Info("migration v79 outcome-closure: outcome_true_cost_rollup absent, nothing to archive")
	case dst:
		slog.Warn("migration v79 outcome-closure: archived_v3_outcome_true_cost_rollup already exists; leaving restored outcome_true_cost_rollup in place")
	default:
		if _, err := x.Exec(ctx, `ALTER TABLE outcome_true_cost_rollup RENAME TO archived_v3_outcome_true_cost_rollup`); err != nil {
			return err
		}
	}
	return nil
}
