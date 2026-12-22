package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RangeColumnsSurviveRestart: range, multirange and range-array
// columns keep their pg_type OIDs in pg_attribute (int4range 3904, tstzrange
// 3910, int4multirange 4451, daterange[] 3913, …), so the catalog reload
// rebuilds them as range columns: after a restart a new value is still
// canonicalised by range_in and the column still types as the range. goopg
// wrote atttypid 25 (text) for every range type and reloaded them as text.
// The PG 18.3 arm is the oracle; it restarts too. M0149-0099.
func TestPort_RangeColumnsSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	setup := `create table r (a int4range, b tstzrange, c numrange, d daterange, e int8range, f tsrange, g int4multirange, h daterange[]);
insert into r values ('[1,5)', '[2020-01-01,2020-02-01)', '(1.5,2.5]', '[2020-01-01,2020-01-10]', '[10,20]', '[2020-01-01 10:00,2020-01-02)', '{[1,3),[5,7)}', '{"[2020-01-01,2020-01-03]"}');`
	query := `set timezone = 'UTC';
select attname, atttypid, format_type(atttypid, atttypmod), attlen, attalign, attstorage, attcollation from pg_attribute where attrelid = 'r'::regclass and attnum > 0 order by attnum;
insert into r (a, d, e) values ('[3,4]', '(2020-01-01,2020-01-05)', '(7,9]');
select a, c, d, e, f, g, h from r order by a;
select a @> 3, pg_typeof(a), pg_typeof(g) from r order by a;`
	results := map[string]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			n.Restart()
			results[kind.name] = n.SafePSQL("postgres", query)
		})
	}
	if pg, g := results["pg18"], results["goopg"]; pg != "" && g != "" && pg != g {
		t.Errorf("after restart:\ngoopg:\n%s\nPG 18.3:\n%s", g, pg)
	}
}
