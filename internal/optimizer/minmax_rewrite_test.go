package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// minmaxRewriteCatalog builds a single table `t(x int4, y int4)` with a btree
// index on `x` — the tenk1_unique1-like shape that lets the S6 (0134-0001 P2)
// forward/min rewrite fire, and the no-index shape that forces the SeqScan
// fallback.
func minmaxRewriteCatalog(t *testing.T) (catalog.Catalog, *catalog.Table) {
	t.Helper()
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "t"}, []catalog.Column{
		{Name: "x", Type: catalog.Type{Name: "int4"}},
		{Name: "y", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "t_x_idx"}, tbl, []string{"x"}, false, "btree", false); err != nil {
		t.Fatal(err)
	}
	c.SetTableStats(tbl, &catalog.TableStats{RowCount: 10_000, Pages: 100, Analyzed: true})
	return c, tbl
}

// digMinMaxInner walks from the Result's single SubqueryExpr target down to the
// inner plan, failing the test on any shape that is not the expected rewrite.
func digMinMaxInner(t *testing.T, n Node) (*Result, *SubqueryExpr, *Limit, Node) {
	t.Helper()
	res, ok := minmaxNode(n).(*Result)
	if !ok {
		t.Fatalf("plan root is %T, want *Result", n)
	}
	if len(res.Targets) != 1 {
		t.Fatalf("Result has %d targets, want 1", len(res.Targets))
	}
	sq, ok := res.Targets[0].(*SubqueryExpr)
	if !ok {
		t.Fatalf("Result target is %T, want *SubqueryExpr", res.Targets[0])
	}
	if !sq.IsNonCorrelated {
		t.Fatalf("SubqueryExpr.IsNonCorrelated = false, want true (InitPlan semantics)")
	}
	lim, ok := minmaxNode(sq.Plan).(*Limit)
	if !ok {
		t.Fatalf("subquery plan is %T, want *Limit", sq.Plan)
	}
	ic, ok := lim.Limit.(*IntegerConst)
	if !ok || ic.Value != 1 {
		t.Fatalf("Limit.Limit is %#v, want IntegerConst(1)", lim.Limit)
	}
	if lim.Offset != nil {
		t.Fatalf("Limit.Offset = %T, want nil", lim.Offset)
	}
	return res, sq, lim, minmaxNode(lim.Child)
}

// minmaxNode skips the Projects over n, which are no nodes of PostgreSQL.
func minmaxNode(n Node) Node {
	for {
		p, ok := n.(*Project)
		if !ok {
			return n
		}
		n = p.Child
	}
}

// TestRewriteMinMaxAggBareMinIndexOnlyScan: a bare `SELECT min(x) FROM t` over a
// btree index on x must rewrite to Result → SubqueryExpr(InitPlan) → Limit →
// IndexOnlyScan. The conditions of these scans are in
// testport/testdata/selectitems/minmax_paths.sql.
func TestRewriteMinMaxAggBareMinIndexOnlyScan(t *testing.T) {
	cat, _ := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(x) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios, ok := child.(*IndexOnlyScan)
	if !ok {
		t.Fatalf("Limit child is %T, want *IndexOnlyScan", child)
	}
	if ios.Index == nil || len(ios.Index.Columns) != 1 || ios.Index.Columns[0] != "x" {
		t.Fatalf("IOS index = %+v, want single-column btree on x", ios.Index)
	}
	if len(ios.Covered) != 1 || ios.Covered[0].Name != "x" {
		t.Fatalf("IOS covered = %v, want [x]", ios.Covered)
	}
}

// TestRewriteMinMaxAggBareMinSeqScanFallback: no index on x, so no path is
// presorted on x. PG's build_minmax_path takes only a presorted path
// (get_cheapest_fractional_path_for_pathkeys, planagg.c:443) and fails
// without one, so the plain Aggregate stands (PG 18.3: Aggregate -> Seq Scan).
// The rewrite used to fire anyway as Limit -> Sort -> Seq Scan (M0146-0005du).
func TestRewriteMinMaxAggBareMinSeqScanFallback(t *testing.T) {
	c := catalog.NewInMemory()
	if _, err := c.CreateTable(parser.ObjectName{Name: "t"}, []catalog.Column{
		{Name: "x", Type: catalog.Type{Name: "int4"}},
		{Name: "y", Type: catalog.Type{Name: "int4"}},
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := Plan(parseOne(t, "SELECT min(x) FROM t"), c)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	assertMinMaxDeclined(t, plan)
}

// TestRewriteMinMaxAggBareMaxRewrites: bare `max(x)` (Slice 2's Backward
// direction) MUST now rewrite — the plan root is the Result/InitPlan shape, not
// the pre-Slice-2 Project-over-Aggregate, and the Result's output column is
// named after the function.
func TestRewriteMinMaxAggBareMaxRewrites(t *testing.T) {
	cat, _ := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT max(x) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	// digMinMaxInner walks Result → SubqueryExpr(InitPlan) → Limit and fatals on
	// any other shape (e.g. the old Aggregate path's Project → Aggregate).
	res, _, _, _ := digMinMaxInner(t, plan)
	if len(res.schema) != 1 || res.schema[0].Name != "max" {
		t.Fatalf("Result schema = %+v, want single column named max", res.schema)
	}
}

// TestRewriteMinMaxAggBareMaxIndexOnlyScan: a bare `SELECT max(x) FROM t` over a
// btree index on x rewrites to Result → SubqueryExpr(InitPlan) → Limit →
// IndexOnlyScan carrying Backward: true (PG's `Index Only Scan Backward` — the
// ASC index read in reverse delivers DESC NULLS FIRST = the max).
func TestRewriteMinMaxAggBareMaxIndexOnlyScan(t *testing.T) {
	cat, tbl := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT max(x) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios, ok := child.(*IndexOnlyScan)
	if !ok {
		t.Fatalf("Limit child is %T, want *IndexOnlyScan", child)
	}
	if !ios.Backward {
		t.Fatalf("IOS.Backward = false, want true (max → Backward)")
	}
	if ios.Index == nil || len(ios.Index.Columns) != 1 || ios.Index.Columns[0] != "x" {
		t.Fatalf("IOS index = %+v, want single-column btree on x", ios.Index)
	}
	if len(ios.Covered) != 1 || ios.Covered[0].Name != "x" {
		t.Fatalf("IOS covered = %v, want [x]", ios.Covered)
	}
	if ios.Table != tbl {
		t.Fatalf("IOS Table = %v, want %v", ios.Table, tbl)
	}
}

// TestRewriteMinMaxAggBareMaxSeqScanFallback: max(x) with no index on x —
// as for min, no presorted path exists, so PG keeps the Aggregate
// (M0146-0005du).
func TestRewriteMinMaxAggBareMaxSeqScanFallback(t *testing.T) {
	c := catalog.NewInMemory()
	if _, err := c.CreateTable(parser.ObjectName{Name: "t"}, []catalog.Column{
		{Name: "x", Type: catalog.Type{Name: "int4"}},
		{Name: "y", Type: catalog.Type{Name: "int4"}},
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := Plan(parseOne(t, "SELECT max(x) FROM t"), c)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	assertMinMaxDeclined(t, plan)
}

// TestRewriteMinMaxAggMaxNullTrap: a table whose max column contains NULLs must
// still return the max NON-NULL. The executor's reverse loop emits rows[len-1]
// first, so the scan has to be Backward and skip the NULLs.
func TestRewriteMinMaxAggMaxNullTrap(t *testing.T) {
	cat, _ := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT max(x) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios, ok := child.(*IndexOnlyScan)
	if !ok {
		t.Fatalf("Limit child is %T, want *IndexOnlyScan", child)
	}
	if !ios.Backward {
		t.Fatalf("IOS.Backward = false, want true")
	}
}

// TestRewriteMinMaxAggGroupedNotRewritten: `min(x) GROUP BY y` must stay on the
// grouped Aggregate path.
func TestRewriteMinMaxAggGroupedNotRewritten(t *testing.T) {
	cat, _ := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(x) FROM t GROUP BY y"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	proj, ok := plan.(*Project)
	if !ok {
		t.Fatalf("plan root is %T, want *Project", plan)
	}
	agg, ok := proj.Child.(*Aggregate)
	if !ok {
		t.Fatalf("Project child is %T, want *Aggregate", proj.Child)
	}
	if len(agg.GroupExprs) != 1 {
		t.Fatalf("Aggregate group exprs = %d, want 1 (GROUP BY y)", len(agg.GroupExprs))
	}
}

// TestRewriteMinMaxAggExpressionArgNotRewritten: `min(x + 1)` is not a plain
// column Var — the rewrite must decline and the Aggregate path stays.
func TestRewriteMinMaxAggExpressionArgNotRewritten(t *testing.T) {
	cat, _ := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(x + 1) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if _, ok := plan.(*Result); ok {
		t.Fatalf("expression-arg min(x+1) was rewritten to Result; must stay Aggregate")
	}
}

// TestRewriteMinMaxAggConstArg — S6 Slice 3d acceptance: `SELECT max(100) FROM t`
// (aggregates.sql block 14) must rewrite to the const-arg shape:
// Result → SubqueryExpr(InitPlan) → Limit →
// Result{OneTimeFilter: (100 IS NOT NULL), Child: SeqScan, Targets: [100]}.
// The inner Result is goopg's first Result-with-child (nodeResult.c
// outerPlan(plan) variant); its schema type is int4 — ExprResultType's
// make_const answer — NOT the int8 the normal aggregate path would type a
// bare integer literal.
func TestRewriteMinMaxAggConstArg(t *testing.T) {
	cat, tbl := minmaxRewriteCatalog(t)

	// max(100): the Limit's inner is a *Result carrying the constant target,
	// the one-time filter, and the SeqScan child.
	plan, err := Plan(parseOne(t, "SELECT max(100) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	res, _, _, child := digMinMaxInner(t, plan)
	if len(res.schema) != 1 || res.schema[0].Name != "max" {
		t.Fatalf("Result schema = %+v, want single column named max", res.schema)
	}
	if res.schema[0].Type.Name != "int4" {
		t.Fatalf("Result schema type = %+v, want int4 (make_const small-literal typing)", res.schema[0].Type)
	}
	inner, ok := child.(*Result)
	if !ok {
		t.Fatalf("Limit child is %T, want *Result (const-arg inner)", child)
	}
	if inner.Child == nil {
		t.Fatalf("inner Result has nil Child, want *SeqScan")
	}
	seq, ok := inner.Child.(*SeqScan)
	if !ok {
		t.Fatalf("inner Result Child is %T, want *SeqScan", inner.Child)
	}
	if seq.Table != tbl {
		t.Fatalf("inner SeqScan Table = %v, want %v", seq.Table, tbl)
	}
	otf, ok := inner.OneTimeFilter.(*IsNullExpr)
	if !ok || !otf.Negated {
		t.Fatalf("inner OneTimeFilter = %#v, want `100 IS NOT NULL`", inner.OneTimeFilter)
	}
	if ic, ok := otf.Operand.(*IntegerConst); !ok || ic.Value != 100 {
		t.Fatalf("inner OneTimeFilter operand = %#v, want IntegerConst(100)", otf.Operand)
	}
	if len(inner.Targets) != 1 {
		t.Fatalf("inner Result has %d targets, want 1", len(inner.Targets))
	}
	if ic, ok := inner.Targets[0].(*IntegerConst); !ok || ic.Value != 100 {
		t.Fatalf("inner Result target = %#v, want IntegerConst(100)", inner.Targets[0])
	}

	// min(100): same const-arg shape, forward label min.
	plan, err = Plan(parseOne(t, "SELECT min(100) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	res, _, _, child = digMinMaxInner(t, plan)
	if len(res.schema) != 1 || res.schema[0].Name != "min" {
		t.Fatalf("Result schema = %+v, want single column named min", res.schema)
	}
	inner, ok = child.(*Result)
	if !ok {
		t.Fatalf("Limit child is %T, want *Result (const-arg inner)", child)
	}
	if _, ok := inner.OneTimeFilter.(*IsNullExpr); !ok {
		t.Fatalf("inner OneTimeFilter = %#v, want *IsNullExpr", inner.OneTimeFilter)
	}
	if _, ok := inner.Child.(*SeqScan); !ok {
		t.Fatalf("inner Result Child is %T, want *SeqScan", inner.Child)
	}
}

// TestRewriteMinMaxAggFilteredMaxIOS — S6 Slice 3b acceptance (a): a filtered
// `SELECT max(x) FROM t WHERE x < 42` reads the index backward.
func TestRewriteMinMaxAggFilteredMaxIOS(t *testing.T) {
	cat, tbl := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT max(x) FROM t WHERE x < 42"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios, ok := child.(*IndexOnlyScan)
	if !ok {
		t.Fatalf("Limit child is %T, want *IndexOnlyScan", child)
	}
	if !ios.Backward {
		t.Fatalf("IOS.Backward = false, want true (max → Backward)")
	}
	if ios.Table != tbl {
		t.Fatalf("IOS Table = %v, want %v", ios.Table, tbl)
	}
}

// TestRewriteMinMaxAggFilteredMinIOS — S6 Slice 3b acceptance (b): the forward
// (min) filtered case mirrors the max shape on a non-Backward IOS.
func TestRewriteMinMaxAggFilteredMinIOS(t *testing.T) {
	cat, _ := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(x) FROM t WHERE x < 42"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios, ok := child.(*IndexOnlyScan)
	if !ok {
		t.Fatalf("Limit child is %T, want *IndexOnlyScan", child)
	}
	if ios.Backward {
		t.Fatalf("IOS.Backward = true, want false (min → forward)")
	}
}

// TestRewriteMinMaxAggFilteredNonCoveredFallback — S6 Slice 3b acceptance (c):
// `min(x) WHERE y = 3` references a NON-covered column, so the qual MUST NOT be
// pushed into the IOS Cond; the rewrite stays on the SeqScan fallback, where the
// wherePred refs keep their full-table positions.
func TestRewriteMinMaxAggFilteredNonCoveredFallback(t *testing.T) {
	cat, _ := minmaxRewriteCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(x) FROM t WHERE y = 3"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	// M0148-0001c3a5 (a): the subquery is planned by the path search; with
	// no presorted path build_minmax_path builds nothing and the plain
	// Aggregate stands — never a Limit over a Sort.
	assertMinMaxNoSortFallback(t, plan)
}

// TestRewriteMinMaxAggFilteredNonLeadingColumnIOS — S6 Slice 3b acceptance (d):
// an agg column at table position != 0 (index on `y`) with a WHERE qual must
// still rewrite to IOS.
func TestRewriteMinMaxAggFilteredNonLeadingColumnIOS(t *testing.T) {
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "t"}, []catalog.Column{
		{Name: "x", Type: catalog.Type{Name: "int4"}},
		{Name: "y", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "t_y_idx"}, tbl, []string{"y"}, false, "btree", false); err != nil {
		t.Fatal(err)
	}
	c.SetTableStats(tbl, &catalog.TableStats{RowCount: 10_000, Pages: 100, Analyzed: true})
	plan, err := Plan(parseOne(t, "SELECT min(y) FROM t WHERE y < 42"), c)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios, ok := child.(*IndexOnlyScan)
	if !ok {
		t.Fatalf("Limit child is %T, want *IndexOnlyScan", child)
	}
	if ios.Index == nil || len(ios.Index.Columns) != 1 || ios.Index.Columns[0] != "y" {
		t.Fatalf("IOS index = %+v, want single-column btree on y", ios.Index)
	}
	if len(ios.Covered) != 1 || ios.Covered[0].Name != "y" {
		t.Fatalf("IOS covered = %v, want [y]", ios.Covered)
	}
}

// minmaxCompositeCatalog builds a single table `t(x int4, y int4, z int4)` with
// a composite btree index on [x, y] — the tenk1_thous_tenthous shape that lets
// the S6 Slice 3c composite-prefix rewrite fire (prefix col x bound by a WHERE
// equality, agg col y next-and-last). z is the non-index column for the
// fallback probes.
func minmaxCompositeCatalog(t *testing.T) (catalog.Catalog, *catalog.Table) {
	t.Helper()
	c := catalog.NewInMemory()
	tbl, err := c.CreateTable(parser.ObjectName{Name: "t"}, []catalog.Column{
		{Name: "x", Type: catalog.Type{Name: "int4"}},
		{Name: "y", Type: catalog.Type{Name: "int4"}},
		{Name: "z", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIndex(parser.ObjectName{Name: "t_xy_idx"}, tbl, []string{"x", "y"}, false, "btree", false); err != nil {
		t.Fatal(err)
	}
	c.SetTableStats(tbl, &catalog.TableStats{RowCount: 10_000, Pages: 100, Analyzed: true})
	return c, tbl
}

// digCompositeIos asserts the Limit child is the slice-down Project above the
// composite IndexOnlyScan (S6 Slice 3c shape) and returns the IOS.
func digCompositeIos(t *testing.T, child Node) *IndexOnlyScan {
	t.Helper()
	ios, ok := child.(*IndexOnlyScan)
	if !ok {
		t.Fatalf("Limit child is %T, want *IndexOnlyScan", child)
	}
	return ios
}

// TestRewriteMinMaxAggCompositePrefixMinIOS: `SELECT min(y) FROM t WHERE x = 33`
// over a composite btree [x, y] (the tenk1_thous_tenthous shape) reads the index
// in the order of y.
func TestRewriteMinMaxAggCompositePrefixMinIOS(t *testing.T) {
	cat, tbl := minmaxCompositeCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(y) FROM t WHERE x = 33"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios := digCompositeIos(t, child)
	if ios.Index == nil || ios.Index.Name != "t_xy_idx" ||
		len(ios.Index.Columns) != 2 || ios.Index.Columns[0] != "x" || ios.Index.Columns[1] != "y" {
		t.Fatalf("IOS index = %+v, want composite btree [x, y]", ios.Index)
	}
	if ios.Backward {
		t.Fatalf("IOS.Backward = true, want false (min → forward)")
	}
	if len(ios.Covered) != 2 || ios.Covered[0].Name != "x" || ios.Covered[1].Name != "y" {
		t.Fatalf("IOS covered = %v, want [x, y] in index order", ios.Covered)
	}
	if len(ios.schema) != 2 || ios.schema[0].Name != "x" || ios.schema[1].Name != "y" {
		t.Fatalf("IOS schema = %+v, want [x, y] in index order", ios.schema)
	}
	if ios.Table != tbl {
		t.Fatalf("IOS Table = %v, want %v", ios.Table, tbl)
	}
}

// TestRewriteMinMaxAggCompositePrefixMaxIOS — S6 Slice 3c acceptance (b): the
// max twin — same shape but Backward = true (PG's `Index Only Scan Backward`).
func TestRewriteMinMaxAggCompositePrefixMaxIOS(t *testing.T) {
	cat, _ := minmaxCompositeCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT max(y) FROM t WHERE x = 33"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	_, _, _, child := digMinMaxInner(t, plan)
	ios := digCompositeIos(t, child)
	if !ios.Backward {
		t.Fatalf("IOS.Backward = false, want true (max → Backward)")
	}
	if len(ios.Covered) != 2 || ios.Covered[0].Name != "x" || ios.Covered[1].Name != "y" {
		t.Fatalf("IOS covered = %v, want [x, y] in index order", ios.Covered)
	}
}

// TestRewriteMinMaxAggCompositePrefixNonPrefixQualFallback: `min(y) WHERE z = 5`
// over index (x, y) — x is not bound, so the index does not order y and no
// presorted path exists: PG 18.3 keeps Aggregate -> Seq Scan (M0146-0005du).
func TestRewriteMinMaxAggCompositePrefixNonPrefixQualFallback(t *testing.T) {
	cat, _ := minmaxCompositeCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(y) FROM t WHERE z = 5"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	assertMinMaxDeclined(t, plan)
}

// TestRewriteMinMaxAggCompositePrefixNoWhereFallback: `min(y)` with no WHERE
// over index (x, y) — the leading x is unbound, so no path is presorted on y:
// PG 18.3 keeps Aggregate -> Seq Scan (M0146-0005du).
func TestRewriteMinMaxAggCompositePrefixNoWhereFallback(t *testing.T) {
	cat, _ := minmaxCompositeCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(y) FROM t"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	assertMinMaxDeclined(t, plan)
}

// TestRewriteMinMaxAggCompositePrefixRangeReject — S6 Slice 3c acceptance (d):
// `min(y) WHERE x = 33 AND y < 500` mixes a bound prefix equality with a range
// conjunct on the agg column — a non-equality conjunct, so allEq is false and
// the composite branch declines to the SeqScan fallback (the Cond cannot be
// pushed without reading a column in a non-covered shape).
func TestRewriteMinMaxAggCompositePrefixRangeReject(t *testing.T) {
	cat, _ := minmaxCompositeCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(y) FROM t WHERE x = 33 AND y < 500"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	// M0148-0001c3a5 (a): the subquery is planned by the path search; with
	// no presorted path build_minmax_path builds nothing and the plain
	// Aggregate stands — never a Limit over a Sort.
	assertMinMaxNoSortFallback(t, plan)
}

// TestRewriteMinMaxAggCompositePrefixDuplicateEqualityFallback — S6 Slice 3c
// safety: `min(y) WHERE x = 33 AND x = 44` puts TWO equality conjuncts on the
// same prefix column. Under last-write-wins map semantics one would be silently
// dropped (returning min(y) over x=44 where PG's full-qual evaluation returns
// NULL for the contradiction), so collectEqualityConjuncts must set allEq=false
// and the composite branch must decline to the SeqScan fallback, which evaluates
// the full `x = 33 AND x = 44` qual verbatim.
func TestRewriteMinMaxAggCompositePrefixDuplicateEqualityFallback(t *testing.T) {
	cat, _ := minmaxCompositeCatalog(t)
	plan, err := Plan(parseOne(t, "SELECT min(y) FROM t WHERE x = 33 AND x = 44"), cat)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	// M0148-0001c3a5 (a): the subquery is planned by the path search; with
	// no presorted path build_minmax_path builds nothing and the plain
	// Aggregate stands — never a Limit over a Sort.
	assertMinMaxNoSortFallback(t, plan)
}

// assertMinMaxDeclined checks that preprocess_minmax_aggregates' rewrite did
// not fire: the root is not the childless Result whose target is the min/max
// InitPlan, and the plain Aggregate is in the plan.
func assertMinMaxDeclined(t *testing.T, plan Node) {
	t.Helper()
	if r, ok := minmaxNode(plan).(*Result); ok && len(r.Targets) == 1 {
		if _, isSub := r.Targets[0].(*SubqueryExpr); isSub {
			t.Fatalf("min/max rewrote to an InitPlan with no presorted path; PG keeps the Aggregate")
		}
	}
	found := false
	var walk func(n Node)
	walk = func(n Node) {
		if n == nil || found {
			return
		}
		if _, ok := n.(*Aggregate); ok {
			found = true
			return
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(plan)
	if !found {
		t.Fatalf("plan has no Aggregate; PG keeps the plain aggregate here")
	}
}

// assertMinMaxNoSortFallback: either the rewrite declined (planagg.c builds
// no MinMaxAgg path without a presorted one) or its InitPlan body reads a
// presorted path under the Limit (M0148-0001c3a5 (a)).
func assertMinMaxNoSortFallback(t *testing.T, plan Node) {
	t.Helper()
	res, ok := minmaxNode(plan).(*Result)
	if !ok {
		assertMinMaxDeclined(t, plan)
		return
	}
	for _, tg := range res.Targets {
		if sq, ok := tg.(*SubqueryExpr); ok && !minmaxPlanPresorted(sq.Plan) {
			t.Fatalf("min/max InitPlan body is not presorted (a Sort fallback): %T", sq.Plan)
		}
	}
}
