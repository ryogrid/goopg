package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SingleRowValuesFolded pins M0150-0147: an expression over the
// columns of a FROM clause's only item, a one-row VALUES of literals, is
// folded as PostgreSQL folds it after pull_up_simple_values —
// `ts + interval '1 s'` is one timestamp, a constant qual goes away or
// becomes `One-Time Filter: false`. Expected plans are PostgreSQL 18.3's.
func TestPort_SingleRowValuesFolded(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "valuespullupfold")
	n.Start()

	for _, tc := range []struct{ sql, want string }{
		{"explain (verbose, costs off) select ts + interval '1 s' from (values (timestamp '2020-01-01')) v(ts)",
			"Result\n  Output: '2020-01-01 00:00:01'::timestamp without time zone"},
		{"explain (costs off) select * from (values (timestamp '2020-01-01')) v(ts) where ts > timestamp '2019-01-01' - interval '1 week'",
			"Result"},
		{"explain (verbose, costs off) select a + 1, b || 'x', a * 2 > 1 from (values (1, 'y')) v(a, b)",
			"Result\n  Output: 2, 'yx'::text, true"},
		{"explain (costs off) select * from (values (1)) v(a) where a > 5",
			"Result\n  One-Time Filter: false"},
		{"select ts + interval '1 s', a + 1 from (values (timestamp '2020-01-01', 41)) v(ts, a)",
			"2020-01-01 00:00:01|42"},
		{"select count(*) from (values (1)) v(a) where a > 5", "0"},
	} {
		got := strings.ReplaceAll(n.SafePSQL("postgres", tc.sql), "   ", "  ")
		if got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
}
