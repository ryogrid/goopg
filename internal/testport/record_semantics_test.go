package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RecordSemantics: whole rows and row constructors in comparisons, in
// functions and in functional notation, set-returning functions that are only in
// ORDER BY, and the rows that RETURNING shows.
func TestPort_RecordSemantics(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table ma(a int primary key, b int); insert into ma values (1,1),(2,2),(3,null);
create table mb(a int, c text); insert into mb values (1,'x'),(5,'y');
create table wq(a int primary key,b int); insert into wq values (1,1),(2,2);
create table wq2(a int, b int);
create table rq(a int, b text, c numeric); insert into rq values (1,'x',1.0),(1,'x',1.00),(2,null,null),(10,'a',3),(null,null,null);
create table rp(a int, b text, c numeric); insert into rp values (1,'x',1),(2,null,null),(9,'b',null),(null,null,null);
create function f1(ma) returns int language sql as 'select $1.a';
create function f2(x ma) returns int language sql as 'select x.b';
create function f3(x ma) returns int language sql as 'select ($1).b + f3.x.a';
create function f4(ma) returns ma language sql as 'select $1.*';
create function f5(ma) returns ma language sql as 'select $1';
create function wf(wq) returns int language sql as 'select ($1).a';`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	for _, q := range []string{
		`begin; merge into ma using mb on ma.a = mb.a when matched then update set b = 9 when not matched then insert values (mb.a, 0) returning *; rollback;`,
		`begin; merge into ma using mb s on ma.a = s.a when matched then delete when not matched then insert values (s.a, 0) returning merge_action(), *; rollback;`,
		`begin; merge into ma t using mb s on t.a = s.a when matched then update set b = 9 returning t.*, s.*; rollback;`,
		`begin; merge into ma t using (select a, c, 7 as z from mb) s on t.a = s.a when not matched by source then delete when matched then do nothing returning *, old.*, new.*; rollback;`,
		`begin; merge into ma t using mb s on t.a = s.a when matched then update set b = 9 returning s, t, *; rollback;`,
		`begin; with q as (merge into ma t using mb s on t.a = s.a when matched then update set b = 9 returning *) select * from q; rollback;`,
		`select row(a.*, 1) from ma a order by a.a;`,
		`select row(row(a.*), 1) from ma a order by a.a;`,
		`select row(row(row(a.*, 2)), a.*) from ma a order by a.a;`,
		`select row(1, row(a.*, b.*)) from ma a join mb b on a.a = b.a;`,
		`select row(a.*) = row(a.*), row(a.*) from ma a order by a.a;`,
		`select array[row(a.*)] from ma a order by a.a;`,
		`select coalesce(row(a.*), null) from ma a order by a.a;`,
		`select (row(a.*)).f1 from ma a order by 1;`,
		`select (row(row(a.*), 5)).f1 from ma a order by 1;`,
		`select * from ma a where row(a.*) = row(1, 1);`,
		`select * from ma a where (a.*) in (select a.*  from ma a);`,
		`select a from ma order by generate_series(1, 2), a;`,
		`select a from ma order by a, generate_series(1, 2) desc;`,
		`select a from ma order by generate_series(1, a), a;`,
		`select a, generate_series(1,2) g from ma order by generate_series(1,2), a;`,
		`select a, generate_series(1,2) g from ma order by generate_series(1,3), a, g;`,
		`select a from ma order by generate_series(1, 2), a limit 2;`,
		`select distinct a from ma order by generate_series(1,2);`,
		`select a, count(*) from ma group by a order by generate_series(1, 2), a;`,
		`select count(*) from ma order by generate_series(1, 2);`,
		`select a from ma order by unnest(array[a, 0]), a;`,
		`select a, row_number() over (order by a) from ma order by generate_series(1,2), 1;`,
		`select a from ma order by abs(generate_series(-1, 1)), a;`,
		`select a from (select a from ma order by generate_series(1,2)) q order by a;`,
		`values (1),(2),(2),(3) order by 1 fetch first 2 rows with ties;`,
		`values (1),(2),(2),(3) order by column1 desc fetch first 2 rows with ties;`,
		`values (1),(2) fetch first 1 rows with ties;`,
		`select * from (values (1),(1),(3) order by 1 fetch first 1 row with ties) q;`,
		`values (1),(2),(2),(3) order by 1 offset 1 fetch first 1 rows with ties;`,
		`select exists(select 1/0);`,
		`select exists(select 1/0 from ma);`,
		`select exists(select 1/0 where false);`,
		`select a from ma where exists(select 1/0 from mb where mb.a = ma.a);`,
		`select a from ma where not exists(select 1/(mb.a-mb.a) from mb where mb.a = ma.a) order by 1;`,
		`select exists(select 1/0 from ma limit 1), exists(select distinct 1/a from ma), exists(select sum(1/0) from ma), exists (select 1/0 from ma group by a);`,
		`select exists(select 1/0 offset 1), exists(values (1/0));`,
		`select exists(select generate_series(1,0)), exists(select 1/0 union select 1);`,
		`select a, v = v, v <> v, v < v, v >= v, v is not distinct from v from ma v order by a;`,
		`select v.a, v = w from ma v join ma w on v.a = w.a order by 1;`,
		`select a.a, row(a.a, a.b) = row(b.a, b.b), row(a.*) = row(b.*), a.* = b.* from ma a join ma b on a.a = b.a order by 1;`,
		`select count(*) from ma v join ma w on v = w;`,
		`select count(*) from ma a where a in (select w.a from ma w where w = w);`,
		`create type rsq as (x int, y text); create domain rsd as rsq; create table rst (p rsq, r rsd, a rsq[]); insert into rst values (row(1, null), row(null, 'z'), array[row(1, null)::rsq]), (row(null, null), row(null, null), null), (null, null, null); select count(*) from rst where p = p; select count(*) from rst where r = r; select count(*) from rst where a = a; select count(*) from rst where rst = rst;`,
		`select count(*) from ma v left join ma w on v = w where w.a is null;`,
		`select count(distinct v) from (select v from ma v union all select v from ma v) q;`,
		`select row(1,null) = row(1,null), row(1,null)::ma = row(1,null)::ma, row(1,null)::ma < row(1,2)::ma;`,
		`select max(q) from (select 1) z(q);`,
		`select f1(v), f2(v) from ma v order by 1;`,
		`select f3(v) from ma v order by 1;`,
		`select f4(v), f5(v) from ma v order by 1;`,
		`select v.f1, ma.f2 from ma v, ma order by 1, 2;`,
		`select v.f1 from ma v order by v.f1;`,
		`select a from ma where ma.f1 > 1 order by 1;`,
		`select v.f1, count(*) from ma v group by v.f1 order by 1;`,
		`select $1.a;`,
		`select wf(v.*), count(*) from wq v group by v.b;`,
		`select wf(v), count(*) from wq v group by v.b;`,
		`select v.*, count(*) from wq v group by v.b;`,
		`select row(v.*), count(*) from wq v group by v.b;`,
		`select v, count(*) from wq v group by v.b;`,
		`select wf(v.*), count(*) from wq v group by v.a;`,
		`select wf(v.*), count(*) from wq v group by v;`,
		`select wf(v.*), count(*) from wq v group by v.*;`,
		`select x, y, x = y, x < y, x >= y, x <> y from rq x, rp y order by x.a, x.b, x.c, y.a, y.b;`,
		`select * from rq x join rp y on x = y order by 1,2,3;`,
		`select * from rq x left join rp y on x = y order by 1,2,3,4;`,
		`select * from rq x full join rp y on x = y order by 1,2,3,4;`,
		`select * from rq x where x in (select y from rp y) order by 1;`,
		`select * from rq x where x not in (select y from rp y) order by 1;`,
		`select * from rq x where exists (select 1 from rp y where x = y) order by 1;`,
		`select * from rq x where x = (select y from rp y where y.a = 2);`,
		`select * from rq x where x in (row(1,'x'::text,1.0), row(2,null::text,null::numeric)) order by 1;`,
		`select x < row(2,'b'::text,1.0), x = row(2,null::text,null::numeric), row(2,'b'::text,1.0) > x from rq x order by x;`,
		`select x is distinct from y from rq x join rp y using (a) order by a, x.b;`,
		`select x is null, x is not null, x = null from rq x order by x.a, x.b;`,
		`select case x when row(2,null::text,null::numeric)::rq then 'two' else 'other' end from rq x order by x.a, x.b;`,
		`select x = y, y from rq x left join rp y on x.a = y.a and y.a = 9 order by x.a;`,
		`select x.* = y.*, (x) = (y) from rq x join rp y on x.a = y.a order by x.a;`,
		`select row(x.*) = row(y.*) from rq x join rp y on x.a = y.a order by x.a;`,
		`select x = row(1,'x') from rq x;`,
		`select a from rq x where x > row(1,'x'::text,1.0) order by a;`,
		`select a from rq x where x < row(2,null::text,null::numeric) order by a;`,
		`select a from rq x where x.* > row(1,'x'::text,1.0) order by a;`,
		`select a from rq where (a, b) > (1, 'a') order by a;`,
		`begin; update rq x set c = 5 from rp y where x = y returning x.*; rollback;`,
		`begin; delete from rq x using rp y where x = y returning x.a; rollback;`,
		`begin; merge into rq x using rp y on x = y when matched then update set c = 7 when not matched then insert values (y.a) returning x, y; rollback;`,
		`begin; update rq x set b = 'q' where x = row(2,null::text,null::numeric)::rq returning *; rollback;`,
		`select (1, null) in ((1, 2), (1, 3)), (1, null) in ((2, 2), (3, 3)), (1, 2) not in ((1, 3), (2, null)), (1, 2) not in ((1, null), (2, 2)), (1, 2) in ((1, null), (1, 2));`,
		`begin; delete from ma; insert into ma as r select b.a, b.a from mb left join ma b on false where false returning r; rollback;`,
		`begin; insert into wq2 as r select b.a, b.a from mb left join ma b on false returning r, new, old, r is null; rollback;`,
		`begin; insert into wq2 values (1, 1); update wq2 r set a = b.a, b = b.a from mb left join ma b on false returning r, new, old, b; delete from wq2 r using mb left join ma b on false returning r, new, old, b; rollback;`,
		`begin; merge into ma r using mb s on r.a = s.a when not matched by source then delete returning r, s, s is null, s.c; rollback;`,
		`select a.a, b.a from ma a, mb b where 1 in (select 1 from wq, rp x where wq.b in (select r.a from rq r where wq.a = 1 offset 0) and wq.b = a.a);`,
		`select f, f + 1, f = 2 from generate_series(1, 3) f;`,
		`select f is null, f from mb left join generate_series(1, 1) f on f = mb.a;`,
		`select count(f), sum(f) from generate_series(1, 3) f;`,
		`select row_to_json(f) from generate_series(1, 1) f;`,
		`select f from generate_series(1, 1) with ordinality f;`,
	} {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}
