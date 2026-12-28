package testport

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_VacuumLocks: what runs beside a VACUUM or ANALYZE of its table, and what
// waits, is as in PostgreSQL, and so are the locks that both hold. P17-231.
func TestPort_VacuumLocks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const held = "SELECT c.relname, l.mode FROM pg_locks l JOIN pg_class c ON c.oid = l.relation WHERE c.relname LIKE 'vr%' AND l.granted ORDER BY 1, 2"
	statements := []string{
		held,
		"SELECT count(*) FROM vr",
		"INSERT INTO vr VALUES (5000, 1)",
		"UPDATE vr SET b = 5 WHERE a = 7",
		"REINDEX TABLE vr",
		"REINDEX INDEX vr_b",
		"REINDEX TABLE CONCURRENTLY vr",
		"REINDEX INDEX CONCURRENTLY vr_b",
		"CREATE INDEX vr_n ON vr (b, a)",
		"CREATE INDEX CONCURRENTLY vr_n ON vr (b, a)",
		"DROP INDEX vr_b",
		"DROP INDEX CONCURRENTLY vr_b",
		"ALTER INDEX vr_b SET (fillfactor = 50)",
		"ALTER INDEX vr_b RENAME TO vr_z",
		"ALTER TABLE vr ADD COLUMN d int",
		"ALTER TABLE vr ADD CONSTRAINT vr_c CHECK (a > 0)",
		"ALTER TABLE vr ALTER b TYPE bigint",
		"CREATE STATISTICS vr_s ON a, b FROM vr",
		"TRUNCATE vr",
		"CLUSTER vr USING vr_b",
		"ANALYZE vr",
		"VACUUM vr",
		"VACUUM (SKIP_LOCKED) vr",
		"VACUUM FULL vr",
		"DROP TABLE vr",
	}
	answers := map[string][]string{}
	var wg sync.WaitGroup
	for _, kind := range pgAndGoopg {
		n := kind.new(t, repo, "n")
		n.Start()
		out := make([]string, 0, 2*len(statements))
		for _, maintenance := range []string{"VACUUM vr", "ANALYZE vr"} {
			for _, stmt := range statements {
				n.SafePSQL("postgres", "DROP TABLE IF EXISTS vr;\nCREATE TABLE vr (a int PRIMARY KEY, b int, c text) WITH (autovacuum_enabled = off);\n"+
					"INSERT INTO vr SELECT g, g % 97, repeat('x', 200) FROM generate_series(1, 2000) g;\nCREATE INDEX vr_b ON vr (b);\nDELETE FROM vr WHERE a % 3 = 0;")
				wg.Go(func() {
					_, _ = n.PSQL("postgres", "SET application_name = 'maintenance';\nSET vacuum_cost_delay = 100;\nSET vacuum_cost_limit = 1;\n"+maintenance+";")
				})
				if !n.PollQueryUntil("postgres", "SELECT count(*) FROM pg_locks WHERE relation = 'vr_b'::regclass AND granted", "1") {
					t.Fatalf("%s: %s has no lock on the index", kind.name, maintenance)
				}
				answer, err := n.PSQL("postgres", "SET lock_timeout = '300ms';\n"+stmt+";")
				if err != nil {
					answer = err.Error()
				}
				if i := strings.Index(answer, "canceling statement due to lock timeout"); i >= 0 {
					answer = "waits"
				} else if err != nil {
					answer = "error: " + answer
				}
				out = append(out, maintenance+" / "+stmt+": "+strings.TrimSpace(answer))
				n.SafePSQL("postgres", "SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE application_name = 'maintenance'")
				wg.Wait()
			}
		}
		answers[kind.name] = out
	}
	for i, want := range answers["pg18"] {
		if got := answers["goopg"][i]; got != want {
			t.Errorf("goopg: %s\nPostgreSQL: %s", got, want)
		}
	}
}

// TestPort_IndexBuildsBesideVacuum: builds and drops of indexes, VACUUMs, also automatic
// ones, and writers whose rows take the line pointers that VACUUM frees. No statement
// fails or hangs, and at the end every index has the entries of the heap. P17-231.
func TestPort_IndexBuildsBesideVacuum(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping concurrency test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "n")
	n.AppendConf("autovacuum_naptime = 1s\ndeadlock_timeout = 100ms\n")
	n.Start()
	n.SafePSQL("postgres", `CREATE EXTENSION amcheck;
CREATE TABLE vi (a int PRIMARY KEY, b int, c text) WITH (fillfactor = 70, autovacuum_vacuum_threshold = 100, autovacuum_vacuum_scale_factor = 0, autovacuum_vacuum_cost_delay = 1);
INSERT INTO vi SELECT g, g % 997, repeat('x', 100) FROM generate_series(1, 5000) g;
CREATE INDEX vi_b ON vi (b);`)
	random := func(n string) string { return "(random() * " + n + ")::int" }
	writer := "UPDATE vi SET b = " + random("997") + " WHERE a = (SELECT " + random("5000") + ");\n" +
		"DELETE FROM vi WHERE a = (SELECT " + random("5000") + ");\n" +
		"INSERT INTO vi SELECT " + random("5000") + ", 7, repeat('y', 60) ON CONFLICT (a) DO UPDATE SET b = excluded.b;\n"
	end := time.Now().Add(15 * time.Second)
	var wg sync.WaitGroup
	for _, sql := range []string{
		strings.Repeat(writer, 50), strings.Repeat(writer, 50), strings.Repeat(writer, 50),
		"VACUUM vi;", "VACUUM (INDEX_CLEANUP on) vi;", "REINDEX TABLE vi;", "REINDEX INDEX CONCURRENTLY vi_b;",
		"CREATE INDEX vi_x ON vi (b, a);\nDROP INDEX vi_x;\nCREATE INDEX CONCURRENTLY vi_y ON vi (c, b);\nDROP INDEX CONCURRENTLY vi_y;",
	} {
		wg.Go(func() {
			for time.Now().Before(end) {
				if out, err := n.PSQL("postgres", "SET statement_timeout = '60s';\n"+sql); err != nil {
					t.Errorf("%.60s: %v %s", sql, err, out)
					return
				}
			}
		})
	}
	wg.Wait()
	if out, err := n.PSQL("postgres", "SELECT bt_index_check(indexrelid, true) FROM pg_index WHERE indrelid = 'vi'::regclass;"); err != nil {
		t.Errorf("bt_index_check: %v %s", err, out)
	}
	sums := "SELECT count(*), sum(a), sum(b) FROM vi WHERE a >= 0 AND b >= 0;"
	heap := n.SafePSQL("postgres", "SET enable_indexscan = off;\nSET enable_indexonlyscan = off;\nSET enable_bitmapscan = off;\n"+sums)
	for _, key := range []string{"a", "b"} {
		index := n.SafePSQL("postgres", "SET enable_seqscan = off;\nSELECT count(*), sum(a), sum(b) FROM vi WHERE "+key+" >= 0;")
		if index != heap {
			t.Errorf("by the index on %s: %s, in the heap: %s", key, index, heap)
		}
	}
}
