package optimizer

// parallel.go — P6 of docs/design/parallel-query/, chapter 08.
//
// The post-pass that decides whether a finished plan gets a Gather, and how
// many workers it plans for.
//
// Why a post-pass rather than partial paths in the join search: goopg's
// planner has no path abstraction to extend, and bushy.go's DP works over join
// orders, not over competing path variants. This mirrors the shape of the
// existing NLI and Memoize rewrites.
//
// TWO PROPERTIES ARE LOAD-BEARING, both discovered during the pre-implementation
// survey rather than designed in:
//
//  1. It must run AFTER the plan-cache lookup, per statement. plancache.go is
//     process-wide and cross-session, keyed on namespace-oid + normalised SQL
//     only — no session, no GUC fingerprint. A plan built under
//     max_parallel_workers_per_gather = 4 and cached would be reused by a
//     session that set it to 0, making `SET ... = 0` silently ineffective.
//     Caching serial plans and wrapping per statement is the only resolution
//     that needs no cache-key change.
//
//  2. It must be NON-MUTATING. The cached node is shared by every session that
//     runs the same SQL, concurrently. Editing any node in place would be a
//     data race that `make race-gate` would catch only under load. So the pass
//     returns a NEW root wrapping shared children, and never writes through a
//     plan pointer.

import (

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Parallelism answers to PG's per-session switch alone:
// `max_parallel_workers_per_gather = 0` (ParallelSettings.MaxWorkersPerGather
// here, PlannerSettings.MaxParallelWorkersPerGather in the search). The
// process-wide GOOPG_PARALLEL=off kill switch (parallelOn, SetParallelEnabled)
// duplicated it and was retired at M0147-0045.

// ParallelSettings carries the per-session GUCs the post-pass needs. They are
// passed explicitly rather than read from a global because
// max_parallel_workers_per_gather is per-session, and the existing GUC→planner
// bridge is a process-global atomic — adequate for a boolean kill switch,
// wrong for a per-session integer.
type ParallelSettings struct {
	// MaxWorkersPerGather is `max_parallel_workers_per_gather`. Zero disables.
	MaxWorkersPerGather int
	// MinTableScanBlocks is `min_parallel_table_scan_size`, in blocks.
	MinTableScanBlocks int64
	// DebugParallelQuery is `debug_parallel_query` ("off"/"on"/"regress"),
	// upstream's lever for forcing parallel plans in testing. When "on" or
	// "regress", the size gate is bypassed — but the SAFETY refusals are not.
	DebugParallelQuery string
	// IsSerializable suppresses parallelism under SERIALIZABLE.
	IsSerializable bool
	// LeaderParticipates is `parallel_leader_participation`. It reaches the
	// planner because the split cost model needs the parallel divisor, which
	// counts the leader as a worker while its contribution is positive
	// (chapter 11 §1.3). Zero value false is safe: it understates the divisor,
	// which understates the split's benefit.
	LeaderParticipates bool
	// DisableGatherMerge is `enable_gathermerge = off` (B-17c): PG's
	// cost_gather_merge flag (costsize.c:485). With no GatherMerge path in the
	// search (P5-04 open) there is no disabled_nodes count to carry, so the
	// post-pass gates the P7 arm instead: off falls back to the pre-P7 shape
	// (Gather below the Sort). Plain Gather is unaffected — upstream's
	// cost_gather has no flag either. Convert to counting when P5-04 lands
	// real Gather/GatherMerge paths.
	//
	// Opt-out on purpose: the zero value keeps the merge arm, so every
	// struct-literal constructor (production dispatch, executor tests) behaves
	// as before without setting anything; only an explicit off disables it.
	DisableGatherMerge bool
	// BlocksForTable returns a relation's size in blocks. Optional: when nil
	// the size gate falls back to the row estimate, which is an approximation
	// and is recorded as such.
	BlocksForTable func(*catalog.Table) (int64, bool)
	// BlocksForIndex returns an index's size in blocks, resolved where the
	// session's catalog places it (M0146-0178). Optional: nil falls back to
	// the default-database lookup, catalog.IndexRealPages.
	BlocksForIndex func(*catalog.Index) (int64, bool)
}

// MaybeAddGather returns root wrapped in a Gather when the plan is eligible,
// or root unchanged.
//
// It never mutates root or anything below it.
func MaybeAddGather(root Node, s ParallelSettings) Node {
	out := maybeAddGatherInner(root, s, false)
	if out != root { // a new top has the statement's permissions too
		if perms := findPermissions(root); perms != nil {
			if h, ok := out.(permissionHolder); ok {
				h.setRelPermissions(perms.relPermissions(), perms.schemaRefs())
			}
		}
	}
	return out
}

// maybeAddGatherInner is MaybeAddGather with the sublink-nesting rule
// threaded through: ancGathered reports a Gather above the current
// tree (placed by this pass or pre-existing), in which case nested
// sublinks stay serial (subquery_parallel.go: the nesting rule).
func maybeAddGatherInner(root Node, s ParallelSettings, ancGathered bool) Node {
	if root == nil {
		return root
	}
	// C-19d COEXISTENCE RULE — the path model wins.
	//
	// The search can now produce a `PathGather` / `PathGatherMerge` priced by
	// cost_gather / cost_gather_merge (gatherpaths.go), so a plan reaching
	// this pass may ALREADY carry a Gather that add_path chose. Re-deciding
	// that with a size rule is precisely the defect Phase 5 removes, so the
	// post-pass stands down: the costed placement is kept as it is.
	//
	// This is not tidiness, it is a correctness stop. `terminatesPartial`
	// lists *Gather / *GatherMerge, and `findPartialSubtree` DESCENDS through
	// a terminating single-child node — so without this rule the post-pass
	// would nest a second Gather BELOW the path model's one: N workers each
	// launching N workers, and `gatherOp.prebuildHashJoins`'s "a Gather never
	// appears inside another Gather's partial subtree" comment silently
	// falsified.
	//
	// EXPLAIN carries the real plan in Child. Descend so `EXPLAIN <query>`
	// renders the SAME plan the query would execute — otherwise EXPLAIN would
	// systematically under-report parallelism, which is worse than useless: it
	// is the tool people use to check whether parallelism happened.
	//
	// The unwrap runs FIRST (it used to run after the stand-down): every test
	// below is about the real plan, and an *Explain root has no
	// `parallelChildren` arm, so asking any of them about the wrapper answers
	// about nothing.
	if ex, ok := root.(*Explain); ok {
		inner := maybeAddGatherInner(ex.Child, s, ancGathered)
		if inner == ex.Child {
			return root
		}
		c := *ex
		c.Child = inner
		return &c
	}

	// ── PERMISSION, and the post-cache ENFORCEMENT that goes with it ────────
	//
	// C-19g's remainder made the planner able to choose a Gather BEFORE the
	// plan-cache lookup, so a plan arriving here may already carry one that
	// THIS session may not run. The session GUCs that decide it are now part
	// of `plannerCacheFingerprint`, so a cached plan cannot cross that
	// boundary; the two facts that are NOT session GUCs — the transaction's
	// isolation level and the statement's own shape — cannot be fingerprinted
	// at all, and are enforced here by REMOVING the parallelism rather than by
	// declining to add it. `StripGather` is exact, not approximate: a Gather is
	// semantically transparent and a split aggregate folds back to the simple
	// one it was split from.
	if s.MaxWorkersPerGather <= 0 {
		return StripGather(root)
	}
	if s.IsSerializable {
		// SSI predicate-lock acquisition is a genuine write on the scan read
		// path, funnelling through one mutex. PG itself only allowed parallel
		// query under SERIALIZABLE from v12, and it was not cheap.
		return StripGather(root)
	}
	if h, ok := root.(permissionHolder); ok && h.isSerial() || !statementIsParallelSafe(root) {
		return StripGather(root)
	}

	// C-19d COEXISTENCE RULE — the path model wins. The costed placement is
	// kept as it is; re-deciding it with a size rule is precisely the defect
	// Phase 5 removes.
	//
	// This is not tidiness, it is a correctness stop. `terminatesPartial`
	// lists *Gather / *GatherMerge, and `findPartialSubtree` DESCENDS through
	// a terminating single-child node — so without this rule the post-pass
	// would nest a second Gather BELOW the path model's one: N workers each
	// launching N workers, and `gatherOp.prebuildHashJoins`'s "a Gather never
	// appears inside another Gather's partial subtree" comment silently
	// falsified. It is the check C-19h deletes together with the pass.
	if subtreeHasGather(root) {
		return root
	}

	// Find the deepest point at which the subtree below is partial-capable.
	tgt, ok := findPartialSubtree(root, s)
	// M0146-0005dh: a parallel-restricted expression — a correlated SubPlan
	// (outer PARAM_EXECs, `parallel_safe` false), a non-parallel-safe
	// function — may not run in the workers either: PG gives the rel or
	// joinrel carrying it no partial path (set_rel_consider_parallel /
	// build_join_rel's consider_parallel). TPC-DS Q41's `(SubPlan 1) > 0`
	// on `item i1` ran in a Parallel Seq Scan. And
	// "CTE tuplestores aren't shared among parallel workers,
	// so we force all CTE scans to happen in the leader"
	// (set_rel_consider_parallel, allpaths.c RTE_CTE). A CTE scan inside the
	// partial subtree — TPC-DS Q2's hash build sides under a Gather Merge —
	// would run once per worker; the statement stays serial at this level
	// (the CTE bodies and sublinks still get their own verdicts below).
	if ok && (partialSubtreeScansCTE(tgt.node) || !partialSubtreeExprsParallelSafe(tgt.node, nil)) {
		ok = false
	}
	// M0146-0186: the path model already decided this subtree. A plain
	// target whose spine reaches a node the join search committed was costed
	// there: generate_gather_paths offered the Gather over the rel's partial
	// path and add_path compared it with the serial winner, so a serial
	// subtree here is a Gather that LOST. Adding one by the size rule
	// overrides that verdict — TPC-DS SF0.25's one-relation `date_dim` scan
	// printed `Gather (cost=0.00..2503.07)` over a Parallel Seq Scan the search
	// had priced at 1000..3061 against a 2500.73 serial scan, where PG keeps the
	// Seq Scan. The split-aggregate and Gather Merge targets are their own
	// tournaments and keep their arms, and debug_parallel_query forces past
	// the cost verdict as PG's does (standard_planner adds its Gather
	// regardless of cost).
	forcedParallel := s.DebugParallelQuery == "on" || s.DebugParallelQuery == "regress"
	if ok && !forcedParallel && !tgt.splitAgg && tgt.mergeKeys == nil && spineReachesCostedSearch(tgt.node) {
		ok = false
	}
	// The same for a split aggregate whose input had partial paths: the costs were
	// compared in addPartialAggSplitPath.
	if agg, isAgg := tgt.node.(*Aggregate); ok && !forcedParallel && tgt.splitAgg && isAgg {
		if rel := searchedJoinInputRelOf(agg.Child); rel != nil && len(rel.PartialPathlist) > 0 {
			ok = false
		}
	}
	if !ok {
		// R33 (K44): no top-level target — sublinks still get their
		// own verdicts (Q9's top is a 1-row scan; its 15 InitPlans
		// are the whole question).
		return graftTop(root, s, ancGathered)
	}

	// M0146-0034: a plain Gather interleaves worker streams, so over an
	// index scan whose order the plan above relies on (the serial plan
	// dropped its Sort because the index already delivers the ORDER BY) it
	// returned rows in scheduling order — `ORDER BY d_date_sk LIMIT 1` gave a
	// different row on half the runs. PG never claims pathkeys for a Gather
	// and orders such a partial path with Gather Merge
	// (generate_useful_gather_paths); merging on the index key columns keeps
	// exactly the serial plan's order. When the keys cannot be stated over
	// the target's output, or Gather Merge is disabled, the plan stays
	// serial: a wrong plain Gather is never the fallback.
	if tgt.mergeKeys == nil && !tgt.splitAgg && indexOrderReliedOn(root, tgt.node) {
		keys, ok := indexOrderKeys(tgt.node)
		if !ok || s.DisableGatherMerge {
			return graftTop(root, s, ancGathered)
		}
		tgt.orderKeys = keys
	}

	// Worker count comes from the scan, so a wrapper target (Sort, Aggregate)
	// is sized by what it reads rather than by itself.
	sized := tgt.node
	switch {
	case tgt.mergeKeys != nil:
		sized = tgt.node.(*Sort).Child
	case tgt.splitAgg:
		sized = tgt.node.(*Aggregate).Child
	}
	workers := computeParallelWorkers(sized, s)
	if workers <= 0 {
		return graftTop(root, s, ancGathered)
	}

	return rebuildWithGather(root, tgt, workers, s.LeaderParticipates)
}

// spineReachesCostedSearch reports whether walking n down its single-child
// spine (parallelChildren) reaches a node the join search committed whose
// searched rel holds costed paths. A one-relation problem commits the scan
// itself; a join problem commits its join.
func spineReachesCostedSearch(n Node) bool {
	for depth := 0; n != nil && depth < 64; depth++ {
		if sr, ok := n.(searchRootNode); ok && sr.isFromJoinSearch() {
			rel := sr.searchedRel()
			return rel != nil && len(rel.Pathlist) > 0
		}
		kids := parallelChildren(n)
		if len(kids) != 1 {
			return false
		}
		n = kids[0]
	}
	return false
}

// indexOrderReliedOn reports whether target is driven by an index scan whose
// output order something above depends on. Walking root down to target: a
// Sort re-establishes order and a hashed Aggregate or set operation discards
// it, so either one ends the question with "no". Otherwise the order is
// relied on when a node on the way consumes it — a sorted (Group) Aggregate,
// a WindowAgg, DISTINCT ON — or when the scan delivers the statement's ORDER
// BY (OrderRelied, set by markIndexOrderRelied at plan time: an index that
// satisfies the ORDER BY leaves no Sort node to show for it). A Limit alone
// does not: without an ORDER BY it may return any rows.
func indexOrderReliedOn(root, target Node) bool {
	relied := false
	switch ds := drivingScan(target).(type) {
	case *IndexScan:
		relied = ds.OrderRelied
	case *IndexOnlyScan:
		relied = ds.OrderRelied
	default:
		return false
	}
	cur := root
	for cur != target {
		switch x := cur.(type) {
		case *Sort, *SetOp, *RecursiveUnion:
			return false
		case *Aggregate:
			if x.Strategy == AggStrategyHashed {
				return false
			}
			relied = true
		case *WindowAgg, *DistinctOn:
			relied = true
		}
		kids := parallelChildren(cur)
		if len(kids) != 1 {
			return false
		}
		cur = kids[0]
	}
	return relied
}

// markIndexOrderRelied flags the index scan that delivers stmt's top-level
// ORDER BY (M0146-0034). The search dropped the Sort because the index path's
// pathkeys already satisfied the query's, so nothing else in the plan records
// that the scan's order is load-bearing; the parallel post-pass, which runs
// on the finished (and possibly cached) plan without the statement, reads
// the flag to merge rather than interleave. The walk follows the post-pass's
// own descent (parallelChildren / drivingScan) through order-preserving
// nodes; a Sort, hashed Aggregate or set operation on the way means the
// ORDER BY is not the index's to keep.
func markIndexOrderRelied(root Node, stmt parser.Stmt) {
	if !stmtOrdersOutput(stmt) {
		return
	}
	cur := root
	if ex, ok := cur.(*Explain); ok {
		cur = ex.Child
	}
	for cur != nil {
		switch x := cur.(type) {
		case *Sort, *SetOp, *RecursiveUnion, *Gather, *GatherMerge:
			return
		case *Aggregate:
			if x.Strategy == AggStrategyHashed {
				return
			}
		}
		kids := parallelChildren(cur)
		if len(kids) != 1 {
			break
		}
		cur = kids[0]
	}
	switch ds := drivingScan(cur).(type) {
	case *IndexScan:
		ds.OrderRelied = true
	case *IndexOnlyScan:
		ds.OrderRelied = true
	}
}

// stmtOrdersOutput reports whether stmt's top-level query carries an ORDER
// BY (EXPLAIN answers for the statement it wraps).
func stmtOrdersOutput(stmt parser.Stmt) bool {
	switch x := stmt.(type) {
	case *parser.ExplainStmt:
		return stmtOrdersOutput(x.Inner)
	case *parser.SelectStmt:
		return x != nil && len(x.OrderBy) > 0
	}
	return false
}

// indexOrderKeys states the driving index scan's order as merge keys over
// n's output: one key per index key column, with the column's declared
// direction and NULLS placement (ok=false when a key column is an
// expression or not visible in n's output).
func indexOrderKeys(n Node) ([]SortKey, bool) {
	var idx *catalog.Index
	ds := drivingScan(n)
	switch x := ds.(type) {
	case *IndexScan:
		idx = x.Index
	case *IndexOnlyScan:
		idx = x.Index
	}
	if idx == nil || len(idx.Columns) == 0 {
		return nil, false
	}
	scanOut := ds.Output()
	out := n.Output()
	keys := make([]SortKey, 0, len(idx.Columns))
	for i, col := range idx.Columns {
		if i < len(idx.ColExprs) && idx.ColExprs[i] != nil {
			return nil, false
		}
		src := int16(-1)
		for _, c := range scanOut {
			if c.Name == col {
				src = c.SourceTableIdx
				break
			}
		}
		if src < 0 {
			return nil, false
		}
		pos := -1
		for j, c := range out {
			if c.Name == col && c.SourceTableIdx == src {
				pos = j
				break
			}
		}
		if pos < 0 {
			return nil, false
		}
		desc := i < len(idx.ColDescending) && idx.ColDescending[i]
		nullsFirst := desc
		if i < len(idx.ColNullsFirst) {
			nullsFirst = idx.ColNullsFirst[i]
		}
		keys = append(keys, SortKey{
			Expr: &ColumnRef{Index: pos, Name: out[pos].Name, Type: out[pos].Type, SourceTableIdx: out[pos].SourceTableIdx},
			Desc: desc, NullsFirst: nullsFirst,
		})
	}
	return keys, true
}

// subtreeHasGather reports whether the tree already carries a Gather or a
// Gather Merge anywhere — the C-19d coexistence test.
//
// The walk is `parallelChildren`'s, the same one `findPartialSubtree` descends,
// so "already gathered" is judged over exactly the nodes the post-pass would
// have considered placing a Gather among. A node `parallelChildren` does not
// model reads as having no children, which for THIS question fails toward
// "no Gather found" — i.e. toward the post-pass acting. That is the safe
// direction only because the path model cannot put a Gather under an
// unmodelled node in the first place: `createGatherPlan` panics unless
// `drivingScan` reaches the subtree's scan through this same walk.
func subtreeHasGather(n Node) bool {
	switch n.(type) {
	case nil:
		return false
	case *Gather, *GatherMerge:
		return true
	}
	for _, c := range parallelChildren(n) {
		if subtreeHasGather(c) {
			return true
		}
	}
	return false
}

// partialTarget is where the Gather goes and what kind it must be.
type partialTarget struct {
	node Node
	// mergeKeys non-nil ⇒ the target is a Sort the workers run themselves, so
	// the leader must MERGE the streams rather than concatenate them.
	mergeKeys []SortKey
	// splitAgg ⇒ the target is an Aggregate to split into Partial (in the
	// workers) and Finalize (in the leader).
	splitAgg bool
	// orderKeys non-nil ⇒ the target is driven by an index scan whose ORDER
	// reaches an order-dependent ancestor (an ORDER BY the index satisfied,
	// a Limit, a sorted aggregate): the leader must merge the workers'
	// index-ordered streams on these keys (M0146-0034).
	orderKeys []SortKey
}

// statementIsParallelSafe applies the whole-plan refusals. Each is a case
// where the substrate cannot currently guarantee correctness — not a case
// where the shape is uninteresting.
func statementIsParallelSafe(n Node) bool {
	switch n.(type) {
	case *Insert, *Update, *Delete, *Merge, *CTEDMLPrefix:
		// Workers must never assign an XID, mutate the subxact stack, touch
		// the catalog, or release locks — and lockmgr release is destructive
		// for the whole transaction (holders are a bitmask, not a refcount).
		return false
	case *DDL, *Transaction:
		return false
	}
	return !subtreeHasUnsafeNode(n)
}

// subtreeHasUnsafeNode walks for shapes a worker cannot execute.
func subtreeHasUnsafeNode(n Node) bool {
	unsafe := false
	var walk func(Node)
	walk = func(cur Node) {
		if cur == nil || unsafe {
			return
		}
		switch x := cur.(type) {
		case *LockRows:
			// SELECT ... FOR UPDATE/SHARE. Not DML, but it stamps xmax and
			// needs LockMgr, and workers may not release locks. PG likewise
			// disables parallelism outright for plans carrying row marks.
			unsafe = true
			return
		case *ForeignScan:
			// Without IsForeignScanParallelSafe a wrapper's scan stays in the
			// leader: a connection cannot be shared.
			unsafe = true
			return
		case *SeqScan:
			if tableIsUnsafeForParallel(x.Table) {
				unsafe = true
				return
			}
		case *IndexScan:
			if tableIsUnsafeForParallel(x.Table) {
				unsafe = true
				return
			}
		case *IndexOnlyScan:
			if tableIsUnsafeForParallel(x.Table) {
				unsafe = true
				return
			}
		case *BitmapHeapScan:
			if tableIsUnsafeForParallel(x.Table) {
				unsafe = true
				return
			}
		case *TidScan:
			if tableIsUnsafeForParallel(x.Table) {
				unsafe = true
				return
			}
		}
		for _, c := range parallelChildren(cur) {
			walk(c)
		}
	}
	walk(n)
	return unsafe
}

// tableIsUnsafeForParallel refuses relations a worker cannot read.
func tableIsUnsafeForParallel(t *catalog.Table) bool {
	if t == nil {
		return true
	}
	if t.Temp {
		// PG marks temp access parallel-restricted. goopg's shared address
		// space might well make it safe — temporary names are resolved by the
		// session's catalog handle — but "might well be safe" is not an
		// argument, and no analysis establishes one. Refused pending that.
		return true
	}
	if t.Virtual {
		// Virtual catalog relations are backed by the Pg*Rows callbacks,
		// which NewWorkerContext deliberately nils so a stray call panics at
		// the call site. A Gather over pg_class would die there — that is the
		// backstop working, but the planner must not build the plan.
		return true
	}
	return false
}

// findPartialSubtree returns the node whose subtree may run in workers.
//
// The rule: push the Gather as low as possible while keeping the partial
// subtree as large as possible — i.e. immediately below the lowest node that
// terminates partial-ness. PG reaches the same placement by costing partial
// paths; here it is by construction.
func findPartialSubtree(root Node, s ParallelSettings) (partialTarget, bool) {
	cur := root
	for {
		// P9: an Aggregate over a partial-capable subtree splits rather than
		// terminating. Each worker aggregates its own share and publishes
		// per-group transition states; the leader combines them. PG's
		//
		//   Finalize HashAggregate -> Gather -> Partial HashAggregate -> Parallel Seq Scan
		//
		// This is the placement that matters most on TPC-H. Without it Q1
		// funnels ~5.9 M rows through the Gather into ONE leader-side
		// aggregate to produce four groups, and measurement shows that serial
		// tail pinning the query at ~7.1 s no matter how many workers run.
		if agg, isAgg := cur.(*Aggregate); isAgg && aggregateSplitIsSafe(agg) && aggregateExprsParallelSafe(agg, nil) &&
			drivingScan(agg.Child) != nil && !subtreeHasParallelRestrictedQual(agg.Child) {
			// The gate has to run HERE, not after the walk. Refusing must let
			// the loop fall through terminatesPartial(*Aggregate) and place
			// the Gather BELOW the aggregate — and that fallback is precisely
			// the "without the split" alternative the cost model costs
			// against.
			//
			// That is also why the settings are threaded in: the model needs
			// the parallel divisor, and MaybeAddGather does not compute the
			// worker count until after this walk has chosen a target. There is
			// no circularity — the sizing input (agg.Child) is in scope right
			// here — so the resolution is simply to size it now.
			//
			// C-19g (P5-07): the verdict is now a two-candidate PATH
			// tournament — Finalize->Gather->Partial against
			// Agg->Gather->input — priced by `costAgg` + `cost_gather` and
			// adjudicated by `addPath`/`setCheapest`
			// (partialaggpaths.go). `GOOPG_PARTIAL_AGG_PATHS=off`, the
			// default until the measurement in
			// docs/design/planner-c19g-partial-agg/DESIGN.md §6 says
			// otherwise, delegates to the retired size rule unchanged.
			// The construction site below is unchanged and is still the
			// ONLY one, which is what makes double-splitting structurally
			// impossible.
			if partialAggSplitPays(agg, computeParallelWorkers(agg.Child, s), s.LeaderParticipates) {
				return partialTarget{node: agg, splitAgg: true}, true
			}
		}
		// P7: a Sort directly over a partial-capable subtree does not have to
		// terminate partial-ness. Each worker sorts its own partition and the
		// leader merges the ordered streams — PG's
		//
		//   Gather Merge -> Sort -> Parallel Seq Scan
		//
		// which moves the sort, the expensive part, off the leader entirely.
		// This is reported to the caller rather than decided here because it
		// changes which Gather variant gets built, and building a plain Gather
		// over per-worker Sorts would silently return unordered rows.
		//
		// goopg's Sort carries no top-N limit, so there is no per-worker
		// truncation to reason about: every worker emits its whole partition.
		//
		// C-19e (P5-05): the verdict is now a two-candidate PATH tournament —
		// `Gather Merge -> Sort -> partial` against `Sort -> Gather -> partial`
		// — priced by `costSortRun` + `cost_gather` / `cost_gather_merge` and
		// adjudicated by `addPath` / `setCheapest` (partialsortpaths.go).
		// M0147-0020 promoted it (it shipped behind `GOOPG_PARTIAL_SORT_PATHS`,
		// default off); the retired type switch answers only when no
		// tournament can be run. The worker count is
		// sized from `srt.Child` for the same reason the aggregate arm sizes
		// from `agg.Child`: the divisor that PRICES the candidates must be the
		// one the built plan RUNS at, and `MaybeAddGather` does not compute it
		// until after this walk has chosen a target.
		if srt, isSort := cur.(*Sort); isSort && len(srt.Keys) > 0 &&
			!s.DisableGatherMerge &&
			drivingScan(srt.Child) != nil && movedTargetsSafe(srt.Child) &&
			partialSortRootPays(unplacedSort(srt), computeParallelWorkers(srt.Child, s), s.LeaderParticipates) {
			return partialTarget{node: srt, mergeKeys: srt.Keys}, true
		}
		if terminatesPartial(cur) {
			kids := parallelChildren(cur)
			if len(kids) != 1 {
				return partialTarget{}, false
			}
			cur = kids[0]
			continue
		}
		// cur is partial-capable if it bottoms out in an eligible seq scan —
		// but not THROUGH a Sort. A Sort on the driving spine means
		// per-worker sorts, and parking a concatenating Gather above them
		// returns unordered rows (TestNoPlainGatherOverWorkerSort). The
		// walk descends to the Sort itself instead, so P7 places a
		// GatherMerge over it. Sorts OFF the spine — a join build side,
		// replicated whole per worker — are unaffected, as before.
		if p, ok := cur.(*Project); ok && !movedTargetsSafe(p) {
			// The projection stays in the leader, above the Gather.
			cur = p.Child
			continue
		}
		if drivingScan(cur) != nil && !drivingScanCrossesSort(cur) {
			return partialTarget{node: cur}, true
		}
		// M0146-0005dh: a parallel-restricted Filter directly over a base
		// scan is that relation's baserestrictinfo, so the relation gets no
		// partial path at all (set_rel_consider_parallel) — PG scans it
		// serially rather than gathering the bare scan under the qual.
		if f, ok := cur.(*Filter); ok && isBaseScanNode(f.Child) && !isParallelSafeExpr(f.Predicate, nil) {
			return partialTarget{}, false
		}
		kids := parallelChildren(cur)
		if len(kids) != 1 {
			return partialTarget{}, false
		}
		cur = kids[0]
	}
}

// sortPartialRootPays reports whether moving the sort into the workers — P7's
// `Gather Merge -> Sort -> <partial>` — is worth it for this subtree.
//
// It answers NO when the driving scan is an index-only scan, and that is a
// MEASURED restriction, not a preference (M0134-0189). Taking the Sort as the
// partial root gives every worker its own Sort and the leader a k-way merge on
// top: the total comparison work is unchanged, a merge stage is added, and the
// scan saving has to pay for both. For a parallel SEQ scan it does — that is
// why the arm exists. For a parallel index-only scan it does not, because the
// IOS is already the cheap half of these plans: a CPU profile of TPC-H q16
// under this shape puts 34% in `sortOp.lessRows` / `sortTailWithCTIDs` and the
// scan nowhere in the top nodes, and enabling it measured q16 1.5s -> 2.3s and
// q13 4.2s -> 6.8s.
//
// Declining here does not make the subtree serial. The walk falls through to
// `terminatesPartial(*Sort)` and descends, so the Gather lands BELOW the sort
// instead: `Sort -> Gather -> <joins> -> Parallel Index Only Scan`, which
// parallelises the scan and the joins while leaving exactly one sort, in the
// leader, where the serial plan already had it.
//
// The honest shape of this rule is "per-worker sort must be cheaper than the
// merge it forces", which needs a cost model goopg's parallel post-pass does
// not have — it is a size rule (`computeParallelWorkers`), not a cost
// comparison. Until that exists this states the one case measurement has
// actually settled, and states it where the decision is made rather than by
// disabling the scan type outright.
//
// C-19c: a plain `*IndexScan` driving scan declines for the same reason.
//
// C-19e (P5-05) is the item that gives the post-pass the cost model this
// comment says it lacks: `partialSortRootPays` (partialsortpaths.go) prices
// both candidates with `costSortRun` + `cost_gather` / `cost_gather_merge` and
// lets `addPath` adjudicate. Since M0147-0020 promoted that tournament, this
// function answers only when no tournament can be run (no worker budget, or no
// usable input estimate); until then it was the production verdict.
//
// It used to decline for a SECOND, harder reason as well — the Gather Merge
// operator attached only the seq-scan block allocator to its workers, not the
// index leaf-claim set, so a per-worker Sort over an index scan under Gather
// Merge would have returned every row once per worker. **That reason is no
// longer true**: E-10 (`a22d995c8`) gave both gather operators a shared
// `parallelClaimSet` covering all three claim kinds, with an anti-drift test.
// The correctness hazard is gone; only the measured cost argument above
// remains, and it is what still carries this decline (q16 1.5 -> 2.3 s,
// q13 4.2 -> 6.8 s) in the fallback case.
func sortPartialRootPays(srt *Sort) bool {
	switch drivingScan(srt.Child).(type) {
	case *IndexOnlyScan, *IndexScan:
		return false
	}
	return true
}

// terminatesPartial reports whether a Gather must sit at or below this node.
func terminatesPartial(n Node) bool {
	switch n.(type) {
	case *Limit, *Distinct, *DistinctOn, *WindowAgg, *SetOp,
		*RecursiveUnion, *WorkTableScan, *Memoize, *NestedLoopIndexJoin,
		*Aggregate, *Sort, *Gather, *GatherMerge:
		// Aggregate reaches here only when the split was REFUSED — either the
		// node is not decomposable (aggregateSplitIsSafe) or the cost model
		// declined (partialAggSplitPays). Terminating is then correct
		// and is the fallback the model costs against: the Gather goes below
		// the aggregate, which is the pre-P9 shape.
		//
		// Sort remains listed because it terminates in the GENERAL case — a
		// Sort over something that is not a plain partial scan. The one shape
		// it does not terminate, Sort directly over a partial-capable subtree,
		// is taken by findPartialSubtree before this check runs.
		return true
	}
	return false
}

// stampParallelScan is drivingScan's copy-on-write sibling: it performs the
// EXACT SAME traversal decision (Filter/Project pass-through, Join probe-side
// only under hashJoinIsPartialCapable, outer-side only under
// mergeJoinIsPartialCapable / nestedLoopJoinIsPartialCapable /
// lateralProbeJoinIsPartialCapable, terminating on
// *SeqScan/*BitmapHeapScan)
// but instead of merely locating the driving scan, it returns a NEW tree with
// Parallel: true stamped on a COPY of that scan. This mirrors PostgreSQL's
// parallel_aware, which is set per-PATH-CHOICE at path-construction time
// (create_seqscan_path, pathnode.c:996; create_bitmap_heap_path,
// pathnode.c:1115) — not inferred later by walking under a Gather (a
// render-time "am I under a Gather" walk would mislabel a future single-copy
// Gather over a non-partial subtree; see docs/design's Q3 discussion).
//
// SIBLING WARNING: this traversal must stay identical to drivingScan's. If
// the two ever diverge, a scan gets labelled "Parallel " that workers never
// actually read, or vice versa — drivingScan decides ELIGIBILITY,
// stampParallelScan decides the render-time LABEL for that same decision.
//
// Respects this file's non-mutating discipline (file-level comment above):
// every node on the path down to the terminal scan is shallow-copied
// (mirroring replaceSingleChild, below), and if no eligible scan is reached,
// n is returned UNCHANGED (identical pointer) — no copies leaked.
func stampParallelScan(n Node) Node {
	switch x := n.(type) {
	case *SeqScan:
		c := *x
		c.Parallel = true
		return &c
	case *BitmapHeapScan:
		c := *x
		c.Parallel = true
		return &c
	case *IndexOnlyScan:
		c := *x
		c.Parallel = true
		return &c
	case *IndexScan:
		// C-19c. The SAME predicate drivingScan admits on, so the two
		// functions cannot disagree about a plain index scan: a node
		// drivingScan refused is returned unchanged here too.
		if !plainIndexScanIsPartialCapable(x) {
			return n
		}
		c := *x
		c.Parallel = true
		return &c
	case *Filter:
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *Project:
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *SubqueryScan:
		// M0146-0005w: mirror of the drivingScan arm — the label is a
		// pass-through, so the stamp reaches the subplan's own scan the
		// same way it did when the leaf sat unwrapped.
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *Materialize:
		// M0146-0010: transparent wrapper — the stamp reaches through
		// the buffer exactly as the drivingScan arm sees through it.
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *Sort:
		// R56: mirror of the drivingScan arm — stamp through to the driving
		// scan so an Agg→Sort→scan split labels the scan it actually runs
		// on. Copy-on-write: the post-pass runs on a plan the process-wide
		// cache may be handing to other sessions right now
		// (rebuildWithGather's comment). Required, not cosmetic:
		// `gatherChildPlan` stamps the built child and refuses a subtree
		// with no driving scan, so without this arm the R56 GatherMerge
		// upper arm could never build.
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *IncrementalSort:
		// M0146-0214: the Sort arm's twin — generate_useful_gather_paths
		// files a Gather Merge over a per-worker Incremental Sort.
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *Aggregate:
		// M0146-0025: mirror of the drivingScan arm — descend only the
		// producer-marked per-worker dedup; anything else is returned
		// unstamped, the fail-closed direction both siblings agree on.
		// Required, not cosmetic: the partial Group's node sits directly
		// under the Gather Merge, so without this arm `gatherChildPlan`
		// refuses the whole shape as having no driving scan.
		if !x.PartialGroup {
			return n
		}
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *DistinctOn:
		// M0146-0027 slice 2: the partial-DISTINCT counterpart of the
		// PartialGroup arm above — descend only the producer-marked
		// per-worker Unique; an unmarked one stays a wall.
		if !x.PartialUnique {
			return n
		}
		child := stampParallelScan(x.Child)
		if child == x.Child {
			return x
		}
		c := *x
		c.Child = child
		return &c
	case *Join:
		// P8 (drivingScan): a hash join is partial through its PROBE side
		// only. Mirrored here so the same side gets labelled.
		//
		// E-20 Cut 3: a merge join is partial through its OUTER (left)
		// side only — each worker merge-joins its outer partition against
		// the whole inner, which it sorts and reads itself. Same
		// side-descends-side agreement as the hash arm: the path walk
		// (`partialPathDrivingKind` Children[0]), this label walk, and the
		// executor walk (`attachParallelScan` JoinAlgoMerge) all descend
		// the left.
		if !hashJoinIsPartialCapable(x) && !mergeJoinIsPartialCapable(x) && !nestedLoopJoinIsPartialCapable(x) && !lateralProbeJoinIsPartialCapable(x) {
			return n
		}
		// R94: an ordinary nested loop is partial through its OUTER (left)
		// side only, named literally — never via joinProbeSideIsLeft, which
		// answers from BuildLeft, a field a nested loop leaves false by
		// construction (the seq-arm trap documented on attachParallelScan).
		// R95: the lateral probe shape shares the literal-left rule — the
		// probe re-opens per worker-local outer row and takes no claim.
		if nestedLoopJoinIsPartialCapable(x) || lateralProbeJoinIsPartialCapable(x) {
			left := stampParallelScan(x.Left)
			if left == x.Left {
				return x
			}
			c := *x
			c.Left = left
			return &c
		}
		// The probe side is partial. M0146-0002: a Parallel Hash join's
		// build side is partial too (each participant builds its claimed
		// share), so it is labelled as well — the same side the executor's
		// attachParallelHashBuildSides wires to the join's own claim set.
		probeLeft := joinProbeSideIsLeft(x)
		left, right := x.Left, x.Right
		if probeLeft || (x.ParallelHash && x.Algo == JoinAlgoHash) {
			left = stampParallelScan(x.Left)
		}
		if !probeLeft || (x.ParallelHash && x.Algo == JoinAlgoHash) {
			right = stampParallelScan(x.Right)
		}
		if left == x.Left && right == x.Right {
			return x
		}
		c := *x
		c.Left, c.Right = left, right
		return &c
	case *NestedLoopIndexJoin:
		// M0142-0005a: mirror of the drivingScan arm — partial through the
		// OUTER side only; the inner probe takes no stamp (it re-opens per
		// worker-local outer row and is not a partitioned scan).
		if !NestedLoopIndexJoinIsPartialCapable(x) {
			return n
		}
		outer := stampParallelScan(x.Outer)
		if outer == x.Outer {
			return x
		}
		c := *x
		c.Outer = outer
		return &c
	case *SetOp:
		// M0140-0006c: mirror of the drivingScan *SetOp arm — BOTH branches
		// are stamped, not just one side, since a partial SetOp streams
		// both.
		//
		// M0140-0006c-3: a branch stamped claimed-whole
		// (x.LeftNonPartial/x.RightNonPartial) is NOT descended — its
		// driving scan is drained serially by the one participant that
		// CAS-wins the branch claim, so stamping it would mark a scan no
		// claim set will ever serve (and mislabel it "Parallel" in
		// EXPLAIN, where PG shows the non-partial branch's ordinary serial
		// subtree).
		// M0145-0008s: guard-for-guard with drivingScan — a non-streaming
		// SetOp is never a partial driver, so nothing below it is stamped.
		if !setOpStreams(x) {
			return n
		}
		left, right := x.Left, x.Right
		if !x.LeftNonPartial {
			left = stampParallelScan(x.Left)
		}
		if !x.RightNonPartial {
			right = stampParallelScan(x.Right)
		}
		if left == x.Left && right == x.Right {
			return x
		}
		c := *x
		c.Left, c.Right = left, right
		return &c
	}
	return n
}

// drivingScan finds the scan node a subtree ultimately reads from, or nil
// when the subtree is not driven by a single scannable relation.
//
// S5.6: extended from SeqScan-only to also recognize BitmapHeapScan, so that
// a parallel bitmap path satisfies the same partial-subtree walk.
func drivingScan(n Node) Node {
	// P0-E27: the top of a subquery with ORDER BY / LIMIT / OFFSET; PG gives
	// it no partial paths, so nothing above it is split across workers.
	if partialWallAt(n) {
		return nil
	}
	switch x := n.(type) {
	case *SeqScan:
		return x
	case *BitmapHeapScan:
		return x
	case *IndexOnlyScan:
		// M0134-0189. An index-only scan is partial the same way a seq scan
		// is: workers split the relation, here by index LEAF BLOCK rather
		// than heap block. Admitted where a plain *IndexScan is not, because
		// the IOS materialises its whole range in Open — so the split is a
		// partition of that materialisation — while an index scan is also the
		// NLI probe shape, under which a Gather never sits.
		return x
	case *IndexScan:
		// C-19c (P5-03). The plain index scan is eager at Open the same way
		// the IOS is — it materialises its TID list through one leaf-chain
		// walk (operators_index.go, M0092-0001) — so the IOS's leaf-block
		// partition applies to it unchanged: attachParallelIndexScan hands
		// the worker the shared position (nbtree.ParallelScan), from which it
		// takes one leaf after the other. PG's counterpart is a Parallel
		// Index Scan, which is `amcanparallel` (btree only) and never a
		// bitmap input (build_index_paths, indxpath.c).
		//
		// Admitted only as a bare RANGE or FULL scan. A point probe (Key /
		// Keys) or a SAOP multi-descent is refused: this post-pass sizes
		// workers on the TABLE's block count (computeParallelWorkers), not
		// on what the probe fetches — PG's cost_index passes the fetched
		// heap pages to compute_parallel_worker, which is what stops a
		// 1-row probe on a large relation from gathering. Until C-19d makes
		// that price the decider, the shape rule stands in for it.
		// The NLI inner probe is not reached at all: terminatesPartial
		// stops at *NestedLoopIndexJoin.
		if !plainIndexScanIsPartialCapable(x) {
			return nil
		}
		return x
	case *Filter:
		return drivingScan(x.Child)
	case *Project:
		return drivingScan(x.Child)
	case *SubqueryScan:
		// M0146-0005w: labelling pass-through — the subplan's own
		// driving scan stays findable, matching every sibling arm and
		// the unwrapped subtree's own behaviour before this node
		// existed.
		return drivingScan(x.Child)
	case *Materialize:
		// M0146-0010: transparent wrapper — the driving scan beneath a
		// buffer is still the driving scan.
		return drivingScan(x.Child)
	case *Sort:
		// R56. A Sort over a partial-capable subtree is transparent to the
		// driving-scan walk: each worker sorts its own partition (P7), so the
		// scan below is still the per-worker entry the executor's
		// `attachParallelScan` descends to (parallel_scan.go, P7 arm). This
		// admits Agg→Sort→scan to the P9 split verdict and Sort-topped
		// children to the upper-rel producer; the four walks (drivingScan,
		// stampParallelScan, unstampParallelScan, attachParallelScan) agree.
		return drivingScan(x.Child)
	case *IncrementalSort:
		// M0146-0214: a per-worker Incremental Sort under a Gather Merge is
		// the same pass-through as a Sort; the executor's
		// attachParallelScan has the matching incrementalSortOp arm.
		return drivingScan(x.Child)
	case *Aggregate:
		// M0146-0025. Only a node the partial-Group producer BUILT for this
		// descent is transparent: `PartialGroup` marks the per-worker dedup
		// of a `Group -> Gather Merge -> Group` split, where a leader-side
		// Group re-dedups the merge, so partitioning its input reproduces
		// the serial result exactly. An UNMARKED aggregate stays a wall —
		// descending through an ordinary dedup inside a candidate partial
		// subtree would emit each cross-partition duplicate once per worker
		// (the `count(*) FROM (SELECT DISTINCT …)` over-count), the wrong
		// answer with nothing to flag it.
		if x.PartialGroup {
			return drivingScan(x.Child)
		}
		return nil
	case *DistinctOn:
		// M0146-0027 slice 2: the partial-DISTINCT counterpart of the
		// PartialGroup arm — `Unique -> Gather Merge -> Unique -> Sort`,
		// where the leader-side Unique re-dedups the merge. Only a node
		// the partial-distinct producer marked for the descent is
		// transparent; an unmarked dedup stays a wall for the same
		// over-count reason the aggregate arm states.
		if x.PartialUnique {
			return drivingScan(x.Child)
		}
		return nil
	case *Join:
		// P8. A hash join is partial through its PROBE side only: the build
		// side is drained once by the leader before fan-out, and the probe is
		// what the workers split. Returning the probe's scan also makes the
		// size rule measure the right relation — the probe is the big side by
		// the planner's own build-side choice.
		//
		// E-20 Cut 3: a merge join is partial through its OUTER (left) side
		// only — each worker merge-joins its outer partition against the
		// whole inner. joinProbeSideIsLeft answers left for a merge join
		// (BuildLeft is meaningless for merge and stays false), so the
		// shared side logic below descends the outer with no special case —
		// which is exactly what must stay true: if BuildLeft ever becomes
		// meaningful for merge, this arm needs its own side test.
		if !hashJoinIsPartialCapable(x) && !mergeJoinIsPartialCapable(x) && !nestedLoopJoinIsPartialCapable(x) && !lateralProbeJoinIsPartialCapable(x) {
			return nil
		}
		// R94: same literal-left rule as the stamp sibling above.
		// R95: the lateral probe shares it.
		if nestedLoopJoinIsPartialCapable(x) || lateralProbeJoinIsPartialCapable(x) {
			return drivingScan(x.Left)
		}
		if joinProbeSideIsLeft(x) {
			return drivingScan(x.Left)
		}
		return drivingScan(x.Right)
	case *NestedLoopIndexJoin:
		// M0142-0005a: the fused NLI (the memoized probe shape — InnerMemo
		// is a field on this node, not a child) is partial through its
		// OUTER side only — the same side the lateral-probe *Join arm
		// descends. The inner probe re-opens per worker-local outer row
		// (BindOuter/Rescan) and takes no claim; each worker's
		// memoizeOp/kvcache is private by construction, so the cache is
		// not a shared-state problem here. PG files exactly this shape:
		// try_partial_nestloop_path over the get_memoize_path inner
		// (joinpath.c:2194-2199) is TPC-DS Q34/Q73's
		// `Gather > Nested Loop > Memoize > Index Scan`.
		if !NestedLoopIndexJoinIsPartialCapable(x) {
			return nil
		}
		return drivingScan(x.Outer)
	case *SetOp:
		// M0140-0006c. A partial SetOp streams BOTH branches (unlike a
		// join, which is partial through one side only), so BOTH must
		// resolve to a driving scan the executor's *setOp arm of attachAll
		// can claim independently (parallel_scan.go) — a single side is
		// not enough. The planner's own admission gate is narrower than
		// this recursion (partialPathDrivingKind's PathSetOp arm accepts a
		// bare scan only), so in practice x.Left/x.Right are already a
		// bare *SeqScan/*IndexScan here; this stays the general recursive
		// form anyway, matching every other arm's sibling-agreement shape.
		//
		// M0140-0006c-3: a branch stamped claimed-whole
		// (x.LeftNonPartial/x.RightNonPartial — PG's pa_nonpartial_subpaths)
		// is drained serially by its single CAS-winning participant, so it
		// needs no driving scan and its side of the check is satisfied by
		// the marker alone. An all-claimed SetOp therefore returns x with
		// nothing below it scanned — correct: workers divide BRANCHES, not
		// rows, and gatherChildPlan's panic guard is answered by the two
		// claim flags, not by a stamped scan.
		// M0145-0008s: only a STREAMING SetOp (UNION ALL, setOpStreams) is
		// a partial driver — each worker forwarding its share of both
		// branches is row-exact there. UNION, INTERSECT and EXCEPT compare
		// rows across the WHOLE of both inputs; run per worker over partial
		// inputs they lose every match whose two rows land in different
		// workers (regress `union`: `count(*) FROM (a INTERSECT b)` gave
		// 1660 instead of 5000). PG never builds a SetOp over partial paths
		// (`generate_nonunion_paths`, prepunion.c, plans both children as
		// complete paths), so a Gather may only sit BELOW such a SetOp.
		if !setOpStreams(x) {
			return nil
		}
		leftOK := x.LeftNonPartial || drivingScan(x.Left) != nil
		rightOK := x.RightNonPartial || drivingScan(x.Right) != nil
		if !leftOK || !rightOK {
			return nil
		}
		return x
	}
	return nil
}

// drivingScans returns every terminal scan `drivingScan` selects — plural
// because a `*SetOp` driving node stands for ALL of its streamed branches:
// each worker partitions every member's claim set (the *setOp arm of
// attachAll), so the worker-count sizing must see each branch's scan and
// take the max, the same way PG's create_append_path takes
// `parallel_workers` as the max over child subpaths.
//
// A branch stamped claimed-whole (x.LeftNonPartial/x.RightNonPartial) is
// skipped: it is drained serially by its single CAS-winning participant,
// contributes no partitioned scan, and must not raise the worker count —
// matching drivingScan's own arm, which treats the marker as satisfying
// that side without descending. All-claimed is unreachable here in
// practice (a SetOp only becomes a driving node when drivingScan's arm
// resolved every branch), but an empty result is still handled by the
// callers as "no driving scan" — refuse, same as today.
//
// Recursion covers the left-deep chain: `drivingScan`'s SetOp arm returns
// the OUTER SetOp node when both sides resolve, so a nested
// `SetOp{SetOp{m1,m2},m3}` expands to [m1, m2, m3] one level at a time.
func drivingScans(n Node) []Node {
	scan := drivingScan(n)
	if scan == nil {
		return nil
	}
	if so, ok := scan.(*SetOp); ok {
		var out []Node
		if !so.LeftNonPartial {
			out = append(out, drivingScans(so.Left)...)
		}
		if !so.RightNonPartial {
			out = append(out, drivingScans(so.Right)...)
		}
		return out
	}
	return []Node{scan}
}

// drivingScanCrossesSort reports whether `drivingScan`'s descent from n to
// its scan passes through a Sort.
//
// R56. This is the guard `findPartialSubtree`'s bottom-out rule needs now
// that `drivingScan` sees through Sorts: a Sort on the spine means the
// boundary would sit above per-worker sorts, which only a GatherMerge may
// do. It follows `drivingScan`'s traversal arm for arm — Filter, Project,
// the probe side of a partial-capable join (P8) — and the two must stay in
// agreement: a node kind added to one belongs in the other. Sorts anywhere
// else (a join build side, a NestedLoopIndexJoin inner) are off the spine
// and read false here, which is what keeps the old verdict for them.
func drivingScanCrossesSort(n Node) bool {
	switch x := n.(type) {
	case *Sort, *IncrementalSort:
		return true
	case *Aggregate:
		// M0146-0025: same gate as the three siblings — the marked
		// partial dedup is transparent to the spine walk, so its Sort
		// still counts as a Sort on the spine.
		if x.PartialGroup {
			return drivingScanCrossesSort(x.Child)
		}
		return false
	case *DistinctOn:
		// M0146-0027 slice 2: same gate — the marked per-worker Unique is
		// transparent; the worker Sort below it stays a Sort on the spine.
		if x.PartialUnique {
			return drivingScanCrossesSort(x.Child)
		}
		return false
	case *Filter:
		return drivingScanCrossesSort(x.Child)
	case *Project:
		return drivingScanCrossesSort(x.Child)
	case *SubqueryScan:
		// M0146-0005w: same gate as the siblings — the spine walk sees
		// through the label exactly as drivingScan does.
		return drivingScanCrossesSort(x.Child)
	case *Materialize:
		// M0146-0010: transparent — same spine rule.
		return drivingScanCrossesSort(x.Child)
	case *Join:
		if !hashJoinIsPartialCapable(x) && !mergeJoinIsPartialCapable(x) && !nestedLoopJoinIsPartialCapable(x) && !lateralProbeJoinIsPartialCapable(x) {
			return false
		}
		// R94: same literal-left rule as the two siblings above.
		// R95: the lateral probe shares it.
		if nestedLoopJoinIsPartialCapable(x) || lateralProbeJoinIsPartialCapable(x) {
			return drivingScanCrossesSort(x.Left)
		}
		if joinProbeSideIsLeft(x) {
			left := x.Left
			// M0146-0099: a merge join's own input Sort (restoreMergeSort)
			// is consumed by the merge in each worker — every worker merges
			// its sorted outer partition against the whole sorted inner — so
			// it is not an ordering the boundary above has to preserve. It
			// was absorbed into the merge node until 0099, and the verdict
			// stays what it was then.
			if srt, ok := left.(*Sort); ok && x.Algo == JoinAlgoMerge {
				left = srt.Child
			}
			return drivingScanCrossesSort(left)
		}
		return drivingScanCrossesSort(x.Right)
	case *NestedLoopIndexJoin:
		// M0142-0005a: drivingScan descends the capable NLI's outer, so
		// the Sort check must follow the same path — a Sort between the
		// join and its driving scan means per-worker sorts under a plain
		// Gather. (Unreachable from findPartialSubtree today —
		// terminatesPartial fires first — kept guard-for-guard with
		// drivingScan so the two can never disagree.)
		if !NestedLoopIndexJoinIsPartialCapable(x) {
			return false
		}
		return drivingScanCrossesSort(x.Outer)
	case *SetOp:
		// M0145-0004: mirror of drivingScan's *SetOp arm — the descent
		// covers BOTH streamed branches, so a Sort on either puts a
		// per-worker sort under a plain Gather. Claimed-whole branches
		// (x.LeftNonPartial/x.RightNonPartial) are skipped exactly as
		// drivingScan skips them: a claimed branch is a complete serial
		// subplan drained by its one participant and may sort inside
		// itself freely.
		// M0145-0008s: guard-for-guard with drivingScan, which refuses a
		// non-streaming SetOp outright; there is no driving scan to cross to.
		if !setOpStreams(x) {
			return false
		}
		if !x.LeftNonPartial && drivingScanCrossesSort(x.Left) {
			return true
		}
		if !x.RightNonPartial && drivingScanCrossesSort(x.Right) {
			return true
		}
		return false
	}
	return false
}

// plainIndexScanIsPartialCapable is the one predicate drivingScan (eligibility)
// and stampParallelScan (label) share for a plain `*IndexScan` — see the
// drivingScan arm for what each condition protects. C-19c.
func plainIndexScanIsPartialCapable(x *IndexScan) bool {
	return x != nil && x.Index != nil && isBTreeIndex(x.Index) && !x.Index.DeclaredHash &&
		x.Key == nil && len(x.Keys) == 0 && len(x.SAOPKeys) == 0
}

// The `*MultiHashJoin` arm and its `multiHashJoinIsPartialCapable` approval
// point were deleted with the node by M0127-P6.2. An MHJ was partial through
// its PROBE side only, and needed no shared build: each worker rebuilt the
// (small, by the probe-selection rule) dimension tables itself. What survives
// is the discipline the approval point existed to enforce — every arm of
// `drivingScan` names its partial side explicitly and refuses toward serial
// rather than deriving a side that could disagree across call sites.

// ParallelChildrenForTest exposes the post-pass's child walk to tests in other
// packages, which need to traverse a rebuilt plan to find the Gather.
func ParallelChildrenForTest(n Node) []Node { return parallelChildren(n) }

// HasBitmapScan reports whether a partial subtree contains a BitmapHeapScan.
// The executor asks this BEFORE constructing anything, matching the pattern of
// HasShareableHashJoin. (S5.6)
func HasBitmapScan(n Node) bool {
	switch n.(type) {
	case *BitmapHeapScan:
		return true
	}
	for _, c := range parallelChildren(n) {
		if HasBitmapScan(c) {
			return true
		}
	}
	return false
}

// HasShareableHashJoin reports whether a partial subtree contains a hash join
// whose build side the leader must pre-build before fanning out (P8).
//
// The executor asks this BEFORE constructing anything. Building a throwaway
// operator tree to find out would call the Gather's child-builder an extra
// time, and a child-builder is not required to be side-effect-free.
func HasShareableHashJoin(n Node) bool {
	switch x := n.(type) {
	case nil:
		return false
	case *Join:
		if !hashJoinIsPartialCapable(x) {
			// R95: hashes below an approved nested-loop outer are still
			// leader-prebuilt — descend the outer (left) literally so the
			// prebuild sees what the claim walks will run. Without this,
			// `collectShareableJoins` (which mirrors this descent)
			// collects zero joins while workers partition the scan, and
			// every worker builds a partial hash table with missing rows.
			// R94's ordinary shape shares the rule (same silent-drop
			// hazard); both predicates are named so a narrowing of either
			// fails the agreement test instead of reopening the hole.
			if nestedLoopJoinIsPartialCapable(x) || lateralProbeJoinIsPartialCapable(x) {
				return HasShareableHashJoin(x.Left)
			}
			return false
		}
		if x.ParallelHash {
			// M0146-0002: the participants build a parallel-hash join
			// themselves, behind a barrier, so it is NOT leader-prebuilt;
			// only hash joins further down its probe side can be.
			if joinProbeSideIsLeft(x) {
				return HasShareableHashJoin(x.Left)
			}
			return HasShareableHashJoin(x.Right)
		}
		return true
	}
	if x, ok := n.(*NestedLoopIndexJoin); ok {
		// M0142-0005a: hashes below an approved fused NLI outer are
		// leader-prebuilt — descend the outer literally, exactly like the
		// *Join arm above. A non-capable NLI reports "nothing shareable":
		// drivingScan refuses it anyway, so no partial path can carry it.
		if NestedLoopIndexJoinIsPartialCapable(x) {
			return HasShareableHashJoin(x.Outer)
		}
		return false
	}
	for _, c := range parallelChildren(n) {
		if HasShareableHashJoin(c) {
			return true
		}
	}
	return false
}

// ParallelHashJoinsIn returns every Parallel Hash join (Join.ParallelHash) a
// Gather's partial subtree runs, so the Gather can register their shared build
// states before fan-out (M0146-0002). It walks exactly what the claim walks
// run — the descent HasShareableHashJoin makes, plus a partial merge join's
// outer — and a Parallel Hash join's own build side, which is partial too.
// A join this walk misses reaches the executor unregistered and fails loudly
// (errParallelHashUnregistered) rather than probing a partial table.
func ParallelHashJoinsIn(n Node) []*Join {
	var out []*Join
	var walk func(Node)
	walk = func(n Node) {
		switch x := n.(type) {
		case nil:
			return
		case *Join:
			if hashJoinIsPartialCapable(x) {
				probe, build := x.Right, x.Left
				if joinProbeSideIsLeft(x) {
					probe, build = x.Left, x.Right
				}
				if x.ParallelHash {
					out = append(out, x)
					walk(build)
				}
				walk(probe)
				return
			}
			if nestedLoopJoinIsPartialCapable(x) || lateralProbeJoinIsPartialCapable(x) || mergeJoinIsPartialCapable(x) {
				walk(x.Left)
			}
			return
		case *NestedLoopIndexJoin:
			if NestedLoopIndexJoinIsPartialCapable(x) {
				walk(x.Outer)
			}
			return
		}
		for _, c := range parallelChildren(n) {
			walk(c)
		}
	}
	walk(n)
	return out
}

// joinProbeSideIsLeft mirrors the executor's probeSideIsLeft. The two must
// agree: if they disagree the parallel scan lands on the BUILD side, every
// worker hashes a partition of the build input, and the join silently drops
// matches.
func joinProbeSideIsLeft(p *Join) bool {
	buildLeft := p.BuildLeft
	if p.Type == JoinTypeSemi || p.Type == JoinTypeAnti {
		buildLeft = false
	}
	return !buildLeft
}

// HashJoinIsPartialCapable is hashJoinIsPartialCapable for the executor: the
// producers of a cooperative hash build (coopDrivingScan) share the probe side of
// the joins below in the same way.
func HashJoinIsPartialCapable(p *Join) bool { return hashJoinIsPartialCapable(p) }

// hashJoinIsPartialCapable states which hash joins may run with a partial
// probe side.
//
// The rule is not "hash join" but "hash join whose per-probe-row verdict is
// worker-local". Everything below turns on that:
//
//   - INNER, SEMI and ANTI decide each probe row against the frozen build
//     table alone, so partitioning the probe is transparent.
//   - LEFT qualifies only with the outer on the PROBE side (!BuildLeft), which
//     is the only LEFT shape the lazy-hash runtime implements anyway: its
//     null-padding is per-probe-row and needs no cross-worker state.
//   - FULL, RIGHT and RIGHT ANTI need to know which BUILD rows went unmatched
//     across ALL workers. Only a Parallel Hash join has that reduction: its
//     participants share one table and the last one to finish probing sweeps
//     it with every participant's match bits (parallel_hash_shared.go,
//     M0146-0005dj). A leader-prebuilt or per-worker table has no such
//     reduction and is refused — PG's "no one process has all the match
//     bits" (hash_inner_and_outer).
//   - RIGHT SEMI is never partial: its emit-once decision is made at the
//     first match, in whichever participant finds it (PG excludes
//     JOIN_RIGHT_SEMI from the parallel block entirely).
//
// LATERAL is excluded because its right side is re-planned per outer row and
// never takes the hash path at all.
func hashJoinIsPartialCapable(p *Join) bool {
	if p == nil || p.Algo != JoinAlgoHash || p.Lateral {
		return false
	}
	switch p.Type {
	case JoinTypeInner, JoinTypeSemi, JoinTypeAnti:
		return true
	case JoinTypeLeft:
		return !p.BuildLeft
	case JoinTypeRight, JoinTypeFull, JoinTypeRightAnti:
		return p.ParallelHash
	}
	return false
}

// partialHashJoinTypeOK is the jointype half of hashJoinIsPartialCapable,
// asked at PATH-generation time where only the direction is known and no
// *Join exists yet (R9, plan-parity-fix-take2, K17).
//
// It existed nowhere before: `addPartialHashJoinPath` took the jointype and
// never compared it to anything, so it filed parallel-aware partial paths for
// RIGHT hash joins — which `assertParallelAwareJoinIsRunnable` then caught as
// a panic under GOOPG_GATHER_PATHS=all (TPC-DS Q5), because a right join's
// per-row verdict is not worker-local and the join would otherwise silently
// drop or duplicate rows.
//
// The set is {INNER, LEFT, SEMI, ANTI}, which is where two authorities
// coincide:
//
//   - PG's `hash_inner_and_outer` parallel block (joinpath.c:2418) files
//     partial hash joins for exactly these and never for RIGHT/FULL;
//   - goopg's own `hashJoinIsPartialCapable` (above) allows INNER/SEMI/ANTI
//     unconditionally and LEFT when `!BuildLeft` — which the hash arm
//     guarantees ("Outer drives the probe, inner is hashed … BuildLeft stays
//     false", createHashJoinPlan).
//
// Filtering to PG's set alone would have re-created the bug in the other
// direction, since goopg's LEFT support is the conditional one.
//
// KEEP IN SYNC BY TEST, NOT BY COMMENT: the K17 defect was a comment
// asserting a filter the code did not implement. TestPartialHashJoinTypeOK
// pins this predicate AGAINST hashJoinIsPartialCapable for every jointype, so
// narrowing the executor predicate fails that test instead of silently
// leaving this one over-permissive.
func partialHashJoinTypeOK(jt parser.JoinType) bool {
	switch jt {
	case parser.JoinInner, parser.JoinLeft, parser.JoinSemi, parser.JoinAnti:
		return true
	}
	return partialHashJoinNeedsSharedTable(jt)
}

// partialHashJoinNeedsSharedTable names the jointypes a partial hash join may
// take only as a Parallel Hash (a shared table), never with a per-worker
// complete inner: PG's hash_inner_and_outer sets cheapest_safe_inner = NULL
// for JOIN_FULL, JOIN_RIGHT and JOIN_RIGHT_ANTI. hashJoinIsPartialCapable
// admits exactly these when Join.ParallelHash is set.
func partialHashJoinNeedsSharedTable(jt parser.JoinType) bool {
	switch jt {
	case parser.JoinRight, parser.JoinFull, parser.JoinRightAnti:
		return true
	}
	return false
}

// mergeJoinIsPartialCapable states which merge joins may run with a partial
// outer side (E-20 Cut 3, `try_partial_mergejoin_path`, joinpath.c:1145).
//
// The rule is "a merge join whose per-outer-row verdict is worker-local",
// the same shape as hashJoinIsPartialCapable with the build/probe vocabulary
// replaced by outer/whole-inner: each worker merge-joins ITS partition of the
// outer against the WHOLE inner, which it sorts and reads itself (no shared
// build exists for merge, so there is nothing for prebuildSharedHashJoins to
// adopt — a partial hash join BELOW a partial merge is built independently by
// every worker, correctly and N× the memory; see attachParallelScan).
//
//   - INNER, SEMI and ANTI decide each outer row against the inner alone, so
//     partitioning the outer is transparent.
//   - LEFT emits every outer row (matched or null-padded) with per-row
//     padding, so partitioning the outer is transparent. Unlike the hash
//     twin there is no BuildLeft proviso: a merge join has no build side
//     (`createMergeJoinPlan`: BuildLeft stays false by construction), the
//     outer is always Children[0]/Left, and the padding needs no
//     cross-worker state either way.
//   - FULL and RIGHT would require knowing which INNER rows went unmatched
//     across ALL workers — the same cross-worker reduction the hash twin
//     refuses. Refused rather than approximated.
//
// LATERAL is excluded on the same ground as the hash twin.
func MergeJoinIsPartialCapable(p *Join) bool { return mergeJoinIsPartialCapable(p) }

func mergeJoinIsPartialCapable(p *Join) bool {
	if p == nil || p.Algo != JoinAlgoMerge || p.Lateral {
		return false
	}
	switch p.Type {
	case JoinTypeInner, JoinTypeSemi, JoinTypeAnti, JoinTypeLeft:
		return true
	}
	return false
}

// lateralProbeIsPartialProbe reports whether n is the bare parameterized
// index probe R95 admits under a lateral join: an equality probe (Key or
// Keys) with no SAOP multi-descent and no range bounds; both are refused as
// scope-minimization (Q96's probe is equality). Both halves apply to an
// IndexOnlyScan as well.
//
// The same probe-shape check guards the fused NLI's Inner
// (NestedLoopIndexJoinIsPartialCapable, M0142-0005a): a *NestedLoopIndexJoin
// never carries the cache as a child — InnerMemo is a field on the join —
// so the check sees the bare probe below it, exactly as here.
func lateralProbeIsPartialProbe(n Node) bool {
	switch x := n.(type) {
	case *IndexScan:
		if x == nil || x.Index == nil {
			return false
		}
		if len(x.SAOPKeys) > 0 || x.LowKey != nil || x.HighKey != nil {
			return false
		}
		return x.Key != nil || len(x.Keys) > 0
	case *IndexOnlyScan:
		if x == nil || x.Index == nil {
			return false
		}
		// Since M0148-0001c3a4 (h)/(i) an IndexOnlyScan has a SAOP shape too
		// (SAOPKeys, behind an optional equality prefix in Keys).
		if len(x.SAOPKeys) > 0 || x.LowKey != nil || x.HighKey != nil {
			return false
		}
		return x.Key != nil || len(x.Keys) > 0
	case *SetOp:
		// M0146-0049e: a parameterised Append (createParamAppendNode) — a
		// UNION ALL whose every member is a bare probe re-opened per outer
		// row. Each worker re-opens all members for its own outer rows; the
		// members take no claim (every claim walk descends this join's Left
		// only) and an inner bitmap member builds its private TIDBitmap per
		// rescan, as the fused NLI bitmap probe does (slice 27). PG's Q54
		// runs this shape: Gather → NL(Parallel Seq Scan item, Append(…)).
		return paramAppendIsPartialProbe(x)
	case *Memoize:
		// Each worker has its own cache.
		probe := memoizedProbe(x)
		if b, isBitmap := probe.(*BitmapHeapScan); isBitmap {
			return nliBitmapProbeIsPartialProbe(b)
		}
		return lateralProbeIsPartialProbe(probe)
	}
	return false
}

// memoizedProbe returns what m keeps the rows of, without the Project that
// drops the columns nothing above reads and the Filter of the scan.
func memoizedProbe(m *Memoize) Node {
	n := m.Child
	for {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Filter:
			n = x.Child
		default:
			return n
		}
	}
}

// paramAppendIsPartialProbe reports whether n is a UNION ALL tree whose
// members (under their Project/Filter wrappers, paramAppendProbes) are all
// bare index probes or bitmap probes (nliBitmapProbeIsPartialProbe).
func paramAppendIsPartialProbe(so *SetOp) bool {
	if so == nil || so.Op != parser.SetOpUnion || !so.All {
		return false
	}
	var ok func(n Node) bool
	ok = func(n Node) bool {
		switch x := n.(type) {
		case *SetOp:
			return x.Op == parser.SetOpUnion && x.All && ok(x.Left) && ok(x.Right)
		case *Project:
			return ok(x.Child)
		case *Filter:
			return ok(x.Child)
		case *IndexScan, *IndexOnlyScan:
			return lateralProbeIsPartialProbe(x)
		case *BitmapHeapScan:
			return nliBitmapProbeIsPartialProbe(x)
		}
		return false
	}
	return ok(so)
}

// LateralParamAppendProbe reports whether j is an admitted partial lateral
// nested loop whose inner is a parameterised Append, or a Memoize over one or
// over a bitmap probe. Its inner may hold bitmap probes: they are
// worker-private (no claim, no shared bitmap), so the executor's claim walks
// admit them for this shape (M0146-0049e).
func LateralParamAppendProbe(j *Join) bool {
	if !lateralProbeJoinIsPartialCapable(j) {
		return false
	}
	right := j.Right
	if m, ok := right.(*Memoize); ok {
		right = memoizedProbe(m)
		if _, isBitmap := right.(*BitmapHeapScan); isBitmap {
			return true
		}
	}
	_, ok := right.(*SetOp)
	return ok
}

// lateralProbeJoinIsPartialCapable states which lateral-probe nested loops
// may run with a partial outer side (R95, plan-parity-fix-take2).
//
// This is R25's decomposed NLI shape (`createplannl.go:369`): a lateral
// `Join` over a parameterized index probe with `OuterColumnRef` keys,
// re-opened per outer tuple by the lateral stream. Partitioning the outer
// is transparent — every worker re-opens the probe for its own outer rows
// against its own correlation state (`OuterRows` is value-copied at
// fan-out, `CTERowCache` is per-worker, the bind/unbind window is
// per-call). The probe is never materialized whole, so unlike R94's
// ordinary case there is no N× inner-memory term.
//
// The jointype set is `partialProbeNestLoopJoinType` — {INNER, SEMI}
// (M0146-0002i widened from INNER-only, which itself admitted Q96's comma
// joins; the SEMI verdict is per-outer-row and worker-local exactly as the
// whole-inner SEMI arm's). The remaining shape gates are unchanged: the
// bare probe above (no wrappers — the BuildFast bridge implements
// `lateralBindable` unconditionally, so a wrapped probe would double-bind;
// no Memoize — R60's `getMemoizePath` loop output never reaches this node
// type: it emits the fused `*NestedLoopIndexJoin` instead, whose own
// sibling check is NestedLoopIndexJoinIsPartialCapable (M0142-0005a);
// no bitmap), non-nil children. General lateral subtrees (aggregates,
// SRFs, CTE-dependent inners) are refused: those are separate node
// shapes with unmodelled per-worker semantics.
func lateralProbeJoinIsPartialCapable(p *Join) bool {
	if p == nil || p.Algo != JoinAlgoNestedLoop || !p.Lateral {
		return false
	}
	if !partialProbeNestLoopJoinType(p.Type) {
		return false
	}
	if p.Left == nil || p.Right == nil {
		return false
	}
	return lateralProbeIsPartialProbe(p.Right)
}

// NestedLoopIndexJoinIsPartialCapable states which fused NLI shapes may run
// with a partial OUTER side (M0142-0005a): the join PG's
// `try_partial_nestloop_path` builds when its inner is the cheapest
// parameterized path — INCLUDING the `get_memoize_path`-wrapped variant
// (joinpath.c:2194-2199, the mpath call pair — TPC-DS Q34/Q73's
// `Gather > Nested Loop > Memoize > Index Scan`).
//
// The fused `*NestedLoopIndexJoin` node carries the cache as the InnerMemo
// FIELD, never as a child node, so the capability check sees the bare probe
// directly — no unwrap step exists at this layer (the unwrap lives one
// layer down: partialPathDrivingKind's PathNestLoop arm unwraps the PATH's
// PathMemoize, and executor.go's buildNode arm unwraps it again into
// nestedLoopIndexJoinOp.inner).
//
// Admitted narrowly, same scope as the lateral-probe twin
// (lateralProbeJoinIsPartialCapable): non-nil children, and the inner is
// exactly a bare parameterized probe — an *IndexScan/*IndexOnlyScan with
// Key/Keys, no SAOP, no range bounds (lateralProbeIsPartialProbe), or —
// M0146-0005 slice 27 — a *BitmapHeapScan whose Outer is a single
// *BitmapIndexScan carrying probe keys (`nliBitmapProbeIsPartialProbe`,
// createNestLoopBitmapJoinPlan's shape — TPC-DS Q55's `Parallel Seq Scan
// item -> Bitmap Heap Scan store_sales` per-worker re-probe). The bitmap
// inner runs SERIAL in every worker: it takes no claim (the claim walks
// descend Outer literally and never touch Inner), shares no TIDBitmap
// (each worker's private op rebuilds one per Rescan), and is invisible to
// prebuildBitmap because collectBitmapScans descends this node's Outer
// only — so it can never be mistaken for a driving bitmap. What remains
// refused is every shape that is not a re-bindable probe. InnerMemo's presence is
// irrelevant to the verdict: every worker builds its own memoizeOp and
// kvcache over the shared read-only plan (executor.go: "each worker
// builds its OWN operator tree"), matching real PG's Memoize whose DSM
// shuttles only instrumentation counters — the cache data is per-worker
// by construction (nodeMemoize.c:1190-1260).
// M0137-0019b widens the jointype set to {INNER, SEMI} for the same reason
// and with the same argument as `nestedLoopJoinIsPartialCapable`: a SEMI
// verdict is per-outer-row and worker-local — one qualifying probe row
// decides the outer row, the joined row is never emitted, and the
// inner-matched bitmap RIGHT/FULL would need reduced across workers is never
// touched. TPC-H Q4's semi join is this FUSED shape (its inner is a
// parameterised index probe), not the ordinary one, which is why widening
// the ordinary twin alone left Q4 serial.
//
// M0145-0010 widens the set to PG's full nestloop dispatch set minus RIGHT and
// FULL, via the shared `partialNestLoopJoinType`. LEFT and ANTI are driven by
// `nestedLoopIndexJoinOp`'s per-outer-row `outerMatched` flag
// (`operators_nljoin.go`) — no shared inner state, so each worker's verdict for
// its own outer rows is complete. Verified by measurement BEFORE admission, per
// scope (d): `TestParallelNLIJointypeIdentity` showed the N-copy signature for
// both shapes before this widening and agreement with serial after.
//
// This family needs no executor twin — the attach arm calls THIS predicate
// directly ("literal agreement, no twin to drift", parallel_scan.go), which is
// why the 2026-09-21 SEMI wrong answer could not happen here.
func NestedLoopIndexJoinIsPartialCapable(p *NestedLoopIndexJoin) bool {
	if p == nil || p.Outer == nil || p.Inner == nil {
		return false
	}
	if !partialNestLoopJoinType(p.Type) {
		return false
	}
	return lateralProbeIsPartialProbe(p.Inner) || nliBitmapProbeIsPartialProbe(p.Inner)
}

// nliBitmapProbeIsPartialProbe reports whether n is the bitmap-probe inner
// createNestLoopBitmapJoinPlan emits under a fused NestedLoopIndexJoin
// (createplannl.go): a *BitmapHeapScan whose Outer is exactly one
// *BitmapIndexScan carrying the bound probe keys. It is the bitmap sibling
// of lateralProbeIsPartialProbe, kept a separate predicate because that one
// is shared with the DECOMPOSED lateral-Join gate whose executor twin
// (lateralProbeJoinPartial, parallel_scan.go) admits only
// *indexScanOp/*indexOnlyScanOp — a shape check that must not widen there.
// Here the executor is the same fused op that already runs this inner
// serially (operators_nljoin.go's nliInner), so admission is literal
// agreement with the attach walks, which all read this predicate.
func nliBitmapProbeIsPartialProbe(n Node) bool {
	bhs, ok := n.(*BitmapHeapScan)
	if !ok || bhs == nil {
		return false
	}
	bis, ok := bhs.Outer.(*BitmapIndexScan)
	if !ok || bis == nil || bis.Index == nil {
		return false
	}
	return bis.Key != nil || len(bis.Keys) > 0
}

// partialNestLoopJoinType is the ONE jointype set the partial nested-loop
// families admit, in the `optimizer.JoinType` domain: the ordinary node gate
// `nestedLoopJoinIsPartialCapable` and the FUSED gate
// `NestedLoopIndexJoinIsPartialCapable` both read it, so the two cannot
// disagree about which jointypes are worker-local.
//
// `partialNestLoopJointype` (gatherpaths.go) is the same set in the
// `parser.JoinType` domain, read by the path arm and its spine mirror. The two
// helpers exist only because Path carries `parser.JoinType` while the plan
// nodes carry `optimizer.JoinType`; they must always name the same set.
//
// The set is PG's nestloop dispatch set
// (`postgres/src/backend/optimizer/path/joinpath.c:1842-1846`) minus RIGHT and
// FULL, which need to know which INNER rows went unmatched across ALL workers
// — a cross-worker reduction no gate in either family models.
func partialNestLoopJoinType(t JoinType) bool {
	switch t {
	case JoinTypeInner, JoinTypeLeft, JoinTypeSemi, JoinTypeAnti:
		return true
	}
	return false
}

// partialProbeNestLoopJoinType is the ONE jointype set the parameterized-probe
// partial nested-loop families admit, in the `optimizer.JoinType` domain:
// `lateralProbeJoinIsPartialCapable` reads it and the executor twin
// `lateralProbeJoinPartial` (internal/executor/parallel_scan.go) carries the
// same set, so the decomposed-probe gates cannot disagree about which
// jointypes a per-worker re-opened probe may serve.
//
// `partialProbeNestLoopJointype` (gatherpaths.go) is the same set in the
// `parser.JoinType` domain, read by `partialPathDrivingKind`'s R95 tail; the
// pair exists for the same reason `partialNestLoopJoinType` /
// `partialNestLoopJointype` do — Path carries `parser.JoinType` while the
// plan nodes carry `optimizer.JoinType` — and must name the same set.
//
// The set is {INNER, LEFT, SEMI, ANTI}: SEMI joined for M0146-0002i, ANTI
// for M0146-0002j and LEFT for M0146-0005ao — every verdict is per outer row
// and worker-local (one qualifying probe row decides a SEMI/ANTI outer row and
// the probe breaks — `finishOuter`; ANTI emits, and LEFT null-pads, the outer
// row when none qualifies), so partitioning the outer is transparent. LEFT's
// named consumer is TPC-DS Q40.
func partialProbeNestLoopJoinType(t JoinType) bool {
	switch t {
	case JoinTypeInner, JoinTypeLeft, JoinTypeSemi, JoinTypeAnti:
		return true
	}
	return false
}

// nestedLoopJoinIsPartialCapable states which ordinary nested loops may run
// with a partial outer side (R94, plan-parity-fix-take2).
//
// The rule is "a nested loop whose per-outer-row verdict is worker-local",
// the same shape as the twins with the build/probe vocabulary replaced by
// outer/whole-inner: each worker joins ITS partition of the outer against
// the WHOLE inner, which it materializes and replays itself
// (`openNestedLoop`, join_nl_stream.go) — there is no shared inner state,
// so there is nothing for a prebuild step to adopt.
//
//   - INNER decides each outer row against the inner alone, so partitioning
//     the outer is transparent.
//   - SEMI is admitted since M0137-0019b, whose named consumer is TPC-H Q4 —
//     the corpus's only fully SERIAL plan in parallel mode. Its verdict is
//     per-outer-row and worker-local: one qualifying inner tuple decides the
//     outer tuple and the inner scan breaks (`finishOuter`,
//     join_nl_stream.go), the joined row is never emitted (the join's schema
//     is outer-only), and `markInner`/`fillInner` — the inner-matched bitmap
//     RIGHT and FULL would need reduced across workers — is never touched on
//     this path. PG admits {INNER, LEFT, SEMI, ANTI} at the same dispatch
//     gate (joinpath.c:2022-2031).
//   - LEFT and ANTI joined the set 2026-09-21 (M0145-0010 scope (c)), on the
//     rationale this comment already stated for them: worker-local, decided
//     per outer row, never touching the inner-matched bitmap. They were
//     widened on this gate, `partialPathDrivingKind`'s PathNestLoop arm, that
//     arm's spine mirror AND the executor twin in ONE change — the discipline
//     the SEMI defect of 2026-09-21 exists to teach (planner-only widening
//     produced N copies, not a safe decline). Executor capability was verified
//     by measurement first, per M0145-0010 scope (d):
//     `TestParallelLeftAntiNestedLoopIdentity`.
//   - FULL and RIGHT would require knowing which INNER rows went unmatched
//     across ALL workers — the same cross-worker reduction the twins
//     refuse. Refused rather than approximated.
//
// LATERAL is excluded on the same ground as the twins. A parameterized
// (`*NestedLoopIndexJoin`) shape never reaches this predicate: it is a
// different node type, not a flag.
func nestedLoopJoinIsPartialCapable(p *Join) bool {
	if p == nil || p.Algo != JoinAlgoNestedLoop || p.Lateral {
		return false
	}
	if p.Left == nil || p.Right == nil {
		return false
	}
	return partialNestLoopJoinType(p.Type)
}

// scanTable extracts the *catalog.Table from a scan node (SeqScan,
// BitmapHeapScan, IndexOnlyScan or — C-19c — a plain IndexScan). Returns nil
// for any other node kind.
//
// A plain index scan is sized on its TABLE's blocks below, the heap arm of
// compute_parallel_worker. PG sizes it on min(heap ladder over the heap pages
// the scan fetches, index ladder over the index pages it reads); the path
// model's twin (costPartialIndexScan) does exactly that, while this post-pass
// has only the live block counts. The heap ladder is the binding one for the
// shapes drivingScan admits (a range or full scan reads most of the heap, and
// an index is far smaller than its heap against a 16x smaller threshold), so
// until C-19h retires the post-pass the two agree in practice.
func scanTable(n Node) *catalog.Table {
	switch x := n.(type) {
	case *SeqScan:
		return x.Table
	case *BitmapHeapScan:
		return x.Table
	case *TidScan:
		return x.Table
	case *IndexOnlyScan:
		return x.Table
	case *IndexScan:
		return x.Table
	case *ForeignScan:
		return x.Table
	}
	return nil
}

// computeParallelWorkers reproduces upstream's compute_parallel_worker()
// (postgres/src/backend/optimizer/path/allpaths.c): a SIZE RULE, not a cost
// comparison — which is exactly why it is reproducible here despite goopg
// having no absolute node costs to add parallel_setup_cost to.
func computeParallelWorkers(subtree Node, s ParallelSettings) int {
	// M0145-0004: size over EVERY driving scan, not the first — when
	// drivingScan resolves a `*SetOp` driving node it stands for all of
	// its streamed branches, and each branch's member table is claimed
	// per-worker (attachAll's *setOp arm). The gather's worker count is
	// the max over branches, matching PG's create_append_path, which
	// takes `parallel_workers` as the max over child subpaths. A branch
	// that earns zero (unsafe table, unsized, below threshold) simply
	// does not raise the max; a subtree with no driving scan at all
	// still returns 0.
	best := 0
	for _, scan := range drivingScans(subtree) {
		if w := computeParallelWorkersForScan(scan, s); w > best {
			best = w
		}
	}
	return best
}

// computeParallelWorkersForScan is the single-scan body of
// computeParallelWorkers — split out so the SetOp arm can size each
// member branch independently. The subtree-level forced flag applies
// identically to every branch.
func computeParallelWorkersForScan(scan Node, s ParallelSettings) int {
	tbl := scanTable(scan)
	if tbl == nil {
		return 0
	}

	forced := s.DebugParallelQuery == "on" || s.DebugParallelQuery == "regress"

	// The table's parallel_workers reloption wins outright, as in PG.
	if n := tableParallelWorkersReloption(tbl); n > 0 {
		return min(n, s.MaxWorkersPerGather)
	}

	blocks, known := parallelRelationBlocks(tbl, s)
	// An index-only scan never reads the heap, so the heap's size is not what
	// bounds its parallelism — the INDEX's is. PG sizes exactly this way:
	// `create_index_paths` passes `index->pages` to `compute_parallel_worker`
	// (allpaths.c) rather than the relation's, so a covering scan of a small
	// index does not get the worker count its big table would earn.
	//
	// Measured, and it is what separates the two TPC-H index-only queries
	// (M0134-0189): q16 scans `partsupp_pk`, 2770 real blocks, which clears
	// the threshold and gains from the split (1.5s -> 1.2s). q13 scans
	// `customer_pk`, a few hundred blocks over a 3822-block table — sized by
	// the heap it was granted workers and the Gather cost more than the scan
	// saved (4.2s -> 7.1s); sized by the index it is below the threshold and
	// stays serial, which is the right answer and PG's own rule.
	if ios, isIOS := scan.(*IndexOnlyScan); isIOS && ios.Index != nil {
		lookup := catalog.IndexRealPages
		if s.BlocksForIndex != nil {
			lookup = s.BlocksForIndex
		}
		if pages, ok := lookup(ios.Index); ok && pages > 0 {
			blocks, known = pages, true
		}
	}
	if !known {
		// Size unknown — refuse. Note this is NOT "no ANALYZE statistics":
		// the size input is a live block count, which needs no ANALYZE (see
		// parallelRelationBlocks). Reaching here means the storage manager
		// could not answer at all, which is a real anomaly rather than a
		// normal cold-start state.
		if !forced {
			return 0
		}
		blocks = s.MinTableScanBlocks
	}

	threshold := s.MinTableScanBlocks
	if threshold < 1 {
		threshold = 1
	}
	if blocks < threshold && !forced {
		return 0
	}

	// Start at one worker and add one every time the size passes another
	// factor of three. PG's own comment calls this "probably needs to be a
	// good deal more sophisticated"; reproducing it keeps worker counts
	// PG-comparable, which is what EXPLAIN comparisons depend on.
	workers := 1
	for blocks >= threshold*3 {
		workers++
		threshold *= 3
		if threshold > (1<<31-1)/3 { // upstream's INT_MAX/3 overflow break
			break
		}
	}
	return min(workers, s.MaxWorkersPerGather)
}

// parallelRelationBlocks returns the relation size in blocks.
//
// This is a SIZE query, not a statistics lookup, and the distinction is the
// whole reason the gate works on a freshly started server.
//
// PG does the same thing: compute_parallel_worker() takes `rel->pages`, and
// estimate_rel_size() fills that from a live RelationGetNumberOfBlocks() call
// (postgres/src/backend/optimizer/util/plancat.c:1097-1100). `pg_class.relpages`
// — the ANALYZE/VACUUM-maintained catalog value — is consulted only afterwards,
// to scale the TUPLE estimate. So PG chooses a worker count without needing
// ANALYZE at all, and so does this.
//
// An earlier cut of this function used `Stats.RowCount / 60` as a block proxy.
// That was wrong twice over: the divisor was invented, and RowCount is never
// restored at startup even though the column statistics are
// (internal/initdb/open.go builds TableStats{Columns: ...} with RowCount left
// zero — see the deferral ledger). The result was a gate that refused every
// query on any server that had not been ANALYZEd since boot, while looking
// like a deliberate policy.
func parallelRelationBlocks(t *catalog.Table, s ParallelSettings) (int64, bool) {
	if s.BlocksForTable == nil {
		return 0, false
	}
	return s.BlocksForTable(t)
}

// tableParallelWorkersReloption reads the per-table parallel_workers setting.
// Returns 0 when unset.
func tableParallelWorkersReloption(t *catalog.Table) int {
	if t == nil || !t.ParallelWorkersSet {
		// The reloption's default is -1 = unset, so ParallelWorkersSet — not
		// a zero check — is what says whether the user specified it. goopg
		// has parsed and stored this since M0110-0001 and never read it; P6
		// is where it becomes load-bearing.
		return 0
	}
	return t.ParallelWorkers
}

// rebuildWithGather returns a copy of root's spine with target replaced by
// Gather{target}. Nodes not on the path are shared by pointer; nothing is
// mutated.
func rebuildWithGather(root Node, tgt partialTarget, workers int, leader bool) Node {
	if root == tgt.node {
		switch {
		case tgt.mergeKeys != nil:
			// The target IS the Sort. R56 gave `stampParallelScan` a `*Sort`
			// arm for Sorts INSIDE a partial subtree (Agg→Sort→scan splits),
			// but the top-of-subtree case still needs its own branch: stamping
			// the Sort itself would build a plain Gather over per-worker
			// Sorts and silently return unordered rows, so the CHILD is
			// stamped and a GatherMerge wraps the Sort — the same asymmetric
			// resolution `findPartialSubtree` already made when it asked
			// `drivingScan(srt.Child)`, not `drivingScan(srt)`.
			//
			// Found by C-19e's TPC-H arm (2026-09-07). Stamping `root` here
			// fell through every arm and returned the Sort UNCHANGED, so the
			// scan under a Gather Merge rendered without its `Parallel ` label
			// — EXPLAIN under-reporting the parallelism that actually ran,
			// which is the one thing EXPLAIN exists to answer here. Label-only
			// (the executor reads `Parallel` in operators_explain.go and
			// nowhere else), and latent since P7 because the shape was
			// unreachable: `sortPartialRootPays` declines every index driver,
			// and no TPC-H plan reached it with a seq-scan driver either.
			// C-19e's cost verdict makes it reachable (q16), which is the
			// "an unwinnable path is an untested path" pattern again.
			srt := root.(*Sort)
			stampedChild := stampParallelScan(srt.Child)
			if stampedChild == srt.Child {
				return NewGatherMerge(root.Pos(), root, workers, tgt.mergeKeys)
			}
			perWorkerDisplayRows(stampedChild, getParallelDivisor(workers, leader))
			// Shallow copy: this pass runs on a plan the process-wide cache may
			// be handing to other sessions right now (file header, property 2).
			c := *srt
			c.Child = stampedChild
			return NewGatherMerge(c.Pos(), &c, workers, tgt.mergeKeys)
		case tgt.splitAgg:
			orig := root.(*Aggregate)
			split := splitAggregate(orig, workers)
			// splitAggregate's Partial is a fresh copy whose Child is the
			// freshly stamped subtree; rescale that subtree's driving scan.
			if fin, ok := split.(*Aggregate); ok {
				// A sorted aggregate splits over a Gather Merge instead
				// (splitAggregate): same per-worker rescale.
				if gm, ok := fin.Child.(*GatherMerge); ok {
					if part, ok := gm.Child.(*Aggregate); ok && part.Child != orig.Child {
						perWorkerDisplayRows(part.Child, getParallelDivisor(workers, leader))
					}
				}
				if g, ok := fin.Child.(*Gather); ok {
					if part, ok := g.Child.(*Aggregate); ok && part.Child != orig.Child {
						perWorkerDisplayRows(part.Child, getParallelDivisor(workers, leader))
					}
				}
			}
			return split
		}
		stamped := stampParallelScan(root)
		if stamped != root {
			perWorkerDisplayRows(stamped, getParallelDivisor(workers, leader))
		}
		if tgt.orderKeys != nil {
			return NewGatherMerge(stamped.Pos(), stamped, workers, tgt.orderKeys)
		}
		return NewGather(stamped.Pos(), stamped, workers)
	}
	kids := parallelChildren(root)
	if len(kids) != 1 {
		return root
	}
	rebuilt := rebuildWithGather(kids[0], tgt, workers, leader)
	if rebuilt == kids[0] {
		return root
	}
	return replaceSingleChild(root, rebuilt)
}

// perWorkerDisplayRows gives the driving scan of a subtree the post-pass
// just stamped parallel PG's per-worker row estimate (M0141-S2b-16).
//
// The post-pass relabels a SERIAL scan `Parallel` after planning, so its
// PlanCost still carries the serial row count, and EXPLAIN printed
// `Parallel Seq Scan … rows=719876` where PG prints the per-worker
// `rows=232218` — cost_seqscan's parallel arm sets `path->rows =
// clamp_row_est(rows / get_parallel_divisor)` (costsize.c:335-353). The
// path-model route (gatherChildPlan) needs none of this: its scan comes from
// a partial path already priced per worker.
//
// Rows only. The cost stays the serial figure, because splitting it into
// the disk term (charged in full to every worker) and the CPU term (divided)
// needs the relation's page and tuple inputs, which a finished plan does
// not carry (ledgered). Display only: the Gather above sizes itself from
// EstimateRows, which reads table statistics rather than this PlanCost, and
// display-cost parents read the child's cost, not its rows.
//
// stamped must be the COPY stampParallelScan returned (never a node shared
// with the cached serial plan). The driving scan inside it is then a fresh
// copy too, since stamping copies every node on the path down to it.
//
// A scan whose PlanCost is already PerWorker (lowered from a partial scan
// path) is left alone; only a scan carrying serial figures, from the
// post-pass or from a prebuilt serial subtree under a path-model Gather,
// is divided. divisor is get_parallel_divisor for the Gather's workers.
//
// A SetOp driving node stands for its streamed branches (drivingScans); each
// branch scan is treated on its own and the SetOp itself is never divided.
func perWorkerDisplayRows(stamped Node, divisor float64) {
	if !(divisor > 1) {
		return
	}
	for _, scan := range drivingScans(stamped) {
		if _, isSetOp := scan.(*SetOp); isSetOp {
			continue
		}
		setter, ok := scan.(planCostSetter)
		if !ok {
			continue
		}
		pc := legacyDisplayCostOf(scan)
		if pc.PerWorker {
			continue
		}
		pc.PlanRows = clampRowEst(pc.PlanRows / divisor)
		pc.PerWorker = true
		setter.setPlanCost(pc)
	}
}

// splitAggregate turns one Aggregate into Finalize -> Gather -> Partial.
//
// Both new nodes are SHALLOW COPIES of the original: the post-pass runs on a
// plan held by a process-wide cache that other sessions may be executing right
// now, so setting Mode on the original would be a data race and would also
// corrupt the serial plan every other session sees.
//
// The schema is unchanged at every level. When every aggregate is
// decomposable the pair runs ROW TRANSPORT (M0146-0003): `PartialEmit`
// marks both nodes, the Partial emits one [keys | passthrough |
// serialized state] row per group through the Gather, and the Finalize
// deserialises + combineAggRuntime's them — the belt that makes the
// M0141-S5 sorted transport arm (splitAggregateTransportSorted)
// expressible at all. A non-decomposable aggregate keeps the zero-row
// accumulator model: PartialSource still points at the Partial, which
// publishes per-group states through the side channel, and the Finalize
// reads them from there — nothing downstream sees a different shape on
// either transport, and the Gather in between needs no knowledge of
// aggregation whatsoever.
func splitAggregate(a *Aggregate, workers int) Node {
	emit := aggregateSplitIsSafe(a)
	// M0146-0005ak: a SORTED aggregate cannot split around a plain Gather.
	// The Gather interleaves the workers' streams, and since the row
	// transport (M0146-0003b) a sorted finalize requires a merge-ordered
	// child — `Finalize GroupAggregate -> Gather` failed at run time with
	// "partial-state stream is not ordered by group key" (`SELECT d_moy,
	// count(*) ... GROUP BY d_moy ORDER BY d_moy` on a one-worker scan).
	// Nor may it silently become hashed: the plan above may rely on the
	// sorted output order. PG's sorted split is `Finalize GroupAggregate ->
	// Gather Merge -> Partial GroupAggregate -> Sort`, which
	// splitAggregateTransportSortedInput builds; the serial input Sort is
	// replaced by the per-worker one. With no expressible merge key the
	// aggregate stays serial.
	if a.Strategy == AggStrategySorted && emit {
		mergeKeys, ok := transportGroupSortKeys(a)
		if !ok {
			return a
		}
		src := *a
		if srt, isSort := a.Child.(*Sort); isSort && srt.Child != nil {
			src.Child = srt.Child
		}
		return splitAggregateTransportSortedInput(&src, workers, mergeKeys, groupKeysSortKeys(a))
	}
	partial := *a
	partial.Mode = AggModePartial
	partial.PartialEmit = emit
	// Stamp the "Parallel " label on the partial side's driving scan — the
	// split-aggregate shape puts a real Gather here too (rebuildWithGather's
	// sibling call site).
	partial.Child = stampParallelScan(partial.Child)

	gather := NewGather(a.Pos(), &partial, workers)

	final := *a
	final.Mode = AggModeFinal
	final.PartialEmit = emit
	final.Child = gather
	final.PartialSource = &partial
	// B-01c second cut: the Final's child is now the Gather over the
	// Partial's output row, not the original input row, so the copied
	// group-input keep (positions into the input schema) no longer
	// addresses this node's child — decline to unknown, the safe
	// direction. The Partial keeps the original's stamp: it reads the
	// same input row (stampParallelScan only labels the scan).
	// Payload-only, no plan change.
	final.InputTarget, final.InputTargetKnown = nil, false
	return &final
}

// splitAggregateTransportSorted builds the presorted parallel split —
// `Finalize GroupAggregate -> Gather Merge -> Sort -> Partial
// HashAggregate`, the presorted arm upstream's `gather_grouping_paths`
// files (planner.c:7704-7724) and TPC-H Q1 elects. It exists only because
// the row transport makes it expressible: the shared-accumulator Partial
// emits no rows, so nothing could ever be sorted per worker; the
// PartialEmit pair emits real [keys | passthrough | state] rows, which
// a per-worker Sort can order and a Gather Merge can merge.
//
// keys are the transport-position sort/merge keys
// (transportGroupSortKeys): transport position k.Pos carries
// GroupExprs[k.Pos]'s value, so the SAME key list sorts each worker's
// partial output and merges the worker streams — the Sort and the
// GatherMerge can never disagree about the ordering they share.
//
// The Partial stays `Strategy = AggStrategyHashed` even when `a` was a
// sorted spec: PG's own presorted arm hashes per worker and sorts the
// rows after them (Partial HashAggregate under Sort), and goopg's emit
// drains the hash table likewise. The Finalize carries `Sorted` — that
// is what routes it to openSortedPartialTransport's one-live-group fold
// and what renders `Finalize GroupAggregate` (operators_explain.go's
// Strategy arm).
//
// The pairing contract is the hashed arm's: PartialEmit on BOTH nodes,
// GroupingSets already refused by the producer (the open gate's belt
// repeats it), and the Final's input-target keep cleared — its child is
// the GatherMerge's transport row, not the input row the stamp was
// derived against.
func splitAggregateTransportSorted(a *Aggregate, workers int, keys []SortKey) *Aggregate {
	partial := *a
	partial.Mode = AggModePartial
	partial.Strategy = AggStrategyHashed
	partial.PartialEmit = true
	partial.Child = stampParallelScan(partial.Child)

	sorter := &Sort{pos: a.Pos(), Child: &partial, Keys: keys}
	merge := NewGatherMerge(a.Pos(), sorter, workers, keys)

	final := *a
	final.Mode = AggModeFinal
	final.Strategy = AggStrategySorted
	final.PartialEmit = true
	final.Child = merge
	final.PartialSource = &partial
	final.InputTarget, final.InputTargetKnown = nil, false
	return &final
}

// splitAggregateTransportSortedInput builds the sorted-input parallel
// split — `Finalize GroupAggregate -> Gather Merge -> Partial
// GroupAggregate -> Sort -> <input>`, upstream's
// `create_agg_path(… AGG_SORTED, AGGSPLIT_INITIAL_SERIAL …)` arm of
// create_partial_grouping_paths (planner.c:7518-7560), the shape PG
// elects on TPC-DS Q19/Q62/Q99 (M0146-0027 slice 3).
//
// The presorted sibling puts the worker Sort OVER the hashed partial's
// emit rows; this arm puts it UNDER a SORTED partial: each worker
// orders its own input partition by the group keys (`inputKeys`, the
// input-space `groupKeysSortKeys`), then streams boundary detection and
// emits the same [keys | passthrough | serialized state] transport row
// at each group boundary — `openSortedPartialEmit`
// (operators_join_agg.go). Rows leave in input order, which the Sort
// makes group-key order, so the merge keys are the same
// transport-position list the presorted arm uses.
//
// The pairing contract is unchanged: PartialEmit on both nodes, the
// Finalize carries `Sorted` (routing it to openSortedPartialTransport
// and rendering `Finalize GroupAggregate`), GroupingSets already
// refused by the producer, and the Final's input-target keep cleared —
// its child is the transport row, not the input row the stamp was
// derived against. The Partial keeps the stamp: it reads the same input
// row, sorted.
func splitAggregateTransportSortedInput(a *Aggregate, workers int, mergeKeys, inputKeys []SortKey) *Aggregate {
	// No inputKeys: the input is already ordered by the group keys
	// (make_ordered_path, M0146-0240), so the partial reads it directly.
	var in Node = stampParallelScan(a.Child)
	if len(inputKeys) > 0 {
		in = &Sort{pos: a.Pos(), Child: in, Keys: inputKeys}
	}

	partial := *a
	partial.Mode = AggModePartial
	partial.Strategy = AggStrategySorted
	partial.PartialEmit = true
	partial.Child = in

	merge := NewGatherMerge(a.Pos(), &partial, workers, mergeKeys)

	final := *a
	final.Mode = AggModeFinal
	final.Strategy = AggStrategySorted
	final.PartialEmit = true
	final.Child = merge
	final.PartialSource = &partial
	final.InputTarget, final.InputTargetKnown = nil, false
	return &final
}

// replaceSingleChild returns a SHALLOW COPY of n with its single child
// replaced. Copying is what keeps the pass non-mutating: the original node is
// still referenced by the plan cache and by any session executing it
// concurrently.
func replaceSingleChild(n Node, child Node) Node {
	switch x := n.(type) {
	case *Project:
		c := *x
		c.Child = child
		return &c
	case *Filter:
		c := *x
		c.Child = child
		return &c
	case *Limit:
		c := *x
		c.Child = child
		return &c
	case *Sort:
		c := *x
		c.Child = child
		return &c
	case *IncrementalSort:
		c := *x
		c.Child = child
		return &c
	case *Aggregate:
		c := *x
		c.Child = child
		return &c
	case *Distinct:
		c := *x
		c.Child = child
		return &c
	case *DistinctOn:
		// C-16b: the unique winner is a DistinctOn; without this arm
		// rebuildWithGather silently drops Gather insertion across it
		// (safe direction — correct plan, missed parallelization — but
		// a prior review's requirement must not evaporate silently).
		c := *x
		c.Child = child
		return &c
	case *SubqueryScan:
		// M0146-0005w: parallelChildren descends the label, so the
		// splice must rebuild it — a partial target inside the leaf
		// declines silently otherwise.
		c := *x
		c.Child = child
		return &c
	case *Materialize:
		// M0146-0010: same rebuild — parallelChildren descends it.
		c := *x
		c.Child = child
		return &c
	}
	// Unknown wrapper: refuse rather than guess. Returning n unchanged means
	// no Gather is inserted, which is always safe.
	return n
}

// parallelChildren returns a node's children for the walks above. It is
// deliberately conservative: an unlisted node kind reports no children, which
// makes the enclosing walks refuse rather than descend into something they do
// not model.
func parallelChildren(n Node) []Node {
	switch x := n.(type) {
	case *Project:
		return []Node{x.Child}
	case *Filter:
		return []Node{x.Child}
	case *Limit:
		return []Node{x.Child}
	case *Sort:
		return []Node{x.Child}
	case *IncrementalSort:
		return []Node{x.Child}
	case *Aggregate:
		return []Node{x.Child}
	case *Distinct:
		return []Node{x.Child}
	case *DistinctOn:
		return []Node{x.Child}
	case *Gather:
		return []Node{x.Child}
	case *LockRows:
		return []Node{x.Child}
	case *Join:
		// Both sides. This is what lets the SAFETY walk
		// (subtreeHasUnsafeNode) see temp tables, virtual catalog relations
		// and LockRows sitting under a join once P8 made joins
		// partial-capable. Two children also make findPartialSubtree and
		// rebuildWithGather refuse any join drivingScan has not explicitly
		// approved, since both bail on len(kids) != 1.
		return []Node{x.Left, x.Right}
	// The `*MultiHashJoin` arm here (chapter 12 §7) went with the node in
	// M0127-P6.2. Its rule binds every arm added after it: a node missing from
	// this switch makes `subtreeHasUnsafeNode` stop dead and read "no children"
	// as "nothing unsafe below" — the opposite of conservative for the SAFETY
	// walk — so a temp / virtual / LockRows relation underneath would go unseen
	// the moment `drivingScan` learned to descend through it.
	case *NestedLoopIndexJoin:
		return []Node{x.Outer, x.Inner}
	case *BitmapHeapScan:
		// S5.6: the Outer bitmap-producing subtree is the child.
		return []Node{x.Outer}
	case *SubqueryScan:
		// M0146-0005w: the subplan must stay visible to the safety
		// walks — a temp/virtual scan inside an unlisted wrapper would
		// hide from subtreeHasUnsafeNode (the comment below's own
		// warning), and a leaf-resident Gather from subtreeHasGather.
		return []Node{x.Child}
	case *Materialize:
		// M0146-0010: same visibility rule — the buffered child must not
		// hide from the safety walks.
		return []Node{x.Child}
	case *SetOp:
		// M0140-0006c-2: both branches. This lets the prebuild gates
		// (HasShareableHashJoin, HasBitmapScan) see joins and bitmaps
		// driving a SetOp branch. findPartialSubtree and rebuildWithGather
		// still refuse (they bail on len(kids) != 1, and terminatesPartial
		// fires first anyway); subtreeHasUnsafeNode and subtreeHasGather
		// only grow more conservative, which is the safe direction.
		return []Node{x.Left, x.Right}
	}
	return nil
}

// StripGather returns root with every Gather / Gather Merge removed and every
// "Parallel " scan label taken back off, or root itself when the tree carries
// none.
//
// It is the post-cache ENFORCEMENT half of the plan-cache answer C-19g's §2.2
// left open (partialaggupper.go's file header, blocker 2). Since the planner
// can choose a Gather BEFORE the cache lookup, a plan can reach a session that
// may not execute it in parallel — under SERIALIZABLE, under a
// parallel-unsafe statement shape, with `max_parallel_workers_per_gather = 0`,
// or with the engine knob off. The session GUCs among those are fingerprinted
// into the cache key; the rest are not knowable at plan time, so they are
// applied here.
//
// The removal is EXACT rather than approximate, in both shapes it can meet:
//
//   - a plain Gather / Gather Merge is semantically transparent — it
//     interleaves rows from workers and touches no column — so the child alone
//     produces the same rows in the plain case and, for a Gather Merge, the
//     same rows in the same order (the child is sorted by construction, which
//     is what `createGatherMergePlan` requires);
//   - a SPLIT aggregate is not: its Partial node "emits NOTHING" and publishes
//     group states through `PartialSource` (operators_join_agg.go:2351-2372),
//     so dropping the Gather alone would leave a Finalize over a node that
//     returns no rows. The Finalize folds back into the SIMPLE aggregate it was
//     split from, over the Partial's own input — which is exactly what
//     `splitAggregate` copied it from.
//
// Non-mutating, like every other function in this pass: the plan cache is
// process-wide and other sessions may be executing this very tree. Nodes with
// nothing to change are shared by pointer.
func StripGather(n Node) Node {
	if n == nil {
		return nil
	}
	switch x := n.(type) {
	case *Gather:
		return unstampParallelScan(StripGather(x.Child))
	case *GatherMerge:
		return unstampParallelScan(StripGather(x.Child))
	case *Aggregate:
		// The split shape, folded back before the generic single-child arm can
		// see the Gather underneath it.
		if x.Mode == AggModeFinal && x.PartialSource != nil && !finalOverPartitions(x) {
			src := x.PartialSource
			c := *x
			c.Mode = AggModeSimple
			// Restore the strategy the split was stamped FROM. The
			// sorted split (M0146-0003 S6) sets the Final's strategy to
			// AggStrategySorted; folding it back to Simple+Sorted would
			// make openSorted trust an input order the stripped scan no
			// longer guarantees — a silently-wrong order claim. The
			// Partial keeps the spec's own strategy, so src.Strategy is
			// the honest revert.
			c.Strategy = src.Strategy
			c.PartialSource = nil
			c.Child = unstampParallelScan(StripGather(src.Child))
			return &c
		}
	case *Explain:
		child := StripGather(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	}
	kids := parallelChildren(n)
	if len(kids) == 0 {
		return n
	}
	if len(kids) == 1 {
		child := StripGather(kids[0])
		if child == kids[0] {
			return n
		}
		return replaceSingleChild(n, child)
	}
	// Two-child shapes: Join and SetOp are the only ones `parallelChildren`
	// reports, and the Join is the only one a Gather can sit under via the
	// generic post-pass (a SetOp terminates the partial walk, so a Gather
	// below one of its branches can only arrive via the upper-rel path —
	// stripped here all the same, so the walk and the planner agree).
	j, ok := n.(*Join)
	if !ok {
		s, ok := n.(*SetOp)
		if !ok {
			return n
		}
		left, right := StripGather(s.Left), StripGather(s.Right)
		if left == s.Left && right == s.Right {
			return n
		}
		c := *s
		c.Left, c.Right = left, right
		return &c
	}
	left, right := StripGather(j.Left), StripGather(j.Right)
	if left == j.Left && right == j.Right {
		return n
	}
	c := *j
	c.Left, c.Right = left, right
	return &c
}

// unstampParallelScan is `stampParallelScan`'s inverse: it takes the
// "Parallel " EXPLAIN label back off a subtree's driving scan.
//
// SIBLING WARNING, the same one `stampParallelScan` carries: this traversal
// must admit exactly the node kinds that one does. A scan left labelled
// parallel with no Gather above it makes EXPLAIN claim a parallelism the
// executor will not run — the label is the only thing a reader has.
func unstampParallelScan(n Node) Node {
	switch x := n.(type) {
	case *SeqScan:
		if !x.Parallel {
			return n
		}
		c := *x
		c.Parallel = false
		return &c
	case *BitmapHeapScan:
		if !x.Parallel {
			return n
		}
		c := *x
		c.Parallel = false
		return &c
	case *IndexOnlyScan:
		if !x.Parallel {
			return n
		}
		c := *x
		c.Parallel = false
		return &c
	case *IndexScan:
		if !x.Parallel {
			return n
		}
		c := *x
		c.Parallel = false
		return &c
	case *Filter:
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	case *Project:
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	case *Sort:
		// R56: the inverse of the stampParallelScan arm (that function's
		// sibling warning). A scan left labelled parallel with no Gather
		// above it makes EXPLAIN claim a parallelism the executor will
		// not run.
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	case *IncrementalSort:
		// M0146-0214: the inverse of the stampParallelScan arm.
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	case *Aggregate:
		// M0146-0025: the inverse of the stampParallelScan arm — StripGather
		// removes the boundary but leaves the dedup pair, which still
		// collapses to the right answer (a dedup of a dedup is idempotent).
		if !x.PartialGroup {
			return n
		}
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	case *DistinctOn:
		// M0146-0027 slice 2: the same inverse — the stripped plan keeps
		// `Unique -> Unique -> Sort`, still correct (the inner dedup is
		// idempotent), so the scan label comes off through it.
		if !x.PartialUnique {
			return n
		}
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	case *Join:
		// M0146-0002: a Parallel Hash join whose Gather is stripped runs
		// serially, so it must also stop claiming a shared partial build
		// (its `Parallel Hash` label and the executor's barrier lookup).
		left, right := unstampParallelScan(x.Left), unstampParallelScan(x.Right)
		if left == x.Left && right == x.Right && !x.ParallelHash {
			return n
		}
		c := *x
		c.Left, c.Right = left, right
		c.ParallelHash = false
		return &c
	case *NestedLoopIndexJoin:
		// M0142-0005a: the inverse of stampParallelScan's NLI arm — the
		// stamp only ever reaches Outer, but unstamp walks both sides
		// unconditionally (StripGather's enforcement inverse is not
		// capability-aware; an inner that could never be stamped
		// un-stamps to itself).
		outer, inner := unstampParallelScan(x.Outer), unstampParallelScan(x.Inner)
		if outer == x.Outer && inner == x.Inner {
			return n
		}
		c := *x
		c.Outer, c.Inner = outer, inner
		return &c
	case *SetOp:
		// M0140-0006c: the inverse of stampParallelScan's *SetOp arm.
		// M0145-0004a: also drop the node's own ParallelAware flag — it is
		// the "Parallel Append" label, and a SetOp whose Gather was just
		// stripped must not keep claiming parallel awareness.
		left, right := unstampParallelScan(x.Left), unstampParallelScan(x.Right)
		if left == x.Left && right == x.Right && !x.ParallelAware {
			return n
		}
		c := *x
		c.Left, c.Right = left, right
		c.ParallelAware = false
		return &c
	case *SubqueryScan:
		// M0146-0005w: the labelling wrapper is transparent to the
		// stamp/unstamp siblings, as every other single-child
		// pass-through here is.
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	case *Materialize:
		// M0146-0010: same transparency.
		child := unstampParallelScan(x.Child)
		if child == x.Child {
			return n
		}
		c := *x
		c.Child = child
		return &c
	}
	return n
}

// isBaseScanNode reports whether n scans one base relation directly.
func isBaseScanNode(n Node) bool {
	switch n.(type) {
	case *SeqScan, *IndexScan, *IndexOnlyScan, *BitmapHeapScan, *TidScan, *ForeignScan:
		return true
	}
	return false
}

// partialSubtreeScansCTE reports whether a CTE scan sits in n's own plan
// (the CTE body and sublink plans are other levels and are not entered).
func partialSubtreeScansCTE(n Node) bool {
	found := false
	var walk func(Node)
	walk = func(cur Node) {
		if cur == nil || found {
			return
		}
		switch x := cur.(type) {
		case *CTEScan:
			if !x.Inlined() {
				found = true
				return
			}
			// An inlined CTE is a subquery RTE upstream, not a tuplestore:
			// its body is part of this level.
			walk(x.Child)
			return
		case *MaterializedCTEScan:
			found = true
			return
		}
		kids, _ := planChildNodes(cur)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(n)
	return found
}

// partialSubtreeExprsParallelSafe reports whether every expression the
// partial subtree evaluates is parallel-safe (isParallelSafeExpr, the same
// predicate the search's consider_parallel flags use). Sublink bodies are
// judged through their SubPlan, not entered as part of this level.
func partialSubtreeExprsParallelSafe(n Node, cat catalog.Catalog) bool {
	safe := true
	walkPlanExprs(n, func(e Expr) {
		if safe && !isParallelSafeExpr(e, cat) {
			safe = false
		}
	})
	return safe
}

// PlanExprsParallelSafe reports whether a worker can evaluate all expressions of n. The
// key of an index scan inside a nested loop of n is an outer reference, but no parameter
// from outside.
func PlanExprsParallelSafe(n Node, cat catalog.Catalog) bool {
	safe := !planHasOuterRef(n)
	walkPlanExprs(n, func(e Expr) {
		safe = safe && parallelSafeExpr(e, cat, true)
	})
	return safe
}

// aggregateExprsParallelSafe is make_grouping_rel's test for what the workers of
// a partial aggregation evaluate.
func aggregateExprsParallelSafe(agg *Aggregate, cat catalog.Catalog) bool {
	if !exprListParallelSafe(cat, agg.GroupExprs) {
		return false
	}
	for _, a := range agg.Aggs {
		if !exprsParallelSafe(cat, a.Arg, a.Arg2, a.Filter) || !exprListParallelSafe(cat, a.ExtraArgs) {
			return false
		}
	}
	return true
}

// subtreeHasParallelRestrictedQual reports whether a qual or a target list inside
// n — a Filter, a join's residual, an index nested loop's residual — is not
// parallel-safe: a correlated SubPlan (PARAM_EXEC args, so
// subplan->parallel_safe is false), a PARAM_EXEC Param, a restricted
// function (M0146-0130). PG never builds a partial path for a rel holding
// such a qual (set_rel_consider_parallel, max_parallel_hazard_walker), so a
// producer that runs ALL of n inside the workers — a partial aggregate or
// distinct over n — must refuse. A Gather placed somewhere BELOW such a qual
// is fine, which is why this is not part of subtreeHasUnsafeNode: TPC-DS
// Q32's correlated Join Filter sits above PG's Gather.
func subtreeHasParallelRestrictedQual(n Node) bool {
	restricted := false
	var walk func(Node)
	walk = func(cur Node) {
		if cur == nil || restricted {
			return
		}
		var pred Expr
		switch x := cur.(type) {
		case *Filter:
			pred = x.Predicate
		case *Join:
			pred = x.Predicate
		case *NestedLoopIndexJoin:
			pred = x.Predicate
		case *Project:
			if !exprListParallelSafe(nil, x.Targets) {
				restricted = true
				return
			}
		}
		if pred != nil && !isParallelSafeExpr(pred, nil) {
			restricted = true
			return
		}
		for _, c := range parallelChildren(cur) {
			walk(c)
		}
	}
	walk(n)
	return restricted
}
