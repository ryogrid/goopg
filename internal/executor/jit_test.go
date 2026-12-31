package executor

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/jit/jittest"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// jitFixture has the table t of the reference outputs, a provider and jit = on.
func jitFixture(t *testing.T) *Context {
	t.Helper()
	(&jittest.Provider{}).Install(t)
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	for _, q := range []string{"CREATE TABLE t (a int, b int)", "INSERT INTO t SELECT i, i FROM generate_series(1, 1000) i"} {
		if err := runDDL(t, ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	ctx.JitSettings = &jit.Settings{Expressions: true, TupleDeforming: true, AboveCost: 1, OptimizeAboveCost: 1e6, InlineAboveCost: 1e6}
	before := jit.OpenContexts()
	t.Cleanup(func() {
		if n := jit.OpenContexts() - before; n != 0 {
			t.Errorf("%d JIT contexts left", n)
		}
	})
	return ctx
}

// jitFunctions has each plan compile (or, for a plain EXPLAIN, prepare) a program of five
// functions, as no operator has kernels.
func jitFunctions(t *testing.T, analyze bool) {
	t.Cleanup(jit.SetTestHook(func(j *jit.Context) {
		p := &jittest.Program{Name: "agg", Expressions: 3, Deforms: 2}
		if !analyze {
			if e, _ := j.Entry(1, 0, p); e != nil {
				e.Prepare(p)
			}
			return
		}
		_, _ = j.Compile(context.Background(), 1, 0, p)
	}))
}

var explainTimes = regexp.MustCompile(`\d+\.\d{3}\b`)

// TestExplainJIT compares with the output of PostgreSQL 18.3, from the plan on, for
// select sum(a) from t where a > 5. Only the times are masked.
func TestExplainJIT(t *testing.T) {
	const query = " SELECT sum(a) FROM t WHERE a > 5"
	const block = `JIT:
  Functions: 5
  Options: Inlining false, Optimization false, Expressions true, Deforming true
`
	const timing = `  Timing: Generation N ms (Deform N ms), Inlining N ms, Optimization N ms, Emission N ms, Total N ms
`
	for _, tc := range []struct {
		options string
		from    string // what the expected part starts with
		want    string
	}{
		{"", "JIT:", block},
		{"(SUMMARY)", "Planning Time", "Planning Time: N ms\n" + block},
		{"(COSTS OFF)", "JIT", ""},
		{"(ANALYZE)", "Planning Time", "Planning Time: N ms\n" + block + timing + "Execution Time: N ms\n"},
		{"(ANALYZE, TIMING OFF)", "Planning Time", "Planning Time: N ms\n" + block + "Execution Time: N ms\n"},
		{"(ANALYZE, SUMMARY OFF)", "JIT", block + timing},
		{"(ANALYZE, COSTS OFF)", "Planning Time", "Planning Time: N ms\nExecution Time: N ms\n"},
		{"(FORMAT JSON)", `    "JIT"`, `    "JIT": {
      "Functions": 5,
      "Options": {
        "Inlining": false,
        "Optimization": false,
        "Expressions": true,
        "Deforming": true
      }
    }
  }
]
`},
		{"(FORMAT JSON, COSTS OFF)", `    "JIT"`, ""},
		{"(ANALYZE, FORMAT JSON)", `    "Triggers"`, `    "Triggers": [
    ],
    "JIT": {
      "Functions": 5,
      "Options": {
        "Inlining": false,
        "Optimization": false,
        "Expressions": true,
        "Deforming": true
      },
      "Timing": {
        "Generation": {
          "Deform": N,
          "Total": N
        },
        "Inlining": N,
        "Optimization": N,
        "Emission": N,
        "Total": N
      }
    },
    "Execution Time": N
  }
]
`},
		{"(ANALYZE, TIMING OFF, FORMAT JSON)", `    "JIT"`, `    "JIT": {
      "Functions": 5,
      "Options": {
        "Inlining": false,
        "Optimization": false,
        "Expressions": true,
        "Deforming": true
      }
    },
    "Execution Time": N
  }
]
`},
		{"(ANALYZE, FORMAT XML)", "    <JIT>", `    <JIT>
      <Functions>5</Functions>
      <Options>
        <Inlining>false</Inlining>
        <Optimization>false</Optimization>
        <Expressions>true</Expressions>
        <Deforming>true</Deforming>
      </Options>
      <Timing>
        <Generation>
          <Deform>N</Deform>
          <Total>N</Total>
        </Generation>
        <Inlining>N</Inlining>
        <Optimization>N</Optimization>
        <Emission>N</Emission>
        <Total>N</Total>
      </Timing>
    </JIT>
    <Execution-Time>N</Execution-Time>
  </Query>
</explain>
`},
		{"(ANALYZE, FORMAT YAML)", "  JIT:", strings.ReplaceAll(`  JIT:~
    Functions: 5
    Options:~
      Inlining: false
      Optimization: false
      Expressions: true
      Deforming: true
    Timing:~
      Generation:~
        Deform: N
        Total: N
      Inlining: N
      Optimization: N
      Emission: N
      Total: N
  Execution Time: N
`, "~", " ")},
	} {
		t.Run(tc.options, func(t *testing.T) {
			ctx := jitFixture(t)
			jitFunctions(t, strings.Contains(tc.options, "ANALYZE"))
			out := strings.Join(runExplainRows(t, ctx, "EXPLAIN "+tc.options+query), "\n") + "\n"
			got := ""
			if at := strings.Index(out, tc.from); at >= 0 {
				got = explainTimes.ReplaceAllString(out[at:], "N")
			}
			if got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s\nof:\n%s", got, tc.want, out)
			}
		})
	}
}

// TestExplainJITOptions: the options are the flags of the statement, and without functions
// there is nothing to show.
func TestExplainJITOptions(t *testing.T) {
	const query = "EXPLAIN (ANALYZE, TIMING OFF) SELECT sum(a) FROM t WHERE a > 5"
	ctx := jitFixture(t)
	jitFunctions(t, true)
	ctx.JitSettings.InlineAboveCost, ctx.JitSettings.OptimizeAboveCost, ctx.JitSettings.TupleDeforming = 1, 1, false
	want := "Options: Inlining true, Optimization true, Expressions true, Deforming false"
	if got := strings.Join(runExplainRows(t, ctx, query), "\n"); !strings.Contains(got, want) {
		t.Errorf("no %q in\n%s", want, got)
	}
	for name, change := range map[string]func(s *jit.Settings){
		"jit_expressions = off": func(s *jit.Settings) { s.Expressions = false },
		"jit_above_cost = -1":   func(s *jit.Settings) { s.AboveCost = -1 },
		"a cheap plan":          func(s *jit.Settings) { s.AboveCost = 1e6 },
	} {
		s := jit.Settings{Expressions: true}
		change(&s)
		ctx.JitSettings = &s
		if got := strings.Join(runExplainRows(t, ctx, query), "\n"); strings.Contains(got, "JIT") {
			t.Errorf("%s:\n%s", name, got)
		}
	}
	ctx.JitSettings = nil
	if got := strings.Join(runExplainRows(t, ctx, query), "\n"); strings.Contains(got, "JIT") {
		t.Errorf("jit = off:\n%s", got)
	}
}

func planFor(t testing.TB, ctx *Context, sql string) optimizer.Node {
	t.Helper()
	stmts, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := optimizer.Plan(stmts[0], ctx.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// TestPlanTotalCost: the cost that decides is the one that EXPLAIN shows.
func TestPlanTotalCost(t *testing.T) {
	ctx := jitFixture(t)
	first := regexp.MustCompile(`cost=[\d.]+\.\.([\d.]+) `)
	for _, q := range []string{
		"SELECT 1",
		"SELECT 1 WHERE random() > 2",
		"SELECT a FROM t",
		"SELECT a + 1 FROM t WHERE a > 5",
		"SELECT * FROM t LIMIT 3",
		"SELECT b, count(*) FROM t GROUP BY b HAVING count(*) > 1",
		"SELECT b, sum(a) + 1 FROM t GROUP BY b ORDER BY 2",
		"SELECT DISTINCT b FROM t",
		"SELECT * FROM t x JOIN t y ON x.a = y.b WHERE x.b + y.a > 3",
		"SELECT * FROM (SELECT a, b + 1 AS c FROM t OFFSET 0) s WHERE c > 5",
		"SELECT a, (SELECT max(b) FROM t u WHERE u.a = t.a) FROM t",
		"SELECT a FROM t WHERE a > (SELECT avg(b) FROM t)",
		"WITH c AS (SELECT a FROM t) SELECT * FROM c",
		"WITH c AS MATERIALIZED (SELECT a FROM t) SELECT * FROM c WHERE a > 5",
		"WITH c AS (SELECT a FROM t) SELECT * FROM c WHERE a > 5",
		"WITH d AS (DELETE FROM t WHERE a = 1 RETURNING a) SELECT * FROM d",
		"SELECT a FROM t UNION ALL SELECT b FROM t",
		"SELECT a FROM t UNION SELECT b FROM t",
		"SELECT generate_series(1, 10)",
		"SELECT generate_series(1, a) + 1 FROM t",
		"SELECT * FROM generate_series(1, 10) g WHERE g > 3",
		"VALUES (1), (2)",
		"SELECT a, rank() OVER (ORDER BY b) FROM t",
		"UPDATE t SET b = a WHERE a > 5",
		"DELETE FROM t WHERE a > 5",
		"INSERT INTO t SELECT * FROM t",
		"INSERT INTO t VALUES (1, 2)",
	} {
		line := runExplainRows(t, ctx, "EXPLAIN "+q)[0]
		m := first.FindStringSubmatch(line)
		if m == nil {
			t.Errorf("%s: no cost in %q", q, line)
			continue
		}
		if got := fmt.Sprintf("%.2f", planTotalCost(planFor(t, ctx, q))); got != m[1] {
			t.Errorf("%s: cost %s, EXPLAIN shows %s", q, got, line)
		}
	}
}

func TestPlanTotalOfOtherPlan(t *testing.T) {
	ctx := jitFixture(t)
	a, b := planFor(t, ctx, "SELECT a FROM t"), planFor(t, ctx, "SELECT a FROM t ORDER BY b")
	total := NewPlanTotal(a)
	for range 2 {
		if got, want := total.of(a), planTotalCost(a); got != want {
			t.Errorf("cost %v, want %v", got, want)
		}
	}
	for _, x := range []*PlanTotal{nil, total} {
		if got, want := x.of(b), planTotalCost(b); got != want {
			t.Errorf("another plan: cost %v, want %v", got, want)
		}
	}
}

func TestPgJitAvailable(t *testing.T) {
	query := func(ctx *Context) (bool, error) {
		op, err := Build(planFor(t, ctx, "SELECT pg_jit_available()"))
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		if err := op.Open(ctx); err != nil {
			return false, err
		}
		rows, err := drainScan(op)
		if err != nil {
			return false, err
		}
		return rows[0][0].BoolValue(), nil
	}
	check := func(name string, ctx *Context, want bool) {
		t.Helper()
		if got, err := query(ctx); got != want || err != nil {
			t.Errorf("%s: %v, %v, want %v", name, got, err, want)
		}
	}
	ctx := jitFixture(t)
	check("on", ctx, true)
	ctx.JitSettings.AboveCost = -1
	check("jit_above_cost = -1", ctx, true)
	on := ctx.JitSettings
	ctx.JitSettings = nil
	check("off", ctx, false)
	ctx.JitSettings = on

	restore := jit.ReplaceProvider(nil)
	check("no provider", ctx, false)
	restore()

	(&jittest.Provider{InitErr: errors.New("broken")}).Install(t)
	if _, err := query(ctx); err == nil || !strings.Contains(err.Error(), "could not initialize the JIT provider: broken") {
		t.Errorf("a broken provider: %v", err)
	}
	check("after the error", ctx, false)
}

// TestExplainJITBrokenProvider: the statement that needs the provider first fails.
func TestExplainJITBrokenProvider(t *testing.T) {
	ctx := jitFixture(t)
	(&jittest.Provider{InitErr: errors.New("broken")}).Install(t)
	op, err := Build(planFor(t, ctx, "EXPLAIN SELECT a FROM t"))
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Open(ctx); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("err = %v", err)
	}
	if err := op.Open(ctx); err != nil {
		t.Errorf("the second time: %v", err)
	}
}

// TestBuiltOperators: a plain EXPLAIN reaches the operators below a Gather and in sublinks.
func TestBuiltOperators(t *testing.T) {
	ctx := jitFixture(t)
	scans := func(plan optimizer.Node) (n int) {
		for _, op := range builtOperators(plan) {
			if _, ok := op.(*seqScanOp); ok {
				n++
			}
		}
		return n
	}
	for _, tc := range []struct {
		sql  string
		want int
	}{
		{"SELECT sum(a) FROM t WHERE a > 5", 1},
		{"SELECT * FROM t WHERE a > (SELECT avg(b) FROM t)", 2},
		{"SELECT a, (SELECT max(b) FROM t u WHERE u.a = t.a + (SELECT min(a) FROM t v)) FROM t", 3},
	} {
		if got := scans(planFor(t, ctx, tc.sql)); got != tc.want {
			t.Errorf("%s: %d scans, want %d", tc.sql, got, tc.want)
		}
	}
	scan := planFor(t, ctx, "SELECT a FROM t")
	if got := scans(&optimizer.Gather{Child: scan}); got != 1 {
		t.Errorf("below a Gather: %d scans, want 1", got)
	}
}

// TestJitWorkers: the workers share the state of the leader, also after its end.
func TestJitWorkers(t *testing.T) {
	ctx := jitFixture(t)
	plan := planFor(t, ctx, "SELECT a FROM t")
	before := jit.OpenContexts()
	ctx.StartJit(plan)
	if ctx.jit == nil {
		t.Fatal("no JIT")
	}
	ctx.Ctx = context.Background()
	g := newParallelGroup(ctx)
	w := NewWorkerContext(ctx, nil, g.Context())
	if w.jit != ctx.jit || w.jitSettings() != ctx.JitSettings {
		t.Error("the worker has other JIT state than the leader")
	}
	gate, compiled := make(chan struct{}), make(chan bool, 1)
	g.Go(func(context.Context) error {
		<-gate
		k, err := w.jit.Compile(context.Background(), plan, 0, &jittest.Program{Name: "p"})
		compiled <- k != nil && err == nil
		return nil
	})
	ctx.EndJit()
	if n := jit.OpenContexts() - before; n != 1 {
		t.Errorf("%d contexts while a worker runs", n)
	}
	close(gate)
	if !<-compiled {
		t.Error("the worker has no kernel")
	}
	_ = g.Wait()
	ctx.EndJit() // nothing is left
	if n := jit.OpenContexts() - before; n != 0 {
		t.Errorf("%d contexts at the end", n)
	}
}

// TestJitWorkerFunctions: a statement in a function that a worker runs has a context of its
// own, which is the worker's to release. A panic of the leader does not wait for the worker.
func TestJitWorkerFunctions(t *testing.T) {
	ctx := jitProgramFixture(t)
	on, off := forceJit(t, ctx)
	defer off()
	on()
	ctx.Ctx = context.Background()
	outer := planFor(t, ctx, "SELECT i4 FROM jq WHERE i4 > 0")
	inner := planFor(t, ctx, "SELECT i4, n FROM jq WHERE n > 0")
	advanceStmtCounter(ctx)
	before := jit.OpenContexts()
	for _, how := range []string{"ends", "is left open", "panics"} {
		opened, resume := make(chan *jit.Context), make(chan struct{})
		var g *ParallelGroup
		rows := 0
		func() {
			defer func() { _ = recover() }()
			defer ctx.EndJit()
			ctx.StartJit(outer)
			g = newParallelGroup(ctx)
			w := NewWorkerContext(ctx, nil, g.Context())
			g.goWorker(w, func(context.Context) error {
				op, err := buildStatementScoped(inner) // as PL/pgSQL does
				if err != nil {
					return err
				}
				if err := op.Open(w); err != nil {
					return err
				}
				if _, err := op.Next(); err != nil {
					return err
				}
				opened <- op.(*stmtCTEScopeOp).state.jit
				<-resume
				if how == "panics" {
					panic("in the worker")
				}
				for err = nil; err == nil; rows++ {
					_, err = op.Next()
				}
				if err != EOF {
					return err
				}
				if how == "ends" {
					return op.Close()
				}
				return nil
			})
			if j := <-opened; j == nil {
				t.Error("the function's statement has no context")
			}
			panic("in the leader")
		}()
		if n := jit.OpenContexts() - before; n != 2 {
			t.Errorf("%s: %d contexts while the worker runs, want 2", how, n)
		}
		close(resume)
		if err := g.Wait(); (err != nil) != (how == "panics") {
			t.Errorf("%s: %v", how, err)
		}
		if how != "panics" && rows < 10 {
			t.Errorf("%s: %d rows", how, rows)
		}
		if n := jit.OpenContexts() - before; n != 0 {
			t.Errorf("%s: %d contexts at the end", how, n)
		}
	}
}

// BenchmarkStartJitOff is what a statement pays with jit = off.
func BenchmarkStartJitOff(b *testing.B) {
	restore := jit.ReplaceProvider(&jittest.Provider{})
	defer restore()
	ctx := NewContext()
	ctx.tempFiles = &tempFileRegistry{}
	limits := ExecLimits{}
	ctx.SessionLimits = func() *ExecLimits { return &limits }
	plan := &optimizer.Values{}
	for b.Loop() {
		ctx.StartJit(plan)
		ctx.EndJit()
	}
}

type panickingOp struct {
	Operator
	mark func()
}

func (o panickingOp) Open(*Context) error { o.mark(); panic("asked for") }

// TestJitPanic: what a panic has cut off in a function is released with the statement.
func TestJitPanic(t *testing.T) {
	ctx := jitFixture(t)
	plan := planFor(t, ctx, "SELECT a FROM t")
	before, most := jit.OpenContexts(), int64(0)
	func() {
		defer func() { _ = recover() }()
		defer ctx.EndJit()
		ctx.StartJit(plan)
		outer := ctx.jit
		op := scopeStatementCTEs(panickingOp{mark: func() {
			most = jit.OpenContexts() - before
			if ctx.jit == nil || ctx.jit == outer {
				t.Error("the inner statement has no state of its own")
			}
		}}).(*stmtCTEScopeOp)
		op.plan = plan
		defer func() {
			if ctx.jit != outer {
				t.Error("the state of the outer statement is not back")
			}
		}()
		_ = op.Open(ctx)
	}()
	if n := jit.OpenContexts() - before; most != 2 || n != 0 {
		t.Errorf("%d contexts in the function, %d left, want 2 and 0", most, n)
	}
}
