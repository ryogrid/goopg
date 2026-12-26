package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestQualAndNull: in a qual nothing after a NULL is evaluated, row by row, in
// batches and by the interpreter; in an expression it is, since false decides.
func TestQualAndNull(t *testing.T) {
	bin := func(op parser.OpCode, l, r optimizer.Expr) *optimizer.BinaryOp {
		return &optimizer.BinaryOp{Op: op, Left: l, Right: r}
	}
	col := func(i int) *optimizer.ColumnRef { return &optimizer.ColumnRef{Index: i} }
	one := &optimizer.IntegerConst{Value: 1}
	fails := bin(parser.OpEq, bin(parser.OpDiv, one, col(1)), one)
	and := bin(parser.OpAnd, bin(parser.OpAnd, bin(parser.OpGt, col(0), one), fails), fails)
	row := Row{NullDatum, {Kind: KindInt}}
	ctx := &Context{}

	var plain, qual exprTreeSlab
	p, q := plain.buildExpr(and), qual.buildQual(and, nil)
	if _, err := evalFastExpr(plain, p, rowSlotView(row), ctx); err == nil {
		t.Error("an expression goes on after NULL")
	}
	if v, err := evalFastExpr(qual, q, rowSlotView(row), ctx); err != nil || !v.IsNull() {
		t.Errorf("compiled: %v, %v", v, err)
	}
	if v, err := evalQual(and, rowSlotView(row), ctx); err != nil || !v.IsNull() {
		t.Errorf("interpreted: %v, %v", v, err)
	}
	out := make([]Datum, 1)
	if err := evalFastExprBatch(qual, q, []Row{row}, []SlotView{rowSlotView(row)}, []int32{0}, ctx, &exprBatchScratch{}, out); err != nil || !out[0].IsNull() {
		t.Errorf("batch: %v, %v", out[0], err)
	}
}
