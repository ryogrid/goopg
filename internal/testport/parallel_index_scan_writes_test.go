package testport

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ParallelIndexScanWrites reads a table by a parallel index scan while
// other sessions split the pages of the index, with rows that are rolled back or
// committed, and VACUUM deletes pages. A page that is split after one participant
// has read it must not be read by another one.
func TestPort_ParallelIndexScanWrites(t *testing.T) {
	for _, n := range hotNodes(t) {
		t.Run(n.Name(), func(t *testing.T) { parallelIndexScanWrites(t, n) })
	}
}

func parallelIndexScanWrites(t *testing.T, n *tapnode.Node) {
	const rows = 60000
	n.SafePSQL("postgres", `CREATE TABLE u (k int, v int); CREATE INDEX ON u (k);
		INSERT INTO u SELECT (g * 7919::bigint) % 200003, g FROM generate_series(1, 60000) g;
		CREATE TABLE t (k int, v int, pad text); CREATE INDEX ON t (k);
		INSERT INTO t SELECT k, 0, repeat('x', 200) FROM u`)
	n.SafePSQL("postgres", "VACUUM ANALYZE t, u")
	const settings = `SET enable_seqscan = off; SET enable_bitmapscan = off; SET enable_sort = off; SET enable_hashjoin = off; SET enable_nestloop = off;
		SET parallel_setup_cost = 0; SET parallel_tuple_cost = 0; SET min_parallel_index_scan_size = 0; SET min_parallel_table_scan_size = 0; SET max_parallel_workers_per_gather = 3; `
	const query = "SELECT t.k, u.v FROM u JOIN t ON u.k = t.k WHERE t.v = 0 ORDER BY t.k"
	if plan := n.SafePSQL("postgres", settings+"EXPLAIN (COSTS OFF) "+query); !strings.Contains(plan, "Parallel Index Scan using t_k_idx on t") {
		t.Fatalf("t is not read by a parallel index scan:\n%s", plan)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, sql := range [][]string{
		{"BEGIN; INSERT INTO t SELECT random() * 200003, 1, 'y' FROM generate_series(1, 20000); ROLLBACK"},
		{"INSERT INTO t SELECT 80000 + g % 1000, 2, 'z' FROM generate_series(1, 10000) g", "DELETE FROM t WHERE v = 2", "VACUUM t"},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if out, err := n.PSQL("postgres", sql[i%len(sql)]); err != nil {
					t.Errorf("%s: %v %s", sql[i%len(sql)], err, out)
					return
				}
			}
		}()
	}
	for range 25 {
		got := strings.Split(n.SafePSQL("postgres", settings+query), "\n")
		slices.Sort(got)
		if all, distinct := len(got), len(slices.Compact(got)); all != rows || distinct != rows {
			t.Errorf("%d rows, %d different ones, want %d", all, distinct, rows)
			break
		}
	}
	close(stop)
	wg.Wait()
}
