package jit

import (
	"fmt"
	"unsafe"
)

// A kernel for a join filter (KernelJoin) judges the pairs of one outer row with rows of
// the inner side, which the executor has copied into blocks. The outer row is among the
// constants of the state block.
//
// For it the arguments of the machine code are the strings of the block, an array of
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

// JoinBlock is a block of inner rows.
type JoinBlock struct {
	Rows    int
	Columns []BlockColumn
	Strings []byte
}

// NewJoinBlock returns an empty block for the columns of p.
func NewJoinBlock(p *KernelProgram) *JoinBlock {
	return &JoinBlock{Columns: make([]BlockColumn, len(p.Columns))}
}

// Size is the memory of the block.
func (b *JoinBlock) Size() int64 {
	return int64(len(b.Columns))*int64(unsafe.Sizeof(BlockColumn{})) + int64(cap(b.Strings))
}

// Set gives column c of row i, which is the last one that has been begun, a value.
func (b *JoinBlock) Set(c, i int, v *Value) {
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

// RunJoin judges the rows first to count-1 of the block, and returns the selection vector
// as Run does.
func (s *State) RunJoin(b *JoinBlock, first, count int) []uint16 {
	if first < 0 || first > count || count > b.Rows || b.Rows > BlockRows || len(b.Columns) != len(s.kernel.Program.(*KernelProgram).Columns) {
		panic(fmt.Sprintf("jit: rows %d to %d of a block of %d rows and %d columns", first, count, b.Rows, len(b.Columns)))
	}
	return s.call(b.Strings, unsafe.Pointer(unsafe.SliceData(b.Columns)), first, count)
}
