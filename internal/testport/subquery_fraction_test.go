package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SubqueryTupleFraction: a subquery that is all of FROM is planned for the part of
// its rows that the query above reads (set_subquery_pathlist), and neither a grouping nor
// a DISTINCT over a disabled scan is preferred to an enabled one. The plans of PG 18.3 are
// the oracle.
func TestPort_SubqueryTupleFraction(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const noIndex = "set enable_indexscan = off; set enable_bitmapscan = off; set enable_indexonlyscan = off; "
	queries := []string{
		"explain (costs off) declare c cursor for select * from v where s > 5",
		"explain (costs off) select * from v where s > 5",
		"explain (costs off) select * from (select * from v) x where s > 5 limit 5",
		"explain (costs off) select * from v order by s limit 5",
		"explain (costs off) select count(s) from v limit 5",
		"explain (costs off) select * from v where exists (select from r where r.a = v.a) limit 5",
		"explain (costs off) select * from v, (values (1), (2)) w limit 5",
		"explain (costs off) declare c cursor for select a from r union all select a from v",
		noIndex + "explain (costs off) declare c cursor for select a, sum(v) from r group by a",
		noIndex + "explain (costs off) select * from v limit 5",
		noIndex + "explain (costs off) select distinct a from r limit 5",
		noIndex + "set enable_seqscan = off; explain (costs off) select a, sum(v) from r group by a",
		noIndex + "set enable_seqscan = off; explain (costs off) select * from v limit 5",
		"select relname, relpages from pg_class where relname in ('r', 'r_a') order by 1",
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table r (a int, b int, v int);
insert into r select i / 10, i % 10, i % 100 from generate_series(0, 99999) i;
create index r_a on r (a);
create view v as select a, sum(v) s from r group by a;
vacuum analyze r`)
			for _, q := range queries {
				results[kind.name] = append(results[kind.name], n.SafePSQL("postgres", "set max_parallel_workers_per_gather = 0; "+q))
			}
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if len(pg) != len(queries) || len(g) != len(queries) {
		return
	}
	for i, q := range queries {
		if g[i] != pg[i] {
			t.Errorf("%s: goopg\n%s\nPG 18.3\n%s", q, g[i], pg[i])
		}
	}
}
