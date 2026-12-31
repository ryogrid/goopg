package executor

import (
	"fmt"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// testJitProvider makes the kernels of the tests. scripts/jit-gate.sh runs them with that
// of jit/llvmjit too.
var testJitProvider jit.Provider = jit.Interpreter{}

// joinKernels counts the kernels for joins.
type joinKernels struct {
	jit.Provider
	compiled atomic.Int64
}

func (k *joinKernels) Compile(p jit.Program, f jit.Flags, i *jit.Instrumentation) (jit.Code, error) {
	if p.(*jit.KernelProgram).Kind == jit.KernelJoin {
		k.compiled.Add(1)
	}
	return k.Provider.Compile(p, f, i)
}

// useJoinKernels has the joins of nested loops compiled after the given number of pairs.
func useJoinKernels(t testing.TB, pairs int64) *joinKernels {
	k := &joinKernels{Provider: testJitProvider}
	t.Cleanup(jit.ReplaceProvider(k))
	old := nlJitPairs
	nlJitPairs = pairs
	t.Cleanup(func() { nlJitPairs = old })
	return k
}

var jqColumn = regexp.MustCompile(`\b(i2|i4|i8|n|n2|n3|i4b|late|late2|c|c1|v|x|d|d2|ts|tz|b|f|ia|u|nm|o)\b`)

// ofPair makes a condition on jq one on two of them, o and i.
func (g jitQuals) ofPair(cond string) string {
	parts := strings.Split(cond, "'")
	for k := 0; k < len(parts); k += 2 {
		parts[k] = jqColumn.ReplaceAllStringFunc(parts[k], func(c string) string { return g.pick("o.", "i.") + c })
	}
	return strings.Join(parts, "'")
}

func (g jitQuals) join() string {
	conds := make([]string, 1+g.Intn(3))
	for i := range conds {
		conds[i] = g.ofPair(g.bool(g.Intn(3)))
	}
	switch g.Intn(4) {
	case 0:
		// Some fail only for the last outer rows, when there is a kernel.
		conds = append(conds, g.pick("i.f + o.f > 2", "10 / (o.i4 - i.i4) >= 0", "10 / (o.i4 - 5) < 1000 + i.i4", "o.i4 + 1 > i.i4", "length(o.x || i.x) < 9"))
	case 1:
		conds = append([]string{g.pick("o.i4 < i.i4", "o.c <> i.c", "o.n >= i.n")}, conds...)
	}
	on := strings.Join(conds, " AND ")
	sql := ""
	switch kind := g.pick("JOIN", "JOIN", "LEFT JOIN", "RIGHT JOIN", "FULL JOIN", "EXISTS", "NOT EXISTS", "IS NULL"); kind {
	case "EXISTS", "NOT EXISTS":
		sql = "SELECT o.i4, o.n, o.c FROM jo o WHERE " + kind + " (SELECT 1 FROM js i WHERE " + on + ")"
	case "IS NULL":
		sql = "SELECT o.i4, o.n, o.c FROM jo o LEFT JOIN js i ON " + on + " WHERE i.k IS NULL"
	default:
		sql = "SELECT " + g.pick("o.i4, o.c, o.ts, i.i4, i.n, i.late2", "o.i4, i.i4, i.n", "left(o.x, 9), length(i.x), o.k, i.k", "count(*)") + " FROM jo o " + kind + " js i ON " + on
	}
	if g.Intn(5) == 0 {
		sql += fmt.Sprintf(" LIMIT %d", 1+g.Intn(60))
	}
	return sql
}

// runJoin returns the rows of a query, up to its error if there is one, and what EXPLAIN
// ANALYZE counts, with the number of kernels that each of the two has compiled. The rows
// are nil if the query cannot be planned.
func runJoin(t *testing.T, ctx *Context, k *joinKernels, sql string) (out []string, kernels [2]int64) {
	t.Helper()
	ps := optimizer.DefaultPlannerSettings()
	ps.EnableHashJoin, ps.EnableMergeJoin = false, false
	for i, prefix := range []string{"", "EXPLAIN (ANALYZE, TIMING OFF, BUFFERS OFF) "} {
		advanceStmtCounter(ctx)
		stmts, err := parser.Parse(prefix + sql)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := optimizer.PlanWithSettings(stmts[0], ctx.Catalog, ps)
		if err != nil {
			return nil, kernels
		}
		op, err := buildStatementScoped(plan) // it starts the JIT
		if err != nil {
			t.Fatal(err)
		}
		start := k.compiled.Load()
		var rows []Row
		err = op.Open(ctx)
		for err == nil {
			var slot TupleSlot
			if slot, err = op.Next(); err == nil {
				rows = append(rows, slot.Materialize().Row())
			}
		}
		if closeErr := op.Close(); err == EOF && closeErr != nil {
			err = closeErr
		}
		kernels[i] = k.compiled.Load() - start
		for _, line := range renderRows(rows) {
			if strings.Contains(line, "JIT:") {
				break
			}
			if !strings.Contains(line, "ing Time: ") && !strings.Contains(line, "Execution Time: ") {
				out = append(out, line)
			}
		}
		if err != EOF {
			return append(out, "ERROR "+err.Error()), kernels
		}
	}
	return out, kernels
}

func joinFixture(t *testing.T) *Context {
	ctx := jitProgramFixture(t)
	runSQL(t, ctx, "CREATE TABLE jo AS SELECT * FROM jq WHERE i4 % 9 = 1 OR n > 1000 OR n = 'NaN' OR u IS NULL AND late <> 4")
	runSQL(t, ctx, "CREATE TABLE js AS SELECT * FROM jq WHERE i4 % 5 = 1 OR n > 1000 OR n = 'NaN' OR u IS NULL")
	for _, table := range []string{"jo", "js"} {
		runSQL(t, ctx, "ALTER TABLE "+table+" ADD COLUMN k int DEFAULT 1")
	}
	return ctx
}

// TestJitJoinAgreesWithGo compares random joins with and without a kernel: the rows in
// their order, the errors, and the counts of EXPLAIN ANALYZE.
func TestJitJoinAgreesWithGo(t *testing.T) {
	ctx := joinFixture(t)
	k := useJoinKernels(t, 0)
	nlFilterDisabled = true // a kernel for each join, also with an equality
	defer func() { nlFilterDisabled = false }()
	g := jitQuals{rand.New(rand.NewSource(3))}
	joins, failed, failedInKernel := 0, 0, 0
	for range 900 {
		sql := g.join()
		ctx.JitSettings = nil
		want, _ := runJoin(t, ctx, k, sql)
		if want == nil {
			continue // an overflow of literals, or a FULL JOIN that no method can do
		}
		ctx.JitSettings = &jit.Settings{Expressions: true, TupleDeforming: true}
		got, kernels := runJoin(t, ctx, k, sql)
		if !slices.Equal(got, want) {
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			t.Fatalf("%s: line %d of %d and %d: with JIT\n%s\nwithout\n%s", sql, i, len(got), len(want),
				strings.Join(got[i:min(i+9, len(got))], "\n"), strings.Join(want[i:min(i+9, len(want))], "\n"))
		}
		isError := strings.HasPrefix(want[len(want)-1], "ERROR")
		if kernels[0] != kernels[1] && !isError {
			t.Errorf("%s: %d kernels, with EXPLAIN ANALYZE %d", sql, kernels[0], kernels[1])
		}
		if kernels[0] > 0 {
			joins++
		}
		if isError {
			failed++
			if kernels[0] > 0 {
				failedInKernel++
			}
		}
	}
	t.Logf("%d joins with a kernel, %d errors, %d of them with a kernel", joins, failed, failedInKernel)
	if joins < 150 || failed < 10 || failedInKernel < 5 {
		t.Error("too few of a kind")
	}
}

// The blocks count against work_mem, and the join does without them if they do not fit.
func TestNLJitWorkMem(t *testing.T) {
	useJoinKernels(t, 0)
	const rows = 2*jit.BlockRows + 1
	c := nlFilterCase{plan: *nlJoinPlan(optimizer.JoinTypeInner, 2)}
	c.plan.Predicate = binary2(parser.OpLt, nlFilterCol(0, "int4", 0), nlFilterCol(2, "int4", 0))
	for i := range rows {
		c.inner = append(c.inner, Row{NewIntDatum(int64(i)), NullDatum})
	}
	c.outer = []Row{{NewIntDatum(rows - 3), NullDatum}, {NewIntDatum(rows - 9), NullDatum}}
	child := newMaterializeOp(&rowsOp{rows: c.inner, schema: batchSchema("r", 2)})
	if err := child.Open(&Context{}); err != nil {
		t.Fatal(err)
	}
	readAll(t, child)
	const blocks = 3 * int64(unsafe.Sizeof(jit.BlockColumn{}))
	for _, x := range []struct {
		workMem int64
		used    bool
	}{{child.buf.bytes - 1, false}, {child.buf.bytes, false}, {child.buf.bytes + blocks - 1, false}, {child.buf.bytes + blocks, true}, {0, true}} {
		c.workMem = x.workMem
		if used := c.compare(t, true); used != x.used {
			t.Errorf("used with %d bytes: %v", x.workMem, used)
		}
	}
}

// Compilation has to pay: the kernel comes after nlJitPairs pairs, and not in the first
// pass, whose rows are not in the cache yet.
func TestNLJitThreshold(t *testing.T) {
	c := nlFilterCase{plan: *nlJoinPlan(optimizer.JoinTypeInner, 2)}
	c.plan.Predicate = binary2(parser.OpLt, nlFilterCol(0, "int4", 0), nlFilterCol(2, "int4", 0))
	for i := range 100 {
		c.inner = append(c.inner, Row{NewIntDatum(int64(i)), NullDatum})
		c.outer = append(c.outer, Row{NewIntDatum(int64(i)), NullDatum})
	}
	for _, x := range []struct {
		pairs int64
		outer int
		want  int64
	}{{0, 1, 0}, {0, 2, 1}, {500, 6, 0}, {500, 7, 1}} {
		k := useJoinKernels(t, x.pairs)
		d := c
		d.outer = c.outer[:x.outer]
		if d.compare(t, true); k.compiled.Load() != x.want {
			t.Errorf("%d pairs, %d outer rows: %d kernels", x.pairs, x.outer, k.compiled.Load())
		}
	}
}

// A join that is opened again, as in a SubPlan, goes on counting, and does not ask again
// for a kernel that there cannot be.
func TestNLJitReopened(t *testing.T) {
	k := useJoinKernels(t, 500)
	inner := make([]Row, 100)
	for i := range inner {
		inner[i] = Row{NewIntDatum(int64(i)), NullDatum}
	}
	less := binary2(parser.OpLt, nlFilterCol(0, "int4", 0), nlFilterCol(2, "int4", 0))
	for _, x := range []struct {
		pred optimizer.Expr
		want int64
	}{{less, 1}, {binary2(parser.OpLt, nlFilterCol(0, "float8", 0), nlFilterCol(2, "float8", 0)), 0}} {
		plan := nlJoinPlan(optimizer.JoinTypeInner, 2)
		plan.Predicate = x.pred
		ctx := &Context{jit: jit.New(jit.PGJIT_PERFORM | jit.PGJIT_EXPR)}
		k.compiled.Store(0)
		l, r := &rowsOp{schema: nlFilterSchema(plan, 0)}, &rowsOp{schema: nlFilterSchema(plan, 2)}
		o := newJoinOp(plan, l, newMaterializeOp(r))
		for round := range 4 {
			l.rows, r.rows = inner[:4], inner
			if err := o.Open(ctx); err != nil {
				t.Fatal(err)
			}
			if never := round >= 2 && x.want == 0; (o.nlStream.jit == nil) != never {
				t.Errorf("round %d: kernel state %v", round, o.nlStream.jit)
			}
			if n := len(readAll(t, o)); n != 390 {
				t.Errorf("round %d: %d rows", round, n)
			}
			if err := o.Close(); err != nil {
				t.Fatal(err)
			}
			if want := min(int64(round), x.want); k.compiled.Load() != want {
				t.Errorf("round %d: %d kernels", round, k.compiled.Load())
			}
		}
		ctx.EndJit()
	}
}
