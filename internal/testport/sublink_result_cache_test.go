package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const (
	cacheP = `1 in (select 1 from b1 where x = a1.k)`
	cacheQ = `1 in (select 1 from b1 where y = a1.k)`
	// The CTE reads the outer row, which keeps the sublink off the parameters.
	cacheCTEP = `1 in (with w as materialized (select * from b1 where x = a1.k) select 1 from w)`
	cacheCTEQ = `1 in (with w as materialized (select * from b1 where y = a1.k) select 1 from w)`
)

// TestPort_SublinkResultCache: two IN conditions of one statement are two
// questions about the same row. The second one got the kept answer of the first.
func TestPort_SublinkResultCache(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table a1(k int primary key, v int); insert into a1 values (1,1),(2,2),(3,null);
create table b1(x int, y int); insert into b1 values (1,5),(2,2),(7,3);`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	for _, q := range []string{
		`select k, ` + cacheP + `, ` + cacheQ + ` from a1 order by k;`,
		`select k from a1 where ` + cacheP + ` and not ` + cacheQ + ` order by k;`,
		`select k, ` + cacheCTEP + `, ` + cacheCTEQ + ` from a1 order by k;`,
		`select k from a1 where ` + cacheCTEP + ` and not ` + cacheCTEQ + ` order by k;`,
		`select k, 5 > all (select y from b1 where x >= k), 5 > all (select y from b1 where x > k) from a1 order by k;`,
		`begin; update a1 set v = 100 where ` + cacheP + ` and not ` + cacheQ + ` returning *; rollback;`,
		`begin; update a1 set v = 10 * (` + cacheP + `)::int + (` + cacheQ + `)::int; select * from a1 order by k; rollback;`,
		`begin; update a1 set v = (` + cacheP + `)::int, k = 10 * k + (` + cacheQ + `)::int; select * from a1 order by k; rollback;`,
		`begin; update a1 set v = 0 where k < 9 returning k, ` + cacheP + `, ` + cacheQ + `; rollback;`,
		`begin; delete from a1 where ` + cacheP + ` and not ` + cacheQ + `; select * from a1 order by k; rollback;`,
		`begin; delete from a1 where ` + cacheCTEP + ` and not ` + cacheCTEQ + `; select * from a1 order by k; rollback;`,
		`begin; delete from a1 returning k, ` + cacheP + `, ` + cacheQ + `; rollback;`,
		`begin; insert into a1 values (4, 1), (5, 1), (7, 1) returning k, ` + cacheP + `, ` + cacheQ + `; rollback;`,
		`begin; insert into a1 values (1, 3), (2, 4) on conflict (k) do update set v = 9 where ` + cacheP + ` and not ` + cacheQ + `; select * from a1 order by k; rollback;`,
		`begin; merge into a1 using b1 on x = k when matched and ` + cacheQ + ` then delete when matched and 1 in (select 1 from b1 c where c.x = a1.k) then update set v = 77; select * from a1 order by k; rollback;`,
		`begin; merge into a1 using (values (1), (2), (3)) s(i) on i = k and ` + cacheP + ` when matched and not ` + cacheQ + ` then delete; select * from a1 order by k; rollback;`,
		`prepare p(int) as select k, $1 in (select $1 from b1 where x = k), $1 in (select $1 from b1 where y = k) from a1 order by k; execute p(1); execute p(2);`,
		`begin; prepare p(int) as delete from a1 where $1 in (select $1 from b1 where x = k) and $1 not in (select $1 from b1 where y = k); execute p(1); select * from a1 order by k; rollback;`,
		`begin; prepare p(int) as update a1 set v = $1 * ($1 in (select $1 from b1 where x = k))::int + ($1 in (select $1 from b1 where y = k))::int; execute p(10); select * from a1 order by k; rollback;`,
		`begin; prepare p(int) as delete from a1 returning k, $1 in (select $1 from b1 where x = k), $1 in (select $1 from b1 where y = k); execute p(1); rollback;`,
	} {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}
