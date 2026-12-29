package testport

import (
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// A standby finds the files of a database through pg_database.dattablespace:
// the update by ALTER DATABASE SET TABLESPACE has to reach it before the old
// directory goes. So does datconnlimit, also at a crash of the primary.
func TestStandbyDatabaseTablespace(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	run := func(t *testing.T, primary *tapnode.Node, fromBackup func(string, *tapnode.Node, string) *tapnode.Node) {
		primary.AppendConf("wal_level = replica")
		primary.AppendConf("max_wal_senders = 10")
		primary.AppendConf("allow_in_place_tablespaces = true")
		primary.AppendConf("full_page_writes = off")
		primary.AppendConf("autovacuum = off")
		primary.Start()
		standby := fromBackup("standby", primary, primary.Backup("b"))
		standby.Start()

		primary.SafePSQL("postgres", "CREATE TABLESPACE ts LOCATION ''")
		primary.SafePSQL("postgres", "CREATE DATABASE moved")
		primary.SafePSQL("moved", "CREATE TABLE t AS SELECT 7 AS a")
		check := func(step, spc, a, limit string) {
			t.Helper()
			waitForReplayOf(t, primary, standby)
			for _, n := range []*tapnode.Node{primary, standby} {
				got, stderr, rc := n.PSQLExit("moved", "SELECT a FROM t")
				// movedb logs the drop of the old directory after its commit, and
				// the replay of the drop ends the sessions of the database, with
				// a PostgreSQL primary too.
				for i := 0; i < 20 && n == standby && strings.Contains(stderr, "conflict with recovery"); i++ {
					time.Sleep(50 * time.Millisecond)
					got, stderr, rc = n.PSQLExit("moved", "SELECT a FROM t")
				}
				if rc != 0 {
					t.Fatalf("%s: %s: %s", step, n.Name(), stderr)
				}
				if got != a {
					t.Errorf("%s: %s reads %q, want %q", step, n.Name(), got, a)
				}
				q := "SELECT spcname, datconnlimit FROM pg_database d JOIN pg_tablespace s ON s.oid = dattablespace WHERE datname = 'moved'"
				if got := n.SafePSQL("postgres", q); got != spc+"|"+limit {
					t.Errorf("%s: %s has %q, want %q", step, n.Name(), got, spc+"|"+limit)
				}
			}
		}
		primary.SafePSQL("postgres", "ALTER DATABASE moved SET TABLESPACE ts")
		check("moved", "ts", "7", "-1")
		primary.SafePSQL("moved", "UPDATE t SET a = 8")
		primary.SafePSQL("postgres", "UPDATE pg_database SET datconnlimit = 5 WHERE datname = 'moved'")
		check("changed", "ts", "8", "5")
		primary.SafePSQL("postgres", "ALTER DATABASE moved SET TABLESPACE pg_default")
		check("moved back", "pg_default", "8", "5")
		primary.SafePSQL("postgres", "UPDATE pg_database SET datconnlimit = 6 WHERE datname = 'moved'")
		primary.Stop("immediate")
		primary.Start()
		check("after a crash", "pg_default", "8", "6")
	}
	t.Run("goopg standby", func(t *testing.T) {
		run(t, tapnode.NewGoopg(t, repo, "primary"), func(name string, root *tapnode.Node, b string) *tapnode.Node {
			return tapnode.InitFromBackupGoopg(t, repo, name, root, b, true)
		})
	})
	t.Run("PostgreSQL standby", func(t *testing.T) {
		run(t, tapnode.NewGoopg(t, repo, "primary"), func(name string, root *tapnode.Node, b string) *tapnode.Node {
			return tapnode.InitFromBackupPGModules(t, repo, name, root, b, true)
		})
	})
}
