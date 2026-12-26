package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// The type of the left side of IN is found for the first row only: TPC-H Q22 took a
// quarter more instructions when each row asked for the result type of substring().
func TestInOperandTypeIsFoundOnce(t *testing.T) {
	list := []optimizer.Expr{&optimizer.StringConst{Value: "13"}, &optimizer.StringConst{Value: "31"}}
	phone := &optimizer.ColumnRef{Name: "p", Type: catalog.Type{Name: "bpchar", Args: []int64{15}}}
	substr := &optimizer.FuncCall{Name: "substring", Args: []optimizer.Expr{phone,
		&optimizer.IntegerConst{Value: 1}, &optimizer.IntegerConst{Value: 2}}}
	for name, tc := range map[string]struct {
		operand optimizer.Expr
		image   bool
	}{
		"function": {substr, false},
		"jsonb":    {&optimizer.CastExpr{Operand: phone, TargetType: "jsonb"}, true},
		"record":   {&optimizer.CastExpr{Operand: phone, TargetType: "record"}, false},
	} {
		ctx := NewContext()
		ctx.Catalog = catalog.NewInMemory()
		x := &optimizer.InExpr{Operand: tc.operand, List: list}
		if _, ok := inOperandImageType(ctx, x); ok != tc.image {
			t.Errorf("%s: compared by images: %v, want %v", name, ok, tc.image)
		}
		x.Operand = nil // a second look at it would give another answer
		if _, ok := inOperandImageType(ctx, x); ok != tc.image {
			t.Errorf("%s: the second row found the type again", name)
		}
	}
}
