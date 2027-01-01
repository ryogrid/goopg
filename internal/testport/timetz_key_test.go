package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// Two timetz are equal if the clock and the zone are (timetz_eq): 12:00+00 is another
// value than 12:00+01, and than 13:00+01, which is the same moment. Every operation that
// finds equal values by a hash has to see it so.
func TestPort_TimeTZIsAKeyWithItsZone(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const setup = `SET timezone = 'UTC';
CREATE TABLE z (i int, a timetz);
INSERT INTO z VALUES (1,'12:00+00'),(2,'12:00+01'),(3,'13:00+01'),(4,'12:00+00'),(5,'12:00:00+01:00:30'),(6,'12:00:30+01:00:30'),(7,'12:00+00:00:30'),(8,NULL),(9,'12:00+01');
CREATE TABLE b AS SELECT i, (time '00:00' + i % 4000 * interval '1 second')::text AS t, ('{+00,+01,+01:00:30,-05:30,+00:00:30}'::text[])[i % 5 + 1] AS zone FROM generate_series(1, 40000) i;`
	cases := []struct{ set, query, want string }{
		{"", "SELECT string_agg(g, ' ' ORDER BY g) FROM (SELECT min(i)::text||':'||count(*) FROM z GROUP BY a) q(g)", "1:2 2:2 3:1 5:1 6:1 7:1 8:1"},
		{"SET enable_hashagg = off", "SELECT string_agg(g, ' ' ORDER BY g) FROM (SELECT min(i)::text||':'||count(*) FROM z GROUP BY a) q(g)", "1:2 2:2 3:1 5:1 6:1 7:1 8:1"},
		{"", "SELECT string_agg(g, ' ' ORDER BY g) FROM (SELECT min(i)::text||':'||count(*) FROM z GROUP BY a, i % 2) q(g)", "1:1 2:1 3:1 4:1 5:1 6:1 7:1 8:1 9:1"},
		{"", "SELECT count(*) FROM (SELECT a, i % 2 FROM z GROUP BY ROLLUP (1, 2)) q", "17"},
		{"", "SELECT count(*) FROM (SELECT DISTINCT a FROM z) q", "7"},
		{"", "SELECT count(DISTINCT a), array_agg(DISTINCT a) FROM z", "6|{12:00:00+01:00:30,12:00:30+01:00:30,12:00:00+01,12:00:00+00:00:30,13:00:00+01,12:00:00+00,NULL}"},
		{"SET enable_nestloop = off; SET enable_mergejoin = off", "SELECT string_agg(x.i||'='||y.i, ' ' ORDER BY x.i, y.i) FROM z x JOIN z y ON x.a = y.a AND x.i < y.i", "1=4 2=9"},
		{"SET enable_nestloop = off; SET enable_hashjoin = off", "SELECT string_agg(x.i||'='||y.i, ' ' ORDER BY x.i, y.i) FROM z x JOIN z y ON x.a = y.a AND x.i < y.i", "1=4 2=9"},
		{"SET enable_mergejoin = off; SET enable_hashjoin = off", "SELECT string_agg(x.i||'='||y.i, ' ' ORDER BY x.i, y.i) FROM z x JOIN z y ON x.a = y.a AND x.i < y.i", "1=4 2=9"},
		{"", "SELECT count(*) FROM (SELECT a FROM z WHERE i < 4 UNION SELECT a FROM z) q", "7"},
		{"", "SELECT string_agg(a::text, ' ' ORDER BY a) FROM (SELECT a FROM z WHERE i < 4 INTERSECT SELECT a FROM z WHERE i > 3) q", "12:00:00+01 12:00:00+00"},
		{"", "SELECT string_agg(a::text, ' ' ORDER BY a) FROM (SELECT a FROM z WHERE i < 4 EXCEPT ALL SELECT a FROM z WHERE i > 3) q", "13:00:00+01"},
		{"", "SELECT string_agg(i::text, ' ' ORDER BY i) FROM z WHERE a IN (SELECT a FROM z WHERE i IN (1, 3))", "1 3 4"},
		{"", "SELECT string_agg(i::text, ' ' ORDER BY i) FROM z WHERE a NOT IN (SELECT a FROM z WHERE i IN (1, 3))", "2 5 6 7 9"},
		{"", "SELECT string_agg(i::text, ' ' ORDER BY i) FROM z WHERE a IN ('12:00+01', '12:00+00:00:30')", "2 7 9"},
		{"", "SELECT string_agg(CASE a WHEN '12:00+00' THEN 'u' WHEN '12:00+01' THEN 'v' ELSE '-' END, '' ORDER BY i) FROM z", "uv-u----v"},
		{"", "SELECT string_agg(n::text, ' ' ORDER BY i) FROM (SELECT i, count(*) OVER (PARTITION BY a) n FROM z) q", "2 2 1 2 1 1 1 1 2"},
		{"", "SELECT count(*) FROM (SELECT a FROM z WHERE i < 8 ORDER BY a FETCH FIRST 5 ROWS WITH TIES) q", "5"},
		{"", "WITH RECURSIVE r(a, n) AS (SELECT '12:00+00'::timetz, 1 UNION SELECT '12:00+01'::timetz, 1 FROM r) SELECT count(*) FROM r", "2"},
		{"", "SELECT '12:00:00+01'::timetz = '12:00:30+01:00:30', '12:00:00+01'::timetz > '12:00:30+01:00:30', '12:00+00'::timetz = '12:00+00:00:30'", "f|t|f"},
		{"SET work_mem = '64kB'; SET enable_sort = off", "SELECT count(*), sum(c) FROM (SELECT (t||zone)::timetz, count(*) c FROM b GROUP BY 1) q", "4000|40000"},
		{"SET work_mem = '64kB'; SET enable_nestloop = off; SET enable_mergejoin = off", "WITH v AS MATERIALIZED (SELECT i, (t||zone)::timetz a FROM b) SELECT count(*), sum(x.i) FROM v x JOIN v y ON x.a = y.a", "400000|8000200000"},
	}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			for _, c := range cases {
				if got := n.SafePSQL("postgres", "SET timezone = 'UTC';\n"+c.set+";\n"+c.query); got != c.want {
					t.Errorf("%s; %s = %q, want %q", c.set, c.query, got, c.want)
				}
			}
		})
	}
}
