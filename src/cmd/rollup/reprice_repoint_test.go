package main

import (
	"bytes"
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
)

func rateIDFor(t *testing.T, s store.PricingStore, key string, at time.Time) int64 {
	t.Helper()
	r, err := s.ResolveRate(context.Background(), "claude_code", key, at)
	if err != nil {
		t.Fatalf("ResolveRate %s: %v", key, err)
	}
	return r.ID
}

func scalar(t *testing.T, s store.Store, q string, args ...any) float64 {
	t.Helper()
	rows, err := s.(store.RawExecutor).QueryRaw(context.Background(), q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close() //nolint:errcheck
	var v float64
	if !rows.Next() {
		t.Fatalf("no row for %q", q)
	}
	if err := rows.Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRepointMovesOnlyMisstampedRowsAndReverts(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	cut := store.ModelPricingV2CorrectionAt
	before, after := cut.Add(-time.Hour), cut.Add(time.Hour)
	// The v73 row (cache read $0.20, wrong for its whole life) is what pre-existing rows are stamped to;
	// history now resolves to a shadowing $0.10 row, so the "before" row moves too.
	all, err := s.ListRates(ctx, store.RateFilter{Runtime: "claude_code"})
	if err != nil {
		t.Fatal(err)
	}
	var oldSonnet int64
	for _, r := range all {
		if r.ModelKey == "claude-sonnet-5-5" && r.ValidFrom.Equal(store.SeedRateValidFrom) {
			oldSonnet = r.ID
		}
	}
	if oldSonnet == 0 || oldSonnet == rateIDFor(t, s, "claude-sonnet-5-5", before) {
		t.Fatal("expected the v73 row to be shadowed in history")
	}
	newSonnet := rateIDFor(t, s, "claude-sonnet-5-5", after)
	fable5 := rateIDFor(t, s, "claude-fable-5", before)
	fable52 := rateIDFor(t, s, "claude-fable-5-2", after)
	haikuClass := rateIDFor(t, s, "claude-haiku-9", before)
	haiku55 := rateIDFor(t, s, "claude-haiku-5-5", after)
	opus := rateIDFor(t, s, "claude-opus-5", before)
	if oldSonnet == newSonnet {
		t.Fatal("seed did not split sonnet-5-5 at the correction instant")
	}
	sentinel, err := s.ResolveRate(ctx, "claude_code", store.EmbeddedFallbackKey, before)
	if err != nil {
		t.Fatalf("sentinel: %v", err)
	}

	const mtok = 1_000_000
	rows := []store.TelemetryRow{
		{SessionID: "s", MessageID: "son-before", Model: "claude-sonnet-5-5", CacheReadTokens: mtok, CostUSD: 0.20, Timestamp: before, RateID: oldSonnet},
		{SessionID: "s", MessageID: "son-after", Model: "claude-sonnet-5-5", CacheReadTokens: mtok, CostUSD: 0.20, Timestamp: after, RateID: oldSonnet},
		{SessionID: "s", MessageID: "fable", Model: "claude-fable-5-2", InputTokens: mtok, CostUSD: 10, Timestamp: after, RateID: fable5},
		{SessionID: "s", MessageID: "haiku", Model: "claude-haiku-5-5", InputTokens: mtok, CostUSD: 1, Timestamp: after, RateID: haikuClass},
		{SessionID: "s", MessageID: "opus", Model: "claude-opus-5", InputTokens: mtok, CostUSD: 5, Timestamp: after, RateID: opus},
		{SessionID: "s", MessageID: "haiku-class", Model: "claude-haiku-9", InputTokens: mtok, CostUSD: 1, Timestamp: after, RateID: opus},
		{SessionID: "s", MessageID: "fallback", Model: "claude-sonnet-5-5", InputTokens: mtok, CostUSD: 2, Timestamp: after, RateID: sentinel.ID},
	}
	if _, err := s.UpsertTelemetryBatch(ctx, rows); err != nil {
		t.Fatal(err)
	}
	cost := func(id string) float64 {
		return scalar(t, s, `SELECT cost_usd FROM token_ledger WHERE message_id=?`, id)
	}

	var out bytes.Buffer
	opts := repriceOptions{Repoint: true, Reason: "repoint test"}
	if err := runReprice(ctx, s, opts, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "rows_to_move=4") {
		t.Fatalf("dry run should plan 4 moves (both sonnet rows, fable, haiku):\n%s", out.String())
	}
	if got := cost("son-after"); got != 0.20 {
		t.Fatalf("dry run wrote: son-after cost %v", got)
	}

	plan := out.String()
	out.Reset()
	opts.Apply = true
	if err := runReprice(ctx, s, opts, &out); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]float64{"son-before": 0.10, "son-after": 0.10, "fable": 8, "haiku": 0.10, "opus": 5, "fallback": 2} {
		if got := cost(id); math.Abs(got-want) > 1e-9 {
			t.Errorf("%s cost = %v, want %v", id, got, want)
		}
	}
	if n := scalar(t, s, `SELECT COUNT(*) FROM reprice_journal WHERE reason='repoint test' AND old_rate_id<>new_rate_id`); n != 4 {
		t.Fatalf("journal rows = %v, want 4", n)
	}
	histSonnet := rateIDFor(t, s, "claude-sonnet-5-5", before)
	rateOf := func(id string) int64 {
		return int64(scalar(t, s, `SELECT rate_id FROM token_ledger WHERE message_id=?`, id))
	}
	for id, want := range map[string]int64{"son-before": histSonnet, "son-after": newSonnet, "fable": fable52, "haiku": haiku55,
		"opus": opus, "fallback": sentinel.ID, "haiku-class": opus} {
		if got := rateOf(id); got != want {
			t.Errorf("%s rate_id = %d, want %d", id, got, want)
		}
	}
	if !strings.Contains(plan, "skipped_class_target=1") {
		t.Errorf("class-target row should be counted, not moved:\n%s", plan)
	}

	out.Reset()
	if err := runReprice(ctx, s, repriceOptions{Repoint: true}, &out); err != nil || !strings.Contains(out.String(), "rows_to_move=0") {
		t.Fatalf("second pass should be a no-op: err=%v\n%s", err, out.String())
	}

	out.Reset()
	if err := runReprice(ctx, s, repriceOptions{Revert: true, Apply: true, Reason: "repoint test"}, &out); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int64{"son-before": oldSonnet, "son-after": oldSonnet, "fable": fable5, "haiku": haikuClass, "opus": opus, "haiku-class": opus} {
		if got := rateOf(id); got != want {
			t.Errorf("after revert %s rate_id = %d, want %d", id, got, want)
		}
	}
	for id, want := range map[string]float64{"son-before": 0.20, "son-after": 0.20, "fable": 10, "haiku": 1} {
		if got := cost(id); math.Abs(got-want) > 1e-9 {
			t.Errorf("after revert %s cost = %v, want %v", id, got, want)
		}
	}
}
