package store_test

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/bmjdotnet/teamster/internal/store"
	"github.com/bmjdotnet/teamster/internal/store/storetest"
)

// closureGraphFixture is one graph exercising every closure case at once, with
// disjoint id prefixes so the cases cannot interfere: a diamond (d*), a mixed
// pure-and-tainted node plus a rework_hops=2 node (m*), WP7 Fixture D (f*),
// relation cycles (c*), LIKE-wildcard ids (w*), and a 26-node chain (n*) that
// crosses the depth cap.
func closureGraphFixture() (outcomes []string, edges [][2]string, rels [][3]string) {
	add := func(ids ...string) { outcomes = append(outcomes, ids...) }
	// diamond
	add("dA", "dB", "dC", "dD")
	edges = append(edges, [2]string{"dA", "dB"}, [2]string{"dA", "dC"}, [2]string{"dB", "dD"}, [2]string{"dC", "dD"})
	// mixed: mC is pure under mX (mX>mY>mC) and tainted via mR (mR remediates mX, mR>mC);
	// mR2 reverts mR, so mX>mR2 is at rework_hops 2.
	add("mP", "mX", "mY", "mC", "mR", "mR2")
	edges = append(edges, [2]string{"mP", "mX"}, [2]string{"mX", "mY"}, [2]string{"mY", "mC"}, [2]string{"mR", "mC"})
	rels = append(rels, [3]string{"remediates", "mR", "mX"}, [3]string{"reverts", "mR2", "mR"})
	// depth != dag_depth: pD is 3 pure hops from pA but 2 hops via remediator pR.
	add("pA", "pB", "pC", "pD", "pR")
	edges = append(edges, [2]string{"pA", "pB"}, [2]string{"pB", "pC"}, [2]string{"pC", "pD"}, [2]string{"pR", "pD"})
	rels = append(rels, [3]string{"remediates", "pR", "pA"})
	// Fixture D
	add("fX", "fR", "fR2", "fD")
	edges = append(edges, [2]string{"fR", "fD"}, [2]string{"fR2", "fD"})
	rels = append(rels, [3]string{"remediates", "fR", "fX"}, [3]string{"addresses-limitation", "fR2", "fR"})
	// relation cycle, and a non-taxable relation that must not traverse
	add("cA", "cB", "cS")
	rels = append(rels, [3]string{"remediates", "cA", "cB"}, [3]string{"remediates", "cB", "cA"}, [3]string{"supersedes", "cS", "cA"})
	// wildcard ids
	add("wroot", "wabc", "wa_c", "wxay", "wx%y")
	edges = append(edges, [2]string{"wroot", "wabc"}, [2]string{"wabc", "wa_c"}, [2]string{"wroot", "wxay"}, [2]string{"wxay", "wx%y"})
	// chain past the cap
	for i := 0; i <= 25; i++ {
		add(fmt.Sprintf("n%02d", i))
		if i > 0 {
			edges = append(edges, [2]string{fmt.Sprintf("n%02d", i-1), fmt.Sprintf("n%02d", i)})
		}
	}
	return
}

// TestOutcomeClosure_BackendsAgreeRowForRow runs one graph through each
// backend's real BuildOutcomeClosure and requires the rows to be identical on
// all seven columns. Each backend passing its own pins does not prove they
// agree; this is the equivalence check. It also requires the graph to have
// produced a mixed row and a rework_hops=2 row, so a shared blind spot cannot
// make the comparison vacuous.
func TestOutcomeClosure_BackendsAgreeRowForRow(t *testing.T) {
	outcomes, edges, rels := closureGraphFixture()
	results := map[string][]string{}
	for _, b := range backends() {
		b := b
		t.Run(b.name, func(t *testing.T) {
			if b.skip != nil {
				if msg, skip := b.skip(t); skip {
					t.Skip(msg)
				}
			}
			ctx := context.Background()
			s := b.open(t)
			for _, id := range outcomes {
				storetest.Exec(t, ctx, s, `INSERT INTO outcomes (id, title, description, status, created_at, updated_at)
					VALUES (?, ?, '', 'active', '2026-10-01 10:00:00', '2026-10-01 10:00:00')`, id, id)
			}
			for _, e := range edges {
				storetest.Exec(t, ctx, s, `INSERT INTO outcome_edges (parent_id, child_id) VALUES (?, ?)`, e[0], e[1])
			}
			for _, r := range rels {
				storetest.Exec(t, ctx, s, `INSERT INTO outcome_relations (kind, from_type, from_id, to_type, to_id, created_at)
					VALUES (?, 'outcome', ?, 'outcome', ?, '2026-10-01 10:00:00')`, r[0], r[1], r[2])
			}
			var bs store.AllocationStore = s
			if err := bs.BuildOutcomeClosure(ctx); err != nil {
				t.Fatalf("BuildOutcomeClosure: %v", err)
			}
			var rows []string
			var mixed, hops2 int
			storetest.Query(t, ctx, s, `SELECT anchor, node, depth, pure_dag, COALESCE(dag_depth, -1), any_rework, rework_hops FROM outcome_closure`, nil,
				func(scan func(dest ...any) error) {
					var a, n string
					var depth, pure, dag, rework, hops int
					if err := scan(&a, &n, &depth, &pure, &dag, &rework, &hops); err != nil {
						t.Fatal(err)
					}
					if pure == 1 && rework == 1 {
						mixed++
					}
					if hops == 2 {
						hops2++
					}
					rows = append(rows, fmt.Sprintf("%s>%s depth=%d pure=%d dag=%d rework=%d hops=%d", a, n, depth, pure, dag, rework, hops))
				})
			sort.Strings(rows)
			if mixed == 0 || hops2 == 0 {
				t.Fatalf("fixture is degenerate: %d mixed rows, %d rework_hops=2 rows", mixed, hops2)
			}
			results[b.name] = rows
		})
	}
	my, sq := results["mysql"], results["sqlite"]
	if my == nil || sq == nil {
		t.Skip("need both backends to compare")
	}
	if len(my) != len(sq) {
		t.Errorf("row counts differ: mysql %d, sqlite %d", len(my), len(sq))
	}
	for i := 0; i < len(my) && i < len(sq); i++ {
		if my[i] != sq[i] {
			t.Errorf("backends disagree:\n  mysql:  %s\n  sqlite: %s", my[i], sq[i])
			break
		}
	}
}
