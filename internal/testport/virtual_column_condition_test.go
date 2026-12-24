package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_VirtualColumnConditions: a virtual generated column stands for its
// expression in a condition, except where an outer join made NULLs of the row and
// the expression would not be NULL.
func TestPort_VirtualColumnConditions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table vg(x int, a int, b int, c int generated always as (a * 2) virtual, d int generated always as (coalesce(b, 0)) virtual,
  e varchar(8) generated always as (repeat('x', a % 5)) virtual, f int generated always as (20) virtual, n numeric(6, 1) generated always as (a / 3.0) virtual);
alter table vg drop column x;
create table vh(k int, w int);
insert into vg(a, b) select g, nullif(g % 10, 7) from generate_series(1, 500) g;
insert into vg(a, b) values (null, null), (null, 3);
insert into vh select g, g % 4 from generate_series(1, 100) g; insert into vh values (null, 0);
create table vp(a int, b int, c int generated always as (a * 2) virtual) partition by range (a);
create table vp1 partition of vp for values from (0) to (50); create table vp2(b int, a int, c int generated always as (a * 100) virtual);
alter table vp attach partition vp2 for values from (50) to (200);
insert into vp(a, b) select g, g % 9 from generate_series(1, 150) g;
create table vh2(b int, c int generated always as (b * 2) virtual); insert into vh2(b) select generate_series(1, 5);
create view vv as select a, c, d from vg where c < 60;
create role virt_r; grant select(c) on vg to virt_r;
analyze vg; analyze vh; analyze vp;`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	for _, q := range []string{
		`select a, c from vg where c = 20;`,
		`select count(*) from vg where d = 0;`,
		`select count(*) from vg where d is null;`,
		`select count(*) from vg where c is null or e = 'xx';`,
		`select count(*) from vg where f = 20;`,
		`select count(*) from vg where f <> 20;`,
		`select a, n from vg where n = 3.3 order by a;`,
		`select count(*) from vh join vg on c = k and d = w;`,
		`select k, a, c from vh left join vg on c = k and d <> 0 order by 1, 2 limit 20;`,
		`select k, a, d from vh left join vg on a = k + 480 where d = 0 order by 1, 2;`,
		`select k, a, d from vh left join vg on a = k + 480 where d is null order by 1, 2;`,
		`select k, a, d from vh left join vg on a = k + 480 where c is null and f is null order by 1, 2 limit 5;`,
		`select k, a, d from vg right join vh on a = k + 480 where coalesce(d, 1) = 1 order by 1, 2;`,
		`select count(*) from vh left join vg on a = k + 480 where length(vg::text) is null;`,
		`select count(*) from vh left join vh2 on c = k where length(vh2::text) is null;`,
		`select count(*) from vh left join vh2 on c = k where vh2 is null and c is null;`,
		`select count(*) from vh x left join vg on a = x.k + 480 join vh y on d = y.w;`,
		`select count(*) from vh x left join vg on a = x.k + 480 left join vh y on d = y.w and f = 20;`,
		`select count(*) from vh x left join (vh y join vg on c = y.k) on x.k = y.k and d = 2 where f is distinct from 20;`,
		`select count(*) from vg full join vh on c = k and d = w where d = 0 or w = 0;`,
		`select z.q, z.v, z.w from vg z(q, r, v, w, a) where v = 40 and w = 0;`,
		`select count(*) from vg z(b, a) where c = 40 and d = 0;`,
		`select k from vh where exists (select 1 from vg where c = k and d = w) order by 1;`,
		`select k from vh where k in (select c from vg where d = 4) order by 1;`,
		`select k from vh where k not in (select c from vg where c is not null and d = 4) order by 1;`,
		`select k, (select max(a) from vg where c < k and d <> w) from vh where k < 9 order by 1;`,
		`select count(*) from vg o where c > (select avg(i.c) from vg i where i.d = o.d);`,
		`select s.c, s.m from (select c, max(a) as m from vg where d = 3 group by c) s where s.c < 50 order by 1;`,
		`select count(*) from (select a, c, d from vg where d < 5) s join vh on s.c = k;`,
		`select * from vv where d = 0 order by 1;`,
		`select count(*) from vh left join vv on vv.c = k where vv.d = 0;`,
		`select count(*), sum(c) from vp where c > 90 and c < 120;`,
		`select vp.a, vp.c from vp join vh on vp.c = k where w = 2 order by 1;`,
		`select vp2.c from vp2 where c = 6000;`,
		`with r as materialized (select * from vg where c < 30) select count(*) from r where d = 2;`,
		`prepare p(int) as select a from vg where c = $1; execute p(44);`,
		`begin; update vg set b = 5 where c = 20 returning a, b, d; update vg set b = c from vh where c = k and d = w; select count(*), sum(d) from vg; rollback;`,
		`begin; delete from vg using vh where c = k and d = 2 returning c, d; delete from vg where d = 0; select count(*) from vg; rollback;`,
		`begin; update vh set w = 9 from vh2 x join vg r(p, q) on x.b = r.p where r.c = k and r.d <> w returning k, r.p; rollback;`,
		`begin; delete from vh using vh2 x left join vg r(p, q) on x.c = r.c and r.d = 4 where r.d = w or r.c is null and x.c = k returning k, w, r.p; rollback;`,
		`select x.k, r.p, r.c from (vh x left join vg r(p, q) on x.k = r.c) left join vh2 y(m) on y.c = r.d where r.d is null and x.k < 20 order by 1;`,
		`begin; delete from vp where c = 112 returning a, c; rollback;`,
		`begin; merge into vg using vh on c = k when matched and d = 1 then delete when matched then update set b = 100; select count(*), sum(d) from vg; rollback;`,
		`begin; set local role virt_r; select c from vg where c = 20; rollback;`,
		`begin; set local role virt_r; select c from vg where a = 20; rollback;`,
		`explain (costs off) select a from vg where f <> 20;`,
		`explain (costs off) select a from vg where c = 20;`,
		`explain (costs off) select a from vg where d = 5;`,
		`explain (costs off) select * from vg join vh on c = k where d = 3;`,
		`explain (costs off) select * from vh left join vg on a = k where c = 3;`,
		`explain (costs off) select * from vh left join vg on a = k and d = 3;`,
		`explain (costs off) select * from vh left join vg on a = k and b = 3;`,
		`explain (costs off) select * from vh z left join vh on vh.k = z.k left join vg on a = vh.k and b = 3 where z.w = 1;`,
	} {
		if got, want := joinSemanticsAnswer(g, q), joinSemanticsAnswer(pg, q); got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}
