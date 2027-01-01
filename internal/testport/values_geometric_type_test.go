package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ValuesGeometricColumnType: a VALUES column whose first row is a
// geometric constructor (point(), box(), circle(), polygon(), path()) has
// that geometric type, so an operator over it resolves — `ORDER BY x <->
// point(0,0)` — and DISTINCT / UNION fail for want of an equality operator, as in PG. M0150-0130
// found point() typed text there; owner work fixed it. Output is PG 18.3's.
func TestPort_ValuesGeometricColumnType(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "valuesgeomtype")
	n.Start()

	for _, tc := range []struct{ sql, want string }{
		{"select x from (values (point(1,1)), (point(0,0))) v(x) order by x <-> point(0,0)", "(0,0)\n(1,1)"},
		{"select pg_typeof(x) from (values (point(1,1))) v(x)", "point"},
		{"select pg_typeof(x), pg_typeof(y) from (values (box(point(0,0),point(1,1)), circle(point(0,0),2))) v(x,y)", "box|circle"},
		{"select pg_typeof(x) from (values (polygon('((0,0),(1,1),(1,0))'))) v(x)", "polygon"},
		{"select pg_typeof(x) from (values (path('((0,0),(1,1))'))) v(x)", "path"},
		{"select x <-> point(0,0) from (values (point(3,4))) v(x)", "5"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
	// point has no equality operator: DISTINCT and UNION over the column
	// fail as in PG, which they would not if it were text.
	for _, sql := range []string{
		"select distinct x from (values (point(1,1)), (point(1,1))) v(x)",
		"select x from (values (point(1,1))) v(x) union select point(2,2)",
	} {
		if out, err := n.PSQL("postgres", sql); err == nil || !strings.Contains(err.Error(), "could not identify an equality operator for type point") {
			t.Errorf("%s: %q, %v", sql, out, err)
		}
	}
}
