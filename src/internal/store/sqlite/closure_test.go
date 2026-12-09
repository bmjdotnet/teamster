package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
)

type sqClosureRow struct {
	depth, dagDepth int
	pure, anyRework bool
	hops            int
}

func sqRow(depth int, pure bool, dag int, anyRework bool, hops int) sqClosureRow {
	return sqClosureRow{depth, dag, pure, anyRework, hops}
}

func sqBuild(t *testing.T, outcomes []string, edges [][2]string, rels [][3]string) map[string]sqClosureRow {
	t.Helper()
	got, _ := sqBuildCosts(t, outcomes, edges, rels, nil)
	return got
}

// sqBuildCosts also seeds own spend and returns the class bars (WP7 Q4') computed
// over the built closure with the pure_dag subtree selector, plus the Q2' tax.
func sqBuildCosts(t *testing.T, outcomes []string, edges [][2]string, rels [][3]string, costs map[string]float64) (map[string]sqClosureRow, sqBarsResult) {
	t.Helper()
	db := freshMemDB(t)
	ctx := context.Background()
	if err := store.RunMigrations(ctx, newSQLiteMigrator(db)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	s := &Store{db: db}
	for _, id := range outcomes {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcomes (id, title, description, status, created_at, updated_at)
			VALUES (?, ?, '', 'active', datetime('now'), datetime('now'))`, id, id); err != nil {
			t.Fatalf("seed outcome %q: %v", id, err)
		}
	}
	for _, e := range edges {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcome_edges (parent_id, child_id) VALUES (?, ?)`, e[0], e[1]); err != nil {
			t.Fatalf("seed edge %v: %v", e, err)
		}
	}
	for _, r := range rels {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcome_relations (kind, from_type, from_id, to_type, to_id, created_at)
			VALUES (?, 'outcome', ?, 'outcome', ?, datetime('now'))`, r[0], r[1], r[2]); err != nil {
			t.Fatalf("seed relation %v: %v", r, err)
		}
	}
	for id, c := range costs {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcome_cost_rollup
			(bucket_day, bucket_hour, outcome_id, source_type, source_id, model, agent_name, tokens, cost_usd)
			VALUES ('2026-10-01', '2026-10-01 10:00:00', ?, 'direct', '', 'm', 'a', 0, ?)`, id, c); err != nil {
			t.Fatalf("seed cost %q: %v", id, err)
		}
	}
	if err := s.BuildOutcomeClosure(ctx); err != nil {
		t.Fatalf("BuildOutcomeClosure: %v", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT anchor, node, depth, pure_dag, COALESCE(dag_depth, -1), any_rework, rework_hops FROM outcome_closure`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close() //nolint:errcheck
	out := map[string]sqClosureRow{}
	for rows.Next() {
		var a, n string
		var r sqClosureRow
		if err := rows.Scan(&a, &n, &r.depth, &r.pure, &r.dagDepth, &r.anyRework, &r.hops); err != nil {
			t.Fatal(err)
		}
		out[a+">"+n] = r
		sqInvariants(t, a, n, r)
	}
	return out, sqBars(t, db)
}

type sqBarsResult struct {
	bars map[string]float64
	tax  float64
}

func sqBars(t *testing.T, db *sql.DB) sqBarsResult {
	t.Helper()
	ctx := context.Background()
	res := sqBarsResult{bars: map[string]float64{}}
	rows, err := db.QueryContext(ctx, `
		WITH taxable_class AS (
		  SELECT DISTINCT c.node, k.miss_class
		    FROM outcome_closure c
		    JOIN outcome_relations r ON r.from_type = 'outcome' AND r.from_id = c.anchor
		    JOIN relation_kinds k    ON k.kind = r.kind AND k.taxable = 1
		   WHERE c.pure_dag = 1
		)
		SELECT tc.miss_class, SUM(ocr.cost_usd)
		  FROM taxable_class tc JOIN outcome_cost_rollup ocr ON ocr.outcome_id = tc.node
		 GROUP BY tc.miss_class`)
	if err != nil {
		t.Fatalf("class bars: %v", err)
	}
	for rows.Next() {
		var k string
		var v float64
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		res.bars[k] = v
	}
	rows.Close() //nolint:errcheck
	if err := db.QueryRowContext(ctx, `
		WITH remediators AS (
		  SELECT DISTINCT r.from_id AS outcome_id
		    FROM outcome_relations r JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
		   WHERE r.from_type = 'outcome'
		), taxable_nodes AS (
		  SELECT DISTINCT c.node FROM outcome_closure c JOIN remediators m ON m.outcome_id = c.anchor
		   WHERE c.pure_dag = 1
		)
		SELECT COALESCE(SUM(ocr.cost_usd), 0)
		  FROM outcome_cost_rollup ocr JOIN taxable_nodes t ON t.node = ocr.outcome_id`).Scan(&res.tax); err != nil {
		t.Fatalf("tax: %v", err)
	}
	return res
}

// sqInvariants mirrors mysql's checkClosureInvariants: every WP7 section b.2
// invariant that is checkable from one row, run on every row of every fixture.
func sqInvariants(t *testing.T, a, n string, r sqClosureRow) {
	t.Helper()
	bad := func(msg string) { t.Errorf("invariant violated on %s>%s %+v: %s", a, n, r, msg) }
	if (r.depth == 0) != (a == n) {
		bad("depth = 0 iff node = anchor")
	}
	if a == n && !(r.pure && r.dagDepth == 0 && !r.anyRework) {
		bad("self row must be pure, dag_depth 0, no rework")
	}
	if r.pure != (r.dagDepth >= 0) {
		bad("pure_dag = 1 iff dag_depth IS NOT NULL")
	}
	if r.anyRework != (r.hops > 0) {
		bad("any_rework = 1 iff rework_hops > 0")
	}
	if r.pure && r.depth > r.dagDepth {
		bad("pure_dag => depth <= dag_depth")
	}
	if !r.anyRework && r.depth != r.dagDepth {
		bad("no rework => depth = dag_depth")
	}
	if a != n && r.depth < 1 {
		bad("non-self row needs depth >= 1")
	}
	if !r.pure && !r.anyRework {
		bad("every row is pure or tainted")
	}
}

func sqWant(t *testing.T, got map[string]sqClosureRow, pair string, want sqClosureRow) {
	t.Helper()
	if g, ok := got[pair]; !ok || g != want {
		t.Errorf("closure %s = %+v (present=%v), want %+v", pair, g, ok, want)
	}
}

// Mirror of the mysql closure tests; see mysql/closure_test.go for the reasoning.
func TestClosure_SQLiteMirror(t *testing.T) {
	// R6 any-path taint (chosen, not inherited: OPERATOR-RULINGS-2.md R6), plus
	// R1 subtree-as-rework and ancestor-sees-direct.
	got := sqBuild(t,
		[]string{"P", "X", "Y", "C", "R"},
		[][2]string{{"P", "X"}, {"X", "Y"}, {"Y", "C"}, {"R", "C"}},
		[][3]string{{"remediates", "R", "X"}})
	sqWant(t, got, "X>C", sqRow(2, true, 2, true, 1)) // mixed: both facts, one row
	sqWant(t, got, "X>Y", sqRow(1, true, 1, false, 0))
	sqWant(t, got, "P>R", sqRow(2, false, -1, true, 1))
	sqWant(t, got, "P>X", sqRow(1, true, 1, false, 0))

	// rework_hops follows fewest taxable edges, not shortest path.
	got = sqBuild(t,
		[]string{"X", "R1", "M1", "M2", "C", "R3", "R2"},
		[][2]string{{"R1", "M1"}, {"M1", "M2"}, {"M2", "C"}, {"R2", "C"}},
		[][3]string{{"remediates", "R1", "X"}, {"addresses-limitation", "R3", "X"}, {"reverts", "R2", "R3"}})
	sqWant(t, got, "X>C", sqRow(3, false, -1, true, 1))
	sqWant(t, got, "X>R2", sqRow(2, false, -1, true, 2))

	// Fixture D: D is a child of both R and R2, R2 remediates R: (R, D) is a
	// mixed row, pure via R>D and tainted via R>R2>D.
	got, res := sqBuildCosts(t, []string{"X", "R", "R2", "D"}, [][2]string{{"R", "D"}, {"R2", "D"}},
		[][3]string{{"remediates", "R", "X"}, {"addresses-limitation", "R2", "R"}},
		map[string]float64{"X": 1000, "R": 300, "R2": 20, "D": 7})
	sqWant(t, got, "R>D", sqRow(1, true, 1, true, 1))
	sqWant(t, got, "R2>D", sqRow(1, true, 1, false, 0))
	if res.bars["code"] != 307 || res.bars["design"] != 27 || len(res.bars) != 2 || res.tax != 327 {
		t.Errorf("Fixture D bars = %v tax = %v, want code 307 design 27 tax 327", res.bars, res.tax)
	}

	// Fixture C: nested remediator classes do not leak into the outer bar.
	_, res = sqBuildCosts(t, []string{"X", "R", "D", "W", "Wc"}, [][2]string{{"R", "D"}, {"W", "Wc"}},
		[][3]string{{"remediates", "R", "X"}, {"addresses-limitation", "W", "D"}},
		map[string]float64{"X": 1000, "R": 1, "D": 10, "W": 100, "Wc": 1000})
	if res.bars["code"] != 11 || res.bars["design"] != 1100 || res.tax != 1111 {
		t.Errorf("Fixture C bars = %v tax = %v, want code 11 design 1100 tax 1111", res.bars, res.tax)
	}

	// Fixtures A/B: shared child and nested remediator each counted once.
	_, res = sqBuildCosts(t, []string{"X1", "X2", "R1", "R2", "S", "N"},
		[][2]string{{"R1", "S"}, {"R2", "S"}, {"R1", "N"}},
		[][3]string{{"remediates", "R1", "X1"}, {"remediates", "R2", "X2"}, {"remediates", "N", "X2"}},
		map[string]float64{"X1": 1000, "X2": 2000, "R1": 1, "R2": 10, "S": 100, "N": 10000})
	if res.bars["code"] != 10111 || res.tax != 10111 {
		t.Errorf("Fixtures A/B bars = %v tax = %v, want code 10111 tax 10111", res.bars, res.tax)
	}

	// dag_depth differs from depth: D is 3 hops down A's decomposition chain
	// but 2 hops away through A's remediator R, so depth = 2 and dag_depth = 3.
	got = sqBuild(t, []string{"A", "B", "C", "D", "R"},
		[][2]string{{"A", "B"}, {"B", "C"}, {"C", "D"}, {"R", "D"}},
		[][3]string{{"remediates", "R", "A"}})
	sqWant(t, got, "A>D", sqRow(2, true, 3, true, 1))

	// Relation cycle terminates.
	got = sqBuild(t, []string{"A", "B"}, nil, [][3]string{{"remediates", "A", "B"}, {"remediates", "B", "A"}})
	if len(got) != 4 {
		t.Errorf("relation-cycle closure has %d rows, want 4", len(got))
	}

	// Depth cap truncates.
	var ids []string
	var edges [][2]string
	for i := 0; i <= 25; i++ {
		ids = append(ids, fmt.Sprintf("n%02d", i))
		if i > 0 {
			edges = append(edges, [2]string{fmt.Sprintf("n%02d", i-1), fmt.Sprintf("n%02d", i)})
		}
	}
	got = sqBuild(t, ids, edges, nil)
	sqWant(t, got, "n00>n20", sqRow(20, true, 20, false, 0))
	if _, ok := got["n00>n21"]; ok {
		t.Error("n00>n21 present: depth cap must truncate")
	}

	// LIKE wildcards in ids do not prune.
	got = sqBuild(t, []string{"root", "abc", "a_c", "xay", "x%y"},
		[][2]string{{"root", "abc"}, {"abc", "a_c"}, {"root", "xay"}, {"xay", "x%y"}}, nil)
	sqWant(t, got, "root>a_c", sqRow(2, true, 2, false, 0))
	sqWant(t, got, "root>x%y", sqRow(2, true, 2, false, 0))
}

func TestMigrateV79_ArchivesOldTable(t *testing.T) {
	db := freshMemDB(t)
	ctx := context.Background()
	if err := store.RunMigrations(ctx, newSQLiteMigrator(db)); err != nil {
		t.Fatal(err)
	}
	for tbl, want := range map[string]int{"outcome_true_cost_rollup": 0, "archived_v3_outcome_true_cost_rollup": 1, "outcome_closure": 1} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&n); err != nil || n != want {
			t.Errorf("table %s count = %d (err %v), want %d", tbl, n, err, want)
		}
	}
}

// Restore path, mirroring mysql's TestMigrateV80: a pre-v79 dump recreates the
// old table and rewinds schema_version, so the migration re-runs with the
// archive already present. It must leave both tables rather than error.
func TestMigrateV79_RestorePathIsIdempotent(t *testing.T) {
	db := freshMemDB(t)
	ctx := context.Background()
	if err := store.RunMigrations(ctx, newSQLiteMigrator(db)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE outcome_true_cost_rollup (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_version WHERE version = 79`); err != nil {
		t.Fatal(err)
	}
	if err := store.RunMigrations(ctx, newSQLiteMigrator(db)); err != nil {
		t.Fatalf("re-run with archive present: %v", err)
	}
	for _, tbl := range []string{"outcome_true_cost_rollup", "archived_v3_outcome_true_cost_rollup"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s count = %d (err %v), want 1", tbl, n, err)
		}
	}
}
