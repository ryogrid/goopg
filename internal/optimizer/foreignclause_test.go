package optimizer

import (
	"testing"

	"github.com/goopg/goopg/internal/parser"
)

func TestKeepWrittenSides(t *testing.T) {
	for _, c := range []struct{ after, want parser.JoinType }{
		{parser.JoinLeft, parser.JoinRight}, {parser.JoinInner, parser.JoinInner}, {parser.JoinAnti, parser.JoinAnti},
	} {
		// a RIGHT JOIN b after it was made b LEFT JOIN a
		item := parser.FromExpr{Base: parser.RangeVar{Name: "b"}, Joins: []parser.JoinExpr{{Type: c.after, Right: parser.RangeVar{Name: "a"}}}}
		keepWrittenSides(&item, parser.RangeVar{Name: "b"})()
		base := "a"
		if c.want == parser.JoinAnti {
			base = "b"
		}
		if item.Joins[0].Type != c.want || item.Base.Name != base {
			t.Errorf("%v: %v from %s", c.after, item.Joins[0].Type, item.Base.Name)
		}
	}
}
