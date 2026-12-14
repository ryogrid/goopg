package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// longKeySetup stores values over btree's 2704-byte limit that compress below
// it, through every statement that files index entries.
const longKeySetup = `CREATE TABLE t (id int PRIMARY KEY, v text, w int);
CREATE INDEX tv ON t (v); CREATE INDEX tl ON t (lower(v)); CREATE INDEX tb ON t ((v::bytea));
INSERT INTO t VALUES (1, repeat('a', 3000), 0), (2, 'b', 0);
INSERT INTO t VALUES (3, repeat('c', 200000), 0);
COPY t FROM STDIN;
4	` + "%s" + `	0
\.
INSERT INTO t VALUES (5, 'e', 0);
UPDATE t SET v = repeat('E', 3000) WHERE id = 5;
UPDATE t SET w = 1;
CREATE TABLE u (k text PRIMARY KEY, n int);
INSERT INTO u VALUES (repeat('q', 5000), 1) ON CONFLICT (k) DO UPDATE SET n = u.n + 1;
INSERT INTO u VALUES (repeat('q', 5000), 1) ON CONFLICT (k) DO UPDATE SET n = u.n + 1;
INSERT INTO u VALUES (repeat('q', 5000), 1) ON CONFLICT DO NOTHING;`

const longKeyQueries = `SET enable_seqscan = off;
SELECT id FROM t WHERE v = repeat('a', 3000);
SELECT id FROM t WHERE v = repeat('c', 200000);
SELECT id FROM t WHERE v = repeat('d', 3000);
SELECT id FROM t WHERE lower(v) = repeat('e', 3000);
SELECT id FROM t WHERE v::bytea = repeat('a', 3000)::bytea;
SELECT count(*) FROM t WHERE v >= '';
SELECT count(*) FROM t WHERE v > 'b' AND v < 'd';
SELECT n FROM u WHERE k = repeat('q', 5000);
SELECT count(*) FROM t WHERE v = (SELECT string_agg(md5(g::text), '') FROM generate_series(1, 400) g);
SELECT count(*) FROM t WHERE v < (SELECT '~' || string_agg(md5(g::text), '') FROM generate_series(1, 400) g);`

// TestPort_LongIndexKeys: a value too long for a btree entry is compressed
// (index_form_tuple), so the index finds its row; one that stays too long
// fails the statement instead of leaving the row out of the index. Run on
// goopg and on PG 18.3. M0149-0098.
func TestPort_LongIndexKeys(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", strings.Replace(longKeySetup, "%s", strings.Repeat("d", 3000), 1))
		const want = "1\n3\n4\n5\n1\n5\n1\n2\n0\n5"
		if got := n.SafePSQL("postgres", longKeyQueries); got != want {
			t.Errorf("%s: got\n%s\nwant\n%s", n.Name(), got, want)
		}
		n.SafePSQL("postgres", "REINDEX TABLE t")
		n.Restart()
		if got := n.SafePSQL("postgres", longKeyQueries); got != want {
			t.Errorf("%s: after REINDEX and a restart: got\n%s\nwant\n%s", n.Name(), got, want)
		}

		const noise = "(SELECT string_agg(md5(g::text), '') FROM generate_series(1, 100) g)"
		for _, sql := range []string{
			"INSERT INTO t VALUES (9, " + noise + ", 0)",
			"UPDATE t SET v = " + noise + " WHERE id = 2",
			"INSERT INTO u VALUES (" + noise + ", 1) ON CONFLICT (k) DO UPDATE SET n = 9",
			"CREATE TABLE x AS SELECT " + noise + " AS v; CREATE INDEX xv ON x (v)",
		} {
			out, err := n.PSQL("postgres", sql)
			if err != nil {
				out += err.Error()
			}
			if !strings.Contains(out, "index row size 3216 exceeds btree version 4 maximum 2704 for index ") {
				t.Errorf("%s: %.60s: %s", n.Name(), sql, out)
			}
		}
		if got := n.SafePSQL("postgres", "SELECT (SELECT count(*) FROM t), (SELECT count(*) FROM u), (SELECT v FROM t WHERE id = 2)"); got != "5|1|b" {
			t.Errorf("%s: after the refused rows: %s", n.Name(), got)
		}
		n.Stop("fast")
	}
}
