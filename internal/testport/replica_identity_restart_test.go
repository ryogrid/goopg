package testport

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_ReplicaIdentitySurvivesRestart pins M0149-0080h: every form of
// ALTER TABLE ... REPLICA IDENTITY, and the indexes CREATE INDEX made, survive
// clean restarts and a crash, in the default database and in another one.
//
// Two bugs met here. The startup reload never read pg_class.relreplident or
// pg_index.indisreplident, so each identity fell back to DEFAULT. And a
// rewritten pg_index row always went to the default database's heap, so in any
// other database every index made by CREATE INDEX was gone after a restart.
// The duplicate insert proves that the reloaded index still enforces uniqueness.
func TestPort_ReplicaIdentitySurvivesRestart(t *testing.T) {
	repo := repoRoot(t)
	c, err := cluster.New("replica_identity_restart", cluster.Options{
		RepoRoot:     repo,
		DataDir:      filepath.Join(t.TempDir(), "data"),
		PSQLPath:     filepath.Join(repo, "postgres", "local_install", "bin", "psql"),
		StartupWait:  20 * time.Second,
		ShutdownWait: 20 * time.Second,
		SyncInit:     true,
		SyncRuntime:  true,
	})
	if err != nil {
		t.Fatalf("cluster.New: %v", err)
	}
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()

	exec := func(db string, stmts ...string) {
		t.Helper()
		args := []string{"-d", db, "-v", "ON_ERROR_STOP=1"}
		for _, s := range stmts {
			args = append(args, "-c", s)
		}
		if res, err := c.PSQL(args...); err != nil || res.ExitCode != 0 {
			t.Fatalf("%s: %q: err=%v exit=%d stderr=%s", db, stmts, err, res.ExitCode, res.Stderr)
		}
	}
	databases := []string{"postgres", "otherdb"}
	check := func(when, wantClass, wantIndex string) {
		t.Helper()
		for _, db := range databases {
			if got := psqlScalarInDB(t, c, db, `SELECT string_agg(relname || '=' || relreplident::text, ' ' ORDER BY relname)
				FROM pg_class WHERE relkind = 'r' AND relname ~ '^ri_'`); got != wantClass {
				t.Errorf("%s: %s: relreplident = %q, want %q", when, db, got, wantClass)
			}
			if got := psqlScalarInDB(t, c, db, `SELECT string_agg(c.relname || '=' || i.indisreplident::text, ' ' ORDER BY c.relname)
				FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname ~ '^ix_'`); got != wantIndex {
				t.Errorf("%s: %s: indisreplident = %q, want %q", when, db, got, wantIndex)
			}
			res, err := c.PSQL("-d", db, "-c", "INSERT INTO ri_switch VALUES (1, 3)")
			if err != nil {
				t.Fatalf("%s: %s: psql: %v", when, db, err)
			}
			if res.ExitCode == 0 || !strings.Contains(res.Stderr, "ix_switch_a") {
				t.Errorf("%s: %s: a duplicate key was not refused by ix_switch_a: %s", when, db, res.Stderr)
			}
		}
	}

	exec("postgres", "CREATE DATABASE otherdb")
	for _, db := range databases {
		exec(db,
			"CREATE TABLE ri_full (a int)", "ALTER TABLE ri_full REPLICA IDENTITY FULL",
			"CREATE TABLE ri_nothing (a int)", "ALTER TABLE ri_nothing REPLICA IDENTITY NOTHING",
			"CREATE TABLE ri_default (a int PRIMARY KEY)",
			"ALTER TABLE ri_default REPLICA IDENTITY FULL", "ALTER TABLE ri_default REPLICA IDENTITY DEFAULT",
			"CREATE TABLE ri_switch (a int NOT NULL, b int NOT NULL)",
			"CREATE UNIQUE INDEX ix_switch_a ON ri_switch (a)",
			"CREATE UNIQUE INDEX ix_switch_b ON ri_switch (b)",
			"CREATE INDEX ix_plain ON ri_full (a)",
			"INSERT INTO ri_switch VALUES (1, 1)",
			// The second USING INDEX must clear the first one's flag.
			"ALTER TABLE ri_switch REPLICA IDENTITY USING INDEX ix_switch_a",
			"ALTER TABLE ri_switch REPLICA IDENTITY USING INDEX ix_switch_b")
	}
	const class1 = "ri_default=d ri_full=f ri_nothing=n ri_switch=i"
	const index1 = "ix_plain=false ix_switch_a=false ix_switch_b=true"
	check("before the restart", class1, index1)
	for _, when := range []string{"after one restart", "after two restarts"} {
		if err := c.Restart(cluster.ShutdownFast); err != nil {
			t.Fatalf("restart: %v", err)
		}
		check(when, class1, index1)
	}

	for _, db := range databases {
		exec(db,
			"ALTER TABLE ri_switch REPLICA IDENTITY USING INDEX ix_switch_a",
			"CHECKPOINT",
			"ALTER TABLE ri_full REPLICA IDENTITY NOTHING",
			"ALTER TABLE ri_nothing REPLICA IDENTITY FULL")
	}
	const class2 = "ri_default=d ri_full=n ri_nothing=f ri_switch=i"
	const index2 = "ix_plain=false ix_switch_a=true ix_switch_b=false"
	check("before the crash", class2, index2)
	if err := c.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("start after the crash: %v", err)
	}
	check("after the crash", class2, index2)
}
