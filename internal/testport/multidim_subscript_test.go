package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_MultidimensionalArraySubscripts: `a[i][j]` over a 2-D (or 3-D)
// array fetches the element at that position, and a subscript count that
// differs from the array's dimensionality, or an out-of-range subscript, is
// NULL (array_get_element). goopg subscripted the array TEXT one level at a
// time, so ('{{1,2},{3,4}}'::int[])[2][1] returned `}` and
// (array[array[1,2],array[3,4]])[2] returned `2}`. Bounds decorations
// (`[2:3][0:1]={...}`), quoted elements and NULL elements are covered too.
// The PG 18.3 arm is the oracle. M0149-0001h1a78e.
func TestPort_MultidimensionalArraySubscripts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		`select ('{{1,2},{3,4}}'::int[])[2][1], (array[array[1,2],array[3,4]])[2], (array[array[1,2],array[3,4]])[2][2]`,
		`select ('{{a,b},{c,d}}'::text[])[1][2], ('{{a,b},{c,d}}'::text[])[3][1], ('{{a,b},{c,d}}'::text[])[1][3]`,
		`select ('{{{1,2},{3,4}},{{5,6},{7,8}}}'::int[])[2][1][2], ('{{{1,2},{3,4}},{{5,6},{7,8}}}'::int[])[2][1]`,
		`select pg_typeof(('{{1,2},{3,4}}'::int[])[2][1]), ('{{1,2},{3,4}}'::int[])[2][1] + 10`,
		`select ('[2:3][0:1]={{1,2},{3,4}}'::int[])[3][0], ('[2:3][0:1]={{1,2},{3,4}}'::int[])[2][1], ('[2:3][0:1]={{1,2},{3,4}}'::int[])[1][1]`,
		`select ('{1,2,3}'::int[])[2], ('{1,2,3}'::int[])[2][1], ('{}'::int[])[1][1], ('{{1,2},{3,4}}'::int[])[null][1]`,
		`select x[1][1], x[2][2], x[1], y[1][1], y[2][1], y[2][2], y[1][2] from (values ('{{1,2},{3,4}}'::int[], '{{"x y",z},{NULL,"q,r"}}'::text[])) v(x, y)`,
		`select x[i][j] from (values ('{{1,2},{3,4}}'::int[])) v(x), generate_series(1, 2) i, generate_series(1, 2) j order by i, j`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", q))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range queries {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
