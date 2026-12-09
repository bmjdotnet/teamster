package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

// Aggregates over DATETIME columns (MIN/MAX) come back from sqlite as text, not
// time.Time; both backends must return the same window and earliest start.
func TestSessionTimeWindowAggregatesDatetime(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		base := time.Date(2026, 6, 24, 10, 0, 0, 0, time.UTC)
		rows := []store.TelemetryRow{
			{SessionID: "tw-s", MessageID: "tw-1", Model: "claude-opus-4-8", InputTokens: 1, Timestamp: base.Add(5 * time.Minute)},
			{SessionID: "tw-s", MessageID: "tw-2", Model: "claude-opus-4-8", InputTokens: 1, Timestamp: base},
			{SessionID: "tw-s", MessageID: "tw-3", Model: "claude-opus-4-8", InputTokens: 1, Timestamp: base.Add(9 * time.Minute)},
		}
		if _, err := s.UpsertTelemetryBatch(ctx, rows); err != nil {
			t.Fatal(err)
		}

		w, ok, err := s.SessionTimeWindow(ctx, "tw-s")
		if err != nil || !ok {
			t.Fatalf("SessionTimeWindow: ok=%v err=%v", ok, err)
		}
		if !w.Start.Equal(base) || !w.End.Equal(base.Add(9*time.Minute)) {
			t.Fatalf("window = %v..%v, want %v..%v", w.Start, w.End, base, base.Add(9*time.Minute))
		}
		if _, ok, err := s.SessionTimeWindow(ctx, "tw-none"); err != nil || ok {
			t.Fatalf("empty session: ok=%v err=%v, want ok=false and no error", ok, err)
		}

	})
}

func TestEarliestIntervalStartAggregatesDatetime(t *testing.T) {
	run(t, func(t *testing.T, s store.Store) {
		ctx := context.Background()
		base := time.Date(2026, 6, 24, 10, 0, 0, 0, time.UTC)
		rx := s.(store.RawExecutor)
		for _, off := range []time.Duration{30 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
			if _, err := rx.ExecRaw(ctx, `INSERT INTO wms_intervals (kind, session_id, agent_name, entity_type, entity_id, started_at)
				VALUES ('focus','tw-s','@a','workunit','tw-wu',?)`, base.Add(off)); err != nil {
				t.Fatal(err)
			}
			if _, err := rx.ExecRaw(ctx, `INSERT INTO wms_intervals (kind, entity_type, entity_id, state, started_at)
				VALUES ('state','workunit','tw-wu','active',?)`, base.Add(off)); err != nil {
				t.Fatal(err)
			}
		}
		for _, kind := range []string{"focus", "state"} {
			a, b := "tw-s", "@a"
			if kind == "state" {
				a, b = "workunit", "tw-wu"
			}
			got, ok, err := s.EarliestIntervalStart(ctx, a, b, kind, base.Add(15*time.Minute))
			if err != nil || !ok {
				t.Fatalf("EarliestIntervalStart(%s): ok=%v err=%v", kind, ok, err)
			}
			if !got.Equal(base.Add(20 * time.Minute)) {
				t.Fatalf("EarliestIntervalStart(%s) = %v, want %v", kind, got, base.Add(20*time.Minute))
			}
			if _, ok, err := s.EarliestIntervalStart(ctx, a, b, kind, base.Add(time.Hour)); err != nil || ok {
				t.Fatalf("EarliestIntervalStart(%s) past the last row: ok=%v err=%v", kind, ok, err)
			}
		}
	})
}
