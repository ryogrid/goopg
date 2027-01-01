package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_HashJoinUnmatchedRowsInFixedOrder: the build rows a Hash Full (or
// Right) Join emits unmatched come out in the same order every time the same
// query runs, as PG walks its hash buckets in a fixed order
// (ExecScanHashTableForUnmatched). M0150-0065 found them in Go map order,
// which changes from run to run.
func TestPort_HashJoinUnmatchedRowsInFixedOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "hjorder")
	n.Start()

	n.SafePSQL("postgres", `CREATE TABLE big (k int); INSERT INTO big SELECT i % 50 FROM generate_series(1, 5000) i;
CREATE TABLE small (k int, v int); INSERT INTO small SELECT i, i FROM generate_series(1, 200) i;
ANALYZE big; ANALYZE small;`)
	const set = "SET enable_mergejoin = off; SET enable_nestloop = off; "
	const q = "SELECT s.k, b.k FROM big b FULL JOIN small s ON b.k = s.k WHERE b.k IS NULL OR s.k IS NULL"
	if plan := n.SafePSQL("postgres", set+"EXPLAIN (COSTS OFF) "+q); !strings.Contains(plan, "Hash Full Join") {
		t.Fatalf("plan:\n%s", plan)
	}
	if got := n.SafePSQL("postgres", set+"SELECT count(*) FROM ("+q+") x"); got != "251" {
		t.Fatalf("unmatched rows: %s, want 251", got)
	}
	first := n.SafePSQL("postgres", set+q)
	for i := 0; i < 9; i++ {
		if got := n.SafePSQL("postgres", set+q); got != first {
			t.Fatalf("run %d returned the unmatched rows in another order", i+2)
		}
	}
}
