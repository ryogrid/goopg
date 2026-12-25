package optimizer

// M0127-P5.5-d — the two structurally simple `createPlan` arms:
// `create_seqscan_plan` (createplan.c:2910) and `create_sort_plan`
// (createplan.c:2177).
//
// PG oracle: `create_seqscan_plan` (createplan.c:2910) reached through
// `create_scan_plan` (createplan.c:558), and `create_sort_plan`
// (createplan.c:2177) over `make_sort_from_pathkeys` (createplan.c:6482).
// Design: leftdeep-joins 03 §3, §5.3, §10.
//
// Why these two share a slice: both consume machinery earlier slices built and
// add none of their own. The seq-scan arm is `createIndexScanPlan`'s mirror
// over the same leaf resolver (`scanLeafFor`, createplanindex.go) with the
// probe machinery removed; the sort arm is the first arm with a CHILD path,
// and it exists now because P5.4c's merge paths already carry `PathSort`
// children (`sortPathFor`, joinpathsmerge.go) — the join arms of P5.5-e call
// `createPlan` on their children, so the sort arm must exist before the merge
// arm can be written.
//
// What each arm deliberately does NOT do:
//
//   - The seq-scan arm does not return `p.Rel.baseLeaf` verbatim even when the
//     leaf's base scan already IS a `*SeqScan`. PG rebuilds a fresh node, and
//     so does this arm: the emitted tree must never alias nodes the pre-search
//     pipeline still owns (`attachRelationLocalFilters` matches leaves by
//     POINTER identity), and rebuilding unconditionally means the identity
//     copy is exercised on every path rather than only on the rare
//     `*IndexScan`-leaf demotion. `scanIdentity` carries the four
//     `*SeqScan`-only fields for exactly this arm, so the rebuild is lossless.
//   - The sort arm does not reproduce `create_sort_plan`'s CP_SMALL_TLIST
//     request (createplan.c:2188: ask the child for a narrower tlist so the
//     sort moves less data). goopg's nodes have no tlist negotiation — a
//     node's schema is fixed by its builder — so the sort carries the child's
//     full width. A cost/width divergence, not a correctness one; ledgered.
//   - The sort arm does not resolve pathkeys to child tlist COLUMNS the way
//     `prepare_sort_from_pathkeys` (createplan.c:6300) does, with its EC
//     search and resjunk additions. goopg's executor Sort evaluates
//     `SortKey.Expr` against the child row directly, so the expression IS the
//     resolution; whether its ColumnRefs are in the child's coordinate space
//     is 03 §10's coordinate-map assertion (P5.5-f), which attaches at the
//     search boundary, not per arm.
//
// Live since M0127-P5.9 (2026-08-06): `GOOPG_PGSHAPED_DP` defaults ON and
// `planSelect` calls the search, so plans and rows DO move here. Validated by
// `createplansimple_test.go`, no longer in isolation.

import "fmt"

// createSeqScanPlan is `create_seqscan_plan` (createplan.c:2910) at goopg's
// fidelity: a fresh `*SeqScan` carrying the LEAF's identity, under the leaf's
// re-created local-qual `*Filter` wrappers.
//
// The interesting case is a leaf whose base scan is an `*IndexScan`: the
// pipeline chose an index probe for this relation, and the search costed a
// sequential scan cheaper — the arm DEMOTES the leaf to the seq scan the path
// priced. The reverse promotion is `createIndexScanPlan`'s job, and both go
// through `scanIdentityOf`, so the set of fields that survives either rewrite
// is stated once.
//
// The preconditions panic, per createplan.go's contract (a producer bug, not a
// recoverable condition), and each names the wrong answer it prevents:
//
//   - a parameterised seq-scan path is undischargeable — a seq scan reads no
//     parameter, so nothing above it can ever bind `RequiredOuter` and the
//     plan cannot be built (PG cannot construct one: `create_seqscan_path`'s
//     only caller passes `required_outer` from the rel's lateral refs, which
//     goopg's search has none of);
//   - pathkeys on a seq-scan path claim an ordering a heap scan does not
//     deliver, and a merge join above would trust it and emit wrong rows;
//   - index detail (`IndexInfo` / `IndexClauses`) on a seq-scan path means a
//     producer costed a probe and labelled it a seq scan — building either
//     interpretation silently discards the other.
func createSeqScanPlan(p *Path) Node {
	if p.Rel == nil {
		panic("createPlan: PathSeqScan with no RelOptInfo")
	}
	id, rewrap, ok := scanLeafFor(p.Rel.baseLeaf)
	if !ok {
		panic(fmt.Sprintf("createPlan: PathSeqScan over relset %#08x whose leaf is not a rebuildable base scan", uint32(p.Rel.Relids)))
	}
	if p.RequiredOuter != 0 {
		panic(fmt.Sprintf("createPlan: parameterised PathSeqScan over relset %#08x; a seq scan reads no parameter, so nothing can discharge it", uint32(p.Rel.Relids)))
	}
	if len(p.Pathkeys) != 0 {
		panic(fmt.Sprintf("createPlan: PathSeqScan over relset %#08x claims an ordering; a heap scan delivers none", uint32(p.Rel.Relids)))
	}
	if p.IndexInfo != nil || len(p.IndexClauses) != 0 {
		panic(fmt.Sprintf("createPlan: PathSeqScan over relset %#08x carries index detail; a costed probe was labelled a seq scan", uint32(p.Rel.Relids)))
	}
	return rewrap(&SeqScan{
		pos:   id.pos,
		Table: id.table,
		Alias: id.alias,
		// The schema is the LEAF's, never synthesised — every ColumnRef in
		// every clause of the search was resolved against these coordinates
		// (createplanindex.go's file header, loss #1).
		schema:                id.schema,
		// The leaf's statement-unique range-table identity, as the index
		// and bitmap arms carry it (createplanindex.go). Without it EXPLAIN
		// cannot name this scan's columns and falls back to another level's
		// relation (M0146-0005t).
		RTID:                  id.rtid,
		EstRelRows:            id.estRelRows,
		SmallDim:              id.smallDim,
		UniqueKeys:            id.uniqueKeys,
		exprKeys:              id.exprKeys,
		LockParentOID:         id.lockParentOID,
		SkipIfVanished:        id.skipIfVanished,
		InheritParentOID:      id.inheritParentOID,
		PrivilegeCheckRole:    id.privilegeCheckRole,
		PrivilegeCheckRoleSet: id.privilegeCheckRoleSet,
	})
}

// createSortPlan is `create_sort_plan` (createplan.c:2177): recurse into the
// one child, then wrap it in the executor's `*Sort` delivering the path's own
// pathkeys.
//
// The key translation is direction-only: `PathKey.SortAsc` was defined
// (pathkeys.go) with PG's ascending-true sense while the executor's
// `SortKey.Desc` is descending-true, so the arm negates; `NullsFirst` has the
// same sense on both sides. An empty pathkey list is a sort that orders by
// nothing — `sortPathFor` cannot produce one (it exists to deliver an
// ordering), so it panics as a producer bug rather than building a Sort the
// executor would run as an expensive no-op.
//
// `RequiredOuter` is deliberately NOT checked here: PG's `create_sort_plan`
// does not check it either, and the refusal belongs to the JOIN that would
// have to discharge it (`tryMergeJoinPath` already refuses a parameterised
// merge input before ever wrapping it in a sort, joinpathsmerge.go:344).
//
// The child's `outputLayout` (M0127-P5.5-e-i) passes through UNCHANGED, and
// that is the whole content of a sort's coordinate story: a sort reorders rows,
// never columns, so output column i is still the child's column i and still the
// same pre-search binding coordinate. Returning it rather than nil is what lets
// a merge join sit above a sorted child and still re-base its keys.
//
// The KEYS, however, do not pass through: they are `PathKey.Expr`s, written like
// every other expression the search reasons about in pre-search BINDING
// coordinates, while the emitted `*Sort` evaluates them against its CHILD's row.
// For a child whose `baseOffset` is 0 those coincide, which is why P5.5-d could
// ship without noticing; for a rel that was not first in binding order they do
// not, and the sort silently orders by whichever column landed at that index.
// `translateToLayout` (createplanjoin.go) re-bases them, the same function and
// therefore the same `scopeIgnore` policy the join arms use — rule #2, sibling
// paths must agree about what a coordinate means.
//
// A nil child layout means the coordinates are unknown (the C0 bridge's prebuilt
// subtree — see `outputLayout`'s doc). There is nothing to translate against, so
// the keys are emitted as written; the only producer that can reach this is the
// bridge, whose subtree was never expressed in binding coordinates in the first
// place.
// createAggPlan is the PathAgg arm (C-15): emit the path's aggregate spec
// over the built input with the path's strategy. The spec is COPIED, never
// rebound in place — sibling candidates share it, and the index-driven
// variant's narrowed clone must not leak into them. The B-01c input-target
// stamp is NOT applied here: the planner recomputes it on the emitted node
// after the producer returns (same site as today), ordered after any
// index-narrowing remap.
//
// The returned layout is nil: an Aggregate reorders columns (group keys +
// agg outputs + passthrough), so no binding map of the child survives it —
// the same nil `baseRelLayout` yields for any upper rel without a baseLeaf.
// Callers above the seam work in Nodes (Output schemas), never layouts.
func createAggPlan(p *Path) (Node, outputLayout) {
	if p.Agg == nil {
		panic("createPlan: PathAgg with no aggregate spec")
	}
	if len(p.Children) != 1 {
		panic(fmt.Sprintf("createPlan: PathAgg with %d children, want exactly 1", len(p.Children)))
	}
	child, _ := createPlanNode(p.Children[0])
	if child == nil {
		panic("createPlan: PathAgg over a child path that built no node")
	}
	out := *p.Agg
	out.Child = child
	out.Strategy = p.AggStrategy
	return &out, nil
}

// createFinalizeAggPlan is the PathFinalizeAgg arm (C-19g's remainder): emit
// the parallel `Finalize -> Gather -> Partial` shape for the GROUP_AGG rel's
// winning split candidate.
//
// It does NOT recurse through its own gather/partial children. Those exist to
// carry the price (partialaggupper.go composes the cost from all three arms and
// a trace shows them), but the three NODES cannot be built independently:
// goopg's Final aggregate holds a `PartialSource` pointer at the very
// `*Aggregate` its Gather runs, and the Partial publishes group states through
// that pointer rather than emitting rows. So the arm walks to the bottom of the
// chain, builds the ONE input subtree, and hands the shape to `splitAggregate`
// (parallel.go) — the identical constructor `MaybeAddGather` calls, which is
// what makes a path-model split and a post-pass split byte-identical rather
// than merely similar (rule #2: sibling paths must agree).
//
// Every refusal is a panic, per createplan.go's contract: a path reaching here
// in one of these shapes is a producer bug.
func createFinalizeAggPlan(p *Path) (Node, outputLayout) {
	if p.Agg == nil {
		panic("createPlan: PathFinalizeAgg with no aggregate spec")
	}
	if p.ParallelWorkers <= 0 {
		panic(fmt.Sprintf("createPlan: PathFinalizeAgg planning %d workers", p.ParallelWorkers))
	}
	// Finalize -> Gather -> Partial -> input, or (M0146-0003 S6) the
	// presorted split Finalize -> GatherMerge -> Sort -> Partial ->
	// input. The child path kind names which.
	if len(p.Children) != 1 || p.Children[0] == nil {
		panic("createPlan: PathFinalizeAgg without a boundary child")
	}
	if p.Children[0].Kind == PathGatherMerge {
		return createFinalizeAggSortedPlan(p)
	}
	if p.Children[0].Kind != PathGather {
		panic("createPlan: PathFinalizeAgg without a PathGather child")
	}
	gather := p.Children[0]
	if len(gather.Children) != 1 || gather.Children[0] == nil || gather.Children[0].Kind != PathAgg {
		panic("createPlan: PathFinalizeAgg's Gather without a partial PathAgg child")
	}
	partial := gather.Children[0]
	if len(partial.Children) != 1 || partial.Children[0] == nil {
		panic("createPlan: PathFinalizeAgg's partial aggregate without an input")
	}
	child, layout := createPlanNode(partial.Children[0])
	if child == nil {
		panic("createPlan: PathFinalizeAgg over a child path that built no node")
	}
	simple := *p.Agg
	simple.Child = child
	simple.Strategy = p.AggStrategy
	// `splitAggregate` stamps the driving scan itself (stampParallelScan) and
	// returns the Final node; the producer has already established that a
	// driving scan exists, which is the same precondition `gatherChildPlan`
	// enforces for a plain Gather.
	built, ok := splitAggregate(&simple, p.ParallelWorkers).(*Aggregate)
	if !ok || built == nil {
		panic("createPlan: PathFinalizeAgg: splitAggregate built no aggregate")
	}
	if built.PartialSource == nil || drivingScan(built.PartialSource.Child) == nil {
		panic("createPlan: PathFinalizeAgg over a subtree with no driving scan; every worker would read the whole relation")
	}
	// M0141-S2b-16: the partial input is a prebuilt serial subtree, so its
	// driving scan still carries serial rows; give it the per-worker figure,
	// with the divisor the Gather path was priced with (gatherChildPlan's
	// rule).
	if built.PartialSource.Child != child {
		perWorkerDisplayRows(built.PartialSource.Child, gatherPathDivisor(gather, partial))
	}
	// M0146-0182: the Gather and the Partial splitAggregate built carry the
	// costs of the paths they implement, as every search-produced node does.
	if g, ok := built.Child.(*Gather); ok {
		stampPlanCost(g, gather)
		stampPlanCost(built.PartialSource, partial)
	}
	return built, layout
}

// createFinalizeAggSortedPlan is the PathFinalizeAgg arm for the
// M0146-0003 S6 presorted split: `Finalize GroupAggregate ->
// GatherMerge -> Sort -> Partial HashAggregate`. Like the hashed arm
// above it does NOT recurse through its own boundary/sort/partial
// children — the Partial node's `PartialEmit` flag and the Finalize's
// `PartialSource` pairing are one construction, so the arm walks to the
// bottom of the chain, builds the ONE input subtree, and hands the
// shape to `splitAggregateTransportSorted` (parallel.go).
//
// M0146-0027 slice 3 adds the sibling sorted-INPUT shape — `Finalize
// GroupAggregate -> GatherMerge -> Partial GroupAggregate -> Sort ->
// input`, upstream's `create_agg_path(… AGG_SORTED,
// AGGSPLIT_INITIAL_SERIAL …)` arm (planner.c:7518-7560) — dispatched on
// the GatherMerge child's kind: a PathSort child is the presorted arm,
// a PathAgg child is the sorted-input arm (its own child is the
// worker-side Sort). The builders differ only in where the Sort node
// and the strategy marking sit; both feed the same merge keys and the
// same `openSortedPartialTransport` finalize.
//
// Every refusal is a panic, per createplan.go's contract: a path
// reaching here in one of these shapes is a producer bug.
func createFinalizeAggSortedPlan(p *Path) (Node, outputLayout) {
	gm := p.Children[0]
	if len(gm.Children) != 1 || gm.Children[0] == nil {
		panic("createPlan: PathFinalizeAgg's GatherMerge without a child")
	}
	sub := gm.Children[0]

	var input *Path
	sortedInput := sub.Kind == PathAgg
	// M0146-0240: a sorted partial over an input already ordered by the
	// group keys (make_ordered_path) has no worker Sort of its own.
	presortedInput := false
	switch {
	case sub.Kind == PathSort:
		// Presorted arm: Finalize -> GatherMerge -> Sort -> Partial -> input.
		srt := sub
		if len(srt.Children) != 1 || srt.Children[0] == nil || srt.Children[0].Kind != PathAgg {
			panic("createPlan: PathFinalizeAgg's worker Sort without a partial PathAgg child")
		}
		partial := srt.Children[0]
		if len(partial.Children) != 1 || partial.Children[0] == nil {
			panic("createPlan: PathFinalizeAgg's partial aggregate without an input")
		}
		input = partial.Children[0]
	case sortedInput:
		// Sorted-input arm: Finalize -> GatherMerge -> Partial -> Sort -> input,
		// or Partial -> input when the input is presorted (orderedPartialInput).
		partial := sub
		if len(partial.Children) != 1 || partial.Children[0] == nil {
			panic("createPlan: PathFinalizeAgg's sorted partial without an input")
		}
		srt := partial.Children[0]
		if srt.Kind != PathSort {
			input, presortedInput = srt, true
			break
		}
		if len(srt.Children) != 1 || srt.Children[0] == nil {
			panic("createPlan: PathFinalizeAgg's sorted-partial Sort without an input")
		}
		input = srt.Children[0]
	default:
		panic("createPlan: PathFinalizeAgg's GatherMerge over neither Sort nor sorted partial")
	}

	child, layout := createPlanNode(input)
	if child == nil {
		panic("createPlan: PathFinalizeAgg over a child path that built no node")
	}
	simple := *p.Agg
	simple.Child = child
	keys, ok := transportGroupSortKeys(&simple)
	if !ok {
		panic("createPlan: PathFinalizeAgg's sorted arm over a group key no merge key can name")
	}
	var built *Aggregate
	if sortedInput {
		var inputKeys []SortKey
		if !presortedInput {
			inputKeys = groupKeysSortKeys(&simple)
		}
		built = splitAggregateTransportSortedInput(&simple, p.ParallelWorkers, keys, inputKeys)
	} else {
		built = splitAggregateTransportSorted(&simple, p.ParallelWorkers, keys)
	}
	if built.PartialSource == nil || drivingScan(built.PartialSource.Child) == nil {
		panic("createPlan: PathFinalizeAgg over a subtree with no driving scan; every worker would read the whole relation")
	}
	// M0141-S2b-16, same rule as the hashed arm: the prebuilt serial
	// subtree's driving scan still carries serial rows; give it the
	// per-worker figure with the divisor the merge boundary was priced
	// with. `sub` is the merge's own child path in both shapes — its
	// Rows are the per-worker partial output, so gatherPathDivisor
	// recovers exactly the divisor the crossing count was priced with.
	if built.PartialSource.Child != child {
		perWorkerDisplayRows(built.PartialSource.Child, gatherPathDivisor(gm, sub))
	}
	stampSortedSplitChain(built, gm, sub, sortedInput)
	return built, layout
}

// stampSortedSplitChain gives the nodes the sorted split built between the
// Finalize and its input the costs of the paths they implement (M0146-0182).
// Unstamped, they fell to the legacy display estimate: TPC-DS Q76's Gather
// Merge printed its Sort's startup, without parallel_setup_cost, and the
// per-worker group count as its rows, where PG prints cost_gather_merge's
// figures over compute_gather_rows. gm is the GatherMerge path and sub its
// child: the worker Sort over the Partial (presorted arm), or the sorted
// Partial over its Sort (sorted-input arm).
func stampSortedSplitChain(built *Aggregate, gm, sub *Path, sortedInput bool) {
	merge, ok := built.Child.(*GatherMerge)
	if !ok || len(sub.Children) != 1 {
		return
	}
	stampPlanCost(merge, gm)
	below := sub.Children[0]
	if sortedInput {
		stampPlanCost(built.PartialSource, sub)
		if srt, ok := built.PartialSource.Child.(*Sort); ok {
			stampPlanCost(srt, below)
		}
		return
	}
	if srt, ok := merge.Child.(*Sort); ok && srt.Child == Node(built.PartialSource) {
		stampPlanCost(srt, sub)
		stampPlanCost(built.PartialSource, below)
	}
}

// createDistinctPlan is the PathDistinct arm (C-16): emit the path's
// DISTINCT spec over the built input — `*Distinct` (hash dedup), or
// `DistinctOn` with all-output-columns keys when the path is Unique
// (streaming adjacent dedup over the producer-stacked Sort, C-16b).
// The KeyCols cover every output position that is not constant, which is
// exactly full-row dedup; the child order contract ("equal keys contiguous") holds because
// the unique arm is only ever offered over the producer's own Sort.
//
// The returned layout is nil, as for the aggregate arm: DISTINCT preserves
// columns positionally (dedup, not projection), but the layout describes
// BINDING coordinates and the producers above the seam work in Nodes —
// the same nil `baseRelLayout` yields for any upper rel without a baseLeaf.
// Callers above the seam never read it (C-12 precedent).
func createDistinctPlan(p *Path) (Node, outputLayout) {
	if p.Distinct == nil {
		panic("createPlan: PathDistinct with no distinct spec")
	}
	if len(p.Children) != 1 {
		panic(fmt.Sprintf("createPlan: PathDistinct with %d children, want exactly 1", len(p.Children)))
	}
	child, _ := createPlanNode(p.Children[0])
	if child == nil {
		panic("createPlan: PathDistinct over a child path that built no node")
	}
	if p.Unique {
		return &DistinctOn{pos: p.Distinct.pos, Child: child, KeyCols: p.Distinct.keyCols(), schema: p.Distinct.schema,
			// M0146-0027 slice 2: the per-worker dedup marker — true only
			// on the `Unique -> Gather Merge -> Unique` shape's inner node,
			// where a leader-side Unique re-dedups the merge. The parallel
			// walks descend only a marked node (plan.go PartialUnique).
			PartialUnique: p.Distinct.PartialUnique}, nil
	}
	return &Distinct{pos: p.Distinct.pos, Child: child, schema: p.Distinct.schema, SortKeys: p.Distinct.SortKeys, Redundant: p.Distinct.Redundant}, nil
}

// createUniquePlan is the PathUnique arm (M0142-0008c-1): emit a
// `*DistinctOn` keyed by `p.UniqueKeyCols` over the built child — always
// `DistinctOn`, never `*Distinct` (unlike PathDistinct's two-shape choice):
// the dedup keys are a subset of the row. The child is `p.Children[0]` —
// the Sort `createUniquePath` stacked over the SEMI RHS's cheapest-total
// path, or for UNIQUE_PATH_HASH (`p.UniqueHashed`) the unsorted subpath
// itself, deduplicated by a hashed DistinctOn (M0146-0005dk).
func createUniquePlan(p *Path) (Node, outputLayout) {
	if len(p.Children) != 1 {
		panic(fmt.Sprintf("createPlan: PathUnique with %d children, want exactly 1", len(p.Children)))
	}
	child, lay := createPlanNode(p.Children[0])
	if child == nil {
		panic("createPlan: PathUnique over a child path that built no node")
	}
	// The dedup keeps whole child rows, so it publishes the child's columns
	// in the child's coordinates: a join above re-bases its quals through
	// this layout (M0146-0005dk — a base-relation RHS has one, where the
	// prebuilt subquery leaf had none to pass on).
	keyCols := p.UniqueKeyCols
	if len(p.UniqueExprs) > 0 {
		// Problem-space uniq exprs (a pulled base-relation RHS): their
		// positions are wherever the built child placed those columns.
		if lay == nil {
			panic("createPlan: PathUnique with problem-space uniq exprs over a child with no layout")
		}
		idx := lay.bindingIndex()
		keyCols = make([]int, len(p.UniqueExprs))
		for i, e := range p.UniqueExprs {
			cr, ok := e.(*ColumnRef)
			pos, found := idx[cr.Index]
			if !ok || !found {
				panic(fmt.Sprintf("createPlan: PathUnique uniq expr %v is not among its child's output columns", e))
			}
			keyCols[i] = pos
		}
	}
	return &DistinctOn{pos: child.Pos(), Child: child, KeyCols: keyCols, schema: child.Output(), Hashed: p.UniqueHashed, semiJoin: true}, lay
}

// createWindowPlan is the PathWindow arm (C-18): emit the path's window
// spec over the built input. The spec is COPIED, never rebound in place —
// the same rule `createAggPlan` follows, so a sibling candidate (C-14's
// presorted window, when an Incremental Sort executor exists) cannot see
// another candidate's child.
//
// The B-01c input-target stamp is NOT applied here: `buildWindowStage`
// stamps it on the emitted node after the producer returns, the same
// ordering the aggregate site uses.
//
// The returned layout is nil, as for the aggregate and distinct arms: a
// WindowAgg APPENDS columns to its child's schema, so the child's binding
// map no longer describes the output, and callers above the seam work in
// Nodes rather than layouts.
func createWindowPlan(p *Path) (Node, outputLayout) {
	if p.Window == nil {
		panic("createPlan: PathWindow with no window spec")
	}
	if len(p.Children) != 1 {
		panic(fmt.Sprintf("createPlan: PathWindow with %d children, want exactly 1", len(p.Children)))
	}
	child, _ := createPlanNode(p.Children[0])
	if child == nil {
		panic("createPlan: PathWindow over a child path that built no node")
	}
	unsorted := child
	out := *p.Window
	// R6 (plan-parity-fix-take2): stack the Sort PG's
	// `create_one_window_path` (planner.c:4620) stacks, instead of leaving
	// the executor to sort privately. Three things this buys, in the order
	// they matter to plan parity: the plan text gains the `Sort` PG shows;
	// the whole-input materialisation `windowOp` performed goes away; and —
	// the point of K12 — the ordering requirement becomes visible to the
	// planner, so a node below can eventually be credited for satisfying it
	// rather than every window silently paying for its own sort.
	//
	// `costWindow` already prices this sort (windowsetoppaths.go), so the
	// node is made to EXIST for a cost that was already being charged; no
	// new cost is introduced here. The window rel has a single candidate,
	// so nothing is being re-selected either.
	if keys := windowSortKeys(p.Window); len(keys) > 0 {
		if childDeliversSortKeys(child, keys) {
			// The order is already there. PG only stacks a Sort when the
			// required pathkeys are not already satisfied
			// (`create_one_window_path`), which is precisely the case of a
			// window chain whose consecutive specs share an ordering: the
			// lower WindowAgg emits its input's order untouched, so a second
			// sort would be both a wasted node and a plan PG never prints.
			out.Presorted = true
		} else if n := p.PresortedCount; n > 0 && n < len(keys) &&
			pathkeysContainedIn(inputNodePathkeys(child), pathkeysForSortKeys(keys[:n])) {
			// M0146-0005bx: addWindowPaths priced a partially presorted
			// input as create_one_window_path's Incremental Sort. The
			// prefix claim is re-checked against the built child, so a
			// child that lost its order degrades to the full Sort.
			child = &IncrementalSort{pos: child.Pos(), Child: child, Keys: keys, PresortedCount: n}
			out.Presorted = true
		} else {
			child = &Sort{Child: child, Keys: keys}
			out.Presorted = true
		}
	}
	if srt, ok := child.(planCostSetter); ok && child != unsorted {
		in := p.Children[0]
		srt.setPlanCost(PlanCost{StartupCost: p.WindowInput.Startup, TotalCost: p.WindowInput.Total,
			PlanRows: in.Rows, PlanWidth: TupleWidth(child.Output())})
	}
	out.Child = child
	return &out, nil
}

// windowSortKeys is the ordering `nodeWindowAgg` requires: PARTITION BY
// first, then ORDER BY, which is exactly the comparison order `windowOp`
// applied internally (operators_window.go) and the order
// `create_one_window_path` builds its pathkeys in. Partition columns carry
// no direction of their own — PG sorts them ascending — so they are emitted
// with the zero-value SortKey direction, matching what the executor's
// comparator did for them.
// childDeliversSortKeys reports whether `child` already emits rows in `keys`
// order, so no Sort need be stacked (PG's "pathkeys already satisfied" test).
//
// Two shapes qualify, and deliberately no others — an unknown node is assumed
// UNORDERED, which costs at most a redundant Sort and can never produce wrong
// results:
//
//   - a `*Sort` on exactly these keys (the node this function's caller just
//     built one level down);
//   - a `*WindowAgg` that is itself ordered on exactly these keys — a
//     WindowAgg appends columns and preserves its input's row order, so a
//     chain of window specs sharing one ordering sorts once, as PG does.
func childDeliversSortKeys(child Node, keys []SortKey) bool {
	switch c := child.(type) {
	case *Sort:
		if sortKeysEqual(c.Keys, keys) {
			return true
		}
	case *WindowAgg:
		// Only if the lower window is itself known-ordered on those keys.
		if c.Presorted && sortKeysEqual(windowSortKeys(c), keys) {
			return true
		}
	}
	// M0146-0005ay: pathkeys_contained_in against whatever ordering the
	// child is known to emit — a sorted GroupAggregate's group keys, a
	// merge join's keys, an ordering carried through a Project — the test
	// create_one_window_path applies, and the one addWindowPaths priced.
	return pathkeysContainedIn(inputNodePathkeys(child), pathkeysForSortKeys(keys))
}

// sortKeysEqual compares two key lists by expression identity and direction.
// Conservative: anything `exprEqual` cannot prove equal counts as different,
// which fails toward stacking a Sort.
func sortKeysEqual(a, b []SortKey) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Desc != b[i].Desc || a[i].NullsFirst != b[i].NullsFirst {
			return false
		}
		if !exprEqual(a[i].Expr, b[i].Expr) {
			return false
		}
	}
	return true
}

func windowSortKeys(w *WindowAgg) []SortKey {
	if w == nil {
		return nil
	}
	if len(w.PartitionBy) == 0 && len(w.OrderBy) == 0 {
		return nil
	}
	keys := make([]SortKey, 0, len(w.PartitionBy)+len(w.OrderBy))
	for _, pe := range w.PartitionBy {
		keys = append(keys, SortKey{Expr: pe})
	}
	keys = append(keys, w.OrderBy...)
	return keys
}

// createSetOpPlan is the PathSetOp arm (C-18): emit the path's set-operation
// spec over the two built inputs. `Children[0]` is the LEFT branch and
// `Children[1]` the RIGHT — the order `addSetOpPaths` appended them in, and
// the order the semantics depend on (EXCEPT is not commutative, and
// `SetOp.Output()` reads the left branch's schema).
//
// The returned layout is `baseRelLayout(p.Rel, out)` — nil for every
// pre-M0145-0004 caller for the same reason the other upper arms return
// nil: a set operation has two children and therefore no single child
// layout to pass through, and an upper rel has no baseLeaf. The
// appendrel hoist CHANGED that: a PathSetOp re-targeted onto a leaf rel
// can sit as a join's input, where `joinInputsFor` panics on a nil child
// layout — the emitted node is the leaf's own SetOp (same schema as
// `rel.baseLeaf`), so the contiguous leaf layout is exact.
//
// M0140-0006c-3: a child that is a searched-path pick (either arm's
// `PartialPathlist[0]` — anything that is not the branch's own
// `PathPrebuilt` seed) emits the branch REL's subtree, which is what
// `createPlanNode` produces — the searched emission, WITHOUT the boundary
// wrappers (boundary `*Project`s, `Sort`, `Limit`, `Distinct`,
// `Aggregate`, …) that sit between the branch node and that emission. A
// wholesale `out.Left = built` would therefore emit the searched rel's
// internal schema where the union declared the branch's — a wrong-arity,
// wrong-rows plan whenever the projection is not an identity (`SELECT a`
// over a two-column branch emits (a,b); a dropped `Limit`/`Filter` emits
// rows the branch never produced). `spliceBranchEmission` rebuilds the
// branch's wrapper chain over the substituted emission instead, so the
// union branch keeps its declared output exactly as PG's Append child does.
// The mixed arm's claimed-whole pick never needs the splice: it is a
// `PathPrebuilt` seed over the branch node itself, which builds back to
// that node pointer-identically — the `out.Left != p.SetOp.Left` check
// below skips it.
func createSetOpPlan(p *Path) (Node, outputLayout) {
	if p.SetOp == nil {
		panic("createPlan: PathSetOp with no set-op spec")
	}
	if len(p.Children) != 2 {
		panic(fmt.Sprintf("createPlan: PathSetOp with %d children, want exactly 2", len(p.Children)))
	}
	left, _ := createPlanNode(p.Children[0])
	right, _ := createPlanNode(p.Children[1])
	if left == nil || right == nil {
		panic("createPlan: PathSetOp over a child path that built no node")
	}
	out := *p.SetOp
	out.Left = left
	out.Right = right
	// The splice fires only on searched-emission picks — either arm's
	// `PartialPathlist[0]`, which builds the branch REL's subtree and drops
	// the boundary wrappers above it. A `PathPrebuilt` child is the
	// claimed-whole seed: it IS a whole-branch plan (the branch node itself,
	// or its StripGather serial form), never an emission to re-wrap.
	if p.Children[0].Kind != PathPrebuilt && out.Left != p.SetOp.Left {
		out.Left = spliceBranchEmission(p.SetOp.Left, left)
	}
	if p.Children[1].Kind != PathPrebuilt && out.Right != p.SetOp.Right {
		out.Right = spliceBranchEmission(p.SetOp.Right, right)
	}
	// M0140-0006c-3: the claimed-whole branch markers travel on the PATH,
	// not the shared *SetOp spec — the serial path and the partial paths
	// all carry the same spec, so stamping it there would leak the mixed
	// arm's marks into plans that never made the pick.
	out.LeftNonPartial = p.SetOpLeftNonPartial
	out.RightNonPartial = p.SetOpRightNonPartial
	// M0145-0004a: the path's parallel_aware bit travels onto the node —
	// PG's explain.c:1630 prints "Parallel Append" for a parallel-aware
	// Append, and the label is what the plan-parity walk reads. Only a
	// partial PathSetOp carries it; the serial path leaves it false.
	out.ParallelAware = p.ParallelAware
	// M0146-0005ac: create_append_path's arm sort over the flattened chain.
	top := orderParallelAppendArms(p, &out)
	return top, baseRelLayout(p.Rel, top)
}

// spliceBranchEmission rebuilds `branch` with the searched emission swapped
// for `built`. It descends the single-child pass-through kinds
// `boundaryWalkChildren` enumerates — the wrappers that can sit between a
// statement's root and a spliced searched subtree — copying each, and swaps
// the FIRST node that is not one: that node is what the branch rel's winning
// path emitted, and `built` (a different path of the same rel) emits the
// same schema, so the wrappers re-apply unchanged. Multi-child kinds
// (`*Join`, `*SetOp`, `*NestedLoopIndexJoin`), leaf scans, and nodes the
// walk cannot enumerate are all emission points — they are replaced whole.
//
// `*Gather`/`*GatherMerge` are descended rather than copied: a swapped-in
// partial subtree cannot carry the serial winner's gather (a Gather inside
// a worker is nested parallelism the executor does not model), but the
// wrappers BELOW it — including a searched-root `*Project` — still delimit
// the emission, so the substitution continues underneath while the gather
// itself is dropped. A `*Memoize` cannot be descended at all — its Child is
// typed `*IndexScan` (plan.go), not `Node` — so it is an emission point too:
// replaced whole, losing a cache hint, never rows.
func spliceBranchEmission(branch, built Node) Node {
	switch x := branch.(type) {
	case *Project:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *Filter:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *Sort:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *Limit:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *Distinct:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *DistinctOn:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *OrdinalityWrap:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *LockRows:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *Aggregate:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *WindowAgg:
		c := *x
		c.Child = spliceBranchEmission(x.Child, built)
		return &c
	case *Gather:
		// Descended, not copied: the substitution must reach the emission
		// below the serial winner's gather while the gather itself is
		// dropped — a partial subtree cannot carry one.
		return spliceBranchEmission(x.Child, built)
	case *GatherMerge:
		return spliceBranchEmission(x.Child, built)
	}
	return built
}

func createSortPlan(p *Path) (Node, outputLayout) {
	if len(p.Children) != 1 {
		panic(fmt.Sprintf("createPlan: PathSort with %d children, want exactly 1", len(p.Children)))
	}
	if len(p.Pathkeys) == 0 {
		panic("createPlan: PathSort with no pathkeys; a sort that orders by nothing")
	}
	child, childLayout := createPlanNode(p.Children[0])
	if child == nil {
		panic("createPlan: PathSort over a child path that built no node")
	}
	var index map[int]int
	if childLayout != nil {
		index = childLayout.bindingIndex()
	}
	keys := make([]SortKey, len(p.Pathkeys))
	for i, pk := range p.Pathkeys {
		if pk.Expr == nil {
			panic(fmt.Sprintf("createPlan: PathSort pathkey %d has no expression", i))
		}
		e := pk.Expr
		if index != nil {
			e = translateToLayout("sort key", e, childLayout, index)
		}
		keys[i] = SortKey{Expr: e, Desc: !pk.SortAsc, NullsFirst: pk.NullsFirst}
	}
	return &Sort{pos: child.Pos(), Child: child, Keys: keys}, childLayout
}

// createIncrementalSortPlan is the PathIncrementalSort arm (M0141-S7-exec-b):
// `create_incrementalsort_plan` (createplan.c, over `make_incrementalsort`),
// at goopg's fidelity. Structurally identical to createSortPlan — same
// pathkey-to-SortKey translation, same coordinate remap through the child's
// layout — plus the one field an Incremental Sort adds over a plain Sort:
// `PresortedCount`, carried on the Path by `addIncrementalSortPaths`
// (incrementalsortpaths.go) rather than re-derived here (see the Path
// field's own doc comment, path.go, for why).
func createIncrementalSortPlan(p *Path) (Node, outputLayout) {
	if len(p.Children) != 1 {
		panic(fmt.Sprintf("createPlan: PathIncrementalSort with %d children, want exactly 1", len(p.Children)))
	}
	if len(p.Pathkeys) == 0 {
		panic("createPlan: PathIncrementalSort with no pathkeys; a sort that orders by nothing")
	}
	if p.PresortedCount <= 0 || p.PresortedCount >= len(p.Pathkeys) {
		// IncrementalSort.PresortedCount's own contract (incrementalsort.go):
		// 0 < PresortedCount < len(Keys). Outside that range the child is
		// either not presorted at all (a plain Sort should have been chosen)
		// or fully presorted (nothing to do) — either way a producer bug,
		// not a case to silently coerce.
		panic(fmt.Sprintf("createPlan: PathIncrementalSort with PresortedCount %d out of range for %d pathkeys", p.PresortedCount, len(p.Pathkeys)))
	}
	child, childLayout := createPlanNode(p.Children[0])
	if child == nil {
		panic("createPlan: PathIncrementalSort over a child path that built no node")
	}
	var index map[int]int
	if childLayout != nil {
		index = childLayout.bindingIndex()
	}
	keys := make([]SortKey, len(p.Pathkeys))
	for i, pk := range p.Pathkeys {
		if pk.Expr == nil {
			panic(fmt.Sprintf("createPlan: PathIncrementalSort pathkey %d has no expression", i))
		}
		e := pk.Expr
		if index != nil {
			e = translateToLayout("sort key", e, childLayout, index)
		}
		keys[i] = SortKey{Expr: e, Desc: !pk.SortAsc, NullsFirst: pk.NullsFirst}
	}
	return &IncrementalSort{pos: child.Pos(), Child: child, Keys: keys, PresortedCount: p.PresortedCount}, childLayout
}
