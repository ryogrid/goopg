package executor

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
)

// The JIT state of a plan that runs: es_jit_flags and es_jit of its EState. The top-level
// statement has its state in the Context, from StartJit to EndJit. A statement inside of a
// function has a plan of its own, and so its own state, which stmtCTEScopeOp exchanges
// with the caller's like the rest of planState. Workers use that of their leader.

// StartJit decides whether plan, which is about to run, is compiled. EndJit has to follow.
func (c *Context) StartJit(plan optimizer.Node) {
	if s := c.jitSettings(); s != nil && jit.HasProvider() {
		c.startJit(plan, s)
	}
}

func (c *Context) startJit(plan optimizer.Node, s *jit.Settings) {
	switch plan.(type) {
	case *optimizer.DDL, *optimizer.Transaction, *optimizer.Utility, *optimizer.Checkpoint, *optimizer.Explain, *optimizer.Call, *optimizer.Copy:
		return // utility statements; a plan they run is started by itself
	}
	flags := s.Flags(c.PlanTotal.of(plan))
	if flags&jit.PGJIT_PERFORM == 0 {
		return
	}
	c.jit = jit.New(flags)
	if s.DumpBitcode && c.Pool != nil {
		c.jit.Dump(filepath.Join(c.Pool.Manager().DataDir(), c.backendPID()))
	}
	if c.jits != nil {
		c.jits.add(c.jit)
	}
}

// endPlanJit drops the reference of the plan that StartJit was called for, after its
// sublinks have been closed.
func (c *Context) endPlanJit() {
	if c.jit == nil {
		return
	}
	_ = c.CloseSubPlans() // done before, unless the plan has failed
	j := c.jit
	c.jit = nil
	if c.jits == nil || c.jits.remove(j) {
		j.Release()
	}
}

// EndJit ends the JIT of a top-level statement. It has to be deferred: the statements in
// functions that a panic has cut off are released here too.
func (c *Context) EndJit() {
	c.endPlanJit()
	if c.jits != nil && len(c.jits.open) > 0 {
		c.jits.releaseAll()
	}
}

// jitContexts are the contexts of the plans that one goroutine has started and not ended:
// the connection for a top-level statement, or a parallel worker for the functions that it
// runs. Only that goroutine uses it. It cannot be shared with the workers: after a panic
// the leader releases what it has without waiting for them, and a context that a worker
// has started has no other reference.
type jitContexts struct {
	open map[*jit.Context]struct{}
}

func (s *jitContexts) add(j *jit.Context) {
	if s.open == nil {
		s.open = map[*jit.Context]struct{}{}
	}
	s.open[j] = struct{}{}
}

// remove reports whether j was still there, and so is the caller's to release.
func (s *jitContexts) remove(j *jit.Context) bool {
	_, ok := s.open[j]
	delete(s.open, j)
	return ok
}

func (s *jitContexts) releaseAll() {
	open := s.open
	s.open = nil
	for j := range open {
		j.Release()
	}
}

// jitKernel is jit_compile_expr for an operator without a kernel, except that it does not
// wait for the compiler: the operator goes on with its ordinary code and asks again later.
// It starts the compilation of p, the program of e, if that is worth it now. ok is true if
// the kernel is there, or if it is nil because there will be none.
func (c *Context) jitKernel(e *jit.Entry, p jit.Program, worth bool) (k *jit.Kernel, ok bool, err error) {
	wait := jit.Waiting()
	if worth || wait {
		e.Start(p)
	}
	if wait {
		if err := jitWaitError(e.Wait(c.jitWaitContext())); err != nil {
			return nil, false, err
		}
	}
	k, ok = e.Kernel()
	return k, ok, nil
}

// waitJit waits for what is being compiled, for EXPLAIN ANALYZE: a query that is over does
// not need it any more, but which kernels are ready by then is a matter of chance.
func (c *Context) waitJit() error { return jitWaitError(c.jit.Wait(c.jitWaitContext())) }

func (c *Context) jitWaitContext() context.Context {
	if c.Ctx == nil {
		return context.Background()
	}
	return c.Ctx
}

func jitWaitError(err error) error {
	if err == nil {
		return nil
	}
	return statementCanceled(err)
}

func jitProviderError(err error) error {
	if err == nil {
		return nil
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// pgJitAvailable is pg_jit_available.
func pgJitAvailable(c *Context) (Datum, error) {
	if c == nil || c.jitSettings() == nil {
		return NewBoolDatum(false), nil
	}
	ok, err := jit.Available()
	return NewBoolDatum(ok), jitProviderError(err)
}

// jitPreparer is an operator that compiles a kernel when it runs. prepareJit builds the
// program and has it counted (jit.Entry.Prepare); the operator is not open.
type jitPreparer interface{ prepareJit(ctx *Context) error }

// prepareJit does for a plain EXPLAIN what ExecutorStart does in PostgreSQL, which has the
// functions generated, though not emitted: it asks each operator for its programs.
func (c *Context) prepareJit(plan optimizer.Node) error {
	if c.jit == nil {
		return nil
	}
	if ok, err := jit.Available(); !ok {
		return jitProviderError(err)
	}
	for _, op := range builtOperators(plan) {
		if p, ok := op.(jitPreparer); ok {
			if err := p.prepareJit(c); err != nil {
				return err
			}
		}
	}
	return nil
}

// builtOperators builds the operators of plan, with those of its sublinks and of parallel
// workers, which are otherwise built when they are needed. An operator that cannot be built
// is left out: it is not for EXPLAIN to report what cannot run.
func builtOperators(plan optimizer.Node) []Operator {
	var built []Operator
	scope := &instrumenter{table: nodeStatsTable{}, built: &built}
	for _, root := range planRoots(plan) {
		_, _ = buildNode(root, deformBoundNone, scope)
	}
	for i := 0; i < len(built); i++ { // grows
		switch op := built[i].(type) {
		case *gatherOp:
			_, _ = op.buildChild(scope)
		case *gatherMergeOp:
			_, _ = op.buildChild(scope)
		}
	}
	return built
}

// planRoots returns plan and the plans of all its sublinks.
func planRoots(plan optimizer.Node) []optimizer.Node {
	roots := []optimizer.Node{plan}
	seen := map[optimizer.Node]bool{plan: true}
	var walk func(n optimizer.Node)
	walk = func(n optimizer.Node) {
		for _, sub := range optimizer.NodeSubplans(n) {
			if sub != nil && !seen[sub] {
				seen[sub] = true
				roots = append(roots, sub)
			}
		}
		for _, k := range optimizer.PlanChildren(n) {
			if k != nil {
				walk(k)
			}
		}
	}
	for i := 0; i < len(roots); i++ { // grows
		walk(roots[i])
	}
	return roots
}

// PlanTotal keeps the total cost of a cached plan, which decides on the JIT at each
// execution and which only a walk over the plan tells. Many sessions can use it at once.
type PlanTotal struct {
	plan optimizer.Node
	bits atomic.Uint64 // of the cost, 0 if it has not been asked for
}

// NewPlanTotal returns the PlanTotal to keep with a cached plan.
func NewPlanTotal(plan optimizer.Node) *PlanTotal { return &PlanTotal{plan: plan} }

// of returns the total cost of plan, which need not be the plan of t: a Gather has been
// put on it, or it was made again.
func (t *PlanTotal) of(plan optimizer.Node) float64 {
	if t == nil || t.plan != plan {
		return planTotalCost(plan)
	}
	if bits := t.bits.Load(); bits != 0 {
		return math.Float64frombits(bits)
	}
	cost := planTotalCost(plan)
	t.bits.Store(math.Float64bits(cost))
	return cost
}

// planTotalCost is the total cost in the first line of EXPLAIN (walkPlanFiltered).
func planTotalCost(n optimizer.Node) float64 {
	if srfNeedsResultAbove(n) { // emitRootSRFResult
		set := skipProjects(n)
		_, _, total, _ := explainCostFields(set, max(1, optimizer.EstimateRows(set)))
		return total
	}
	src := topCostNode(n)
	_, _, total, _ := explainNodeCostFields(src, max(1, optimizer.EstimateRows(src)))
	return total
}

// topCostNode is the node that has the estimates for the first line of EXPLAIN, below the
// nodes that PostgreSQL does not have.
func topCostNode(n optimizer.Node) optimizer.Node {
	reg := &subPlanReg{}
	var filter optimizer.Node
	for {
		switch x := n.(type) {
		case *optimizer.CTEDMLPrefix:
			n, filter = x.Body, nil
			continue
		case *optimizer.Project:
			reg.noteResult(x)
			n = x.Child
			continue
		case *optimizer.Filter:
			if b, ok := x.Predicate.(*optimizer.BooleanConst); (!ok || !b.Value) && filter == nil {
				filter = x
			}
			n = x.Child
			continue
		case *optimizer.CTEScan:
			if filter == nil && x.Inlined() {
				n = x.Child
				continue
			}
		}
		if filter != nil {
			return filter
		}
		return reg.costSource(n)
	}
}

// explainJITLines is ExplainPrintJITSummary with ExplainPrintJIT for the text format.
func explainJITLines(j *jit.Context, timing bool) []Row {
	i := j.Instrumentation()
	if i.CreatedFunctions == 0 {
		return nil
	}
	has := func(f jit.Flags) bool { return j.Flags()&f != 0 }
	ms := func(d time.Duration) float64 { return nsToMs(d.Nanoseconds()) }
	lines := []string{
		"JIT:",
		fmt.Sprintf("  Functions: %d", i.CreatedFunctions),
		fmt.Sprintf("  Options: Inlining %t, Optimization %t, Expressions %t, Deforming %t",
			has(jit.PGJIT_INLINE), has(jit.PGJIT_OPT3), has(jit.PGJIT_EXPR), has(jit.PGJIT_DEFORM)),
	}
	if timing {
		lines = append(lines, fmt.Sprintf("  Timing: Generation %.3f ms (Deform %.3f ms), Inlining %.3f ms, Optimization %.3f ms, Emission %.3f ms, Total %.3f ms",
			ms(i.Generation), ms(i.Deform), ms(i.Inlining), ms(i.Optimization), ms(i.Emission), ms(i.Total())))
	}
	rows := make([]Row, len(lines))
	for n, l := range lines {
		rows[n] = Row{NewStringDatum(l)}
	}
	return rows
}

// explainJITGroup is the same for the structured formats, nil if there is nothing to show.
func explainJITGroup(j *jit.Context, timing bool) explainGroup {
	i := j.Instrumentation()
	if i.CreatedFunctions == 0 {
		return nil
	}
	has := func(f jit.Flags) explainNumber { return explainBool(j.Flags()&f != 0) }
	ms := func(d time.Duration) explainNumber {
		return explainNumber(fmt.Sprintf("%.3f", nsToMs(d.Nanoseconds())))
	}
	g := explainGroup{
		{"Functions", explainNumber(fmt.Sprint(i.CreatedFunctions))},
		{"Options", explainGroup{
			{"Inlining", has(jit.PGJIT_INLINE)},
			{"Optimization", has(jit.PGJIT_OPT3)},
			{"Expressions", has(jit.PGJIT_EXPR)},
			{"Deforming", has(jit.PGJIT_DEFORM)},
		}},
	}
	if timing {
		g.add("Timing", explainGroup{
			{"Generation", explainGroup{{"Deform", ms(i.Deform)}, {"Total", ms(i.Generation)}}},
			{"Inlining", ms(i.Inlining)},
			{"Optimization", ms(i.Optimization)},
			{"Emission", ms(i.Emission)},
			{"Total", ms(i.Total())},
		})
	}
	return g
}
