package llvmjit

import (
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

// Offsets in the structures of package jit.
const (
	rowSize   = int64(unsafe.Sizeof(jit.Row{}))
	rowNatts  = int64(unsafe.Offsetof(jit.Row{}.Natts))
	rowBitmap = int64(unsafe.Offsetof(jit.Row{}.Bitmap))
	rowData   = int64(unsafe.Offsetof(jit.Row{}.Data))
	rowEnd    = int64(unsafe.Offsetof(jit.Row{}.End))

	stateFirst = int64(unsafe.Offsetof(jit.StateHeader{}.First))
	stateCount = int64(unsafe.Offsetof(jit.StateHeader{}.Count))
	stateNSel  = int64(unsafe.Offsetof(jit.StateHeader{}.NSel))
	stateStop  = int64(unsafe.Offsetof(jit.StateHeader{}.Stop))

	blockColumnSize  = int64(unsafe.Sizeof(jit.BlockColumn{}))
	blockColumnVal   = int64(unsafe.Offsetof(jit.BlockColumn{}.Val))
	blockColumnAux   = int64(unsafe.Offsetof(jit.BlockColumn{}.Aux))
	blockColumnState = int64(unsafe.Offsetof(jit.BlockColumn{}.State))
)

// kernel is the function that is being generated: a loop over the rows, and in it the
// program.
type kernel struct {
	*emitter
	p      *jit.KernelProgram
	layout jit.Layout
	flags  jit.Flags
	instr  *jit.Instrumentation

	page, st pointer       // over a block, page is its strings
	inner    pointer       // the array of BlockColumn of a block
	once     ir.Block      // runs once per call; the program may add to it
	trimmed  map[int]value // the lengths of constants without trailing blanks, computed there

	// Of the current row.
	index                    value // i64
	nsel                     value // its entry of the selection vector, or the rows passed; i64
	natts, bitmap, data, end value // of jit.Row, i64
	pass, reject, redo       ir.Block
}

// compileKernel adds the kernel (04 §5) to the module.
//
// It is one function. PostgreSQL makes one that evaluates the expression and one that
// deforms the tuple, and has LLVM inline the second.
func compileKernel(mod *ir.Module, p *jit.KernelProgram, name string, level optLevel, flags jit.Flags, instr *jit.Instrumentation) {
	sh := newShared(mod.Context())
	if level == optLess {
		sh.library = libraryDeclared
	}
	e := sh.function(mod, name, sh.i32, sh.ptr, sh.ptr, sh.ptr)
	defer e.Close()
	e.MoveToEnd(e.block("entry"))
	for i := range uint(3) {
		e.fn.Param(i).AddAttr(e.ctx.EnumAttrName("noalias", 0))
	}
	k := &kernel{
		emitter: e, p: p, layout: p.Layout(), flags: flags, instr: instr,
		page: e.fn.ParamAs[llvm.PtrT](0), st: e.fn.ParamAs[llvm.PtrT](2), once: e.here(), trimmed: map[int]value{},
		pass: e.block("pass"), reject: e.block("reject"), redo: e.block("redo"),
	}
	rows := e.fn.ParamAs[llvm.PtrT](1)
	start, loop, next, done := e.block("start"), e.block("loop"), e.block("next"), e.block("done")

	e.MoveToEnd(start)
	header := func(off int64) pointer { return e.at(k.st, e.c(off)) }
	load := func(off int64) value { return e.extend(e.aligned(e.i32, header(off), 4)) }
	first, count, nsel0 := load(stateFirst), load(stateCount), load(stateNSel)
	e.CondBr(e.cmp(llvm.IntULT, first, count), loop, done)

	e.MoveToEnd(loop)
	i, nsel := e.PHI(e.i64, "i"), e.PHI(e.i64, "nsel")
	k.index, k.nsel = i.Value, nsel.Value
	if p.Kind.OverBlock() {
		k.inner = rows
	} else {
		row := e.at(rows, e.Mul(i, e.c(rowSize), ""))
		field := func(off int64) value { return e.extend(e.aligned(e.i16, e.at(row, e.c(off)), 2)) }
		k.natts, k.bitmap, k.data, k.end = field(rowNatts), field(rowBitmap), field(rowData), field(rowEnd)
	}
	selected := e.add(k.nsel, e.c(1))
	if p.RedoBitmaps() {
		e.unless(e.cmp(llvm.IntNE, k.bitmap, e.c(0)), k.redo)
	}
	switch {
	case len(p.Columns) == 0 || p.Kind.OverBlock():
		k.compileExpr(noBitmap)
	case flags&jit.PGJIT_DEFORM == 0:
		k.compileExpr(anyBitmap)
	case p.RedoBitmaps():
		k.compileExpr(noBitmap)
	default:
		// The program is there twice, up to the step that locates the last columns. A test
		// for each column whether there is a bitmap would make tuples without one slower.
		without, with := e.block("no_bitmap"), e.block("bitmap")
		e.CondBr(e.cmp(llvm.IntEQ, k.bitmap, e.c(0)), without, with)
		k.compileTwice(without, with)
	}

	sel := func(entry value) {
		at := e.add(e.Shl(k.nsel, e.c(1), ""), e.c(int64(k.layout.Sel)))
		e.Store(entry, e.at(k.st, at)).SetAlign(2)
		e.Br(next)
	}
	index := func() value { return e.Trunc(i, e.i16, "") }
	e.MoveToEnd(k.pass)
	agg := p.Kind.Aggregates()
	if agg {
		e.Br(next)
	} else {
		sel(index())
	}
	e.MoveToEnd(k.redo)
	if agg {
		e.Br(done)
	} else {
		sel(e.Or(index(), e.ctx.ConstInt(e.i16, jit.SelRedo), ""))
	}
	e.MoveToEnd(k.reject)
	e.Br(next)

	e.MoveToEnd(next)
	ways := []edge{{selected, k.pass}, {k.nsel, k.reject}}
	if !agg {
		ways = append(ways, edge{selected, k.redo})
	}
	nselNext := e.phi(ways...)
	iNext := e.add(i.Value, e.c(1))
	e.CondBr(e.cmp(llvm.IntULT, iNext, count), loop, done)
	cycle(i, edge{first, start}, edge{iNext, next})
	cycle(nsel, edge{nsel0, start}, edge{nselNext, next})

	e.MoveToEnd(done)
	ways = []edge{{nsel0, start}, {nselNext, next}}
	stops := []edge{{count, start}, {count, next}}
	if agg {
		ways, stops = append(ways, edge{k.nsel, k.redo}), append(stops, edge{i.Value, k.redo})
	}
	n, stop := e.phi(ways...), e.Trunc(e.phi(stops...), e.i32, "")
	e.Store(e.Trunc(n, e.i32, ""), header(stateNSel)).SetAlign(4)
	e.Store(stop, header(stateStop)).SetAlign(4)
	e.Ret(stop)

	e.MoveToEnd(k.once)
	e.Br(start)
}

// groupStates are the states that the current row advances, unless a lookup says others.
func (k *kernel) groupStates() pointer {
	states := k.at(k.st, k.c(int64(k.layout.Aggs)))
	if k.p.Kind != jit.KernelAggBatch {
		return states
	}
	at := k.add(k.Shl(k.index, k.c(3), ""), k.c(int64(len(k.p.Columns))*blockColumnSize+blockColumnVal))
	group := k.aligned(k.i64, k.at(k.inner, at), 8)
	return k.at(states, k.Mul(group, k.c(aggStateSize*int64(len(k.p.Aggs))), ""))
}

// innerVar loads a column of the row in the block, which is NULL as 0.
func (x *exprState) innerVar(n int, class jit.Class) regValue {
	// field loads entry index of an array with entries of 1<<shift bytes.
	field := func(t llvm.IntType, array int64, shift int) value {
		off := x.index
		if shift > 0 {
			off = x.Shl(off, x.c(int64(shift)), "")
		}
		return x.aligned(t, x.at(x.inner, x.add(off, x.c(int64(n)*blockColumnSize+array))), 1<<shift)
	}
	state := field(x.i8, blockColumnState, 0)
	is := func(s uint64) value { return x.cmp(llvm.IntEQ, state, x.ctx.ConstInt(x.i8, s).Value) }
	x.unless(is(jit.CellRedo), x.redo)
	v := regValue{null: is(jit.CellNull)}
	if class == jit.ClassNone {
		return v
	}
	val := field(x.i64, blockColumnVal, 3)
	switch class {
	case jit.ClassBool:
		v.val = x.cmp(llvm.IntNE, val, x.c(0))
	case jit.ClassDec:
		v.val, v.aux = val, field(x.i32, blockColumnAux, 2)
	case jit.ClassStr:
		v.ptr, v.aux = x.at(x.page, val), x.extend(field(x.i32, blockColumnAux, 2))
	default:
		v.val = val
	}
	return v
}
