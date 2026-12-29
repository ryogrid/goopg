package optimizer

// partialaggupper.go — C-19g's REMAINDER (DESIGN §8): the upper-rel-resident
// half of `create_partial_grouping_paths`.
//
// WHAT WAS MISSING. C-19g replaced the split VERDICT (`partialAggSplitPays`,
// which "returns only a boolean and constructs no node") but not the
// CONSTRUCTION: `splitAggregate` (parallel.go) still built
// `Finalize -> Gather -> Partial` inside the `MaybeAddGather` POST-PASS. So the
// whole of C-19g's Q1 win was delivered through the post-pass and died with it,
// which is what blocked C-19h (`docs/design/planner-c19h-gather-postpass/DESIGN.md`
// §3: 12/22 TPC-H queries carry a Gather with the post-pass, 0/22 without; a
// stand-down build under `GOOPG_GATHER_PATHS=all GOOPG_PARTIAL_AGG_PATHS=on`
// reached only 7/22, losing Q1/Q6/Q14/Q15a/Q16/Q19 — every one of them an
// aggregate query).
//
// This file makes the split a PATH on the GROUP_AGG upper rel, filed by
// `addGroupingPaths` and adjudicated by `addPath`/`setCheapest` against the
// hashed / sorted / plain serial candidates — upstream's
// `add_paths_to_grouping_rel` (planner.c:7114) reaching the same shape from
// `partially_grouped_rel` (planner.c:7351) + `gather_grouping_paths`
// (planner.c:7704) + AGGSPLIT_FINAL_DESERIAL (planner.c:7250).
//
// THE TWO BLOCKERS C-19g's §2.2 NAMED, AND HOW EACH IS ANSWERED.
//
//  1. "No input rel" — upstream seeds `partially_grouped_rel` from
//     `input_rel->partial_pathlist`, and the rel carrying `PartialPathlist`
//     dies inside `planJoinlistSearch` before the aggregate stage runs.
//     ANSWER: goopg does not need a distinct partial PLAN. `gatherOp.runWorker`
//     builds each worker's own copy of the Gather's child subtree and calls
//     `attachParallelScan` on it, so the partial plan IS the serial subtree
//     with its driving scan stamped — which is exactly what `splitAggregate`
//     has always relied on. What upstream's partial path supplies that goopg's
//     Node cannot is the PRICE, and that is supplied here by dividing the
//     subtree's RUN cost by `get_parallel_divisor` (see `parallelSeedCost`),
//     the same adjustment `cost_seqscan` makes for `parallel_workers > 0`.
//     The construction is `splitAggregate` itself, called from this kind's
//     `createPlan` arm, so the path model and the post-pass emit a
//     BYTE-IDENTICAL node shape (rule #2, sibling paths must agree).
//
//  2. "The parallel decision may not be CACHED" — `MaybeAddGather` runs after
//     the plan-cache lookup because the cache is process-wide, keyed on
//     (dbOid, normalised SQL), and carried no parallel fingerprint, so a plan
//     built under `max_parallel_workers_per_gather = 4` would be served to a
//     session that set it to 0.
//     ANSWER, in two halves, both landed with this file:
//     (a) the parallel block is now read from the session into
//     `PlannerSettings` and is part of `plannerCacheFingerprint`
//     (internal/postmaster/dispatch.go), so a session with a different
//     parallel setting keys into its own cache entry instead of borrowing
//     one; and
//     (b) the residual inputs that are NOT session GUCs — the transaction's
//     isolation level, and the statement-shape refusals `statementIsParallelSafe`
//     makes — are enforced POST-cache by `StripGather` (parallel.go), which the
//     post-pass calls on any plan it is not allowed to parallelise. A cached
//     parallel plan can therefore never be executed by a session that may not
//     run it.
//
// Design: docs/design/planner-c19g-partial-agg/DESIGN.md §8.

import (
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
)

// partialAggSplitProducer is this producer's DPPATH trace string
// (pathtrace.go). It reads `producer=upper.groupagg.split relids=-`.
const partialAggSplitPathProducer = "upper.groupagg.split"

// partialAggGatherMergeProducer is the R56 worker-sort-under-GatherMerge
// no-split arm's DPPATH trace string: `producer=upper.groupagg.gathermerge
// relids=-`. A distinct producer so the trace tells which of the two sorted
// no-split shapes (leader sort over Gather vs worker sorts under Gather
// Merge) `add_path` kept.
const partialAggGatherMergeProducer = "upper.groupagg.gathermerge"

// partialAggSortedSplitProducer is the M0146-0003 S6 sorted row-transport
// split's DPPATH trace string: `producer=upper.groupagg.sortsplit
// relids=-`. A distinct producer so the trace tells which split —
// hashed `Finalize HashAggregate -> Gather` or presorted `Finalize
// GroupAggregate -> Gather Merge -> Sort -> Partial` — add_path kept.
const partialAggSortedSplitProducer = "upper.groupagg.sortsplit"

// partialAggSortedInputProducer is the M0146-0027 slice-3 sorted-INPUT
// split's DPPATH trace string: `producer=upper.groupagg.sortinput
// relids=-`. The third Gather-Merge split shape — `Finalize
// GroupAggregate -> Gather Merge -> Partial GroupAggregate -> Sort` —
// where the per-worker Sort sits UNDER the partial aggregate (PG's
// `create_agg_path(… AGG_SORTED, AGGSPLIT_INITIAL_SERIAL …)` arm of
// create_partial_grouping_paths, planner.c:7518-7560).
const partialAggSortedInputProducer = "upper.groupagg.sortinput"

// addPartialAggSplitPath files the parallel `Finalize -> Gather -> Partial`
// candidate onto the GROUP_AGG rel, or files nothing.
//
// Every refusal below is fail-CLOSED, in `considerparallel.go`'s house style: a
// missing fact means no candidate, never an optimistic one. The order is the
// cheapest test first.
// gatherToUnwrapForPartialAgg returns the child of a Gather that the SEARCH
// placed directly under the aggregate's input, so a partial aggregate can be
// built below it (R21 slice 2b, K23).
//
// Deliberately narrow, because breadth here would be unsound:
//
//   - only a Gather reached through the boundary chain's single-child
//     wrappers is unwrapped. A Gather buried under a join is another rel's
//     parallelism and is none of this producer's business;
//   - `*GatherMerge` is NOT unwrapped. It carries an ordering its consumer
//     may depend on, and dropping it would silently lose that ordering —
//     the class of change that returns wrong-ordered rows rather than an
//     error. A GatherMerge input keeps today's refusal.
//
// Returns (child, true) only when the unwrap is safe.
//
// NOT ENABLED. Two attempts, both measured, so the next one starts from what
// is actually true rather than from either of my guesses:
//
//  1. Enable the unwrap alone -> TPC-H Q9/Q13 panic (below).
//  2. Enable it AND clear the stale stamp on a copy of the aggregate spec ->
//     THE SAME PANIC, unchanged. So the stamp is not carried on the spec the
//     producer passes down: it is applied POST-HOC to the emitted node by the
//     caller (the same ordering `createWindowPlan`'s comment describes for
//     windows — "buildWindowStage stamps it on the emitted node after the
//     producer returns"). Clearing a spec the assertion never reads changes
//     nothing.
//
// So the real question is why `deriveAggregateInputKeep` returns an EMPTY
// keep marked KNOWN for the unwrapped shape — `[]` with
// `InputTargetKnown = true` is what the panic reports, and per plan.go an
// empty list "is NOT the same as unknown". Either the derivation should
// return `ok = false` here (unknown, the safe direction), or it is failing to
// enumerate group inputs through the new child and that is the bug. Start
// there, in `group_input_target.go`, not in the producer.
//
// Original symptom, unchanged across both attempts:
//
//	createPlan: Aggregate input target [] drops group-input column "l_year"
//	of a 26-column input row
//
// because the aggregate carries a B-01c INPUT TARGET — a keep-list of the child
// columns it needs — computed against the child it was given, i.e. the
// GATHER. Swapping in the Gather's child changes what "the input row" is,
// and the stamped target no longer describes it, so the totality assertion
// fires (correctly).
//
// A Gather is schema-preserving, so the target is not wrong in CONTENT; it
// is stale in PROVENANCE. The fix is therefore to re-derive the aggregate's
// input target against the unwrapped child (`stampAggInputTarget`'s path)
// after the swap, not to weaken the assertion — which is load-bearing:
// dropping a group-input column silently changes GROUP BY semantics.
//
// Verified this crash is MINE and not the flip's: R19 captured all 22 TPC-H
// plans under `GOOPG_GATHER_PATHS=all` with no failure.
func gatherToUnwrapForPartialAgg(n Node) (Node, bool) {
	// IMMEDIATE Gather only. The earlier version walked the boundary chain to
	// find a Gather at any depth and returned its child — which DISCARDS
	// everything between, and that is what broke TPC-H Q9/Q13: the aggregate
	// groups on `l_year`, a COMPUTED column (`EXTRACT(year FROM ...)`)
	// produced by a Project above the Gather. Dropping to the Gather's child
	// drops the Project, so no column named `l_year` exists in the new input
	// row, `deriveAggregateInputKeep` matches nothing by name, and the keep
	// comes back EMPTY-but-known.
	//
	// The derivation was right and my helper was wrong: it was silently
	// changing what the aggregate's input row contains, not merely removing a
	// Gather. Only a Gather sitting DIRECTLY under the aggregate can be
	// unwrapped without changing the input row's columns.
	if g, ok := n.(*Gather); ok {
		if g.Child == nil {
			return nil, false
		}
		return g.Child, true
	}
	// SPLICE, don't descend. A Gather one or more pass-through wrappers down
	// is removed from the CHAIN, with every wrapper rebuilt over the Gather's
	// child — `Project(Gather(X))` becomes `Project(X)`.
	//
	// This is what attempt 3 established is required: descending to the
	// Gather's child discards the wrappers, and on TPC-H Q9 one of them is
	// the Project computing `l_year`, the very column the aggregate groups
	// on. A Gather is schema-preserving, so removing only that level leaves
	// every wrapper's schema and expressions valid over the new child.
	//
	// Only kinds whose clone-with-a-new-child is OBVIOUSLY sound are peeled:
	// a `*Project` (targets and schema unchanged — the child's rows are the
	// same rows) and a `*Filter` (predicate unchanged, same reason).
	// Anything else declines, which costs an optimisation and never
	// correctness.
	//
	// M0146-0005ar: a peeled wrapper ends up BELOW the split's new Gather, i.e.
	// inside the workers, so it is peeled only when its expressions are
	// parallel-safe (wrapperRunsInWorkers). TPC-DS Q10's `ANY (hashed SubPlan)
	// OR ANY (hashed SubPlan)` residual — each SubPlan a Gather of its own —
	// was peeled into the workers this way, nesting parallel plans inside
	// them; PG keeps a parallel-restricted qual above every Gather.
	if !wrapperRunsInWorkers(n) {
		return nil, false
	}
	switch w := n.(type) {
	case *Project:
		inner, ok := gatherToUnwrapForPartialAgg(w.Child)
		if !ok {
			return nil, false
		}
		c := *w
		c.Child = inner
		return &c, true
	case *Filter:
		inner, ok := gatherToUnwrapForPartialAgg(w.Child)
		if !ok {
			return nil, false
		}
		c := *w
		c.Child = inner
		return &c, true
	}
	return nil, false
}

// wrapperRunsInWorkers reports whether a pass-through wrapper may move below
// a Gather — the splices above rebuild it over the Gather's child, so after
// the split it executes inside every worker. A *Filter's predicate and a
// *Project's targets must pass gatherPushableConjunct (parallel-safe, builtin
// functions only), the rule the qual-pushdown passes apply at a Gather
// (M0146-0005aq). Every other node kind answers true: the splices' own arms
// decide whether they descend it at all.
func wrapperRunsInWorkers(n Node) bool {
	switch w := n.(type) {
	case *Filter:
		return gatherPushableConjunct(w.Predicate)
	case *Project:
		for _, t := range w.Targets {
			if !gatherPushableConjunct(t) {
				return false
			}
		}
	}
	return true
}

// spliceGatherOnPartialSpine removes ONE Gather / Gather Merge the JOIN
// SEARCH placed inside the input subtree, found along `drivingScan`'s own
// descent path — pass-through wrappers and the probe side of partial-capable
// joins, arm for arm. It is the M0146-0025 second route: under
// `GOOPG_GATHER_PATHS=all` the search may elect a Gather INSIDE the input
// (TPC-DS Q37/Q82's `NL(Gather(…), idx)`), which the shared subtree guard
// then refuses on. PG's answer is different — the partial grouping path
// consumes input_rel->partial_pathlist, the same subtree with the workers
// doing the WHOLE join and the driving scan partitioned — and the spliced
// child is exactly that: a Gather is row-transparent, so removing the
// boundary and partitioning the new driving scan reproduces the gathered
// subtree's rows one partition per worker.
//
// Off-spine gathers (a join build side, a SetOp branch) are never spliced:
// the post-splice `subtreeHasGather` re-check refuses them, fail-closed.
// An unmarked Aggregate declines like drivingScan does; a node kind with no
// driving-scan arm declines too, so the splice can never descend a walk the
// stamping siblings would not follow.
func spliceGatherOnPartialSpine(n Node) (Node, bool) {
	// M0146-0005ar: the wrappers above the spliced Gather run in the workers
	// afterwards — the same rule as gatherToUnwrapForPartialAgg.
	if !wrapperRunsInWorkers(n) {
		return nil, false
	}
	switch x := n.(type) {
	case *Gather:
		if x.Child == nil {
			return nil, false
		}
		return x.Child, true
	case *GatherMerge:
		if x.Child == nil {
			return nil, false
		}
		return x.Child, true
	case *Filter:
		if c, ok := spliceGatherOnPartialSpine(x.Child); ok {
			cc := *x
			cc.Child = c
			return &cc, true
		}
	case *Project:
		if c, ok := spliceGatherOnPartialSpine(x.Child); ok {
			cc := *x
			cc.Child = c
			return &cc, true
		}
	case *Sort:
		if c, ok := spliceGatherOnPartialSpine(x.Child); ok {
			cc := *x
			cc.Child = c
			return &cc, true
		}
	case *Aggregate:
		// The marked partial dedup is the only aggregate the spine crosses —
		// drivingScan's arm, verbatim.
		if !x.PartialGroup {
			return nil, false
		}
		if c, ok := spliceGatherOnPartialSpine(x.Child); ok {
			cc := *x
			cc.Child = c
			return &cc, true
		}
	case *Join:
		if !hashJoinIsPartialCapable(x) && !mergeJoinIsPartialCapable(x) && !nestedLoopJoinIsPartialCapable(x) && !lateralProbeJoinIsPartialCapable(x) {
			return nil, false
		}
		if nestedLoopJoinIsPartialCapable(x) || lateralProbeJoinIsPartialCapable(x) || joinProbeSideIsLeft(x) {
			if c, ok := spliceGatherOnPartialSpine(x.Left); ok {
				cc := *x
				cc.Left = c
				return &cc, true
			}
			return nil, false
		}
		if c, ok := spliceGatherOnPartialSpine(x.Right); ok {
			cc := *x
			cc.Right = c
			return &cc, true
		}
	case *NestedLoopIndexJoin:
		if !NestedLoopIndexJoinIsPartialCapable(x) {
			return nil, false
		}
		if c, ok := spliceGatherOnPartialSpine(x.Outer); ok {
			cc := *x
			cc.Outer = c
			return &cc, true
		}
	}
	return nil, false
}

// addPartialGroupOnlyPath is the second-route entry spliceGatherOnPartialSpine
// feeds: the shared subtree guard refused on a search-placed Gather inside
// the input, the splice removed it, and the partial-Group arm is the only
// candidate this route files — the other arms' boundary would land on a
// gathered subtree their costing never modelled. The producer preamble runs
// here on the SPLICED child so workers, divisor and group counts measure the
// subtree the plan actually executes per worker.
func addPartialGroupOnlyPath(u *upperRels, grouped *RelOptInfo, seed *Path, aggNode *Aggregate, child Node, cp costParams, ps PlannerSettings) *Path {
	workers := upperSplitWorkers(u, child, cp, ps)
	if workers <= 0 {
		traceUpperGate("agg-upper", "refused", "gate=workers route=partialgroup")
		return nil
	}
	d := getParallelDivisor(workers, ps.ParallelLeaderParticipation)
	if d <= 1 {
		traceUpperGate("agg-upper", "refused", "gate=divisor route=partialgroup workers="+strconv.Itoa(workers))
		return nil
	}
	inputRows := seed.Rows
	if inputRows < 1 {
		inputRows = 1
	}
	perWorkerRows := inputRows / d
	partialGroups := float64(estimateNumGroups(aggNode.GroupExprs, child, int64(perWorkerRows)))
	if perWorkerRows >= 1 && partialGroups > perWorkerRows {
		partialGroups = perWorkerRows
	}
	if partialGroups < 1 {
		partialGroups = 1
	}
	finalGroups := grouped.Rows
	if finalGroups < 1 {
		finalGroups = 1
	}
	partialRel := fetchUpperRel(u, UpperPartialGroupAgg, 0, 0)
	partialRel.Rows = partialGroups
	partialRel.Width, partialRel.NCols, partialRel.AvgVarBytes = grouped.Width, grouped.NCols, grouped.AvgVarBytes
	partialRel.ConsiderParallel = true
	pseed := newPrebuiltPath(partialRel, child)
	pseed.Rows = perWorkerRows
	pseed.Cost = parallelSeedCost(seed.Cost, d)
	pseed.ParallelSafe = true
	pseed.ParallelWorkers = workers
	// The B-01c input target was derived against the ORIGINAL gathered
	// child — stale in provenance after the splice, exactly the
	// gatherToUnwrapForPartialAgg case: clear it so a clone reads
	// "unknown", the stamp's own safe direction.
	unwrapped := *aggNode
	unwrapped.InputTarget = nil
	unwrapped.InputTargetKnown = false
	keyRefs, ok := partialGroupKeyRefs(&unwrapped)
	if !ok {
		traceUpperGate("agg-upper", "refused", "gate=keys route=partialgroup")
		return nil
	}
	inWidth := aggInputPGWidth(child, aggNode)
	return addPartialGroupArm(grouped, partialRel, pseed, &unwrapped, keyRefs, cp,
		workers, d, perWorkerRows, partialGroups, finalGroups,
		len(aggNode.GroupExprs), inWidth)
}

// partial, when non-nil, is the searched rel's cheapest partial path and
// child is that path rebuilt under a Gather: the partial input then takes the
// path's own worker count, per-worker rows and per-worker cost, as
// create_partial_grouping_paths does, instead of dividing the serial seed.
func addPartialAggSplitPath(u *upperRels, grouped *RelOptInfo, seed *Path, aggNode *Aggregate, child Node, cp costParams, ps PlannerSettings, partial *Path) *Path {
	// The statement-level refusals `MaybeAddGather` makes at its own entry.
	// `ParallelStatementOK` is the top-level statement's shape (a bare SELECT,
	// not a DML/DDL/utility statement and not a nested planning scope); the
	// per-node refusals are `subtreeHasUnsafeNode`'s.
	if ps.MaxParallelWorkersPerGather <= 0 {
		traceUpperGate("agg-upper", "refused", "gate=statement")
		return nil
	}
	if grouped == nil || seed == nil || aggNode == nil || child == nil {
		traceUpperGate("agg-upper", "refused", "gate=nil-arg")
		return nil
	}
	if !aggregateExprsParallelSafe(aggNode, u.catalog()) {
		traceUpperGate("agg-upper", "refused", "gate=target")
		return nil
	}
	// A nested planning scope (a subquery leaf, TPC-DS Q90's `am` / `pm`)
	// may still split an aggregate whose input the search already put under
	// a Gather: Aggregate(Gather(X)) becomes Finalize(Gather(Partial(X))),
	// which moves the aggregation below the EXISTING Gather and introduces
	// no new parallel section — PG plans exactly this inside a subquery
	// (create_partial_grouping_paths runs per query level). Without that
	// Gather, a nested scope keeps the statement-level refusal, because a
	// NEW Gather there could land under another parallel-aware node. A
	// correlated body (a sublink whose input reads the outer query) is never
	// split either: its outer values are PARAM_EXEC params, which make it
	// parallel-restricted in PG, and the unnest pass decorrelates its
	// aggregate as a plain Aggregate. M0146-0003a.
	if !ps.ParallelStatementOK {
		if _, ok := gatherToUnwrapForPartialAgg(child); !ok || planHasOuterRef(child) {
			traceUpperGate("agg-upper", "refused", "gate=statement")
			return nil
		}
	}
	// The subtree must be one a worker can execute, must not already carry a
	// Gather (C-19d's coexistence rule, here as a generation refusal rather
	// than a post-pass stand-down), and must have a driving scan — without one
	// every worker reads the whole relation and the Gather returns N+1 copies
	// of every row (`createplangather.go`'s file header).
	// R21 slice 2b (K23): UNWRAP a Gather the search already placed, rather
	// than refusing because of it.
	//
	// Under `GOOPG_GATHER_PATHS=all` the search puts a Gather at the join
	// level, so `child` contains one, so the guard below refused and goopg
	// lost the `Partial`/`Finalize` split it emits without the flip — the
	// whole of `aggregation-strategy` 10 -> 14.
	//
	// The fix does not need a partial PATH, and that is this file's own
	// point (blocker 1 above): "goopg does not need a distinct partial PLAN.
	// `gatherOp.runWorker` builds each worker's own copy of the Gather's
	// child subtree ... so the partial plan IS the serial subtree". So the
	// partial input is simply the Gather's CHILD — a node that already
	// exists, in the coordinate space the aggregate above already consumes.
	// Nothing is rebuilt from a Path, so there is no coordinate translation
	// and no boundary-map hole to fall into.
	//
	// Having unwrapped, the EXISTING arm below builds
	// `partial agg -> Gather -> finalise` over it, which is PG's shape
	// (`create_partial_grouping_paths` + `gather_grouping_paths`,
	// planner.c:7351/:7704). The guard is then satisfied honestly rather
	// than bypassed: there is genuinely no Gather left in the input, so the
	// two-Gather hazard it protects against cannot arise.
	scanJoinChild := child // M0146-0190: the serial input the search candidates describe
	inWidth := aggInputPGWidth(child, aggNode)
	if g, ok := gatherToUnwrapForPartialAgg(child); ok {
		child = g
		// The aggregate's B-01c input target was derived against the child
		// we just replaced (the Gather), so it is STALE IN PROVENANCE — not
		// wrong in content, since a Gather is schema-preserving, but it no
		// longer describes "the input row" the assertion checks against.
		// Leaving it stamped panics `assertAggregateInputTargetCoversKeys`
		// on TPC-H Q9/Q13.
		//
		// Clearing it is what the field's own contract prescribes: the
		// target is "NEVER applied: no Project insertion, no schema change,
		// no cost change — behaviour-neutral by construction ... read by
		// nothing except assertAggregateInputTargetCoversKeys", and
		// "InputTargetKnown false means unknown ... a clone that drops the
		// stamp reads as unknown, THE SAFE DIRECTION" (plan.go).
		//
		// So this forfeits an assertion, not an optimisation, and forfeits
		// it only on the arm whose child changed. A shallow copy keeps every
		// other field (GroupExprs, Aggs, GroupingSets) shared, and the
		// caller's own aggNode is left untouched for the other arms.
		unwrapped := *aggNode
		unwrapped.InputTarget = nil
		unwrapped.InputTargetKnown = false
		aggNode = &unwrapped
	}
	// The guard stays, and now MEANS something for both routes: after the
	// unwrap above there is no Gather left, and on the post-pass route there
	// never was one. Two Gathers would have every worker read the whole
	// relation and return N+1 copies of every row.
	unsafe, gathered, noScan := subtreeHasUnsafeNode(child) || subtreeHasParallelRestrictedQual(child), subtreeHasGather(child), drivingScan(child) == nil
	if unsafe || gathered || noScan {
		// M0146-0025's second route: the PARTIAL-GROUP arm alone retries on
		// a child whose Gather is spliced out along the driving spine (the
		// helper's own comment carries why that is the subtree PG hands
		// create_partial_grouping_paths). The retry is scoped three ways:
		// top-level statements only (a nested scope may not introduce a NEW
		// parallel boundary), aggregate-free grouping only (the split arm's
		// boundary lands on the gathered subtree its costing modelled and
		// stays refused), and the spliced child must pass the same three
		// checks — unsafe, gathered, no-driving-scan — verbatim.
		if ps.ParallelStatementOK && len(aggNode.Aggs) == 0 && aggNode.GroupingSets == nil && len(aggNode.GroupExprs) > 0 {
			if gc, ok := spliceGatherOnPartialSpine(child); ok &&
				!subtreeHasUnsafeNode(gc) && !subtreeHasParallelRestrictedQual(gc) && !subtreeHasGather(gc) && drivingScan(gc) != nil {
				return addPartialGroupOnlyPath(u, grouped, seed, aggNode, gc, cp, ps)
			}
		}
		traceUpperGate("agg-upper", "refused", "gate=subtree subtree="+subtreeRefusalKind(unsafe, gathered, noScan))
		return nil
	}
	workers := upperSplitWorkers(u, child, cp, ps)
	if partial != nil && partial.ParallelWorkers > 0 {
		workers = partial.ParallelWorkers
	}
	if workers <= 0 {
		traceUpperGate("agg-upper", "refused", "gate=workers")
		return nil
	}
	d := getParallelDivisor(workers, ps.ParallelLeaderParticipation)
	if d <= 1 {
		traceUpperGate("agg-upper", "refused", "gate=divisor workers="+strconv.Itoa(workers))
		return nil
	}

	inputRows := seed.Rows
	if inputRows < 1 {
		inputRows = 1
	}
	perWorkerRows := inputRows / d
	if partial != nil && partial.Rows > 0 {
		perWorkerRows = partial.Rows
	}

	// Upstream's `dNumPartialPartialGroups = get_number_of_groups(root,
	// cheapest_partial_path->rows, …)` (planner.c:7452), through the same
	// PG-faithful `estimate_num_groups` port C-15 sizes the GROUP_AGG rel with.
	partialGroups := float64(estimateNumGroups(aggNode.GroupExprs, child, int64(perWorkerRows)))
	if perWorkerRows >= 1 && partialGroups > perWorkerRows {
		partialGroups = perWorkerRows
	}
	if partialGroups < 1 {
		partialGroups = 1
	}
	finalGroups := grouped.Rows
	if finalGroups < 1 {
		finalGroups = 1
	}

	partialRel := fetchUpperRel(u, UpperPartialGroupAgg, 0, 0)
	partialRel.Rows = partialGroups
	partialRel.Width, partialRel.NCols, partialRel.AvgVarBytes = grouped.Width, grouped.NCols, grouped.AvgVarBytes
	// `partially_grouped_rel->consider_parallel = grouped_rel->consider_parallel`
	// (planner.c:7405).
	partialRel.ConsiderParallel = true

	// The PARTIAL INPUT path. Same subtree, per-worker rows, run cost divided
	// by the parallel divisor — see the file header, blocker 1.
	pseed := newPrebuiltPath(partialRel, child)
	pseed.Rows = perWorkerRows
	pseed.Cost = parallelSeedCost(seed.Cost, d)
	if partial != nil {
		pseed.Cost = partial.Cost
	}
	pseed.ParallelSafe = true
	pseed.ParallelWorkers = workers
	// M0146-0240: the cheapest partial path keeps its ordering. PG's
	// create_partial_grouping_paths runs make_ordered_path over it, which
	// sorts only when the path's pathkeys do not already contain the group
	// pathkeys — a partial merge join on sr_store_sk = s_store_sk feeds the
	// Partial GroupAggregate on s_store_sk as is (TPC-DS Q77's sr and ws).
	if partial != nil {
		if sr := searchedJoinInputRelOf(scanJoinChild); sr != nil {
			pseed.Pathkeys = canonicalPartialInputKeys(
				validatedSearchPathkeys(partial.Pathkeys, child.Output()), searchedClassesOf(scanJoinChild, sr), aggNode)
		}
	}

	nAggs := len(aggNode.Aggs)
	nGroupCols := len(aggNode.GroupExprs)

	// ── the SPLIT family, offered only for a DECOMPOSABLE aggregate ─────────
	//
	// Decomposability is re-asserted here rather than assumed from the caller,
	// for the reason `createPartialGroupingPaths` states: considerparallel.go
	// is fail-closed by hard-won design and a producer that trusts a caller's
	// gate is one refactor away from being a hole. It gates the SPLIT ONLY —
	// the gathered arm below is valid for any aggregate, and gating the whole
	// producer on it cost TPC-H Q16 its Gather in the C-19h census (a
	// `count(distinct …)` cannot be split, but the Gather still belongs below
	// it, which is exactly what `terminatesPartial` makes the post-pass do).
	var split *Path
	if aggregateSplitIsSafe(aggNode) {
		// M0146-0005af: the partially grouped rel's own add_partial_path.
		// Upstream files the sorted partial (`Partial GroupAggregate ->
		// Sort`) and the hashed partial on `partially_grouped_rel` before
		// anything gathers them (create_partial_grouping_paths), and
		// gather_grouping_paths only wraps what survived. A sorted partial
		// within STD_FUZZ_FACTOR of the hashed one wins on its pathkeys and
		// evicts it, so neither `Gather -> Partial HashAggregate` nor the
		// presorted `Sort -> Partial HashAggregate` exists above it (TPC-H
		// Q4/Q5/Q12: 69117.54 against 68911.18). Comparing only the
		// finished arms at the grouped rel let the presorted split win on
		// a 0.3% saving PG never sees.
		sortedEligible := nGroupCols > 0 && aggNode.GroupingSets == nil && !groupingHasSpecialAgg(aggNode)
		if sortedEligible {
			_, sortedEligible = transportGroupSortKeys(aggNode)
		}
		hashedPartialSurvives := !sortedEligible ||
			hashedPartialAggSurvives(pseed, aggNode, cp, ps, perWorkerRows, partialGroups,
				nGroupCols, nAggs, inWidth)
		// M0146-0005ak: this arm is `Finalize -> Gather -> Partial`, and a
		// Gather interleaves the workers' streams, so only a HASHED
		// finalize can consume it: since the row transport (M0146-0003b)
		// a sorted finalize needs a merge-ordered child and errors at run
		// time ("partial-state stream is not ordered by group key"). The
		// serial election's `strategy` used to reach it, so a query whose
		// serial arm chose sorted (`... GROUP BY d_moy ORDER BY d_moy` on a
		// one-worker scan) elected `Finalize GroupAggregate -> Gather`.
		// PG's sorted finalize always sits on a Gather Merge — the
		// sorted-input and presorted arms below file those.
		if hashedPartialSurvives {
			split = addPartialAggSplitArm(grouped, partialRel, pseed, aggNode, cp,
				workers, d, perWorkerRows, partialGroups, finalGroups,
				nGroupCols, inWidth, AggStrategyHashed)
		}

		// M0146-0003 S6: the PRESORTED split — `gather_grouping_paths`
		// files it beside the hashed arm (planner.c:7704-7724), so both
		// compete in add_path and cost adjudication picks, same as every
		// other arm pair here. The extra gates: a sorted transport fold
		// needs ≥1 group key, the sorted fold has no grouping-sets or
		// special-aggregate variant (the sorted gathered arm's own
		// gates), and every group key must admit a positional merge
		// key (transportGroupSortKeys' own refusal — bare columns
		// clone; expressions take the output slot's name, M0146-0016).
		if sortedEligible {
			// M0146-0027 slice 3: the sorted-INPUT split —
			// `Partial GroupAggregate -> Sort`, upstream's sorted arm
			// of create_partial_grouping_paths (planner.c:7518-7560).
			// Same gates as the sibling: a sorted fold needs group
			// keys a merge key can name and has no grouping-sets /
			// special-agg variant. Filed before the presorted split:
			// upstream files the sorted partial inside
			// create_partial_grouping_paths and the presorted wrap
			// only later, in gather_grouping_paths' sort loop over the
			// partial pathlist.
			sortedInput := addPartialAggSortedInputArm(grouped, partialRel, pseed, aggNode, cp,
				workers, d, perWorkerRows, partialGroups, finalGroups,
				nGroupCols, nAggs, inWidth)
			if split == nil {
				split = sortedInput
			}

			// The presorted split sorts the HASHED partial, so it
			// exists only where that partial survived (M0146-0005af).
			if hashedPartialSurvives {
				addPartialAggSortedSplitArm(grouped, partialRel, pseed, aggNode, cp,
					workers, d, perWorkerRows, partialGroups, finalGroups,
					nGroupCols, nAggs, inWidth)
			}
		}
	}

	// ── the PARTIAL GROUP arm (aggregate-free GROUP BY only) ────────────
	//
	// PG's `create_partial_grouping_paths` files `create_group_path`
	// partial paths for `!hasAggs` (planner.c:7570): each worker sorts its
	// share and dedups it, `gather_grouping_paths` (planner.c:7704) puts a
	// Gather Merge over the sorted streams, and a final Group collapses
	// the merge — `Group -> Gather Merge -> Group -> Sort`, the shape
	// TPC-DS Q37/Q82 take at both scales.
	//
	// goopg's zero-row Partial/Finalize model cannot express it — a
	// group-only node has no transition state to merge, which is why
	// `aggregateSplitIsSafe` refuses nAggs == 0 above — and does not need
	// to: the partial Group is an ORDINARY sorted dedup run once per
	// worker, which every worker subtree already knows how to execute.
	// The `PartialGroup` marker on its spec is the only thing that lets
	// the driving-scan walks descend through an aggregate to the scan
	// (parallel.go): it states the leader-side Group re-dedups what the
	// merge returns, so partitioning the input is the intended
	// semantics, not the `count(*) FROM (SELECT DISTINCT …)` over-count
	// an unmarked dedup would produce.
	if nAggs == 0 && aggNode.GroupingSets == nil && nGroupCols > 0 {
		if keyRefs, ok := partialGroupKeyRefs(aggNode); ok {
			split = addPartialGroupArm(grouped, partialRel, pseed, aggNode, keyRefs, cp,
				workers, d, perWorkerRows, partialGroups, finalGroups,
				nGroupCols, inWidth)
		}
	}

	// ── the GATHERED NO-SPLIT arm ───────────────────────────────────────────
	//
	// The whole relation crosses the boundary and ONE leader-side aggregate
	// consumes it: `Agg -> Gather -> input`. This is the shape `MaybeAddGather`
	// builds when `findPartialSubtree` falls through `terminatesPartial`, so it
	// is not a hypothetical — it is the plan that really ships today for most
	// of TPC-H.
	//
	// It has to be a CANDIDATE, not an absence, and C-19g's tournament is why:
	// the serial arms filed by `addGroupingPaths` are priced over the undivided
	// input, so a split beats them on the parallel divisor alone and would win
	// even where it pre-aggregates NOTHING. TPC-H Q3 and Q10 are exactly that
	// shape — ~300 k groups out of ~300 k rows — and without this arm the split
	// won both and cost them the leader-side aggregate for no reduction at all.
	// With it, `add_path` compares the two parallel shapes against each other
	// on the reduction ratio, which is the quantity the decision turns on
	// (DESIGN §3.4).
	//
	// M0146-0220: the rows crossing the boundary are the scan/join rel's own
	// rows (scanJoinGatherRows). M0146-0009n had sized this Gather, and the
	// worker-sort Gather Merge below, at compute_gather_rows; the two now
	// agree with each other and with upstream.
	gatheredRows := scanJoinGatherRows(seed, perWorkerRows, d)
	nsGatherCost := gatherCost(cp, pseed.Cost, gatheredRows)
	nsGather := &Path{
		Kind: PathGather, Rel: grouped, Rows: gatheredRows, Cost: nsGatherCost,
		ParallelWorkers: workers,
		Children:        []*Path{pseed},
	}
	// Every arm over nsGather is an aggregate over the scan/join rel's simple
	// Gather path, which upstream only aggregates if that Gather survived
	// add_path on the scan/join rel (M0146-0219, scanJoinRelKeepsGather).
	keepGather := scanJoinRelKeepsGather(scanJoinChild, seed, nsGather, cp)
	// STRATEGY. The gathered arm is `addGroupingPaths`' own body over a
	// PARALLEL input, and it has to offer the same shapes for the same
	// reasons — offering only the hashed one is how TPC-H Q16 flipped from
	// `GroupAggregate` to `HashAggregate` on a comparison that had no sorted
	// candidate in it at all.
	//
	// The one thing that cannot carry over is PRESORTEDNESS: a Gather
	// interleaves its workers' streams, so whatever order the input had is
	// gone above it. The sorted arms below therefore always sort explicitly
	// (above the Gather, or per worker under a Gather Merge); the ordering
	// they sort to, and whether hashing is offered at all, follow the serial
	// arm's rules (M0146-0005ag, below).
	if len(aggNode.GroupExprs) == 0 && aggNode.GroupingSets == nil {
		presortedKeys, presorted := presortedAggKeysOrAbsent(aggNode, ps)
		if presorted {
			// M0146-0027 slice 6: ORDERED-AGGREGATE PLAIN
			// (numOrderedAggs > 0, no groupClause — TPC-DS Q28's six
			// scalar-aggregate subqueries). Upstream files NO unsorted
			// candidate for this shape: `GROUPING_CAN_USE_HASH` needs a
			// group clause (planner.c:3848), and `add_paths_to_grouping_rel`
			// runs every input_rel pathlist entry through
			// `make_ordered_path` on group_pathkeys — which
			// `adjust_group_pathkeys_for_groupagg` extended with the
			// aggregate's own sort list — so every candidate carries the
			// ordering (planner.c:7134-7160). The unsorted `Agg -> Gather`
			// this arm used to file is a candidate PG never creates, and
			// being strictly cheaper than any sorted one it always won
			// where the input was small — Q28's `Aggregate -> Gather ->
			// Parallel Seq Scan` against PG's
			// `Aggregate -> Gather Merge -> Sort -> Parallel Seq Scan`.
			//
			// The two candidates below are the two inputs upstream's
			// iteration would have handed the aggregate: a leader-side
			// Sort over the Gather (`make_ordered_path` over the cheapest
			// gather path) and the worker-side Sort under a Gather Merge
			// (the `generate_useful_gather_paths` gather.merge.sort path
			// the extended query_pathkeys files upstream). Both price the
			// aggregate by the hashed arm at 0 group columns / 1 group —
			// the PLAIN arm's own pricing, unchanged.
			if keepGather {
				sortedGather := sortPathForBounded(nsGather,
					pathkeysForSortKeys(presortedKeys), cp, -1)
				// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
				sortSpec := *aggNode
				addAggPath(grouped, &Path{
					Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &sortSpec,
					Rel: grouped, Rows: 1,
					Cost: costAggNode(cp, aggNode, AggStrategyHashed, gatheredRows, sortedGather.Cost.Startup, sortedGather.Cost.Total,
						0, 1, inWidth, aggClauseCosts(cp, aggNode, aggSplitSimple)),
					Pathkeys: sortedGather.Pathkeys, Children: []*Path{sortedGather},
				}, partialAggNoSplitProducer)
			}
			workerGM, sorted := workerSortGatherMergePath(grouped, pseed, scanJoinChild,
				presortedKeys, cp, workers, gatheredRows, u.catalog())
			if workerGM != nil && scanJoinRelKeepsGatherMerge(scanJoinChild, seed, workerGM, cp) {
				// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
				gmSpec := *aggNode
				addAggPath(grouped, &Path{
					Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &gmSpec,
					Rel: grouped, Rows: 1,
					Cost: costAggNode(cp, aggNode, AggStrategyHashed, sorted.Rows, sorted.Cost.Startup, sorted.Cost.Total,
						0, 1, inWidth, aggClauseCosts(cp, aggNode, aggSplitSimple)),
					Pathkeys: sorted.Pathkeys, Children: []*Path{sorted},
				}, partialAggGatherMergeProducer)
			}
		} else {
			// PLAIN: one candidate, priced by the hashed arm at 0 group columns
			// and 1 group — term-for-term PG's PLAIN arm, as C-15 does.
			// With no ordered aggregates (or no usable presorted keys) the
			// unsorted gathered input is exactly what upstream files —
			// `make_ordered_path` over empty pathkeys returns the path
			// unchanged.
			if keepGather {
				// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
				plainSpec := *aggNode
				addAggPath(grouped, &Path{
					Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &plainSpec,
					Rel: grouped, Rows: 1,
					Cost: costAggNode(cp, aggNode, AggStrategyHashed, gatheredRows, nsGatherCost.Startup, nsGatherCost.Total,
						0, 1, inWidth, aggClauseCosts(cp, aggNode, aggSplitSimple)),
					Children: []*Path{nsGather},
				}, partialAggNoSplitProducer)
			}
		}
		// R54 Step-0: upper-rel admission record. A nil split is still an
		// admission — the gathered no-split arms were filed and cost
		// adjudication downstream decides; only the gates above refuse.
		traceUpperGate("agg-upper", upperSplitVerdict(split), upperSplitDetail(workers, d))
		return split
	}
	// Candidate order mirrors add_paths_to_grouping_rel's
	// can_sort-before-can_hash (planner.c): the whole SORTED family is
	// filed before the HASHED arm. With COSTS_EQUAL restored
	// (comparePathCostsFuzzily, M0141-S2b-13) insertion order decides
	// fuzzy ties, so the order is load-bearing, not cosmetic — same
	// change S2b-11 made in groupingpaths.go for the serial arm.
	//
	// M0146-0005ag: the serial twin's (groupingpaths.go) validity rules,
	// verbatim. With DISTINCT / ORDER BY aggregates the only valid sorted
	// input is the presorted-keys order (`adjust_group_pathkeys_for_groupagg`
	// appends the aggregate's own keys to group_pathkeys), and PG never
	// hashes such a grouping — `GROUPING_CAN_USE_HASH` requires
	// `numOrderedAggs == 0` (planner.c:3846). This arm used to skip the
	// sorted family for them and offer only the hashed one, so TPC-H Q16's
	// `count(DISTINCT ps_suppkey)` elected `HashAggregate -> Gather` where
	// PG runs `GroupAggregate -> Gather Merge -> Sort (…, ps_suppkey)`.
	// M0148-0001j: without presorted keys the group keys alone are a valid
	// sorted input too — the executor sorts each group's ordered-aggregate
	// inputs (the serial twin's rule) — and such a grouping has no hashed
	// arm at all.
	gatheredKeys := groupKeysSortKeys(aggNode)
	presortedKeys, presorted := presortedAggKeysOrAbsent(aggNode, ps)
	if presorted {
		gatheredKeys = presortedKeys
	}
	if aggNode.GroupingSets == nil {
		if keepGather {
			sortedInput := sortPathForBounded(nsGather, pathkeysForSortKeys(gatheredKeys), cp, -1)
			// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
			sortSpec := *aggNode
			addAggPath(grouped, &Path{
				Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &sortSpec,
				Rel: grouped, Rows: finalGroups,
				Cost: costAggClause(cp, AggStrategySorted, gatheredRows, sortedInput.Cost.Startup, sortedInput.Cost.Total,
					nGroupCols, finalGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitSimple)),
				Pathkeys: sortedInput.Pathkeys, Children: []*Path{sortedInput},
			}, partialAggNoSplitProducer)
		}

		// R56: the WORKER-SORT no-split arm — `GroupAgg -> GatherMerge ->
		// Sort -> pseed`, PG's winning Q7 shape
		// (`GroupAggregate -> Gather Merge -> Sort -> partial join`). The
		// sort is priced on PER-WORKER rows through `costSortRun` (via
		// `sortPathForBounded` over the per-worker seed — that is the whole
		// saving: N sorts of R/N rows against one of R log R), the boundary
		// through `gatherMergeCost`, the upper through the SORTED arm of
		// `costAgg` — all existing functions, no new constant (C-19e §3's
		// argument, unchanged: this round is the upper-aggregate analogue
		// of C-19e at the site it did not touch). It competes in
		// `add_path`; `setCheapest` adjudicates.
		//
		// The GatherMerge is built MANUALLY rather than through
		// `makeGatherMergePath`: that constructor only wraps an
		// already-sorted subpath (`partialPathDrivingKind` refuses Sort),
		// while this arm builds the sort itself — C-19e's
		// `createPartialSortPaths` pattern (partialsortpaths.go), whose
		// worker-side construction this mirrors field for field.
		workerGM, sorted := workerSortGatherMergePath(grouped, pseed, scanJoinChild,
			gatheredKeys, cp, workers, gatheredRows, u.catalog())
		if workerGM != nil && scanJoinRelKeepsGatherMerge(scanJoinChild, seed, workerGM, cp) {
			// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
			gmSpec := *aggNode
			addAggPath(grouped, &Path{
				Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &gmSpec,
				Rel: grouped, Rows: finalGroups,
				Cost: costAggClause(cp, AggStrategySorted, sorted.Rows, sorted.Cost.Startup, sorted.Cost.Total,
					nGroupCols, finalGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitSimple)),
				Pathkeys: sorted.Pathkeys, Children: []*Path{sorted},
			}, partialAggGatherMergeProducer)
		}
	}
	if keepGather && (groupingHashable(aggNode, presorted) || groupingSetsHashable(aggNode)) {
		// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
		hashSpec := *aggNode
		addAggPath(grouped, &Path{
			Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &hashSpec,
			Rel: grouped, Rows: finalGroups,
			DisabledNodes: disabledNodesFor(!ps.EnableHashAgg, nsGather),
			Cost: costAggClause(cp, AggStrategyHashed, gatheredRows, nsGatherCost.Startup, nsGatherCost.Total,
				nGroupCols, finalGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitSimple)),
			Children: []*Path{nsGather},
		}, partialAggNoSplitProducer)
	}
	// R54 Step-0: same admission record as the PLAIN arm above — both exits
	// filed candidates, so both are admissions of the upper-rel round.
	traceUpperGate("agg-upper", upperSplitVerdict(split), upperSplitDetail(workers, d))
	return split
}

// upperSplitVerdict names the admitted shape: "split" files the
// Finalize->Gather->Partial candidate, "nosplit" files only the gathered
// no-split arms (an unsplittable aggregate still admits the round — cost
// adjudication downstream decides, not this producer).
// partialGroupMergeProducer is the M0146-0025 partial-Group arm's DPPATH
// trace string: `producer=upper.groupagg.partialgroup relids=-`. The
// partial path itself files under partialAggPartialProducer — it is a
// partial path on the partially-grouped rel either way.
const partialGroupMergeProducer = "upper.groupagg.partialgroup"

// partialGroupKeyRefs rewrites each group key as a reference to the partial
// group's own output column — position j of its output IS group key j's
// value (PG's setrefs rewriting the final Group's keys to OUTER_VAR for
// the same reason).
//
// Declines (ok=false) when a key is not a plain column reference or a
// Passthrough column is present: a stand-in ColumnRef there would render
// the final `Group Key:` line as a bare column name instead of the
// expression, and a passthrough expr would need its own re-positioning —
// both are the filed remainder, not silently-wrong output. The rewrite
// keeps the original ref's Name, Type and SourceTableIdx, so EXPLAIN
// still prints `item.i_item_id` for the columns it renders.
func partialGroupKeyRefs(agg *Aggregate) ([]Expr, bool) {
	if len(agg.Passthrough) > 0 {
		return nil, false
	}
	refs := make([]Expr, len(agg.GroupExprs))
	for i, e := range agg.GroupExprs {
		cr, ok := e.(*ColumnRef)
		if !ok {
			return nil, false
		}
		c := *cr
		c.Index = i
		refs[i] = &c
	}
	return refs, true
}

// addPartialGroupArm files the `Group -> Gather Merge -> Group(partial) ->
// Sort` candidate for an aggregate-free GROUP BY — the arm comment in
// addPartialAggSplitPath carries the PG provenance. keyRefs are the group
// keys rewritten to the partial group's output positions
// (partialGroupKeyRefs).
func addPartialGroupArm(grouped, partialRel *RelOptInfo, pseed *Path, aggNode *Aggregate, keyRefs []Expr,
	cp costParams, workers int, d, perWorkerRows, partialGroups, finalGroups float64,
	nGroupCols, inWidth int) *Path {

	// The worker's own sort on the group keys — `make_ordered_path`
	// (planner.c:7644) over the partial input, through the same
	// sortPathForBounded the R56 arm below uses.
	workerSort := orderedPartialInput(pseed, pathkeysForSortKeys(groupKeysSortKeys(aggNode)), cp)
	// `sortPathForBounded` prices ParallelSafe but never plans workers;
	// without this the GatherMerge build refuses the subpath
	// (gatherChildPlan panics on 0 workers). R56's rule, verbatim.
	workerSort.ParallelWorkers = workers

	// The PARTIAL GROUP path — `create_group_path` on the
	// partially_grouped_rel (planner.c:7570). The spec clone keeps the
	// original input-coordinate expressions (its child is the worker's
	// sort over the same input row); the marker is what the parallel
	// walks gate on. The advertised pathkeys are the group's own output
	// positions — the ordering the Gather Merge merges on.
	partialSpec := *aggNode
	partialSpec.PartialGroup = true
	mergeKeys := make([]PathKey, 0, len(keyRefs))
	for _, k := range groupClauseKeys(aggNode) {
		mergeKeys = append(mergeKeys, PathKey{Expr: keyRefs[k.Pos], SortAsc: !k.Desc, NullsFirst: k.NullsFirst})
	}
	partialPath := &Path{
		Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &partialSpec,
		Rel: partialRel, Rows: partialGroups,
		Cost: costAgg(cp, AggStrategySorted, perWorkerRows, workerSort.Cost.Startup, workerSort.Cost.Total,
			nGroupCols, partialGroups, 0, inWidth),
		DisabledNodes:   workerSort.DisabledNodes,
		ParallelSafe:    true,
		ParallelWorkers: workers,
		Pathkeys:        mergeKeys,
		Children:        []*Path{workerSort},
	}
	addPath(partialRel, partialPath, partialAggPartialProducer)

	// BOUNDARY — `cost_gather_merge` over the partial group's rows: what
	// crosses is each worker's deduplicated output, not its input, so the
	// crossing count is partialGroups × d rather than the R56 arm's
	// perWorkerRows × d — the whole economic argument of the shape
	// (Q37's 2 final groups against a 20-row sort each worker already
	// narrowed).
	// compute_gather_rows (costsize.c) clamps: gather_grouping_paths passes it
	// for every Gather and Gather Merge over a partial grouping path (M0146-0221).
	crossed := clampRowEst(partialGroups * d)
	gmCost := gatherMergeCost(cp, partialPath.Cost, workers, crossed)
	gmPath := &Path{
		Kind: PathGatherMerge, Rel: grouped, Rows: crossed, Cost: gmCost,
		// Upstream takes the subpath's own key list ("gather merge input
		// not sufficiently sorted"); same copy the R56 arm makes.
		Pathkeys:      append([]PathKey(nil), mergeKeys...),
		ParallelSafe:  false,
		DisabledNodes: partialPath.DisabledNodes + disabledNodesFor(!cp.enableGatherMerge),
		Children:      []*Path{partialPath},
	}

	// FINAL GROUP — a second `create_group_path`, on the grouped rel this
	// time: the leader-side dedup over the merge. Its GroupExprs are
	// rewritten to the partial output positions, and its B-01c input
	// target is cleared — that stamp was derived against the ORIGINAL
	// input row, and the partial group's output is a different schema;
	// unknown is the safe direction (the stamp's own contract, plan.go).
	finalSpec := *aggNode
	finalSpec.GroupExprs = keyRefs
	finalSpec.InputTarget, finalSpec.InputTargetKnown = nil, false
	finalPath := &Path{
		Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &finalSpec,
		Rel: grouped, Rows: finalGroups,
		Cost: costAgg(cp, AggStrategySorted, crossed, gmCost.Startup, gmCost.Total,
			nGroupCols, finalGroups, 0, inWidth),
		Pathkeys: gmPath.Pathkeys, Children: []*Path{gmPath},
	}
	addAggPath(grouped, finalPath, partialGroupMergeProducer)
	return finalPath
}

// workerSortGatherMergePath builds the `Gather Merge -> Sort -> <partial>`
// input the sorted no-split arms share — the R56 group-keys arm and the
// M0146-0027 slice-6 ordered-PLAIN arm differ only in which SortKey list the
// worker sort runs. Returns the Gather Merge path and the aggregate's input.
//
// Those are one path unless a key is not parallel-safe: the workers sort by the
// keys before it (get_useful_pathkeys_for_relation), and the leader finishes the
// order with an Incremental Sort (make_ordered_path). nil if that is no key at all.
//
// Rows crossing the merge boundary: crossRows, the scan/join rel's rows
// (scanJoinGatherRows), the count the no-split arm's Gather takes too.
// Upstream builds this Gather Merge in generate_useful_gather_paths on the
// scan/join rel with override_rows false, so it carries rel->rows.
//
// The GatherMerge is built MANUALLY rather than through `makeGatherMergePath`:
// that constructor only wraps an already-sorted subpath
// (`partialPathDrivingKind` refuses Sort), while this arm builds the sort
// itself — C-19e's `createPartialSortPaths` pattern (partialsortpaths.go),
// whose worker-side construction this mirrors field for field.
func workerSortGatherMergePath(grouped *RelOptInfo, pseed *Path, child Node, keys []SortKey, cp costParams, workers int, crossRows float64, cat catalog.Catalog) (gm, input *Path) {
	pathkeys := pathkeysForSortKeys(keys)
	safe := 0
	for safe < len(pathkeys) && isParallelSafeExpr(pathkeys[safe].Expr, cat) {
		safe++
	}
	if safe < len(pathkeys) && (safe == 0 || !cp.enableIncrementalSort) {
		return nil, nil
	}
	workerSort := orderedPartialInput(pseed, pathkeys[:safe], cp)
	// `sortPathForBounded` prices ParallelSafe but never plans workers;
	// without this the GatherMerge build below refuses the subpath
	// (`gatherChildPlan` panics on 0 workers).
	workerSort.ParallelWorkers = workers
	gmCost := gatherMergeCost(cp, workerSort.Cost, workers, crossRows)
	workerGM := &Path{
		Kind: PathGatherMerge, Rel: grouped, Rows: crossRows, Cost: gmCost,
		// Upstream takes the subpath's own key list ("gather merge
		// input not sufficiently sorted"); `makeGatherMergePath`
		// copies it for the same reason.
		Pathkeys: append([]PathKey(nil), workerSort.Pathkeys...),
		// Field-for-field with `makeGatherMergePath`: the boundary is
		// neither partial itself nor usable inside another one.
		ParallelSafe: false, ParallelWorkers: 0,
		// `input_disabled_nodes + (enable_gathermerge ? 0 : 1)`
		// (costsize.c:535).
		DisabledNodes: workerSort.DisabledNodes + disabledNodesFor(!cp.enableGatherMerge),
		Children:      []*Path{workerSort},
	}
	if safe < len(pathkeys) {
		return workerGM, incrementalSortPathOver(grouped, workerGM, child, pathkeys, safe, cp, -1)
	}
	return workerGM, workerGM
}

// scanJoinGatherRows is the row count of the Gather and Gather Merge the
// no-split arms aggregate over (M0146-0220). Upstream builds both on the
// topmost scan/join rel: generate_gather_paths / generate_useful_gather_paths
// run from apply_scanjoin_target_to_paths with override_rows false, so
// create_gather_path and create_gather_merge_path stamp rel->rows, and
// cost_gather charges parallel_tuple_cost on that. compute_gather_rows is
// only for the override_rows=true calls on upper rels (gather_grouping_paths,
// the partial-distinct rel). TPC-DS Q48 at SF1: the rel has 5 rows and the
// per-worker estimate times the divisor is 4, so the compute_gather_rows
// Gather undercut PG's Finalize Aggregate by 0.1 of parallel_tuple_cost and
// won. The seed is the rel's cheapest serial path and carries the rel's rows.
// Without one, the partial input's compute_gather_rows is the only estimate
// left.
func scanJoinGatherRows(seed *Path, perWorkerRows, d float64) float64 {
	if seed != nil && seed.Rows > 0 {
		return seed.Rows
	}
	return clampRowEst(perWorkerRows * d)
}

// scanJoinRelKeepsGatherMerge reports whether the worker-sort Gather Merge
// would survive add_path on the scan/join rel (M0146-0190).
//
// Upstream builds that Gather Merge in generate_useful_gather_paths on the
// topmost scan/join rel (apply_scanjoin_target_to_paths), where it joins the
// rel's pathlist like any other path. add_paths_to_grouping_rel then
// aggregates only the paths that survived. goopg files the aggregate over it
// straight onto the grouped rel, so a Gather Merge that PG drops still
// competed there. TPC-DS Q26 is the case: PG's search keeps a Nested Loop
// over a lower Gather Merge with the same ordering and a fuzz-equal cost but
// an earlier start. The new Gather Merge is cheaper in total only, so
// add_path's tight-fuzz tie-break rejects it, and PG's grouped rel never sees
// it. The search rel's candidates stand in for that pathlist, priced and keyed
// as the searchcand arm (groupingpaths.go) takes them.
func scanJoinRelKeepsGatherMerge(child Node, seed, gm *Path, cp costParams) bool {
	sr := searchedJoinInputRelOf(child)
	if sr == nil || seed == nil || gm == nil || len(gm.Children) != 1 {
		return true
	}
	scratch := &RelOptInfo{ConsiderStartup: sr.ConsiderStartup, ConsiderParamStartup: sr.ConsiderParamStartup}
	if sr.usefulKeys != nil {
		scratch.pathkeyClass = sr.usefulKeys.equivalentWithin
	}
	// On a scan/join rel generate_useful_gather_paths runs with
	// override_rows false, so the Gather Merge carries the rel's rows, not
	// compute_gather_rows, and cost_gather_merge charges those.
	probe := *gm
	probe.Rel, probe.Rows = scratch, seed.Rows
	probe.Cost = gatherMergeCost(cp, gm.Children[0].Cost, gm.Children[0].ParallelWorkers, seed.Rows)
	candKeys := validatedSearchCandidateKeys(sr.Pathlist, child.Output())
	for i, cand := range sr.Pathlist {
		// A Gather or Gather Merge the search already stamped on the rel is
		// goopg's copy of what generate_useful_gather_paths builds in this
		// very call; upstream's rel holds no gathered path yet. TPC-DS Q28's
		// scan rel carries this Gather Merge itself.
		if i >= len(candKeys) || len(candKeys[i]) == 0 ||
			cand.Kind == PathGather || cand.Kind == PathGatherMerge {
			continue
		}
		old := *cand
		old.Rel, old.Rows, old.Pathkeys = scratch, seed.Rows, candKeys[i]
		switch comparePaths(&probe, &old) {
		case relBDominates, relEqual:
			return false
		}
	}
	return true
}

// scanJoinRelKeepsGather is scanJoinRelKeepsGatherMerge's twin for the simple
// Gather of the cheapest partial path (M0146-0219). generate_gather_paths
// files that Gather on the topmost scan/join rel too (allpaths.c, called from
// apply_scanjoin_target_to_paths with override_rows false, so it carries the
// rel's rows), and add_paths_to_grouping_rel only aggregates it if add_path
// kept it. TPC-DS Q61's scalar sums are the case: the Gather is 1% cheaper in
// total than the rel's serial Nested Loop over a lower Gather but starts later,
// so PG rejects it, and the only parallel candidate left on the grouped rel is
// Finalize Aggregate -> Gather -> Partial Aggregate. goopg's `Agg -> Gather`
// arms competed anyway and won the tie by a few hundredths. A Gather has no
// pathkeys, so every candidate of the rel can dominate it, ordered or not.
func scanJoinRelKeepsGather(child Node, seed, g *Path, cp costParams) bool {
	sr := searchedJoinInputRelOf(child)
	if sr == nil || seed == nil || g == nil || len(g.Children) != 1 {
		return true
	}
	scratch := &RelOptInfo{ConsiderStartup: sr.ConsiderStartup, ConsiderParamStartup: sr.ConsiderParamStartup}
	if sr.usefulKeys != nil {
		scratch.pathkeyClass = sr.usefulKeys.equivalentWithin
	}
	probe := *g
	probe.Rel, probe.Rows, probe.Pathkeys = scratch, seed.Rows, nil
	probe.Cost = gatherCost(cp, g.Children[0].Cost, seed.Rows)
	candKeys := validatedSearchCandidateKeys(sr.Pathlist, child.Output())
	for i, cand := range sr.Pathlist {
		// As in the Gather Merge twin: a gathered path the search already
		// stamped is goopg's copy of the one this call would build.
		if cand == nil || cand.Kind == PathGather || cand.Kind == PathGatherMerge {
			continue
		}
		old := *cand
		old.Rel, old.Rows, old.Pathkeys = scratch, seed.Rows, nil
		if i < len(candKeys) {
			old.Pathkeys = candKeys[i]
		}
		switch comparePaths(&probe, &old) {
		case relBDominates, relEqual:
			return false
		}
	}
	return true
}

func upperSplitVerdict(split *Path) string {
	if split != nil {
		return "split"
	}
	return "nosplit"
}

// upperSplitDetail carries the sizing the admission was priced at. Shared by
// both admission exits so the record cannot drift between them.
func upperSplitDetail(workers int, d float64) string {
	return "workers=" + strconv.Itoa(workers) + " divisor=" + strconv.FormatFloat(d, 'g', -1, 64)
}

// subtreeRefusalKind names which `gate=subtree` disjunct fired (R54 Step-1
// H6): an UNSAFE node in the partial subtree, an already-GATHERED subtree
// (two Gathers would duplicate rows), or NO-DRIVING-SCAN (no per-worker
// entry the attach walks model). Pure over the three booleans so the unit
// test pins the vocabulary without building a plan; the call site passes
// the same values the guard tested, so the name cannot drift from the
// refusal. First disjunct wins, matching the guard's || order.
func subtreeRefusalKind(unsafe, gathered, noScan bool) string {
	if unsafe {
		return "unsafe"
	}
	if gathered {
		return "gathered"
	}
	return "no-driving-scan"
}

// addPartialAggSplitArm files `Finalize -> Gather -> Partial` on the GROUP_AGG
// rel and returns the finalize path. Split out of its caller so the gathered
// no-split arm above stays reachable for an aggregate that cannot be split.
func addPartialAggSplitArm(grouped, partialRel *RelOptInfo, pseed *Path, aggNode *Aggregate,
	cp costParams, workers int, d, perWorkerRows, partialGroups, finalGroups float64,
	nGroupCols, inWidth int, strategy AggStrategy) *Path {
	// compute_gather_rows clamps (M0146-0221; see addPartialAggSortedSplitArm).
	crossedRows := clampRowEst(partialGroups * d)

	// PARTIAL arm — `create_agg_path(… AGGSPLIT_INITIAL_SERIAL …)`,
	// planner.c:7606.
	partialCost := costAggNode(cp, aggNode, strategy, perWorkerRows, pseed.Cost.Startup, pseed.Cost.Total,
		nGroupCols, partialGroups, inWidth, aggClauseCosts(cp, aggNode, aggSplitInitialSerial))
	// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
	partialSpec := *aggNode
	partialPath := &Path{
		Kind: PathAgg, AggStrategy: strategy, Agg: &partialSpec,
		DisabledNodes: disabledNodesFor(nGroupCols > 0 && strategy == AggStrategyHashed && !cp.enableHashAgg, pseed),
		Rel:           partialRel, Rows: partialGroups, Cost: partialCost,
		ParallelSafe: true, ParallelWorkers: workers,
		Children: []*Path{pseed},
	}
	addPath(partialRel, partialPath, partialAggPartialProducer)

	// BOUNDARY — `cost_gather` (costsize.c:446) over the partial-agg path. The
	// row argument is `compute_gather_rows` of that path: the GROUP-STATES that
	// reach the leader, not input tuples. goopg's Partial node emits no rows at
	// all and merges each group into a mutex-guarded accumulator instead
	// (operators_join_agg.go:2351-2372); charging a group-state at
	// `parallel_tuple_cost` is C-19g's one deliberate adaptation and its whole
	// economic argument (TPC-H Q1: 16 group-states against 5.9 M tuples).
	gatherAbove := gatherCost(cp, partialCost, crossedRows)
	gatherPath := &Path{
		Kind: PathGather, Rel: grouped, Rows: crossedRows, Cost: gatherAbove,
		DisabledNodes:   partialPath.DisabledNodes,
		ParallelWorkers: workers,
		Children:        []*Path{partialPath},
	}

	// FINALIZE arm — `create_agg_path(… AGGSPLIT_FINAL_DESERIAL …)`,
	// planner.c:7250: the combine charged per INPUT row of the finalize node
	// and the final function per output group.
	// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
	finalSpec := *aggNode
	finalWidth := partialGroupPGWidth(pseed.node, aggNode)
	split := &Path{
		Kind: PathFinalizeAgg, AggStrategy: strategy, Agg: &finalSpec,
		DisabledNodes: disabledNodesFor(nGroupCols > 0 && strategy == AggStrategyHashed && !cp.enableHashAgg, gatherPath),
		Rel:           grouped, Rows: finalGroups,
		Cost: costAggNode(cp, aggNode, strategy, crossedRows, gatherAbove.Startup, gatherAbove.Total,
			nGroupCols, finalGroups, finalWidth, aggClauseCosts(cp, aggNode, aggSplitFinalDeserial)),
		ParallelWorkers: workers,
		Children:        []*Path{gatherPath},
	}
	addAggPath(grouped, split, partialAggSplitPathProducer)
	return split
}

// addPartialAggSortedSplitArm files the PRESORTED split — `Finalize
// GroupAggregate -> Gather Merge -> Sort -> Partial HashAggregate` — on
// the GROUP_AGG rel: upstream's `gather_grouping_paths` presorted arm
// (planner.c:7704-7724), the shape M0141-S5's sorted transport-final
// was built to consume.
//
// It exists because the row transport makes it expressible: the
// zero-row accumulator could not be sorted per worker (it emits no
// rows), which is exactly why Q1's `Finalize GroupAggregate` shape was
// unreachable until M0146-0003b. The worker Sort prices over
// partialGroups — N sorts of each worker's narrowed group set, the
// same `create_presorted_path` saving R56's no-split arm prices —
// and the Gather Merge boundary crosses each worker's partial output,
// so `crossed = partialGroups * d` exactly like the hashed arm.
//
// The Pathkeys on the FINAL path are the transport-position merge keys
// themselves, not the input-space group exprs the sibling arms
// advertise: transport position k.Pos IS this path's output position
// (the finalize emits group values first, in GroupExprs order), so the
// same list describes both the merge order and the ordering the
// finalized rows leave in — add_path's usefulness bookkeeping gets one
// honest claim rather than a translated one.
func addPartialAggSortedSplitArm(grouped, partialRel *RelOptInfo, pseed *Path, aggNode *Aggregate,
	cp costParams, workers int, d, perWorkerRows, partialGroups, finalGroups float64,
	nGroupCols, nAggs, inWidth int) *Path {

	sortKeys, ok := transportGroupSortKeys(aggNode)
	if !ok {
		// The caller already asked once; this second ask is the
		// fail-closed assertion that keeps the arm unreachable for a
		// group expression no merge key can name.
		return nil
	}
	// compute_gather_rows (costsize.c) clamps: gather_grouping_paths passes it
	// for every Gather and Gather Merge over a partial grouping path (M0146-0221).
	crossed := clampRowEst(partialGroups * d)

	// PARTIAL arm — hashed per worker, like the split arm's: PG shows
	// `Partial HashAggregate` under the worker Sort (TPC-H Q1), and
	// `strategy` deliberately does not reach this arm — a sorted spec
	// still hashes its partial.
	partialCost := costAggClause(cp, AggStrategyHashed, perWorkerRows, pseed.Cost.Startup, pseed.Cost.Total,
		nGroupCols, partialGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitInitialSerial))
	// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
	partialSpec := *aggNode
	partialPath := &Path{
		Kind: PathAgg, AggStrategy: AggStrategyHashed, Agg: &partialSpec,
		DisabledNodes: disabledNodesFor(!cp.enableHashAgg, pseed),
		Rel:           partialRel, Rows: partialGroups, Cost: partialCost,
		ParallelSafe: true, ParallelWorkers: workers,
		Children: []*Path{pseed},
	}

	// WORKER SORT — `create_presorted_path`'s Sort over the partial
	// output (planner.c:7662): each worker orders its own group set, so
	// the sort sees partialGroups rows, not inputRows. The merge keys
	// are the transport positions (see the doc comment).
	mergeKeys := pathkeysForSortKeys(sortKeys)
	workerSort := sortPathForBounded(partialPath, mergeKeys, cp, -1)
	// `sortPathForBounded` prices ParallelSafe but never plans workers;
	// without this the shape is incomplete (`gatherChildPlan` panics on
	// 0 workers). R56's rule, verbatim.
	workerSort.ParallelWorkers = workers

	// BOUNDARY — `cost_gather_merge` over the sorted state streams. The
	// crossing count is the workers' deduplicated output, the whole
	// economic argument of the shape (Q1: 6 group-states per worker
	// against 1.5 M scanned rows).
	gmCost := gatherMergeCost(cp, workerSort.Cost, workers, crossed)
	gmPath := &Path{
		Kind: PathGatherMerge, Rel: grouped, Rows: crossed, Cost: gmCost,
		Pathkeys:      append([]PathKey(nil), mergeKeys...),
		ParallelSafe:  false,
		DisabledNodes: workerSort.DisabledNodes + disabledNodesFor(!cp.enableGatherMerge),
		Children:      []*Path{workerSort},
	}

	// FINALIZE arm — `create_agg_path(… AGGSPLIT_FINAL_DESERIAL,
	// AGG_SORTED …)`, planner.c:7250: the combine charged per input row
	// of the finalize and the final function per output group, like the
	// hashed arm — the sorted fold does the same work streaming, in
	// clause order.
	finalSpec := *aggNode
	sorted := &Path{
		Kind: PathFinalizeAgg, AggStrategy: AggStrategySorted, Agg: &finalSpec,
		Rel: grouped, Rows: finalGroups,
		Cost: costAggClause(cp, AggStrategySorted, crossed, gmCost.Startup, gmCost.Total,
			nGroupCols, finalGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitFinalDeserial)),
		Pathkeys:        finalizeGroupPathkeys(aggNode),
		ParallelWorkers: workers,
		Children:        []*Path{gmPath},
	}
	addAggPath(grouped, sorted, partialAggSortedSplitProducer)
	return sorted
}

// addPartialAggSortedInputArm files the SORTED-INPUT split — `Finalize
// GroupAggregate -> Gather Merge -> Partial GroupAggregate -> Sort ->
// <partial>` — on the GROUP_AGG rel: upstream's sorted arm of
// `create_partial_grouping_paths` (planner.c:7518-7560), which files a
// `create_agg_path(… AGG_SORTED, AGGSPLIT_INITIAL_SERIAL …)` partial
// path over `make_ordered_path` of the cheapest partial input, and lets
// `gather_grouping_paths` put the merge over the already-ordered
// per-worker streams.
//
// This is the arm PG elects on TPC-DS Q19/Q62/Q99 (`Partial
// GroupAggregate` directly under `Gather Merge`, Sort below it sorting
// INPUT rows). It differs from the sibling presorted split in WHERE the
// sort sits: `Sort -> Partial HashAggregate` prices the sort over
// partialGroups emit rows after hashing every input row; `Partial
// GroupAggregate -> Sort` prices the sort over perWorkerRows input rows
// and then aggregates streaming — `cost_agg`'s AGG_SORTED arm charges
// key comparisons instead of hash-table work. Both are real upstream
// shapes over the same transport; `add_path` adjudicates, which is the
// election the Q62/Q99 census records measure.
//
// The merge keys are the same transport-position keys the presorted arm
// uses: the partial aggregate emits [group values | passthrough |
// serialized state] rows in group-key order — that ordering IS the
// merge order — so the one key list names both the worker sort's input
// order (via the input-space `groupKeysSortKeys` below) and the
// merged-stream order the Finalize's sorted fold consumes.
func addPartialAggSortedInputArm(grouped, partialRel *RelOptInfo, pseed *Path, aggNode *Aggregate,
	cp costParams, workers int, d, perWorkerRows, partialGroups, finalGroups float64,
	nGroupCols, nAggs, inWidth int) *Path {

	sortKeys, ok := transportGroupSortKeys(aggNode)
	if !ok {
		// Same fail-closed assertion as the sibling arm: a group
		// expression no merge key can name makes the arm unreachable.
		return nil
	}
	// compute_gather_rows (costsize.c) clamps: gather_grouping_paths passes it
	// for every Gather and Gather Merge over a partial grouping path (M0146-0221).
	crossed := clampRowEst(partialGroups * d)

	// WORKER SORT and PARTIAL — see sortedInputPartialAgg.
	mergeKeys := pathkeysForSortKeys(sortKeys)
	partialPath := sortedInputPartialAgg(partialRel, pseed, aggNode, cp, workers,
		perWorkerRows, partialGroups, nGroupCols, nAggs, inWidth, mergeKeys)
	partialCost := partialPath.Cost

	// BOUNDARY — `cost_gather_merge` over the ordered partial streams,
	// crossing the workers' deduplicated transport rows — `partialGroups
	// * d`, the same crossing count the presorted arm charges.
	gmCost := gatherMergeCost(cp, partialCost, workers, crossed)
	gmPath := &Path{
		Kind: PathGatherMerge, Rel: grouped, Rows: crossed, Cost: gmCost,
		Pathkeys:      append([]PathKey(nil), mergeKeys...),
		ParallelSafe:  false,
		DisabledNodes: partialPath.DisabledNodes + disabledNodesFor(!cp.enableGatherMerge),
		Children:      []*Path{partialPath},
	}

	// FINALIZE arm — `create_agg_path(… AGGSPLIT_FINAL_DESERIAL,
	// AGG_SORTED …)`, planner.c:7250 — identical to the presorted arm's:
	// the sorted fold consumes the merge-ordered state stream one live
	// group at a time (openSortedPartialTransport).
	finalSpec := *aggNode
	sorted := &Path{
		Kind: PathFinalizeAgg, AggStrategy: AggStrategySorted, Agg: &finalSpec,
		Rel: grouped, Rows: finalGroups,
		Cost: costAggClause(cp, AggStrategySorted, crossed, gmCost.Startup, gmCost.Total,
			nGroupCols, finalGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitFinalDeserial)),
		Pathkeys:        finalizeGroupPathkeys(aggNode),
		ParallelWorkers: workers,
		Children:        []*Path{gmPath},
	}
	addAggPath(grouped, sorted, partialAggSortedInputProducer)
	return sorted
}

// sortedInputPartialAgg builds the sorted-input arm's PARTIAL path,
// `Partial GroupAggregate -> Sort -> pseed`.
//
// WORKER SORT — `make_ordered_path` of the partial input (planner.c:7538):
// each worker orders its own INPUT partition by the group keys, so the sort
// sees perWorkerRows rows (vs the presorted arm's partialGroups) — the whole
// honest cost difference between the two arms. Keys are the INPUT-space
// group keys (`groupKeysSortKeys`), not transport positions: the rows being
// sorted are the aggregate's input tuples. The Sort carries the same
// `ParallelWorkers` stamp the sibling arms set: the merge boundary above
// needs a runnable per-worker subpath (`gatherChildPlan` refuses 0 workers).
//
// PARTIAL — `create_agg_path(… AGG_SORTED, AGGSPLIT_INITIAL_SERIAL …)` over
// the ordered input: a streaming per-worker GroupAggregate emitting the
// transport row per group boundary, in group-key order, so its pathkeys are
// the transport-position merge keys. It inherits the Sort's disabled count,
// as cost_agg adds its input's.
func sortedInputPartialAgg(partialRel *RelOptInfo, pseed *Path, aggNode *Aggregate, cp costParams, workers int,
	perWorkerRows, partialGroups float64, nGroupCols, nAggs, inWidth int, mergeKeys []PathKey) *Path {
	workerSort := orderedPartialInput(pseed, pathkeysForSortKeys(groupKeysSortKeys(aggNode)), cp)
	workerSort.ParallelWorkers = workers
	partialCost := costAggClause(cp, AggStrategySorted, perWorkerRows,
		workerSort.Cost.Startup, workerSort.Cost.Total,
		nGroupCols, partialGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitInitialSerial))
	// R47 slice 1: per-candidate spec clone (see groupingpaths.go).
	partialSpec := *aggNode
	return &Path{
		Kind: PathAgg, AggStrategy: AggStrategySorted, Agg: &partialSpec,
		Rel: partialRel, Rows: partialGroups, Cost: partialCost,
		DisabledNodes:   workerSort.DisabledNodes,
		Pathkeys:        append([]PathKey(nil), mergeKeys...),
		ParallelSafe:    true,
		ParallelWorkers: workers,
		Children:        []*Path{workerSort},
	}
}

// hashedPartialAggSurvives replays add_partial_path (pathnode.c:795) on the
// partially grouped rel for the two partial aggregates
// create_partial_grouping_paths files there, in its order: the sorted-input
// partial (the can_sort block, planner.c:7518) and then the hashed partial
// (planner.c:7605). It reports whether the hashed one is still in the list —
// only then do gather_grouping_paths' wraps of it exist upstream (M0146-0005af).
//
// Both are real partial paths over the same per-worker input; the verdict is
// addToPartialPathlist's, so the fuzz, pathkeys and disabled_nodes rules are
// the ones every other partial rival in this package is judged by.
func hashedPartialAggSurvives(pseed *Path, aggNode *Aggregate, cp costParams, ps PlannerSettings,
	perWorkerRows, partialGroups float64, nGroupCols, nAggs, inWidth int) bool {
	sortKeys, ok := transportGroupSortKeys(aggNode)
	if !ok {
		return true
	}
	sorted := sortedInputPartialAgg(pseed.Rel, pseed, aggNode, cp, pseed.ParallelWorkers,
		perWorkerRows, partialGroups, nGroupCols, nAggs, inWidth, pathkeysForSortKeys(sortKeys))
	hashed := &Path{
		Kind: PathAgg, AggStrategy: AggStrategyHashed, Rel: pseed.Rel, Rows: partialGroups,
		Cost: costAggClause(cp, AggStrategyHashed, perWorkerRows, pseed.Cost.Startup, pseed.Cost.Total,
			nGroupCols, partialGroups, nAggs, inWidth, aggClauseCosts(cp, aggNode, aggSplitInitialSerial)),
		DisabledNodes: disabledNodesFor(!ps.EnableHashAgg, pseed),
		ParallelSafe:  true,
	}
	list := addToPartialPathlist(addToPartialPathlist(nil, sorted), hashed)
	for _, p := range list {
		if p == hashed {
			return true
		}
	}
	return false
}

// canonicalPartialInputKeys states the cheapest partial path's ordering in the
// grouping's own terms. PG compares canonical pathkeys, so a merge join on
// sr_store_sk = s_store_sk is ordered by the one pathkey of that equivalence
// class, which is also the group key s_store_sk's. goopg's pathkeys name
// expressions, so each key equivalent within the searched rel to a group key
// is renamed to that group key; the arms' containment test is then
// pathkeys_contained_in's. keys are already validated against the partial
// input's schema (validatedSearchPathkeys); nil means no ordering.
func canonicalPartialInputKeys(keys []PathKey, u *pathkeyUsefulness, agg *Aggregate) []PathKey {
	if len(keys) == 0 {
		return nil
	}
	out := make([]PathKey, len(keys))
	for i, k := range keys {
		out[i] = k
		for _, g := range agg.GroupExprs {
			if !exprEqual(k.Expr, g) && u.equivalentWithin(k.Expr, g) {
				out[i].Expr = g
				break
			}
		}
	}
	return out
}

// orderedPartialInput is make_ordered_path (planner.c) for the cheapest
// partial path: the path itself when its pathkeys already contain the
// required ones, else a Sort over it. The returned path may be pseed itself,
// so callers stamp it only with what pseed already carries (ParallelWorkers).
// PG would sort a path presorted on a leading prefix incrementally when
// enable_incremental_sort is on; goopg's partial arms still sort it fully
// (deferral ledger, M0146-0240).
func orderedPartialInput(pseed *Path, keys []PathKey, cp costParams) *Path {
	if len(keys) > 0 && pathkeysContainedIn(pseed.Pathkeys, keys) {
		return pseed
	}
	return sortPathForBounded(pseed, keys, cp, -1)
}

// parallelSeedCost is the partial input's price: startup unchanged, RUN cost
// divided by the parallel divisor.
//
// This is `cost_seqscan`'s own parallel adjustment ("the CPU cost is divided
// among all the workers", costsize.c) applied to a whole subtree rather than to
// one scan, and it is an APPROXIMATION with a known direction: upstream leaves
// the per-page I/O term undivided because the workers share one relation, so
// dividing the entire run cost OVERSTATES the speedup of an I/O-bound subtree.
// It is stated here rather than hidden because it is the one quantity in this
// producer that is not transcribed from a PG cost function — the honest
// alternative would be a partial path per search rel, which is C-19f's surface
// and reaches only the join tree, not the aggregate above the seam.
func parallelSeedCost(serial Cost, d float64) Cost {
	if d <= 1 {
		return serial
	}
	run := serial.Total - serial.Startup
	if run < 0 {
		run = 0
	}
	return Cost{Startup: serial.Startup, Total: serial.Startup + run/d}
}

// finalizeGroupPathkeys is the ordering a sorted Finalize delivers, named as
// every serial grouping arm names it: the group keys over the aggregate's
// input row (groupKeysSortKeys). The Gather Merge below merges on the
// transport row's positions (mergeKeys), which createFinalizeAggSortedPlan
// re-derives itself; on the grouped rel's path the transport form named the
// same ordering differently, add_path called the two PATHKEYS_DIFFERENT, and
// a fuzzily-tied, slow-start split survived beside PG's fast-start serial
// aggregate and won on total — PG's canonical group pathkeys make them one
// (TPC-DS Q77's ws, M0146-0189).
func finalizeGroupPathkeys(aggNode *Aggregate) []PathKey {
	return pathkeysForSortKeys(groupKeysSortKeys(aggNode))
}

// upperSplitWorkers sizes the split's worker count.
//
// It is `compute_parallel_worker` (allpaths.c:4274) through the SAME entry the
// path model uses for a partial base-rel scan (`computeParallelWorkerForRel`,
// considerparallel.go), sized on `baseRelPages` — deliberately NOT the
// post-pass's `computeParallelWorkers`, which needs a live block count through
// `ParallelSettings.BlocksForTable` and returns 0 without one. There is no such
// function at the pre-cache planner; `rel->pages` is what the search itself
// sizes every partial path on, and using it here is what keeps one worker-count
// rule in the planner instead of two.
//
// The index-only arm mirrors `computeParallelWorkers`' own: an index-only scan
// never reads the heap, so the INDEX's page count is what bounds it
// (`create_index_paths` passes `index->pages`). Measured on TPC-H q13/q16
// (M0134-0189) and repeated here so the two sizings cannot disagree.
func upperSplitWorkers(u *upperRels, child Node, cp costParams, ps PlannerSettings) int {
	// M0145-0004: size over EVERY driving scan — a `*SetOp` driving node
	// stands for all of its streamed member branches (drivingScans), and
	// the split's worker count is the max across them, the same rule
	// PG's create_append_path applies to child subpaths. An unsafe or
	// unsizable branch contributes zero and does not raise the max; the
	// pre-pass subtree gate (`gate=subtree`) has already refused unsafe
	// members outright.
	best := 0
	for _, scan := range drivingScans(child) {
		if w := upperSplitWorkersForScan(scan, cp, u.catalog()); w > best {
			best = w
		}
	}
	if best > ps.MaxParallelWorkersPerGather {
		best = ps.MaxParallelWorkersPerGather
	}
	return best
}

// upperSplitWorkersForScan is the single-scan body of upperSplitWorkers,
// split out so a SetOp driving node can size each member branch
// independently.
func upperSplitWorkersForScan(scan Node, cp costParams, cat catalog.Catalog) int {
	tbl := scanTable(scan)
	if tbl == nil {
		return 0
	}
	if tableIsUnsafeForParallel(tbl) {
		return 0
	}
	// The LIVE main-fork size, exactly as the post-pass reads it (`compute_
	// parallel_worker` takes `rel->pages`, which `estimate_rel_size` fills from
	// `RelationGetNumberOfBlocks()`). This is a size query, not a statistics
	// lookup, and the difference is load-bearing: `TableStats.RowCount` and
	// `Pages` are NOT restored at startup (ledger pq-P6), so a worker count
	// derived from them would refuse every query on a freshly started server —
	// the exact failure `parallelRelationBlocks`' comment records having been
	// bitten by once already. `baseRelPages` is the fallback for a table the
	// storage hook cannot answer for (unit fixtures above all).
	//
	// Both sizes are read where cat places the relations (M0146-0178): a
	// relation in the postgres database is keyed DefaultDBOid but stored
	// under the catalog's database, and the default-database lookup missed
	// its file.
	pages, ok := catalog.TableRealPagesIn(cat, tbl)
	if !ok || pages <= 0 {
		relTuples := float64(tableRows(tbl))
		if relTuples < 1 {
			relTuples = 1
		}
		pages = baseRelPages(tbl, relTuples)
	}
	if ios, isIOS := scan.(*IndexOnlyScan); isIOS && ios.Index != nil {
		if ipages, ok := catalog.IndexRealPagesIn(cat, ios.Index); ok && ipages > 0 {
			pages = ipages
		}
	}
	return computeParallelWorkerForRel(cp, pages, tableParallelWorkersReloption(tbl))
}
