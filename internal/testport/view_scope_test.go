package testport

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// viewScopeSetup has the views under test; f1 is a foreign table in goopg.
const viewScopeSetup = `create table c1(a int primary key, b int); insert into c1 values (1,1),(2,2),(3,3),(4,null);
create table c2(a int, b int default 7, d int generated always as (b * 2) stored); insert into c2(a,b) values (1,1),(2,2),(5,5);
create table c3(a int, b int);
create view n1 as select a, b from c1 where b < 3;
create view n2 as select a, b from n1 where a in (select a from c1 where b > 1);
create view n3 as select n1.a, c2.d from n1 join c2 on n1.a = c2.a;
create view n4 as with c2 as (select a + 100 as a from c1) select c2.a, n1.b from c2, n1 where c2.a - 100 = n1.a;
create view n5 as with recursive r(k) as (select min(a) from c1 union all select k + 1 from r where k < (select max(a) from c1)) select k from r;
create view n6 as select a, b from c1 where a in (select a from c1 where a < 3) with check option;
create view n7 as select a, b, (select max(a) from c1) as m from c1;
create view n8 as select a, b from n6 where exists (select 1 from c2 x where x.a = n6.a and length(x::text) > 5) with local check option;
create view n9 as select q.a from (select a from c1 union select a from c2) q;
create view n10 as select distinct a from c1 order by a limit 2;
create view n11 as select length(x::text) as w, x as row from c1 x;
create view n12 as select a, sum(b) over (order by a) as s from c1;
create view n13 with (security_barrier) as select a from c1 where b < 3;
create view n14 as select s.g, c1.a from c1, lateral (select c1.a + 1 as g) s;
create materialized view m1 as select a from c1;
create function sf() returns bigint language sql stable as 'select count(*) from c1';
create function st() returns setof c1 language sql stable as 'select * from c1';
create function pf() returns bigint language plpgsql stable as 'begin return (select count(*) from n1); end';
create view n15 as select sf() as s, st.a, pf() as p from st();
create view n16 as select a, b from c1 order by (select count(*) from c2), a;
create view n17 as select a, count(*) from c1 group by a having count(*) <= (select count(*) from c2);
create view n18 as select c1.a, c2.a as e from c1 left join c2 on c1.a = c2.a and c2.a in (select a from c1);
create view n19 as values ((select count(*) from c1)), (3);
create view n20 as select * from n5 union all select a from n2;
`

const viewScopeForeign = `create view g1 as select a, b from f1 where b < 3; create view g2 as select a, b from g1 where a in (select a from f1 where b > 1);
create view g3 as select length(x::text) as w from f1 x; create view g4 as select a, b from f1 where b < 3 with check option;
create view g5 as select a, b from f1 where exists (select 1 from f1 x where x.b = f1.b + 1); create view g6 as select a from f1 where b in (select b from c1 where b > 1);
create view g7 as select b as k from f1 where not exists (select 1 from c1 q where q.a = f1.a and q.b < 2);
`

var viewScopeQueries = []string{
	`with c1 as (select 9 as a, 9 as b), c2 as (select 9 as a, 9 as d), n1 as (select 8 as a, 8 as b) select * from n2;`,
	`with c1 as (select 9 as a, 9 as b), c2 as (select 9 as a, 9 as d) select * from n3 order by 1;`,
	`with c1 as (select 9 as a, 9 as b), c2 as (select 9 as a, 9 as d) select * from n4 order by 1;`,
	`with recursive r(k) as (select 50 union select k+1 from r where k < 52), c1 as (select 9 as a) select (select count(*) from r), n5.k from n5 order by 2;`,
	`with recursive c1(k) as (select 1 union all select c1.k + 1 from c1, n1 where n1.a = c1.k) select * from c1 order by 1;`,
	`with recursive c1(k) as (select 1 union all select k + 1 from c1 where k < (select max(a) from n1)) select * from c1 order by 1;`,
	`with c1 as (select 9 as a, 9 as b) select * from n6 order by 1;`,
	`with c1 as (select 9 as a, 9 as b) select * from n7 order by 1;`,
	`with c1 as (select 9 as a, 9 as b), c2 as (select 9 as a) select * from n8 order by 1;`,
	`with c1 as (select 9 as a), c2 as (select 9 as a) select * from n9 order by 1;`,
	`with c1 as (select 9 as a), c2 as (select 9 as a) select * from n10 order by 1;`,
	`with c1 as (select 9 as a), c2 as (select 9 as a) select * from n12 order by 1;`,
	`with c1 as (select 9 as a), c2 as (select 9 as a) select * from n13 order by 1;`,
	`with c1 as (select 9 as a), c2 as (select 9 as a) select * from n14 order by 1;`,
	`with c1 as (select 9 as a), c2 as (select 9 as a) select * from m1 order by 1;`,
	`with c1 as (select 9 as a), n1 as (select 9 as a), st as (select 5) select * from n15 order by 2;`,
	`with c1 as (select 9 as a), n1 as (select 9 as a) select sf(), pf(), * from st() order by 3;`,
	`with c1 as (select * from n1) select * from c1 order by 1;`,
	`with c1 as (select * from n1), c3 as (select * from c1) select * from n1, c3 where n1.a = c3.a order by 1;`,
	`select x, (select max(w) from n11), (select count(*) from n11 where w > x) from (values (1),(6)) v(x) order by 1;`,
	`select x, l.w from (values (1),(6)) v(x), lateral (select w from n11 where w > x order by 1 limit 1) l order by 1;`,
	`select v.x, l.* from (values (1),(6)) v(x), lateral (select n11.row from n11 where w > x order by 1 limit 1) l order by 1;`,
	`select x from (values (1),(6)) v(x) where x in (select w from n11) or exists (select from n11 where w = x - 1);`,
	`select x, (with c1 as (select x as a, x as b) select count(*) from n1, c1) from (values (1),(6)) v(x) order by 1;`,
	`begin; with c1 as (select 1 as a, 9 as b) delete from n2 where a > 0 returning a; select * from c1 order by 1; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b) update n2 set b = 0 returning *; select * from c1 order by 1; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b) update n1 set b = c1.b from c1 where n1.a = c1.a + 1 returning n1.*, c1.*; select * from c1 order by 1; rollback;`,
	`begin; with c1 as (select 9 as a, 9 as b) insert into n6 select 1000 + a, b from c1; rollback;`,
	`begin; with c1 as (select 9 as a, 9 as b) insert into n6 select a, b from c1; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b) update n6 set a = 77 where a = 1; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b) update n6 set b = 77 where a = 2 returning *; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b), c2 as (select 1 as a) update n8 set b = 88 returning *; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b) update n7 set b = m returning *; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b) insert into n7(a, b) select a + 20, b from c1 returning *; rollback;`,
	`begin; with c1 as (select 1 as a, 9 as b) insert into n7(a, b) select a, b from c1 on conflict (a) do update set b = excluded.b + n7.m returning *; rollback;`,
	`begin; with c1 as (select 2 as a, 9 as b) merge into n2 using c1 on n2.a = c1.a when matched then update set b = c1.b when not matched then insert values (c1.a + 90, c1.b); select * from c1 order by 1; rollback;`,
	`begin; with c1 as (select 2 as a, 9 as b) merge into n6 using c1 on n6.a = c1.a when matched then delete when not matched then insert values (c1.a + 90, c1.b); select * from c1 order by 1; rollback;`,
	`begin; with c1 as (select 2 as a), d as (delete from n6 returning a), e as (insert into c3 select a, m from n7 returning *) select (select count(*) from d), (select count(*) from e); select * from c3 order by 1; select * from c1 order by 1; rollback;`,
	`begin; with c1 as (select 2 as a) insert into c3 select a, m from n7; select * from c3 order by 1; rollback;`,
	`begin; create table c4 as with c1 as (select 2 as a) select a, m from n7; select * from c4 order by 1; rollback;`,
	`begin; delete from c3 using n11 where w = a; with x as (select 1 as a) update c1 set b = w from n11 where w = 5; rollback;`,
	`prepare p1(int) as with c1 as (select $1 as a, 9 as b) select n1.* from n1, c1 where n1.a = c1.a; execute p1(1); execute p1(2); execute p1(9);`,
	`prepare p2 as select * from n1 order by 1; execute p2;`,
	`prepare p3(int) as with c1 as (select $1 as a, 9 as b) delete from n2 where a = $1 returning *; begin; execute p3(1); execute p3(2); rollback;`,
	`prepare p4(int) as select (select max(w) from n11 where w > x) from (select $1 as x) q; execute p4(1); execute p4(60);`,
	`with c1 as (select 5 as a) insert into c2(a) select a from c1 returning *;`,
	`with c2 as (select 1) select * from n16;`,
	`with c2 as (select 1 where false) select * from n17 order by 1;`,
	`with c1 as (select 5 as a), c2 as (select 1 as a) select * from n18 order by 1;`,
	`with c1 as (select 5 as a) select * from n19 order by 1;`,
	`with c1 as (select 5 as a), n1 as (select 4 as a), r as (select 3 as k) select * from n20 order by 1;`,
	`prepare p2 as select * from n1 order by 1; execute p2; create temp table c1(a int, b int); insert into c1 values (70, 1); select * from n1 order by 1; execute p2; select * from n2; with c2 as (select 1 as a) select * from n3 order by 1;`,
	`select (select max(w) from n11), (select count(*) from n11) from (values ('abcdefghijkl')) q(x)`,
	`with f1 as (select 9 as a, 9 as b) select * from g1 order by 1`,
	`with f1 as (select 9 as a, 9 as b) select * from g2 order by 1`,
	`select x, (select max(w) from g3) from (values (1)) v(x)`,
	`begin; with f1 as (select 1 as a, 9 as b) delete from g2 where a > 0 returning a; select * from f1 order by 1; rollback;`,
	`begin; with f1 as (select 1 as a, 9 as b) update g1 set b = f1.b from f1 where g1.a = f1.a returning g1.*; select * from f1 order by 1; rollback;`,
	`begin; with f1 as (select 9 as a, 9 as b) insert into g4 select a, b from f1; rollback;`,
	`begin; with f1 as (select 9 as a, 0 as b) insert into g4 select a, b from f1 returning *; select * from f1 order by 1; rollback;`,
	`begin; update g5 set a = 100 where a < 3 returning *; select * from f1 order by 1; rollback;`,
	`begin; delete from g6 returning *; rollback;`,
	`begin; delete from g6 where a = 3; select * from f1; rollback;`,
	`begin; delete from g7 using c1 f1 where f1.a = k returning k, f1.*; rollback;`,
	`begin; delete from g7 using (values (1),(2)) f1(a) where k > 0 returning k, f1.*; rollback;`,
	`begin; update g7 set k = k + 1 where k in (select 2) returning *; rollback;`,
}

// TestPort_ViewScope: the query of a view was parsed when the view was created,
// so its names never mean a CTE or a column of the statement that uses the view.
func TestPort_ViewScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	pg.Start()
	pg.SafePSQL("postgres", viewScopeSetup+"create table f1(a int, b int); insert into f1 values (1,1),(2,2),(3,3);"+viewScopeForeign)
	g.Start()
	g.SafePSQL("postgres", viewScopeSetup+fmt.Sprintf(`create schema rem; create table rem.f1(a int, b int); insert into rem.f1 values (1,1),(2,2),(3,3);
create extension postgres_fdw; create server lo foreign data wrapper postgres_fdw options (host '127.0.0.1', port '%s', dbname 'postgres');
create user mapping for current_user server lo; create foreign table f1(a int, b int) server lo options (schema_name 'rem');`, g.Port())+viewScopeForeign)
	for _, q := range viewScopeQueries {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}
