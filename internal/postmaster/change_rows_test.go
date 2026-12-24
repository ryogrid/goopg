package postmaster

import (
	"fmt"
	"strings"
	"testing"
)

// TestChangeRows: UPDATE and DELETE of local tables change the rows that their plan
// returns. testdata/change_rows.txt is what PostgreSQL answers; see
// TestPostgresFdwScan for how to record it.
func TestChangeRows(t *testing.T) {
	runFdwLoopback(t, "testdata/change_rows")
}

// TestChangesShareTheirPlan: sessions that change the same rows at the same time use
// one cached plan, also to compute a row again that another session has changed.
func TestChangesShareTheirPlan(t *testing.T) {
	addr := startFdwCluster(t)
	l := connectLocal(t, addr)
	l.must("CREATE TABLE t (id int PRIMARY KEY, n int)", "INSERT INTO t SELECT i, 0 FROM generate_series(1, 3) i",
		"CREATE TABLE gone (id int)")
	const sessions, rounds = 4, 100
	errs := make(chan error, sessions)
	for range sessions {
		s := connectLocal(t, addr)
		go func() {
			for i := range rounds {
				for _, sql := range []string{
					"UPDATE t SET n = n + 1 WHERE id = 2",
					"UPDATE t SET n = t.n + 1 FROM (VALUES (3)) v(id) WHERE t.id = v.id",
					"DELETE FROM gone WHERE id = 1",
				} {
					if out := s.run(sql); strings.Contains(out, "ERROR") {
						errs <- fmt.Errorf("round %d: %s: %s", i, sql, out)
						return
					}
				}
			}
			errs <- nil
		}()
	}
	for range sessions {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	l.want("SELECT string_agg(n::text, ' ' ORDER BY id) FROM t", fmt.Sprintf("= 0 %d %d", sessions*rounds, sessions*rounds))
}
