package optimizer

// C-07 / P3-06 — `standard_qp_callback` + the completed `has_useful_pathkeys`
// (querypathkeys.go).
//
// Three groups, in decreasing distance from the plan:
//
//   - the PRECEDENCE rule on its own, which is the half of upstream most
//     likely to be mis-remembered ("ORDER BY wins" is wrong three times over);
//   - the DERIVATION against real parsed statements, where every
//     goopg-specific decline lives;
//   - the DECISION `hasUsefulPathkeys` gates, including the one this item
//     deliberately does NOT flip. That last test is a red-then-green marker
//     for C-11/C-12: it pins today's decline and names what has to exist
//     before it may become an offer.

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// qpkKeys renders a pathkey list as `name/ASC|DESC/NF|NL` triples, which is
// the whole of what a PathKey claims and therefore the whole of what these
// tests compare.
func qpkKeys(keys []PathKey) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		name := "?"
		if col, ok := k.Expr.(*ColumnRef); ok {
			name = col.Name
		}
		dir := "DESC"
		if k.SortAsc {
			dir = "ASC"
		}
		nulls := "NL"
		if k.NullsFirst {
			nulls = "NF"
		}
		out = append(out, name+"/"+dir+"/"+nulls)
	}
	return out
}

func qpkEqual(got []PathKey, want []string) bool {
	g := qpkKeys(got)
	if len(g) != len(want) {
		return false
	}
	for i := range g {
		if g[i] != want[i] {
			return false
		}
	}
	return true
}

// qpkCtx is the FROM-level resolve context `planSelect` hands the derivation:
// one relation `t` with columns a, b, c at binding offsets 0..2.
func qpkCtx(t *testing.T) *resolveContext {
	t.Helper()
	cols := []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		{Name: "b", Type: catalog.Type{Name: "int4"}, Ordinal: 1},
		{Name: "c", Type: catalog.Type{Name: "int4"}, Ordinal: 2},
	}
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "t"}, cols)
	if err != nil {
		t.Fatal(err)
	}
	schema := tableSchemaWithSource(tbl, 0)
	bindings := []rangeBinding{{table: tbl, alias: "t", offset: 0, sourceIdx: 0}}
	ctx := newResolveContext(bindings, schema, DefaultPlannerSettings())
	ctx.cat = c
	return ctx
}

func qpkParse(t *testing.T, sql string) *parser.SelectStmt {
	t.Helper()
	stmts, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	if len(stmts) != 1 {
		t.Fatalf("parse %q: %d statements, want 1", sql, len(stmts))
	}
	sel, ok := stmts[0].(*parser.SelectStmt)
	if !ok {
		t.Fatalf("parse %q: %T, want *parser.SelectStmt", sql, stmts[0])
	}
	return sel
}

// TestChooseQueryPathkeysPrecedence pins the tail of `standard_qp_callback`
// (planner.c:3600) exactly, including the two steps that are counter-intuitive:
// GROUP BY beats a LONGER ORDER BY (upstream refuses to trade an exploitable
// grouping order for a more rigorous output order), and DISTINCT beats ORDER BY
// only when STRICTLY longer — an equal-length DISTINCT loses, because ORDER BY
// then carries the directions the query actually asked for.
func TestChooseQueryPathkeysPrecedence(t *testing.T) {
	k := func(names ...string) []PathKey {
		out := make([]PathKey, len(names))
		for i, n := range names {
			out[i] = PathKey{Expr: &ColumnRef{Name: n}, SortAsc: true}
		}
		return out
	}
	cases := []struct {
		name string
		sets queryPathkeySets
		want []string
	}{
		{"nothing at all", queryPathkeySets{}, nil},
		{"group beats everything", queryPathkeySets{
			group: k("a"), window: k("b"), distinct: k("c", "d"), sort: k("e"), setop: k("f"),
		}, []string{"a/ASC/NL"}},
		{"window beats distinct and sort", queryPathkeySets{
			window: k("b"), distinct: k("c", "d"), sort: k("e"), setop: k("f"),
		}, []string{"b/ASC/NL"}},
		{"strictly longer distinct beats sort", queryPathkeySets{
			distinct: k("c", "d"), sort: k("e"),
		}, []string{"c/ASC/NL", "d/ASC/NL"}},
		{"equal-length distinct loses to sort", queryPathkeySets{
			distinct: k("c"), sort: k("e"),
		}, []string{"e/ASC/NL"}},
		{"shorter distinct loses to sort", queryPathkeySets{
			distinct: k("c"), sort: k("e", "f"),
		}, []string{"e/ASC/NL", "f/ASC/NL"}},
		{"sort beats setop", queryPathkeySets{
			sort: k("e"), setop: k("f"),
		}, []string{"e/ASC/NL"}},
		{"setop is the last resort", queryPathkeySets{
			setop: k("f"),
		}, []string{"f/ASC/NL"}},
		{"distinct alone wins over an absent sort", queryPathkeySets{
			distinct: k("c"), setop: k("f"),
		}, []string{"c/ASC/NL"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := chooseQueryPathkeys(tc.sets); !qpkEqual(got, tc.want) {
				t.Fatalf("query_pathkeys = %v; want %v", qpkKeys(got), tc.want)
			}
		})
	}
}

// TestDeriveQueryPathkeys walks the derivation against real statements. Each
// case names the upstream rule it stands for.
func TestDeriveQueryPathkeys(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want []string
	}{
		{
			// make_pathkeys_for_sortclauses over parse->sortClause; ASC
			// defaults to NULLS LAST and DESC to NULLS FIRST.
			name: "plain ORDER BY",
			sql:  "SELECT a, b FROM t ORDER BY a, b DESC",
			want: []string{"a/ASC/NL", "b/DESC/NF"},
		},
		{
			// An explicit NULLS placement overrides the direction default.
			name: "ORDER BY with explicit nulls placement",
			sql:  "SELECT a FROM t ORDER BY a DESC NULLS LAST",
			want: []string{"a/DESC/NL"},
		},
		{
			// GROUP BY wins over ORDER BY even though ORDER BY is longer.
			name: "GROUP BY beats a longer ORDER BY",
			sql:  "SELECT a, count(*) FROM t GROUP BY a ORDER BY count(*), a",
			want: []string{"a/ASC/NL"},
		},
		{
			// transformGroupClause reuses the matching sortClause entry, so
			// the grouping order inherits ORDER BY's DESC rather than the
			// default ASC of a bare grouping item.
			name: "GROUP BY inherits the ORDER BY direction",
			sql:  "SELECT a FROM t GROUP BY a ORDER BY a DESC",
			want: []string{"a/DESC/NF"},
		},
		{
			// ...and its ORDER. `GROUP BY a, b ORDER BY b` groups by (b, a).
			name: "GROUP BY takes the ORDER BY prefix order",
			sql:  "SELECT a, b FROM t GROUP BY a, b ORDER BY b",
			want: []string{"b/ASC/NL", "a/ASC/NL"},
		},
		{
			// The shared prefix ends at the first ORDER BY item that is not a
			// grouping item. The prefix scan stops at count(*), so the written order stands,
			// but b still copies ORDER BY's direction: transformGroupClauseExpr
			// gives any GROUP BY item ORDER BY names its SortGroupClause,
			// prefix or not (M0145-0008d; PG 18.3 verified on this shape).
			name: "GROUP BY prefix reuse stops at a non-grouping sort item",
			sql:  "SELECT a, b, count(*) FROM t GROUP BY a, b ORDER BY count(*), b DESC",
			want: []string{"a/ASC/NL", "b/DESC/NF"},
		},
		{
			// A pathkey list is a PREFIX contract: an unexpressible key
			// truncates it rather than letting a later key move up.
			name: "ORDER BY truncates at the first unexpressible key",
			sql:  "SELECT a, b, count(*) FROM t GROUP BY a, b ORDER BY a, count(*), b",
			want: []string{"a/ASC/NL", "b/ASC/NL"},
		},
		{
			name: "ORDER BY on an aggregate alone yields nothing",
			sql:  "SELECT count(*) FROM t ORDER BY count(*)",
			want: nil,
		},
		{
			// Positional and alias references reach the column underneath.
			name: "ORDER BY positional",
			sql:  "SELECT b, a FROM t ORDER BY 2 DESC, 1",
			want: []string{"a/DESC/NF", "b/ASC/NL"},
		},
		{
			name: "ORDER BY alias",
			sql:  "SELECT a AS x FROM t ORDER BY x",
			want: []string{"a/ASC/NL"},
		},
		{
			// transformDistinctClause: sortClause entries first, then the
			// remaining target-list entries. Two keys beats ORDER BY's one.
			name: "DISTINCT is more rigorous than ORDER BY",
			sql:  "SELECT DISTINCT a, b FROM t ORDER BY b",
			want: []string{"b/ASC/NL", "a/ASC/NL"},
		},
		{
			// Equal length: ORDER BY wins, carrying its own direction.
			name: "DISTINCT no more rigorous than ORDER BY",
			sql:  "SELECT DISTINCT a FROM t ORDER BY a DESC",
			want: []string{"a/DESC/NF"},
		},
		{
			name: "DISTINCT with no ORDER BY",
			sql:  "SELECT DISTINCT b, a FROM t",
			want: []string{"b/ASC/NL", "a/ASC/NL"},
		},
		{
			// DISTINCT ON is the written list, with the validated ORDER BY
			// prefix supplying directions.
			name: "DISTINCT ON",
			sql:  "SELECT DISTINCT ON (a, b) a, b, c FROM t ORDER BY a DESC, b",
			want: []string{"a/DESC/NF", "b/ASC/NL"},
		},
		{
			// make_pathkeys_for_window over the FIRST (bottom) window:
			// PARTITION BY keys with default ordering, then ORDER BY keys.
			name: "window beats ORDER BY",
			sql:  "SELECT rank() OVER (PARTITION BY a ORDER BY b DESC) FROM t ORDER BY c",
			want: []string{"a/ASC/NL", "b/DESC/NF"},
		},
		{
			// GROUP BY still outranks a window.
			name: "GROUP BY beats a window",
			sql:  "SELECT a, rank() OVER (PARTITION BY b) FROM t GROUP BY a, b",
			want: []string{"a/ASC/NL", "b/ASC/NL"},
		},
		{
			// M0146-0138: grouping sets take the first rollup's groupClause
			// (standard_qp_callback) — ExtractGroupingRollups over the sets
			// as GROUP BY slots, the same rollup the aggregate elects.
			name: "grouping sets use the first rollup",
			sql:  "SELECT a, b, count(*) FROM t GROUP BY ROLLUP(a, b)",
			want: []string{"a/ASC/NL", "b/ASC/NL"},
		},
		{
			// An expression over the searched relations' columns is a
			// pathkey, as make_pathkeys_for_sortclauses builds one for any
			// sort expression (an expression index can deliver it,
			// M0148-0001c3a8).
			name: "ORDER BY an expression over a column yields its pathkey",
			sql:  "SELECT a FROM t ORDER BY a + 1",
			want: []string{"?/ASC/NL"},
		},
		{
			// A volatile key is never delivered by a path; it ends the list.
			name: "ORDER BY a volatile expression yields nothing",
			sql:  "SELECT a FROM t ORDER BY a + random(), a",
			want: nil,
		},
		{
			// A sublink is not an expression a scan computes.
			name: "ORDER BY a sublink expression yields nothing",
			sql:  "SELECT a FROM t ORDER BY (SELECT 1) + a",
			want: nil,
		},
		{
			name: "no ordering clause at all",
			sql:  "SELECT a FROM t WHERE a > 1",
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := qpkCtx(t)
			got := deriveQueryPathkeys(qpkParse(t, tc.sql), ctx)
			if !qpkEqual(got, tc.want) {
				t.Fatalf("query_pathkeys = %v; want %v", qpkKeys(got), tc.want)
			}
		})
	}
}

// TestDeriveQueryPathkeysBindsTheSearchesOwnColumns: goopg's pathkeys are
// SYNTACTIC (pathkeys.go), so a pathkey is only useful if it carries the very
// column identity the search's clauses and `buildIndexPathkeys` compare with
// `exprEqual`. A key resolved against some other schema would compare unequal
// to every index column and the whole derivation would be inert for a silent
// reason rather than a stated one.
func TestDeriveQueryPathkeysBindsTheSearchesOwnColumns(t *testing.T) {
	ctx := qpkCtx(t)
	keys := deriveQueryPathkeys(qpkParse(t, "SELECT a, c FROM t ORDER BY c, a"), ctx)
	if len(keys) != 2 {
		t.Fatalf("got %v; want two keys", qpkKeys(keys))
	}
	col, ok := keys[0].Expr.(*ColumnRef)
	if !ok {
		t.Fatalf("first pathkey expr is %T; want *ColumnRef", keys[0].Expr)
	}
	if col.Index != 2 {
		t.Fatalf("pathkey on `c` has binding index %d; want 2 (the FROM-level coordinate the "+
			"search's clause operands are written in)", col.Index)
	}
	if col.SourceTableIdx != 0 {
		t.Fatalf("pathkey on `c` has SourceTableIdx %d; want 0", col.SourceTableIdx)
	}
}

// TestDeriveQueryPathkeysDeclinesAnOuterReference: a correlated ORDER BY names
// a column of an ENCLOSING query level, which no path of THIS search orders by.
// `resolveColumnRef` answers such a reference with an `*OuterColumnRef`, and
// claiming it as a pathkey would let a consumer skip a sort on the strength of
// an ordering the search never delivers.
func TestDeriveQueryPathkeysDeclinesAnOuterReference(t *testing.T) {
	outer := qpkCtx(t)
	inner := qpkCtx(t)
	inner.bindings = nil
	inner.schema = nil
	inner.parent = outer
	if got := deriveQueryPathkeys(qpkParse(t, "SELECT 1 FROM t ORDER BY a"), inner); len(got) != 0 {
		t.Fatalf("query_pathkeys = %v; want none (the key resolves to an outer level)", qpkKeys(got))
	}
}

// TestHasUsefulPathkeysArms is `has_useful_pathkeys` (pathkeys.c:2319). Both
// live arms, and the case that must stay false: no join clause mentions the
// rel AND the query asked for no ordering, so an ordered path over it could
// serve nobody.
func TestHasUsefulPathkeysArms(t *testing.T) {
	newCtx := func(t *testing.T, clauses []*restrictInfo, qpk []PathKey) (*searchCtx, *RelOptInfo) {
		t.Helper()
		s, err := newSearchCtx(2, defaultCostParams(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			rel := newRelOptInfo(RelSet(1)<<uint(i), 100, 32)
			if err := s.addRel(rel); err != nil {
				t.Fatal(err)
			}
		}
		s.clauses = &restrictInfoList{all: clauses}
		s.queryPathkeys = qpk
		return s, s.findRel(relsetOf(1))
	}
	order := []PathKey{{Expr: &ColumnRef{Name: "a"}, SortAsc: true}}
	clause := ppiEquiClause(relsetOf(0), "x", relsetOf(1), "y")
	otherClause := ppiEquiClause(relsetOf(0), "x", relsetOf(0), "z")

	if s, rel := newCtx(t, nil, nil); s.hasUsefulPathkeys(rel) {
		t.Fatal("no join clause and no query ordering: has_useful_pathkeys must be false")
	}
	if s, rel := newCtx(t, []*restrictInfo{clause}, nil); !s.hasUsefulPathkeys(rel) {
		t.Fatal("a join clause mentioning the rel must make pathkeys useful (merging arm)")
	}
	if s, rel := newCtx(t, nil, order); !s.hasUsefulPathkeys(rel) {
		t.Fatal("query_pathkeys must make pathkeys useful (ordering arm)")
	}
	// The merging arm is PER-REL, as upstream's `rel->joininfo` is: a clause
	// that mentions only the other relation does not open this one.
	if s, rel := newCtx(t, []*restrictInfo{otherClause}, nil); s.hasUsefulPathkeys(rel) {
		t.Fatal("a clause naming only rel 0 must not make rel 1's pathkeys useful")
	}
	if s, _ := newCtx(t, nil, order); s.hasUsefulPathkeys(nil) {
		t.Fatal("a nil rel must not be useful")
	}
}

// TestAddOrderedIndexPathsOrderingArmGeneratesSinceTheSeamCarriesPathkeys is
// C-07's marker test, FLIPPED red-to-green on 2026-09-07 exactly as its
// predecessor said it must be.
//
// It used to read `...GateIsCompleteButGenerationStaysShut` and assert ZERO ordered
// index paths: the rel below has NO join clause and an index whose leading
// column is exactly what the query's ORDER BY asks for, `has_useful_pathkeys`
// said yes, and the producer still emitted nothing — because the useful-COLUMN
// set was `pathkeys_useful_for_merging` alone and
// `pathkeys_useful_for_ordering` had no counterpart. That was deliberate and
// its stated condition for flipping was: "when C-11 (upper RelOptInfos, incl.
// ORDERED) and C-12 (a real upper-rel PathSort) land, it must be flipped
// deliberately — with the ordered path then asserted to be offered."
//
// Both landed, and C-07's seam half (upperorderedinput.go) closed the last gap
// they left: the ORDERED upper rel now RECEIVES an ordering instead of dropping
// it at the search boundary, so a path chosen for its ordering can actually
// remove the Sort above it. `addQueryPathkeyColumnExprs` is the map union that
// was filed as "one line" (pathindexordered.go).
//
// NOTE the fixture detail that makes this test real: `sourceIdx` must be set.
// `orderedCtx` leaves `baseRelInfo.sourceIdx` at its zero value, which the
// widening reads as "membership unknowable" and declines — and `ppiCtx`'s
// `baseLeaf` has a NIL schema, so a membership filter reading `baseLeaf.Output()`
// would have been invisible to the entire optimizer suite. This test therefore
// stamps the identity the production path stamps, and the companion
// `TestAddQueryPathkeyColumnExprsDeclinesWithoutARecordedIdentity` pins the
// decline.
func TestAddOrderedIndexPathsOrderingArmGeneratesSinceTheSeamCarriesPathkeys(t *testing.T) {
	cat, orders, _ := ppiCatalog(t)
	ppiSetStats(orders, 1_500_000,
		catalog.ColumnStats{NDistinct: 1_500_000},
		catalog.ColumnStats{NDistinct: 150_000},
		catalog.ColumnStats{NDistinct: 5})
	inner := relsetOf(1)
	// No join clauses at all — the merging arm is shut.
	s := orderedCtx(t, orders, 1_500_000)
	s.relInfos[1].sourceIdx = 7
	// ...and the query wants exactly `orders_pkey`'s ordering.
	s.queryPathkeys = []PathKey{{Expr: &ColumnRef{Name: "o_orderkey", SourceTableIdx: 7}, SortAsc: true}}

	rel := s.findRel(inner)
	if !s.hasUsefulPathkeys(rel) {
		t.Fatal("has_useful_pathkeys must pass on the ordering arm; the C-07 gate is complete")
	}

	s.addOrderedIndexPaths(cat)

	got := orderedPathsOf(rel)
	if len(got) == 0 {
		t.Fatal("the ordering arm alone must now generate an ordered index path: the useful-column " +
			"set is the union of pathkeys_useful_for_merging and pathkeys_useful_for_ordering")
	}
	var ordered *Path
	for _, p := range got {
		if len(p.Pathkeys) > 0 && p.Pathkeys[0].Expr.(*ColumnRef).Name == "o_orderkey" {
			ordered = p
		}
	}
	if ordered == nil {
		t.Fatalf("got %d unparameterised index paths, none carrying orders_pkey's ordering", len(got))
	}
	if ordered.RequiredOuter != 0 {
		t.Fatal("the ordering arm's path must be unparameterised: a merge outer and the ORDERED " +
			"upper rel both refuse a parameterised input")
	}
}

// TestAddQueryPathkeyColumnExprsMembershipIsBySourceIdx pins the two halves of
// the widening's rel-membership rule, which is the whole of its correctness:
// a query pathkey naming ANOTHER rel's column must not become useful here, and
// a rel with no recorded identity must add nothing at all rather than fall back
// to matching on the column NAME (that fallback would hand one self-join
// sibling's ordering to the other).
func TestAddQueryPathkeyColumnExprsMembershipIsBySourceIdx(t *testing.T) {
	keys := []PathKey{
		{Expr: &ColumnRef{Name: "o_orderkey", SourceTableIdx: 7}, SortAsc: true},
		{Expr: &ColumnRef{Name: "l_orderkey", SourceTableIdx: 9}, SortAsc: true},
		{Expr: &BinaryOp{}, SortAsc: true},
	}
	out := map[string]Expr{}
	addQueryPathkeyColumnExprs(out, keys, 7)
	if len(out) != 1 {
		t.Fatalf("useful columns = %v, want only this rel's o_orderkey", out)
	}
	if _, ok := out["o_orderkey"]; !ok {
		t.Fatalf("useful columns = %v, want o_orderkey", out)
	}

	// No recorded identity: add nothing.
	none := map[string]Expr{}
	addQueryPathkeyColumnExprs(none, keys, 0)
	if len(none) != 0 {
		t.Fatalf("a rel with no sourceIdx must add nothing, got %v", none)
	}

	// The merging half wins a collision: its expression is the one the join
	// clauses were written with, and a freshly minted ColumnRef would not
	// compare equal to it.
	merged := &ColumnRef{Name: "o_orderkey", SourceTableIdx: 7, Index: 3}
	pre := map[string]Expr{"o_orderkey": merged}
	addQueryPathkeyColumnExprs(pre, keys, 7)
	if pre["o_orderkey"] != Expr(merged) {
		t.Fatal("the merging half's expression must survive the union")
	}
}

// TestAddOrderedIndexPathsGateIsANoOpForTodaysProducer: replacing the old
// blanket `len(s.clauses.all) == 0` early return with a per-rel
// `has_useful_pathkeys` must not have narrowed generation. It cannot: the gate
// tests whether ANY clause mentions the rel, while `mergeableColumnExprsFor`
// needs a clause with the rel on exactly one SIDE — strictly stronger. This
// pins the direction of that implication on the shape that would break first,
// a rel whose only clause is an unmergeable inequality.
func TestAddOrderedIndexPathsGateIsANoOpForTodaysProducer(t *testing.T) {
	cat, orders, _ := ppiCatalog(t)
	ppiSetStats(orders, 1_500_000,
		catalog.ColumnStats{NDistinct: 1_500_000},
		catalog.ColumnStats{NDistinct: 150_000},
		catalog.ColumnStats{NDistinct: 5})
	outer, inner := relsetOf(0), relsetOf(1)
	// A join clause that is NOT an equijoin: `joininfo` holds it (so the gate
	// opens) but it is no mergeclause (so no column becomes useful).
	ineq := &restrictInfo{relids: outer | inner, ecID: noEquivClass}
	s := orderedCtx(t, orders, 1_500_000, ineq)

	rel := s.findRel(inner)
	if !s.hasUsefulPathkeys(rel) {
		t.Fatal("a join clause mentioning the rel must open the gate, mergeable or not")
	}
	s.addOrderedIndexPaths(cat)
	if got := orderedPathsOf(rel); len(got) != 0 {
		t.Fatalf("got %d ordered index paths for a non-mergeable join clause; want 0", len(got))
	}
}

// TestDeriveQueryPathkeysGroupingSetsUseTheFirstRollup is M0146-0138:
// standard_qp_callback takes group_pathkeys from the first rollup's
// groupClause when the query has grouping sets, so the search is asked for the
// order the sorted rollup sorts its input on (TPC-DS Q67's worker-sorted
// Gather Merge under its ROLLUP). The chain is shortest set first — GROUPING
// SETS ((b), (a, b)) sorts on b, then a — and a lone grand total asks for
// nothing.
func TestDeriveQueryPathkeysGroupingSetsUseTheFirstRollup(t *testing.T) {
	ctx := qpkCtx(t)
	for _, tc := range []struct {
		sql  string
		want []string
	}{
		{"SELECT a, b, count(*) FROM t GROUP BY ROLLUP(a, b)", []string{"a/ASC/NL", "b/ASC/NL"}},
		{"SELECT a, b, count(*) FROM t GROUP BY GROUPING SETS ((b), (a, b))", []string{"b/ASC/NL", "a/ASC/NL"}},
		{"SELECT count(*) FROM t GROUP BY GROUPING SETS (())", nil},
	} {
		got := deriveQueryPathkeys(qpkParse(t, tc.sql), ctx)
		if !qpkEqual(got, tc.want) {
			t.Errorf("%s: query pathkeys = %v, want %v", tc.sql, qpkKeys(got), tc.want)
		}
	}
}

// TestDeriveQueryPathkeysOrderedAggregates pins M0146-0142:
// standard_qp_callback runs adjust_group_pathkeys_for_groupagg (planner.c)
// whenever there are ORDER BY / DISTINCT aggregates, with or without a
// GROUP BY, and the result becomes the query pathkeys. TPC-DS Q95's
// count(DISTINCT ws_order_number) has no GROUP BY; PG asks the search for
// ws_order_number order and feeds the aggregate from a sorted Gather Merge.
func TestDeriveQueryPathkeysOrderedAggregates(t *testing.T) {
	ctx := qpkCtx(t)
	for _, tc := range []struct {
		sql  string
		want []string
	}{
		// No GROUP BY: the aggregate's own keys.
		{"SELECT count(DISTINCT a) FROM t", []string{"a/ASC/NL"}},
		// Appended behind the GROUP BY keys.
		{"SELECT b, count(DISTINCT a) FROM t GROUP BY b", []string{"b/ASC/NL", "a/ASC/NL"}},
		// aggorder keeps its direction; the constant delimiter is dropped.
		{"SELECT string_agg(a::text, ',' ORDER BY c DESC) FROM t", []string{"c/DESC/NF"}},
		// The set covering the most aggregates wins (b covers two).
		{"SELECT count(DISTINCT a), sum(DISTINCT b), avg(DISTINCT b) FROM t", []string{"b/ASC/NL"}},
		// A stronger compatible set absorbs a weaker one.
		{"SELECT count(DISTINCT a), string_agg(b::text, ',' ORDER BY a, b) FROM t", []string{"a/ASC/NL", "b/ASC/NL"}},
		// Plain aggregates add nothing.
		{"SELECT count(a), sum(b) FROM t", nil},
		// goopg decline: a sort key that is not a column claims no order.
		{"SELECT count(DISTINCT a + 1) FROM t", nil},
		// FILTER over a non-Var argument is never presorted (planner.c).
		{"SELECT count(DISTINCT a + 1) FILTER (WHERE c > 0), count(DISTINCT b) FROM t", []string{"b/ASC/NL"}},
	} {
		got := deriveQueryPathkeys(qpkParse(t, tc.sql), ctx)
		if !qpkEqual(got, tc.want) {
			t.Errorf("%s: query pathkeys = %v, want %v", tc.sql, qpkKeys(got), tc.want)
		}
	}

	// enable_presorted_aggregate = off: adjust_group_pathkeys_for_groupagg
	// returns at once.
	off := qpkCtx(t)
	off.settings.EnablePresortedAggregate = false
	if got := deriveQueryPathkeys(qpkParse(t, "SELECT count(DISTINCT a) FROM t"), off); len(got) != 0 {
		t.Errorf("enable_presorted_aggregate=off: query pathkeys = %v, want none", qpkKeys(got))
	}
}

// TestDropRedundantPathkeys: a key equal to an earlier one on every row orders
// nothing; one that an outer join may set to NULL does.
func TestDropRedundantPathkeys(t *testing.T) {
	col := func(i int) Expr { return &ColumnRef{Index: i, Name: "c", SourceTableIdx: int16(i)} }
	u := &pathkeyUsefulness{relids: 7}
	u.classMembers = append(u.classMembers, u.newClassMember(col(0), 1, 0), u.newClassMember(col(1), 2, 0), u.newClassMember(col(2), 4, 1))
	keys := []PathKey{{Expr: col(0), SortAsc: true}, {Expr: col(1), SortAsc: true}, {Expr: col(2), SortAsc: true}}
	if got := u.dropRedundant(keys); len(got) != 2 || got[0] != keys[0] || got[1] != keys[2] {
		t.Errorf("got %v", got)
	}
	if got := u.dropRedundant(keys[1:]); len(got) != 2 {
		t.Errorf("got %v", got)
	}
}
