package llvmjit

import (
	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

// Strings are compared as memcmp does, in words that lie completely in both: whole words of
// 8 bytes from the start, and then the last 8 bytes, which may overlap the word before. A
// string of less than 8 bytes is covered by two words of 4, or one of less than 4 by its
// first, middle and last byte.

// word loads a word of a string, with the first byte as the highest if it is for an
// ordered comparison.
func (e *emitter) word(t llvm.IntType, p pointer, off value, ordered bool) value {
	w := e.tuple(t, e.at(p, off))
	if ordered {
		w = e.intrinsic("llvm.bswap", t, w)
	}
	return w
}

// short3 is a string of 1 to 3 bytes as a number, in the order of memcmp.
func (e *emitter) short3(p pointer, length value) value {
	b := func(off value) value { return e.ZExt(e.tuple(e.i8, e.at(p, off)), e.i32, "") }
	first, middle, last := b(e.c(0)), b(e.LShr(length, e.c(1), "")), b(e.sub(length, e.c(1)))
	return e.Or(e.Or(e.Shl(first, e.c32(16), ""), e.Shl(middle, e.c32(8), ""), ""), last, "")
}

// words emits a comparison of the first length bytes of a and b. At a difference it goes
// to differ, with the two words as i64 in the returned phis, and otherwise the current
// block goes on.
func (e *emitter) words(a, b pointer, length value, ordered bool, differ ir.Block) (wa, wb ir.Phi[llvm.IntT]) {
	equal := e.block("equal")
	here := e.here()
	e.MoveToEnd(differ)
	wa, wb = e.PHI(e.i64, ""), e.PHI(e.i64, "")
	e.MoveToEnd(here)
	// check goes to next if x and y are equal.
	check := func(x, y value, next ir.Block) {
		from := e.here()
		x64, y64 := x, y
		if x.Type() != e.i64.AsType() {
			x64, y64 = e.extend(x), e.extend(y)
		}
		e.CondBr(e.cmp(llvm.IntEQ, x, y), next, differ)
		wa.AddIncoming(ir.Incoming[llvm.IntT]{Value: x64, Block: from})
		wb.AddIncoming(ir.Incoming[llvm.IntT]{Value: y64, Block: from})
	}
	load := func(t llvm.IntType, off value) (x, y value) {
		return e.word(t, a, off, ordered), e.word(t, b, off, ordered)
	}

	less8, loop, more, last, four, four2, less4, some := e.block("less8"), e.block("loop"), e.block("more"), e.block("last"),
		e.block("four"), e.block("four2"), e.block("less4"), e.block("some")
	e.CondBr(e.cmp(llvm.IntULT, length, e.c(8)), less8, loop)

	e.MoveToEnd(loop)
	at := e.PHI(e.i64, "")
	x, y := load(e.i64, at.Value)
	check(x, y, more)
	e.MoveToEnd(more)
	next := e.add(at.Value, e.c(8))
	cycle(at, edge{e.c(0), here}, edge{next, more})
	e.CondBr(e.cmp(llvm.IntULE, e.add(next, e.c(8)), length), loop, last)
	e.MoveToEnd(last)
	x, y = load(e.i64, e.sub(length, e.c(8)))
	check(x, y, equal)

	e.MoveToEnd(less8)
	e.CondBr(e.cmp(llvm.IntULT, length, e.c(4)), less4, four)
	e.MoveToEnd(four)
	x, y = load(e.i32, e.c(0))
	check(x, y, four2)
	e.MoveToEnd(four2)
	x, y = load(e.i32, e.sub(length, e.c(4)))
	check(x, y, equal)
	e.MoveToEnd(less4)
	e.CondBr(e.cmp(llvm.IntEQ, length, e.c(0)), equal, some)
	e.MoveToEnd(some)
	check(e.short3(a, length), e.short3(b, length), equal)

	e.MoveToEnd(equal)
	return wa, wb
}

// strEqual is the function i1 str_equal(a, b, length).
func (e *emitter) strEqual() ir.Function {
	return e.helper("str_equal", e.i1, []llvm.AnyType{e.ptr, e.ptr, e.i64}, func(e *emitter) {
		differ := e.block("differ")
		e.words(e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.PtrT](1), e.fn.ParamAs[llvm.IntT](2), false, differ)
		e.Ret(e.yes)
		e.MoveToEnd(differ)
		e.Ret(e.no)
	})
}

// strCompare is the function i32 str_compare(a, length, b, length): less than, equal to or
// greater than 0.
func (e *emitter) strCompare() ir.Function {
	return e.helper("str_compare", e.i32, []llvm.AnyType{e.ptr, e.i64, e.ptr, e.i64}, func(e *emitter) {
		a, lenA, b, lenB := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.IntT](1), e.fn.ParamAs[llvm.PtrT](2), e.fn.ParamAs[llvm.IntT](3)
		differ := e.block("differ")
		wa, wb := e.words(a, b, e.sel(e.cmp(llvm.IntULT, lenA, lenB), lenA, lenB), true, differ)
		e.Ret(e.Trunc(e.sub(lenA, lenB), e.i32, "")) // both fit an i32
		e.MoveToEnd(differ)
		e.Ret(e.sel(e.cmp(llvm.IntULT, wa.Value, wb.Value), e.c32(-1), e.c32(1)))
	})
}

// bcTruelen is the function i64 bctruelen(s, length): the length without trailing blanks.
func (e *emitter) bcTruelen() ir.Function {
	return e.helper("bctruelen", e.i64, []llvm.AnyType{e.ptr, e.i64}, func(e *emitter) {
		s, length := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.IntT](1)
		const blanks = 0x2020202020202020
		entry := e.here()
		words, word, found, blank, bytes, byteAt, done := e.block("words"), e.block("word"), e.block("found"), e.block("blank"),
			e.block("bytes"), e.block("byte"), e.block("done")
		e.Br(words)

		// n is the length so far, first in steps of 8 and then of 1.
		e.MoveToEnd(words)
		n := e.PHI(e.i64, "")
		e.CondBr(e.cmp(llvm.IntUGE, n.Value, e.c(8)), word, bytes)
		e.MoveToEnd(word)
		less := e.sub(n.Value, e.c(8))
		others := e.Xor(e.tuple(e.i64, e.at(s, less)), e.c(blanks), "")
		e.CondBr(e.cmp(llvm.IntEQ, others, e.c(0)), blank, found)
		e.MoveToEnd(blank)
		cycle(n, edge{length, entry}, edge{less, blank})
		e.Br(words)
		e.MoveToEnd(found)
		zeros := e.intrinsic("llvm.ctlz", e.i64, others, e.yes)
		e.Ret(e.sub(n.Value, e.LShr(zeros, e.c(3), "")))

		e.MoveToEnd(bytes)
		m := e.PHI(e.i64, "")
		e.CondBr(e.cmp(llvm.IntEQ, m.Value, e.c(0)), done, byteAt)
		e.MoveToEnd(byteAt)
		less = e.sub(m.Value, e.c(1))
		cycle(m, edge{n.Value, words}, edge{less, byteAt})
		e.CondBr(e.cmp(llvm.IntEQ, e.tuple(e.i8, e.at(s, less)), e.ctx.ConstInt(e.i8, ' ').Value), bytes, done)
		e.MoveToEnd(done)
		e.Ret(m.Value)
	})
}

// nameLength is the function i64 namestrlen(s): the bytes of a name before the first 0, at
// most 64.
func (e *emitter) nameLength() ir.Function {
	return e.helper("namestrlen", e.i64, []llvm.AnyType{e.ptr}, func(e *emitter) {
		s, entry := e.fn.ParamAs[llvm.PtrT](0), e.here()
		loop, next, found, full := e.block("loop"), e.block("next"), e.block("found"), e.block("full")
		e.Br(loop)
		e.MoveToEnd(loop)
		at := e.PHI(e.i64, "")
		w := e.tuple(e.i64, e.at(s, at.Value))
		// The lowest bit that is set belongs to the first byte that is 0.
		const ones, highs = 0x0101010101010101, -0x7F7F7F7F7F7F7F80
		zero := e.And(e.And(e.sub(w, e.c(ones)), e.Not(w, ""), ""), e.c(highs), "")
		e.CondBr(e.cmp(llvm.IntEQ, zero, e.c(0)), next, found)
		e.MoveToEnd(next)
		after := e.add(at.Value, e.c(8))
		cycle(at, edge{e.c(0), entry}, edge{after, next})
		e.CondBr(e.cmp(llvm.IntULT, after, e.c(64)), loop, full)
		e.MoveToEnd(full)
		e.Ret(e.c(64))
		e.MoveToEnd(found)
		zeros := e.intrinsic("llvm.cttz", e.i64, zero, e.yes)
		e.Ret(e.add(at.Value, e.LShr(zeros, e.c(3), "")))
	})
}

// strLen is the length of a string, without trailing blanks if it is a bpchar.
func (x *exprState) strLen(v *regValue, bpchar bool) value {
	if !bpchar {
		return v.aux
	}
	if v.konst == 0 {
		return x.call(x.bcTruelen(), v.ptr, v.aux)
	}
	// That of a constant is computed once per call. A NULL has the length 0.
	if length, ok := x.trimmed[v.konst]; ok {
		return length
	}
	here := x.here()
	x.MoveToEnd(x.once)
	c := x.constant(v.konst - 1)
	length := x.call(x.bcTruelen(), c.ptr, c.aux)
	x.MoveToEnd(here)
	x.trimmed[v.konst] = length
	return length
}

// string2 is a comparison of two strings. A NULL has the length 0 and can be compared too.
func (x *exprState) string2(s *jit.Step, null value, a, b *regValue) regValue {
	lenA, lenB := x.strLen(a, s.Trim[0]), x.strLen(b, s.Trim[1])
	if s.Fn != jit.FnEq && s.Fn != jit.FnNe {
		c := x.call(x.strCompare(), a.ptr, lenA, b.ptr, lenB)
		return regValue{null: null, val: x.cmp(intPred(s.Fn), c, x.c32(0))}
	}
	equal := x.sameString(a.ptr, lenA, b.ptr, lenB)
	if s.Fn == jit.FnNe {
		equal = x.not(equal)
	}
	return regValue{null: null, val: equal}
}

// sameString reports whether two strings are equal. Most often their lengths differ.
func (e *emitter) sameString(a pointer, lenA value, b pointer, lenB value) value {
	compare, after := e.block(""), e.block("")
	from := e.here()
	e.CondBr(e.cmp(llvm.IntEQ, lenA, lenB), compare, after)
	e.MoveToEnd(compare)
	equal := e.call(e.strEqual(), a, b, lenA)
	e.Br(after)
	e.MoveToEnd(after)
	return e.phi(edge{e.no, from}, edge{equal, compare})
}
