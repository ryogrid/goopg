package postmaster

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/jit/jittest"
	"github.com/goopg/goopg/internal/utils/misc"
)

func TestJitSettings(t *testing.T) {
	sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
	set := func(name, val string) {
		t.Helper()
		if err := sess.Set(name, val, false); err != nil {
			t.Fatalf("SET %s = %s: %v", name, val, err)
		}
	}
	if got := sessionLimits(sess).Jit; got != nil {
		t.Errorf("jit is on by default: %+v", got)
	}
	set("jit", "on")
	want := jit.Settings{Expressions: true, TupleDeforming: true, AboveCost: 100000, OptimizeAboveCost: 500000, InlineAboveCost: 500000}
	if got := sessionLimits(sess).Jit; got == nil || *got != want {
		t.Errorf("defaults: %+v, want %+v", got, want)
	}
	set("jit_above_cost", "-1")
	set("jit_optimize_above_cost", "0")
	set("jit_inline_above_cost", "12.5")
	set("jit_expressions", "off")
	set("jit_tuple_deforming", "off")
	set("jit_dump_bitcode", "on")
	want = jit.Settings{AboveCost: -1, InlineAboveCost: 12.5, DumpBitcode: true}
	if got := sessionLimits(sess).Jit; got == nil || *got != want {
		t.Errorf("changed: %+v, want %+v", got, want)
	}
	set("jit", "off")
	if got := sessionLimits(sess).Jit; got != nil {
		t.Errorf("jit = off: %+v", got)
	}
}

// TestJitContexts counts the plans that start a JIT context for each way of running a
// statement, and checks that all of them are released.
func TestJitContexts(t *testing.T) {
	(&jittest.Provider{}).Install(t)
	var started atomic.Int64
	t.Cleanup(jit.SetTestHook(func(*jit.Context) { started.Add(1) }))
	before := jit.OpenContexts()

	addr, _, stop := startCopyExecServer(t)
	defer stop()
	db, err := sql.Open("postgres", "host="+addrHost(addr)+" port="+addrPort(addr)+" user=postgres dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	exec := func(q string, args ...any) error {
		rows, err := conn.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for more := true; more; more = rows.NextResultSet() {
			for rows.Next() {
			}
		}
		return rows.Err()
	}
	must := func(q string) {
		t.Helper()
		if err := exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		"CREATE TABLE jt(a int, b int)",
		"INSERT INTO jt SELECT i, i FROM generate_series(1, 2000) i",
		`CREATE FUNCTION jf() RETURNS int LANGUAGE plpgsql AS $$
		DECLARE n int; BEGIN SELECT count(*) INTO n FROM jt; RETURN n; END $$`,
		`CREATE FUNCTION jerr() RETURNS int LANGUAGE plpgsql AS $$
		DECLARE n int; BEGIN SELECT sum(1 / (a - 2000)) INTO n FROM jt; RETURN n; END $$`,
		"CREATE TABLE copied(a int)",
	} {
		must(q)
	}
	if n := started.Load(); n != 0 {
		t.Fatalf("%d contexts with jit = off", n)
	}
	must("SET jit = on")
	must("SET jit_above_cost = 1")
	must("PREPARE jp(int) AS SELECT count(*) FROM jt WHERE a > $1")

	run := func(q string) func() error { return func() error { return exec(q) } }
	for _, tc := range []struct {
		name string
		run  func() error
		want int64
		err  string // part of the message
	}{
		{"simple", run("SELECT count(*) FROM jt"), 1, ""},
		{"simple, plan from the cache", run("SELECT count(*) FROM jt"), 1, ""},
		{"cheap", run("SELECT 1"), 0, ""},
		{"several statements", run("SELECT count(*) FROM jt; SELECT 1; SELECT sum(a) FROM jt"), 2, ""},
		{"extended", func() error { return exec("SELECT count(*)::text FROM jt WHERE a > $1", 5) }, 1, ""},
		{"extended, again", func() error { return exec("SELECT count(*)::text FROM jt WHERE a > $1", 6) }, 1, ""},
		{"EXECUTE", run("EXECUTE jp(5)"), 1, ""},
		{"EXECUTE, again", run("EXECUTE jp(6)"), 1, ""},
		{"EXPLAIN", run("EXPLAIN SELECT count(*) FROM jt"), 1, ""},
		{"EXPLAIN (COSTS OFF)", run("EXPLAIN (COSTS OFF) SELECT count(*) FROM jt"), 0, ""},
		{"EXPLAIN ANALYZE", run("EXPLAIN ANALYZE SELECT count(*) FROM jt"), 1, ""},
		{"EXPLAIN EXECUTE", run("EXPLAIN EXECUTE jp(5)"), 1, ""},
		{"EXPLAIN ANALYZE CREATE TABLE AS", run("EXPLAIN ANALYZE CREATE TABLE j1 AS SELECT a FROM jt"), 1, ""},
		{"CREATE TABLE AS", run("CREATE TABLE j2 AS SELECT a FROM jt"), 1, ""},
		{"CREATE MATERIALIZED VIEW", run("CREATE MATERIALIZED VIEW jm AS SELECT a FROM jt"), 1, ""},
		{"REFRESH", run("REFRESH MATERIALIZED VIEW jm"), 1, ""},
		{"UPDATE", run("UPDATE jt SET b = 0 WHERE a > 1990"), 1, ""},
		{"INSERT SELECT", run("INSERT INTO copied SELECT a FROM jt"), 1, ""},
		{"function", run("SELECT jf()"), 1, ""},
		{"function in a query", run("SELECT jf() FROM jt WHERE a < 4"), 4, ""},
		{"DO", run("DO $$ BEGIN PERFORM count(*) FROM jt; PERFORM jf(); END $$"), 2, ""},
		{"error", run("SELECT 1 / (a - 2000) FROM jt"), 1, "division by zero"},
		{"error in a function", run("SELECT jerr() FROM jt"), 2, "division by zero"},
		{"cancel", run("SET statement_timeout = 50; SELECT pg_sleep(1) FROM jt"), 1, "statement timeout"},
		{"parallel", run("SET debug_parallel_query = on; SELECT sum(a) FROM jt WHERE b >= 0"), 1, ""},
	} {
		started.Store(0)
		err := tc.run()
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.err)
		}
		if got := started.Load(); got != tc.want {
			t.Errorf("%s: %d contexts, want %d", tc.name, got, tc.want)
		}
		must("RESET debug_parallel_query")
		must("RESET statement_timeout")
		waitJitContexts(t, tc.name, before)
	}

	// A portal keeps its context until it is closed.
	for _, end := range []string{"CLOSE jc", "COMMIT", "ROLLBACK"} {
		started.Store(0)
		must("BEGIN")
		must("DECLARE jc CURSOR FOR SELECT a FROM jt")
		must("FETCH 3 FROM jc")
		if n := jit.OpenContexts() - before; started.Load() != 1 || n != 1 {
			t.Errorf("open cursor: %d contexts started, %d open", started.Load(), n)
		}
		must(end)
		waitJitContexts(t, end, before)
		_ = exec("ROLLBACK")
	}
}

func waitJitContexts(t *testing.T, name string, before int64) {
	t.Helper()
	for range 200 {
		if jit.OpenContexts() == before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: %d contexts left", name, jit.OpenContexts()-before)
}

// BenchmarkSessionJitOff is what a statement of a session pays with jit = off.
func BenchmarkSessionJitOff(b *testing.B) {
	restore := jit.ReplaceProvider(&jittest.Provider{})
	defer restore()
	sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
	ctx := executor.NewContext()
	ctx.SessionLimits = func() *executor.ExecLimits { return sessionLimits(sess) }
	for b.Loop() {
		ctx.StartJit(nil)
		ctx.EndJit()
	}
}
