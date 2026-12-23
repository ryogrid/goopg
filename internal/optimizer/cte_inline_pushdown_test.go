package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// --- fixtures --------------------------------------------------------
//
// NOTE (C-02c): the pushInnerJoinInputQuals calls below discard the new
// (Node, bool) move returns deliberately — every fixture schema here is
// srcIdx-free (ijCol carries no SourceTableIdx), so attribution is
// incomplete, the move proof never holds, and every descent is a legacy
// copy with the residual kept. Do NOT "fix" these fixtures by adding
// identities: that would silently move them into C-02c move coverage
// (residuals dropped, Filters spliced) and every assertion below about
// kept residuals would need re-derivation.

// cipScan builds a CTE reference wired the way planScanRangeVar wires
// one for the M0125-0035 CTE-body pass: the scan carries a back-pointer
// to its plannedCTE, whose refs/inlineEligible drive the gate. The body
// is a bare two-column SeqScan — the aggregate crossing is pinned by
// the end-to-end tests below, this shape pins the plumbing.
func cipScan(refs int, eligible bool) (*CTEScan, *SeqScan) {
	body := &SeqScan{Table: &catalog.Table{Name: "t"}, schema: Schema{ijCol("y"), ijCol("cnt")}}
	ce := &plannedCTE{
		name:           "s",
		body:           body,
		schema:         Schema{ijCol("y"), ijCol("cnt")},
		refs:           refs,
		inlineEligible: eligible,
		selectOwned:    eligible,
	}
	return &CTEScan{Name: "s", Alias: "s", Child: body, schema: ce.schema, cte: ce}, body
}

// cipFindCTEScan returns the first CTE reference in the plan.
func cipFindCTEScan(n Node) *CTEScan {
	if s, ok := n.(*CTEScan); ok {
		return s
	}
	for _, c := range planChildren(n) {
		if s := cipFindCTEScan(c); s != nil {
			return s
		}
	}
	return nil
}

// cipBodyLeafFilters counts Filter-over-SeqScan pairs inside a CTE
// body — the terminal shape pushConjunctIntoSubtree leaves behind when
// a conjunct completes the descent.
func cipBodyLeafFilters(n Node) []*Filter {
	var out []*Filter
	if f, ok := n.(*Filter); ok {
		if _, leaf := f.Child.(*SeqScan); leaf {
			out = append(out, f)
		}
	}
	for _, c := range planChildren(n) {
		out = append(out, cipBodyLeafFilters(c)...)
	}
	return out
}

// --- the positive pin ------------------------------------------------

// TestCTEBodyPushSingleRef pins the M0125-0035 CTE-body arm on the
// constructed shape: a restriction on a single-reference CTE's output
// crosses the reference into the body and lands on the body's leaf,
// while — property 2 of the join pass — the residual Filter keeps its
// own copy, so a decline anywhere degrades to post-CTE filtering, never
// to a dropped qual.
func TestCTEBodyPushSingleRef(t *testing.T) {
	scan, body := cipScan(1, true)
	f := &Filter{Child: scan, Predicate: ijEq(0, "y", 1998)}
	pushQualsThroughSingleRefCTEs(f)

	bf, ok := scan.Child.(*Filter)
	if !ok {
		t.Fatalf("CTE body root is %T, want *Filter carrying the pushed qual", scan.Child)
	}
	if bf.Child != Node(body) {
		t.Errorf("pushed Filter sits above %T, want the body SeqScan", bf.Child)
	}
	if !bf.LeafLocal {
		t.Errorf("pushed Filter over a base-relation leaf must set LeafLocal (M0077-0001 convention)")
	}
	if got := columnRefIndexes(bf.Predicate); len(got) != 1 || got[0] != 0 {
		t.Errorf("pushed predicate refs = %v, want [0]", got)
	}
	// M0146-0007b: the placement over a base-relation leaf is exact, so the
	// qual MOVES — the residual keeps only the transparent true wrapper,
	// as PG's subquery_push_qual leaves no copy above the subquery.
	if !isTrueConst(f.Predicate) {
		t.Errorf("residual Filter is %v, want the true wrapper — a proven push must move", f.Predicate)
	}
	if bf.Predicate == f.Predicate {
		t.Errorf("pushed predicate aliases the residual conjunct; the remap must produce a fresh tree")
	}

	// Idempotence: the plan is re-walked once per enclosing scope, and
	// the second walk must find the conjunct already present (exprEqual
	// guard) rather than stack a duplicate.
	pushQualsThroughSingleRefCTEs(f)
	if got := len(splitAnd(bf.Predicate)); got != 1 {
		t.Errorf("after a second walk the body Filter has %d conjuncts, want 1 (idempotence)", got)
	}
}

// --- the GatherMerge crossing (R56) ----------------------------------

// TestCTEBodyPushCrossesGatherMerge pins the R56 passthrough on the
// constructed shape the worker-sort-under-GatherMerge no-split arm
// builds: Aggregate -> GatherMerge -> Sort -> SeqScan. A restriction on
// the single-reference CTE's group-key output must cross the reference,
// cross the aggregate, cross the merge boundary, and land on the body's
// leaf — while the residual Filter keeps its copy (duplicate, not move).
// Without the arm this declined at the merge boundary: TPC-DS Q78's
// three `date_dim` scans lost `Filter: (d_year = 1998)` (rows 149 ->
// 73049) on a plan whose shape is otherwise PG's own.
func TestCTEBodyPushCrossesGatherMerge(t *testing.T) {
	leaf := &SeqScan{Table: &catalog.Table{Name: "sales"}, schema: Schema{ijCol("y"), ijCol("cnt")}}
	srt := &Sort{Child: leaf}
	gm := &GatherMerge{Child: srt, WorkersPlanned: 3, schema: Schema{ijCol("y"), ijCol("cnt")}}
	agg := &Aggregate{
		Child:      gm,
		GroupExprs: []Expr{&ColumnRef{Index: 0, Name: "y", Type: catalog.Type{Name: "int4"}}},
		Aggs:       []AggregateCall{{Name: "sum", Arg: &ColumnRef{Index: 1, Name: "cnt", Type: catalog.Type{Name: "int4"}}}},
		schema:     Schema{ijCol("y"), ijCol("total")},
	}
	ce := &plannedCTE{
		name:           "s",
		body:           agg,
		schema:         Schema{ijCol("y"), ijCol("total")},
		refs:           1,
		inlineEligible: true,
		selectOwned:    true,
	}
	scan := &CTEScan{Name: "s", Alias: "s", Child: agg, schema: ce.schema, cte: ce}
	f := &Filter{Child: scan, Predicate: ijEq(0, "y", 1998)}
	pushQualsThroughSingleRefCTEs(f)

	// Walk the known chain explicitly: positional (child-of-child)
	// assertions, so a boundary that stops republishing its child
	// fails HERE rather than as a silent zero-count elsewhere. The
	// shared planChildren helper carries Gather/GatherMerge arms (see
	// its R56 note), so cipBodyLeafFilters can also see through the
	// merge boundary — the explicit walk stays primary because it
	// pins WHERE the pushed Filter lands, not just that one exists.
	if agg.Child != Node(gm) {
		t.Fatalf("aggregate child is %T, want the *GatherMerge it was built over", agg.Child)
	}
	if gm.Child != Node(srt) {
		t.Fatalf("merge child is %T, want the *Sort it was built over", gm.Child)
	}
	lf, ok := srt.Child.(*Filter)
	if !ok {
		t.Fatalf("sort child is %T, want *Filter carrying the pushed qual", srt.Child)
	}
	if lf.Child != Node(leaf) {
		t.Errorf("pushed Filter sits above %T, want the body SeqScan", lf.Child)
	}
	if !lf.LeafLocal {
		t.Errorf("pushed Filter over a base-relation leaf must set LeafLocal (M0077-0001 convention)")
	}
	if got := columnRefIndexes(lf.Predicate); len(got) != 1 || got[0] != 0 {
		t.Errorf("pushed predicate refs = %v, want [0] (sales.y)", got)
	}
	// Aggregate (grouping key), GatherMerge and Sort are exact hops: the
	// qual moves (M0146-0007b).
	if !isTrueConst(f.Predicate) {
		t.Errorf("residual Filter is %v, want the true wrapper — a proven push must move", f.Predicate)
	}

	// Freshness pin on the shared finder: planChildren must see
	// through the merge boundary this test crosses. If a later edit
	// drops the GatherMerge arm, cipBodyLeafFilters goes blind and
	// the decline-tests below would pass vacuously — this fails
	// loudly instead.
	if kids := planChildren(gm); len(kids) != 1 || kids[0] != Node(srt) {
		t.Fatalf("planChildren(GatherMerge) sees %d children, want the 1 sorted child (R56 finder arm)", len(kids))
	}
	if got := cipBodyLeafFilters(agg); len(got) != 1 || got[0] != lf {
		t.Fatalf("cipBodyLeafFilters(body) found %d leaf Filters, want the 1 pushed Filter", len(got))
	}

	// Idempotence: a second walk must find the conjunct already present
	// (exprEqual guard) rather than stack a duplicate.
	pushQualsThroughSingleRefCTEs(f)
	lf2, ok := srt.Child.(*Filter)
	if !ok {
		t.Fatalf("after a second walk the sort child is %T, want *Filter", srt.Child)
	}
	if got := len(splitAnd(lf2.Predicate)); got != 1 {
		t.Errorf("after a second walk the body Filter has %d conjuncts, want 1 (idempotence)", got)
	}
}

// --- the declines ----------------------------------------------------

// TestCTEBodyPushDeclines pins the gate's three legs. A multiply
// referenced CTE shares ONE body Node between references AND one
// executor-side CTERowCache entry, so pushing any per-reference qual in
// would filter every other reference (TPC-DS Q31's 6×-referenced `ws3`
// is the real-plan control); a body that is not a plain non-recursive
// SELECT (inlineEligible false: WITH RECURSIVE, DML bodies) never
// admits a qual; and a CTEScan built outside preplanWithClause carries
// no back-pointer at all.
func TestCTEBodyPushDeclines(t *testing.T) {
	cases := []struct {
		name string
		scan *CTEScan
	}{
		{"refs=2", func() *CTEScan { s, _ := cipScan(2, true); return s }()},
		{"not-inline-eligible", func() *CTEScan { s, _ := cipScan(1, false); return s }()},
		{"nil-backpointer", func() *CTEScan { s, _ := cipScan(1, true); s.cte = nil; return s }()},
	}
	for _, tc := range cases {
		f := &Filter{Child: tc.scan, Predicate: ijEq(0, "y", 1998)}
		pushQualsThroughSingleRefCTEs(f)
		if _, pushed := tc.scan.Child.(*Filter); pushed {
			t.Errorf("%s: qual crossed into the CTE body; the gate must decline", tc.name)
		}
	}
}

// --- EC constant derivation (the other half of the Q78 fix) ----------

// cipLeftJoin wires Filter(preds) -> Join(LEFT, l, r) whose ON clause
// is `l[0] = r[0]` (merged index leftWidth), the reduced Q78 spine:
// ss LEFT JOIN ws ON ws_sold_year = ss_sold_year.
func cipLeftJoin(l, r Node, onType string, preds ...Expr) (*Filter, *Join) {
	lw := len(l.Output())
	j := &Join{
		Type: JoinTypeLeft,
		Left: l,
		Right: r,
		Predicate: &BinaryOp{
			Op:    parser.OpEq,
			Left:  &ColumnRef{Index: 0, Name: "y", Type: catalog.Type{Name: "int4"}},
			Right: &ColumnRef{Index: lw, Name: "y", Type: catalog.Type{Name: onType}},
		},
		schema: append(append(Schema{}, l.Output()...), r.Output()...),
	}
	return &Filter{Child: j, Predicate: combineAnd(preds)}, j
}

// TestJoinEqualityConstDerivedOntoNullableSide pins the equivclass.c
// analogue: `y = 1998` on the PRESERVED side of a LEFT join whose ON
// clause equates it with the nullable side's `y` seeds a DERIVED
// `y = 1998` onto the nullable input — the one shape where touching a
// nullable side needs no nullingrels model, because a nullable row
// failing the derived constant can never match (matching requires
// y = y' = const) and the no-match null-extension it leaves behind is
// what the join produced for it anyway.
func TestJoinEqualityConstDerivedOntoNullableSide(t *testing.T) {
	ss, ws := ijCTEScan("ss"), ijCTEScan("ws")
	f, j := cipLeftJoin(ss, ws, "int4", ijEq(0, "y", 1998))
	pushInnerJoinInputQuals(f)

	lf, ok := j.Left.(*Filter)
	if !ok {
		t.Fatalf("Join.Left is %T, want *Filter with the original preserved-side qual", j.Left)
	}
	if got := columnRefIndexes(lf.Predicate); len(got) != 1 || got[0] != 0 {
		t.Errorf("preserved-side predicate refs = %v, want [0]", got)
	}
	rf, ok := j.Right.(*Filter)
	if !ok {
		t.Fatalf("Join.Right is %T, want *Filter with the DERIVED nullable-side qual", j.Right)
	}
	// Derived copy re-based into the right input's own space.
	if got := columnRefIndexes(rf.Predicate); len(got) != 1 || got[0] != 0 {
		t.Errorf("derived predicate refs = %v, want [0] (shifted by -leftWidth)", got)
	}
	// Idempotence across a re-walk: the derived conjunct must join the
	// existing Filter through the exprEqual guard, not stack.
	pushInnerJoinInputQuals(f)
	if got := len(splitAnd(rf.Predicate)); got != 1 {
		t.Errorf("after a second walk the derived Filter has %d conjuncts, want 1", got)
	}
}

// TestJoinEqualityConstDerivationDeclines pins the fail-closed bounds:
// a type-name mismatch between the equated columns declines (no
// opfamily model, so cross-type transitivity is unproven), and a
// non-constant comparison never derives.
func TestJoinEqualityConstDerivationDeclines(t *testing.T) {
	// int4 = int8 equality: original still pushes, derivation declines.
	ss, ws := ijCTEScan("ss"), ijCTEScan("ws")
	f, j := cipLeftJoin(ss, ws, "int8", ijEq(0, "y", 1998))
	pushInnerJoinInputQuals(f)
	if _, ok := j.Right.(*Filter); ok {
		t.Errorf("cross-type join equality derived a constant; type mismatch must decline")
	}
	// col = col comparison (not a constant): nothing to derive.
	ss, ws = ijCTEScan("ss"), ijCTEScan("ws")
	f, j = cipLeftJoin(ss, ws, "int4", &BinaryOp{
		Op:    parser.OpEq,
		Left:  &ColumnRef{Index: 0, Name: "y", Type: catalog.Type{Name: "int4"}},
		Right: &ColumnRef{Index: 1, Name: "cnt", Type: catalog.Type{Name: "int4"}},
	})
	pushInnerJoinInputQuals(f)
	if _, ok := j.Right.(*Filter); ok {
		t.Errorf("non-constant comparison derived onto the nullable side")
	}
}

// TestDegenerateHashKeyCoveredByFullKeyList is the successor to
// TestReselectDegenerateHashKey, which pinned the M0125-0035b workaround
// pass that M0127-P2.2 retired.
//
// The shape is the same one: qual placement pins `y = 1998` on BOTH inputs
// of a hash join keyed on y, so the whole build side used to share one
// bucket and every probe walked it end to end (Q78's top spine, 245k × 30k
// entries). The old pass moved the single key off the pinned column. The
// fix is now structural — the executor keys on EVERY equi-pair, so `cnt`
// spreads the buckets whether or not `y` is pinned — and what must be
// pinned is that the executor's key plan actually contains both pairs, in
// the pinned case and the unpinned one alike.
func TestDegenerateHashKeyCoveredByFullKeyList(t *testing.T) {
	mk := func(pinned bool) *Join {
		ss, ws := ijCTEScan("ss"), ijCTEScan("ws")
		var l, r Node = ss, ws
		if pinned {
			l = &Filter{Child: ss, Predicate: ijEq(0, "y", 1998)}
			r = &Filter{Child: ws, Predicate: ijEq(0, "y", 1998)}
		}
		col := func(idx int, name string) *ColumnRef {
			return &ColumnRef{Index: idx, Name: name, Type: catalog.Type{Name: "int4"}}
		}
		return &Join{
			Type: JoinTypeLeft,
			Algo: JoinAlgoHash,
			Left: l,
			Right: r,
			Predicate: combineAnd([]Expr{
				&BinaryOp{Op: parser.OpEq, Left: col(0, "y"), Right: col(2, "y")},
				&BinaryOp{Op: parser.OpEq, Left: col(1, "cnt"), Right: col(3, "cnt")},
			}),
			LeftKey:  col(0, "y"),
			RightKey: col(2, "y"),
			schema:   append(append(Schema{}, ss.Output()...), ws.Output()...),
		}
	}

	for _, pinned := range []bool{true, false} {
		j := mk(pinned)
		fillOneJoinHashKeys(j, nil)
		ek := j.ExecHashKeyPlan()
		if len(ek.Keys) != 2 {
			t.Fatalf("pinned=%v: executor keys on %d pair(s), want both (y, cnt): %+v",
				pinned, len(ek.Keys), ek.Keys)
		}
		gotIdx := [][2]int{}
		for _, k := range ek.Keys {
			l, lok := k.Left.(*ColumnRef)
			r, rok := k.Right.(*ColumnRef)
			if !lok || !rok {
				t.Fatalf("pinned=%v: non-ColumnRef key pair %+v", pinned, k)
			}
			gotIdx = append(gotIdx, [2]int{l.Index, r.Index})
		}
		want := [][2]int{{0, 2}, {1, 3}}
		for i := range want {
			if gotIdx[i] != want[i] {
				t.Errorf("pinned=%v: key pair %d = %v, want %v", pinned, i, gotIdx[i], want[i])
			}
		}
		// Both equalities are now enforced by the hash itself, so the
		// per-match residual has nothing left to evaluate — the second
		// half of what P2.2 buys (the first being bucket spread).
		if res := ek.Residual; res != nil {
			t.Errorf("pinned=%v: residual should be empty once both equalities are keys, got %v", pinned, res)
		}
		// The lead pair is unchanged: P2.2 adds keys, it does not re-pick.
		if lk, _ := j.LeftKey.(*ColumnRef); lk == nil || lk.Index != 0 {
			t.Errorf("pinned=%v: lead key moved: LeftKey=%v", pinned, j.LeftKey)
		}
	}
}

// --- end-to-end through Plan() ---------------------------------------

// cipCatalog builds the reduced Q78 relation.
func cipCatalog(t *testing.T) catalog.Catalog {
	t.Helper()
	c := catalog.NewInMemory()
	if _, err := c.CreateTable(parser.ObjectName{Name: "sales"}, []catalog.Column{
		{Name: "y", Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		{Name: "cnt", Type: catalog.Type{Name: "int4"}, Ordinal: 1},
	}); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestCTEBodyPushEndToEndGroupKey runs the reduced TPC-DS Q78 shape
// through the real pipeline: the restriction names a GROUP BY key of a
// single-reference aggregating CTE, so it must cross the reference,
// cross the aggregate (restricting a group key removes whole groups
// and leaves every surviving group's membership untouched — PG
// qual_is_pushdown_safe), and reach the body's base scan. This is the
// placement pin too: plannedCTE.refs is final only at Plan()'s tail.
func TestCTEBodyPushEndToEndGroupKey(t *testing.T) {
	sql := `WITH s AS (SELECT y, sum(cnt) AS total FROM sales GROUP BY y)
	        SELECT total FROM s WHERE y = 1998`
	plan, err := Plan(parseOne(t, sql), cipCatalog(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// M0146-0005bn: the single reference is now planned as the derived
	// table inline_cte makes of it, with the qual in its HAVING before
	// planning (subquerypushqual_ast.go) — so there may be no CTEScan, and
	// the qual reaches the leaf either way.
	var root Node = plan
	if scan := cipFindCTEScan(plan); scan != nil {
		root = scan.Child
	}
	lf := cipBodyLeafFilters(root)
	if len(lf) != 1 {
		t.Fatalf("body has %d leaf Filters, want 1 (the pushed group-key qual):\n%s", len(lf), plan)
	}
	if got := columnRefIndexes(lf[0].Predicate); len(got) != 1 || got[0] != 0 {
		t.Errorf("pushed body predicate refs = %v, want [0] (sales.y)", got)
	}
}

// TestCTEBodyPushEndToEndDeclinesMultiRef is the Q31 control: the same
// CTE referenced twice must keep both per-reference restrictions on the
// reference side, and the shared body must stay clean.
func TestCTEBodyPushEndToEndDeclinesMultiRef(t *testing.T) {
	sql := `WITH s AS (SELECT y, sum(cnt) AS total FROM sales GROUP BY y)
	        SELECT a.total FROM s a, s b
	        WHERE a.y = b.y AND a.y = 1998 AND b.y = 1998`
	plan, err := Plan(parseOne(t, sql), cipCatalog(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	scan := cipFindCTEScan(plan)
	if scan == nil {
		t.Fatalf("no CTE reference in plan:\n%s", plan)
	}
	if lf := cipBodyLeafFilters(scan.Child); len(lf) != 0 {
		t.Errorf("shared body of a 2-reference CTE carries %d pushed Filter(s); refs>1 must decline:\n%s", len(lf), plan)
	}
}

// TestCTEBodyPushEndToEndDeclinesAggOutput pins the safety boundary
// inside the body: a restriction on the AGGREGATE RESULT column cannot
// cross below the aggregate (it would remove member rows and change
// surviving groups' values, not just remove groups).
func TestCTEBodyPushEndToEndDeclinesAggOutput(t *testing.T) {
	sql := `WITH s AS (SELECT y, sum(cnt) AS total FROM sales GROUP BY y)
	        SELECT y FROM s WHERE total = 5`
	plan, err := Plan(parseOne(t, sql), cipCatalog(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	scan := cipFindCTEScan(plan)
	if scan == nil {
		t.Fatalf("no CTE reference in plan:\n%s", plan)
	}
	if lf := cipBodyLeafFilters(scan.Child); len(lf) != 0 {
		t.Errorf("aggregate-output qual crossed below the aggregate (%d body Filter(s)):\n%s", len(lf), plan)
	}
}

// TestCTEInlinableFollowsInlineCTEGate pins M0146-0007: plannedCTE.inlinable
// is SS_process_ctes' inline_cte gate — one reference, a plain SELECT body
// owned by a SELECT, not MATERIALIZED, no volatile function. Each decline
// keeps the CTE as a materialised CTE Scan (and keeps quals out of its
// body), as PG does.
func TestCTEInlinableFollowsInlineCTEGate(t *testing.T) {
	base := func() *plannedCTE {
		return &plannedCTE{name: "s", refs: 1, inlineEligible: true, selectOwned: true}
	}
	if !base().inlinable() {
		t.Fatal("a single-reference plain SELECT CTE must inline")
	}
	cases := map[string]func(*plannedCTE){
		"two references":     func(e *plannedCTE) { e.refs = 2 },
		"MATERIALIZED":       func(e *plannedCTE) { e.materialized = "materialized" },
		"volatile body":      func(e *plannedCTE) { e.volatile = true },
		"DML-owned WITH":     func(e *plannedCTE) { e.selectOwned = false },
		"recursive/DML body": func(e *plannedCTE) { e.inlineEligible = false },
	}
	for name, mut := range cases {
		e := base()
		mut(e)
		if e.inlinable() {
			t.Errorf("%s: must not inline", name)
		}
	}
	e := base()
	e.materialized = "not materialized"
	if !e.inlinable() {
		t.Error("NOT MATERIALIZED with one reference must inline")
	}
	var nilScan *CTEScan
	if nilScan.Inlined() || (&CTEScan{}).Inlined() {
		t.Error("a scan without a WITH-list entry is never inlined")
	}
}

// isTrueConst reports whether e is the literal TRUE the pass leaves behind
// when every conjunct moved.
func isTrueConst(e Expr) bool {
	b, ok := e.(*BooleanConst)
	return ok && b.Value
}

// TestCTEBodyPushGroupingSetsKeepsCopy pins M0146-0007b's grouping-sets
// exception: a grouping-sets aggregate emits rollup rows whose key is NULL,
// which only the residual copy rejects, so crossing it plants the qual
// below but must keep the copy above.
func TestCTEBodyPushGroupingSetsKeepsCopy(t *testing.T) {
	leaf := &SeqScan{Table: &catalog.Table{Name: "sales"}, schema: Schema{ijCol("y"), ijCol("cnt")}}
	agg := &Aggregate{
		Child:        leaf,
		GroupExprs:   []Expr{&ColumnRef{Index: 0, Name: "y", Type: catalog.Type{Name: "int4"}}},
		Aggs:         []AggregateCall{{Name: "sum", Arg: &ColumnRef{Index: 1, Name: "cnt", Type: catalog.Type{Name: "int4"}}}},
		GroupingSets: [][]int{{0}, {}},
		schema:       Schema{ijCol("y"), ijCol("total")},
	}
	ce := &plannedCTE{name: "s", body: agg, schema: Schema{ijCol("y"), ijCol("total")},
		refs: 1, inlineEligible: true, selectOwned: true}
	scan := &CTEScan{Name: "s", Alias: "s", Child: agg, schema: ce.schema, cte: ce}
	f := &Filter{Child: scan, Predicate: ijEq(0, "y", 1998)}
	pushQualsThroughSingleRefCTEs(f)
	if _, ok := agg.Child.(*Filter); !ok {
		t.Fatalf("aggregate child is %T, want the planted *Filter", agg.Child)
	}
	if isTrueConst(f.Predicate) || len(splitAnd(f.Predicate)) != 1 {
		t.Errorf("residual Filter is %v, want the original conjunct kept (copy, not move)", f.Predicate)
	}
}

// TestPushConjunctProjectArmCTEMoveProof pins M0146-0007b's narrow opening
// of pushConjunctTraced's *Project arm: a descent from a CTE residual
// (cteMove) keeps the move proof across a projection when every ColumnRef
// is named — the positional name check then ran on both hops. The join
// pass (cteMove unset) and an unnamed ref both stay placement-only.
func TestPushConjunctProjectArmCTEMoveProof(t *testing.T) {
	build := func() *Project {
		leaf := &SeqScan{Table: &catalog.Table{Name: "t"}, schema: Schema{ijCol("y"), ijCol("cnt")}}
		return &Project{Child: leaf,
			Targets: []Expr{&ColumnRef{Index: 0, Name: "y", Type: catalog.Type{Name: "int4"}}},
			schema:  Schema{ijCol("y")}}
	}
	cases := []struct {
		name       string
		cteMove    bool
		unnamed    bool
		wantProven bool
	}{
		{"CTE path, named refs", true, false, true},
		{"join pass", false, false, false},
		{"CTE path, unnamed ref", true, true, false},
	}
	for _, tc := range cases {
		c := ijEq(0, "y", 1998)
		if tc.unnamed {
			walkExprTree(c, func(e Expr) {
				if cr, ok := e.(*ColumnRef); ok {
					cr.Name = ""
				}
			})
		}
		st := &pushTrace{proven: true, cteMove: tc.cteMove}
		if _, ok := pushConjunctTraced(build(), c, st); !ok {
			t.Fatalf("%s: the push itself must succeed", tc.name)
		}
		if st.proven != tc.wantProven {
			t.Errorf("%s: proven = %v, want %v", tc.name, st.proven, tc.wantProven)
		}
	}
}

// nliFixture builds INNER NestedLoopIndexJoin(outer ws(ws_item, ws_date),
// inner IndexScan dd(d_date, d_year)) with source identities 1 and 2 — the
// reduced shape of TPC-DS Q78's `ws` CTE body.
func nliFixture(jt JoinType) (*NestedLoopIndexJoin, *SeqScan, *IndexScan) {
	src := func(name string, idx int16) SchemaColumn {
		return SchemaColumn{Name: name, Type: catalog.Type{Name: "int4"}, SourceTableIdx: idx}
	}
	outer := &SeqScan{Table: &catalog.Table{Name: "ws"}, schema: Schema{src("ws_item", 1), src("ws_date", 1)}}
	inner := &IndexScan{Table: &catalog.Table{Name: "dd"}, schema: Schema{src("d_date", 2), src("d_year", 2)}}
	schema := append(append(Schema{}, outer.schema...), inner.schema...)
	return &NestedLoopIndexJoin{Type: jt, Outer: outer, Inner: inner, schema: schema}, outer, inner
}

func nliRef(idx int, name string, srcIdx int16) Expr {
	return &BinaryOp{Op: parser.OpEq,
		Left:  &ColumnRef{Index: idx, Name: name, Type: catalog.Type{Name: "int4"}, SourceTableIdx: srcIdx},
		Right: &IntegerConst{Value: 1998}}
}

// TestPushConjunctIntoNLI pins M0146-0007c: on a CTE-path descent an
// inner-only conjunct of an INNER NestedLoopIndexJoin joins the probe's
// Cond (PG's `Filter:` on the inner Index Scan) with the move proof intact,
// an outer-only one descends into Outer, and a mixed reference, an inner
// reference under LEFT, or a join-pass descent (cteMove unset) declines.
func TestPushConjunctIntoNLI(t *testing.T) {
	j, _, inner := nliFixture(JoinTypeInner)
	st := &pushTrace{proven: true, cteMove: true}
	if _, ok := pushConjunctTraced(j, nliRef(3, "d_year", 2), st); !ok {
		t.Fatal("inner-only conjunct must place")
	}
	if inner.Cond == nil || !st.proven {
		t.Fatalf("inner probe Cond = %v, proven = %v; want the conjunct and a kept proof", inner.Cond, st.proven)
	}
	if got := columnRefIndexes(inner.Cond); len(got) != 1 || got[0] != 1 {
		t.Errorf("probe Cond refs = %v, want [1] (scan-local d_year)", got)
	}

	j, outer, _ := nliFixture(JoinTypeInner)
	st = &pushTrace{proven: true, cteMove: true}
	if _, ok := pushConjunctTraced(j, nliRef(0, "ws_item", 1), st); !ok || !st.proven {
		t.Fatalf("outer-only conjunct: ok=%v proven=%v", ok, st.proven)
	}
	if f, isF := j.Outer.(*Filter); !isF || f.Child != Node(outer) {
		t.Errorf("outer side is %T, want a Filter over the outer scan", j.Outer)
	}

	mixed := &BinaryOp{Op: parser.OpEq,
		Left:  &ColumnRef{Index: 0, Name: "ws_item", SourceTableIdx: 1},
		Right: &ColumnRef{Index: 3, Name: "d_year", SourceTableIdx: 2}}
	j, _, _ = nliFixture(JoinTypeInner)
	if _, ok := pushConjunctTraced(j, mixed, &pushTrace{proven: true, cteMove: true}); ok {
		t.Error("a conjunct spanning both sides must decline")
	}
	j, _, _ = nliFixture(JoinTypeLeft)
	if _, ok := pushConjunctTraced(j, nliRef(3, "d_year", 2), &pushTrace{proven: true, cteMove: true}); ok {
		t.Error("an inner reference under LEFT (nullable side) must decline")
	}
	j, _, _ = nliFixture(JoinTypeInner)
	if _, ok := pushConjunctTraced(j, nliRef(3, "d_year", 2), &pushTrace{proven: true}); ok {
		t.Error("the join pass (cteMove unset) keeps its NLI decline")
	}
}
