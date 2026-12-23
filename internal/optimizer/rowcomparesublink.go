package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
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

// checkAnySublink checks `op x.AnyOp ANY|ALL (SELECT ...)` and IN: the sub-SELECT
// has as many columns as the left side (transformSubLink, parse_expr.c), and a
// row takes only operators with an ordering (make_row_comparison_op). It returns
// the left side as a RowExpr, for ROW(a) its element.
func checkAnySublink(x *parser.InExpr, op Expr, inner Node) (Expr, error) {
	want := 1
	elems, isRow := rowConstructorElems(x.Operand)
	if isRow {
		want = len(elems)
		if fc, ok := op.(*FuncCall); ok { // ROW(...)
			row := &RowExpr{pos: fc.pos, Elems: fc.Args}
			for _, a := range fc.Args {
				row.Types = append(row.Types, exprType(a))
			}
			op = row
		}
	} else if _, wholeRow := op.(*RowExpr); wholeRow {
		return op, nil
	}
	have := len(visibleColumns(inner))
	switch {
	case have > want:
		return nil, &PlanError{Pos: x.Pos(), Code: "42601", Message: "subquery has too many columns"}
	case have < want:
		return nil, &PlanError{Pos: x.Pos(), Code: "42601", Message: "subquery has too few columns"}
	}
	left := []Expr{op}
	if row, ok := op.(*RowExpr); ok && isRow {
		left = row.Elems
	}
	for i, c := range visibleColumns(inner) {
		if err := checkPatternOperands(x, left[i], c.Type); err != nil {
			return nil, err
		}
	}
	switch {
	case want == 1 && isRow:
		if r, ok := op.(*RowExpr); ok {
			return r.Elems[0], nil
		}
		return op, nil
	case want == 1:
		return op, nil
	}
	switch x.AnyOp {
	case parser.OpUnknown, parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return op, nil
	}
	return nil, &PlanError{Pos: x.Pos(), Code: "0A000",
		Message: "could not determine interpretation of row comparison operator " + opToName(x.AnyOp),
		Hint:    "Row comparison operators must be associated with btree operator families."}
}

func visibleColumns(n Node) []SchemaColumn {
	var out []SchemaColumn
	for _, c := range n.Output() {
		if !c.Resjunk {
			out = append(out, c)
		}
	}
	return out
}

// noPatternOperator are types without LIKE and regular expression operators and
// without an implicit cast to a type that has them.
var noPatternOperator = map[string]string{
	"int2": "smallint", "smallint": "smallint", "int4": "integer", "int": "integer", "integer": "integer",
	"int8": "bigint", "bigint": "bigint", "numeric": "numeric", "decimal": "numeric",
	"float4": "real", "real": "real", "float8": "double precision", "double precision": "double precision",
	"bool": "boolean", "boolean": "boolean", "date": "date",
	"timestamp": "timestamp without time zone", "timestamptz": "timestamp with time zone",
}

// checkPatternOperands is the operator lookup of LIKE and the regular
// expression operators, which the executor would report only for a row.
func checkPatternOperands(x *parser.InExpr, l Expr, rt catalog.Type) error {
	switch x.AnyOp {
	case parser.OpLike, parser.OpNotLike, parser.OpILike, parser.OpNotILike,
		parser.OpRegexMatch, parser.OpRegexNoMatch, parser.OpRegexIMatch, parser.OpRegexINoMatch:
	default:
		return nil
	}
	name := func(t catalog.Type) (string, bool) {
		if t.IsArray {
			return t.Name, false
		}
		n, bad := noPatternOperator[strings.ToLower(t.Name)]
		if !bad {
			n = strings.ToLower(t.Name)
		}
		return n, bad
	}
	ln, badLeft := name(exprType(l))
	if _, ok := l.(*StringConst); ok {
		ln = "unknown"
	}
	rn, badRight := name(rt)
	if !badLeft && !badRight {
		return nil
	}
	return &PlanError{Pos: x.Pos(), Code: "42883",
		Message: "operator does not exist: " + ln + " " + opToName(x.AnyOp) + " " + rn,
		Hint:    "No operator matches the given name and argument types. You might need to add explicit type casts."}
}

// RowCompareSublinkWidth is the number of visible (non-resjunk) output
// columns of a sub-SELECT — the row width a ROWCOMPARE_SUBLINK compares.
func RowCompareSublinkWidth(sq *SubqueryExpr) int {
	return len(visibleColumns(sq.Plan))
}
