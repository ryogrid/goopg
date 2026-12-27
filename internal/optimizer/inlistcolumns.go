package optimizer

import "github.com/goopg/goopg/internal/parser"

// inListWithColumns is what transformAExprIn (parse_expr.c) makes of an IN list
// that has columns: they are compared one by one, and only the other items are an
// array, if there are two or more.
//
//	x IN (1, 2, y)      →  x = ANY ('{1,2}') OR x = y
//	x NOT IN (1, y, z)  →  x <> 1 AND x <> y AND x <> z
//
// An index can then serve the parts, and a column of another table is a join
// condition. ok is false for a list without columns of this query level.
func inListWithColumns(x *parser.InExpr, resolve func(parser.Expr) (Expr, error)) (tree parser.Expr, ok bool, err error) {
	if x.Subquery != nil || x.Quantified || x.AnyOp != 0 || x.AllOp || x.NotEqualAny || len(x.List) < 2 {
		return nil, false, nil
	}
	if _, row := rowConstructorElems(x.Operand); row {
		return nil, false, nil
	}
	var columns, others []parser.Expr
	for _, item := range x.List {
		if _, row := rowConstructorElems(item); row {
			return nil, false, nil
		}
		reads := false
		collectParserColumns(item, func(*parser.ColumnRef) { reads = true })
		if reads { // of this level, or a variable or a column of an outer one
			e, err := resolve(item)
			if err != nil {
				return nil, false, err
			}
			reads = exprContainsColumnRef(e)
		}
		if reads {
			columns = append(columns, item)
		} else {
			others = append(others, item)
		}
	}
	if len(columns) == 0 {
		return nil, false, nil
	}
	alone, join, op := x.List, parser.OpOr, parser.OpEq
	if x.Negated {
		join, op = parser.OpAnd, parser.OpNe
	}
	if len(others) > 1 {
		array := *x
		array.List = others
		tree, alone = &array, columns
	}
	for _, item := range alone {
		cmp := parser.Expr(parser.NewBinaryOp(x.Pos(), op, x.Operand, item))
		if tree != nil {
			cmp = parser.NewBinaryOp(x.Pos(), join, tree, cmp)
		}
		tree = cmp
	}
	return tree, true, nil
}
