package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PredicateColumnsAreBoolean: a SELECT-list predicate is advertised
// as boolean in the RowDescription and keeps that type through a derived
// table, UNION and CREATE TABLE AS — EXISTS, IN / ANY / ALL, IS [NOT] NULL,
// IS TRUE / UNKNOWN, IS [NOT] DISTINCT FROM, ILIKE, regex matches, array /
// range / jsonb / geometric containment and IS NORMALIZED (described only:
// the test clusters are not UTF8). PG types each node
// boolean (nodeFuncs.c exprType); goopg's planner had no type for these nodes
// and operators, so they went out as text and a CREATE TABLE AS column was
// text. tsquery && tsquery stays tsquery. The PG 18.3 arm is the oracle.
func TestPort_PredicateColumnsAreBoolean(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	setup := `create table t (a int, b text, c bool, d int[], e jsonb, g point, h int4range);
insert into t values (1, 'x', true, '{1,2}', '{"k":1}', '(0.5,0.5)', '[1,5)'), (null, null, null, null, null, null, null)`
	queries := []string{
		`SELECT EXISTS (SELECT 1) c1, 1 IN (SELECT 1) c2, 1 IN (1,2) c3, 1 = ANY (ARRAY[1]) c4, 1 < ALL (SELECT 2) c5, NULL IS NULL c6, 'a' ~ 'a' c7, true IS TRUE c8, 1 IS DISTINCT FROM 2 c9`,
		`SELECT a IS NOT NULL c1, c IS NOT TRUE c2, c IS UNKNOWN c3, b ~* 'x' c4, b !~ 'x' c5, b !~* 'x' c6, b SIMILAR TO 'x' c7, b ILIKE 'x' c8, b NOT ILIKE 'x' c9, a NOT IN (1,2) c10, a IS NOT DISTINCT FROM 2 c11 FROM t`,
		`SELECT d @> ARRAY[1] c1, d && ARRAY[1] c2, d <@ ARRAY[1,2,3] c3, e @> '{}' c4, h @> 3 c5, h && int4range(2, 3) c6, h &< int4range(0, 9) c7, h -|- int4range(5, 6) c8, g <@ box '((0,0),(1,1))' c9, (a, b) IS NULL c10 FROM t`,
		`SELECT 1 IN (SELECT 1) UNION ALL SELECT false`,
		`SELECT x FROM (SELECT 1 IN (1, 2) AS x) s`,
		`SELECT 'a'::tsquery && 'b'::tsquery q`,
		`SELECT b IS NORMALIZED n FROM t`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", q+` \gdesc`))
			}
			for _, q := range queries[:5] {
				got = append(got, n.SafePSQL("postgres", q))
			}
			n.SafePSQL("postgres", `create table ctas as SELECT a IN (1, 2) i, EXISTS (SELECT 1) e, b ~ 'x' r, a IS NULL n FROM t`)
			got = append(got, n.SafePSQL("postgres", `select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'ctas'::regclass and attnum > 0 order by attnum`))
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i := range pg {
		if g[i] != pg[i] {
			t.Errorf("step %d:\ngoopg:\n%s\nPG 18.3:\n%s", i, g[i], pg[i])
		}
	}
}
