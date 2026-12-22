package executor

import "github.com/goopg/goopg/internal/optimizer"

// EXPLAIN of groupings that a foreign server computes. The scan's columns have
// no name of their own: PostgreSQL prints the expressions of fdw_scan_tlist.

// foreignGroupingBelow is the foreign grouping that n passes the rows of on.
func foreignGroupingBelow(n optimizer.Node) *optimizer.ForeignScan {
	for {
		switch x := n.(type) {
		case *optimizer.ForeignScan:
			if u, _ := x.Grouping(); u != nil {
				return x
			}
			return nil
		case *optimizer.Sort:
			n = x.Child
		case *optimizer.Limit:
			n = x.Child
		case *optimizer.Filter:
			n = x.Child
		default:
			return nil
		}
	}
}

// foreignGroupingOutput is the Output line of a foreign grouping, or of a node
// that passes its rows on.
func foreignGroupingOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	fs := foreignGroupingBelow(n)
	if fs == nil {
		return nil, false
	}
	u, agg := fs.Grouping()
	out := make([]string, len(u.Target))
	for i, t := range u.Target {
		whole := u.TargetAt[i] >= 0
		e, ok := groupedExpr(t, agg, reg, qualify, !whole)
		if !ok {
			return nil, false
		}
		out[i] = formatExprQual(e, reg, qualify)
		if whole {
			switch e.(type) {
			case *optimizer.ColumnRef, *optimizer.IntegerConst, *optimizer.NumericConst, *optimizer.StringConst, *optimizer.BooleanConst, *optimizer.NullConst:
			default:
				out[i] = "(" + out[i] + ")"
			}
		}
	}
	return out, true
}

// foreignGroupingExpr is an expression above a foreign grouping in terms of the
// tables. PostgreSQL has parentheses around a computed column in it.
func foreignGroupingExpr(e optimizer.Expr, child optimizer.Node, reg *subPlanReg, qualify bool) (optimizer.Expr, bool) {
	fs := foreignGroupingBelow(child)
	if fs == nil || e == nil {
		return nil, false
	}
	u, agg := fs.Grouping()
	_, single := e.(*optimizer.ColumnRef)
	nested := !single
	return optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
		if c.Index < 0 || c.Index >= len(u.Out) {
			return c
		}
		if out, ok := groupedExpr(u.Out[c.Index].Expr, agg, reg, qualify, nested); ok {
			return out
		}
		return c
	})
}

// groupedExpr puts the keys and the aggregates of agg in the place of its output
// columns, those that are computed in parentheses if nested.
func groupedExpr(e optimizer.Expr, agg *optimizer.Aggregate, reg *subPlanReg, qualify, nested bool) (optimizer.Expr, bool) {
	return optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
		if out, hit := aggOutputKeyExpr(c, agg, reg, qualify); hit {
			if _, isCol := out.(*optimizer.ColumnRef); nested && !isCol {
				named := *c
				if reg.boundaryKeyName == nil {
					reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
				}
				reg.boundaryKeyName[&named] = "(" + formatExprQual(out, reg, qualify) + ")"
				return &named
			}
			return out
		}
		return c
	})
}
