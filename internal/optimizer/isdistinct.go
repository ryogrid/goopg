package optimizer

import "github.com/goopg/goopg/internal/catalog"

// newIsDistinct is transformAExprDistinct: with a literal NULL on one side it is a
// NullTest (make_nulltest_from_distinct). Not for a value that can be a composite
// one: that NullTest does not look at the fields, and IsNullExpr does.
func newIsDistinct(pos int, left, right Expr, negated bool) Expr {
	for i, e := range [2]Expr{left, right} {
		other := [2]Expr{right, left}[i]
		if _, null := e.(*NullConst); !null {
			continue
		}
		t := exprType(other)
		builtin := catalog.TypeNameToOID(t.Name) != catalog.OIDText || commonTypeCanonical(t.Name) == "text"
		if t.IsArray || builtin && t.Name != "record" {
			return &IsNullExpr{pos: pos, Operand: other, Negated: !negated}
		}
	}
	return &IsDistinctFromExpr{pos: pos, Left: left, Right: right, Negated: negated}
}
