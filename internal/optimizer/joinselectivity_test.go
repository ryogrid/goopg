package optimizer

// M0127-P5.6-a — the join-selectivity substrate (joinselectivity.go).
//
// These tests were written as the whole falsifiable surface of the slice, when
// nothing called it (`sizeJoinRel` had no production implementation until
// P5.6-b, and `GOOPG_PGSHAPED_DP` was OFF). Both conditions are gone: P5.6-b
// landed the builder and P5.9 flipped the flag ON by default (2026-08-06), so
// plans, costs and row counts in the repository DO move if any of it is wrong.
// What they pin, in order: each branch of PG's
// `get_variable_numdistinct` ladder; that `eqjoinsel` divides by the LARGER of
// the two ndistincts and applies both null fractions; that an operand resolves
// to its statistics by column NAME rather than by the clause-space `Index`;
// and that the clause dispatcher sends an equality to eqjoinsel even when it is
// not a two-sided equijoin.

import (
	"math"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// jsTable builds a one-table catalog entry with positional statistics over its
// columns. `rowCount` is the RAW row count ANALYZE measured.
func jsTable(t *testing.T, c catalog.Catalog, name string, cols []catalog.Column, rowCount int64, stats ...catalog.ColumnStats) *catalog.Table {
	t.Helper()
	tbl, err := c.CreateTable(parser.ObjectName{Name: name}, cols)
	if err != nil {
		t.Fatal(err)
	}
	tbl.Stats = &catalog.TableStats{RowCount: rowCount, Columns: stats, Analyzed: true}
	return tbl
}

// jsCtx is a two-relation search whose rel 0 is `orders` and rel 1 is
// `lineitem`, both analysed. Only `relInfos` matters to this slice — the level
// lists and pathlists belong to the enumerator, which is not under test here.
func jsCtx(t *testing.T) *searchCtx {
	t.Helper()
	c := catalog.NewInMemory()
	orders := jsTable(t, c, "orders", []catalog.Column{
		{Name: "o_orderkey", Type: catalog.Type{Name: "int4"}},
		{Name: "o_custkey", Type: catalog.Type{Name: "int4"}},
	}, 1500000,
		catalog.ColumnStats{NDistinctFrac: 1.0},
		catalog.ColumnStats{NDistinctFrac: 0.1},
	)
	lineitem := jsTable(t, c, "lineitem", []catalog.Column{
		{Name: "l_orderkey", Type: catalog.Type{Name: "int4"}},
		{Name: "l_partkey", Type: catalog.Type{Name: "int4"}},
	}, 6000000,
		catalog.ColumnStats{NDistinctFrac: 0.25},
		catalog.ColumnStats{NDistinct: 20000},
	)
	s, err := newSearchCtx(2, defaultCostParams(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s.relInfos = []baseRelInfo{
		{table: orders, baseRows: 1500000},
		{table: lineitem, baseRows: 6000000},
	}
	return s
}

// jsCol is a clause operand as the search carries it: a `*ColumnRef` in the
// pre-search concatenation's coordinate space, so its `Index` is a GLOBAL
// offset that has nothing to do with the base table's column order.
func jsCol(index int, name string) *ColumnRef {
	return &ColumnRef{Index: index, Name: name, Type: catalog.Type{Name: "int4"}}
}

// TestGetVariableNumDistinctAbsoluteWins: a positive `stadistinct` is returned
// as-is and never scaled — PG returns before it ever looks at the relation's
// size (selfuncs.c). goopg reaches the positive case through `NDistinct` with
// no `NDistinctFrac` beside it.
func TestGetVariableNumDistinctAbsoluteWins(t *testing.T) {
	v := joinVarStats{stats: &catalog.ColumnStats{NDistinct: 42}, tuples: 6000000}
	nd, isDefault := getVariableNumDistinct(v)
	if nd != 42 || isDefault {
		t.Fatalf("nd=%v isDefault=%v; want 42, false (the absolute statistic, unscaled)", nd, isDefault)
	}
}

// TestGetVariableNumDistinctRelativeScales: a negative `stadistinct` is a
// FRACTION of the relation's raw rows, so it scales with the table. This is the
// branch that matters at TPC-H scale — a sampled absolute count saturates
// around 30,000 while the true distinct count of `l_orderkey` is in the
// millions (bushy.go:1031's finding, reached here through PG's own ladder).
func TestGetVariableNumDistinctRelativeScales(t *testing.T) {
	v := joinVarStats{stats: &catalog.ColumnStats{NDistinctFrac: 0.25}, tuples: 6000000}
	nd, isDefault := getVariableNumDistinct(v)
	if nd != 1500000 || isDefault {
		t.Fatalf("nd=%v isDefault=%v; want 1.5e6, false", nd, isDefault)
	}
}

// TestGetVariableNumDistinctFractionBeatsCount: when goopg has stored both
// halves of what upstream packs into one signed float, the FRACTION is the one
// that speaks. The assertion is against `ColumnStats.StaDistinct` rather than
// against a literal because the whole point of that method is that the
// estimator and the two catalog paths publishing `stadistinct` to the user
// agree; a test that hard-coded the answer here would still pass if one of them
// changed.
func TestGetVariableNumDistinctFractionBeatsCount(t *testing.T) {
	cs := catalog.ColumnStats{NDistinct: 30000, NDistinctFrac: 0.25}
	if sd := cs.StaDistinct(); sd != -0.25 {
		t.Fatalf("StaDistinct()=%v; want -0.25 (the fraction, in PG's negative convention)", sd)
	}
	nd, _ := getVariableNumDistinct(joinVarStats{stats: &cs, tuples: 6000000})
	if nd != 1500000 {
		t.Fatalf("nd=%v; want 1.5e6 — the saturated sample count 30000 must not win", nd)
	}
}

// TestGetVariableNumDistinctNoStatsLadder: the three statistic-free branches.
// A small relation is assumed all-distinct (an estimate that cannot be off by
// more than the relation's own size); a large one falls to the constant; an
// unsized one falls to the constant without consulting anything.
func TestGetVariableNumDistinctNoStatsLadder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tuples    float64
		wantND    float64
		wantIsDef bool
	}{
		{"small relation: every row distinct", 50, 50, false},
		{"large relation: DEFAULT_NUM_DISTINCT", 6000000, defaultNumDistinct, true},
		{"unknown size: DEFAULT_NUM_DISTINCT", 0, defaultNumDistinct, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nd, isDefault := getVariableNumDistinct(joinVarStats{tuples: tc.tuples})
			if nd != tc.wantND || isDefault != tc.wantIsDef {
				t.Fatalf("nd=%v isDefault=%v; want %v, %v", nd, isDefault, tc.wantND, tc.wantIsDef)
			}
		})
	}
}

// TestGetVariableNumDistinctBoolean: PG's BOOLOID arm. A boolean column has two
// values whether or not it has ever been analysed, so it must not be estimated
// at 200 — which would under-estimate a join on it by 100×.
func TestGetVariableNumDistinctBoolean(t *testing.T) {
	nd, isDefault := getVariableNumDistinct(joinVarStats{tuples: 6000000, isBool: true})
	if nd != 2 || isDefault {
		t.Fatalf("nd=%v isDefault=%v; want 2, false", nd, isDefault)
	}
}

// TestEqJoinSelectivityDividesByLargerND is the central property. The estimate
// is the MINIMUM of two upper bounds — (1-nf)(1-nf)/nd1 and .../nd2 — so the
// LARGER nd goes in the denominator. Getting this backwards would not fail
// loudly; it would over-estimate every joinrel by the ratio of the two
// ndistincts, which at TPC-H scale is four orders of magnitude.
func TestEqJoinSelectivityDividesByLargerND(t *testing.T) {
	small := joinVarStats{stats: &catalog.ColumnStats{NDistinct: 10}, tuples: 1000}
	large := joinVarStats{stats: &catalog.ColumnStats{NDistinct: 1000}, tuples: 1000}
	want := 1.0 / 1000.0
	if got := eqJoinSelectivity(small, large); math.Abs(got-want) > 1e-12 {
		t.Fatalf("selectivity=%v; want %v (1/max(10,1000))", got, want)
	}
	// Symmetric: the operand order of a clause is a syntactic accident and
	// must not change the joinrel's size.
	if got := eqJoinSelectivity(large, small); math.Abs(got-want) > 1e-12 {
		t.Fatalf("reversed selectivity=%v; want %v — eqjoinsel must be symmetric", got, want)
	}
}

// TestEqJoinSelectivityAppliesBothNullFractions: NULLs never match under an
// equality, so each side's non-null fraction multiplies the estimate.
func TestEqJoinSelectivityAppliesBothNullFractions(t *testing.T) {
	l := joinVarStats{stats: &catalog.ColumnStats{NDistinct: 100, NullFrac: 0.5}, tuples: 1000}
	r := joinVarStats{stats: &catalog.ColumnStats{NDistinct: 100, NullFrac: 0.2}, tuples: 1000}
	want := 0.5 * 0.8 / 100.0
	if got := eqJoinSelectivity(l, r); math.Abs(got-want) > 1e-12 {
		t.Fatalf("selectivity=%v; want %v ((1-0.5)(1-0.2)/100)", got, want)
	}
}

// TestEqJoinSelectivityUnknownVarsGiveDefaultEqSel: two operands PG cannot
// describe land on 1/DEFAULT_NUM_DISTINCT, which IS upstream's DEFAULT_EQ_SEL.
// The assertion is written against goopg's own `defaultEqSelectivity` constant
// to pin that the two agree: an unanalysed join and an unanalysable one must
// not be charged two different "we don't know" numbers.
func TestEqJoinSelectivityUnknownVarsGiveDefaultEqSel(t *testing.T) {
	got := eqJoinSelectivity(joinVarStats{}, joinVarStats{})
	if math.Abs(got-defaultEqSelectivity) > 1e-12 {
		t.Fatalf("selectivity=%v; want DEFAULT_EQ_SEL %v", got, defaultEqSelectivity)
	}
}

// TestExamineJoinVarResolvesByNameNotIndex is the coordinate-space guard. The
// search's clauses are written in the pre-search CONCATENATION's space, so a
// `ColumnRef.Index` of 3 is the fourth column of `orders ++ lineitem`, not the
// fourth column of `lineitem`. Resolving positionally would read the wrong
// column's statistics — or, as here, none at all — and the join estimate would
// change merely because the relation moved in the FROM list.
func TestExamineJoinVarResolvesByNameNotIndex(t *testing.T) {
	s := jsCtx(t)
	// `l_partkey` is lineitem's column 1, but column 3 of the concatenation.
	v := s.examineJoinVar(jsCol(3, "l_partkey"), relsetOf(1))
	if v.stats == nil {
		t.Fatal("l_partkey did not resolve; a positional read of Index=3 would look like this")
	}
	if v.stats.NDistinct != 20000 {
		t.Fatalf("resolved NDistinct=%d; want 20000 (l_partkey's, not l_orderkey's)", v.stats.NDistinct)
	}
	if v.tuples != 6000000 {
		t.Fatalf("tuples=%v; want lineitem's RAW row count 6e6", v.tuples)
	}
}

// TestExamineJoinVarRejectsMultiRelOperand: `b.y + c.z` has no single relation
// whose statistics could describe it, which is exactly the state PG leaves
// `vardata->rel` NULL for. The unresolved answer is correct, not a failure —
// but it must be UNRESOLVED rather than attributed to whichever relation
// happens to be lowest in the relset.
func TestExamineJoinVarRejectsMultiRelOperand(t *testing.T) {
	s := jsCtx(t)
	v := s.examineJoinVar(jsCol(0, "o_orderkey"), relsetOf(0)|relsetOf(1))
	if v.stats != nil || v.tuples != 0 {
		t.Fatalf("a two-rel operand resolved to %+v; want the unresolved zero value", v)
	}
}

// TestExamineJoinVarSubqueryLeafIsUnresolved: `buildInitialRels` admits every
// FROM item, so a search relation need not have a catalog table behind it. Such
// a rel has no per-column statistics to read — stats stays nil and the
// distinct count still falls to the default — but the leaf's own row count
// does apply: PG's examine_variable assigns `vardata->rel = find_base_rel`
// unconditionally for a Var operand (selfuncs.c:5331), so `tuples` is the
// leaf's estimate (M0146-0009e). Here 900 >= DEFAULT_NUM_DISTINCT, so the
// ndistinct answer is unchanged; below the constant the leaf's size wins.
func TestExamineJoinVarSubqueryLeafIsUnresolved(t *testing.T) {
	s := jsCtx(t)
	s.relInfos[1] = baseRelInfo{baseRows: 900}
	v := s.examineJoinVar(jsCol(3, "sub_col"), relsetOf(1))
	if v.stats != nil || v.tuples != 900 {
		t.Fatalf("a table-less rel resolved to %+v; want stats=nil tuples=900 (leaf rel->tuples)", v)
	}
	if nd, isDefault := getVariableNumDistinct(v); nd != defaultNumDistinct || !isDefault {
		t.Fatalf("nd=%v isDefault=%v; want the default", nd, isDefault)
	}
}

// jsEqui is `orders.o_custkey = lineitem.l_orderkey` in the search's canonical
// two-sided form, with the operands NAMED — an unnamed `col(i)` operand would
// make every name-resolution assertion below pass vacuously.
func jsEqui(op parser.OpCode) *restrictInfo {
	l, r := jsCol(1, "o_custkey"), jsCol(2, "l_orderkey")
	return &restrictInfo{
		clause:      &BinaryOp{Op: op, Left: l, Right: r},
		relids:      relsetOf(0) | relsetOf(1),
		leftKey:     l,
		rightKey:    r,
		leftRelids:  relsetOf(0),
		rightRelids: relsetOf(1),
		isEquijoin:  true,
		ecID:        noEquivClass,
	}
}

// TestJoinClauseSelectivityEquijoin: the canonical case end to end.
// o_custkey has 0.1 × 1.5e6 = 150,000 distinct; l_orderkey 0.25 × 6e6 =
// 1,500,000; the larger one is the divisor.
func TestJoinClauseSelectivityEquijoin(t *testing.T) {
	s := jsCtx(t)
	want := 1.0 / 1500000.0
	if got := s.joinClauseSelectivity(jsEqui(parser.OpEq)); math.Abs(got-want) > 1e-15 {
		t.Fatalf("selectivity=%v; want %v", got, want)
	}
}

// TestJoinClauseSelectivityNotEqual is `neqjoinsel`'s inner-join arm: one minus
// the negator's selectivity. A `<>` join qual is very nearly unrestrictive, and
// charging it the equality's selectivity instead would under-estimate the
// joinrel by six orders of magnitude at this scale.
func TestJoinClauseSelectivityNotEqual(t *testing.T) {
	s := jsCtx(t)
	want := 1.0 - 1.0/1500000.0
	if got := s.joinClauseSelectivity(jsEqui(parser.OpNe)); math.Abs(got-want) > 1e-15 {
		t.Fatalf("selectivity=%v; want %v", got, want)
	}
}

// TestJoinClauseSelectivityInequality: PG has no join-selectivity model for an
// ordering comparison — `scalarltjoinsel` is a one-line return of
// DEFAULT_INEQ_SEL — so neither has goopg, and it must not silently reuse the
// equality path just because the operands happen to be two columns.
func TestJoinClauseSelectivityInequality(t *testing.T) {
	s := jsCtx(t)
	for _, op := range []parser.OpCode{parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe} {
		if got := s.joinClauseSelectivity(jsEqui(op)); got != defaultIneqJoinSel {
			t.Fatalf("op %v: selectivity=%v; want DEFAULT_INEQ_SEL %v", op, got, defaultIneqJoinSel)
		}
	}
}

// TestJoinClauseSelectivityNonEquijoinEqualityStillUsesEqjoinsel is the
// dispatch distinction spelled out. `a.x = b.y + c.z` is an equality with NO
// two-sided operand split, so `isEquijoin` is false and it can key no hash
// join — but it is still an equality, and PG still prices it with eqjoinsel.
// Treating it as an unhandled clause would charge 0.5 where upstream charges
// 0.005: a 100× over-estimate of every joinrel above it.
func TestJoinClauseSelectivityNonEquijoinEqualityStillUsesEqjoinsel(t *testing.T) {
	s := jsCtx(t)
	ri := &restrictInfo{
		clause: &BinaryOp{
			Op:    parser.OpEq,
			Left:  jsCol(1, "o_custkey"),
			Right: &BinaryOp{Op: parser.OpAdd, Left: jsCol(2, "l_orderkey"), Right: jsCol(3, "l_partkey")},
		},
		relids: relsetOf(0) | relsetOf(1),
		ecID:   noEquivClass,
	}
	got := s.joinClauseSelectivity(ri)
	if math.Abs(got-defaultEqSelectivity) > 1e-12 {
		t.Fatalf("selectivity=%v; want DEFAULT_EQ_SEL %v, not the unhandled-clause %v",
			got, defaultEqSelectivity, defaultUnhandledClauseSel)
	}
}

// TestJoinClauseSelectivityUnhandledShapes: a clause that is not a binary
// comparison at all, and the nil guards. PG's `clause_selectivity_ext`
// initialises its answer to 0.5 for exactly this case.
func TestJoinClauseSelectivityUnhandledShapes(t *testing.T) {
	s := jsCtx(t)
	for _, tc := range []struct {
		name string
		ri   *restrictInfo
	}{
		{"nil restrictInfo", nil},
		{"no clause expression", &restrictInfo{relids: relsetOf(0) | relsetOf(1), ecID: noEquivClass}},
		{"non-comparison operator", &restrictInfo{
			clause: &BinaryOp{Op: parser.OpAdd, Left: jsCol(1, "o_custkey"), Right: jsCol(2, "l_orderkey")},
			relids: relsetOf(0) | relsetOf(1), ecID: noEquivClass,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.joinClauseSelectivity(tc.ri); got != defaultUnhandledClauseSel {
				t.Fatalf("selectivity=%v; want %v", got, defaultUnhandledClauseSel)
			}
		})
	}
}

// TestClampSelectivity: the range clamp, and the NaN arm. A NaN selectivity
// would propagate into every joinrel above it and compare false against every
// cost, which disables `add_path`'s pruning silently instead of producing a
// visibly wrong plan — so it is mapped to the same "no idea" constant an
// unhandled clause gets.
func TestClampSelectivity(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{
		{-0.5, 0},
		{0, 0},
		{0.25, 0.25},
		{1, 1},
		{1.5, 1},
		{math.NaN(), defaultUnhandledClauseSel},
	} {
		if got := clampSelectivity(tc.in); got != tc.want {
			t.Fatalf("clampSelectivity(%v)=%v; want %v", tc.in, got, tc.want)
		}
	}
}

// TestEqJoinSelectivityIsDefaultFollowsTheDenominator (M0127-P5.6-c): the
// "this factor is a guess" bit belongs to the side whose ndistinct actually
// divided, not to the disjunction of both operands.
//
// The middle case is the one that matters. An equality between a column with a
// million measured distinct values and an unanalysed one divides by the
// million; the unanalysed operand contributed nothing to the answer, so calling
// the estimate a default would make `calcJoinrelSize` cap a number it has every
// reason to trust (04 §3.3).
func TestEqJoinSelectivityIsDefaultFollowsTheDenominator(t *testing.T) {
	measuredBig := joinVarStats{stats: &catalog.ColumnStats{NDistinct: 1000000}, tuples: 6000000}
	measuredSmall := joinVarStats{stats: &catalog.ColumnStats{NDistinct: 5}, tuples: 6000000}
	unanalysed := joinVarStats{tuples: 6000000} // -> DEFAULT_NUM_DISTINCT

	for _, tc := range []struct {
		what          string
		v1, v2        joinVarStats
		wantSel       float64
		wantIsDefault bool
	}{
		{"both unanalysed", unanalysed, unanalysed, 1.0 / defaultNumDistinct, true},
		{"measured wins the denominator", measuredBig, unanalysed, 1.0 / 1000000.0, false},
		{"the default wins the denominator", measuredSmall, unanalysed, 1.0 / defaultNumDistinct, true},
		{"both measured", measuredBig, measuredSmall, 1.0 / 1000000.0, false},
	} {
		sel, isDefault := eqJoinSelectivityExt(tc.v1, tc.v2)
		if math.Abs(sel-tc.wantSel) > 1e-15 || isDefault != tc.wantIsDefault {
			t.Fatalf("%s: sel=%v isdefault=%v; want %v / %v", tc.what, sel, isDefault, tc.wantSel, tc.wantIsDefault)
		}
	}
}

// jsBucketClause builds a one-clause search whose INNER side (rel 1) carries
// the statistics under test on its single column `k`. `filteredRows` is the
// post-qual row count PG's rows/tuples scaling reads; pass it equal to
// baseRows for an unfiltered relation.
func jsBucketClause(t *testing.T, stats catalog.ColumnStats, baseRows, filteredRows int64) (*searchCtx, []*restrictInfo) {
	t.Helper()
	c := catalog.NewInMemory()
	outer := jsTable(t, c, "bkt_outer", []catalog.Column{
		{Name: "k", Type: catalog.Type{Name: "int4"}},
	}, 1000, catalog.ColumnStats{NDistinct: 1000})
	inner := jsTable(t, c, "bkt_inner", []catalog.Column{
		{Name: "k", Type: catalog.Type{Name: "int4"}},
	}, baseRows, stats)
	s, err := newSearchCtx(2, defaultCostParams(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s.relInfos = []baseRelInfo{
		{table: outer, baseRows: 1000, filteredRows: 1000},
		{table: inner, baseRows: baseRows, filteredRows: filteredRows},
	}
	l, r := jsCol(0, "k"), jsCol(1, "k")
	ri := &restrictInfo{
		clause:      &BinaryOp{Op: parser.OpEq, Left: l, Right: r},
		relids:      relsetOf(0) | relsetOf(1),
		leftKey:     l,
		rightKey:    r,
		leftRelids:  relsetOf(0),
		rightRelids: relsetOf(1),
		isEquijoin:  true,
		ecID:        noEquivClass,
	}
	return s, []*restrictInfo{ri}
}

// TestEstimateHashBucketSizeSkewInflates (B-16): a hot MCV inflates the bucket
// over 1/ndistinct. nd=10 gives avgfreq 0.1; the 0.5 MCV scales the fraction
// 5× to 0.5 (selfuncs.c: `estfract *= mcv_freq/avgfreq`).
func TestEstimateHashBucketSizeSkewInflates(t *testing.T) {
	stats := catalog.ColumnStats{NDistinct: 10, MCV: []catalog.MCVEntry{{Value: "1", Frequency: 0.5}}}
	s, clauses := jsBucketClause(t, stats, 1000, 1000)
	if got := s.hashKeyBucketsOf(clauses, relsetOf(1)).fraction(math.Inf(1)); math.Abs(got-0.5) > 1e-12 {
		t.Fatalf("bucket=%v; want 0.5 (a 0.5-hot value on 10 distinct values)", got)
	}
}

// TestEstimateHashBucketSizeUniformIsNoOp (B-16): an MCV at or below the
// average frequency leaves 1/ndistinct alone — the scale fires only when
// `mcv_freq > avgfreq`.
func TestEstimateHashBucketSizeUniformIsNoOp(t *testing.T) {
	stats := catalog.ColumnStats{NDistinct: 10, MCV: []catalog.MCVEntry{{Value: "1", Frequency: 0.05}}}
	s, clauses := jsBucketClause(t, stats, 1000, 1000)
	if got := s.hashKeyBucketsOf(clauses, relsetOf(1)).fraction(math.Inf(1)); math.Abs(got-0.1) > 1e-12 {
		t.Fatalf("bucket=%v; want 0.1 (1/nd, unscaled)", got)
	}
}

// TestEstimateHashBucketSizeEmptyMCVIsNoOp (B-16): no MCV list means
// mcv_freq=0, which can never exceed avgfreq, so the answer is 1/ndistinct.
func TestEstimateHashBucketSizeEmptyMCVIsNoOp(t *testing.T) {
	s, clauses := jsBucketClause(t, catalog.ColumnStats{NDistinct: 10}, 1000, 1000)
	if got := s.hashKeyBucketsOf(clauses, relsetOf(1)).fraction(math.Inf(1)); math.Abs(got-0.1) > 1e-12 {
		t.Fatalf("bucket=%v; want 0.1 (1/nd, unscaled)", got)
	}
}

// TestEstimateHashBucketSizeClampBounds (B-16): the MCV scale can overshoot
// on both ends — a hot value over nulls pushes past 1, a huge ndistinct
// pushes below 1e-6 — and PG clamps both.
func TestEstimateHashBucketSizeClampBounds(t *testing.T) {
	// avgfreq=(1-0.5)/10=0.05; 0.1 × (0.8/0.05) = 1.6 → clamped to 1.
	hot := catalog.ColumnStats{NDistinct: 10, NullFrac: 0.5, MCV: []catalog.MCVEntry{{Value: "1", Frequency: 0.8}}}
	s, clauses := jsBucketClause(t, hot, 1000, 1000)
	if got := s.hashKeyBucketsOf(clauses, relsetOf(1)).fraction(math.Inf(1)); got != 1 {
		t.Fatalf("bucket=%v; want 1 (clamped)", got)
	}
	// 1/2e7 = 5e-8 → floored to 1e-6.
	flat := catalog.ColumnStats{NDistinct: 20000000}
	s, clauses = jsBucketClause(t, flat, 20000000, 20000000)
	if got := s.hashKeyBucketsOf(clauses, relsetOf(1)).fraction(math.Inf(1)); got != 1e-6 {
		t.Fatalf("bucket=%v; want 1e-6 (floored)", got)
	}
}

// TestEstimateHashBucketSizeDefaultArm (B-16): a resolved key with no usable
// ndistinct reports Max(0.1, mcv_freq) — PG's isdefault arm — instead of
// being skipped. A hotter MCV steers harder; without one the answer is
// exactly the 0.1 that discourages hashing a large unknown inner.
func TestEstimateHashBucketSizeDefaultArm(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stats catalog.ColumnStats
		want  float64
	}{
		{"hot MCV wins", catalog.ColumnStats{MCV: []catalog.MCVEntry{{Value: "1", Frequency: 0.3}}}, 0.3},
		{"cold MCV loses to 0.1", catalog.ColumnStats{MCV: []catalog.MCVEntry{{Value: "1", Frequency: 0.05}}}, 0.1},
		{"no MCV at all", catalog.ColumnStats{}, 0.1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clauses := jsBucketClause(t, tc.stats, 6000000, 6000000)
			if got := s.hashKeyBucketsOf(clauses, relsetOf(1)).fraction(math.Inf(1)); math.Abs(got-tc.want) > 1e-12 {
				t.Fatalf("bucket=%v; want %v", got, tc.want)
			}
		})
	}
}

// TestEstimateHashBucketSizeScalesWithFilteredRows (B-16): restriction
// clauses thin rows uniformly, so ndistinct scales by filtered/raw before
// the 1/nd fraction is taken. 100 distinct values over 10,000 raw rows with
// 1,000 surviving price as 10 surviving values: a 0.1 bucket, not 0.01.
func TestEstimateHashBucketSizeScalesWithFilteredRows(t *testing.T) {
	s, clauses := jsBucketClause(t, catalog.ColumnStats{NDistinct: 100}, 10000, 1000)
	if got := s.hashKeyBucketsOf(clauses, relsetOf(1)).fraction(math.Inf(1)); math.Abs(got-0.1) > 1e-12 {
		t.Fatalf("bucket=%v; want 0.1 (nd 100 → 10 under a 10× filter)", got)
	}
}

// TestEstimateHashBucketSizeUnresolvedIsZero: the default arm must not swallow
// the "no information" contract — a key that resolves to no statistic at all
// still answers 0, and `hashJoinCost` still skips the walk term on it.
func TestEstimateHashBucketSizeUnresolvedIsZero(t *testing.T) {
	s := jsCtx(t)
	if got := s.hashKeyBucketsOf(nil, relsetOf(1)).fraction(math.Inf(1)); got != 0 {
		t.Fatalf("bucket=%v; want 0 (no clauses, no information)", got)
	}
}
// TestJoinClauseSelectivityExtConstantArmsAreDefaults: every arm that answers
// with a selfuncs.h constant reports itself as a guess, which is what makes
// 04 §3.3's fallback cap fire on an inequality join between two fully analysed
// columns.
func TestJoinClauseSelectivityExtConstantArmsAreDefaults(t *testing.T) {
	s := jsCtx(t)
	for _, op := range []parser.OpCode{parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe} {
		if sel, isDefault := s.joinClauseSelectivityExt(jsEqui(op)); sel != defaultIneqJoinSel || !isDefault {
			t.Fatalf("%v: sel=%v isdefault=%v; want %v / true", op, sel, isDefault, defaultIneqJoinSel)
		}
	}
	if sel, isDefault := s.joinClauseSelectivityExt(nil); sel != defaultUnhandledClauseSel || !isDefault {
		t.Fatalf("nil clause: sel=%v isdefault=%v; want %v / true", sel, isDefault, defaultUnhandledClauseSel)
	}
	// The equality arm over analysed columns is a MEASUREMENT, and must not be
	// swept into the same bucket.
	if _, isDefault := s.joinClauseSelectivityExt(jsEqui(parser.OpEq)); isDefault {
		t.Fatal("an equality between two analysed columns was reported as a default")
	}
}

// jsNationCtx is a two-relation search over two aliases of one 25-row,
// 25-distinct `nation`-shaped table — the Q7 nation-cross fixture. Unlike
// `jsCtx` it stamps `sourceIdx`, the identity `orConjunctSelectivity`
// attributes single-side conjuncts by.
func jsNationCtx(t *testing.T) (*searchCtx, *catalog.Table, *catalog.Table) {
	t.Helper()
	c := catalog.NewInMemory()
	mk := func(name string) *catalog.Table {
		return jsTable(t, c, name, []catalog.Column{
			{Name: "n_name", Type: catalog.Type{Name: "bpchar"}},
		}, 25, catalog.ColumnStats{NDistinct: 25})
	}
	n1, n2 := mk("n1"), mk("n2")
	s, err := newSearchCtx(2, defaultCostParams(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s.relInfos = []baseRelInfo{
		{table: n1, baseRows: 25, sourceIdx: 1},
		{table: n2, baseRows: 25, sourceIdx: 2},
	}
	return s, n1, n2
}

// jsNameEq is one `n_name = <val>` conjunct on the given source, as the search
// carries it: a named ColumnRef with the FROM item's identity stamped.
func jsNameEq(src int16, val int64) *BinaryOp {
	return &BinaryOp{Op: parser.OpEq,
		Left:  &ColumnRef{Index: 0, Name: "n_name", Type: catalog.Type{Name: "bpchar"}, SourceTableIdx: src},
		Right: &IntegerConst{Value: val}}
}

// TestOrJoinSelectivityMeasuredArms: R54 (ii) — a whole-OR join clause over
// single-side equalities is estimated arm-by-arm (PG's
// `clauselist_selectivity_or`), not charged the unhandled-clause 0.5. The
// clause is Q7's nation-cross OR in miniature: `(n1 = A AND n2 = B) OR
// (n1 = C AND n2 = D)` over 25-distinct columns, so each conjunct is 1/25,
// each arm 1/625, and the OR folds to just over 1/312. The expectation is
// composed from `eqSelectivityForColumn` rather than hard-coded, so this pins
// the attribution and the fold — not today's ndistinct arithmetic.
func TestOrJoinSelectivityMeasuredArms(t *testing.T) {
	s, n1, _ := jsNationCtx(t)
	or := &BinaryOp{Op: parser.OpOr,
		Left:  &BinaryOp{Op: parser.OpAnd, Left: jsNameEq(1, 1), Right: jsNameEq(2, 2)},
		Right: &BinaryOp{Op: parser.OpAnd, Left: jsNameEq(1, 3), Right: jsNameEq(2, 4)}}
	ri := &restrictInfo{clause: or, relids: relsetOf(0) | relsetOf(1), ecID: noEquivClass}

	e := eqSelectivityForColumn(columnStatsByName(n1, "n_name"), &IntegerConst{Value: 1}, 25, "bpchar")
	arm := e * e
	want := arm + arm - arm*arm
	sel, isDefault := s.joinClauseSelectivityExt(ri)
	if isDefault {
		t.Fatal("OR over analysed single-side equalities was reported as a default")
	}
	if math.Abs(sel-want) > 1e-15 {
		t.Fatalf("sel=%v; want %v (inclusion-exclusion over two %v arms)", sel, want, arm)
	}
	if sel >= defaultUnhandledClauseSel {
		t.Fatalf("sel=%v; not below the old whole-OR default %v", sel, defaultUnhandledClauseSel)
	}
}

// TestOrJoinSelectivityGuessedConjunctMarksTheOr: one unattributable conjunct
// (no source identity — a CTE/subquery side, or a column the search never
// bound) keeps its 0.5 contribution AND marks the whole OR a guess, so
// `calcJoinrelSize`'s all-default clamp stays on for the join. The measured
// arm composes with the defaulted one; neither swallows the other.
func TestOrJoinSelectivityGuessedConjunctMarksTheOr(t *testing.T) {
	s, n1, _ := jsNationCtx(t)
	lost := jsNameEq(0, 9) // SourceTableIdx 0: no recorded identity.
	or := &BinaryOp{Op: parser.OpOr,
		Left:  &BinaryOp{Op: parser.OpAnd, Left: jsNameEq(1, 1), Right: jsNameEq(2, 2)},
		Right: &BinaryOp{Op: parser.OpAnd, Left: jsNameEq(1, 3), Right: lost}}
	ri := &restrictInfo{clause: or, relids: relsetOf(0) | relsetOf(1), ecID: noEquivClass}

	e := eqSelectivityForColumn(columnStatsByName(n1, "n_name"), &IntegerConst{Value: 1}, 25, "bpchar")
	measuredArm := e * e
	guessedArm := e * defaultUnhandledClauseSel
	want := measuredArm + guessedArm - measuredArm*guessedArm
	sel, isDefault := s.joinClauseSelectivityExt(ri)
	if !isDefault {
		t.Fatal("OR with an unattributable conjunct was reported as measured; the fallback clamp would switch off on a guess")
	}
	if math.Abs(sel-want) > 1e-15 {
		t.Fatalf("sel=%v; want %v (measured arm composed with a 0.5 default)", sel, want)
	}
}

// jsQtyCtx is a two-relation search over two aliases of one 300-row table
// with an analysed int4 quantity column (histogram + one MCV value) — the
// R55 inequality/IN-list fixture. Like `jsNationCtx` it stamps
// `sourceIdx`, the identity the OR-conjunct arms attribute by.
func jsQtyCtx(t *testing.T) *searchCtx {
	t.Helper()
	c := catalog.NewInMemory()
	mk := func(name string) *catalog.Table {
		return jsTable(t, c, name, []catalog.Column{
			{Name: "q", Type: catalog.Type{Name: "int4"}},
		}, 300, catalog.ColumnStats{NDistinct: 30,
			Histogram: []string{"1", "10", "20", "30"},
			MCV:       []catalog.MCVEntry{{Value: "25", Frequency: 0.1}}})
	}
	q1, q2 := mk("q1"), mk("q2")
	s, err := newSearchCtx(2, defaultCostParams(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s.relInfos = []baseRelInfo{
		{table: q1, baseRows: 300, sourceIdx: 1},
		{table: q2, baseRows: 300, sourceIdx: 2},
	}
	return s
}

// jsQtyGe is one `q >= <val>` conjunct on the given source, as the search
// carries it: a named ColumnRef with the FROM item's identity stamped.
func jsQtyGe(src int16, val int64) *BinaryOp {
	return &BinaryOp{Op: parser.OpGe,
		Left:  &ColumnRef{Index: 0, Name: "q", Type: catalog.Type{Name: "int4"}, SourceTableIdx: src},
		Right: &IntegerConst{Value: val}}
}

// TestOrRangeSelectivityMeasured: R55 §2 — a single-side inequality
// conjunct is priced through `rangeOpSelectivityStats` (PG's
// `scalarineqsel`), not charged the whole-OR 0.5. The expectation is
// composed from the stats-first core rather than hard-coded, so this
// pins the attribution and the dispatch — not today's histogram
// arithmetic. The swapped-operand form (`const <= col`) must price
// identically, since the restriction path flips the operator there.
func TestOrRangeSelectivityMeasured(t *testing.T) {
	s := jsQtyCtx(t)
	stats := columnStatsByName(s.relInfos[0].table, "q")
	col := jsQtyGe(1, 15).Left.(*ColumnRef)
	want, measured := rangeOpSelectivityStats(parser.OpGe, col, &IntegerConst{Value: 15}, stats, float64(s.relInfos[0].baseRows), nil)
	if !measured {
		t.Fatal("fixture carries no measurement; the test would pass vacuously")
	}
	sel, isDefault := s.orConjunctSelectivity(jsQtyGe(1, 15))
	if isDefault {
		t.Fatal("OR-arm inequality over an analysed column was reported as a default")
	}
	if math.Abs(sel-want) > 1e-15 {
		t.Fatalf("sel=%v; want %v (the restriction-path core)", sel, want)
	}
	// No "below the old 0.5" assertion here: unlike the 1/625 equality
	// arms, a range selectivity is data-dependent and may honestly
	// exceed the old default (this fixture's does, at 0.55). What this
	// pins is attribution + dispatch, not a direction.
	// Swapped form prices identically.
	swapped := &BinaryOp{Op: parser.OpLe,
		Left:  &IntegerConst{Value: 15},
		Right: &ColumnRef{Index: 0, Name: "q", Type: catalog.Type{Name: "int4"}, SourceTableIdx: 1}}
	ifssel, _ := s.orConjunctSelectivity(swapped)
	if math.Abs(ifssel-want) > 1e-15 {
		t.Fatalf("swapped sel=%v; want %v (operator flip must reproduce the core)", ifssel, want)
	}
}

// TestOrRangeSelectivityDeclinesWithoutHistogram: statistics without a
// histogram carry no range measurement (the core declines), so the
// conjunct keeps its 0.5 contribution AND marks the OR a guess —
// zero move from R54, by construction rather than by accident.
func TestOrRangeSelectivityDeclinesWithoutHistogram(t *testing.T) {
	s, _, _ := jsNationCtx(t)
	c := &BinaryOp{Op: parser.OpGe,
		Left:  &ColumnRef{Index: 0, Name: "n_name", Type: catalog.Type{Name: "bpchar"}, SourceTableIdx: 1},
		Right: &IntegerConst{Value: 5}}
	sel, isDefault := s.orConjunctSelectivity(c)
	if !isDefault {
		t.Fatal("inequality over histogram-less statistics was reported as measured")
	}
	if sel != defaultUnhandledClauseSel {
		t.Fatalf("sel=%v; want the unchanged whole-OR default %v", sel, defaultUnhandledClauseSel)
	}
}

// TestOrInListSelectivityMeasured: R55 §2 — a single-side const IN-list
// is priced element-by-element (PG's `scalararraysel`), not charged the
// whole-OR 0.5. Four non-MCV values over a 25-distinct column compose to
// the disjoint sum 4/25; the expectation is built from
// `eqSelectivityForColumn` per element, pinning the attribution and the
// OR-merge — not today's ndistinct arithmetic.
func TestOrInListSelectivityMeasured(t *testing.T) {
	s, n1, _ := jsNationCtx(t)
	mkConst := func(v string) Expr { return &StringConst{Value: v} }
	in := &InExpr{
		Operand: &ColumnRef{Index: 0, Name: "n_name", Type: catalog.Type{Name: "bpchar"}, SourceTableIdx: 1},
		List:    []Expr{mkConst("a"), mkConst("b"), mkConst("c"), mkConst("d")},
	}
	stats := columnStatsByName(n1, "n_name")
	var want float64
	for _, elem := range in.List {
		e := eqSelectivityForColumn(stats, elem, 25, "bpchar")
		want += e
	}
	sel, isDefault := s.orConjunctSelectivity(in)
	if isDefault {
		t.Fatal("OR-arm const IN-list over an analysed column was reported as a default")
	}
	if math.Abs(sel-want) > 1e-15 {
		t.Fatalf("sel=%v; want %v (disjoint sum over four 1/25 elements)", sel, want)
	}
	if sel >= defaultUnhandledClauseSel {
		t.Fatalf("sel=%v; not below the old whole-OR default %v", sel, defaultUnhandledClauseSel)
	}
}

// TestOrInListSelectivityDeclinesGeneralAny: the ledgered hard shapes —
// subquery `Plan` RHS, `!= ANY`, and a non-constant element — keep the
// 0.5 contribution as a guess. Each is a shape PG's `scalararraysel`
// case 3 punts on, and declining the whole conjunct (rather than
// pricing around the hole) is what keeps the fallback clamp honest.
func TestOrInListSelectivityDeclinesGeneralAny(t *testing.T) {
	s, _, _ := jsNationCtx(t)
	operand := &ColumnRef{Index: 0, Name: "n_name", Type: catalog.Type{Name: "bpchar"}, SourceTableIdx: 1}
	consts := []Expr{&StringConst{Value: "a"}, &StringConst{Value: "b"}}
	cases := map[string]*InExpr{
		"subquery-plan": {Operand: operand, List: consts, Plan: &SeqScan{}},
		"not-equal-any": {Operand: operand, List: consts, NotEqualAny: true},
		"all-op":        {Operand: operand, List: consts, AnyOp: parser.OpEq, AllOp: true},
		"nonconst-elem": {Operand: operand, List: []Expr{&StringConst{Value: "a"}, operand}},
		"negated":       {Operand: operand, List: consts, Negated: true},
	}
	for name, in := range cases {
		sel, isDefault := s.orConjunctSelectivity(in)
		if !isDefault {
			t.Errorf("%s: reported as measured; the general-ANY shape must stay a guess", name)
		}
		if sel != defaultUnhandledClauseSel {
			t.Errorf("%s: sel=%v; want the unchanged whole-OR default %v", name, sel, defaultUnhandledClauseSel)
		}
	}
}
