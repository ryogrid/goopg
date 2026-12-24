package testport

import (
	"regexp"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TargetCosts compares the estimated costs of select lists, windows,
// groupings and subqueries in FROM with PostgreSQL's: where a target is charged,
// and how much.
func TestPort_TargetCosts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	const setup = `create table pt(a int, b int, c numeric, t text, d float8);
insert into pt select i, i%50, i, 'x'||i, i from generate_series(1,10000) i;
create table pu(a int primary key, b int, t text);
insert into pu select i, i%10, 'y'||i from generate_series(1,1000) i;
create index pt_a on pt(a);
create table pp(a int, b int) partition by range(a);
create table pp1 partition of pp for values from (0) to (5000);
create table pp2 partition of pp for values from (5000) to (20000);
insert into pp select a,b from pt;
analyze pt;
analyze pu;
analyze pp;
create table ip1 (a int, b int, primary key (a, b));
create table ip1c () inherits (ip1);`
	pg.Start()
	pg.SafePSQL("postgres", setup)
	g.Start()
	g.SafePSQL("postgres", setup)
	width := regexp.MustCompile(` width=\d+`)
	for _, q := range []string{
		`select a+1 from pt`,
		`select a+1, b*2, c*2 from pt`,
		`select a+1 from pt where b = 3`,
		`select a+1 from pt where a < 100`,
		`select a+1 from pt order by a`,
		`select a+1 from pt order by a+1`,
		`select a+1 from pt order by b limit 5`,
		`select a+1 from pt limit 5`,
		`select b+1, count(*) from pt group by b`,
		`select b+1, count(*) from pt group by b+1`,
		`select count(*)+1 from pt`,
		`select sum(a+1) from pt`,
		`select sum(a)*2, avg(d)+1 from pt`,
		`select b, sum(a)*2 from pt group by b`,
		`select b, sum(a)*2 from pt group by b order by b`,
		`select b, sum(a)*2 from pt group by b order by 2`,
		`select b, sum(a) from pt group by b having sum(a) > 10`,
		`select b, sum(a*c) from pt group by b`,
		`select sum(a*c) from pt`,
		`select distinct a+1 from pt`,
		`select distinct b+1 from pt`,
		`select distinct b from pt`,
		`select distinct b from pt order by b`,
		`select a, row_number() over (order by a) from pt`,
		`select a, row_number() over (order by b) from pt`,
		`select a, sum(a) over (partition by b)+1 from pt`,
		`select a, sum(a+1) over (partition by b order by a) from pt`,
		`select pt.a+pu.b from pt join pu on pt.b = pu.a`,
		`select pt.a+pu.b from pt, pu where pt.a = pu.a order by 1`,
		`select pt.a+pu.b from pt left join pu on pt.a = pu.a`,
		`select a+1 from pt union all select a from pu`,
		`select a from pt union all select a from pu`,
		`select a+1 from pt union select a+2 from pu`,
		`select a from pt union select a from pu`,
		`select a from pt intersect select a from pu`,
		`select b+1 from pp`,
		`select b from pp`,
		`select b+1 from pp order by a`,
		`select b, count(*) from pp group by b`,
		`select x+1 from (select a+1 as x from pt offset 0) s`,
		`select x+1 from (select a+1 as x from pt) s where x > 5`,
		`select x+1 from (select a+1 as x from pt limit 100) s`,
		`select x, count(*) from (select a+1 as x from pt) s group by x`,
		`select (select max(b) from pu) + a from pt`,
		`select (select max(b) from pu where pu.a = pt.a) from pt`,
		`select case when a > 5 then b else a+1 end from pt`,
		`select a::text from pt`,
		`select a::numeric, a::float8 from pt`,
		`select t || 'x' from pt`,
		`select upper(t), length(t) from pt`,
		`select abs(a), abs(a) from pt`,
		`select g+1 from generate_series(1,1000) g`,
		`select g from generate_series(1,1000) g`,
		`select 1+1`,
		`select a+1 from pt for update`,
		`select a in (1,2,3) from pt`,
		`with w as materialized (select a+1 as x from pt) select x+1 from w`,
		`select generate_series(1,3)+a from pu`,
		`select a+1 from pu where a = 5`,
		`select a from pu where a = 5`,
		`select array_agg(a+1 order by b) from pt`,
		`select b, count(distinct a) from pt group by b`,
		`select b, a+1 from pt group by b, a+1`,
		`insert into pu select a+100000, b from pt`,
		`update pt set b = a+1`,
		`delete from pt where a+1 = 5`,
		`select max(a) from pt`,
		`select coalesce(a, 1), nullif(a, 1) from pt`,
		`select a is null, a = 1 and b = 2 from pt`,
		`select row(a, b) from pt`,
		`select array[a, b] from pt`,
		`select b, sum(a)+1 from pt group by grouping sets ((b),())`,
		`select rank() over (partition by b order by a), sum(c) over (partition by b order by a rows between unbounded preceding and unbounded following) from pt`,
		`select sum(a) over () from pt limit 3`,
		`select sum(a) over (order by b range between current row and 3 following) from pt`,
		`select sum(a) over (partition by b order by a rows between current row and 3 following) from pt`,
		`select sum(a) over (partition by b), sum(a) over (partition by a) from pt`,
		`select sum(a) over (partition by b order by a), sum(b+1) over (partition by b order by a) from pt`,
		// The target over an Append of inheritance is left out: PostgreSQL shows a Result.
		`select a from ip1 where a+b = 3`,
		`select a from ip1`,
		`select a, b from ip1 group by a, b`,
	} {
		q = `set max_parallel_workers_per_gather = 0; set jit = off; explain ` + q
		got, want := width.ReplaceAllString(joinSemanticsAnswer(g, q), ""), width.ReplaceAllString(joinSemanticsAnswer(pg, q), "")
		if got != want {
			t.Errorf("%s\ngoopg:\n%s\nPG 18.3:\n%s", q, got, want)
		}
	}
}
