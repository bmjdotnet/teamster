package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"testing"
)

// closureRow is one outcome_closure row, keyed by "anchor>node" in the maps below.
// closureRow is the stored shape. dagDepth is -1 for SQL NULL.
type closureRow struct {
	depth, dagDepth int
	pure, anyRework bool
	hops            int
}

// row builds a closureRow; dag is -1 when the node has no pure path.
func row(depth int, pure bool, dag int, anyRework bool, hops int) closureRow {
	return closureRow{depth: depth, dagDepth: dag, pure: pure, anyRework: anyRework, hops: hops}
}

type closureGraph struct {
	outcomes  []string
	edges     [][2]string // parent, child
	relations [][3]string // kind, from (remediator), to (remediated)
	costs     map[string]float64
}

// buildClosure seeds g with plain SQL inserts (deliberately bypassing
// AddOutcomeEdge / AddRelation, so cycle and connectivity checks cannot hide a
// builder bug), runs the real BuildOutcomeClosure, and reads the table back.
func buildClosure(t *testing.T, g closureGraph) (*Store, map[string]closureRow) {
	t.Helper()
	db := freshBackfillDB(t, currentSchemaVersion)
	s := &Store{db: db}
	ctx := context.Background()
	for _, id := range g.outcomes {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcomes (id, title, description, status, created_at, updated_at)
			VALUES (?, ?, '', 'active', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`, id, id); err != nil {
			t.Fatalf("seed outcome %q: %v", id, err)
		}
	}
	for _, e := range g.edges {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcome_edges (parent_id, child_id) VALUES (?, ?)`, e[0], e[1]); err != nil {
			t.Fatalf("seed edge %v: %v", e, err)
		}
	}
	for _, r := range g.relations {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcome_relations (kind, from_type, from_id, to_type, to_id, created_at)
			VALUES (?, 'outcome', ?, 'outcome', ?, UTC_TIMESTAMP(6))`, r[0], r[1], r[2]); err != nil {
			t.Fatalf("seed relation %v: %v", r, err)
		}
	}
	for id, c := range g.costs {
		if _, err := db.ExecContext(ctx, `INSERT INTO outcome_cost_rollup
			(bucket_day, bucket_hour, outcome_id, source_type, source_id, model, agent_name, tokens, cost_usd)
			VALUES ('2026-10-01', '2026-10-01 10:00:00', ?, 'direct', '', 'm', 'a', 0, ?)`, id, c); err != nil {
			t.Fatalf("seed cost %q: %v", id, err)
		}
	}
	if err := s.BuildOutcomeClosure(ctx); err != nil {
		t.Fatalf("BuildOutcomeClosure: %v", err)
	}
	return s, readClosure(t, db)
}

func readClosure(t *testing.T, db *sql.DB) map[string]closureRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT anchor, node, depth, pure_dag, COALESCE(dag_depth, -1), any_rework, rework_hops FROM outcome_closure`)
	if err != nil {
		t.Fatalf("read closure: %v", err)
	}
	defer rows.Close() //nolint:errcheck
	out := map[string]closureRow{}
	for rows.Next() {
		var a, n string
		var r closureRow
		if err := rows.Scan(&a, &n, &r.depth, &r.pure, &r.dagDepth, &r.anyRework, &r.hops); err != nil {
			t.Fatal(err)
		}
		if _, dup := out[a+">"+n]; dup {
			t.Fatalf("duplicate closure row %s>%s: primary key must hold one row per pair", a, n)
		}
		out[a+">"+n] = r
		checkClosureInvariants(t, a, n, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkClosureInvariants asserts every WP7 §b.2 invariant that can be checked
// from a single row, on every row of every fixture.
func checkClosureInvariants(t *testing.T, a, n string, r closureRow) {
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

func wantRow(t *testing.T, got map[string]closureRow, pair string, want closureRow) {
	t.Helper()
	g, ok := got[pair]
	if !ok {
		t.Errorf("closure has no row %s, want %+v", pair, want)
		return
	}
	if g != want {
		t.Errorf("closure %s = %+v, want %+v", pair, g, want)
	}
}

func wantAbsent(t *testing.T, got map[string]closureRow, pair string) {
	t.Helper()
	if g, ok := got[pair]; ok {
		t.Errorf("closure has row %s = %+v, want none", pair, g)
	}
}

// q1 is WP7 §c.5's per-anchor inclusive read, split the way a panel splits it.
type q1 struct{ self, descendant, direct, transitive, total float64 }

func readQ1(t *testing.T, s *Store, anchor string) q1 {
	t.Helper()
	var r q1
	err := s.db.QueryRowContext(context.Background(), `
		SELECT
		  COALESCE(SUM(CASE WHEN c.depth = 0                                THEN ocr.cost_usd END), 0),
		  COALESCE(SUM(CASE WHEN c.depth > 0 AND c.any_rework = 0          THEN ocr.cost_usd END), 0),
		  COALESCE(SUM(CASE WHEN c.any_rework = 1 AND c.rework_hops = 1     THEN ocr.cost_usd END), 0),
		  COALESCE(SUM(CASE WHEN c.any_rework = 1 AND c.rework_hops >= 2    THEN ocr.cost_usd END), 0),
		  COALESCE(SUM(ocr.cost_usd), 0)
		FROM outcome_closure c
		JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node
		WHERE c.anchor = ?`, anchor).Scan(&r.self, &r.descendant, &r.direct, &r.transitive, &r.total)
	if err != nil {
		t.Fatalf("Q1' for %s: %v", anchor, err)
	}
	return r
}

func wantQ1(t *testing.T, s *Store, anchor string, want q1) {
	t.Helper()
	got := readQ1(t, s, anchor)
	for _, p := range [][3]any{
		{"self", got.self, want.self}, {"descendant", got.descendant, want.descendant},
		{"rework_direct", got.direct, want.direct}, {"rework_transitive", got.transitive, want.transitive},
		{"total", got.total, want.total},
	} {
		if math.Abs(p[1].(float64)-p[2].(float64)) > 0.005 {
			t.Errorf("Q1'(%s).%s = %v, want %v (got %+v)", anchor, p[0], p[1], p[2], got)
		}
	}
}

// F1/F2: pure DAG. A diamond is one row per pair and its shared descendant is
// counted once in the anchor's inclusive read.
func TestClosure_PureDAGDiamondCountedOnce(t *testing.T) {
	s, got := buildClosure(t, closureGraph{
		outcomes: []string{"A", "B", "C", "D"},
		edges:    [][2]string{{"A", "B"}, {"A", "C"}, {"B", "D"}, {"C", "D"}},
		costs:    map[string]float64{"A": 1, "B": 10, "C": 100, "D": 1000},
	})
	wantRow(t, got, "A>A", row(0, true, 0, false, 0))
	wantRow(t, got, "A>B", row(1, true, 1, false, 0))
	wantRow(t, got, "A>D", row(2, true, 2, false, 0))
	wantAbsent(t, got, "D>A")
	if len(got) != 4+3+1+1 { // A: A,B,C,D  B: B,D  C: C,D  D: D
		t.Errorf("closure has %d rows, want 9 (A:4 B:2 C:2 D:1)", len(got))
	}
	wantQ1(t, s, "A", q1{self: 1, descendant: 1110, total: 1111})
}

// F3/F5: a direct remediation, then a remediation of the remediation. The
// transitive node is labelled with the kind/class of the FIRST taxable edge
// from the anchor, not of its own relation.
func TestClosure_ReworkDirectAndTransitive(t *testing.T) {
	s, got := buildClosure(t, closureGraph{
		outcomes: []string{"X", "R", "R2"},
		relations: [][3]string{
			{"addresses-limitation", "R", "X"}, // R fixes X (design miss)
			{"reverts", "R2", "R"},             // R2 undoes R (code miss)
		},
		costs: map[string]float64{"X": 1, "R": 10, "R2": 100},
	})
	wantRow(t, got, "X>R", row(1, false, -1, true, 1))
	wantRow(t, got, "X>R2", row(2, false, -1, true, 2))
	wantRow(t, got, "R>R2", row(1, false, -1, true, 1))
	wantAbsent(t, got, "R>X") // a remediator does not reach what it remediates
	wantQ1(t, s, "X", q1{self: 1, direct: 10, transitive: 100, total: 111})
}

// R1: a remediator's DESCENDANTS are rework for the anchor, at the remediator's
// rework_hops, however deep; an ancestor P of the remediated X sees the
// remediator at depth 2 but still rework_hops 1, so it is DIRECT rework for P.
func TestClosure_RemediatorSubtreeIsReworkAndAncestorSeesDirect(t *testing.T) {
	s, got := buildClosure(t, closureGraph{
		outcomes:  []string{"P", "X", "R", "C"},
		edges:     [][2]string{{"P", "X"}, {"R", "C"}},
		relations: [][3]string{{"remediates", "R", "X"}},
		costs:     map[string]float64{"P": 1, "X": 10, "R": 100, "C": 1000},
	})
	wantRow(t, got, "X>C", row(2, false, -1, true, 1))
	wantRow(t, got, "P>R", row(2, false, -1, true, 1))
	wantRow(t, got, "P>C", row(3, false, -1, true, 1))
	wantQ1(t, s, "X", q1{self: 10, direct: 1100, total: 1110})
	wantQ1(t, s, "P", q1{self: 1, descendant: 10, direct: 1100, total: 1111})

	// Non-degeneracy: inclusive figures are not additive across anchors, so
	// summing Q1' over every anchor must exceed the real total. If it did not,
	// this fixture would not exercise the double-count the closure exists to
	// make explicit.
	var sumInclusive, real float64
	for _, a := range []string{"P", "X", "R", "C"} {
		sumInclusive += readQ1(t, s, a).total
	}
	for _, c := range []float64{1, 10, 100, 1000} {
		real += c
	}
	if sumInclusive <= real {
		t.Errorf("sum of per-anchor inclusive totals %v <= real total %v: fixture is degenerate", sumInclusive, real)
	}
}

// R6 MIXED-PATH POLICY, chosen rather than inherited. C is a pure DAG
// descendant of X (X>Y>C) AND a child of X's remediator R. The shipped builder
// labelled such a node child_outcome (descendant wins, node not taxed). The
// operator ruled ANY-PATH TAINT instead (OPERATOR-RULINGS-2.md R6, WP7 §b.3):
// the node is rework, so a per-anchor read agrees with the fleet-wide taxable
// node set, which counts C because it is in R's subtree. Do NOT "fix" this back
// to descendant-wins; that reintroduces two answers to "is C rework?".
func TestClosure_MixedPathIsAnyPathTaint(t *testing.T) {
	s, got := buildClosure(t, closureGraph{
		outcomes:  []string{"X", "Y", "C", "R"},
		edges:     [][2]string{{"X", "Y"}, {"Y", "C"}, {"R", "C"}},
		relations: [][3]string{{"remediates", "R", "X"}},
		costs:     map[string]float64{"X": 1, "Y": 10, "C": 100, "R": 1000},
	})
	wantRow(t, got, "X>C", row(2, true, 2, true, 1)) // both facts, ONE row
	wantRow(t, got, "X>Y", row(1, true, 1, false, 0))
	wantQ1(t, s, "X", q1{self: 1, descendant: 10, direct: 1100, total: 1111})
}

// F7 (per R2's correction): relation cycles can only be created by bypassing
// AddRelation's check 5, so this inserts them directly. The builder must
// terminate and keep one row per pair; neither side reaches itself again.
func TestClosure_RelationCycleTerminates(t *testing.T) {
	_, got := buildClosure(t, closureGraph{
		outcomes: []string{"A", "B"},
		relations: [][3]string{
			{"remediates", "A", "B"},
			{"remediates", "B", "A"},
		},
	})
	wantRow(t, got, "A>A", row(0, true, 0, false, 0))
	wantRow(t, got, "A>B", row(1, false, -1, true, 1))
	wantRow(t, got, "B>A", row(1, false, -1, true, 1))
	if len(got) != 4 {
		t.Errorf("closure has %d rows, want 4", len(got))
	}
}

// F8 (per R2's correction): the depth < 20 cap TRUNCATES. It does not "count
// each node once"; nodes beyond the cap are simply absent from that anchor.
func TestClosure_DepthCapTruncates(t *testing.T) {
	g := closureGraph{}
	for i := 0; i <= 25; i++ {
		g.outcomes = append(g.outcomes, fmt.Sprintf("n%02d", i))
		if i > 0 {
			g.edges = append(g.edges, [2]string{fmt.Sprintf("n%02d", i-1), fmt.Sprintf("n%02d", i)})
		}
	}
	_, got := buildClosure(t, g)
	wantRow(t, got, "n00>n20", row(20, true, 20, false, 0))
	wantAbsent(t, got, "n00>n21")
	wantAbsent(t, got, "n00>n25")
	// A closer anchor still reaches the far end: truncation is per anchor.
	wantRow(t, got, "n05>n25", row(20, true, 20, false, 0))
}

// The cycle guard must not treat `_` or `%` in an id as a LIKE wildcard. With
// the old NOT LIKE guard, candidate "a_c" produced the pattern %/a_c/% which
// matched the breadcrumb of the unrelated id "abc" and silently pruned it.
func TestClosure_CycleGuardIgnoresLikeWildcards(t *testing.T) {
	_, got := buildClosure(t, closureGraph{
		outcomes: []string{"root", "abc", "a_c", "xay", "x%y"},
		edges: [][2]string{
			{"root", "abc"}, {"abc", "a_c"},
			{"root", "xay"}, {"xay", "x%y"},
		},
	})
	wantRow(t, got, "root>a_c", row(2, true, 2, false, 0))
	wantRow(t, got, "root>x%y", row(2, true, 2, false, 0))
}

// A genuine edge cycle (inserted directly; AddOutcomeEdge forbids it) still
// terminates and never revisits the anchor.
func TestClosure_EdgeCycleTerminates(t *testing.T) {
	_, got := buildClosure(t, closureGraph{
		outcomes: []string{"A", "B", "C"},
		edges:    [][2]string{{"A", "B"}, {"B", "C"}, {"C", "A"}},
	})
	wantRow(t, got, "A>C", row(2, true, 2, false, 0))
	wantRow(t, got, "A>A", row(0, true, 0, false, 0))
	if len(got) != 9 {
		t.Errorf("closure has %d rows, want 9", len(got))
	}
}

// Non-taxable kinds never extend the closure, and miss class is never taken
// from a closure row for a non-rework node.
func TestClosure_NonTaxableRelationDoesNotTraverse(t *testing.T) {
	_, got := buildClosure(t, closureGraph{
		outcomes:  []string{"X", "S"},
		relations: [][3]string{{"supersedes", "S", "X"}},
	})
	wantAbsent(t, got, "X>S")
}

// v80 renames, and does not drop, the old table; the rename is idempotent and
// the archive is never recreated as outcome_true_cost_rollup.
func TestMigrateV80_ArchivesOldTableAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db := freshBackfillDB(t, 79)
	if _, err := db.ExecContext(ctx, `INSERT INTO outcomes (id, title, description, status, created_at, updated_at)
		VALUES ('o1','o1','','active',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO outcome_true_cost_rollup
		(bucket_day, bucket_hour, outcome_id, source_type, cost_usd) VALUES ('2026-10-01','2026-10-01 10:00:00','o1','direct',7.5)`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db); err != nil {
		t.Fatalf("migrate to head: %v", err)
	}
	tableExists := func(name string) bool {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables
			WHERE table_schema = DATABASE() AND table_name = ?`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	if tableExists("outcome_true_cost_rollup") {
		t.Error("outcome_true_cost_rollup still exists after v80")
	}
	if !tableExists("outcome_closure") {
		t.Error("outcome_closure missing after v80")
	}
	var cost float64
	if err := db.QueryRowContext(ctx, `SELECT cost_usd FROM archived_v3_outcome_true_cost_rollup`).Scan(&cost); err != nil || cost != 7.5 {
		t.Errorf("archive row = %v, %v; want 7.5 (data must survive the rename)", cost, err)
	}

	// Restore path: a pre-v80 dump recreates the old table and rewinds
	// schema_version, so v80 runs again with the archive already present.
	if _, err := db.ExecContext(ctx, `CREATE TABLE outcome_true_cost_rollup LIKE archived_v3_outcome_true_cost_rollup`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_version WHERE version = 80`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db); err != nil {
		t.Fatalf("re-run v80 with archive present: %v", err)
	}
	if !tableExists("outcome_true_cost_rollup") || !tableExists("archived_v3_outcome_true_cost_rollup") {
		t.Error("re-run must leave both tables untouched rather than drop or overwrite either")
	}
}

// A node reachable by two tainted paths gets rework_hops from the path with the
// FEWEST taxable edges, not the shortest path: C is 3 hops away over a path
// crossing two taxable edges, and 4 hops away over a path crossing one.
// rework_hops follows the one-edge path; depth stays the overall minimum.
func TestClosure_ReworkHopsIsFewestTaxableEdgesNotShortestPath(t *testing.T) {
	_, got := buildClosure(t, closureGraph{
		outcomes: []string{"X", "R1", "M1", "M2", "C", "R3", "R2"},
		edges:    [][2]string{{"R1", "M1"}, {"M1", "M2"}, {"M2", "C"}, {"R2", "C"}},
		relations: [][3]string{
			{"remediates", "R1", "X"},
			{"addresses-limitation", "R3", "X"},
			{"reverts", "R2", "R3"},
		},
	})
	wantRow(t, got, "X>C", row(3, false, -1, true, 1))
}

// classBars computes WP7 §c.3's Q4' (taxable (node, class) set joined to
// own spend) and tax computes §c.2's Q2', both over the closure with the
// pure_dag subtree selector. They are the oracle for R1/R6/R10: the bars are
// asserted, never only the total.
func classBars(t *testing.T, s *Store) map[string]float64 {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `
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
	defer rows.Close() //nolint:errcheck
	out := map[string]float64{}
	for rows.Next() {
		var k string
		var v float64
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

func reworkTax(t *testing.T, s *Store) float64 {
	t.Helper()
	var v float64
	if err := s.db.QueryRowContext(context.Background(), `
		WITH remediators AS (
		  SELECT DISTINCT r.from_id AS outcome_id
		    FROM outcome_relations r JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
		   WHERE r.from_type = 'outcome'
		), taxable_nodes AS (
		  SELECT DISTINCT c.node FROM outcome_closure c JOIN remediators m ON m.outcome_id = c.anchor
		   WHERE c.pure_dag = 1
		)
		SELECT COALESCE(SUM(ocr.cost_usd), 0)
		  FROM outcome_cost_rollup ocr JOIN taxable_nodes t ON t.node = ocr.outcome_id`).Scan(&v); err != nil {
		t.Fatalf("rework tax: %v", err)
	}
	return v
}

func wantBars(t *testing.T, got map[string]float64, want map[string]float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("class bars = %v, want %v", got, want)
		return
	}
	for k, w := range want {
		if math.Abs(got[k]-w) > 0.005 {
			t.Errorf("class bars = %v, want %v", got, want)
			return
		}
	}
}

// Fixture D (WP7 §c.3): X remediated by R (code); R2 remediates R (design); D
// is a DAG child of BOTH R and R2. closure(R, D) is a mixed row, pure via R>D
// and tainted via R>R2>D. A selector using any-path taint as the subtree test
// would drop D from R's code bar (300, not 307) while the total still reads 327.
func TestClosure_FixtureD_MixedRowKeepsPureSubtree(t *testing.T) {
	s, got := buildClosure(t, closureGraph{
		outcomes: []string{"X", "R", "R2", "D"},
		edges:    [][2]string{{"R", "D"}, {"R2", "D"}},
		relations: [][3]string{
			{"remediates", "R", "X"},
			{"addresses-limitation", "R2", "R"},
		},
		costs: map[string]float64{"X": 1000, "R": 300, "R2": 20, "D": 7},
	})
	wantRow(t, got, "R>D", row(1, true, 1, true, 1))
	wantRow(t, got, "R2>D", row(1, true, 1, false, 0))
	wantBars(t, classBars(t, s), map[string]float64{"code": 307, "design": 27})
	if tax := reworkTax(t, s); math.Abs(tax-327) > 0.005 {
		t.Errorf("rework tax = %v, want 327", tax)
	}
}

// Fixture C (WP7 §c.3): R remediates X (code); D child of R; W remediates D
// (design); Wc child of W. W and Wc belong to the design bar only: they are
// reached from R through a rework hop, so pure_dag = 0 under R.
func TestClosure_FixtureC_NestedRemediatorClassesDoNotLeak(t *testing.T) {
	s, got := buildClosure(t, closureGraph{
		outcomes: []string{"X", "R", "D", "W", "Wc"},
		edges:    [][2]string{{"R", "D"}, {"W", "Wc"}},
		relations: [][3]string{
			{"remediates", "R", "X"},
			{"addresses-limitation", "W", "D"},
		},
		costs: map[string]float64{"X": 1000, "R": 1, "D": 10, "W": 100, "Wc": 1000},
	})
	wantRow(t, got, "R>W", row(2, false, -1, true, 1))
	wantRow(t, got, "R>Wc", row(3, false, -1, true, 1))
	wantRow(t, got, "W>Wc", row(1, true, 1, false, 0))
	wantBars(t, classBars(t, s), map[string]float64{"code": 11, "design": 1100})
	if tax := reworkTax(t, s); math.Abs(tax-1111) > 0.005 {
		t.Errorf("rework tax = %v, want 1111", tax)
	}
}

// Fixtures A and B: two same-class remediators sharing a child count it once;
// a remediator nested under another's pure subtree is one element.
func TestClosure_FixturesAB_SharedAndNestedCountedOnce(t *testing.T) {
	s, _ := buildClosure(t, closureGraph{
		outcomes: []string{"X1", "X2", "R1", "R2", "S", "N"},
		edges:    [][2]string{{"R1", "S"}, {"R2", "S"}, {"R1", "N"}},
		relations: [][3]string{
			{"remediates", "R1", "X1"},
			{"remediates", "R2", "X2"},
			{"remediates", "N", "X2"}, // N is a remediator inside R1's pure subtree
		},
		costs: map[string]float64{"X1": 1000, "X2": 2000, "R1": 1, "R2": 10, "S": 100, "N": 10000},
	})
	wantBars(t, classBars(t, s), map[string]float64{"code": 10111})
	if tax := reworkTax(t, s); math.Abs(tax-10111) > 0.005 {
		t.Errorf("rework tax = %v, want 10111 (each of R1, R2, S, N once)", tax)
	}
}

// dag_depth is the minimum over PURE paths, and depth the minimum over ALL
// paths; this is the fixture that tells them apart. D is 3 hops down A's
// decomposition chain (A>B>C>D) but only 2 hops away through A's remediator
// (A<-R>D). A column that took dag_depth over all paths would read 2, not 3.
func TestClosure_DagDepthDiffersFromDepth(t *testing.T) {
	_, got := buildClosure(t, closureGraph{
		outcomes:  []string{"A", "B", "C", "D", "R"},
		edges:     [][2]string{{"A", "B"}, {"B", "C"}, {"C", "D"}, {"R", "D"}},
		relations: [][3]string{{"remediates", "R", "A"}},
	})
	wantRow(t, got, "A>D", row(2, true, 3, true, 1))
}
