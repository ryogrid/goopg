package optimizer

import (
	"reflect"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestJoinQuals pins the order in which UPDATE ... FROM looks at its conditions.
func TestJoinQuals(t *testing.T) {
	col := func(i int) Expr { return &ColumnRef{Index: i, Type: catalog.Type{Name: "int4"}} }
	op := func(o parser.OpCode, l, r Expr) Expr { return &BinaryOp{Op: o, Left: l, Right: r} }
	one := &IntegerConst{Value: 1}
	target := op(parser.OpGt, col(1), one)
	item := op(parser.OpEq, col(3), one)
	equality := op(parser.OpEq, col(2), col(0))
	later := op(parser.OpGt, op(parser.OpSub, col(0), col(4)), one)
	constant := op(parser.OpEq, one, one)
	sublink := &ExistsExpr{Plan: &SeqScan{}}
	mine := op(parser.OpEq, &TableOidExpr{SourceTableIdx: 1}, one)
	theirs := op(parser.OpEq, &TableOidExpr{SourceTableIdx: 2}, one)
	pred := combineAnd([]Expr{later, constant, item, sublink, theirs, equality, target, mine})
	alone, equal, rest := JoinQuals(pred, 2, 2, 1)
	if want := [][]Expr{{target, mine}, {item}, nil}; !reflect.DeepEqual(alone, want) {
		t.Errorf("alone = %v", alone)
	}
	if !reflect.DeepEqual(equal, []Expr{equality}) {
		t.Errorf("equal = %v", equal)
	}
	if !reflect.DeepEqual(rest, []Expr{later, constant, sublink, theirs}) {
		t.Errorf("rest = %v", rest)
	}
	if alone, equal, rest := JoinQuals(nil, 2, 1); len(alone) != 2 || equal != nil || rest != nil {
		t.Errorf("no condition: %v %v %v", alone, equal, rest)
	}
}
