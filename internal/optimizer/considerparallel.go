package optimizer

// considerparallel.go — Phase 5 slices C-19a / C-19b (take3 08 §8):
// parallelism enters the PATH MODEL.
//
//   - C-19a: `set_rel_consider_parallel` (allpaths.c:589). Every base rel
//     carries whether it is worth generating partial paths for at all, and a
//     join rel inherits the conjunction of its inputs' flags and its own
//     clauses' safety (build_join_rel, relnode.c:842). Every serial path is
//     stamped `ParallelSafe` from its rel — `pathnode->parallel_safe =
//     rel->consider_parallel` in every create_*_path — which is what a partial
//     JOIN path (C-19d/e) will read off its inner side.
//
//   - C-19b: `create_plain_partial_paths` (allpaths.c:806). A partial seq scan
//     is a real path in `RelOptInfo.PartialPathlist`, sized by
//     `compute_parallel_worker` (allpaths.c:4274) and priced by cost_seqscan's
//     `parallel_workers > 0` arm (`costParallelSeqscan`), instead of the
//     post-planning size rule `computeParallelWorkers` (parallel.go) applies
//     to a finished tree.
//
// Why this matters (D-05's finding, analysis/minimize-datum/
// d05-buildcost-20260906 §6): goopg's cost model had NO parallel dimension —
// `MaybeAddGather` runs after the search, and only a hash join can carry a
// Gather — so every correction that made a hash join dearer traded a real 5×
// parallel speedup for a modelled saving. Three corrections failed on exactly
// that. The search cannot weigh parallelism it cannot see; these two slices
// make it visible.
//
// SERIAL CONTROL ARM UNCHANGED. Nothing here CONSUMES a partial path to
// choose a plan: `finalPath` reads `Pathlist` only, the join producers read
// `CheapestTotal` only, and `PartialPathlist` has no reader but the trace.
// That consumer is C-19d (`generate_useful_gather_paths`). The `ParallelSafe`
// stamp cannot move a plan either: it is uniform across every path of one
// rel by construction (base paths copy the rel's flag; a join path's flag is
// the rel's AND its children's, and each child rel is uniform), so the
// `boolDim` axis of `comparePaths` ties on every comparison it used to tie
// on. Gate: plans byte-identical to HEAD on TPC-H (estimate-audit
// -plan-only) and `make plan-gate`.

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// parallelModeOK is the query-wide gate `standard_planner` computes before any
// rel exists (planner.c:339-349): `glob->parallelModeOK`. PG's conditions are
// SELECT (not DML), no modifying CTE, `max_parallel_workers_per_gather > 0`,
// not already inside a worker, and `max_parallel_hazard(parse) != UNSAFE`.
//
// C-19a carries the one the search can answer from its own inputs: the GUC
// (through costParams). goopg's process kill switch GOOPG_PARALLEL=off was
// retired at M0147-0045. The statement-kind and
// isolation-level halves live at the dispatch seam today
// (`statementIsParallelSafe`, `ParallelSettings.IsSerializable`) and reach
// the search with C-19d, when a partial path can first be CHOSEN — until
// then a partial path over a DML statement's FROM clause is priced and
// discarded, which is harmless.
func parallelModeOK(cp costParams) bool {
	return cp.maxParallelWorkersPerGather > 0
}

// setBaseRelConsiderParallel is `set_rel_consider_parallel` for every initial
// rel of the search (allpaths.c:589, called from set_rel_size:360 once per
// base rel when parallelModeOK). It runs as its own protocol step after
// `buildInitialRels` and before any path producer but the prebuilt seq scan,
// which it re-stamps: PG sets the flag in set_rel_size, BEFORE set_rel_pathlist
// builds the first path, and goopg's buildInitialRels is both at once.
//
// `cat` resolves user routines for the qual-safety walk (`proparallel`); nil is
// legal and fails closed for any function the builtin table does not know.
func (s *searchCtx) setBaseRelConsiderParallel(cat catalog.Catalog) {
	if s == nil || len(s.joinrels) < 2 {
		return
	}
	s.cat = cat
	s.parallelModeOK = parallelModeOK(s.cp)
	for i, rel := range s.joinrels[1] {
		rel.ConsiderParallel = false
		if s.parallelModeOK && i < len(s.relInfos) {
			rel.ConsiderParallel = relConsiderParallel(rel.baseLeaf, s.relInfos[i].table, cat) &&
				heldBaseQualsParallelSafe(s.clausesAll(), rel.Relids, cat)
			// M0145-0004: an appendrel leaf's rtekind arm is opaque to
			// relConsiderParallel — a *SetOp leaf reads as `other` and
			// fails closed. PG computes the appendrel's safety by walking
			// the member rels (is_parallel_safe over the subquery's
			// jointree); the SETOP rel createSetOpPaths stamped on the
			// leaf node already carries exactly that result — the AND of
			// the member rels' ConsiderParallel — so the leaf inherits
			// it. The mark is only ever set on the jointree arm for a
			// simple-UNION-ALL-admissible subquery.
			if s.relInfos[i].appendrel {
				if carrier, ok := rel.baseLeaf.(setOpBranchRelNode); ok {
					if setOpRel := carrier.setOpBranchRel(); setOpRel != nil {
						rel.ConsiderParallel = setOpRel.ConsiderParallel
					}
				}
			}
		}
		// R54 Step-0: the S1 leaf record. Same searchCtx that owns the
		// trace (relfromjoinlist.go), so the line lands in the problem's
		// own block; nil-safe when the gate is off.
		s.trace.baseCP(rel.Relids, rel.baseLeaf, rel.ConsiderParallel)
		// The prebuilt paths predate the flag (see above). Every path on the
		// rel at this point is a prebuilt leaf with no children, so the stamp
		// is the rel's, except that a leaf holding a Gather is not
		// parallel-safe: create_subqueryscan_path's parallel_safe is
		// `rel->consider_parallel && subpath->parallel_safe`, and a gather
		// path never is (M0146-0231).
		for _, p := range rel.Pathlist {
			p.ParallelSafe = rel.ParallelSafeForPath() &&
				!(p.Kind == PathPrebuilt && planHasGatherNode(p.node))
		}
	}
}

// heldBaseQualsParallelSafe is the rest of set_rel_consider_parallel's
// baserestrictinfo walk (allpaths.c:748). A conjunct carrying a sublink is
// held in the search's clause list rather than pushed into the leaf's
// Filter (partitionConjunctsForJoinPlanning), so relConsiderParallel never
// sees it — yet in PG a qual referencing only this rel IS one of its
// baserestrictinfo, and a correlated SubPlan in it (outer PARAM_EXECs, so
// `subplan->parallel_safe` is false) makes the rel parallel-restricted. TPC-DS
// Q41's `(SubPlan 1) > 0` on `item i1` ran in a Parallel Seq Scan; PG scans
// it serially (M0146-0005dh).
func heldBaseQualsParallelSafe(clauses []*restrictInfo, relids RelSet, cat catalog.Catalog) bool {
	for _, ri := range clauses {
		if ri == nil || ri.relids == 0 || !relsSubset(ri.relids, relids) {
			continue
		}
		if !isParallelSafeExpr(ri.clause, cat) {
			return false
		}
	}
	return true
}

// ParallelSafeForPath is the value `create_*_path` stamps on a childless path
// of this rel: `pathnode->parallel_safe = rel->consider_parallel`
// (pathnode.c, every scan constructor). Paths with children AND their
// children's flags in (`parallelSafeWith`).
func (rel *RelOptInfo) ParallelSafeForPath() bool {
	return rel != nil && rel.ConsiderParallel
}

// parallelSafeWith is the join/wrapper form of the stamp:
// `joinrel->consider_parallel && outer_path->parallel_safe &&
// inner_path->parallel_safe` (create_hashjoin_path, pathnode.c:2740; the
// nestloop and mergejoin constructors are identical). A wrapper over ONE
// child (Sort, Memoize, BitmapHeap over its index child) is the same rule
// with one child.
func parallelSafeWith(rel *RelOptInfo, children ...*Path) bool {
	if !rel.ParallelSafeForPath() {
		return false
	}
	for _, c := range children {
		if c == nil || !c.ParallelSafe {
			return false
		}
	}
	return true
}

// relConsiderParallel is the per-rel body of set_rel_consider_parallel: the
// rtekind switch (allpaths.c:604-737) over what the search leaf IS, then the
// baserestrictinfo and reltarget walks (:748-759). `leaf` is what
// buildInitialRels was handed for the FROM item — a scan under its LeafLocal
// Filter wrappers, or a whole planned subtree for a subquery / CTE / SRF.
func relConsiderParallel(leaf Node, tbl *catalog.Table, cat catalog.Catalog) bool {
	if leaf == nil {
		return false
	}
	// Peel the local-qual wrappers: they are `baserestrictinfo`, checked
	// below, and what sits under them decides the rtekind arm.
	var quals []Expr
	base := leaf
	for {
		f, ok := base.(*Filter)
		if !ok || f.Child == nil {
			break
		}
		quals = append(quals, f.Predicate)
		base = f.Child
	}
	switch x := base.(type) {
	case *SetOp:
		if !appendRelConsiderParallel(x, cat) {
			return false
		}
	case *ForeignScan:
		// No IsForeignScanParallelSafe.
		return false
	case *SeqScan:
		// RTE_RELATION: temp is parallel-restricted (:610-622), and goopg's
		// virtual catalog relations are backed by per-leader callbacks
		// (tableIsUnsafeForParallel). A TABLESAMPLE pushes down when the
		// method and its arguments are safe (:628-635); both of goopg's
		// methods (bernoulli, system) are PROPARALLEL_SAFE upstream.
		if tableIsUnsafeForParallel(x.Table) {
			return false
		}
		if x.TableSample != nil {
			for _, a := range x.TableSample.Args {
				if !isParallelSafeExpr(a, cat) {
					return false
				}
			}
			if x.TableSample.Repeatable != nil && !isParallelSafeExpr(x.TableSample.Repeatable, cat) {
				return false
			}
		}
	case *IndexScan:
		// The leaf keeps its predicate in Key/Keys/LowKey/HighKey/SAOPKeys,
		// not in a Filter wrapper, so `quals` never sees it. Review
		// finding: `WHERE id = nextval('s')` as an index key must clear the
		// rel too, or the rel's ConsiderParallel flows into join rels and
		// stamps their paths safe.
		if tableIsUnsafeForParallel(x.Table) {
			return false
		}
		if !exprsParallelSafe(cat, x.Key, x.LowKey, x.HighKey) ||
			!exprListParallelSafe(cat, x.Keys) || !exprListParallelSafe(cat, SAOPProbeExprs(x.SAOPKeys, x.SAOPTail)) ||
			!exprListParallelSafe(cat, x.RangePrefix) {
			return false
		}
	case *IndexOnlyScan:
		if tableIsUnsafeForParallel(x.Table) {
			return false
		}
		if !exprsParallelSafe(cat, x.Key, x.LowKey, x.HighKey) ||
			!exprListParallelSafe(cat, x.Keys) || !exprListParallelSafe(cat, SAOPProbeExprs(x.SAOPKeys, x.SAOPTail)) {
			return false
		}
	case *TidScan:
		if tableIsUnsafeForParallel(x.Table) || !exprListParallelSafe(cat, x.TidQuals) {
			return false
		}
	case *BitmapHeapScan:
		if tableIsUnsafeForParallel(x.Table) {
			return false
		}
		if !exprListParallelSafe(cat, x.BitmapQual) {
			return false
		}
		// The bitmap-producing subtree may hold index scans with their own
		// keys; the subtree walk checks them.
		if x.Outer != nil && !subtreeHasNoParallelHazard(x.Outer, cat) {
			return false
		}
	case *CTEScan:
		// RTE_CTE: "CTE tuplestores aren't shared among parallel workers, so
		// we force all CTE scans to happen in the leader" (:706-718). An
		// inlined CTE is no CTE scan upstream: inline_cte turns the reference
		// into an RTE_SUBQUERY, whose arm is the planned-subtree one below
		// (M0146-0231).
		if !x.Inlined() || x.Child == nil || !subtreeHasNoParallelHazard(x.Child, cat) {
			return false
		}
	case *MaterializedCTEScan:
		return false
	case *Values:
		// RTE_VALUES: the lists must be parallel-safe (:697-702).
		for _, row := range x.Rows {
			for _, e := range row {
				if !isParallelSafeExpr(e, cat) {
					return false
				}
			}
		}
	case *UserSrfScan:
		// RTE_FUNCTION: `is_parallel_safe(rte->functions)` (:685-689) — the
		// routine's own proparallel plus its arguments.
		if !routineIsParallelSafe(x.Routine) {
			return false
		}
		for _, a := range x.Args {
			if !isParallelSafeExpr(a, cat) {
				return false
			}
		}
	case *GenerateSeries, *GenerateSubscripts, *FromUnnest:
		// Builtin SRFs are PROPARALLEL_SAFE; their arguments are checked as
		// part of the expression walk below only when they are quals, so
		// walk them here. The three carry their arguments differently and
		// none is a qual, so the conservative reading is "safe unless a
		// qual says otherwise" — the same as PG, whose generate_series is
		// 's'.
	case *ScalarFuncScan:
		// RTE_FUNCTION over a scalar routine (`FROM myfunc()`): the routine's
		// proparallel and its arguments, exactly as the SRF arm. Review
		// finding: this used to fall to the default arm, whose subtree walk
		// saw no children and read that as "nothing unsafe".
		if !isParallelSafeExpr(x.Func, cat) {
			return false
		}
	case *PgInputErrorInfo, *PgGetPublicationTables, *PgGetSequenceData, *PgWalSummaryContents,
		*PgAvailableWalSummaries, *PgGetCatalogForeignKeys,
		*PgPartitionTree, *PgOptionsToTable:
		// Catalog SRFs backed by the same leader-only callbacks a worker
		// context nils (the hazard tableIsUnsafeForParallel refuses for
		// virtual relations). PG's RTE_TABLEFUNC / RTE_NAMEDTUPLESTORE
		// analogues are unsafe too (allpaths.c:720-730).
		return false
	default:
		// A planned subtree — subquery-in-FROM, set operation, a searched
		// sub-problem re-entering as a leaf. RTE_SUBQUERY (:641-677) is
		// parallel-safe unless it needs a LIMIT/OFFSET ("no guarantee that
		// the row order will be fully deterministic"); the subquery's OWN
		// paths then decide, which goopg cannot ask a built Node, so the
		// closest reading is the post-pass's safety walk over the subtree —
		// the same refusals a worker would hit. A Limit anywhere below is
		// `limit_needed`.
		if !subtreeHasNoParallelHazard(base, cat) {
			return false
		}
	}
	// baserestrictinfo (:748): anything parallel-restricted in the rel's own
	// quals gives up on the rel — "postponing application of the restricted
	// quals until we're above all the parallelism … might be tricky".
	for _, q := range quals {
		if !isParallelSafeExpr(q, cat) {
			return false
		}
	}
	// reltarget (:756): a scan leaf emits bare columns, which are safe; the
	// Project a subquery leaf carries is checked by the subtree walk above.
	return true
}

// subtreeHasNoParallelHazard is the subquery arm's reading of "does this
// subquery have parallel-safe paths": no node a worker cannot run
// (`subtreeHasUnsafeNode` — LockRows, temp / virtual relations), no Limit
// (`limit_needed`, allpaths.c:670), and — review finding — no
// parallel-unsafe EXPRESSION anywhere in the body, which is what PG gets for
// free because the subquery's own paths carry `parallel_safe` derived from
// their targets and quals. `FROM (SELECT nextval('s'), x FROM big) q` was
// being marked safe on node kinds alone.
//
// The walk FAILS CLOSED on a node it does not enumerate. It used to descend
// through `parallelChildren`, which answers "no children" for anything it
// does not model, and the SAFETY reading of "no children" is "nothing
// unsafe below" — the opposite of conservative. A WindowAgg, SetOp,
// Memoize or SubqueryScan hiding a temp table or a LockRows therefore
// passed. Now an unmodelled node refuses the whole subquery; the cost is a
// partial path not generated, which is the pre-C-19 regime for that rel.
func subtreeHasNoParallelHazard(n Node, cat catalog.Catalog) bool {
	if subtreeHasUnsafeNode(n) {
		return false
	}
	ok := true
	var walk func(Node)
	walk = func(cur Node) {
		if cur == nil || !ok {
			return
		}
		switch x := cur.(type) {
		case *Limit:
			ok = false
			return
		case *Project:
			if !exprListParallelSafe(cat, x.Targets) {
				ok = false
				return
			}
		case *Filter:
			if !isParallelSafeExpr(x.Predicate, cat) {
				ok = false
				return
			}
		case *Join:
			if x.Predicate != nil && !isParallelSafeExpr(x.Predicate, cat) {
				ok = false
				return
			}
		case *Aggregate:
			if !exprListParallelSafe(cat, x.GroupExprs) {
				ok = false
				return
			}
			for i := range x.Aggs {
				a := &x.Aggs[i]
				if !exprsParallelSafe(cat, a.Arg, a.Arg2) || !exprListParallelSafe(cat, a.ExtraArgs) {
					ok = false
					return
				}
			}
		case *Sort, *Distinct, *DistinctOn, *Gather, *LockRows, *NestedLoopIndexJoin, *BitmapHeapScan:
			// Enumerated by parallelChildren; no expression channel of
			// their own that a worker could not evaluate (LockRows is
			// refused by subtreeHasUnsafeNode above).
		case *SubqueryScan:
			// M0146-0201: the "Subquery Scan on <alias>" label has no
			// expression channel of its own — parallelChildren and every
			// stamp/splice sibling already treat it as a pass-through
			// (M0146-0005w). PG's SubqueryScanPath is parallel_safe
			// when the rel may be considered and its subpath is
			// (create_subqueryscan_path), so the walk descends. Refusing
			// it marked TPC-H Q18's ANY_subquery rel unsafe and left the
			// whole join tree without partial paths.
		case *GatherMerge, *IncrementalSort, *Memoize:
			// M0146-0231: pass-throughs parallelChildren does not enumerate.
			// None has an expression channel a worker could not evaluate (a
			// Memoize's cache keys are the inner's parameter values); what
			// decides a subquery rel is what lies beneath. RTE_SUBQUERY's
			// consider_parallel does not read the subquery's paths at all
			// (allpaths.c) — a Gather Merge among them makes that path
			// parallel-unsafe, not the rel (planHasGatherNode).
			for _, c := range legacyDisplayChildren(cur) {
				walk(c)
			}
			return
		case *ForeignScan:
			ok = false
			return
		case *SeqScan, *IndexScan, *IndexOnlyScan, *Values, *GenerateSeries,
			*GenerateSubscripts, *FromUnnest, *UserSrfScan, *CTEScan,
			*MaterializedCTEScan, *ScalarFuncScan:
			// A leaf: its own classification is the base-rel arm's job
			// (relConsiderParallel), which a planned subtree's leaves went
			// through when THEIR rels were classified. A leaf that reaches
			// here as a subquery body is re-checked as a rel by the caller's
			// arm, so nothing is lost by stopping.
			return
		default:
			// Unmodelled — WindowAgg, SetOp, Memoize, OrdinalityWrap,
			// RowsFrom, the Pg* SRFs, anything future. Refuse.
			ok = false
			return
		}
		for _, c := range parallelChildren(cur) {
			walk(c)
		}
	}
	walk(n)
	return ok
}

// exprsParallelSafe / exprListParallelSafe are isParallelSafeExpr over a
// variadic / slice of possibly-nil expressions.
func exprsParallelSafe(cat catalog.Catalog, es ...Expr) bool {
	for _, e := range es {
		if e != nil && !isParallelSafeExpr(e, cat) {
			return false
		}
	}
	return true
}

func exprListParallelSafe(cat catalog.Catalog, es []Expr) bool {
	for _, e := range es {
		if e != nil && !isParallelSafeExpr(e, cat) {
			return false
		}
	}
	return true
}

// joinrelConsiderParallel is build_join_rel's propagation (relnode.c:829-845):
//
//	if (inner_rel->consider_parallel && outer_rel->consider_parallel &&
//	    is_parallel_safe(root, (Node *) restrictlist) &&
//	    is_parallel_safe(root, (Node *) joinrel->reltarget->exprs))
//	    joinrel->consider_parallel = true;
//
// A join rel's target is the concatenation of its inputs' columns (bare
// Vars), so the last conjunct is vacuous here.
func joinrelConsiderParallel(s *searchCtx, rel1, rel2 *RelOptInfo, clauses []*restrictInfo) bool {
	if s == nil || !s.parallelModeOK || !rel1.ConsiderParallel || !rel2.ConsiderParallel {
		return false
	}
	return firstParallelUnsafeClause(clauses, s.cat) < 0
}

// firstParallelUnsafeClause is the clause-walk half of
// joinrelConsiderParallel, extracted so R54 Step-0's admission record names
// the failing clause through the SAME predicate the verdict uses — a separate
// walk here would be a second implementation that could disagree with the
// flag. Returns the first failing index, or -1 when every clause is safe.
// Behaviour of the caller is unchanged: the loop above is this predicate.
func firstParallelUnsafeClause(clauses []*restrictInfo, cat catalog.Catalog) int {
	for i, ri := range clauses {
		if ri == nil || !isParallelSafeExpr(ri.clause, cat) {
			return i
		}
	}
	return -1
}

// isParallelSafeExpr is `is_parallel_safe` (clauses.c:706) reduced to the
// hazards goopg's expression language can carry: `max_parallel_hazard_walker`
// (clauses.c:774) reports PARALLEL_UNSAFE / RESTRICTED for
//
//   - a function whose proparallel is not 's' (user routines default to 'u',
//     as in CREATE FUNCTION; builtins from the restricted table below);
//   - a SubPlan (:857) — every sublink form here; the exprwalk `scopeVeto`
//     policy ABORTS on them, which is exactly the answer;
//   - a PARAM_EXEC Param (:894) — an outer-scope reference or an executor
//     parameter, both of which only the leader can supply;
//   - an expression type the walker does not enumerate: fail-closed, the
//     walker's own rule.
//
// Everything else (Vars, Consts, operators, casts, CASE, IS NULL, …) is safe.
// Operators are functions too and PG checks the underlying proc; goopg's
// builtin operators are all parallel-safe, so BinaryOp / UnaryOp pass.
func isParallelSafeExpr(e Expr, cat catalog.Catalog) bool { return parallelSafeExpr(e, cat, false) }

// parallelSafeExpr is isParallelSafeExpr. With bound, the values that e reads from an
// outer row come from a nested loop that the same worker runs.
func parallelSafeExpr(e Expr, cat catalog.Catalog, bound bool) bool {
	if e == nil {
		return true
	}
	safe := true
	ok := walkExprRefs(e, scopeSignal, exprVisitor{
		Visit: func(x Expr) bool {
			if !safe {
				return false
			}
			// is_parallel_safe's safe_param_ids (clauses.c): an initplan's
			// output Param is parallel-safe, because the leader evaluates
			// the initplan and ships the value to the workers. Its body is
			// not part of this scope, so it is not judged here (M0146-0192).
			if sq, isSQ := x.(*SubqueryExpr); isSQ && InitPlanEvaluatedByLeader(sq) {
				return false
			}
			switch v := x.(type) {
			case *FuncCall:
				if !funcCallIsParallelSafe(v, cat) {
					safe = false
				}
			case *OuterColumnRef:
				safe = safe && bound
			case *ExecParamRef:
				safe = false
			}
			// A multi-assignment row subquery stays restricted: only the
			// plain SubPlan forms are judged by their plan (OnScope below).
			if safe {
				if slots, ok := exprChildSlots(nil, x); ok {
					for _, sl := range slots {
						if sl.kind == slotSubqRow {
							safe = false
							break
						}
					}
				}
			}
			return safe
		},
		// max_parallel_hazard_walker's SubPlan arm (clauses.c): a SubPlan
		// is restricted unless its plan is parallel_safe; the test
		// expression (the operand) is walked as usual by the Visit above.
		// M0146-0002f.
		OnScope: func(p Node) {
			if safe && !subPlanParallelSafe(p, cat) {
				safe = false
			}
		},
		OnUnknown: func(Expr) { safe = false },
	})
	return ok && safe
}

// gatherPushableConjunct reports whether a restriction may be moved below a
// Gather, i.e. evaluated inside the workers. PG only ever places a qual there
// when it is parallel-safe: a rel whose restrictinfo is not is_parallel_safe
// gets consider_parallel = false (set_rel_consider_parallel, allpaths.c), so
// no partial path — and no Gather — ever sits beneath it. The qual pushdown
// passes run without a catalog, so this is isParallelSafeExpr with a nil
// catalog plus a fail-closed rule for the one thing a nil catalog cannot
// judge: a function that is not a builtin (a user routine's proparallel is
// unknown here) keeps the conjunct above the Gather. A SubPlan whose body
// holds its own Gather is caught by isParallelSafeExpr (TPC-DS Q10's
// EXISTS-over-Parallel-Hash-Join quals were planted under the statement's
// Gather, nesting parallel plans inside workers — M0146-0005aq).
func gatherPushableConjunct(c Expr) bool {
	if !isParallelSafeExpr(c, nil) {
		return false
	}
	builtinOnly := true
	enumerated := WalkExprHostScope(c, func(x Expr) {
		fc, ok := x.(*FuncCall)
		if !ok {
			return
		}
		bare := fc.Name
		if i := strings.LastIndexByte(bare, '.'); i >= 0 {
			bare = bare[i+1:]
		}
		if !catalog.IsBuiltinProcName(bare) {
			builtinOnly = false
		}
	})
	return enumerated && builtinOnly
}

// subPlanParallelSafe is make_subplan's `splan->parallel_safe`: the
// subquery's plan is parallel-safe as a whole. A correlated body is not —
// its outer references are PARAM_EXEC Params, parallel-restricted unless
// an initplan supplies them — and neither is a body holding a Gather, a CTE
// or worktable scan, a row lock, a temp or virtual relation, or any
// parallel-restricted expression (nested SubPlans recurse through
// isParallelSafeExpr). Unenumerated node kinds fail closed.
//
// The executor evaluates such a SubPlan inside the worker: sublink result
// caches and hashed probe sets live on the worker's own Context
// (NewWorkerContext creates them empty), and the plan itself is read-only.
func subPlanParallelSafe(n Node, cat catalog.Catalog) bool {
	if n == nil || subtreeHasUnsafeNode(n) {
		return false
	}
	ok := true
	var walk func(Node)
	walk = func(cur Node) {
		if cur == nil || !ok {
			return
		}
		switch x := cur.(type) {
		case *SeqScan:
			ok = !tableIsUnsafeForParallel(x.Table)
		case *IndexScan:
			ok = !tableIsUnsafeForParallel(x.Table)
		case *IndexOnlyScan:
			ok = !tableIsUnsafeForParallel(x.Table)
		case *BitmapHeapScan:
			ok = !tableIsUnsafeForParallel(x.Table)
		case *TidScan:
			ok = !tableIsUnsafeForParallel(x.Table)
		case *Project, *Filter, *Join, *NestedLoopIndexJoin, *Aggregate, *Sort,
			*Distinct, *DistinctOn, *Limit, *Values:
		default:
			ok = false
		}
		if !ok {
			return
		}
		kids, known := planChildNodes(cur)
		if !known {
			ok = false
			return
		}
		for _, k := range kids {
			walk(k)
		}
	}
	walk(n)
	if !ok {
		return false
	}
	walkPlanExprs(n, func(e Expr) {
		if ok && !isParallelSafeExpr(e, cat) {
			ok = false
		}
	})
	return ok
}

// funcCallIsParallelSafe resolves one call: a user routine by name through the
// catalog (any parallel-unsafe overload refuses — the search does not resolve
// overloads, so it must not guess), else a builtin against the restricted
// table. A name the catalog cannot answer and the table does not list is a
// builtin, and PG's builtins are overwhelmingly 's'.
func funcCallIsParallelSafe(fc *FuncCall, cat catalog.Catalog) bool {
	if fc == nil {
		return true
	}
	name := strings.ToLower(fc.Name)
	// Strip a schema qualifier before the builtin lookup: `pg_catalog.nextval`
	// must hit the table the same as `nextval` (review finding).
	bare := name
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		bare = name[i+1:]
	}
	if parallelRestrictedBuiltins[bare] {
		return false
	}
	if fc.RoutineOID == 0 {
		// Not bound yet (BindFuncCall): it could be any of them.
		return DispatchesByName(bare) || cat == nil || cat.Routines() == nil || !cat.Routines().HasName(bare)
	}
	return routineIsParallelSafe(fc.Routine(cat))
}

// routineIsParallelSafe reads `proparallel`. CREATE FUNCTION's default is
// UNSAFE ('u'), and goopg stores the unset value as "" (routines.go:80), so
// only an explicit 's' passes.
func routineIsParallelSafe(r *catalog.Routine) bool {
	return r != nil && r.Parallel == "s"
}

// parallelRestrictedBuiltins lists the builtin functions whose upstream
// `proparallel` is 'r' or 'u' and that a WHERE clause plausibly names: the
// sequence functions (nextval/currval/setval/lastval — 'u'), transaction and
// backend introspection ('r': they read leader-only state), advisory locks
// ('r'), and set_config/pg_notify ('r'/'u'). The list is a transcription of
// pg_proc.dat's non-'s' entries filtered to those goopg implements; a
// builtin missing from it is treated as 's', which is the value all but ~200
// of PG's ~3000 builtins carry.
var parallelRestrictedBuiltins = map[string]bool{
	"nextval": true, "currval": true, "setval": true, "lastval": true,
	"txid_current": true, "txid_current_if_assigned": true, "txid_status": true,
	"pg_current_xact_id": true, "pg_current_xact_id_if_assigned": true, "pg_xact_status": true,
	"pg_current_snapshot": true, "txid_current_snapshot": true,
	"pg_backend_pid": true, "pg_stat_get_activity": true, "pg_stat_get_backend_pid": true,
	"pg_advisory_lock": true, "pg_advisory_unlock": true, "pg_advisory_lock_shared": true,
	"pg_advisory_unlock_shared": true, "pg_advisory_unlock_all": true,
	"pg_try_advisory_lock": true, "pg_try_advisory_lock_shared": true,
	"pg_advisory_xact_lock": true, "pg_advisory_xact_lock_shared": true,
	"pg_try_advisory_xact_lock": true, "pg_try_advisory_xact_lock_shared": true,
	"set_config": true, "pg_notify": true, "pg_listening_channels": true,
	"pg_cursor": true, "pg_prepared_statement": true, "pg_get_viewdef": true,
	"currtid2": true, "pg_export_snapshot": true, "pg_log_backend_memory_contexts": true,
	"pg_sleep": true, "pg_sleep_for": true, "pg_sleep_until": true,
	// 'r' in pg_proc.dat (:3488-3507): a worker drawing its own stream gives
	// "different rows per run", the canonical parallel wrong answer. Review
	// finding — these were missing.
	"random": true, "random_normal": true, "setseed": true,
}

// addBaseRelPartialPaths is `create_plain_partial_paths` (allpaths.c:806) for
// every initial rel that is a plain relation: the protocol step
// set_plain_rel_pathlist (:768) runs right after the serial seq scan and
// before create_index_paths, gated on `rel->consider_parallel &&
// required_outer == NULL` (:783). C-19b.
//
// The page count is `rel->pages` — `baseRelPages`, the same figure every
// index producer in this search prices against — so a partial scan and the
// serial scans it will one day compete with share one page model. The
// post-pass (`computeParallelWorkers`) reads a LIVE smgr block count instead;
// C-19h reconciles the two when the post-pass retires, and until then the
// two can disagree only in the worker count of a path nothing consumes.
func (s *searchCtx) addBaseRelPartialPaths() {
	if s == nil || !s.parallelModeOK || len(s.joinrels) < 2 {
		sub := "nrels"
		if s == nil {
			sub = "s-nil"
		} else if !s.parallelModeOK {
			sub = "mode"
		}
		tracePVetoCtx(s, "base", 0, 0, 0, "B1", "sub="+sub)
		return
	}
	for i, rel := range s.joinrels[1] {
		if !rel.ConsiderParallel || i >= len(s.relInfos) {
			sub := "no-relinfo"
			if rel != nil && !rel.ConsiderParallel {
				sub = "cp"
			}
			// Leaf kind is available pre-sizing (workers= is not — sizing
			// is what this veto precedes — so B2 carries sub+leaf while B1,
			// which fires before the loop with no rel in scope, stays
			// sub-only). The nil guard is structural: traceRelids above is
			// nil-safe but a field read on a nil rel would not be.
			leaf := "other"
			if rel != nil {
				leaf = traceLeafKind(rel.baseLeaf)
			}
			tracePVetoCtx(s, "base", traceRelids(rel), 0, 0, "B2", "sub="+sub+" leaf="+leaf)
			continue
		}
		tbl := s.relInfos[i].table
		scan, ok := leafBaseScan(rel.baseLeaf).(*SeqScan)
		if !ok || tbl == nil || scan.Table == nil {
			// Only RTE_RELATION leaves get a plain partial path; an index or
			// bitmap leaf is the legacy rule-based planner's choice standing
			// in for the relation, and a subtree leaf is not a relation.
			sub := "not-seq"
			if ok && tbl == nil {
				sub = "nil-tbl"
			} else if ok {
				sub = "nil-scan-table"
			}
			tracePVetoCtx(s, "base", traceRelids(rel), 0, 0, "B3", "sub="+sub+" leaf="+traceLeafKind(rel.baseLeaf))
			continue
		}
		// WORKER COUNT is sized on `baserel->pages` proper — baseRelPages,
		// the physical-size figure every index producer in this search
		// reads (pathbitmap.go:49, pathparamindex.go:274) and the closest
		// the path model has to the post-pass's live block count.
		relTuples := float64(s.relInfos[i].baseRows)
		if relTuples < 1 {
			relTuples = 1
		}
		workers := computeParallelWorkerForRel(s.cp, baseRelPages(tbl, relTuples), tableParallelWorkersReloption(tbl))
		if workers <= 0 {
			tracePVetoCtx(s, "base", traceRelids(rel), 0, 0, "B4", "leaf="+traceLeafKind(rel.baseLeaf)+" workers="+strconv.Itoa(workers))
			continue
		}
		// COST is priced on the SAME inputs the serial seq scan of this rel
		// was priced on — `baseSeqScanCostInputs` is the one resolver both
		// call — so the partial path is exactly "the serial scan with its
		// CPU share divided", which is the relationship C-19d's
		// Gather-vs-serial comparison must see. Those inputs are now
		// `baserel->pages` / `baserel->tuples` at both sites, so the CPU
		// term the divisor divides counts tuples SCANNED while
		// `addPartialSeqScanPath` keeps `rel.Rows` for what CROSSES the
		// Gather — PG's two row counts, and hence PG's crossover (ledger
		// `c19-baserel-scan-priced-on-output-rows`).
		pages, tuples, numQualOps := baseSeqScanCostInputs(s.relInfos[i], rel.baseLeaf, rel.Rows, rel.Width)
		addPartialSeqScanPath(rel, s.cp, pages, tuples, numQualOps, workers)
		tracePVetoCtx(s, "base", traceRelids(rel), 0, 0, "admitted", "leaf="+traceLeafKind(rel.baseLeaf)+" workers="+strconv.Itoa(workers))
	}
}

// computeParallelWorkerForRel is `compute_parallel_worker` (allpaths.c:4274)
// with `index_pages = -1`, the create_plain_partial_paths call. It is the
// PATH-MODEL twin of `computeParallelWorkers` (parallel.go): the same log3
// ladder over min_parallel_table_scan_size, capped by
// max_parallel_workers_per_gather, with the table's parallel_workers
// reloption winning outright. `reloptionWorkers` is 0 when unset (goopg's
// ParallelWorkersSet convention; PG's -1).
//
// The post-pass twin stays until P5-08 retires it; the arithmetic is kept
// identical on purpose so the two answer the same number for the same
// relation, which is what lets C-19d's Gather paths be compared against the
// post-pass's placement while both exist.
func computeParallelWorkerForRel(cp costParams, heapPages int64, reloptionWorkers int) int {
	return computeParallelWorker(cp, float64(heapPages), -1, reloptionWorkers)
}

// computeParallelWorker is `compute_parallel_worker` (allpaths.c:4274) in
// full: BOTH the heap-pages and the index-pages arms. A negative page count
// means "not applicable" (upstream's -1): create_plain_partial_paths passes
// (rel->pages, -1); cost_index's partial arm passes (rand_heap_pages,
// index_pages) for a plain index scan and (-1, index_pages) for an index-only
// scan, "because the number of heap pages we fetch might be so small as to
// effectively rule out parallelism, which we don't want to do" (costsize.c).
//
// Either applicable count below its threshold — min_parallel_table_scan_size
// for the heap, min_parallel_index_scan_size for the index — returns 0 (:4300,
// the RELOPT_BASEREL case; an appendrel member's search sets
// cp.otherMemberRel and skips it, M0146-0132). Each
// applicable count then climbs its own log3 ladder and, when both apply, the
// SMALLER of the two answers wins (:4344). C-19c.
func computeParallelWorker(cp costParams, heapPages, indexPages float64, reloptionWorkers int) int {
	maxWorkers := cp.maxParallelWorkersPerGather
	var workers int
	if reloptionWorkers > 0 {
		workers = reloptionWorkers
	} else {
		// M0146-0132: `rel->reloptkind == RELOPT_BASEREL` — an appendrel
		// member (RELOPT_OTHER_MEMBER_REL) skips the cutoff and climbs the
		// ladder from one worker, so TPC-DS Q5's ~721-page catalog_returns
		// member gets PG's Parallel Seq Scan under the Parallel Append.
		if !cp.otherMemberRel &&
			((heapPages >= 0 && heapPages < float64(cp.minParallelTableScanBlocks)) ||
				(indexPages >= 0 && indexPages < float64(cp.minParallelIndexScanBlocks))) {
			return 0
		}
		if heapPages >= 0 {
			workers = parallelWorkerLadder(heapPages, cp.minParallelTableScanBlocks)
		}
		if indexPages >= 0 {
			indexWorkers := parallelWorkerLadder(indexPages, cp.minParallelIndexScanBlocks)
			if workers > 0 {
				workers = min(workers, indexWorkers)
			} else {
				workers = indexWorkers
			}
		}
	}
	// "In no case use more than max_workers" (:4356).
	if workers > maxWorkers {
		workers = maxWorkers
	}
	return workers
}

// parallelWorkerLadder is the log3 ladder both arms of compute_parallel_worker
// share (:4318-4331, :4335-4343): one worker, plus one for every factor of
// three the page count exceeds the threshold by. Upstream compares against
// `(BlockNumber) (threshold * 3)`, an integer, so the page count is compared
// as a whole number here too.
func parallelWorkerLadder(pages float64, minBlocks int64) int {
	threshold := minBlocks
	if threshold < 1 {
		threshold = 1
	}
	workers := 1
	for pages >= float64(threshold*3) {
		workers++
		threshold *= 3
		if threshold > (1<<31-1)/3 { // INT_MAX / 3, upstream's overflow break
			break
		}
	}
	return workers
}

// addPartialSeqScanPath adds the partial seq scan `create_seqscan_path(root,
// rel, NULL, parallel_workers)` builds for create_plain_partial_paths: the
// serial scan's shape with `parallel_workers > 0`, priced by cost_seqscan's
// parallel arm. A partial path is always parallel-safe (`parallel_safe =
// rel->consider_parallel`, and the caller has checked the rel).
func addPartialSeqScanPath(rel *RelOptInfo, cp costParams, relPages int64, relTuples, numQualOps float64, workers int) {
	cost, rows := costParallelSeqscan(cp, relPages, relTuples, rel.Rows, numQualOps, workers)
	tgt, tgtKnown := scanPathTarget(rel)
	addPartialPath(rel, &Path{
		Kind: PathSeqScan,
		Rel:  rel,
		Rows: rows,
		Cost: cost,
		// B-17d: `path->disabled_nodes = enable_seqscan ? 0 : 1`
		// (costsize.c:356) — the partial scan counts the flag too.
		DisabledNodes:   disabledNodesFor(!cp.enableSeqScan),
		ParallelSafe:    true,
		ParallelWorkers: workers,
		Target:          tgt,
		TargetKnown:     tgtKnown,
	}, "scan.seq.partial")
}

// InitPlanEvaluatedByLeader reports whether a scalar sublink is an initplan
// whose value the leader computes once and hands to parallel workers, as
// ExecInitParallelPlan does with a Gather's initParam (execParallel.c). PG
// lists such an initplan's output Param in is_parallel_safe's safe_param_ids
// (clauses.c), so a qual comparing against it may run inside the workers
// (TPC-H Q22's `c_acctbal > (InitPlan 1).col1`).
//
// Only an uncorrelated EXPR sublink qualifies, and the test is
// fail-closed. The flag must be set, there is no PARAM_EXEC binding, and it
// is not the min/max rewrite's param initplan. The body must also hold no
// outer reference or PARAM_EXEC read at any depth, since the IsNonCorrelated
// flag's walker does not descend into nested sublinks. The executor's
// worker launch (prepareWorkerInitPlans) evaluates exactly the sublinks
// this predicate admits, so the two sides cannot disagree.
func InitPlanEvaluatedByLeader(sq *SubqueryExpr) bool {
	// A ROWCOMPARE sublink yields a row, which the leader's initplan
	// hand-off (one Datum per sublink) cannot carry; it stays
	// parallel-restricted (P0-E16).
	if sq == nil || sq.Plan == nil || !sq.IsNonCorrelated || sq.ParamInitPlan || sq.RowCompare ||
		len(sq.ParParam) > 0 || len(sq.Args) > 0 || planHasOuterRef(sq.Plan) {
		return false
	}
	readsParam := false
	walkPlanExprsDeep(sq.Plan, 0, func(e Expr, _ int) {
		switch e.(type) {
		case *ExecParamRef, *OuterColumnRef:
			readsParam = true
		}
	})
	return !readsParam
}

// planHasGatherNode reports whether a Gather or Gather Merge sits anywhere in
// n's own plan level — the question PG answers with the path's parallel_safe
// flag, which create_gather_path and create_gather_merge_path set false and
// every path above one inherits (M0146-0231). A kept CTE's body is another
// level (an initPlan) and is not entered; an inlined CTE's body is this
// level's subquery and is.
func planHasGatherNode(n Node) bool {
	switch x := n.(type) {
	case nil:
		return false
	case *Gather, *GatherMerge:
		return true
	case *CTEScan:
		return x.Inlined() && planHasGatherNode(x.Child)
	case *MaterializedCTEScan:
		return false
	}
	kids, ok := planChildNodes(n)
	if !ok {
		return false
	}
	for _, k := range kids {
		if planHasGatherNode(k) {
			return true
		}
	}
	return false
}
