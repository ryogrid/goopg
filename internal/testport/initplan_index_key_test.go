package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_InitPlanIndexKey: the output of an InitPlan is an index condition, as
// a scalar, a range bound or the array of = ANY. PostgreSQL gives the rows and
// the conditions that are expected.
func TestPort_InitPlanIndexKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const setup = `create table k (id int primary key, c2 int, b bigint, v varchar(10), p char(6), d date, n numeric, pad text);
insert into k select g, g % 1000, g, 'x' || g, 'c' || g % 500, '2020-01-01'::date + g, g / 2.0, repeat('p', 60) from generate_series(1, 20000) g;
create index on k (c2, id); create index on k (v); create index on k (p); create index on k (d); create index on k (n); create index on k (b);
create table o (a int, b int); insert into o select g, g * 3 from generate_series(1, 20) g; insert into o values (null, null);
analyze k; analyze o`
	// plan says that the conditions of the two plans have to be the same.
	queries := []struct {
		sql  string
		plan bool
	}{
		{"select id, v from k where id = (select 5)", true},
		{"select id, v from k where (select 5) = id", true},
		{"select id, v from k where id = ((select null::integer)::integer)", true},
		{"select id, v from k where id = (select a from o where a > 100)", true},
		{"select id, v from k where id = (select a from o where a = 7)", true},
		{"select id from k where id = (select max(a) from o)", false},
		{"select id from k where id between (select 3) and (select 6) order by id", true},
		{"select id from k where id > (select 19995) order by id", true},
		{"select id from k where id < (select 4) order by id desc", true},
		{"select id from k where id < (select null::int) order by id", true},
		{"select id from k where v = ((select 'x77')::varchar(10))", false},
		{"select id from k where p = (select 'c7'::char(6)) order by id limit 3", false},
		{"select id from k where p = (select 'c7'::char(9)) order by id limit 3", false},
		{"select id from k where p = (select 'c7  '::text) order by id limit 3", false},
		{"select id from k where p = (select 'c7'::text) order by id limit 3", false},
		{"select id from k where d = (select date '2020-01-05')", true},
		{"select id from k where d = (select timestamp '2020-01-05 00:00')", false},
		{"select id from k where n = (select 2.50)", true},
		{"select id from k where n = (select 3)", false},
		{"select id from k where b = (select 3::int8)", true},
		{"select id from k where b = (select 3::int4)", true},
		{"select id from k where id = (select 3::int8)", true},
		{"select id from k where id = (select 30000000000)", true},
		{"select id from k where id = (select 2.5)", false},
		{"select id from k where id < (select -30000000000)", true},
		{"select count(*) from k where id < (select 30000000000)", false},
		{"select id from k where id = (select 3::int8) or id = (select 30000000000)", false},
		{"select a, (select count(*) from k where b = o.a), (select count(*) from k where n = o.a), (select count(*) from k where p = o.a::text) from o order by a", false},
		{"select id from k where c2 = (select 3) and id > (select 18000) order by id", true},
		{"select count(*) from k where c2 = (select 3) or id = (select 4)", false},
		{"select id from k where id = any((select array[1, 2, 3, 2, null])::int[]) order by id", true},
		{"select id from k where id = any(array(select a from o)) order by id", true},
		{"select id from k where id = any(array(select a from o where a > 100))", true},
		{"select id from k where id = any((select null::int[])::int[])", true},
		{"select id from k where id = any(array(select 5::int8))", false},
		{"select id from k where v = any(array(select 'x' || a from o where a < 4)) order by id", false},
		{"select id from k where c2 = 5 and id = any(array(select b * 335 from o)) order by id", false},
		{"select id from k where id = any(array(select a from o)) and id > (select 15) order by id", false},
		{"select id from k where id < any(array(select a from o where a < 5)) order by id", false},
		{"select id from k where id = all(array(select 5)) order by id", false},
		{"select o.a, (select v from k where k.id = (select o.b)) from o order by a", false},
		{"select o.a, x.id from o, lateral (select id from k where k.id = (select o.b) and k.c2 = o.b) x order by a", false},
		{"select o.a, x.id from o left join k x on x.id = o.b and x.c2 = (select 9) order by a", false},
		{"select o.a from o where exists (select 1 from k where k.id = (select 9) and k.c2 = o.b)", false},
		{"with w as (select 12 as q) select id from k where id = (select q from w)", false},
		{"with w as materialized (select a from o where a in (3, 5)) select id from k where id = (select min(a) from w) or id = (select max(a) from w) order by id", false},
		{"select id from k where id = (select (random() * 0)::int + 8)", true},
		{"set max_parallel_workers_per_gather = 2; set parallel_setup_cost = 0; set parallel_tuple_cost = 0; set min_parallel_table_scan_size = 0; set min_parallel_index_scan_size = 0; select count(*), sum(c2) from k where id > (select 1000) and d < (select date '2070-01-01')", false},
		{"set enable_seqscan = off; set enable_indexscan = off; select count(*), sum(c2) from k where id > (select 19000) and d > (select date '2020-02-01')", false},
		{"prepare q(int) as select id, v from k where id = (select $1 + 1); execute q(3); execute q(5); set plan_cache_mode = force_generic_plan; execute q(7); execute q(null)", false},
		{"begin; declare c scroll cursor for select id from k where id > (select 19990) order by id; fetch 3 from c; fetch backward 2 from c; fetch backward all from c; fetch 2 from c; commit", false},
		{"update k set c2 = -1 where id = (select 11) returning id, c2", false},
		{"update k set c2 = -2 where id = any(array(select a from o where a > 18)) returning id, c2", false},
		{"delete from k where id = (select 12) returning id", false},
		{"select id, c2 from k where c2 < (select 0) order by id", false},
	}
	const several = "select id from k where id = (select a from o)"
	conditions := func(plan string) string {
		var out []string
		for _, l := range strings.Split(plan, "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "Index Cond:") || strings.HasPrefix(l, "Filter:") || strings.HasPrefix(l, "Recheck Cond:") {
				out = append(out, l)
			}
		}
		return strings.Join(out, "\n")
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			for _, q := range queries {
				got := n.SafePSQL("postgres", q.sql)
				if q.plan {
					got += "\n" + conditions(n.SafePSQL("postgres", "explain (costs off) "+q.sql))
				}
				results[kind.name] = append(results[kind.name], got)
			}
			if _, stderr, _ := n.PSQLExit("postgres", several); !strings.Contains(stderr, "more than one row returned by a subquery used as an expression") {
				t.Errorf("%s: %q", several, stderr)
			}
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if len(pg) != len(queries) || len(g) != len(queries) {
		return
	}
	for i, q := range queries {
		if pg[i] != g[i] {
			t.Errorf("%s\nPostgreSQL:\n%s\ngoopg:\n%s", q.sql, pg[i], g[i])
		}
	}
}
