package llvmjit

import (
	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

const maxPow10 = 18 // the last power of ten in an int64

func (e *emitter) pow10(exponent value) value {
	pow := make([]int64, maxPow10+1)
	pow[0] = 1
	for i := 1; i < len(pow); i++ {
		pow[i] = pow[i-1] * 10
	}
	return e.element(e.table("pow10", pow), exponent)
}

// element is entry i of a table.
func (e *emitter) element(table pointer, i value) value {
	return e.fixed(e.i64, e.at(table, e.Shl(i, e.c(3), "")), 8)
}

// smallInverses are multipliers for a division of a base-10000 digit by 10, 100 and 1000:
// d / 10^i == d * smallInverses[i] >> 32.
var smallInverses = []int64{0, 429496730, 42949673, 4294968}

// decodeNumeric is the function
//
//	{mantissa, scale, ok} decode_numeric(payload, length)
//
// for a NumericData, as decodeNumeric of package jit defines it: also what is not ok.
func (e *emitter) decodeNumeric() ir.Function {
	t := e.ctx.Struct([]llvm.AnyType{e.i64, e.i32, e.i1}, false)
	return e.helper("decode_numeric", t, []llvm.AnyType{e.ptr, e.i64}, func(e *emitter) {
		payload, length := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.IntT](1)
		i16 := func(v uint64) value { return e.ctx.ConstInt(e.i16, v).Value }
		bit := func(v value, mask uint64) value { return e.cmp(llvm.IntNE, e.And(v, i16(mask), ""), i16(0)) }
		refused := e.block("refused")

		e.unless(e.Or(e.cmp(llvm.IntULT, length, e.c(2)), e.Trunc(length, e.i1, ""), ""), refused)
		header := e.tuple(e.i16, payload)
		short, long, digits := e.block("short"), e.block("long"), e.block("digits")
		e.CondBr(bit(header, 0x8000), short, long)

		// NUMERIC_SHORT; a further bit is one of the special values
		e.MoveToEnd(short)
		e.unless(bit(header, 0x4000), refused)
		negative1 := bit(header, 0x2000)
		scale1 := e.And(e.LShr(e.ZExt(header, e.i32, ""), e.c32(7), ""), e.c32(0x3F), "")
		weight1 := e.AShr(e.Shl(e.ZExt(header, e.i32, ""), e.c32(25), ""), e.c32(25), "") // 7 bits with the sign
		shortEnd := e.here()
		e.Br(digits)

		// NUMERIC_POS, NUMERIC_NEG
		e.MoveToEnd(long)
		e.unless(e.cmp(llvm.IntULT, length, e.c(4)), refused)
		negative2 := bit(header, 0x4000)
		scale2 := e.And(e.ZExt(header, e.i32, ""), e.c32(0x3FFF), "")
		e.unless(e.cmp(llvm.IntUGT, scale2, e.c32(255)), refused)
		weight2 := e.SExt(e.tuple(e.i16, e.at(payload, e.c(2))), e.i32, "")
		longEnd := e.here()
		e.Br(digits)

		e.MoveToEnd(digits)
		negative := e.phi(edge{negative1, shortEnd}, edge{negative2, longEnd})
		scale := e.phi(edge{scale1, shortEnd}, edge{scale2, longEnd})
		weight := e.phi(edge{weight1, shortEnd}, edge{weight2, longEnd})
		start := e.phi(edge{e.c(2), shortEnd}, edge{e.c(4), longEnd})
		e.unless(e.cmp(llvm.IntUGT, e.sub(length, start), e.c(2*jit.MaxNumericDigits)), refused)
		// The first digit counts 10^exponent0 units of the mantissa, each other 10^-4 of
		// the one before it.
		exponent0 := e.SExt(e.Add(e.Shl(weight, e.c32(2), ""), scale, ""), e.i64, "")
		before := e.here()
		loop, whole, fraction, add, done := e.block("loop"), e.block("whole"), e.block("fraction"), e.block("add"), e.block("done")
		e.CondBr(e.cmp(llvm.IntULT, start, length), loop, done)

		e.MoveToEnd(loop)
		at, exponent, sum := e.PHI(e.i64, ""), e.PHI(e.i64, ""), e.PHI(e.i64, "")
		d := e.extend(e.tuple(e.i16, e.at(payload, at.Value)))
		e.unless(e.Or(e.cmp(llvm.IntUGE, d, e.c(10000)), e.cmp(llvm.IntSGT, exponent.Value, e.c(maxPow10)), ""), refused)
		e.CondBr(e.cmp(llvm.IntSGE, exponent.Value, e.c(0)), whole, fraction)

		e.MoveToEnd(whole)
		term1, bad := e.withOverflow("smul", d, e.pow10(exponent.Value))
		e.unless(bad, refused)
		wholeEnd := e.here()
		e.Br(add)

		// The digit has decimal places below the scale, which must be 0.
		e.MoveToEnd(fraction)
		below := e.sub(e.c(0), exponent.Value)
		divide, ignore := e.block(""), e.block("")
		e.CondBr(e.cmp(llvm.IntULT, below, e.c(4)), divide, ignore)
		e.MoveToEnd(divide)
		term2 := e.LShr(e.Mul(d, e.element(e.table("small_inverses", smallInverses), below), ""), e.c(32), "")
		e.unless(e.cmp(llvm.IntNE, e.Mul(term2, e.pow10(below), ""), d), refused)
		divideEnd := e.here()
		e.Br(add)
		e.MoveToEnd(ignore)
		e.unless(e.cmp(llvm.IntNE, d, e.c(0)), refused)
		ignoreEnd := e.here()
		e.Br(add)

		e.MoveToEnd(add)
		term := e.phi(edge{term1, wholeEnd}, edge{term2, divideEnd}, edge{e.c(0), ignoreEnd})
		lower := e.sub(exponent.Value, e.c(4))
		total, tooMuch := e.withOverflow("sadd", sum.Value, term)
		e.unless(tooMuch, refused)
		end, next := e.here(), e.add(at.Value, e.c(2))
		e.CondBr(e.cmp(llvm.IntULT, next, length), loop, done)
		cycle(at, edge{start, before}, edge{next, end})
		cycle(exponent, edge{exponent0, before}, edge{lower, end})
		cycle(sum, edge{e.c(0), before}, edge{total, end})

		e.MoveToEnd(done)
		m := e.phi(edge{e.c(0), before}, edge{total, end})
		e.ret3(t, e.sel(negative, e.sub(e.c(0), m), m), scale, e.yes)

		e.MoveToEnd(refused)
		e.ret3(t, e.c(0), e.c32(0), e.no)
	})
}

// align brings two decimals to the larger of their scales, as align of package jit does,
// or goes to redo.
func (x *exprState) align(a, b *regValue) (valA, valB, scale value) {
	by := x.Sub(b.aux, a.aux, "")
	first := x.cmp(llvm.IntSGE, by, x.c32(0)) // a has the smaller scale
	by = x.extend(x.intrinsic("llvm.abs", x.i32, by, x.no))
	x.unless(x.cmp(llvm.IntUGT, by, x.c(maxPow10)), x.redo)
	scaled, bad := x.withOverflow("smul", x.sel(first, a.val, b.val), x.pow10(by))
	x.unless(bad, x.redo)
	return x.sel(first, scaled, a.val), x.sel(first, b.val, scaled), x.sel(first, b.aux, a.aux)
}

// decimal2 is the comparison or arithmetic fn of two decimals that are not NULL.
func (x *exprState) decimal2(fn jit.Fn, a, b *regValue) regValue {
	v := regValue{null: x.no}
	if fn == jit.FnMul {
		v.aux = x.Add(a.aux, b.aux, "")
		var bad value
		v.val, bad = x.withOverflow("smul", a.val, b.val)
		x.unless(x.or(bad, x.cmp(llvm.IntSGT, v.aux, x.c32(jit.MaxNumericScale))), x.redo)
		return v
	}
	valA, valB, scale := x.align(a, b)
	if fn.IsComparison() {
		v.val = x.cmp(intPred(fn), valA, valB)
		return v
	}
	var bad value
	v.val, bad = x.withOverflow(overflowOp(fn), valA, valB)
	v.aux = scale
	x.unless(x.or(bad, x.cmp(llvm.IntSGT, scale, x.c32(jit.MaxNumericScale))), x.redo)
	return v
}
