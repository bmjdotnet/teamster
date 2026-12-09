package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/storetest"
)

// The Rework Tax panels of fd-outcome-accounting.json sum outcome_cost_rollup
// over a DISTINCT SET of nodes: the pure-DAG subtrees of the remediators, taken
// from outcome_closure (semantic-conventions.md §4.9.3). The dashboard SQL lint
// checks the shape of a query that joins the closure to dollars, not that the
// set was built at the right grain, so nothing else defends the (node, class)
// deduplication in panels 43/44 or the once-per-node rule in panel 40.
// This test runs the panels' own rawSql, extracted from the dashboard JSON at
// test time (never pasted, so the two cannot drift), against a real schema, so
// a query that drops its DISTINCT fails here.
//
// Why the dedupe is deliberate: design §6.4's miss-class query has no DISTINCT
// and counts a remediator once per EDGE, so a remediator carrying several
// taxable edges of one class is overstated within that class bar. The undeduped
// form still returns a plausible positive number rather than an error, so
// agreement with another figure is not evidence the DISTINCT is unnecessary.
// Do not remove it on that basis. See semantic-conventions.md
// §4.9.3 "Divergence from design §6.4".

// dashboardFile locates a shipped dashboard. TEAMSTER_TEST_DASHBOARD_DIR points the tests at a
// private copy, so a mutation check never has to rewrite the shared worktree's files.
func dashboardFile(name string) string {
	if dir := os.Getenv("TEAMSTER_TEST_DASHBOARD_DIR"); dir != "" {
		return filepath.Join(dir, name)
	}
	return filepath.Join("..", "..", "..", "skel", "etc", "grafana", "dashboards", name)
}

type reworkPanel struct {
	Title   string `json:"title"`
	Targets []struct {
		RawSQL string `json:"rawSql"`
	} `json:"targets"`
	Panels []reworkPanel `json:"panels"`
}

func findReworkPanelSQL(t *testing.T, panels []reworkPanel, title string) string {
	t.Helper()
	for _, p := range panels {
		if p.Title == title && len(p.Targets) == 1 {
			return p.Targets[0].RawSQL
		}
		if sub := findReworkPanelSQLOpt(p.Panels, title); sub != "" {
			return sub
		}
	}
	t.Fatalf("panel %q not found in fd-outcome-accounting.json", title)
	return ""
}

func findReworkPanelSQLOpt(panels []reworkPanel, title string) string {
	for _, p := range panels {
		if p.Title == title && len(p.Targets) == 1 {
			return p.Targets[0].RawSQL
		}
		if sub := findReworkPanelSQLOpt(p.Panels, title); sub != "" {
			return sub
		}
	}
	return ""
}

func expandGrafanaTimeMacros(q string) string {
	q = strings.ReplaceAll(q, "$__timeFrom()", "'2000-01-01 00:00:00'")
	return strings.ReplaceAll(q, "$__timeTo()", "'2100-01-01 00:00:00'")
}

func parseMoney(t *testing.T, ns sql.NullString) float64 {
	t.Helper()
	if !ns.Valid {
		t.Fatalf("unexpected NULL value")
	}
	f, err := strconv.ParseFloat(ns.String, 64)
	if err != nil {
		t.Fatalf("parse %q: %v", ns.String, err)
	}
	return f
}

func TestReworkPanelsDedupeRemediators(t *testing.T) {
	ctx := context.Background()
	s := storetest.Open(t, "teamster_test_reworkpanel")

	raw, err := os.ReadFile(dashboardFile("fd-outcome-accounting.json"))
	if err != nil {
		t.Fatalf("read dashboard: %v", err)
	}
	var d struct {
		Panels []reworkPanel `json:"panels"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse dashboard: %v", err)
	}

	// Fixture, distinct dollars so a wrong fold has its own signature:
	//   R remediates X1 and X2 and reverts X3 (kinds remediates/reverts, both
	//     miss_class 'code'), own spend $300 -> three edges, ONE class.
	//   S addresses-limitation X1 (miss_class 'design'), own spend $20.
	//   U supersedes X4 (non-taxable) with spend $5; V remediates an
	//     external target with spend $9 (to_type external).
	//   Originals X1..X4 carry $1000 each, which must never enter the tax.
	storetest.Exec(t, ctx, s, `INSERT INTO outcome_relations
		(kind, from_type, from_id, to_type, to_id, created_at) VALUES
		('remediates',           'outcome', 'R', 'outcome',  'X1', NOW(6)),
		('remediates',           'outcome', 'R', 'outcome',  'X2', NOW(6)),
		('reverts',              'outcome', 'R', 'outcome',  'X3', NOW(6)),
		('addresses-limitation', 'outcome', 'S', 'outcome',  'X1', NOW(6)),
		('supersedes',           'outcome', 'U', 'outcome',  'X4', NOW(6)),
		('remediates',           'outcome', 'V', 'external', 'ext-ticket', NOW(6))`)
	for _, row := range []struct {
		outcome string
		cost    string
	}{{"R", "300"}, {"S", "20"}, {"U", "5"}, {"V", "9"}, {"X1", "1000"}, {"X2", "1000"}, {"X3", "1000"}, {"X4", "1000"}} {
		storetest.Exec(t, ctx, s, `INSERT INTO outcome_cost_rollup
			(bucket_day, bucket_hour, outcome_id, source_type, source_id, model, agent_name, tokens, cost_usd)
			VALUES ('2026-10-01', '2026-10-01 10:00:00', ?, 'direct', '', 'm', 'a', 0, ?)`, row.outcome, row.cost)
	}

	// The rework panels read outcome_closure, whose anchors are the rows of
	// outcomes: every outcome that appears in a relation or carries spend needs one.
	for _, id := range []string{"R", "S", "U", "V", "X1", "X2", "X3", "X4"} {
		storetest.Exec(t, ctx, s, `INSERT INTO outcomes (id, title, description, status, created_at, updated_at)
			VALUES (?, ?, '', 'active', NOW(6), NOW(6))`, id, id)
	}
	if err := s.BuildOutcomeClosure(ctx); err != nil {
		t.Fatalf("BuildOutcomeClosure: %v", err)
	}

	const eps = 0.005
	scalar := func(title string) float64 {
		var ns sql.NullString
		storetest.QueryRow(t, ctx, s, expandGrafanaTimeMacros(findReworkPanelSQL(t, d.Panels, title)), nil, &ns)
		return parseMoney(t, ns)
	}
	grouped := func(title string) map[string]float64 {
		out := map[string]float64{}
		storetest.Query(t, ctx, s, expandGrafanaTimeMacros(findReworkPanelSQL(t, d.Panels, title)), nil, func(scan func(dest ...any) error) {
			var key string
			var cost sql.NullString
			if err := scan(&key, &cost); err != nil {
				t.Fatalf("scan %q: %v", title, err)
			}
			out[key] = parseMoney(t, cost)
		})
		return out
	}
	assertGroups := func(title string, got, want map[string]float64) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s: groups %v, want %v", title, got, want)
			return
		}
		for k, w := range want {
			if g, ok := got[k]; !ok || math.Abs(g-w) > eps {
				t.Errorf("%s: group %q = %v, want %v (all groups %v)", title, k, got[k], w, got)
			}
		}
	}

	// Non-degeneracy guard: design §6.4's UNDEDUPED form on this very fixture
	// must overcount, otherwise the fixture cannot express the bug and every
	// assertion below is vacuous.
	naive := map[string]float64{}
	storetest.Query(t, ctx, s, `SELECT k.miss_class, ROUND(SUM(ocr.cost_usd), 2)
		FROM outcome_relations r
		JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
		JOIN outcome_cost_rollup ocr ON ocr.outcome_id = r.from_id
		GROUP BY k.miss_class`, nil, func(scan func(dest ...any) error) {
		var class string
		var cost sql.NullString
		if err := scan(&class, &cost); err != nil {
			t.Fatalf("scan naive: %v", err)
		}
		naive[class] = parseMoney(t, cost)
	})
	if math.Abs(naive["code"]-909) > eps {
		t.Fatalf("fixture is degenerate: design 6.4 undeduped code = %v, want 909 (R 3 edges x $300 + V $9)", naive["code"])
	}
	const dedupeWhy = "this is the design §6.4 undeduped form (a remediator counted once per EDGE); the DISTINCT (from_id, class|kind) dedupe is deliberate, see semantic-conventions.md §4.9.3 'Divergence from design §6.4', do not remove it"

	// Panel 40: each remediator's own spend once, however many targets:
	// R 300 + S 20 + V 9 (external target is still a remediation outcome);
	// U's kind is non-taxable and X1..X4 are the reworked originals.
	if got := scalar("Rework Tax ($)"); math.Abs(got-329) > eps {
		t.Errorf("Rework Tax ($) = %v, want 329 (R once, S once, V once; originals and non-taxable excluded); 929 means %s", got, dedupeWhy)
	}

	// Panel 43: pairs, so R's three edges are ONE (R, code) pair.
	missClass := grouped("Rework by Miss Class")
	assertGroups("Rework by Miss Class", missClass,
		map[string]float64{"code": 309, "design": 20})
	if math.Abs(missClass["code"]-naive["code"]) <= eps {
		t.Errorf("Rework by Miss Class code = %v equals the undeduped design §6.4 figure %v: %s", missClass["code"], naive["code"], dedupeWhy)
	}

	// Panel 44: R carries two kinds and is legitimately in both bars; each
	// kind still counts R once even though 'remediates' has two edges.
	assertGroups("Rework by Relation Kind", grouped("Rework by Relation Kind"),
		map[string]float64{"remediates": 309, "reverts": 300, "addresses-limitation": 20})

	// Panel 42: reworked originals whose remediator has spend in the window:
	// X1 (R and S, counted once), X2, X3. Not X4 (non-taxable), not the
	// external target, and no ancestors since the true-cost table is not read.
	if got := scalar("Outcomes with Rework"); math.Abs(got-3) > eps {
		t.Errorf("Outcomes with Rework = %v, want 3 (X1, X2, X3)", got)
	}
}

// TestOutcomeLedgerOwnVsInclusive executes the Outcome Ledger panel's own SQL
// (extracted from the dashboard JSON, with only the Grafana template variables
// substituted) against a real schema whose outcome_closure is built by the
// real BuildOutcomeClosure pass over the real outcome_edges /
// outcome_relations, then asserts the decomposition the panel exists to show:
// own spend beside the inclusive total, and a per-anchor, all-depths rework
// column. Panel 11 was a merged rewrite that no query had ever executed.
func TestOutcomeLedgerOwnVsInclusive(t *testing.T) {
	ctx := context.Background()
	s := storetest.Open(t, "teamster_test_ledger")

	raw, err := os.ReadFile(dashboardFile("fd-outcome-accounting.json"))
	if err != nil {
		t.Fatalf("read dashboard: %v", err)
	}
	var d struct {
		Panels []reworkPanel `json:"panels"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse dashboard: %v", err)
	}
	q := expandGrafanaTimeMacros(findReworkPanelSQL(t, d.Panels, "Outcome Ledger (sorted by cost)"))
	q = strings.ReplaceAll(q, "${product:sqlstring}", "'(untagged)'")
	q = strings.ReplaceAll(q, "${status:sqlstring}", "'active'")
	if strings.Contains(q, "${") {
		t.Fatalf("panel SQL has an unsubstituted template variable: update this test's substitutions\n%s", q)
	}

	// Graph and spend, distinct dollars:
	//   P -> C (decomposition edge). P own $2, C own $30.
	//   W remediates C (a DESCENDANT of P), own $400. P's rework column must
	//     carry W: that is the per-anchor, all-depths meaning, and the thing a
	//     "narrow to the outcome's own remediators" rewrite would silently drop.
	//   R remediates X1 ($300) and S addresses-limitation X1 ($20); X1 own $1000.
	for _, id := range []string{"P", "C", "W", "X1", "R", "S"} {
		storetest.Exec(t, ctx, s, `INSERT INTO outcomes (id, title, description, status, created_at, updated_at)
			VALUES (?, ?, '', 'active', NOW(6), NOW(6))`, id, id)
	}
	storetest.Exec(t, ctx, s, `INSERT INTO outcome_edges (parent_id, child_id) VALUES ('P', 'C')`)
	storetest.Exec(t, ctx, s, `INSERT INTO outcome_relations
		(kind, from_type, from_id, to_type, to_id, created_at) VALUES
		('remediates',           'outcome', 'W', 'outcome', 'C',  NOW(6)),
		('remediates',           'outcome', 'R', 'outcome', 'X1', NOW(6)),
		('addresses-limitation', 'outcome', 'S', 'outcome', 'X1', NOW(6))`)
	for _, row := range []struct{ outcome, cost string }{
		{"P", "2"}, {"C", "30"}, {"W", "400"}, {"X1", "1000"}, {"R", "300"}, {"S", "20"},
	} {
		storetest.Exec(t, ctx, s, `INSERT INTO outcome_cost_rollup
			(bucket_day, bucket_hour, outcome_id, source_type, source_id, model, agent_name, tokens, cost_usd)
			VALUES ('2026-10-01', '2026-10-01 10:00:00', ?, 'direct', '', 'm', 'a', 0, ?)`, row.outcome, row.cost)
	}
	if err := s.BuildOutcomeClosure(ctx); err != nil {
		t.Fatalf("BuildOutcomeClosure: %v", err)
	}

	type ledgerRow struct{ cost, own, rework float64 }
	got := map[string]ledgerRow{}
	storetest.Query(t, ctx, s, q, nil, func(scan func(dest ...any) error) {
		var outcome, product, status, resolution string
		var first, last, messages, tokens, cost, own, rework, conf sql.NullString
		if err := scan(&outcome, &product, &status, &resolution, &first, &last, &messages, &tokens, &cost, &own, &rework, &conf); err != nil {
			t.Fatalf("scan ledger row: %v", err)
		}
		got[outcome] = ledgerRow{parseMoney(t, cost), parseMoney(t, own), parseMoney(t, rework)}
	})

	want := map[string]ledgerRow{
		"P":  {432, 2, 400},     // own 2 + child C 30 + descendant C's remediator W 400
		"C":  {430, 30, 400},    // own 30 + W 400
		"W":  {400, 400, 0},     // a remediator carries no rework into itself
		"X1": {1320, 1000, 320}, // own 1000 + R 300 + S 20
		"R":  {300, 300, 0},
		"S":  {20, 20, 0},
	}
	const eps = 0.005
	if len(got) != len(want) {
		t.Errorf("ledger returned rows %v, want exactly %v", got, want)
	}
	for id, w := range want {
		g, ok := got[id]
		if !ok {
			t.Errorf("ledger has no row for %s", id)
			continue
		}
		if math.Abs(g.cost-w.cost) > eps || math.Abs(g.own-w.own) > eps || math.Abs(g.rework-w.rework) > eps {
			t.Errorf("ledger %s = {cost %v own %v rework %v}, want {cost %v own %v rework %v}", id, g.cost, g.own, g.rework, w.cost, w.own, w.rework)
		}
	}

	// Non-degeneracy 1: own beside inclusive must actually differ somewhere,
	// otherwise a merge that computed the same value in both columns would pass
	// every assertion above while the panel conveyed nothing.
	differs := false
	for _, r := range got {
		if math.Abs(r.cost-r.own) > eps {
			differs = true
		}
	}
	if !differs {
		t.Errorf("own_cost_usd equals cost_usd on every row: the ledger is not showing own spend beside the inclusive total")
	}
	// Non-degeneracy 2 / meaning pin: the ancestor's rework column carries its
	// DESCENDANT's remediator (per-anchor, all depths). Narrowing it to the
	// outcome's own remediators (panel 40's form) would make P's rework 0.
	if p := got["P"]; math.Abs(p.rework-400) > eps {
		t.Errorf("ledger P rework_cost_usd = %v, want 400: the rework column is per-anchor and all-depths and must include descendant C's remediator W; if it reads 0 it was narrowed to P's own remediators (see semantic-conventions.md §4.9)", p.rework)
	}
}

type explorerPanel struct {
	ID      int    `json:"id"`
	Title   string `json:"title"`
	Targets []struct {
		RawSQL string `json:"rawSql"`
	} `json:"targets"`
	Panels []explorerPanel `json:"panels"`
}

func explorerPanelSQL(t *testing.T, panels []explorerPanel, id int) string {
	t.Helper()
	for _, p := range panels {
		if p.ID == id && len(p.Targets) == 1 {
			return p.Targets[0].RawSQL
		}
		for _, sub := range p.Panels {
			if sub.ID == id && len(sub.Targets) == 1 {
				return sub.Targets[0].RawSQL
			}
		}
	}
	t.Fatalf("explorer panel id %d not found", id)
	return ""
}

// seedGraph inserts a small outcome graph plus own spend, then builds the closure
// with the real builder. relations are {kind, from, to}.
func seedGraph(t *testing.T, ctx context.Context, s store.Store, outcomes []string, edges [][2]string, relations [][3]string, spend map[string]string) {
	t.Helper()
	for _, id := range outcomes {
		storetest.Exec(t, ctx, s, `INSERT INTO outcomes (id, title, description, status, created_at, updated_at)
			VALUES (?, ?, '', 'active', NOW(6), NOW(6))`, id, id)
	}
	for _, e := range edges {
		storetest.Exec(t, ctx, s, `INSERT INTO outcome_edges (parent_id, child_id) VALUES (?, ?)`, e[0], e[1])
	}
	for _, r := range relations {
		storetest.Exec(t, ctx, s, `INSERT INTO outcome_relations
			(kind, from_type, from_id, to_type, to_id, created_at) VALUES (?, 'outcome', ?, 'outcome', ?, NOW(6))`, r[0], r[1], r[2])
	}
	for id, cost := range spend {
		storetest.Exec(t, ctx, s, `INSERT INTO outcome_cost_rollup
			(bucket_day, bucket_hour, outcome_id, source_type, source_id, model, agent_name, tokens, cost_usd)
			VALUES ('2026-10-01', '2026-10-01 10:00:00', ?, 'direct', '', 'm', 'a', 0, ?)`, id, cost)
	}
	if err := s.BuildOutcomeClosure(ctx); err != nil {
		t.Fatalf("BuildOutcomeClosure: %v", err)
	}
}

type closureRow struct{ pureDAG, anyRework, reworkHops int }

func readClosureRow(t *testing.T, ctx context.Context, s store.Store, anchor, node string) closureRow {
	t.Helper()
	var r closureRow
	storetest.QueryRow(t, ctx, s, `SELECT pure_dag, any_rework, rework_hops FROM outcome_closure WHERE anchor = ? AND node = ?`,
		[]any{anchor, node}, &r.pureDAG, &r.anyRework, &r.reworkHops)
	return r
}

// TestReworkTaxCountsRemediatorSubtreesOnce runs the Rework Tax panels' own SQL against the
// REAL closure builder. R1 (OPERATOR-RULINGS-2): a remediator's decomposition subtree counts
// toward the rework tax, as a SET of nodes — never a sum of per-anchor inclusive figures.
//
// IMPORTANT: every fixture asserts the per-class and per-kind BARS, not only the total. In
// Fixtures C and D the total is IDENTICAL under the error being guarded against, so a
// total-only assertion passes while the bars are wrong. Do not simplify this to the total.
//
// Measured, not argued: with the taxable-node filter replaced by `1 = 1` ("all closure nodes
// under the remediator anchor"), Fixture C FAILS on the class and kind bars (code 330, want 307)
// while "Rework Tax ($)" stays at its correct 330. The total cannot see that error at all.
func TestReworkTaxCountsRemediatorSubtreesOnce(t *testing.T) {
	ctx := context.Background()
	raw, err := os.ReadFile(dashboardFile("fd-outcome-accounting.json"))
	if err != nil {
		t.Fatalf("read dashboard: %v", err)
	}
	var d struct {
		Panels []reworkPanel `json:"panels"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse dashboard: %v", err)
	}
	taxSQL := expandGrafanaTimeMacros(findReworkPanelSQL(t, d.Panels, "Rework Tax ($)"))
	classSQL := expandGrafanaTimeMacros(findReworkPanelSQL(t, d.Panels, "Rework by Miss Class"))
	kindSQL := expandGrafanaTimeMacros(findReworkPanelSQL(t, d.Panels, "Rework by Relation Kind"))

	fixtures := []struct {
		name      string
		outcomes  []string
		edges     [][2]string
		relations [][3]string
		spend     map[string]string
		tax       float64
		classes   map[string]float64
		kinds     map[string]float64
		pin       func(t *testing.T, ctx context.Context, s store.Store)
	}{
		{ // A: two same-class remediators share a child D. D is counted once in the class bar.
			name: "A shared child", outcomes: []string{"X1", "X2", "R1", "R2", "D"},
			edges:     [][2]string{{"R1", "D"}, {"R2", "D"}},
			relations: [][3]string{{"remediates", "R1", "X1"}, {"remediates", "R2", "X2"}},
			spend:     map[string]string{"X1": "1000", "X2": "1000", "R1": "300", "R2": "20", "D": "7"},
			tax:       327, classes: map[string]float64{"code": 327}, kinds: map[string]float64{"remediates": 327},
		},
		{ // B: a remediator nested under another. C is in both subtrees and counts once.
			name: "B nested remediator", outcomes: []string{"X", "Y", "R", "R2", "C"},
			edges:     [][2]string{{"R2", "R"}, {"R", "C"}},
			relations: [][3]string{{"remediates", "R", "X"}, {"remediates", "R2", "Y"}},
			spend:     map[string]string{"X": "1000", "Y": "1000", "R": "300", "R2": "20", "C": "5"},
			tax:       325, classes: map[string]float64{"code": 325}, kinds: map[string]float64{"remediates": 325},
		},
		{ // C: W remediates D, a child of R. W (design) and its child Wc must NOT ride into R's
			// code bar through R's rework leg. The total (330) is the same either way; the bars
			// are the assertion.
			name: "C rework leg must not widen a class", outcomes: []string{"X", "R", "D", "W", "Wc"},
			edges:     [][2]string{{"R", "D"}, {"W", "Wc"}},
			relations: [][3]string{{"remediates", "R", "X"}, {"addresses-limitation", "W", "D"}},
			spend:     map[string]string{"X": "1000", "R": "300", "D": "7", "W": "20", "Wc": "3"},
			tax:       330, classes: map[string]float64{"code": 307, "design": 23},
			kinds: map[string]float64{"remediates": 307, "addresses-limitation": 23},
		},
		{ // D: D is a child of R and of R2, and R2 remediates R. closure(R, D) is a MIXED row:
			// a pure DAG path R->D and a tainted path R->(rework)R2->D. R6 chose ANY-PATH taint
			// for the per-anchor view, reversing the old conservative "descendant wins" guard,
			// for consistency with this fleet-wide remediator set; it was chosen, not inherited.
			// The tax set must use pure_dag, NOT any-path taint: filtering on the any-path
			// label drops D from R's code bar (300 instead of 307). Total is 327 either way.
			name: "D mixed row (R6)", outcomes: []string{"X", "R", "R2", "D"},
			edges:     [][2]string{{"R", "D"}, {"R2", "D"}},
			relations: [][3]string{{"remediates", "R", "X"}, {"addresses-limitation", "R2", "R"}},
			spend:     map[string]string{"X": "1000", "R": "300", "R2": "20", "D": "7"},
			tax:       327, classes: map[string]float64{"code": 307, "design": 27},
			kinds: map[string]float64{"remediates": 307, "addresses-limitation": 27},
			pin: func(t *testing.T, ctx context.Context, s store.Store) {
				// Mixed row: both a pure descendant and inside a remediated subtree (R6).
				if got := readClosureRow(t, ctx, s, "R", "D"); got != (closureRow{1, 1, 1}) {
					t.Errorf("closure(R, D) = %+v, want pure_dag 1, any_rework 1, rework_hops 1 (R6 any-path taint)", got)
				}
				// Two-hop row: R2 remediates R, R remediates X.
				if got := readClosureRow(t, ctx, s, "X", "R2"); got != (closureRow{0, 1, 2}) {
					t.Errorf("closure(X, R2) = %+v, want pure_dag 0, any_rework 1, rework_hops 2", got)
				}
				if got := readClosureRow(t, ctx, s, "X", "D"); got != (closureRow{0, 1, 1}) {
					t.Errorf("closure(X, D) = %+v, want pure_dag 0, any_rework 1, rework_hops 1", got)
				}
			},
		},
	}
	const eps = 0.005
	const why = "R1: a remediator's subtree counts once as a SET of nodes; see semantic-conventions.md §4.9 and OPERATOR-RULINGS-2 R1/R6"
	for _, fx := range fixtures {
		fx := fx
		t.Run(fx.name, func(t *testing.T) {
			s := storetest.Open(t, "teamster_test_r1")
			seedGraph(t, ctx, s, fx.outcomes, fx.edges, fx.relations, fx.spend)

			var ns sql.NullString
			storetest.QueryRow(t, ctx, s, taxSQL, nil, &ns)
			if got := parseMoney(t, ns); math.Abs(got-fx.tax) > eps {
				t.Errorf("Rework Tax ($) = %v, want %v (%s)", got, fx.tax, why)
			}
			bars := func(q string) map[string]float64 {
				out := map[string]float64{}
				storetest.Query(t, ctx, s, q, nil, func(scan func(dest ...any) error) {
					var key string
					var cost sql.NullString
					if err := scan(&key, &cost); err != nil {
						t.Fatalf("scan bar: %v", err)
					}
					out[key] = parseMoney(t, cost)
				})
				return out
			}
			check := func(label string, got, want map[string]float64) {
				if len(got) != len(want) {
					t.Errorf("%s bars = %v, want %v (%s)", label, got, want, why)
					return
				}
				for k, w := range want {
					if g, ok := got[k]; !ok || math.Abs(g-w) > eps {
						t.Errorf("%s bar %q = %v, want %v; all bars %v (%s)", label, k, got[k], w, got, why)
					}
				}
			}
			check("miss class", bars(classSQL), fx.classes)
			check("relation kind", bars(kindSQL), fx.kinds)
			if fx.pin != nil {
				fx.pin(t, ctx, s)
			}
		})
	}
}

// TestSpecWorkedExampleMatchesBuilder runs semantic-conventions.md §4.9.2's worked example
// against the real builder: A -> B -> C, own spend 1 / 20 / 300. The spec claims the per-anchor
// inclusive figure is A=321, B=320, C=300, that summing it over the anchors gives 941, and that
// the real total is 321 — the double count this whole outcome removes. A spec-versus-code oracle:
// if this disagrees, one of the two is wrong. The Q1' SQL is extracted from the explorer
// dashboard (panel id 11, "True Cost of Outcome"), never retyped here.
func TestSpecWorkedExampleMatchesBuilder(t *testing.T) {
	ctx := context.Background()
	raw, err := os.ReadFile(dashboardFile("outcome-cost-explorer.json"))
	if err != nil {
		t.Fatalf("read dashboard: %v", err)
	}
	var d struct {
		Panels []explorerPanel `json:"panels"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse dashboard: %v", err)
	}
	q1 := expandGrafanaTimeMacros(explorerPanelSQL(t, d.Panels, 11))
	if !strings.Contains(q1, "'$outcome_id'") {
		t.Fatalf("explorer panel 11 no longer anchors on '$outcome_id'; update this test's substitution")
	}
	q2 := expandGrafanaTimeMacros(explorerPanelSQL(t, d.Panels, 12))

	s := storetest.Open(t, "teamster_test_spec")
	seedGraph(t, ctx, s, []string{"A", "B", "C"}, [][2]string{{"A", "B"}, {"B", "C"}}, nil,
		map[string]string{"A": "1", "B": "20", "C": "300"})

	const eps = 0.005
	want := map[string]float64{"A": 321, "B": 320, "C": 300}
	var sum float64
	for _, anchor := range []string{"A", "B", "C"} {
		q := strings.ReplaceAll(q1, "$outcome_id", anchor)
		var build, children, direct, transitive, total, maxDepth, maxHops sql.NullString
		storetest.QueryRow(t, ctx, s, q, nil, &build, &children, &direct, &transitive, &total, &maxDepth, &maxHops)
		got := parseMoney(t, total)
		if math.Abs(got-want[anchor]) > eps {
			t.Errorf("Q1' true_cost_total(%s) = %v, want %v (semantic-conventions.md §4.9.2 worked example)", anchor, got, want[anchor])
		}
		parts := parseMoney(t, build) + parseMoney(t, children) + parseMoney(t, direct) + parseMoney(t, transitive)
		if math.Abs(parts-got) > eps {
			t.Errorf("Q1' buckets for %s sum to %v, want true_cost_total %v: the four buckets must partition the closure", anchor, parts, got)
		}
		sum += got

		// Panel 12's rows are the same closure, broken down: they must sum to the same total.
		var rowsSum float64
		storetest.Query(t, ctx, s, strings.ReplaceAll(q2, "$outcome_id", anchor), nil, func(scan func(dest ...any) error) {
			var depth, source, kind, hops, cost sql.NullString
			if err := scan(&depth, &source, &kind, &hops, &cost); err != nil {
				t.Fatalf("scan panel 12: %v", err)
			}
			rowsSum += parseMoney(t, cost)
		})
		if math.Abs(rowsSum-got) > eps {
			t.Errorf("Source Breakdown rows for %s sum to %v, want true_cost_total %v", anchor, rowsSum, got)
		}
	}
	if math.Abs(sum-941) > eps {
		t.Errorf("sum of Q1' over all anchors = %v, want 941 (the spec's worked example)", sum)
	}
	// Non-degeneracy: the unanchored sum must visibly exceed the real total, or the fixture is flat.
	var real sql.NullString
	storetest.QueryRow(t, ctx, s, `SELECT SUM(cost_usd) FROM outcome_cost_rollup`, nil, &real)
	if parseMoney(t, real) != 321 || sum <= parseMoney(t, real) {
		t.Errorf("real total = %v and unanchored sum = %v: they must differ (941 vs 321) or the fixture proves nothing", real.String, sum)
	}
}

// TestReworkTaxPercentUsesLedgerDenominator pins panel 41's denominator. The percentage is the
// subtree rework tax over TOTAL attributed spend from cost_facts (token_ledger LEFT JOIN
// usage_attribution), which includes unallocated spend; the tempting wrong denominator is the
// outcome-attributed spend (outcome_cost_rollup), which shrinks as attribution coverage degrades
// and so inflates the percentage exactly when instrumentation gets worse (design 6.2). A ratio
// panel is where a denominator quietly changes, and nothing else executes this one.
func TestReworkTaxPercentUsesLedgerDenominator(t *testing.T) {
	ctx := context.Background()
	raw, err := os.ReadFile(dashboardFile("fd-outcome-accounting.json"))
	if err != nil {
		t.Fatalf("read dashboard: %v", err)
	}
	var d struct {
		Panels []reworkPanel `json:"panels"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("parse dashboard: %v", err)
	}
	pctSQL := expandGrafanaTimeMacros(findReworkPanelSQL(t, d.Panels, "Rework Tax (%)"))

	s := storetest.Open(t, "teamster_test_pct")
	// Fixture C: rework tax 330; outcome-attributed spend (outcome_cost_rollup) = 1330.
	seedGraph(t, ctx, s, []string{"X", "R", "D", "W", "Wc"}, [][2]string{{"R", "D"}, {"W", "Wc"}},
		[][3]string{{"remediates", "R", "X"}, {"addresses-limitation", "W", "D"}},
		map[string]string{"X": "1000", "R": "300", "D": "7", "W": "20", "Wc": "3"})
	// Ledger total 3000 across two messages with NO usage_attribution rows: both are
	// unallocated, so they reach the denominator only through cost_facts' LEFT JOIN.
	ts := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	storetest.SeedLedger(t, ctx, s,
		store.TelemetryRow{SessionID: "s1", MessageID: "m1", AgentName: "a", Model: "m", CostUSD: 1000, Timestamp: ts},
		store.TelemetryRow{SessionID: "s1", MessageID: "m2", AgentName: "a", Model: "m", CostUSD: 2000, Timestamp: ts})

	var ns sql.NullString
	storetest.QueryRow(t, ctx, s, pctSQL, nil, &ns)
	got := parseMoney(t, ns)
	const want = 11.0 // 100 * 330 / 3000
	if math.Abs(got-want) > 0.0005 {
		t.Errorf("Rework Tax (%%) = %v, want %v: tax 330 over cost_facts total 3000; %v would be the outcome_cost_rollup denominator (330/1330), which hides unallocated spend (design 6.2)", got, want, 100.0*330.0/1330.0)
	}
	if math.Abs(want-100.0*330.0/1330.0) <= 0.5 {
		t.Errorf("fixture is degenerate: the ledger and outcome-attributed denominators give the same percentage")
	}
}
