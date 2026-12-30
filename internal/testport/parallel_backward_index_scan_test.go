package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ParallelBackwardIndexScan: a Parallel Index Scan Backward (and
// Index Only Scan Backward) under Gather Merge runs, as btree's shared
// parallel position supports both directions in PostgreSQL
// (_bt_parallel_seize / _bt_parallel_release), and returns every row once in
// descending order (VACUUM sets the visibility map the index-only scan
// needs). M0150-0058 found it failing with "backward index scan
// with a ScalarArrayOp, skip or parallel probe is not supported".
func TestPort_ParallelBackwardIndexScan(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "parback")
	n.Start()

	n.SafePSQL("postgres", `CREATE TABLE tk (unique1 int, ten int);
INSERT INTO tk SELECT i, i % 10 FROM generate_series(1, 300000) i;
CREATE INDEX tk_u1 ON tk (unique1);
ANALYZE tk;
VACUUM tk;`)
	const force = "SET parallel_setup_cost = 0; SET parallel_tuple_cost = 0; SET min_parallel_table_scan_size = 0; SET min_parallel_index_scan_size = 0; SET max_parallel_workers_per_gather = 4; SET enable_seqscan = off; SET enable_bitmapscan = off; SET enable_sort = off; "
	for _, c := range []struct{ ios, node string }{{"off", "Parallel Index Scan Backward using tk_u1"}, {"on", "Parallel Index Only Scan Backward using tk_u1"}} {
		set := force + "SET enable_indexonlyscan = " + c.ios + "; "
		q := "SELECT unique1 FROM tk WHERE ten = 3 ORDER BY unique1 DESC"
		if c.ios == "on" {
			q = "SELECT unique1 FROM tk WHERE unique1 % 10 = 3 ORDER BY unique1 DESC"
		}
		plan := n.SafePSQL("postgres", set+"EXPLAIN (COSTS OFF) "+q)
		if !strings.Contains(plan, "Gather Merge") || !strings.Contains(plan, c.node) {
			t.Fatalf("plan:\n%s\nwant Gather Merge over %s", plan, c.node)
		}
		if got := n.SafePSQL("postgres", set+"SELECT count(*), sum(unique1), min(unique1), max(unique1) FROM ("+q+") s"); got != "30000|4499940000|3|299993" {
			t.Errorf("%s: aggregates %q, want 30000|4499940000|3|299993", c.node, got)
		}
		if got := n.SafePSQL("postgres", set+"SELECT string_agg(unique1::text, ',') FROM ("+q+" LIMIT 5) s"); got != "299993,299983,299973,299963,299953" {
			t.Errorf("%s: first rows %q", c.node, got)
		}
	}
}
