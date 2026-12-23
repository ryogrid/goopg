package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_OuterJoinScope: queries whose joins postgres_fdw writes (groups in
// parentheses on either side, subqueries with column aliases) or which its
// tests turned up, where goopg failed or gave other rows than PostgreSQL 18.3.
func TestPort_OuterJoinScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		// Column aliases of a subquery name the columns of its plan.
		"select s4.c1, s5.c1 from ((select id from f1 where id < 3) s4(c1) full join (select id from f2 where id < 5) s5(c1) on s4.c1 = s5.c1) order by 1, 2",
		"select t1.id, t2.c1, t2.c3 from f1 t1 join (select * from f3 where id > 2) t2(c1, c2, c3) on t1.id = t2.c1 order by 1",
		"select t2.c1, t2 from f4 t1 join (select * from f4 where id > 3) t2(c1, c2, c3) on t1.id = t2.c1 left join f2 t3 on t3.id = t1.id order by 1",
		"select t2.c1, t3 from f1 t2(c1) left join (select * from f3 where id > 4) t3(c1, c2, c3) on t2.c1 = t3.c1 order by 1",
		// Groups on the right side.
		"select r1.id, b.w, c.k from f1 r1 left join (f4 b join f3 c on b.id = c.id) on r1.id = b.id order by 1",
		"with w as (select id, w from f4) select r1.id, o.id, w.w from f1 r1 left join (w join f2 o on w.id = o.id) on r1.id = w.id order by 1",
		"select r1.id, b, c.k from f1 r1 left join (f4 b left join (f3 c join f2 d on c.id = d.id) on b.id = c.id) on r1.id = b.id order by 1",
		"update f1 a set w = b.w || c.k from (f4 b join f3 c on b.id = c.id) where a.id = b.id and a.id = 4 returning a.id, a.w, b.id, c.k",
		"delete from f1 a using (f4 b join f3 c on b.id = c.id) where a.id = b.id and a.id = 6 returning a.id, b.w, c",
		// An anti join keeps the null-extended columns that are read.
		"select a.id, b.*, b from f1 a left join f2 b on a.id = b.id where b.id is null order by 1",
		"select a.id, b.v, c.id from f1 a left join f2 b on a.id = b.id left join f4 c on c.id = coalesce(b.v, a.id) where b.id is null order by 1",
		"select t3.w, t2.c1 from f4 t1 right join (select * from f4) t2(c1, c2, c3) on t1.id = t2.c1 and t1.id > 5 right join f1 t3 on t2.c1 = t3.id where t1.id is null order by 1, 2",
		// A condition on the kept side belongs to its own outer join.
		"select t1.id, t4.id from f4 t1 join f4 t2 on t1.id = t2.id left join f1 t4 on t2.id = t4.id and t2.id > 6 order by 1",
		// WHERE above a FULL join does not move below it.
		"select t2.id, t3.v from f3 t1 full join f2 t2 on t1.id = t2.id full join f2 t3 on t1.k = t3.id where t1.id = t2.id order by 1, 2",
		"select t1.v, t3.id from f2 t1 join f3 t2 on t1.id = t2.id full join f1 t3 on t1.id = t3.id where t2.k is null and t1.id = t2.id",
		// The null-extended column is not sorted like the one it was joined with.
		"set enable_hashjoin = off; set enable_hashagg = off; select t3.id, count(*) from f3 t1 join f1 t2 on t1.id = t2.id and t1.k > 1 left join f4 t3 on t1.k = t3.id and t1.k > 4 left join f2 t4 on t1.id = t4.id group by t3.id order by t3.id",
		"set enable_hashjoin = off; set enable_hashagg = off; select t2.id, count(*), min(t1.id) from f4 t1 join f4 t2 on t1.id = t2.id right join f2 t3 on t2.id = t3.id group by t2.id order by t2.id",
		// A whole row has every column, and is NULL when the join null-extends it.
		"select r1.id, b, c.k from f1 r1 left join (f4 b left join f3 c on b.id = c.id) on r1.id = b.id order by 1",
		"select r1.id, s from f1 r1 left join (select t.* from (select q.* from (f4 q left join f3 c on q.id = c.id)) t) s on r1.id = s.id order by 1",
		"select r1.id, c.id from f1 r1 left join (f4 b left join f3 c on b.id = c.id) on b::text = '(' || r1.id || ',d' || r1.id || ',' || r1.id * 10 + 4 || ')' order by 1, 2",
		"select r1.id, c.k from f1 r1 left join (f4 b left join f3 c on b.id = c.id) on r1.id = b.id where b is null or c is not null order by 1, 2",
		"select b, count(b), count(c) from f1 r1 left join (f4 b left join f3 c on b.id = c.id) on r1.id = b.id group by b order by b",
		"select r1.id, b from f1 r1 left join (f4 b left join f3 c on b.id = c.id) on r1.id = b.id where not exists (select 1 from f2 x where x.id = r1.id) order by 1",
		"select r1.id from f1 r1 where exists (select 1 from f4 b left join (f2 c left join f3 d on c.id = d.id) on b.id = c.id where b.id = r1.id and c::text > '(5') order by 1",
		"select r1.id from f1 r1 join f2 r2 on r1.id = r2.id where r2.v in (select length(b::text) + r1.v - 6 from f4 b where b.id = r1.id) order by 1",
		// A row whose fields are all NULL is not NULL itself.
		"select u, count(u) from (select b.w, b.v from f1 r1 left join f4 b on r1.id = b.id) u group by u order by u",
		"with q as (select * from f4) select r1.id from f1 r1 join f2 r2 on r1.id = r2.id where exists (select 1 from q c where c.id = r1.id and c::text like '%d5%')",
		"select r1.id, b, c from f1 r1 left join (f4 b left join f3 c on b.id = c.id) on r1.id = b.id order by r1.id, c.k for update of r1",
		"update f1 r1 set w = coalesce(b::text, 'none') from f1 z left join (f4 b left join f2 c on b.id = c.id) on z.id = b.id where z.id = r1.id and z.id = 1 returning r1, z, b, c",
		// A derived table on no nullable side, or with a row whose NULLs come from
		// an outer join inside it, has a row and not NULL.
		"select r1.id, u from f1 r1 left join f4 b on r1.id = b.id left join lateral (select b.w) u on true order by 1",
		"select r1.id, u, u is null from f1 r1 left join lateral (select b.w, b.v from f4 a left join f4 b on b.id = a.id + 100 where a.id = r1.id offset 0) u on true order by 1",
		"select r1.id, u::text is distinct from b::text from f1 r1 left join f4 b on r1.id = b.id cross join lateral (select c.w, c.v from f3 a full join f4 c on a.id = c.id where a.id = r1.id) u order by 1, 2",
		// Planning ended never: the grouped subquery in the inner EXISTS is one
		// leaf of the join, and each attempt met it as a new statement.
		"select r1.id from f1 r1 where exists (select 1 from f2 a join f3 b on a.id = b.id where a.id = r1.id and exists (select 1 from (select w as g, max(v) as m from f4 group by 1) c where b.v <= c.m)) order by 1",
		// The value of an enum column goes into another table.
		"insert into e2 select x from e1 returning x",
		// A whole row of a relation has a type and can be a column.
		"create table c1 as select f4 from f4 where id < 6; select f4, (f4).w from c1 order by 1",
		"create view w1 as select b, x.id from f1 x left join f4 b on x.id = b.id; select b from w1 order by id",
		"create function sf() returns setof f4 language sql as 'select * from f4 where id > 8'; create table c2 as select q from sf() q; select q from c2 order by 1",
		"select b into c3 from (f1 a join f4 b on a.id = b.id); create materialized view w2 as select w1 from w1; select count(b) + (select count(*) from w2) from c3",
		"create function rf() returns f4 language sql as $$ select 1, 'x'::text, 3 $$; select rf(), (rf()).w, * from rf()",
		// The tables of a join with USING are visible in UPDATE, DELETE and MERGE.
		"update f1 r1 set w = b.w || c.v from f4 b join f2 c using (id) where r1.id = c.id and b.id = 5 returning *",
		"update f1 r1 set w = b.v || 'x' from f4 b full join f2 c using (id) as j where r1.id = j.id and r1.id = 3 returning r1, b, c, j, *",
		"update f1 r1 set v = k from (f4 b join f3 c using (id)) right join f2 d using (id) where r1.id = d.id and c.id = 8 returning b.tableoid::regclass, c, *",
		"with d as (delete from f1 r1 using f4 b natural left join f2 c where r1.id = b.id returning r1.id, b, c, b.id as i) select * from d order by 1",
		"merge into f1 r1 using f4 b join f2 c using (id) on r1.id = c.id and c.id = 10 when not matched and b.id > 9 then insert values (id, c.v, b.w) returning *",
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table f1 (id int, v int, w text); create table f2 (id int, v int); create table f3 (id int, k int, v int); create table f4 (id int, w text, v int);
insert into f1 select i, i * 10 + 1, 'a' || i from generate_series(1, 8) i;
insert into f2 select i, i * 10 + 2 from generate_series(3, 12) i;
insert into f3 select i * 2, i, i * 20 + 3 from generate_series(1, 9, 2) i;
insert into f3 values (3, 5, 33), (4, 6, 43);
insert into f4 select i, 'd' || i, i * 10 + 4 from generate_series(4, 10) i;
create type mood as enum ('sad', 'ok'); create table e1 (x mood); create table e2 (x mood); insert into e1 values ('ok');
analyze f1; analyze f2; analyze f3; analyze f4;`)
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
