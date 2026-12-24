package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_MergeSemiAntiJoin: merge joins that emit rows of the outer side only, and
// the orders a merge join sorts to for the query, against PostgreSQL.
func TestPort_MergeSemiAntiJoin(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table m1(a int, b int, c text);
insert into m1 select case when g % 11 = 0 then null else g % 300 end, g % 7, 'x' || g % 40 from generate_series(1, 2000) g;
create table m2(a int, b int, c text);
insert into m2 select case when g % 13 = 0 then null else g % 200 end, g % 5, 'x' || g % 30 from generate_series(1, 1500) g;
create table l1(a int primary key, b int);
insert into l1 select g, g % 10 from generate_series(1, 20000) g;
create table l2(a int primary key, b int);
insert into l2 select g, g % 5000 from generate_series(1, 20000) g;
create index on l2(b);
vacuum analyze l1; vacuum analyze l2; analyze m1; analyze m2;`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	const merge = `set enable_hashjoin = off; set enable_nestloop = off; set enable_memoize = off; set max_parallel_workers_per_gather = 0; `
	const agg = `select count(*), sum(a), sum(b) from m1 where `
	for _, q := range []string{
		`explain (costs off) select l1.a from l1 where not exists (select 1 from l2 where l2.b = l1.a) order by l1.a limit 5;`,
		`explain (costs off) select l1.a from l1 where exists (select 1 from l2 where l2.b = l1.a) order by l1.a;`,
		`explain (costs off) select l1.a from l1 left join l2 on l2.b = l1.a where l2.b is null order by l1.a;`,
		`explain (costs off) select a from m1 where exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b) order by a desc;`,
		`explain (costs off) select * from l1 join l2 on l1.a = l2.a order by l1.a, l2.a, l1.b;`,
		`explain (costs off) select * from l1 join l2 on l1.a = l2.a order by l2.a, l1.a limit 10;`,
		`explain (costs off) select * from l1 where b = 5 order by b, a limit 5;`,
		`explain (costs off) select * from l1 join l2 on l1.a = l2.a and current_user = session_user order by l1.a limit 5;`,
		`select * from l1 join l2 on l1.a = l2.a and current_user = session_user order by l1.a limit 5;`,
		`select * from l1 join l2 on l1.a = l2.a and current_user <> session_user order by l1.a limit 5;`,
		`select l1.a, l2.a from l1 left join l2 on l1.a = l2.a and l2.a > 3 order by l1.a, l2.a limit 5;`,
		`select l1.a, l2.a from l1 left join l2 on l1.b = l2.a and l2.a > 3 order by l1.b, l2.a, l1.a limit 5;`,
		agg + `exists (select 1 from m2 where m2.a = m1.a);`,
		agg + `exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b);`,
		agg + `not exists (select 1 from m2 where m2.a = m1.a);`,
		agg + `not exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b);`,
		agg + `not exists (select 1 from m2 where m2.a = m1.a and m2.c = m1.c and m2.b <> m1.b);`,
		agg + `not exists (select 1 from m2 where m2.a = m1.a and false);`,
		agg + `not exists (select 1 from m2 where m2.a = m1.a and m2.b > 100);`,
		agg + `a not in (select a from m2 where a is not null);`,
		agg + `a not in (select a from m2);`,
		agg + `a in (select a from m2 where b = 1);`,
		`select a, b, c from m1 where exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b) order by a desc, b, c limit 20;`,
		`select a, b, c from m1 where not exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b) order by a desc nulls last, b, c limit 20;`,
		`select a, b, c from m1 where not exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b) order by a desc, b, c limit 20;`,
		`select a, b, c from m1 where not exists (select 1 from m2 where m2.a = m1.a) order by a nulls first, b, c limit 20;`,
		`select count(*) from m1 left join m2 on m1.a = m2.a where m2.a is null;`,
		`select count(*), sum(x.a) from m1 x join m1 y using (a) where exists (select 1 from m2 where m2.a = x.a and m2.b = y.b) and not exists (select 1 from m2 where m2.c = x.c and m2.a = y.a);`,
		`set work_mem = '64kB'; ` + agg + `not exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b);`,
		`set work_mem = '64kB'; ` + agg + `exists (select 1 from m2 where m2.b = m1.b and m2.a = m1.b + m1.a);`,
		// A method that is switched off makes no path; the nested loop is left.
		`set enable_mergejoin = off; explain (costs off) select count(*) from m1 join m2 using (a);`,
		`set enable_mergejoin = off; explain (costs off) select count(*) from m1 full join m2 using (a);`,
		`set enable_mergejoin = off; ` + agg + `a not in (select a from m2 where a is not null);`,
		`set enable_mergejoin = off; ` + agg + `exists (select 1 from m2 where m2.a = m1.a);`,
		// The marks of both sides reach LockRows.
		`select a, b, c from m1 where exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b) order by a, b, c limit 7 for update;`,
		`select a, b from m1 where not exists (select 1 from m2 where m2.a = m1.a and m2.b < m1.b) order by a, b, c limit 7 for update;`,
		`select count(*), sum(b) from (select b from m1 where exists (select 1 from m2 where m2.a = m1.a) for update) x;`,
		`select distinct b from (select b from m1 where exists (select 1 from m2 where m2.a = m1.a) for share) x order by b;`,
		`select l1.a, m1.b from l1 join m1 on m1.a = l1.a where exists (select 1 from m2 where m2.a = m1.a) order by l1.a, m1.b, m1.c limit 7 for update of l1;`,
		`set work_mem = '64kB'; select count(*), sum(a) from (select a from m1 where exists (select 1 from m2 where m2.b = m1.b and m2.a > m1.a) for update) x;`,
		`begin; update m1 set b = b + 1 where exists (select 1 from m2 where m2.a = m1.a); ` + agg + `true; rollback;`,
		`begin; delete from m1 using l1 where l1.a = m1.a and exists (select 1 from m2 where m2.a = m1.a); ` + agg + `true; rollback;`,
	} {
		if got, want := joinSemanticsAnswer(g, merge+q), joinSemanticsAnswer(pg, merge+q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}
