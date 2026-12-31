package llvmjit

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

// supports reports whether compileExpr can translate all of p, which is so for every valid
// program with the kinds and operations that there are today.
func supports(p *jit.KernelProgram) bool {
	return p.Kind <= jit.KernelAgg &&
		!slices.ContainsFunc(p.Steps, func(s jit.Step) bool { return s.Op > jit.EEOP_AGG_PLAIN_TRANS })
}

// regValue is the content of a register: resvalue and resnull of a step. PostgreSQL has
// them in memory, and LLVM finds out that they need not be. Since jumps only go forward,
// the generator can do that itself, with a phi where ways meet.
type regValue struct {
	null value   // i1
	val  value   // bool: i1; int, time and mantissa: i64
	aux  value   // the scale: i32; the length of a string: i64
	ptr  pointer // the string
	// 1 + the number of the constant that this is, or 0.
	konst int
	// Instead of val: emits it, where the register is known not to be NULL.
	later func() value
}

func (v *regValue) isSet() bool { return !v.null.IsNil() }

// exprState is the translation of the program for one kind of tuple.
type exprState struct {
	*kernel
	*deform
	regs    []regValue
	aggs    []aggState // the new states
	states  pointer    // those of the group in the state block
	lastUse []int      // of each register, the last step that reads it
	output  []bool     // the registers that no step reads and one step sets
	blocks  []ir.Block // of each step that is jumped to
	ways    [][]way    // to each step, by jumps
}

// way is a way to a step, with the registers as they are on it.
type way struct {
	from ir.Block
	regs []regValue
}

// compileExpr is llvm_compile_expr. It emits the program into the current block and those
// that it adds, and all ways end in pass, reject or redo.
func (k *kernel) compileExpr(bitmap bitmapKind) {
	k.newExpr(bitmap).steps(0, len(k.p.Steps))
}

// compileTwice does that for tuples without a null bitmap in one block and for those with
// one in the other. Both go on together behind the last EEOP_SCAN_FETCHSOME, from where on
// it makes no difference any more, unless a jump leads over that step, or a transition is
// before it.
func (k *kernel) compileTwice(without, with ir.Block) {
	k.MoveToEnd(without)
	x := k.newExpr(noBitmap)
	k.MoveToEnd(with)
	y := k.newExpr(hasBitmap)
	split := 0
	for i := range k.p.Steps {
		if k.p.Steps[i].Op == jit.EEOP_SCAN_FETCHSOME {
			split = i + 1
		}
	}
	for i := range split {
		if s := &k.p.Steps[i]; s.Jump >= split || s.Op >= jit.EEOP_GROUP_LOOKUP {
			split = len(k.p.Steps)
		}
	}
	k.MoveToEnd(without)
	x.steps(0, split)
	endX := k.here()
	k.MoveToEnd(with)
	y.steps(0, split)
	if split == len(k.p.Steps) {
		return
	}
	endY, both := k.here(), k.block("both")
	k.Br(both)
	k.MoveToEnd(endX)
	k.Br(both)
	k.MoveToEnd(both)
	for i := range x.cols {
		a, b := &x.cols[i], &y.cols[i]
		a.null = k.phi(edge{a.null, endX}, edge{b.null, endY})
		if !a.off.IsNil() {
			a.off = k.phi(edge{a.off, endX}, edge{b.off, endY})
		}
		if !a.len.IsNil() {
			a.len = k.phi(edge{a.len, endX}, edge{b.len, endY})
		}
	}
	x.base = phiOf(k.emitter, edgeOf[llvm.PtrT]{x.base, endX}, edgeOf[llvm.PtrT]{y.base, endY})
	x.meet(split, []way{{endX, slices.Clone(x.regs)}, {endY, y.regs}})
	if k.p.Kind == jit.KernelAgg {
		x.states = k.at(k.st, k.c(int64(k.layout.Aggs)))
	}
	x.steps(split, len(k.p.Steps))
}

func (k *kernel) newExpr(bitmap bitmapKind) *exprState {
	p := k.p
	x := &exprState{
		kernel: k, deform: k.newDeform(bitmap), regs: make([]regValue, len(p.Regs)), lastUse: make([]int, len(p.Regs)),
		aggs: make([]aggState, len(p.Aggs)), output: make([]bool, len(p.Regs)), blocks: make([]ir.Block, len(p.Steps)), ways: make([][]way, len(p.Steps)),
	}
	sets := make([]int, len(p.Regs))
	for i := range p.Steps {
		s := &p.Steps[i]
		// A step with fewer operands has 0 for the rest, which does no harm.
		for _, r := range s.Args {
			if int(r) < len(x.lastUse) {
				x.lastUse[r] = i
			}
		}
		if s.Op == jit.EEOP_SCAN_VAR {
			sets[s.Out]++
		}
		if s.Op == jit.EEOP_GROUP_LOOKUP {
			for _, r := range p.Keys {
				x.lastUse[r] = i
			}
		}
	}
	for _, r := range p.Results {
		x.output[r] = x.lastUse[r] == 0 && sets[r] == 1
		x.lastUse[r] = len(p.Steps)
	}
	if p.Kind == jit.KernelAgg {
		x.states = x.at(x.st, x.c(int64(x.layout.Aggs)))
	}
	return x
}

// steps emits the steps from first to end-1.
func (x *exprState) steps(first, end int) {
	reached := true
	for i := first; i < end; i++ {
		if x.ways[i] != nil {
			if reached {
				x.Br(x.stepBlock(i, x.regs))
			}
			x.join(i)
		}
		reached = x.step(&x.p.Steps[i], i)
	}
}

// stepBlock is the block of step i, for a branch from the current block on which the
// registers are regs.
func (x *exprState) stepBlock(i int, regs []regValue) ir.Block {
	if x.ways[i] == nil {
		x.blocks[i] = x.block(fmt.Sprintf("b.op.%d.start", i))
	}
	x.ways[i] = append(x.ways[i], way{x.here(), slices.Clone(regs)})
	return x.blocks[i]
}

// join begins the block of step i, with the registers that are set on all ways to it and
// read from there on.
func (x *exprState) join(i int) {
	x.MoveToEnd(x.blocks[i])
	x.meet(i, x.ways[i])
}

func (x *exprState) meet(i int, ways []way) {
	for r := range x.regs {
		v := ways[0].regs[r]
		for _, w := range ways {
			if x.lastUse[r] < i || !w.regs[r].isSet() {
				v = regValue{}
			}
			if w.regs[r].konst != v.konst {
				v.konst = 0
			}
		}
		if v.isSet() && len(ways) > 1 {
			part := func(first value, of func(v *regValue) value) value {
				if first.IsNil() {
					return first
				}
				edges := make([]edge, len(ways))
				for j := range ways {
					edges[j] = edge{of(&ways[j].regs[r]), ways[j].from}
				}
				return x.phi(edges...)
			}
			v.null = part(v.null, func(v *regValue) value { return v.null })
			v.val = part(v.val, func(v *regValue) value { return v.val })
			v.aux = part(v.aux, func(v *regValue) value { return v.aux })
			if !v.ptr.IsNil() {
				edges := make([]edgeOf[llvm.PtrT], len(ways))
				for j := range ways {
					edges[j] = edgeOf[llvm.PtrT]{ways[j].regs[r].ptr, ways[j].from}
				}
				v.ptr = phiOf(x.emitter, edges...)
			}
		}
		x.regs[r] = v
	}
}

// step emits one step. It returns false if the next one is not reached from it.
func (x *exprState) step(s *jit.Step, i int) (goesOn bool) {
	set := func(v regValue) { x.regs[s.Out] = v }
	arg := func(i int) *regValue { return &x.regs[s.Args[i]] }
	switch s.Op {
	case jit.EEOP_DONE_RETURN:
		x.storeResults()
		x.storeAggs()
		x.Br(x.pass)
		return false

	case jit.EEOP_SCAN_FETCHSOME:
		x.fetch(s.Num)

	case jit.EEOP_SCAN_VAR:
		set(x.column(s.Num, x.p.Regs[s.Out], x.output[s.Out]))

	case jit.EEOP_INNER_VAR:
		set(x.innerVar(s.Num, x.p.Regs[s.Out]))

	case jit.EEOP_CONST, jit.EEOP_PARAM_EXEC, jit.EEOP_PARAM_EXTERN, jit.EEOP_OUTER_VAR:
		set(x.constant(s.Num))

	case jit.EEOP_FUNCEXPR_STRICT_1:
		set(x.callFn1(s, x.p.Regs[s.Args[0]], arg(0)))

	case jit.EEOP_FUNCEXPR_STRICT_2:
		set(x.callFn2(s, x.p.Regs[s.Args[0]], arg(0), arg(1)))

	case jit.EEOP_ASSIGN_TMP:
		set(*arg(0))

	case jit.EEOP_BOOL_AND_STEP_FIRST, jit.EEOP_BOOL_AND_STEP, jit.EEOP_BOOL_AND_STEP_LAST,
		jit.EEOP_BOOL_OR_STEP_FIRST, jit.EEOP_BOOL_OR_STEP, jit.EEOP_BOOL_OR_STEP_LAST:
		x.boolStep(s)

	case jit.EEOP_BOOL_NOT_STEP:
		set(regValue{null: arg(0).null, val: x.not(arg(0).val)})

	case jit.EEOP_JUMP:
		x.Br(x.stepBlock(s.Jump, x.regs))
		return false
	case jit.EEOP_JUMP_IF_NULL:
		x.jumpIf(arg(0).null, s.Jump, x.regs)
	case jit.EEOP_JUMP_IF_NOT_NULL:
		x.jumpIf(x.not(arg(0).null), s.Jump, x.regs)
	case jit.EEOP_JUMP_IF_NOT_TRUE:
		x.jumpIf(x.not(x.is(arg(0), true)), s.Jump, x.regs)

	case jit.EEOP_BOOLTEST_IS_TRUE:
		set(regValue{null: x.no, val: x.is(arg(0), true)})
	case jit.EEOP_BOOLTEST_IS_NOT_TRUE:
		set(regValue{null: x.no, val: x.not(x.is(arg(0), true))})
	case jit.EEOP_BOOLTEST_IS_FALSE:
		set(regValue{null: x.no, val: x.is(arg(0), false)})
	case jit.EEOP_BOOLTEST_IS_NOT_FALSE:
		set(regValue{null: x.no, val: x.not(x.is(arg(0), false))})

	case jit.EEOP_SCALARARRAYOP:
		a, null := arg(0), x.no
		if x.p.Consts[s.Num].Class == jit.ClassDec {
			null = a.null
		}
		set(x.strict(null, jit.ClassBool, func() regValue { return x.scalarArrayOp(s, a) }))

	case jit.EEOP_QUAL:
		next := x.block("")
		x.CondBr(x.is(arg(0), true), next, x.reject)
		x.MoveToEnd(next)

	case jit.EEOP_GROUP_LOOKUP:
		x.lookup()
	case jit.EEOP_AGG_PLAIN_TRANS:
		x.transition(s)

	case jit.EEOP_NULLTEST_ISNULL:
		set(regValue{null: x.no, val: arg(0).null})
	case jit.EEOP_NULLTEST_ISNOTNULL:
		set(regValue{null: x.no, val: x.not(arg(0).null)})

	default:
		panic(fmt.Sprintf("step %d has the operation %d", i, s.Op))
	}
	return true
}

// is reports whether a bool is not NULL and has the value v.
func (x *exprState) is(a *regValue, v bool) value {
	val := a.val
	if !v {
		val = x.not(val)
	}
	return x.and(x.not(a.null), val)
}

// jumpIf goes to step i if cond is true, with the registers regs.
func (x *exprState) jumpIf(cond value, i int, regs []regValue) {
	next := x.block("")
	x.CondBr(cond, x.stepBlock(i, regs), next)
	x.MoveToEnd(next)
}

// boolStep emits a step of AND or OR. AND is false if an argument is, or else NULL if one
// is, and stops at the first that is false; OR likewise with true.
func (x *exprState) boolStep(s *jit.Step) {
	or := s.Op >= jit.EEOP_BOOL_OR_STEP_FIRST
	arg := x.regs[s.Args[0]]
	decides := x.is(&arg, or)
	if s.Op == jit.EEOP_BOOL_AND_STEP_FIRST || s.Op == jit.EEOP_BOOL_OR_STEP_FIRST {
		x.regs[s.Args[1]] = regValue{null: x.no, val: x.no}
	}
	anynull := &x.regs[s.Args[1]]
	if s.Op == jit.EEOP_BOOL_AND_STEP_LAST || s.Op == jit.EEOP_BOOL_OR_STEP_LAST {
		// Unless it is NULL, the result is the last argument.
		x.regs[s.Out] = regValue{null: x.or(arg.null, x.and(anynull.val, x.not(decides))), val: arg.val}
		return
	}
	out := slices.Clone(x.regs)
	out[s.Out] = regValue{null: x.no, val: x.ctx.ConstBool(or)}
	x.jumpIf(decides, s.Jump, out)
	anynull.val = x.or(anynull.val, arg.null)
}

// storeResults writes the output columns of a row that passes.
func (x *exprState) storeResults() {
	index := [4]value{x.nsel, x.nsel, x.nsel, x.nsel} // of the entry, in bytes
	if len(x.p.Results) > 0 {
		index[2], index[3] = x.Shl(x.nsel, x.c(2), ""), x.Shl(x.nsel, x.c(3), "")
	}
	// put stores val in an array with entries of 1<<shift bytes.
	put := func(array int, val value, shift int) {
		x.Store(val, x.at(x.st, x.add(index[shift], x.c(int64(array))))).SetAlign(1 << shift)
	}
	for i, r := range x.p.Results {
		v, l := &x.regs[r], x.layout.Results[i]
		put(l.Null, x.ZExt(v.null, x.i8, ""), 0)
		x.ifNot(v.null, func() {
			val := v.val
			if v.later != nil {
				val = v.later()
			}
			switch x.p.Regs[r] {
			case jit.ClassBool:
				val = x.extend(val)
			case jit.ClassStr:
				val = x.sub(x.PtrToInt(v.ptr, x.i64, ""), x.PtrToInt(x.page, x.i64, ""))
				put(l.Aux, x.Trunc(v.aux, x.i32, ""), 2)
			case jit.ClassDec:
				put(l.Aux, v.aux, 2)
			}
			put(l.Val, val, 3)
		})
	}
}

// ifNot runs what then emits only if cond is false.
func (e *emitter) ifNot(cond value, then func()) {
	if e.isNo(cond) {
		then()
		return
	}
	do, after := e.block(""), e.block("")
	e.CondBr(cond, after, do)
	e.MoveToEnd(do)
	then()
	e.Br(after)
	e.MoveToEnd(after)
}

// strict is the value that fn emits, or NULL without running it if null is true.
func (x *exprState) strict(null value, class jit.Class, fn func() regValue) regValue {
	if x.isNo(null) {
		return fn()
	}
	do, after := x.block(""), x.block("")
	from := x.here()
	x.CondBr(null, after, do)
	x.MoveToEnd(do)
	v := fn()
	end := x.here()
	x.Br(after)
	x.MoveToEnd(after)
	z := x.zero(class)
	r := regValue{null: null}
	if !x.isNo(v.null) {
		r.null = x.phi(edge{x.yes, from}, edge{v.null, end})
	}
	if !z.val.IsNil() {
		r.val = x.phi(edge{z.val, from}, edge{v.val, end})
	}
	if !z.aux.IsNil() {
		r.aux = x.phi(edge{z.aux, from}, edge{v.aux, end})
	}
	if !z.ptr.IsNil() {
		r.ptr = phiOf(x.emitter, edgeOf[llvm.PtrT]{z.ptr, from}, edgeOf[llvm.PtrT]{v.ptr, end})
	}
	return r
}

// zero is the value of a NULL.
func (x *exprState) zero(class jit.Class) regValue {
	switch class {
	case jit.ClassBool:
		return regValue{null: x.yes, val: x.no}
	case jit.ClassDec:
		return regValue{null: x.yes, val: x.c(0), aux: x.c32(0)}
	case jit.ClassStr:
		return regValue{null: x.yes, aux: x.c(0), ptr: x.page}
	}
	return regValue{null: x.yes, val: x.c(0)}
}

// Offsets in constEntry (internal/jit/kernel.go).
const (
	constEntrySize = 16
	constAux       = 8
	constScale     = 12
	constNull      = 14
)

// constField loads a field of the entry of constant n.
func (x *exprState) constField(n int, off int64, t llvm.IntType, align uint32) value {
	return x.fixed(t, x.at(x.st, x.c(int64(x.layout.Consts)+constEntrySize*int64(n)+off)), align)
}

func (x *exprState) constant(n int) regValue {
	v := regValue{konst: n + 1, null: x.cmp(llvm.IntNE, x.constField(n, constNull, x.i8, 1), x.ctx.ConstInt(x.i8, 0).Value)}
	val := x.constField(n, 0, x.i64, 8)
	switch x.p.Consts[n].Class {
	case jit.ClassBool:
		v.val = x.cmp(llvm.IntNE, val, x.c(0))
	case jit.ClassDec:
		v.val, v.aux = val, x.constField(n, constAux, x.i32, 4)
	case jit.ClassStr:
		v.ptr, v.aux = x.at(x.st, val), x.extend(x.constField(n, constAux, x.i32, 4))
	default:
		v.val = val
	}
	return v
}

func (x *exprState) callFn1(s *jit.Step, class jit.Class, a *regValue) regValue {
	switch s.Fn {
	case jit.FnIntToDec:
		return regValue{null: a.null, val: a.val, aux: x.c32(0)}
	case jit.FnIntToInt:
		x.unless(x.and(x.not(a.null), x.beyond(a.val, s.Width)), x.redo)
		return *a
	case jit.FnNeg:
		v := x.arithmetic("ssub", class, s.Width, a.null, x.c(0), a.val)
		v.aux = a.aux
		return v
	}
	panic(fmt.Sprintf("function %d", s.Fn))
}

func (x *exprState) callFn2(s *jit.Step, class jit.Class, a, b *regValue) regValue {
	null := x.or(a.null, b.null)
	if class == jit.ClassDec {
		return x.strict(null, x.p.Regs[s.Out], func() regValue { return x.decimal2(s.Fn, a, b) })
	}
	if class == jit.ClassStr {
		return x.string2(s, null, a, b)
	}
	if s.Fn.IsComparison() {
		return regValue{null: null, val: x.cmp(intPred(s.Fn), a.val, b.val)}
	}
	return x.arithmetic(overflowOp(s.Fn), class, s.Width, null, a.val, b.val)
}

func intPred(f jit.Fn) llvm.IntPred {
	return map[jit.Fn]llvm.IntPred{
		jit.FnEq: llvm.IntEQ, jit.FnNe: llvm.IntNE, jit.FnLt: llvm.IntSLT, jit.FnLe: llvm.IntSLE, jit.FnGt: llvm.IntSGT, jit.FnGe: llvm.IntSGE,
	}[f]
}

func overflowOp(f jit.Fn) string {
	return map[jit.Fn]string{jit.FnAdd: "sadd", jit.FnSub: "ssub", jit.FnMul: "smul"}[f]
}

// arithmetic is op on integers of the given width. It is computed for a NULL as well,
// where an overflow means nothing.
func (x *exprState) arithmetic(op string, class jit.Class, width uint8, null, a, b value) regValue {
	r, bad := x.withOverflow(op, a, b)
	if class == jit.ClassInt {
		bad = x.or(bad, x.beyond(r, width))
	}
	x.unless(x.and(bad, x.not(null)), x.redo)
	return regValue{null: null, val: r}
}

// beyond reports whether v is no value of an integer type of the given width.
func (x *exprState) beyond(v value, width uint8) value {
	t := x.i16
	switch width {
	case 8:
		return x.no
	case 4:
		t = x.i32
	}
	return x.cmp(llvm.IntNE, x.SExt(x.Trunc(v, t, ""), x.i64, ""), v)
}
