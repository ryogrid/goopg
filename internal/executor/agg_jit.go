package executor

import (
	"slices"
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
)

// aggJit lets the kernel of a sequential scan do the transitions of the aggregate above it
// (docs/design/jit/03-programs-and-kernels.md §5.2 and §5.3). The scan does not return the
// rows that the kernel takes. It returns those that the kernel leaves to Go, and all rows of
// pages without the kernel, and the aggregate treats them as ever. Both have states of
// their own; before Go advances a group, and at the end, those of the kernel are merged into
// Go's. So the values of a group arrive in their order, and the scan can change between the
// two at any row.
//
// With GROUP BY the kernel leaves a row to Go also if it does not know its key. The
// aggregate finds or founds the group, as for any row, and enter tells the kernel its
// number. So all groups are Go's, with their first values, in their order, and in its
// memory; the kernel never takes a row of a group that is not there.
type aggJit struct {
	kernelAggs
	scan  *seqScanOp
	node  *instrumentedOp // of the scan, with EXPLAIN ANALYZE
	taken int64           // the rows of this scan that Go has not seen
}

// kernelAggs are the aggregates of op in the state block of a kernel.
type kernelAggs struct {
	op     *aggregateOp
	values []aggJitValue // for minimum and maximum

	state  *jit.State      // nil while no states can be there
	groups []*groupRuntime // by the number that they have in the kernel
}

// aggJitValue is what the Datum of an argument has beside its value.
type aggJitValue struct {
	kind jit.ColumnKind
	tstz bool
}

// offerJit gives the scan below o the aggregate, or lets o give its input to a kernel in
// batches (aggBatch), if a kernel can do that at all. Not for a kernel is what keeps input
// values (DISTINCT, ORDER BY, WITHIN GROUP), what has functions of its own, several grouping
// sets and sorted input. What passes has to go through the loop of Open or through
// hashAgg.fill.
func (o *aggregateOp) offerJit(child Operator) {
	p := o.plan
	if p.Mode == optimizer.AggModeFinal || p.GroupingSets != nil || p.GroupedNoKeys || len(p.Aggs) > jit.MaxAggs || !aggsKeepNoRow(p) {
		return
	}
	if len(p.GroupExprs) > 0 {
		if p.Strategy != optimizer.AggStrategyHashed || aggPlanUsesCTID(p) {
			return
		}
	} else if len(p.Passthrough) > 0 || len(p.Aggs) == 0 {
		return
	}
	o.takesBatches = len(p.Aggs) > 0
	a := &aggJit{kernelAggs: kernelAggs{op: o}}
	if i, ok := child.(*instrumentedOp); ok {
		a.node, child = i, i.inner
	}
	if scan, ok := child.(*seqScanOp); ok {
		a.scan, scan.agg, o.jit = scan, a, a
	}
}

// planAggProgram compiles the qual, which is slab[idx] too, and the transitions. All has to
// be supported.
func planAggProgram(ctx *Context, slab exprTreeSlab, idx int32, qual optimizer.Expr, cols []catalog.Column, info []colTypeInfo, a *aggJit) (*scanProgram, string) {
	b := newJitBuilder(ctx, cols, info)
	b.prog.Kind = jit.KernelAgg
	p := &scanProgram{agg: true}
	if rest := p.conjunctsOf(b, slab, idx, qual); len(rest) > 0 {
		return nil, p.refused
	}
	for _, e := range a.op.plan.GroupExprs {
		refused := b.refused
		if !b.section(func() bool { return b.groupKey(e) }) && !b.section(func() bool { return b.groupColumns(e) }) {
			return nil, b.refused
		}
		b.refused = refused
	}
	if len(a.op.plan.GroupExprs) > 0 {
		if n := len(b.prog.Keys); n == 0 || n > jit.MaxKeys {
			return nil, "nothing to group by, or too much"
		}
		b.prog.Groups = jit.MaxGroups
	}
	if !b.section(func() bool { return a.transitions(b) }) {
		return nil, b.refused
	}
	return p.finish(b)
}

// groupKey adds the value of a grouping expression to the keys. If the expression is a
// column, or has one value for all equal columns, equal keys are of one group. Different
// keys can be, too: 1.0 and 1.00, or a bpchar with and without trailing blanks.
func (b *jitBuilder) groupKey(e optimizer.Expr) bool {
	var slab exprTreeSlab
	o, ok := b.expr(slab.buildExprOperand(e, b.ctx))
	switch {
	case !ok:
		return false
	case o.value != nil:
		return b.refuse("a constant to group by")
	case o.class == jit.ClassNone || o.class == jit.ClassStr && o.col < 0:
		return b.refuse("an expression to group by")
	}
	if !slices.Contains(b.prog.Keys, o.reg) {
		b.prog.Keys = append(slices.Clip(b.prog.Keys), o.reg)
	}
	return true
}

// groupColumns adds the columns that a grouping expression reads instead of its value.
func (b *jitBuilder) groupColumns(e optimizer.Expr) bool {
	if subPlanExprVolatile(e, b.ctx) {
		return b.refuse("a volatile expression to group by")
	}
	b.asKey = true
	defer func() { b.asKey = false }()
	ok := true
	var walk func(e optimizer.Expr) bool
	walk = func(e optimizer.Expr) bool {
		switch x := e.(type) {
		case *optimizer.FuncCall:
			return boundRoutine(x, b.ctx) == nil && !x.Star && !x.Distinct && !slices.ContainsFunc(x.Args, func(a optimizer.Expr) bool { return !walk(a) })
		case *optimizer.CastExpr:
			return walk(x.Operand)
		case *optimizer.ExtractExpr:
			return walk(x.Source)
		case *optimizer.BinaryOp:
			return walk(x.Left) && walk(x.Right)
		}
		return deformScanVisit(e, func(i int) {
			var o jitOperand
			if ok {
				o, ok = b.column(i)
			}
			if ok && !slices.Contains(b.prog.Keys, o.reg) {
				b.prog.Keys = append(slices.Clip(b.prog.Keys), o.reg)
			}
		})
	}
	if !walk(e) {
		return b.refuse("an expression to group by")
	}
	return ok
}

// transitions is ExecBuildAggTrans. The arguments of all aggregates come first, as every
// row needs them.
func (a *kernelAggs) transitions(b *jitBuilder) bool {
	a.values = make([]aggJitValue, len(a.op.plan.Aggs))
	steps := make([]jit.Step, len(a.values))
	b.prog.Aggs = nil
	for i := range a.op.plan.Aggs {
		agg, arg, ok := a.transition(b, &a.op.plan.Aggs[i], &a.values[i])
		if !ok {
			return false
		}
		steps[i] = jit.Step{Op: jit.EEOP_AGG_PLAIN_TRANS, Num: i}
		if agg.Fn != jit.AggCountStar {
			steps[i].Args[0] = b.load(arg)
		}
		b.prog.Aggs = append(b.prog.Aggs, agg)
	}
	if len(b.prog.Keys) > 0 {
		b.step(jit.Step{Op: jit.EEOP_GROUP_LOOKUP})
	}
	b.prog.Steps = append(b.prog.Steps, steps...)
	return true
}

func (a *kernelAggs) transition(b *jitBuilder, call *optimizer.AggregateCall, v *aggJitValue) (agg jit.Agg, arg jitOperand, ok bool) {
	no := func(what string) (jit.Agg, jitOperand, bool) { return agg, arg, b.refuse(what) }
	name := normalizeAggName(call.Name)
	switch name {
	case "count":
		agg = jit.Agg{Fn: jit.AggCount, Class: jit.ClassBool}
		if call.Star && call.Filter == nil {
			return jit.Agg{Fn: jit.AggCountStar}, arg, true
		}
	case "sum", "avg":
		agg.Fn = jit.AggSum
	case "min":
		agg.Fn = jit.AggMin
	case "max":
		agg.Fn = jit.AggMax
	default:
		return no("aggregate " + name)
	}
	if !call.Star && call.Arg == nil || call.Star && name != "count" {
		return no("aggregate " + name + " without an argument")
	}
	if t := call.InputType.Name; name != "count" && (floatDecimalDigits(t) != 0 || t == "money") {
		return no(name + " of type " + t)
	}
	value := func() (o jitOperand, ok bool) {
		var slab exprTreeSlab
		switch {
		case call.Star:
			return jitOperand{class: jit.ClassBool, value: &jit.Value{Class: jit.ClassBool, Int: 1}, col: -1}, true
		case name == "count":
			slab, idx, e := slab.buildExprOperand(call.Arg, b.ctx)
			return b.nullTest(slab, idx, e, jit.EEOP_NULLTEST_ISNOTNULL)
		}
		if o, ok = b.expr(slab.buildExprOperand(call.Arg, b.ctx)); !ok {
			return o, false
		}
		switch {
		case o.asInt: // an integer to Go, for which the result can be one, too
			return b.no(name + " of an integer or a numeric")
		case o.class == jit.ClassInt:
			v.kind = jit.ColumnInt8
		case o.class == jit.ClassDec:
			v.kind = jit.ColumnNumeric
		case o.class == jit.ClassTime && agg.Fn != jit.AggSum && o.col >= 0:
			v.kind, v.tstz = b.kinds[o.col], b.info[o.col].isTSTZ
		default:
			return b.no(name + " of type " + call.InputType.Name)
		}
		return o, true
	}
	if call.Filter == nil {
		arg, ok = value()
	} else {
		arg, ok = b.filtered(call.Filter, value)
	}
	if ok && agg.Fn != jit.AggCount {
		agg.Class = arg.class
	}
	return agg, arg, ok
}

// filtered is the argument of an aggregate with a FILTER: CASE WHEN filter THEN value END.
func (b *jitBuilder) filtered(filter optimizer.Expr, value func() (jitOperand, bool)) (jitOperand, bool) {
	var slab exprTreeSlab
	cond, ok := b.expr(slab.buildExprOperand(filter, b.ctx))
	if !ok || cond.class != jit.ClassBool {
		return b.no("a FILTER that is not boolean")
	}
	arms := b.newArms()
	skip := b.step(jit.Step{Op: jit.EEOP_JUMP_IF_NOT_TRUE, Args: [2]jit.Reg{b.load(cond)}})
	if !b.conditional(func() bool {
		o, ok := value()
		if ok {
			b.arm(arms, o)
		}
		return ok
	}) {
		return jitOperand{}, false
	}
	end := b.step(jit.Step{Op: jit.EEOP_JUMP})
	b.here(skip)
	b.arm(arms, jitOperand{col: -1})
	b.here(end)
	return b.merge(arms)
}

// A kernel is given up for the rest of the scan when it has left more than one row in
// jitAggRedoShare to Go, and at least jitAggRedos. Such a row costs 0.2 to 0.35 us more
// than without a kernel, and another one 0.1 to 0.6 us less. The rows with which the kernel
// has got to know a key do not count, as there are not more of them than jit.MaxGroups.
const (
	jitAggRedoShare = 4
	jitAggRedos     = 1000
)

// absorb has the kernel aggregate the rest of the page. With pageUnknown the next tuple is
// left to the ordinary code, with pageReject there is none on this page.
func (o *seqScanOp) absorb() (pageVerdict, error) {
	s := o.jit
	if !s.usable || len(o.vis) > jit.MaxRows {
		return pageUnknown, nil
	}
	if s.state.UnknownKey() { // of the row before, which enter has not got or not kept
		if s.leave(); !s.usable {
			return pageUnknown, o.agg.take()
		}
	}
	stop, passed := s.state.RunAgg(o.activePage, unsafe.Pointer(&o.vis[0]), o.visAt, len(o.vis))
	s.passed += int64(passed)
	o.agg.taken += int64(passed)
	o.statReturned += int64(passed)
	o.visAt += passed // the others are rejected
	o.skipRejected(stop)
	if o.agg.node != nil {
		o.agg.node.skipped(passed)
	}
	if stop == len(o.vis) {
		return pageReject, nil
	}
	s.redone++
	if s.narrow && o.vis[stop].bitmap != 0 {
		s.nulls++ // another kernel helps (widenJit)
	} else if !s.state.UnknownKey() {
		if s.leave(); !s.usable {
			return pageUnknown, o.agg.take()
		}
	}
	return pageUnknown, nil
}

// leave counts a row that the kernel leaves to Go, and gives it up if there are too many.
func (s *scanJit) leave() {
	s.given++
	s.usable = s.given < jitAggRedos || s.given*jitAggRedoShare <= s.passed+s.rejected+s.given
}

// begin is called when the child is open, before its first row. The group of an aggregate
// without columns to group by is there already.
func (a *aggJit) begin(groups ...*groupRuntime) {
	a.reset(groups)
	a.taken = 0
	a.attach()
	if a.state != nil {
		a.state.ForgetKeys() // of the scan before
	}
}

func (a *kernelAggs) reset(groups []*groupRuntime) {
	a.groups = append(a.groups[:0], groups...)
	for i, gr := range groups {
		gr.jitNo = int32(i + 1)
	}
}

// attach takes the state block that the scan has now.
func (a *aggJit) attach() {
	a.state = nil
	if s := a.scan.jit; s != nil && s.p.agg && s.usable {
		a.state = s.state
	}
}

// enter is called for each row that Go gets, when its group is known, before the group is
// advanced.
func (a *aggJit) enter(gr *groupRuntime) error {
	if a.state == nil {
		return nil
	}
	if a.state.UnknownKey() {
		known := a.knows(gr)
		if !known && !a.number(gr) {
			return nil
		}
		a.state.AddKey(a.scan.activePage, int(gr.jitNo-1))
		if !known {
			return nil // it has no states yet
		}
	}
	if a.knows(gr) {
		return a.merge(int(gr.jitNo - 1))
	}
	return nil
}

// knows reports whether the group has a number. One that it has had before the kernel was
// replaced does not count.
func (a *kernelAggs) knows(gr *groupRuntime) bool {
	return gr.jitNo > 0 && int(gr.jitNo) <= len(a.groups) && a.groups[gr.jitNo-1] == gr
}

// number gives the group the next number, if there is one.
func (a *kernelAggs) number(gr *groupRuntime) bool {
	if len(a.groups) == jit.MaxGroups {
		return false
	}
	a.groups = append(a.groups, gr)
	gr.jitNo = int32(len(a.groups))
	return true
}

// end is called when the child has no more rows.
func (a *aggJit) end() error {
	a.taken = 0
	return a.take()
}

// take merges all states of the kernel, after which it has no groups and is not in use.
func (a *aggJit) take() error {
	if a.state == nil {
		return nil
	}
	err := a.mergeAll()
	a.state = nil
	return err
}

// mergeAll merges the states of all groups. Then the kernel has no groups, but for the one
// of an aggregate without columns to group by.
func (a *kernelAggs) mergeAll() error {
	for n := range a.groups {
		if err := a.merge(n); err != nil {
			return err
		}
	}
	if len(a.op.plan.GroupExprs) > 0 {
		clear(a.groups)
		a.groups = a.groups[:0]
	}
	return nil
}

// merge adds the states that the kernel has for a group to those of Go, and clears them.
func (a *kernelAggs) merge(group int) error {
	states := a.state.GroupAggs(group)
	for i := range states {
		st := &states[i]
		if st.Count == 0 {
			continue
		}
		src := aggRuntime{sumState: sumState{hasValue: true, count: st.Count}}
		d := jitScalar(a.values[i].kind, a.values[i].tstz, st.Val, st.Scale)
		switch normalizeAggName(a.op.plan.Aggs[i].Name) {
		case "sum", "avg":
			if d.Kind == KindInt {
				src.sum = d.Int
			} else {
				src.numericSum = d
			}
		case "min", "max":
			src.value = d
		}
		*st = jit.AggState{}
		if err := a.op.combineState(a.groups[group], i, &src); err != nil {
			return err
		}
	}
	return nil
}

// combineState adds src, a state of a kernel with only count and sum, numericSum or value,
// to that of aggregate i of the group.
func (o *aggregateOp) combineState(gr *groupRuntime, i int, src *aggRuntime) error {
	call := &o.plan.Aggs[i]
	if gr.plain == nil {
		dst := &gr.aggs[i]
		err := combineAggRuntime(*call, dst, src, o.ctx)
		dst.hasValue = true
		return err
	}
	st := &o.plainStates(gr.plain)[i]
	var dst aggRuntime
	st.load(&dst)
	err := combineAggRuntime(*call, &dst, src, o.ctx)
	dst.hasValue = true
	st.store(&dst)
	return err
}
