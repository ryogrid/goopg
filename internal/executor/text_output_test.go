package executor

import (
	"math/rand"
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// Whatever isShortestFloatText accepts, PGFloatOut writes the same.
func TestIsShortestFloatText(t *testing.T) {
	accepted := 0
	check := func(s string) {
		for _, bits := range []int{32, 64} {
			if !isShortestFloatText(s, bits) {
				continue
			}
			accepted++
			f, err := strconv.ParseFloat(s, bits)
			if err != nil {
				t.Fatal(err)
			}
			if got := PGFloatOut(f, bits); got != s {
				t.Errorf("float%d %q is written %q", bits/8, s, got)
			}
		}
	}
	for _, s := range []string{"", "-", ".", "0", "-0", "0.0", "00", "01", "1.", ".5", "-.5", "1.50", "0.0001", "0.00012", "0.00001", "0.00010",
		"999999", "1000000", "100000", "999999999999999", "1000000000000000", "100000000000000", "0.123456789012345", "0.1234567890123456",
		"123456.7", "12345.6", "0.0009999999", "1e5", "NaN", "Infinity", "1.2.3", "9007199254740993", "16777217", "+1", " 1"} {
		check(s)
	}
	r := rand.New(rand.NewSource(1))
	for range 200000 {
		s := strconv.FormatInt(r.Int63n(1<<uint(1+r.Intn(56))), 10)
		if n := r.Intn(len(s) + 1); r.Intn(4) > 0 {
			s = s[:n] + "." + s[n:]
			if n == 0 {
				s = "0" + s
			}
		}
		check(s)
	}
	if accepted < 100000 {
		t.Fatalf("only %d accepted", accepted)
	}
}

// The compiled forms of a cast to text and of || agree with the interpreted ones
// and follow a setting that changes after they were compiled.
func TestTextOutputFollowsSettings(t *testing.T) {
	ctx := NewContext()
	settings := map[string]string{"datestyle": "ISO, MDY", "extra_float_digits": "1", "intervalstyle": "postgres", "bytea_output": "hex", "timezone": "UTC"}
	ctx.GetSetting = func(n string) (string, bool) { v, ok := settings[n]; return v, ok }
	row := Row{}
	var exprs []optimizer.Expr
	for i, c := range [][2]string{{"date", "2020-07-03"}, {"timestamptz", "2020-07-03 10:00:00+00"}, {"float8", "0.1234567890123456"},
		{"interval", "1 day 02:00:00"}, {"bytea", "\\x0102"}, {"time", "10:00:00"}, {"int4", "7"}} {
		d, err := evalCast(NewStringDatum(c[1]), c[0], 0, ctx)
		if err != nil {
			t.Fatal(err)
		}
		row = append(row, d)
		col := &optimizer.ColumnRef{Index: i, Type: catalog.Type{Name: c[0]}}
		exprs = append(exprs, &optimizer.CastExpr{Operand: col, TargetType: "text", SourceType: c[0], Explicit: true})
		if c[0] != "bytea" {
			exprs = append(exprs, &optimizer.BinaryOp{Op: parser.OpConcat, Left: col, Right: &optimizer.StringConst{Value: "x"}, ResultType: "text"},
				&optimizer.BinaryOp{Op: parser.OpConcat, Left: &optimizer.StringConst{Value: "x"}, Right: col, ResultType: "text"})
		}
	}
	exprs = append(exprs, &optimizer.CastExpr{Operand: &optimizer.ColumnRef{Index: len(row), Type: catalog.Type{Name: "date", IsArray: true}}, TargetType: "text", SourceType: "date", Explicit: true})
	row = append(row, NewStringDatum("{2020-07-04,NULL}"))
	var slab exprTreeSlab
	roots := make([]int32, len(exprs))
	for i, e := range exprs {
		roots[i] = slab.buildExprCtx(e, ctx)
	}
	compiled := 0
	for _, n := range slab {
		if n.Kind == ExprTextOutput {
			compiled++
		}
	}
	if compiled != 16 {
		t.Errorf("%d compiled outputs, want 16", compiled)
	}
	slot := &MaterializedSlot{row: row}
	seen := map[string]bool{}
	for round := range 2 {
		for i, e := range exprs {
			got, err1 := evalFastExpr(slab, roots[i], slot, ctx)
			want, err2 := evalExprSlot(e, slot, ctx)
			if err1 != nil || err2 != nil || got.StringValue() != want.StringValue() {
				t.Errorf("round %d, expression %d: compiled %q (%v), interpreted %q (%v)", round, i, got.StringValue(), err1, want.StringValue(), err2)
			}
			seen[got.StringValue()] = true
		}
		settings = map[string]string{"datestyle": "German", "extra_float_digits": "0", "intervalstyle": "iso_8601", "bytea_output": "escape", "timezone": "Asia/Tokyo"}
	}
	for _, s := range []string{"2020-07-03", "03.07.2020", "x03.07.2020", "03.07.2020 19:00:00 JST", "0.123456789012346x", "P1DT2H", "{2020-07-04,NULL}", "{04.07.2020,NULL}", "\\001\\002"} {
		if !seen[s] {
			t.Errorf("%q was never written", s)
		}
	}
}
