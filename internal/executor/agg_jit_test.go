package executor

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
)

// aggKernels counts what kernels for aggregates do.
type aggKernels struct {
	jit.Provider
	compiled, calls, taken, redone atomic.Int64 // taken and redone are rows
}

func (k *aggKernels) Compile(p jit.Program, f jit.Flags, i *jit.Instrumentation) (jit.Code, error) {
	c, err := k.Provider.Compile(p, f, i)
	if err != nil || c == nil || p.(*jit.KernelProgram).Kind != jit.KernelAgg {
		return c, err
	}
	k.compiled.Add(1)
	return &aggCode{c, k}, nil
}

type aggCode struct {
	jit.Code
	k *aggKernels
}

func (c *aggCode) Call(input []byte, rows unsafe.Pointer, block []byte) int32 {
	stop := c.Code.Call(input, rows, block)
	h := (*jit.StateHeader)(unsafe.Pointer(&block[0]))
	c.k.calls.Add(1)
	c.k.taken.Add(int64(h.NSel))
	if h.Stop < h.Count {
		c.k.redone.Add(1)
	}
	return stop
}

func (k *aggKernels) reset() {
	for _, n := range []*atomic.Int64{&k.compiled, &k.calls, &k.taken, &k.redone} {
		n.Store(0)
	}
}

func useAggKernels(t testing.TB, ctx *Context) (k *aggKernels, on, off func()) {
	on, off = forceJit(t, ctx)
	k = &aggKernels{Provider: testJitProvider}
	t.Cleanup(jit.ReplaceProvider(k))
	return k, on, off
}

// runJitAgg returns the rows or the error of a query. ok is false if it cannot be planned.
func runJitAgg(t *testing.T, ctx *Context, sql string) (out []string, ok bool) {
	t.Helper()
	advanceStmtCounter(ctx)
	plan, err := testPlanDeform(t, ctx, sql)
	if err != nil {
		return nil, false
	}
	return runPlan(ctx, mustBuildDeform(t, plan), plan), true
}

func runPlan(ctx *Context, op Operator, plan optimizer.Node) (out []string) {
	rows, err := Run(&stmtCTEScopeOp{Operator: op, plan: plan}, ctx)
	if err != nil {
		return []string{"ERROR " + err.Error()}
	}
	for _, r := range rows {
		cells := make([]string, len(r))
		for i, d := range r {
			if cells[i] = "NULL"; !d.IsNull() {
				cells[i] = fmt.Sprintf("%d.%d.%d=%s", d.Kind, d.Scale, d.TimeSub, d.Format())
			}
		}
		out = append(out, strings.Join(cells, " "))
	}
	return out
}

func (g jitQuals) aggregate() string {
	agg := ""
	switch g.Intn(9) {
	case 0:
		agg = "count(*)"
	case 1:
		agg = "count(" + g.pick("n", "x", "f", "late", "ia", "i2 + 1", "1", "b") + ")"
	case 2:
		agg = g.pick("min", "max") + "(" + g.pick("d", "ts", "tz", "d2", "o") + ")"
	case 3, 4:
		agg = g.pick("sum", "avg", "min", "max") + "(" + g.pick("i2", "i4", "i8", "n", "n2", "late", "n * 2.50") + ")"
	default:
		agg = g.pick("sum", "avg", "min", "max") + "(" + g.number(g.Intn(3)) + ")"
	}
	if g.Intn(4) == 0 {
		agg += " FILTER (WHERE " + g.bool(g.Intn(2)) + ")"
	}
	return agg
}

func (g jitQuals) aggQuery() string {
	aggs := make([]string, 1+g.Intn(4))
	for i := range aggs {
		aggs[i] = g.aggregate()
	}
	conds := []string{g.pick("i4 < 2147483647", "true", "n < 1000000", "n2 IS NOT NULL")}
	for range g.Intn(3) {
		conds = append(conds, g.bool(g.Intn(2)))
	}
	return "SELECT " + strings.Join(aggs, ", ") + " FROM jq WHERE " + strings.Join(conds, " AND ")
}

// TestJitAggAgreesWithGo compares random aggregates with and without a kernel: the values
// with their scales, the errors, and what EXPLAIN ANALYZE counts.
func TestJitAggAgreesWithGo(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jb AS SELECT x AS a, x / 4.0 AS b FROM generate_series(1, 2000) x")
	k, on, off := useAggKernels(t, ctx)
	g := jitQuals{rand.New(rand.NewSource(11))}
	fixed := []string{
		"SELECT sum(a), avg(b) FROM jb WHERE a > 0",
		"SELECT count(*), sum(i4), avg(i4), min(i4), max(i4) FROM jq",
		"SELECT sum(n2), avg(n2), min(n2), max(n2), sum(n2 * (1 - n2)) FROM jq WHERE i4 > 0",
		"SELECT sum(i8), avg(i8), min(n), max(n), sum(n), avg(n) FROM jq", // beyond int64, NaN
		"SELECT count(*), sum(i4 * 2) FROM jq",                            // an error
		"SELECT min(d), max(d), min(ts), max(ts), min(tz), max(tz) FROM jq",
		"SELECT sum(CASE WHEN i4 > 0 THEN n2 ELSE 0 END), sum(CASE i2 WHEN 1 THEN 1 ELSE 0 END), sum(coalesce(i4b, 0)) FROM jq",
		"SELECT count(x), count(ia), count(f), count(i4 + i2) FROM jq WHERE i4 < 100",
		"SELECT count(*) FILTER (WHERE n > 1), sum(i4) FILTER (WHERE b), min(d) FILTER (WHERE i4 > 3), count(x) FILTER (WHERE b) FROM jq",
		"SELECT sum(i4) FROM jq WHERE i4 > 1000000 AND i4 < 0",
		"SELECT count(*) FROM jq HAVING count(*) > 3",
	}
	kernels, rows, redone, failed := 0, int64(0), int64(0), 0
	for i := range 800 {
		sql := ""
		if i < len(fixed) {
			sql = fixed[i]
		} else {
			sql = g.aggQuery()
		}
		off()
		want, ok := runJitAgg(t, ctx, sql)
		if !ok {
			continue // an overflow of literals
		}
		on()
		k.reset()
		got, _ := runJitAgg(t, ctx, sql)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: with JIT\n%s\nwithout\n%s", sql, got, want)
		}
		if k.compiled.Load() == 0 {
			if i < len(fixed) {
				t.Errorf("%s: no kernel", sql)
			}
			continue
		}
		kernels++
		rows += k.taken.Load()
		redone += k.redone.Load()
		if strings.HasPrefix(want[0], "ERROR") {
			failed++
			continue
		}
		if i%8 != 0 {
			continue
		}
		k.reset()
		explain := func(sql string) (out []string) {
			for _, line := range runExplainRows(t, ctx, "EXPLAIN (ANALYZE, TIMING OFF, SUMMARY OFF) "+sql) {
				if strings.HasPrefix(line, "JIT:") {
					break
				}
				// Go reads the value of x that is out of line even if it is not needed.
				if !strings.Contains(sql, "FROM jq") || !strings.Contains(line, "Buffers:") {
					out = append(out, line)
				}
			}
			return out
		}
		out := explain(sql)
		if k.calls.Load() == 0 {
			t.Errorf("EXPLAIN %s: no kernel", sql)
		}
		off()
		if want := explain(sql); !slices.Equal(out, want) {
			t.Fatalf("%s with JIT\n%s\nwithout\n%s", sql, strings.Join(out, "\n"), strings.Join(want, "\n"))
		}
	}
	off()
	t.Logf("%d kernels with %d rows, %d left to Go; %d errors", kernels, rows, redone, failed)
	if kernels < 500 || rows < 60000 || redone < 1000 || failed < 8 {
		t.Error("too few of a kind")
	}
}

// What the kernels for aggregates take, and what they do not.
func TestJitAggPrograms(t *testing.T) {
	ctx := jitProgramFixture(t)
	_, on, off := useAggKernels(t, ctx)
	defer off()
	on()
	numeric := catalog.Type{Name: "numeric"}
	for _, tc := range []struct{ sql, refused string }{ // "-": the aggregate does not ask
		{"SELECT count(*), sum(i4), avg(n), min(d), max(tz), count(f) FROM jq WHERE c = 'MAIL'", ""},
		{"SELECT sum(i4) FROM jq WHERE i4 > 0 AND x LIKE 'a%'", "operator LIKE"},
		{"SELECT sum(f) FROM jq", "sum of type float8"},
		{"SELECT avg(2.5::float8) FROM jq", "avg of type float8"},
		{"SELECT max(n::float4) FROM jq", "max of type float4"},
		{"SELECT max(x) FROM jq", "max of type text"},
		{"SELECT sum(iv) FROM jq", "a column of type interval"},
		{"SELECT sum(1::money) FROM jq", "sum of type money"},
		{"SELECT min(coalesce(d, d2)) FROM jq", "min of type date"},
		{"SELECT sum(n / 3) FROM jq", "operator /"},
		{"SELECT sum(n::numeric(8,1)) FROM jq", "a cast to numeric"},
		{"SELECT sum(o::int4) FROM jq", "a cast of oid to int4"},
		{"SELECT stddev(i4) FROM jq", "aggregate stddev"},
		{"SELECT bool_and(b) FROM jq", "-"},
		{"SELECT count(jq) FROM jq", "another expression"},
		{"SELECT sum((SELECT max(a) FROM w WHERE w.b = i4)) FROM jq", "a sublink"},
		{"SELECT sum((i4 * random())::int4) FROM jq", "a cast of float8 to int4"},
		{"SELECT count(DISTINCT i4) FROM jq", "-"},
		{"SELECT string_agg(v, ',' ORDER BY i4) FROM jq", "-"},
		{"SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY i4) FROM jq", "-"},
		{"SELECT i4, count(*) FROM jq GROUP BY i4", "-"},
		{"SELECT count(*) FROM jq WHERE i4 = 1 GROUP BY i4", "-"},
		{"SELECT count(*) FROM jq GROUP BY ROLLUP (i4)", "-"},
		{"SELECT sum(q) FROM (SELECT i4 AS q FROM jq OFFSET 0) s", "-"},
		{"SELECT count(*) FROM jq TABLESAMPLE SYSTEM (50)", "sample"},
	} {
		plan := planFor(t, ctx, tc.sql)
		scans := seqScans(mustBuildDeform(t, plan))
		if len(scans) == 0 {
			t.Errorf("%s: no scan", tc.sql)
			continue
		}
		o := scans[0]
		if (o.agg == nil) != (tc.refused == "-") {
			t.Errorf("%s: the scan has an aggregate: %v", tc.sql, o.agg != nil)
		}
		if o.agg == nil {
			continue
		}
		ctx.StartJit(plan)
		if err := o.Open(ctx); err != nil {
			t.Fatal(err)
		}
		taken := o.jit != nil && o.jit.p.agg
		if _, refused := planAggProgram(ctx, o.pfSlab, o.pfIdx, o.qual, o.cols, o.colInfo, o.agg); taken != (tc.refused == "") || refused != tc.refused && tc.refused != "sample" {
			t.Errorf("%s: a kernel: %v, refused for %q, want %q", tc.sql, taken, refused, tc.refused)
		}
		if err := o.Close(); err != nil {
			t.Fatal(err)
		}
		ctx.EndJit()
	}
	// A numeric parameter can have an integer, and then so has the sum.
	o := seqScans(mustBuildDeform(t, planFor(t, ctx, "SELECT sum(n) FROM jq")))[0]
	o.agg.op.plan.Aggs[0].Arg = &optimizer.ExecParamRef{Type: numeric}
	info := ctx.resolveColTypes(o.cols)
	if _, refused := planAggProgram(ctx, nil, noExpr, nil, o.cols, info, o.agg); refused != "sum of an integer or a numeric" {
		t.Errorf("a parameter: refused for %q", refused)
	}
}

// TestJitAggRescan has aggregates that run again with other parameters.
func TestJitAggRescan(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jb AS SELECT x AS a, nullif(x, 5) / 4.0 AS b, 'v' || x % 10 AS c FROM generate_series(1, 40) x")
	k, on, off := useAggKernels(t, ctx)
	for _, sql := range []string{
		"SELECT a, (SELECT sum(i8) FROM jq WHERE i4 < o.a AND i8 < 1000) FROM jb o",
		"SELECT a, (SELECT count(*) FILTER (WHERE n > o.b) FROM jq) FROM jb o",
		"SELECT a, (SELECT sum(n2 * o.b) FROM jq WHERE v = o.c) FROM jb o",
		"SELECT a, (SELECT max(d) FROM jq WHERE i4 = o.a) FROM jb o",
		"SELECT a, (SELECT sum(i4 + 2147483600) FROM jq WHERE i4 = o.a) FROM jb o", // an error
	} {
		off()
		want, ok := runJitAgg(t, ctx, sql)
		on()
		k.reset()
		got, _ := runJitAgg(t, ctx, sql)
		off()
		if !ok || !slices.Equal(got, want) || k.compiled.Load() != 1 || k.taken.Load() == 0 || k.calls.Load() < 40 {
			t.Errorf("%s: %d kernels, %d calls, %d rows; with JIT\n%s\nwithout\n%s", sql, k.compiled.Load(), k.calls.Load(), k.taken.Load(), got, want)
		}
	}
}

// TestJitAggGivenUp has numbers that a kernel leaves to Go: with many of them it is not
// asked any more.
func TestJitAggGivenUp(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jt AS SELECT CASE WHEN x % 3 = 0 THEN 1e30 ELSE x END AS a, CASE WHEN x % 5 = 0 THEN 1e30 ELSE x END AS b FROM generate_series(1, 12000) x")
	k, on, off := useAggKernels(t, ctx)
	for col, all := range map[string]bool{"a": false, "b": true} {
		sql := "SELECT count(*), sum(" + col + "), max(" + col + ") FROM jt"
		off()
		want, _ := runJitAgg(t, ctx, sql)
		on()
		k.reset()
		got, _ := runJitAgg(t, ctx, sql)
		off()
		if n := k.taken.Load() + k.redone.Load(); !slices.Equal(got, want) || (n == 12000) != all || n < 3000 {
			t.Errorf("%s: %d rows for the kernel, %s, want %s", sql, n, got, want)
		}
	}
}

// hooked calls f whenever the executor looks for a cancel request: at each page and for
// each row that the aggregate gets.
type hooked struct {
	context.Context
	f func()
}

func (h hooked) Err() error {
	h.f()
	return nil
}

// TestJitAggSwitches has the scan change between the kernel and Go, at pages and within
// them, or get the kernel at a later page.
func TestJitAggSwitches(t *testing.T) {
	ctx := jitProgramFixture(t)
	// Of equal numbers the last one is the minimum, with its scale.
	runSQL(t, ctx, "CREATE TABLE jt AS SELECT x AS i, round(1::numeric, x * 7 % 5) AS n FROM generate_series(1, 3000) x")
	k, on, off := useAggKernels(t, ctx)
	g := jitQuals{rand.New(rand.NewSource(13))}
	defer func(old context.Context) { ctx.Ctx = old }(ctx.Ctx)
	defer func(p jit.Provider) { testJitProvider = p }(testJitProvider)
	testJitProvider = k // for kernelAfter
	runs, switches, taken, late := 0, 0, int64(0), 0
	for i := range 600 {
		sql := g.aggQuery()
		if i%4 == 0 {
			sql = fmt.Sprintf("SELECT min(n), max(n), sum(n) FROM jt WHERE i < %d", 1000+g.Intn(2000))
		}
		off()
		ctx.Ctx = nil
		want, ok := runJitAgg(t, ctx, sql)
		if !ok {
			continue
		}
		on()
		advanceStmtCounter(ctx)
		plan := planFor(t, ctx, sql)
		op := mustBuildDeform(t, plan)
		scans, in := seqScans(op), 0
		if len(scans) == 0 {
			continue // the qual is false
		}
		ctx.Ctx = hooked{context.Background(), func() {
			if s := scans[0].jit; s != nil && s.state != nil && g.Intn(8) == 0 {
				s.usable = !s.usable
				in++
			}
		}}
		end := func() {}
		if i%3 == 0 {
			var next func()
			next, end = kernelAfter(t, 1+g.Intn(200))
			ctx.Ctx = hooked{context.Background(), next}
		}
		k.reset()
		got := runPlan(ctx, op, plan)
		if k.taken.Load() > 0 && i%3 == 0 {
			late++
		}
		end()
		if !slices.Equal(got, want) {
			t.Fatalf("%s: with JIT\n%s\nwithout\n%s", sql, got, want)
		}
		if in > 0 {
			runs, switches, taken = runs+1, switches+in, taken+k.taken.Load()
		}
	}
	off()
	t.Logf("%d runs, %d switches, %d rows from kernels; %d kernels came later", runs, switches, taken, late)
	if runs < 200 || switches < 2000 || taken < 10000 || late < 50 {
		t.Error("too few switches")
	}
}
