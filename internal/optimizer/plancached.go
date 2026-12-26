package optimizer

import "github.com/goopg/goopg/internal/catalog"

// CachedPlanCost is cached_plan_cost: the total cost of a plan and, if relations is
// not negative, a charge for planning a statement with so many relations.
func CachedPlanCost(node Node, relations int, cpuOperatorCost float64) float64 {
	if e, ok := node.(*Explain); ok {
		if relations >= 0 {
			relations = e.RtableSize
		}
		node = e.Child
	}
	cost := legacyDisplayCostOf(node).TotalCost
	if relations >= 0 {
		cost += 1000 * cpuOperatorCost * float64(relations+1)
	}
	return cost
}

// PlanIgnoresValues reports a plan that the values of the parameters cannot change:
// it reads at most one local table, by an equality for all columns of a unique
// index. Only what is known to be so is taken.
func PlanIgnoresValues(root Node) bool {
	reads, changes, ok := 0, 0, true
	change := func(tree *ModifyTree, foreign *ForeignTarget, t *catalog.Table) {
		changes++
		ok = ok && tree == nil && foreign == nil && len(t.PartitionKey) == 0
	}
	forEachPlanNodeDeep(root, func(n Node) {
		switch x := n.(type) {
		case *Insert, *Values, *Result, *Project, *Filter, *Limit, *LockRows:
		case *Update:
			change(x.Tree, x.Foreign, x.Table)
		case *Delete:
			change(x.Tree, x.Foreign, x.Table)
		case *IndexScan:
			reads++
			ok = ok && x.LockParentOID == 0 && x.SkipPrefix == 0 && len(x.SAOPKeys) == 0 && wholeUniqueKey(x.Index, x.Key, x.Keys)
		case *IndexOnlyScan:
			reads++
			ok = ok && x.LockParentOID == 0 && len(x.SAOPKeys) == 0 && wholeUniqueKey(x.Index, x.Key, x.Keys)
		default:
			ok = false
		}
	})
	return ok && reads <= 1 && reads >= changes
}

func wholeUniqueKey(i *catalog.Index, key Expr, keys []Expr) bool {
	n := len(keys)
	if n == 0 && key != nil {
		n = 1
	}
	return i != nil && i.Unique && !i.HasPredicate && n == len(i.Columns)
}
