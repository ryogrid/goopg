package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// scripts011Assertions is the number of assertions
// postgres/src/bin/scripts/t/011_clusterdb_all.pl makes (prove against goopg
// and PG 18.3: Tests=7): issues_sql_like = 2; the invalid-database
// command_ok = 3; command_fails_like (exit code + stderr like) = 5; the
// --table issues_sql_like = 7.
const scripts011Assertions = 7

// TestPort_Scripts011ClusterdbAll is the faithful M0095-0004r port of
// postgres/src/bin/scripts/t/011_clusterdb_all.pl, transcribed in order over
// the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap scripts 011: a/n").
func TestPort_Scripts011ClusterdbAll(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("PGAPPNAME", "011_clusterdb_all.pl")
	// Cluster.pm's INIT block sets PGDATABASE=postgres after Utils.pm has
	// scrubbed it; the .pl relies on it ("clusterdb -a is not compatible
	// with -d. This relies on PGDATABASE to be set").
	p.setEnv("PGDATABASE", "postgres")
	defer func() {
		t.Logf("tap scripts 011 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, scripts011Assertions, p.seen)
		if !t.Failed() && p.seen != scripts011Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, scripts011Assertions)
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

	safePSQL := func(db, sql string) {
		t.Helper()
		if _, err := node.PSQL(db, sql); err != nil {
			t.Fatalf("safe_psql %s: %v", db, err)
		}
	}
	// issues_sql_like: run_log the command, ok(exit 0), then like() over the
	// server log written since the command started.
	issuesSQLLike := func(cmd []string, expected, name string) {
		t.Helper()
		offset := node.LogSize()
		p.ok(p.runLog(cmd), strings.Join(cmd, " ")+" exit code 0")
		p.like(node.LogFrom(offset), expected, name+": SQL found in server log")
	}

	issuesSQLLike([]string{"clusterdb", "--all"},
		`(?s)statement: CLUSTER.*statement: CLUSTER`,
		"cluster all databases")

	safePSQL("postgres", `
	CREATE DATABASE regression_invalid;
	UPDATE pg_database SET datconnlimit = -2 WHERE datname = 'regression_invalid';
`)
	p.commandOK([]string{"clusterdb", "--all"},
		"invalid database not targeted by clusterdb -a")

	// Doesn't quite belong here, but don't want to waste time by creating an
	// invalid database in 010_clusterdb.pl as well.
	p.commandFailsLike([]string{"clusterdb", "--dbname", "regression_invalid"},
		`FATAL:  cannot connect to invalid database "regression_invalid"`,
		"clusterdb cannot target invalid database")

	safePSQL("postgres",
		"CREATE TABLE test1 (a int); CREATE INDEX test1x ON test1 (a); CLUSTER test1 USING test1x")
	safePSQL("template1",
		"CREATE TABLE test1 (a int); CREATE INDEX test1x ON test1 (a); CLUSTER test1 USING test1x")
	issuesSQLLike([]string{"clusterdb", "--all", "--table", "test1"},
		`(?s)statement: CLUSTER public\.test1`,
		"cluster specific table in all databases")
}
