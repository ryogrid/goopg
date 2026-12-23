package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_FilterReadAheadBelowHashJoin: a filter reads up to 64 rows ahead,
// except below an operator that needs the position of the scan. Such an operator
// has to say so before a hash join below it opens, since that join reads its
// first probe row there; the rows read ahead were lost.
func TestPort_FilterReadAheadBelowHashJoin(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	g := tapnode.NewGoopg(t, repo, "goopg")
	g.Start()
	g.SafePSQL("postgres", `create table ra(a int primary key, b int); insert into ra select i, i%200 from generate_series(1,200) i;
create table rb(a int primary key, b int); insert into rb select i, i from generate_series(1,200) i;
create table rc(a int primary key, b int); insert into rc values (1,1),(2,2),(3,3);
analyze ra; analyze rb; analyze rc;`)
	const set = "set max_parallel_workers_per_gather=0; set enable_mergejoin=off; set enable_nestloop=off;"
	// The filter stays above the subquery, whose rows it reads ahead.
	const hash = "rb join (select a, b from (select a, coalesce(b,7) as b from ra offset 0) v where b <> 1) r on rb.a = r.a"
	for _, q := range []struct{ name, sql, rows, plan string }{
		{"nested loop", "select count(*) from rc right join (" + hash + ") on rc.a < rb.b", "594", "Nested Loop"},
		{"LockRows", "with q as (select rb.a from " + hash + " for update of rb) select count(*) from q", "199", "LockRows"},
		{"hash join that keeps the position", "with q as (select rb.a from (" + hash + ") join (select a, generate_series(1,50) from ra) x on x.a = rb.a for update of rb) select count(*) from q", "9950", "LockRows"},
	} {
		plan := g.SafePSQL("postgres", set+"explain (costs off) "+q.sql)
		if !strings.Contains(plan, q.plan) || !strings.Contains(plan, "Hash Join") || !strings.Contains(plan, "Filter: (v.b <> 1)") {
			t.Errorf("%s: not the plan under test:\n%s", q.name, plan)
		}
		if got := g.SafePSQL("postgres", set+q.sql); got != q.rows {
			t.Errorf("%s: %s rows, want %s", q.name, got, q.rows)
		}
	}
}
