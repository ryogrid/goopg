package executor

import (
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// joinQual is a join condition that is evaluated for every pair of rows, where
// PostgreSQL would join by the equalities first. Its conjuncts are tried one by
// one, equalities first, so that `t.a = s.a AND 1/(s.b - t.b) > 0` does not
// fail for a pair that a join would never build.
type joinQual []optimizer.Expr

func newJoinQual(e optimizer.Expr) joinQual {
	var eq, rest joinQual
	var walk func(e optimizer.Expr)
	walk = func(e optimizer.Expr) {
		b, ok := e.(*optimizer.BinaryOp)
		switch {
		case ok && b.Op == parser.OpAnd:
			walk(b.Left)
			walk(b.Right)
		case ok && b.Op == parser.OpEq && isColumn(b.Left) && isColumn(b.Right):
			eq = append(eq, e)
		default:
			rest = append(rest, e)
		}
	}
	if e != nil {
		walk(e)
	}
	return append(eq, rest...)
}

func isColumn(e optimizer.Expr) bool {
	_, ok := e.(*optimizer.ColumnRef)
	return ok
}

// passes is ExecQual: false at the first conjunct that is not true.
func (q joinQual) passes(row Row, ctx *Context) (bool, error) {
	for _, e := range q {
		v, err := evalExpr(e, row, ctx)
		if err != nil {
			return false, err
		}
		if v.IsNull() || v.Kind != KindBool || !v.BoolValue() {
			return false, nil
		}
	}
	return true, nil
}
