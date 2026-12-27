// Cardinality estimation for the v0 planner.
//
// The estimates are deliberately rough — upstream's full cost
// model relies on histograms and MCV lists that v0 doesn't yet
// collect. The aim here is to give the cost-based planner work
// (still in flight) a starting point grounded in real
// per-relation `reltuples` and per-column NDistinct from
// ANALYZE. For now the estimates are surfaced through
// EXPLAIN so operators can verify the math.
//
// Selectivity defaults match upstream when no stats apply:
//
//   - eq predicate: 1 / NDistinct(col), or 0.005 (= 1/200) when
//     NDistinct unavailable. Matches `default_statistics_target`
//     fallback.
//   - inequality / range: 0.333 (1/3) — upstream's
//     DEFAULT_INEQ_SEL.
//   - generic Filter without key shape: 1/3.
//
// See docs/design/0003-0003-statistics-and-cardinality.md.
package optimizer

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

const (
	defaultEqSelectivity      = 0.005
	defaultIneqSelectivity    = 1.0 / 3.0
	defaultGenericSelectivity = 1.0 / 3.0
)

// EstimateRows returns the planner's per-node row-count estimate.
// 0 means "no estimate available" — used by callers that want to
// skip cost-based decisions when stats haven't been collected.
//
// Estimates flow bottom-up: SeqScan reads the catalog's
// TableStats; Filter/Limit/Join/Aggregate/Project/Sort scale
// their children; Values is exact.
// stampedUpperRows is the row count the path search chose for an upper node
// it built (M0146-0005bg): create_distinct_paths sizes the DISTINCT rel with
// estimate_num_groups over its input rel once, and every later reader of
// that node — the set operation above a DISTINCT branch, EXPLAIN — sees that
// number. Re-estimating the lowered node instead groups over whatever the
// lowering put beneath it (a Gather Merge over a per-worker Unique), where
// the variables no longer resolve and the default takes over (TPC-DS Q87:
// 355 and 200 where PG keeps 3260). A per-worker figure is not a whole-node
// count and is not used.
func stampedUpperRows(pc *PlanCost) (int64, bool) {
	c, set := pc.PlanCostInfo()
	if !set || c.PerWorker || c.PlanRows <= 0 {
		return 0, false
	}
	if c.PlanRows < 1 {
		return 1, true
	}
	return int64(c.PlanRows + 0.5), true
}

// limitInputPath is the path a Limit reads, as create_limit_path sees it:
// the first node under child that carries its path's cost, looking through
// goopg's Project wrappers (PG projects on the input path's own tlist, so
// there is no node between them). ok is false when that node is unstamped or
// per-worker.
func limitInputPath(child Node) (PlanCost, bool) {
	for {
		p, isProj := child.(*Project)
		if !isProj || p.Child == nil {
			break
		}
		child = p.Child
	}
	if c, ok := child.(PlanCostCarrier); ok {
		if pc, set := c.PlanCostInfo(); set && !pc.PerWorker && pc.PlanRows > 0 {
			return pc, true
		}
	}
	return PlanCost{}, false
}

// upperInputPathCost is the cost an upper producer seeds from: its input
// path at that path's own cost, as PG's upper rels price cheapest_input_path
// (create_distinct_paths, create_grouping_paths, create_ordered_paths). goopg's
// Project wrapper is not a node there: apply_scanjoin_target_to_paths applies
// the target to the scan/join paths themselves (dummypp). So the stamped
// search node is read through the Projects, as limitInputPath does for
// create_limit_path. The legacy display estimate, which charges a Project per
// row, is only the fallback for an input the search did not build
// (M0146-0210/0211). The found node's own initPlan charge is kept; it is zero
// while upper paths are being priced (chargeInitPlans runs at Plan()'s tail).
func upperInputPathCost(child Node) PlanCost {
	n := child
	for {
		p, isProj := n.(*Project)
		if !isProj || p.Child == nil {
			break
		}
		n = p.Child
	}
	if c, ok := n.(PlanCostCarrier); ok && n != child {
		if pc, set := c.PlanCostInfo(); set && !pc.PerWorker && pc.PlanRows > 0 {
			return withInitPlanCharge(n, pc)
		}
	}
	return legacyDisplayCostOf(child)
}

// limitInputRows is the row count a Limit reads: its input path's rows
// (the count create_limit_path adjusts), else the legacy estimate.
func limitInputRows(child Node) int64 {
	if pc, ok := limitInputPath(child); ok {
		return int64(clampRowEst(pc.PlanRows))
	}
	return EstimateRows(child)
}

func EstimateRows(n Node) int64 {
	switch x := n.(type) {
	case *SeqScan:
		return seqScanRows(x)
	case *ForeignScan:
		return x.EstRelRows
	case *IndexScan:
		// Equality probe → 1 row per call site; a bound-less scan reads the
		// whole relation (M0127-P5.9-h, see indexScanRows).
		// A RangePrefix probe (M0145-0029 slice 2b): its prefix is charged as
		// equalities on the leading columns and its bounds as inequalities —
		// the same accounting as Keys plus a trailing range. Keys and
		// RangePrefix never coexist.
		keys := x.Keys
		if len(keys) == 0 {
			keys = x.RangePrefix
		}
		return indexScanRows(x.Table, x.Index, x.Key, keys, x.LowKey, x.HighKey, x.LowOp, x.HighOp)
	case *IndexOnlyScan:
		// Same two shapes as *IndexScan, and the full-range one is REACHABLE
		// without the join search: planner.go's sort-avoidance rewrite builds
		// an ordered full-range IOS with nil Key/Keys/LowKey/HighKey.
		return indexScanRows(x.Table, x.Index, x.Key, x.Keys, x.LowKey, x.HighKey, x.LowOp, x.HighOp)
	case *Values:
		return int64(x.RowCount())
	case *Filter:
		if _, isJoin := x.Child.(*Join); isJoin {
			// The otherquals of a join of the search: its rows count them.
			if r, ok := stampedUpperRows(&x.PlanCost); ok {
				return r
			}
		}
		child := EstimateRows(x.Child)
		if child <= 0 {
			return 0
		}
		// M0146-0226: set_baserel_size_estimates sizes a restricted rel as
		// clamp_row_est(tuples * selectivity), which ROUNDS (rint). Truncating
		// here sized TPC-DS Q4's year_total scans at 29 / 9 rows where PG says
		// 30 / 10 (1194684 x 0.005^2 = 29.87). applyLocalFilterSelectivity, the
		// search seam's sibling sizing, already rounds.
		return saturateRowEst(clampRowEst(float64(child) * filterSelectivity(x)))
	case *Limit:
		child := limitInputRows(x.Child)
		if child <= 0 {
			if lim, ok := constInt(x.Limit); ok {
				return lim
			}
			return child
		}
		// adjust_limit_rows_costs (M0146-0005bm): OFFSET and an
		// unestimatable LIMIT shape the count too, as in create_limit_path.
		rows, _, _ := adjustLimitRowsCosts(float64(child), 0, 0, limitEstimatesOf(x))
		return int64(rows)
	case *Sort:
		return EstimateRows(x.Child)
	case *IncrementalSort:
		// M0146-0149: cost_incremental_sort's path->rows is its input
		// clamped to two (costsize.c), and the plan node's rows are the
		// path's — the twin of incrementalSortPathOver's Rows.
		if r := EstimateRows(x.Child); r >= 2 {
			return r
		}
		return 2
	case *Project:
		return EstimateRows(x.Child)
	case *Distinct:
		// take2 P1-25: SELECT DISTINCT is a grouping over EVERY output column,
		// so upstream sizes it with estimate_num_groups exactly as it sizes a
		// GROUP BY (create_distinct_paths -> estimate_num_groups, planner.c).
		// goopg passed the child's row count straight through, so a DISTINCT
		// that collapses a million rows to a hundred was costed, and every
		// node above it sized, as if it collapsed nothing.
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		return estimateDistinctRows(x)
	case *DistinctOn:
		// M0127-P5.6-g-ii: another of the pass-through wrappers whose absence
		// zeroes every estimate above it (the M0125-0038 class documented
		// below). Neither this nor `*Distinct` is SIZED — upstream runs
		// `estimate_num_groups` over the DISTINCT clause and goopg does not —
		// which is a ledgered gap, not this arm's business.
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		return estimateDistinctOnRows(x, x.Child)
	case *WindowAgg:
		return EstimateRows(x.Child)
	case *Join:
		// M0146-0009k: a join the search produced carries the joinrel size
		// it chose (stampPlanCost); every node above reads THAT count, as
		// PG's upper paths read subpath->rows (create_sort_path ->
		// cost_sort). estimateJoin is the pre-search estimator: above a
		// searched join it sized TPC-DS Q59's Sort at 4811 rows over a
		// 15-row Hash Join.
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		return estimateJoin(x)
	case *OrdinalityWrap:
		// Pass-through wrapper: appends an ordinal column, row count
		// unchanged (S4a scalar residual rewrite reuses it).
		return EstimateRows(x.Child)
	case *SubqueryScan:
		// M0146-0005w: labelling pass-through — same row count as the
		// subplan it wraps; without this arm every estimate above it
		// zeroed (the M0125-0038 class).
		return EstimateRows(x.Child)
	case *Materialize:
		// M0146-0010: transparent wrapper — same rows as the child.
		return EstimateRows(x.Child)
	case *Aggregate:
		return estimateAggregate(x)
	case *Insert:
		return EstimateRows(x.Source)
	case *Update, *Delete, *DDL, *Transaction, *Checkpoint, *Utility, *Copy:
		return 0
	case *Explain:
		return EstimateRows(x.Child)

	// M0125-0038 (C5): pass-through wrappers. Before these arms existed,
	// any one of them anywhere in a subtree zeroed every estimate above it
	// (child <= 0 propagates as "no estimate"), which is why all 18 plans
	// in the M0125-0026 capture rendered rows=1 on every non-leaf node.
	case *Gather:
		// Total-row estimate; the per-worker division PG shows under a
		// Gather is a cost-model concern (the 0077 line), not a
		// cardinality one. A Gather the path search built carries its
		// path's rows, compute_gather_rows (per-worker rows × the parallel
		// divisor, costsize.c:6625), which create_gather_plan copies into
		// plan_rows; every reader above it sees that count (M0146-0210:
		// TPC-DS Q54's 1 row per worker × 1.7 = 2, which sizes the DISTINCT
		// above it). Re-estimating the child instead reads its per-worker
		// rows.
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		return EstimateRows(x.Child)
	case *GatherMerge:
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		return EstimateRows(x.Child)
	case *LockRows:
		return EstimateRows(x.Child)
	case *Memoize:
		return EstimateRows(x.Child)
	case *CTEScan:
		// Stage-A inlining clones the body per consumer, so Child is this
		// reference's own subtree — its estimate IS this scan's output.
		return EstimateRows(x.Child)
	case *RecursiveUnion:
		return EstimateRows(x.Anchor) + recursiveWorktableFactor*EstimateRows(x.Recursive)
	case *WorkTableScan:
		return x.rows
	case *MaterializedCTEScan:
		return x.rows
	case *CTEDMLPrefix:
		return EstimateRows(x.Body)
	case *Result:
		// A gating Result (M0145-0008o) passes its child's rows through:
		// create_gating_plan copies the gated plan's plan_rows. The childless
		// Result keeps its old "no estimate".
		if x.Child != nil {
			return EstimateRows(x.Child)
		}
	case *SetOp:
		return estimateSetOp(x)
	case *BitmapHeapScan:
		// M0146-0009m: the bitmap path's own rows — its baserel's
		// restricted size, or for a parameterised probe the rows of one call
		// (ppi_rows) — which the search stamped on the node. This arm was
		// missing, so every node sized through EstimateRows over a bitmap
		// heap scan read 0 (a LATERAL Append of bitmap probes: Append 0, the
		// nested loop above it 1 where PG says outer × 75).
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		return bitmapHeapScanRows(x)
	case *TidScan:
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		if x.CurrentOf != "" {
			return 1
		}
		all := &SeqScan{Table: x.Table}
		return scaleByFloat(seqScanRows(all), clauseSelectivity(x.TidQual(), all))
	case *NestedLoopIndexJoin:
		// M0146-0009k: as *Join — the searched size wins.
		if r, ok := stampedUpperRows(&x.PlanCost); ok {
			return r
		}
		return estimateNLIndexJoin(x)
	case *GenerateSeries:
		return generateSeriesRows(x)
	case *UserSrfScan:
		// set_function_size_estimates: a routine without a support function
		// returns its prorows (ROWS clause, else 1000). M0149-0001h1a80.
		if x.Routine != nil && x.Routine.ReturnsSet {
			return int64(routineProRows(x.Routine))
		}
		return 1
	case *FromRegexpSplitToTable:
		return 1000 // its prorows
	case *FromRegexpMatches:
		if x.FlagsExpr != nil {
			return 10
		}
		return 1
	case *FromUnnest:
		// string_to_table has no support function: set_function_size_estimates
		// takes its prorows, 1000 (M0149-0001h1a78f). A plain unnest keeps
		// its existing estimate.
		if x.FuncName != "" {
			return 1000
		}
		// array_unnest_support: estimate_array_length of the argument; the
		// multi-array form returns as many rows as its longest array.
		// M0149-0001h1a80.
		if x.ArrExpr != nil {
			return int64(estimateArrayLength(x.ArrExpr))
		}
		longest := 0
		for _, a := range x.ArrExprs {
			if l := estimateArrayLength(a); l > longest {
				longest = l
			}
		}
		if longest > 0 {
			return int64(longest)
		}
	case *ProjectSet:
		// M0149-0001h1a78a: create_set_projection_path's rows.
		if isSelectListProjectSet(x) {
			return int64(clampRowEst(ProjectSetOwnCost(x).PlanRows))
		}
	}
	return 0
}

// EstimateSeriesRows evaluates generate_series arguments at plan time and
// returns the row count its planner support function computes
// (generate_series_int4_support, _numeric_support, _timestamp_support), or
// false when there is no estimate. The executor registers it, as it does
// EvalConstFunc.
var EstimateSeriesRows func(args []Expr) (float64, bool)

// generateSeriesRows is set_function_size_estimates for generate_series: the
// support function's count when every argument can be estimated, else
// prorows, which is 1000 for every generate_series variant.
func generateSeriesRows(x *GenerateSeries) int64 {
	args := []Expr{x.Start, x.Stop}
	if x.Step != nil {
		args = append(args, x.Step)
	}
	if EstimateSeriesRows != nil && seriesArgsEstimable(args) {
		if rows, ok := EstimateSeriesRows(args); ok {
			return int64(clampRowEst(rows))
		}
	}
	return 1000
}

// seriesArgsEstimable reports whether estimate_expression_value could reduce
// every argument to a constant: literals, casts, operators and plain function
// calls, with no column, parameter or subquery inside.
func seriesArgsEstimable(args []Expr) bool {
	for _, a := range args {
		if !seriesArgEstimable(a) {
			return false
		}
	}
	return true
}

func seriesArgEstimable(e Expr) bool {
	if e == nil {
		return true
	}
	if _, ok := e.(*IntegerConst); ok {
		return true
	}
	if _, ok := e.(*NumericConst); ok {
		return true
	}
	if _, ok := e.(*StringConst); ok {
		return true
	}
	if _, ok := e.(*TypedStringLit); ok {
		return true
	}
	if _, ok := e.(*IntervalLit); ok {
		return true
	}
	if _, ok := e.(*NullConst); ok {
		return true
	}
	if c, ok := e.(*CastExpr); ok {
		return seriesArgEstimable(c.Operand)
	}
	if u, ok := e.(*UnaryOp); ok {
		return seriesArgEstimable(u.Operand)
	}
	if b, ok := e.(*BinaryOp); ok {
		return seriesArgEstimable(b.Left) && seriesArgEstimable(b.Right)
	}
	if f, ok := e.(*FuncCall); ok {
		// estimate_expression_value folds immutable and stable calls only;
		// a volatile or user-defined one keeps prorows.
		if f.Star || f.Distinct || !catalog.IsBuiltinProcName(f.Name) ||
			catalog.FuncNameIsVolatile(f.Name) || catalog.BuiltinProcReturnsSet(f.Name) {
			return false
		}
		return seriesArgsEstimable(f.Args)
	}
	return false
}

// probeIndexKeys returns the index and the bound equality keys of an index
// or bitmap probe (Keys[i] binds Index.Columns[i]; Key binds the first
// column); a nil index for any other node.
func probeIndexKeys(n Node) (*catalog.Index, Expr, []Expr) {
	switch x := n.(type) {
	case *IndexScan:
		return x.Index, x.Key, x.Keys
	case *IndexOnlyScan:
		return x.Index, x.Key, x.Keys
	case *BitmapHeapScan:
		if bi, ok := x.Outer.(*BitmapIndexScan); ok {
			return bi.Index, bi.Key, bi.Keys
		}
	}
	return nil, nil, nil
}

// indexKeyEnforced reports whether conjunct c is `col = key` for an index
// column the probe below already binds to that key. PG keeps such a clause
// only as the scan's index qual — create_indexscan_plan and
// create_bitmap_scan_plan drop it from the qpqual (createplan.c) — so its
// selectivity is in the probe's rows once. goopg's one-relation bypass
// leaves it in a Filter over the probe too, and charging it there again
// squared the restriction: a LATERAL bitmap probe `item = li.id` of 50 rows
// came out at 1 (M0146-0009m).
func indexKeyEnforced(c Expr, idx *catalog.Index, key Expr, keys []Expr) bool {
	if idx == nil {
		return false
	}
	bound := keys
	if len(bound) == 0 && key != nil {
		bound = []Expr{key}
	}
	b, ok := c.(*BinaryOp)
	if !ok || b.Op != parser.OpEq || len(bound) == 0 {
		return false
	}
	for _, side := range [2][2]Expr{{b.Left, b.Right}, {b.Right, b.Left}} {
		cr, ok := side[0].(*ColumnRef)
		if !ok {
			continue
		}
		for i, k := range bound {
			if i < len(idx.Columns) && idx.Columns[i] == cr.Name && exprEqual(k, side[1]) {
				return true
			}
		}
	}
	return false
}

// bitmapHeapScanRows sizes an unstamped bitmap heap scan the way the index
// scan arm sizes its probe: the bitmap index scan's bound keys (a BitmapAnd /
// BitmapOr tree falls back to the whole relation), narrowed by the residual
// Cond.
func bitmapHeapScanRows(x *BitmapHeapScan) int64 {
	var rows int64
	if bi, ok := x.Outer.(*BitmapIndexScan); ok && bi.Index != nil {
		rows = indexScanRows(bi.Table, bi.Index, bi.Key, bi.Keys, bi.LowKey, bi.HighKey, bi.LowOp, bi.HighOp)
	} else if x.Table != nil {
		rows = seqScanRows(&SeqScan{Table: x.Table})
	}
	if rows <= 0 || x.Cond == nil {
		return rows
	}
	return scaleByFloat(rows, clauseSelectivity(x.Cond, x))
}

// filterSelectivity prices a `*Filter`'s Predicate, skipping the conjuncts
// a qual-placement pass duplicated onto a descendant (`Filter.PushedBelow`).
//
// Those conjuncts have ALREADY been charged: the copy hangs on the node it
// was pushed to, and `EstimateRows` of that node scales by it. Charging the
// original here too squares the restriction's selectivity, and it lands on
// the JOIN above — so every join sitting over a filtered scan was
// under-sized by exactly the factor its own scan had already applied. On
// TPC-DS SF0.5 the row-preserving `store_sales ⋈ store` (unique
// `s_store_sk`, 12 rows) came out at 367 128 instead of its left input's
// 726 987 with `d_year > 1999` present, and at 1 439 608 — correct — with
// no restriction at all; PG's same join is 2 583 → 2 465. That collapse is
// what made a nested loop look free over Q47's `v1` CTE (design doc
// leftdeep-joins/09 §5.17).
//
// Splitting the predicate and multiplying is not a different formula from
// the whole-predicate call it replaces: `clauseSelectivity`'s OpAnd arm is
// itself `left * right` under the independence assumption, so an empty
// PushedBelow reproduces the former number exactly.
//
// M0127-P5.6-f-vi.
func filterSelectivity(f *Filter) float64 {
	if f == nil || f.Predicate == nil {
		return 1.0
	}
	// M0146-0005i: a qual PG turns into a WindowAgg run condition leaves the
	// rel's restrictions and carries no selectivity.
	pred := dropWindowRunConditions(f.Predicate, f.Child)
	if pred == nil {
		return 1.0
	}
	idx, key, keys := probeIndexKeys(f.Child)
	if len(f.PushedBelow) == 0 && idx == nil {
		return clauseSelectivity(pred, f.Child)
	}
	sel := 1.0
	kept := make([]Expr, 0, len(splitAnd(pred)))
	for _, c := range splitAnd(pred) {
		if f.pricedBelow(c) || indexKeyEnforced(c, idx, key, keys) {
			continue
		}
		kept = append(kept, c)
	}
	// B-05b: extended statistics over the kept conjuncts first
	// (clauselist_selectivity_ext order); consumed clauses are skipped by
	// the base product below. Empty registry => 1.0 with nothing marked.
	extSel, estimated := statextClauselistSelectivity(kept, f.Child)
	sel *= extSel
	for i, c := range kept {
		if estimated[i] {
			continue
		}
		sel *= clauseSelectivity(c, f.Child)
	}
	if sel > 1 {
		return 1
	}
	if sel < 0 {
		return 0
	}
	return sel
}

// estimateSetOp mirrors upstream's output-row rules (prepunion.c):
// UNION, ALL or not, keeps the whole input (generate_union_paths' "worst
// case" group count); INTERSECT and EXCEPT follow generate_nonunion_paths'
// per-arm group counts (setOpArmGroups).
func estimateSetOp(s *SetOp) int64 {
	l := EstimateRows(s.Left)
	r := EstimateRows(s.Right)
	if l <= 0 && r <= 0 {
		return 0
	}
	// An empty table counts as one row (clamp_row_est).
	l, r = max(l, 1), max(r, 1)
	// M0146-0005o: INTERSECT / EXCEPT follow generate_nonunion_paths
	// (prepunion.c): each arm contributes its group count — its own rows
	// when the arm is itself grouped, distinct or a set operation
	// (build_setop_child_paths), else estimate_num_groups over its output
	// columns — and the result is the smaller arm's groups for INTERSECT,
	// the left arm's for EXCEPT. The ALL forms emit rows, not groups.
	if s.Op == parser.SetOpIntersect || s.Op == parser.SetOpExcept {
		if s.All {
			if s.Op == parser.SetOpExcept || l < r {
				return l
			}
			return r
		}
		lg, rg := setOpArmGroups(s.Left, l), setOpArmGroups(s.Right, r)
		if s.Op == parser.SetOpExcept || lg < rg {
			return lg
		}
		return rg
	}
	// UNION: generate_union_paths takes "the number of distinct groups as
	// equal to the total input size, i.e., the worst case" for the non-ALL
	// form too (M0146-0005p; goopg used to halve it).
	out := l + r
	if out < 1 {
		return 1
	}
	return out
}

// estimateNLIndexJoin: the inner side is an equality index probe,
// which this file already estimates at 1 row per call site
// (*IndexScan above), so INNER/LEFT carry the outer's cardinality
// unchanged (LEFT by null-extension). SEMI/ANTI narrow that by match
// fraction instead — see the SEMI/ANTI arm below and
// m0137-0013-nli-semi-anti-match-fraction-gap.
// probeResidualCond returns the residual filter PostgreSQL's `Filter:` line
// carries alongside a parameterized index/bitmap probe node's `Index Cond:`/
// `Recheck Cond:` — `IndexScan.Cond`, `IndexOnlyScan.Cond`,
// `BitmapHeapScan.Cond` (plan.go) — or nil when `n` is not one of those or
// carries no residual. Its ColumnRefs are leaf-local (the scan's own output
// coordinates), the same space a `*Filter` wrapping the same scan would use,
// so a caller scores it with `clauseSelectivity(cond, n)` exactly as
// `filterSelectivity` scores `f.Predicate` against `f.Child` (:165).
func probeResidualCond(n Node) Expr {
	switch x := n.(type) {
	case *IndexScan:
		return x.Cond
	case *IndexOnlyScan:
		return x.Cond
	case *BitmapHeapScan:
		return x.Cond
	}
	return nil
}

func estimateNLIndexJoin(j *NestedLoopIndexJoin) int64 {
	l := EstimateRows(j.Outer)
	if j.Type == JoinTypeInner {
		// M0142-0016: the probe's own residual (PG's inner-`Filter:` line,
		// lowered onto the leaf as `Cond` — see `probeResidualCond`) narrows
		// how many outer rows find a match, exactly like a `*Filter` wrapping
		// the same scan would. LEFT stays unconditional `return l` below: a
		// LEFT join outputs one null-extended row for every outer row that
		// fails the probe, so a residual there does not shrink the count.
		if cond := probeResidualCond(j.Inner); cond != nil {
			return scaleByFloat(l, clauseSelectivity(cond, j.Inner))
		}
	}
	if j.Type != JoinTypeSemi && j.Type != JoinTypeAnti && !j.NoMatch {
		return l
	}
	// SEMI/ANTI: the output is a subset of the OUTER, sized by match
	// fraction — mirrors estimateJoin's SEMI/ANTI arm (:622-631) formula-
	// for-formula (eqjoinselSemiCore), but the KEY term is sourced from the
	// probe's own representation (Inner.Key/Keys bound to Index.Columns),
	// not from joinEquiPairs(Predicate): createplannl.go:418-422 strips
	// every index-clause column into is.Key/is.Keys before building
	// Predicate from the LEFTOVER residual (p.Residual), so for the common
	// fully-bound probe the equi-condition this join is keyed on is never
	// IN Predicate — joinEquiPairs would find zero pairs there and this arm
	// would be a silent no-op. Only the genuine residual (if any) is priced
	// through joinResidualSelectivity below, same as the *Join arm.
	sel := nliSemiMatchFraction(j)
	adj := &Join{Left: j.Outer, Right: j.Inner, Predicate: j.Predicate}
	sel *= joinResidualSelectivity(adj)
	if sel > 1 {
		sel = 1
	}
	if j.Type == JoinTypeAnti || j.NoMatch {
		sel = 1 - sel
	}
	return scaleByFloat(l, sel)
}

// nliSemiMatchFraction is estimateNLIndexJoin's SEMI/ANTI key term: the
// product, over every index column the probe binds, of
// eqjoinselSemiCore's per-key match fraction. Both sides resolve through
// resolveBaseColumn — the outer key expression against j.Outer (whatever
// wrapper chain sits above the base relation), the bound index column
// against j.Inner directly (an *IndexScan/*IndexOnlyScan is itself a
// resolveBaseColumn leaf) — so both get the SAME ndistinct normalisation
// (ResolvedNDistinct's negative-fraction handling, the unique-index
// override) the *Join arm's siblings (keyColumnStats/rightExprStats) use,
// without borrowing their merged-left‖right coordinate arithmetic, which
// does not apply to an NLI's asymmetric Outer/Inner shape.
func nliSemiMatchFraction(j *NestedLoopIndexJoin) float64 {
	idx, key, keys, ok := nliInnerProbe(j.Inner)
	if !ok || idx == nil || len(idx.Columns) == 0 {
		return 1.0
	}
	var bound []Expr
	switch {
	case len(keys) > 0:
		if len(keys) > len(idx.Columns) {
			return 1.0
		}
		bound = keys
	case key != nil:
		bound = []Expr{key}
	default:
		return 1.0
	}
	var tbl *catalog.Table
	switch in := j.Inner.(type) {
	case *IndexScan:
		tbl = in.Table
	case *IndexOnlyScan:
		tbl = in.Table
	}
	if tbl == nil {
		return 1.0
	}
	innerRows := tableRows(tbl)
	sel := 1.0
	for i, outerKey := range bound {
		cr, isCol := outerKey.(*ColumnRef)
		if !isCol {
			continue
		}
		outerRef, outerOK := resolveBaseColumn(cr.Index, j.Outer)
		colPos := -1
		for c := range tbl.Columns {
			if tbl.Columns[c].Name == idx.Columns[i] {
				colPos = c
				break
			}
		}
		if colPos < 0 {
			continue
		}
		innerRef, innerOK := resolveBaseColumn(colPos, j.Inner)
		var st1, st2 *catalog.ColumnStats
		nd1, nd2 := 0.0, 0.0
		nullfrac1 := 0.0
		if outerOK {
			st1 = outerRef.stats
			nd1 = float64(outerRef.ndistinct)
			if st1 != nil {
				nullfrac1 = st1.NullFrac
			}
		}
		if innerOK {
			st2 = innerRef.stats
			nd2 = float64(innerRef.ndistinct)
		}
		nd1Known := nd1 > 0
		nd2Known := nd2 > 0
		if !nd2Known {
			nd2 = defaultNumDistinct
		}
		// Same rel-rows clamp on nd2 as semiPairMatchFraction (ledger
		// C-05 plan-node-semi-nd2-rel-rows), sourced here from the
		// indexed table's own row count rather than a RelOptInfo.Rows.
		if innerRows > 0 && nd2 >= float64(innerRows) {
			nd2 = float64(innerRows)
			nd2Known = true
		}
		sel *= eqjoinselSemiCore(st1, st2, nd1, nd2, nd1Known, nd2Known, nullfrac1,
			cr.Type.Name, tbl.Columns[colPos].Type.Name)
	}
	return sel
}

// isLateralIndexProbe reports whether n is the R25 decomposed-NLI shape's
// bound probe leaf: a `*IndexScan`/`*IndexOnlyScan` with a real equality key
// (not the unrelated full-range/ordering-only shape `indexScanRows` also
// handles). Scoped to exactly these two types — not `nliInnerProbe`'s wider
// set — because `createNestLoopBitmapJoinPlan` never builds the decomposed
// `Join{Lateral}` shape for a bitmap probe; it stays fused (see that
// function's own comment), so a `*BitmapHeapScan` reaching here would be a
// genuine SQL `LATERAL` construct, not this mechanism.
func isLateralIndexProbe(n Node) bool {
	switch x := n.(type) {
	case *IndexScan:
		return x.Key != nil || len(x.Keys) > 0 || exprHasOuterRefList(x.RangePrefix) || exprHasOuterRefList(SAOPProbeExprs(nil, x.SAOPTail))
	case *IndexOnlyScan:
		// Keys ahead of SAOPKeys can be a constant prefix, not a lateral probe
		// (M0148-0001c3a4 (i)).
		if len(x.SAOPKeys) > 0 {
			return exprHasOuterRefList(x.Keys) || exprHasOuterRefList(SAOPProbeExprs(nil, x.SAOPTail))
		}
		return x.Key != nil || len(x.Keys) > 0
	}
	return false
}

// estimateLateralIndexJoin is estimateNLIndexJoin's twin for the R25
// (plan-parity-fix-take2) decomposed NLI shape: same INNER/LEFT-carries-
// the-outer-unchanged, SEMI/ANTI-narrows-by-match-fraction reasoning (see
// that function's header), adapted from Outer/Inner to Left/Right. Unlike
// the fused node, `j` here already embeds a real `*Join`, so
// `joinResidualSelectivity(j)` can be called directly — no synthetic
// wrapper is needed the way estimateNLIndexJoin builds one.
func estimateLateralIndexJoin(j *Join) int64 {
	l := EstimateRows(j.Left)
	if j.Type == JoinTypeInner {
		// M0142-0016: see estimateNLIndexJoin's twin comment — the probe's
		// own residual (`Cond`, leaf-local coords) narrows the match count
		// for a plain INNER join exactly as a `*Filter` wrapping the same
		// scan would. LEFT is excluded for the same reason as the twin.
		if cond := probeResidualCond(j.Right); cond != nil {
			return scaleByFloat(l, clauseSelectivity(cond, j.Right))
		}
	}
	if j.Type != JoinTypeSemi && j.Type != JoinTypeAnti && !j.NoMatch {
		return l
	}
	sel := lateralNLIMatchFraction(j)
	sel *= joinResidualSelectivity(j)
	if sel > 1 {
		sel = 1
	}
	if j.Type == JoinTypeAnti || j.NoMatch {
		sel = 1 - sel
	}
	return scaleByFloat(l, sel)
}

// lateralNLIMatchFraction is nliSemiMatchFraction's twin for the decomposed
// shape. The one real difference is the outer-key expression's wrapper type:
// `outerParamKey` (createplannl.go) re-roots every probe-key `*ColumnRef`
// into an `*OuterColumnRef{Level: 1}` — a PG nestloop param — whose `Index`
// is already a position in `j.Left`'s own output schema (the same
// coordinate space the fused shape's plain `*ColumnRef.Index` used), so
// resolving it against `j.Left` needs no extra translation. A plain
// `*ColumnRef` is accepted too, for a genuine SQL `LATERAL` producer that
// never rewrote its keys to outer params.
func lateralNLIMatchFraction(j *Join) float64 {
	idx, key, keys, ok := nliInnerProbe(j.Right)
	if !ok || idx == nil || len(idx.Columns) == 0 {
		return 1.0
	}
	var bound []Expr
	switch {
	case len(keys) > 0:
		if len(keys) > len(idx.Columns) {
			return 1.0
		}
		bound = keys
	case key != nil:
		bound = []Expr{key}
	default:
		return 1.0
	}
	var tbl *catalog.Table
	switch in := j.Right.(type) {
	case *IndexScan:
		tbl = in.Table
	case *IndexOnlyScan:
		tbl = in.Table
	}
	if tbl == nil {
		return 1.0
	}
	innerRows := tableRows(tbl)
	sel := 1.0
	for i, outerKey := range bound {
		var outerRef baseColumnRef
		var outerOK bool
		if oc, isOuter := outerKey.(*OuterColumnRef); isOuter {
			if oc.Level != 1 {
				continue
			}
			outerRef, outerOK = resolveBaseColumn(oc.Index, j.Left)
		} else if cr, isCol := outerKey.(*ColumnRef); isCol {
			outerRef, outerOK = resolveBaseColumn(cr.Index, j.Left)
		} else {
			continue
		}
		colPos := -1
		for c := range tbl.Columns {
			if tbl.Columns[c].Name == idx.Columns[i] {
				colPos = c
				break
			}
		}
		if colPos < 0 {
			continue
		}
		innerRef, innerOK := resolveBaseColumn(colPos, j.Right)
		var st1, st2 *catalog.ColumnStats
		nd1, nd2 := 0.0, 0.0
		nullfrac1 := 0.0
		if outerOK {
			st1 = outerRef.stats
			nd1 = float64(outerRef.ndistinct)
			if st1 != nil {
				nullfrac1 = st1.NullFrac
			}
		}
		if innerOK {
			st2 = innerRef.stats
			nd2 = float64(innerRef.ndistinct)
		}
		nd1Known := nd1 > 0
		nd2Known := nd2 > 0
		if !nd2Known {
			nd2 = defaultNumDistinct
		}
		if innerRows > 0 && nd2 >= float64(innerRows) {
			nd2 = float64(innerRows)
			nd2Known = true
		}
		outerType := ""
		if outerOK {
			outerType = columnTypeByName(outerRef.table, outerRef.col)
		}
		sel *= eqjoinselSemiCore(st1, st2, nd1, nd2, nd1Known, nd2Known, nullfrac1,
			outerType, tbl.Columns[colPos].Type.Name)
	}
	return sel
}

// `estimateMultiHashJoin` was deleted with the node by M0127-P6.2. It
// mirrored the `*Join` arm's method — start at the probe table's row count,
// walk the key chain, apply `l·r / max(nd_l, nd_r)` per step — and existed
// because before M0126-0002 every packed MHJ estimated 0 rows, which every
// ancestor's BuildLeft/algorithm decision above the chain was then taken on.

// seqScanRows is the base-relation row estimate for a scan leaf — the
// stage-1 consumer of the relation-size fallback (M0125-0003 §D4).
//
// A warm ANALYZE'd RowCount always wins: when it is positive this returns
// exactly what it returned before the fallback existed, which is design §D3's
// invariant ("flag-on and flag-off must produce byte-identical plans in any
// ANALYZEd state") and is asserted by
// TestRelSizeFallbackDoesNotFireWhenAnalyzed.
//
// EstRelRows is 0 whenever the fallback did not apply, so this then reduces to
// tableRows. The fallback's former stage flag (GOOPG_RELSIZE_FALLBACK) is
// retired; the search's base-relation cardinality reads it through
// applyRelSizeFallback (relsize.go). (Its one other shape consumer, the
// MultiHashJoin probe-side choice, went away with the node in M0127-P6.2.)
func seqScanRows(x *SeqScan) int64 {
	if x == nil {
		return 0
	}
	if rows := tableRows(x.Table); rows > 0 {
		return rows
	}
	return x.EstRelRows
}

// indexScanRows is the cardinality of an `*IndexScan` / `*IndexOnlyScan` leaf.
//
// The historical convention — "an index scan is an equality probe, so 1 row
// per call site" — is right for every such node goopg emitted before
// M0127-P5.4c-ii-b: each one carries an Index Cond binding the index columns
// and the executor probes it once per outer row. It became wrong the moment
// the PG-shaped join search started emitting the OTHER shape PG has always
// had, the index path with an EMPTY indexclauses list, which "implies a full
// index scan" (pathnodes.h:1817) — the ordering-only path
// `addOneOrderedIndexPath` builds so a merge join above it can skip a sort.
// That node reads the WHOLE relation, and the same full-range shape is
// reachable with the flag off through planner.go's sort-avoidance rewrite to
// an ordered `*IndexOnlyScan`.
//
// Reporting 1 for it is not a display defect. `EstimateRows` is what EXPLAIN
// prints (operators_explain.go:1312), but it is also what sizes a hash table
// (operators_join_agg.go:629), picks a join algorithm (planner.go:2360) and
// decides a Memoize (memoize.go:114) — so a full scan claiming one row
// collapses every estimate ABOVE it too, the same propagation shape M0125-0038
// fixed for the pass-through wrappers. Measured at M0127-P5.9 run 3: all six
// of `GOOPG_PGSHAPED_DP`'s §4 parity violations were joins sitting over such a
// leaf, estimated at 1 against actuals of 5 869–1 999 080, and the reproducer
// was Q12's `Index Scan using orders_pk on orders` with no Index Cond and
// `rows=1` over 1 500 000 actual rows (fix_plan M0127-P5.9-h).
//
// The search's OWN sizing was never wrong — `addOneOrderedIndexPath` sets
// `Path.Rows = rel.Rows` and `makeJoinRel` sizes off that — which is why the
// bisect P5.9-h asked for ("built at 1, or a correct size mis-consumed?")
// answers neither: the 1 is minted here, after the search, when the finished
// plan tree is re-estimated.
//
// The no-statistics case returns 1 rather than 0 deliberately: 0 means "no
// estimate available" to every caller and would zero every node above, which
// is a worse answer than the one this function is replacing.
//
// KEYED SCANS ARE NO LONGER A FLAT 1 (pg-plan-parity item 0). The historical
// convention above — "any key or bound ⇒ 1 row" — is right for a UNIQUE index
// whose every column is bound by equality, and wrong for every other keyed
// scan. On a non-unique index it was wrong by orders of magnitude:
//
//	SELECT * FROM supplier WHERE s_nationkey = 5
//	   goopg  rows=1        PG  rows=378      (10 000 rows / 25 nations)
//
// and because EstimateRows also sizes hash tables, picks join algorithms and
// decides Memoize, a probe priced at one row makes an index-driven nested loop
// look free while simultaneously making the index scan itself look too cheap to
// beat with a bitmap. It is the constant underneath both the "bitmap never
// wins" and "nested loop 1 vs 25" gaps.
//
// The estimate now follows PG: selectivity × reltuples, with the per-column
// equality selectivity from `var_eq_non_const` (selfuncs.c) — the same helper
// the parameterised-path sizing uses, so the two cannot drift — and
// DEFAULT_INEQ_SEL per range bound. A unique index fully bound by equality
// still returns 1, which is both correct and what keeps the common PK probe
// unchanged.
func indexScanRows(tbl *catalog.Table, idx *catalog.Index, key Expr, keys []Expr, lowKey, highKey Expr, lowOp, highOp parser.OpCode) int64 {
	relRows := tableRows(tbl)
	keyed := key != nil || len(keys) > 0
	bounded := lowKey != nil || highKey != nil

	if !keyed && !bounded {
		// Full index scan: reads the whole relation.
		if relRows > 0 {
			return relRows
		}
		return 1
	}
	// Without reltuples there is nothing to scale, so keep the historical
	// answer rather than inventing one.
	if relRows <= 0 {
		return 1
	}

	nEq := len(keys)
	if key != nil && nEq == 0 {
		nEq = 1
	}
	// A unique index with every column pinned by equality yields at most one
	// row — PG's `btcostestimate` special-case, and the shape the old constant
	// was really written for.
	if idx != nil && idx.Unique && nEq > 0 && nEq >= len(idx.Columns) {
		return 1
	}

	sel := 1.0
	for i := 0; i < nEq; i++ {
		var cs *catalog.ColumnStats
		if idx != nil && i < len(idx.Columns) {
			if idx.Columns[i] != "" {
				cs = columnStatsByName(tbl, idx.Columns[i])
			} else if !idx.HasPredicate {
				cs = indexExprStats(idx, i)
			}
		}
		// `relRows` is what lets a column carrying only the FRACTION form of
		// its distinct count be read at all — see `variableNumDistinct`.
		sel *= varEqNonConstSelectivity(cs, float64(relRows))
	}
	// M0146-0009r: the range bounds are index quals, and btcostestimate
	// scores them with clauselist_selectivity — scalarineqsel over the
	// column's histogram, the two bounds paired into one band
	// (clausesel.c). The fixed DEFAULT_INEQ_SEL per bound read `c2 < 100`
	// on a 100-row column as 33 rows where PG reads 99, and that count
	// sized the grouped rel above the scan (regress aggregates'
	// agg_sort_order). DEFAULT_INEQ_SEL stays the fallback when the bound
	// column cannot be named.
	if lowKey != nil || highKey != nil {
		sel *= indexRangeBoundSelectivity(tbl, idx, nEq, lowKey, highKey, lowOp, highOp)
	}
	sel = clampSelectivity(sel)

	rows := int64(sel * float64(relRows))
	if rows < 1 {
		return 1
	}
	if rows > relRows {
		return relRows
	}
	return rows
}

// indexRangeBoundSelectivity is clauselist_selectivity over an index scan's
// range bounds on index column nEq (the first column after the equality
// prefix): `col >= low` / `col > low` and `col <= high` / `col < high`
// (LowOp/HighOp; the zero value is inclusive), scored against the base
// relation exactly as the same conjuncts in a Filter over its seq scan.
func indexRangeBoundSelectivity(tbl *catalog.Table, idx *catalog.Index, nEq int, lowKey, highKey Expr, lowOp, highOp parser.OpCode) float64 {
	fallback := 1.0
	if lowKey != nil {
		fallback *= defaultIneqSel
	}
	if highKey != nil {
		fallback *= defaultIneqSel
	}
	if tbl == nil || idx == nil || nEq >= len(idx.Columns) {
		return fallback
	}
	colIdx := -1
	if idx.Columns[nEq] == "" && !idx.HasPredicate && indexExprStats(idx, nEq) != nil {
		tbl, colIdx = idx.KeyRelation, nEq
	}
	for i, c := range tbl.Columns {
		if colIdx >= 0 {
			break
		}
		if c.Name == idx.Columns[nEq] {
			colIdx = i
			break
		}
	}
	if colIdx < 0 {
		return fallback
	}
	col := tbl.Columns[colIdx]
	ref := func() *ColumnRef { return &ColumnRef{Index: colIdx, Name: col.Name, Type: col.Type} }
	var quals []Expr
	if lowKey != nil {
		op := parser.OpGe
		if lowOp == parser.OpGt {
			op = parser.OpGt
		}
		quals = append(quals, &BinaryOp{Op: op, Left: ref(), Right: lowKey})
	}
	if highKey != nil {
		op := parser.OpLe
		if highOp == parser.OpLt {
			op = parser.OpLt
		}
		quals = append(quals, &BinaryOp{Op: op, Left: ref(), Right: highKey})
	}
	leaf := &SeqScan{Table: tbl, schema: tableSchema(tbl)}
	return clampSelectivity(conjunctionSelectivity(quals, leaf))
}

// defaultIneqSel is PG's DEFAULT_INEQ_SEL (selfuncs.h): the selectivity charged
// for a scalar inequality whose statistics do not settle it.
const defaultIneqSel = 0.3333333333333333

// tableRows returns rel->tuples for an analysed table — estimate_rel_size's
// stored density scaled to the relation's current size (liveRelSize) — or the
// stored reltuples-equivalent when the current size is unknown, or 0 when
// ANALYZE hasn't run yet.
func tableRows(tbl *catalog.Table) int64 {
	if tbl == nil || tbl.Stats == nil {
		return 0
	}
	if _, tuples, ok := liveRelSize(tbl); ok {
		return int64(tuples)
	}
	return tbl.Stats.RowCount
}

// baseRelInfo carries the per-binding row-count estimate and
// supporting metadata that the bushy DP needs to make join-cost
// decisions aware of post-filter cardinality. (M0077-0002 /
// Slice B per design 02 §2.) One entry is built per FROM
// binding before the DP runs; singleton subsets seed
// `dpEntry.rows` from `filteredRows`, and Slice C's 3-part
// hash-join cost reads the same field for build / probe inputs.
type baseRelInfo struct {
	// trivialTarget: a scan of a subquery that does nothing (cost_subqueryscan).
	trivialTarget bool
	// lateral are the relations whose columns the leaf reads: leaves of the
	// statement, or items of the problem once searchOneProblem has the info.
	lateral    RelSet
	bindingIdx int
	// sourceIdx mirrors `rangeBinding.sourceIdx` so
	// `inferAnchoredEqualities` can translate a
	// `ColumnRef.SourceTableIdx` (the column's binding-of-origin
	// identifier) back to the matching `baseRelInfo` entry.
	sourceIdx        int16
	table            *catalog.Table
	baseRows         int64
	filteredRows     int64
	localFilter      Expr
	hasLocalFilter   bool
	isSmallDimension bool
	// inhParent: the leaf reads table together with its inheritance
	// children, so no index of table proves anything about its rows.
	inhParent bool
	// isSemiAntiSyntheticLeaf marks a leaf built by joinsearchseam.go's
	// Semi/Anti admission arm for a link's own opaque RHS subtree (the
	// `j.Right` spliced in wholesale, `table` left nil because it is not a
	// single base relation). Unlike a genuine derived input (CTE scan,
	// worktable scan, or any other leaf with no real per-child stats), this
	// leaf's `baseRows` comes from `EstimateRows(scan)` over an
	// already-cost-estimated join subtree (M0142-0008a-3i-plumbing-c8). The
	// mark's live readers are the boundary filler's coordinate rule (c11 —
	// a SEMI/ANTI RHS never projects, so its own coordinates are always
	// fillable); it also kept the retired `outer-over-derived` firewall's
	// `leafIsDerivedInput` from reading the nil `table` as "no statistics".
	isSemiAntiSyntheticLeaf bool
	// subproblemAlts builds a searched sub-problem leaf's ordered runner-up
	// trees (M0146-0148): make_rel_from_joinlist hands the enclosing search
	// the sub-problem's whole RelOptInfo, so every path it kept is a
	// candidate there, not only the cheapest. Nil for any other leaf.
	subproblemAlts func() []Node
	// subproblemBaseRows records, for a searched sub-problem leaf, the row
	// count its own search gave each base relation inside it, keyed by
	// source table (ColumnRef.SourceTableIdx). Nested sub-problems' entries
	// are merged in. PG keeps a sub-joinlist's result as a joinrel whose
	// base relids stay visible, so get_loop_count (indxpath.c) still reads a
	// base relation's own rows for a probe parameterized by one of its
	// columns (M0146-0222). Nil for any other leaf.
	subproblemBaseRows map[int16]float64
	// subproblemBaseVars is the rest of examine_variable's vardata for a Var
	// of a base relation inside a searched sub-problem leaf (M0146-0227):
	// find_base_rel(varno) still reaches the base rel through the joinrel,
	// so the Var keeps its relation's statistics, tuples and rows. Keyed like
	// subproblemBaseRows; nested sub-problems' entries are merged in. Nil for
	// any other leaf.
	subproblemBaseVars map[int16]subproblemBaseVar
	// statsTable has the statistics of the columns of table, if table does
	// not have them itself (inheritedStats).
	statsTable *catalog.Table
	// appendrel mirrors `rangeBinding.appendrel` (M0145-0004): this leaf
	// is a UNION ALL subquery the jointree pipeline marked at
	// planSubqueryRangeVar. `addAppendRelPartialPaths` reads it to hoist
	// the leaf's Parallel Append candidate onto the search leaf rel.
	appendrel bool
	// subqueryUniqueOutput marks a derived ANY_subquery leaf whose one output
	// column PG's `examine_simple_variable` would call `isunique`: it is the
	// sub-select's only DISTINCT column or only GROUP BY column
	// (postgres/src/backend/utils/adt/selfuncs.c, RTE_SUBQUERY arm). The
	// leaf has no catalog table, so this is the whole of its column
	// statistics — `examineJoinVar` reads it (M0145-0008ab).
	subqueryUniqueOutput bool
	// leafTuples/leafRows carry a DERIVED input leaf's own row estimates —
	// EstimateRows over its subtree before and after leaf-local quals —
	// for the FROM-clause leaf shapes isSubplanLeaf accepts (CTE scan,
	// subquery scan, set-op, VALUES, …). PG's examine_variable assigns
	// vardata->rel = the leaf rel unconditionally for a Var operand
	// (selfuncs.c:5331), so join-var examination must see these rows even
	// though the leaf's binding table is a synthetic catalog.Table whose
	// baseRows is 0. Zero for base relations, where the catalog-statistics
	// path already supplies both. M0146-0009e.
	leafTuples float64
	leafRows   float64
	// uniqueOutCols names the leaf output columns PG marks isunique — the
	// leaf body's lone GROUP BY or DISTINCT(ON) key (selfuncs.c:5865-5883),
	// the RTE_SUBQUERY/RTE_CTE arm generalized to per-column form. nil for
	// base relations and derived leaves whose top query has no lone key.
	// M0146-0009e.
	uniqueOutCols map[string]bool
}

// estimateBaseRelInfo computes a `baseRelInfo` for one FROM
// binding. The local filter (if any) is rebased into leaf-local
// coordinates via `localizeExprToLeaf` before the selectivity
// stack reads it, so column-ref lookups via `ColumnRef.Index`
// land on the leaf scan's own schema. Per design 02 §2, the
// scaled value is only adopted when the selectivity estimate is
// `reliable`; fallback selectivities (defaultEq /
// defaultIneq / defaultGeneric) leave `filteredRows = baseRows`
// rather than over-trusting an arbitrary 0.005 / 0.333 constant.
//
// (M0077-0002 / Slice B.)
func estimateBaseRelInfo(binding rangeBinding, scan Node, local Expr) baseRelInfo {
	binding.table, binding.base = binding.relation(), nil
	info := baseRelInfo{
		bindingIdx:     -1,
		sourceIdx:      binding.sourceIdx,
		table:          binding.table,
		localFilter:    local,
		hasLocalFilter: local != nil,
		appendrel:      binding.appendrel,
		inhParent:      isInheritanceParentBinding(&binding),
	}
	// M0148-0001c3a5 (a): a partitioned table collapsed to its one leaf
	// (planScanRangeVar) is that leaf's rel — its indexes, its size —
	// as PG plans an appendrel's only member.
	singleLeaf := false
	if binding.singleLeafOID != 0 {
		if leaf := singleLeafScanTable(scan, binding.singleLeafOID); leaf != nil {
			info.statsTable = inheritedStats(binding.table)
			binding.table = leaf
			info.table = leaf
			singleLeaf = true
		}
	}
	// M0125-0043: the small-dimension answer lives on the leaf scan now.
	// `smallDimensionSide` keeps the catalog-hint reading for the bindings
	// the bushy DP hands us with no scan of their own.
	info.isSmallDimension = smallDimensionSide(scan, binding.table)
	if binding.table != nil {
		info.baseRows = tableRows(binding.table)
		// M0148-0001c2: a FROM item that fans out over an inheritance tree
		// or a partition hierarchy is PG's appendrel, whose size is the SUM
		// of its members' (set_append_rel_size: parent rel->tuples / rows =
		// Σ childrel), each member estimated on its own (its own
		// estimate_rel_size, with the 10-page floor). The parent table's
		// own statistics describe only its own heap — 0 / 1 row for an
		// empty inheritance parent or a storage-less partitioned one.
		if fanOutAppendRel(binding.table, scan) {
			info.baseRows = appendRelMemberRows(scan.(*SetOp))
			info.statsTable = inheritedStats(binding.table)
		}
		// The one member is sized as set_append_rel_size sizes each member
		// (appendRelMemberRows: the scan's own estimate_rel_size).
		if singleLeaf {
			if r := EstimateRows(scan); r >= 1 {
				info.baseRows = r
			} else {
				info.baseRows = 1
			}
		}
	}
	info.filteredRows = applyLocalFilterSelectivity(info.baseRows, binding, scan, local)
	return info
}

// statistics is the table to look up the statistics of a column in.
func (info *baseRelInfo) statistics() *catalog.Table {
	if info.statsTable != nil {
		return info.statsTable
	}
	return info.table
}

// appendRelMemberRows is set_append_rel_size's Σ over the members, each
// clamped to one row as clamp_row_est leaves every rel (an empty
// inheritance parent contributes 1, not "unknown" — estimateSetOp's 0-arm
// guard would zero the whole tree).
func appendRelMemberRows(so *SetOp) int64 {
	var total int64
	var walk func(n Node)
	walk = func(n Node) {
		if link, ok := n.(*SetOp); ok && link.All && link.Op == parser.SetOpUnion && len(link.MergeKeys) == 0 {
			walk(link.Left)
			walk(link.Right)
			return
		}
		r := EstimateRows(n)
		if r < 1 {
			r = 1
		}
		total += r
	}
	walk(so)
	return total
}

// fanOutAppendRel reports whether scan is the planner's inheritance /
// partition fan-out of tbl — a UNION ALL chain whose member scans name tbl as
// their inheritance parent (SeqScan.InheritParentOID) or partition root
// (SeqScan.LockParentOID). A real UNION ALL subquery never matches: its
// binding table is synthetic and its members name no parent.
func fanOutAppendRel(tbl *catalog.Table, scan Node) bool {
	if tbl == nil || tbl.Virtual {
		return false
	}
	so, ok := scan.(*SetOp)
	if !ok || !so.All || so.Op != parser.SetOpUnion {
		return false
	}
	found := false
	var walk func(n Node)
	walk = func(n Node) {
		if n == nil || found {
			return
		}
		if ss, ok := n.(*SeqScan); ok {
			if ss.InheritParentOID == tbl.OID || ss.LockParentOID == tbl.OID {
				found = true
			}
			return
		}
		if fs, ok := n.(*ForeignScan); ok {
			if fs.InheritParentOID == tbl.OID || fs.LockParentOID == tbl.OID {
				found = true
			}
			return
		}
		kids, _ := planChildNodes(n)
		for _, k := range kids {
			walk(k)
		}
	}
	walk(so)
	return found
}

// applyLocalFilterSelectivity is the second half of upstream's
// `set_baserel_size_estimates` (costsize.c:5378) — `rel->rows = clamp_row_est(
// rel->tuples * clauselist_selectivity(root, rel->baserestrictinfo, …))` — over
// a pre-filter row count somebody else supplied. It is factored out of
// `estimateBaseRelInfo` because the relation-size fallback needs the SAME rule
// applied to a block-derived `tuples` (`applyRelSizeFallback`, relsize.go), and
// a second open-coded copy of the reliability gate is exactly the sibling shape
// hard-won rule #2 forbids (M0127-P5.6, the M0125-0003 stage-3 re-evaluation).
//
// R36: the multiply is UNCONDITIONAL here, as `set_baserel_size_estimates` is
// (costsize.c:5348-5362). Upstream has no reliability concept, and
// `clauselist_selectivity` returns DEFAULT_EQ_SEL / DEFAULT_INEQ_SEL for a
// clause it cannot estimate — never 1.0, which is what keeping the pre-filter
// count amounted to.
//
// The gate this replaces was ledgered on 2026-08-06 (M0127-P5.6) at "up to 200x
// divergence, direction makes build sides look too expensive", and it reached
// the JOIN SEARCH, not just EXPLAIN: `GOOPG_JRS_TRACE` on `calcJoinrelSize` for
// `orders ⋈ lineitem WHERE l_shipdate < l_commitdate` showed the search
// consuming `inner.Rows=6001255` — the raw count — where the scan-level
// estimator had already applied DEFAULT_INEQ_SEL to reach 2000418.
//
// The selectivity comes from `clauseSelectivity`, NOT the `…WithSource` twin,
// and that choice is this function's whole correctness. The twin's AND arm
// multiplies conjuncts PAIRWISE (selectivity.go:838-847, a divergence its own
// comment at :806-812 documents), whereas `clauseSelectivity` routes AND
// through `conjunctionSelectivity`, which ports `clauselist_selectivity`'s
// range-band handling INCLUDING PG's punt rule: either bound at
// DEFAULT_INEQ_SEL collapses the pair to DEFAULT_RANGE_INEQ_SEL
// (rangequery.go:185-192, clausesel.c:283-286). On the histogram-less
// `x >= a AND x < b` band this round exists to fix, the twin would give
// 1/3 x 1/3 = 0.111 against PG's 0.005 — 22x too loose, a fresh error in place
// of the old one. The scan-level estimator (`filterSelectivity`) already uses
// this same plain twin, so EXPLAIN and the search now agree by construction.
func applyLocalFilterSelectivity(baseRows int64, binding rangeBinding, scan Node, local Expr) int64 {
	if local == nil || scan == nil || baseRows <= 0 {
		return baseRows
	}
	localized := dropWindowRunConditions(localizeExprToLeaf(local, binding), scan)
	if localized == nil {
		return baseRows
	}
	// PG's set_baserel_size_estimates: rel->rows = clamp_row_est(tuples *
	// selectivity), and clamp_row_est ROUNDS (rint) with a floor of 1 — it
	// does not truncate. Truncating sized TPC-H Q7's `n_name = 'FRANCE' OR
	// n_name = 'GERMANY'` nation (25 x 0.0784 = 1.96) at 1 row where PG says 2,
	// quartering the join estimate once M0146-0005 slice 4 derived that
	// restriction on both nation scans.
	rows := int64(math.RoundToEven(float64(baseRows) * clauseSelectivity(localized, scan)))
	if rows < 1 {
		// Preserve the bushy DP's "no zero-row singletons"
		// invariant — without this guard the planner would
		// collapse a heavily-filtered relation's contribution
		// to 0 even when at least one row is plausible.
		return 1
	}
	return rows
}

// IsSmallDimensionSide (M0054-0010) returns true when the plan
// node `n` reads from a relation the planner tagged as a small
// dimension (or is trivially derived from one — Filter, Project,
// Sort over such a scan). Used by the join build-side selector to
// pin tiny dim-tables on the build side regardless of stats
// availability.
//
// M0125-0043 moved the tag off `catalog.Table.SmallDimension` —
// where it was a lookup of the literal names "region" / "nation" —
// onto the scan node, stamped at plan-build time by
// `smallDimensionTag` from the relation's SIZE. The read side is
// unchanged in meaning; it now answers for every tiny dimension
// table rather than for two TPC-H ones.
func IsSmallDimensionSide(n Node) bool {
	if n == nil {
		return false
	}
	switch x := n.(type) {
	case *SeqScan:
		return x.SmallDim
	case *IndexScan:
		return x.SmallDim
	case *Filter:
		return IsSmallDimensionSide(x.Child)
	case *Project:
		return IsSmallDimensionSide(x.Child)
	case *Sort:
		return IsSmallDimensionSide(x.Child)
	case *IncrementalSort:
		return IsSmallDimensionSide(x.Child)
	}
	return false
}

// estimateJoin uses the upstream-aligned formula
// `|L| * |R| / max(NDistinct(L.k), NDistinct(R.k))` for
// specialised equality joins (hash / merge) with disjoint-side
// keys. Falls back to the generic equality selectivity when
// either NDistinct is unavailable. CROSS join is the cartesian
// product.
//
// M0126-0010: when NDistinct is unavailable for the join key
// and we fall back to the generic 0.5% selectivity, cap the
// output at max(|outer|, |inner|). Without this, FK-PK join
// chains compound the multiplicative selectivity at every level,
// producing absurd row-count estimates (e.g. Q9's 5-level chain
// estimated 5.9e15 rows against an actual of 175). The cap
// codifies the invariant that a non-cross equi-join never
// produces more rows than the larger of its two inputs when
// the join key is a FK referencing a PK — the worst case
// without fan-out is the probe-side row count. The cap is
// conservative: it may under-estimate for genuine many-to-many
// joins, but the existing NDistinct-driven formula handles
// those correctly when stats are available; the cap only fires
// in the stats-unavailable fallback path.
// M0127-P5.6-e-ii adds the two arms `calc_joinrel_size_estimate`
// (costsize.c) has and this function did not — see 09 §5.2 for the
// measurement that isolated them:
//
//   - SEMI / ANTI were sized as if they were INNER (`l·r/nd`), which
//     can and did exceed the outer input: Q18's final SEMI carried
//     1 756 987 324 against 70 actual rows. Upstream scales the OUTER
//     rows by the semi-join match fraction and never multiplies by the
//     inner's size at all (`nrows = outer_rows * fkselec * jselec` for
//     JOIN_SEMI, `outer_rows * (1 - fkselec*jselec)` for JOIN_ANTI).
//   - the non-equi part of the ON clause contributed NOTHING. Only
//     `LeftKey`/`RightKey` were read, so a join carrying Q19's
//     three-branch OR as its whole restriction was estimated at
//     4.3 × 10⁷ against 131 actual rows. Upstream feeds the entire
//     restrictlist to `clauselist_selectivity`.
//
// M0127-P5.6-e-iii closes the THIRD cause that surfaced while fixing those
// two, together with the two defects that made it unlandable on its own.
// `LeftKey` and `RightKey` live in the MERGED left‖right coordinate space
// (`splitEqualityForHash` classifies operands by `Index < leftWidth`, and
// the executor evaluates them against a `mergedKeySlot`), so the old
// `keyNDistinct(j.RightKey, j.Right)` handed a merged index to the right
// child's OWN schema: it read out of range — 0, the "nd unavailable" path
// — or, on a right input wider than the left, silently read another
// column's ndistinct. The right side of an equi-join never contributed to
// `nd`.
//
// Correcting that alone was measured and REJECTED
// (`2026-08-04-p56eii-postfix.txt`): every joinrel it touched became more
// accurate — Q9's two deepest joins landed exactly on their actuals — and
// the queries above them got far worse, Q9's final joinrel going from
// 124.7× over to 176 424× and Q8's from 1.9× under to 2 171× over. Two
// pre-existing defects were being cancelled by the missing nd, and both are
// addressed here:
//
//   - ANALYZE reported the SAMPLE's distinct count with no Haas-Stokes
//     scale-up, so a 1 500 000-row unique key read as ~30 000 and every
//     join above it divided by a number 50× too small. Fixed in
//     `executor.ndistinctEstimate` (mirroring `compute_scalar_stats`,
//     analyze.c) — the prerequisite, landed in the same commit.
//   - the M0126-0010 cap that bounds a join at max(|l|, |r|) fires only on
//     the nd-unavailable path, so supplying nd also removed the bound that
//     was holding those estimates down (Q8 d4: 5 997 241 capped →
//     624 279 803 uncapped). Re-examined here and deliberately LEFT on the
//     fallback path only: it is a non-PG heuristic standing in for
//     upstream's FK-driven `fkselec` (`get_foreign_key_join_selectivity`,
//     costsize.c), and a real many-to-many join legitimately exceeds
//     max(|l|, |r|). What made it look load-bearing was the saturated nd
//     it was compensating for, not a missing bound. Extending it to the
//     nd-driven path would silently truncate genuine fan-out; the audit is
//     what certifies that judgement (09 §5.3).
func estimateJoin(j *Join) int64 {
	// M0142-0012: R25 (plan-parity-fix-take2) decomposed the fused
	// `*NestedLoopIndexJoin` into a generic `Join{Algo: NestedLoop,
	// Lateral: true, Right: *IndexScan/*IndexOnlyScan}` whose probe key
	// lives on the index leaf's own Key/Keys (an `*OuterColumnRef`
	// nestloop param), not in Predicate — createNestLoopIndexJoinPlan /
	// outerParamKey (createplannl.go). `joinEquiPairs` below always finds
	// zero pairs on this shape, so without this arm every such join fell
	// to the crude `l*r*0.005`/`max(l,r)`-capped fallback (measured at
	// 224/6347 call-site hits across TPC-H/TPC-DS by M0142-0012a).
	// estimateLateralIndexJoin is estimateNLIndexJoin's twin for it.
	if j.Lateral && isLateralIndexProbe(j.Right) {
		return estimateLateralIndexJoin(j)
	}
	l := EstimateRows(j.Left)
	r := EstimateRows(j.Right)
	if l <= 0 || r <= 0 {
		return 0
	}
	if j.Type == JoinTypeCross {
		return l * r
	}
	// SEMI / ANTI: the output is a subset of the OUTER input, so the
	// inner's size enters only through the match fraction. Mirrors
	// costsize.c's JOIN_SEMI / JOIN_ANTI arms; the residual is folded
	// into `jselec` because a row only counts as matched when the whole
	// join condition holds.
	leftAnti := j.Type == JoinTypeAnti || j.Type == JoinTypeLeft && j.NoMatch
	if j.Type == JoinTypeSemi || leftAnti {
		sel := semiJoinMatchFraction(j, r) * joinResidualSelectivity(j)
		if sel > 1 {
			sel = 1
		}
		if leftAnti {
			sel = 1 - sel
		}
		return scaleByFloat(l, sel)
	}
	if j.Algo == JoinAlgoHash || j.Algo == JoinAlgoMerge {
		// M0127-P5.6-f: EVERY equi-pair is priced, and the pairs a proven
		// key covers are priced by the key instead. See the function header
		// and joinkeyproof.go for why the two are one change.
		pairs := joinEquiPairs(j)
		sk := superkeyJoinEstimate(j, pairs)
		sel := sk.sel
		measured := sk.fired || sk.boundProven
		for i, p := range pairs {
			if i < len(sk.covered) && sk.covered[i] {
				continue
			}
			// M0127-P5.6-e-iii: the right key is resolved in the MERGED
			// left‖right space it is written in, the same shift the
			// SEMI/ANTI path has used since P5.6-e-ii. Before that the
			// right side of an equi-join never entered `max(nd)` at all,
			// so a PK-FK join divided by the FK side's ndistinct only.
			if mcvSel, ok := eqjoinselInnerMCV(j, p); ok {
				// take2 P1-15: both sides have MCV lists, so upstream's
				// pairwise branch is available and is strictly better
				// informed than 1/max(nd).
				sel *= mcvSel
				measured = true
			} else if nd := pairNDistinct(j, p); nd > 0 {
				sel *= pairNullSelectivity(j, p) / float64(nd)
				measured = true
			} else {
				// `clauselist_selectivity` charges an unmeasurable
				// equijoin the selfuncs.h constant and multiplies it in
				// with the rest; it does not abandon the measured pairs.
				sel *= defaultEqSelectivity * pairNullSelectivity(j, p)
			}
		}
		if measured {
			// Computed in float64 and saturated rather than as the former
			// `(l*r)/nd`: with the divisors now applied AFTER the product,
			// a deep chain's `l*r` would wrap int64 negative before the
			// divide and `clampRowEst` would pin the garbage to 1. Same
			// reason `satRowsMulDiv` exists on the DP side (bushy.go).
			rows := float64(l) * float64(r) * sel * joinResidualSelectivity(j)
			// The key-implied bound (04 §3.3). `rowsBound` is +Inf unless a
			// proven key makes one side's rows an upper bound on the
			// output, so this is a no-op on every join that proved nothing.
			// It is STRUCTURAL — a counting argument, not a heuristic —
			// which is why, unlike the max(l,r) cap below, it is allowed to
			// touch a measured estimate.
			if rows > sk.rowsBound {
				rows = sk.rowsBound
			}
			return saturateRowEst(outerJoinRowFloor(j, rows, l, r))
		}
	}
	est := scaleByFloat(l*r, defaultEqSelectivity)
	if est < 1 {
		return 1
	}
	// M0126-0010: cap fallback estimate at max input size.
	mx := l
	if r > mx {
		mx = r
	}
	if est > mx {
		est = mx
	}
	// Upstream applies the outer-join clamp to whatever `jselec` produced, not
	// only to a measured one, so the unmeasurable fallback gets it too.
	return saturateRowEst(outerJoinRowFloor(j, float64(est), l, r))
}

// outerJoinRowFloor is `calc_joinrel_size_estimate`'s outer-join clamp
// (costsize.c): "the joinqual selectivity has to be clamped using the knowledge
// that the output must be at least as large as the non-nullable input".
//
//	case JOIN_LEFT:  if (nrows < outer_rows) nrows = outer_rows;
//	case JOIN_FULL:  if (nrows < outer_rows) nrows = outer_rows;
//	                 if (nrows < inner_rows) nrows = inner_rows;
//
// goopg keeps JOIN_RIGHT as its own type where upstream has already commuted it
// into a JOIN_LEFT, so RIGHT's non-nullable input is the INNER one — the same
// rule read from the other side.
//
// M0127-P5.6-g-ii. `estimateJoin` has never had an outer-join arm: LEFT / RIGHT
// / FULL fall through to the INNER product, which is upstream's first line for
// all of them, and the clamp was the missing second line. It stayed invisible
// because a LEFT join's key column typically resolved to nothing, so the
// estimate came out of the `defaultEqSelectivity` fallback below, which caps at
// `max(l, r)` and could not go under the outer's own count by accident. The
// grouping-node arm above made those keys resolvable, and Q77's
// `store LEFT JOIN (… GROUP BY s_store_sk)` immediately estimated 885 rows for
// a join that emits at least its outer's 8 885 — an impossible number, and a
// pre-existing defect this exposed rather than caused.
func outerJoinRowFloor(j *Join, rows float64, l, r int64) float64 {
	switch j.Type {
	case JoinTypeLeft:
		if rows < float64(l) {
			return float64(l)
		}
	case JoinTypeRight:
		if rows < float64(r) {
			return float64(r)
		}
	case JoinTypeFull:
		if rows < float64(l) {
			rows = float64(l)
		}
		if rows < float64(r) {
			rows = float64(r)
		}
	}
	return rows
}

// semiJoinMatchFraction is the fraction of OUTER rows expected to have
// at least one join partner — upstream's `eqjoinsel_semi`
// (selfuncs.c) over the join's whole equi-key list.
//
// M0127-P5.6-f made it fold over EVERY equi-pair rather than only
// (LeftKey, RightKey). `clauselist_selectivity` multiplies the per-clause
// `eqjoinsel_semi` results, and the residual now excludes every pair
// (`joinEquiPairs`), so a second equated column that used to be priced by
// `clauseSelectivity` inside the residual is priced by its own match fraction
// here instead. Pricing it in neither place is the defect this closes.
func semiJoinMatchFraction(j *Join, innerRows int64) float64 {
	sel := 1.0
	for _, p := range joinEquiPairs(j) {
		f := semiPairMatchFraction(j, p, innerRows)
		// M0146-0009g: eqjoinsel's SEMI/ANTI arm (selfuncs.c:2417), after
		// eqjoinsel_semi — Ssemi <= N2 * Sinner. The search-side twin is
		// `joinClauseSelectivityForJoin`.
		if innerRows > 0 {
			if in := semiPairInnerSelectivity(j, p, keyColumnStats(p.Left, j.Left), rightExprStats(j, p.Right)); float64(innerRows)*in < f {
				f = float64(innerRows) * in
			}
		}
		sel *= f
	}
	return sel
}

// semiPairMatchFraction is `eqjoinsel_semi` (selfuncs.c) for ONE pair.
//
// The nd2 clamp is load-bearing and asymmetric, for the reason upstream states:
// it is the ONLY pathway by which a restriction on the inner relation reaches a
// SEMI/ANTI size estimate, since the inner's row count is otherwise unused.
// Clamping nd1 as well would double-count the outer's own restrictions. A
// clamped nd2 also stops being "default": an inner relation smaller than
// `defaultNumDistinct` bounds its own distinct count exactly.
//
// M0127-P5.6-g added the two pieces the first cut left out, and they are one
// change because they fail in the same direction (09 §5.7):
//
//   - **The MCV arm.** Upstream takes it FIRST when both sides have an MCV
//     list, matches the two lists against each other, and estimates only the
//     UNCERTAIN remainder with the nd heuristic. The heuristic alone is a
//     rounding function on real data: with a truthful ndistinct (P5.6-e-iii)
//     the `nd1 <= nd2` test succeeds on every PK-FK-shaped semi-join, the
//     fraction is exactly 1.0, and JOIN_ANTI's `outer · (1 - jselec)` then
//     floors at 1 row — Q21's final ANTI read 4 003× under, Q19 131× under,
//     Q16 85× under. A matched-MCV mass is a MEASURED lower bound on the match
//     fraction, so it is also the only thing that can pull the estimate off
//     those two rails.
//   - **`(1 - nullfrac1)`.** A NULL outer row matches nothing in a semi-join;
//     upstream multiplies every branch's result by the outer's null fraction
//     complement, including the punt. goopg dropped the factor entirely, which
//     is a pure over-estimate whenever the outer key is nullable.
//
// Divergences from upstream, both recorded in the ledger: MCV equality is
// TEXT equality over the stored renderings rather than a call through the
// operator's `oprcode` (goopg stores MCVs as strings — same convention as
// `eqSelectivityForColumn`), and only the inner INPUT's rows clamp nd2, not
// also `vardata2->rel->rows`.
func semiPairMatchFraction(j *Join, p JoinKeyPair, innerRows int64) float64 {
	nd1 := float64(keyNDistinct(p.Left, j.Left))
	nd2 := float64(rightExprNDistinct(j, p.Right))
	st1 := keyColumnStats(p.Left, j.Left)
	st2 := rightExprStats(j, p.Right)

	nullfrac1 := 0.0
	if st1 != nil {
		nullfrac1 = st1.NullFrac
	}

	nd1Known := nd1 > 0
	nd2Known := nd2 > 0
	if !nd2Known {
		nd2 = defaultNumDistinct
	}
	// Only the inner INPUT's rows clamp nd2 here; the search-side twin
	// (`eqJoinSelectivitySemi`, joinselectivity.go) applies upstream's
	// `vardata2->rel->rows` clamp as well. Ledger `C-05
	// plan-node-semi-nd2-rel-rows`.
	if innerRows > 0 && nd2 >= float64(innerRows) {
		nd2 = float64(innerRows)
		nd2Known = true
	}
	return eqjoinselSemiCore(st1, st2, nd1, nd2, nd1Known, nd2Known, nullfrac1,
		joinKeyTypeName(p.Left, j.Left), joinKeyTypeName(p.Right, j.Left))
}

// semiPairInnerSelectivity is `eqjoinsel_inner` for one pair, as eqjoinsel
// computes it "in all cases" before its jointype switch: the MCV arm when
// both sides carry lists, else (1-nullfrac1)(1-nullfrac2)/max(nd1, nd2) over
// the UNCLAMPED nds (eqjoinsel_semi clamps only its own copy of nd2).
func semiPairInnerSelectivity(j *Join, p JoinKeyPair, st1, st2 *catalog.ColumnStats) float64 {
	if sel, ok := eqjoinselInnerMCV(j, p); ok {
		return sel
	}
	nd1 := float64(keyNDistinct(p.Left, j.Left))
	nd2 := float64(rightExprNDistinct(j, p.Right))
	if nd1 <= 0 {
		nd1 = defaultNumDistinct
	}
	if nd2 <= 0 {
		nd2 = defaultNumDistinct
	}
	sel := 1.0
	if st1 != nil {
		sel *= 1 - st1.NullFrac
	}
	if st2 != nil {
		sel *= 1 - st2.NullFrac
	}
	return sel / math.Max(nd1, nd2)
}

// eqjoinselSemiCore is `eqjoinsel_semi`'s body AFTER the nd2 clamps
// (selfuncs.c:2668-2760): the MCV arm when both sides carry an MCV list,
// otherwise the nd heuristic. C-05 factored it out of `semiPairMatchFraction`
// so that the plan-node estimator (above) and the join search's
// `eqJoinSelectivitySemi` (joinselectivity.go) compute the SAME number from
// the same inputs — two copies of this arithmetic are exactly the sibling-path
// shape that silently diverges (hard-won rule #2). The callers own the nd
// resolution and the clamps, which is where they legitimately differ.
//
// `nd1Known`/`nd2Known` are the complements of upstream's `isdefault1/2`: a
// clamped nd2 counts as known, because an inner relation smaller than
// DEFAULT_NUM_DISTINCT bounds its own distinct count exactly.
// joinKeyTypeName resolves a join-key expression's declared type name for
// the MCV-MCV pairing's bpchar check ("" when the key is not a plain column
// reference or the type is unknown). `bpchar = bpchar` resolves to bpchareq
// (varchar.c:743), so a char(N) list joined to a char(M) list pairs on
// truelen values — byte-equal pairing of the padded stamped forms would
// miss whenever the widths differ (M0146-0009b).
func joinKeyTypeName(e Expr, side Node) string {
	switch k := e.(type) {
	case *ColumnRef:
		return k.Type.Name
	case *OuterColumnRef:
		if ref, ok := resolveBaseColumn(k.Index, side); ok {
			return columnTypeByName(ref.table, ref.col)
		}
	}
	return ""
}

// eqjoinselSemiCore is `eqjoinsel_semi`'s body AFTER the nd2 clamps
// (selfuncs.c): the caller supplies the already-clamped distinct counts and
// flags. `type1`/`type2` are the join columns' catalog type names — MCV
// pairing needs them because a `bpchar = bpchar` join compares on truelen
// values (bpchareq, varchar.c:743) while every other type pairs byte-equal.
func eqjoinselSemiCore(st1, st2 *catalog.ColumnStats, nd1, nd2 float64, nd1Known, nd2Known bool, nullfrac1 float64, type1, type2 string) float64 {
	if st1 != nil && st2 != nil && len(st1.MCV) > 0 && len(st2.MCV) > 0 {
		bp := isBpcharTypeName(type1) && isBpcharTypeName(type2)
		mcvKey := func(v string) string {
			if bp {
				return strings.TrimRight(v, " ")
			}
			return v
		}
		// "The clamping above could have resulted in nd2 being less than
		// sslot2->nvalues; in which case, we assume that precisely the nd2 most
		// common values in the relation will appear in the join input"
		// (selfuncs.c) — the MCV list is frequency-ordered, so the prefix is
		// the right truncation.
		clamped2 := len(st2.MCV)
		if float64(clamped2) > nd2 {
			clamped2 = int(nd2)
		}
		// review/260831 OP1-2: the pairing used to be a nested loop over both
		// MCV lists — up to statistics_target^2 (10,000 by default) string
		// comparisons per selectivity estimate. Indexing the second list by
		// value and consuming each entry once is the same pairing: "each MCV
		// matches at most one member of the other list", and taking the LOWEST
		// unused index for a value is exactly what the inner scan did.
		firstByValue := make(map[string]int, clamped2)
		for k := clamped2 - 1; k >= 0; k-- {
			firstByValue[mcvKey(st2.MCV[k].Value)] = k // lowest index wins
		}
		matched2 := make([]bool, clamped2)
		matchFreq1, nmatches := 0.0, 0
		for i := range st1.MCV {
			k, ok := firstByValue[mcvKey(st1.MCV[i].Value)]
			if !ok {
				continue
			}
			// An MCV list holds distinct values, so the map answers directly;
			// the forward scan only runs if one ever holds duplicates, and it
			// then picks the same "lowest still-unused index" the old nested
			// loop did.
			for k < clamped2 && matched2[k] && mcvKey(st2.MCV[k].Value) == mcvKey(st1.MCV[i].Value) {
				k++
			}
			if k >= clamped2 || matched2[k] || mcvKey(st2.MCV[k].Value) != mcvKey(st1.MCV[i].Value) {
				continue
			}
			matched2[k] = true
			nmatches++
			matchFreq1 += st1.MCV[i].Frequency
		}
		matchFreq1 = clampProbability(matchFreq1)

		// The matched MCVs are known to have partners, so they are discounted
		// from BOTH distinct counts before the heuristic prices the rest.
		uncertainFrac := 0.5
		if nd1Known && nd2Known {
			rem1, rem2 := nd1-float64(nmatches), nd2-float64(nmatches)
			if rem1 <= rem2 || rem2 < 0 {
				uncertainFrac = 1.0
			} else {
				uncertainFrac = rem2 / rem1
			}
		}
		uncertain := clampProbability(1.0 - matchFreq1 - nullfrac1)
		return matchFreq1 + uncertainFrac*uncertain
	}

	// Without MCV lists on both sides, only the nd heuristic is available.
	if !nd1Known || !nd2Known {
		return 0.5 * (1.0 - nullfrac1)
	}
	if nd1 <= nd2 {
		return 1.0 - nullfrac1
	}
	return (nd2 / nd1) * (1.0 - nullfrac1)
}

// clampProbability is `CLAMP_PROBABILITY` (selfuncs.h): a probability that
// escaped [0, 1] through accumulated float error or through a stale statistic
// is pinned rather than propagated, because a negative one flips the sign of
// everything multiplied by it.
func clampProbability(p float64) float64 {
	if math.IsNaN(p) || p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

// keyColumnStats is `keyNDistinct`'s whole-row twin: the ANALYZE statistics of
// the base column a LEFT-side key operand resolves to, nil when it resolves to
// no base column or the relation was never analysed.
//
// It goes through `resolveBaseColumn` — the canonical resolver — rather than
// `columnStatsForChild`, for the reason recorded on `baseColumnRef.stats`.
func keyColumnStats(key Expr, side Node) *catalog.ColumnStats {
	cr, ok := key.(*ColumnRef)
	if !ok {
		return nil
	}
	return columnStatsForChildBase(cr.Index, side)
}

// rightExprStats is `rightExprNDistinct`'s whole-row twin, and repeats its
// coordinate shift for the same reason: a RIGHT-side operand's `Index` counts
// from the start of the merged left‖right schema. The two must agree on which
// column they are describing — reading nd from one column and the MCV list of
// another is the P5.6-e-ii/-e-iii defect class in a new place.
func rightExprStats(j *Join, key Expr) *catalog.ColumnStats {
	cr, ok := key.(*ColumnRef)
	if !ok || j.Left == nil {
		return nil
	}
	idx := cr.Index
	if lw := len(j.Left.Output()); lw > 0 && idx >= lw {
		idx -= lw
	}
	return columnStatsForChildBase(idx, j.Right)
}

func columnStatsForChildBase(idx int, child Node) *catalog.ColumnStats {
	if ref, ok := resolveBaseColumn(idx, child); ok {
		return ref.stats
	}
	return nil
}

// rightExprNDistinct resolves a RIGHT-side operand's ndistinct in the
// coordinate space it is actually written in: the operand's `Index` counts
// from the start of the MERGED left‖right schema, so it has to be shifted down
// by the left input's width before it means anything to the right child.
//
// It arrived as `rightKeyNDistinct` on the SEMI/ANTI path only (P5.6-e-ii),
// while the equi-join formula deliberately kept its historical wrong lookup:
// correcting it there removed the M0126-0010 cap from joins whose nd was
// saturated by ANALYZE, and those compound upward. P5.6-e-iii de-saturated
// ANALYZE and moved the equi arm onto this lookup too; P5.6-f generalised it
// from `j.RightKey` to any pair's right operand, which is all the single-key
// wrapper had left to do.
func rightExprNDistinct(j *Join, key Expr) int64 {
	cr, ok := key.(*ColumnRef)
	if !ok || j.Left == nil {
		return 0
	}
	idx := cr.Index
	if lw := len(j.Left.Output()); lw > 0 && idx >= lw {
		idx -= lw
	}
	return columnNDistinctForChild(idx, j.Right)
}

// pairNDistinct is `eqjoinsel`'s divisor for ONE equi-pair: the larger of the
// two sides' ndistinct, which is upstream's `MIN(1/nd1, 1/nd2)` written the
// other way up (selfuncs.c). A key on either side bounds the join's size and
// the estimate is the tighter of the two bounds.
func pairNDistinct(j *Join, p JoinKeyPair) int64 {
	nd := keyNDistinct(p.Left, j.Left)
	if rnd := rightExprNDistinct(j, p.Right); rnd > nd {
		nd = rnd
	}
	return nd
}

// pairNullSelectivity is eqjoinsel's no-MCV strict-operator factor. The MCV
// arm already accounts for non-null mass and must not call this helper.
func pairNullSelectivity(j *Join, p JoinKeyPair) float64 {
	sel := 1.0
	if st := keyColumnStats(p.Left, j.Left); st != nil {
		sel *= 1 - st.NullFrac
	}
	if st := rightExprStats(j, p.Right); st != nil {
		sel *= 1 - st.NullFrac
	}
	return clampProbability(sel)
}

// joinEquiPairs is the join's FULL equi-key list in the coordinate space
// `Predicate` is written in — the list `clauselist_selectivity` would price and
// `Join.Residual` excludes.
//
// `HashKeys` is authoritative when present, but it is filled by a single late
// pass at the tail of `Plan()` (join_hash_keys.go), so it is EMPTY for every
// estimate taken during join-order search — which is most of them, and the ones
// that decide plan shape. Deriving the same list from `Predicate` in that
// window is what keeps the search's estimate and the finished plan's estimate
// answering the same question; `splitAllEqualitiesForHash` is literally the
// function `fillOneJoinHashKeys` uses, so the two cannot disagree about what
// counts as a key. The single (LeftKey, RightKey) pair remains the last resort
// for a join whose Predicate was consumed elsewhere.
func joinEquiPairs(j *Join) []JoinKeyPair {
	if j == nil {
		return nil
	}
	if len(j.HashKeys) > 0 {
		return j.HashKeys
	}
	if j.Left != nil && j.Predicate != nil {
		if pairs := splitAllEqualitiesForHash(j.Predicate, len(j.Left.Output()), nil); len(pairs) > 0 {
			return pairs
		}
	}
	if j.LeftKey != nil && j.RightKey != nil {
		return []JoinKeyPair{{Left: j.LeftKey, Right: j.RightKey}}
	}
	return nil
}

// joinResidualSelectivity prices the conjuncts of the join's ON clause
// that the equi-key formula does NOT already account for — upstream's
// `clauselist_selectivity` over the joinrel's restrictlist, minus the
// clauses `eqjoinsel` answered.
//
// Two restrictions keep this from double-counting, which is the trap
// costsize.c warns about in `calc_joinrel_size_estimate`'s opening
// comment ("we are not double-counting them because they were not
// considered in estimating the sizes of the component rels"):
//
//   - the published `HashKeys` pairs are excluded, because `l·r/nd` IS
//     their selectivity. `Join.Residual()` performs exactly that
//     subtraction for the executor already; the estimator reuses it so
//     the two cannot drift.
//   - only conjuncts referencing BOTH sides count. A single-sided
//     conjunct is a baserestrictinfo in upstream's model and never
//     reaches the joinrel; in goopg it is pushed down as a `*Filter`
//     over the scan and is already priced into `EstimateRows(j.Left)`
//     / `EstimateRows(j.Right)` — even though the planner also leaves
//     a copy in `Predicate` for the executor to re-apply (Q3's
//     three-conjunct `Filter:` is exactly this shape).
//
// The residual is resolved against `j` itself, whose ColumnRef
// coordinates are the merged left‖right space `Predicate` is written
// in — see the `*Join` arm of `columnNDistinctForChild`.
func joinResidualSelectivity(j *Join) float64 {
	if j == nil || j.Predicate == nil || j.Left == nil {
		return 1.0
	}
	// M0127-P5.6-f: the exclusion list is `joinEquiPairs`, the SAME list the
	// estimators above price. It used to be `HashKeys` with a single-pair
	// fallback while `estimateJoin` priced exactly one pair, so a two-pair
	// join like Q9's `l_suppkey = ps_suppkey AND l_partkey = ps_partkey` had
	// its second pair excluded here AND unpriced there — the clause vanished
	// from the estimate entirely (09 §5.4).
	res := j.residualExcluding(joinEquiPairs(j))
	if res == nil {
		return 1.0
	}
	leftWidth := len(j.Left.Output())
	sel := 1.0
	for _, c := range splitAnd(res) {
		if exprSide(c, leftWidth) != sideMixed {
			continue
		}
		sel *= clauseSelectivity(c, j)
	}
	if sel > 1 {
		return 1
	}
	if sel < 0 {
		return 0
	}
	return sel
}

// groupVarKey identifies one grouping variable for the duplicate check.
//
// The relation half is the LEAF SCAN NODE, not the `*catalog.Table`, for the
// reason `baseColumnRef.scan` documents: a self-join puts one table pointer
// behind two scans, and `GROUP BY n1.name, n2.name` is two variables of two
// relations, not one repeated variable.
type groupVarKey struct {
	rel Node
	col string
	// idx distinguishes variables that resolved to no base relation; their
	// only identity is the coordinate they occupy in the child's schema.
	idx int
}

// groupVarInfo is upstream's GroupVarInfo (selfuncs.c:3310) minus `isdefault`,
// which only feeds the SELFLAG_USED_DEFAULT bit no goopg caller reads yet.
// tableOID/attnum carry the variable's catalog identity for the
// estimate_multivariate_ndistinct consumption (B-05c): both are zero when the
// variable resolved to no base relation, and the combo lookup then declines.
type groupVarInfo struct {
	// rel is the leaf scan the variable resolved to, nil when it resolved to
	// no base relation. A nil-rel variable skips the per-relation clamp
	// (there is no `rel->tuples` to clamp against) and multiplies straight
	// into the total, bounded only by the closing input-rows clamp.
	rel       Node
	ndistinct float64
	// rawRows is the relation's unfiltered tuple count — upstream's
	// `rel->tuples`, the clamp denominator.
	rawRows float64
	// tableOID is the base table's catalog OID (0 when unknown). Registry
	// lookups key on it; 0 is fail-closed because no real table has OID 0.
	tableOID uint32
	// attnum is the 1-based catalog attnum (column Ordinal+1), 0 when the
	// column name matched nothing (dropped columns, unresolvable keys).
	attnum int16
}

// estimateAggregate returns the group count via `estimateNumGroups`.
//
// M0127-P5.6-f-vii. What stood here was `child / 2` for anything but a
// single-ColumnRef GROUP BY, and the single-key arm returned the column's
// NDistinct with NO clamp to the input row count. Both halves were wrong in
// the same direction on the TPC-DS corpus: `/2` makes a two-key GROUP BY over
// a wide join look like half the join, and an unclamped NDistinct lets a
// grouped scan of 6 surviving rows claim its column's whole-table 18 000
// distinct values.
func estimateAggregate(a *Aggregate) int64 {
	// M0146-0009q: a Finalize aggregate emits the grouped rel's dNumGroups,
	// which PG estimates once over the ORIGINAL input
	// (create_partial_grouping_paths and the finalize paths in
	// postgres/src/backend/optimizer/plan/planner.c share the grouped rel's
	// rows). Re-estimating over the Gather of partial states sees no column
	// statistics and falls to the default, a tenth of the input — TPC-DS
	// Q59's `CTE Scan on wss` read 6265 of the CTE's 62646 groups. The
	// Partial node's own estimate is exactly the original-input one.
	if a.Mode == AggModeFinal && a.PartialSource != nil && a.PartialSource != a &&
		a.PartialSource.Mode != AggModeFinal {
		return estimateAggregate(a.PartialSource)
	}
	// R61: same searched-input sourcing as the search-rel sizing
	// (`groupCountInputRows`, groupingpaths.go) — EXPLAIN recomputes this
	// arm off the built tree, which carries no PlanCost stamp, so sizing
	// only the search rel leaves display at the recomputed 1 (Q11).
	inputRows := groupCountInputRows(a.Child)
	if len(a.GroupingSets) == 0 {
		return estimateNumGroups(a.GroupExprs, a.Child, inputRows)
	}
	// C-10a: a GROUPING SETS / ROLLUP / CUBE aggregate emits one row per
	// group PER SET, so its output is the SUM over the sets — which is what
	// PG accumulates into `dNumGroups` in `create_grouping_paths` /
	// `consider_groupingsets_paths`
	// (postgres/src/backend/optimizer/plan/planner.c, calling
	// estimate_num_groups once per rollup level).
	//
	// Before this, `a.GroupExprs` alone was estimated — the deduplicated
	// UNION of every set — so an N-set query was priced as though it had one
	// set. That under-states the row count by up to N×, and the error is
	// silent: nothing downstream can tell a rolled-up estimate from a plain
	// one. It reaches `cost_agg` (C-15) and, through `rel.rows`, the
	// LIMIT-to-fraction conversion in `tuple_fraction` (C-17), so it is
	// fixed here, before either consumes it.
	//
	// The empty set `()` — ROLLUP's grand total — contributes exactly one
	// row, which `estimateNumGroups` already answers for an empty expression
	// list.
	perSet, ok := groupingSetGroupCounts(a, inputRows)
	if !ok {
		// Fail-safe: an out-of-range index means the set list and
		// GroupExprs disagree, which the builder should make impossible.
		// Price the whole aggregate the old way rather than silently
		// dropping a dimension, since dropping one under-states further in
		// the same direction.
		return estimateNumGroups(a.GroupExprs, a.Child, inputRows)
	}
	var total int64
	for _, g := range perSet {
		total += g
	}
	if total < 1 {
		return 1
	}
	// CORRECTION (2026-09-06, C-10a scope review): an earlier version of
	// this clamped the accumulated total to `inputRows` and attributed that
	// to upstream. **Upstream does not do it.**
	// `get_number_of_groups` (postgres/src/backend/optimizer/plan/planner.c)
	// accumulates `dNumGroups += rollup->numGroups` with NO clamp on the
	// total; the clamp lives inside each per-set `estimate_num_groups` call,
	// which this function inherits by calling `estimateNumGroups` per set.
	//
	// And the old bound was simply wrong. Each of k sets can legitimately
	// emit up to `inputRows` groups, so the sound ceiling is `k*inputRows`,
	// not `inputRows`: a 4-row input under ROLLUP(a,b) really can produce 6
	// output rows, which the `inputRows` clamp would have under-stated back
	// to 4 — the same direction as the bug this function exists to fix.
	//
	// The ceiling is kept (rather than dropped entirely) as an overflow
	// guard, since `total` is a sum of k independently-clamped estimates.
	if inputRows > 0 {
		if ceiling := inputRows * int64(len(a.GroupingSets)); total > ceiling {
			return ceiling
		}
	}
	return total
}

// groupingSetGroupCounts is get_number_of_groups' per-set loop
// (planner.c): estimate_num_groups over each grouping set's own expressions,
// in a.GroupingSets order. The empty set `()` counts one group. ok is false
// when a set index does not name a group expression.
func groupingSetGroupCounts(a *Aggregate, inputRows int64) ([]int64, bool) {
	out := make([]int64, 0, len(a.GroupingSets))
	for _, set := range a.GroupingSets {
		exprs := make([]Expr, 0, len(set))
		for _, idx := range set {
			if idx < 0 || idx >= len(a.GroupExprs) {
				return nil, false
			}
			exprs = append(exprs, a.GroupExprs[idx])
		}
		out = append(out, estimateNumGroups(exprs, a.Child, inputRows))
	}
	return out, true
}

// estimateNumGroups is `estimate_num_groups` (selfuncs.c:3449): the number of
// distinct combinations of `groupExprs` among `inputRows` rows arriving from
// `child`.
//
// The method is upstream's five numbered steps, and the two that carry the
// weight are 4 and the closing clamp:
//
//   - Reduce the expressions to their unique variables (step 2): `f(x)` is
//     treated as `x`, because a function cannot increase the distinct count
//     and rarely reduces it much.
//   - Per SOURCE RELATION, multiply the variables' distinct counts, then clamp
//     to the relation's tuple count — divided by 10 when more than one
//     variable, since the worst-case product assumes independence the columns
//     usually do not have, but never below the largest single ndistinct
//     (step 4).
//   - Multiply across relations (step 5), then clamp the whole thing to
//     `inputRows`. That last clamp is what the old `/2` was a crude stand-in
//     for, and it is strictly better: a group count can never exceed the rows
//     being grouped, but it also has no reason to be exactly half of them.
//
// Three upstream refinements are deliberately absent and ledgered rather than
// faked: the equivalence-class de-duplication of step 3 (goopg's planner has
// no EC structure at estimate time), the ITERATIVE remainder of
// estimate_multivariate_ndistinct (B-05c consumes only the exact-set hit; a
// partial combo match falls back to the full independence product rather than
// pricing the remainder separately), and the boolean short-circuit ("a
// boolean expression contributes 2 groups"), which needs an `exprType` this
// package does not have. A boolean COLUMN still answers 2 through its own
// ANALYZE ndistinct; only boolean-valued EXPRESSIONS fall through to the
// default.
func estimateNumGroups(groupExprs []Expr, child Node, inputRows int64) int64 {
	rows := float64(inputRows)
	if rows < 1 {
		// clamp_row_est: never estimate zero groups, it divides by zero
		// upstream in every consumer.
		rows = 1
	}
	if len(groupExprs) == 0 {
		return 1
	}
	groupExprs, child = belowProjects(groupExprs, child)

	var varinfos []groupVarInfo
	seen := make(map[groupVarKey]bool)
	for i, ge := range groupExprs {
		// "If examine_variable is able to deduce anything about the GROUP BY
		// expression, treat it as a single variable even if it's really more
		// complicated."
		if ref, k, ok := exprKeyVariable(ge, child); ok {
			nd := ref.rawRows
			if !k.unique {
				nd = float64(k.stats.ResolvedNDistinct(ref.rawRows))
			}
			key := groupVarKey{rel: ref.scan, col: k.name}
			if !seen[key] {
				seen[key] = true
				varinfos = append(varinfos, groupVarInfo{rel: ref.scan, ndistinct: groupVarNDistinct(nd, ref.rawRows), rawRows: ref.rawRows, tableOID: ref.table.OID})
			}
			continue
		}
		vars, enumerated := groupVarsOfExpr(ge)
		if len(vars) == 0 && !enumerated {
			// An expression this package cannot decompose is still a
			// grouping variable; it just has no statistics. Keyed by its
			// POSITION so two opaque expressions count as two variables.
			varinfos = append(varinfos, groupVarInfo{ndistinct: defaultNumDistinct})
			seen[groupVarKey{idx: -1 - i}] = true
			continue
		}
		for _, cr := range vars {
			key, info := examineGroupVar(cr, child)
			if seen[key] {
				// "Drop exact duplicates" (add_unique_group_var):
				// GROUP BY a, a + b is GROUP BY a, b.
				continue
			}
			seen[key] = true
			varinfos = append(varinfos, info)
		}
	}
	// An all-constant GROUP BY list is one group. (Upstream also returns
	// `input_rows` here when the expression contains a volatile function;
	// goopg has no volatility catalog in the planner, so that arm is the
	// ledgered gap `estimate-num-groups volatile-groupexpr`.)
	if len(varinfos) == 0 {
		return 1
	}

	numdistinct := 1.0
	relOrder := make([]Node, 0, len(varinfos))
	byRel := make(map[Node][]groupVarInfo, len(varinfos))
	for _, vi := range varinfos {
		if vi.rel == nil {
			numdistinct *= vi.ndistinct
			continue
		}
		if _, ok := byRel[vi.rel]; !ok {
			relOrder = append(relOrder, vi.rel)
		}
		byRel[vi.rel] = append(byRel[vi.rel], vi)
	}

	for _, rel := range relOrder {
		vis := byRel[rel]
		reldistinct := 1.0
		relmax := 1.0
		if mv, ok := groupComboNDistinct(vis); ok {
			// estimate_multivariate_ndistinct exact-set hit (B-05c): the
			// measured combo replaces the independence product. The clamp
			// and the Yao/Dell'Era restriction term below apply unchanged —
			// upstream applies them to the multivariate value too — and
			// relmax takes the combo so the floor ("surely at least that
			// many groups") stays consistent with the value in use.
			reldistinct, relmax = mv, mv
		} else {
			for _, vi := range vis {
				reldistinct *= vi.ndistinct
				if relmax < vi.ndistinct {
					relmax = vi.ndistinct
				}
			}
		}
		tuples := vis[0].rawRows
		if tuples <= 0 {
			// "Sanity check --- don't divide by zero if empty relation":
			// upstream skips the relation's whole contribution.
			continue
		}
		clamp := tuples
		if len(vis) > 1 {
			clamp *= 0.1
			if clamp < relmax {
				clamp = relmax
				if clamp > tuples {
					clamp = tuples
				}
			}
		}
		if reldistinct > clamp {
			reldistinct = clamp
		}
		filteredRows := -1.0
		if filtered, ok := relFilteredRows(child, rel); ok {
			filteredRows = filtered
		}
		if filteredRows >= 0 && reldistinct > 0 && filteredRows < tuples {
			// Yao/Dell'Era: selecting p of N rows from n uniformly
			// distributed distinct values is expected to yield
			// n·(1 - ((N-p)/N)^(N/n)) of them. This is the only term that
			// knows the relation was FILTERED, and it is why grouping a
			// heavily restricted relation inside a fan-out join does not
			// claim the whole table's distinct count.
			reldistinct *= 1 - math.Pow((tuples-filteredRows)/tuples, tuples/reldistinct)
		}
		traceGroupRelation(rel, vis, tuples, filteredRows, reldistinct)
		numdistinct *= clampRowEstF(reldistinct)
	}

	numdistinct = math.Ceil(numdistinct)
	if numdistinct > rows {
		numdistinct = rows
	}
	return saturateRowEst(numdistinct)
}

// groupVarsOfExpr is `pull_var_clause` for one GROUP BY item: the ColumnRefs
// the expression reads, in order, plus whether the walk was EXHAUSTIVE.
//
// The second return is what separates upstream's two variable-free cases. A
// fully enumerated expression that yielded no ColumnRef genuinely has no
// variables — a literal, or `date '2000-01-01'` — and upstream ignores it
// ("either it is a constant (and we can ignore it) or it contains a volatile
// function"; the volatile arm, which returns `input_rows`, is the ledgered gap
// `estimate-num-groups volatile-groupexpr`). An expression `exprChildSlots`
// does not enumerate yielded nothing only because the walk gave up, and
// ignoring THAT would silently drop a grouping key; the caller gives it
// DEFAULT_NUM_DISTINCT instead.
//
// `scopeIgnore` matches upstream's treatment of a sub-select inside a grouping
// expression: by the time `estimate_num_groups` runs it is a SubPlan, which
// `pull_var_clause` does not descend into.
func groupVarsOfExpr(e Expr) ([]*ColumnRef, bool) {
	var out []*ColumnRef
	var value []Expr
	enumerated := walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(n Expr) bool {
			if cr, ok := n.(*ColumnRef); ok {
				out = append(out, cr)
			}
			if c, ok := n.(*CaseExpr); ok && c.PlaceHolder {
				value = append(value, c.Whens[0].Then) // PVC_RECURSE_PLACEHOLDERS
				return false
			}
			return true
		},
	})
	for _, v := range value {
		vars, all := groupVarsOfExpr(v)
		out, enumerated = append(out, vars...), enumerated && all
	}
	return out, enumerated
}

// belowProjects returns the columns exprs of child as the expressions that its
// projections compute, over what is below them.
func belowProjects(exprs []Expr, child Node) ([]Expr, Node) {
	for {
		p, ok := child.(*Project)
		if !ok {
			return exprs, child
		}
		below := make([]Expr, len(exprs))
		for i, e := range exprs {
			cr, ok := e.(*ColumnRef)
			if !ok || cr.Index < 0 || cr.Index >= len(p.Targets) {
				return exprs, child
			}
			below[i] = p.Targets[cr.Index]
		}
		exprs, child = below, p.Child
	}
}

// examineGroupVar is `examine_variable` + `get_variable_numdistinct` for one
// grouping variable.
func examineGroupVar(cr *ColumnRef, child Node) (groupVarKey, groupVarInfo) {
	if cr.Index >= 0 {
		if ref, ok := resolveBaseColumn(cr.Index, child); ok {
			var oid uint32
			var attnum int16
			if ref.table != nil {
				oid = ref.table.OID
				attnum, _ = attnumOfColumn(ref.table, ref.col)
			}
			info := groupVarInfo{
				rel:       ref.scan,
				ndistinct: groupVarNDistinct(float64(ref.ndistinct), ref.rawRows),
				rawRows:   ref.rawRows,
				tableOID:  oid,
				attnum:    attnum,
			}
			traceGroupVar(cr, ref, info, "base")
			return groupVarKey{rel: ref.scan, col: ref.col}, info
		}
		// `get_variable_numdistinct`'s isunique branch: a column that is the
		// sole grouping key of an intervening grouped node is unique in that
		// node's output, so its distinct count is that node's row count. No
		// base relation means no per-relation clamp — see groupVarInfo.rel.
		if nd, ok := groupUniqueNDistinct(cr.Index, child); ok && nd > 0 {
			info := groupVarInfo{ndistinct: float64(nd)}
			traceGroupVar(cr, baseColumnRef{}, info, "group-unique")
			return groupVarKey{idx: cr.Index}, info
		}
	}
	info := groupVarInfo{ndistinct: defaultNumDistinct}
	// M0146-0005bb: examine_variable still knows WHICH relation a
	// statistics-less variable belongs to — a subquery or CTE RTE whose
	// output PG cannot drill into (a set operation, a grouped body) — and
	// estimate_num_groups clamps per relation: at most rel->tuples, a tenth
	// of it when several variables come from that relation. Without the
	// relation, TPC-DS Q75's five grouping columns over its UNION subquery
	// multiplied freely up to the input rows (124831 groups; PG 12155 =
	// 121550 / 10).
	if src := groupVarSourceNode(cr.Index, child, 0); src != nil {
		info.rel = src
		info.rawRows = float64(EstimateRows(src))
		traceGroupVar(cr, baseColumnRef{}, info, "default-rel")
		return groupVarKey{rel: src, idx: cr.Index}, info
	}
	traceGroupVar(cr, baseColumnRef{}, info, "default")
	return groupVarKey{idx: cr.Index}, info
}

// groupVarSourceNode finds the relation-level node that produces output
// column idx of child — the node PG would name as the variable's RTE when it
// has no statistics for it. It walks the same row-preserving wrappers and
// join sides resolveBaseColumn does and stops at the first node that is
// neither: a set operation, an aggregate, a CTE or subquery scan, a VALUES
// list. Base scans are resolveBaseColumn's business and return nil here, as
// does an index that cannot be followed; nil keeps the relation-less
// default.
func groupVarSourceNode(idx int, child Node, depth int) Node {
	if child == nil || idx < 0 || depth > 64 {
		return nil
	}
	switch x := child.(type) {
	case *SeqScan, *IndexScan, *IndexOnlyScan, *BitmapHeapScan, *TidScan, *ForeignScan:
		return nil
	case *Filter:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *Sort:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *IncrementalSort:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *Limit:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *LockRows:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *Gather:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *GatherMerge:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *Memoize:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *Materialize:
		return groupVarSourceNode(idx, x.Child, depth+1)
	case *Project:
		if idx < len(x.Targets) {
			if cr, ok := x.Targets[idx].(*ColumnRef); ok {
				return groupVarSourceNode(cr.Index, x.Child, depth+1)
			}
		}
		// A computed column is the subquery's own output: the Project is
		// the relation.
		return x
	case *Join:
		if x.Left == nil || x.Right == nil {
			return nil
		}
		if lw := x.leftOutputWidth(); idx >= lw {
			return groupVarSourceNode(idx-lw, x.Right, depth+1)
		}
		return groupVarSourceNode(idx, x.Left, depth+1)
	case *NestedLoopIndexJoin:
		if x.Outer == nil {
			return nil
		}
		ow := len(x.Outer.Output())
		if idx >= ow {
			return groupVarSourceNode(idx-ow, x.Inner, depth+1)
		}
		return groupVarSourceNode(idx, x.Outer, depth+1)
	case *SetOp:
		// A partitioned or inherited table expands to a UNION ALL of its
		// members, but it is ONE relation to PG, whose variables read the
		// parent's inherited statistics (pg_statistic stainherit), not the
		// statistics-less subquery default. Leave those to the existing
		// path rather than clamp them as a subquery.
		if setOpExpandsTableHierarchy(x) {
			return nil
		}
	}
	return child
}

// setOpExpandsTableHierarchy reports whether a UNION ALL is a partitioned or
// inherited table's expansion: some member scans a partition or an
// inheritance child.
func setOpExpandsTableHierarchy(so *SetOp) bool {
	// Members are collected across every UNION ALL link, parallel-aware or
	// merging ones included (unionAllMembers declines those), since a
	// partition Append is routinely parallel.
	var members []Node
	var collect func(n Node, depth int)
	collect = func(n Node, depth int) {
		if l, ok := n.(*SetOp); ok && l.Op == parser.SetOpUnion && l.All && depth < 64 {
			collect(l.Left, depth+1)
			collect(l.Right, depth+1)
			return
		}
		members = append(members, n)
	}
	collect(so, 0)
	for _, m := range members {
		tbl := memberTable(m)
		if tbl != nil && (tbl.PartitionParentOID != 0 || len(tbl.InheritsParentOIDs) > 0) {
			return true
		}
	}
	return false
}

// traceGroupVar writes the evidence estimateNumGroups consumes for one GROUP
// BY variable. It shares the opt-in DP trace switch so corpus captures can
// explain a group-count collapse without adding a default-path cost or a
// second diagnostic configuration surface.
func traceGroupVar(cr *ColumnRef, ref baseColumnRef, info groupVarInfo, source string) {
	if !pathTraceEnabled || cr == nil {
		return
	}
	table := "-"
	if ref.table != nil {
		table = ref.table.Name
	}
	fmt.Fprintf(os.Stderr,
		"GROUPTRACE source=%s index=%d name=%s table=%s col=%s ndistinct=%g rawrows=%g\n",
		source, cr.Index, cr.Name, table, ref.col, info.ndistinct, info.rawRows)
}

// traceGroupRelation records the per-relation product after its tuple clamp
// and optional Yao/Dell'Era restriction term. A negative filtered value means
// the plan walk deliberately declined to treat the relation as filtered.
func traceGroupRelation(rel Node, vis []groupVarInfo, tuples, filtered, ndistinct float64) {
	if !pathTraceEnabled || len(vis) == 0 {
		return
	}
	first := vis[0]
	fmt.Fprintf(os.Stderr,
		"GROUPTRACE relation=%T tableoid=%d attnum=%d vars=%d tuples=%g filtered=%g ndistinct=%g\n",
		rel, first.tableOID, first.attnum, len(vis), tuples, filtered, ndistinct)
}

// groupVarNDistinct is the tail of `get_variable_numdistinct` (selfuncs.c:6341)
// for goopg's stats shape, where `ColumnStats.NDistinct` is already the
// ABSOLUTE count (the negative-fraction form lives in `NDistinctFrac` and is
// scaled out before it reaches `baseColumnRef`).
func groupVarNDistinct(nd, rawRows float64) float64 {
	if nd > 0 {
		return nd
	}
	if rawRows <= 0 {
		return defaultNumDistinct
	}
	// "With no data, estimate ndistinct = ntuples if the table is small,
	// else use default. We use DEFAULT_NUM_DISTINCT as the cutoff for
	// 'small' so that the behavior isn't discontinuous."
	if rawRows < defaultNumDistinct {
		return rawRows
	}
	return defaultNumDistinct
}

// groupComboNDistinct is the exact-set cut of estimate_multivariate_ndistinct
// (selfuncs.c:4220) for one relation's grouping variables: the registered
// combo ndistinct when the relation's whole GROUP BY attnum set equals one
// registered combination, false (caller's independence product stands) for
// everything else.
//
// Decline cases, each fail-closed toward today's arithmetic:
//   - fewer than two variables (combos cover k>=2; one column's own ndistinct
//     is already the exact answer — upstream requires two matches too);
//   - mixed table OIDs, unknown OID (0), or unknown attnum (0): the set is
//     not one table's columns (cross-relation sets multiply in step 5);
//   - no registered combo with exactly this attnum set (subset, superset, or
//     nothing registered — the empty-registry production case today).
func groupComboNDistinct(vis []groupVarInfo) (float64, bool) {
	if len(vis) < 2 {
		return 0, false
	}
	oid := vis[0].tableOID
	if oid == 0 {
		return 0, false
	}
	attnums := make([]int16, 0, len(vis))
	for _, vi := range vis {
		if vi.tableOID != oid || vi.attnum <= 0 {
			return 0, false
		}
		attnums = append(attnums, vi.attnum)
	}
	return plannerMultivariateNDistinct(oid, attnums)
}

// relFilteredRows answers upstream's `rel->rows` — the estimated row count of
// ONE source relation after its own restriction clauses — for the leaf scan
// `rel` somewhere under `root`.
//
// goopg has no RelOptInfo to read it off, so it is recovered from the plan
// tree: the topmost node whose subtree contains `rel` AND NOTHING ELSE still
// describes that one relation, and its row estimate is the filtered count.
// The moment the walk crosses a join the count stops being single-relation,
// so a join arm SEALS the answer found below it and passes it up unchanged.
//
// Returning false (an unrecognised node on the path, or no path at all) means
// "unknown", and the caller then treats the relation as unfiltered — the same
// conservative direction the pre-M0127-P5.6-f-vii code took by never
// considering restriction at all.
func relFilteredRows(root, rel Node) (float64, bool) {
	rows, found, _ := relFilteredRowsWalk(root, rel)
	return rows, found
}

// indexProbeHasOuterRef reports whether an index scan's probe keys reference
// an outer query level (R62): such a scan is a parameterized probe whose
// per-scan row count is not base-relation restriction evidence. Reuses the
// sibling same-scope detector (subplan interiors stepped over as their own
// scope); unenumerated key shapes decline (true), i.e. decline the evidence,
// the PG-faithful side of the ambiguity.
func indexProbeHasOuterRef(is *IndexScan) bool {
	if is == nil {
		return false
	}
	// Sibling `exprHasOuterRef` (narrowoutput.go) — same-scope outer-level
	// detection, subplans stepped over; unenumerated shapes decline (true),
	// which here means declining per-probe evidence, the PG-faithful side.
	return exprHasOuterRef(is.Key) || exprHasOuterRefList(is.Keys) || exprHasOuterRefList(is.RangePrefix) ||
		exprHasOuterRefList(SAOPProbeExprs(is.SAOPKeys, is.SAOPTail))
}

// bitmapProbeHasOuterRef is indexProbeHasOuterRef for the indexes of a bitmap.
func bitmapProbeHasOuterRef(n Node) bool {
	var inputs []Node
	switch x := n.(type) {
	case *BitmapIndexScan:
		return exprHasOuterRef(x.Key) || exprHasOuterRef(x.LowKey) || exprHasOuterRef(x.HighKey) ||
			exprHasOuterRefList(x.Keys) || exprHasOuterRefList(SAOPProbeExprs(x.SAOPKeys, x.SAOPTail))
	case *BitmapAnd:
		inputs = x.Inputs
	case *BitmapOr:
		inputs = x.Inputs
	default:
		return true
	}
	return slices.ContainsFunc(inputs, bitmapProbeHasOuterRef)
}

func relFilteredRowsWalk(n, rel Node) (rows float64, found, sealed bool) {
	if n == nil {
		return 0, false, false
	}
	if n == rel {
		// R62: decline per-probe restriction evidence. A parameterized
		// probe's per-scan rows are not base-relation evidence — upstream
		// resolves grouping vars to the UNPARAMETERIZED baserel (no Yao
		// discount when it is unfiltered), which the estimate tree does
		// not carry. found=false skips the Yao term exactly in that case.
		if is, ok := n.(*IndexScan); ok && indexProbeHasOuterRef(is) {
			return 0, false, false
		}
		// M0146-0005bq: the index-only twin — since a parameterised probe can
		// be index-only, the same per-probe rows must be declined for it
		// (TPC-DS Q39's `item` probe otherwise read as filtered to 1 row and
		// collapsed the grouping estimate 3911 -> 60).
		if ios, ok := n.(*IndexOnlyScan); ok && ios != nil &&
			(exprHasOuterRef(ios.Key) || exprHasOuterRefList(ios.Keys) || exprHasOuterRefList(SAOPProbeExprs(ios.SAOPKeys, ios.SAOPTail))) {
			return 0, false, false
		}
		if bhs, ok := n.(*BitmapHeapScan); ok && bitmapProbeHasOuterRef(bhs.Outer) {
			return 0, false, false
		}
		return float64(EstimateRows(n)), true, false
	}
	// passthrough: n still describes a single relation if its child does.
	passthrough := func(child Node) (float64, bool, bool) {
		r, f, s := relFilteredRowsWalk(child, rel)
		if !f {
			return 0, false, false
		}
		if s {
			return r, true, true
		}
		return float64(EstimateRows(n)), true, false
	}
	// join: whichever side holds `rel`, its answer is final.
	joinSide := func(children ...Node) (float64, bool, bool) {
		for _, c := range children {
			if r, f, _ := relFilteredRowsWalk(c, rel); f {
				return r, true, true
			}
		}
		return 0, false, false
	}

	switch x := n.(type) {
	case *ForeignScan: // a join of the server
		for _, base := range x.Rels {
			if Node(base) == rel && base.sized != nil {
				return base.sized.Rel.Rows, true, true
			}
		}
		return 0, false, false
	case *Filter:
		return passthrough(x.Child)
	case *Project:
		return passthrough(x.Child)
	case *Sort:
		return passthrough(x.Child)
	case *IncrementalSort:
		return passthrough(x.Child)
	case *Limit:
		return passthrough(x.Child)
	case *SubqueryScan:
		// M0146-0005w: the wrapper's schema is the subplan's own output,
		// so a coordinate crossing it crosses here exactly as it does in
		// resolveBaseColumn — the resolver twins must agree.
		return passthrough(x.Child)
	case *Materialize:
		// M0146-0010: transparent — same rule as SubqueryScan.
		return passthrough(x.Child)
	case *LockRows:
		return passthrough(x.Child)
	case *Gather:
		return passthrough(x.Child)
	case *GatherMerge:
		return passthrough(x.Child)
	case *Memoize:
		if x.Child == nil {
			return 0, false, false
		}
		return passthrough(x.Child)
	case *CTEScan:
		return passthrough(x.Child)
	// M0145-0009 slice 4: the third member of the resolver-arm family
	// (`TestResolverFamilyArmListsAgree` enforces that the three walkers carry
	// the same arms). A `*WindowAgg` is row-preserving — one output row per
	// input row — so it still describes its child's relation and its own
	// `EstimateRows` is that relation's filtered count, which is exactly what
	// `passthrough` returns. Note there is deliberately no `*Aggregate` arm
	// here for the mirror-image reason: an Aggregate's rows are GROUPS, so it
	// does NOT describe its child's relation.
	case *WindowAgg:
		return passthrough(x.Child)
	case *Join:
		return joinSide(x.Left, x.Right)
	case *NestedLoopIndexJoin:
		// Every legal NLI Inner is a parameterized probe. Its one-execution
		// row estimate is consequently not a restriction of the base
		// relation: the probe is re-executed for every Outer row. The probe
		// key is commonly a plain ColumnRef in the outer-row coordinate
		// frame, rather than an OuterColumnRef, so inspecting the key alone
		// cannot recognize this shape (Q39 / R64). Decline it structurally
		// before the ordinary join-side walk reaches the leaf.
		if x.Inner == rel {
			if _, _, _, ok := nliInnerProbe(x.Inner); ok {
				return 0, false, false
			}
		}
		if x.Inner != nil {
			return joinSide(x.Outer, x.Inner)
		}
		return joinSide(x.Outer)
	}
	return 0, false, false
}

func keyNDistinct(key Expr, side Node) int64 {
	cr, ok := key.(*ColumnRef)
	if !ok {
		return 0
	}
	return columnNDistinctForChild(cr.Index, side)
}

// columnNDistinctForChild answers the ANALYZE distinct count for the column at
// logical index `idx` of a plan subtree.
//
// M0127-P5.6-f: the whole walk moved to `resolveBaseColumn` (joinkeyproof.go),
// which resolves the same coordinate to the same base relation and publishes
// the distinct count alongside the uniqueness evidence the superkey prover
// needs. Two lookups over one arm list cannot drift; two arm lists over one
// question demonstrably do (M0125-0038's `*Project` remap and P5.6-e-iii's
// `*Join` arm each went into ONE of the resolvers first, and both divergences
// were live defects). The arm-by-arm history is preserved on the arms
// themselves, where it now lives.
// M0127-P5.6-g-ii added the second answer `get_variable_numdistinct` knows:
// a column that resolves to no base relation because a grouping node stands in
// the way is still UNIQUE in that node's output when it is the sole grouping
// key, and its distinct count is then the node's own row count. The order is
// upstream's — `isunique` overrides `stadistinct` ("assume it is unique no
// matter what pg_statistic says", selfuncs.c:6332) — but the two arms cannot
// both fire on a WHOLE aggregate, because `resolveBaseColumn`'s only
// grouping-node arm is partial-mode-only, deliberately: a general arm would
// shadow `groupUniqueNDistinct`'s exact answers with base-nd overestimates
// (R63; see `groupUniqueNDistinct`). Through a partial, the base-nd answer
// is the groups observed — exact when every worker sees every group,
// bounded by base nd otherwise (R63-#1).
func columnNDistinctForChild(idx int, child Node) int64 {
	if ref, ok := resolveBaseColumn(idx, child); ok {
		return ref.ndistinct
	}
	if nd, ok := groupUniqueNDistinct(idx, child); ok {
		return nd
	}
	// M0145-0009 slice 1 (B-06 gap G1): a CTE-output column whose body is an
	// Aggregate or a UNION of literals resolves to nothing above, so without
	// this arm every such column falls to `defaultNumDistinct`. The synthesis
	// declines any shape it does not recognise, so this can only replace a
	// default with a derived number — never invent one. Ordered LAST so a real
	// catalog resolution always wins.
	if nd, ok := cteSynthNDistinct(idx, child); ok {
		return nd
	}
	return 0
}

// clampRowEstF is `clamp_row_est` (costsize.c:213) in the float domain the
// group estimator works in: at least one row, otherwise rounded to an integer.
// (Upstream's `rint` breaks ties to even and Go's `math.Round` away from zero;
// that differs only on an exact .5 and never by more than one row.)
// subproblemBaseVar is one base relation inside a sub-problem leaf, as
// examine_variable sees it: the relation's table (for its pg_statistic), its
// tuples and its restricted rows.
type subproblemBaseVar struct {
	table  *catalog.Table
	tuples float64
	rows   float64
}

func clampRowEstF(rows float64) float64 {
	if math.IsNaN(rows) || rows <= 1 {
		return 1
	}
	return math.Round(rows)
}

// saturateRowEst converts a float row estimate to the int64 the planner
// carries, clamping to [1, MaxInt64]. `clamp_row_est` (costsize.c) does the
// same at the bottom; the top clamp is goopg's, because its estimates are
// int64 rather than double and a `float64 → int64` conversion out of range is
// implementation-defined in Go (in practice MinInt64 — a negative row count
// that then reads as "1" and poisons every cost above it).
func saturateRowEst(rows float64) int64 {
	if math.IsNaN(rows) || rows < 1 {
		return 1
	}
	if rows >= math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(rows)
}

func scaleByFloat(n int64, sel float64) int64 {
	if n <= 0 {
		return 0
	}
	out := int64(float64(n) * sel)
	if out < 1 {
		return 1
	}
	return out
}

func constInt(e Expr) (int64, bool) {
	if c, ok := e.(*IntegerConst); ok {
		return c.Value, true
	}
	return 0, false
}

// estimateDistinctRows sizes `SELECT DISTINCT` — a grouping over every output
// column — through the same estimate_num_groups analogue GROUP BY uses.
//
// take2 P1-25. Upstream's create_distinct_paths calls estimate_num_groups over
// the distinct clause; goopg returned the child count unchanged, which made a
// DISTINCT look free and left every node above it sized on the ungrouped count.
func estimateDistinctRows(d *Distinct) int64 {
	child := d.Child
	in := EstimateRows(child)
	if len(d.schema) == 0 {
		return in
	}
	exprs := make([]Expr, 0, len(d.schema))
	for _, i := range d.keyCols() {
		c := d.schema[i]
		exprs = append(exprs, &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
	}
	return estimateNumGroups(exprs, child, in)
}

// estimateDistinctOnRows sizes `SELECT DISTINCT ON (k, ...)`: the grouping is
// over the ON list only, not the whole target list.
func estimateDistinctOnRows(d *DistinctOn, child Node) int64 {
	in := EstimateRows(child)
	if len(d.KeyCols) == 0 {
		return in
	}
	out := d.Output()
	exprs := make([]Expr, 0, len(d.KeyCols))
	for _, idx := range d.KeyCols {
		if idx < 0 || idx >= len(out) {
			// A key outside the output schema cannot be resolved to a
			// variable; fall back rather than guess.
			return in
		}
		c := out[idx]
		exprs = append(exprs, &ColumnRef{Index: idx, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
	}
	return estimateNumGroups(exprs, child, in)
}

// eqjoinselInnerMCV is `eqjoinsel_inner`'s MCV branch (selfuncs.c) for ONE
// equi-pair: the estimate available when BOTH sides carry an MCV list.
//
// take2 P1-15. Without it every inner equi-join was priced at
// `1/max(nd1, nd2)` — upstream's no-statistics fallback — even when the
// statistics needed to do better were present. The difference matters most
// exactly where it is most expensive to be wrong: a join between two skewed
// columns, where a handful of values carry most of the rows and the flat
// `1/max(nd)` estimate is off by the skew factor.
//
// Returns ok=false when either side lacks an MCV list, leaving the caller on
// the `1/max(nd)` path, which is also what upstream does.
//
// The pairing rule and its justification are upstream's: "each MCV will match
// at most one member of the other MCV list … if the operator isn't really
// equality, there could be multiple matches --- but we don't look for them,
// both for speed and because the math wouldn't add up".
func eqjoinselInnerMCV(j *Join, p JoinKeyPair) (float64, bool) {
	st1 := keyColumnStats(p.Left, j.Left)
	st2 := rightExprStats(j, p.Right)
	if st1 == nil || st2 == nil || len(st1.MCV) == 0 || len(st2.MCV) == 0 {
		return 0, false
	}
	nd1 := float64(keyNDistinct(p.Left, j.Left))
	nd2 := float64(rightExprNDistinct(j, p.Right))
	if nd1 <= 0 || nd2 <= 0 {
		return 0, false
	}
	// bpchar keys pair on truelen values — bpchareq (varchar.c:743) — so a
	// char(N) list joined to a char(M) list still matches (M0146-0009b).
	bp := isBpcharTypeName(joinKeyTypeName(p.Left, j.Left)) && isBpcharTypeName(joinKeyTypeName(p.Right, j.Left))
	return eqjoinselInnerMCVCore(st1, st2, nd1, nd2, bp)
}

// eqjoinselInnerMCVCore is eqjoinsel_inner's MCV branch over two resolved
// statistics and their ndistincts. It is the one implementation both
// estimators run: the plan-node estimator (eqjoinselInnerMCV) and the join
// search's per-clause estimator (eqJoinSelectivityExt, M0146-0230) — sibling
// paths that must agree, or the search elects plans the node estimate then
// prices differently. bp pairs bpchar values on their trimmed (truelen) form.
func eqjoinselInnerMCVCore(st1, st2 *catalog.ColumnStats, nd1, nd2 float64, bp bool) (float64, bool) {
	if st1 == nil || st2 == nil || len(st1.MCV) == 0 || len(st2.MCV) == 0 || nd1 <= 0 || nd2 <= 0 {
		return 0, false
	}
	// Pair the two lists, each entry consumed at most once. Indexed rather
	// than nested-loop for the reason recorded on the semi arm (review/260831
	// OP1-2): a nested loop is statistics_target^2 comparisons per estimate.
	mcvKey := func(v string) string {
		if bp {
			return strings.TrimRight(v, " ")
		}
		return v
	}
	firstByValue := make(map[string]int, len(st2.MCV))
	for k := len(st2.MCV) - 1; k >= 0; k-- {
		firstByValue[mcvKey(st2.MCV[k].Value)] = k
	}
	matched1 := make([]bool, len(st1.MCV))
	matched2 := make([]bool, len(st2.MCV))
	matchprodfreq, nmatches := 0.0, 0
	for i := range st1.MCV {
		k, ok := firstByValue[mcvKey(st1.MCV[i].Value)]
		if !ok {
			continue
		}
		for k < len(st2.MCV) && matched2[k] && mcvKey(st2.MCV[k].Value) == mcvKey(st1.MCV[i].Value) {
			k++
		}
		if k >= len(st2.MCV) || matched2[k] || mcvKey(st2.MCV[k].Value) != mcvKey(st1.MCV[i].Value) {
			continue
		}
		matched1[i], matched2[k] = true, true
		matchprodfreq += st1.MCV[i].Frequency * st2.MCV[k].Frequency
		nmatches++
	}
	matchprodfreq = clampProbability(matchprodfreq)

	sumFreq := func(mcv []catalog.MCVEntry, matched []bool, want bool) float64 {
		total := 0.0
		for i := range mcv {
			if matched[i] == want {
				total += mcv[i].Frequency
			}
		}
		return clampProbability(total)
	}
	matchfreq1 := sumFreq(st1.MCV, matched1, true)
	unmatchfreq1 := sumFreq(st1.MCV, matched1, false)
	matchfreq2 := sumFreq(st2.MCV, matched2, true)
	unmatchfreq2 := sumFreq(st2.MCV, matched2, false)

	// Total frequency of non-null values NOT in the MCV lists.
	otherfreq1 := clampProbability(1.0 - st1.NullFrac - matchfreq1 - unmatchfreq1)
	otherfreq2 := clampProbability(1.0 - st2.NullFrac - matchfreq2 - unmatchfreq2)

	n1, n2 := float64(len(st1.MCV)), float64(len(st2.MCV))
	nm := float64(nmatches)

	// From relation 1's point of view: known selectivity for matched MCVs,
	// plus unmatched MCVs assumed to match random members of relation 2's
	// non-MCV population, plus non-MCV values assumed to match random members
	// of relation 2's unmatched MCVs plus its non-MCV values.
	totalsel1 := matchprodfreq
	if nd2 > n2 {
		totalsel1 += unmatchfreq1 * otherfreq2 / (nd2 - n2)
	}
	if nd2 > nm {
		totalsel1 += otherfreq1 * (otherfreq2 + unmatchfreq2) / (nd2 - nm)
	}
	totalsel2 := matchprodfreq
	if nd1 > n1 {
		totalsel2 += unmatchfreq2 * otherfreq1 / (nd1 - n1)
	}
	if nd1 > nm {
		totalsel2 += otherfreq2 * (otherfreq1 + unmatchfreq1) / (nd1 - nm)
	}

	// "Use the smaller of the two estimates … to a first approximation, we
	// are estimating from the point of view of the relation with smaller nd."
	sel := totalsel1
	if totalsel2 < sel {
		sel = totalsel2
	}
	if sel <= 0 {
		return 0, false
	}
	return clampProbability(sel), true
}

// setOpArmGroups is build_setop_child_paths' *pNumGroups for one set-operation
// arm: the arm's rows when its own query level groups (GROUP BY, aggregates,
// HAVING, DISTINCT) or is itself a set operation, else estimate_num_groups
// over the arm's output columns. A dropping Project on top marks a new query
// level (`SELECT a FROM (grouped subquery)`), which PG estimates rather than
// counts.
func setOpArmGroups(arm Node, rows int64) int64 {
	top := arm
	for {
		switch x := top.(type) {
		case *Filter:
			top = x.Child
			continue
		case *Sort:
			top = x.Child
			continue
		case *IncrementalSort:
			top = x.Child
			continue
		case *Gather:
			top = x.Child
			continue
		case *SubqueryScan:
			// M0146-0005w: labelling wrapper — strip to the arm's own
			// top so a contained SetOp/Aggregate still reads as
			// already-grouped.
			top = x.Child
			continue
		case *Materialize:
			// M0146-0010: transparent — same strip rule.
			top = x.Child
			continue
		}
		break
	}
	switch top.(type) {
	case *Aggregate, *Distinct, *DistinctOn, *SetOp:
		return rows
	}
	// build_setop_child_paths estimates over the arm's target-list
	// EXPRESSIONS (get_tlist_exprs), so a computed column such as TPC-DS
	// Q8's `substr(ca_zip, 1, 5)` reduces to its variable `ca_zip` and its
	// statistics (estimate_num_groups step 2). A reference to the Project's
	// output column is opaque to examineGroupVar and fell to the 200
	// default, which kept Q8's INTERSECT from putting the 200-group arm on
	// the hashed side as PG does (3203 vs 200 groups).
	if pr, ok := top.(*Project); ok && pr.Child != nil && len(pr.Targets) > 0 {
		g := estimateNumGroups(pr.Targets, pr.Child, rows)
		if g < 1 {
			return 1
		}
		return g
	}
	out := arm.Output()
	if len(out) == 0 {
		return rows
	}
	exprs := make([]Expr, len(out))
	for i, c := range out {
		exprs[i] = &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	g := estimateNumGroups(exprs, arm, rows)
	if g < 1 {
		return 1
	}
	return g
}

// singleLeafScanTable is the leaf partition table the scan (under any
// Filters) reads, when its OID is oid; nil otherwise.
func singleLeafScanTable(scan Node, oid uint32) *catalog.Table {
	for depth := 0; depth < 8 && scan != nil; depth++ {
		switch x := scan.(type) {
		case *Filter:
			scan = x.Child
		case *SeqScan:
			if x.Table != nil && x.Table.OID == oid {
				return x.Table
			}
			return nil
		case *ForeignScan:
			if x.Table.OID == oid {
				return x.Table
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}
