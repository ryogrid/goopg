package optimizer

import "github.com/goopg/goopg/internal/catalog"

// memoizeLaterals is get_memoize_path for the LATERAL items that stay outside the
// join search: their joins run the item for each outer row, in the order of the FROM
// clause, so the only choice left is whether a cache pays. node is the FROM tree of a
// query with its WHERE clause.
func memoizeLaterals(node Node, cat catalog.Catalog, cp costParams) {
	if !cp.enableMemoize {
		return
	}
	switch n := node.(type) {
	case *Filter:
		memoizeLaterals(n.Child, cat, cp)
	case *Join:
		memoizeLaterals(n.Left, cat, cp)
		if !n.Lateral {
			memoizeLaterals(n.Right, cat, cp)
			return
		}
		if _, searched := n.PlanCostInfo(); searched {
			return // it chose already
		}
		if m := lateralMemoize(n, cat, cp); m != nil {
			n.Right = m
		}
	}
}

func lateralMemoize(j *Join, cat catalog.Catalog, cp costParams) *Memoize {
	if j.Type != JoinTypeCross && j.Type != JoinTypeInner && j.Type != JoinTypeLeft {
		return nil
	}
	calls := float64(EstimateRows(j.Left))
	if calls < memoizeMinCallsForCache || !memoizableItem(j.Right) {
		return nil
	}
	var keys []Expr
	seen, volatile := map[int]bool{}, false
	r := newPlanRewriter(func(e Expr, depth int) (Expr, bool) {
		if o, isOuter := e.(*OuterColumnRef); isOuter && o.Level == depth+1 && !seen[o.Index] {
			seen[o.Index] = true
			key := *o
			key.Level = 1
			keys = append(keys, &key)
		}
		volatile = volatile || exprListHasVolatileBuiltin([]Expr{e}, cat)
		return e, false
	})
	r.node(j.Right, 0)
	if r.failed || volatile || len(keys) == 0 {
		return nil
	}
	cols := make([]Expr, len(keys))
	keyWidth, isDefault := 0.0, false
	for i, k := range keys {
		o := k.(*OuterColumnRef)
		if !groupingExprHashable(o) || o.Index >= len(j.Left.Output()) {
			return nil
		}
		cr := &ColumnRef{pos: o.pos, Index: o.Index, Name: o.Name, Type: o.Type, SourceTableIdx: o.SourceTableIdx}
		cols[i] = cr
		keyWidth += float64(typeWidth(o.Type))
		if _, info := examineGroupVar(cr, j.Left); info.ndistinct == defaultNumDistinct {
			isDefault = true
		}
	}
	inner := legacyDisplayCostOf(j.Right)
	cost := Cost{Startup: inner.StartupCost, Total: inner.TotalCost}
	rescan := cost.Total
	if isFunctionScanNode(j.Right) { // cost_rescan
		rescan -= cost.Startup
	}
	out := j.Right.Output()
	ndistinct := float64(estimateNumGroups(cols, j.Left, int64(calls)))
	memo, entries := costMemoizeRescan(cp, cost, float64(EstimateRows(j.Right)), calls, ndistinct, isDefault,
		len(out), len(keys), TupleWidth(out), keyWidth)
	if cp.cpuTupleCost+(calls-1)*memo.Total >= (calls-1)*rescan {
		return nil
	}
	return &Memoize{
		pos: j.Right.Pos(), Child: j.Right, KeyExprs: keys, EstEntries: entries, Binary: true,
		SingleRow: j.InnerUnique && j.Predicate == nil,
	}
}

// memoizableItem says whether n is one relation. PostgreSQL has no Memoize over a
// join: a subquery that is one is a part of the join tree there, unless it groups,
// sorts or limits. A row locked in a subquery has to be locked again.
func memoizableItem(n Node) bool {
	for {
		switch x := n.(type) {
		case *Filter:
			n = x.Child
		case *Project:
			n = x.Child
		case *Join, *NestedLoopIndexJoin, *LockRows, *Memoize:
			return false
		default:
			return true
		}
	}
}
