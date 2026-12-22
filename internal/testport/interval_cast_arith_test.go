package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TimestampPlusIntervalCast: a timestamp, timestamptz, date or time
// plus or minus an interval written as a cast (`'1 s'::interval`,
// `cast(... as interval)`) or read from a subquery column. goopg's analyzer
// typed every cast except to date as `unknown`, so `ts + '1 s'::interval`
// failed its numeric-operand check ("operator + requires numeric operands")
// while `ts + interval '1 s'` worked. An interval paired with an operand no
// operator takes now raises PG's 42883 "operator does not exist". The PG 18.3
// arm is the oracle. M0149-0001h1a43.
func TestPort_TimestampPlusIntervalCast(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		`select ts + '1 s'::interval, ts - '1 s'::interval, '1 s'::interval + ts from t`,
		`select ts + cast('1 day' as interval), ts + '1.5 s'::interval, ts + interval '0.25 s' from t`,
		`select pg_typeof(ts + '1 s'::interval), pg_typeof(tz + '1 s'::interval), pg_typeof(d + '1 s'::interval) from t`,
		`select tz + '1 s'::interval, '1 s'::interval + tz, tz - '1 day'::interval from t`,
		`select d + '1 s'::interval, '1 h'::interval + d, tm + '1 s'::interval, '1 s'::interval + tm from t`,
		`select ts + x, x + ts from t, (select '1 s'::interval x) s`,
		`select ts - '1 day'::interval < ts, ts + '1 s'::interval = ts from t`,
		`select '1 day'::interval > '1 h'::interval, '1 day'::interval * 2, '1 day'::interval / 2, -'1 day'::interval`,
		`select timestamp '2020-01-01' + '1 s'::interval, max(ts + '1 s'::interval) from t`,
	}
	errQueries := []string{
		`select '1 day'::interval + 1`,
		`select interval '1 day' + 1`,
		`select interval '1 day' - ts from t`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table t (ts timestamp, tz timestamptz, d date, tm time);
insert into t values ('2020-01-01 00:00:00', '2020-01-01 00:00:00+00', '2020-01-01', '10:00');`)
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", "set timezone = 'UTC'; "+q))
			}
			for _, q := range errQueries {
				_, stderr, rc := n.PSQLExit("postgres", q)
				msg := ""
				if i := strings.Index(stderr, "ERROR:"); i >= 0 {
					msg = strings.SplitN(stderr[i:], "\n", 2)[0]
				}
				got = append(got, fmt.Sprintf("%s rc=%d", msg, rc))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range append(append([]string{}, queries...), errQueries...) {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
