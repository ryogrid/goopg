package testport

import (
	"regexp"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CopyInTransactionBlock: a COPY inside BEGIN ... belongs to the
// block: ROLLBACK and ROLLBACK TO undo it, an error in it aborts the block, and
// it sees and is seen by the block's other statements only. Run on goopg and on
// PG 18.3. M0146-0205.
func TestPort_CopyInTransactionBlock(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	file := t.TempDir() + "/copy.tsv"
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", `CREATE TABLE c (a int PRIMARY KEY, b text DEFAULT 'd');
CREATE SEQUENCE sq; CREATE TABLE s (a int DEFAULT nextval('sq'), b int)`)
		for _, tc := range []struct{ name, sql, want string }{
			{"rollback", `BEGIN;
COPY c FROM STDIN;
1	x
2	y
\.
SELECT count(*) FROM c;
ROLLBACK;
SELECT count(*) FROM c;`, "2\n0"},
			{"commit", `BEGIN;
INSERT INTO c VALUES (0, 'z');
COPY c (a) FROM STDIN WITH (FORMAT csv);
1
\.
COPY c TO STDOUT;
COPY (UPDATE c SET b = 'u' WHERE a = 1 RETURNING *) TO STDOUT;
COMMIT;
SELECT * FROM c ORDER BY a;`, "0\tz\n1\td\n1\tu\n0|z\n1|u"},
			{"savepoint", `BEGIN;
COPY c (a) FROM STDIN;
10
\.
SAVEPOINT s;
COPY c (a) FROM STDIN;
11
\.
ROLLBACK TO s;
COPY c (a) FROM STDIN;
12
\.
COMMIT;
SELECT a FROM c WHERE a >= 10 ORDER BY a;`, "10\n12"},
			{"an error aborts the block", `\set ON_ERROR_STOP 0
BEGIN;
INSERT INTO c VALUES (20, 'a');
COPY c FROM STDIN;
21	ok
21	duplicate
\.
COPY c TO STDOUT;
COMMIT;
SELECT count(*) FROM c WHERE a >= 20;`, "0"},
			{"an error undone to a savepoint", `\set ON_ERROR_STOP 0
BEGIN;
SAVEPOINT s;
COPY c FROM STDIN;
bad	x
\.
ROLLBACK TO s;
COPY c FROM STDIN;
22	ok
\.
COMMIT;
SELECT a FROM c WHERE a >= 20;`, "22"},
			{"read-only block", `\set ON_ERROR_STOP 0
BEGIN READ ONLY;
COPY (SELECT 1) TO STDOUT;
COPY c (a) FROM STDIN;
COMMIT;
SELECT count(*) FROM c WHERE a = 30;`, "1\n0"},
			{"server file", `COPY (SELECT 40, 'file') TO '` + file + `';
BEGIN;
COPY c FROM '` + file + `';
ROLLBACK;
SELECT count(*) FROM c WHERE a = 40;`, "0"},
			{"a table of the same block", `BEGIN;
CREATE TABLE n (a int);
COPY n FROM STDIN;
1
\.
TRUNCATE c;
COPY c FROM STDIN;
50	after
\.
SELECT * FROM n;
SELECT * FROM c;
ROLLBACK;
SELECT count(*) FROM c;`, "1\n50|after\n5"},
			{"session state", `BEGIN ISOLATION LEVEL REPEATABLE READ;
COPY s (b) FROM STDIN;
1
2
\.
SELECT currval('sq'), count(*) FROM s;
COMMIT;
SELECT lastval();`, "2|2\n2"},
			// Inserted, live and dead rows: a block's counts are the backend's
			// when it ends, with the rolled-back ones dead.
			{"statistics", `CREATE TABLE st (a int);
BEGIN;
INSERT INTO st VALUES (1);
COPY st FROM STDIN;
2
3
\.
COMMIT;
BEGIN;
COPY st FROM STDIN;
4
\.
ROLLBACK;
SELECT pg_stat_force_next_flush() IS NOT NULL;
SELECT pg_stat_get_tuples_inserted('st'::regclass), pg_stat_get_live_tuples('st'::regclass), pg_stat_get_dead_tuples('st'::regclass);`, "t\n4|3|1"},
		} {
			if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
				t.Errorf("%s, %s:\n%s\nwant\n%s", n.Name(), tc.name, got, tc.want)
			}
		}

		// Another session sees the rows at COMMIT, not before; and a backend
		// terminated while its COPY waits for data leaves nothing behind.
		bg := n.BackgroundPSQL("postgres", true)
		bg.QuerySafe("BEGIN")
		bg.QuerySafe("COPY c FROM '" + file + "'")
		if got := n.SafePSQL("postgres", "SELECT count(*) FROM c WHERE a = 40"); got != "0" {
			t.Errorf("%s: another session sees %s uncommitted rows", n.Name(), got)
		}
		bg.QuerySafe("COMMIT")
		if got := n.SafePSQL("postgres", "SELECT count(*) FROM c WHERE a = 40"); got != "1" {
			t.Errorf("%s: another session sees %s rows after COMMIT, want 1", n.Name(), got)
		}
		_ = bg.Quit()

		hung := n.BackgroundPSQL("postgres", false)
		hung.Send("BEGIN;\nCOPY c (a) FROM STDIN;\n60\n")
		if !n.PollQueryUntil("postgres", "SELECT count(*) > 0 FROM pg_stat_activity WHERE query LIKE 'COPY c (a)%' AND state = 'active'", "t") {
			t.Fatalf("%s: the COPY did not start", n.Name())
		}
		n.SafePSQL("postgres", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'COPY c (a)%' AND state = 'active'")
		if !n.PollQueryUntil("postgres", "SELECT count(*) FROM pg_stat_activity WHERE query LIKE 'COPY c (a)%' AND state = 'active'", "0") {
			t.Errorf("%s: pg_terminate_backend did not end a COPY that waits for data", n.Name())
		}
		hung.Send("\\.\n")
		if !hung.WaitStderr(regexp.MustCompile("terminating connection due to administrator command"), 10*time.Second) {
			t.Errorf("%s: the client was not told why: %s", n.Name(), hung.Stderr())
		}
		_ = hung.Quit()
		if got := n.SafePSQL("postgres", "SELECT count(*) FROM c WHERE a = 60"); got != "0" {
			t.Errorf("%s: the terminated COPY left %s rows", n.Name(), got)
		}
	}
}
