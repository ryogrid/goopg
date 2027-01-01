package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/serverbin"
)

// newJitCluster starts a server with a JIT provider: that of the binary that
// GOOPG_TEST_BINARY names, otherwise the interpreter of internal/jit. With wait, statements
// compile what they can, and wait for it.
func newJitCluster(t *testing.T, name string, wait bool) *cluster.Cluster {
	t.Helper()
	if wait {
		t.Setenv("GOOPG_JIT_WAIT", "1")
	}
	if os.Getenv(serverbin.Env) == "" {
		t.Setenv("GOOPG_JIT_PROVIDER", "interp")
	}
	c := newCluster(t, name)
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"autovacuum = off", "log_min_messages = debug1"} {
		if err := c.AppendPostgresqlConf(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop(cluster.ShutdownFast) })
	return c
}

// jitSession runs statements and has their results as text.
type jitSession struct {
	t    *testing.T
	conn *sql.Conn
}

func (s jitSession) must(q string) {
	s.t.Helper()
	if _, err := s.conn.ExecContext(context.Background(), q); err != nil {
		s.t.Fatalf("%s: %v", q, err)
	}
}

// force turns the JIT off or on for every plan.
func (s jitSession) force(on bool) {
	s.t.Helper()
	s.must("SET jit_above_cost = 0; SET jit_inline_above_cost = 0; SET jit_optimize_above_cost = 0; SET jit = " + strconv.FormatBool(on))
}

// run returns the rows, up to the error if there is one, and the error with all its fields.
func (s jitSession) run(q string, args ...any) (out []string) {
	fail := func(err error) []string {
		var e *pq.Error
		if !errors.As(err, &e) {
			s.t.Fatalf("%s: %v", q, err)
		}
		return append(out, fmt.Sprintf("ERROR %s: %s; %s; %s; at %s; %s", e.Code, e.Message, e.Detail, e.Hint, e.Position, e.Where))
	}
	rows, err := s.conn.QueryContext(context.Background(), q, args...)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		s.t.Fatal(err)
	}
	for rows.Next() {
		vals, dest := make([]sql.NullString, len(cols)), make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			s.t.Fatal(err)
		}
		line := ""
		for _, v := range vals {
			if v.Valid {
				line += strconv.Quote(v.String) + " "
			} else {
				line += "NULL "
			}
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	return out
}

var (
	jitFunctionsLine = regexp.MustCompile(`Functions: (\d+)`)
	jitMasked        = regexp.MustCompile(`"(?:JIT:| +(?:Functions|Options|Timing): |Planning Time|Execution Time|Planning:)[^"]*" ?$| Memory Usage: \d+kB|\(cost=[^)]*\)`)
	jitKernelLog     = regexp.MustCompile(`JIT kernel of a sequential scan.* aggregates=(\d+) keys=\d+ passed=(\d+) rejected=(\d+) redone=(\d+)`)
	jitBatchLog      = regexp.MustCompile(`JIT kernel of an aggregate.* rows=(\d+)`)
)

// explain has the plan of a statement with its row counts, and how many functions the JIT
// has made for it.
func (s jitSession) explain(q string) (plan []string, functions int) {
	for _, l := range s.run("EXPLAIN (ANALYZE, TIMING OFF, BUFFERS OFF) " + q) {
		if m := jitFunctionsLine.FindStringSubmatch(l); m != nil {
			functions, _ = strconv.Atoi(m[1])
		}
		if l = jitMasked.ReplaceAllString(l, ""); l != "" {
			plan = append(plan, l)
		}
	}
	return plan, functions
}

// jitKernels is how many scans and aggregates have had a kernel so far, from the server's log.
func jitKernels(t *testing.T, c *cluster.Cluster) int {
	t.Helper()
	log, err := os.ReadFile(c.LogPath())
	if err != nil {
		t.Fatal(err)
	}
	return len(jitKernelLog.FindAllIndex(log, -1)) + len(jitBatchLog.FindAllIndex(log, -1))
}

// jitTuples sums up what the kernels have done so far, from the server's log.
func jitTuples(t *testing.T, c *cluster.Cluster) (passed, rejected, redone int) {
	t.Helper()
	passed, rejected, redone, _ = jitTuplesAggregated(t, c)
	return passed, rejected, redone
}

// jitTuplesAggregated also has how many of the passed tuples a kernel has aggregated.
func jitTuplesAggregated(t *testing.T, c *cluster.Cluster) (passed, rejected, redone, aggregated int) {
	t.Helper()
	log, err := os.ReadFile(c.LogPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range jitKernelLog.FindAllSubmatch(log, -1) {
		for i, n := range []*int{&passed, &rejected, &redone} {
			v, _ := strconv.Atoi(string(m[i+2]))
			*n += v
			if i == 0 && string(m[1]) != "0" {
				aggregated += v
			}
		}
	}
	return passed, rejected, redone, aggregated
}

// jitBatchRows is how many rows from Go kernels have aggregated so far, from the server's log.
func jitBatchRows(t *testing.T, c *cluster.Cluster) (rows int) {
	t.Helper()
	log, err := os.ReadFile(c.LogPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range jitBatchLog.FindAllSubmatch(log, -1) {
		n, _ := strconv.Atoi(string(m[1]))
		rows += n
	}
	return rows
}

const jitScanTables = `
CREATE TABLE js (id int, a int, b bigint, s smallint, n numeric(12,2), d date, ts timestamp, f float8, t text, c char(5), v varchar(20), o bool);
INSERT INTO js SELECT i, CASE WHEN i % 7 = 0 THEN NULL ELSE i % 100 END, i::bigint * 1000000007, i % 300,
  CASE WHEN i % 11 = 0 THEN NULL ELSE i / 4.0 END, date '1995-01-01' + i % 1000, timestamp '2001-02-03 04:05:06' + i * interval '1 minute',
  i / 8.0, CASE WHEN i % 13 = 0 THEN NULL ELSE 'text ' || i END, 'c' || i % 20, 'v' || i % 50, CASE WHEN i % 5 > 0 THEN i % 2 = 0 END
  FROM generate_series(1, 5000) i;
CREATE TABLE edge (id int, i int, b bigint, z int);
INSERT INTO edge SELECT i, i, i, i FROM generate_series(1, 1000) i;
INSERT INTO edge VALUES (1001, 2147483647, 9223372036854775807, 0), (1002, 5, 5, 5), (1003, 2147483647, 9223372036854775807, 0);
CREATE TABLE small (k int, name text);
INSERT INTO small VALUES (1, 'v1'), (2, 'v22'), (3, NULL), (NULL, 'v3'), (4, 'no such'), (5, repeat('v', 3000)), (1, 'v1');
CREATE TABLE toasted (id int, short text, long text, tail int);
ALTER TABLE toasted ALTER long SET STORAGE EXTERNAL;
INSERT INTO toasted SELECT i, CASE WHEN i % 3 = 0 THEN repeat('compressed ', 300) ELSE 's' || i END,
  CASE WHEN i % 4 = 0 THEN repeat('external' || i, 1000) WHEN i % 4 = 1 THEN NULL ELSE 'l' || i END, i FROM generate_series(1, 300) i;
CREATE TABLE wide (id int, n numeric);
INSERT INTO wide SELECT i, CASE i % 4 WHEN 0 THEN 123456789012345678901234567890.12 WHEN 1 THEN 'NaN' ELSE i END FROM generate_series(1, 400) i;
CREATE FUNCTION jsum(lim int) RETURNS bigint LANGUAGE plpgsql AS $$
DECLARE r record; total bigint := 0;
BEGIN
  FOR r IN SELECT a FROM js WHERE a < lim LOOP total := total + r.a; END LOOP;
  RETURN total + (SELECT count(*) FROM js WHERE id <= lim);
END $$;
CREATE FUNCTION jcount(lim int) RETURNS bigint LANGUAGE sql STABLE AS 'SELECT count(*) FROM js WHERE a < lim';
CREATE FUNCTION jfail() RETURNS bigint LANGUAGE plpgsql AS $$
BEGIN
  RETURN (SELECT sum(id) FROM edge WHERE i + 1 > 0);
EXCEPTION WHEN numeric_value_out_of_range THEN RETURN -1;
END $$;
ANALYZE`

// TestJitScan runs statements without the JIT and with it for every plan, in one session,
// and compares rows, errors and the row counts of EXPLAIN ANALYZE.
func TestJitScan(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	c := newJitCluster(t, "jit_scan", true)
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
	s.must(jitScanTables)
	s.must("SET jit = on")
	if got := s.run("SELECT pg_jit_available()"); !slices.Equal(got, []string{`"true" `}) {
		t.Fatalf("no JIT provider in the server: %v", got)
	}

	reads, explained := regexp.MustCompile("^(SELECT [^j]|EXECUTE)"), regexp.MustCompile("^(SELECT|EXECUTE|UPDATE|DELETE|INSERT)")
	for _, tc := range []struct {
		name string
		sql  []string // in one transaction, which is rolled back
		// "": each statement that only reads has kernels; "some": at least one has; "none":
		// a scan of the ctid, of a sample or of these catalogs has none; "parallel": as "", with
		// the rows in any order and without a comparison of plans; "error": no EXPLAIN
		mode string
	}{
		{"nulls", []string{
			"SELECT id, a, t FROM js WHERE a IS NULL AND t IS NOT NULL",
			"SELECT * FROM js WHERE a > 90 OR n IS NULL",
			"SELECT id FROM js WHERE NOT (a > 5 AND n > 10)",
			"SELECT id, o FROM js WHERE o IS NOT TRUE AND a = 3",
			"SELECT id FROM js WHERE a IN (1, 2, NULL)",
			"SELECT id FROM js WHERE a NOT IN (1, 2, NULL)",
			"SELECT id FROM js WHERE v = ANY ('{v1,v49}') AND o",
		}, ""},
		{"types", []string{
			"SELECT id, d, ts, f FROM js WHERE d BETWEEN date '1995-02-01' AND date '1995-02-10' AND ts < timestamp '2001-02-05'",
			"SELECT id, n, b, s FROM js WHERE n BETWEEN 100.25 AND 200 AND b > 5000000000 AND s <> 7",
			"SELECT id FROM js WHERE d >= to_date('1995-02-01', 'YYYY-MM-DD') AND d < to_date('1995-02-01', 'YYYY-MM-DD') + interval '1 month'",
			"SELECT id, c, v FROM js WHERE c = 'c7' AND v < 'v3'",
			"SELECT sum(n * 2), count(*), min(t), max(c) FROM js WHERE n > 17.5",
			"SELECT id, a + s FROM js WHERE a + s < 20",
			"SELECT id FROM js WHERE d >= to_date('no date', 'YYYY-MM-DD')",
		}, ""},
		{"without a qual", []string{"SELECT id, a, b, s, n, d, ts, t, c, v, o FROM js", "SELECT a, sum(n), max(t) FROM js GROUP BY a ORDER BY a"}, ""},
		{"no kernel", []string{"SELECT count(*) FROM js", "SELECT id FROM js WHERE t LIKE '%9'", "SELECT * FROM js"}, "some"},
		{"rest of a qual", []string{
			"SELECT id FROM js WHERE a < 50 AND t LIKE '%9'",
			"SELECT id, length(t) FROM js WHERE a < 50 AND length(t) = 8 AND n > 10",
		}, ""},
		{"overflow", []string{"SELECT id FROM edge WHERE i + 1 > 990"}, ""},
		{"overflow of bigint", []string{"SELECT id FROM edge WHERE b * 2 > 1990"}, ""},
		{"overflow behind a false condition", []string{"SELECT id FROM edge WHERE i < 1000 AND i + 1 > 990"}, ""},
		{"overflow behind a limit", []string{"SELECT id FROM edge WHERE i + 1 > 990 LIMIT 11", "SELECT id FROM edge WHERE i + 1 > 990 LIMIT 12"}, ""},
		{"division before overflow", []string{"SELECT id FROM edge WHERE 10 / (id - 500) >= 0 AND i + 1 > 0"}, "some"},
		{"overflow before division", []string{"SELECT id FROM edge WHERE i + 1 > 0 AND 10 / (z - 5) >= 0"}, ""},
		{"division after overflow in the row", []string{"SELECT id FROM edge WHERE id > 900 AND i + 1 > 0 AND 10 / z > 0"}, ""},
		{"error in the select list", []string{"SELECT id, 1000 / z FROM edge WHERE id > 990"}, ""},
		{"limit", []string{
			"SELECT id FROM js WHERE a = 5 LIMIT 3",
			"SELECT id FROM js WHERE a = 5 OFFSET 4 LIMIT 40",
			"SELECT id FROM js LIMIT 7",
			"SELECT 1 WHERE EXISTS (SELECT FROM js WHERE a = 99)",
		}, ""},
		{"rescan", []string{
			"SELECT k, (SELECT count(*) FROM js WHERE a = k) FROM small",
			"SELECT name, (SELECT min(id) FROM js WHERE v = name AND id > k) FROM small",
			"SELECT k, x.id FROM small, LATERAL (SELECT id FROM js WHERE a > k AND s = k LIMIT 5) x",
			"SELECT k, (SELECT max(js.id) FROM js, small i WHERE js.a = i.k AND js.s > small.k) FROM small",
		}, ""},
		{"rescan of a nested loop", []string{
			"SET LOCAL enable_hashjoin = off", "SET LOCAL enable_mergejoin = off", "SET LOCAL enable_material = off",
			"SELECT k, id, t FROM small JOIN js ON js.a = small.k AND js.id < 500",
			"SELECT k, id FROM small LEFT JOIN js ON js.v = small.name AND js.a > 90",
		}, ""},
		{"joins", []string{
			"SELECT count(*), sum(x.id) FROM js x JOIN js y ON x.id = y.a WHERE y.s < 100",
			"SELECT x.id, y.t FROM js x JOIN js y ON x.id = y.id WHERE y.t IS NULL AND x.n < 300",
		}, ""},
		{"cursor", []string{
			"DECLARE cur SCROLL CURSOR FOR SELECT id, t FROM js WHERE a = 17",
			"FETCH 5 FROM cur", "FETCH BACKWARD 3 FROM cur", "FETCH ABSOLUTE 20 FROM cur", "FETCH RELATIVE -4 FROM cur",
			"FETCH LAST FROM cur", "FETCH BACKWARD ALL FROM cur", "FETCH ALL FROM cur", "CLOSE cur",
			"DECLARE cur NO SCROLL CURSOR FOR SELECT id FROM edge WHERE i + 1 > 990",
			"FETCH 10 FROM cur", "FETCH 5 FROM cur",
		}, ""},
		{"current of", []string{
			"DECLARE cur CURSOR FOR SELECT id FROM js WHERE a = 17 FOR UPDATE",
			"FETCH 3 FROM cur", "UPDATE js SET t = 'here' WHERE CURRENT OF cur RETURNING id", "FETCH 1 FROM cur",
			"DELETE FROM js WHERE CURRENT OF cur RETURNING id", "SELECT id, t FROM js WHERE a = 17 AND id < 1000",
		}, "some"},
		{"generic plan", []string{
			"SET LOCAL plan_cache_mode = force_generic_plan",
			"PREPARE p(int, text) AS SELECT id, a, v FROM js WHERE a < $1 AND v = $2",
			"EXECUTE p(20, 'v1')", "EXECUTE p(99, 'v49')", "EXECUTE p(NULL, 'v1')", "EXECUTE p(5, NULL)", "EXECUTE p(50, 'a value that is longer')",
			"DEALLOCATE p",
			"PREPARE p(numeric, date) AS SELECT id FROM js WHERE n < $1 AND d >= $2",
			"EXECUTE p(20.75, '1995-01-20')", "EXECUTE p('NaN', '1997-09-25')", "EXECUTE p(1e40, 'infinity')", "EXECUTE p(4, '-infinity')",
			"DEALLOCATE p",
		}, ""},
		{"custom plan", []string{
			"SET LOCAL plan_cache_mode = force_custom_plan",
			"PREPARE p(int) AS SELECT id, a FROM js WHERE a < $1",
			"EXECUTE p(20)", "EXECUTE p(3)", "EXECUTE p(NULL)", "DEALLOCATE p",
		}, "some"},
		{"parallel", []string{
			"SET LOCAL parallel_setup_cost = 0", "SET LOCAL parallel_tuple_cost = 0", "SET LOCAL min_parallel_table_scan_size = 0",
			"SET LOCAL max_parallel_workers_per_gather = 3",
			"SELECT id, a, t FROM js WHERE a < 40 AND v > 'v2'",
			"SELECT s, sum(n), count(t) FROM js WHERE id > 10 GROUP BY s",
			"SELECT x.id, y.v FROM js x JOIN js y ON x.id = y.a WHERE y.s < 100",
			"SELECT id FROM edge WHERE i + 1 > 5000",
		}, "parallel"},
		{"alter table", []string{
			"SELECT id, a FROM edge JOIN (SELECT 1 AS a) x ON true WHERE id > 995 AND i < 2000",
			"PREPARE p AS SELECT id, i FROM edge WHERE id > 995 AND i < 2000", "EXECUTE p",
			"ALTER TABLE edge ADD w int DEFAULT 42", "ALTER TABLE edge ADD tx text DEFAULT 'fast'", "ALTER TABLE edge ADD nn int",
			"EXECUTE p",
			"INSERT INTO edge VALUES (999, 7, 7, 7, 43, 'stored', 1)",
			"SELECT * FROM edge WHERE w >= 42 AND tx <> '' AND id > 995 AND i < 2000",
			"SELECT id FROM edge WHERE nn IS NULL AND id < 5",
			"SELECT count(*), sum(w) FROM edge WHERE w = 42",
			"ALTER TABLE edge DROP COLUMN b", "EXECUTE p",
			"SELECT * FROM edge WHERE id > 995",
			"UPDATE edge SET z = z + 1 WHERE id > 997 RETURNING *",
			"SELECT * FROM edge WHERE id > 995",
			"ALTER TABLE edge ALTER i TYPE bigint", "SELECT id, i FROM edge WHERE i + 1 > 990",
			"DEALLOCATE p",
		}, ""},
		{"toast", []string{
			"SELECT id, short, long FROM toasted WHERE tail > 5",
			"SELECT id, length(long) FROM toasted WHERE id < 250",
			"SELECT id FROM toasted WHERE long = repeat('external8', 1000)",
			"SELECT id, long FROM toasted WHERE short > 's' AND long IS NOT NULL",
			"SELECT id, tail FROM toasted WHERE short = 's7' OR short = repeat('compressed ', 300)",
			"SELECT a.id, b.short, b.long FROM toasted a JOIN toasted b ON a.id = b.tail WHERE a.id > 280",
		}, ""},
		{"numeric redo", []string{
			"SELECT id, n FROM wide WHERE n > 100", "SELECT id FROM wide WHERE n = 'NaN' OR n < 10", "SELECT sum(id) FROM wide WHERE n < 1e30",
		}, ""},
		{"locks", []string{
			"SELECT id, t FROM js WHERE a = 17 AND id < 1000 FOR UPDATE",
			"SELECT id FROM js WHERE a = 17 LIMIT 3 FOR SHARE",
		}, "none"},
		{"update", []string{
			"UPDATE js SET a = a + 1, t = 'new ' || id WHERE a = 17 RETURNING id, a, t",
			"SELECT id, a, t FROM js WHERE a = 18",
			"UPDATE js SET n = small.k FROM small WHERE js.v = small.name AND js.id < 200 RETURNING js.id, n",
			"SELECT count(*), sum(n), sum(a) FROM js WHERE id > 0",
		}, "some"},
		{"delete", []string{
			"DELETE FROM js WHERE n > 1000 AND a < 50 RETURNING id",
			"SELECT count(*), sum(id) FROM js WHERE id > 0",
			"DELETE FROM js WHERE id IN (SELECT i FROM edge WHERE i < 30)",
			"SELECT id FROM js WHERE id < 40",
		}, "some"},
		{"insert select", []string{
			"INSERT INTO small SELECT id, t FROM js WHERE a = 3 RETURNING *",
			"INSERT INTO js (id, a) SELECT id + 10000, a FROM js WHERE a = 3 RETURNING id",
			"SELECT id FROM js WHERE a = 3 ORDER BY id",
		}, "some"},
		{"functions", []string{
			"SELECT jsum(50), jcount(50), jfail()",
			"SELECT k, jsum(k), jcount(k) FROM small WHERE k < 4",
		}, ""},
		{"ctid and system columns", []string{
			"SELECT ctid, id FROM js WHERE a = 17", "SELECT tableoid::regclass, xmin <> 0, id FROM js WHERE a = 17 AND id < 500",
		}, "some"},
		{"catalogs", []string{
			"SELECT relname, relkind FROM pg_class WHERE relname IN ('js', 'edge')",
			"SELECT attname, attnum FROM pg_attribute WHERE attrelid = 'js'::regclass AND attnum > 0",
			"SELECT typname, typacl FROM pg_type WHERE typlen = 4 ORDER BY 1",
		}, "none"},
		{"sample", []string{"SELECT count(*), sum(id) FROM js TABLESAMPLE SYSTEM (50) REPEATABLE (7) WHERE a > 5"}, "none"},
		{"serializable", []string{"SET TRANSACTION ISOLATION LEVEL SERIALIZABLE", "SELECT id FROM js WHERE a = 17"}, ""},
		{"aggregates", []string{
			"SELECT count(*), count(a), count(t), sum(a), avg(a), min(a), max(a) FROM js",
			"SELECT sum(b), avg(b), max(b), sum(s), min(s), sum(n), avg(n), min(n), max(n) FROM js WHERE a > 5",
			"SELECT min(d), max(d), min(ts), max(ts) FROM js WHERE o",
			"SELECT sum(n * (1 - n)), avg(n * a), sum(-n), sum(a + s) FROM js",
			"SELECT sum(CASE WHEN a > 50 THEN n ELSE 0 END), sum(CASE WHEN o THEN 1 ELSE 0 END), sum(coalesce(n, 0)), sum(a::numeric / 1) FROM js WHERE id > 5",
			"SELECT count(*) FILTER (WHERE a > 50), sum(n) FILTER (WHERE o), min(d) FILTER (WHERE t IS NULL) FROM js",
			"SELECT count(*), sum(a), avg(n), max(d) FROM js WHERE a > 1000",
			"SELECT avg(n) * 2 + sum(a) / 3 FROM js WHERE a < 20 HAVING count(*) > 5",
			"SELECT sum(x), count(y) FROM (SELECT a * 2 AS x, t AS y FROM js WHERE id < 4000 OFFSET 0) z",
		}, ""},
		{"DISTINCT, float, ORDER BY", []string{
			"SELECT count(DISTINCT a), sum(a) FROM js", "SELECT sum(f) FROM js", "SELECT string_agg(v, ',' ORDER BY id) FROM js WHERE a = 1",
			"SELECT stddev(a), sum(a) FROM js", "SELECT max(t), sum(a) FROM js", "SELECT sum(n / 3) FROM js", "SELECT count(js) FROM js WHERE a = 3",
			"SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY a) FROM js", "SELECT sum(a) FROM js WHERE t LIKE '%9'",
		}, "some"},
		{"aggregates of large numbers", []string{
			"SELECT sum(n), avg(n), min(n), max(n), count(*) FROM wide", "SELECT sum(n), max(n) FROM wide WHERE n <> 'NaN'", "SELECT sum(b)::text, avg(b) FROM edge",
			"SELECT sum(b::numeric * 1000000007) FROM js",
		}, ""},
		{"overflow in an aggregate", []string{"SELECT count(*), sum(i + 1) FROM edge"}, ""},
		{"rescan of an aggregate", []string{
			"SELECT k, (SELECT sum(n) FROM js WHERE a = k), (SELECT count(*) FROM js WHERE v = name) FROM small",
			"SELECT id, (SELECT sum(x.i + 2147482700) FROM edge x WHERE x.i < 2000 AND x.id > y.id) FROM edge y WHERE id > 940",
		}, ""},
		{"generic plan of an aggregate", []string{
			"SET LOCAL plan_cache_mode = force_generic_plan",
			"PREPARE p(int, numeric) AS SELECT count(*), sum(n + $2) FROM js WHERE a < $1",
			"EXECUTE p(20, 1.5)", "EXECUTE p(99, 1e30)", "EXECUTE p(NULL, 1)", "EXECUTE p(50, NULL)", "EXECUTE p(50, 'NaN')",
		}, ""},
		{"parallel aggregates", []string{
			"SET LOCAL parallel_setup_cost = 0", "SET LOCAL parallel_tuple_cost = 0", "SET LOCAL min_parallel_table_scan_size = 0",
			"SET LOCAL max_parallel_workers_per_gather = 3",
			"SELECT count(*), sum(a), avg(n), min(d), max(ts), sum(n) FILTER (WHERE o) FROM js WHERE id > 7",
			"SELECT sum(n), min(n), count(n) FROM wide", "SELECT sum(b)::text, avg(b) FROM edge", "SELECT sum(i + 1) FROM edge",
		}, "parallel"},
		{"grouped aggregates", []string{
			"SELECT a, count(*), sum(n), avg(b), min(d), max(ts) FROM js GROUP BY a",
			"SELECT c, v, o, count(t), sum(CASE WHEN a > 50 THEN n ELSE 0 END), sum(a) FILTER (WHERE o) FROM js WHERE id > 7 GROUP BY c, v, o",
			"SELECT t, count(*), sum(a) FROM js GROUP BY t HAVING sum(a) > 98",
			"SELECT extract(year FROM d), substr(v, 1, 2), sum(n), count(*) FROM js GROUP BY 1, 2 ORDER BY 1, 2",
			"SELECT a, s % 3, sum(n) / count(*) FROM js WHERE a < 20 GROUP BY a, s % 3",
			"SELECT n, d, count(*) FROM js WHERE id < 300 GROUP BY n, d",
			"SELECT n, count(*), max(id) FROM wide GROUP BY n",
			"SELECT long, count(*), min(id) FROM toasted WHERE tail > 5 GROUP BY long",
			"SELECT count(*), sum(cnt) FROM (SELECT ts, count(*) AS cnt FROM js GROUP BY ts) x",
			"SELECT o, sum(i + 1) FROM edge, LATERAL (SELECT i < 500 AS o) x GROUP BY o",
		}, "some"},
		{"spilled grouped aggregates", []string{
			"SET LOCAL work_mem = '64kB'", "SET LOCAL enable_sort = off",
			"CREATE TABLE skewed AS SELECT CASE WHEN id % 10 < 7 THEN id % 3 ELSE id END AS k, t, n FROM js",
			"SELECT k, count(*), sum(n), min(n) FROM skewed GROUP BY k",
			"SELECT id, t, sum(a) FROM js GROUP BY id, t",
		}, "some"},
		{"rescan of a grouped aggregate", []string{
			"SELECT k, x.* FROM small, LATERAL (SELECT s, sum(n), count(*) FROM js WHERE a > k * 20 GROUP BY s ORDER BY 2 DESC NULLS LAST, s LIMIT 3) x",
			"SELECT k, (SELECT count(*) FROM (SELECT o, sum(a) FROM js WHERE s = k GROUP BY o) x) FROM small",
		}, ""},
		{"generic plan of a grouped aggregate", []string{
			"SET LOCAL plan_cache_mode = force_generic_plan",
			"PREPARE p(int, numeric) AS SELECT o, count(*), sum(n + $2) FROM js WHERE a < $1 GROUP BY o",
			"EXECUTE p(20, 1.5)", "EXECUTE p(99, 1e30)", "EXECUTE p(NULL, 1)", "EXECUTE p(50, NULL)", "EXECUTE p(50, 'NaN')",
		}, ""},
		{"parallel grouped aggregates", []string{
			"SET LOCAL parallel_setup_cost = 0", "SET LOCAL parallel_tuple_cost = 0", "SET LOCAL min_parallel_table_scan_size = 0",
			"SET LOCAL max_parallel_workers_per_gather = 3",
			"SELECT a, count(*), sum(n), avg(b), min(d) FROM js WHERE id > 7 GROUP BY a",
			"SELECT c, v, sum(n) FILTER (WHERE o), max(ts) FROM js GROUP BY c, v",
			"SELECT id % 3, sum(n), min(n), count(n) FROM wide GROUP BY id % 3",
			"SELECT z = 0, sum(i + 1) FROM edge GROUP BY z = 0",
		}, "parallel"},
		{"batches of rows", []string{
			"SELECT y.v, count(*), sum(x.n), min(x.d), max(y.ts), sum(CASE WHEN x.a > 50 THEN y.n ELSE 0 END) FROM js x JOIN js y ON x.id = y.id + 1 GROUP BY y.v ORDER BY 1",
			"SELECT count(*), sum(x.n * (1 - y.n)), avg(x.b), count(y.t) FROM js x LEFT JOIN js y ON x.id = y.a",
			"SELECT count(*), sum(k), max(d) FROM small JOIN js ON a > k AND s < k * 9",
			"SELECT o, sum(a), min(ts) FROM js WHERE t LIKE '%9' GROUP BY o",
			"SELECT f, sum(a) FROM js WHERE id < 300 GROUP BY f",
			"SELECT sum(q), count(q) FROM (SELECT a / 3 AS q FROM js UNION ALL SELECT i FROM edge) x",
			"SELECT z = 0, sum(n), max(n) FROM (SELECT * FROM wide JOIN edge USING (id) OFFSET 0) x GROUP BY 1",
			"SELECT sum(i + 1) FROM (SELECT * FROM edge ORDER BY id OFFSET 0) x",
		}, ""},
		{"spilled batches", []string{
			"SET LOCAL work_mem = '64kB'", "SET LOCAL enable_sort = off",
			"SELECT x.id % 900, y.t IS NULL, sum(x.a), count(*) FROM js x JOIN js y ON x.id = y.id GROUP BY 1, 2",
		}, ""},
		{"rescan of batches", []string{
			"SELECT k, (SELECT sum(a + k) FROM js WHERE s = k AND t LIKE '%7%') FROM small",
			"SELECT k, x.* FROM small, LATERAL (SELECT o, sum(n), count(*) FILTER (WHERE v = name) FROM js WHERE a > k * 20 AND t LIKE '%7' GROUP BY o ORDER BY o) x",
		}, ""},
		{"generic plan of batches", []string{
			"SET LOCAL plan_cache_mode = force_generic_plan",
			"PREPARE p(int, numeric) AS SELECT o, count(*), sum(n + $2) FROM js WHERE a < $1 AND t LIKE '%7' GROUP BY o",
			"EXECUTE p(20, 1.5)", "EXECUTE p(99, 1e30)", "EXECUTE p(NULL, 1)", "EXECUTE p(50, NULL)", "EXECUTE p(50, 'NaN')",
		}, ""},
		{"parallel batches", []string{
			"SET LOCAL parallel_setup_cost = 0", "SET LOCAL parallel_tuple_cost = 0", "SET LOCAL min_parallel_table_scan_size = 0",
			"SET LOCAL max_parallel_workers_per_gather = 3",
			"SELECT y.v, count(*), sum(x.n), avg(x.b), min(x.d) FROM js x JOIN js y ON x.id = y.id GROUP BY y.v",
			"SELECT count(*), sum(x.n), max(y.ts) FROM js x JOIN js y ON x.id = y.id",
			"SELECT sum(i + 1) FROM edge JOIN js ON edge.id = js.id + 990",
		}, "parallel"},
		{"cancel", []string{
			"SET LOCAL statement_timeout = 300", "SELECT count(*) FROM js x, js y, js z WHERE x.a + y.a + z.a > 5 AND x.id > 3",
		}, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := jitSession{t, conn}
			type result struct {
				q    string
				rows []string
				plan []string
			}
			run := func(on bool) (results []result, functions int) {
				s.force(on)
				s.must("BEGIN")
				defer s.must("ROLLBACK; DEALLOCATE ALL")
				for _, q := range tc.sql {
					r := result{q: q}
					explainedKernels := false
					if explained.MatchString(q) && !strings.Contains(q, "CURRENT OF") && tc.mode != "error" {
						n := 0
						s.must("SAVEPOINT s")
						r.plan, n = s.explain(q)
						s.must("ROLLBACK TO s")
						functions += n
						explainedKernels = n > 0
						failed := strings.HasPrefix(r.plan[len(r.plan)-1], "ERROR")
						if on && n == 0 && reads.MatchString(q) && !failed && (tc.mode == "" || tc.mode == "parallel") {
							t.Errorf("%s: no kernels\n%s", q, strings.Join(r.plan, "\n"))
						}
					}
					before := jitKernels(t, c)
					r.rows = s.run(q)
					isError := len(r.rows) > 0 && strings.HasPrefix(r.rows[len(r.rows)-1], "ERROR")
					if explainedKernels && !isError && jitKernels(t, c) == before {
						t.Errorf("%s: kernels only with EXPLAIN ANALYZE", q)
					}
					if tc.mode == "parallel" {
						slices.Sort(r.rows)
						r.plan = nil
					}
					results = append(results, r)
					if isError {
						break // the transaction has ended
					}
				}
				return results, functions
			}
			passed, rejected, redone, aggregated := jitTuplesAggregated(t, c)
			batches := jitBatchRows(t, c)
			want, n := run(false)
			p, j, d := jitTuples(t, c)
			if n != 0 || p != passed || j != rejected || d != redone {
				t.Errorf("kernels with jit = off: %d functions", n)
			}
			got, _ := run(true)
			passed, rejected, redone = jitTuples(t, c)
			t.Logf("%d passed, %d rejected, %d redone", passed-p, rejected-j, redone-d)
			if used := passed+rejected+redone > p+j+d; used == (tc.mode == "none") {
				t.Errorf("kernels have run: %v", used)
			}
			if strings.Contains(tc.name, "batches") && jitBatchRows(t, c) == batches {
				t.Error("no kernel has got rows from Go")
			}
			switch _, _, _, now := jitTuplesAggregated(t, c); {
			case strings.Contains(tc.name, "aggregate") && now == aggregated:
				t.Error("no kernel has aggregated")
			case strings.HasPrefix(tc.name, "DISTINCT") && now > aggregated:
				t.Errorf("kernels have aggregated %d rows", now-aggregated)
			}
			if len(got) != len(want) {
				t.Fatalf("%d statements with JIT, %d without", len(got), len(want))
			}
			for i, w := range want {
				if !slices.Equal(got[i].rows, w.rows) {
					t.Errorf("%s: with JIT %d rows\n%.2000s\nwithout %d rows\n%.2000s", w.q, len(got[i].rows), strings.Join(got[i].rows, "\n"), len(w.rows), strings.Join(w.rows, "\n"))
				}
				if !slices.Equal(got[i].plan, w.plan) {
					t.Errorf("%s: with JIT\n%s\nwithout\n%s", w.q, strings.Join(got[i].plan, "\n"), strings.Join(w.plan, "\n"))
				}
			}
			for _, bad := range [][2]string{{"overflow", "22003"}, {"overflow of bigint", "22003"}, {"overflow in an aggregate", "22003"}, {"parallel aggregates", "22003"}, {"grouped aggregates", "22003"}, {"parallel grouped aggregates", "22003"}, {"batches of rows", "22003"}, {"parallel batches", "22003"}, {"overflow before division", "22012"}, {"division before overflow", "22012"}, {"division after overflow in the row", "22003"}, {"cancel", "57014"}} {
				last := want[len(want)-1].rows
				if tc.name == bad[0] && (len(last) == 0 || !strings.Contains(last[len(last)-1], bad[1])) {
					t.Errorf("no error %s: %.300v", bad[1], last)
				}
			}
		})
	}
	passed, rejected, redone := jitTuples(t, c)
	t.Logf("%d passed, %d rejected, %d redone", passed, rejected, redone)
	if passed == 0 || rejected == 0 || redone == 0 {
		t.Error("the kernels have not done all that they can")
	}
}

// TestJitScanExtended has one prepared statement of the extended protocol with changing
// parameters.
func TestJitScanExtended(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	c := newJitCluster(t, "jit_scan_extended", true)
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
	s.must(jitScanTables)
	const q = "SELECT id::text, a::text, n::text, v FROM js WHERE a < $1 AND v = $2 AND n < $3"
	run := func(on bool) (out []string) {
		s.force(on)
		stmt, err := conn.PrepareContext(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.Close()
		for i := range 12 {
			var name any = fmt.Sprintf("v%d", i*4)
			if i == 7 {
				name = nil
			}
			rows, err := stmt.Query(i*9, name, fmt.Sprintf("%d.5", i*150))
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var id, a, n, v string
				if err := rows.Scan(&id, &a, &n, &v); err != nil {
					t.Fatal(err)
				}
				out = append(out, fmt.Sprint(i, id, a, n, v))
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	want := run(false)
	got := run(true)
	if !slices.Equal(got, want) || len(want) == 0 {
		t.Errorf("with JIT\n%v\nwithout\n%v", got, want)
	}
	if passed, rejected, _ := jitTuples(t, c); passed == 0 || rejected == 0 {
		t.Error("no kernel has run")
	}
}
