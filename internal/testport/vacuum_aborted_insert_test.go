package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_VacuumDropsRolledBackRows: VACUUM removes a rolled-back row instead
// of freezing it into a visible one, whatever scan looks for it, and the slot
// it frees can be reused without an index entry of another row leading there.
// The expected values are PG 18.3's. P0-E15.
func TestPort_VacuumDropsRolledBackRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	check := func(what, query, want string) {
		t.Helper()
		if got := n.SafePSQL("postgres", query); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	const only = "SET enable_seqscan = off; SET enable_indexscan = off; SET enable_indexonlyscan = off; SET enable_bitmapscan = off; "
	everyScan := func(what, table, id, rows, hits string) {
		t.Helper()
		check(what+", count", "SELECT count(*) FROM "+table, rows)
		for _, scan := range []string{"seqscan", "indexscan", "indexonlyscan", "bitmapscan"} {
			check(what+", "+scan, only+"SET enable_"+scan+" = on; SELECT count(id) FROM "+table+" WHERE id = "+id, hits)
		}
	}

	for _, vacuum := range []string{"VACUUM", "VACUUM (FREEZE)"} {
		n.SafePSQL("postgres", `DROP TABLE IF EXISTS a; CREATE TABLE a(id int); CREATE INDEX a_id ON a(id);
INSERT INTO a SELECT generate_series(1, 2000);
BEGIN; INSERT INTO a VALUES (99999); ROLLBACK;
BEGIN; SAVEPOINT s; INSERT INTO a VALUES (99999); ROLLBACK TO s; INSERT INTO a VALUES (2001); COMMIT;
BEGIN; SAVEPOINT s; INSERT INTO a VALUES (99999); RELEASE s; ROLLBACK`)
		n.SafePSQL("postgres", vacuum+" a")
		everyScan(vacuum, "a", "99999", "2001", "0")
		everyScan(vacuum, "a", "2001", "2001", "1")
		check(vacuum+", all-visible pages", "SELECT relallvisible = relpages FROM pg_class WHERE relname = 'a'", "t")
		n.Restart()
		everyScan(vacuum+" and a restart", "a", "99999", "2001", "0")
		n.SafePSQL("postgres", vacuum+" a")
		everyScan(vacuum+" again", "a", "99999", "2001", "0")
	}

	// A HOT update rolls back, VACUUM frees its version, another row takes the
	// slot, then the first row is deleted: its index entry must not find the
	// newcomer.
	n.SafePSQL("postgres", `CREATE TABLE h(id int, v int); CREATE INDEX h_id ON h(id); INSERT INTO h VALUES (1, 1);
BEGIN; UPDATE h SET v = 2 WHERE id = 1; ROLLBACK`)
	n.SafePSQL("postgres", "VACUUM h")
	n.SafePSQL("postgres", "INSERT INTO h VALUES (7, 7)")
	check("slot reused", "SELECT ctid FROM h WHERE id = 7", "(0,2)")
	n.SafePSQL("postgres", "DELETE FROM h WHERE id = 1")
	everyScan("after the delete", "h", "1", "1", "0")
	everyScan("after the delete", "h", "7", "1", "1")

	// A row another transaction is still inserting survives a VACUUM.
	bg := n.BackgroundPSQL("postgres", true)
	defer bg.Quit()
	bg.QuerySafe("BEGIN")
	bg.QuerySafe("INSERT INTO h VALUES (8, 8)")
	n.SafePSQL("postgres", "VACUUM h")
	n.SafePSQL("postgres", "VACUUM (FREEZE) h")
	everyScan("while inserting", "h", "8", "1", "0")
	bg.QuerySafe("COMMIT")
	everyScan("inserted", "h", "8", "2", "1")
	check("heap check", "CREATE EXTENSION IF NOT EXISTS amcheck; SELECT count(*) FROM verify_heapam('h')", "0")
}

// TestPort_SavepointRowsSurviveCrash: rows committed inside a savepoint are
// still there after a crash when the commit record's WAL is no longer
// replayed, and a rolled-back savepoint's row is not, before or after a
// VACUUM. P0-E15.
func TestPort_SavepointRowsSurviveCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE TABLE s(a int);
BEGIN; SAVEPOINT x; INSERT INTO s VALUES (1); RELEASE x; SAVEPOINT y; INSERT INTO s VALUES (2); ROLLBACK TO y; INSERT INTO s VALUES (3); COMMIT;
BEGIN; SAVEPOINT z; INSERT INTO s VALUES (4); RELEASE z; ROLLBACK`)
	for range 4 {
		n.SafePSQL("postgres", "SELECT pg_switch_wal()")
		n.SafePSQL("postgres", "CHECKPOINT")
	}
	n.Stop(tapnode.StopImmediate)
	n.Start()
	const rows = "SELECT string_agg(a::text, ',' ORDER BY a) FROM s"
	if got := n.SafePSQL("postgres", rows); got != "1,3" {
		t.Errorf("after the crash: %q, want 1,3", got)
	}
	n.SafePSQL("postgres", "VACUUM s")
	if got := n.SafePSQL("postgres", rows); got != "1,3" {
		t.Errorf("after VACUUM: %q, want 1,3", got)
	}
}
