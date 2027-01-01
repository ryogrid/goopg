package llvmjit

import (
	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

const strEntrySize = 8 // of a strEntry (internal/jit/kernel.go): offset and length, u32

// scalarArrayOp is ExecEvalScalarArrayOp for = ANY, or <> ALL. The operand may be NULL if it
// is not a decimal.
func (x *exprState) scalarArrayOp(s *jit.Step, a *regValue) regValue {
	c := x.p.Consts[s.Num]
	elems := x.at(x.st, x.constField(s.Num, 0, x.i64, 8))
	count := func() value { return x.extend(x.constField(s.Num, constAux, x.i32, 4)) }
	var found value
	if c.Class == jit.ClassStr {
		length := x.strLen(a, s.Trim[0])
		search := x.linearStr
		if c.Sorted() {
			search = x.searchStr
		}
		found = x.call(search(), x.st, elems, count(), a.ptr, length)
	} else {
		key, possible := a.val, x.yes
		if c.Class == jit.ClassDec {
			key, possible = x.toScale(a, x.SExt(x.constField(s.Num, constScale, x.i16, 2), x.i32, ""))
		}
		if c.Sorted() {
			found = x.call(x.searchInt(), elems, count(), key)
		} else {
			found = x.no
			for i := range int64(c.Elems) - 1 {
				found = x.or(found, x.cmp(llvm.IntEQ, key, x.fixed(x.i64, x.at(elems, x.c(8*i)), 8)))
			}
		}
		found = x.and(found, possible)
	}
	hasNull := x.cmp(llvm.IntNE, x.constField(s.Num, constNull, x.i8, 1), x.ctx.ConstInt(x.i8, 0).Value)
	v := regValue{null: x.or(a.null, x.and(x.not(found), hasNull)), val: found}
	if s.Negate {
		v.val = x.not(found)
	}
	return v
}

// toScale brings a decimal to the scale of the elements. possible is false if that loses
// digits, and so no element is equal to it. If it cannot be done exactly, the row goes to
// redo.
func (x *exprState) toScale(a *regValue, scale value) (key, possible value) {
	by := x.Sub(scale, a.aux, "")
	distance := x.extend(x.intrinsic("llvm.abs", x.i32, by, x.no))
	x.unless(x.cmp(llvm.IntUGT, distance, x.c(maxPow10)), x.redo)
	pow := x.pow10(distance)
	up, down, after := x.block(""), x.block(""), x.block("")
	x.CondBr(x.cmp(llvm.IntSGE, by, x.c32(0)), up, down)
	x.MoveToEnd(up)
	more, bad := x.withOverflow("smul", a.val, pow)
	x.unless(bad, x.redo)
	upEnd := x.here()
	x.Br(after)
	x.MoveToEnd(down)
	less := x.SDiv(a.val, pow, "")
	exact := x.cmp(llvm.IntEQ, x.Mul(less, pow, ""), a.val)
	x.Br(after)
	x.MoveToEnd(after)
	return x.phi(edge{more, upEnd}, edge{less, down}), x.phi(edge{x.yes, upEnd}, edge{exact, down})
}

// linearStr is the function i1 list_linear_str(block, elems, count, key, length), which
// compares a string with each element in turn. Mostly the lengths differ.
func (e *emitter) linearStr() ir.Function {
	return e.helper("list_linear_str", e.i1, []llvm.AnyType{e.ptr, e.ptr, e.i64, e.ptr, e.i64}, func(e *emitter) {
		block, elems, count := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.PtrT](1), e.fn.ParamAs[llvm.IntT](2)
		key, length := e.fn.ParamAs[llvm.PtrT](3), e.fn.ParamAs[llvm.IntT](4)
		entry, loop, elem, same, next, found, missing := e.here(), e.block("loop"), e.block("elem"), e.block("same"), e.block("next"), e.block("found"), e.block("missing")
		e.Br(loop)
		e.MoveToEnd(loop)
		i := e.PHI(e.i64, "")
		e.CondBr(e.cmp(llvm.IntULT, i.Value, count), elem, missing)
		e.MoveToEnd(elem)
		ptr, l := e.strElem(block, elems, i.Value)
		e.CondBr(e.cmp(llvm.IntEQ, l, length), same, next)
		e.MoveToEnd(same)
		e.CondBr(e.call(e.strEqual(), key, ptr, length), found, next)
		e.MoveToEnd(next)
		cycle(i, edge{e.c(0), entry}, edge{e.add(i.Value, e.c(1)), next})
		e.Br(loop)
		e.MoveToEnd(found)
		e.Ret(e.yes)
		e.MoveToEnd(missing)
		e.Ret(e.no)
	})
}

// strElem is element i of a list of strings.
func (e *emitter) strElem(block, elems pointer, i value) (ptr pointer, length value) {
	entry := e.at(elems, e.Mul(i, e.c(strEntrySize), ""))
	return e.at(block, e.extend(e.fixed(e.i32, entry, 4))), e.extend(e.fixed(e.i32, e.at(entry, e.c(4)), 4))
}

// searchInt is the function i1 list_search(elems, count, key), a binary search.
func (e *emitter) searchInt() ir.Function {
	return e.helper("list_search", e.i1, []llvm.AnyType{e.ptr, e.i64, e.i64}, func(e *emitter) {
		elems, count, key := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.IntT](1), e.fn.ParamAs[llvm.IntT](2)
		// The key can only be one of the n elements from low on.
		entry, loop, half, done := e.here(), e.block("loop"), e.block("half"), e.block("done")
		e.Br(loop)
		e.MoveToEnd(loop)
		low, n := e.PHI(e.i64, ""), e.PHI(e.i64, "")
		e.CondBr(e.cmp(llvm.IntUGT, n.Value, e.c(1)), half, done)
		e.MoveToEnd(half)
		h := e.LShr(n.Value, e.c(1), "")
		middle := e.add(low.Value, h)
		cycle(low, edge{e.c(0), entry}, edge{e.sel(e.cmp(llvm.IntSLE, e.element(elems, middle), key), middle, low.Value), half})
		cycle(n, edge{count, entry}, edge{e.sub(n.Value, h), half})
		e.Br(loop)
		e.MoveToEnd(done)
		e.Ret(e.cmp(llvm.IntEQ, e.element(elems, low.Value), key))
	})
}

// searchStr is the function i1 list_search_str(block, elems, count, key, length).
func (e *emitter) searchStr() ir.Function {
	return e.helper("list_search_str", e.i1, []llvm.AnyType{e.ptr, e.ptr, e.i64, e.ptr, e.i64}, func(e *emitter) {
		block, elems, count := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.PtrT](1), e.fn.ParamAs[llvm.IntT](2)
		key, length := e.fn.ParamAs[llvm.PtrT](3), e.fn.ParamAs[llvm.IntT](4)
		// The key can only be one of the elements low to high-1.
		entry, loop, half, split, found, missing := e.here(), e.block("loop"), e.block("half"), e.block("split"), e.block("found"), e.block("missing")
		e.Br(loop)
		e.MoveToEnd(loop)
		low, high := e.PHI(e.i64, ""), e.PHI(e.i64, "")
		e.CondBr(e.cmp(llvm.IntULT, low.Value, high.Value), half, missing)
		e.MoveToEnd(half)
		middle := e.LShr(e.add(low.Value, high.Value), e.c(1), "")
		ptr, l := e.strElem(block, elems, middle)
		c := e.call(e.strCompare(), key, length, ptr, l)
		e.CondBr(e.cmp(llvm.IntEQ, c, e.c32(0)), found, split)
		e.MoveToEnd(split)
		below := e.cmp(llvm.IntSLT, c, e.c32(0))
		cycle(low, edge{e.c(0), entry}, edge{e.sel(below, low.Value, e.add(middle, e.c(1))), split})
		cycle(high, edge{count, entry}, edge{e.sel(below, middle, high.Value), split})
		e.Br(loop)
		e.MoveToEnd(found)
		e.Ret(e.yes)
		e.MoveToEnd(missing)
		e.Ret(e.no)
	})
}
