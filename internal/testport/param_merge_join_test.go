package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ParameterisedMergeJoin: a merge join with an index scan that takes its
// key from a nested loop above, "PathNestLoop over a parameterised child" before.
func TestPort_ParameterisedMergeJoin(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table pa(a int); insert into pa values (2),(null);
create table pb(a int, b int); insert into pb select g, g % 100 from generate_series(1, 10000) g; create index on pb(b, a); analyze pa, pb;`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	const set = `set enable_hashjoin = off; set enable_material = off; set enable_bitmapscan = off; `
	const q = `select pa.a, g.a, count(*), sum(pb.a) from pa left join (unnest(array[1,2,2,null,7]) g(a) join pb on g.a = pb.b) on pb.b = pa.a group by 1, 2;`
	if got, want := joinSemanticsAnswer(g, set+q), joinSemanticsAnswer(pg, set+q); got != want {
		t.Errorf("goopg:\n%s\nPG 18.3:\n%s", got, want)
	}
	plan := g.SafePSQL("postgres", set+"explain (costs off) "+q)
	if i := strings.Index(plan, "Merge Join"); i < 0 || !strings.Contains(plan[i:], "Index Cond: (b = pa.a)") {
		t.Errorf("no parameterised merge join:\n%s", plan)
	}
}
