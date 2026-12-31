package executor

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
)

// scanRun is what a scan does that can be seen from outside.
type scanRun struct {
	rows              []string // with the ctid that lockRowsOp and joins read
	err               string
	returned, removed []int64 // statReturned and filterRemoved after each row and at the end
}

// runScan runs the first scan of a query alone, twice, the second time as a rescan. It
// closes the scan after limit rows. next, if set, is called before each row.
func runScan(t *testing.T, ctx *Context, sql string, limit int, borrow bool, next func()) (r scanRun, kernel *scanJit) {
	t.Helper()
	advanceStmtCounter(ctx)
	plan := planFor(t, ctx, sql)
	ctx.StartJit(plan)
	defer ctx.EndJit()
	scans := seqScans(mustBuildDeform(t, plan))
	if len(scans) == 0 {
		return r, nil
	}
	o := scans[0]
	o.borrowRows, o.agg = borrow, nil
	removed := int64(0)
	o.setFilterRemoveCounter(&removed)
	for range 2 {
		if err := o.Open(ctx); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		for range limit {
			if next != nil {
				next()
			}
			slot, err := o.Next()
			r.returned, r.removed = append(r.returned, o.statReturned), append(r.removed, removed)
			if err == EOF {
				break
			}
			if err != nil {
				r.err += err.Error() + "\n"
				break
			}
			_, tid, ok := o.currentTID()
			cells := make([]string, 0, len(o.cols))
			row := slot.Row()
			for c := range seqScanSurvivorWidth(o.deformBound, len(o.cols)) {
				if (o.readCols == nil || o.readCols[c]) && !row[c].IsNull() {
					d := row[c]
					cells = append(cells, fmt.Sprintf("%d:%d.%d.%d=%s", c, d.Kind, d.Scale, d.TimeSub, d.Format()))
				}
			}
			r.rows = append(r.rows, fmt.Sprint(tid, ok, o.slot.ctidBlock, o.slot.ctidOff, cells))
		}
		kernel = o.jit
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	return r, kernel
}

func forceJit(t testing.TB, ctx *Context) (on, off func()) {
	t.Cleanup(jit.ReplaceProvider(testJitProvider))
	open := jit.OpenContexts()
	t.Cleanup(func() {
		if n := jit.OpenContexts() - open; n != 0 {
			t.Errorf("%d JIT contexts left", n)
		}
	})
	return func() { ctx.JitSettings = &jit.Settings{Expressions: true, TupleDeforming: true} }, func() { ctx.JitSettings = nil }
}

// gatedProvider compiles nothing until its gate is closed.
type gatedProvider struct {
	jit.Provider
	gate chan struct{}
}

func (g *gatedProvider) Compile(p jit.Program, f jit.Flags, i *jit.Instrumentation) (jit.Code, error) {
	<-g.gate
	return g.Provider.Compile(p, f, i)
}

// kernelAfter has scans begin without a kernel and get it with the returned function, which
// is called before each row, at the call with number n. end has to be called afterwards.
func kernelAfter(t *testing.T, n int) (next, end func()) {
	t.Helper()
	g := &gatedProvider{Provider: testJitProvider, gate: make(chan struct{})}
	restore, wait, pages := jit.ReplaceProvider(g), jit.SetWaiting(false), jitScanPages
	jitScanPages = 1
	next = func() {
		if n--; n != 0 {
			return
		}
		close(g.gate)
		for jit.Compiling() > 0 {
			time.Sleep(10 * time.Microsecond)
		}
	}
	return next, func() {
		if n > 0 {
			n = 1
			next()
		}
		jitScanPages = pages
		wait()
		restore()
	}
}

// A scan with a kernel gives the same rows with the same ctid, counts the same tuples at
// the same time, and fails at the same place as one without. That is so at whatever page
// the kernel comes.
func TestJitScanAgreesWithGo(t *testing.T) {
	ctx := jitProgramFixture(t)
	on, off := forceJit(t, ctx)
	g := jitQuals{rand.New(rand.NewSource(7))}
	fixed := []string{
		"SELECT i4 FROM jq WHERE i4 + i2 > 2147483000",
		"SELECT i4 FROM jq WHERE i4 * i4 > 5",
		"SELECT i4 FROM jq WHERE i8 + i8 > 5 AND x LIKE 'q%'",
		"SELECT i4 FROM jq WHERE x LIKE 'q%' AND - i8 > 5",
		"SELECT x FROM jq WHERE n > 1 AND 10 / (i4 - 5) > 0",
		"SELECT i4 FROM jq WHERE d > to_date('2020-01-05', 'YYYY-MM-DD')",
		"SELECT i4 FROM jq WHERE i4 = 5 AND d > to_date('no', 'YYYY')",
		"SELECT n, c FROM jq",
		"SELECT * FROM jq",
		"SELECT count(*) FROM jq",
		"SELECT f FROM jq WHERE i4 > 0",
		"SELECT f FROM jq WHERE i4 > 0 AND f > 2 AND length(x) < 9",
		"SELECT i4 FROM jq WHERE length(x) < 9 AND n > 1",
		"SELECT ctid, i4 FROM jq WHERE i4 > 0",
	}
	kernels, extracting, filtering, partial, failed, late := 0, 0, 0, 0, 0, 0
	for i := range 700 {
		sql := ""
		if i < len(fixed) {
			sql = fixed[i]
		} else {
			sql = g.query()
		}
		if _, err := testPlanDeform(t, ctx, sql); err != nil {
			continue // an overflow of literals
		}
		limit, borrow := 1<<30, g.Intn(2) == 0
		if i >= len(fixed) && g.Intn(3) == 0 {
			limit = 1 + g.Intn(50)
		}
		off()
		want, _ := runScan(t, ctx, sql, limit, borrow, nil)
		on()
		seqScanDeformPoison = i%2 == 0
		var next, end func()
		isLate := i%3 == 0
		if isLate {
			next, end = kernelAfter(t, 1+g.Intn(max(len(want.rows), 1)))
		}
		got, k := runScan(t, ctx, sql, limit, borrow, next)
		if isLate {
			end()
		}
		seqScanDeformPoison = false
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s (limit %d): with JIT\n%.3000s\nwithout\n%.3000s", sql, limit, fmt.Sprint(got), fmt.Sprint(want))
		}
		if want.err != "" {
			failed++
		}
		if k == nil || !k.usable { // the second to_date; or no page came after the kernel
			continue
		}
		kernels++
		if k.p.extracts {
			extracting++
		} else {
			filtering++
		}
		if len(k.p.rest) > 0 {
			partial++
		}
		n, judged := got.returned[len(got.returned)-1], k.passed+k.rejected+k.redone
		if judged > n || judged < n && !isLate {
			t.Errorf("%s: %d passed, %d rejected, %d redone of %d", sql, k.passed, k.rejected, k.redone, n)
		}
		if judged > 0 && judged < n {
			late++
		}
	}
	off()
	t.Logf("%d kernels, %d extract, %d only filter, %d with a rest, %d came in the middle; %d errors", kernels, extracting, filtering, partial, late, failed)
	if extracting < 200 || filtering < 50 || partial < 50 || late < 50 || failed < 4 {
		t.Error("too few of a kind")
	}
}

// A rescan takes the parameters that hold then: other values, longer ones, and one that is
// not of the type of the program, with which the scan does without the kernel.
func TestJitScanRescan(t *testing.T) {
	ctx := jitProgramFixture(t)
	on, off := forceJit(t, ctx)
	values := []Datum{NewStringDatum("v1"), NewStringDatum(strings.Repeat("long", 5000)), NullDatum, NewStringDatum("v3"), NewStringDatum("v22")}
	run := func() (rows []string, used int64) {
		plan := planFor(t, ctx, "SELECT i4 FROM jq WHERE v = 'v1' AND i4 < 10")
		ctx.StartJit(plan)
		defer ctx.EndJit()
		o := seqScans(mustBuildDeform(t, plan))[0]
		at := slices.IndexFunc(o.cols, func(c catalog.Column) bool { return c.Name == "v" })
		optimizer.WalkExprDeep(o.qual, func(e optimizer.Expr) {
			if b, ok := e.(*optimizer.BinaryOp); ok {
				if c, ok := b.Left.(*optimizer.ColumnRef); ok && c.Index == at {
					b.Right = &optimizer.ExecParamRef{Type: c.Type}
				}
			}
		})
		ctx.ParamSet = []bool{true}
		for i, v := range append(values, NewIntDatum(1), NewStringDatum("v7")) {
			ctx.ParamExec = []Datum{v}
			if err := o.Open(ctx); err != nil {
				t.Fatal(err)
			}
			for n := 0; ; n++ {
				if n == 3 && i == 0 {
					break // the rescan comes in the middle of a page
				}
				slot, err := o.Next()
				if err == EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				rows = append(rows, fmt.Sprint(i, slot.Get(0).Int))
			}
			if o.jit != nil {
				if o.jit.usable != (v.Kind != KindInt) {
					t.Errorf("value %d: usable %v", i, o.jit.usable)
				}
				used = o.jit.passed
			}
		}
		if err := o.Close(); err != nil {
			t.Fatal(err)
		}
		return rows, used
	}
	off()
	want, _ := run()
	on()
	got, used := run()
	off()
	if !slices.Equal(got, want) || len(want) < 30 || used < 30 {
		t.Errorf("with JIT %d rows, %d from the kernel, without %d", len(got), used, len(want))
	}
}

// The kernel of a table without a null on its first page has no code for null bitmaps. If
// many tuples have one, the scan gets another kernel, and its rows are the same.
func TestJitScanNullsFromTheMiddle(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE late (id int, a int, t text)")
	runSQL(t, ctx, "INSERT INTO late SELECT i, CASE WHEN i < 1000 OR i % 3 = 0 THEN i END, CASE WHEN i < 1000 OR i % 5 > 0 THEN 't' || i END FROM generate_series(1, 6000) i")
	on, off := forceJit(t, ctx)
	old := jitNullTuples
	defer func() { jitNullTuples = old }()
	const sql = "SELECT id, t FROM late WHERE id % 2 = 0 AND (a > 5 OR a IS NULL)"
	off()
	want, _ := runScan(t, ctx, sql, 1<<30, true, nil)
	on()
	for _, x := range []struct {
		limit  int64
		narrow bool
	}{{1, false}, {500, false}, {1 << 40, true}} {
		jitNullTuples = x.limit
		got, k := runScan(t, ctx, sql, 1<<30, true, nil)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("limit %d: other rows", x.limit)
		}
		switch {
		case k == nil || k.narrow != x.narrow:
			t.Fatalf("limit %d: kernel %+v", x.limit, k)
		case !x.narrow && (k.redone < x.limit || k.redone > x.limit+jit.MaxRows):
			t.Errorf("limit %d: %d tuples left to Go", x.limit, k.redone)
		case x.narrow && k.redone < 2000:
			t.Errorf("only %d tuples have a null bitmap", k.redone)
		}
	}
	off()
}

// A scan is not compiled before it is worth it: at once if the table is large enough, or
// when the scans with the same program have read so many pages together.
func TestJitScanThreshold(t *testing.T) {
	ctx := jitProgramFixture(t)
	k := &scanKernels{Provider: testJitProvider}
	t.Cleanup(jit.ReplaceProvider(k))
	old := jitScanPages
	defer func() { jitScanPages = old }()
	ctx.JitSettings = &jit.Settings{Expressions: true, TupleDeforming: true}
	n, err := ctx.Pool.NBlocks(ctx.Catalog.RelFileNode(seqScans(mustBuildDeform(t, planFor(t, ctx, "SELECT i4 FROM jq")))[0].tbl))
	if err != nil || n < 4 {
		t.Fatal(n, err)
	}
	pages := int64(n)
	const once, twice = "SELECT i4 FROM jq WHERE n > 1", "SELECT i4 FROM jq WHERE n > 1 UNION ALL SELECT i4 FROM jq WHERE n > 2"
	for _, x := range []struct {
		sql       string
		threshold int64
		kernels   int64
		functions string
	}{
		{once, pages, 1, "Functions: 2"},
		{once, pages + 1, 0, ""},
		{twice, pages, 1, "Functions: 4"},
		{twice, 2 * pages, 1, "Functions: 4"},
		{twice, 2*pages + 1, 0, ""},
	} {
		jitScanPages = x.threshold
		wait := jit.SetWaiting(false)
		for _, explain := range []string{"", "ANALYZE, "} {
			k.compiled.Store(0)
			out := strings.Join(runExplainRows(t, ctx, "EXPLAIN ("+explain+"TIMING OFF) "+x.sql), "\n")
			if x.functions == "" && strings.Contains(out, "JIT") || !strings.Contains(out, x.functions) {
				t.Errorf("%s%s from %d pages of %d: want %q in\n%s", explain, x.sql, x.threshold, pages, x.functions, out)
			}
			if n := k.compiled.Load(); explain != "" && n != x.kernels || explain == "" && n != 0 {
				t.Errorf("%s%s from %d pages of %d: %d kernels", explain, x.sql, x.threshold, pages, n)
			}
		}
		wait()
	}
}

// EXPLAIN without ANALYZE counts the functions that the execution creates.
func TestJitScanExplain(t *testing.T) {
	ctx := jitProgramFixture(t)
	on, off := forceJit(t, ctx)
	defer off()
	on()
	for sql, want := range map[string]string{
		"SELECT i4 FROM jq WHERE n > 1":                         "Functions: 2",
		"SELECT i4 FROM jq":                                     "Functions: 2",
		"SELECT count(*) FROM jq":                               "Functions: 1",
		"SELECT count(*) FROM jq WHERE i4 = 1":                  "Functions: 3",
		"SELECT max(f) FROM jq":                                 "",
		"SELECT i4 FROM jq WHERE x LIKE 'a%'":                   "Functions: 2",
		"SELECT i4 FROM jq a WHERE i4 > (SELECT max(b) FROM w)": "Functions: 4",
		"SELECT f FROM jq":                                      "",
		"SELECT ctid FROM jq WHERE i4 = 1":                      "Functions: 2",
	} {
		for _, analyze := range []string{"", "ANALYZE, "} {
			out := strings.Join(runExplainRows(t, ctx, "EXPLAIN ("+analyze+"TIMING OFF) "+sql), "\n")
			if want == "" && strings.Contains(out, "JIT") || !strings.Contains(out, want) {
				t.Errorf("%s%s: want %q in\n%s", analyze, sql, want, out)
			}
		}
	}
}

// scanKernels counts the kernels for scans.
type scanKernels struct {
	jit.Provider
	compiled atomic.Int64
}

func (k *scanKernels) Compile(p jit.Program, f jit.Flags, i *jit.Instrumentation) (jit.Code, error) {
	if p.(*jit.KernelProgram).Kind == jit.KernelScan {
		k.compiled.Add(1)
	}
	return k.Provider.Compile(p, f, i)
}

// A scan is compiled at its first page, not if it has none. The partitions of a table share
// the kernel.
func TestJitScanCompiledAtFirstPage(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE pt (a int, b int) PARTITION BY RANGE (a)")
	for i := range 40 {
		runSQL(t, ctx, fmt.Sprintf("CREATE TABLE pt%d PARTITION OF pt FOR VALUES FROM (%d) TO (%d)", i, i, i+1))
	}
	runSQL(t, ctx, "INSERT INTO pt VALUES (3, 1), (5, 1), (5, 2), (7, 1)")
	k := &scanKernels{Provider: testJitProvider}
	t.Cleanup(jit.ReplaceProvider(k))
	ctx.JitSettings = &jit.Settings{Expressions: true, TupleDeforming: true}
	for _, x := range []struct {
		sql           string
		rows, kernels int
	}{
		{"SELECT a FROM pt WHERE b = 1", 3, 1},
		{"SELECT a FROM pt WHERE b = 1 LIMIT 1", 1, 1},
		{"SELECT a FROM pt WHERE b = 1 AND a = 9", 0, 0},
		{"SELECT a FROM pt", 4, 1},
	} {
		k.compiled.Store(0)
		advanceStmtCounter(ctx)
		op, err := buildStatementScoped(planFor(t, ctx, x.sql))
		if err != nil {
			t.Fatal(err)
		}
		rows, err := Run(op, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n := int(k.compiled.Load()); len(rows) != x.rows || n != x.kernels {
			t.Errorf("%s: %d rows and %d kernels, want %d and %d", x.sql, len(rows), n, x.rows, x.kernels)
		}
	}
}

// So does an aggregate, whose kernel must not be given up for these tuples, and none of
// what the first kernel has aggregated is lost.
func TestJitAggNullsFromTheMiddle(t *testing.T) {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE late (id int, a int, n numeric(9,2))")
	runSQL(t, ctx, "INSERT INTO late SELECT i, CASE WHEN i < 1000 OR i % 2 = 0 THEN i END, i / 4.0 FROM generate_series(1, 9000) i")
	k, on, off := useAggKernels(t, ctx)
	old := jitNullTuples
	defer func() { jitNullTuples = old }()
	for _, sql := range []string{
		"SELECT count(*), count(a), sum(a), sum(n), min(n), max(n), min(id), max(id) FROM late",
		"SELECT count(*), sum(id), avg(n) FROM late WHERE id * 2 > 7 AND (a > 3 OR a IS NULL)",
		"SELECT a IS NULL, count(*), sum(id), avg(n) FROM late GROUP BY 1",
	} {
		off()
		want, ok := runJitAgg(t, ctx, sql)
		if !ok {
			t.Fatal(sql)
		}
		on()
		var taken []int64
		for _, limit := range []int64{1 << 40, 200, 700, 1000, 1500} {
			jitNullTuples = limit
			k.reset()
			got, _ := runJitAgg(t, ctx, sql)
			if !slices.Equal(got, want) {
				t.Errorf("%s: limit %d: with JIT\n%s\nwithout\n%s", sql, limit, got, want)
			}
			taken = append(taken, k.taken.Load())
		}
		if slices.Min(taken[1:]) < taken[0]+2000 {
			t.Errorf("%s: %d rows from the first kernel alone, %d with a second one", sql, taken[0], taken[1:])
		}
	}
	off()
}

// Statements that differ only in their literals share a kernel, one after the other, and
// each has its own constants and settings.
func TestJitScanCache(t *testing.T) {
	ctx := jitProgramFixture(t)
	k := &scanKernels{Provider: testJitProvider}
	t.Cleanup(jit.ReplaceProvider(k))
	t.Cleanup(jit.SetCacheSize(1 << 30))
	run := func(sql string) string {
		advanceStmtCounter(ctx)
		op, err := buildStatementScoped(planFor(t, ctx, sql))
		if err != nil {
			t.Fatal(err)
		}
		rows, err := Run(op, ctx)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(rows)
	}
	for _, x := range []struct {
		sql     string
		deform  bool
		kernels int64 // so far
	}{
		{"SELECT i4 FROM jq WHERE n > 1", true, 1},
		{"SELECT i4 FROM jq WHERE n > 2", true, 1},
		{"SELECT i4 FROM jq WHERE n < 2", true, 2},
		{"SELECT i4 FROM jq WHERE n > 1.55", true, 2},
		{"SELECT i4 FROM jq WHERE i4 IN (1, 2, 3)", true, 3},
		{"SELECT i4 FROM jq WHERE i4 IN (4, 5, 7)", true, 3},
		{"SELECT i4 FROM jq WHERE i4 IN (4, 5)", true, 4},
		{"SELECT i4 FROM jq WHERE n > 1", false, 5},
		{"SELECT i4 FROM jq WHERE n > 1", true, 5},
	} {
		ctx.JitSettings = nil
		want := run(x.sql)
		ctx.JitSettings = &jit.Settings{Expressions: true, TupleDeforming: x.deform}
		if run(x.sql) != want {
			t.Errorf("%s: other rows than without JIT", x.sql)
		}
		if n := k.compiled.Load(); n != x.kernels {
			t.Errorf("%s: %d kernels so far, want %d", x.sql, n, x.kernels)
		}
	}
}
