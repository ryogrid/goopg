package testport

import (
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// preparedNamesScript mixes statements that a Parse message names with those of
// PREPARE. PostgreSQL keeps both in one table (commands/prepare.c).
const preparedNamesScript = `
CREATE TABLE t (a int, b text);
SELECT a + $1::int FROM t \parse p1
SELECT a + $1::int FROM t \parse p1
SELECT name, statement, parameter_types, from_sql FROM pg_prepared_statements;
PREPARE p1 AS SELECT 1;
INSERT INTO t VALUES (1), (2);
EXECUTE p1(10);
DEALLOCATE p1;
DEALLOCATE p1;
EXECUTE p1(10);
\bind_named p1 10 \g
SELECT 3 \parse p1
\bind_named p1 \g
\close_prepared p1
\bind_named p1 \g
PREPARE q AS SELECT 4;
SELECT 5 \parse q
EXECUTE q;
SELECT 6 \parse r
DEALLOCATE ALL;
SELECT count(*) FROM pg_prepared_statements;
\bind_named r \g
SELECT 7 \parse r
DISCARD ALL;
SELECT count(*) FROM pg_prepared_statements;
PREPARE s AS SELECT 8;
\close_prepared s
EXECUTE s;
DEALLOCATE nosuch;
`

// TestPort_PreparedStatementNames: postgres_fdw prepares its INSERT with a Parse
// message and ends it with DEALLOCATE, once for each statement on a connection
// that may live for days.
func TestPort_PreparedStatementNames(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	var want string
	for _, n := range []*tapnode.Node{tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")} {
		n.Start()
		out, stderr, _ := n.PSQLConnstr("host=127.0.0.1 port="+n.Port()+" user=postgres dbname=postgres", preparedNamesScript, false)
		got := out + "\n" + stderr
		if n.Flavor() == tapnode.PG {
			want = got
			t.Logf("PostgreSQL:\n%s", want)
			continue
		}
		if got != want {
			t.Errorf("goopg differs from PostgreSQL:\n%s", strings.Join(fdwLineDiff(want, got), "\n"))
		}
	}
}

// TestPort_TerminateRunningStatement: a session that pg_terminate_backend ends in
// a statement says so, and not that the statement was cancelled.
func TestPort_TerminateRunningStatement(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "goopg")
	n.Start()
	for _, script := range []string{
		"SELECT pg_sleep(100);\nSELECT 1;",
		"SELECT pg_sleep($1::int) \\bind 100 \\g\nSELECT 1;",
		"BEGIN;\nDECLARE c CURSOR FOR SELECT pg_sleep(100);\nFETCH c;\nSELECT 1;",
	} {
		done := make(chan string)
		go func() {
			out, stderr, exit := n.PSQLConnstr("host=127.0.0.1 port="+n.Port()+" user=postgres dbname=postgres", script, false)
			if exit != 2 {
				t.Errorf("%s: exit %d", script, exit)
			}
			done <- out + stderr
		}()
		const other = "FROM pg_stat_activity WHERE state = 'active' AND backend_type = 'client backend' AND pid <> pg_backend_pid()"
		if !n.PollQueryUntil("postgres", "SELECT count(*) "+other, "1") {
			t.Fatal("no statement runs")
		}
		time.Sleep(100 * time.Millisecond)
		n.SafePSQL("postgres", "SELECT pg_terminate_backend(pid) "+other)
		if got := <-done; !strings.Contains(got, "FATAL:  terminating connection due to administrator command\n") || strings.Contains(got, "ERROR") {
			t.Errorf("%s:\n%s", script, got)
		}
	}
}
