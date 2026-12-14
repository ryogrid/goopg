package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const generatedSetup = `CREATE TABLE t (a int PRIMARY KEY, b int GENERATED ALWAYS AS (a * 2) STORED, c int GENERATED ALWAYS AS (a * 3) VIRTUAL, d int DEFAULT 7);
CREATE TABLE renamed (a int, b int GENERATED ALWAYS AS (a * 2) STORED); ALTER TABLE renamed RENAME TO renamed2; ALTER TABLE renamed2 ADD COLUMN z int DEFAULT 1;
CREATE TABLE dropped (x int, a int, b int GENERATED ALWAYS AS (a * 2) STORED); ALTER TABLE dropped DROP COLUMN x;
CREATE TABLE liked (LIKE t INCLUDING ALL);`

// generatedPartitions is for the postgres database only: goopg does not route
// rows to partitions in another one (M0150-0001).
const generatedPartitions = `CREATE TABLE p (a int, b int GENERATED ALWAYS AS (a * 2) STORED) PARTITION BY RANGE (a);
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10);
CREATE TABLE p2 PARTITION OF p (b GENERATED ALWAYS AS (a * 5) STORED) FOR VALUES FROM (10) TO (20);`

// generatedUse runs after the restart.
const generatedUse = `INSERT INTO t (a) VALUES (5); UPDATE t SET a = 6; SELECT * FROM t;
INSERT INTO renamed2 (a) VALUES (3); SELECT * FROM renamed2;
INSERT INTO dropped (a) VALUES (4); SELECT * FROM dropped;
INSERT INTO liked (a) VALUES (8); SELECT * FROM liked;
SELECT count(*) FROM pg_attrdef d JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum WHERE a.attgenerated <> '' AND a.attrelid::regclass::text !~ '^p';
SELECT string_agg(attname || attgenerated::text, ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 't'::regclass AND attnum > 0;`

// TestPort_GeneratedColumnsSurviveRestart: a generated column is still
// computed, and still refuses a value, after a restart. Run on goopg and on PG
// 18.3. M0149-0100.
func TestPort_GeneratedColumnsSurviveRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const want = "6|12|18|7\n3|6|1\n4|8\n8|16|24|7\n6\na,bs,cv,d"
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", "CREATE DATABASE other")
		for _, db := range []string{"postgres", "other"} {
			n.SafePSQL(db, generatedSetup)
		}
		n.SafePSQL("postgres", generatedPartitions)
		n.Restart()
		n.Restart() // reads what the first restart read, not what it wrote
		if got := n.SafePSQL("postgres", "INSERT INTO p (a) VALUES (1), (11); SELECT * FROM p ORDER BY a"); got != "1|2\n11|55" {
			t.Errorf("%s: partitions: got %s", n.Name(), got)
		}
		for _, db := range []string{"postgres", "other"} {
			if got := n.SafePSQL(db, generatedUse); got != want {
				t.Errorf("%s, database %s: got\n%s\nwant\n%s", n.Name(), db, got, want)
			}
			if _, err := n.PSQL(db, "INSERT INTO t (a, b) VALUES (1, 1)"); err == nil {
				t.Errorf("%s, database %s: a value for a generated column was accepted", n.Name(), db)
			}
		}
		n.Stop("fast")
	}
}
