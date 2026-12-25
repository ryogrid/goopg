package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// TestArrayPosition checks arrayfuncs.c array_position / array_positions on
// goopg's text arrays: subscripts follow an explicit lower bound, NULL
// matches NULL, numeric elements compare by value, start skips earlier
// subscripts, and a multidimensional array is refused.
func TestArrayPosition(t *testing.T) {
	s := func(v string) optimizer.Expr { return &optimizer.StringConst{Value: v} }
	pos := func(args ...optimizer.Expr) (Datum, error) {
		return evalArrayPosition(&optimizer.FuncCall{Name: "array_position", Args: args}, nil, nil)
	}
	for _, tc := range []struct {
		args []optimizer.Expr
		want string // "" = NULL
	}{
		{[]optimizer.Expr{s("{sun,mon,tue}"), s("mon")}, "2"},
		{[]optimizer.Expr{s("[2:4]={a,b,c}"), s("b")}, "3"},
		{[]optimizer.Expr{s("{1,NULL,3}"), &optimizer.NullConst{}}, "2"},
		{[]optimizer.Expr{s(`{"NULL",x}`), &optimizer.NullConst{}}, ""},
		{[]optimizer.Expr{s("{1,2,3,2}"), &optimizer.IntegerConst{Value: 2}, &optimizer.IntegerConst{Value: 3}}, "4"},
		{[]optimizer.Expr{s("{1.0,2.50}"), &optimizer.IntegerConst{Value: 1}}, "1"},
		{[]optimizer.Expr{s("{}"), s("a")}, ""},
	} {
		d, err := pos(tc.args...)
		got := ""
		if !d.IsNull() {
			got = d.Format()
		}
		if err != nil || got != tc.want {
			t.Errorf("array_position(%v) = %q, %v; want %q", tc.args, got, err, tc.want)
		}
	}
	if _, err := pos(s("{{1,2},{3,4}}"), s("3")); err == nil {
		t.Error("a multidimensional array must be refused")
	}
	d, err := evalArrayPositions(&optimizer.FuncCall{Name: "array_positions",
		Args: []optimizer.Expr{s("{A,A,B,A}"), s("A")}}, nil, nil)
	if err != nil || d.StringValue() != "{1,2,4}" {
		t.Errorf("array_positions = %q, %v", d.StringValue(), err)
	}
}
