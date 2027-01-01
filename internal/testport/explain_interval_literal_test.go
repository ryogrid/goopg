package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ExplainIntervalLiteral: EXPLAIN VERBOSE prints an interval
// constant as interval_out's text with its type ('00:00:01'::interval),
// written as interval '1 s' or as '2 s'::interval, and keeps a range
// qualifier ('1 year'::interval year). M0150-0070 found ''::interval and a
// dropped cast.
func TestPort_ExplainIntervalLiteral(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "explainiv")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE t (ts timestamp)")
	for _, c := range []struct{ q, want string }{
		{"EXPLAIN (VERBOSE, COSTS OFF) SELECT ts + interval '1 s', ts + '2 s'::interval FROM t",
			"Seq Scan on public.t\n  Output: (ts + '00:00:01'::interval), (ts + '00:00:02'::interval)"},
		{"EXPLAIN (VERBOSE, COSTS OFF) SELECT ts + interval '1 day 2 hours', ts - '3 mons'::interval, ts + interval '1' year FROM t",
			"Seq Scan on public.t\n  Output: (ts + '1 day 02:00:00'::interval), (ts - '3 mons'::interval), (ts + '1 year'::interval year)"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}
