package testport

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_LimitBounds covers recompute_limits (nodeLimit.c): bounds are
// evaluated before the subplan runs, a negative one is an error, and LIMIT 0
// runs nothing, though the privileges are still checked. The results are
// PostgreSQL 18.3's.
func TestPort_LimitBounds(t *testing.T) {
	c := newCluster(t, "limitbounds")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, conn := scConn(t, c, ctx)
	defer db.Close()
	defer conn.Close()

	run := func(q string) string {
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			out = append(out, v)
		}
		if err := rows.Err(); err != nil {
			return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
		}
		return fmt.Sprint(out)
	}
	for _, q := range []string{
		"CREATE TABLE lb (a int)",
		"INSERT INTO lb SELECT generate_series(1, 200)",
		"CREATE SEQUENCE lbs",
		"CREATE ROLE lbr",
	} {
		if got := run(q); got != "[]" {
			t.Fatalf("%s: %s", q, got)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT a FROM lb LIMIT (SELECT -1)", "ERROR: LIMIT must not be negative"},
		{"SELECT a FROM lb ORDER BY a OFFSET (SELECT -1)", "ERROR: OFFSET must not be negative"},
		{"SELECT a FROM lb ORDER BY a LIMIT (SELECT 2) OFFSET (SELECT 3)", "[4 5]"},
		{"SELECT a FROM lb ORDER BY a DESC LIMIT NULL OFFSET 198", "[2 1]"},
		{"SELECT a FROM (SELECT a FROM lb UNION ALL SELECT a FROM lb) q ORDER BY a DESC LIMIT 3", "[200 200 199]"},
		// The bound of a sort that runs again changes.
		{"SELECT array(SELECT a FROM lb i ORDER BY a DESC LIMIT o.a)::text FROM lb o WHERE a < 4", "[{200} {200,199} {200,199,198}]"},
		{"SELECT nextval('lbs') FROM (SELECT a FROM lb ORDER BY 1/(a - 1) LIMIT 0) q", "[]"},
		{"SELECT nextval('lbs') FROM lb ORDER BY 1 LIMIT 0", "[]"},
		{"SELECT nextval('lbs')", "[1]"},
		{"SET ROLE lbr", "[]"},
		{"SELECT a FROM lb LIMIT 0", "ERROR: permission denied for table lb"},
		{"SELECT a FROM lb ORDER BY a LIMIT 0", "ERROR: permission denied for table lb"},
		{"RESET ROLE", "[]"},
	} {
		if got := run(tc.sql); !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s\n got %s\nwant %s", tc.sql, got, tc.want)
		}
	}
}

// TestPort_EvaluationPlace covers make_sort_input_target (planner.c) and the
// nodes that go with it: which rows the select list is computed for, how often,
// and with which values. calls counts the calls of ex and vo. The results are
// PostgreSQL 18.3's.
func TestPort_EvaluationPlace(t *testing.T) {
	c := newCluster(t, "evalplace")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, conn := scConn(t, c, ctx)
	defer db.Close()
	defer conn.Close()

	run := func(q string) string {
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
		}
		defer rows.Close()
		var out []string
		for more := true; more; more = rows.NextResultSet() {
			cols, err := rows.Columns()
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				vals, ptrs := make([]string, len(cols)), make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if err := rows.Scan(ptrs...); err != nil {
					t.Fatal(err)
				}
				out = append(out, strings.Join(vals, ","))
			}
		}
		if err := rows.Err(); err != nil {
			return "ERROR: " + strings.TrimPrefix(err.Error(), "pq: ")
		}
		return strings.Join(out, " ")
	}
	for _, q := range []string{
		"CREATE SEQUENCE cs",
		"CREATE SEQUENCE ns",
		"CREATE FUNCTION ex(i int) RETURNS int LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN PERFORM nextval('cs'); RETURN i; END $$",
		"CREATE FUNCTION vo(i int) RETURNS int LANGUAGE plpgsql VOLATILE AS $$ BEGIN PERFORM nextval('cs'); RETURN i; END $$",
		"CREATE TABLE d (g int, h int, t text)",
		"INSERT INTO d SELECT i%3, i, 't'||i FROM generate_series(1,9) i",
		"CREATE TABLE ins (n int, h int)",
		"CREATE TABLE wide (i int, s text)",
	} {
		if got := run(q); got != "" {
			t.Fatalf("%s: %s", q, got)
		}
	}
	for _, tc := range []struct{ sql, want, calls string }{
		{"SELECT vo(h) FROM d LIMIT 2 OFFSET 3", "4 5", "5"},
		{"SELECT 10/(h-1) FROM d LIMIT 2 OFFSET 2", "ERROR: division by zero", "0"},
		{"SELECT vo(h), h FROM d ORDER BY h DESC LIMIT 2", "9,9 8,8", "2"},
		{"SELECT ex(h), h FROM d ORDER BY h DESC LIMIT 2", "9,9 8,8", "2"},
		{"SELECT ex(h), h FROM d ORDER BY h DESC", "9,9 8,8 7,7 6,6 5,5 4,4 3,3 2,2 1,1", "9"},
		{"SELECT 10/(h-9), h FROM d ORDER BY h LIMIT 2", "ERROR: division by zero", "0"},
		{"SELECT vo(h) FROM d ORDER BY h LIMIT 2 OFFSET 3", "4 5", "5"},
		{"SELECT nextval('ns') n, h FROM d ORDER BY n DESC LIMIT 2", "9,9 8,8", "0"},
		{"SELECT nextval('ns'), h FROM d ORDER BY h DESC LIMIT 2", "1,9 2,8", "0"},
		{"SELECT nextval('ns') + count(*) n FROM d GROUP BY g ORDER BY n DESC LIMIT 1", "6", "0"},
		{"SELECT nextval('ns') + row_number() OVER (ORDER BY h) n FROM d ORDER BY n DESC LIMIT 2", "18 16", "0"},
		{"SELECT (SELECT nextval('ns') + d.h * 0) n FROM d ORDER BY n DESC LIMIT 2", "9 8", "0"},
		{"SELECT (SELECT vo(d.h)) n FROM d ORDER BY n LIMIT 1", "1", "9"},
		{"SELECT 10/h, g FROM d ORDER BY g DESC OFFSET 1 FETCH FIRST 1 ROW WITH TIES", "2,2 1,2", "0"},
		{"SELECT vo(h) IS NULL, g FROM d ORDER BY g FETCH FIRST 2 ROWS WITH TIES", "false,0 false,0 false,0", "4"},
		{"SELECT DISTINCT ON (g) t, vo(h) FROM d ORDER BY g, h DESC", "t9,9 t7,7 t8,8", "3"},
		{"SELECT DISTINCT ON (g) t, vo(h) FROM d ORDER BY g, h DESC LIMIT 1 OFFSET 1", "t7,7", "2"},
		{"SELECT DISTINCT ON (g, h%2) g, h FROM d ORDER BY h%2, g, h", "0,6 1,4 2,2 0,3 1,1 2,5", "0"},
		{"SELECT DISTINCT ON (g) h FROM d ORDER BY h", "ERROR: SELECT DISTINCT ON expressions must match initial ORDER BY expressions", "0"},
		{"SELECT DISTINCT ON (g) g, h FROM d ORDER BY g, h FETCH FIRST 2 ROWS WITH TIES", "0,3 1,1", "0"},
		{"SELECT DISTINCT ON (g) sum(h), g FROM d GROUP BY g, h%2 ORDER BY g, sum(h) DESC", "12,0 8,1 10,2", "0"},
		{"SELECT DISTINCT h/5 x FROM d ORDER BY x FETCH FIRST 1 ROW WITH TIES", "0", "0"},
		{"SELECT DISTINCT g FROM d ORDER BY g LIMIT (SELECT 2)", "0 1", "0"},
		{"SELECT DISTINCT vo(g) FROM d ORDER BY 1 LIMIT 1", "0", "9"},
		{"SELECT generate_series(1,2), vo(h) FROM d WHERE h < 3", "1,1 2,1 1,2 2,2", "6"},
		{"SELECT generate_series(1,2), vo(h) FROM d ORDER BY h DESC LIMIT 1", "1,9", "1"},
		{"SELECT generate_series(1,2) s, vo(h) FROM d ORDER BY 1 DESC, h LIMIT 2", "2,1 2,2", "2"},
		{"SELECT generate_series(1, h-7), h FROM d ORDER BY h LIMIT 2", "1,8 1,9", "0"},
		{"SELECT DISTINCT generate_series(1,3)%2 x FROM d ORDER BY x DESC LIMIT 1", "1", "0"},
		{"SELECT (SELECT max(e) FROM (SELECT vo(x.h) e FROM d x ORDER BY x.h LIMIT 2) q)", "2", "2"},
		{"(SELECT vo(h) FROM d ORDER BY h LIMIT 1) UNION ALL (SELECT vo(h) FROM d ORDER BY h DESC LIMIT 1)", "1 9", "2"},
		{"WITH i AS (INSERT INTO ins SELECT nextval('ns') n, h FROM d ORDER BY n DESC LIMIT 2 RETURNING n, h) SELECT * FROM i", "9,9 8,8", "0"},
		{"SELECT vo(1), ex(h) FROM d ORDER BY h DESC LIMIT 1", "1,9", "2"},
		{"SELECT vo(h) FROM d ORDER BY vo(h) + 0 LIMIT 1", "1", "10"},
		{"SELECT h, vo(h) FROM d ORDER BY h DESC LIMIT 2 FOR UPDATE", "9,9 8,8", "2"},
		{"BEGIN; DECLARE c CURSOR FOR SELECT ex(h) FROM d ORDER BY h; FETCH 1 FROM c; COMMIT", "1", "1"},
		{"BEGIN; DECLARE c CURSOR FOR SELECT h+1, vo(h) FROM d ORDER BY h; FETCH 2 FROM c; COMMIT", "2,1 3,2", "2"},
		{"SET cursor_tuple_fraction = 1; BEGIN; DECLARE c CURSOR FOR SELECT ex(h) FROM d ORDER BY h; FETCH 1 FROM c; COMMIT; RESET cursor_tuple_fraction", "1", "9"},
		{"VALUES (3), (1), (2) ORDER BY 1 LIMIT 1", "1", "0"},
		{"SELECT x::regclass FROM (VALUES (1259),(1249),(2615)) v(x) ORDER BY 1 LIMIT 2", "pg_attribute pg_class", "0"},
		{"EXPLAIN (VERBOSE, COSTS OFF) SELECT h+1, t FROM d ORDER BY t LIMIT 3", "Limit   Output: ((h + 1)), t   ->  Sort         Output: ((h + 1)), t         Sort Key: d.t         ->  Seq Scan on public.d               Output: (h + 1), t", "0"},
		{"EXPLAIN (VERBOSE, COSTS OFF) SELECT h+1 e, t FROM d ORDER BY e LIMIT 3", "Limit   Output: ((h + 1)), t   ->  Sort         Output: ((h + 1)), t         Sort Key: ((d.h + 1))         ->  Seq Scan on public.d               Output: (h + 1), t", "0"},
		{"EXPLAIN (VERBOSE, COSTS OFF) SELECT h+1, t FROM d ORDER BY g FETCH FIRST 2 ROWS WITH TIES", "Limit   Output: ((h + 1)), t, g   ->  Sort         Output: ((h + 1)), t, g         Sort Key: d.g         ->  Seq Scan on public.d               Output: (h + 1), t, g", "0"},
		{"EXPLAIN (COSTS OFF) SELECT g, count(*)+1 c FROM d GROUP BY g ORDER BY c DESC", "Sort   Sort Key: ((count(*) + 1)) DESC   ->  HashAggregate         Group Key: g         ->  Seq Scan on d", "0"},
		{"EXPLAIN (COSTS OFF) SELECT DISTINCT ON (g, h) t FROM d ORDER BY h LIMIT 2", "Limit   ->  Unique         ->  Sort               Sort Key: h, g               ->  Seq Scan on d", "0"},
		{"EXPLAIN (COSTS OFF) SELECT generate_series(1,2), h FROM d ORDER BY h LIMIT 2", "Limit   ->  ProjectSet         ->  Sort               Sort Key: h               ->  Seq Scan on d", "0"},
	} {
		run("SELECT setval('cs', 1, false), setval('ns', 1, false)")
		if got := run(tc.sql); got != tc.want && !(strings.HasPrefix(tc.want, "ERROR") && strings.HasPrefix(got, tc.want)) {
			t.Errorf("%s\n got %s\nwant %s", tc.sql, got, tc.want)
		}
		if got := run("SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM cs"); got != tc.calls {
			t.Errorf("%s: %s calls, want %s", tc.sql, got, tc.calls)
		}
	}

	// A key that is not in the list passes through the nodes above the Sort.
	if got := run("EXPLAIN (VERBOSE, COSTS OFF) SELECT vo(h) FROM d ORDER BY g, h LIMIT 2"); !strings.HasPrefix(got, "Limit   Output: (vo(h)), g, h ") {
		t.Errorf("Output of the Limit: %s", got)
	}

	// The sort keeps values computed over rows that the scan uses again.
	if got := run("INSERT INTO wide SELECT i, lpad(i::text, 6, '0') || repeat('x', 300) FROM generate_series(1, 2000) i"); got != "" {
		t.Fatal(got)
	}
	var want []string
	for i := 2000; i > 0; i-- {
		want = append(want, fmt.Sprintf("%06d", i))
	}
	for sql, want := range map[string]string{
		"SELECT substr(s, 1, 6) FROM wide ORDER BY i DESC":                    strings.Join(want, " "),
		"SELECT substr(s, 1, 6) FROM wide ORDER BY 1 DESC LIMIT 500":          strings.Join(want[:500], " "),
		"SELECT substr(s, 1, 6) FROM wide ORDER BY i DESC LIMIT 5 OFFSET 900": strings.Join(want[900:905], " "),
	} {
		if got := run(sql); got != want {
			t.Errorf("%s: wrong rows: %.120s", sql, got)
		}
	}
}
