package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_OrderedSubqueryAggregateKeepsOrder: an order-sensitive aggregate
// (array_agg, string_agg) over a FROM subquery with ORDER BY reads the rows in
// that order, also when parallel plans are forced. PG gives such a subquery no
// partial paths, so it never splits the aggregate into per-worker partial
// aggregates; goopg did, and array_agg came back out of order. The PG 18.3 arm
// is the oracle for every value; the goopg arm must also not plan a Partial
// Aggregate over the ordered subquery. P0-E27.
func TestPort_OrderedSubqueryAggregateKeepsOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	parallel := "set max_parallel_workers_per_gather = 4; set parallel_setup_cost = 0; set parallel_tuple_cost = 0;" +
		" set min_parallel_table_scan_size = 0; set min_parallel_index_scan_size = 0;\n"
	queries := []string{
		"select md5(array_agg(ten)::text) from (select ten from tk where unique1 < 15000 order by unique1) ss",
		"select md5(string_agg(ten::text, ',')) from (select ten from tk order by unique1 desc) ss",
		"select md5(array_agg(a)::text) from (select a from tn order by b) s",
		"select md5(array_agg(a)::text), count(*) from (select a from tn order by b limit 7000) s",
		"select sum(a), count(*) from (select a from tn order by a limit 5000) s",
		"select count(*) from (select a from tn order by b) s join tk on s.a = tk.unique1",
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table tk (unique1 int, ten int);
insert into tk select g, g % 10 from generate_series(0, 9999) g;
create index on tk (unique1);
create table tn (a int, b int);
insert into tn select g, (g * 7919) % 20011 from generate_series(1, 20000) g;
analyze tk; analyze tn`)
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", parallel+q))
			}
			results[kind.name] = got
			if kind.name == "goopg" {
				plan := n.SafePSQL("postgres", parallel+"explain (costs off) "+queries[0])
				if strings.Contains(plan, "Partial Aggregate") {
					t.Errorf("aggregate over an ordered subquery was split:\n%s", plan)
				}
			}
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range queries {
		if g[i] != pg[i] {
			t.Errorf("%s: goopg %q, PG 18.3 %q", q, g[i], pg[i])
		}
	}
}
