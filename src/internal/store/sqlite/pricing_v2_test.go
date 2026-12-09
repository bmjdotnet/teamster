package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

type dbExecer struct{ s *Store }

func (d dbExecer) Exec(ctx context.Context, q string, args ...any) (int64, error) {
	res, err := d.s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (d dbExecer) Query(context.Context, string, ...any) (store.Rows, error) {
	return nil, errors.New("not used")
}

func rateCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM model_pricing`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A host whose card was already corrected through the CLI (the live hub: the
// v73 row closed at the correction instant, the 2026-12-05 row, and the history
// row, all with the exact keys the migration uses) must reach the same card
// when v84/v83 later runs: no duplicate rows, no error, no second close.
func TestSeedV2AfterCLIIsNoOp(t *testing.T) {
	ctx := context.Background()
	s := newReviewSweepTestStore(t)
	before := rateCount(t, s)

	// Re-running on a migrated host is a no-op.
	if err := seedModelPricingV2(ctx, dbExecer{s}); err != nil {
		t.Fatal(err)
	}
	if got := rateCount(t, s); got != before {
		t.Fatalf("re-run changed row count %d -> %d", before, got)
	}

	// Simulate the CLI-first host: drop the delta's sonnet rows, then add them
	// the way `pricing add` would (different fetched_at and notes, same keys).
	if _, err := s.db.ExecContext(ctx, `DELETE FROM model_pricing WHERE model_key='claude-sonnet-5-5' AND valid_from > ?`, store.SeedRateValidFrom); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE model_pricing SET valid_to = NULL WHERE model_key='claude-sonnet-5-5'`); err != nil {
		t.Fatal(err)
	}
	cut := store.ModelPricingV2CorrectionAt
	for _, r := range []store.ModelRate{
		{Runtime: "claude_code", MatchKind: "prefix", ModelKey: "claude-sonnet-5-5", Variant: "base", InputPerMtok: 2, OutputPerMtok: 10, CacheReadPerMtok: 0.1, CacheWrite5mPerMtok: 2.5, CacheWrite1hPerMtok: 4, ValidFrom: cut, SourceURL: "x", FetchedAt: time.Now(), Notes: "cli"},
		{Runtime: "claude_code", MatchKind: "prefix", ModelKey: "claude-sonnet-5-5", Variant: "base", InputPerMtok: 2, OutputPerMtok: 10, CacheReadPerMtok: 0.1, CacheWrite5mPerMtok: 2.5, CacheWrite1hPerMtok: 4, ValidFrom: store.ModelPricingV2HistoryFrom, ValidTo: &cut, SourceURL: "x", FetchedAt: time.Now(), Notes: "cli"},
	} {
		if _, err := s.UpsertRate(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE model_pricing SET valid_to = ? WHERE model_key='claude-sonnet-5-5' AND valid_from = ?`, cut, store.SeedRateValidFrom); err != nil {
		t.Fatal(err)
	}
	cli := rateCount(t, s)
	if err := seedModelPricingV2(ctx, dbExecer{s}); err != nil {
		t.Fatal(err)
	}
	if got := rateCount(t, s); got != cli {
		t.Fatalf("migration after CLI added rows: %d -> %d", cli, got)
	}
	for _, at := range []time.Time{cut.Add(-24 * 90 * time.Hour), cut.Add(time.Hour)} {
		r, err := s.ResolveRate(ctx, "claude_code", "claude-sonnet-5-5", at)
		if err != nil || r.CacheReadPerMtok != 0.1 {
			t.Fatalf("at %v: cache read %v err %v, want 0.1", at, r.CacheReadPerMtok, err)
		}
	}
}
