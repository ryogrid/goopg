package optimizer

import (
	"math"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// col = ANY ('{...}'::type[]) is estimated by the elements, as the IN list that
// postgres_fdw sends in this form is, whatever the type of the array.
func TestConstantArrayIsEstimatedByItsElements(t *testing.T) {
	for _, c := range []struct {
		col, cast, array string
		list             []Expr
	}{
		{"bpchar", "bpchar[]", `{a,"b",NULL}`, []Expr{&StringConst{Value: "a"}, &StringConst{Value: "b"}}},
		{"varchar", "text[]", `{a,b}`, []Expr{&StringConst{Value: "a"}, &StringConst{Value: "b"}}},
		{"numeric", "numeric[]", `{1,-2.5}`, []Expr{&NumericConst{Value: "1"}, &NumericConst{Value: "-2.5"}}},
		{"numeric", "integer[]", `{1,2}`, []Expr{&NumericConst{Value: "1"}, &NumericConst{Value: "2"}}},
		{"int4", "int8[]", `{1,2}`, []Expr{&IntegerConst{Value: 1}, &IntegerConst{Value: 2}}},
		{"timestamp", "timestamp[]", `{"2020-01-01 00:00:00","2020-01-02 00:00:00"}`,
			[]Expr{&StringConst{Value: "2020-01-01 00:00:00"}, &StringConst{Value: "2020-01-02 00:00:00"}}},
	} {
		s, _, _ := jsNationCtx(t)
		operand := &ColumnRef{Index: 0, Name: "n_name", Type: catalog.Type{Name: c.col}, SourceTableIdx: 1}
		lit := &CastExpr{Operand: &StringConst{Value: c.array}, TargetType: c.cast, Explicit: true}
		in := &InExpr{Operand: operand, List: c.list}
		quantified := &InExpr{Operand: operand, AnyOp: parser.OpEq, Quantified: true, List: []Expr{lit}}
		want, _ := s.orConjunctSelectivity(in)
		if got, isDefault := s.orConjunctSelectivity(quantified); isDefault || math.Abs(got-want) > 1e-12 {
			t.Errorf("%s = ANY ('%s'::%s) in an OR: %v, as a list %v", c.col, c.array, c.cast, got, want)
		}
		if got, want := clauseSelectivity(quantified, nil), clauseSelectivity(in, nil); math.Abs(got-want) > 1e-12 {
			t.Errorf("%s = ANY ('%s'::%s): %v, as a list %v", c.col, c.array, c.cast, got, want)
		}
	}
}
