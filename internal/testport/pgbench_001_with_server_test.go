package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgbench001Assertions is the number of assertions
// postgres/src/bin/pgbench/t/001_pgbench_with_server.pl makes against PG
// 18.3 (prove: Tests=469), three of them inside its "PROC_IN_VACUUM scan
// breakage" TODO block.
const pgbench001Assertions = 469

// TestPort_Pgbench001WithServer is the faithful M0095-0004i port of
// postgres/src/bin/pgbench/t/001_pgbench_with_server.pl, transcribed in
// order: the .pl's sections are the pgbench001Part* methods
// (pgbench_001_part*_test.go), each naming its .pl line range, over the
// Cluster.pm / Test::More mirror in pgbench_001_harness_test.go. Every
// assertion is made in .pl order and counted ("tap pgbench 001: a/n").
func TestPort_Pgbench001WithServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	// $node = PostgreSQL::Test::Cluster->new('main');
	// $node->init(extra => [ '--locale', 'C' ]); $node->start;
	node := tapnode.NewGoopg(t, repo, "main", "--locale", "C")
	node.Start()
	p := &pgb001{t: t, repo: repo, node: node, basedir: t.TempDir(), env: map[string]string{}}
	defer func() {
		t.Logf("tap pgbench 001 %s: %d/%d assertions passed (%d reached, %d TODO passed)",
			t.Name(), p.passed, pgbench001Assertions, p.seen, p.todoPassed)
		if !t.Failed() && p.seen != pgbench001Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, pgbench001Assertions)
		}
	}()

	p.pgbench001Part1() // .pl 47-292: tablespace, OID/GRANT concurrency, connection errors, -i, builtin and custom scripts
	p.pgbench001Part2() // .pl 293-433: server logging of query parameters
	p.pgbench001Part3() // .pl 434-720: expressions, nested \if
	p.pgbench001Part4() // .pl 721-1215: seeded random, backslash commands, \gset/\aset, pipelines
	p.pgbench001Part5() // .pl 1216-1476: expression and script errors
	p.pgbench001Part6() // .pl 1477-1828: throttling, logs, incomplete block, retries, --exit-on-abort, COPY

	// $node->stop;
	node.Stop(tapnode.StopFast)
}
