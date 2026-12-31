package llvmjit

import (
	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

// The search for the group of a row: LookupTupleHashEntry, in the table of
// internal/jit/group.go.

// groupKey is a jit.groupKey in registers. The length of a string is in its regValue.
type groupKey struct {
	val, aux, off value // off is nil but for a string
	long          value // a string of more than 8 bytes
}

// lookup emits EEOP_GROUP_LOOKUP: it points x.states to the states of the group. A row
// whose key is not in the table goes to redo, after its key has been noted.
func (x *exprState) lookup() {
	l := &x.layout.Groups
	keys := make([]groupKey, len(x.p.Keys))
	h := x.c(0)
	for i, r := range x.p.Keys {
		v := &x.regs[r]
		k := x.groupKey(x.p.Regs[r], v)
		word := x.add(k.val, x.Mul(x.SExt(k.aux, x.i64, ""), x.c(jit.HashAux), ""))
		if !k.long.IsNil() {
			long, after := x.block("long"), x.block("")
			from := x.here()
			x.CondBr(k.long, long, after)
			x.MoveToEnd(long)
			mixed := x.Xor(word, x.call(x.strHash(), v.ptr, v.aux), "")
			x.Br(after)
			x.MoveToEnd(after)
			word = x.phi(edge{word, from}, edge{mixed, long})
		}
		keys[i], h = k, x.hashMix(h, word)
	}
	tag := x.LShr(h, x.c(48), "")

	probe, used, same, next, found, unknown := x.block("probe"), x.block("used"), x.block("same"), x.block("next"), x.block("found"), x.block("unknown")
	from := x.here()
	x.Br(probe)
	x.MoveToEnd(probe)
	slot := x.PHI(x.i64, "slot")
	at := x.Shl(x.And(slot.Value, x.c(int64(2*x.p.Groups-1)), ""), x.c(2), "")
	entry := x.extend(x.aligned(x.i32, x.at(x.st, x.add(at, x.c(int64(l.Index)))), 4))
	x.CondBr(x.cmp(llvm.IntEQ, entry, x.c(0)), unknown, used)
	x.MoveToEnd(used)
	x.CondBr(x.cmp(llvm.IntEQ, x.LShr(entry, x.c(16), ""), tag), same, next)
	x.MoveToEnd(next)
	cycle(slot, edge{h, from}, edge{x.add(slot.Value, x.c(1)), next})
	x.Br(probe)

	x.MoveToEnd(same)
	number := x.sub(x.And(entry, x.c(0xFFFF), ""), x.c(1))
	known := x.at(x.st, x.add(x.Mul(number, x.c(int64(l.KeySize)), ""), x.c(int64(l.Keys))))
	field := func(i int, off int64) pointer {
		return x.at(known, x.c(jit.GroupKeyHeader+jit.GroupKeySize*int64(i)+off))
	}
	other := x.c(0)
	for i, k := range keys {
		other = x.Or(other, x.Xor(k.val, x.aligned(x.i64, field(i, 0), 8), ""), "")
		other = x.Or(other, x.extend(x.Xor(k.aux, x.aligned(x.i32, field(i, jit.GroupKeyAux), 4), "")), "")
	}
	equal := x.block("")
	x.CondBr(x.cmp(llvm.IntEQ, other, x.c(0)), equal, next)
	x.MoveToEnd(equal)
	for i, k := range keys {
		if k.long.IsNil() {
			continue
		}
		long, after := x.block("long"), x.block("")
		x.CondBr(k.long, long, after)
		x.MoveToEnd(long)
		v := &x.regs[x.p.Keys[i]]
		b := x.at(x.st, x.extend(x.aligned(x.i32, field(i, jit.GroupKeyOff), 4)))
		x.CondBr(x.call(x.strEqual(), v.ptr, b, v.aux), after, next)
		x.MoveToEnd(after)
	}
	group := x.extend(x.aligned(x.i32, known, 4))
	x.Br(found)

	x.MoveToEnd(unknown)
	row := x.at(x.st, x.c(int64(l.Row)))
	x.Store(h, row).SetAlign(8)
	x.Store(x.c32(1), x.at(row, x.c(jit.GroupRowUnknown))).SetAlign(4)
	for i, k := range keys {
		to := x.at(row, x.c(jit.GroupRowSize+jit.GroupKeySize*int64(i)))
		x.Store(k.val, to).SetAlign(8)
		x.Store(k.aux, x.at(to, x.c(jit.GroupKeyAux))).SetAlign(4)
		off := x.c32(0)
		if !k.off.IsNil() {
			off = x.Trunc(k.off, x.i32, "")
		}
		x.Store(off, x.at(to, x.c(jit.GroupKeyOff))).SetAlign(4)
	}
	x.Br(x.redo)

	x.MoveToEnd(found)
	size := aggStateSize * int64(len(x.p.Aggs))
	x.states = x.at(x.st, x.add(x.Mul(group, x.c(size), ""), x.c(int64(x.layout.Aggs))))
}

// groupKey is groupValue of package jit.
func (x *exprState) groupKey(class jit.Class, v *regValue) groupKey {
	minus1 := func(aux value) value {
		if x.isNo(v.null) {
			return aux
		}
		return x.sel(v.null, x.c32(-1), aux)
	}
	zero := func(val value) value {
		if x.isNo(v.null) {
			return val
		}
		return x.sel(v.null, x.c(0), val)
	}
	switch class {
	case jit.ClassBool:
		return groupKey{val: zero(x.extend(v.val)), aux: minus1(x.c32(0))}
	case jit.ClassDec:
		return groupKey{val: zero(v.val), aux: minus1(v.aux)}
	case jit.ClassStr:
	default:
		return groupKey{val: zero(v.val), aux: minus1(x.c32(0))}
	}
	// The first 8 bytes. A shorter string is at the end of the word that is read, if there
	// is one; that of a NULL, too, has the length 0.
	off := x.sub(x.PtrToInt(v.ptr, x.i64, ""), x.PtrToInt(x.page, x.i64, ""))
	x.unless(x.and(x.cmp(llvm.IntULT, off, x.c(8)), x.cmp(llvm.IntULT, x.sub(v.aux, x.c(1)), x.c(7))), x.redo)
	short := x.cmp(llvm.IntULT, v.aux, x.c(8))
	missing := x.sel(short, x.sub(x.c(8), v.aux), x.c(0))
	from := x.sel(x.cmp(llvm.IntEQ, v.aux, x.c(0)), x.c(0), x.sub(off, missing))
	half := x.Shl(missing, x.c(2), "") // of the bits, as a shift by 64 has no value
	val := x.LShr(x.LShr(x.tuple(x.i64, x.at(x.page, from)), half, ""), half, "")
	return groupKey{val: val, aux: minus1(x.Trunc(v.aux, x.i32, "")), off: off, long: x.cmp(llvm.IntUGT, v.aux, x.c(8))}
}

func (e *emitter) hashMix(h, word value) value {
	h = e.Mul(e.Xor(h, word, ""), e.c(jit.HashMul), "")
	return e.Xor(h, e.LShr(h, e.c(32), ""), "")
}

// strHash is the function i64 str_hash(s, length) for a length of more than 8: hashString of
// package jit.
func (e *emitter) strHash() ir.Function {
	return e.helper("str_hash", e.i64, []llvm.AnyType{e.ptr, e.i64}, func(e *emitter) {
		s, length, entry := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.IntT](1), e.here()
		loop, word, rest, last, done := e.block("loop"), e.block("word"), e.block("rest"), e.block("last"), e.block("done")
		e.Br(loop)
		e.MoveToEnd(loop)
		at, h := e.PHI(e.i64, ""), e.PHI(e.i64, "")
		next := e.add(at.Value, e.c(8))
		e.CondBr(e.cmp(llvm.IntULE, next, length), word, rest)
		e.MoveToEnd(word)
		mixed := e.hashMix(h.Value, e.tuple(e.i64, e.at(s, at.Value)))
		cycle(at, edge{e.c(8), entry}, edge{next, word})
		cycle(h, edge{e.c(0), entry}, edge{mixed, word})
		e.Br(loop)
		e.MoveToEnd(rest)
		e.CondBr(e.cmp(llvm.IntULT, at.Value, length), last, done)
		e.MoveToEnd(last)
		e.Ret(e.hashMix(h.Value, e.tuple(e.i64, e.at(s, e.sub(length, e.c(8))))))
		e.MoveToEnd(done)
		e.Ret(h.Value)
	})
}
