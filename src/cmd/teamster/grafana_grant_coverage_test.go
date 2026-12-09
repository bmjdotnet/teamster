package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// dashboardPanel mirrors the subset of Grafana dashboard JSON this test
// needs: a panel carries zero or more SQL targets and may nest further
// panels (a "row" panel collapses its members into its own "panels" array).
type dashboardPanel struct {
	Title   string `json:"title"`
	Type    string `json:"type"`
	Options struct {
		Footer struct {
			Show    bool            `json:"show"`
			Reducer []string        `json:"reducer"`
			Fields  json.RawMessage `json:"fields"`
		} `json:"footer"`
		ReduceOptions struct {
			Calcs []string `json:"calcs"`
		} `json:"reduceOptions"`
		Legend struct {
			Calcs []string `json:"calcs"`
		} `json:"legend"`
		Stacking json.RawMessage `json:"stacking"`
	} `json:"options"`
	Transformations []struct {
		ID      string          `json:"id"`
		Options json.RawMessage `json:"options"`
	} `json:"transformations"`
	FieldConfig struct {
		Defaults struct {
			Custom struct {
				Stacking struct {
					Mode string `json:"mode"`
				} `json:"stacking"`
			} `json:"custom"`
		} `json:"defaults"`
	} `json:"fieldConfig"`
	Targets []struct {
		RawSQL string `json:"rawSql"`
	} `json:"targets"`
	Panels []dashboardPanel `json:"panels"`
}

type dashboardJSON struct {
	Panels     []dashboardPanel `json:"panels"`
	Templating struct {
		List []struct {
			Name       string `json:"name"`
			IncludeAll bool   `json:"includeAll"`
			Multi      bool   `json:"multi"`
		} `json:"list"`
	} `json:"templating"`
}

var (
	// fromJoinRe captures the identifier immediately following a FROM or JOIN
	// keyword. It deliberately does not match when that identifier is a `(`
	// (a subquery), so `FROM (SELECT ...) AS x` never yields a false table.
	fromJoinRe = regexp.MustCompile("(?i)\\b(?:FROM|JOIN)\\s+(?:`?[a-zA-Z_][a-zA-Z0-9_]*`?\\.)?`?([a-zA-Z_][a-zA-Z0-9_]*)`?")
	// cteAliasRe matches the "<name> AS (" shape used by both `WITH name AS
	// (...)` and later CTE members (`, name AS (...)`) — the only SQL
	// construct that puts an identifier directly before "AS (". Any FROM/JOIN
	// reference to such a name is a CTE self-reference, not a real table.
	cteAliasRe = regexp.MustCompile(`(?i)\b([a-zA-Z_][a-zA-Z0-9_]*)\s+AS\s*\(`)
)

// dashboardTableRefs walks a dashboard's panel tree (recursing into nested
// "panels", which is how collapsed rows carry their members) and returns
// every base-table/view name referenced via FROM or JOIN in any target's
// rawSql, mapped to the set of panel titles that reference it. CTE names and
// subquery aliases are excluded since they never need a GRANT.
func dashboardTableRefs(d dashboardJSON) map[string]map[string]bool {
	refs := map[string]map[string]bool{}
	var walk func([]dashboardPanel)
	walk = func(panels []dashboardPanel) {
		for _, p := range panels {
			for _, target := range p.Targets {
				sql := target.RawSQL
				if sql == "" {
					continue
				}
				cte := map[string]bool{}
				for _, m := range cteAliasRe.FindAllStringSubmatch(sql, -1) {
					cte[strings.ToLower(m[1])] = true
				}
				for _, m := range fromJoinRe.FindAllStringSubmatch(sql, -1) {
					tbl := strings.ToLower(m[1])
					if tbl == "dual" || cte[tbl] {
						continue
					}
					if refs[tbl] == nil {
						refs[tbl] = map[string]bool{}
					}
					refs[tbl][p.Title] = true
				}
			}
			walk(p.Panels)
		}
	}
	walk(d.Panels)
	return refs
}

// TestGrafanaGrantCoverage asserts every table/view a Grafana dashboard's
// MySQL panel queries via FROM/JOIN has a matching GRANT SELECT in
// grafana-readonly-user.sql. This is the complement of
// TestReadonlyGrantsMatchV3Schema (grafana_grants_test.go), which checks the
// grant list isn't stale against the schema; this one checks the grant list
// isn't missing anything the dashboards actually need. A missing grant does
// not error loudly — grafana_ro's query fails and Grafana just renders an
// empty panel, which is far easier to miss in production than a test
// failure here.
func TestGrafanaGrantCoverage(t *testing.T) {
	dashDir := filepath.Join("..", "..", "..", "skel", "etc", "grafana", "dashboards")
	entries, err := os.ReadDir(dashDir)
	if err != nil {
		t.Fatalf("read dashboards dir: %v", err)
	}

	grantSQLPath := filepath.Join("..", "..", "..", "skel", "etc", "grafana", "grafana-readonly-user.sql")
	b, err := os.ReadFile(grantSQLPath)
	if err != nil {
		t.Fatalf("read %s: %v", grantSQLPath, err)
	}
	granted := map[string]bool{}
	for _, m := range grantTableRe.FindAllStringSubmatch(string(b), -1) {
		granted[strings.ToLower(m[1])] = true
	}
	if len(granted) == 0 {
		t.Fatal("no GRANT SELECT statements found in grafana-readonly-user.sql — regex or file drifted")
	}
	// cost_facts is a VIEW (v29 migration), not a base table, but MySQL
	// grants SELECT on a view with the exact same syntax as a table, so it's
	// checked identically here — no special-casing needed.

	var dashboardFiles int
	var totalRefs int
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		dashboardFiles++
		path := filepath.Join(dashDir, e.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var d dashboardJSON
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}

		for tbl, panelSet := range dashboardTableRefs(d) {
			totalRefs++
			if granted[tbl] {
				continue
			}
			panels := make([]string, 0, len(panelSet))
			for p := range panelSet {
				panels = append(panels, p)
			}
			sort.Strings(panels)
			t.Errorf("%s: panel(s) %v query table %q via FROM/JOIN, but grafana-readonly-user.sql "+
				"grants no SELECT on it — grafana_ro's query will fail and the panel will silently "+
				"render empty in production. Add a GRANT SELECT line for %q to grafana-readonly-user.sql.",
				e.Name(), panels, tbl, tbl)
		}
	}
	if dashboardFiles == 0 {
		t.Fatal("no dashboard JSON files found — dashboards dir or glob drifted")
	}
	if totalRefs == 0 {
		t.Fatal("no FROM/JOIN table references found across any dashboard — extraction regex or dashboard corpus drifted")
	}
}

// ---------------------------------------------------------------------------
// Dashboard SQL lint: cross-anchor sums over outcome_true_cost_rollup
//
// outcome_true_cost_rollup is subtree-inclusive: every outcome ("anchor")
// carries its own spend PLUS its descendants' (source_type 'child_outcome')
// and taxable rework. A dollar therefore legitimately appears under its
// owner and under every ancestor, so a SUM across anchors counts it several
// times. Commit 857f95d rewrote the Outcome Cost Explorer and Outcome
// Accounting dashboards to exactly that SUM, overstating the ledger, after
// deleting the correct per-anchor dashboard (9d69810's outcome-true-cost.json).
// No other test could observe it; this lint can.
//
// The lint judges every SELECT scope (top level, subquery, CTE body, UNION
// member) that reads the table and sums its cost_usd/tokens. A SUM is safe
// only when the scope is
//
//   - anchored:  WHERE outcome_id = <one value | variable | correlated column>
//   - own-spend: WHERE depth = 0, or source_type restricted to
//     direct/workunit, or the aggregate itself is a CASE restricted likewise
//   - decomposed (table panels only): the same SELECT also emits an
//     own-spend aggregate next to the inclusive total and groups by
//     outcome_id -- the per-anchor breakdown shape of 9d69810
//
// GROUP BY outcome_id alone is deliberately NOT an exemption: the stacked
// "Cost by Outcome" panel at 857f95d is grouped by outcome_id and is wrong.
// source_type = 'rework' / 'child_outcome' predicates are not own-spend
// either: those rows are copies of other anchors' spend.
//
// The decomposed exemption has one extra condition that lives outside the
// SQL: the panel's own options.footer. A table footer with the "sum" reducer
// (also Grafana's default when no reducer is set) totals every numeric column
// unless options.footer.fields names specific ones. If a panel is exempt only
// because it is a decomposed table, the lint requires that the footer either
// is hidden, uses a non-summing reducer, or lists fields that exclude every
// inclusive/descendant/rework aggregate column. Aggregate columns are matched
// by their "AS alias"; an inclusive SUM with no alias cannot be proven and is
// flagged whenever the footer sums.
//
// KNOWN LIMITS -- read before trusting a green run. The lint is lexical, not
// a SQL engine:
//   - it does not follow a row set selected un-aggregated from the table and
//     summed by an outer query or CTE;
//   - it does not evaluate OR-ed predicates; it FAILS CLOSED instead: a
//     top-level OR in a WHERE, or any AND-conjunct containing an OR, grants
//     neither anchor nor own-spend status, and a SUM(CASE ...) is own-spend
//     only if every WHEN is an OR-free own-spend predicate and any ELSE is
//     0 or NULL. A legitimate query that needs an OR-ed predicate must be
//     rewritten or argue for a new exemption here;
//   - it cannot see ad-hoc `teamster sql`, readers outside the dashboards, or
//     panels edited live in Grafana and never exported to skel/;
//   - a SUM one derived/CTE level out from the scope that joins the set is
//     not seen: lintTarget requires one scope to both read the set and carry
//     the sum;
//   - a column qualifier is not resolved: GROUP BY x.anchor, where x is a
//     subquery projecting its own column named anchor, counts as grouping by
//     the closure anchor, and on the set-consumed path JOIN (SELECT 1 AS bh) z
//     GROUP BY z.bh counts as grouping by the set's ride-along bh; and anchor-bucket (a single GROUP BY item,
//     anchor) does not look at joins to non-closure tables that fan a
//     node's rows out inside one bar;
//   - panel re-aggregation is read from options.footer, reduceOptions.calcs,
//     legend.calcs, stacking (fieldConfig.defaults.custom.stacking.mode and
//     the barchart path options.stacking), the piechart type and these
//     transformations: reduce, groupBy and groupToNestedTable with an
//     aggregate, groupingToMatrix, timeSeriesTable with a summing stat, and
//     calculateField in reduceRow, cumulativeFunctions or windowFunctions
//     mode. It is a denylist: other transformation ids are not inspected,
//     nor are fieldConfig overrides or a stat panel reducing a table query
//     by a non-listed calc;
//   - window aggregates are judged only for SUM(...) OVER (...): an OVER
//     with no PARTITION BY outcome_id is a cross-anchor total (flagged unless
//     the SELECT is anchored/own-spend; the decomposed-table exemption does
//     not apply). A PARTITION BY naming outcome_id is trusted as per-anchor
//     without checking the rest of the window clause, and other window
//     functions over cost columns (AVG, LAG, running MAX, ...) are not
//     examined;
//   - a ride-along column the consumer groups by is accepted as a bucketing
//     dimension without proving it is one: the lint sees that the consumer
//     groups by it, not that it takes one value per node (bars grouped by a
//     per-node-multi-valued column can legitimately exceed the total, which
//     is documented, not detectable). A ride-along is a bucketing dimension
//     exactly when the consuming scope groups by it: then each (node, bucket)
//     row is counted once per bucket. "Groups by it" means the GROUP BY of
//     EVERY scope that joins the set names the projected output, qualified
//     or bare; GROUP BY 1 or a re-aliased group key is not recognised and
//     fails closed;
//   - own-spend must name the closure (c.depth = 0 or outcome_closure.depth
//     = 0): a bare depth = 0 is rejected even when it is unambiguous today,
//     because "no other table has that column" is a property of the GRANT
//     list and not of the query;
//   - only rawSql is read: panel descriptions, titles and other prose that
//     name a retired or forbidden table (outcome_true_cost_rollup, the
//     archived_v3_ copy) are NOT flagged. That is deliberate (linting prose
//     invites false positives), but a stale description still sends the next
//     reader looking for a table they must not read, so it needs a human.
// A passing lint means "no known-bad shape", not "the dashboard is right".
//
// READ THIS BEFORE ADDING AN EXEMPTION. The defect this lint guards (one
// dollar counted once per ancestor, or once per extra row) has now reappeared
// FOUR times inside the countermeasures built against it, and the first and
// the fourth are the same shape: a CORRECT result set re-aggregated by its
// consumer (dee6f88's table footer summing the inclusive column; a bucketed
// panel shown as a stat with calcs [sum], a piechart, or a legend total).
// In between: the original builder carried provenance through a CTE and
// discarded it at a join; the first closure carried path purity and discarded
// it at its final GROUP BY; and this lint's own set-consumed exemption once
// admitted a ride-along column that re-opened the fan-out, on purpose, with
// the reason given for closure columns only. Each exemption is a place the
// defect can hide again, so exemptions are a closed list (knownExemptions)
// and TestDashboardExemptionsHaveTwins fails unless each has a positive
// fixture that passes only because of it (proved by switching it off) and a
// hostile fixture it rejects. Do not weaken that test to add an exemption.
//
// Rules added for the bucketing exemption: a bucket column may only come
// through the taxable-edge tables (outcome_relations, relation_kinds, the
// remediators CTE), because a bucket is a dimension of the ADMITTING EDGE and
// any other table (workunits, ...) is a per-node 1:n attribute whose bars
// would each show the node's whole spend; and the PANEL may not re-aggregate
// bucketed rows (piechart, stat/gauge calcs sum|total, legend calcs
// sum|total, stacking, a footer summing the cost column). Anchor is also a
// legal bucket (a per-anchor listing) but only as an un-totalled,
// un-stacked barchart/bargauge, so the next author who needs that figure has
// a legal shape and does not write the unanchored sum.
//
// NO SPLIT EXEMPTION. Grouping by source_type or depth does NOT make a
// cross-anchor SUM safe: in a stacked chart the stack height IS a cross-anchor
// total, drawn without any reducer (it overstates the real spend, with the
// child_outcome slice a large contributor). A split is valid only when the
// SELECT is also bound to one anchor (rule 1), which is the legitimate
// composition view.
//
// THE 9d69810 REFERENCE IS NOT A GOLD STANDARD. Its Q1/Q2 queries are
// design-faithful, but it has now been found wrong in presentation twice: its
// table footer sums the inclusive total_cost (TestDashboardSQLLintReference-
// FooterHole) and its "True Cost Decomposition" panel splits by source_type
// across all anchors (TestDashboardSQLLintReferenceSplitHole). The acceptance
// test lints it with those two checks relaxed on purpose; everything else it
// must satisfy. Restoring 9d69810 verbatim is therefore not a complete fix.
// ---------------------------------------------------------------------------

const (
	trueCostTable = "outcome_true_cost_rollup"
	// lintDocRef is cited in every failure so the next dashboard author
	// reads the contract instead of a brief's paraphrase of it.
	lintDocRef = "skel/doc/specs/semantic-conventions.md section 4.9 (Outcome cost tables: additive vs per-anchor)"
)

var (
	unionRe      = regexp.MustCompile(`(?i)\bUNION(?:\s+ALL)?\b`)
	fromTableRe  = regexp.MustCompile("(?i)\\b(?:FROM|JOIN)\\s+(?:`?[a-zA-Z_][a-zA-Z0-9_]*`?\\.)?`?([a-zA-Z_][a-zA-Z0-9_]*)`?(?:\\s+(?:AS\\s+)?`?([a-zA-Z_][a-zA-Z0-9_]*)`?)?")
	sumOpenRe    = regexp.MustCompile(`(?i)\bSUM\s*\(`)
	costColRe    = regexp.MustCompile(`(?i)(?:\b([a-zA-Z_][a-zA-Z0-9_]*)\.)?\b(?:cost_usd|tokens)\b`)
	whereRe      = regexp.MustCompile(`(?is)\bWHERE\b(.*?)(?:\bGROUP\s+BY\b|\bHAVING\b|\bORDER\s+BY\b|\bLIMIT\b|$)`)
	groupByRe    = regexp.MustCompile(`(?is)\bGROUP\s+BY\b(.*?)(?:\bHAVING\b|\bORDER\s+BY\b|\bLIMIT\b|$)`)
	anchorEqRe   = regexp.MustCompile(`(?i)(?:\b([a-zA-Z_][a-zA-Z0-9_]*)\.)?\boutcome_id\s*=\s*(\$\{[^}]*\}|\$[a-zA-Z_]\w*|'[^']*'|(?:([a-zA-Z_][a-zA-Z0-9_]*)\.)?[a-zA-Z_][a-zA-Z0-9_]*)`)
	groupSplit   = regexp.MustCompile(`(?i)\b(?:source_type|depth)\b`)
	groupOutcome = regexp.MustCompile(`(?i)\boutcome_id\b`)
	ownPreds     = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bdepth\s*(?:=\s*0|<\s*1|<=\s*0)\b`),
		regexp.MustCompile(`(?i)\bsource_type\s*=\s*'(?:direct|workunit)'`),
		regexp.MustCompile(`(?i)\bsource_type\s+IN\s*\(\s*'(?:direct|workunit)'(?:\s*,\s*'(?:direct|workunit)')*\s*\)`),
		regexp.MustCompile(`(?is)\bsource_type\s+NOT\s+IN\s*\((?:[^)]*'child_outcome'[^)]*'rework'|[^)]*'rework'[^)]*'child_outcome')[^)]*\)`),
		regexp.MustCompile(`(?is)\bsource_type\s*(?:<>|!=)\s*'child_outcome'.*\bsource_type\s*(?:<>|!=)\s*'rework'`),
	}
	sqlKeywords = map[string]bool{
		"where": true, "left": true, "right": true, "inner": true, "outer": true, "cross": true,
		"join": true, "on": true, "group": true, "order": true, "limit": true, "having": true,
		"union": true, "using": true, "natural": true, "straight_join": true, "set": true,
		"as": true,
	}
)

var trailingQualRe = regexp.MustCompile("`?([a-zA-Z_][a-zA-Z0-9_]*)`?\\.\\s*$")

// isOwnSpend reports whether s contains an own-spend predicate. When quals is
// non-nil, a predicate on a column qualified by anything outside quals (e.g.
// another table's `e.depth = 0`) does not count.
func isOwnSpend(s string) bool { return isOwnSpendQ(s, nil) }

func isOwnSpendQ(s string, quals map[string]bool) bool { return ownMatch(s, quals, ownPreds) }

// ownMatch is isOwnSpendQ over an arbitrary predicate set (the true-cost
// table and the closure express "own spend" with different columns).
func ownMatch(s string, quals map[string]bool, preds []*regexp.Regexp) bool {
	return ownMatchQ(s, quals, preds, false)
}

// ownMatchQ is ownMatch that can additionally REQUIRE a qualifier: with
// requireQual set, a bare `depth = 0` is not accepted (it could belong to any
// joined table that has such a column, now or after a later schema change),
// only one qualified by an alias in quals is.
func ownMatchQ(s string, quals map[string]bool, preds []*regexp.Regexp, requireQual bool) bool {
	for _, re := range preds {
		for _, loc := range re.FindAllStringIndex(s, -1) {
			if quals != nil {
				m := trailingQualRe.FindStringSubmatch(s[:loc[0]])
				if m != nil && !quals[strings.ToLower(m[1])] {
					continue
				}
				if m == nil && requireQual {
					continue
				}
			}
			return true
		}
	}
	return false
}

var (
	orWordRe   = regexp.MustCompile(`(?i)\bOR\b`)
	andOrRe    = regexp.MustCompile(`(?i)\b(AND|OR)\b`)
	caseWordRe = regexp.MustCompile(`(?i)\bCASE\b`)
	whenRe     = regexp.MustCompile(`(?is)\bWHEN\b(.*?)\bTHEN\b`)
	elseRe     = regexp.MustCompile(`(?is)\bELSE\b(.*?)\bEND\b`)
	elseZeroRe = regexp.MustCompile(`(?i)^[\s(]*(?:0(?:\.0+)?|NULL)[\s)]*$`)
)

// blankStrings replaces the contents of quoted literals with spaces so
// keyword and paren scans cannot be fooled by text inside a string.
func blankStrings(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if b[i] == '\'' || b[i] == '"' || b[i] == '`' {
			q := b[i]
			j := i + 1
			for j < len(b) && b[j] != q {
				if b[j] == '\\' && q != '`' && j+1 < len(b) {
					b[j] = ' '
					j++
				}
				b[j] = ' '
				j++
			}
			i = j
		}
	}
	return string(b)
}

// grantingWhere returns the part of a WHERE clause that may grant anchor or
// own-spend status. It fails closed: a top-level OR grants nothing, and any
// AND-conjunct containing an OR (e.g. a parenthesised filter) is dropped, so
// only plain conjuncts like `depth = 0` or `outcome_id = '$x'` count.
func grantingWhere(where string) string {
	blank := blankStrings(where)
	depth := make([]int, len(blank)+1)
	d := 0
	for i := 0; i < len(blank); i++ {
		switch blank[i] {
		case '(':
			d++
		case ')':
			d--
		}
		depth[i+1] = d
	}
	var parts []string
	start := 0
	for _, m := range andOrRe.FindAllStringIndex(blank, -1) {
		if depth[m[0]] != 0 {
			continue
		}
		if strings.EqualFold(blank[m[0]:m[1]], "or") {
			return ""
		}
		parts = append(parts, where[start:m[0]])
		start = m[1]
	}
	parts = append(parts, where[start:])
	var keep []string
	for _, p := range parts {
		if !orWordRe.MatchString(blankStrings(p)) {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, " AND ")
}

// isOwnAgg reports whether a SUM argument is provably own-spend only: a CASE
// whose every WHEN condition is an own-spend predicate (no OR), and whose
// ELSE, if any, contributes nothing (0 or NULL). A CASE with an inclusive
// ELSE branch, a non-own WHEN, or an OR-ed condition is not own-spend.
func isOwnAgg(inner string, quals map[string]bool) bool {
	return isOwnAggP(inner, quals, ownPreds, false)
}

func isOwnAggP(inner string, quals map[string]bool, preds []*regexp.Regexp, requireQual bool) bool {
	blank := blankStrings(inner)
	if orWordRe.MatchString(blank) || !caseWordRe.MatchString(blank) {
		return false
	}
	whens := whenRe.FindAllStringSubmatch(inner, -1)
	if len(whens) == 0 {
		return false
	}
	for _, w := range whens {
		if !ownMatchQ(w[1], quals, preds, requireQual) {
			return false
		}
	}
	if es := elseRe.FindAllStringSubmatch(inner, -1); len(es) > 0 {
		for _, e := range es {
			if !elseZeroRe.MatchString(e[1]) {
				return false
			}
		}
	}
	return true
}

func startsSubquery(rest string) bool {
	rest = strings.TrimLeft(rest, " \t\r\n")
	for _, kw := range []string{"select", "with"} {
		if len(rest) > len(kw) && strings.EqualFold(rest[:len(kw)], kw) {
			c := rest[len(kw)]
			if !(c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
				return true
			}
		}
	}
	return false
}

// splitSQLScopes returns one text per SELECT scope: the top-level statement
// and every parenthesised subquery / CTE body, with each nested scope
// replaced in its parent by a " __SUB__ " placeholder. It is string-literal
// and comment aware (panel 11 contains the literal '(legacy ').
func splitSQLScopes(sql string) []string {
	var out []string
	for _, sc := range splitSQLScopeInfos(sql) {
		out = append(out, sc.text)
	}
	return out
}

// scopeInfo is one SELECT scope plus how its parent consumes it: "set" (the
// parenthesis follows IN / EXISTS), "derived" (follows FROM / JOIN / a
// comma), "cte" (follows `name AS`), "expr" (any other subquery position) or
// "root" (the top-level statement).
type scopeInfo struct{ text, kind, alias string }

var (
	cteNameRe      = regexp.MustCompile("(?is)`?([A-Za-z_]\\w*)`?\\s+AS\\s*$")
	derivedAliasRe = regexp.MustCompile("(?is)^\\s*(?:AS\\s+)?`?([A-Za-z_]\\w*)`?")
)

var prevWordRe = regexp.MustCompile(`(?is)([A-Za-z_]+|,)\s*$`)

func scopeKind(before string) string {
	m := prevWordRe.FindStringSubmatch(before)
	if m == nil {
		return "expr"
	}
	switch strings.ToUpper(m[1]) {
	case "IN", "EXISTS":
		return "set"
	case "FROM", "JOIN", ",":
		return "derived"
	case "AS":
		return "cte"
	}
	return "expr"
}

func splitSQLScopeInfos(sql string) []scopeInfo {
	type frame struct {
		buf   *strings.Builder
		sub   bool
		kind  string
		alias string // CTE name, known when the scope opens
	}
	var done []scopeInfo
	root := &strings.Builder{}
	stack := []frame{{buf: root}}
	n := len(sql)
	for i := 0; i < n; i++ {
		c := sql[i]
		cur := stack[len(stack)-1]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < n {
				if sql[j] == '\\' && c != '`' {
					j += 2
					continue
				}
				if sql[j] == c {
					if j+1 < n && sql[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			if j >= n {
				j = n - 1
			}
			cur.buf.WriteString(sql[i : j+1])
			i = j
		case c == '-' && i+1 < n && sql[i+1] == '-', c == '#':
			for i < n && sql[i] != '\n' {
				i++
			}
			cur.buf.WriteByte('\n')
		case c == '/' && i+1 < n && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				i = n
			} else {
				i += end + 3
			}
			cur.buf.WriteByte(' ')
		case c == '(':
			if startsSubquery(sql[i+1:]) {
				kind := scopeKind(blankStrings(sql[:i]))
				name := ""
				if kind == "cte" {
					if m := cteNameRe.FindStringSubmatch(blankStrings(sql[:i])); m != nil {
						name = m[1]
					}
				}
				stack = append(stack, frame{buf: &strings.Builder{}, sub: true, kind: kind, alias: name})
			} else {
				cur.buf.WriteByte('(')
				stack = append(stack, frame{buf: cur.buf})
			}
		case c == ')':
			if len(stack) == 1 {
				cur.buf.WriteByte(')')
				continue
			}
			stack = stack[:len(stack)-1]
			parent := stack[len(stack)-1]
			if cur.sub {
				alias := cur.alias
				if cur.kind == "derived" {
					if m := derivedAliasRe.FindStringSubmatch(sql[i+1:]); m != nil && !sqlKeywords[strings.ToLower(m[1])] {
						alias = m[1]
					}
				}
				done = append(done, scopeInfo{cur.buf.String(), cur.kind, alias})
				parent.buf.WriteString(" __SUB__ ")
			} else {
				parent.buf.WriteByte(')')
			}
		default:
			cur.buf.WriteByte(c)
		}
	}
	for len(stack) > 1 {
		if stack[len(stack)-1].sub {
			done = append(done, scopeInfo{stack[len(stack)-1].buf.String(), stack[len(stack)-1].kind, stack[len(stack)-1].alias})
		}
		stack = stack[:len(stack)-1]
	}
	return append(done, scopeInfo{root.String(), "root", ""})
}

// partitionsBy reports whether col is one of the items of a PARTITION BY
// list (a bare or qualified column, not a mention inside an expression).
func partitionsBy(list, col string) bool {
	for _, it := range strings.Split(list, ",") {
		if m := partitionItem.FindStringSubmatch(it); m != nil && strings.EqualFold(m[1], col) {
			return true
		}
	}
	return false
}

// topLevelItems splits a clause on commas outside parentheses and string
// literals, so GROUP BY DATE_FORMAT(x, '%Y'), y yields two items.
func topLevelItems(list string) []string {
	blank := blankStrings(list)
	var items []string
	depth, start := 0, 0
	for i := 0; i < len(blank); i++ {
		switch blank[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				items = append(items, list[start:i])
				start = i + 1
			}
		}
	}
	return append(items, list[start:])
}

var rollupRe = regexp.MustCompile(`(?i)\bROLLUP\b`)

// nonEmptyItems drops blank items left by trailing commas or empty clauses.
func nonEmptyItems(items []string) []string {
	var out []string
	for _, it := range items {
		if strings.TrimSpace(it) != "" {
			out = append(out, it)
		}
	}
	return out
}

// groupByRollsUp reports a GROUP BY ... WITH ROLLUP or ROLLUP(...): the
// super-aggregate row it adds is a cross-bucket or cross-anchor total.
func groupByRollsUp(group string) bool {
	return rollupRe.MatchString(blankStrings(group))
}

// groupsByItem reports whether one GROUP BY item is exactly the bare or
// qualified column col: a function of it, a string literal or an expression
// does not make col a bucketing dimension.
func groupsByItem(items []string, col string) bool {
	for _, it := range items {
		if m := partitionItem.FindStringSubmatch(it); m != nil && strings.EqualFold(m[1], col) {
			return true
		}
	}
	return false
}

// balancedParenEnd returns the index of the ')' closing the '(' at s[open],
// or len(s) if unbalanced. String-literal aware.
func balancedParenEnd(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			q := s[i]
			for i++; i < len(s) && s[i] != q; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(s)
}

var (
	overRe = regexp.MustCompile(`(?is)^\s*OVER\s*\(`)
	// partitionByRe captures only the PARTITION BY list: the window clause
	// continues with ORDER BY / a frame, which must not be searched for the
	// anchor (OVER (PARTITION BY c.node ORDER BY c.anchor) is NOT per anchor).
	partitionByRe = regexp.MustCompile(`(?is)\bPARTITION\s+BY\b(.*?)(?:\bORDER\s+BY\b|\bROWS\b|\bRANGE\b|\bGROUPS\b|$)`)
	partitionItem = regexp.MustCompile("(?i)^\\s*(?:`?[a-zA-Z_][a-zA-Z0-9_]*`?\\.)?`?([a-zA-Z_][a-zA-Z0-9_]*)`?\\s*$")
)

// balancedParen returns the text inside the parenthesis that opens at
// s[open] (which must be '('), string-literal aware.
func balancedParen(s string, open int) string {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			q := s[i]
			for i++; i < len(s) && s[i] != q; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i]
			}
		}
	}
	return s[open+1:]
}

// segResult is the judgement of one SELECT (no UNION inside).
type segResult struct {
	segText   string   // the SELECT text this result judged
	findings  []string // unsafe aggregates
	reads     bool     // reads the true-cost table
	raw       bool     // reads it un-aggregated and exposes cost columns, unconstrained
	outerSums []string // SUMs of cost columns in a scope that does not read the table
	// outerSumAliases is parallel to outerSums: each sum's output column.
	outerSumAliases []string
	// inclAliases holds, for each aggregate that is only exempt because the
	// panel is a decomposed table, its output column ("" if it has no alias).
	inclAliases []inclAgg
	items       []selectItem
}

type inclAgg struct{ alias, text string }

type selectItem struct{ text, name string }

var (
	aggFuncRe  = regexp.MustCompile(`(?i)\b(?:SUM|COUNT|AVG|MIN|MAX)\s*\(`)
	selectKwRe = regexp.MustCompile(`(?i)\bSELECT\b`)
	fromKwRe   = regexp.MustCompile(`(?i)\bFROM\b`)
	costWordRe = regexp.MustCompile(`(?i)\b(?:cost_usd|tokens)\b`)
	itemNameRe = regexp.MustCompile("(?is)(?:\\bAS\\s+|\\.\\s*|^\\s*)`?([a-zA-Z_][a-zA-Z0-9_]*)`?\\s*$")
)

// readsSource reports whether seg reads the named CTE or derived-table alias
// as a FROM/JOIN source.
func readsSource(seg, name string) bool {
	for _, m := range fromTableRe.FindAllStringSubmatch(seg, -1) {
		if strings.EqualFold(m[1], name) || (m[2] != "" && !sqlKeywords[strings.ToLower(m[2])] && strings.EqualFold(m[2], name)) {
			return true
		}
	}
	return false
}

// splitSelectItems returns the top-level select-list items of seg with
// their output names (AS alias, else the trailing column identifier).
func splitSelectItems(seg string) []selectItem {
	selIdx := selectKwRe.FindStringIndex(seg)
	if selIdx == nil {
		return nil
	}
	start := selIdx[1]
	end := len(seg)
	if f := fromKwRe.FindStringIndex(seg[start:]); f != nil {
		end = start + f[0]
	}
	blank := blankStrings(seg)
	var items []selectItem
	depth, itemStart := 0, start
	flush := func(i int) {
		txt := strings.TrimSpace(seg[itemStart:i])
		if txt == "" {
			return
		}
		name := ""
		if m := itemNameRe.FindStringSubmatch(txt); m != nil {
			name = m[1]
		}
		items = append(items, selectItem{text: txt, name: name})
	}
	for i := start; i < end; i++ {
		switch blank[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				flush(i)
				itemStart = i + 1
			}
		}
	}
	flush(end)
	return items
}

// lintSegment judges one SELECT (no UNION inside).
func lintSegment(seg string, pc panelCtx) (res segResult) {
	res.segText = seg
	aliases := map[string]bool{}
	quals := map[string]bool{}
	for _, m := range fromTableRe.FindAllStringSubmatch(seg, -1) {
		tbl := strings.ToLower(m[1])
		aliases[tbl] = true
		alias := strings.ToLower(m[2])
		if alias != "" && !sqlKeywords[alias] {
			aliases[alias] = true
		}
		if tbl == trueCostTable {
			res.reads = true
			quals[tbl] = true
			if alias != "" && !sqlKeywords[alias] {
				quals[alias] = true
			}
		}
	}
	res.items = splitSelectItems(seg)
	if !res.reads {
		for _, loc := range sumOpenRe.FindAllStringIndex(seg, -1) {
			if inner := balancedParen(seg, loc[1]-1); costWordRe.MatchString(inner) {
				res.outerSums = append(res.outerSums, "SUM("+strings.Join(strings.Fields(inner), " ")+")")
				res.outerSumAliases = append(res.outerSumAliases, selectItemAlias(seg, loc[0]))
			}
		}
		return res
	}

	type agg struct {
		text     string
		alias    string
		own      bool
		comp     bool
		windowed bool // SUM(...) OVER (...) whose window spans anchors
	}
	var aggs []agg
	for _, loc := range sumOpenRe.FindAllStringIndex(seg, -1) {
		inner := balancedParen(seg, loc[1]-1)
		closeIdx := balancedParenEnd(seg, loc[1]-1)
		windowed := false
		text := "SUM(" + strings.Join(strings.Fields(inner), " ") + ")"
		if m := overRe.FindStringIndex(seg[min(closeIdx+1, len(seg)):]); m != nil {
			over := balancedParen(seg, closeIdx+1+m[1]-1)
			text += " OVER (" + strings.Join(strings.Fields(over), " ") + ")"
			// A window partitioned by outcome_id is per anchor; any other
			// window (none, other partitions, running totals) spans anchors.
			// Fail closed: only a partition naming outcome_id is trusted.
			if pm := partitionByRe.FindStringSubmatch(over); pm == nil || !partitionsBy(pm[1], "outcome_id") {
				windowed = true
			}
		}
		touches := false
		for _, m := range costColRe.FindAllStringSubmatch(inner, -1) {
			if q := strings.ToLower(m[1]); q == "" || quals[q] {
				touches = true
			}
		}
		if !touches {
			continue
		}
		aggs = append(aggs, agg{
			text:     text,
			windowed: windowed,
			alias:    selectItemAlias(seg, loc[0]),
			own:      isOwnAgg(inner, quals),
			comp:     groupSplit.MatchString(inner),
		})
	}

	var where, group string
	for _, m := range whereRe.FindAllStringSubmatch(seg, -1) {
		where += " " + m[1]
	}
	for _, m := range groupByRe.FindAllStringSubmatch(seg, -1) {
		group += " " + m[1]
	}

	granting := grantingWhere(where)
	anchored := false
	for _, m := range anchorEqRe.FindAllStringSubmatch(granting, -1) {
		if lq := strings.ToLower(m[1]); lq != "" && !quals[lq] {
			continue
		}
		rhs := m[2]
		if i := strings.LastIndex(rhs, "."); strings.EqualFold(rhs[i+1:], "outcome_id") && !strings.HasPrefix(rhs, "$") && !strings.HasPrefix(rhs, "'") {
			if i < 0 || quals[strings.ToLower(strings.Trim(rhs[:i], "`"))] {
				continue // outcome_id = outcome_id (tautology), not an anchor
			}
		}
		if strings.HasPrefix(rhs, "$") || strings.HasPrefix(rhs, "'") {
			anchored = true
			continue
		}
		if rq := strings.ToLower(m[3]); rq != "" && aliases[rq] {
			continue
		}
		if rq := strings.ToLower(m[3]); rq == "" && (sqlKeywords[strings.ToLower(rhs)] || strings.EqualFold(rhs, "null")) {
			continue
		}
		anchored = true
	}
	scopeSafe := anchored || isOwnSpendQ(granting, quals)
	split := groupSplit.MatchString(group)

	if len(aggs) == 0 {
		// Un-aggregated read: harmless on its own, but an outer scope that
		// sums the cost column it exposes is the same bug (see lintTarget).
		if !scopeSafe && !(split && pc.AllowSplit) && group == "" && !aggFuncRe.MatchString(seg) {
			for _, it := range res.items {
				if costWordRe.MatchString(it.text) || strings.TrimSpace(it.text) == "*" || strings.HasSuffix(it.text, ".*") {
					res.raw = true
				}
			}
		}
		return res
	}

	hasOwn := false
	for _, a := range aggs {
		hasOwn = hasOwn || a.own
	}
	decomposed := pc.Type == "table" && hasOwn && groupOutcome.MatchString(group)

	for _, a := range aggs {
		switch {
		case a.own, scopeSafe:
			continue
		case a.windowed:
			// A window over the inclusive column sums across the grouped
			// anchors, so the decomposed-table exemption cannot apply: the
			// column would show the cross-anchor total on every row. The
			// exemption exists only because a footer can be checked; a
			// number already printed in each cell cannot be.
		case split && pc.AllowSplit:
			continue
		case decomposed:
			res.inclAliases = append(res.inclAliases, inclAgg{alias: a.alias, text: a.text})
			continue
		}
		res.findings = append(res.findings, a.text)
	}
	return res
}

// lintTarget judges every scope of one panel target together, because two
// defects only exist across scopes: an outer SUM over a CTE/subquery that
// re-exposes the table's rows, and a table footer that totals a column which
// an outer SELECT renamed (Grafana's footer names the OUTPUT field).
func lintTarget(sql string, pc panelCtx) (findings []string, reads int) {
	var segs []segResult
	var closures []closureRes
	for _, scope := range splitSQLScopeInfos(sql) {
		for _, seg := range unionRe.Split(scope.text, -1) {
			r := lintSegment(seg, pc)
			c := lintClosureSegment(seg, scope.kind, scope.alias, pc)
			if r.reads {
				reads++
			}
			if c.reads {
				reads++
			}
			findings = append(findings, r.findings...)
			findings = append(findings, c.findings...)
			r.inclAliases = append(r.inclAliases, c.inclAliases...)
			segs = append(segs, r)
			closures = append(closures, c)
		}
	}
	// A set-consumed projection may carry other columns only as bucketing
	// dimensions: the consuming scope must GROUP BY every one of them. Any
	// other extra column (a join to a table with several rows per node, a
	// timestamp, a to_id) keeps several DISTINCT rows per node and the dollars
	// join counts the node once per row.
	for _, c := range closures {
		if c.setAlias == "" || len(c.setExtra) == 0 {
			continue
		}
		for _, o := range segs {
			if len(o.outerSums) == 0 || !readsSource(o.segText, c.setAlias) {
				continue
			}
			var groupItems []string
			for _, m := range groupByRe.FindAllStringSubmatch(o.segText, -1) {
				groupItems = append(groupItems, topLevelItems(m[1])...)
			}
			if groupByRollsUp(strings.Join(groupItems, ",")) {
				findings = append(findings, "sum over set-consumed "+c.setAlias+" is grouped WITH ROLLUP: the super-aggregate row totals the buckets")
			}
			for _, name := range c.setExtra {
				if name == "" || !groupsByItem(groupItems, name) {
					shown := name
					if shown == "" {
						shown = "(unnamed column)"
					}
					findings = append(findings, "sum over set-consumed "+c.setAlias+" whose projected column "+shown+
						" is not in the consuming scope's GROUP BY: it keeps several rows per node and fans the join out")
				}
			}
		}
	}
	// Bucketed rows must not be re-aggregated by the PANEL (piechart, a stat
	// reducing with sum, a legend total, stacking, a summing footer): that
	// re-sums the buckets into a figure inflated by every multi-bucket node.
	for _, c := range closures {
		if c.setAlias == "" || len(c.setExtra) == 0 {
			continue
		}
		if pc.Reagg != "" {
			findings = append(findings, "bucketed rows of set-consumed "+c.setAlias+" are re-aggregated by the panel: "+pc.Reagg+
				"; the buckets may sum to more than the total and must be shown separately")
		}
		if pc.FooterSums {
			for _, o := range segs {
				if len(o.outerSums) == 0 || !readsSource(o.segText, c.setAlias) {
					continue
				}
				for i, alias := range o.outerSumAliases {
					if pc.FooterAllFields || alias == "" || pc.FooterFields[strings.ToLower(alias)] {
						findings = append(findings, "table footer sums the bucketed cost column "+o.outerSums[i]+" of set-consumed "+c.setAlias)
					}
				}
			}
		}
	}
	for _, c := range closures {
		if !c.raw {
			continue
		}
		for j, o := range segs {
			if closures[j].reads {
				continue
			}
			for _, sum := range o.outerSums {
				findings = append(findings, sum+" over un-aggregated rows of "+closureTable+" selected by an inner query")
			}
		}
		break
	}
	for _, r := range segs {
		if !r.raw {
			continue
		}
		for _, o := range segs {
			for _, sum := range o.outerSums {
				findings = append(findings, sum+" over un-aggregated rows of "+trueCostTable+" selected by an inner query")
			}
		}
		break
	}
	if pc.FooterSums {
		for _, r := range segs {
			for _, a := range r.inclAliases {
				names := map[string]bool{}
				if a.alias != "" {
					names[strings.ToLower(a.alias)] = true
					// propagate through every select list that mentions it
					for changed := true; changed; {
						changed = false
						for _, o := range segs {
							for _, it := range o.items {
								if it.name == "" || names[strings.ToLower(it.name)] {
									continue
								}
								for n := range names {
									if regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(n) + `\b`).MatchString(it.text) {
										names[strings.ToLower(it.name)] = true
										changed = true
										break
									}
								}
							}
						}
					}
				}
				hit := pc.FooterAllFields || a.alias == ""
				var shown []string
				for n := range names {
					shown = append(shown, n)
					hit = hit || pc.FooterFields[n]
				}
				if hit {
					sort.Strings(shown)
					col := a.alias
					if col == "" {
						col = a.text
					}
					findings = append(findings, fmt.Sprintf("footer reducer 'sum' totals column %q (%s, output names %v) down the table", col, a.text, shown))
				}
			}
		}
	}
	return findings, reads
}

// ---------------------------------------------------------------------------
// Closure rules (option B). Once the inclusive dollars table is gone, dollars
// live only in the additive outcome_cost_rollup and the inclusive view is a
// READ-TIME join through outcome_closure(anchor, node, ...). The hazard moves
// to the join: a node appears in the closure once per anchor that reaches it,
// so SUM(ocr.cost_usd) over `outcome_closure c JOIN outcome_cost_rollup ocr`
// without a single anchor counts the node once per ancestor -- the original
// defect in a new shape. A scope that sums cost columns while outcome_closure
// is one of its own FROM/JOIN sources is therefore safe only if it is
//
//   - anchored:  top-level AND-conjunct <closure alias>.anchor = <one
//     literal | $var | correlated column> (node = is NOT an anchor; neither
//     is anchor IN (...) or an OR-ed predicate);
//   - own-spend: <closure alias>.depth = 0 (the anchor's own row), or the
//     aggregate is a CASE restricted likewise;
//   - a decomposed table: table panel grouped by the closure's anchor with an
//     own-spend aggregate beside the inclusive one and a footer that does
//     not sum the inclusive column (same footer rule as above).
//
// "Set-consumed" is the fourth sanctioned shape and is not a property of the
// summing scope: the closure appears only inside IN (SELECT ...) / EXISTS
// (...), or inside a derived table / CTE that selects DISTINCT closure.node
// (or groups by it) and projects NO other closure column (anchor, depth,
// pure_dag, dag_depth, any_rework, rework_hops; per-anchor columns would keep
// several rows per node and fan the dollars join out again). The derived
// table MAY filter on those columns (WHERE c.pure_dag = 1); only projecting
// them is rejected. IN (SELECT ...) / EXISTS (...) need no further condition:
// they have set semantics, so duplicate rows produced by a fan-out join INSIDE
// the subquery are discarded by the IN/EXISTS evaluation itself. A derived
// table or CTE has no such protection: its rows are joined to the dollars as
// they are, which is why it gets the conditions below. ANY other projected
// column, from the closure or not,
// fans the join out just as easily (a to_id from outcome_relations, a
// bucket_hour from the dollars table: DISTINCT over the pair keeps one row
// per pair, not per node), so it is accepted only as a BUCKETING DIMENSION:
// the consuming scope must GROUP BY it (panels 43/44 project and group by
// miss_class / relation_kind; panels 40/41 project node alone). A nested
// closure scope that is none of these exposes raw closure rows; any scope of
// the same query that then sums cost columns is flagged.
//
// Not exemptions: GROUP BY depth/pure_dag/any_rework/rework_hops without an
// anchor, WHERE pure_dag = 1 or any_rework = 1 without an anchor (a subtree
// selector picks WHICH nodes, not how many times each is counted), anchor IN
// (...) with several values. Permitted: non-dollar aggregates over the closure alone
// (COUNT(DISTINCT node), MAX(depth)) and any query over outcome_cost_rollup
// that never touches the closure. Limits: the projection check is lexical (it
// cannot prove the outer join key is node), and the column list below must
// track the migration that creates outcome_closure.
// ---------------------------------------------------------------------------

const closureTable = "outcome_closure"

var (
	closureOwnPreds = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bdepth\s*(?:=\s*0|<\s*1|<=\s*0)\b`),
	}
	anchorColEqRe = regexp.MustCompile(`(?i)(?:\b([a-zA-Z_][a-zA-Z0-9_]*)\.)?\banchor\s*=\s*(\$\{[^}]*\}|\$[a-zA-Z_]\w*|'[^']*'|(?:([a-zA-Z_][a-zA-Z0-9_]*)\.)?[a-zA-Z_][a-zA-Z0-9_]*)`)
	// closureCols are the per-anchor columns a set-consumed projection must
	// not expose; node is the only closure column allowed through.
	closureColRe = regexp.MustCompile(`(?i)\b(anchor|depth|pure_dag|dag_depth|any_rework|rework_hops)\b`)
	distinctRe   = regexp.MustCompile(`(?is)^\s*SELECT\s+DISTINCT\b`)
	qualColRe    = regexp.MustCompile("(?i)`?([a-zA-Z_][a-zA-Z0-9_]*)`?\\.(\\*|`?[a-zA-Z_][a-zA-Z0-9_]*`?)")
)

type closureRes struct {
	// setAlias / setExtra describe a set-consumed derived table or CTE: its
	// name in the consuming scope and every projected output that is not the
	// closure node. Each must be a GROUP BY column of the consumer (see
	// lintTarget), or it keeps several rows per node and fans the join out.
	setAlias    string
	setExtra    []string
	reads       bool
	findings    []string
	raw         bool
	inclAliases []inclAgg
}

// closureProjectionOK reports whether a nested scope reading the closure is a
// legitimate set: DISTINCT (or GROUP BY node), projecting no closure column
// but node.
func closureProjectionOK(seg, group string, quals map[string]bool, items []selectItem) bool {
	if !distinctRe.MatchString(seg) {
		gb := strings.TrimSpace(strings.ReplaceAll(group, "`", ""))
		if gb == "" {
			return false
		}
		for _, g := range strings.Split(gb, ",") {
			g = strings.ToLower(strings.TrimSpace(g))
			if i := strings.LastIndex(g, "."); i >= 0 {
				if quals[g[:i]] && g[i+1:] != "node" {
					return false
				}
				continue
			}
			if g != "node" {
				return false
			}
		}
	}
	for _, it := range items {
		txt := blankStrings(it.text)
		if strings.TrimSpace(txt) == "*" {
			return false
		}
		for _, m := range qualColRe.FindAllStringSubmatch(txt, -1) {
			if quals[strings.ToLower(m[1])] && !strings.EqualFold(strings.Trim(m[2], "`"), "node") {
				return false
			}
		}
		// unqualified per-anchor column names (the closure may be the only
		// table in scope) -- strip qualified refs first so k.miss_class is fine
		bare := qualColRe.ReplaceAllString(txt, " ")
		if closureColRe.MatchString(bare) {
			return false
		}
	}
	return true
}

// setExtraOutputs lists the output names of a set projection's items other
// than the closure node itself. An item with no usable output name is
// reported as "" so the consumer check can fail closed on it.
func setExtraOutputs(items []selectItem, quals map[string]bool) []string {
	var out []string
	for _, it := range items {
		txt := strings.TrimSpace(blankStrings(it.text))
		txt = strings.TrimSpace(regexp.MustCompile(`(?i)^DISTINCT\b`).ReplaceAllString(txt, ""))
		if m := nodeItemRe.FindStringSubmatch(txt); m != nil && (m[1] == "" || quals[strings.ToLower(m[1])]) {
			continue
		}
		out = append(out, it.name)
	}
	return out
}

var nodeItemRe = regexp.MustCompile("(?i)^(?:`?([a-zA-Z_][a-zA-Z0-9_]*)`?\\.)?`?node`?(?:\\s+AS\\s+`?[a-zA-Z_][a-zA-Z0-9_]*`?)?$")

// bucketSourceAllowed lists the only sources a set-consumed projection may
// draw an extra (bucket) column from: the taxable-edge tables, whose columns
// are dimensions OF THE ADMITTING EDGE (a node reached through two taxable
// edges legitimately appears in two class buckets, which R10 licenses). A CTE
// is never an allowlisted source by name (a CTE called remediators over
// workunits would otherwise pass). A column from any other table (workunits, outcomes
// children, cost tables) is a per-node 1:n attribute: every bar would show
// the node's whole spend and the bars would sum to N times the tax.
var bucketSourceAllowed = map[string]bool{"outcome_relations": true, "relation_kinds": true}

func lintClosureSegment(seg, kind, scopeAlias string, pc panelCtx) (res closureRes) {
	if kind == "set" && pc.off("in-exists") {
		kind = "derived"
	}
	aliases := map[string]bool{}
	quals := map[string]bool{}
	var srcNames []string
	for _, m := range fromTableRe.FindAllStringSubmatch(seg, -1) {
		tbl := strings.ToLower(m[1])
		srcNames = append(srcNames, tbl)
		aliases[tbl] = true
		alias := strings.ToLower(m[2])
		if alias != "" && !sqlKeywords[alias] {
			aliases[alias] = true
		}
		if tbl == closureTable {
			res.reads = true
			quals[tbl] = true
			if alias != "" && !sqlKeywords[alias] {
				quals[alias] = true
			}
		}
	}
	if !res.reads {
		return res
	}
	// Own-spend must name the closure (alias or table name): `c.depth = 0`,
	// never a bare `depth = 0`. A bare depth could belong to any joined table
	// that has such a column, now or after a later schema change; "safe
	// because no other granted table has this column" is a property of today's
	// GRANT list, not of the query, and it rots silently.
	multiTable := true
	type agg struct {
		text, alias   string
		own, windowed bool
	}
	var aggs []agg
	for _, loc := range sumOpenRe.FindAllStringIndex(seg, -1) {
		inner := balancedParen(seg, loc[1]-1)
		if !costWordRe.MatchString(inner) {
			continue
		}
		closeIdx := balancedParenEnd(seg, loc[1]-1)
		text := "SUM(" + strings.Join(strings.Fields(inner), " ") + ")"
		windowed := false
		if m := overRe.FindStringIndex(seg[min(closeIdx+1, len(seg)):]); m != nil {
			over := balancedParen(seg, closeIdx+1+m[1]-1)
			text += " OVER (" + strings.Join(strings.Fields(over), " ") + ")"
			if pm := partitionByRe.FindStringSubmatch(over); pm == nil || !partitionsBy(pm[1], "anchor") {
				windowed = true
			}
		}
		aggs = append(aggs, agg{
			text:     text,
			alias:    selectItemAlias(seg, loc[0]),
			own:      !pc.off("own-spend") && isOwnAggP(inner, quals, closureOwnPreds, multiTable),
			windowed: windowed,
		})
	}

	var where, group string
	for _, m := range whereRe.FindAllStringSubmatch(seg, -1) {
		where += " " + m[1]
	}
	for _, m := range groupByRe.FindAllStringSubmatch(seg, -1) {
		group += " " + m[1]
	}
	granting := grantingWhere(where)
	anchored := false
	for _, m := range anchorColEqRe.FindAllStringSubmatch(granting, -1) {
		if lq := strings.ToLower(m[1]); lq != "" && !quals[lq] {
			continue
		}
		rhs := m[2]
		if strings.HasPrefix(rhs, "$") || strings.HasPrefix(rhs, "'") {
			anchored = true
			continue
		}
		if i := strings.LastIndex(rhs, "."); strings.EqualFold(rhs[i+1:], "anchor") {
			if i < 0 || quals[strings.ToLower(strings.Trim(rhs[:i], "`"))] {
				continue // anchor = anchor
			}
		}
		if rq := strings.ToLower(m[3]); rq != "" && aliases[rq] {
			continue
		}
		if rq := strings.ToLower(m[3]); rq == "" && (sqlKeywords[strings.ToLower(rhs)] || strings.EqualFold(rhs, "null")) {
			continue
		}
		anchored = true
	}
	if pc.off("anchored") {
		anchored = false
	}
	scopeSafe := anchored || (!pc.off("own-spend") && ownMatchQ(granting, quals, closureOwnPreds, multiTable))

	if len(aggs) == 0 {
		// Not summing dollars here. Harmless at the root, in IN/EXISTS, or
		// when anchored/own; a nested derived table or CTE must be a
		// DISTINCT-node set or its raw rows can be summed by an outer scope.
		if (kind == "derived" || kind == "cte") && !scopeSafe && !aggFuncRe.MatchString(seg) {
			items := splitSelectItems(seg)
			if !closureProjectionOK(seg, group, quals, items) {
				res.raw = true
			} else if extras := setExtraOutputs(items, quals); len(extras) == 0 {
				if pc.off("set-reduced-node") {
					res.raw = true
				}
				res.setAlias = scopeAlias
			} else if pc.off("set-reduced-bucket") {
				res.raw = true
			} else {
				res.setAlias = scopeAlias
				res.setExtra = extras
				for _, src := range srcNames {
					if src != closureTable && !bucketSourceAllowed[src] {
						res.findings = append(res.findings, "set-consumed projection carries column(s) "+strings.Join(extras, ", ")+
							" drawn through "+src+", which is not a taxable-edge table (outcome_relations / relation_kinds): "+
							"a per-node 1:n attribute is not a bucketing dimension, every bar would show the node's whole spend")
					}
				}
			}
		}
		return res
	}
	hasOwn := false
	for _, a := range aggs {
		hasOwn = hasOwn || a.own
	}
	groupItems := topLevelItems(group)
	groupsByAnchor := groupsByItem(groupItems, "anchor")
	rollup := groupByRollsUp(group)
	if rollup && len(aggs) > 0 && !scopeSafe {
		res.findings = append(res.findings, "GROUP BY ... ROLLUP over a join of "+closureTable+" adds a super-aggregate row that totals across anchors or buckets")
	}
	decomposed := pc.Type == "table" && hasOwn && groupsByAnchor && !rollup && pc.ReaggTransform == "" && !pc.off("decomposed-table")
	// anchor as a bucketing dimension: a per-anchor LISTING (bars, not a
	// total) is the same thing as the class bars -- a figure per anchor that
	// may sum to more than the fleet total, which rule 3 permits untotalled.
	// It is legal only when nothing re-aggregates the bars (no pie, no sum
	// calc, no legend total, no stacking, no summing footer). Without a legal
	// shape for it, the next author writes the unanchored sum instead.
	anchorBars := !pc.off("anchor-bucket") && groupsByAnchor && len(nonEmptyItems(groupItems)) == 1 && !rollup && (pc.Type == "barchart" || pc.Type == "bargauge") && pc.Reagg == ""
	for _, a := range aggs {
		switch {
		case a.own, scopeSafe:
			continue
		case a.windowed:
		case decomposed:
			res.inclAliases = append(res.inclAliases, inclAgg{alias: a.alias, text: a.text})
			continue
		case anchorBars:
			continue
		}
		res.findings = append(res.findings, a.text+" over a join of "+closureTable+" (no single-anchor predicate)")
	}
	return res
}

// panelCtx is the panel-level information the SQL judgement needs: the
// panel type and what its table footer totals (options.footer).
type panelCtx struct {
	// Disable: see lintOpts.Disable.
	Disable map[string]bool
	// Reagg, when non-empty, says why the PANEL itself re-aggregates rows
	// that the query returned as separate buckets (piechart, a stat/gauge
	// reducing with sum/total, a legend total, stacked bars).
	Reagg string
	// ReaggTransform is the transformations part of Reagg alone: the
	// decomposed table is a table, so only its transformations can total the
	// inclusive column beyond the footer.
	ReaggTransform string
	// AllowSplit restores the retired "GROUP BY source_type/depth is safe"
	// exemption. Only the 9d69810 acceptance test sets it.
	AllowSplit      bool
	Type            string
	FooterSums      bool
	FooterAllFields bool
	FooterFields    map[string]bool
}

// panelReaggregation reports how a panel re-sums rows its query returned as
// separate buckets: a correct result set re-aggregated by the consumer is the
// same defect as a cross-anchor SUM (dee6f88's footer, a stat with calcs sum).
func panelReaggregation(p dashboardPanel) string {
	if strings.EqualFold(p.Type, "piechart") {
		return "a piechart presents the buckets as a partition of a total"
	}
	for _, c := range p.Options.ReduceOptions.Calcs {
		if strings.EqualFold(c, "sum") || strings.EqualFold(c, "total") {
			return "options.reduceOptions.calcs reduces the rows with " + c
		}
	}
	for _, c := range p.Options.Legend.Calcs {
		if strings.EqualFold(c, "sum") || strings.EqualFold(c, "total") {
			return "options.legend.calcs totals the series with " + c
		}
	}
	switch strings.ToLower(p.FieldConfig.Defaults.Custom.Stacking.Mode) {
	case "normal", "percent":
		return "stacked series draw the sum of the buckets as the stack height"
	}
	var barStack string
	if json.Unmarshal(p.Options.Stacking, &barStack) == nil {
		switch strings.ToLower(barStack) {
		case "normal", "percent":
			return "stacked bars draw the sum of the buckets as the stack height"
		}
	}
	return panelTransformReagg(p)
}

func panelTransformReagg(p dashboardPanel) string {
	for _, t := range p.Transformations {
		if r := transformationReaggregates(t.ID, t.Options); r != "" {
			return r
		}
	}
	return ""
}

// transformationReaggregates names why a Grafana transformation re-aggregates
// the rows the query returned. Unknown transformation ids are not flagged.
func transformationReaggregates(id string, opts json.RawMessage) string {
	switch strings.ToLower(id) {
	case "reduce":
		return "transformation reduce collapses the rows with a reducer"
	case "groupby", "grouptonestedtable":
		var o struct {
			Fields map[string]struct {
				Operation    string   `json:"operation"`
				Aggregations []string `json:"aggregations"`
			} `json:"fields"`
		}
		if json.Unmarshal(opts, &o) != nil {
			return "transformation " + id + " has options the lint cannot read"
		}
		for _, f := range o.Fields {
			if strings.EqualFold(f.Operation, "aggregate") || len(f.Aggregations) > 0 {
				return "transformation " + id + " aggregates the rows"
			}
		}
	case "calculatefield":
		var o struct {
			Mode string `json:"mode"`
		}
		if json.Unmarshal(opts, &o) != nil {
			return "transformation calculateField has options the lint cannot read"
		}
		switch strings.ToLower(o.Mode) {
		case "reducerow", "cumulativefunctions", "windowfunctions":
			return "transformation calculateField in " + o.Mode + " mode aggregates across rows or fields"
		}
	case "groupingtomatrix":
		return "transformation groupingToMatrix pivots and sums the rows"
	case "timeseriestable":
		var o map[string]struct {
			Stat string `json:"stat"`
		}
		if json.Unmarshal(opts, &o) != nil {
			return "transformation timeSeriesTable has options the lint cannot read"
		}
		for _, v := range o {
			switch strings.ToLower(v.Stat) {
			case "", "last", "lastnotnull", "first", "firstnotnull", "min", "max":
			default:
				return "transformation timeSeriesTable reduces each series with " + v.Stat
			}
		}
	}
	return ""
}

func newPanelCtx(p dashboardPanel, o lintOpts) panelCtx {
	pc := panelCtx{Type: p.Type, AllowSplit: o.AllowSplit, Disable: o.Disable, FooterFields: map[string]bool{}}
	pc.Reagg = panelReaggregation(p)
	pc.ReaggTransform = panelTransformReagg(p)
	f := p.Options.Footer
	if !o.CheckFooter || !f.Show {
		return pc
	}
	pc.FooterSums = len(f.Reducer) == 0 // Grafana's default reducer is sum
	for _, r := range f.Reducer {
		if strings.EqualFold(r, "sum") {
			pc.FooterSums = true
		}
	}
	var names []string
	if len(f.Fields) > 0 && json.Unmarshal(f.Fields, &names) != nil {
		// "" or a bare string means every numeric field
		names = nil
	}
	if len(names) == 0 {
		pc.FooterAllFields = true
	}
	for _, n := range names {
		pc.FooterFields[strings.ToLower(n)] = true
	}
	return pc
}

var selectAliasRe = regexp.MustCompile("(?is)\\bAS\\s+[`\"]?([a-zA-Z_][a-zA-Z0-9_]*)[`\"]?\\s*$")

// selectItemAlias returns the AS alias of the top-level select-list item
// containing byte offset pos of seg, or "" if it has none (or pos is not in
// a select list).
func selectItemAlias(seg string, pos int) string {
	selIdx := regexp.MustCompile(`(?i)\bSELECT\b`).FindStringIndex(seg)
	if selIdx == nil {
		return ""
	}
	start := selIdx[1]
	fromIdx := regexp.MustCompile(`(?i)\bFROM\b`).FindStringIndex(seg[start:])
	end := len(seg)
	if fromIdx != nil {
		end = start + fromIdx[0]
	}
	if pos < start || pos >= end {
		return ""
	}
	itemStart, depth := start, 0
	for i := start; i <= end; i++ {
		if i < end {
			switch seg[i] {
			case '\'', '"', '`':
				q := seg[i]
				for i++; i < end && seg[i] != q; i++ {
					if seg[i] == '\\' {
						i++
					}
				}
				continue
			case '(':
				depth++
				continue
			case ')':
				depth--
				continue
			case ',':
				if depth != 0 {
					continue
				}
			default:
				continue
			}
		}
		if pos >= itemStart && pos < i || i == end && pos >= itemStart {
			if m := selectAliasRe.FindStringSubmatch(strings.TrimSpace(seg[itemStart:i])); m != nil {
				return m[1]
			}
			return ""
		}
		itemStart = i + 1
	}
	return ""
}

type sqlLintFinding struct {
	Panel string
	Agg   string
}

// lintDashboardSQL lints every target of every panel (recursing into rows)
// and returns the unsafe aggregates plus how many SELECT scopes read the
// true-cost table, so callers can assert the lint saw something.
func lintDashboardSQL(d dashboardJSON) (findings []sqlLintFinding, scopesRead int) {
	return lintDashboardSQLOpts(d, lintOpts{CheckFooter: true})
}

// lintOpts relaxes the strict rules for the 9d69810 reference test only.
type lintOpts struct {
	CheckFooter bool // judge options.footer
	AllowSplit  bool // honour the retired GROUP BY source_type/depth exemption
	// Disable switches named exemptions off (see knownExemptions). Only the
	// exemption-twin test uses it, to prove each positive fixture passes
	// BECAUSE of its exemption and not by accident.
	Disable map[string]bool
}

// knownExemptions is the closed list of closure-rule exemptions. Each one
// must have a positive fixture that passes only because of it and a hostile
// fixture it rejects (TestDashboardExemptionsHaveTwins); adding an exemption
// without adding both is a test failure, not a review comment.
var knownExemptions = []string{"anchored", "own-spend", "decomposed-table", "set-reduced-node", "set-reduced-bucket", "in-exists", "anchor-bucket"}

func (pc panelCtx) off(name string) bool {
	for _, k := range knownExemptions {
		if k == name {
			return pc.Disable[name]
		}
	}
	panic("unknown exemption " + name)
}

// lintDashboardSQLOpts is lintDashboardSQL with the strict rules switchable.
// Only the 9d69810 acceptance test relaxes them: the reference's SQL is the
// sanctioned shape, but its table footer sums every column including the
// inclusive total_cost, and its decomposition panel splits across anchors.
// See TestDashboardSQLLintReferenceFooterHole / ...SplitHole.
func lintDashboardSQLOpts(d dashboardJSON, o lintOpts) (findings []sqlLintFinding, scopesRead int) {
	var walk func([]dashboardPanel)
	walk = func(panels []dashboardPanel) {
		for _, p := range panels {
			for _, target := range p.Targets {
				f, reads := lintTarget(target.RawSQL, newPanelCtx(p, o))
				scopesRead += reads
				for _, a := range f {
					findings = append(findings, sqlLintFinding{Panel: p.Title, Agg: a})
				}
			}
			walk(p.Panels)
		}
	}
	walk(d.Panels)
	return findings, scopesRead
}

func crossAnchorMessage(file string, f sqlLintFinding) string {
	return fmt.Sprintf("%s: panel %q: %s sums %s across anchors. Each outcome row already includes "+
		"its descendants' and rework spend, so a dollar appears under its owner and every ancestor and "+
		"this total double counts and overstates the ledger. Constrain the SELECT to one anchor "+
		"(WHERE outcome_id = <one outcome>), to own spend (WHERE depth = 0, or source_type IN "+
		"('direct','workunit')), or in a table panel emit an own-spend "+
		"column beside the inclusive total. GROUP BY outcome_id alone does not make it safe. Contract: %s",
		file, f.Panel, f.Agg, trueCostTable, lintDocRef)
}

// TestDashboardSQLNoCrossAnchorSum lints every shipped dashboard.
func TestDashboardSQLNoCrossAnchorSum(t *testing.T) {
	dashDir := filepath.Join("..", "..", "..", "skel", "etc", "grafana", "dashboards")
	entries, err := os.ReadDir(dashDir)
	if err != nil {
		t.Fatalf("read dashboards dir: %v", err)
	}
	var scopes int
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dashDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		var d dashboardJSON
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		findings, n := lintDashboardSQL(d)
		scopes += n
		for _, f := range findings {
			t.Error(crossAnchorMessage(e.Name(), f))
		}
	}
	if scopes == 0 {
		t.Fatal("no SELECT scope reading " + trueCostTable + " or " + closureTable + " found in any dashboard -- " +
			"extraction drifted, the lint is vacuous")
	}
}

// closureScopeFloor is the minimum number of SELECT scopes over outcome_closure
// each named dashboard must yield. A global "> 0" would stay green while all
// but one closure panel became invisible to the extractor (a quoted or
// re-aliased table name, a shape fromTableRe does not recognise), so the
// dashboards known to read the closure are pinned individually. Floors are
// deliberately below today's counts (so a panel may be merged or removed
// without churn) but high enough that losing most of a dashboard's closure
// scopes fails. Add a dashboard here when it first reads the closure; raise
// a floor only on purpose.
//
// The retired outcome_true_cost_rollup rules are NOT given a floor: that
// table has nothing left to read by design. Their emptiness is asserted
// instead by TestDashboardsDoNotReadRetiredRollup (a read is a failure), and
// their rules are proven by the fixture and git-history tests, which run on
// verbatim SQL regardless of the live corpus.
var closureScopeFloor = map[string]int{
	"outcome-cost-explorer.json": 4, // reads 6 today: Outcome Summary + its rolled-into subquery, Source Breakdown, True Cost Decomposition, True Cost of Outcome, ...
	"fd-outcome-accounting.json": 3, // reads 5 today: Outcome Ledger CTEs, rework-tax set-consumed scopes
	"entity-cost-explorer.json":  1, // reads 2 today: the anchored correlated subquery in Work Cost Table
}

// countClosureScopes counts SELECT scopes (CTE bodies, subqueries, UNION
// members) that read outcome_closure via FROM/JOIN.
func countClosureScopes(d dashboardJSON) int {
	var n int
	var walk func([]dashboardPanel)
	walk = func(panels []dashboardPanel) {
		for _, p := range panels {
			for _, t := range p.Targets {
				for _, scope := range splitSQLScopes(t.RawSQL) {
					for _, seg := range unionRe.Split(scope, -1) {
						for _, m := range fromTableRe.FindAllStringSubmatch(seg, -1) {
							if strings.EqualFold(m[1], closureTable) {
								n++
								break
							}
						}
					}
				}
			}
			walk(p.Panels)
		}
	}
	walk(d.Panels)
	return n
}

// TestDashboardClosureScopesAreRead is the vacuity guard for the closure
// rules: they pass trivially if the extractor sees no closure scope, so the
// shipped dashboards must yield at least one overall and each pinned
// dashboard at least its floor.
func TestDashboardClosureScopesAreRead(t *testing.T) {
	dashDir := filepath.Join("..", "..", "..", "skel", "etc", "grafana", "dashboards")
	entries, err := os.ReadDir(dashDir)
	if err != nil {
		t.Fatalf("read dashboards dir: %v", err)
	}
	var total int
	got := map[string]int{}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dashDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var d dashboardJSON
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		got[e.Name()] = countClosureScopes(d)
		total += got[e.Name()]
	}
	if total == 0 {
		t.Fatal("the closure lint read zero " + closureTable + " scopes across all dashboards -- every closure rule is passing vacuously (extractor drifted, or the closure migration has not reached the dashboards)")
	}
	for name, floor := range closureScopeFloor {
		if got[name] < floor {
			t.Errorf("%s: closure lint read %d scope(s) over %s, want >= %d -- a panel was rewritten into a shape the extractor does not see, so its closure rules are passing vacuously", name, got[name], closureTable, floor)
		}
	}
}

func panelFor(typ, title, sql string) dashboardJSON {
	return dashboardJSON{Panels: []dashboardPanel{{
		Title: title,
		Type:  typ,
		Targets: []struct {
			RawSQL string `json:"rawSql"`
		}{{RawSQL: sql}},
	}}}
}

// panelWithFooter is panelFor with a table footer configuration, given as
// the JSON of options.footer.
func panelWithFooter(t *testing.T, title, sql, footerJSON string) dashboardJSON {
	t.Helper()
	d := panelFor("table", title, sql)
	if err := json.Unmarshal([]byte(footerJSON), &d.Panels[0].Options.Footer); err != nil {
		t.Fatalf("bad footer fixture: %v", err)
	}
	return d
}

// Verbatim from 857f95d (the regressing commit); the real files are also
// linted below when git history is available, these keep the test honest in
// shallow clones.
const (
	sqlBadOutcomeCost857 = `SELECT ROUND(SUM(cost_usd), 2) AS value
FROM outcome_true_cost_rollup tcr
WHERE tcr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
  AND (('${filter_value:raw}' = 'All' OR '${filter_value:raw}' = '\$__all' OR '${filter_value:raw}' = '') OR EXISTS (SELECT 1 FROM entity_tags ef JOIN tags tf ON tf.id = ef.tag_id WHERE ef.entity_type = 'outcome' AND ef.entity_id = tcr.outcome_id AND tf.tag_key = '${filter_key:raw}' AND tf.tag_value = '${filter_value:raw}'))`

	sqlBadCostByOutcome857 = `SELECT
  $__timeGroupAlias(tcr.bucket_hour, $agg),
  COALESCE(o.title, tcr.outcome_id) AS metric,
  ROUND(SUM(tcr.cost_usd), 4) AS value
FROM outcome_true_cost_rollup tcr
LEFT JOIN outcomes o ON o.id = tcr.outcome_id
WHERE tcr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
GROUP BY 1, tcr.outcome_id, o.title
ORDER BY 1`

	sqlBadOutcomeSummary857 = `SELECT
  COALESCE(o.title, tcr.outcome_id) AS outcome,
  COALESCE(o.status, '') AS status,
  (SELECT COUNT(*) FROM workunits w WHERE w.outcome_id = tcr.outcome_id) AS workunits,
  ROUND(SUM(tcr.cost_usd), 2) AS total_cost
FROM outcome_true_cost_rollup tcr
LEFT JOIN outcomes o ON o.id = tcr.outcome_id
WHERE tcr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
GROUP BY tcr.outcome_id, o.title, o.status
ORDER BY total_cost DESC
LIMIT 100`

	sqlBadReworkTax857 = `SELECT ROUND(SUM(cost_usd), 2) AS value
FROM outcome_true_cost_rollup
WHERE source_type = 'rework'
  AND bucket_hour BETWEEN $__timeFrom() AND $__timeTo()`

	sqlBadReworkPct857 = `SELECT ROUND(100.0 * rework.c / NULLIF(tot.c, 0), 2) AS value
FROM (
  SELECT COALESCE(SUM(cost_usd), 0) AS c
  FROM outcome_true_cost_rollup
  WHERE source_type = 'rework'
    AND bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
) rework,
(
  SELECT COALESCE(SUM(cost_usd), 0) AS c
  FROM cost_facts
  WHERE timestamp BETWEEN $__timeFrom() AND $__timeTo()
) tot`

	sqlBadLedgerCTE857 = `WITH true_cost AS (
  SELECT
    outcome_id,
    ROUND(SUM(cost_usd), 4) AS cost_usd
  FROM outcome_true_cost_rollup
  WHERE bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
  GROUP BY outcome_id
)
SELECT COALESCE(o.title, tc.outcome_id) AS outcome, tc.cost_usd
FROM true_cost tc
JOIN outcomes o ON o.id = tc.outcome_id
ORDER BY tc.cost_usd DESC
LIMIT 200`

	// Verbatim from 9d69810's since-deleted outcome-true-cost.json.
	sqlGoodTrueCostByOutcome9d = `SELECT
  tcr.outcome_id,
  COALESCE(o.title, '') AS outcome_title,
  ROUND(SUM(CASE WHEN tcr.source_type = 'direct' THEN tcr.cost_usd ELSE 0 END), 2) AS direct_cost,
  ROUND(SUM(CASE WHEN tcr.source_type = 'workunit' THEN tcr.cost_usd ELSE 0 END), 2) AS workunit_cost,
  ROUND(SUM(CASE WHEN tcr.source_type = 'child_outcome' THEN tcr.cost_usd ELSE 0 END), 2) AS child_outcome_cost,
  ROUND(SUM(CASE WHEN tcr.source_type = 'rework' AND tcr.depth = 1 THEN tcr.cost_usd ELSE 0 END), 2) AS rework_direct,
  ROUND(SUM(CASE WHEN tcr.source_type = 'rework' AND tcr.depth > 1 THEN tcr.cost_usd ELSE 0 END), 2) AS rework_transitive,
  ROUND(SUM(tcr.cost_usd), 2) AS total_cost,
  MAX(tcr.depth) AS max_depth
FROM outcome_true_cost_rollup tcr
LEFT JOIN outcomes o ON o.id = tcr.outcome_id
WHERE tcr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
GROUP BY tcr.outcome_id, o.title
ORDER BY total_cost DESC
LIMIT 200`

	sqlGoodDecomposition9d = `SELECT
  tcr.bucket_day AS time,
  tcr.source_type AS metric,
  ROUND(SUM(tcr.cost_usd), 4) AS value
FROM outcome_true_cost_rollup tcr
WHERE tcr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
GROUP BY tcr.bucket_day, tcr.source_type
ORDER BY tcr.bucket_day`

	sqlGoodSingleAnchor9d = `SELECT
  ROUND(SUM(CASE WHEN source_type IN ('direct','workunit') THEN cost_usd ELSE 0 END), 2) AS build_cost,
  ROUND(SUM(CASE WHEN source_type = 'child_outcome' THEN cost_usd ELSE 0 END), 2) AS build_cost_children,
  ROUND(SUM(CASE WHEN source_type = 'rework' AND depth = 1 THEN cost_usd ELSE 0 END), 2) AS rework_direct,
  ROUND(SUM(CASE WHEN source_type = 'rework' AND depth > 1 THEN cost_usd ELSE 0 END), 2) AS rework_transitive,
  ROUND(SUM(cost_usd), 2) AS true_cost_total,
  MAX(depth) AS max_depth
FROM outcome_true_cost_rollup
WHERE outcome_id = '$outcome_id'
  AND bucket_hour BETWEEN $__timeFrom() AND $__timeTo()`

	// entity-cost-explorer panel 11: a correct, anchor-scoped correlated
	// subquery inside a larger statement (excerpt keeps the '(legacy '
	// literal that defeats naive paren counting).
	sqlGoodPanel11 = `SELECT
    CASE WHEN cr.entity_type = 'x' THEN CONCAT('(legacy ', cr.entity_type, ') ', cr.entity_id) END AS Entity,
    CASE
        WHEN cr.entity_type = 'outcome' AND '$entity_type' = 'outcome' THEN
            (SELECT COALESCE(SUM(otcr.cost_usd), 0)
             FROM outcome_true_cost_rollup otcr
             WHERE otcr.outcome_id = cr.entity_id
               AND otcr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo())
        ELSE SUM(cr.cost_usd)
    END AS Cost_USD
FROM cost_facts cr
GROUP BY cr.entity_type, cr.entity_id`
)

func TestDashboardSQLLintFooterReducer(t *testing.T) {
	cases := []struct {
		name   string
		footer string
		wantN  int
	}{
		{"no footer shown", `{"show": false, "reducer": ["sum"], "fields": ""}`, 0},
		{"sum of own-spend column only", `{"show": true, "reducer": ["sum"], "fields": ["direct_cost"]}`, 0},
		{"sum of inclusive column", `{"show": true, "reducer": ["sum"], "fields": ["total_cost"]}`, 1},
		{"field match is case-insensitive", `{"show": true, "reducer": ["sum"], "fields": ["TOTAL_COST"]}`, 1},
		{"sum of every numeric field (fields empty string)", `{"show": true, "reducer": ["sum"], "fields": ""}`, 4},
		{"sum of every numeric field (fields absent)", `{"show": true, "reducer": ["sum"]}`, 4},
		{"no reducer set defaults to sum", `{"show": true, "fields": []}`, 4},
		{"non-summing reducer is fine", `{"show": true, "reducer": ["mean"], "fields": ""}`, 0},
		{"descendant column summed", `{"show": true, "reducer": ["sum"], "fields": ["child_outcome_cost"]}`, 1},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			d := panelWithFooter(t, c.name, sqlGoodTrueCostByOutcome9d, c.footer)
			findings, reads := lintDashboardSQL(d)
			if reads == 0 {
				t.Fatal("lint did not recognise a read of the table -- vacuous")
			}
			if len(findings) != c.wantN {
				t.Fatalf("got %d findings %v, want %d", len(findings), findings, c.wantN)
			}
		})
	}
}

// TestDashboardSQLLintFooterRename covers a footer naming the OUTPUT field of
// the outermost query while the inclusive SUM is aliased in an inner CTE.
// The single-scope fixtures above cannot tell these apart (inner alias ==
// output field), which is why this separate multi-scope case exists.
func TestDashboardSQLLintFooterRename(t *testing.T) {
	const renamed = `WITH t AS (
  SELECT outcome_id,
    SUM(CASE WHEN source_type IN ('direct','workunit') THEN cost_usd ELSE 0 END) AS own,
    SUM(cost_usd) AS incl
  FROM outcome_true_cost_rollup
  GROUP BY outcome_id
)
SELECT outcome_id AS Outcome, own AS Own, incl AS Total FROM t`
	cases := []struct {
		name, footer string
		wantN        int
	}{
		{"footer sums the renamed inclusive column", `{"show": true, "reducer": ["sum"], "fields": ["Total"]}`, 1},
		{"footer sums only the renamed own column", `{"show": true, "reducer": ["sum"], "fields": ["Own"]}`, 0},
		{"footer sums the inner alias name", `{"show": true, "reducer": ["sum"], "fields": ["incl"]}`, 1},
		{"footer sums everything", `{"show": true, "reducer": ["sum"], "fields": ""}`, 1},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			findings, reads := lintDashboardSQL(panelWithFooter(t, c.name, renamed, c.footer))
			if reads == 0 {
				t.Fatal("lint did not recognise a read of the table -- vacuous")
			}
			if len(findings) != c.wantN {
				t.Fatalf("got %d findings %v, want %d", len(findings), findings, c.wantN)
			}
		})
	}
}

// lintCase is one named SQL fixture: the panel type, the query and how many
// unsafe aggregates the lint must report. Fixtures are package-level so the
// exemption-twin test can refer to them by name.
type lintCase struct {
	name, typ, sql string
	wantN          int
}

// panelCase is a lintCase whose panel also carries options / fieldConfig JSON
// (footer, reduceOptions, legend, stacking), merged into the panel.
type panelCase struct {
	lintCase
	panelJSON string
}

var lintFixtureCases = []lintCase{
	{"857f95d Outcome Cost (SUM across anchors)", "stat", sqlBadOutcomeCost857, 1},
	{"857f95d Cost by Outcome (stacked, GROUP BY outcome_id)", "timeseries", sqlBadCostByOutcome857, 1},
	{"857f95d Outcome Summary (table, GROUP BY outcome_id, no own column)", "table", sqlBadOutcomeSummary857, 1},
	{"857f95d Rework Tax $ (source_type=rework is not own spend)", "stat", sqlBadReworkTax857, 1},
	{"857f95d Rework Tax % (inner subquery)", "stat", sqlBadReworkPct857, 1},
	{"857f95d Outcome Ledger CTE true_cost", "table", sqlBadLedgerCTE857, 1},
	{"9d69810 True Cost by Outcome (per-anchor breakdown table)", "table", sqlGoodTrueCostByOutcome9d, 0},
	{"9d69810 True Cost Decomposition: split across anchors is NOT safe", "timeseries", sqlGoodDecomposition9d, 1},
	{"split by source_type bound to one anchor is safe", "timeseries", `SELECT tcr.bucket_day AS time, tcr.source_type AS metric, ROUND(SUM(tcr.cost_usd), 4) AS value FROM outcome_true_cost_rollup tcr WHERE tcr.outcome_id = '$outcome_id' AND tcr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo() GROUP BY tcr.bucket_day, tcr.source_type`, 0},
	{"split by depth across anchors is NOT safe", "timeseries", `SELECT bucket_day AS time, depth AS metric, SUM(cost_usd) AS value FROM outcome_true_cost_rollup GROUP BY bucket_day, depth`, 1},
	{"stat of per-source_type sum across anchors is NOT safe", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup GROUP BY source_type`, 1},
	{"9d69810 True Cost of Outcome (single anchor)", "stat", sqlGoodSingleAnchor9d, 0},
	{"entity-cost-explorer panel 11 (anchor-scoped subquery)", "table", sqlGoodPanel11, 0},
	{"own spend via depth = 0", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE depth = 0 AND bucket_hour > $__timeFrom()`, 0},
	{"own spend via source_type IN", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE source_type IN ('direct', 'workunit')`, 0},
	{"own spend via NOT IN", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE source_type NOT IN ('child_outcome','rework')`, 0},
	{"UNION: unsafe member is found", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE depth = 0 UNION ALL SELECT SUM(cost_usd) FROM outcome_true_cost_rollup`, 1},
	{"child_outcome-only predicate is not own spend", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE source_type = 'child_outcome'`, 1},
	{"IN-list of anchors still sums across anchors", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE outcome_id IN (${outcome:sqlstring})`, 1},
	{"join-equality is not an anchor", "stat", `SELECT SUM(t.cost_usd) FROM outcome_true_cost_rollup t JOIN workunits w ON 1=1 WHERE t.outcome_id = w.outcome_id`, 1},
	{"ON-clause equality is not an anchor", "stat", `SELECT SUM(t.cost_usd) FROM outcome_true_cost_rollup t JOIN outcomes o ON o.id = t.outcome_id`, 1},
	{"decomposition exemption is table-only (stacked ts with own column)", "timeseries", sqlGoodTrueCostByOutcome9d, 4},
	{"OR-ed WHERE does not grant own spend", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE depth = 0 OR source_type = 'rework'`, 1},
	{"OR inside a parenthesised conjunct grants nothing", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE (depth = 0 OR source_type = 'rework') AND bucket_hour > $__timeFrom()`, 1},
	{"OR-ed anchor does not anchor", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE outcome_id = '$o' OR 1 = 1`, 1},
	{"plain own conjunct survives an unrelated OR-ed filter conjunct", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE depth = 0 AND ('$f' = 'All' OR source_type = '$f')`, 0},
	{"CASE with inclusive ELSE is not own spend", "stat", `SELECT SUM(CASE WHEN source_type = 'direct' THEN cost_usd ELSE cost_usd END) FROM outcome_true_cost_rollup`, 1},
	{"CASE with a non-own WHEN is not own spend", "stat", `SELECT SUM(CASE WHEN source_type = 'direct' THEN cost_usd WHEN source_type = 'rework' THEN cost_usd ELSE 0 END) FROM outcome_true_cost_rollup`, 1},
	{"CASE with OR-ed WHEN is not own spend", "stat", `SELECT SUM(CASE WHEN source_type = 'direct' OR source_type = 'rework' THEN cost_usd ELSE 0 END) FROM outcome_true_cost_rollup`, 1},
	{"CASE own WHEN, no ELSE", "stat", `SELECT SUM(CASE WHEN source_type IN ('direct','workunit') THEN cost_usd END) FROM outcome_true_cost_rollup`, 0},
	{"CASE own WHEN, ELSE NULL", "stat", `SELECT SUM(CASE WHEN source_type = 'direct' THEN cost_usd ELSE NULL END) FROM outcome_true_cost_rollup`, 0},
	{"CASE own WHEN, ELSE 0.0", "stat", `SELECT SUM(CASE WHEN depth = 0 THEN cost_usd ELSE 0.0 END) FROM outcome_true_cost_rollup`, 0},
	{"backtick-quoted table name is still recognised", "stat", "SELECT SUM(cost_usd) FROM `outcome_true_cost_rollup`", 1},
	{"schema-qualified table name is still recognised", "stat", "SELECT SUM(cost_usd) FROM teamster.outcome_true_cost_rollup", 1},
	{"backtick schema.table is still recognised", "stat", "SELECT SUM(t.cost_usd) FROM `teamster`.`outcome_true_cost_rollup` `t`", 1},
	{"outer SUM over a CTE re-exposing the rows", "stat", `WITH r AS (SELECT outcome_id, cost_usd FROM outcome_true_cost_rollup WHERE bucket_hour > $__timeFrom()) SELECT ROUND(SUM(cost_usd), 2) AS value FROM r`, 1},
	{"outer SUM over a derived table re-exposing the rows", "stat", `SELECT SUM(r.cost_usd) FROM (SELECT * FROM outcome_true_cost_rollup) r`, 1},
	{"outer SUM over rows anchored inside is fine", "stat", `SELECT SUM(r.cost_usd) FROM (SELECT cost_usd FROM outcome_true_cost_rollup WHERE outcome_id = '$o') r`, 0},
	{"un-aggregated read with no outer SUM is fine", "table", `SELECT outcome_id, source_type, depth, cost_usd FROM outcome_true_cost_rollup WHERE bucket_hour > $__timeFrom()`, 0},
	{"another table's depth = 0 is not own spend", "stat", `SELECT SUM(tcr.cost_usd) FROM outcome_true_cost_rollup tcr JOIN outcome_edges e ON e.child_id = tcr.outcome_id WHERE e.depth = 0`, 1},
	{"own-spend predicate qualified by the table's alias counts", "stat", `SELECT SUM(tcr.cost_usd) FROM outcome_true_cost_rollup tcr WHERE tcr.depth = 0`, 0},
	{"outcome_id = outcome_id is not an anchor", "stat", `SELECT SUM(cost_usd) FROM outcome_true_cost_rollup WHERE outcome_id = outcome_id`, 1},
	{"window grand total in a decomposed table is a cross-anchor total", "table", `SELECT outcome_id, SUM(CASE WHEN source_type IN ('direct','workunit') THEN cost_usd ELSE 0 END) AS own, SUM(cost_usd) AS incl, SUM(SUM(cost_usd)) OVER () AS grand FROM outcome_true_cost_rollup GROUP BY outcome_id`, 1},
	{"window grand total, lowercase and spacing", "table", `select outcome_id, sum(case when source_type in ('direct','workunit') then cost_usd else 0 end) as own, sum(sum(cost_usd)) over(order by outcome_id) as running from outcome_true_cost_rollup group by outcome_id`, 1},
	{"window over a partition other than outcome_id", "table", `SELECT outcome_id, SUM(CASE WHEN depth = 0 THEN cost_usd ELSE 0 END) AS own, SUM(SUM(cost_usd)) OVER (PARTITION BY bucket_day) AS d FROM outcome_true_cost_rollup GROUP BY outcome_id, bucket_day`, 1},
	{"window partitioned by outcome_id is per anchor", "table", `SELECT outcome_id, SUM(CASE WHEN depth = 0 THEN cost_usd ELSE 0 END) AS own, SUM(SUM(cost_usd)) OVER (PARTITION BY outcome_id) AS incl FROM outcome_true_cost_rollup GROUP BY outcome_id, bucket_day`, 0},
	{"plain window total without GROUP BY", "stat", `SELECT SUM(cost_usd) OVER () FROM outcome_true_cost_rollup`, 1},
	{"anchored window total is fine", "stat", `SELECT SUM(cost_usd) OVER () FROM outcome_true_cost_rollup WHERE outcome_id = '$o'`, 0},
	{"own-spend window total is fine", "stat", `SELECT SUM(CASE WHEN depth = 0 THEN cost_usd ELSE 0 END) OVER () FROM outcome_true_cost_rollup`, 0},
	// ---- set-consumed ride-along columns: a set of nodes carrying a column from another table ----
	{"RIDE-ALONG fan-out: node + another table's timestamp, no GROUP BY", "stat", `SELECT SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, ocr2.bucket_hour AS bh FROM outcome_closure c JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = c.node WHERE c.rework_hops = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node`, 2}, // not grouped AND drawn through the dollars table
	{"RIDE-ALONG fan-in: node + to_id from outcome_relations, no GROUP BY", "stat", `SELECT SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, r.to_id FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node`, 1},
	{"ride-along grouped by a DIFFERENT column is still a fan-out", "table", `SELECT s.other, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, r.to_id, k.miss_class AS other FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN relation_kinds k ON k.kind = r.kind) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY s.other`, 1},
	{"ride-along bucketing column grouped by the consumer is fine (panel 43 shape, derived table)", "table", `SELECT s.miss_class, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, k.miss_class AS miss_class FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN relation_kinds k ON k.kind = r.kind WHERE c.pure_dag = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY s.miss_class`, 0},
	{"panel 43 verbatim (CTE, ride-along grouped by tc.miss_class)", "table", sqlPanel43, 0},
	{"panel 44 verbatim (CTE, ride-along grouped by tc.relation_kind)", "table", sqlPanel44, 0},
	{"panel 43 extended with a week column, consumer not grouping by it", "table", strings.Replace(strings.Replace(sqlPanel43, "k.miss_class AS miss_class", "k.miss_class AS miss_class, r.created_at AS wk", 1), "ORDER BY cost_usd DESC", "ORDER BY cost_usd DESC", 1), 1},
	{"node alias is accepted as the node item", "stat", `SELECT SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node AS n FROM outcome_closure c WHERE c.pure_dag = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.n`, 0},
	// ---- PARTITION BY must name the anchor itself (HOLE 2) ----
	{"window PARTITION BY node (wrong column)", "table", fmt.Sprintf(sqlWindowTpl, "PARTITION BY c.node"), 1},
	{"window PARTITION BY node ORDER BY anchor (ORDER BY mention is not a partition)", "table", fmt.Sprintf(sqlWindowTpl, "PARTITION BY c.node ORDER BY c.anchor"), 1},
	{"window PARTITION BY anchor is per anchor", "table", fmt.Sprintf(sqlWindowTpl, "PARTITION BY c.anchor"), 0},
	{"window PARTITION BY anchor ORDER BY node is per anchor", "table", fmt.Sprintf(sqlWindowTpl, "PARTITION BY c.anchor ORDER BY c.node"), 0},
	{"window PARTITION BY node, anchor is per anchor", "table", fmt.Sprintf(sqlWindowTpl, "PARTITION BY c.node, c.anchor"), 0},
	{"window ORDER BY anchor only is a running cross-anchor total", "table", fmt.Sprintf(sqlWindowTpl, "ORDER BY c.anchor"), 1},
	{"window with empty OVER ()", "table", fmt.Sprintf(sqlWindowTpl, ""), 1},
	{"window PARTITION BY an expression mentioning anchor is not per anchor", "table", fmt.Sprintf(sqlWindowTpl, "PARTITION BY CONCAT(c.node, c.anchor)"), 1},
	// ---- bare depth must be qualified when several tables are in scope (HOLE 3) ----
	{"bare depth = 0 in a join is not own spend", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE depth = 0`, 1},
	{"bare depth inside a CASE in a join is not own spend", "stat", `SELECT SUM(CASE WHEN depth = 0 THEN ocr.cost_usd ELSE 0 END) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node`, 1},
	{"bare depth = 0 is rejected even with a single table in scope (fails closed)", "stat", `SELECT SUM(x.cost_usd) FROM (SELECT c.node FROM outcome_closure c WHERE depth = 0) s JOIN outcome_cost_rollup x ON x.outcome_id = s.node`, 1},
	{"one CTE, TWO consuming scopes, only one groups by the ride-along", "table", `WITH s AS (SELECT DISTINCT c.node, k.miss_class AS miss_class FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN relation_kinds k ON k.kind = r.kind WHERE c.pure_dag = 1) SELECT s.miss_class, SUM(ocr.cost_usd) AS v FROM s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY s.miss_class UNION ALL SELECT 'all', SUM(ocr2.cost_usd) FROM s JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = s.node`, 1},
	{"one CTE, two consuming scopes, both group by the ride-along", "table", `WITH s AS (SELECT DISTINCT c.node, k.miss_class AS miss_class FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN relation_kinds k ON k.kind = r.kind WHERE c.pure_dag = 1) SELECT s.miss_class, SUM(ocr.cost_usd) AS v FROM s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY s.miss_class UNION ALL SELECT s.miss_class, SUM(ocr2.cost_usd) FROM s JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = s.node GROUP BY s.miss_class`, 0},
	{"G1 hostile: GROUP BY DATE(s.bh) is a function of the ride-along, not the ride-along", "table", `SELECT s.bh, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, ocr2.bucket_hour AS bh FROM outcome_closure c JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = c.node WHERE c.rework_hops = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY DATE(s.bh)`, 2},
	{"G1 hostile: GROUP BY YEAR(s.bh)", "table", `SELECT s.bh, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, ocr2.bucket_hour AS bh FROM outcome_closure c JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = c.node WHERE c.rework_hops = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY YEAR(s.bh)`, 2},
	{"G1 hostile: GROUP BY string literal 'bh'", "table", `SELECT s.bh, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, ocr2.bucket_hour AS bh FROM outcome_closure c JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = c.node WHERE c.rework_hops = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY 'bh'`, 2},
	{"G1 positive: GROUP BY s.bh (qualified ride-along)", "table", `SELECT s.bh, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, ocr2.bucket_hour AS bh FROM outcome_closure c JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = c.node WHERE c.rework_hops = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY s.bh`, 1},
	{"G1 positive: GROUP BY with a comma-bearing function first, then s.bh", "table", `SELECT s.bh, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, ocr2.bucket_hour AS bh FROM outcome_closure c JOIN outcome_cost_rollup ocr2 ON ocr2.outcome_id = c.node WHERE c.rework_hops = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY CONCAT(s.bh, 'x'), s.bh`, 1},
	{"positional GROUP BY 1 is not recognised (fails closed)", "table", `SELECT s.miss_class, SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, k.miss_class AS miss_class FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN relation_kinds k ON k.kind = r.kind) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY 1`, 1},
	{"panel 40 verbatim (node-only CTEs)", "stat", sqlPanel40, 0},
	{"panel 41 verbatim (node-only CTEs)", "stat", sqlPanel41, 0},
	{"fan-out inside IN (SELECT ...) is discarded by set semantics", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_cost_rollup ocr WHERE ocr.outcome_id IN (SELECT c.node FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor)`, 0},
	{"qualified depth = 0 in a join is own spend", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.depth = 0`, 0},
	{"sum of another table is ignored", "stat", `SELECT SUM(cr.cost_usd) FROM cost_rollup cr`, 0},
	{"COUNT is not a dollar sum", "stat", `SELECT COUNT(DISTINCT outcome_id) FROM outcome_true_cost_rollup`, 0},
}

func TestDashboardSQLLintFixtures(t *testing.T) {
	for _, c := range lintFixtureCases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			findings, reads := lintDashboardSQL(panelFor(c.typ, c.name, c.sql))
			if reads == 0 && c.name != "sum of another table is ignored" {
				t.Fatalf("lint did not recognise a read of %s -- fixture or lint is vacuous", trueCostTable)
			}
			if len(findings) != c.wantN {
				t.Fatalf("got %d findings %v, want %d", len(findings), findings, c.wantN)
			}
		})
	}
}

// repoGitShow returns `git show spec` from this repo, or ok=false when the
// object is not in this clone (a shallow clone) or there is no clone at all (a
// source tarball); callers skip. Any other git failure is fatal, not a skip:
// under an isolated $HOME git refuses a checkout owned by another user
// ("dubious ownership") and the history tests would otherwise skip silently,
// so the checkout is marked safe for this one call.
func repoGitShow(t *testing.T, spec string) ([]byte, bool) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd := exec.Command("git", "-c", "safe.directory="+root, "-C", root, "show", spec)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, true
	}
	msg := stderr.String()
	for _, absent := range []string{"invalid object name", "does not exist", "bad revision", "unknown revision", "not a git repository"} {
		if strings.Contains(msg, absent) {
			return nil, false
		}
	}
	t.Fatalf("git show %s: %v: %s", spec, err, msg)
	return nil, false
}

// TestDashboardSQLLintGitHistory is the acceptance bar: the lint must fail
// the real dashboards at 857f95d and pass the correct 9d69810 dashboard. It
// skips when the commits are not reachable (shallow clone); the verbatim
// fixtures above keep the same property covered there.
func TestDashboardSQLLintGitHistory(t *testing.T) {
	show := func(t *testing.T, rev, file string) (dashboardJSON, bool) {
		t.Helper()
		out, ok := repoGitShow(t, rev+":skel/etc/grafana/dashboards/"+file)
		if !ok {
			return dashboardJSON{}, false
		}
		var d dashboardJSON
		if err := json.Unmarshal(out, &d); err != nil {
			t.Fatalf("parse %s:%s: %v", rev, file, err)
		}
		return d, true
	}
	titles := func(fs []sqlLintFinding) []string {
		seen := map[string]bool{}
		for _, f := range fs {
			seen[f.Panel] = true
		}
		var out []string
		for k := range seen {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}

	t.Run("857f95d outcome-cost-explorer must fail", func(t *testing.T) {
		d, ok := show(t, "857f95d", "outcome-cost-explorer.json")
		if !ok {
			t.Skip("857f95d not reachable")
		}
		got := titles(func() []sqlLintFinding { f, _ := lintDashboardSQL(d); return f }())
		want := []string{"Cost by Outcome", "Outcome Cost", "Outcome Summary"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("flagged panels %v, want %v", got, want)
		}
	})
	t.Run("857f95d fd-outcome-accounting must fail", func(t *testing.T) {
		d, ok := show(t, "857f95d", "fd-outcome-accounting.json")
		if !ok {
			t.Skip("857f95d not reachable")
		}
		f, _ := lintDashboardSQL(d)
		got := titles(f)
		for _, w := range []string{"Rework Tax ($)", "Rework Tax (%)", "Rework by Miss Class", "Rework by Relation Kind", "Outcome Ledger (sorted by cost)"} {
			found := false
			for _, g := range got {
				found = found || g == w
			}
			if !found {
				t.Errorf("panel %q not flagged at 857f95d; flagged: %v", w, got)
			}
		}
	})
	t.Run("9d69810 outcome-true-cost must pass", func(t *testing.T) {
		d, ok := show(t, "9d69810", "outcome-true-cost.json")
		if !ok {
			t.Skip("9d69810 not reachable")
		}
		// Two strict checks are OFF for this one case on purpose: the
		// reference's per-anchor SQL is the sanctioned shape this test pins,
		// but (1) its table footer sums total_cost (inclusive) down the
		// column and (2) its Decomposition panel splits by source_type across
		// all anchors. The lint is deliberately stricter than the reference.
		// TestDashboardSQLLintReferenceFooterHole and ...SplitHole assert the
		// strict checks DO flag them. Do not delete either test or the
		// switches: together they prove "SQL matches the reference" and
		// "the narrowed rules are live". 9d69810 is not a gold standard.
		f, reads := lintDashboardSQLOpts(d, lintOpts{AllowSplit: true})
		if reads < 3 {
			t.Fatalf("lint saw only %d reads of %s in the reference dashboard, want >= 3", reads, trueCostTable)
		}
		if len(f) != 0 {
			t.Fatalf("correct reference dashboard flagged: %v", f)
		}
	})
}

// TestDashboardSQLLintReferenceFooterHole records, against real history, why
// the footer check exists: the since-deleted 9d69810 reference dashboard has
// the sanctioned per-anchor SQL, yet its "True Cost by Outcome" footer sums
// total_cost (inclusive) and the component columns down the table. The
// footer check must flag it, so the check is demonstrably not vacuous.
func TestDashboardSQLLintReferenceFooterHole(t *testing.T) {
	out, ok := repoGitShow(t, "9d69810:skel/etc/grafana/dashboards/outcome-true-cost.json")
	if !ok {
		t.Skip("9d69810 not reachable")
	}
	var d dashboardJSON
	if err := json.Unmarshal(out, &d); err != nil {
		t.Fatal(err)
	}
	f, _ := lintDashboardSQL(d)
	var sawTotal bool
	for _, x := range f {
		sawTotal = sawTotal || strings.Contains(x.Agg, `"total_cost"`)
	}
	if !sawTotal {
		t.Fatalf("footer check did not flag the summed total_cost column of the 9d69810 reference table: %v", f)
	}
}

// TestDashboardSQLLintReferenceSplitHole: the 9d69810 "True Cost
// Decomposition" panel sums across ALL anchors grouped by source_type. The
// strict lint must flag it (a stacked chart's height is a cross-anchor
// total); the relaxed acceptance test above tolerates it only to pin the rest
// of the reference.
func TestDashboardSQLLintReferenceSplitHole(t *testing.T) {
	out, ok := repoGitShow(t, "9d69810:skel/etc/grafana/dashboards/outcome-true-cost.json")
	if !ok {
		t.Skip("9d69810 not reachable")
	}
	var d dashboardJSON
	if err := json.Unmarshal(out, &d); err != nil {
		t.Fatal(err)
	}
	f, _ := lintDashboardSQL(d)
	var sawDecomp bool
	for _, x := range f {
		sawDecomp = sawDecomp || x.Panel == "True Cost Decomposition"
	}
	if !sawDecomp {
		t.Fatalf("strict lint did not flag the cross-anchor split panel in the 9d69810 reference: %v", f)
	}
}

var anchorVarRe = regexp.MustCompile(`(?i)\b(?:anchor|outcome_id)\s*=\s*'?\$\{?([A-Za-z_][A-Za-z0-9_]*)`)

// anchorVariables returns the templating variables a dashboard uses as a
// single-anchor predicate value (anchor = '$x' / outcome_id = '$x').
func anchorVariables(d dashboardJSON) map[string]bool {
	vars := map[string]bool{}
	var walk func([]dashboardPanel)
	walk = func(panels []dashboardPanel) {
		for _, p := range panels {
			for _, t := range p.Targets {
				for _, m := range anchorVarRe.FindAllStringSubmatch(t.RawSQL, -1) {
					if !strings.HasPrefix(m[1], "__") {
						vars[m[1]] = true
					}
				}
			}
			walk(p.Panels)
		}
	}
	walk(d.Panels)
	return vars
}

// anchorVariableProblems lists anchor variables that are not provably
// single-valued: if "All" or multi-select is allowed, the variable expands
// to the whole fleet and the anchored query silently becomes the fleet SUM.
func anchorVariableProblems(d dashboardJSON) []string {
	defined := map[string][2]bool{}
	for _, v := range d.Templating.List {
		defined[v.Name] = [2]bool{v.IncludeAll, v.Multi}
	}
	var out []string
	for name := range anchorVariables(d) {
		flags, ok := defined[name]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("anchor variable $%s is not defined in templating.list", name))
		case flags[0]:
			out = append(out, fmt.Sprintf("anchor variable $%s has includeAll: true -- selecting All expands it to every anchor", name))
		case flags[1]:
			out = append(out, fmt.Sprintf("anchor variable $%s has multi: true -- a multi-select expands it to several anchors", name))
		}
	}
	sort.Strings(out)
	return out
}

// TestDashboardAnchorVariablesSingleValue: every templating variable used as
// an anchor predicate must be includeAll:false and multi:false.
func TestDashboardAnchorVariablesSingleValue(t *testing.T) {
	dashDir := filepath.Join("..", "..", "..", "skel", "etc", "grafana", "dashboards")
	entries, err := os.ReadDir(dashDir)
	if err != nil {
		t.Fatalf("read dashboards dir: %v", err)
	}
	var seen int
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dashDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var d dashboardJSON
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		seen += len(anchorVariables(d))
		for _, p := range anchorVariableProblems(d) {
			t.Errorf("%s: %s. Contract: %s", e.Name(), p, lintDocRef)
		}
	}
	if seen == 0 {
		t.Fatal("no anchor variable found in any dashboard -- extraction drifted, the guard is vacuous")
	}
}

func TestAnchorVariableGuardFixtures(t *testing.T) {
	mk := func(includeAll, multi bool, defined bool) dashboardJSON {
		d := panelFor("stat", "p", "SELECT 1 FROM outcome_closure c WHERE c.anchor = '$o'")
		if defined {
			d.Templating.List = append(d.Templating.List, struct {
				Name       string `json:"name"`
				IncludeAll bool   `json:"includeAll"`
				Multi      bool   `json:"multi"`
			}{"o", includeAll, multi})
		}
		return d
	}
	for _, c := range []struct {
		name string
		d    dashboardJSON
		want int
	}{
		{"single-valued variable is fine", mk(false, false, true), 0},
		{"includeAll is flagged", mk(true, false, true), 1},
		{"multi is flagged", mk(false, true, true), 1},
		{"undefined variable is flagged", mk(false, false, false), 1},
	} {
		if got := anchorVariableProblems(c.d); len(got) != c.want {
			t.Errorf("%s: got %v, want %d problems", c.name, got, c.want)
		}
	}
}

// TestDashboardsDoNotReadRetiredRollup: outcome_true_cost_rollup (and the
// archived_v3_ copy it is renamed to) is a summable inclusive table that stays
// in the schema for one release only; no dashboard may read either.
func TestDashboardsDoNotReadRetiredRollup(t *testing.T) {
	dashDir := filepath.Join("..", "..", "..", "skel", "etc", "grafana", "dashboards")
	entries, err := os.ReadDir(dashDir)
	if err != nil {
		t.Fatalf("read dashboards dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dashDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var d dashboardJSON
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for tbl, panels := range dashboardTableRefs(d) {
			if tbl == trueCostTable || tbl == "archived_v3_"+trueCostTable {
				var ps []string
				for p := range panels {
					ps = append(ps, p)
				}
				sort.Strings(ps)
				t.Errorf("%s: panel(s) %v read retired table %q; read outcome_cost_rollup through outcome_closure instead. Contract: %s", e.Name(), ps, tbl, lintDocRef)
			}
		}
	}
}

const sqlWindowTpl = `SELECT c.anchor, SUM(CASE WHEN c.depth = 0 THEN ocr.cost_usd ELSE 0 END) AS own, SUM(SUM(ocr.cost_usd)) OVER (%s) AS w FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node GROUP BY c.anchor`

// Verbatim from fd-outcome-accounting.json (panels 43 / 44): the sanctioned
// set-consumed shapes whose ride-along column is a bucketing dimension grouped
// by the consumer. They are the positive controls for the ride-along rule.
const (
	sqlPanel40 = `WITH remediators AS (
    SELECT DISTINCT r.from_id AS outcome_id
      FROM outcome_relations r
      JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
     WHERE r.from_type = 'outcome'
),
taxable_nodes AS (
    SELECT DISTINCT c.node
      FROM outcome_closure c
      JOIN remediators m ON m.outcome_id = c.anchor
     WHERE c.pure_dag = 1
),
tax AS (
    SELECT COALESCE(SUM(ocr.cost_usd), 0) AS c
      FROM outcome_cost_rollup ocr
      JOIN taxable_nodes t ON t.node = ocr.outcome_id
     WHERE ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
)
SELECT ROUND(tax.c, 2) AS value FROM tax`
	sqlPanel41 = `WITH remediators AS (
    SELECT DISTINCT r.from_id AS outcome_id
      FROM outcome_relations r
      JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
     WHERE r.from_type = 'outcome'
),
taxable_nodes AS (
    SELECT DISTINCT c.node
      FROM outcome_closure c
      JOIN remediators m ON m.outcome_id = c.anchor
     WHERE c.pure_dag = 1
),
tax AS (
    SELECT COALESCE(SUM(ocr.cost_usd), 0) AS c
      FROM outcome_cost_rollup ocr
      JOIN taxable_nodes t ON t.node = ocr.outcome_id
     WHERE ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
),
tot AS (
    SELECT COALESCE(SUM(cost_usd), 0) AS c
      FROM cost_facts
     WHERE timestamp BETWEEN $__timeFrom() AND $__timeTo()
)
SELECT ROUND(100 * tax.c / NULLIF(tot.c, 0), 3) AS value FROM tax, tot`
	sqlPanel43 = `WITH taxable_class AS (
    SELECT DISTINCT c.node, k.miss_class AS miss_class
      FROM outcome_closure c
      JOIN outcome_relations r ON r.from_type = 'outcome' AND r.from_id = c.anchor
      JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
     WHERE c.pure_dag = 1
)
SELECT tc.miss_class,
       ROUND(SUM(ocr.cost_usd), 2) AS cost_usd
FROM taxable_class tc
JOIN outcome_cost_rollup ocr ON ocr.outcome_id = tc.node
WHERE ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
GROUP BY tc.miss_class
ORDER BY cost_usd DESC`
	sqlPanel44 = `WITH taxable_class AS (
    SELECT DISTINCT c.node, k.kind AS relation_kind
      FROM outcome_closure c
      JOIN outcome_relations r ON r.from_type = 'outcome' AND r.from_id = c.anchor
      JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1
     WHERE c.pure_dag = 1
)
SELECT tc.relation_kind,
       ROUND(SUM(ocr.cost_usd), 2) AS cost_usd
FROM taxable_class tc
JOIN outcome_cost_rollup ocr ON ocr.outcome_id = tc.node
WHERE ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()
GROUP BY tc.relation_kind
ORDER BY cost_usd DESC`
)

var closureLintCases = []lintCase{
	// sanctioned shapes
	{"Q1' anchored per-anchor read", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.anchor = '$outcome_id' AND ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo()`, 0},
	{"Q2' set-consumed via IN (SELECT ...)", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_cost_rollup ocr WHERE ocr.outcome_id IN (SELECT c.node FROM outcome_closure c JOIN (SELECT DISTINCT r.from_id AS rid FROM outcome_relations r JOIN relation_kinds k ON k.kind = r.kind AND k.taxable = 1 WHERE r.from_type = 'outcome') rem ON c.anchor = rem.rid WHERE c.rework_hops = 0)`, 0},
	{"set-consumed via EXISTS", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_cost_rollup ocr WHERE EXISTS (SELECT 1 FROM outcome_closure c WHERE c.node = ocr.outcome_id AND c.any_rework = 1)`, 0},
	{"Q4' set-consumed via DISTINCT node + other-table column", "table", `SELECT s.miss_class, SUM(ocr.cost_usd) AS cost_usd FROM (SELECT DISTINCT c.node, k.miss_class FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN relation_kinds k ON k.kind = r.kind WHERE c.rework_hops = 0) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY s.miss_class`, 0},
	{"derived table filters on closure columns but projects only node", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_cost_rollup ocr JOIN (SELECT DISTINCT c.node FROM outcome_closure c WHERE c.pure_dag = 1 AND c.depth > 0) s ON s.node = ocr.outcome_id`, 0},
	{"set-consumed via CTE DISTINCT node", "stat", `WITH s AS (SELECT DISTINCT c.node FROM outcome_closure c WHERE c.rework_hops = 0) SELECT SUM(ocr.cost_usd) FROM outcome_cost_rollup ocr JOIN s ON s.node = ocr.outcome_id`, 0},
	{"set-consumed via GROUP BY node", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_cost_rollup ocr JOIN (SELECT c.node FROM outcome_closure c GROUP BY c.node) s ON s.node = ocr.outcome_id`, 0},
	{"filtering by pure_dag + depth = 0 is own spend", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.pure_dag = 1 AND c.depth = 0`, 0},
	{"closure: own spend via c.depth = 0", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.depth = 0`, 0},
	{"decomposed table grouped by anchor with own sibling", "table", `SELECT c.anchor, SUM(CASE WHEN c.depth = 0 THEN ocr.cost_usd ELSE 0 END) AS own, SUM(ocr.cost_usd) AS incl FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node GROUP BY c.anchor`, 0},
	{"non-dollar aggregate over the closure", "stat", `SELECT COUNT(DISTINCT node), MAX(depth) FROM outcome_closure`, 0},
	{"ocr alone never touches the closure", "stat", `SELECT SUM(cost_usd) FROM outcome_cost_rollup`, 0},
	// hazards
	{"unanchored closure join sums every ancestor", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node`, 1},
	{"node = is not an anchor", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.node = '$x'`, 1},
	{"anchor IN (...) is not an anchor", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.anchor IN ('a', 'b')`, 1},
	{"OR-ed anchor is not an anchor", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.anchor = '$x' OR 1 = 1`, 1},
	{"GROUP BY pure_dag without anchor is not an exemption", "timeseries", `SELECT c.pure_dag AS metric, SUM(ocr.cost_usd) AS value FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node GROUP BY c.pure_dag`, 1},
	{"WHERE any_rework = 1 without anchor is not an exemption", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.any_rework = 1`, 1},
	{"WHERE pure_dag = 1 (subtree selector) without anchor is not an exemption", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.pure_dag = 1`, 1},
	{"decomposed table grouped by a function of anchor", "table", `SELECT LEFT(c.anchor, 1) AS a, SUM(CASE WHEN c.depth = 0 THEN ocr.cost_usd ELSE 0 END) AS own, SUM(ocr.cost_usd) AS incl FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node GROUP BY LEFT(c.anchor, 1)`, 1},
	{"GROUP BY anchor on a stacked timeseries", "timeseries", `SELECT c.anchor AS metric, SUM(ocr.cost_usd) AS value FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node GROUP BY c.anchor`, 1},
	{"closure: another table's depth = 0 is not own spend", "stat", `SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node JOIN other o ON o.id = c.node WHERE o.depth = 0`, 1},
	{"window grand total over the closure join", "table", `SELECT c.anchor, SUM(CASE WHEN c.depth = 0 THEN ocr.cost_usd ELSE 0 END) AS own, SUM(SUM(ocr.cost_usd)) OVER () AS grand FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node GROUP BY c.anchor`, 1},
	{"derived table projecting anchor and node, summed outside", "stat", `SELECT SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.anchor, c.node FROM outcome_closure c) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node`, 1},
	{"derived table DISTINCT node, depth keeps several rows per node", "stat", `SELECT SUM(ocr.cost_usd) FROM (SELECT DISTINCT c.node, c.depth FROM outcome_closure c) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node`, 1},
	{"derived table non-DISTINCT projection of node", "stat", `SELECT SUM(ocr.cost_usd) FROM (SELECT c.node FROM outcome_closure c) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node`, 1},
	{"CTE re-exposing raw closure rows, summed outside", "stat", `WITH s AS (SELECT * FROM outcome_closure) SELECT SUM(ocr.cost_usd) FROM outcome_cost_rollup ocr JOIN s ON s.node = ocr.outcome_id`, 1},
	{"unqualified per-anchor column in a set projection", "stat", `SELECT SUM(ocr.cost_usd) FROM (SELECT DISTINCT node, pure_dag FROM outcome_closure) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node`, 1},
	{"PROVENANCE: bucket column drawn through workunits (1:n per node), even though grouped", "table", `SELECT s.wu, SUM(ocr.cost_usd) AS cost_usd FROM (SELECT DISTINCT c.node, w.id AS wu FROM outcome_closure c JOIN workunits w ON w.outcome_id = c.node WHERE c.pure_dag = 1) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY s.wu`, 1},
	{"closure join inside IN (SELECT SUM ...) is still an unanchored cross-anchor sum", "stat", `SELECT 1 FROM outcome_cost_rollup o2 WHERE o2.cost_usd IN (SELECT SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node)`, 1},
	{"re-aliased group key is not recognised (fails closed)", "table", `SELECT s.miss_class AS mc, SUM(ocr.cost_usd) AS cost_usd FROM (SELECT DISTINCT c.node, k.miss_class AS miss_class FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN relation_kinds k ON k.kind = r.kind) s JOIN outcome_cost_rollup ocr ON ocr.outcome_id = s.node GROUP BY mc`, 1},
	{"anchored query with positional GROUP BY passes via the anchored exemption (panel 13, outcome-cost-explorer, is the live instance)", "timeseries", `SELECT ocr.bucket_day AS time, ocr.source_type AS metric, SUM(ocr.cost_usd) AS value FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.anchor = '$outcome_id' AND ocr.bucket_hour BETWEEN $__timeFrom() AND $__timeTo() GROUP BY 1, 2`, 0},
	{"consuming scope grouped by the dollars table's own bucket_day with a node-only set is legal (fleet rework-tax time series)", "timeseries", `SELECT ocr.bucket_day AS time, SUM(ocr.cost_usd) AS value FROM outcome_cost_rollup ocr JOIN (SELECT DISTINCT c.node FROM outcome_closure c WHERE c.pure_dag = 1) s ON s.node = ocr.outcome_id GROUP BY ocr.bucket_day`, 0},
	{"backticked closure name is recognised", "stat", "SELECT SUM(ocr.cost_usd) FROM `outcome_closure` c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node", 1},
}

func TestDashboardSQLLintClosure(t *testing.T) {
	for _, c := range closureLintCases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			findings, reads := lintDashboardSQL(panelFor(c.typ, c.name, c.sql))
			if reads == 0 && strings.Contains(c.sql, "outcome_closure") {
				t.Fatal("lint did not recognise a read of the closure -- vacuous")
			}
			if len(findings) != c.wantN {
				t.Fatalf("got %d findings %v, want %d", len(findings), findings, c.wantN)
			}
		})
	}
}

// TestDashboardSQLLintComments: SQL comments (/* */, --, #) are stripped
// before judging, so a guard comment neither hides a hazard nor can a
// comment mentioning an anchor predicate anchor the scope.
func TestDashboardSQLLintComments(t *testing.T) {
	sql := "SELECT /* GUARD: outcome_id var must stay single-valued */ SUM(ocr.cost_usd) -- trailing\nFROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node\nWHERE c.anchor = '$outcome_id' # note"
	f, reads := lintDashboardSQL(panelFor("stat", "p", sql))
	if reads == 0 || len(f) != 0 {
		t.Fatalf("anchored query with comments: reads=%d findings=%v", reads, f)
	}
	f, _ = lintDashboardSQL(panelFor("stat", "p", "SELECT /* anchor = '$x' */ SUM(ocr.cost_usd) FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node"))
	if len(f) != 1 {
		t.Fatalf("a comment containing an anchor predicate must not anchor the scope: %v", f)
	}
}

const sqlAnchorFnBars = `SELECT LEFT(c.anchor, 1) AS remediator, SUM(ocr.cost_usd) AS cost_usd FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.pure_dag = 1 GROUP BY LEFT(c.anchor, 1)`

const sqlAnchorBarsHour = `SELECT c.anchor AS remediator, ocr.bucket_hour AS h, SUM(ocr.cost_usd) AS cost_usd FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.pure_dag = 1 GROUP BY c.anchor, ocr.bucket_hour`

const sqlAnchorBarsFanout = `SELECT c.anchor AS remediator, r.to_id, SUM(ocr.cost_usd) AS cost_usd FROM outcome_closure c JOIN outcome_relations r ON r.from_id = c.anchor JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.pure_dag = 1 GROUP BY c.anchor, r.to_id`

const sqlDecomposed = `SELECT c.anchor, SUM(CASE WHEN c.depth = 0 THEN ocr.cost_usd ELSE 0 END) AS own, SUM(ocr.cost_usd) AS incl FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node GROUP BY c.anchor`

const sqlAnchorBars = `SELECT c.anchor AS remediator, SUM(ocr.cost_usd) AS cost_usd FROM outcome_closure c JOIN outcome_cost_rollup ocr ON ocr.outcome_id = c.node WHERE c.pure_dag = 1 GROUP BY c.anchor`

// panelLintCases are fixtures whose verdict depends on panel-level JSON
// (type, options.reduceOptions, options.legend, options.footer, stacking):
// the same correct result set, drawn safely or re-aggregated by the panel.
var panelLintCases = []panelCase{
	// ---- bucketed rows must not be re-aggregated by the panel ----
	{lintCase{"panel 43 SQL as a stat with calcs [sum] re-sums the buckets", "stat", sqlPanel43, 1}, `{"options":{"reduceOptions":{"calcs":["sum"]}}}`},
	{lintCase{"panel 43 SQL as a piechart presents buckets as a partition", "piechart", sqlPanel43, 1}, `{}`},
	{lintCase{"panel 43 SQL as a barchart with a legend total", "barchart", sqlPanel43, 1}, `{"options":{"legend":{"calcs":["sum"]}}}`},
	{lintCase{"panel 43 SQL as stacked bars", "barchart", sqlPanel43, 1}, `{"fieldConfig":{"defaults":{"custom":{"stacking":{"mode":"normal"}}}}}`},
	{lintCase{"panel 43 SQL as a table whose footer sums every column", "table", sqlPanel43, 1}, `{"options":{"footer":{"show":true,"reducer":["sum"],"fields":""}}}`},
	{lintCase{"panel 43 SQL as a table whose footer sums only the label field", "table", sqlPanel43, 0}, `{"options":{"footer":{"show":true,"reducer":["sum"],"fields":["miss_class"]}}}`},
	{lintCase{"panel 43 SQL as a plain barchart without totals (how it must ship)", "barchart", sqlPanel43, 0}, `{"options":{"legend":{"calcs":[]}}}`},
	{lintCase{"panel 43 SQL as a stat with the default calc", "stat", sqlPanel43, 0}, `{"options":{"reduceOptions":{"calcs":["lastNotNull"]}}}`},
	{lintCase{"panel 43 SQL with a reduce transformation re-sums the buckets", "barchart", sqlPanel43, 1}, `{"transformations":[{"id":"reduce","options":{"reducers":["sum"]}}]}`},
	{lintCase{"panel 43 SQL as barchart stacked via options.stacking", "barchart", sqlPanel43, 1}, `{"options":{"stacking":"normal"}}`},
	{lintCase{"panel 40 (node-only set, single row) as a stat with calcs [sum] is harmless", "stat", sqlPanel40, 0}, `{"options":{"reduceOptions":{"calcs":["sum"]}}}`},
	// ---- anchor as a bucketing dimension (named exemption anchor-bucket) ----
	{lintCase{"per-anchor rework listing as an un-totalled barchart", "barchart", sqlAnchorBars, 0}, `{"options":{"legend":{"calcs":[]}}}`},
	{lintCase{"per-anchor listing as a piechart", "piechart", sqlAnchorBars, 1}, `{}`},
	{lintCase{"per-anchor listing as stacked bars", "barchart", sqlAnchorBars, 1}, `{"fieldConfig":{"defaults":{"custom":{"stacking":{"mode":"normal"}}}}}`},
	{lintCase{"per-anchor listing with a legend total", "barchart", sqlAnchorBars, 1}, `{"options":{"legend":{"calcs":["sum"]}}}`},
	{lintCase{"per-anchor listing as a timeseries", "timeseries", sqlAnchorBars, 1}, `{}`},
	{lintCase{"per-anchor listing as a stat", "stat", sqlAnchorBars, 1}, `{}`},
	{lintCase{"per-anchor listing grouped by a function of anchor", "barchart", sqlAnchorFnBars, 1}, `{"options":{"legend":{"calcs":[]}}}`},
	{lintCase{"per-anchor listing with a reduce transformation", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"reduce","options":{"reducers":["sum"]}}]}`},
	{lintCase{"per-anchor listing with a groupBy aggregate transformation", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"groupBy","options":{"fields":{"cost_usd":{"operation":"aggregate","aggregations":["sum"]}}}}]}`},
	{lintCase{"per-anchor listing with a calculateField reduceRow transformation", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"calculateField","options":{"mode":"reduceRow","reduce":{"reducer":"sum"}}}]}`},
	{lintCase{"per-anchor listing stacked via options.stacking (barchart path)", "barchart", sqlAnchorBars, 1}, `{"options":{"stacking":"normal"}}`},
	{lintCase{"per-anchor listing with options.stacking none", "barchart", sqlAnchorBars, 0}, `{"options":{"stacking":"none"}}`},
	{lintCase{"per-anchor listing with a groupingToMatrix transformation", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"groupingToMatrix","options":{}}]}`},
	{lintCase{"per-anchor listing with a cumulative calculateField transformation", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"calculateField","options":{"mode":"cumulativeFunctions","cumulative":{"field":"cost_usd","reducer":"sum"}}}]}`},
	{lintCase{"per-anchor listing with a groupToNestedTable aggregate transformation", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"groupToNestedTable","options":{"fields":{"cost_usd":{"operation":"aggregate","aggregations":["sum"]}}}}]}`},
	{lintCase{"per-anchor listing with a timeSeriesTable sum transformation", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"timeSeriesTable","options":{"A":{"stat":"sum"}}}]}`},
	{lintCase{"per-anchor listing with a transformation whose options are unreadable", "barchart", sqlAnchorBars, 1}, `{"transformations":[{"id":"groupBy","options":"oops"}]}`},
	{lintCase{"per-anchor listing with WITH ROLLUP", "barchart", sqlAnchorBars + ` WITH ROLLUP`, 2}, `{}`},
	{lintCase{"per-anchor listing with an extra key bucket_hour", "barchart", sqlAnchorBarsHour, 1}, `{}`},
	{lintCase{"per-anchor listing with an extra key over a relation fan-out join", "barchart", sqlAnchorBarsFanout, 1}, `{}`},
	{lintCase{"decomposed table with a reduce transformation", "table", sqlDecomposed, 1}, `{"transformations":[{"id":"reduce","options":{"reducers":["sum"]}}]}`},
	{lintCase{"decomposed table with a non-aggregating transformation", "table", sqlDecomposed, 0}, `{"transformations":[{"id":"organize","options":{}}]}`},
	{lintCase{"decomposed table grouped WITH ROLLUP", "table", sqlDecomposed + ` WITH ROLLUP`, 2}, `{}`},
	{lintCase{"panel 43 SQL grouped WITH ROLLUP", "barchart", strings.Replace(sqlPanel43, "GROUP BY tc.miss_class", "GROUP BY tc.miss_class WITH ROLLUP", 1), 2}, `{}`},
	{lintCase{"per-anchor listing with a non-aggregating transformation", "barchart", sqlAnchorBars, 0}, `{"transformations":[{"id":"organize","options":{}}]}`},
}

func panelCaseDashboard(t *testing.T, c panelCase) dashboardJSON {
	t.Helper()
	d := panelFor(c.typ, c.name, c.sql)
	if c.panelJSON != "" {
		if err := json.Unmarshal([]byte(c.panelJSON), &d.Panels[0]); err != nil {
			t.Fatalf("%s: bad panelJSON: %v", c.name, err)
		}
	}
	return d
}

func TestDashboardSQLLintPanelOptions(t *testing.T) {
	for _, c := range panelLintCases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			findings, reads := lintDashboardSQL(panelCaseDashboard(t, c))
			if reads == 0 {
				t.Fatal("lint did not recognise a read of the closure -- vacuous")
			}
			if len(findings) != c.wantN {
				t.Fatalf("got %d findings %v, want %d", len(findings), findings, c.wantN)
			}
		})
	}
}

// exemptionTwins pairs every closure-rule exemption with fixtures by name: at
// least one POSITIVE that passes and passes ONLY because of that exemption,
// and at least one HOSTILE that the exemption must not admit.
var exemptionTwins = map[string]struct{ positives, hostiles []string }{
	"anchored": {
		[]string{"Q1' anchored per-anchor read"},
		[]string{"node = is not an anchor", "anchor IN (...) is not an anchor", "OR-ed anchor is not an anchor"},
	},
	"own-spend": {
		[]string{"filtering by pure_dag + depth = 0 is own spend"},
		[]string{"bare depth = 0 in a join is not own spend", "closure: another table's depth = 0 is not own spend"},
	},
	"decomposed-table": {
		[]string{"decomposed table grouped by anchor with own sibling"},
		[]string{"GROUP BY anchor on a stacked timeseries", "window grand total over the closure join", "decomposed table grouped by a function of anchor", "decomposed table with a reduce transformation", "decomposed table grouped WITH ROLLUP"},
	},
	"set-reduced-node": {
		[]string{"set-consumed via CTE DISTINCT node", "panel 40 verbatim (node-only CTEs)"},
		[]string{"derived table non-DISTINCT projection of node", "derived table DISTINCT node, depth keeps several rows per node"},
	},
	"set-reduced-bucket": {
		[]string{"panel 43 verbatim (CTE, ride-along grouped by tc.miss_class)", "panel 44 verbatim (CTE, ride-along grouped by tc.relation_kind)"},
		[]string{"RIDE-ALONG fan-in: node + to_id from outcome_relations, no GROUP BY", "PROVENANCE: bucket column drawn through workunits (1:n per node), even though grouped", "panel 43 SQL with a reduce transformation re-sums the buckets", "panel 43 SQL as barchart stacked via options.stacking", "panel 43 SQL grouped WITH ROLLUP"},
	},
	"in-exists": {
		[]string{"Q2' set-consumed via IN (SELECT ...)", "set-consumed via EXISTS"},
		[]string{"closure join inside IN (SELECT SUM ...) is still an unanchored cross-anchor sum"},
	},
	"anchor-bucket": {
		[]string{"per-anchor rework listing as an un-totalled barchart"},
		[]string{"per-anchor listing as a piechart", "per-anchor listing as stacked bars", "per-anchor listing with a legend total", "per-anchor listing as a timeseries", "per-anchor listing as a stat", "per-anchor listing grouped by a function of anchor", "per-anchor listing stacked via options.stacking (barchart path)", "per-anchor listing with a groupingToMatrix transformation", "per-anchor listing with a cumulative calculateField transformation", "per-anchor listing with a groupToNestedTable aggregate transformation", "per-anchor listing with a timeSeriesTable sum transformation", "per-anchor listing with a transformation whose options are unreadable", "per-anchor listing with WITH ROLLUP", "per-anchor listing with an extra key bucket_hour", "per-anchor listing with an extra key over a relation fan-out join", "per-anchor listing with a reduce transformation", "per-anchor listing with a groupBy aggregate transformation", "per-anchor listing with a calculateField reduceRow transformation"},
	},
}

// TestDashboardExemptionsHaveTwins makes the discipline mechanical: no
// exemption exists without a hostile fixture it rejects, and every positive
// fixture is proven to depend on its exemption by switching the exemption
// off and requiring the finding to appear. A sentence asking authors to
// write hostile fixtures has not held in this outcome; this test does.
func TestDashboardExemptionsHaveTwins(t *testing.T) {
	byName := map[string]panelCase{}
	add := func(cs ...panelCase) {
		for _, c := range cs {
			if _, dup := byName[c.name]; dup {
				t.Fatalf("duplicate fixture name %q -- twins are referenced by name", c.name)
			}
			byName[c.name] = c
		}
	}
	for _, c := range lintFixtureCases {
		add(panelCase{lintCase: c})
	}
	for _, c := range closureLintCases {
		add(panelCase{lintCase: c})
	}
	add(panelLintCases...)

	for _, e := range knownExemptions {
		tw, ok := exemptionTwins[e]
		if !ok {
			t.Errorf("exemption %q has no entry in exemptionTwins", e)
			continue
		}
		if len(tw.positives) == 0 || len(tw.hostiles) == 0 {
			t.Errorf("exemption %q needs at least one positive and one hostile fixture (has %d/%d)", e, len(tw.positives), len(tw.hostiles))
		}
	}
	for e := range exemptionTwins {
		known := false
		for _, k := range knownExemptions {
			known = known || k == e
		}
		if !known {
			t.Errorf("exemptionTwins names %q, which is not in knownExemptions", e)
		}
	}
	for e, tw := range exemptionTwins {
		for _, name := range tw.positives {
			c, ok := byName[name]
			if !ok {
				t.Errorf("%s: positive fixture %q does not exist", e, name)
				continue
			}
			on, _ := lintDashboardSQLOpts(panelCaseDashboard(t, c), lintOpts{CheckFooter: true})
			if len(on) != 0 {
				t.Errorf("%s: positive %q must pass with the exemption on, got %v", e, name, on)
			}
			off, _ := lintDashboardSQLOpts(panelCaseDashboard(t, c), lintOpts{CheckFooter: true, Disable: map[string]bool{e: true}})
			if len(off) == 0 {
				t.Errorf("%s: positive %q still passes with the exemption DISABLED -- it does not depend on it (another exemption covers it, or the fixture is vacuous)", e, name)
			}
		}
		for _, name := range tw.hostiles {
			c, ok := byName[name]
			if !ok {
				t.Errorf("%s: hostile fixture %q does not exist", e, name)
				continue
			}
			on, _ := lintDashboardSQLOpts(panelCaseDashboard(t, c), lintOpts{CheckFooter: true})
			if len(on) == 0 {
				t.Errorf("%s: hostile %q is ADMITTED by the lint", e, name)
			}
		}
	}
}
