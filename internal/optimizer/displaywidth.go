package optimizer

import "github.com/goopg/goopg/internal/catalog"

// DisplayWidth is the width that EXPLAIN shows for n, as set_pathtarget_width has it:
// a column of a relation has its average width of the statistics, and any other output
// the width of its type. A postgres_fdw with use_remote_estimate reads it from the first
// line and puts it into the costs of its sorts and hash tables. The planner's own costs
// do not use it.
func DisplayWidth(n Node) int {
	out := n.Output()
	if len(out) == 0 {
		return 0
	}
	w := 0
	for i := range out {
		if st := displayColumn(i, n); st != nil && st.AvgWidth > 0 {
			w += int(st.AvgWidth + 0.5) // stawidth
		} else {
			w += typeWidth(out[i].Type)
		}
	}
	return max(w, 1)
}

// displayColumn is columnStatsForChildBase that looks through an aggregate too: its
// grouping columns have other row counts than the relation, but the same width.
func displayColumn(i int, n Node) *catalog.ColumnStats {
	var e Expr
	var child Node
	switch x := n.(type) {
	case *Project:
		if i < len(x.Targets) {
			e, child = x.Targets[i], x.Child
		}
	case *Aggregate:
		if i < len(x.GroupExprs) {
			e, child = x.GroupExprs[i], x.Child
		}
	case *Sort:
		return displayColumn(i, x.Child)
	case *Limit:
		return displayColumn(i, x.Child)
	case *Filter:
		return displayColumn(i, x.Child)
	default:
		return columnStatsForChildBase(i, n)
	}
	if c, ok := e.(*ColumnRef); ok && child != nil {
		return displayColumn(c.Index, child)
	}
	return nil
}

// ShownWidth is DisplayWidth for a node with the estimates pc, unless those have a width
// that does not come from the types of its output: that of a foreign scan from the
// remote server, of the rows for a table, or of a node without tuples.
func ShownWidth(n Node, pc PlanCost) int {
	if _, foreign := n.(*ForeignScan); foreign || pc.PlanWidth != TupleWidth(n.Output()) {
		return pc.PlanWidth
	}
	return DisplayWidth(n)
}
