package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

type repriceOptions struct {
	Repoint  bool
	Revert   bool
	Backfill bool
	Apply    bool
	Session  string
	Model    string
	Since    time.Duration
	Reason   string
}

type modelDrift struct {
	count    int
	oldTotal float64
	newTotal float64
}

func runReprice(ctx context.Context, st store.RepricerStore, opts repriceOptions, out io.Writer) error {
	filter := store.RepriceFilter{SessionID: opts.Session, Model: opts.Model}
	if opts.Since > 0 {
		filter.Since = time.Now().Add(-opts.Since)
	}
	if opts.Backfill {
		return runBackfill(ctx, st, filter, opts, out)
	}
	if opts.Repoint {
		return runRepoint(ctx, st, filter, opts, out)
	}
	if opts.Revert {
		return runRevert(ctx, st, opts, out)
	}

	rows, err := st.DriftedRows(ctx, filter)
	if err != nil {
		return fmt.Errorf("query drifted rows: %w", err)
	}

	byModel := map[string]*modelDrift{}
	var oldSum, newSum float64
	for _, r := range rows {
		d := byModel[r.Model]
		if d == nil {
			d = &modelDrift{}
			byModel[r.Model] = d
		}
		d.count++
		d.oldTotal += r.OldCostUSD
		d.newTotal += r.NewCostUSD
		oldSum += r.OldCostUSD
		newSum += r.NewCostUSD
	}
	models := make([]string, 0, len(byModel))
	for m := range byModel {
		models = append(models, m)
	}
	sort.Strings(models)

	mode := "dry-run"
	if opts.Apply {
		mode = "apply"
	}
	fmt.Fprintf(out, "reprice mode=%s\n", mode)
	fmt.Fprintf(out, "rows_with_drift=%d\n", len(rows))
	fmt.Fprintf(out, "%-40s %8s %14s %14s %14s\n", "model", "count", "old_total", "new_total", "delta")
	for _, m := range models {
		d := byModel[m]
		fmt.Fprintf(out, "%-40s %8d %14.6f %14.6f %+14.6f\n", m, d.count, d.oldTotal, d.newTotal, d.newTotal-d.oldTotal)
	}
	fmt.Fprintf(out, "%-40s %8d %14.6f %14.6f %+14.6f\n", "TOTAL", len(rows), oldSum, newSum, newSum-oldSum)

	if !opts.Apply || len(rows) == 0 {
		return nil
	}

	operator := os.Getenv("USER")
	if operator == "" {
		operator = "unknown"
	}
	n, err := st.ApplyReprice(ctx, rows, opts.Reason, operator)
	if err != nil {
		return fmt.Errorf("apply reprice: %w", err)
	}
	fmt.Fprintf(out, "applied rows_updated=%d journaled=%d operator=%s\n", n, len(rows), operator)
	return nil
}

func runBackfill(ctx context.Context, st store.RepricerStore, filter store.RepriceFilter, opts repriceOptions, out io.Writer) error {
	ps, ok := st.(store.PricingStore)
	if !ok {
		return fmt.Errorf("store backend does not support rate resolution")
	}
	candidates, err := st.BackfillCandidates(ctx, filter)
	if err != nil {
		return fmt.Errorf("query backfill candidates: %w", err)
	}

	type resolved struct {
		store.BackfillMapping
		rateKey string
	}
	var mappings []resolved
	var unresolved []store.BackfillCandidate
	totalRows, mappedRows := 0, 0
	for _, c := range candidates {
		totalRows += c.Count
		rate, err := ps.ResolveRate(ctx, c.Runtime, c.Model, store.SeedRateValidFrom)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				unresolved = append(unresolved, c)
				continue
			}
			return fmt.Errorf("resolve rate %s/%s: %w", c.Runtime, c.Model, err)
		}
		mappedRows += c.Count
		mappings = append(mappings, resolved{
			BackfillMapping: store.BackfillMapping{Runtime: c.Runtime, Model: c.Model, RateID: rate.ID, Count: c.Count},
			rateKey:         rate.ModelKey,
		})
	}

	mode := "dry-run"
	if opts.Apply {
		mode = "apply"
	}
	fmt.Fprintf(out, "backfill mode=%s\n", mode)
	fmt.Fprintf(out, "candidates=%d total_rows=%d\n", len(candidates), totalRows)
	fmt.Fprintf(out, "%-12s %-40s %8s %8s  %s\n", "runtime", "model", "n_rows", "rate_id", "rate_key")
	for _, m := range mappings {
		fmt.Fprintf(out, "%-12s %-40s %8d %8d  %s\n", m.Runtime, m.Model, m.Count, m.RateID, m.rateKey)
	}
	unresolvedRows := 0
	for _, c := range unresolved {
		unresolvedRows += c.Count
		fmt.Fprintf(out, "%-12s %-40s %8d %8s  %s\n", c.Runtime, c.Model, c.Count, "-", "(no matching rate, left NULL)")
	}
	fmt.Fprintf(out, "mapped_rows=%d unresolved=%d unresolved_rows=%d\n", mappedRows, len(unresolved), unresolvedRows)

	if !opts.Apply || len(mappings) == 0 {
		return nil
	}

	operator := os.Getenv("USER")
	if operator == "" {
		operator = "unknown"
	}
	plain := make([]store.BackfillMapping, len(mappings))
	for i, m := range mappings {
		plain[i] = m.BackfillMapping
	}
	n, err := st.ApplyBackfill(ctx, plain, filter, opts.Reason, operator)
	if err != nil {
		return fmt.Errorf("apply backfill: %w", err)
	}
	fmt.Fprintf(out, "applied rows_updated=%d journaled=%d operator=%s\n", n, n, operator)
	return nil
}

func repriceOperator() string {
	if op := os.Getenv("USER"); op != "" {
		return op
	}
	return "unknown"
}

// moveCost prices a ledger row's own tokens at rate, rounded to the ledger's
// 6 decimal places.
func moveCost(r store.RepointRow, rate store.ModelRate) float64 {
	c := (float64(r.Input)*rate.InputPerMtok + float64(r.Output)*rate.OutputPerMtok +
		float64(r.CacheRead)*rate.CacheReadPerMtok + float64(r.CacheWrite5m)*rate.CacheWrite5mPerMtok +
		float64(r.CacheWrite1h)*rate.CacheWrite1hPerMtok) / 1e6
	return math.Round(c*1e6) / 1e6
}

// runRepoint resolves each stamped row's correct rate at the row's own
// timestamp through the shared rate chain and moves the rows whose stamped
// rate_id differs. A row that resolves to a class-estimate row, or to nothing,
// is never moved (a class row is not a published rate).
func runRepoint(ctx context.Context, st store.RepricerStore, filter store.RepriceFilter, opts repriceOptions, out io.Writer) error {
	ps, ok := st.(store.PricingStore)
	if !ok {
		return fmt.Errorf("store backend does not support rate resolution")
	}
	rates, err := ps.ListRates(ctx, store.RateFilter{})
	if err != nil {
		return fmt.Errorf("list rates: %w", err)
	}
	cands, err := st.RepointCandidates(ctx, filter)
	if err != nil {
		return fmt.Errorf("query repoint candidates: %w", err)
	}
	type bucket struct {
		count              int
		oldTotal, newTotal float64
	}
	byKey := map[string]*bucket{}
	var keys []string
	var moves []store.RepointMove
	skippedClass, unresolved := 0, 0
	for _, r := range cands {
		rate, err := store.SelectRate(rates, r.Runtime, r.Model, r.Timestamp)
		if err != nil {
			unresolved++
			continue
		}
		if rate.MatchKind == store.RateMatchClass {
			skippedClass++
			continue
		}
		if rate.ID == r.RateID {
			continue
		}
		nc := moveCost(r, rate)
		moves = append(moves, store.RepointMove{
			SessionID: r.SessionID, MessageID: r.MessageID, Runtime: r.Runtime, Model: r.Model,
			OldRateID: r.RateID, NewRateID: rate.ID, OldCostUSD: r.CostUSD, NewCostUSD: nc,
		})
		k := fmt.Sprintf("%s\t%d\t%d", r.Model, r.RateID, rate.ID)
		b := byKey[k]
		if b == nil {
			b = &bucket{}
			byKey[k] = b
			keys = append(keys, k)
		}
		b.count++
		b.oldTotal += r.CostUSD
		b.newTotal += nc
	}
	sort.Strings(keys)

	mode := "dry-run"
	if opts.Apply {
		mode = "apply"
	}
	fmt.Fprintf(out, "repoint mode=%s\n", mode)
	fmt.Fprintf(out, "candidates=%d rows_to_move=%d skipped_class_target=%d unresolved=%d\n", len(cands), len(moves), skippedClass, unresolved)
	fmt.Fprintf(out, "%-36s %8s %8s %8s %14s %14s %14s\n", "model", "from_id", "to_id", "count", "old_total", "new_total", "delta")
	var oldSum, newSum float64
	for _, k := range keys {
		var model string
		var from, to int64
		parts := splitTabs(k)
		model = parts[0]
		fmt.Sscanf(parts[1], "%d", &from)
		fmt.Sscanf(parts[2], "%d", &to)
		b := byKey[k]
		oldSum += b.oldTotal
		newSum += b.newTotal
		fmt.Fprintf(out, "%-36s %8d %8d %8d %14.6f %14.6f %+14.6f\n", model, from, to, b.count, b.oldTotal, b.newTotal, b.newTotal-b.oldTotal)
	}
	fmt.Fprintf(out, "%-36s %8s %8s %8d %14.6f %14.6f %+14.6f\n", "TOTAL", "", "", len(moves), oldSum, newSum, newSum-oldSum)

	if !opts.Apply || len(moves) == 0 {
		return nil
	}
	n, err := st.ApplyRepoint(ctx, moves, opts.Reason, repriceOperator())
	if err != nil {
		return fmt.Errorf("apply repoint: %w", err)
	}
	fmt.Fprintf(out, "applied rows_updated=%d journaled=%d skipped_changed=%d operator=%s\n", n, n, int64(len(moves))-n, repriceOperator())
	return nil
}

func splitTabs(s string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\t' {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

// runRevert undoes the repoints journaled under exactly opts.Reason: it
// inverts each journal entry whose ledger row is still at the journaled new
// rate_id, and journals the inverse as "revert: <reason>".
func runRevert(ctx context.Context, st store.RepricerStore, opts repriceOptions, out io.Writer) error {
	if opts.Reason == "" {
		return fmt.Errorf("--reprice-revert requires --reprice-reason naming the original repoint reason")
	}
	moves, err := st.RepointRevertMoves(ctx, opts.Reason)
	if err != nil {
		return fmt.Errorf("query revert moves: %w", err)
	}
	var oldSum, newSum float64
	for _, m := range moves {
		oldSum += m.OldCostUSD
		newSum += m.NewCostUSD
	}
	mode := "dry-run"
	if opts.Apply {
		mode = "apply"
	}
	fmt.Fprintf(out, "revert mode=%s original_reason=%q\n", mode, opts.Reason)
	fmt.Fprintf(out, "rows_to_revert=%d current_total=%.6f restored_total=%.6f delta=%+.6f\n", len(moves), oldSum, newSum, newSum-oldSum)
	if !opts.Apply || len(moves) == 0 {
		return nil
	}
	n, err := st.ApplyRepoint(ctx, moves, "revert: "+opts.Reason, repriceOperator())
	if err != nil {
		return fmt.Errorf("apply revert: %w", err)
	}
	fmt.Fprintf(out, "applied rows_updated=%d journaled=%d operator=%s\n", n, n, repriceOperator())
	return nil
}
