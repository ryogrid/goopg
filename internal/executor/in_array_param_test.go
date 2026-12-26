package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestInArrayParam checks that the elements of an array parameter, which are kept
// between rows, answer as those of an array that each row parses, also when the
// parameter gets another value.
func TestInArrayParam(t *testing.T) {
	arrays := []Datum{
		NewStringDatum("{1,2,3,4,5,6,7,8,9,10,11}"),
		NewStringDatum("{1,2,3,4,5,6,7,8,9,10,NULL}"),
		NewStringDatum("{1,2,NULL}"),
		NewStringDatum("{12,13}"),
		NewStringDatum("{}"),
		NullDatum,
		NewStringDatum("{{1,2},{3,4},{5,6},{7,8},{9,10}}"),
		NewStringDatum("{21,22,23,24,25,26,27,28,29}"),
	}
	types := []struct {
		name string
		rows []Datum
	}{
		{"int4", []Datum{NewIntDatum(3), NewIntDatum(12), NewIntDatum(21), NullDatum, NewIntDatum(-1)}},
		{"text", []Datum{NewStringDatum("3"), NewStringDatum("12"), NewStringDatum("21"), NullDatum, NewStringDatum("3 ")}},
	}
	forms := []optimizer.InExpr{
		{},
		{NotEqualAny: true},
		{AnyOp: parser.OpNe, AllOp: true},
		{AnyOp: parser.OpLt},
		{AnyOp: parser.OpGe, AllOp: true},
	}
	sets := 0
	for _, ty := range types {
		for i := range forms {
			for _, cast := range []bool{false, true} {
				x := &forms[i]
				x.Quantified = true
				x.Operand = &optimizer.ColumnRef{Name: "c", Type: catalog.Type{Name: ty.name}}
				var arr optimizer.Expr = &optimizer.ParamRef{Number: 1, Type: catalog.Type{Name: ty.name, IsArray: true}}
				if cast {
					arr = &optimizer.CastExpr{Operand: arr, TargetType: ty.name + "[]"}
				}
				x.List = []optimizer.Expr{arr}
				kept := NewContext()
				for ai, a := range arrays {
					kept.Params = []Datum{a}
					for pass := 0; pass < 2; pass++ {
						for ri, r := range ty.rows {
							fresh := NewContext()
							fresh.Params = kept.Params
							slot := SlotFromRow(nil, Row{r})
							want, wantErr := evalInExpr(x, slot, fresh)
							got, gotErr := evalInExpr(x, slot, kept)
							if !sameResult(got, gotErr, want, wantErr) {
								t.Errorf("%s form %d cast %v array %d row %d: %v (%v), want %v (%v)", ty.name, i, cast, ai, ri, got.Format(), gotErr, want.Format(), wantErr)
							}
						}
						if c := kept.inListConsts[x]; c != nil && (c.hash.ok || c.intHash.ok) {
							sets++
						}
					}
				}
			}
		}
	}
	if sets == 0 {
		t.Error("no array was kept as a set")
	}
}
