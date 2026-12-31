package jit

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"unsafe"
)

// The arguments of a kernel (03 §4). The machine code of a provider has the entry point
//
//	int32_t kernel(const uint8_t *input, const uint8_t *rows, struct KernelState *st)
//
// where input is the page, rows an array of Row, and st the state block (join.go says what
// they are for a join). It judges the
// rows first to count-1 and returns the index of the row behind the last one that it has
// done: count, except that KernelAgg stops at a redo row.

const (
	// PageSize is BLCKSZ.
	PageSize = 8192
	// MaxRows is the capacity of a state block for a scan, MaxHeapTuplesPerPage.
	MaxRows = 291
	// SelRedo marks an entry of the selection vector whose row the executor has to judge.
	SelRedo = 1 << 15
)

// Row is a visible tuple of the page. Natts is that of the tuple, Bitmap the offset of
// the null bitmap in the page or 0, Data and End those of the values. A kernel does not
// read the other fields, nor the header of the tuple, where other sessions set hint bits.
type Row struct {
	Slot, Natts       uint16
	Bitmap, Data, End uint16
	External, Hint    bool
}

// StateHeader is the beginning of a state block.
type StateHeader struct {
	First, Count int32 // the rows to judge
	NSel         int32 // the entries of the selection vector, or of KernelAgg the rows that passed
	Stop         int32 // what the kernel returned
}

// constEntry is a constant in a state block, zero but for Null if it is NULL.
//
//	bool, int, time  Val
//	dec              Val and Aux, the scale
//	str              Val, the offset of the bytes in the block, and Aux, their number
//	list             Val, the offset of the elements, and Aux, their number;
//	                 Scale, that of all elements of a dec list; Null, there is a NULL
//
// The elements are in ascending order: int64 for int, time and dec, strEntry for str.
type constEntry struct {
	Val   int64
	Aux   int32
	Scale int16
	Null  uint8
	_     uint8
}

// AggState is the state of an aggregate in a state block (AggStatePerGroupData), all 0
// before its first value.
type AggState struct {
	Count int64 // the values that it has got
	Val   int64 // sum, minimum or maximum: integer, microseconds or mantissa
	Scale int32 // of a ClassDec: the largest of all values, or that of the minimum or maximum
	_     int32
}

// strEntry is an element of a list of strings: where in the block it is.
type strEntry struct{ Off, Len uint32 }

const (
	rowSize        = 12
	headerSize     = 16
	constEntrySize = 16
	strEntrySize   = 8
	aggStateSize   = 24
)

// The provider reads these structures by offset.
var (
	_ [rowSize]byte        = [unsafe.Sizeof(Row{})]byte{}
	_ [8]byte              = [unsafe.Offsetof(Row{}.End)]byte{}
	_ [headerSize]byte     = [unsafe.Sizeof(StateHeader{})]byte{}
	_ [constEntrySize]byte = [unsafe.Sizeof(constEntry{})]byte{}
	_ [14]byte             = [unsafe.Offsetof(constEntry{}.Null)]byte{}
	_ [strEntrySize]byte   = [unsafe.Sizeof(strEntry{})]byte{}
	_ [aggStateSize]byte   = [unsafe.Sizeof(AggState{})]byte{}
)

// Layout says where the parts of a state block are, as offsets from its start. It is the
// same for all programs with the same key. All parts begin at a multiple of 8.
type Layout struct {
	Consts  int // constEntry of each constant
	Sel     int // uint16[MaxRows], or [BlockRows] for a join: index of the row, with SelRedo
	Results []ResultLayout
	Aggs    int // AggState of each aggregate
	Data    int // the elements of lists and the bytes of strings, in no fixed order
}

// ResultLayout is where the values of an output column are. Entry k belongs to entry k of
// the selection vector. The kernel writes it only for a row that passes, Val and Aux only
// if the value is not NULL, and Aux only for dec and str.
type ResultLayout struct {
	Val  int // int64[MaxRows]; of a string its offset in the page
	Aux  int // int32[MaxRows]: scale or length
	Null int // uint8[MaxRows]
}

func align8(n int) int { return (n + 7) &^ 7 }

func (p *KernelProgram) maxRows() int {
	if p.Kind == KernelJoin {
		return BlockRows
	}
	return MaxRows
}

// Layout computes the layout of the state block of p.
func (p *KernelProgram) Layout() Layout {
	l := Layout{Consts: headerSize, Results: make([]ResultLayout, len(p.Results))}
	l.Sel = l.Consts + constEntrySize*len(p.Consts)
	at := l.Sel
	if p.Kind != KernelAgg {
		at = align8(at + 2*p.maxRows())
	}
	for i := range l.Results {
		r := &l.Results[i]
		r.Val = at
		r.Aux = r.Val + 8*MaxRows
		r.Null = align8(r.Aux + 4*MaxRows)
		at = align8(r.Null + MaxRows)
	}
	l.Aggs = at
	l.Data = at + aggStateSize*len(p.Aggs)
	return l
}

// Value is the value of a constant, or an IN list.
type Value struct {
	Class Class
	Null  bool  // the value is NULL; of a list: it has a NULL
	Int   int64 // bool, int, time, the mantissa of a dec
	Scale int32 // of a dec, or of all elements of a list
	Str   string

	list bool
	ints []int64 // ascending
	strs []string
}

// Decimal is a value of ClassDec.
type Decimal struct {
	Mantissa int64
	Scale    int32
}

// IntList is an IN list of integers or times.
func IntList(c Class, elems []int64, null bool) Value {
	return Value{Class: c, Null: null, list: true, ints: sorted(elems)}
}

// StrList is an IN list of strings.
func StrList(elems []string, null bool) Value {
	return Value{Class: ClassStr, Null: null, list: true, strs: sorted(elems)}
}

// DecList is an IN list of decimals. ok is false if they do not fit a common scale.
func DecList(elems []Decimal, null bool) (v Value, ok bool) {
	v = Value{Class: ClassDec, Null: null, list: true}
	for _, e := range elems {
		v.Scale = max(v.Scale, e.Scale)
	}
	ints := make([]int64, len(elems))
	for i, e := range elems {
		if ints[i], ok = scaleUp(e.Mantissa, v.Scale-e.Scale); !ok {
			return Value{}, false
		}
	}
	v.ints = sorted(ints)
	return v, true
}

func sorted[T int64 | string](elems []T) []T {
	s := slices.Clone(elems)
	slices.Sort(s)
	return slices.Compact(s)
}

// Elems is the length of a list.
func (v *Value) Elems() int { return max(len(v.ints), len(v.strs)) }

// Const describes v for the program.
func (v *Value) Const() Const {
	c := Const{Class: v.Class}
	switch n := v.Elems(); {
	case !v.list:
	case n > MaxLinearElems:
		c.Elems = listSorted
	default:
		c.Elems = uint8(1 + n)
	}
	return c
}

// dataSize is the room that v needs behind the fixed part of a state block.
func (v *Value) dataSize() int {
	if !v.list {
		return align8(len(v.Str))
	}
	n := 8 * len(v.ints)
	for _, s := range v.strs {
		n += strEntrySize + len(s)
	}
	return align8(n)
}

// put writes v as constant entry e of the block, and its data at offset at.
func (v *Value) put(block, e []byte, at int) {
	le := binary.LittleEndian
	val, aux := v.Int, v.Scale
	switch {
	case v.list:
		val, aux = int64(at), int32(v.Elems())
		for _, x := range v.ints {
			le.PutUint64(block[at:], uint64(x))
			at += 8
		}
		bytes := at + strEntrySize*len(v.strs)
		for _, s := range v.strs {
			le.PutUint32(block[at:], uint32(bytes))
			le.PutUint32(block[at+4:], uint32(len(s)))
			at += strEntrySize
			bytes += copy(block[bytes:], s)
		}
		le.PutUint16(e[12:], uint16(v.Scale))
	case v.Null:
		val, aux = 0, 0
	case v.Class == ClassStr:
		val, aux = int64(at), int32(copy(block[at:], v.Str))
	}
	if !v.list {
		le.PutUint16(e[12:], 0)
	}
	le.PutUint64(e, uint64(val))
	le.PutUint32(e[8:], uint32(aux))
	e[14] = 0
	if v.Null {
		e[14] = 1
	}
}

// State is a state block with its kernel: what one operator instance calls. It is not for
// several goroutines.
type State struct {
	kernel  *Kernel
	layout  Layout
	mem     Memory
	block   []byte
	results []ResultColumn
}

// ResultColumn is an output column in the state block, see ResultLayout.
type ResultColumn struct {
	Val  *[MaxRows]int64
	Aux  *[MaxRows]int32
	Null *[MaxRows]uint8
}

// NewState allocates a block for the kernel and writes the constants. The caller gives it
// to Context.Own, and frees it with Context.FreeBlock.
func (k *Kernel) NewState(values []Value) (*State, error) {
	p, ok := k.Program.(*KernelProgram)
	if !ok {
		return nil, fmt.Errorf("jit: the program has no state block")
	}
	s := &State{kernel: k, layout: p.Layout()}
	size := s.layout.Data
	for i := range values {
		size += values[i].dataSize()
	}
	s.mem = k.Code.Alloc(size)
	s.block = s.mem.Bytes()
	if fits, err := s.SetConsts(values); err != nil || !fits {
		s.Free()
		return nil, fmt.Errorf("jit: constants of another program: %v", err)
	}
	s.results = make([]ResultColumn, len(s.layout.Results))
	for i, r := range s.layout.Results {
		s.results[i] = ResultColumn{
			Val:  (*[MaxRows]int64)(unsafe.Pointer(&s.block[r.Val])),
			Aux:  (*[MaxRows]int32)(unsafe.Pointer(&s.block[r.Aux])),
			Null: (*[MaxRows]uint8)(unsafe.Pointer(&s.block[r.Null])),
		}
	}
	return s, nil
}

// SetConsts writes the constants again, for a rescan with other parameters. fits is false
// if the block is too small, and then its constants are not valid any more.
func (s *State) SetConsts(values []Value) (fits bool, err error) {
	consts := s.kernel.Program.(*KernelProgram).Consts
	if len(values) != len(consts) {
		return false, fmt.Errorf("%d values for %d constants", len(values), len(consts))
	}
	at := s.layout.Data
	for i := range values {
		v := &values[i]
		if c := v.Const(); c != consts[i] {
			return false, fmt.Errorf("constant %d is %+v, not %+v", i, c, consts[i])
		}
		size := v.dataSize()
		if at+size > len(s.block) {
			return false, nil
		}
		v.put(s.block, s.block[s.layout.Consts+constEntrySize*i:], at)
		at += size
	}
	return true, nil
}

// Run judges the tuples rows[first:count] of the page, where rows is an array of Row, and
// returns the selection vector: the rows that pass, and with SelRedo those that the
// executor has to judge, in their order. It is valid until the next call.
func (s *State) Run(page []byte, rows unsafe.Pointer, first, count int) []uint16 {
	if len(page) != PageSize || first < 0 || first > count || count > MaxRows {
		panic(fmt.Sprintf("jit: rows %d to %d of a page of %d bytes", first, count, len(page)))
	}
	return s.call(page, rows, first, count)
}

func (s *State) call(input []byte, rows unsafe.Pointer, first, count int) []uint16 {
	stop, n := s.callKernel(input, rows, first, count)
	if stop != count {
		panic(fmt.Sprintf("jit: the kernel stopped at %d of %d", stop, count))
	}
	return unsafe.Slice((*uint16)(unsafe.Pointer(&s.block[s.layout.Sel])), n)
}

func (s *State) callKernel(input []byte, rows unsafe.Pointer, first, count int) (stop, nsel int) {
	h := (*StateHeader)(unsafe.Pointer(&s.block[0]))
	*h = StateHeader{First: int32(first), Count: int32(count)}
	ret := s.kernel.Code.Call(input, rows, s.block)
	stop, nsel = int(ret), int(h.NSel)
	if h.Stop != ret || stop < first || stop > count || nsel < 0 || nsel > stop-first {
		panic(fmt.Sprintf("jit: the kernel returned %d with the state %+v", ret, *h))
	}
	return stop, nsel
}

// RunAgg aggregates the tuples rows[first:count] of the page up to the first that the
// executor has to process, at index stop, or all. passed is the number of those before
// stop that were not rejected. The states go on from one call to the next.
func (s *State) RunAgg(page []byte, rows unsafe.Pointer, first, count int) (stop, passed int) {
	if len(page) != PageSize || first < 0 || first > count || count > MaxRows {
		panic(fmt.Sprintf("jit: rows %d to %d of a page of %d bytes", first, count, len(page)))
	}
	return s.callKernel(page, rows, first, count)
}

// Aggs are the states of the aggregates in the block. The caller can change them between
// two calls.
func (s *State) Aggs() []AggState {
	n := len(s.kernel.Program.(*KernelProgram).Aggs)
	if n == 0 {
		return nil
	}
	return unsafe.Slice((*AggState)(unsafe.Pointer(&s.block[s.layout.Aggs])), n)
}

// Result returns the output column i.
func (s *State) Result(i int) ResultColumn { return s.results[i] }

// Free implements Block.
func (s *State) Free() {
	if s.mem != nil {
		s.mem.Free()
		s.mem, s.block, s.results = nil, nil, nil
	}
}

// String shows p for tests and messages.
func (p *KernelProgram) String() string {
	var b strings.Builder
	for i, s := range p.Steps {
		fmt.Fprintf(&b, "%3d %v", i, s.Op)
		if s.Fn != FnNone {
			fmt.Fprintf(&b, " fn%d.%d", s.Fn, s.Width)
		}
		fmt.Fprintf(&b, " r%d <- r%d r%d num %d jump %d\n", s.Out, s.Args[0], s.Args[1], s.Num, s.Jump)
	}
	return b.String()
}
