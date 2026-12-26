package optimizer

import "math"

// PlanCost is PostgreSQL's per-node cost annotation — `startup_cost`,
// `total_cost`, `plan_rows` and `plan_width` of `struct Plan`
// (postgres/src/include/nodes/plannodes.h) — carried on goopg's plan nodes.
//
// WHY IT LIVES ON THE NODE. The path search computes a real cost for every
// candidate and `add_path` picks a winner by comparing them, but `createPlan`
// then threw the winning numbers away: EXPLAIN printed the literal string
// `cost=0.00..0.00 ... width=0` on every node of every plan. So no artefact in
// this repository stated what the planner believed, and no artefact could
// attribute a wrong plan to a wrong cost — which is the question the whole
// planner-refactor programme has to answer.
//
// The obvious alternative, a side index built during createPlan and handed to
// the renderer, does not work here. There is no per-statement planner context
// on the chain from `Plan` down to `createPlanNode`, `createPlanNode` returns
// its `outputLayout` bottom-up rather than threading state down, and a
// `map[Node]PlanCost` keyed by pointer would collapse genuinely shared subtrees
// into one entry (a second CTEScan reference shares the same body buffer —
// internal/executor/explain_cte.go). Putting the numbers ON the node dissolves
// all three: no channel is needed, and a shared node has one cost because it
// IS one node. That is also exactly what upstream does.
//
// design: docs/design/not_ralph/planner_refactor_take2/impl/P0-A-explain-instrument.md §3
type PlanCost struct {
	// StartupCost is the cost expended before the first row can be returned.
	StartupCost float64
	// TotalCost is the cost to return all rows.
	TotalCost float64
	// PlanRows is the estimated row count of THIS node.
	PlanRows float64
	// PlanWidth is the estimated average row width in bytes.
	PlanWidth int
	// CostSet distinguishes "priced at zero" from "never priced". Without it
	// a node the search did not produce is indistinguishable from a free one,
	// and the renderer cannot tell which nodes need the legacy derivation.
	CostSet bool
	// PerWorker marks figures that are ONE participant's share: the node was
	// stamped from a partial path (ParallelWorkers > 0), whose rows and cost
	// are per worker by construction (cost_seqscan's parallel arm).
	// perWorkerDisplayRows reads it so a scan already priced per worker is
	// not divided a second time (M0141-S2b-16).
	PerWorker bool
	// Disabled is PG's plan_is_disabled (explain.c): the node's own
	// disabled_nodes exceed the sum over its children — an enable_* GUC
	// turned THIS node off, not something below it. EXPLAIN prints
	// `Disabled: true` for it (M0148-0001f).
	Disabled bool
}

// PlanCostInfo returns the node's cost annotation and whether one was set.
//
// The field names are deliberately `StartupCost`/`PlanRows`/... rather than
// `Startup`/`Rows`: PlanCost is EMBEDDED in node structs, and shorter names
// would collide with existing fields (`Values.Rows`, for one) — a collision
// that promotes silently to whichever field the compiler prefers.
func (c *PlanCost) PlanCostInfo() (PlanCost, bool) { return *c, c.CostSet }

func (c *PlanCost) setPlanCost(v PlanCost) {
	v.CostSet = true
	*c = v
}

// PlanCostCarrier is implemented by every plan node that can carry the cost the
// search computed for it. Embedding PlanCost is the whole of implementing it.
type PlanCostCarrier interface {
	Node
	PlanCostInfo() (PlanCost, bool)
}

type planCostSetter interface {
	setPlanCost(PlanCost)
}

// TupleWidth is the exported form of tupleWidth — PG's set_rel_width analogue
// (costsize.c), summing per-column average widths from the same table
// get_typavgwidth consults. EXPLAIN's `width=` column is one of the consumers
// tupleWidth's own doc comment already named but did not yet have.
func TupleWidth(cols []SchemaColumn) int { return tupleWidth(cols) }

// stampPlanCost records on the emitted node the cost of the path that produced
// it. Called from the single funnel every search-produced node passes through,
// so a new path kind cannot forget to do it.
//
// Nodes the search did not produce — everything the legacy rewriter builds
// above the seam — are simply not carriers, or are carriers with CostSet
// false; the renderer prices those separately rather than printing zeros,
// because a plan mixing real costs with 0.00 is worse than one where all are
// 0.00: nothing can then distinguish a free node from an unpriced one.
func stampPlanCost(n Node, p *Path) {
	if n == nil || p == nil {
		return
	}
	setter, ok := n.(planCostSetter)
	if !ok {
		return
	}
	disabled := pathSelfDisabled(p)
	if p.Kind == PathPrebuilt {
		// A prebuilt path re-wraps a node an earlier search already built and
		// stamped (an upper rel's input); it carries no disabled count of its
		// own, so the node keeps the bit its own path gave it.
		if c, ok := n.(PlanCostCarrier); ok {
			if prev, set := c.PlanCostInfo(); set && prev.Disabled {
				disabled = true
			}
		}
	}
	pc := PlanCost{
		StartupCost: p.Cost.Startup,
		TotalCost:   p.Cost.Total,
		PlanRows:    p.Rows,
		PlanWidth:   TupleWidth(n.Output()),
		PerWorker:   p.ParallelWorkers > 0,
		Disabled:    disabled,
	}
	// create_bitmap_subplan (createplan.c): a bitmap tree node returns a
	// bitmap, not tuples — plan_width is 0 ("meaningless") on Bitmap Index
	// Scan, BitmapAnd and BitmapOr, and a Bitmap Index Scan's startup_cost
	// is 0.0 (M0148-0001c3a4 (g)).
	switch p.Kind {
	case PathBitmapIndexScan:
		pc.StartupCost, pc.PlanWidth = 0, 0
		// plan->total_cost = ipath->indextotalcost.
		if p.BitmapIndexAMTotal > 0 {
			pc.TotalCost = p.BitmapIndexAMTotal
		}
	case PathBitmapAnd, PathBitmapOr:
		pc.PlanWidth = 0
	case PathForeign:
		// The columns that the scan does not return are NULL.
		pc.PlanWidth = p.Rel.Width
	case PathPrebuilt:
		if scan, ok := n.(*ForeignScan); ok && scan.CostSet {
			pc.PlanWidth = scan.PlanWidth
		}
	}
	setter.setPlanCost(pc)
}

// pathSelfDisabled is plan_is_disabled over the path a node was built from:
// create_plan copies each path's disabled_nodes onto its plan, and a plan is
// disabled when its count exceeds its children's sum (an Append's and
// MergeAppend's children included, as there). goopg's Path.Children are the
// plan's inputs in the same sense.
func pathSelfDisabled(p *Path) bool {
	if p == nil || p.DisabledNodes == 0 || p.disabledBelow {
		return false
	}
	children := 0
	for _, c := range p.Children {
		if c != nil {
			children += c.DisabledNodes
		}
	}
	return p.DisabledNodes > children
}

// DeriveLegacyDisplayCost prices a node the path search did not produce.
//
// SCOPE, STATED PLAINLY: this is NOT a cost model and nothing may plan against
// it. It exists so that EXPLAIN's cost column is legible while the upper
// planner is still a legacy node-tree rewriter — aggregation, sorting, limits,
// window functions, set operations and every statement the search declines are
// built above the seam and carry no Path. Printing 0.00 for those while the
// scan/join region prints real numbers would be worse than printing 0.00
// everywhere: a reader could not distinguish a genuinely free node from an
// unpriced one, and a cost-column diff against PostgreSQL would be noise.
//
// It is deliberately crude and monotone: a parent costs at least its child.
// Phase 4 of the planner refactor replaces every one of these nodes with a real
// upper-relation path priced by cost_agg / cost_sort / cost_limit, and deletes
// this function. Until then, its numbers say "the legacy estimate, made
// visible" and nothing more.
//
// design: docs/design/not_ralph/planner_refactor_take2/impl/P0-A-explain-instrument.md §4
func DeriveLegacyDisplayCost(n Node, rows int64) PlanCost {
	cp := defaultCostParams()
	out := PlanCost{
		PlanRows:  float64(rows),
		PlanWidth: 0,
	}
	if n == nil {
		return out
	}
	out.PlanWidth = TupleWidth(n.Output())
	if len(n.Output()) == 0 {
		// An empty targetlist is width 0 to PG (the input Result of a
		// FROM-less SELECT, `select count(*)`); tupleWidth's floor of 1 is a
		// planner-side guard, not a displayed width (M0149-0001h1a78d).
		out.PlanWidth = 0
	}

	childStartup, childTotal := 0.0, 0.0
	for _, c := range legacyDisplayChildren(n) {
		cc := legacyDisplayCostOf(c)
		// A node with several children pays for all of them and cannot start
		// before the slowest-to-start of them.
		childTotal += cc.TotalCost
		if cc.StartupCost > childStartup {
			childStartup = cc.StartupCost
		}
	}

	perRow := cp.cpuTupleCost * float64(rows)
	if st, ok := functionScanStartup(cp, n); ok {
		// M0149-0001h1a80: cost_functionscan — the call is evaluated once,
		// as startup, before the per-row charge.
		out.StartupCost = st
		out.TotalCost = st + perRow
		return out
	}
	switch x := n.(type) {
	case *Values:
		if len(x.Rows) > 1 { // cost_valuesscan; a single row is a Result
			perRow += cp.cpuOperatorCost * float64(rows)
		}
		out.TotalCost = perRow
	case *SeqScan:
		if x.Table == nil || x.Table.Virtual {
			out.TotalCost = perRow
			break
		}
		pages, tuples := memberSeqScanSize(x, x.Table, false)
		c := costSeqscan(cp, pages, tuples, 0)
		out.StartupCost, out.TotalCost = c.Startup, c.Total
	case *Project:
		// M0149-0001h1a78a: a Project returning a SELECT-list ProjectSet's
		// columns unchanged is the ProjectSet's own target list to PG — no
		// projection node and no cpu_tuple_cost.
		if ps, ok := x.Child.(*ProjectSet); ok && isSelectListProjectSet(ps) && projectIsPositionalIdentity(x) {
			pc := projectSetDisplayCost(cp, ps)
			pc.CostSet = false
			return pc
		}
		// The level below has computed the target (scanJoinTarget), or this
		// node has it as its own.
		c := x.ownTarget.over(cp, Cost{Startup: childStartup, Total: childTotal}, float64(rows))
		out.StartupCost, out.TotalCost = c.Startup, c.Total
	case *SubqueryScan:
		// cost_subqueryscan
		c := x.ownTarget.over(cp, Cost{Startup: childStartup, Total: childTotal}, float64(rows))
		if !x.trivial {
			c.Total += perRow
		}
		out.StartupCost, out.TotalCost = c.Startup, c.Total
	case *ProjectSet:
		if isSelectListProjectSet(x) {
			// M0149-0001h1a78a: create_set_projection_path, plus the Result
			// above when PG plans one (projectset_cost.go).
			pc := projectSetDisplayCost(cp, x)
			pc.CostSet = false
			return pc
		}
		out.StartupCost = childStartup
		out.TotalCost = childTotal + perRow
	case *CTEScan:
		if !x.Inlined() {
			// cost_ctescan (M0146-0005az): cpu_tuple_cost per tuple for the
			// tuplestore and again for the scan; the referenced query is an
			// initPlan and stays out. (An inlined reference takes the
			// default arm over its body — legacyDisplayChildren.)
			out.StartupCost = 0
			out.TotalCost = 2 * perRow
			return out
		}
		out.StartupCost = childStartup
		out.TotalCost = childTotal + perRow
	case *MaterializedCTEScan:
		out.TotalCost = 2 * perRow
		return out
	case *RecursiveUnion: // cost_recursive_union
		anchor, term := legacyDisplayCostOf(x.Anchor), legacyDisplayCostOf(x.Recursive)
		out.StartupCost = anchor.StartupCost
		out.TotalCost = anchor.TotalCost + recursiveWorktableFactor*term.TotalCost + perRow
	case *IncrementalSort:
		// M0146-0005bx: cost_incremental_sort over the child's costs, with
		// the presorted prefix's group count — the node the window path
		// stacks (createWindowPlan) is built without a path stamp.
		groupExprs := make([]Expr, 0, x.PresortedCount)
		for j := 0; j < x.PresortedCount && j < len(x.Keys); j++ {
			groupExprs = append(groupExprs, x.Keys[j].Expr)
		}
		groups := estimateNumGroups(groupExprs, x.Child, rows)
		c := costIncrementalSort(cp, Cost{Startup: childStartup, Total: childTotal}, float64(rows), float64(groups),
			len(x.Child.Output()), 0, -1, out.PlanWidth)
		out.StartupCost, out.TotalCost = c.Startup, c.Total+perRow
	case *Sort:
		// PG's cost_sort charges a comparison term and is BLOCKING: nothing
		// emerges until the input is consumed, so startup is the child's
		// total (costsize.c, cost_tuplesort).
		out.StartupCost = childTotal + sortComparisonDisplayCost(cp, rows)
		out.TotalCost = out.StartupCost + cp.cpuOperatorCost*float64(rows)
	case *Aggregate:
		// Charge cpu_operator_cost per aggregate per input row, as cost_agg
		// does. A hashed or plain aggregate is blocking; a sorted one streams,
		// but goopg's legacy node does not distinguish reliably here and this
		// function is not permitted to guess about plan shape, so it takes the
		// blocking reading — the conservative one for a startup column.
		out.StartupCost = childTotal + cp.cpuOperatorCost*float64(len(x.Aggs))*childRowsOf(n)
		out.TotalCost = out.StartupCost + perRow
	case *Result:
		if x.OneTimeFilter != nil && x.Child != nil {
			// A gating Result (a One-Time Filter over a child) costs exactly
			// its child: create_gating_plan's copy_plan_costsize
			// (createplan.c) — the constant qual is evaluated once and
			// projection is the child's (M0148-0001c2: the `max(100)`
			// InitPlan's `Result → Seq Scan`).
			out.StartupCost = childStartup
			out.TotalCost = childTotal
			break
		}
		out.StartupCost = childStartup
		out.TotalCost = childTotal + perRow
	case *Filter:
		if st, ok := functionScanStartup(cp, x.Child); ok {
			// M0149-0001h1a80: the qual of a function scan is its
			// baserestrictinfo — cost_functionscan charges it with
			// cpu_tuple_cost on every tuple the function returns.
			qs, qp := qualEvalOps(x.Predicate)
			in := float64(EstimateRows(x.Child))
			out.StartupCost = st + qs*cp.cpuOperatorCost
			out.TotalCost = out.StartupCost + (cp.cpuTupleCost+qp*cp.cpuOperatorCost)*in
			break
		}
		if c, ok := filteredSubqueryScanCost(cp, x); ok {
			init := InitPlanChargeOf(x) // legacyDisplayCostOf adds it
			out.StartupCost, out.TotalCost = c.Startup-init, c.Total-init
			break
		}
		input := x.Child
		if p, ok := input.(*Project); ok { // adds the ctid
			input = p.Child
		}
		if scan, ok := input.(*SeqScan); ok && scan.Table != nil && !scan.Table.Virtual {
			// cost_seqscan charges the qual on every tuple.
			tuples := float64(EstimateRows(x.Child))
			qs, qp := qualEvalOps(x.Predicate)
			out.StartupCost = childStartup + qs*cp.cpuOperatorCost
			out.TotalCost = childTotal + (qs+qp*tuples)*cp.cpuOperatorCost
			break
		}
		if agg, ok := x.Child.(*Aggregate); ok {
			// M0146-0214: a Filter over an Aggregate is its HAVING. cost_agg
			// prices the quals inside the aggregate (costsize.c, "If there
			// are quals (HAVING quals), charge for them"): their startup,
			// plus their per-tuple cost over the groups the Agg emits before
			// filtering — and no cpu_tuple_cost, which cost_agg already
			// charged per group.
			in := legacyDisplayCostOf(agg)
			qs, qp := qualEvalOps(x.Predicate)
			out.StartupCost = in.StartupCost + qs*cp.cpuOperatorCost
			out.TotalCost = in.TotalCost + (qs+qp*in.PlanRows)*cp.cpuOperatorCost
			break
		}
		out.StartupCost = childStartup
		out.TotalCost = childTotal + perRow
	case *Insert, *Update, *Delete, *Merge:
		// create_modifytable_path: the costs of the subplan; the changes
		// themselves are not charged.
		out.StartupCost = childStartup
		out.TotalCost = childTotal
	case *Limit:
		// create_limit_path (M0146-0005bm): the input's costs and rows put
		// through adjust_limit_rows_costs; a Limit charges no CPU of its own.
		in, ok := limitInputPath(x.Child)
		if !ok {
			in = legacyDisplayCostOf(x.Child)
		}
		inRows := in.PlanRows
		if in.PerWorker || inRows <= 0 {
			inRows = float64(EstimateRows(x.Child))
		}
		out.PlanRows, out.StartupCost, out.TotalCost = adjustLimitRowsCosts(inRows, in.StartupCost, in.TotalCost, limitEstimatesOf(x))
	default:
		// Pass-through wrappers: Project, Filter, Distinct, Result,
		// SetOp, WindowAgg, LockRows and the rest. They stream, so startup is
		// the child's startup.
		out.StartupCost = childStartup
		out.TotalCost = childTotal + perRow
	}
	return out
}

func legacyDisplayCostOf(n Node) PlanCost {
	if n == nil {
		return PlanCost{}
	}
	if c, ok := n.(PlanCostCarrier); ok {
		if pc, set := c.PlanCostInfo(); set {
			return withInitPlanCharge(n, pc)
		}
	}
	return withInitPlanCharge(n, DeriveLegacyDisplayCost(n, EstimateRows(n)))
}

func childRowsOf(n Node) float64 {
	var total float64
	for _, c := range legacyDisplayChildren(n) {
		total += float64(EstimateRows(c))
	}
	return total
}

// sortComparisonDisplayCost is cost_sort's comparison term, 2*N*log2(N) charged
// at cpu_operator_cost (costsize.c). The whole-sort variants (external merge,
// bounded top-N) are Phase 4's business; this is the in-memory shape only.
func sortComparisonDisplayCost(cp costParams, rows int64) float64 {
	if rows <= 1 {
		return 0
	}
	n := float64(rows)
	return 2.0 * cp.cpuOperatorCost * n * math.Log2(n)
}

// legacyDisplayChildren returns the child nodes DeriveLegacyDisplayCost must
// price beneath n.
//
// It is deliberately a SEPARATE, smaller walker from the renderer's
// planChildren: this one exists only to make a cost monotone, so an arm it
// lacks costs a node slightly low rather than hiding a subtree, whereas a
// missing arm in the renderer's walker makes a plan print short (which is why
// that one has its own coverage gate). Keeping them apart stops a display
// concern from constraining the renderer's tree.
func legacyDisplayChildren(n Node) []Node {
	switch p := n.(type) {
	case *Project:
		return []Node{p.Child}
	case *Filter:
		return []Node{p.Child}
	case *Sort:
		return []Node{p.Child}
	case *IncrementalSort:
		return []Node{p.Child}
	case *Limit:
		return []Node{p.Child}
	case *Distinct:
		return []Node{p.Child}
	case *DistinctOn:
		return []Node{p.Child}
	case *Aggregate:
		return []Node{p.Child}
	case *WindowAgg:
		return []Node{p.Child}
	case *Gather:
		return []Node{p.Child}
	case *GatherMerge:
		return []Node{p.Child}
	case *LockRows:
		return []Node{p.Child}
	case *Memoize:
		return []Node{p.Child}
	case *Materialize:
		return []Node{p.Child}
	case *ProjectSet:
		if p.Child == nil {
			return nil
		}
		return []Node{p.Child}
	case *Result:
		if p.Child == nil {
			return nil
		}
		return []Node{p.Child}
	case *Join:
		return []Node{p.Left, p.Right}
	case *RecursiveUnion:
		return []Node{p.Anchor, p.Recursive}
	case *SetOp:
		return []Node{p.Left, p.Right}
	case *Insert:
		return []Node{p.Source}
	case *Update:
		return append([]Node{p.Child}, p.FromScans...)
	case *Delete:
		return append([]Node{p.Child}, p.UsingScans...)
	case *Merge:
		if p.TargetRows == nil {
			return []Node{p.Source}
		}
		return []Node{p.Source, p.TargetRows}
	case *SubqueryScan:
		// M0146-0005w: the subplan must be priced beneath the label.
		return []Node{p.Child}
	case *CTEScan:
		// A reference PG would inline is an ordinary subquery there, priced
		// by cost_subqueryscan over its body (costsize.c:1491-1493). A kept
		// CTE's body is an initPlan and stays out of the scan's cost, as in
		// cost_ctescan. The reference count is final only once the whole
		// statement is planned: a read taken before a later set-op branch
		// adds the second reference still sees one, and prices the body in.
		if p.Inlined() && p.Child != nil {
			return []Node{p.Child}
		}
	}
	return nil
}

// ModifiesWithoutRows says that n is an INSERT, UPDATE, DELETE or MERGE without
// RETURNING, which PostgreSQL expects to return no rows.
func ModifiesWithoutRows(n Node) bool {
	switch p := n.(type) {
	case *Insert:
		return p.Returning == nil
	case *Update:
		return p.Returning == nil
	case *Delete:
		return p.Returning == nil
	case *Merge:
		return p.Returning == nil
	}
	return false
}
