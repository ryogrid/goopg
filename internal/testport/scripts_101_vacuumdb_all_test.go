package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// scripts101Assertions is the number of assertions
// postgres/src/bin/scripts/t/101_vacuumdb_all.pl makes (prove against goopg
// and PG 18.3: Tests=5): issues_sql_like (exit code + log like) = 2; the
// invalid-database command_ok = 3; command_fails_like (exit code + stderr
// like) = 5.
const scripts101Assertions = 5

// TestPort_Scripts101VacuumdbAll is the faithful M0095-0004p port of
// postgres/src/bin/scripts/t/101_vacuumdb_all.pl, transcribed in order over
// the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap scripts 101: a/n").
func TestPort_Scripts101VacuumdbAll(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("PGAPPNAME", "101_vacuumdb_all.pl")
	defer func() {
		t.Logf("tap scripts 101 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, scripts101Assertions, p.seen)
		if !t.Failed() && p.seen != scripts101Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, scripts101Assertions)
		}
	}()

	// my $node = PostgreSQL::Test::Cluster->new('main'); $node->init; $node->start;
	node := tapnode.NewGoopg(t, repo, "main")
	// Cluster.pm init appends these to postgresql.conf; issues_sql_like
	// reads the log_statement lines.
	node.AppendConf("log_line_prefix = '%m [%p] %q%a '")
	node.AppendConf("log_statement = all")
	node.Start()
	p.node = node
	p.setEnv("PGHOST", node.Host())
	p.setEnv("PGPORT", node.Port())
	p.setEnv("PGUSER", node.User())

	// issues_sql_like: run_log the command, ok(exit 0), then like() over the
	// server log written since the command started.
	offset := node.LogSize()
	cmd := []string{"vacuumdb", "--all"}
	p.ok(p.runLog(cmd), strings.Join(cmd, " ")+" exit code 0")
	p.like(node.LogFrom(offset), `(?s)statement: VACUUM.*statement: VACUUM`,
		"vacuum all databases: SQL found in server log")

	if _, err := node.PSQL("postgres", `
	CREATE DATABASE regression_invalid;
	UPDATE pg_database SET datconnlimit = -2 WHERE datname = 'regression_invalid';
`); err != nil {
		t.Fatalf("safe_psql postgres: %v", err)
	}
	p.commandOK([]string{"vacuumdb", "--all"},
		"invalid database not targeted by vacuumdb -a")

	// Doesn't quite belong here, but don't want to waste time by creating an
	// invalid database in 010_vacuumdb.pl as well.
	p.commandFailsLike([]string{"vacuumdb", "--dbname", "regression_invalid"},
		`FATAL:  cannot connect to invalid database "regression_invalid"`,
		"vacuumdb cannot target invalid database")
}
