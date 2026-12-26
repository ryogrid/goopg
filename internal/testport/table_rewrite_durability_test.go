package testport

// ALTER COLUMN TYPE writes every row to a new place, so each index of the table
// has to be built again, and its catalog rows have to name the new type.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

func newRewriteCluster(t *testing.T, name string) *cluster.Cluster {
	t.Helper()
	c, err := cluster.New(name, cluster.Options{
		RepoRoot:     repoRoot(t),
		DataDir:      filepath.Join(t.TempDir(), "data"),
		StartupWait:  20 * time.Second,
		ShutdownWait: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustInitStart(t, c)
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
	return c
}

func mustSQL(t *testing.T, c *cluster.Cluster, sql string) {
	t.Helper()
	if err := runSQLSimple(t, c, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// restartAfter ends the server by a clean stop or by a kill and starts it.
func restartAfter(t *testing.T, c *cluster.Cluster, kill bool) {
	t.Helper()
	var err error
	if kill {
		err = c.Kill()
	} else {
		err = c.Stop(cluster.ShutdownFast)
	}
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
}

func TestPort_AlterColumnTypeRebuildsIndexes(t *testing.T) {
	c := newRewriteCluster(t, "alter-type-indexes")
	mustSQL(t, c, `CREATE TABLE at (k int PRIMARY KEY, v int, s text)`)
	mustSQL(t, c, `INSERT INTO at SELECT g, g % 100, 'x' || g FROM generate_series(1, 1000) g`)
	mustSQL(t, c, `CREATE INDEX at_v ON at (v)`)
	mustSQL(t, c, `CREATE INDEX at_l ON at (lower(s))`)
	mustSQL(t, c, `CREATE UNIQUE INDEX at_p ON at (s) WHERE v = 5`)
	// An empty table has nothing to rewrite, but its index rows change too.
	mustSQL(t, c, `CREATE TABLE ae (k int PRIMARY KEY)`)
	mustSQL(t, c, `ALTER TABLE ae ALTER k TYPE bigint`)
	mustSQL(t, c, `INSERT INTO ae SELECT generate_series(1, 1000)`)
	mustSQL(t, c, `ALTER TABLE at ALTER k TYPE bigint`)

	check := func(when string) {
		t.Helper()
		for _, q := range []struct{ sql, want string }{
			{`SELECT v FROM at WHERE k = 105`, "5"},
			{`SELECT count(*) FROM at WHERE v = 7`, "10"},
			{`SELECT k FROM at WHERE lower(s) = 'x77'`, "77"},
			{`SELECT k FROM at WHERE s = 'x105' AND v = 5`, "105"},
			{`SELECT k FROM ae WHERE k = 6`, "6"},
			{`SELECT count(*) FROM at`, "1000"},
		} {
			if got := queryScalar(t, c, q.sql); got != q.want {
				t.Errorf("%s: %s = %q, want %q", when, q.sql, got, q.want)
			}
		}
		for _, ins := range []string{`INSERT INTO at VALUES (105, 1, 'n')`, `INSERT INTO ae VALUES (6)`} {
			if err := runSQLSimple(t, c, ins); err == nil || !strings.Contains(err.Error(), "duplicate key") {
				t.Errorf("%s: %s: got %v, want a duplicate key error", when, ins, err)
			}
		}
	}
	mustSQL(t, c, `ALTER SYSTEM SET enable_seqscan = off`)
	mustSQL(t, c, `SELECT pg_reload_conf()`)
	check("after ALTER")
	restartAfter(t, c, true)
	check("after a kill")
	restartAfter(t, c, false)
	check("after a restart")

	// Values that the conversion makes equal are refused, and nothing changes.
	mustSQL(t, c, `CREATE TABLE an (x numeric PRIMARY KEY)`)
	mustSQL(t, c, `INSERT INTO an VALUES (1.2), (1.4)`)
	if err := runSQLSimple(t, c, `ALTER TABLE an ALTER x TYPE int`); err == nil || !strings.Contains(err.Error(), `could not create unique index "an_pkey"`) {
		t.Errorf("ALTER with equal values: got %v", err)
	}
	if got := queryScalar(t, c, `SELECT x FROM an WHERE x = 1.4`); got != "1.4" {
		t.Errorf("after the refused ALTER: got %q, want 1.4", got)
	}
}
