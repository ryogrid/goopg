package testport

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_ChangeWithOpenScanOfLargeTable changes a row that a subquery of the same
// statement finds in the same table. The table is larger than a quarter of
// shared_buffers and fits into them. The scan that LIMIT leaves in the middle of a
// page kept the lock of the page, and the UPDATE waited for it for ever; neither
// statement_timeout nor a shutdown ended that.
func TestPort_ChangeWithOpenScanOfLargeTable(t *testing.T) {
	c := newCluster(t, "largescanchange")
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendPostgresqlConf("shared_buffers = 8MB"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	run := func(sql string) [][]string {
		t.Helper()
		type result struct {
			rows [][]string
			err  error
		}
		done := make(chan result, 1)
		go func() {
			rows, err := c.Query(context.Background(), sql)
			done <- result{rows, err}
		}()
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("%s: %v", sql, r.err)
			}
			return r.rows
		case <-time.After(60 * time.Second):
			t.Fatalf("does not end: %s", sql)
			return nil
		}
	}
	run("CREATE TABLE big (id int, v int, f text)")
	run("INSERT INTO big SELECT g, 0, repeat('x', 500) FROM generate_series(1, 6000) g")
	if r := run("SELECT pg_relation_size('big') > 2.5 * 1024 * 1024, count(*) FROM big"); r[0][0] != "true" || r[0][1] != "6000" {
		t.Fatalf("the table is not large: %v", r)
	}
	run("UPDATE big SET v = v + 1 WHERE ctid = (SELECT ctid FROM big b WHERE b.id = 3 LIMIT 1)")
	run(`DO $$ DECLARE r record; BEGIN
		FOR r IN SELECT id FROM big WHERE id <= 5 LOOP
			UPDATE big SET v = v + 1 WHERE ctid = (SELECT ctid FROM big b WHERE b.id = r.id LIMIT 1);
		END LOOP; END $$`)
	if r := run("SELECT sum(v), count(*) FROM big"); r[0][0] != "6" || r[0][1] != "6000" {
		t.Errorf("sum and count are %v, want 6 and 6000", r)
	}
}
