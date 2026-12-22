package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RenamedDatabaseSurvivesRestart: ALTER DATABASE ... RENAME TO stays
// renamed after restarts, the database and its tables are reached by the new
// name, the old name is free again, and a PG 18.3 standby sees the new name.
// M0149-0128.
func TestPort_RenamedDatabaseSurvivesRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	primary.SafePSQL("postgres", "CREATE DATABASE app; CREATE DATABASE other")
	primary.SafePSQL("app", "CREATE TABLE t (a int); INSERT INTO t VALUES (7)")
	standby := tapnode.InitFromBackupPG(t, repo, "pg_standby", primary, primary.Backup("bkp"), true)
	standby.Start()

	primary.SafePSQL("postgres", "ALTER DATABASE app RENAME TO app2")
	const dbs = "SELECT string_agg(datname, ',' ORDER BY datname) FROM pg_database WHERE datname NOT LIKE 'template%'"
	const want = "app2,other,postgres"
	check := func(what string) {
		t.Helper()
		if got := primary.SafePSQL("postgres", dbs); got != want {
			t.Errorf("%s: databases %s, want %s", what, got, want)
		}
		if got := primary.SafePSQL("app2", "SELECT a FROM t"); got != "7" {
			t.Errorf("%s: table in app2: %q", what, got)
		}
		if _, err := primary.PSQL("app", "SELECT 1"); err == nil {
			t.Errorf("%s: the old name still connects", what)
		}
	}
	check("before a restart")
	lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	if !primary.PollQueryUntil("postgres", "SELECT count(*) = 1 FROM pg_stat_replication WHERE '"+lsn+"'::pg_lsn <= replay_lsn", "t") {
		t.Fatalf("the standby did not replay %s", lsn)
	}
	if got := standby.SafePSQL("postgres", dbs); got != want {
		t.Errorf("PG 18.3 standby: databases %s, want %s", got, want)
	}
	for _, what := range []string{"first restart", "second restart"} {
		primary.Restart()
		check(what)
	}
	// A rename after a restart finds the row it replaces; the old name can be
	// used again.
	primary.SafePSQL("postgres", "ALTER DATABASE other RENAME TO app; CREATE DATABASE other")
	primary.Restart()
	if got := primary.SafePSQL("postgres", dbs); got != "app,app2,other,postgres" {
		t.Errorf("after more renames and a restart: %s", got)
	}
}
