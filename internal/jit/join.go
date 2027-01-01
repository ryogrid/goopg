package jit

import (
	"fmt"
	"unsafe"
)

// A kernel for a join filter (KernelJoin) judges the pairs of one outer row with rows of
// the inner side, which the executor has copied into blocks. The outer row is among the
// constants of the state block.
//
// A kernel for a batch of rows (KernelAggBatch) aggregates the rows of such a block. The
// executor has found the group of each row, and written its number next to the row.
//
// For both the arguments of the machine code are the strings of the block, an array of
// BlockColumn, and the state block; First and Count are rows of the block.

// BlockRows is the number of rows of a block. Their numbers fit an entry of the selection
// vector.
const BlockRows = 1024

// BlockColumn has the values of a column of the program: bool, int and time in Val, a
// decimal in Val and Aux, a string as its offset in Strings and its length. Both are 0 for
// a NULL.
type BlockColumn struct {
	Val   [BlockRows]int64
	Aux   [BlockRows]int32
	State [BlockRows]uint8 // CellValue, CellNull or CellRedo
}

const (
	CellValue = iota
	CellNull
	CellRedo // a value that the program cannot take; a step that reads it gives redo
)

// RowBlock is a block of rows.
type RowBlock struct {
	Rows    int
	Columns []BlockColumn
	Strings []byte

	// Groups has the number of the group of each row (SetGroup), for KernelAggBatch. It is the
	// column behind the last one of Columns.
	Groups *BlockColumn
}

// NewRowBlock returns an empty block for the columns of p.
func NewRowBlock(p *KernelProgram) *RowBlock {
	n := len(p.Columns)
	if p.Kind != KernelAggBatch {
		return &RowBlock{Columns: make([]BlockColumn, n)}
	}
	cols := make([]BlockColumn, n+1)
	return &RowBlock{Columns: cols[:n], Groups: &cols[n]}
}

// Size is the memory of the block.
func (b *RowBlock) Size() int64 {
	return int64(len(b.Columns))*int64(unsafe.Sizeof(BlockColumn{})) + int64(cap(b.Strings))
}

// Set gives column c of row i, which is the last one that has been begun, a value.
func (b *RowBlock) Set(c, i int, v *Value) {
	col := &b.Columns[c]
	col.State[i] = CellValue
	switch {
	case v.Null:
		col.State[i] = CellNull
	case v.Class == ClassStr:
		col.Val[i], col.Aux[i] = int64(len(b.Strings)), int32(len(v.Str))
		b.Strings = append(b.Strings, v.Str...)
	default:
		col.Val[i], col.Aux[i] = v.Int, v.Scale
	}
}

// SetGroup says of which group row i is, less than KernelProgram.Groups.
func (b *RowBlock) SetGroup(i, group int) { b.Groups.Val[i] = int64(group) }

// Group is the number that SetGroup has noted.
func (b *RowBlock) Group(i int) int { return int(b.Groups.Val[i]) }

// Clear empties the block.
func (b *RowBlock) Clear() { b.Rows, b.Strings = 0, b.Strings[:0] }

// Value is the value of column c in row i, whose State is CellValue, for a column of kind k.
func (b *RowBlock) Value(c, i int, k ColumnKind) (v Value) {
	col := &b.Columns[c]
	if v.Class = k.Class(); v.Class == ClassStr {
		v.Str = string(b.Strings[col.Val[i]:][:col.Aux[i]])
		return v
	}
	v.Int, v.Scale = col.Val[i], col.Aux[i]
	return v
}

// RunJoin judges the rows first to count-1 of the block, and returns the selection vector
// as Run does.
func (s *State) RunJoin(b *RowBlock, first, count int) []uint16 {
	s.checkBlock(b, first, count)
	return s.call(b.Strings, unsafe.Pointer(unsafe.SliceData(b.Columns)), first, count)
}

// RunBatch aggregates the rows of the block from first on, up to the first that the
// executor has to process, at index stop, or all. The states go on from one call to the next.
func (s *State) RunBatch(b *RowBlock, first int) (stop int) {
	s.checkBlock(b, first, b.Rows)
	for _, g := range b.Groups.Val[first:b.Rows] {
		if uint64(g) >= uint64(s.program().Groups) {
			panic(fmt.Sprintf("jit: a row of group %d", g))
		}
	}
	stop, _ = s.callKernel(b.Strings, unsafe.Pointer(unsafe.SliceData(b.Columns)), first, b.Rows)
	return stop
}

func (s *State) checkBlock(b *RowBlock, first, count int) {
	p, n := s.program(), len(b.Columns)
	ok := first >= 0 && first <= count && count <= b.Rows && b.Rows <= BlockRows && n == len(p.Columns)
	if p.Kind == KernelAggBatch {
		ok = ok && b.Groups != nil && uintptr(unsafe.Pointer(b.Groups)) == uintptr(unsafe.Pointer(unsafe.SliceData(b.Columns)))+uintptr(n)*unsafe.Sizeof(BlockColumn{})
	}
	if !ok {
		panic(fmt.Sprintf("jit: rows %d to %d of a block of %d rows and %d columns", first, count, b.Rows, n))
	}
}
