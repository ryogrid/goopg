package llvmjit

import (
	"time"

	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

// bitmapKind says what is known of the null bitmap of the tuples that a piece of code is
// for.
type bitmapKind int

const (
	noBitmap bitmapKind = iota
	hasBitmap
	anyBitmap // with jit_tuple_deforming off: nothing is known, nor of the offsets
)

// deform is the state of slot_deform_heap_tuple at one point of the generated code. All
// offsets are i64, and count from the start of the tuple's data.
type deform struct {
	k      *kernel
	bitmap bitmapKind
	read   []bool // the columns whose value is needed

	fetched int
	cols    []deformedColumn
	bytes   []value // of the null bitmap, i8
	base    pointer // the start of the data
	size    value   // and their size

	// The offset of the next column, a constant if known >= 0, and otherwise off, of which
	// off%mod == rem is known. The first is attguaranteedalign, the second known_alignment.
	off      value
	known    int
	mod, rem int
	// unchecked: off may be behind the end of the data.
	unchecked bool
}

// deformedColumn is where a column is, if it is not NULL.
type deformedColumn struct {
	null value // i1
	off  value // the bytes; those of a varlena without its length word
	// The number of bytes of a varlena, negative if it is compressed or out of line.
	len value
}

func (k *kernel) newDeform(bitmap bitmapKind) *deform {
	d := &deform{k: k, bitmap: bitmap, read: make([]bool, len(k.p.Columns)), known: 0, mod: 8}
	if bitmap == anyBitmap {
		d.known, d.off, d.mod = -1, k.c(0), 1
	}
	for i := range k.p.Steps {
		if s := &k.p.Steps[i]; s.Op == jit.EEOP_SCAN_VAR && k.p.Regs[s.Out] != jit.ClassNone {
			d.read[s.Num] = true
		}
	}
	return d
}

// fetch is slot_compile_deform for the columns before n that have not been located yet. It
// checks that they are in the bounds of the tuple, whether they are read or not; column
// loads the values. The program makes sure that this is on every way to what follows.
//
// PostgreSQL leaves out tests for columns that are NOT NULL. A kernel does not trust the
// tuple so far, and the code for tuples without a bitmap has no such tests.
func (d *deform) fetch(n int) {
	start := time.Now()
	defer func() { d.k.instr.Deform += time.Since(start) }()
	k := d.k
	bad := k.cmp(llvm.IntULT, k.natts, k.c(int64(n)))
	if d.fetched == 0 {
		bad = k.or(bad, k.or(k.cmp(llvm.IntUGT, k.data, k.end), k.cmp(llvm.IntUGT, k.end, k.c(jit.PageSize))))
		if d.bitmap != noBitmap {
			length := k.LShr(k.add(k.natts, k.c(7)), k.c(3), "")
			behind := k.cmp(llvm.IntUGT, k.add(k.bitmap, length), k.data)
			if d.bitmap == anyBitmap {
				behind = k.and(behind, k.cmp(llvm.IntNE, k.bitmap, k.c(0)))
			}
			bad = k.or(bad, behind)
		}
	}
	k.unless(bad, k.redo)
	if d.fetched == 0 {
		d.base = k.at(k.page, k.data)
		d.size = k.sub(k.end, k.data)
	}
	d.loadBitmap(n)
	for ; d.fetched < n; d.fetched++ {
		c := &k.p.Columns[d.fetched]
		null := k.no
		if d.bitmap != noBitmap {
			bit := k.And(d.bytes[d.fetched/8], k.ctx.ConstInt(k.i8, 1<<(d.fetched%8)), "")
			null = k.cmp(llvm.IntEQ, bit, k.ctx.ConstInt(k.i8, 0).Value)
		}
		if c.Len > 0 {
			d.fixedWidth(c, null)
		} else {
			d.varlena(c, null, d.read[d.fetched])
		}
	}
	d.check()
}

// loadBitmap loads the bytes of the null bitmap for the columns before n.
func (d *deform) loadBitmap(n int) {
	k := d.k
	have := len(d.bytes)
	want := (n + 7) / 8
	if d.bitmap == noBitmap || want <= have {
		return
	}
	load := func(i int) value { return k.tuple(k.i8, k.at(k.page, k.add(k.bitmap, k.c(int64(i))))) }
	if d.bitmap == hasBitmap {
		for i := have; i < want; i++ {
			d.bytes = append(d.bytes, load(i))
		}
		return
	}
	from, do, after := k.here(), k.block(""), k.block("")
	k.CondBr(k.cmp(llvm.IntEQ, k.bitmap, k.c(0)), after, do)
	k.MoveToEnd(do)
	for i := have; i < want; i++ {
		d.bytes = append(d.bytes, load(i))
	}
	k.Br(after)
	k.MoveToEnd(after)
	for i := have; i < want; i++ {
		d.bytes[i] = k.phi(edge{k.ctx.ConstInt(k.i8, 0xFF).Value, from}, edge{d.bytes[i], do})
	}
}

// offset is the offset of the next column as a value.
func (d *deform) offset() value {
	if d.known >= 0 {
		return d.k.c(int64(d.known))
	}
	return d.off
}

// align moves the offset to a multiple of a (att_align_nominal).
func (d *deform) align(a int) {
	k := d.k
	switch {
	case d.known >= 0:
		d.known = (d.known + a - 1) &^ (a - 1)
	case d.mod < a:
		d.off = k.And(k.add(d.off, k.c(int64(a-1))), k.c(int64(-a)), "")
		d.mod, d.rem = a, 0
	case d.rem%a != 0:
		d.skip(a - d.rem%a)
	}
}

// skip adds n to the offset.
func (d *deform) skip(n int) {
	if d.known >= 0 {
		d.known += n
		return
	}
	d.off = d.k.add(d.off, d.k.c(int64(n)))
	d.rem = (d.rem + n) % d.mod
}

// fixedWidth passes over a column of c.Len bytes. Offsets only grow, so that one check
// behind several such columns is enough.
func (d *deform) fixedWidth(c *jit.Column, null value) {
	k := d.k
	before := *d
	d.align(int(c.Align))
	d.cols = append(d.cols, deformedColumn{null: null, off: d.offset()})
	d.skip(int(c.Len))
	d.unchecked = true
	if !k.isNo(null) {
		after := *d
		d.known = -1
		d.off = k.sel(null, before.offset(), after.offset())
		d.mod, d.rem = commonAlignment(&before, &after)
	}
}

// commonAlignment is what is known of an offset that is that of a or of b.
func commonAlignment(a, b *deform) (mod, rem int) {
	modRem := func(d *deform) (int, int) {
		if d.known >= 0 {
			return 8, d.known % 8
		}
		return d.mod, d.rem
	}
	modA, remA := modRem(a)
	modB, remB := modRem(b)
	mod = min(modA, modB)
	for remA%mod != remB%mod {
		mod /= 2
	}
	return mod, remA % mod
}

// check makes sure that all columns so far end before the data do.
func (d *deform) check() {
	if d.unchecked {
		d.k.unless(d.k.cmp(llvm.IntUGT, d.offset(), d.size), d.k.redo)
		d.unchecked = false
	}
}

// varlena passes over a varlena.
func (d *deform) varlena(c *jit.Column, null value, read bool) {
	k := d.k
	before := *d
	from, do, after := k.here(), ir.Block{}, ir.Block{}
	if !k.isNo(null) {
		do, after = k.block(""), k.block("")
		k.CondBr(null, after, do)
		k.MoveToEnd(do)
	}

	off := d.offset()
	k.unless(k.cmp(llvm.IntUGE, off, d.size), k.redo)
	// A 1-byte header has the lowest bit set, and is not aligned. The byte 1 alone starts
	// a TOAST pointer.
	short, other, both := k.block("short"), k.block("varsize"), k.block("")
	b0 := k.tuple(k.i8, k.at(d.base, off))
	i8 := func(v uint64) value { return k.ctx.ConstInt(k.i8, v).Value }
	k.CondBr(k.and(k.Trunc(b0, k.i1, ""), k.cmp(llvm.IntNE, b0, i8(1))), short, other)
	k.MoveToEnd(short)
	length := k.extend(k.LShr(b0, i8(1), ""))
	next1, data1, len1 := k.add(off, length), k.add(off, k.c(1)), k.sub(length, k.c(1))
	k.Br(both)
	k.MoveToEnd(other)
	next2, data2, len2 := k.call3(k.varsizeAny(), d.base, off, d.size, k.c(int64(c.Align)))
	k.Br(both)
	k.MoveToEnd(both)
	next := k.phi(edge{next1, short}, edge{next2, other})
	col := deformedColumn{null: null}
	if read {
		col.off = k.phi(edge{data1, short}, edge{data2, other})
		col.len = k.phi(edge{len1, short}, edge{len2, other})
	}
	k.unless(k.cmp(llvm.IntUGT, next, d.size), k.redo)
	d.known, d.off, d.mod, d.rem = -1, next, 1, 0
	d.unchecked = false

	if !k.isNo(null) {
		end := k.here()
		k.Br(after)
		k.MoveToEnd(after)
		d.off = k.phi(edge{before.offset(), from}, edge{next, end})
		d.unchecked = before.unchecked
		if read {
			col.off = k.phi(edge{k.c(0), from}, edge{col.off, end})
			col.len = k.phi(edge{k.c(0), from}, edge{col.len, end})
		}
	}
	d.cols = append(d.cols, col)
}

// varsizeAny is the function
//
//	{next, data, length} varsize_any(base, off, size, align)
//
// for a varlena that may have padding before it: att_align_pointer and VARSIZE_ANY. off is
// less than size. next is the offset behind it, or negative if the varlena is damaged.
// data and length are those of the bytes behind the length word, and length is negative if
// they are compressed or out of line.
func (e *emitter) varsizeAny() ir.Function {
	t := e.ctx.Struct([]llvm.AnyType{e.i64, e.i64, e.i64}, false)
	return e.helper("varsize_any", t, []llvm.AnyType{e.ptr, e.i64, e.i64, e.i64}, func(e *emitter) {
		const pointerSize, onDisk = 18, 18 // VARSIZE_EXTERNAL, VARTAG_ONDISK
		i8 := func(v uint64) value { return e.ctx.ConstInt(e.i8, v).Value }
		base, off0, size, align := e.fn.ParamAs[llvm.PtrT](0), e.fn.ParamAs[llvm.IntT](1), e.fn.ParamAs[llvm.IntT](2), e.fn.ParamAs[llvm.IntT](3)
		damaged := e.block("damaged")

		padded := e.cmp(llvm.IntEQ, e.tuple(e.i8, e.at(base, off0)), i8(0))
		up := e.And(e.add(off0, e.sub(align, e.c(1))), e.sub(e.c(0), align), "")
		off := e.sel(padded, up, off0)
		e.unless(e.cmp(llvm.IntUGE, off, size), damaged)
		rest := e.sub(size, off)
		p := e.at(base, off)
		b0 := e.tuple(e.i8, p)
		pointer, inline, short, long := e.block("pointer"), e.block("inline"), e.block("short"), e.block("long")
		e.CondBr(e.cmp(llvm.IntEQ, b0, i8(1)), pointer, inline)

		e.MoveToEnd(pointer)
		e.unless(e.cmp(llvm.IntULT, rest, e.c(pointerSize)), damaged)
		e.unless(e.cmp(llvm.IntNE, e.tuple(e.i8, e.at(p, e.c(1))), i8(onDisk)), damaged)
		// The external size is never more than va_rawsize without its length word.
		raw := e.sub(e.SExt(e.tuple(e.i32, e.at(p, e.c(2))), e.i64, ""), e.c(4))
		ext := e.extend(e.And(e.tuple(e.i32, e.at(p, e.c(6))), e.c32(1<<30-1), ""))
		e.unless(e.cmp(llvm.IntSGT, ext, raw), damaged)
		e.ret3(t, e.add(off, e.c(pointerSize)), e.c(0), e.c(-1))

		e.MoveToEnd(inline)
		e.CondBr(e.Trunc(b0, e.i1, ""), short, long)

		e.MoveToEnd(short)
		n := e.extend(e.LShr(b0, i8(1), ""))
		e.unless(e.cmp(llvm.IntUGT, n, rest), damaged)
		e.ret3(t, e.add(off, n), e.add(off, e.c(1)), e.sub(n, e.c(1)))

		e.MoveToEnd(long)
		e.unless(e.cmp(llvm.IntULT, rest, e.c(4)), damaged)
		word := e.tuple(e.i32, p)
		n = e.extend(e.LShr(word, e.c32(2), ""))
		e.unless(e.Or(e.cmp(llvm.IntULT, n, e.c(4)), e.cmp(llvm.IntUGT, n, rest), ""), damaged)
		plain := e.cmp(llvm.IntEQ, e.And(word, e.c32(3), ""), e.c32(0))
		e.ret3(t, e.add(off, n), e.add(off, e.c(4)), e.sel(plain, e.sub(n, e.c(4)), e.c(-1)))

		e.MoveToEnd(damaged)
		e.ret3(t, e.c(-1), e.c(0), e.c(-1))
	})
}

// column is the value of a column that has been fetched. output says that it is only
// needed if the row passes.
func (x *exprState) column(n int, class jit.Class, output bool) regValue {
	d := x.deform
	c := &d.cols[n]
	if class == jit.ClassNone {
		return regValue{null: c.null}
	}
	// For an output column at the end, when compileTwice can have changed the offset.
	load := func(t llvm.IntType) value { return x.tuple(t, x.at(d.base, d.cols[n].off)) }
	var plain func() value // the value, if it needs no test
	switch x.p.Columns[n].Kind {
	case jit.ColumnBool:
		plain = func() value { return x.cmp(llvm.IntNE, load(x.i8), x.ctx.ConstInt(x.i8, 0).Value) }
	case jit.ColumnInt2:
		plain = func() value { return x.SExt(load(x.i16), x.i64, "") }
	case jit.ColumnInt4:
		plain = func() value { return x.SExt(load(x.i32), x.i64, "") }
	case jit.ColumnOid:
		plain = func() value { return x.extend(load(x.i32)) }
	case jit.ColumnInt8, jit.ColumnTimestamp:
		plain = func() value { return load(x.i64) }
	}
	if plain != nil && output {
		return regValue{null: c.null, later: plain}
	}
	return x.strict(c.null, class, func() regValue {
		v := regValue{null: x.no}
		switch x.p.Columns[n].Kind {
		case jit.ColumnDate:
			// Those that fit a timestamp: DATETIME_MIN_JULIAN and TIMESTAMP_END_JULIAN, as
			// days since 2000-01-01.
			const usecsPerDay, minDateDay, endDateDay = 86400 * 1000000, -2451545, 106751983
			days := x.SExt(load(x.i32), x.i64, "")
			x.unless(x.cmp(llvm.IntUGE, x.sub(days, x.c(minDateDay)), x.c(endDateDay-minDateDay)), x.redo)
			v.val = x.Mul(days, x.c(usecsPerDay), "")
		case jit.ColumnNumeric:
			x.unless(x.cmp(llvm.IntSLT, c.len, x.c(0)), x.redo)
			var ok value
			v.val, v.aux, ok = x.call3(x.decodeNumeric(), x.at(d.base, c.off), c.len)
			x.unless(x.not(ok), x.redo)
		case jit.ColumnText:
			x.unless(x.cmp(llvm.IntSLT, c.len, x.c(0)), x.redo)
			v.ptr, v.aux = x.at(d.base, c.off), c.len
		case jit.ColumnName:
			v.ptr = x.at(d.base, c.off)
			v.aux = x.call(x.nameLength(), v.ptr)
		case jit.ColumnChar:
			// The byte 0 is the empty string. What is not ASCII is shown as an octal number.
			v.ptr = x.at(d.base, c.off)
			b := x.tuple(x.i8, v.ptr)
			x.unless(x.cmp(llvm.IntSLT, b, x.ctx.ConstInt(x.i8, 0).Value), x.redo)
			v.aux = x.extend(x.cmp(llvm.IntNE, b, x.ctx.ConstInt(x.i8, 0).Value))
		default:
			v.val = plain()
		}
		return v
	})
}
