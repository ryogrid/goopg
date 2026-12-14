package testport

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TableSyncWithConcurrentWrites: rows committed on the publisher
// while a goopg subscriber copies their table arrive exactly once. The
// commits are asynchronous, so a row can be visible to the copy before its
// commit record is written; and the second table is added while the apply
// worker runs. Afterwards no table sync slot is left. M0149-0069a2.
func TestPort_TableSyncWithConcurrentWrites(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		pub  *tapnode.Node
	}{{"pg18-publisher", tapnode.NewPG(t, repo, "pg")}, {"goopg-publisher", tapnode.NewGoopg(t, repo, "goopg")}} {
		t.Run(tc.name, func(t *testing.T) {
			pub, sub := tc.pub, tapnode.NewGoopg(t, repo, "sub")
			pub.AppendConf("wal_level = logical")
			pub.AppendConf("synchronous_commit = off")
			pub.Start()
			sub.Start()
			pub.SafePSQL("postgres", `CREATE TABLE t1 (a int PRIMARY KEY, b text); CREATE TABLE t2 (a int PRIMARY KEY, b text);
INSERT INTO t1 SELECT g, repeat('x', 200) FROM generate_series(1, 100000) g;
INSERT INTO t2 SELECT g, repeat('x', 200) FROM generate_series(1, 100000) g;
CREATE PUBLICATION p FOR TABLE t1`)
			sub.SafePSQL("postgres", "CREATE TABLE t1 (a int PRIMARY KEY, b text); CREATE TABLE t2 (a int PRIMARY KEY, b text)")

			var stop atomic.Bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				for i := 200000; !stop.Load(); i += 20 {
					sql := ""
					for j := range 20 {
						sql += fmt.Sprintf("BEGIN; INSERT INTO t1 VALUES (%d); INSERT INTO t2 VALUES (%d); COMMIT;\n", i+j, i+j)
					}
					if _, err := pub.PSQL("postgres", sql); err != nil {
						return
					}
				}
			}()
			sub.SafePSQL("postgres", fmt.Sprintf("CREATE SUBSCRIPTION s CONNECTION '%s' PUBLICATION p", pub.ConnStr()+" dbname=postgres"))
			pub.SafePSQL("postgres", "ALTER PUBLICATION p ADD TABLE t2")
			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION s REFRESH PUBLICATION")
			stop.Store(true)
			<-done

			want := pub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM t1), (SELECT count(*) FROM t2)")
			if !sub.PollQueryUntil("postgres", "SELECT (SELECT count(*) FROM t1) || '|' || (SELECT count(*) FROM t2)", want) {
				t.Errorf("subscriber has %s rows, publisher %s", sub.SafePSQL("postgres", "SELECT (SELECT count(*) FROM t1), (SELECT count(*) FROM t2)"), want)
			}
			if got := pub.SafePSQL("postgres", "SELECT slot_name FROM pg_replication_slots"); got != "s" {
				t.Errorf("slots on the publisher: %s, want only s", got)
			}
			sub.SafePSQL("postgres", "DROP SUBSCRIPTION s")
		})
	}
}
