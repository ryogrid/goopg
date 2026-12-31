package testport

import (
	"context"
	"database/sql"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

const jitJoinTables = `
CREATE TABLE lo (id int, a int, n numeric(12,2), d date, t text, z int);
INSERT INTO lo SELECT i, CASE WHEN i % 9 = 0 THEN NULL ELSE i * 5 END, i * 2.25, date '2001-01-01' + i, 'k' || i % 40, i % 50 - 25 FROM generate_series(1, 300) i;
CREATE TABLE hi (id int, a int, b int, n numeric(12,2), d date, t text, c char(6), z int);
INSERT INTO hi SELECT i, CASE WHEN i % 11 = 0 THEN NULL ELSE i END, i + 7, i / 4.0, date '2001-01-01' + i % 400, 'k' || i % 60, 'c' || i % 9, i % 77 FROM generate_series(1, 1500) i;
CREATE TABLE big (id int, a int);
INSERT INTO big SELECT i, i % 1000 FROM generate_series(1, 20000) i;
ANALYZE`

var jitJoinLog = regexp.MustCompile(`JIT kernel of a nested loop.* pairs=(\d+)`)

// jitPairs sums up the pairs that the kernels of joins have judged so far.
func jitPairs(t *testing.T, c *cluster.Cluster) (kernels, pairs int) {
	t.Helper()
	log, err := os.ReadFile(c.LogPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range jitJoinLog.FindAllSubmatch(log, -1) {
		n, _ := strconv.Atoi(string(m[1]))
		kernels++
		pairs += n
	}
	return kernels, pairs
}

// TestJitJoin runs nested loops with a join filter without the JIT and with it, in one
// session, and compares rows, errors and the row counts of EXPLAIN ANALYZE.
func TestJitJoin(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	c := newJitCluster(t, "jit_join", true)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s := jitSession{t, conn}
	s.must(jitJoinTables)
	s.must("SET enable_hashjoin = off; SET enable_mergejoin = off; SET max_parallel_workers_per_gather = 0")
	const none, parallel = "none", "parallel"
	for _, tc := range []struct {
		name string
		set  string
		sql  []string
		mode string // none: no kernel is expected; parallel: rows in any order, no comparison of plans
		code string // of the expected error
	}{
		{"inner", "", []string{
			"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.a BETWEEN lo.a AND lo.a + 5",
			"SELECT count(*), sum(hi.n - lo.n) FROM lo, hi WHERE hi.n > lo.n AND hi.d <= lo.d AND hi.t <> lo.t",
			"SELECT lo.id, hi.id, hi.c FROM lo JOIN hi ON (hi.t = lo.t OR hi.b = lo.a) AND hi.n < lo.n",
		}, "", ""},
		{"left", "", []string{"SELECT lo.id, hi.id FROM lo LEFT JOIN hi ON hi.a > lo.a AND hi.n < lo.n / 2"}, "", ""},
		{"right", "", []string{"SELECT lo.id, hi.id FROM lo RIGHT JOIN hi ON hi.a > lo.a AND hi.b < lo.a + 9"}, "", ""},
		{"semi", "", []string{"SELECT id FROM lo WHERE EXISTS (SELECT FROM hi WHERE hi.a > lo.a AND hi.n < lo.n - 100)"}, "", ""},
		{"anti", "", []string{
			"SELECT id FROM lo WHERE NOT EXISTS (SELECT FROM hi WHERE hi.a > lo.a AND hi.n < lo.n - 100)",
			"SELECT lo.id FROM lo LEFT JOIN hi ON hi.a > lo.a AND hi.n < lo.n - 100 WHERE hi.id IS NULL",
		}, "", ""},
		{"nulls", "", []string{
			"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.a > lo.a + 1400 OR hi.a IS NULL AND lo.a IS NULL",
			"SELECT lo.id, hi.id FROM lo JOIN hi ON (hi.a < lo.a - 1480) IS UNKNOWN AND hi.id < 40 + lo.id",
		}, "", ""},
		{"rest of a filter", "", []string{"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.a > lo.a + 1000 AND length(hi.t || lo.t) = 5"}, "", ""},
		{"division by zero in the rest", "", []string{"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.b > lo.id + 1200 AND 10 / (hi.b - 1500 + lo.id - 250) < 100"}, "", "22012"},
		{"no error behind a false condition", "", []string{"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.b > lo.id + 1000 AND hi.b <> lo.id * 5 + 1 AND 10 / (hi.b - lo.id * 5 - 1) > 1"}, "", ""},
		{"overflow", "", []string{"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.b * lo.id * 5000 > 2000000000"}, "", "22003"},
		{"limit", "", []string{
			"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.a > lo.a + 1200 LIMIT 7000",
			"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.b * lo.id * 5000 > 2000000000 LIMIT 40",
		}, "", ""},
		{"rescan", "", []string{
			"SELECT o.id, x.* FROM (SELECT * FROM lo WHERE id < 6) o, LATERAL (SELECT count(*), sum(hi.id) FROM lo JOIN hi ON hi.a + o.id > lo.a * 2 AND hi.n < o.n + lo.n) x",
			"SELECT o.id, (SELECT hi.id FROM lo JOIN hi ON hi.a > lo.a + o.a AND lo.id > o.id + 200 LIMIT 1) FROM lo o WHERE id < 20",
		}, "", ""},
		{"parallel", "SET LOCAL parallel_setup_cost = 0; SET LOCAL min_parallel_table_scan_size = 0; SET LOCAL max_parallel_workers_per_gather = 2", []string{
			"SELECT big.id, lo.id FROM big JOIN lo ON big.a > lo.a * 6 AND big.id < lo.n * 25",
			"SELECT count(*), sum(big.id) FROM big JOIN lo ON big.a > lo.a * 2 OR big.a = lo.z",
		}, parallel, ""},
		{"spilled inner side", "SET LOCAL work_mem = '64kB'", []string{
			"SELECT count(*), sum(big.id) FROM (SELECT * FROM lo WHERE id < 30) x LEFT JOIN big ON big.id < x.a AND big.a > x.id",
		}, none, ""},
		{"equality", "", []string{"SELECT lo.id, hi.id FROM lo JOIN hi ON hi.t = lo.t AND hi.a > lo.a"}, none, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := jitSession{t, conn}
			for _, q := range tc.sql {
				// The kernels and pairs are those of the query itself, not of EXPLAIN ANALYZE.
				run := func(on bool) (rows, plan []string, kernels, pairs int) {
					s.force(on)
					s.must("BEGIN; " + tc.set)
					defer s.must("ROLLBACK")
					s.must("SAVEPOINT s")
					plan, _ = s.explain(q)
					s.must("ROLLBACK TO s")
					k, p := jitPairs(t, c)
					rows = s.run(q)
					kernels, pairs = jitPairs(t, c)
					return rows, plan, kernels - k, pairs - p
				}
				before, _ := jitPairs(t, c)
				want, wantPlan, _, _ := run(false)
				if n, _ := jitPairs(t, c); n != before {
					t.Error("kernels with jit = off")
				}
				got, plan, kernels, pairs := run(true)
				t.Logf("%d rows, %d kernels, %d pairs", len(want), kernels, pairs)
				if tc.mode == parallel {
					if kernels < 2 {
						t.Errorf("%s: no kernels in parallel workers\n%s", q, strings.Join(plan, "\n"))
					}
					slices.Sort(got)
					slices.Sort(want)
					plan, wantPlan = nil, nil
				}
				if (pairs > 0) == (tc.mode == none) {
					t.Errorf("%s: %d pairs judged by kernels\n%s", q, pairs, strings.Join(plan, "\n"))
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s: with JIT %d rows\n%.2000s\nwithout %d rows\n%.2000s", q, len(got), strings.Join(got, "\n"), len(want), strings.Join(want, "\n"))
				}
				if !slices.Equal(plan, wantPlan) {
					t.Errorf("%s: with JIT\n%s\nwithout\n%s", q, strings.Join(plan, "\n"), strings.Join(wantPlan, "\n"))
				}
				last := ""
				if len(want) > 0 {
					last = want[len(want)-1]
				}
				if strings.HasPrefix(last, "ERROR "+tc.code) != (tc.code != "") || tc.code == "" && strings.HasPrefix(last, "ERROR") {
					t.Errorf("%s: %.300s", q, last)
				}
			}
		})
	}
}
