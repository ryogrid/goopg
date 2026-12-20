package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// scripts091Assertions is the number of assertions
// postgres/src/bin/scripts/t/091_reindexdb_all.pl makes (prove against goopg
// and PG 18.3: Tests=13): five issues_sql_like (exit code + log like) = 10;
// the invalid-database command_ok = 11; command_fails_like (exit code +
// stderr like) = 13.
const scripts091Assertions = 13

// TestPort_Scripts091ReindexdbAll is the faithful M0095-0004o port of
// postgres/src/bin/scripts/t/091_reindexdb_all.pl, transcribed in order over
// the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap scripts 091: a/n").
func TestPort_Scripts091ReindexdbAll(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("PGAPPNAME", "091_reindexdb_all.pl")
	defer func() {
		t.Logf("tap scripts 091 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, scripts091Assertions, p.seen)
		if !t.Failed() && p.seen != scripts091Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, scripts091Assertions)
		}
	}()

	// my $node = PostgreSQL::Test::Cluster->new('main'); $node->init; $node->start;
	node := tapnode.NewGoopg(t, repo, "main")
	// Cluster.pm init appends these to postgresql.conf; every
	// issues_sql_like below reads the log_statement lines.
	node.AppendConf("log_line_prefix = '%m [%p] %q%a '")
	node.AppendConf("log_statement = all")
	node.Start()
	p.node = node
	p.setEnv("PGHOST", node.Host())
	p.setEnv("PGPORT", node.Port())
	p.setEnv("PGUSER", node.User())

	// $ENV{PGOPTIONS} = '--client-min-messages=WARNING';
	p.setEnv("PGOPTIONS", "--client-min-messages=WARNING")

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

	safePSQL("postgres", "CREATE TABLE test1 (a int); CREATE INDEX test1x ON test1 (a);")
	safePSQL("template1", "CREATE TABLE test1 (a int); CREATE INDEX test1x ON test1 (a);")
	issuesSQLLike([]string{"reindexdb", "--all"},
		`(?s)statement: REINDEX.*statement: REINDEX`,
		"reindex all databases")
	issuesSQLLike([]string{"reindexdb", "--all", "--system"},
		`(?s)statement: REINDEX SYSTEM postgres`,
		"reindex system catalogs in all databases")
	issuesSQLLike([]string{"reindexdb", "--all", "--schema", "public"},
		`(?s)statement: REINDEX SCHEMA public`,
		"reindex schema in all databases")
	issuesSQLLike([]string{"reindexdb", "--all", "--index", "test1x"},
		`(?s)statement: REINDEX INDEX public\.test1x`,
		"reindex index in all databases")
	issuesSQLLike([]string{"reindexdb", "--all", "--table", "test1"},
		`(?s)statement: REINDEX TABLE public\.test1`,
		"reindex table in all databases")

	safePSQL("postgres", `
	CREATE DATABASE regression_invalid;
	UPDATE pg_database SET datconnlimit = -2 WHERE datname = 'regression_invalid';
`)
	p.commandOK([]string{"reindexdb", "--all"},
		"invalid database not targeted by reindexdb --all")

	// Doesn't quite belong here, but don't want to waste time by creating an
	// invalid database in 090_reindexdb.pl as well.
	p.commandFailsLike([]string{"reindexdb", "--dbname", "regression_invalid"},
		`FATAL:  cannot connect to invalid database "regression_invalid"`,
		"reindexdb cannot target invalid database")
}
