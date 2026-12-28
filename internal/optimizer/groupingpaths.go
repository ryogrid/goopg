package optimizer

// The GROUP_AGG upper rel — planner-refactor take3 C-15 (P4-06).
//
// `create_grouping_paths` (planner.c:3780) is the last of the Phase-4 upper
// producers after C-12's ORDERED: for the finished aggregate child it offers
// hashed, sorted (and plain) `PathAgg` candidates on the `(GROUP_AGG, NULL)`
// upper rel, prices each with `cost_agg`, and lets `add_path` select. It
// retires the three aggregate rules (`applyIndexOrderedGroupingRule`,
// `applyPresortedAggregateRule`, `applyEnableHashAggRule`), which reproduced
// cost-model outcomes without a cost model: GUC-gated, order-dependent node
// mutation with no price comparison anywhere.
//
// Design: docs/design/planner-p4-grouping-paths/DESIGN.md. The shape is
// option (b) as C-12: the finished child is wrapped in a `PathPrebuilt`
// seed over the GROUP_AGG rel (input rows/cost, NOT the rel's grouped rows),
// candidates stack above it, `setCheapest` runs, and `createPlanNode` on the
// winner emits the `*Aggregate` through the new `PathAgg` arm
// (`createAggPlan`, createplansimple.go).

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// groupingProducer strings for the DPPATH trace (pathtrace.go). With
// `Relids = 0` the lines read `producer=upper.groupagg.* relids=-`, the
// same convention C-12 established.
const (
	groupAggHashedProducer    = "upper.groupagg.hashed"
	groupAggSortedProducer    = "upper.groupagg.sort"
	groupAggPlainProducer     = "upper.groupagg.plain"
	groupAggSortedIdxProducer = "upper.groupagg.sortedidx"
	groupAggSearchProducer    = "upper.groupagg.searchcand"
	groupAggMergeProducer     = "upper.groupagg.mergeappend"
)

// createGroupingPaths is `create_grouping_paths` for the one aggregate
// goopg plans above the seam: the finished `aggNode` (spec built by
// `buildAggregateStage`, strategy at default). It returns the winning
// `*Aggregate` — same spec, winning strategy, priced input — or a
// `PlanError` when no candidate exists (PG's "could not implement GROUP
// BY", planner.c:4144; never a nil node).
//
// `tupleFraction` travels the C-12 door (`fetchUpperRel` +
// `getCheapestFractionalPath`); with one candidate per shape both are
// identity today. `cat` serves the index-ordered input variant; nil cat
// simply never matches one.
func createGroupingPaths(u *upperRels, aggNode *Aggregate, having Expr, cat catalog.Catalog, ps PlannerSettings, tupleFraction float64) (Node, error) {
	if aggNode == nil {
		return nil, &PlanError{Code: "XX000", Message: "createGroupingPaths: nil aggregate node"}
	}
	if u == nil {
		// As C-12: a caller with no registry still aggregates. The only
		// thing a throwaway registry loses is the (kind, relids) identity
		// a later upper rel would have shared.
		u = newUpperRels()
		u.cat = cat
	}
	// Non-simple modes (parallel Partial/Final) are not shaped here at
	// all — the old rules skipped them too, and the only production caller
	// (buildAggregateStage's site) builds Simple. Pass through untouched
	// rather than price a node this producer does not own.
	if aggNode.Mode != AggModeSimple {
		return aggNode, nil
	}
	if err := checkGroupingSetsImplementable(aggNode); err != nil {
		return nil, err
	}
	cp := ps.costParams()
	grouped := fetchUpperRel(u, UpperGroupAgg, 0, tupleFraction)
	sizeGroupingRelFromAgg(grouped, aggNode)

	child := aggNode.Child
	// M0146-0231: make_grouping_rel's consider_parallel, so that every
	// candidate below carries create_agg_path's parallel_safe and add_path
	// keeps a parallel-safe grouping beside a cheaper one over a Gather — the
	// path an enclosing query's partial join takes as its inner.
	grouped.ConsiderParallel = groupedRelConsiderParallel(aggNode, child, having, cat, cp)
	inputRows := float64(EstimateRows(child))
	if inputRows < 0 {
		inputRows = 0
	}
	// The input seed: the finished CHILD (not the aggregate — the rel's
	// rows are grouped rows, the input paths price input rows). Rows and
	// cost are the child's own, by the C-12 monotonicity argument.
	seed := newPrebuiltPath(grouped, child)
	seed.ParallelSafe = inputPathParallelSafe(grouped, child)
	seed.Rows = inputRows
	// M0146-0211: the input path's own cost, through goopg's Project
	// wrappers (upperInputPathCost), as create_grouping_paths prices
	// cheapest_input_path.
	if pc := upperInputPathCost(child); pc.PlanRows > 0 || pc.TotalCost > 0 {
		seed.Cost = Cost{Startup: pc.StartupCost, Total: pc.TotalCost}
	}
	// R54 redesign (REDESIGN.md rev 2): size the seed from the search
	// joinrel's rows — serial TOTALS, which is what every seed-driven term
	// prices (serial costAgg arms, both gather crossings; the split divides
	// exactly once downstream in partialaggupper.go). Rows-only: the input
	// price cancels across the live contest (split and gathered no-split
	// build on the same pseed), so Cost replacement is separately scoped.
	// Fail-closed: fires only through row-preserving pass-throughs, and only
	// when the rel carries rows.
	if sr := searchedJoinInputRelOf(child); sr != nil && sr.Rows > 0 {
		seed.Rows = sr.Rows
		if sr.CheapestTotal != nil {
			seed.DisabledNodes, seed.disabledBelow = sr.CheapestTotal.DisabledNodes, true
		}
		// The rows of the path: an Append of joins of partitions has those of
		// its members, which are not the estimate of the rel.
		if pc := upperInputPathCost(child); pc.CostSet && pc.PlanRows > 0 {
			seed.Rows = pc.PlanRows
		}
	}

	// M0146-0005u: `input_rel->cheapest_total_path` (planner.c:7122 — the
	// same read the sorted arms make at :7460 and the hashed arm at :7584).
	// The seam commits `child` to `finalPath`'s tuple_fraction pick, so
	// under a LIMIT every arm above is priced over a startup-optimal
	// subtree upstream's live input rel never offers — TPC-DS Q22's
	// memoized NLI chain, where the rel's cheapest-total path is the
	// costed Gather over the partial NL/PHJ subtree. When the searched
	// input is reachable and that path can be rebuilt through the same
	// boundary, the arms stand on it instead — the candidate set PG
	// actually compares. The split producer keeps the committed child:
	// its partial-agg costing is seeded from the serial subtree, and the
	// new input's Gather arm already covers the case it would re-derive.
	splitSeed, splitChild := seed, child
	if c2, p := searchedCheapestTotalInput(child); c2 != nil {
		ct := newPrebuiltPath(grouped, c2)
		ct.ParallelSafe = grouped.ParallelSafeForPath() && p.ParallelSafe
		ct.Rows = p.Rows
		ct.Cost = p.Cost
		ct.DisabledNodes, ct.disabledBelow = p.DisabledNodes, true
		seed = ct
		child = c2
	}

	addGroupingPaths(grouped, seed, aggNode, child, cat, cp, ps)
	// C-19g's remainder (that design's §8): the PARALLEL candidate —
	// `Finalize -> Gather -> Partial` — filed on this same rel and adjudicated
	// by the same `setCheapest` against the serial arms above, instead of
	// stamped onto the finished tree by the `MaybeAddGather` post-pass.
	// Declines to nothing under the default knob and under every fail-closed
	// refusal in partialaggupper.go.
	//
	// M0146-0005ap: the split stands on `input_rel->cheapest_partial_path`
	// (planner.c:7435) when the search built one — the partial subtree PG
	// aggregates per worker, priced at its own per-worker cost. Only when
	// there is none does it fall back to the committed serial child, seeded
	// by parallelSeedCost (M0146-0005u's route).
	var splitPartial *Path
	if c2, pp := searchedCheapestPartialInput(splitChild, cp); c2 != nil {
		splitChild, splitPartial = c2, pp
	}
	addPartialAggSplitPath(u, grouped, splitSeed, aggNode, splitChild, cp, ps, splitPartial)
	setCheapest(grouped)

	best := getCheapestFractionalPath(grouped, tupleFraction)
	if best == nil {
		return nil, errCouldNotImplementGroupBy()
	}
	var whole Node
	partitionwise, filtered, err := addPartitionwiseGroupingPaths(grouped, aggNode, having, cat, cp, ps, tupleFraction)
	if err != nil {
		return nil, err
	}
	if partitionwise != nil && !filtered {
		best = partitionwise
	} else if partitionwise != nil {
		// aggNode still gets the best plan without: an ORDER BY may bring it back.
		whole, _ = createPlanNode(partitionwise)
	}
	node, _ := createPlanNode(best)
	built, ok := node.(*Aggregate)
	if !ok || built == nil {
		return nil, &PlanError{Pos: aggNode.Pos(), Code: "XX000",
			Message: "createGroupingPaths: PathAgg built no node"}
	}
	// Copy back onto the PASSED node, not a fresh pointer: the rules this
	// replaces mutated in place, so `node`, the HAVING filter above it, and
	// `agg.node` all alias this pointer — a fresh node would silently drop
	// out of the tree (the HAVING filter would keep filtering the stale
	// child). The copy carries the winner's full spec (Child, Strategy,
	// and — for the index variant — the narrowed GroupExprs/GroupKeyOrder);
	// everything else is the same spec the arm copied. `*Aggregate` carries
	// no PlanCost (no planCostSetter — EXPLAIN recomputes legacy), so the
	// copy loses no stamp; the B-01c keep is recomputed afterwards by the
	// caller, ordered after any index-narrowing remap as today.
	*aggNode = *built
	markPresortedAggs(aggNode, best, ps)
	// M0146-0231: the rel stays readable for an enclosing query's join
	// search, which offers a derived leaf over this aggregate the rel's other
	// surviving paths (set_subquery_pathlist).
	recordGroupedRel(cat, aggNode, grouped, best)
	if whole != nil {
		return whole, nil
	}
	return aggNode, nil
}

// markPresortedAggs sets AggregateCall.Presorted — PG's aggpresorted, which
// adjust_group_pathkeys_for_groupagg (planner.c) sets on every aggregate of
// bestaggs — on the elected aggregate. PG can mark before path generation
// because every grouping path it builds then carries group_pathkeys (no
// hashing with ordered aggregates, make_ordered_path sorts the rest);
// goopg's index-ordered and reordered-group-key arms can deliver an
// ordering that is not group_pathkeys, so the mark also requires the
// winner's input pathkeys to start with the group keys (in any order) and
// continue with the aggregate's own sort list. An aggregate left unmarked
// still buffers and sorts its inputs at finish, which is correct for any
// order; only the transition call order differs from PG's.
func markPresortedAggs(aggNode *Aggregate, best *Path, ps PlannerSettings) {
	if aggNode == nil || best == nil || best.Kind != PathAgg || len(best.Children) != 1 {
		return
	}
	_, aggIdx, ok := presortedAggSelection(aggNode, ps)
	if !ok || len(aggIdx) == 0 {
		return
	}
	input := best.Children[0].Pathkeys
	// The leading run of input keys that are group expressions; it must
	// name every group expression.
	nGroup := 0
	seen := make([]bool, len(aggNode.GroupExprs))
	for nGroup < len(input) {
		hit := -1
		for gi, g := range aggNode.GroupExprs {
			if !seen[gi] && exprEqual(input[nGroup].Expr, g) {
				hit = gi
				break
			}
		}
		if hit < 0 {
			break
		}
		seen[hit] = true
		nGroup++
	}
	for gi, g := range aggNode.GroupExprs {
		if seen[gi] {
			continue
		}
		// A group expression repeated in the GROUP BY list adds no key.
		dup := false
		for gj := 0; gj < gi; gj++ {
			if seen[gj] && exprEqual(aggNode.GroupExprs[gj], g) {
				dup = true
				break
			}
		}
		if !dup {
			return
		}
	}
	var aggs []AggregateCall
	for _, ai := range aggIdx {
		a := &aggNode.Aggs[ai]
		need := appendPathKeys(append([]PathKey(nil), input[:nGroup]...), makeCandidatePathkeys(aggregateSortlist(a)))
		if !pathkeysContainedIn(input, need) {
			continue
		}
		if aggs == nil {
			// The paths' specs share the Aggs backing array; mark a copy.
			aggs = append([]AggregateCall(nil), aggNode.Aggs...)
		}
		aggs[ai].Presorted = true
	}
	if aggs != nil {
		aggNode.Aggs = aggs
		// The winner's own spec too: an ORDER BY above rebuilds the
		// aggregate from the grouped rel's path (createPlanNode(best)).
		if best.Agg != nil {
			best.Agg.Aggs = aggs
		}
	}
}

// sizeGroupingRelFromAgg is the §3.4 duty: a fresh GROUP_AGG rel prices a
// spilling hash as an in-memory one unless its Rows/Width/NCols say
// otherwise. Rows come from the PG-faithful `estimateAggregate` (never
// below 1 — it divides by zero upstream otherwise); Width/NCols/AvgVarBytes
// describe the aggregate OUTPUT, exactly as `sizeUpperRelFromNode` does for
// sorts. (The spill arm reads INPUT width from the seed's child — §3.3 —
// never these fields.)
func sizeGroupingRelFromAgg(rel *RelOptInfo, aggNode *Aggregate) {
	if rel == nil || aggNode == nil {
		return
	}
	cols := aggNode.Output()
	// estimateAggregate is get_number_of_groups (planner.c): plain GROUP BY
	// estimates the group expressions once; GROUPING SETS / ROLLUP / CUBE
	// add up estimate_num_groups over every set (M0146-0009o). Sizing the
	// rel from the deduplicated union of the sets' expressions instead
	// priced an N-set aggregate as one set — TPC-DS Q22's MixedAggregate
	// at its input's 12154 rows where PG's four sets plus the grand total
	// sum to 46681.
	rel.Rows = float64(estimateAggregate(aggNode))
	if rel.Rows < 1 {
		rel.Rows = 1
	}
	rel.Width = nodeTupleWidth(aggNode)
	rel.NCols = len(cols)
	rel.AvgVarBytes = nodeAvgVarBytes(cols)
}

// groupCountInputRows is the R61 sourcing shared by both group-count
// consumers — search-rel sizing (`sizeGroupingRelFromAgg` above) and
// estimate/display recompute (`estimateAggregate`, cardinality.go).
// It sizes the group count from the search's own joinrel rows when the
// aggregate input is a row-preserved searched tree — the R54
// `searchedJoinInputRelOf` gate the seed below uses. Recomputing
// `EstimateRows` over a parameterized estimate tree falls to the NL 0.005
// fallback and floors the input to 1 (Q11: 1 instead of 32000), and no
// downstream clamp can recover it. Fail-closed to the legacy recompute
// when the gate does not fire; both production sizing callers
// (`createGroupingPaths` and the partial tournament) share this sourcing,
// so the serial and split upper rels agree.
func groupCountInputRows(child Node) int64 {
	inputRows := EstimateRows(child)
	if sr := searchedJoinInputRelOf(child); sr != nil && sr.Rows > 0 {
		inputRows = int64(sr.Rows)
	}
	return inputRows
}

// groupingHashable is the HASHED arm's gate — PG's `numOrderedAggs == 0`
// (create_grouping_paths, planner.c: GROUPING_CAN_USE_HASH). Any aggregate
// with DISTINCT, an ORDER BY, or a WITHIN GROUP clause counts, presorted or
// not (prepagg.c counts aggorder/aggdistinct, and ordered-set aggregates
// always carry an aggorder), so such a grouping is never hashed: it runs
// sorted, by the presorted keys when they exist and by the group keys
// otherwise, with the executor sorting each group's ordered-aggregate inputs
// (M0148-0001j — goopg used to hash it whenever no presorted keys existed,
// so `mode() WITHIN GROUP` printed its groups in hash order). Grouping
// sets always hash (one hash table per set; the presorted selection bails
// on them, and the executor has no sorted grouping-sets strategy); their
// callers OR that in.
// `enable_hashagg = off` does not delete the arm (B-17a preference —
// `DisabledNodes`, never skip), it only loses the comparison.
func groupingHashable(aggNode *Aggregate, presorted bool) bool {
	if presorted || groupingHasSpecialAgg(aggNode) {
		return false
	}
	return len(aggNode.GroupExprs) > 0
}

// groupingHasSpecialAgg reports whether any aggregate needs ordered input:
// internal ORDER BY, DISTINCT, or an ordered-set (WITHIN GROUP) clause.
// A sorted candidate over plain group keys cannot serve these — only the
// presorted-keys variant can — so this decides whether the group-keys Sort
// is a valid sorted input at all. (WithinGroup counts here although the
// presorted selection skips it: with no usable keys from other aggregates,
// group-keys order is not a valid ordered-set input either.)
func groupingHasSpecialAgg(aggNode *Aggregate) bool {
	for i := range aggNode.Aggs {
		a := &aggNode.Aggs[i]
		if len(a.OrderBy) > 0 || a.Distinct || a.WithinGroup {
			return true
		}
	}
	return false
}

// presortedAggKeysOrAbsent is the surviving half of
// `applyPresortedAggregateRule`: the greedy covering key selection over
// internal ORDER BY / DISTINCT aggregates (FILTER-safety, volatility,
// WithinGroup skip, dropped-constant delimiters — all verbatim below),
// returning keys-or-absent instead of mutating. The rule's doc comment
// (groupagg_presorted.go, deleted by this cut) names the PG provenance
// per block; the blocks move unchanged.
func presortedAggKeysOrAbsent(aggNode *Aggregate, ps PlannerSettings) ([]SortKey, bool) {
	keys, _, ok := presortedAggSelection(aggNode, ps)
	return keys, ok
}

// presortedAggSelection is presortedAggKeysOrAbsent plus PG's bestaggs: the
// indices (into aggNode.Aggs) of the aggregates the chosen keys cover, the
// ones adjust_group_pathkeys_for_groupagg marks aggpresorted.
func presortedAggSelection(aggNode *Aggregate, ps PlannerSettings) ([]SortKey, []int, bool) {
	// take2 P2-02c: per-statement enable_presorted_aggregate. Off means no
	// presorted variant at all — the group-keys Sort below is not a valid
	// ordered-agg input, so callers must not fall back to it for special
	// aggregates (see addGroupingPaths).
	if !ps.EnablePresortedAggregate {
		return nil, nil, false
	}
	// Grouping sets never presort (the rule bailed on them; the executor
	// runs one hash table per set and no sorted groupingsets execution
	// exists).
	if aggNode.GroupingSets != nil {
		return nil, nil, false
	}
	type aggCandidate struct {
		pathkeys []PathKey
		agg      int
	}
	var candidates []aggCandidate
	for i := range aggNode.Aggs {
		a := &aggNode.Aggs[i]
		if a.WithinGroup {
			continue
		}
		if len(a.OrderBy) == 0 && !a.Distinct {
			continue
		}
		if a.Filter != nil && !aggArgsAllVarConst(a) {
			continue
		}
		pathkeys := makeCandidatePathkeys(aggregateSortlist(a))
		if len(pathkeys) == 0 {
			continue
		}
		if pathkeysContainVolatile(pathkeys) {
			continue
		}
		candidates = append(candidates, aggCandidate{pathkeys: pathkeys, agg: i})
	}
	if len(candidates) == 0 {
		return nil, nil, false
	}

	// root->group_pathkeys: the processed group clause (M0145-0008d).
	var grouppathkeys []PathKey
	for _, k := range groupClauseKeys(aggNode) {
		grouppathkeys = append(grouppathkeys, PathKey{Expr: aggNode.GroupExprs[k.Pos], SortAsc: !k.Desc, NullsFirst: k.NullsFirst})
	}

	cands := make([][]PathKey, len(candidates))
	for i := range candidates {
		cands[i] = candidates[i].pathkeys
	}
	bestpathkeys, covered := bestCoveringAggSet(grouppathkeys, cands)
	if bestpathkeys == nil {
		return nil, nil, false
	}

	finalSortKeys := make([]SortKey, 0, len(bestpathkeys))
	for _, pk := range bestpathkeys {
		finalSortKeys = append(finalSortKeys, SortKey{Expr: pk.Expr, Desc: !pk.SortAsc, NullsFirst: pk.NullsFirst})
	}
	aggs := make([]int, 0, len(covered))
	for _, ci := range covered {
		aggs = append(aggs, candidates[ci].agg)
	}
	return finalSortKeys, aggs, true
}

// bestCoveringAggPathkeys is adjust_group_pathkeys_for_groupagg's selection
// loop (planner.c): take the first unprocessed aggregate's pathkeys (behind
// the GROUP BY pathkeys), absorb every aggregate whose keys are equal, weaker
// or stronger along the same prefix, then retry with the aggregates left over
// while they could still cover more than the best set so far. It returns the
// winning group-plus-aggregate pathkeys, or nil when there is no candidate.
//
// Shared by the aggregate stage (presortedAggKeysOrAbsent, over the built
// Aggregate's expressions) and the pre-search query pathkeys
// (adjustGroupPathkeysForGroupAgg, over FROM-level columns), so both read the
// same aggregates the same way (M0146-0142).
func bestCoveringAggPathkeys(grouppathkeys []PathKey, candidates [][]PathKey) []PathKey {
	best, _ := bestCoveringAggSet(grouppathkeys, candidates)
	return best
}

// bestCoveringAggSet is bestCoveringAggPathkeys that also returns bestaggs:
// the candidate indices the winning pass covered.
func bestCoveringAggSet(grouppathkeys []PathKey, candidates [][]PathKey) ([]PathKey, []int) {
	bestCount := 0
	var bestpathkeys []PathKey
	var bestaggs []int
	unprocessed := make([]int, len(candidates))
	for i := range candidates {
		unprocessed[i] = i
	}
	for len(unprocessed) > bestCount {
		var currpathkeys []PathKey
		covered := make([]bool, len(candidates))
		for _, ui := range unprocessed {
			pk := appendPathKeys(append([]PathKey(nil), grouppathkeys...), candidates[ui])
			if currpathkeys == nil {
				currpathkeys = pk
				covered[ui] = true
				continue
			}
			switch comparePathkeysDim(currpathkeys, pk) {
			case dimBetter2:
				currpathkeys = pk
				fallthrough
			case dimBetter1, dimEqual:
				covered[ui] = true
			case dimIncomparable:
			}
		}
		next := unprocessed[:0]
		for _, ui := range unprocessed {
			if !covered[ui] {
				next = append(next, ui)
			}
		}
		unprocessed = next
		n := 0
		for _, c := range covered {
			if c {
				n++
			}
		}
		if n > bestCount {
			bestCount = n
			bestpathkeys = currpathkeys
			bestaggs = bestaggs[:0]
			for ci, c := range covered {
				if c {
					bestaggs = append(bestaggs, ci)
				}
			}
		}
	}
	return bestpathkeys, bestaggs
}

// addPresortedPlainAggPaths adds an aggregate without groups over each path of the
// input that comes in the order want of its sorted aggregates, or in a part of it
// (add_paths_to_grouping_rel, make_ordered_path).
func addPresortedPlainAggPaths(grouped *RelOptInfo, aggNode *Aggregate, child Node, want []PathKey, inputRows float64, inWidth int, cp costParams, split aggSplit) {
	for _, in := range presortedInputs(grouped, child, want, inputRows, cp) {
		spec := *aggNode
		addAggPath(grouped, &Path{
			Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &spec,
			Rel: grouped, Rows: 1, DisabledNodes: in.DisabledNodes,
			Cost: costAggNode(cp, &spec, AggStrategyHashed, inputRows, in.Cost.Startup, in.Cost.Total,
				0, 1, inWidth, aggClauseCosts(cp, &spec, split)),
			Pathkeys: in.Pathkeys, Children: []*Path{in},
		}, groupAggSearchProducer)
	}
}

// groupKeysSortKeys is one SortKey per group expression, in the order and
// direction a plain sorted aggregate consumes: PG's processed_groupClause
// (Aggregate.GroupClause, groupclause.go — ORDER BY's prefix first, each key
// in the direction ORDER BY asks for it), written order ASC NULLS LAST when
// there is none.
func groupKeysSortKeys(aggNode *Aggregate) []SortKey {
	keys := make([]SortKey, 0, len(aggNode.GroupExprs))
	for _, k := range groupClauseKeys(aggNode) {
		keys = append(keys, SortKey{Expr: aggNode.GroupExprs[k.Pos], Desc: k.Desc, NullsFirst: k.NullsFirst})
	}
	return keys
}

// aggInputWidth reads the seed child's width: the width of the rows being
// hashed (input side), never the GROUP_AGG rel's output sizing. The child
// is a finished Node, so its own output schema is the honest source;
// AvgVarBytes follows the same `nodeAvgVarBytes` rule base rels take from
// ANALYZE. (Kept for the spill arm's resume — costAgg takes both as future
// inputs; see the NO-spill note there.)
// aggInputWidth reads the seed child's width: the width of the rows being
// hashed (input side), never the GROUP_AGG rel's output sizing. The child
// is a finished Node, so its own output schema is the honest source;
// AvgVarBytes follows the same `nodeAvgVarBytes` rule base rels take from
// ANALYZE.
//
// When agg is non-nil and agg.InputTargetKnown, the width is computed over
// agg.InputTarget's kept columns (indices into child.Output()) instead of
// the full row — M0141-S2a-fix1, the B2 absorption for cost_agg's width
// currency. PG's own cost_agg/hash_agg_entry_size both key off
// subpath->pathtarget->width / outerplan->plan_width
// (pathnode.c:3430-3434, nodeAgg.c:1701-1730,3701-3703): the width of the
// input node PG's planner has ALREADY narrowed by the time it costs or
// executes the aggregate, via its query-wide attr_needed/pathtarget
// machinery. goopg has no query-wide equivalent (that is the K24/M0141-S2b
// item); agg.InputTarget — the NAME-derived keep-list
// stampAggregateInputTarget computes before createGroupingPaths runs
// (group_input_target.go) — is goopg's own per-node substitute for the
// same quantity, so feeding it here is absorption, not tuning (see
// docs/design/0100-0149/m0141-s2a-fix-scoping-recon.md Findings 1-2).
//
// This is a cost-time PREVIEW ONLY: it does not insert a Project, does not
// change the schema, and is deliberately separate from whether
// narrowAggregateInput (upper_narrow_apply.go) later actually COMMITS a
// narrowing Project for the winning strategy — a HASHED winner declines
// that commit (no Sort to sink a Project below), and that decline does not
// invalidate this preview: PG's hash_agg_entry_size charges entry size from
// the input width regardless of row-storage retention (design doc's
// "Correctness note"). agg == nil or InputTargetKnown == false falls back
// to the full child.Output() width unchanged (no narrowing derivable).
func aggInputWidth(child Node, agg *Aggregate) (ncols int, avgVarBytes float64) {
	if child == nil {
		return 0, 0
	}
	cols := child.Output()
	if agg != nil && agg.InputTargetKnown {
		kept := make(Schema, 0, len(agg.InputTarget))
		for _, idx := range agg.InputTarget {
			if idx >= 0 && idx < len(cols) {
				kept = append(kept, cols[idx])
			}
		}
		return len(kept), nodeAvgVarBytes(kept)
	}
	return len(cols), nodeAvgVarBytes(cols)
}

// aggInputPGWidth is the PG width of the same input row aggInputWidth sizes —
// the input path's `pathtarget->width`, the `input_width` cost_agg's spill arm
// hands to `hash_agg_entry_size` and to `relation_byte_size`
// (costsize.c:2801-2802, :2824; M0141-S2a-fix2r-a).
//
// Each column is sized as `set_rel_width` sizes a Var (costsize.c:6253):
// `get_attavgwidth`'s ANALYZE stawidth when it is positive, else
// `get_typavgwidth` (`typeWidth`). The stawidths are the searched input
// rel's per-column map (`ColVarBytes`, filled from ColumnStats.AvgWidth); a
// column it does not name falls back to its type width.
func aggInputPGWidth(child Node, agg *Aggregate) int {
	if child == nil {
		return 0
	}
	cols := child.Output()
	if agg != nil && agg.InputTargetKnown {
		kept := make(Schema, 0, len(agg.InputTarget))
		for _, idx := range agg.InputTarget {
			if idx >= 0 && idx < len(cols) {
				kept = append(kept, cols[idx])
			}
		}
		cols = kept
	}
	if len(cols) == 0 {
		return 0
	}
	width := columnPGWidth(child)
	w := 0
	for _, c := range cols {
		w += width(c)
	}
	if w < 1 {
		w = 1
	}
	return w
}

// columnPGWidth returns the width of a column of child as get_typavgwidth or
// pg_statistic gives it.
func columnPGWidth(child Node) func(c SchemaColumn) int {
	var stawidths map[string]float64
	if sr := searchedJoinInputRelOf(child); sr != nil {
		stawidths = sr.colVarBytes()
	}
	return func(c SchemaColumn) int {
		// stawidth is an int32 in pg_statistic; ANALYZE truncates its
		// average the same way.
		if sw := int(stawidths[c.Name]); sw > 0 {
			return sw
		}
		return typeWidth(c.Type)
	}
}

// partialGroupPGWidth is the width of the target of partially_grouped_rel
// (make_partial_grouping_target), the rows that a Finalize Aggregate reads: the
// group columns and the transition states, those of type internal as bytea.
func partialGroupPGWidth(child Node, agg *Aggregate) int {
	cols, width := child.Output(), columnPGWidth(child)
	w := 0
	for _, g := range agg.GroupExprs {
		if c, ok := g.(*ColumnRef); ok && c.Index >= 0 && c.Index < len(cols) {
			w += width(cols[c.Index])
		} else if t, ok := ExprResultType(g); ok {
			w += typeWidth(t)
		}
	}
	for i, c := range agg.Aggs {
		if slices.ContainsFunc(agg.Aggs[:i], func(prev AggregateCall) bool { return sameAggArgs(prev, c) && prev.Name == c.Name }) {
			continue
		}
		state := "int8"
		if cost, ok := aggCallCost(c); ok {
			state = cost.TransType
		} else if c.UserAgg != nil {
			state = c.UserAgg.SType
		}
		w += typeWidth(transStateType(c, state))
	}
	return max(w, 1)
}

// addGroupingPaths is the per-input body of `add_paths_to_grouping_rel`
// (planner.c:7114) for goopg's one input: at most one hashed, one sorted
// (Sort- or index-driven), and one plain candidate. Single candidate per
// shape by construction — a pathlist holding more means the producer
// over-generates (§5 negative).
// addAggPath files one grouping candidate with create_agg_path's (and
// create_groupingsets_path's) parallel_safe — `rel->consider_parallel &&
// subpath->parallel_safe` (pathnode.c) — so that add_path keeps a
// parallel-safe aggregate beside a cheaper one over a Gather (M0146-0231).
//
// It also gives the path cost_agg's disabled_nodes floor (costsize.c:
// `path->disabled_nodes = input_disabled_nodes`, plus one for a hashed
// strategy under enable_hashagg = off, which the hashed arm adds itself). The
// sorted arms built their Agg with no count of their own, so a GroupAggregate
// over a Sort that enable_sort = off disabled compared as enabled and beat
// the HashAggregate PG elects — aggregates.out's `group by g%10000` under
// work_mem = 64kB (M0148-0001e).
func addAggPath(grouped *RelOptInfo, p *Path, producer string) {
	p.ParallelSafe = parallelSafeWith(grouped, p.Children...)
	if in := disabledNodesFor(false, p.Children...); p.DisabledNodes < in {
		p.DisabledNodes = in
	}
	addPath(grouped, p, producer)
}

// groupedRelConsiderParallel is make_grouping_rel's consider_parallel
// (planner.c): the input rel considers parallelism and the grouping target
// and HAVING quals are parallel-safe. The input rel is the search's own when
// the input is a searched tree; any other finished input is judged by the
// same subtree walk relConsiderParallel gives a planned subtree.
func groupedRelConsiderParallel(aggNode *Aggregate, child Node, having Expr, cat catalog.Catalog, cp costParams) bool {
	if !parallelModeOK(cp) {
		return false
	}
	if sr := searchedRelOf(child); sr != nil && !sr.ConsiderParallel {
		return false
	}
	if !subtreeHasNoParallelHazard(aggNode, cat) {
		return false
	}
	return having == nil || isParallelSafeExpr(having, cat)
}

// inputPathParallelSafe is an input path's parallel_safe for a finished
// input node on the GROUP_AGG rel: no Gather or Gather Merge inside it (a
// gather path is never parallel-safe, nor is anything above one).
func inputPathParallelSafe(grouped *RelOptInfo, n Node) bool {
	return grouped.ParallelSafeForPath() && !planHasGatherNode(n)
}

func addGroupingPaths(grouped *RelOptInfo, seed *Path, aggNode *Aggregate, child Node, cat catalog.Catalog, cp costParams, ps PlannerSettings) {
	split := aggSplitSimple
	if aggNode.Mode == AggModePartial {
		split = aggSplitInitialSerial
	}
	inputRows := seed.Rows
	inputStartup, inputTotal := seed.Cost.Startup, seed.Cost.Total
	numGroups := grouped.Rows
	inNcols, inAvgVar := aggInputWidth(child, aggNode)
	inWidth := aggInputPGWidth(child, aggNode)
	// M0144-0003c: the Sort beneath a grouping candidate must be priced on the
	// SAME narrowed row the aggregate above it is priced on.
	//
	// `sortPathForBounded` sizes through `pathNCols`/`pathAvgVarBytes`
	// (joinpathsmerge.go), which fall through to the INPUT rel's full-row
	// `NCols`/`AvgVarBytes`. So without this the two consumers of one input
	// disagree: a full-width sort feeding a narrow-width aggregate.
	//
	// PG never splits them. `grouping_planner` builds the narrowed input
	// target once (`make_group_input_target`,
	// postgres/src/backend/optimizer/plan/planner.c:1676-1744),
	// `set_pathtarget_cost_width` finalises its width (costsize.c:6367), and
	// `cost_sort` reads that same `pathtarget->width` (costsize.c:2328) —
	// one narrowing, every candidate priced from it.
	//
	// The quantity is `aggInputWidth` above: already derived, already the
	// number `costAgg` is charged on, and already justified as M0141-S2a-fix1's
	// B2 absorption of `pathtarget->width`. No new constant (R6), no newly
	// chosen quantity (C3) — this only stops the two readers disagreeing.
	//
	// A shallow COPY, not a mutation: the hashed and index-driven arms read
	// the seed's cost rather than its width, so narrowing in place would be
	// invisible to them but would silently re-point anything else holding the
	// pointer. `pathNCols`/`pathAvgVarBytes` prefer the per-path override
	// (path.go:819-842), which is exactly what this copy sets.
	sortSeed := seed
	if seed != nil && inNcols > 0 {
		narrowed := *seed
		narrowed.NCols, narrowed.AvgVarBytes = inNcols, inAvgVar
		// M0146-0234: cost_sort's relation_byte_size reads the same narrowed
		// target's width (set_pathtarget_cost_width), not the input rel's.
		if inWidth > 0 {
			narrowed.OutputWidth = inWidth
		}
		sortSeed = &narrowed
	}

	groupedOut := len(aggNode.GroupExprs) > 0 || aggNode.GroupingSets != nil
	presortedKeys, presorted := presortedAggKeysOrAbsent(aggNode, ps)
	if !groupedOut {
		// PLAIN (no GROUP BY, no grouping sets): one candidate. Usable
		// presorted keys still sort the input first (PG's AGG_PLAIN over
		// sorted input; today's rule wrapped the Sort even ungrouped).
		// Priced by the HASHED arm at 0 group columns and 1 group, which
		// is term-for-term PG's PLAIN arm (no grouping comparisons, trans
		// per input tuple, final once, emit once).
		input := seed
		producer := groupAggPlainProducer
		if presorted {
			// M0146-0142: add_paths_to_grouping_rel's AGG_PLAIN arm goes
			// through make_ordered_path like AGG_SORTED does: an input whose
			// pathkeys already contain the presorted-aggregate keys feeds the
			// Aggregate with no Sort (TPC-DS Q95's count(DISTINCT
			// ws_order_number) over a Gather Merge sorted on it, now that the
			// query pathkeys ask the search for that order). Same is_sorted
			// test as the grouped arm below.
			wantKeys := pathkeysForSortKeys(presortedKeys)
			var seedUseful *pathkeyUsefulness
			if sr := searchedJoinInputRelOf(child); sr != nil {
				seedUseful = searchedClassesOf(child, sr)
			}
			if seedKeys := inputNodePathkeys(child); len(seedKeys) > 0 &&
				func() bool { c, _ := seedUseful.countContainedIn(seedKeys, wantKeys); return c }() {
				sorted := *seed
				sorted.Pathkeys = seedKeys
				input = &sorted
			} else {
				// M0144-0003c: narrowed seed — both sort sites change together
				// (Hard-won Rule #2, the PLAIN and SORTED arms are one twin pair).
				input = sortPathForBounded(sortSeed, wantKeys, cp, -1)
			}
			producer = groupAggSortedProducer
		}
		// R47 slice 1: per-candidate spec clone. All arms below used
		// to file the shared aggNode pointer, so the winner
		// copy-back (`*aggNode = *built`) rewrote losers underneath
		// future readers. Content-identical; behavior change: none.
		// cost_agg reads the INPUT PATH's cost (costsize.c cost_agg), so a
		// presorted plain aggregate pays for its Sort: charging the unsorted
		// seed priced TPC-DS Q28's `Aggregate -> Sort -> Gather` below its
		// own Sort and let it beat PG's per-worker `Sort` under a Gather
		// Merge (M0146-0005ap).
		plainStartup, plainTotal := inputStartup, inputTotal
		if presorted {
			plainStartup, plainTotal = input.Cost.Startup, input.Cost.Total
		}
		plainSpec := *aggNode
		addAggPath(grouped, &Path{
			Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &plainSpec,
			Rel: grouped, Rows: 1,
			Cost: costAggNode(cp, &plainSpec, AggStrategyHashed, inputRows, plainStartup, plainTotal,
				0, 1, inWidth, aggClauseCosts(cp, &plainSpec, split)),
			Pathkeys: input.Pathkeys, Children: []*Path{input},
		}, producer)
		if presorted {
			addPresortedPlainAggPaths(grouped, aggNode, child, pathkeysForSortKeys(presortedKeys), inputRows, inWidth, cp, split)
		}
		return
	}

	// SORTED. Grouping sets stay out (executor cannot run them sorted).
	// With DISTINCT / ORDER BY / WITHIN GROUP aggregates the input is sorted
	// by the presorted keys when they exist (adjust_group_pathkeys_for_groupagg
	// appended the aggregate's sort list to group_pathkeys), else by the group
	// keys alone, and the executor sorts each group's ordered-aggregate inputs
	// itself (nodeAgg.c process_ordered_aggregate_single/multi) — PG's shape
	// when no presorted keys exist (enable_presorted_aggregate off, an
	// ordered-set aggregate, a volatile sort key). Such a grouping has no
	// hashed arm (groupingHashable), so this is its only candidate.
	//
	// Emitted BEFORE hashed, mirroring PG's add_paths_to_grouping_rel
	// (planner.c: the can_sort block at :7128 runs before can_hash at
	// :7286). This order matters even though neither block's cost formula
	// changes: addPath's fuzzy-tie-break (STD_FUZZ_FACTOR, path.go) keeps
	// whichever candidate was inserted FIRST when two paths have identical
	// pathkeys and a cost margin under ~1%, which is exactly TPC-H Q4/Q12's
	// situation (M0141-S2b-10). The former hashed-then-sorted order elected
	// Hashed+explicit-Sort where real PG elects a plain Sort-fed
	// GroupAggregate; sorted-first restores the PG election.
	if aggNode.GroupingSets == nil {
		keys := presortedKeys
		haveSortedCandidate := true
		if !presorted {
			keys = groupKeysSortKeys(aggNode)
		}
		if haveSortedCandidate {
			// M0146-0027: upstream's sorted arm iterates ALL of
			// input_rel->pathlist (add_paths_to_grouping_rel,
			// planner.c:7134) and make_ordered_path offers each input
			// already sorted for the needed group ordering WITHOUT a
			// Sort. The seed arms below price only cheapest_total_path,
			// which is precisely the path that cannot carry the ordering
			// when a runner-up can — TPC-DS Q17's searched pathlist holds
			// a pathkeys=3 ordered nested loop (and a gather.merge.sort)
			// covering the group keys exactly, and the GroupAggregate's
			// Sort only disappears when that path reaches this contest.
			// Each candidate's ordering claim is re-earned against the
			// input node's published schema (validatedSearchCandidateKeys)
			// and its emission re-proven through the boundary
			// (searchedCandidateInput declines on any shape the seam
			// cannot reproduce) — nothing here can elect a path whose
			// ordering or row the committed input would not have carried.
			// M0146-0005ap: the Sort over cheapest_total_path is filed FIRST.
			// Upstream walks input_rel->pathlist in ascending total-cost
			// order (add_path keeps it sorted), so the cheapest-total input —
			// sorted here — is offered before any presorted runner-up, and a
			// runner-up within STD_FUZZ_FACTOR of it loses the tie (TPC-DS
			// Q93: PG's `Sort -> Gather` beats a per-worker Sort under a
			// Gather Merge by 0.03).
			idxChild, idxSpec, ok := indexOrderedAggInput(aggNode, child, cat)
			// M0146-0005bw: add_paths_to_grouping_rel's is_sorted test
			// (planner.c) — an input path whose pathkeys already contain the
			// group pathkeys feeds AGG_SORTED with no Sort. The finished child
			// carries its ordering only as a derivation (inputNodePathkeys:
			// a CTE scan over a sorted body, a sorted aggregate, a Sort); the
			// searched-input candidates below cover the join-search case.
			// M0146-0134: the seed's ordering is compared through the
			// searched rel's equivalence classes, as PG's canonical pathkeys
			// are — make_ordered_path then builds ONE ordering step for the
			// cheapest input: none, an Incremental Sort, or a Sort.
			var seedUseful *pathkeyUsefulness
			if sr := searchedJoinInputRelOf(child); sr != nil {
				seedUseful = searchedClassesOf(child, sr)
			}
			// M0148-0001e: get_useful_group_keys_orderings (pathkeys.c) — the
			// written order, plus the keys reordered to the input's pathkeys
			// (group_keys_reorder_by_pathkeys) when that ordering serves more
			// of them; make_ordered_path then builds no Sort, an Incremental
			// Sort or a Sort for each (add_paths_to_grouping_rel).
			for _, ord := range groupKeyOrderings(seedUseful, inputNodePathkeys(child), keys, groupKeyPositions(aggNode), cp, ps, aggNode.GroupExprs) {
				isSorted := false
				if seedKeys := inputNodePathkeys(child); !ok && len(seedKeys) > 0 &&
					func() bool { c, _ := seedUseful.countContainedIn(seedKeys, pathkeysForSortKeys(ord.keys)); return c }() {
					sorted := *seed
					sorted.Pathkeys = seedKeys
					presortedSpec := *aggNode
					presortedSpec.GroupKeyOrder = ord.groupKeyOrder(presortedSpec.GroupKeyOrder)
					presortedSpec.GroupInputKeys = equivalentGroupInputKeys(seedKeys, pathkeysForSortKeys(ord.keys), len(presortedSpec.GroupExprs))
					addAggPath(grouped, &Path{
						Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &presortedSpec,
						Rel: grouped, Rows: numGroups,
						Cost: costAggClause(cp, AggStrategySorted, inputRows, sorted.Cost.Startup, sorted.Cost.Total,
							len(presortedSpec.GroupExprs), numGroups, len(presortedSpec.Aggs), inWidth, aggClauseCosts(cp, &presortedSpec, split)),
						// M0146-0189: the group keys' pathkeys, as every other
						// grouping arm files (the sort and search-candidate arms,
						// the partial split). The seed's own keys name the same
						// ordering in the joined tree's coordinates; PG's canonical
						// pathkeys make the two one, but syntactic ones made add_path
						// call them PATHKEYS_DIFFERENT, so a fuzzily-tied, slow-start
						// Finalize split survived beside this fast-start path and won
						// on total (TPC-DS Q77's ws).
						Pathkeys: pathkeysForSortKeys(ord.keys), Children: []*Path{&sorted},
					}, groupAggSortedProducer)
					isSorted = true // upstream offers no Sort over this same path
				}
				if !ok && !isSorted {
					// M0144-0003c: narrowed seed — see sortSeed above.
					// M0146-0006: make_ordered_path (planner.c) sorts the cheapest
					// input incrementally when its pathkeys already deliver a
					// leading prefix of the group keys and enable_incremental_sort
					// is on, and fully otherwise — never both. TPC-DS Q64's
					// cross_sales CTE groups an item-ordered input:
					// `GroupAggregate <- Incremental Sort (Presorted Key:
					// item.i_item_sk)`.
					groupPathkeys := pathkeysForSortKeys(ord.keys)
					var sortedInput *Path
					if seedKeys := inputNodePathkeys(child); cp.enableIncrementalSort && len(seedKeys) > 0 {
						if _, n := seedUseful.countContainedIn(seedKeys, groupPathkeys); n > 0 {
							incSeed := *sortSeed
							incSeed.Pathkeys = seedKeys
							sortedInput = incrementalSortPathOver(grouped, &incSeed, child, groupPathkeys, n, cp, -1)
						}
					}
					if sortedInput == nil {
						sortedInput = sortPathForBounded(sortSeed, groupPathkeys, cp, -1)
					}
					// R47 slice 1: per-candidate spec clone (see PLAIN arm).
					sortSpec := *aggNode
					sortSpec.GroupKeyOrder = ord.groupKeyOrder(sortSpec.GroupKeyOrder)
					addAggPath(grouped, &Path{
						Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &sortSpec,
						Rel: grouped, Rows: numGroups,
						Cost: costAggClause(cp, AggStrategySorted, inputRows, sortedInput.Cost.Startup, sortedInput.Cost.Total,
							len(sortSpec.GroupExprs), numGroups, len(sortSpec.Aggs), inWidth, aggClauseCosts(cp, &sortSpec, split)),
						Pathkeys: sortedInput.Pathkeys, Children: []*Path{sortedInput},
					}, groupAggSortedProducer)
				}
			}
			if sr := searchedJoinInputRelOf(child); sr != nil {
				classes := searchedClassesOf(child, sr)
				candKeys := validatedSearchCandidateKeys(sr.Pathlist, child.Output())
				for i, cand := range sr.Pathlist {
					if i >= len(candKeys) {
						continue
					}
					for _, ord := range groupKeyOrderings(classes, candKeys[i], keys, groupKeyPositions(aggNode), cp, ps, aggNode.GroupExprs) {
						groupPathkeys := pathkeysForSortKeys(ord.keys)
						// make_ordered_path: a presorted runner-up feeds the
						// aggregate as-is, a partially presorted one through an
						// Incremental Sort (M0146-0006), and one with no
						// presorted key is not offered (only the cheapest input
						// is fully sorted, above).
						// M0146-0134: through the searched rel's equivalence
						// classes, as PG's canonical pathkeys compare — Q64's
						// input ordered on cs_item_sk is presorted for the
						// group key i_item_sk the join equates it with.
						contained, nCommon := classes.countContainedIn(candKeys[i], groupPathkeys)
						if !contained && (nCommon == 0 || !cp.enableIncrementalSort) {
							continue
						}
						cNode := searchedCandidateInput(child, cand)
						if cNode == nil {
							continue
						}
						cs := newPrebuiltPath(grouped, cNode)
						cs.ParallelSafe = grouped.ParallelSafeForPath() && cand.ParallelSafe
						cs.Rows = cand.Rows
						cs.Cost = cand.Cost
						cs.DisabledNodes, cs.disabledBelow = cand.DisabledNodes, true
						cs.Pathkeys = candKeys[i]
						in := cs
						if !contained {
							in = incrementalSortPathOver(grouped, cs, child, groupPathkeys, nCommon, cp, -1)
						}
						candSpec := *aggNode
						candSpec.GroupKeyOrder = ord.groupKeyOrder(candSpec.GroupKeyOrder)
						if contained {
							candSpec.GroupInputKeys = equivalentGroupInputKeys(candKeys[i], groupPathkeys, len(candSpec.GroupExprs))
						}
						addAggPath(grouped, &Path{
							Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &candSpec,
							Rel: grouped, Rows: numGroups,
							Cost: costAggClause(cp, AggStrategySorted, cs.Rows, in.Cost.Startup, in.Cost.Total,
								len(candSpec.GroupExprs), numGroups, len(candSpec.Aggs), inWidth, aggClauseCosts(cp, &candSpec, split)),
							Pathkeys: groupPathkeys, Children: []*Path{in},
						}, groupAggSearchProducer)
					}
				}
			}
			// M0146-0005au: a UNION ALL input whose members already emit
			// the group ordering is merged rather than sorted — the Merge
			// Append generate_orderedappend_paths files on the appendrel,
			// which add_paths_to_grouping_rel then takes as presorted input.
			if _, ma := orderedAppendInput(seed.Rel, child, keys, cp); ma != nil {
				maSpec := *aggNode
				addAggPath(grouped, &Path{
					Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &maSpec,
					Rel: grouped, Rows: numGroups,
					DisabledNodes: ma.DisabledNodes,
					Cost: costAggClause(cp, AggStrategySorted, inputRows, ma.Cost.Startup, ma.Cost.Total,
						len(maSpec.GroupExprs), numGroups, len(maSpec.Aggs), inWidth, aggClauseCosts(cp, &maSpec, split)),
					Pathkeys: pathkeysForSortKeys(keys), Children: []*Path{ma},
				}, groupAggMergeProducer)
			}
			if ok {
				// The index-driven variant: no Sort, narrowed spec. The spec
				// is the builder's clone (remapped to narrowed positions);
				// the input price is the index child's own.
				idxSeed := newPrebuiltPath(grouped, idxChild)
				idxSeed.ParallelSafe = inputPathParallelSafe(grouped, idxChild)
				idxSeed.Rows = inputRows
				if pc := legacyDisplayCostOf(idxChild); pc.PlanRows > 0 || pc.TotalCost > 0 {
					idxSeed.Cost = Cost{Startup: pc.StartupCost, Total: pc.TotalCost}
				}
				// M0145-0030: a search-built child's rel already holds the
				// cost_index-priced full scan of this index; price the
				// variant from it, as PG takes the sorted input from
				// input_rel->pathlist (add_paths_to_grouping_rel,
				// planner.c:7128). The legacy display cost above is a
				// rule-era estimate that undercut the rel's own seq path.
				if p := searchRelIndexPath(child, idxChild); p != nil {
					idxSeed.Cost = p.Cost
					idxSeed.DisabledNodes, idxSeed.disabledBelow = p.DisabledNodes, true
				}
				idxWidth := aggInputPGWidth(idxChild, idxSpec)
				addAggPath(grouped, &Path{
					Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: idxSpec,
					Rel: grouped, Rows: numGroups,
					Cost: costAggClause(cp, AggStrategySorted, inputRows, idxSeed.Cost.Startup, idxSeed.Cost.Total,
						len(idxSpec.GroupExprs), numGroups, len(idxSpec.Aggs), idxWidth, aggClauseCosts(cp, idxSpec, split)),
					Pathkeys: pathkeysForSortKeys(keys), Children: []*Path{idxSeed},
				}, groupAggSortedIdxProducer)
			}
		}
	}

	// SORTED ROLLUP (M0146-0020a): consider_groupingsets_paths' is_sorted
	// arm for a single rollup — every set contained in the next — computed
	// in one pass over input sorted on the rollup order. M0146-0020b: with
	// several rollups (CUBE, disjoint GROUPING SETS) the first reads the
	// sorted input and each later one sorts it again (AGG_SORTED's chain). Priced as
	// create_groupingsets_path prices one rollup: cost_agg(AGG_SORTED) over
	// the longest set's columns and every set's groups. Offered first, as
	// PG's sorted arm precedes its hashed one. The path carries the
	// rollup's group_pathkeys, as create_groupingsets_path gives a single
	// sorted rollup, but marked GroupingNulled: PG 18's grouped outputs are
	// RTE_GROUP expressions nullable by the grouping step, so those keys
	// never satisfy an ORDER BY over them and a Sort stays above (TPC-DS
	// Q27: `Sort -> GroupAggregate`). They still make add_path keep the
	// rollup beside a hashed MixedAggregate with a better startup, so the
	// Sort above elects between the two on total cost (TPC-DS Q18,
	// M0146-0009o).
	// M0148-0001j1: ordered aggregates (DISTINCT / ORDER BY / WITHIN GROUP)
	// take this arm too — with them PG cannot hash at all
	// (GROUPING_CAN_USE_HASH needs numOrderedAggs == 0), so the sorted
	// rollups are their only path, and no MixedAggregate is offered.
	if aggNode.GroupingSets != nil {
		if rkeys, ok := rollupSortKeys(aggNode); ok {
			rollupPathkeys := pathkeysForSortKeys(rkeys)
			// M0146-0020b: several rollups leave the output unordered
			// (create_groupingsets_path keeps group_pathkeys for one).
			var outKeys []PathKey
			if len(aggNode.Rollups) <= 1 {
				outKeys = groupingNulledPathkeys(rollupPathkeys)
			}
			// create_groupingsets_path adds each later rollup's sort to the
			// input's disabled nodes (cost_sort counts enable_sort = off).
			rollupSortsDisabled := 0
			if !cp.enableSort && len(aggNode.Rollups) > 1 {
				rollupSortsDisabled = len(aggNode.Rollups) - 1
			}
			// M0146-0020b: beside each sorted path, consider_groupingsets_paths'
			// AGG_MIXED one over the same input — the knapsack-chosen
			// rollups hashed, the rest sorted (MixedAggregate).
			mixedHashed, mixedSorted, mixedOK := mixedGroupingRollups(cp, aggNode, sortSeed, inputRows)
			if groupingHasSpecialAgg(aggNode) {
				mixedOK = false
			}
			addMixed := func(input *Path, inDisabled int, producer string) {
				if !mixedOK {
					return
				}
				mSpec := *aggNode
				mSpec.Rollups = mixedSorted
				mSpec.HashedRollups = mixedHashed
				c, dis, ok := costMixedRollups(cp, &mSpec, mixedHashed, mixedSorted, sortSeed, inputRows,
					input.Cost.Startup, input.Cost.Total, inWidth, ps.EnableHashAgg)
				if !ok {
					return
				}
				addAggPath(grouped, &Path{
					Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &mSpec,
					Rel: grouped, Rows: numGroups,
					DisabledNodes: inDisabled + dis,
					Cost:          c,
					Children:      []*Path{input},
				}, producer)
			}
			sortedInput := sortPathForBounded(sortSeed, rollupPathkeys, cp, -1)
			addMixed(sortedInput, sortedInput.DisabledNodes, groupAggSortedProducer)
			rSpec := *aggNode
			addAggPath(grouped, &Path{
				Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &rSpec,
				Rel: grouped, Rows: numGroups,
				DisabledNodes: sortedInput.DisabledNodes + rollupSortsDisabled,
				Pathkeys:      outKeys,
				Cost: costSortedRollups(cp, &rSpec, sortSeed, inputRows, sortedInput.Cost.Startup, sortedInput.Cost.Total,
					len(rkeys), numGroups),
				Children: []*Path{sortedInput},
			}, groupAggSortedProducer)
			if sr := searchedJoinInputRelOf(child); sr != nil {
				candKeys := validatedSearchCandidateKeys(sr.Pathlist, child.Output())
				for i, cand := range sr.Pathlist {
					if i >= len(candKeys) || !pathkeysContainedIn(candKeys[i], rollupPathkeys) {
						continue
					}
					cNode := searchedCandidateInput(child, cand)
					if cNode == nil {
						continue
					}
					cs := newPrebuiltPath(grouped, cNode)
					cs.ParallelSafe = grouped.ParallelSafeForPath() && cand.ParallelSafe
					cs.Rows = inputRows
					cs.Cost = cand.Cost
					cs.Pathkeys = candKeys[i]
					addMixed(cs, cand.DisabledNodes, groupAggSearchProducer)
					cSpec := *aggNode
					addAggPath(grouped, &Path{
						Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &cSpec,
						Rel: grouped, Rows: numGroups,
						DisabledNodes: cand.DisabledNodes + rollupSortsDisabled,
						Pathkeys:      outKeys,
						Cost: costSortedRollups(cp, &cSpec, sortSeed, inputRows, cs.Cost.Startup, cs.Cost.Total,
							len(rkeys), numGroups),
						Children: []*Path{cs},
					}, groupAggSearchProducer)
				}
			}
		}
	}

	// HASHED. Offered whenever hashable; enable_hashagg = off marks it
	// DisabledNodes (B-17a preference, never skip) instead of deleting it.
	// Grouping sets hash (executor has one hash table per set) unless an
	// ordered aggregate forbids it and the sorted rollups above stand
	// (groupingSetsHashable).
	if (groupingHashable(aggNode, presorted) || groupingSetsHashable(aggNode)) &&
		!groupingSetsHashTooBig(cp, aggNode, seed, numGroups) {
		// R47 slice 1: per-candidate spec clone (see PLAIN arm).
		hashSpec := *aggNode
		hashCost := costAggClause(cp, AggStrategyHashed, inputRows, inputStartup, inputTotal,
			len(hashSpec.GroupExprs), numGroups, len(hashSpec.Aggs), inWidth, aggClauseCosts(cp, &hashSpec, split))
		if aggNode.GroupingSets != nil {
			if c, ok := groupingSetsHashedCost(cp, &hashSpec, inputRows, inputStartup, inputTotal, inWidth); ok {
				hashCost = c
			}
		}
		addAggPath(grouped, &Path{
			Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &hashSpec,
			Rel: grouped, Rows: numGroups,
			DisabledNodes: disabledNodesFor(!ps.EnableHashAgg, seed),
			Cost:          hashCost,
			Children:      []*Path{seed},
		}, groupAggHashedProducer)
	}
}

// groupingSetsHashable is the grouping-sets half of the HASHED gate. PG
// hashes no grouping with an ordered aggregate (numOrderedAggs), grouping
// sets included; goopg keeps the hashed path for one only when its sets form
// no rollup the sorted arm can run, so the grouping still has a path
// (M0148-0001j1).
func groupingSetsHashable(a *Aggregate) bool {
	if a.GroupingSets == nil {
		return false
	}
	if !groupingHasSpecialAgg(a) {
		return true
	}
	_, sortable := rollupSortKeys(a)
	return !sortable
}

// groupingSetsHashTooBig is consider_groupingsets_paths' unsorted-arm check
// (planner.c): every set hashed must fit hash_mem
// (estimate_hashagg_tablesize over the grouped rel's rows), or no all-hashed
// path is made and the sorted arm's sorted or mixed paths stand
// (M0146-0020b). Only grouping sets with a sorted path to fall back on are
// gated; PG does not gate when no set is sortable either.
func groupingSetsHashTooBig(cp costParams, a *Aggregate, seed *Path, numGroups float64) bool {
	if a.GroupingSets == nil || cp.workMem <= 0 || groupingHasSpecialAgg(a) {
		return false
	}
	if _, ok := rollupSortKeys(a); !ok {
		return false
	}
	size := aggClauseCosts(cp, a, aggSplitSimple).hashEntrySize(len(a.Aggs), float64(pathWidth(seed))) * numGroups
	return size > float64(cp.workMem)
}

// groupingSetsHashedCost prices consider_groupingsets_paths' all-hashed path
// the way create_groupingsets_path (pathnode.c) prices its rollups
// (M0146-0009o): one hashed rollup per non-empty grouping set, each with its
// own column count and group count, and the empty sets `()` as one
// non-hashed rollup of their own, which makes the strategy AGG_MIXED.
//
//   - The first rollup reads the input: cost_agg over the input's costs.
//     Under AGG_MIXED cost_agg's CPU arm is the sorted one (output on the
//     fly, startup = the input's startup) while the hash spill tail still
//     applies, so its startup is the input's plus the spill writes.
//   - Every later hashed rollup adds cost_agg(AGG_HASHED) with no input
//     cost; the empty-set rollup adds cost_agg(AGG_SORTED) over zero
//     columns, likewise without input cost.
//
// Pricing the whole aggregate as one hash over the union of the sets'
// columns, with the summed group count, charged every set's groups to one
// table and lost the regress `groupingsets` cases' MixedAggregate to a
// Sort-fed GroupAggregate once the summed count reached the input.
func groupingSetsHashedCost(cp costParams, a *Aggregate, inputRows, inputStartup, inputTotal float64, inWidth int) (Cost, bool) {
	perSet, ok := groupingSetGroupCounts(a, int64(inputRows))
	if !ok {
		return Cost{}, false
	}
	nAggs, ac := len(a.Aggs), aggClauseCosts(cp, a, aggSplitSimple)
	empty := 0
	for _, set := range a.GroupingSets {
		if len(set) == 0 {
			empty++
		}
	}
	mixed := empty > 0
	first := true
	var cost Cost
	for i, set := range a.GroupingSets {
		if len(set) == 0 {
			continue
		}
		g := float64(perSet[i])
		if first {
			cost = costAggClause(cp, AggStrategyHashed, inputRows, inputStartup, inputTotal, len(set), g, nAggs, inWidth, ac)
			if mixed {
				// cost_agg AGG_MIXED: the sorted arm's startup plus the
				// spill tail's startup share (the hashed arm's startup less
				// its blocking CPU part).
				blocking := inputTotal + ac.transPerTuple*inputRows +
					cp.cpuOperatorCost*float64(len(set))*inputRows
				cost.Startup = inputStartup + (cost.Startup - blocking)
			}
			first = false
			continue
		}
		c := costAggClause(cp, AggStrategyHashed, inputRows, 0, 0, len(set), g, nAggs, inWidth, ac)
		cost.Total += c.Total
	}
	if first {
		// Only empty sets: not a hashed path (consider_groupingsets_paths
		// returns when new_rollups is NIL).
		return Cost{}, false
	}
	if empty > 0 {
		c := costAggSortedRollup(cp, inputRows, 0, 0, 0, float64(empty), ac)
		cost.Total += c.Total
	}
	return cost, true
}

// indexOrderedAggInput is the surviving half of
// `applyIndexOrderedGroupingRule`: the catalog matcher + `buildIndexOrderedScan`
// as a candidate builder. It runs on a SHALLOW CLONE of the spec (the builder
// remaps GroupExprs/Args to narrowed positions and sets GroupKeyOrder) with a
// CLONED Filter node (the builder mutates `filt.Predicate`/`filt.Child` in
// place — the shared original must not move, or the hashed candidate's input
// would silently change underneath it).
//
// Fail-closed three ways: child shape must be SeqScan or Filter-over-SeqScan
// (the rule's scope); the returned child must still contain the Filter when
// one was present (the builder's non-narrowing arm drops it — declining here
// rather than replicating that); no usable index ⇒ absent. The deleted proxy
// gate (`enable_hashagg = off`) is deliberately NOT re-checked: price
// competition replaces it, and the GUC-on PK-FD pin (§5 gate) adjudicates.
// searchRelIndexPath returns the cheapest unparameterised index path on idxChild's index
// in the pathlist of the search rel child came from. It is nil when child is not a
// join-search product (the legacy arm) or the rel holds no such path — the caller keeps
// its own estimate then.
func searchRelIndexPath(child, idxChild Node) *Path {
	rel := searchedJoinInputRelOf(child)
	if rel == nil {
		return nil
	}
	n := idxChild
	if f, ok := n.(*Filter); ok {
		n = f.Child
	}
	var idx *catalog.Index
	switch x := n.(type) {
	case *IndexOnlyScan:
		idx = x.Index
	case *IndexScan:
		idx = x.Index
	}
	if idx == nil {
		return nil
	}
	var best *Path
	for _, p := range rel.Pathlist {
		if p == nil || p.Kind != PathIndexScan || p.IndexInfo != idx || p.RequiredOuter != 0 {
			continue
		}
		if best == nil || p.Cost.Total < best.Cost.Total {
			best = p
		}
	}
	return best
}

func indexOrderedAggInput(aggNode *Aggregate, child Node, cat catalog.Catalog) (newChild Node, spec *Aggregate, ok bool) {
	if aggNode == nil || cat == nil {
		return nil, nil, false
	}
	if aggNode.Mode != AggModeSimple || aggNode.GroupingSets != nil || len(aggNode.GroupExprs) == 0 {
		return nil, nil, false
	}
	// Plain column refs only (the rule's scope line); duplicate names bail.
	groupCols := make([]string, len(aggNode.GroupExprs))
	groupSet := make(map[string]bool, len(aggNode.GroupExprs))
	for i, g := range aggNode.GroupExprs {
		cr, ok := g.(*ColumnRef)
		if !ok {
			return nil, nil, false
		}
		if groupSet[cr.Name] {
			return nil, nil, false
		}
		groupSet[cr.Name] = true
		groupCols[i] = cr.Name
	}

	clone := *aggNode
	var filtClone *Filter
	scanChild := clone.Child
	if f, isFilt := scanChild.(*Filter); isFilt {
		fc := *f
		filtClone = &fc
		scanChild = fc.Child
		clone.Child = filtClone
	}
	seqScan, ok := scanChild.(*SeqScan)
	if !ok || seqScan.Table == nil || seqScan.TableSample != nil {
		return nil, nil, false
	}
	for _, idx := range plannerIndexes(cat, seqScan.Table) {
		if idx == nil || idx.DeclaredHash || idx.HasPredicate {
			continue
		}
		// A full ordered scan binds no key column, and goopg stores no index
		// entry whose key has a NULL column: over a nullable key column the
		// scan would drop those rows (a GROUP BY lost its NULL group).
		if !indexUnboundKeysNotNull(seqScan.Table, idx, 0) {
			continue
		}
		if idx.Method != "" && idx.Method != "btree" {
			continue
		}
		if len(idx.Columns) < len(groupCols) {
			continue
		}
		prefix := idx.Columns[:len(groupCols)]
		ordered := true
		prefixSet := make(map[string]bool, len(prefix))
		for i, c := range prefix {
			if i < len(idx.ColDescending) && idx.ColDescending[i] {
				ordered = false
				break
			}
			if i < len(idx.ColNullsFirst) && idx.ColNullsFirst[i] {
				ordered = false
				break
			}
			prefixSet[c] = true
		}
		if !ordered || len(prefixSet) != len(groupSet) {
			continue
		}
		match := true
		for c := range groupSet {
			if !prefixSet[c] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		built, ok := buildIndexOrderedScan(seqScan, idx, &clone, filtClone)
		if !ok {
			continue
		}
		// Fail-closed on the dropped Filter: the builder's non-narrowing
		// arm returns a bare IndexScan, abandoning the predicate. The
		// narrowed arm returns the (cloned) Filter itself.
		if filtClone != nil && built != Node(filtClone) {
			continue
		}
		// The retired rule skipped an index child when the session
		// disabled that scan shape (review/260831-2 X-8); the producer
		// declines the variant instead of offering an unusable input.
		if scanShapeDisabled(built, cat) {
			continue
		}
		order := make([]int, len(prefix))
		for i, c := range prefix {
			for gi, gc := range groupCols {
				if gc == c {
					order[i] = gi
					break
				}
			}
		}
		clone.GroupKeyOrder = order
		return built, &clone, true
	}
	return nil, nil, false
}

// groupKeyOrdering is one GroupByOrdering of get_useful_group_keys_orderings
// (pathkeys.c): the group sort keys in a candidate order and, for a
// reordering, the GroupExprs index of each key (the Group Key: line's order).
type groupKeyOrdering struct {
	keys  []SortKey
	order []int // nil: the written (processed group clause) order
}

// groupKeyOrder returns the Aggregate.GroupKeyOrder for this ordering: its
// own permutation, or prev (the written-order rendering) when it is the
// original ordering.
func (o groupKeyOrdering) groupKeyOrder(prev []int) []int {
	if o.order == nil {
		return prev
	}
	return append([]int(nil), o.order...)
}

// groupKeyPositions is the GroupExprs index of each GROUP BY key in the
// processed group clause order — root->group_pathkeys' first
// num_groupby_pathkeys entries. The presorted-aggregate keys
// (adjust_group_pathkeys_for_groupagg) carry these same keys first and the
// aggregates' ORDER BY / DISTINCT keys behind them; groupKeyOrderings
// reorders only the GROUP BY prefix.
func groupKeyPositions(aggNode *Aggregate) []int {
	ks := groupClauseKeys(aggNode)
	pos := make([]int, len(ks))
	for i, k := range ks {
		pos[i] = k.Pos
	}
	return pos
}

// groupKeyOrderings is get_useful_group_keys_orderings (pathkeys.c,
// M0148-0001e): always the written order; and, when enable_group_by_reordering
// is on, the input is sorted in some way its pathkeys are not already a prefix
// of the group keys, the keys reordered by group_keys_reorder_by_pathkeys —
// the input's matching prefix first, in input order, then the rest in written
// order — provided at least one key matched, incremental sort is on or every
// key matched, and the result differs from the written order.
//
// keys may be the presorted-aggregate keys: the GROUP BY keys (pos, in order)
// followed by the aggregates' sort keys. As in group_keys_reorder_by_pathkeys
// only that GROUP BY prefix (num_groupby_pathkeys) is reordered — the walk
// stops at the input's first pathkey past it — and the aggregate keys stay
// behind it (list_concat_unique_ptr), so `GROUP BY x, y` with
// `array_agg(DISTINCT w)` over a (y, x, w) index groups as `y, x` with no Sort.
func groupKeyOrderings(u *pathkeyUsefulness, inputKeys []PathKey, keys []SortKey, pos []int, cp costParams, ps PlannerSettings, groupExprs []Expr) []groupKeyOrdering {
	out := []groupKeyOrdering{{keys: keys}}
	ng := len(pos)
	if ng == 0 || ng > len(keys) || !ps.EnableGroupByReordering || len(inputKeys) == 0 {
		return out
	}
	// The GROUP BY prefix must be the processed group clause itself; a key
	// list built some other way is offered only as written.
	for i, p := range pos {
		if p < 0 || p >= len(groupExprs) || !exprEqual(keys[i].Expr, groupExprs[p]) {
			return out
		}
	}
	groupPK := pathkeysForSortKeys(keys)
	if contained, _ := u.countContainedIn(groupPK, inputKeys); contained {
		return out // pathkeys_contained_in(path->pathkeys, group_pathkeys)
	}
	perm, n := reorderGroupKeysByPathkeys(u, inputKeys, groupPK[:ng])
	if n == 0 || !(cp.enableIncrementalSort || n == ng) {
		return out
	}
	identity := true
	for i, j := range perm {
		if i != j {
			identity = false
			break
		}
	}
	if identity {
		return out // compare_pathkeys(...) == PATHKEYS_EQUAL
	}
	rk := make([]SortKey, 0, len(keys))
	order := make([]int, len(perm))
	for i, j := range perm {
		rk = append(rk, keys[j])
		order[i] = pos[j]
	}
	rk = append(rk, keys[ng:]...)
	return append(out, groupKeyOrdering{keys: rk, order: order})
}

// reorderGroupKeysByPathkeys is group_keys_reorder_by_pathkeys (pathkeys.c):
// walk the input's pathkeys and move each that is a group key to the front,
// stopping at the first that is not; the remaining group keys follow in
// their written order. It returns the permutation (indices into groupPK) and
// the number of keys the input's ordering covers.
func reorderGroupKeysByPathkeys(u *pathkeyUsefulness, inputKeys, groupPK []PathKey) ([]int, int) {
	used := make([]bool, len(groupPK))
	perm := make([]int, 0, len(groupPK))
	for _, ik := range inputKeys {
		if len(perm) >= len(groupPK) {
			break
		}
		found := -1
		for j, gk := range groupPK {
			if used[j] {
				continue
			}
			if u.pathKeyEqual(ik, gk) || (ik.SortAsc == gk.SortAsc && ik.NullsFirst == gk.NullsFirst &&
				ik.GroupingNulled == gk.GroupingNulled && u.equivalentWithin(ik.Expr, gk.Expr)) {
				found = j
				break
			}
		}
		if found < 0 {
			break
		}
		used[found] = true
		perm = append(perm, found)
	}
	n := len(perm)
	for j := range groupPK {
		if !used[j] {
			perm = append(perm, j)
		}
	}
	return perm, n
}
