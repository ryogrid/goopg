package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// markRowCompareSublink recognises `(a, b) OP (SELECT x, y …)` — a row
// constructor compared with a sub-SELECT — and marks the sub-SELECT as PG's
// ROWCOMPARE_SUBLINK. PG's transformAExprOp (parse_expr.c) turns an
// EXPR_SUBLINK on the right of an operator whose left side is a RowExpr into
// a ROWCOMPARE_SUBLINK, and transformSubLink then checks that the sub-SELECT
// has exactly as many columns as the row: "subquery has too many columns" /
// "subquery has too few columns" (42601 at the operator, where PG's
// transformAExprOp places the ROWCOMPARE sublink). P0-E16.
func markRowCompareSublink(pos int, op parser.OpCode, l, r Expr) (bool, error) {
	switch op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		return false, nil
	}
	sq, ok := r.(*SubqueryExpr)
	if !ok || sq.Plan == nil {
		return false, nil
	}
	var n int
	if row, ok := l.(*RowExpr); ok {
		n = len(row.Elems)
	} else if fc, ok := l.(*FuncCall); ok && !fc.Star && strings.EqualFold(fc.Name, "row") {
		n = len(fc.Args)
	} else {
		return false, nil
	}
	cols := RowCompareSublinkWidth(sq)
	if n < cols {
		return false, &PlanError{Pos: pos, Code: "42601", Message: "subquery has too many columns"}
	}
	if n > cols {
		return false, &PlanError{Pos: pos, Code: "42601", Message: "subquery has too few columns"}
	}
	sq.RowCompare = true
	return true, nil
}

// RowCompareSublinkWidth is the number of visible (non-resjunk) output
// columns of a sub-SELECT — the row width a ROWCOMPARE_SUBLINK compares.
func RowCompareSublinkWidth(sq *SubqueryExpr) int {
	n := 0
	for _, c := range sq.Plan.Output() {
		if !c.Resjunk {
			n++
		}
	}
	return n
}
