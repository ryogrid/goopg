package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// A foreign-data wrapper sends a comparison of text with a value of an outer row only
// if that value has the default collation (foreign_expr_walker). For a column of a
// table the catalog tells; the columns of a subquery, a view or a WITH query have the
// collation of the expressions in it.

// planScanRangeVar plans a FROM item. The binding remembers the plan of an item that is
// no table.
func planScanRangeVar(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, rangeBinding, error) {
	n, b, err := planRangeItem(rv, cat, sourceIdx, lateralCtx, ps, scope)
	if err == nil && (b.table == nil || b.table.OID == 0 || b.table.View != nil) {
		b.item = n
	}
	return n, b, err
}

// storedColumn is column i of the binding if the binding is a table, or a stand-in for
// a column of a subquery whose collation is the default one. It is nil if the collation
// is not known.
func (b *rangeBinding) storedColumn(i int) *catalog.Column {
	if b.table != nil && b.table.OID != 0 && b.table.View == nil {
		return &b.relation().Columns[i]
	}
	if b.table == nil || b.item == nil || i >= len(b.table.Columns) || !defaultCollationsOnly(b.item) {
		return nil
	}
	c := b.table.Columns[i]
	return &catalog.Column{Name: c.Name, Type: c.Type}
}

// defaultCollationsOnly reports whether no expression below n can have a collation
// other than the default one, so that none can be derived from it
// (assign_expr_collations).
func defaultCollationsOnly(n Node) bool {
	ok := true
	expr := func(e Expr) {
		walkExprTree(e, func(x Expr) {
			if _, is := x.(*CollateExpr); is || exprType(x).Name == "name" {
				ok = false
			}
		})
	}
	table := func(t *catalog.Table) {
		ok = ok && t != nil && !slices.ContainsFunc(t.Columns, func(c catalog.Column) bool {
			return c.Collation != "" || c.DeclaredTypeName != "" || c.Type.Name == "name"
		})
	}
	forEachPlanNodeDeep(n, func(n Node) {
		if !ok {
			return
		}
		switch x := n.(type) {
		case *ForeignScan:
			for _, rel := range x.BaseRels() {
				table(rel.Table)
			}
			if _, agg := x.Grouping(); agg != nil {
				for i := range agg.Aggs {
					for _, e := range agg.Aggs[i].callExprs() {
						expr(e)
					}
				}
			}
			return
		case *Values, *Result:
		default:
			if kids, known := planChildNodes(n); !known || len(kids) == 0 {
				if _, function := functionScanStartup(costParams{}, n); !function {
					table(scanTable(n))
				}
			}
		}
		for _, c := range n.Output() {
			ok = ok && c.Type.Name != "name"
		}
	})
	if ok {
		walkPlanExprsDeep(n, 0, func(e Expr, _ int) { expr(e) })
	}
	return ok
}
