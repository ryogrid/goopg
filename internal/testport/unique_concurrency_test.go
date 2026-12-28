package testport

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

type tapNodeKind struct {
	name string
	new  func(t testing.TB, repo, name string, initArgs ...string) *tapnode.Node
}

var pgAndGoopg = []tapNodeKind{{"pg18", tapnode.NewPG}, {"goopg", tapnode.NewGoopg}}

// TestPort_UniqueUnderConcurrency: sessions that write the same keys at the same
// time never leave two rows with one key, whatever statement writes them, and
// every key is there once at the end. The PG 18.3 arm is the oracle. M0149-0124.
func TestPort_UniqueUnderConcurrency(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping concurrency test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const sessions, keys = 8, 1000
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			for _, tc := range []struct{ name, setup, stmt string }{
				{"insert", "ALTER TABLE t ADD PRIMARY KEY (a)", "INSERT INTO t VALUES (1, %[1]d);"},
				{"insert two indexes", "ALTER TABLE t ADD PRIMARY KEY (a); CREATE UNIQUE INDEX ON t ((a + 1))", "INSERT INTO t VALUES (1, %[1]d);"},
				{"numeric key", "CREATE UNIQUE INDEX ON t ((a::numeric))", "INSERT INTO t VALUES (1, %[1]d);"},
				{"include", "CREATE UNIQUE INDEX ON t (a) INCLUDE (id)", "INSERT INTO t VALUES (%[2]d, %[1]d);"},
				{"do nothing", "ALTER TABLE t ADD PRIMARY KEY (a)", "INSERT INTO t VALUES (1, %[1]d) ON CONFLICT DO NOTHING;"},
				{"do nothing, other index", "ALTER TABLE t ADD PRIMARY KEY (id); CREATE UNIQUE INDEX ON t (a)", "INSERT INTO t VALUES (%[1]d * 100 + %[2]d, %[1]d) ON CONFLICT DO NOTHING;"},
				{"do update", "ALTER TABLE t ADD PRIMARY KEY (a)", "INSERT INTO t VALUES (1, %[1]d) ON CONFLICT (a) DO UPDATE SET id = t.id + 1;"},
				{"copy", "ALTER TABLE t ADD PRIMARY KEY (a)", "COPY t FROM STDIN;\n1\t%[1]d\n\\."},
				{"merge", "ALTER TABLE t ADD PRIMARY KEY (a)", "MERGE INTO t USING (VALUES (%[1]d)) v(k) ON t.a = v.k WHEN NOT MATCHED THEN INSERT VALUES (1, v.k);"},
				{"update", "INSERT INTO t SELECT g, -g FROM generate_series(1, 100000) g; ALTER TABLE t ADD UNIQUE (a); CREATE INDEX ON t (id)", "UPDATE t SET a = %[1]d WHERE id = %[1]d * 10 + %[2]d;"},
				// UPDATE ... FROM is left out: with failing concurrent updates some
				// of its statements update no row at all (M0150-0049).
				{"deferred", "ALTER TABLE t ADD UNIQUE (a) DEFERRABLE INITIALLY DEFERRED", "INSERT INTO t VALUES (1, %[1]d);"},
				{"nulls not distinct", "CREATE UNIQUE INDEX ON t (id, a) NULLS NOT DISTINCT", "INSERT INTO t VALUES (NULL, %[1]d);"},
				{"nulls not distinct, expressions", "CREATE UNIQUE INDEX ON t (abs(id), (a + 0)) NULLS NOT DISTINCT", "INSERT INTO t VALUES (NULL, %[1]d);"},
				{"nulls not distinct, do nothing", "CREATE UNIQUE INDEX ON t (abs(id), (a + 0)) NULLS NOT DISTINCT", "INSERT INTO t VALUES (NULL, %[1]d) ON CONFLICT (abs(id), (a + 0)) DO NOTHING;"},
				{"exclusion", "ALTER TABLE t ADD EXCLUDE (a WITH =)", "INSERT INTO t VALUES (1, %[1]d);"},
			} {
				n.SafePSQL("postgres", "DROP TABLE IF EXISTS t")
				n.SafePSQL("postgres", "CREATE TABLE t (id int, a int)")
				n.SafePSQL("postgres", tc.setup)
				var wg sync.WaitGroup
				var mu sync.Mutex
				errs := map[string]int{}
				for s := range sessions {
					wg.Go(func() {
						var sql strings.Builder
						sql.WriteString("\\set ON_ERROR_STOP off\n")
						for k := 1; k <= keys; k++ {
							fmt.Fprintf(&sql, tc.stmt+"\n", k, s)
						}
						out, err := n.PSQL("postgres", sql.String())
						if err != nil {
							out += err.Error()
						}
						mu.Lock()
						defer mu.Unlock()
						for line := range strings.Lines(out) {
							if i := strings.Index(line, "ERROR:"); i >= 0 {
								msg := strings.TrimSpace(line[i:])
								if j := strings.Index(msg, "\""); j >= 0 {
									msg = msg[:j]
								}
								errs[msg]++
							}
						}
					})
				}
				wg.Wait()
				want := fmt.Sprintf("%d|%d", keys, keys)
				const q = "SET enable_indexscan = off; SET enable_indexonlyscan = off; SET enable_bitmapscan = off; SELECT count(*) || '|' || count(DISTINCT a) FROM t WHERE a > 0"
				if got := n.SafePSQL("postgres", q); got != want {
					t.Errorf("%s: rows|keys = %s, want %s; errors %v", tc.name, got, want, errs)
				}
				if tc.name == "do update" {
					if got, want := n.SafePSQL("postgres", "SELECT sum(id) FROM t"), fmt.Sprint(sessions*keys); got != want {
						t.Errorf("do update: %s inserts and updates counted, want %s", got, want)
					}
				}
			}
		})
	}
}

// TestPort_UniqueOneSession: duplicates that one session could store.
// M0149-0124.
func TestPort_UniqueOneSession(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", "CREATE DATABASE other; CREATE SCHEMA s")
			n.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY, b int UNIQUE); CREATE TABLE d (a int UNIQUE DEFERRABLE INITIALLY DEFERRED); CREATE TABLE s.sd (a int UNIQUE DEFERRABLE INITIALLY DEFERRED); CREATE TABLE nn (a int UNIQUE NULLS NOT DISTINCT DEFERRABLE INITIALLY DEFERRED)")
			n.SafePSQL("other", "CREATE TABLE od (a int UNIQUE DEFERRABLE INITIALLY DEFERRED)")
			n.SafePSQL("postgres", "INSERT INTO t VALUES (1, 1), (10, 10)")
			n.SafePSQL("postgres", "BEGIN; SELECT * FROM t FOR UPDATE; COMMIT")
			n.SafePSQL("postgres", "BEGIN; SELECT * FROM t FOR SHARE; SAVEPOINT x; SELECT * FROM t FOR UPDATE; COMMIT")
			for _, tc := range []struct{ db, sql, constraint string }{
				{"postgres", "INSERT INTO t VALUES (1, 2)", "t_pkey"}, // the row was locked before
				{"postgres", "INSERT INTO t VALUES (2, 1) ON CONFLICT (a) DO NOTHING", "t_b_key"},
				{"postgres", "INSERT INTO t VALUES (2, 1) ON CONFLICT (a) DO UPDATE SET b = 5", "t_b_key"},
				{"postgres", "UPDATE t SET b = 1 FROM (VALUES (10)) v(x) WHERE a = v.x", "t_b_key"},
				{"postgres", "INSERT INTO d VALUES (1), (1)", "d_a_key"},
				{"postgres", "BEGIN; INSERT INTO s.sd VALUES (1), (1); COMMIT", "sd_a_key"},
				{"postgres", "INSERT INTO nn VALUES (NULL), (NULL)", "nn_a_key"},
				{"other", "BEGIN; INSERT INTO od VALUES (1), (1); COMMIT", "od_a_key"},
			} {
				out, err := n.PSQL(tc.db, tc.sql)
				if want := `duplicate key value violates unique constraint "` + tc.constraint + `"`; err == nil || !strings.Contains(out+err.Error(), want) {
					t.Errorf("%s: %s, %v; want %s", tc.sql, out, err, want)
				}
			}
			// A function that writes to another table, or to the same, between the check
			// of the row and its entry.
			n.SafePSQL("postgres", `CREATE TABLE log (a serial PRIMARY KEY);
				CREATE TABLE base (id int PRIMARY KEY);
				CREATE FUNCTION noted(int) RETURNS boolean LANGUAGE plpgsql AS 'BEGIN INSERT INTO log DEFAULT VALUES; UPDATE log SET a = a; RETURN true; END';
				CREATE VIEW checked AS SELECT id FROM base WHERE noted(id) WITH CHECK OPTION;
				INSERT INTO checked VALUES (1)`)
			if out, err := n.PSQL("postgres", "INSERT INTO checked VALUES (1)"); err == nil || !strings.Contains(out+err.Error(), "base_pkey") {
				t.Errorf("duplicate through a view with a function: %s, %v", out, err)
			}
			// The indexes a statement has open are those of a REINDEX that was undone.
			n.SafePSQL("postgres", `CREATE TABLE re (a int PRIMARY KEY); INSERT INTO re VALUES (1);
				DO 'BEGIN BEGIN REINDEX INDEX re_pkey; INSERT INTO re VALUES (2); RAISE division_by_zero; EXCEPTION WHEN division_by_zero THEN NULL; END; INSERT INTO re VALUES (3); END'`)
			if got := n.SafePSQL("postgres", "SET enable_seqscan = off; SELECT string_agg(a::text, ',') FROM re WHERE a = 3"); got != "3" {
				t.Errorf("the index has %q for the row after an undone REINDEX, want 3", got)
			}
			n.SafePSQL("postgres", "INSERT INTO t VALUES (2, 1) ON CONFLICT DO NOTHING")
			// A duplicate that is gone before COMMIT is none.
			n.SafePSQL("postgres", "BEGIN; INSERT INTO s.sd VALUES (1), (1); UPDATE s.sd SET a = 2 WHERE ctid = (SELECT min(ctid) FROM s.sd); COMMIT")
			if got := n.SafePSQL("postgres", "SELECT (SELECT string_agg(a || ' ' || b, ',' ORDER BY a) FROM t), (SELECT count(*) FROM d), (SELECT count(*) FROM s.sd), (SELECT count(*) FROM nn)"); got != "1 1,10 10|0|2|0" {
				t.Errorf("tables: %s, want 1 1,10 10|0|2|0", got)
			}
		})
	}
}

// TestPort_TwoSubscriptionsOneTable: two subscriptions to one publication write
// to the same table; the second apply worker reports insert_exists and the row
// is stored once, also after a restart. M0149-0124.
func TestPort_TwoSubscriptionsOneTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			pub, sub := tapnode.NewPG(t, repo, "pub"), kind.new(t, repo, "sub")
			pub.AppendConf("wal_level = logical")
			pub.Start()
			sub.Start()
			pub.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY); CREATE PUBLICATION p FOR TABLE t")
			sub.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY)")
			for _, s := range []string{"s1", "s2"} {
				sub.SafePSQL("postgres", fmt.Sprintf("CREATE SUBSCRIPTION %s CONNECTION '%s' PUBLICATION p WITH (copy_data = false, disable_on_error = true)", s, pub.ConnStr()+" dbname=postgres"))
			}
			if !pub.PollQueryUntil("postgres", "SELECT count(*) = 2 FROM pg_stat_replication WHERE state = 'streaming'", "t") {
				t.Fatal("the apply workers did not start")
			}
			pub.SafePSQL("postgres", "INSERT INTO t VALUES (1)")
			if !sub.PollQueryUntil("postgres", "SELECT count(*) = 1 FROM pg_subscription WHERE NOT subenabled", "t") {
				t.Error("no apply worker stopped on the conflict")
			}
			log, err := os.ReadFile(sub.LogPath())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(log), "conflict=insert_exists") {
				t.Error("no insert_exists conflict in the log")
			}
			const q = "SET enable_indexscan = off; SET enable_indexonlyscan = off; SELECT count(*) FROM t"
			if got := sub.SafePSQL("postgres", q); got != "1" {
				t.Errorf("%s rows, want 1", got)
			}
			sub.Restart()
			if got := sub.SafePSQL("postgres", q); got != "1" {
				t.Errorf("%s rows after a restart, want 1", got)
			}
		})
	}
}
