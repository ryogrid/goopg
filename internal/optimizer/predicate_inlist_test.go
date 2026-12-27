package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// An IN list of constants is an OR for predicate_implied_by, NOT IN an AND.
func TestPredicateImpliedByList(t *testing.T) {
	col := &ColumnRef{Name: "a", Type: catalog.Type{Name: "int4"}}
	n := func(v int64) Expr { return &IntegerConst{Value: v} }
	in := func(negated bool, vs ...int64) Expr {
		e := &InExpr{Operand: col, Negated: negated}
		for _, v := range vs {
			e.List = append(e.List, n(v))
		}
		return e
	}
	eq := &BinaryOp{Op: parser.OpEq, Left: col, Right: n(1)}
	ne := &BinaryOp{Op: parser.OpNe, Left: col, Right: n(1)}
	for i, c := range []struct {
		clause, predicate Expr
		want              bool
	}{
		{eq, in(false, 1, 2), true},
		{in(false, 2, 1), in(false, 1, 2, 3), true},
		{in(false, 1, 4), in(false, 1, 2, 3), false},
		{in(false, 1, 2), eq, false},
		{in(true, 1, 2), ne, true},
		{ne, in(true, 1, 2), false},
	} {
		if got := predicateImpliedBy(c.clause, c.predicate); got != c.want {
			t.Errorf("case %d: %v, want %v", i, got, c.want)
		}
	}
}
