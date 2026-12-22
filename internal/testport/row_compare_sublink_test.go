package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RowCompareSublink: a row constructor compared with a multi-column
// sub-SELECT — `(a, b) OP (SELECT x, y …)`, PG's ROWCOMPARE_SUBLINK — compares
// the sub-SELECT's one row column by column, for all six comparison
// operators, uncorrelated and correlated, in WHERE and in the target list;
// no row gives NULL, a second row is error 21000, and a column-count mismatch
// is "subquery has too many/few columns". EXPLAIN prints the test expression
// against `(SubPlan N).colI` / `(InitPlan N).colI`. goopg treated the
// sub-SELECT as a scalar subquery and failed with "scalar subquery returned 2
// columns, expected 1", and the ROW(...) spelling of a correlated one failed
// with "SubPlan parameter $0 read before assignment". The PG 18.3 arm is the
// oracle. P0-E16.
func TestPort_RowCompareSublink(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	setup := `create table mo (k int, pad int); create table mi (id int, v int);
insert into mo select g, g from generate_series(1, 5) g;
insert into mi select g, g * 100 from generate_series(1, 5) g;
create table tt (a text, b int); insert into tt values ('10', 1), ('9', 2)`
	steps := []string{
		`select k from mo where (k, pad * 100) = (select id, v from mi where mi.id = 1)`,
		`select k from mo where (k, pad * 100) = (select id, v from mi where mi.id = mo.k) order by k`,
		`select k from mo where row(k, pad * 100) = (select id, v from mi where mi.id = mo.k) order by k`,
		`select k from mo where (k, pad * 100) < (select id, v from mi where mi.id = 3) order by k`,
		`select k from mo where (k, pad * 100) >= (select id, v from mi where mi.id = 3) order by k`,
		`select k, (k, pad * 100) <> (select id, v from mi where mi.id = mo.k + 1) from mo order by k`,
		`select (1, 2) = (select 1, 2), (1, 2) = (select 1, 3), (1, null::int) = (select 2, 3), (1, null::int) = (select 1, 3), (1, 2) < (select 1, null::int), (1, 2) < (select 2, null::int)`,
		`select k from mo where (k, pad) = (select id, v / 100 from mi order by id + 0 desc limit 1)`,
		`select a from tt where (a, b) > (select '10'::text, 1) order by a`,
		`explain (costs off) select k from mo where (k, pad * 100) = (select id, v from mi where mi.id = 1)`,
		`explain (costs off) select k from mo where (k, pad * 100) <> (select id, v from mi where mi.id = mo.k)`,
		`explain (costs off) select k from mo where (k, pad * 100) > (select id, v from mi where mi.id = mo.k)`,
		`explain (costs off) select k from mo where row(k) = (select id from mi where mi.id = mo.k)`,
	}
	errSteps := []string{
		`select (k, pad) = (select id, v from mi where id > 1) from mo`,
		`select (1, 2, 3) = (select 1, 2)`,
		`select (1, 2) = (select 1, 2, 3)`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			var got []string
			for _, q := range steps {
				got = append(got, n.SafePSQL("postgres", q))
			}
			for _, q := range errSteps {
				_, stderr, exit := n.PSQLExit("postgres", q)
				if exit == 0 {
					t.Errorf("%s: succeeded, want an error", q)
				}
				got = append(got, stderr)
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	all := append(append([]string{}, steps...), errSteps...)
	for i, q := range all {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
