package optimizer

import (
	"slices"
	"strings"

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
	if b.table == nil || b.item == nil || i >= len(b.table.Columns) || !DefaultCollation(b.item, i) {
		return nil
	}
	c := b.table.Columns[i]
	return &catalog.Column{Name: c.Name, Type: c.Type}
}

// DefaultCollation reports whether output column i of n is known to have the default
// collation, if its type has collations (exprCollation).
func DefaultCollation(n Node, i int) bool {
	if n == nil || i < 0 || i >= len(n.Output()) {
		return false
	}
	if ref, ok := resolveBaseColumn(i, n); ok && ref.table != nil {
		at := slices.IndexFunc(ref.table.Columns, func(c catalog.Column) bool { return c.Name == ref.col })
		// The text columns of the system catalogs have the collation "C".
		return at >= 0 && !slices.Contains([]string{"pg_catalog", "information_schema"}, ref.table.Schema) &&
			ref.table.Columns[at].Collation == "" && ref.table.Columns[at].DeclaredTypeName == "" &&
			!nameType(ref.table.Columns[at].Type)
	}
	switch x := n.(type) {
	case *Project:
		return defaultCollationExpr(x.Targets[i], x.Child)
	case *Filter:
		return DefaultCollation(x.Child, i)
	case *Sort:
		return DefaultCollation(x.Child, i)
	case *IncrementalSort:
		return DefaultCollation(x.Child, i)
	case *Limit:
		return DefaultCollation(x.Child, i)
	case *Materialize:
		return DefaultCollation(x.Child, i)
	case *SubqueryScan:
		return DefaultCollation(x.Child, i)
	case *CTEScan:
		return DefaultCollation(x.Child, i)
	case *Gather:
		return DefaultCollation(x.Child, i)
	case *GatherMerge:
		return DefaultCollation(x.Child, i)
	case *SetOp: // select_common_collation
		return DefaultCollation(x.Left, i) && DefaultCollation(x.Right, i)
	case *Aggregate:
		if x.Mode != AggModeSimple {
			break
		}
		if i < len(x.GroupExprs) {
			return defaultCollationExpr(x.GroupExprs[i], x.Child)
		}
		if at := i - len(x.GroupExprs); at < len(x.Aggs) {
			return !slices.ContainsFunc(x.Aggs[at].callExprs(), func(e Expr) bool { return !defaultCollationExpr(e, x.Child) })
		}
	}
	return defaultCollationsOnly(n)
}

func nameType(t catalog.Type) bool { return strings.TrimSuffix(t.Name, "[]") == "name" }

// defaultCollationExpr reports whether the collation that e derives from its inputs, the
// columns of over, is the default one or none.
func defaultCollationExpr(e Expr, over Node) bool {
	if e == nil {
		return true
	}
	t := exprType(e)
	switch t.Name {
	case "name":
		return false
	case "bool", "boolean", "int2", "int4", "int8", "smallint", "integer", "bigint", "numeric", "float4", "float8",
		"date", "timestamp", "timestamptz", "time", "timetz", "interval", "uuid", "oid":
		return true
	}
	switch x := e.(type) {
	case *ColumnRef:
		return DefaultCollation(over, x.Index)
	case *CollateExpr, *OuterColumnRef:
		return false
	case *SubqueryExpr:
		return !x.RowCompare && DefaultCollation(x.Plan, 0)
	case *ArraySubqueryExpr:
		return DefaultCollation(x.Plan, 0)
	}
	var buf [4]exprSlot
	slots, known := exprChildSlots(buf[:0], e)
	return known && !slices.ContainsFunc(slots, func(s exprSlot) bool {
		return s.kind != slotSameScope || !defaultCollationExpr(*s.expr, over)
	})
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
