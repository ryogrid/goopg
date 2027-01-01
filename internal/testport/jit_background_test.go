package testport

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestJitBackground has the server compile as in production: in the background, while the
// statements run in Go, end, fail or are cancelled.
func TestJitBackground(t *testing.T) {
	c := newJitCluster(t, "jit_background", false)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	session := func(t *testing.T) jitSession {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return jitSession{t, conn}
	}
	s := session(t)
	s.must(jitScanTables)
	s.must(`CREATE TABLE big (id int, a int, n numeric, t text);
		INSERT INTO big SELECT i, i % 100, CASE WHEN i % 11 > 0 THEN i / 4.0 END, 'text ' || i % 1000 FROM generate_series(1, 60000) i;
		CREATE TABLE part (id int, a int) PARTITION BY RANGE (id);
		CREATE TABLE part1 PARTITION OF part FOR VALUES FROM (0) TO (20000);
		CREATE TABLE part2 PARTITION OF part FOR VALUES FROM (20000) TO (90000);
		INSERT INTO part SELECT id, a FROM big;
		ANALYZE`)
	queries := []string{
		"SELECT count(*), sum(id), sum(n) FROM big WHERE a < 30 AND n > 5",
		"SELECT id, n, t FROM big WHERE a = 7 AND t = 'text 7' ORDER BY id",
		"SELECT max(a) FROM big",
		"SELECT sum(a) FROM part WHERE a > 3",
		"SELECT sum(100 / (id - 59000)) FROM big WHERE a >= 0",
		"SELECT count(*) FROM (SELECT id FROM big WHERE a > 98 LIMIT 5) l",
		"SELECT (SELECT count(*) FROM big b WHERE b.a = s.k) FROM small s",
		"SELECT count(*), sum(a.id), sum(b.id) FROM (SELECT * FROM big WHERE a = 3 AND id < 30000) a JOIN js b ON a.id < b.id AND b.id > 4000 AND a.a <> b.a",
		"SELECT count(*) FROM js WHERE a = 1",
	}
	s.force(false)
	want := make([][]string, len(queries))
	for i, q := range queries {
		want[i] = s.run(q)
	}

	// EXPLAIN ANALYZE waits at its end, so it always shows the same number of functions,
	// and plain EXPLAIN knows it.
	s.force(true)
	for i, q := range queries {
		for round := range 4 {
			functions, batch := 2, 0
			switch {
			case strings.Contains(q, "FROM js WHERE"), strings.Contains(q, "/ (id"):
				functions = 0 // too small; fails
			case strings.Contains(q, "FROM part"):
				functions, batch = 4, 1
			case strings.Contains(q, "sum(n)"), strings.Contains(q, "FROM small"):
				functions = 3 // the qual, the transitions, and one that deforms
			case strings.Contains(q, "LIMIT"):
				continue // it can end before the first page is full
			case strings.Contains(q, "JOIN"):
				functions, batch = 3, 1
			}
			if _, n := s.explain(q); n != functions+batch {
				t.Errorf("%s, round %d: %d functions, want %d", q, round, n, functions+batch)
			}
			if strings.Contains(q, "JOIN") || strings.Contains(q, "/ (id") {
				continue // a plain EXPLAIN has no join kernels, and none for batches
			}
			if plain := strings.Join(s.run("EXPLAIN "+q), "\n"); strings.Contains(plain, fmt.Sprintf("Functions: %d", functions)) != (functions > 0) {
				t.Errorf("%s: want %d functions in\n%s", queries[i], functions, plain)
			}
		}
	}

	var wg sync.WaitGroup
	for g := range 8 {
		s := session(t)
		s.force(true)
		if g%2 == 0 {
			s.must("SET debug_parallel_query = on")
		}
		wg.Go(func() {
			for round := range 40 {
				i := (g + round) % len(queries)
				if round%5 == 4 {
					s.must(fmt.Sprintf("SET statement_timeout = %d", 1+round%7))
					if got := s.run(queries[i]); !slices.Equal(got, want[i]) && !strings.Contains(strings.Join(got, ""), "statement timeout") {
						t.Errorf("%s with a timeout: %.300v", queries[i], got)
					}
					s.must("RESET statement_timeout")
					continue
				}
				if got := s.run(queries[i]); !slices.Equal(got, want[i]) {
					t.Errorf("%s: with JIT\n%.500v\nwithout\n%.500v", queries[i], got, want[i])
				}
			}
		})
	}
	wg.Wait()
	if passed, rejected, _ := jitTuples(t, c); passed == 0 || rejected == 0 {
		t.Error("no kernel has run")
	}
}
