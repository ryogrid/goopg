package executor

import (
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
)

// aggJit lets the kernel of a sequential scan do the transitions of the aggregate above it
// (docs/design/jit/03-programs-and-kernels.md §5.2). The scan does not return the rows
// that the kernel takes. It returns those that the kernel leaves to Go, and all rows of
// pages without the kernel, and the aggregate treats them as ever. Both have a state of
// their own; before Go gets a row, and at the end, take merges the kernel's into Go's. So
// the values arrive in their order, and the scan can change between the two at any row.
type aggJit struct {
	op     *aggregateOp
	scan   *seqScanOp
	node   *instrumentedOp // of the scan, with EXPLAIN ANALYZE
	values []aggJitValue   // of the aggregates, for minimum and maximum
	group  *groupRuntime   // whose states get those of the kernel
}

// aggJitValue is what the Datum of an argument has beside its value.
type aggJitValue struct {
	kind jit.ColumnKind
	tstz bool
}

// offerJit gives the scan below o the aggregate, if a kernel can do that at all. Not for a
// kernel is what keeps input values (DISTINCT, ORDER BY, WITHIN GROUP), what has functions
// of its own, and columns to group by.
func (o *aggregateOp) offerJit(child Operator) {
	p := o.plan
	if p.Mode == optimizer.AggModeFinal || len(p.GroupExprs) > 0 || p.GroupingSets != nil || p.GroupedNoKeys ||
		len(p.Passthrough) > 0 || len(p.Aggs) == 0 || len(p.Aggs) > jit.MaxAggs || !aggsKeepNoRow(p) {
		return
	}
	a := &aggJit{op: o}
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
	if !b.section(func() bool { return a.transitions(b) }) {
		return nil, b.refused
	}
	return p.finish(b)
}

// transitions is ExecBuildAggTrans. The arguments of all aggregates come first, as every
// row needs them.
func (a *aggJit) transitions(b *jitBuilder) bool {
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
	b.prog.Steps = append(b.prog.Steps, steps...)
	return true
}

func (a *aggJit) transition(b *jitBuilder, call *optimizer.AggregateCall, v *aggJitValue) (agg jit.Agg, arg jitOperand, ok bool) {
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
// than without a kernel, and another one 0.1 to 0.6 us less.
const (
	jitAggRedoShare = 4
	jitAggRedos     = 1000
)

// absorb has the kernel aggregate the rest of the page. With pageUnknown the next tuple is
// left to the ordinary code, with pageReject there is none on this page.
func (o *seqScanOp) absorb() (pageVerdict, error) {
	s := o.jit
	if !s.usable || len(o.vis) > jit.MaxRows {
		return pageUnknown, o.agg.take()
	}
	stop, passed := s.state.RunAgg(o.activePage, unsafe.Pointer(&o.vis[0]), o.visAt, len(o.vis))
	s.passed += int64(passed)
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
	} else if s.given++; s.given >= jitAggRedos && s.given*jitAggRedoShare > s.passed+s.rejected+s.given {
		s.usable = false
	}
	return pageUnknown, o.agg.take()
}

// take merges the states of the kernel into those of the group, and clears them.
func (a *aggJit) take() error {
	s := a.scan.jit
	if s == nil || !s.p.agg || s.state == nil {
		return nil
	}
	for i := range s.state.Aggs() {
		st := &s.state.Aggs()[i]
		if st.Count == 0 {
			continue
		}
		call := &a.op.plan.Aggs[i]
		src := aggRuntime{sumState: sumState{hasValue: true, count: st.Count}}
		d := jitScalar(a.values[i].kind, a.values[i].tstz, st.Val, st.Scale)
		switch normalizeAggName(call.Name) {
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
		dst := &a.group.aggs[i]
		if err := combineAggRuntime(*call, dst, &src, a.op.ctx); err != nil {
			return err
		}
		dst.hasValue = true
	}
	return nil
}
