package optimizer

import (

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
func markRowCompareSublink(cat catalog.Catalog, pos int, op parser.OpCode, l, r Expr) (bool, error) {
	switch op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		return false, nil
	}
	sq, ok := r.(*SubqueryExpr)
	if !ok || sq.Plan == nil {
		return false, nil
	}
	elems := rowElements(l)
	if elems == nil {
		return false, nil
	}
	n := len(elems)
	cols := RowCompareSublinkWidth(sq)
	if n < cols {
		return false, &PlanError{Pos: pos, Code: "42601", Message: "subquery has too many columns"}
	}
	if n > cols {
		return false, &PlanError{Pos: pos, Code: "42601", Message: "subquery has too few columns"}
	}
	for i, c := range visibleColumns(sq.Plan) {
		if err := checkComparisonExists(cat, pos, op.String(), elems[i], &OuterColumnRef{Level: 1, Name: "col", Type: c.Type, DomainTypeOID: c.Domain.Type, DomainElemOID: c.Domain.Elem}); err != nil {
			return false, err
		}
	}
	sq.RowCompare = true
	return true, nil
}

// checkAnySublink checks `op x.AnyOp ANY|ALL (SELECT ...)` and IN: the sub-SELECT
// has as many columns as the left side (transformSubLink, parse_expr.c), and a
// row takes only operators with an ordering (make_row_comparison_op). It returns
// the left side as a RowExpr, for ROW(a) its element.
func checkAnySublink(x *parser.InExpr, cat catalog.Catalog, op Expr, inner Node) (Expr, error) {
	want := 1
	elems, isRow := rowConstructorElems(x.Operand)
	if isRow {
		want = len(elems)
		if fc, ok := op.(*FuncCall); ok { // ROW(...)
			row := &RowExpr{pos: fc.pos, Elems: fc.Args, Constructor: true}
			for _, a := range fc.Args {
				row.Types = append(row.Types, exprType(a))
			}
			op = row
		}
		if row, ok := op.(*RowExpr); ok {
			want = len(row.Elems) // ROW(t.*) is expanded
		}
	}
	have := len(visibleColumns(inner))
	switch {
	case have > want:
		return nil, &PlanError{Pos: x.Pos(), Code: "42601", Message: "subquery has too many columns"}
	case have < want:
		return nil, &PlanError{Pos: x.Pos(), Code: "42601", Message: "subquery has too few columns"}
	}
	if whole, ok := op.(*RowExpr); ok && !isRow {
		// A table's row is one value; without this its columns would be compared.
		return &RowExpr{pos: whole.pos, Elems: []Expr{whole}, Types: []catalog.Type{{Name: "record"}}, Constructor: true}, nil
	}
	left := []Expr{op}
	if c, ok := op.(*StringConst); ok && c.IsUntyped() && want == 1 && isComparisonName(anyOperatorName(x)) {
		// The unknown literal takes the type of the other side.
		t := visibleColumns(inner)[0].Type
		if cat, _, ok := commonTypeCategory(commonTypeCanonical(t.Name)); ok && cat != 'S' && !t.IsArray {
			return &CastExpr{pos: c.pos, Operand: c, TargetType: t.Name, SourceType: UnknownTypeName}, nil
		}
	}
	if row, ok := op.(*RowExpr); ok && isRow {
		left = row.Elems
	}
	for i, c := range visibleColumns(inner) {
		if err := checkAnyOperator(x, cat, left[i], c); err != nil {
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

// checkAnyOperator is the operator lookup of make_op for one column of an ANY,
// ALL or IN subquery. What the resolver cannot type stays with the executor.
func checkAnyOperator(x *parser.InExpr, cat catalog.Catalog, l Expr, c SchemaColumn) error {
	rt := c.Type
	lt := exprType(l)
	if cat == nil || rt.Name == "" || rt.Name == UnknownTypeName {
		return nil
	}
	name := anyOperatorName(x)
	if name == "" {
		return nil
	}
	if ln, rn := commonTypeCanonical(lt.Name), commonTypeCanonical(rt.Name); ln == rn && !lt.IsArray && !rt.IsArray {
		if _, _, simple := commonTypeCategory(ln); simple && isComparisonName(name) {
			return nil
		}
	}
	// The right side is a value of the subquery's column type, not a column here.
	r, err := ResolveOperator(cat, x.Pos(), parser.OperatorName{Name: name}, []Expr{l, &OuterColumnRef{Level: 1, Name: "col", Type: rt, DomainTypeOID: c.Domain.Type, DomainElemOID: c.Domain.Elem}})
	if err == nil || r == nil || !r.Builtin {
		return nil
	}
	if pe, ok := err.(*PlanError); ok && (pe.Code == "42883" || pe.Code == "42725") {
		return pe
	}
	return nil
}

func anyOperatorName(x *parser.InExpr) string {
	switch {
	case x.NotEqualAny:
		return "<>"
	case x.AnyOp == parser.OpUnknown:
		return "="
	}
	return opToName(x.AnyOp)
}

func isComparisonName(op string) bool {
	switch op {
	case "=", "<>", "<", "<=", ">", ">=":
		return true
	}
	return false
}

// RowCompareSublinkWidth is the number of visible (non-resjunk) output
// columns of a sub-SELECT — the row width a ROWCOMPARE_SUBLINK compares.
func RowCompareSublinkWidth(sq *SubqueryExpr) int {
	return len(visibleColumns(sq.Plan))
}
