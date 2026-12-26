package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CrashAfterUpdateAndDrop: recovery replays the UPDATE of a table whose
// file is gone or empty by then (BLK_NOTFOUND in heap_xlog_update).
func TestPort_CrashAfterUpdateAndDrop(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "update_drop")
	n.Start()
	stmts := []string{"DROP TABLE t0", "TRUNCATE t1", "ALTER TABLE t2 ALTER b TYPE text", "ALTER TABLE t3 DROP a", "TRUNCATE t4"}
	n.SafePSQL("postgres", `CREATE TABLE t0 (a int, b int); INSERT INTO t0 VALUES (1, 1), (2, 2), (3, 3);
CREATE TABLE t1 AS TABLE t0; CREATE TABLE t2 AS TABLE t0; CREATE TABLE t3 AS TABLE t0;
CREATE TABLE t4 AS SELECT g AS a, repeat('x', 500) AS b FROM generate_series(1, 200) g`)
	// The records that follow a checkpoint find the files as the crash left them.
	n.Restart()
	for i, stmt := range stmts {
		set := "b = 9 WHERE a = 1"
		if i == 4 {
			set = "b = repeat('y', 600)" // moves rows to other and to new pages
		}
		n.SafePSQL("postgres", "UPDATE t"+string(rune('0'+i))+" SET "+set)
		n.SafePSQL("postgres", stmt)
	}
	n.SafePSQL("postgres", "INSERT INTO t1 VALUES (5, 5); INSERT INTO t4 VALUES (6, 'z')")
	n.Stop(tapnode.StopImmediate)
	n.Start()
	got := n.SafePSQL("postgres", "SELECT to_regclass('t0') IS NULL; TABLE t1; SELECT * FROM t2 ORDER BY a; SELECT * FROM t3 ORDER BY b; TABLE t4")
	if want := "t\n5|5\n1|9\n2|2\n3|3\n2\n3\n9\n6|z"; got != want {
		t.Errorf("after the crash:\n%s\nwant\n%s", got, want)
	}
}
