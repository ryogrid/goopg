package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// The most common values are compared as texts where that is enough.
func TestEqSelectivityFindsIntegerMCV(t *testing.T) {
	stats := &catalog.ColumnStats{NDistinct: 100, MCV: []catalog.MCVEntry{
		{Value: "12", Frequency: 0.5}, {Value: "-3", Frequency: 0.2}, {Value: "7.00", Frequency: 0.1}, {Value: "0", Frequency: 0.05}, {Value: "NaN", Frequency: 0.01}}}
	for _, c := range []struct {
		literal, typ string
		want         float64
	}{
		{"12", "int4", 0.5}, {"012", "int8", 0.5}, {"-3", "numeric", 0.2}, {"7", "numeric", 0.1}, {"12.0", "numeric", 0.5},
		{"0", "numeric", 0.05}, {"-0", "numeric", 0.05}, {"NaN", "numeric", 0.01}, {"12", "float8", 0.5}, {"012", "bigint", 0.5},
	} {
		if got := eqSelectivityForColumn(stats, &NumericConst{Value: c.literal}, 1000, c.typ); got != c.want {
			t.Errorf("%s::%s: %v, want %v", c.literal, c.typ, got, c.want)
		}
	}
	if got := eqSelectivityForColumn(stats, &NumericConst{Value: "13"}, 1000, "numeric"); got >= 0.01 {
		t.Errorf("another value: %v", got)
	}
}
