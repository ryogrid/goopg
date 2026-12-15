package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RollbackToRemovesCreatedTable: a table created inside a savepoint
// that is rolled back is gone at once — reading it in the same transaction is
// 42P01 — and stays gone after COMMIT and a restart, while the rest of the
// transaction commits; the same name can be created again after the rollback.
// Filed 2026-10-14 ("A CREATE TABLE inside a rolled-back savepoint survives");
// fixed by M0149-0001h1a25's savepoint-aware DDL undo. The PG 18.3 arm is the
// oracle.
func TestPort_RollbackToRemovesCreatedTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	state := "select string_agg(relname, ',' order by relname) from pg_class where relname like 'sp%';" +
		" select count(*) from sp3; select string_agg(attname, ',' order by attnum) from pg_attribute where attrelid = 'sp7'::regclass and attnum > 0"
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			_, stderr, _ := n.PSQLExit("postgres", "BEGIN; SAVEPOINT s; CREATE TABLE sp (a int); INSERT INTO sp VALUES (1); ROLLBACK TO s; SELECT count(*) FROM sp;")
			if !strings.Contains(stderr, `relation "sp" does not exist`) {
				t.Errorf("reading the table after ROLLBACK TO: %q, want 42P01", stderr)
			}
			n.SafePSQL("postgres", `BEGIN; CREATE TABLE sp3 (a int); SAVEPOINT s; CREATE TABLE sp4 (a int); INSERT INTO sp3 VALUES (1); ROLLBACK TO s; INSERT INTO sp3 VALUES (2); COMMIT;
BEGIN; SAVEPOINT a; SAVEPOINT b; CREATE TABLE sp5 (a int); RELEASE b; ROLLBACK TO a; COMMIT;
BEGIN; SAVEPOINT a; CREATE TABLE sp6 (a int); RELEASE a; COMMIT;
BEGIN; SAVEPOINT a; CREATE TABLE sp7 (a int); CREATE INDEX sp7i ON sp7 (a); CREATE VIEW sp7v AS SELECT * FROM sp7; ROLLBACK TO a; CREATE TABLE sp7 (b text); COMMIT;`)
			before := n.SafePSQL("postgres", state)
			n.Restart()
			after := n.SafePSQL("postgres", state)
			if after != before {
				t.Errorf("after a restart: %q, before: %q", after, before)
			}
			results[kind.name] = []string{before, after}
		})
	}
	if pg, g := results["pg18"], results["goopg"]; pg != nil && g != nil && (g[0] != pg[0] || g[1] != pg[1]) {
		t.Errorf("goopg %q, PG 18.3 %q", g, pg)
	}
}
