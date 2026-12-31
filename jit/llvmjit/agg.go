package llvmjit

import (
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
)

const (
	aggStateSize = int64(unsafe.Sizeof(jit.AggState{}))
	aggCount     = int64(unsafe.Offsetof(jit.AggState{}.Count))
	aggVal       = int64(unsafe.Offsetof(jit.AggState{}.Val))
	aggScale     = int64(unsafe.Offsetof(jit.AggState{}.Scale))
)

// aggState is a jit.AggState in registers, without the fields that do not change.
type aggState struct{ count, val, scale value }

func (x *exprState) aggField(n int, off int64) pointer {
	return x.at(x.st, x.c(int64(x.layout.Aggs)+aggStateSize*int64(n)+off))
}

// transition emits EEOP_AGG_PLAIN_TRANS: the new state of an aggregate, which storeAggs
// stores.
func (x *exprState) transition(s *jit.Step) {
	agg, a := x.p.Aggs[s.Num], &regValue{null: x.no}
	if agg.Fn != jit.AggCountStar {
		a = &x.regs[s.Args[0]]
	}
	count := x.aligned(x.i64, x.aggField(s.Num, aggCount), 8)
	counted := x.not(a.null)
	if agg.Fn == jit.AggCount {
		counted = x.is(a, true)
	}
	st := &x.aggs[s.Num]
	st.count = x.add(count, x.extend(counted))
	if agg.Fn == jit.AggCountStar || agg.Fn == jit.AggCount {
		return
	}
	old := regValue{null: x.no, val: x.aligned(x.i64, x.aggField(s.Num, aggVal), 8)}
	first := x.cmp(llvm.IntEQ, count, x.c(0))
	switch {
	case agg.Class == jit.ClassDec:
		// The state has the scale of the first value, and is 0 before it.
		scale := x.aligned(x.i32, x.aggField(s.Num, aggScale), 4)
		old.aux = x.sel(first, a.aux, scale)
		v := x.strict(a.null, jit.ClassDec, func() regValue { return x.decimalTransition(agg.Fn, first, &old, a) })
		st.val, st.scale = x.sel(a.null, old.val, v.val), x.sel(a.null, scale, v.aux)
	case agg.Fn == jit.AggSum:
		sum, bad := x.withOverflow("sadd", old.val, a.val)
		x.unless(x.and(bad, counted), x.redo)
		st.val = x.sel(counted, sum, old.val)
	default:
		st.val = x.sel(x.and(counted, x.or(first, x.cmp(replaces(agg.Fn), a.val, old.val))), a.val, old.val)
	}
}

// replaces is the comparison of a value with the minimum or maximum that it replaces.
func replaces(fn jit.AggFn) llvm.IntPred {
	if fn == jit.AggMin {
		return llvm.IntSLE
	}
	return llvm.IntSGE
}

// decimalTransition is the transition for a value that is not NULL. Mostly all have one
// scale.
func (x *exprState) decimalTransition(fn jit.AggFn, first value, old, a *regValue) regValue {
	same, other, after := x.block("same_scale"), x.block("other_scale"), x.block("")
	x.CondBr(x.cmp(llvm.IntEQ, old.aux, a.aux), same, other)
	step := func(oldVal, val, scale value) regValue {
		if fn == jit.AggSum {
			sum, bad := x.withOverflow("sadd", oldVal, val)
			x.unless(bad, x.redo)
			return regValue{val: sum, aux: scale}
		}
		better := x.or(first, x.cmp(replaces(fn), val, oldVal))
		return regValue{val: x.sel(better, a.val, old.val), aux: x.sel(better, a.aux, old.aux)}
	}
	x.MoveToEnd(same)
	v1 := step(old.val, a.val, a.aux)
	end1 := x.here()
	x.Br(after)
	x.MoveToEnd(other)
	oldVal, val, scale := x.align(old, a)
	v2 := step(oldVal, val, scale)
	end2 := x.here()
	x.Br(after)
	x.MoveToEnd(after)
	return regValue{null: x.no, val: x.phi(edge{v1.val, end1}, edge{v2.val, end2}), aux: x.phi(edge{v1.aux, end1}, edge{v2.aux, end2})}
}

// storeAggs stores the new states for a row that passes.
func (x *exprState) storeAggs() {
	for n, st := range x.aggs {
		x.Store(st.count, x.aggField(n, aggCount)).SetAlign(8)
		if !st.val.IsNil() {
			x.Store(st.val, x.aggField(n, aggVal)).SetAlign(8)
		}
		if !st.scale.IsNil() {
			x.Store(st.scale, x.aggField(n, aggScale)).SetAlign(4)
		}
	}
}
