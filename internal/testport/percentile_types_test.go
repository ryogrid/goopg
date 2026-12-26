package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PercentileTypes: percentile_cont over an integer is double
// precision, not rounded to the type of the column, and the forms with an array
// of fractions return arrays. PostgreSQL gives the expected values.
func TestPort_PercentileTypes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		"select percentile_cont(0.33) within group (order by a) + 1, percentile_cont(0.33) within group (order by a) / 7 from q",
		"select percentile_cont(0.33) within group (order by n) / 7, percentile_cont(0.33) within group (order by f) / 7 from q",
		"select b, percentile_cont(0.33) within group (order by a), percentile_cont(array[0.3, 0.77]) within group (order by a) from q group by b order by b",
		"select percentile_disc(0.33) within group (order by a) / 2, percentile_disc(array[[0.3, 0.77], [0.1, 1]]) within group (order by a) from q",
		"select count(*) from (select percentile_cont(0.33) within group (order by a) p from q) x where p > 330.6 and p < 330.9",
		"select p, p[2], q[1] + 1 from c",
		"select percentile_cont(0.5) within group (order by i), pg_typeof(percentile_cont(0.5) within group (order by i)) from q",
		"select percentile_cont(array[0.33, 1]) within group (order by i), percentile_cont(0.77) within group (order by i * 1.5), percentile_cont(array[0.33, 0.5]) within group (order by a * interval '1 day 1 hour') from q",
		"select percentile_cont(0.5) within group (order by nullif(a % 4, 0)), percentile_disc(0.9) within group (order by nullif(a % 4, 0)) from q",
		"select percent_rank(5) within group (order by a), cume_dist(500) within group (order by a), cume_dist('00500') within group (order by t) from q",
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table q (a int, b int, n numeric, f float4, t text, i interval);
insert into q select g, g % 3, g, g, lpad(g::text, 5, '0'), g * interval '1 hour' from generate_series(1, 1000) g;
create table c as select percentile_cont(array[0.3, 0.77]) within group (order by a) p, percentile_disc(array[0.3, 0.77]) within group (order by a) q from q`)
			for _, q := range queries {
				results[kind.name] = append(results[kind.name], n.SafePSQL("postgres", q))
			}
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if len(pg) != len(queries) || len(g) != len(queries) {
		return
	}
	for i, q := range queries {
		if pg[i] != g[i] {
			t.Errorf("%s\nPostgreSQL: %s\ngoopg:      %s", q, pg[i], g[i])
		}
	}
}
