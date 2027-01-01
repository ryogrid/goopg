package llvmjit

import (
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

// The counterpart of llvmjit_emit.h: helpers that make emitting IR shorter.

type (
	value   = llvm.Value[llvm.IntT]
	pointer = llvm.Value[llvm.PtrT]
)

// emitter builds the body of one function.
type emitter struct {
	*ir.Builder
	ctx *llvm.Context
	mod *ir.Module
	fn  ir.Function
	*shared
}

// shared is what the functions of a module have in common.
type shared struct {
	i1, i8, i16, i32, i64 llvm.IntType
	ptr                   llvm.PtrType
	no, yes               value
	library               libraryUse
	functions             map[string]ir.Function
	tables                map[string]pointer
	unlikely, invariant   llvm.Metadata
}

func newShared(ctx *llvm.Context) *shared {
	s := &shared{
		i1: ctx.Int(1), i8: ctx.Int(8), i16: ctx.Int(16), i32: ctx.Int(32), i64: ctx.Int(64), ptr: ctx.Ptr(0),
		no: ctx.ConstBool(false), yes: ctx.ConstBool(true),
		functions: map[string]ir.Function{}, tables: map[string]pointer{},
		invariant: ctx.MDNode(),
	}
	weight := func(w uint64) llvm.Metadata { return ctx.ValueAsMetadata(ctx.ConstInt(s.i32, w)) }
	s.unlikely = ctx.MDNode(ctx.MDString("branch_weights"), weight(1), weight(2000))
	return s
}

// function adds a function to the module, with the attributes that all have: it does not
// unwind, and calls no function of libc. It has no block yet. The caller closes the emitter.
func (s *shared) function(mod *ir.Module, name string, ret llvm.AnyType, params ...llvm.AnyType) *emitter {
	ctx := mod.Context()
	fn := mod.NewFunction(name, ctx.Fn(ret, params, false))
	fn.AddAttr(llvm.AttrFunction, ctx.EnumAttrName("nounwind", 0))
	fn.AddAttr(llvm.AttrFunction, ctx.StringAttr("no-builtins", ""))
	return &emitter{Builder: ir.NewBuilder(ctx), ctx: ctx, mod: mod, fn: fn, shared: s}
}

// helper returns a function of the library, which only reads the memory its arguments point
// to. If the module has functions of its own, body emits it when it is first used.
func (e *emitter) helper(name string, ret llvm.AnyType, params []llvm.AnyType, body func(e *emitter)) ir.Function {
	fn, ok := e.functions[name]
	if !ok {
		symbol := name
		if e.library != libraryInternal {
			symbol = libraryPrefix + name
		}
		h := e.function(e.mod, symbol, ret, params...)
		if e.library == libraryInternal {
			h.fn.SetLinkage(llvm.LinkageInternal)
		}
		h.fn.AddAttr(llvm.AttrFunction, e.ctx.EnumAttrName("willreturn", 0))
		h.fn.AddAttr(llvm.AttrFunction, e.ctx.EnumAttrName("memory", 1)) // argmem: read
		if e.library != libraryDeclared {
			h.MoveToEnd(h.block("entry"))
			body(h)
		}
		h.Close()
		fn = h.fn
		e.functions[name] = fn
	}
	return fn
}

// table returns a constant array of i64.
func (e *emitter) table(name string, elems []int64) pointer {
	t, ok := e.tables[name]
	if !ok {
		consts := make([]llvm.AnyValue, len(elems))
		for i, v := range elems {
			consts[i] = e.c(v)
		}
		g := e.mod.NewGlobalConst(name, e.ctx.ConstArray(e.i64, consts...))
		g.SetLinkage(llvm.LinkageInternal)
		t = g.Value
		e.tables[name] = t
	}
	return t
}

func (e *emitter) block(name string) ir.Block { return e.fn.NewBlock(name) }

// here is the block that is being filled.
func (e *emitter) here() ir.Block {
	b, _ := e.CurrentBlock()
	return b
}

func (e *emitter) c(v int64) value   { return e.ctx.ConstSInt(e.i64, v).Value }
func (e *emitter) c32(v int32) value { return e.ctx.ConstSInt(e.i32, int64(v)).Value }

func (e *emitter) add(a, b value) value { return e.Add(a, b, "") }
func (e *emitter) sub(a, b value) value { return e.Sub(a, b, "") }

func (e *emitter) cmp(pred llvm.IntPred, a, b value) value { return e.ICmp(pred, a, b, "") }

func (e *emitter) sel(cond, a, b value) value { return e.Select(cond, a, b, "") }

func (e *emitter) extend(v value) value { return e.ZExt(v, e.i64, "") }

func (e *emitter) isNo(v value) bool  { return v.RawRef() == e.no.RawRef() }
func (e *emitter) isYes(v value) bool { return v.RawRef() == e.yes.RawRef() }

// The three operators fold constants, so that code for a NULL that cannot be is not even
// generated.

func (e *emitter) or(a, b value) value {
	switch {
	case e.isNo(a) || e.isYes(b):
		return b
	case e.isNo(b) || e.isYes(a):
		return a
	}
	return e.Or(a, b, "")
}

func (e *emitter) and(a, b value) value {
	switch {
	case e.isYes(a) || e.isNo(b):
		return b
	case e.isYes(b) || e.isNo(a):
		return a
	}
	return e.And(a, b, "")
}

func (e *emitter) not(a value) value {
	switch {
	case e.isNo(a):
		return e.yes
	case e.isYes(a):
		return e.no
	}
	return e.Not(a, "")
}

// at is p + off, without any promise about where that is.
func (e *emitter) at(p pointer, off value) pointer { return e.PtrAdd(p, off, "") }

// tuple loads from a tuple, where nothing is aligned.
func (e *emitter) tuple(t llvm.IntType, p pointer) value { return e.aligned(t, p, 1) }

func (e *emitter) aligned(t llvm.IntType, p pointer, align uint32) value {
	l := e.Load(p, t, "")
	l.SetAlign(align)
	return l.Value
}

// fixed loads what does not change during the call.
func (e *emitter) fixed(t llvm.IntType, p pointer, align uint32) value {
	l := e.Load(p, t, "")
	l.SetAlign(align)
	ir.AttachMetadata(l, "invariant.load", e.invariant)
	return l.Value
}

// unless goes to the block to if cond is true, which is rare, or else on in a new block.
func (e *emitter) unless(cond value, to ir.Block) {
	if e.isNo(cond) {
		return
	}
	next := e.block("")
	ir.AttachMetadata(e.CondBr(cond, to, next), "prof", e.unlikely)
	e.MoveToEnd(next)
}

// edgeOf is a value on the way from a block.
type edgeOf[T llvm.Kind] struct {
	val  llvm.Value[T]
	from ir.Block
}

type edge = edgeOf[llvm.IntT]

// phi is the value at the start of the current block.
func (e *emitter) phi(edges ...edge) value { return phiOf(e, edges...) }

func phiOf[T llvm.Kind](e *emitter, edges ...edgeOf[T]) llvm.Value[T] {
	first := edges[0].val
	incoming := make([]ir.Incoming[T], len(edges))
	same := true
	for i, x := range edges {
		same = same && x.val.RawRef() == first.RawRef()
		incoming[i] = ir.Incoming[T]{Value: x.val, Block: x.from}
	}
	if same {
		return first
	}
	phi := e.PHI(first.Type(), "")
	phi.AddIncoming(incoming...)
	return phi.Value
}

// cycle completes a phi at the start of a loop.
func cycle(phi ir.Phi[llvm.IntT], first, next edge) {
	phi.AddIncoming(ir.Incoming[llvm.IntT]{Value: first.val, Block: first.from}, ir.Incoming[llvm.IntT]{Value: next.val, Block: next.from})
}

// withOverflow is op, one of sadd, ssub and smul, on i64.
func (e *emitter) withOverflow(op string, a, b value) (result, overflow value) {
	in, _ := ir.FindIntrinsic("llvm." + op + ".with.overflow")
	fn, _ := in.Declaration(e.mod, []llvm.AnyType{e.i64})
	r := e.Call[llvm.StructT](fn, []llvm.AnyValue{a, b}, "")
	return e.ExtractValue[llvm.IntT](r, []uint32{0}, ""), e.ExtractValue[llvm.IntT](r, []uint32{1}, "")
}

// intrinsic calls an intrinsic function on one type.
func (e *emitter) intrinsic(name string, t llvm.IntType, args ...llvm.AnyValue) value {
	in, _ := ir.FindIntrinsic(name)
	fn, _ := in.Declaration(e.mod, []llvm.AnyType{t})
	return e.Call[llvm.IntT](fn, args, "").Value
}

// call calls a helper that returns one integer.
func (e *emitter) call(fn ir.Function, args ...llvm.AnyValue) value {
	return e.Call[llvm.IntT](fn, args, "").Value
}

// call3 calls a helper that returns a struct of three integers.
func (e *emitter) call3(fn ir.Function, args ...llvm.AnyValue) (a, b, c value) {
	r := e.Call[llvm.StructT](fn, args, "")
	part := func(i uint32) value { return e.ExtractValue[llvm.IntT](r, []uint32{i}, "") }
	return part(0), part(1), part(2)
}

// ret3 returns three integers as a struct.
func (e *emitter) ret3(t llvm.StructType, a, b, c value) {
	r := t.Poison()
	for i, v := range []value{a, b, c} {
		r = e.InsertValue(r, v, []uint32{uint32(i)}, "")
	}
	e.Ret(r)
}
