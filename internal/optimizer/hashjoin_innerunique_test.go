package optimizer

import (
	"math"
	"testing"

	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/parser"
)

// r90UniqueFixture is a two-relation INNER orientation with a composite bare
// unique index on the complete build side. Its output is deliberately half the
// outer rows so the total-coordinate match fraction is easy to inspect.
func r90UniqueFixture(t *testing.T) (*searchCtx, *RelOptInfo, *RelOptInfo, *RelOptInfo, []*restrictInfo) {
	t.Helper()
	c, partsupp, lineitem := jrsCatalog(t)
	if _, err := c.CreateIndex(parser.ObjectName{Name: "partsupp_ab_uq"}, partsupp,
		[]string{"ps_partkey", "ps_suppkey"}, true, "btree", false); err != nil {
		t.Fatal(err)
	}
	s := jrsCtx(t, lineitem, partsupp)
	s.cat = c
	outer, inner := jrsRels(100, 40)
	inner.CheapestTotal = &Path{Rel: inner, Rows: inner.Rows}
	joinrel := newRelOptInfo(outer.Relids|inner.Relids, 50, outer.Width+inner.Width)
	keys := []*restrictInfo{
		jrsEq("l_partkey", "ps_partkey", noEquivClass),
		jrsEq("l_suppkey", "ps_suppkey", noEquivClass),
	}
	return s, joinrel, outer, inner, keys
}

func r90InnerJoinSelectivity(s *searchCtx, keys []*restrictInfo) float64 {
	sel := 1.0
	for _, ri := range keys {
		cs, _ := s.joinClauseSelectivityExt(ri)
		sel *= cs
	}
	return clampSelectivity(sel)
}

func TestHashJoinFinalCostInputProvesCompleteBareUniqueInner(t *testing.T) {
	s, joinrel, outer, inner, keys := r90UniqueFixture(t)
	got := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinInner, keys, keys)
	// M0146-0005e: PG's inner-join factors are the clause selectivity and
	// the inner rel's row count, not joinrel rows / outer rows.
	want := r90InnerJoinSelectivity(s, keys)
	if !got.innerUnique || got.outerMatchFrac != want || got.matchCount != inner.Rows {
		t.Fatalf("final input = %+v, want unique inner, fraction %g, match count %g", got, want, inner.Rows)
	}
}

func TestHashJoinFinalCostInputEvaluatesTwoUniqueOrientationsIndependently(t *testing.T) {
	s, joinrel, outer, inner, keys := r90UniqueFixture(t)
	lineitem := s.relInfos[0].table
	if _, err := s.cat.CreateIndex(parser.ObjectName{Name: "lineitem_ab_uq"}, lineitem,
		[]string{"l_partkey", "l_suppkey"}, true, "btree", false); err != nil {
		t.Fatal(err)
	}
	outer.CheapestTotal = &Path{Rel: outer, Rows: outer.Rows}

	forward := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinInner, keys, keys)
	reverse := s.hashJoinFinalCostInputFor(joinrel, inner, outer, parser.JoinInner, keys, keys)
	want := r90InnerJoinSelectivity(s, keys)
	if !forward.innerUnique || forward.outerMatchFrac != want || forward.matchCount != inner.Rows {
		t.Fatalf("forward input = %+v, want unique inner, %g and match count %g", forward, want, inner.Rows)
	}
	if !reverse.innerUnique || reverse.outerMatchFrac != want || reverse.matchCount != outer.Rows {
		t.Fatalf("reverse input = %+v, want unique inner, %g and match count %g", reverse, want, outer.Rows)
	}
}

// An outer key may be any expression, an inner one has to be the column.
func TestHashJoinFinalCostInputExpressionKey(t *testing.T) {
	plusOne := func(e Expr) Expr { return &BinaryOp{Op: parser.OpAdd, Left: e, Right: &IntegerConst{Value: 1}} }
	s, joinrel, outer, inner, keys := r90UniqueFixture(t)
	keys[0].leftKey = plusOne(keys[0].leftKey)
	if got := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinInner, keys, keys); !got.innerUnique {
		t.Errorf("outer expression: %+v, want a unique inner side", got)
	}
	s, joinrel, outer, inner, keys = r90UniqueFixture(t)
	keys[0].rightKey = plusOne(keys[0].rightKey)
	if got := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinInner, keys, keys); got.innerUnique {
		t.Errorf("inner expression: %+v, want no unique inner side", got)
	}
}

func TestHashJoinFinalCostInputDeclinesUnsoundEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*searchCtx, *RelOptInfo, *RelOptInfo, *RelOptInfo, []*restrictInfo) parser.JoinType
	}{
		{
			name: "incomplete composite",
			mut: func(_ *searchCtx, _, _, _ *RelOptInfo, keys []*restrictInfo) parser.JoinType {
				keys[1] = nil
				return parser.JoinInner
			},
		},
		{
			name: "joined inner",
			mut: func(_ *searchCtx, _, _, inner *RelOptInfo, _ []*restrictInfo) parser.JoinType {
				inner.Relids |= relsetOf(2)
				return parser.JoinInner
			},
		},
		{
			name: "parameterized inner",
			mut: func(_ *searchCtx, _, _, inner *RelOptInfo, _ []*restrictInfo) parser.JoinType {
				inner.CheapestTotal.RequiredOuter = relsetOf(0)
				return parser.JoinInner
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, joinrel, outer, inner, keys := r90UniqueFixture(t)
			jt := tc.mut(s, joinrel, outer, inner, keys)
			if got := s.hashJoinFinalCostInputFor(joinrel, outer, inner, jt, keys, keys); got.innerUnique {
				t.Fatalf("final input = %+v; unsound evidence must decline", got)
			}
		})
	}
}

func TestHashJoinFinalCostInputDeclinesPartialUniqueIndex(t *testing.T) {
	s, joinrel, outer, inner, keys := r90UniqueFixture(t)
	partial := false
	for _, idx := range s.cat.IndexesOnTable(s.relInfos[1].table) {
		if idx != nil && idx.Unique && len(idx.Columns) == 2 {
			idx.HasPredicate = true
			partial = true
		}
	}
	if !partial {
		t.Fatal("fixture has no composite unique index to mark partial")
	}
	if got := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinInner, keys, keys); got.innerUnique {
		t.Fatalf("partial unique input = %+v, want the non-unique path", got)
	}
}

func TestHashJoinInnerUniqueFinalCostUsesRoundToEvenWhenGeometryDeclines(t *testing.T) {
	cp := defaultCostParams()
	base := hashJoinInputs{
		outerRows: 5, innerRows: 10, numHashClauses: 1,
		innerBuckets: fixedBucket(0.1),
	}
	unique := base
	unique.final = hashJoinFinalCostInput{innerUnique: true, outerMatchFrac: 0.5}

	// rint(5 * .5) is 2, not 3. Width zero declines R91's PG virtual
	// geometry, so this pins R90's matched term in isolation.
	build := (cp.cpuOperatorCost + cp.cpuTupleCost) * 10
	wantUnique := build + cp.cpuOperatorCost*5 + cp.cpuOperatorCost*2*1*0.5 + cp.cpuTupleCost*2
	if got := hashJoinCost(cp, unique).Total; math.Abs(got-wantUnique) > 1e-12 {
		t.Fatalf("unique total = %.12g, want %.12g", got, wantUnique)
	}

	// The zero-value final input is byte-for-byte the old non-unique formula.
	wantOrdinary := build + cp.cpuOperatorCost*5 + cp.cpuOperatorCost*5*1*0.5
	if got := hashJoinCost(cp, base).Total; math.Abs(got-wantOrdinary) > 1e-12 {
		t.Fatalf("ordinary total = %.12g, want %.12g", got, wantOrdinary)
	}
}

func TestHashJoinInnerUniqueWithoutBucketStatsAddsUnmatchedVirtualBucketCost(t *testing.T) {
	cp := defaultCostParams()
	ordinary := hashJoinInputs{outerRows: 9, innerRows: 7, outputRows: 4, numHashClauses: 1, innerWidth: 48}
	unique := ordinary
	unique.final = hashJoinFinalCostInput{innerUnique: true, outerMatchFrac: 0.5}
	// rint(9*.5)=4, leaving five unmatched probes. Seven inner rows over
	// the 1024-bucket floor clamp to one tuple; no bucket statistic exists,
	// so this is the unmatched-only PG final-cost delta.
	want := hashJoinCost(cp, ordinary)
	want.Total += cp.cpuOperatorCost * 5 * 1 * 0.05
	if got := hashJoinCost(cp, unique); math.Abs(got.Total-want.Total) > 1e-12 || got.Startup != want.Startup {
		t.Fatalf("unique no-stats cost = %+v, want unmatched-only %+v", got, want)
	}
}

func TestHashJoinInnerUniqueUsesSharedTotalCoordinateFractionForPartialOuter(t *testing.T) {
	cp := defaultCostParams()
	final := hashJoinFinalCostInput{innerUnique: true, outerMatchFrac: 0.5}
	serial := hashJoinInputs{outerRows: 10, innerRows: 10, numHashClauses: 1, innerBuckets: fixedBucket(0.1), innerWidth: 48, final: final}
	partial := serial
	partial.outerRows = 3

	// The serial candidate sees rint(10*.5)=5; the partial candidate sees
	// rint(3*.5)=2. Both multiply the same rel-level .5, with no second worker
	// divisor and with the complete ten-row inner build retained.
	build := (cp.cpuOperatorCost + cp.cpuTupleCost) * 10
	wantSerial := build + cp.cpuOperatorCost*10 + cp.cpuOperatorCost*5*1*0.5 + cp.cpuOperatorCost*5*1*0.05 + cp.cpuTupleCost*5
	wantPartial := build + cp.cpuOperatorCost*3 + cp.cpuOperatorCost*2*1*0.5 + cp.cpuOperatorCost*1*1*0.05 + cp.cpuTupleCost*2
	if got := hashJoinCost(cp, serial).Total; math.Abs(got-wantSerial) > 1e-12 {
		t.Fatalf("serial total = %.12g, want %.12g", got, wantSerial)
	}
	if got := hashJoinCost(cp, partial).Total; math.Abs(got-wantPartial) > 1e-12 {
		t.Fatalf("partial total = %.12g, want %.12g", got, wantPartial)
	}
}

func TestHashJoinFinalCostInputNonInnerJoinTypes(t *testing.T) {
	s, joinrel, outer, inner, keys := r90UniqueFixture(t)
	base := hashJoinInputs{
		outerRows: 100, innerRows: 40, numHashClauses: len(keys),
		innerBuckets: fixedBucket(0.1), innerWidth: 48,
	}
	want := hashJoinCost(s.cp, base)
	// M0146-0183: an outer join asks innerrel_is_unique too
	// (add_paths_to_joinrel's default arm), and compute_semi_anti_join_factors
	// takes the outer join's own SpecialJoinInfo, whose eqjoinsel arm is the
	// inner-join one — so LEFT / RIGHT / FULL get INNER's factors.
	inner0 := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinInner, keys, keys)
	for _, jt := range []parser.JoinType{parser.JoinLeft, parser.JoinRight, parser.JoinFull} {
		got := s.hashJoinFinalCostInputFor(joinrel, outer, inner, jt, keys, keys)
		if !got.innerUnique || got.outerMatchFrac != inner0.outerMatchFrac || got.matchCount != inner0.matchCount {
			t.Fatalf("jointype %v input = %+v, want INNER's inner-unique factors %+v", jt, got, inner0)
		}
	}
	// RIGHT_SEMI keeps the generic bucket walk (approx_tuple_count's
	// hash-clause selectivity, M0146-0005e): goopg does not ask
	// innerrel_is_unique for the reversed semi join.
	rsemi := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinRightSemi, keys, keys)
	if rsemi.innerUnique || rsemi.hashClauseSel != r90InnerJoinSelectivity(s, keys) {
		t.Fatalf("RIGHT_SEMI input = %+v, want non-unique with the hash-clause selectivity", rsemi)
	}
	// SEMI and ANTI take final_cost_hashjoin's early-exit branch with the
	// pair's compute_semi_anti_join_factors (M0146-0005dj): the bucket walk
	// shrinks to the matched rows' inner_scan_frac share, and ANTI charges
	// cpu_tuple_cost on the unmatched rows rather than the matched ones.
	cp := s.cp
	for _, jt := range []parser.JoinType{parser.JoinSemi, parser.JoinAnti} {
		got := s.hashJoinFinalCostInputFor(joinrel, outer, inner, jt, keys, keys)
		f := s.semiAntiJoinFactorsFor(outer, inner, jt, keys)
		if !got.earlyExit || got.innerUnique || got.anti != (jt == parser.JoinAnti) ||
			got.outerMatchFrac != f.outerMatchFrac || got.matchCount != f.matchCount {
			t.Fatalf("jointype %v input = %+v, want the early-exit arm with factors %+v", jt, got, f)
		}
		// Factors chosen so every term is visible: 40 of 100 outer rows match.
		candidate := base
		candidate.final = hashJoinFinalCostInput{earlyExit: true, anti: jt == parser.JoinAnti,
			outerMatchFrac: 0.4, matchCount: 3}
		withoutWalk := candidate
		withoutWalk.innerBuckets = nil
		walk := hashJoinCost(cp, candidate).Total - hashJoinCost(cp, withoutWalk).Total
		// 40 matched rows walk clamp(40 * 0.1 * 2/(3+1)) = 2 bucket tuples.
		if want := cp.cpuOperatorCost * float64(len(keys)) * 40 * 2 * 0.5; math.Abs(walk-want) > 1e-9 {
			t.Fatalf("jointype %v matched bucket walk = %.9g, want %.9g", jt, walk, want)
		}
		semiCand, antiCand := candidate, candidate
		semiCand.final.anti, antiCand.final.anti = false, true
		// ANTI's hashjointuples is the 60 unmatched rows, SEMI's the 40 matched.
		if d := hashJoinCost(cp, antiCand).Total - hashJoinCost(cp, semiCand).Total; math.Abs(d-cp.cpuTupleCost*20) > 1e-9 {
			t.Fatalf("anti - semi tuple charge = %.9g, want %.9g", d, cp.cpuTupleCost*20)
		}
		if hashJoinCost(cp, candidate) == want {
			t.Fatalf("jointype %v final cost unchanged from the generic arm", jt)
		}
	}
}

func TestHashJoinUniqueVirtualGeometryLeavesExecutorSpillCostUnchanged(t *testing.T) {
	cp := defaultCostParams()
	cp.workMem = 64 << 10
	base := hashJoinInputs{
		outerRows: 100, innerRows: 100000, numHashClauses: 1,
		innerBuckets: fixedBucket(0.01), innerCols: 4, innerAvgVarBytes: 32,
		final: hashJoinFinalCostInput{innerUnique: true, outerMatchFrac: 1},
	}
	// The valid PG geometries are deliberately different, but every outer row
	// matches, so R91's unmatched term is zero. Thus an exact cost identity
	// proves OutputWidth cannot leak into the executor's spill currency.
	narrow, wide := base, base
	narrow.innerWidth, wide.innerWidth = 48, 700
	narrowGeometry, narrowOK := pgHashGeometry(narrow.innerRows, narrow.innerWidth, cp.workMem)
	wideGeometry, wideOK := pgHashGeometry(wide.innerRows, wide.innerWidth, cp.workMem)
	if !narrowOK || !wideOK || narrowGeometry.virtualBuckets <= 0 || wideGeometry.virtualBuckets <= 0 {
		t.Fatalf("PG geometries = %+v/%+v, ok=%v/%v; want valid", narrowGeometry, wideGeometry, narrowOK, wideOK)
	}
	if narrowGeometry == wideGeometry {
		t.Fatalf("fixture did not vary PG virtual geometry: %+v", narrowGeometry)
	}
	executorBefore := hashsize.Choose(base.innerRows, base.innerCols, base.innerAvgVarBytes, cp.workMem)
	if executorBefore.NBatch <= 1 {
		t.Fatalf("fixture did not exercise executor spill geometry: %+v", executorBefore)
	}
	executorAfter := hashsize.Choose(base.innerRows, base.innerCols, base.innerAvgVarBytes, cp.workMem)
	if executorAfter != executorBefore {
		t.Fatalf("executor geometry changed: %+v want %+v", executorAfter, executorBefore)
	}
	if got, want := hashJoinCost(cp, narrow), hashJoinCost(cp, wide); got != want {
		t.Fatalf("unique matched-only cost leaked virtual geometry: %+v want %+v", got, want)
	}
}

func TestHashJoinInnerUniquePathInputReachesSerialAndPartialCosts(t *testing.T) {
	s, joinrel, outer, inner, keys := r90UniqueFixture(t)
	s.parallelModeOK = true
	joinrel.ConsiderParallel = true
	outer.CheapestTotal = &Path{Rel: outer, Rows: outer.Rows, ParallelSafe: true}
	inner.CheapestTotal = &Path{Rel: inner, Rows: inner.Rows, ParallelSafe: true}
	inner.Pathlist = []*Path{inner.CheapestTotal}
	outer.PartialPathlist = []*Path{{
		Kind: PathSeqScan, Rel: outer, Rows: 25, ParallelSafe: true, ParallelAware: true, ParallelWorkers: 1,
	}}
	residual := &restrictInfo{relids: outer.Relids | inner.Relids, ecID: noEquivClass}
	addPathsToJoinrel(s, joinrel, outer, inner, append(keys, residual), s.cp, nil)

	var serial, partial *Path
	for _, p := range joinrel.Pathlist {
		if p.Kind == PathHashJoin {
			serial = p
			break
		}
	}
	for _, p := range joinrel.PartialPathlist {
		if p.Kind == PathHashJoin {
			partial = p
			break
		}
	}
	if serial == nil || partial == nil {
		t.Fatalf("hash paths: serial=%v partial=%v", serial != nil, partial != nil)
	}
	if partial.Children[0].Rows != 25 || partial.Children[1].Rows != inner.Rows {
		t.Fatalf("partial coordinates outer=%.0f inner=%.0f, want 25 and %.0f",
			partial.Children[0].Rows, partial.Children[1].Rows, inner.Rows)
	}

	final := s.hashJoinFinalCostInputFor(joinrel, outer, inner, parser.JoinInner, keys, keys)
	bucket := s.hashKeyBucketsOf(keys, inner.Relids)
	wantSerial := hashJoinCost(s.cp, hashJoinInputs{
		outer: serial.Children[0].Cost, inner: serial.Children[1].Cost,
		outerRows: serial.Children[0].Rows, innerRows: serial.Children[1].Rows,
		outputRows: joinrel.Rows, numHashClauses: len(keys), innerBuckets: bucket, final: final,
		// M0146-0012a slice C: the residual is qp_qual_cost.per_tuple,
		// charged on hashjointuples inside hashJoinCost.
		qualPerTuple: s.cp.cpuOperatorCost,
		innerWidth:   pathWidth(serial.Children[1]),
		outerCols:    pathNCols(serial.Children[0]), innerCols: pathNCols(serial.Children[1]),
		outerAvgVarBytes: pathAvgVarBytes(serial.Children[0]), innerAvgVarBytes: pathAvgVarBytes(serial.Children[1]),
	})
	if serial.Cost != wantSerial {
		t.Fatalf("serial cost = %+v, want %+v", serial.Cost, wantSerial)
	}

	wantPartialRows := clampRowEst(joinrel.Rows / getParallelDivisor(partial.Children[0].ParallelWorkers, s.cp.parallelLeaderParticipation))
	wantPartial := hashJoinCost(s.cp, hashJoinInputs{
		outer: partial.Children[0].Cost, inner: partial.Children[1].Cost,
		outerRows: partial.Children[0].Rows, innerRows: partial.Children[1].Rows,
		outputRows: wantPartialRows, numHashClauses: len(keys), innerBuckets: bucket, final: final,
		qualPerTuple: s.cp.cpuOperatorCost,
		innerWidth:   pathWidth(partial.Children[1]),
		outerCols:    pathNCols(partial.Children[0]), innerCols: pathNCols(partial.Children[1]),
		outerAvgVarBytes: pathAvgVarBytes(partial.Children[0]), innerAvgVarBytes: pathAvgVarBytes(partial.Children[1]),
	})
	if partial.Cost != wantPartial {
		t.Fatalf("partial cost = %+v, want %+v", partial.Cost, wantPartial)
	}
}

// TestHashJoinInnerUniqueReproducesPGQ31WebSalesDateDim pins M0146-0005e on
// PG 18.3's own numbers for TPC-DS SF0.25 Q31's ws CTE: web_sales hashed
// against a date_dim build unique on d_date_sk costs 3067.6..10083.57 in PG
// (final_cost_hashjoin trace: hashjointuples = 2). PG's inner-join
// outer_match_frac is the clause selectivity 1/73049, so rint(179956/73049)
// = 2 outer rows count as matched and the other 179954 pay only the
// unmatched virtual-bucket walk.
func TestHashJoinInnerUniqueReproducesPGQ31WebSalesDateDim(t *testing.T) {
	cp := defaultCostParams()
	in := hashJoinInputs{
		outer: Cost{Startup: 0, Total: 6543.56}, inner: Cost{Startup: 0, Total: 2154.49},
		outerRows: 179956, innerRows: 73049, outputRows: 179914, numHashClauses: 1,
		innerBuckets: fixedBucket(1.0 / 73049), innerWidth: 12,
		final: hashJoinFinalCostInput{innerUnique: true, outerMatchFrac: 1.0 / 73049, matchCount: 73049},
	}
	got := hashJoinCost(cp, in)
	if math.Abs(got.Startup-3067.6025) > 0.01 || math.Abs(got.Total-10083.57) > 0.01 {
		t.Fatalf("cost = %+v, want PG's 3067.60..10083.57", got)
	}
}

// TestHashJoinNonUniqueChargesApproxTupleCount pins PG's non-unique
// hashjointuples: approx_tuple_count = sel * outer path rows * inner path
// rows, independent of the joinrel's own row estimate. On TPC-H Q10 PG's
// Parallel Hash of lineitem ⋈ orders probed by customer charges 6119 tuples
// (62500 * 14687 / 150000), not the joinrel's 24479 per-worker rows.
func TestHashJoinNonUniqueChargesApproxTupleCount(t *testing.T) {
	cp := defaultCostParams()
	base := hashJoinInputs{outerRows: 62500, innerRows: 14687, outputRows: 24479, numHashClauses: 1}
	approx := base
	approx.final = hashJoinFinalCostInput{hashClauseSel: 1.0 / 150000}
	got := hashJoinCost(cp, approx).Total - hashJoinCost(cp, base).Total
	want := cp.cpuTupleCost * (6120 - 24479) // clamp_row_est(6119.58) = 6120
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("approx delta = %.6f, want %.6f", got, want)
	}
}

// TestInnerRelProvenUniqueNestLoopSkipsNonKeyClauses pins M0146-0005f: a
// nested loop proves inner uniqueness over its whole restriction list, so a
// clause that is not an outer=inner equi-pair is skipped rather than
// declining the proof (PG's innerrel_is_unique considers only the
// mergejoinable clauses). The hash join's key list still declines.
func TestInnerRelProvenUniqueNestLoopSkipsNonKeyClauses(t *testing.T) {
	s, _, outer, inner, keys := r90UniqueFixture(t)
	withOther := append([]*restrictInfo{{}}, keys...)
	if !s.innerRelProvenUnique(outer, inner, withOther, true) {
		t.Fatal("nested-loop proof declined on a non-key clause")
	}
	if s.innerRelProvenUnique(outer, inner, withOther, false) {
		t.Fatal("hash-key proof accepted a non-key clause")
	}
	frac, matchCount := s.innerUniqueMatchFactors(inner, keys)
	if frac != r90InnerJoinSelectivity(s, keys) || matchCount != inner.Rows {
		t.Fatalf("factors = %g, %g; want the clause selectivity and %g", frac, matchCount, inner.Rows)
	}
}

// TestSetOpLeafDistinctFor pins M0146-0005g, the set-operation arm of PG's
// query_is_distinct_for: a non-ALL top set operation is distinct, so the
// leaf is unique for clauses equating EVERY output column; an ALL operation,
// or a clause set that misses an output column, proves nothing.
func TestSetOpLeafDistinctFor(t *testing.T) {
	pairsFor := func(cols ...string) []joinKeyPair {
		var out []joinKeyPair
		for _, c := range cols {
			out = append(out, joinKeyPair{rel: [2]int{0, 1}, col: [2]string{"o_" + c, c}, usable: true})
		}
		return out
	}
	intersect := setOpTestNode(parser.SetOpIntersect, false, upperOrderedInput(100), upperOrderedInput(50))
	if !setOpLeafDistinctFor(intersect, 1, pairsFor("k", "v", "w")) {
		t.Fatal("INTERSECT equated on every output column must be distinct")
	}
	if setOpLeafDistinctFor(intersect, 1, pairsFor("k", "v")) {
		t.Fatal("a missing output column must not prove distinctness")
	}
	if setOpLeafDistinctFor(intersect, 0, pairsFor("k", "v", "w")) {
		t.Fatal("columns equated on the other relation must not count")
	}
	all := setOpTestNode(parser.SetOpUnion, true, upperOrderedInput(100), upperOrderedInput(50))
	if setOpLeafDistinctFor(all, 1, pairsFor("k", "v", "w")) {
		t.Fatal("UNION ALL is not distinct")
	}
	if setOpLeafDistinctFor(upperOrderedInput(10), 1, pairsFor("k", "v", "w")) {
		t.Fatal("a non-set-op leaf proves nothing here")
	}
}

// M0122-0012 C16b: innerRelProvenUnique memoises its verdicts for the search
// (PG's innerrel_is_unique keeps unique_for_rels / non_unique_for_rels).
// Each key set — every prefix of the fixture's keys, with and without a
// non-key clause, in both skipNonKeys modes — must answer exactly what the
// uncached proof answers, on the first call and on a memo hit, and distinct
// key sets must not share a verdict.
func TestInnerRelProvenUniqueMemoMatchesUncached(t *testing.T) {
	s, _, outer, inner, keys := r90UniqueFixture(t)
	var sets [][]*restrictInfo
	for n := 1; n <= len(keys); n++ {
		sets = append(sets, keys[:n:n], append([]*restrictInfo{{}}, keys[:n]...))
	}
	sawTrue, sawFalse := false, false
	for pass := 0; pass < 2; pass++ {
		for _, ks := range sets {
			for _, skip := range []bool{false, true} {
				want := s.innerRelProvenUniqueUncached(outer, inner, ks, skip)
				if got := s.innerRelProvenUnique(outer, inner, ks, skip); got != want {
					t.Fatalf("pass %d, %d keys, skip=%v: memoised %v, uncached %v", pass, len(ks), skip, got, want)
				}
				sawTrue, sawFalse = sawTrue || want, sawFalse || !want
			}
		}
	}
	if !sawTrue || !sawFalse {
		t.Fatalf("fixture never exercised both verdicts (true seen %v, false seen %v)", sawTrue, sawFalse)
	}
	entries := 0
	for _, es := range s.innerUniqueMemo {
		entries += len(es)
	}
	if want := len(sets) * 2; entries != want {
		t.Fatalf("memo holds %d verdicts, want one per key set and mode (%d)", entries, want)
	}
}
