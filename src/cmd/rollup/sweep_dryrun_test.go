package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/reconciler"
	"github.com/bmjdotnet/teamster/internal/rollup"
	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/sqlite"
	"github.com/bmjdotnet/teamster/internal/store/storetest"
	"github.com/bmjdotnet/teamster/internal/wms"
)

func sweepBackends(t *testing.T) map[string]func(*testing.T) store.Store {
	b := map[string]func(*testing.T) store.Store{
		"sqlite": func(t *testing.T) store.Store {
			s, err := sqlite.New(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		},
	}
	if os.Getenv("TEAMSTER_TEST_MYSQL_DSN") != "" {
		b["mysql"] = func(t *testing.T) store.Store { return storetest.Open(t, "teamster_test_sweep") }
	}
	return b
}

func tableNames(t *testing.T, s store.Store) []string {
	t.Helper()
	rx := s.(store.RawExecutor)
	var names []string
	for _, q := range []string{`SELECT name FROM sqlite_master WHERE type='table'`, `SHOW TABLES`} {
		rows, err := rx.QueryRaw(context.Background(), q)
		if err != nil {
			continue
		}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		_ = rows.Close()
		if len(names) > 0 {
			break
		}
	}
	if len(names) < 10 {
		t.Fatalf("table discovery found only %d tables; snapshot would be vacuous", len(names))
	}
	sort.Strings(names)
	return names
}

// snapshot renders every row of every table so any write, update or delete
// anywhere in the database changes the result.
func snapshot(t *testing.T, s store.Store) map[string]string {
	t.Helper()
	rx := s.(store.RawExecutor)
	out := map[string]string{}
	for _, tbl := range tableNames(t, s) {
		rows, err := rx.QueryRaw(context.Background(), "SELECT * FROM "+tbl)
		if err != nil {
			t.Fatalf("snapshot %s: %v", tbl, err)
		}
		cols, _ := rows.Columns()
		var lines []string
		for rows.Next() {
			vals := make([]sql.RawBytes, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			parts := make([]string, len(cols))
			for i, v := range vals {
				parts[i] = string(v)
			}
			lines = append(lines, strings.Join(parts, "\x1f"))
		}
		_ = rows.Close()
		sort.Strings(lines)
		out[tbl] = fmt.Sprintf("%d|%s", len(lines), strings.Join(lines, "\n"))
	}
	return out
}

func sweepFixture(t *testing.T, s store.Store) *rollup.Runner {
	t.Helper()
	ts := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	rows := []store.TelemetryRow{
		{SessionID: "sw-s1", MessageID: "sw-m1", AgentName: "ghost", Host: "h", Model: "claude-opus-4-8", InputTokens: 1000, CostUSD: 0.5, Timestamp: ts},
		{SessionID: "sw-s1", MessageID: "sw-m2", AgentName: "ghost", Host: "h", Model: "claude-opus-4-8", InputTokens: 2000, CostUSD: 1.0, Timestamp: ts.Add(time.Minute)},
	}
	if _, err := s.UpsertTelemetryBatch(context.Background(), rows); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return rollup.NewRunner(s, s, s, s, s, s, nil, logger)
}

func sweepArgs(t *testing.T, s store.Store, r *rollup.Runner, dryRun, reallocate bool) int {
	t.Helper()
	return sweepRun(t, s, r, config.Config{Host: "h", DataDir: t.TempDir()}, nil, dryRun, reallocate)
}

func sweepRun(t *testing.T, s store.Store, r *rollup.Runner, cfg config.Config, prom reconciler.PromReader, dryRun, reallocate bool) int {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Setenv("TEAMSTER_CLAUDE_PROJECTS_DIR", t.TempDir())
	return runSweep(context.Background(), s, r, prom, cfg, logger, false, dryRun, reallocate)
}

// sweepWorkFixture seeds one unit of real work for every sweep stage, then
// allocates, so each stage sees the state it would see in production. Without
// it a dry run can pass simply because a stage had nothing to write.
func sweepWorkFixture(t *testing.T, s store.Store) *rollup.Runner {
	t.Helper()
	ctx := context.Background()
	r := sweepFixture(t, s)
	base := time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)
	ledger := func(msg, session, agent, host, user string, ts time.Time) {
		if _, err := s.UpsertTelemetryBatch(ctx, []store.TelemetryRow{{SessionID: session, MessageID: msg, AgentName: agent,
			Host: host, Username: user, Model: "claude-opus-4-8", InputTokens: 1000, CostUSD: 0.5, Timestamp: ts}}); err != nil {
			t.Fatal(err)
		}
	}
	focus := func(identity, session, agent, etype, eid string, start time.Time, end *time.Time) {
		storetest.Exec(t, ctx, s, `INSERT INTO wms_intervals (kind, identity_source, session_id, agent_name, entity_type, entity_id, started_at, ended_at)
			VALUES ('focus',?,?,?,?,?,?,?)`, identity, session, agent, etype, eid, start, end)
	}
	if err := s.CreateOutcome(ctx, &wms.Outcome{ID: "sw-o", Title: "sw outcome", Description: "t", Status: wms.StatusActive}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sw-wu", "sw-wu-done"} {
		st := wms.StatusActive
		if id == "sw-wu-done" {
			st = wms.StatusDone
		}
		if err := s.CreateWorkUnit(ctx, &wms.WorkUnit{ID: id, OutcomeID: "sw-o", Title: id, Description: "t", Status: st}); err != nil {
			t.Fatal(err)
		}
	}
	// drain: an open focus interval on a done work unit.
	focus("direct", "sw-drain", "@d", "workunit", "sw-wu-done", base, nil)
	// repair: an inverted focus interval.
	bad := base.Add(-time.Minute)
	focus("direct", "sw-inv", "@inv", "workunit", "sw-wu", base, &bad)
	// gap: a lead message before the teammate's first focus.
	focus("direct", "sw-gap", "@store", "workunit", "sw-wu", base.Add(10*time.Minute), nil)
	storetest.Exec(t, ctx, s, `INSERT INTO wms_intervals (kind, entity_type, entity_id, state, started_at, agent_name)
		VALUES ('state','workunit','sw-wu','active',?,'@store')`, base.Add(10*time.Minute))
	ledger("sw-gap-tm", "sw-gap", "@store", "h", "", base.Add(15*time.Minute))
	ledger("sw-gap-lead", "sw-gap", "", "h", "", base.Add(2*time.Minute))
	// directive: a focus-less remote teammate whose brief named a work unit.
	ledger("sw-dir", "sw-dir", "@PizzaHut", "studio", "alice", base.Add(28*time.Second))
	focus("brief_directive", "sw-dir", "@PizzaHut", "workunit", "sw-wu", base.Add(28*time.Second), nil)
	// remote orphan floor: no focus, directive or transcript, with a concurrent focused session.
	ledger("sw-orph", "sw-orph", "@a", "orphanhost", "alice", base.Add(21*time.Hour+time.Minute))
	ledger("sw-conc", "sw-conc", "@lead", "orphanhost", "alice", base.Add(21*time.Hour))
	concEnd := base.Add(22 * time.Hour)
	focus("direct", "sw-conc", "@lead", "outcome", "sw-o", base.Add(21*time.Hour), &concEnd)
	// warmup: a remote session whose first messages predate its first focus.
	ledger("sw-wu-early", "sw-warm", "", "mac-host", "alice", base.Add(24*time.Hour+time.Minute))
	ledger("sw-wu-late", "sw-warm", "", "mac-host", "alice", base.Add(24*time.Hour+10*time.Minute))
	focus("remote_scraper", "sw-warm", "", "workunit", "sw-wu", base.Add(24*time.Hour+5*time.Minute), nil)

	if err := r.Run(ctx, false); err != nil {
		t.Fatal(err)
	}
	return r
}

func count(t *testing.T, s store.Store, q string) float64 {
	t.Helper()
	return scalar(t, s, q)
}

func TestSweepDryRunWritesNothingAcrossEveryStage(t *testing.T) {
	for name, open := range sweepBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			r := sweepWorkFixture(t, s)
			cfg := config.Config{Host: "h", DataDir: t.TempDir()}
			prom := fakeProm{}

			before := snapshot(t, s)
			if rc := sweepRun(t, s, r, cfg, prom, true, true); rc != 0 {
				t.Fatalf("dry-run sweep rc=%d", rc)
			}
			after := snapshot(t, s)
			for tbl, want := range before {
				if after[tbl] != want {
					t.Errorf("--sweep --dry-run changed table %s", tbl)
				}
			}
			if _, err := os.Stat(filepath.Join(cfg.DataDir, "sweep-state.json")); err == nil {
				t.Error("--sweep --dry-run wrote sweep-state.json")
			}

			// Control: the live sweep must do real work in every stage, or the
			// dry-run assertions above prove nothing for that stage.
			if rc := sweepRun(t, s, r, cfg, prom, false, false); rc != 0 {
				t.Fatalf("live sweep rc=%d", rc)
			}
			controls := map[string]string{
				"drain":         `SELECT COUNT(*) FROM wms_intervals WHERE kind='focus' AND session_id='sw-drain' AND ended_at IS NOT NULL`,
				"repair":        `SELECT COUNT(*) FROM wms_intervals WHERE kind='focus' AND session_id='sw-inv' AND (ended_at IS NULL OR ended_at >= started_at)`,
				"gap":           `SELECT COUNT(*) FROM gap_evidence`,
				"directive":     `SELECT COUNT(*) FROM directive_evidence`,
				"remote-orphan": `SELECT COUNT(*) FROM synthesis_evidence WHERE session_id='sw-orph'`,
				"warmup":        `SELECT COUNT(*) FROM usage_attribution WHERE method='admin_warmup'`,
				"verify":        `SELECT COUNT(*) FROM cost_verification`,
			}
			for stage, q := range controls {
				if count(t, s, q) < 1 {
					t.Errorf("control: live sweep did no %s work, so the dry-run check for it is vacuous", stage)
				}
			}
			if _, err := os.Stat(filepath.Join(cfg.DataDir, "sweep-state.json")); err != nil {
				t.Errorf("control: live sweep wrote no sweep-state.json: %v", err)
			}
		})
	}
}

func TestSweepDryRunWritesNothing(t *testing.T) {
	for name, open := range sweepBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			r := sweepFixture(t, s)

			// A live sweep would allocate both messages: prove the fixture
			// gives the dry run something to write.
			before := snapshot(t, s)
			if got := before["usage_attribution"]; !strings.HasPrefix(got, "0|") {
				t.Fatalf("fixture should start unattributed, got %q", got)
			}
			if rc := sweepArgs(t, s, r, true, true); rc != 0 {
				t.Fatalf("dry-run sweep rc=%d", rc)
			}
			after := snapshot(t, s)
			for tbl, want := range before {
				if after[tbl] != want {
					t.Errorf("--sweep --dry-run changed table %s", tbl)
				}
			}

			if rc := sweepArgs(t, s, r, false, false); rc != 0 {
				t.Fatalf("live sweep rc=%d", rc)
			}
			if n := scalar(t, s, `SELECT COUNT(*) FROM usage_attribution`); n != 2 {
				t.Fatalf("live sweep should allocate 2 messages (control), got %v", n)
			}
		})
	}
}

func TestSweepReallocateRederivesEntitylessRows(t *testing.T) {
	for name, open := range sweepBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			r := sweepFixture(t, s)
			if rc := sweepArgs(t, s, r, false, false); rc != 0 {
				t.Fatalf("first sweep rc=%d", rc)
			}
			// Simulate an earlier give-up marker on an entity-less row.
			storetest.Exec(t, context.Background(), s, `UPDATE usage_attribution SET method='sweep_skipped' WHERE message_id='sw-m1'`)
			skipped := func() float64 {
				return scalar(t, s, `SELECT COUNT(*) FROM usage_attribution WHERE method='sweep_skipped'`)
			}

			if rc := sweepArgs(t, s, r, false, false); rc != 0 || skipped() != 1 {
				t.Fatalf("plain sweep must leave the marker alone: rc=%d skipped=%v", rc, skipped())
			}
			if rc := sweepArgs(t, s, r, false, true); rc != 0 {
				t.Fatalf("--sweep --reallocate rc=%d", rc)
			}
			if skipped() != 0 {
				t.Fatal("--sweep --reallocate did not re-derive the entity-less row")
			}
			if n := scalar(t, s, `SELECT COUNT(*) FROM usage_attribution`); n != 2 {
				t.Fatalf("expected both messages re-attributed, got %v rows", n)
			}
		})
	}
}
