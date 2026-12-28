package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_OuterCtid: a subquery that reads the ctid of the outer row, as the
// statements that delete duplicates do. It read the ctid of its own row.
func TestPort_OuterCtid(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table a1(k int, v int); insert into a1 values (1,1),(1,1),(1,1),(2,1),(2,1);
create table b1(x int, y int); insert into b1 values (1,5),(2,2),(7,3);
create table pa(k int, v int) partition by range (v); create table pa1 partition of pa for values from (0) to (10); create table pa2 partition of pa for values from (10) to (20);
insert into pa values (1,1),(1,1),(1,11),(1,11);`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	for _, q := range []string{
		`select k, (select count(*) from b1 where ctid <= a1.ctid) from a1;`,
		`select k, 2 in (select x from b1 where ctid = a1.ctid), exists (select x from b1 where ctid > a1.ctid), array(select x from b1 where ctid > a1.ctid) from a1;`,
		`select k, (1, 5) = (select x, y from b1 where ctid = a1.ctid) from a1;`,
		`select k, (select (select count(*) from b1 where b1.ctid <= a1.ctid)) from a1 order by k, 2;`,
		`select k, 1 in (with w as materialized (select * from b1 where ctid = a1.ctid) select x from w) from a1;`,
		`select k from a1 where (select count(*) from b1 where ctid <= a1.ctid) = 2;`,
		`select k, max((select count(*) from b1 where ctid <= a1.ctid)) from a1 group by k order by k;`,
		`select * from (select k, (select count(*) from b1 where ctid <= a1.ctid) from a1) s join b1 on x = k order by 1, 2;`,
		`select case when k = 1 then ctid end from a1;`,
		`begin; delete from a1 where exists (select 1 from a1 z where z.k = a1.k and z.ctid < a1.ctid); select ctid, * from a1; rollback;`,
		`begin; delete from a1 where not exists (select 1 from a1 z where z.k = a1.k and z.ctid > a1.ctid); select ctid, * from a1; rollback;`,
		`begin; delete from a1 where (select count(*) from a1 z where z.k = a1.k and z.ctid < a1.ctid) > 0; select ctid, * from a1; rollback;`,
		`begin; delete from a1 where 1 in (select z.k from a1 z where z.ctid < a1.ctid); select ctid, * from a1; rollback;`,
		`begin; delete from a1 where ctid <> (select min(z.ctid) from a1 z where z.k = a1.k); select ctid, * from a1; rollback;`,
		`begin; delete from pa where exists (select 1 from pa z where z.k = pa.k and z.v = pa.v and z.ctid < pa.ctid); select ctid, * from pa; rollback;`,
		`begin; update a1 set v = (select count(*) from b1 where ctid <= a1.ctid), k = (2 in (select x from b1 where ctid > a1.ctid))::int; select * from a1; rollback;`,
		`begin; update a1 set (k, v) = (select x, y from b1 where ctid = a1.ctid); select * from a1; rollback;`,
		`begin; update a1 set v = case when ctid = '(0,2)' then 5 end; select * from a1; rollback;`,
		`begin; update a1 set v = 9 where exists (select 1 from a1 z where z.k = a1.k and z.ctid < a1.ctid) returning *, (select count(*) from b1 where ctid <= old.ctid); rollback;`,
		`begin; delete from a1 returning ctid, (select count(*) from b1 where ctid <= a1.ctid), case when k = 1 then ctid end; rollback;`,
		`begin; insert into a1 values (4, 4) returning ctid, (select count(*) from a1 z where z.ctid <= a1.ctid); rollback;`,
		`begin; create unique index on b1(x); insert into b1 values (1, 1), (2, 2) on conflict (x) do update set y = (select count(*) from a1 where ctid <= b1.ctid) where not exists (select 1 from a1 where ctid = b1.ctid and k = 2); select * from b1 order by x; rollback;`,
		`begin; merge into a1 using (values (1), (2)) s(i) on i = k and exists (select 1 from a1 z where z.k = a1.k and z.ctid < a1.ctid) when matched then delete; select ctid, * from a1; rollback;`,
		`begin; merge into a1 using (values (1), (2)) s(i) on i = k when matched and 1 in (select z.k from a1 z where z.ctid < a1.ctid) then update set v = (select count(*) from b1 where ctid <= a1.ctid); select * from a1; rollback;`,
		`merge into a1 using (values (1)) s(i) on i = k when matched and a1.ctid = '(0,1)' then delete;`,
		// What a Tid Scan does not test itself is a filter.
		`select * from a1 where ctid = '(0,1)' and k = 2;`,
		`select * from a1 where ctid = '(0,1)' and ctid = '(0,2)';`,
		`select * from a1 where ctid in ('(0,1)', '(0,4)') and k = 2;`,
		`select * from a1 where (ctid = '(0,1)' or ctid = '(0,4)') and k = 2 and v = 1;`,
		`select * from pa where ctid = '(0,1)' and v > 10;`,
		`select * from b1 left join a1 on a1.ctid = b1.ctid and k = 2;`,
		`select x, (select k from a1 where ctid = b1.ctid and k = x + 1) from b1;`,
		`begin; update a1 set v = 8 where ctid = '(0,1)' and k = 2; delete from a1 where ctid = '(0,2)' and k = 2; select * from a1; rollback;`,
		`begin; create view vk as select * from a1 where k = 2; create view vc as select ctid as c, * from a1 where k = 2; update vk set v = 8 where ctid = '(0,1)'; delete from vc where c = '(0,2)'; select * from a1; rollback;`,
		`begin; create unique index on b1(x); insert into b1 values (1, 1), (2, 2) on conflict (x) do update set y = excluded.y + 10 where exists (select 1 from a1 where a1.ctid = b1.ctid and k = excluded.x) returning *, (select v from a1 where ctid = b1.ctid and k = x + 1); rollback;`,
		`begin; merge into a1 using (values (2)) s(i) on a1.ctid = '(0,1)' and k = i when matched then update set v = 7 when not matched then insert values (9, 9); select * from a1; rollback;`,
	} {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}
