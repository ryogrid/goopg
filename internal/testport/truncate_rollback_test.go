package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RolledBackTruncateRestoresRows: ROLLBACK and ROLLBACK TO bring back
// the rows of a truncated or rewritten table, also when a cursor of the aborted
// (sub)transaction still reads it. Run on goopg and on PG 18.3. M0146-0205.
func TestPort_RolledBackTruncateRestoresRows(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const after = `SELECT count(*), sum(a) FROM t;
SET enable_seqscan = off;
SELECT a FROM t WHERE a = 1999;`
	const rows = "2000|2001000\n1999"
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", "CREATE TABLE t (a int); INSERT INTO t SELECT generate_series(1, 2000); CREATE INDEX ON t (a)")
		for _, tc := range []struct{ name, sql, want string }{
			{"ROLLBACK", `BEGIN;
TRUNCATE t;
INSERT INTO t SELECT generate_series(1, 5000);
ROLLBACK;
` + after, rows},
			{"ROLLBACK with a cursor", `BEGIN;
TRUNCATE t;
INSERT INTO t SELECT 7 FROM generate_series(1, 5000);
DECLARE c CURSOR FOR SELECT * FROM t;
FETCH 1 FROM c;
ROLLBACK;
` + after, "7\n" + rows},
			{"ROLLBACK TO with a cursor", `BEGIN;
SAVEPOINT s;
TRUNCATE t;
INSERT INTO t SELECT 7 FROM generate_series(1, 5000);
DECLARE c CURSOR FOR SELECT * FROM t;
FETCH 1 FROM c;
ROLLBACK TO s;
` + after + `
COMMIT;`, "7\n" + rows},
			{"a cursor from before the savepoint stays open", `CREATE TABLE IF NOT EXISTS o AS SELECT generate_series(1, 3) AS a;
BEGIN;
DECLARE c CURSOR FOR SELECT a FROM o;
FETCH 1 FROM c;
SAVEPOINT s;
TRUNCATE t;
ROLLBACK TO s;
FETCH 1 FROM c;
COMMIT;
` + after, "1\n2\n" + rows},
			{"rewrite with a cursor", `BEGIN;
ALTER TABLE t ALTER a TYPE bigint;
DECLARE c CURSOR FOR SELECT count(*) FROM t;
FETCH 1 FROM c;
DECLARE d CURSOR FOR SELECT * FROM t;
MOVE 1 FROM d;
ROLLBACK;
` + after, "2000\n" + rows},
		} {
			if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
				t.Errorf("%s, %s:\n%s\nwant\n%s", n.Name(), tc.name, got, tc.want)
			}
		}
	}
}
