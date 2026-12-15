package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ComputedKeyOverBorrowedScan: a text value computed from a scanned
// column (substr, left, split_part, upper) and kept by a node above the scan —
// a hash aggregate's group key, a min/max state, a Sort's row under a merge
// join, a hash join's build row — keeps its own value across the table's
// pages. goopg's scan hands its reused row to such nodes (the scan borrow);
// the computed value shared the bytes of the scan's page arena without being
// marked arena-backed, so a later page overwrote it: GROUP BY substr(t, 2, 6)
// over 60 000 distinct keys returned 36 distinct keys, and a merge join on
// the same key returned 147 429 992 rows. The table spans many pages (a
// 200-byte pad). Serial and parallel plans; the PG 18.3 arm is the oracle.
// P0-E12.
func TestPort_ComputedKeyOverBorrowedScan(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []struct{ query, want string }{
		{"SELECT count(*), count(DISTINCT k), md5(string_agg(k || ':' || c, ',' ORDER BY k)) FROM (SELECT substr(t, 2, 6) k, count(*) c FROM gq GROUP BY 1) s", ""},
		{"SELECT count(*) FROM (SELECT substr(t, 2, 6) k FROM gq) a JOIN (SELECT substr(t, 2, 6) k FROM gq) b USING (k)", "60000"},
		{"SELECT count(*) FROM gq a JOIN gq b ON substr(a.t, 2, 6) = substr(b.t, 2, 6)", "60000"},
		{"SELECT count(DISTINCT m), md5(string_agg(m, ',' ORDER BY m)) FROM (SELECT max(substr(t, 2, 6)) m FROM gq GROUP BY id % 1000) s", ""},
		{"SELECT count(DISTINCT k) FROM (SELECT upper(substr(t, 2, 6)) k FROM gq GROUP BY 1) s", "60000"},
		{"SELECT count(DISTINCT k) FROM (SELECT split_part(t, '-', 1) k FROM gq GROUP BY 1) s", "60000"},
		{"SELECT count(DISTINCT k) FROM (SELECT left(t, 7) k FROM gq ORDER BY 1) s", "60000"},
	}
	settings := map[string]string{
		"serial":      "SET max_parallel_workers_per_gather = 0;",
		"serial-sort": "SET max_parallel_workers_per_gather = 0; SET enable_hashjoin = off; SET enable_hashagg = off;",
		"parallel":    "SET parallel_setup_cost = 0; SET parallel_tuple_cost = 0; SET min_parallel_table_scan_size = 0; SET max_parallel_workers_per_gather = 4;",
	}
	results := map[string]map[string]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `CREATE TABLE gq (id int, t text, pad text);
INSERT INTO gq SELECT x, 'v' || x || '-' || md5(x::text), repeat('z', 200) FROM generate_series(1, 60000) x;
ANALYZE gq`)
			got := map[string]string{}
			for name, set := range settings {
				for _, q := range queries {
					v := n.SafePSQL("postgres", set+"\n"+q.query)
					if q.want != "" && v != q.want {
						t.Errorf("[%s] %s = %q, want %q", name, q.query, v, q.want)
					}
					got[name+"|"+q.query] = v
				}
			}
			results[kind.name] = got
		})
	}
	pg, goopg := results["pg18"], results["goopg"]
	if pg == nil || goopg == nil {
		return
	}
	for k, v := range pg {
		if goopg[k] != v {
			t.Errorf("%s: goopg %q, PG 18.3 %q", k, goopg[k], v)
		}
	}
}
