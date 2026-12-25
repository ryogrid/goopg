package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// oper() casts the side whose type is lower: `int = 5.0` compares as numeric.
func TestCastColumn(t *testing.T) {
	of := func(name string) Expr { return &ColumnRef{Name: "c", Type: catalog.Type{Name: name}} }
	value := func(name string) Expr { return &OuterColumnRef{Name: "o", Type: catalog.Type{Name: name}} }
	for _, c := range []struct {
		column, other string
		want          bool
	}{
		{"int4", "int8", false}, {"int4", "numeric", true}, {"int8", "float8", true}, {"numeric", "float4", true},
		{"numeric", "int4", false}, {"float4", "float8", false}, {"float8", "int8", false},
		{"date", "timestamptz", false}, {"varchar", "text", false},
	} {
		if got := castColumn(of(c.column), value(c.other)); got != c.want {
			t.Errorf("%s = %s: cast %v, want %v", c.column, c.other, got, c.want)
		}
		if got := castColumn(value(c.other), of(c.column)); got != c.want {
			t.Errorf("%s = %s: cast %v, want %v", c.other, c.column, got, c.want)
		}
	}
}
