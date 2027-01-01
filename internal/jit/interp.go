package jit

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"math/bits"
	"os"
	"unsafe"
)

// Interpreter is a provider that compiles nothing: it runs the steps of a KernelProgram in
// Go, as ExecInterpExpr does. It defines what a program means. Generated code is tested
// against it byte by byte, and with it the executor's side is tested without generated
// code. It is not fast.
type Interpreter struct{}

// providerEnv selects the provider of a test server; the only value is "interp".
const providerEnv = "GOOPG_JIT_PROVIDER"

func init() {
	if os.Getenv(providerEnv) == "interp" {
		registered.Store(newProvider(Interpreter{}, maxCacheSize))
	}
}

// Init implements Provider.
func (Interpreter) Init() error { return nil }

// Supports implements Provider.
func (Interpreter) Supports(p Program, _ Flags) bool {
	_, ok := p.(*KernelProgram)
	return ok
}

// Compile implements Provider.
func (Interpreter) Compile(p Program, _ Flags, _ *Instrumentation) (Code, error) {
	k, ok := p.(*KernelProgram)
	if !ok {
		return nil, fmt.Errorf("jit: a program of type %T", p)
	}
	return &interpreted{p: k, layout: k.Layout()}, nil
}

type interpreted struct {
	p      *KernelProgram
	layout Layout
}

// Size implements Code. The code is that of the server.
func (*interpreted) Size() int { return 0 }

func (c *interpreted) Free() {}

type goMemory []uint64

func (c *interpreted) Alloc(size int) Memory { return make(goMemory, (size+7)/8) }

func (m goMemory) Bytes() []byte { return unsafe.Slice((*byte)(unsafe.Pointer(&m[0])), 8*len(m)) }
func (m goMemory) Free()         {}

// verdict is what a program says about a row.
type verdict int

const (
	reject verdict = iota
	pass
	redo
)

func (c *interpreted) Call(page []byte, rows unsafe.Pointer, block []byte) int32 {
	st := (*StateHeader)(unsafe.Pointer(&block[0]))
	le := binary.LittleEndian
	r := &rowRun{p: c.p, layout: &c.layout, page: page, block: block,
		regs: make([]regValue, len(c.p.Regs)), offs: make([]int, len(c.p.Columns))}
	batch := c.p.Kind == KernelAggBatch
	switch n := len(c.p.Columns); {
	case batch:
		r.inner = unsafe.Slice((*BlockColumn)(rows), n+1)
	case c.p.Kind == KernelJoin:
		r.inner = unsafe.Slice((*BlockColumn)(rows), n)
	}
	stop := st.Count
rows:
	for i := st.First; i < st.Count; i++ {
		if r.at = int(i); !c.p.Kind.OverBlock() {
			r.row = (*Row)(unsafe.Add(rows, r.at*rowSize))
		}
		skip := c.p.RedoBitmaps() && r.row.Bitmap != 0
		if c.p.Kind.Aggregates() {
			if skip {
				stop = i
				break rows
			}
			group := 0
			if batch {
				group = int(r.inner[len(c.p.Columns)].Val[i])
			}
			r.useGroup(group)
			switch r.eval() {
			case redo:
				stop = i
				break rows
			case pass:
				copy(r.states(r.group), r.aggs)
				st.NSel++
			}
			continue
		}
		sel := block[c.layout.Sel+2*int(st.NSel):]
		verdict := redo
		if !skip {
			verdict = r.eval()
		}
		switch verdict {
		case redo:
			le.PutUint16(sel, uint16(i)|SelRedo)
			st.NSel++
		case pass:
			le.PutUint16(sel, uint16(i))
			for k, l := range c.layout.Results {
				v := &r.regs[c.p.Results[k]]
				block[l.Null+int(st.NSel)] = b2i(v.null)
				if v.null {
					continue
				}
				le.PutUint64(block[l.Val+8*int(st.NSel):], uint64(v.val))
				if class := c.p.Regs[c.p.Results[k]]; class == ClassDec || class == ClassStr {
					le.PutUint32(block[l.Aux+4*int(st.NSel):], uint32(v.aux))
				}
			}
			st.NSel++
		}
	}
	st.Stop = stop
	return stop
}

func b2i(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// regValue is the content of a register.
type regValue struct {
	null bool
	val  int64  // bool, int, time, mantissa; the offset of a string in the page
	aux  int32  // scale, or length of a string
	str  []byte // the string, in the page or in the block
}

// rowRun is the state of the program for one row.
type rowRun struct {
	p      *KernelProgram
	layout *Layout
	page   []byte // or the strings of a RowBlock
	block  []byte
	regs   []regValue
	group  int
	aggs   []AggState // of the group, as they are if the row passes

	at    int
	inner []BlockColumn // of a RowBlock

	row     *Row
	fetched int   // the columns that have been located
	off     int   // where the next one starts, from the start of the data
	offs    []int // where in the page the value of a column is, -1 for NULL
}

func (r *rowRun) useGroup(group int) {
	r.group, r.aggs = group, append(r.aggs[:0], r.states(group)...)
}

func (r *rowRun) eval() verdict {
	r.fetched, r.off = 0, 0
	for i := 0; ; i++ {
		s := &r.p.Steps[i]
		switch s.Op {
		case EEOP_DONE_RETURN:
			return pass

		case EEOP_SCAN_FETCHSOME:
			if !r.fetch(s.Num) {
				return redo
			}

		case EEOP_SCAN_VAR:
			v, ok := r.column(s.Num, r.p.Regs[s.Out])
			if !ok {
				return redo
			}
			r.regs[s.Out] = v

		case EEOP_INNER_VAR:
			v, ok := r.innerVar(s.Num)
			if !ok {
				return redo
			}
			r.regs[s.Out] = v

		case EEOP_CONST, EEOP_PARAM_EXEC, EEOP_PARAM_EXTERN, EEOP_OUTER_VAR:
			r.regs[s.Out] = r.constant(s.Num)

		case EEOP_ASSIGN_TMP:
			r.regs[s.Out] = r.regs[s.Args[0]]

		case EEOP_FUNCEXPR_STRICT_1:
			v, ok := regValue{null: true}, true
			if a := r.regs[s.Args[0]]; !a.null {
				v, ok = callFn1(s, r.p.Regs[s.Args[0]], a)
			}
			if !ok {
				return redo
			}
			r.regs[s.Out] = v

		case EEOP_FUNCEXPR_STRICT_2:
			v, ok := regValue{null: true}, true
			if a, b := r.regs[s.Args[0]], r.regs[s.Args[1]]; !a.null && !b.null {
				v, ok = callFn2(s, r.p.Regs[s.Args[0]], a, b)
			}
			if !ok {
				return redo
			}
			r.regs[s.Out] = v

		// AND is false if an argument is, or else NULL if one is, and stops at the first
		// that is false; OR likewise with true.
		case EEOP_BOOL_AND_STEP_FIRST, EEOP_BOOL_AND_STEP, EEOP_BOOL_AND_STEP_LAST,
			EEOP_BOOL_OR_STEP_FIRST, EEOP_BOOL_OR_STEP, EEOP_BOOL_OR_STEP_LAST:
			decides := int64(0)
			if s.Op >= EEOP_BOOL_OR_STEP_FIRST {
				decides = 1
			}
			arg, anynull := r.regs[s.Args[0]], &r.regs[s.Args[1]]
			if s.Op == EEOP_BOOL_AND_STEP_FIRST || s.Op == EEOP_BOOL_OR_STEP_FIRST {
				*anynull = regValue{}
			}
			last := s.Op == EEOP_BOOL_AND_STEP_LAST || s.Op == EEOP_BOOL_OR_STEP_LAST
			switch {
			case !arg.null && arg.val == decides:
				r.regs[s.Out] = regValue{val: decides}
				if !last {
					i = s.Jump - 1
				}
			case last:
				r.regs[s.Out] = regValue{null: arg.null || anynull.val != 0, val: 1 - decides}
			case arg.null:
				anynull.val = 1
			}

		case EEOP_BOOL_NOT_STEP:
			a := r.regs[s.Args[0]]
			r.regs[s.Out] = regValue{null: a.null, val: 1 - a.val}

		case EEOP_QUAL:
			if a := r.regs[s.Args[0]]; a.null || a.val == 0 {
				return reject
			}

		case EEOP_JUMP:
			i = s.Jump - 1
		case EEOP_JUMP_IF_NULL:
			if r.regs[s.Args[0]].null {
				i = s.Jump - 1
			}
		case EEOP_JUMP_IF_NOT_NULL:
			if !r.regs[s.Args[0]].null {
				i = s.Jump - 1
			}
		case EEOP_JUMP_IF_NOT_TRUE:
			if a := r.regs[s.Args[0]]; a.null || a.val == 0 {
				i = s.Jump - 1
			}

		case EEOP_NULLTEST_ISNULL:
			r.regs[s.Out] = boolean(r.regs[s.Args[0]].null)
		case EEOP_NULLTEST_ISNOTNULL:
			r.regs[s.Out] = boolean(!r.regs[s.Args[0]].null)
		case EEOP_BOOLTEST_IS_TRUE:
			a := r.regs[s.Args[0]]
			r.regs[s.Out] = boolean(!a.null && a.val != 0)
		case EEOP_BOOLTEST_IS_NOT_TRUE:
			a := r.regs[s.Args[0]]
			r.regs[s.Out] = boolean(a.null || a.val == 0)
		case EEOP_BOOLTEST_IS_FALSE:
			a := r.regs[s.Args[0]]
			r.regs[s.Out] = boolean(!a.null && a.val == 0)
		case EEOP_BOOLTEST_IS_NOT_FALSE:
			a := r.regs[s.Args[0]]
			r.regs[s.Out] = boolean(a.null || a.val != 0)

		case EEOP_SCALARARRAYOP:
			v, ok := regValue{null: true}, true
			if a := r.regs[s.Args[0]]; !a.null {
				v, ok = r.scalarArrayOp(s, a)
			}
			if !ok {
				return redo
			}
			r.regs[s.Out] = v

		case EEOP_GROUP_LOOKUP:
			if !r.lookup() {
				return redo
			}
			r.useGroup(r.group)

		case EEOP_AGG_PLAIN_TRANS:
			if agg, st := r.p.Aggs[s.Num], &r.aggs[s.Num]; agg.Fn == AggCountStar {
				st.Count++
			} else if !st.advance(agg, r.regs[s.Args[0]]) {
				return redo
			}

		default:
			panic(fmt.Sprintf("jit: step %d has the operation %d", i, s.Op))
		}
	}
}

// advance is the transition for the argument a. It is false if the new state does not fit.
func (st *AggState) advance(agg Agg, a regValue) (ok bool) {
	switch {
	case a.null || agg.Fn == AggCount && a.val == 0:
		return true
	case agg.Fn == AggCount:
		st.Count++
		return true
	case st.Count == 0:
		st.Val, st.Scale = a.val, a.aux
		st.Count++
		return true
	}
	old, v := regValue{val: st.Val, aux: st.Scale}, a
	if agg.Class == ClassDec && !align(&old, &v) {
		return false
	}
	switch agg.Fn {
	case AggSum:
		if st.Val, ok = addInt64(old.val, v.val); !ok {
			return false
		}
		st.Scale = v.aux
	case AggMin:
		if v.val <= old.val {
			st.Val, st.Scale = a.val, a.aux
		}
	case AggMax:
		if v.val >= old.val {
			st.Val, st.Scale = a.val, a.aux
		}
	}
	st.Count++
	return true
}

func boolean(b bool) regValue { return regValue{val: int64(b2i(b))} }

// fetch is slot_deform_heap_tuple: it finds where the columns before n are. It is false for
// a tuple with fewer attributes, and for one that does not fit into its bounds.
func (r *rowRun) fetch(n int) bool {
	data, end, natts := int(r.row.Data), int(r.row.End), int(r.row.Natts)
	if data > end || end > len(r.page) || natts < n {
		return false
	}
	bitmap := int(r.row.Bitmap)
	if bitmap != 0 && bitmap+(natts+7)/8 > data {
		return false
	}
	tuple := r.page[data:end]
	off := r.off
	for i := r.fetched; i < n; i++ {
		if bitmap != 0 && r.page[bitmap+i/8]>>(i%8)&1 == 0 {
			r.offs[i] = -1
			continue
		}
		c := r.p.Columns[i]
		size := int(c.Len)
		if size > 0 {
			off = attAlign(off, c.Align)
			if size > len(tuple)-off {
				return false
			}
		} else {
			// att_align_pointer: a byte other than 0 is the start of an aligned length
			// word, or a short one.
			if off >= len(tuple) {
				return false
			}
			if tuple[off] == 0 {
				off = attAlign(off, c.Align)
			}
			var ok bool
			if size, ok = varsizeAny(tuple[min(off, len(tuple)):]); !ok {
				return false
			}
		}
		r.offs[i] = data + off
		off += size
	}
	r.fetched, r.off = n, off
	return true
}

func attAlign(off int, align uint8) int { return (off + int(align) - 1) &^ (int(align) - 1) }

// varsizeAny is VARSIZE_ANY for the varlena at the start of b, not ok if it is damaged or
// longer than b.
func varsizeAny(b []byte) (size int, ok bool) {
	const pointerSize, onDisk = 18, 18 // VARSIZE_EXTERNAL, VARTAG_ONDISK
	le := binary.LittleEndian
	switch {
	case len(b) == 0:
		return 0, false
	case b[0] == 1:
		if len(b) < pointerSize || b[1] != onDisk {
			return 0, false
		}
		// The external size is never more than va_rawsize without its length word.
		raw, ext := int32(le.Uint32(b[2:])), int(le.Uint32(b[6:])&(1<<30-1))
		return pointerSize, raw >= 4 && ext <= int(raw)-4
	case b[0]&1 != 0:
		size = int(b[0] >> 1)
		return size, size <= len(b)
	case len(b) < 4:
		return 0, false
	}
	size = int(le.Uint32(b) >> 2)
	return size, size >= 4 && size <= len(b)
}

// column is the value of a column that has been located. It is not ok for the values that
// a program does not handle: those that are compressed or out of line, a date or numeric
// out of the range below, a "char" that is not ASCII.
func (r *rowRun) column(n int, class Class) (v regValue, ok bool) {
	at := r.offs[n]
	if at < 0 {
		return regValue{null: true}, true
	}
	if class == ClassNone {
		return regValue{}, true
	}
	b := r.page[at:]
	le := binary.LittleEndian
	switch r.p.Columns[n].Kind {
	case ColumnBool:
		return boolean(b[0] != 0), true
	case ColumnInt2:
		return regValue{val: int64(int16(le.Uint16(b)))}, true
	case ColumnInt4:
		return regValue{val: int64(int32(le.Uint32(b)))}, true
	case ColumnOid:
		return regValue{val: int64(le.Uint32(b))}, true
	case ColumnInt8, ColumnTimestamp:
		return regValue{val: int64(le.Uint64(b))}, true
	case ColumnDate:
		// The days from 4714-11-24 BC on that fit a timestamp.
		days := int64(int32(le.Uint32(b)))
		return regValue{val: days * usecsPerDay}, days >= minDateDay && days < endDateDay
	case ColumnNumeric:
		_, payload, ok := varlenaInline(b)
		if !ok {
			return v, false
		}
		v.val, v.aux, ok = decodeNumeric(payload)
		return v, ok
	case ColumnText:
		skip, payload, ok := varlenaInline(b)
		return pageString(at+skip, payload), ok
	case ColumnName:
		name, _, _ := bytes.Cut(b[:64], []byte{0})
		return pageString(at, name), true
	case ColumnChar:
		if b[0] == 0 {
			return pageString(at, nil), true
		}
		return pageString(at, b[:1]), b[0] < 0x80
	}
	panic("jit: a column without a value")
}

func (r *rowRun) innerVar(n int) (v regValue, ok bool) {
	c := &r.inner[n]
	switch c.State[r.at] {
	case CellNull:
		return regValue{null: true}, true
	case CellRedo:
		return v, false
	}
	v = regValue{val: c.Val[r.at], aux: c.Aux[r.at]}
	if r.p.Columns[n].Kind.Class() == ClassStr {
		v.str = r.page[v.val:][:v.aux]
	}
	return v, true
}

// The range of dates in microseconds: DATETIME_MIN_JULIAN and TIMESTAMP_END_JULIAN, as
// days since 2000-01-01.
const (
	usecsPerDay = 86400 * 1000000
	minDateDay  = -2451545
	endDateDay  = 106751983
)

func pageString(at int, s []byte) regValue {
	return regValue{val: int64(at), aux: int32(len(s)), str: s}
}

// varlenaInline is VARDATA_ANY of a varlena that fetch has measured: the size of its length
// word and the bytes. It is not ok if they are compressed or out of line.
func varlenaInline(b []byte) (skip int, payload []byte, ok bool) {
	switch {
	case b[0] == 1:
		return 0, nil, false
	case b[0]&1 != 0:
		return 1, b[1 : b[0]>>1], true
	case b[0]&3 != 0:
		return 0, nil, false
	}
	return 4, b[4 : binary.LittleEndian.Uint32(b)>>2], true
}

// decodeNumeric reads a NumericData (numeric.c) as a mantissa and a scale. It is not ok for
//   - NaN and the infinities;
//   - more than MaxNumericDigits digits of base 10000, or a mantissa above MaxInt64;
//   - digits below the scale, which PostgreSQL does not store;
//   - a scale above 255 in the long form. That is also what the decimal text of old goopg
//     directories looks like.
func decodeNumeric(b []byte) (mantissa int64, scale int32, ok bool) {
	if len(b) < 2 || len(b)%2 != 0 {
		return 0, 0, false
	}
	le := binary.LittleEndian
	header := le.Uint16(b)
	var weight int
	var negative bool
	digits := b[2:]
	switch header >> 14 {
	case 0, 1: // NUMERIC_POS, NUMERIC_NEG
		if len(b) < 4 {
			return 0, 0, false
		}
		negative = header>>14 == 1
		scale = int32(header & 0x3FFF)
		weight = int(int16(le.Uint16(b[2:])))
		digits = b[4:]
		if scale > 255 {
			return 0, 0, false
		}
	case 2: // NUMERIC_SHORT
		negative = header&0x2000 != 0
		scale = int32(header >> 7 & 0x3F)
		weight = int(int8(header<<1)) >> 1 // 7 bits with the sign
	default:
		return 0, 0, false
	}
	n := len(digits) / 2
	if n > MaxNumericDigits {
		return 0, 0, false
	}
	sum := int64(0)
	for i := range n {
		d := int64(le.Uint16(digits[2*i:]))
		// The digit counts d * 10^e in units of the mantissa.
		e := 4*(weight-i) + int(scale)
		if d >= 10000 || e > 18 {
			return 0, 0, false
		}
		if e < 0 {
			p := int64(10000)
			if e > -4 {
				p = pow10[-e]
			}
			if d%p != 0 {
				return 0, 0, false
			}
			d, e = d/p, 0
		}
		d, ok = scaleUp(d, int32(e))
		if !ok {
			return 0, 0, false
		}
		if sum, ok = addInt64(sum, d); !ok {
			return 0, 0, false
		}
	}
	if negative {
		sum = -sum
	}
	return sum, scale, true
}

var pow10 = [19]int64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18}

// scaleUp is m * 10^by, for by from 0 to 18.
func scaleUp(m int64, by int32) (int64, bool) {
	if by < 0 || by > 18 {
		return 0, false
	}
	return mulInt64(m, pow10[by])
}

func addInt64(a, b int64) (int64, bool) {
	sum := a + b
	return sum, (sum > a) == (b > 0)
}

func subInt64(a, b int64) (int64, bool) {
	diff := a - b
	return diff, (diff < a) == (b > 0)
}

func mulInt64(a, b int64) (int64, bool) {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	// The high word of the signed product is the sign of the low one, unless it overflows.
	if a < 0 {
		hi -= uint64(b)
	}
	if b < 0 {
		hi -= uint64(a)
	}
	return int64(lo), int64(hi) == int64(lo)>>63
}

// align brings two decimals to the larger of their scales.
func align(a, b *regValue) bool {
	small, by := a, b.aux-a.aux
	if by < 0 {
		small, by = b, -by
	}
	var ok bool
	small.val, ok = scaleUp(small.val, by)
	small.aux += by
	return ok
}

func callFn1(s *Step, class Class, a regValue) (regValue, bool) {
	switch s.Fn {
	case FnIntToDec:
		return regValue{val: a.val}, true
	case FnIntToInt:
		return a, fits(a.val, s.Width)
	case FnNeg:
		v, ok := subInt64(0, a.val)
		return regValue{val: v, aux: a.aux}, ok && (class != ClassInt || fits(v, s.Width))
	}
	panic(fmt.Sprintf("jit: function %d", s.Fn))
}

func callFn2(s *Step, class Class, a, b regValue) (v regValue, ok bool) {
	if s.Fn.IsComparison() {
		c, ok := compare(s, class, a, b)
		return boolean(holds(s.Fn, c)), ok
	}
	if class == ClassDec && s.Fn != FnMul && !align(&a, &b) {
		return regValue{}, false
	}
	switch s.Fn {
	case FnAdd:
		v.val, ok = addInt64(a.val, b.val)
	case FnSub:
		v.val, ok = subInt64(a.val, b.val)
	case FnMul:
		v.val, ok = mulInt64(a.val, b.val)
	default:
		panic(fmt.Sprintf("jit: function %d", s.Fn))
	}
	if class == ClassInt {
		return v, ok && fits(v.val, s.Width)
	}
	if v.aux = a.aux; s.Fn == FnMul {
		v.aux += b.aux
	}
	return v, ok && v.aux <= MaxNumericScale
}

// fits reports whether v is a value of an integer type of that width.
func fits(v int64, width uint8) bool {
	drop := 64 - 8*uint(width)
	return v<<drop>>drop == v
}

func holds(f Fn, c int) bool {
	switch f {
	case FnEq:
		return c == 0
	case FnNe:
		return c != 0
	case FnLt:
		return c < 0
	case FnLe:
		return c <= 0
	case FnGt:
		return c > 0
	}
	return c >= 0
}

func compare(s *Step, class Class, a, b regValue) (int, bool) {
	switch class {
	case ClassStr:
		return bytes.Compare(trim(a.str, s.Trim[0]), trim(b.str, s.Trim[1])), true
	case ClassDec:
		if !align(&a, &b) {
			return 0, false
		}
	}
	return cmp.Compare(a.val, b.val), true
}

// trim cuts s to bcTruelen if it is a bpchar.
func trim(s []byte, bpchar bool) []byte {
	for bpchar && len(s) > 0 && s[len(s)-1] == ' ' {
		s = s[:len(s)-1]
	}
	return s
}

func (r *rowRun) entry(n int) (e constEntry) {
	b := r.block[r.layout.Consts+constEntrySize*n:]
	le := binary.LittleEndian
	return constEntry{Val: int64(le.Uint64(b)), Aux: int32(le.Uint32(b[8:])), Scale: int16(le.Uint16(b[12:])), Null: b[14]}
}

func (r *rowRun) constant(n int) regValue {
	e := r.entry(n)
	if e.Null != 0 {
		return regValue{null: true}
	}
	v := regValue{val: e.Val, aux: e.Aux}
	if r.p.Consts[n].Class == ClassStr {
		v.str = r.block[e.Val:][:e.Aux]
	}
	return v
}

// scalarArrayOp is ExecEvalScalarArrayOp for = ANY, or <> ALL, with an operand that is not
// NULL.
func (r *rowRun) scalarArrayOp(s *Step, a regValue) (regValue, bool) {
	list := r.entry(s.Num)
	le := binary.LittleEndian
	found := false
	if r.p.Consts[s.Num].Class == ClassStr {
		key := trim(a.str, s.Trim[0])
		for i := range int(list.Aux) {
			e := r.block[int(list.Val)+strEntrySize*i:]
			found = found || bytes.Equal(key, r.block[le.Uint32(e):][:le.Uint32(e[4:])])
		}
	} else {
		key, possible := a.val, true
		if r.p.Consts[s.Num].Class == ClassDec {
			// The operand is brought to the scale of the list. If that loses digits, it is
			// not in the list.
			by := int32(list.Scale) - a.aux
			var ok bool
			switch {
			case by >= 0:
				key, ok = scaleUp(key, by)
			case by >= -18:
				possible, key, ok = key%pow10[-by] == 0, key/pow10[-by], true
			}
			if !ok {
				return regValue{}, false
			}
		}
		for i := range int(list.Aux) {
			found = found || possible && key == int64(le.Uint64(r.block[int(list.Val)+8*i:]))
		}
	}
	if !found && list.Null != 0 {
		return regValue{null: true}, true
	}
	return boolean(found != s.Negate), true
}
