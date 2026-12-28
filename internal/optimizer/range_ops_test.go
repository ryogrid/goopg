package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

func TestRangeOperators(t *testing.T) {
	parsefunc.Implement([]uint32{3857, 3858, 3869, 4250})
	cat := catalog.NewInMemory()
	typed := func(typ, v string) Expr {
		return &CastExpr{Operand: &StringConst{Value: v}, TargetType: typ, SourceType: "unknown"}
	}
	rng, multi := typed("int4range", "[1,5)"), typed("int4multirange", "{[1,5)}")
	for _, tc := range []struct {
		op     parser.OpCode
		l, r   Expr
		proc   uint32
		result string
	}{
		{parser.OpContains, rng, &IntegerConst{Value: 2}, 3858, "bool"},
		{parser.OpOverlap, rng, &StringConst{Value: "[4,8)", Type: catalog.Type{Name: UnknownTypeName}}, 3857, "bool"},
		{parser.OpSub, rng, rng, 3869, "int4range"},
		{parser.OpContains, multi, rng, 4250, "bool"},
	} {
		e, ok, err := resolveOverloadedOperator(cat, operands{}, 1, tc.op, tc.l, tc.r)
		fc, _ := e.(*FuncCall)
		if err != nil || !ok || fc == nil || fc.Op == nil || fc.Op.Proc != tc.proc || fc.ReturnType != tc.result {
			t.Errorf("%s = %#v, %v", tc.op, e, err)
			continue
		}
		if _, literal := tc.r.(*StringConst); literal {
			if c, isCast := fc.Args[1].(*CastExpr); !isCast || c.TargetType != "int4range" {
				t.Errorf("literal operand = %#v", fc.Args[1])
			}
		}
	}
	if _, ok, _ := resolveOverloadedOperator(cat, operands{}, 1, parser.OpEq, rng, rng); ok {
		t.Error("= stays an ordinary operator")
	}
	if _, ok, _ := resolveOverloadedOperator(cat, operands{}, 1, parser.OpAdd, &IntegerConst{Value: 1}, &IntegerConst{Value: 2}); ok {
		t.Error("no range operand")
	}
}
