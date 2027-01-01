package executor

import (
	"strings"
	"testing"
)

// TestArrayAggSlice pins subscripting and slicing the result of an aggregate:
// `(array_agg(x))[1:12]` is an ArraySubscriptExpr over an aggregate call, and
// PG clamps a slice to the array's bounds. M0150-0003 found the expression
// "unsupported"; owner work fixed it. Expected values are PG 18.3's.
func TestArrayAggSlice(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, c := range []struct{ q, want string }{
		{`SELECT (array_agg(g ORDER BY g))[1:2] FROM generate_series(1, 5) g`, "{1,2}"},
		{`SELECT (array_agg(g ORDER BY g))[1:12] FROM generate_series(1, 5) g`, "{1,2,3,4,5}"},
		{`SELECT (array_agg(g ORDER BY g))[3] FROM generate_series(1, 5) g`, "3"},
	} {
		if got := strings.Join(renderRows(runSQL(t, ctx, c.q)), ";"); got != c.want {
			t.Errorf("%s: got %q, want PG's %q", c.q, got, c.want)
		}
	}
}
