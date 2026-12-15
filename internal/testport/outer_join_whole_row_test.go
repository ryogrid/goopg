package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_OuterJoinWholeRowIsNull: a whole-row reference to the NULL-extended
// side of an outer join is NULL — PG's whole-row Var is nulled by the join —
// not a composite of NULL fields, while a real row whose fields are all NULL
// stays "(,)". goopg printed "(,)" for both, so `wb is distinct from null` was
// true and count(wb) counted unmatched rows; a whole-row reference to a FROM
// subquery also lost the columns the query did not name. Every join method,
// LEFT / RIGHT / FULL and LATERAL; the PG 18.3 arm is the oracle. P0-E28.
func TestPort_OuterJoinWholeRowIsNull(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		"select string_agg(wa.a || ':' || coalesce(wb::text, '<null>') || ':' || (wb is distinct from null)::text, ' ' order by wa.a) from wa left join wb on wa.a = wb.a",
		"select string_agg(coalesce(wb::text, '<null>'), ' ' order by wa.a) from wb right join wa on wb.a = wa.a",
		"select count(wb), count(wa), count(*) from wa full join wb on wa.a = wb.a",
		"select string_agg(wa.a || ':' || coalesce(s::text, '<null>'), ' ' order by wa.a) from wa left join (select a, b from wb) s on wa.a = s.a",
		"select string_agg(wa.a || ':' || coalesce(l::text, '<null>'), ' ' order by wa.a) from wa left join lateral (select * from wb where wb.a = wa.a) l on true",
		// The real all-NULL row of wb matches and stays a composite.
		"select string_agg(wa.a || ':' || coalesce(wb::text, '<null>'), ' ' order by wa.a, wb.b nulls first) from wa left join wb on wb.a is null or wb.a = wa.a",
	}
	settings := []string{
		"",
		"set enable_hashjoin = off; set enable_mergejoin = off;",
		"set enable_nestloop = off; set enable_mergejoin = off;",
		"set enable_nestloop = off; set enable_hashjoin = off;",
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table wa (a int, b text); create table wb (a int, b text);
insert into wa values (1, 'x'), (2, 'y'); insert into wb values (1, 'z'), (null, null);`)
			var got []string
			for _, set := range settings {
				for _, q := range queries {
					got = append(got, n.SafePSQL("postgres", set+"\n"+q))
				}
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i := range pg {
		if g[i] != pg[i] {
			t.Errorf("[%s] %s: goopg %q, PG 18.3 %q", settings[i/len(queries)], queries[i%len(queries)], g[i], pg[i])
		}
	}
}
