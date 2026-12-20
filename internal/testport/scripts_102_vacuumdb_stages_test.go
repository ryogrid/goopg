package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// scripts102Assertions is the number of assertions
// postgres/src/bin/scripts/t/102_vacuumdb_stages.pl makes (prove against
// goopg and PG 18.3: Tests=4): two issues_sql_like (exit code + log like).
const scripts102Assertions = 4

// The .pl's qr//sx patterns with the /x whitespace removed (Go's RE2 has no
// extended mode): each stage's SET line, then its ANALYZE, in order.
const (
	s102Stage1  = `statement: SET default_statistics_target=1; SET vacuum_cost_delay=0;`
	s102Stage2  = `statement: SET default_statistics_target=10; RESET vacuum_cost_delay;`
	s102Stage3  = `statement: RESET default_statistics_target;`
	s102Analyze = `.*statement: ANALYZE`
)

// TestPort_Scripts102VacuumdbStages is the faithful M0095-0004q port of
// postgres/src/bin/scripts/t/102_vacuumdb_stages.pl, transcribed in order
// over the Cluster.pm / Test::More mirror (pgbench_001_harness_test.go,
// tap_utils_harness_test.go). Every assertion is made in .pl order and
// counted ("tap scripts 102: a/n").
func TestPort_Scripts102VacuumdbStages(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	p := &pgb001{t: t, repo: repo, basedir: t.TempDir(), env: map[string]string{}}
	p.setEnv("PATH", tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("PGAPPNAME", "102_vacuumdb_stages.pl")
	defer func() {
		t.Logf("tap scripts 102 %s: %d/%d assertions passed (%d reached)",
			t.Name(), p.passed, scripts102Assertions, p.seen)
		if !t.Failed() && p.seen != scripts102Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, scripts102Assertions)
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
	issuesSQLLike := func(cmd []string, expected, name string) {
		t.Helper()
		offset := node.LogSize()
		p.ok(p.runLog(cmd), strings.Join(cmd, " ")+" exit code 0")
		p.like(node.LogFrom(offset), expected, name+": SQL found in server log")
	}

	issuesSQLLike([]string{"vacuumdb", "--analyze-in-stages", "postgres"},
		`(?s)`+s102Stage1+s102Analyze+`.*`+s102Stage2+s102Analyze+`.*`+s102Stage3+s102Analyze,
		"analyze three times")
	issuesSQLLike([]string{"vacuumdb", "--analyze-in-stages", "--all"},
		`(?s)`+s102Stage1+s102Analyze+`.*`+s102Stage1+s102Analyze+
			`.*`+s102Stage2+s102Analyze+`.*`+s102Stage2+s102Analyze+
			`.*`+s102Stage3+s102Analyze+`.*`+s102Stage3+s102Analyze,
		"analyze more than one database in stages")
}
