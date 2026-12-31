package llvmjit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/jit"
)

// Programs with one operation, on all values that could make a difference. The random
// programs meet those of an operation only by chance.

// allRows puts one tuple with these columns per row into pages, and calls run for each. An
// empty datum is a NULL.
func allRows(t *testing.T, rows [][][]byte, run func(tp *testPage)) {
	tp := newTestPage(t)
	at := jit.PageSize
	flush := func() {
		if len(tp.rows) > 0 {
			run(tp)
		}
		clear(tp.page)
		tp.rows, at = tp.rows[:0], jit.PageSize
	}
	for _, columns := range rows {
		bitmap := byte(0)
		var data []byte
		for i, d := range columns {
			if len(d) > 0 {
				bitmap |= 1 << i
				data = append(data, d...)
			}
		}
		if at-len(data)-1 < 1 || len(tp.rows) == jit.MaxRows {
			flush()
		}
		row := jit.Row{Natts: uint16(len(columns)), Data: uint16(at - len(data)), End: uint16(at)}
		at -= len(data)
		copy(tp.page[at:], data)
		if bitmap != 1<<len(columns)-1 {
			at--
			tp.page[at] = bitmap
			row.Bitmap = uint16(at)
		}
		tp.rows = append(tp.rows, row)
	}
	flush()
}

// checkAll compiles a program with one qual and compares it with the interpreter on all
// rows. The steps set the last register, which is the qual.
func checkAll(t *testing.T, columns []jit.Column, regs []jit.Class, steps []jit.Step, values []jit.Value, rows [][][]byte) {
	t.Helper()
	kp := jit.KernelProgram{Columns: columns, Regs: regs}
	for i := range values {
		kp.Consts = append(kp.Consts, values[i].Const())
	}
	kp.Steps = append([]jit.Step{{Op: jit.EEOP_SCAN_FETCHSOME, Num: len(columns)}}, steps...)
	for i := range kp.Steps {
		if kp.Steps[i].Jump > 0 {
			kp.Steps[i].Jump++
		}
	}
	kp.Steps = append(kp.Steps, jit.Step{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{jit.Reg(len(regs) - 1)}}, jit.Step{Op: jit.EEOP_DONE_RETURN})
	p, err := jit.NewKernelProgram(kp)
	if err != nil {
		t.Fatal(err)
	}
	c := compare(t, p, values, variants[0])
	allRows(t, rows, func(tp *testPage) { c.run(tp, 0, len(tp.rows)) })
}

func text(s string) []byte {
	if len(s) > 126 {
		return longVarlena([]byte(s))
	}
	return shortVarlena([]byte(s))
}

var textColumn = jit.Column{Len: -1, Align: 1, Kind: jit.ColumnText}

// similar returns strings that differ from s in one byte or in their length.
func similar(s string) (all []string) {
	all = append(all, s, s+" ", s+strings.Repeat(" ", 9), s+"\x00", s+"a")
	for i := range len(s) {
		all = append(all, s[:i])
		for _, b := range []string{"\x00", " ", "b", "\x80", "\xff"} {
			all = append(all, s[:i]+b+s[i+1:])
		}
	}
	return all
}

func TestStringComparison(t *testing.T) {
	regs := []jit.Class{jit.ClassStr, jit.ClassStr, jit.ClassBool}
	for _, n := range []int{0, 1, 2, 3, 4, 5, 7, 8, 9, 12, 15, 16, 17, 23, 24, 25, 33} {
		s := strings.Repeat("abcdefghijk", 4)[:n]
		var rows [][][]byte
		for _, x := range similar(s) {
			rows = append(rows, [][]byte{text(x)})
		}
		rows = append(rows, [][]byte{nil})
		for i, fn := range []jit.Fn{jit.FnEq, jit.FnNe, jit.FnLt, jit.FnLe, jit.FnGt, jit.FnGe} {
			checkAll(t, []jit.Column{textColumn}, regs, []jit.Step{
				{Op: jit.EEOP_SCAN_VAR, Out: 0},
				{Op: jit.EEOP_CONST, Out: 1},
				{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: fn, Out: 2, Args: [2]jit.Reg{0, 1}, Trim: [2]bool{(i+n)%2 == 0, (i+n)%3 == 0}},
			}, []jit.Value{{Class: jit.ClassStr, Str: s + strings.Repeat(" ", n%4)}}, rows)
		}
	}
}

func TestStringList(t *testing.T) {
	base := "abcdefghijklmnopqrst"
	all := similar(base)
	var rows [][][]byte
	for _, x := range append(all, similar(base[:7])...) {
		rows = append(rows, [][]byte{text(x)}, [][]byte{text(x + "  ")})
	}
	rows = append(rows, [][]byte{nil})
	for _, n := range []int{0, 1, 2, 8, 9, 10, 31, 32, 33, 60} {
		for i := range 4 {
			checkAll(t, []jit.Column{textColumn}, []jit.Class{jit.ClassStr, jit.ClassBool}, []jit.Step{
				{Op: jit.EEOP_SCAN_VAR, Out: 0},
				{Op: jit.EEOP_SCALARARRAYOP, Out: 1, Negate: i%2 == 1, Trim: [2]bool{n%2 == 0}},
			}, []jit.Value{jit.StrList(all[:n], i > 1)}, rows)
		}
	}
}

func TestIntList(t *testing.T) {
	var rows [][][]byte
	for i := range int64(140) {
		rows = append(rows, [][]byte{le.AppendUint64(nil, uint64(i-5))})
	}
	rows = append(rows, [][]byte{nil}, [][]byte{le.AppendUint64(nil, 1<<63)}, [][]byte{le.AppendUint64(nil, 1<<63-1)})
	for _, n := range []int{0, 1, 2, 7, 8, 9, 10, 15, 16, 17, 63, 64, 65} {
		for i := range 4 {
			elems := make([]int64, n)
			for k := range elems {
				elems[k] = int64(2*k - i)
			}
			if i == 3 && n > 3 {
				elems[0], elems[1] = -1<<63, 1<<63-1
			}
			checkAll(t, []jit.Column{{Len: 8, Align: 1, Kind: jit.ColumnInt8}}, []jit.Class{jit.ClassInt, jit.ClassBool}, []jit.Step{
				{Op: jit.EEOP_SCAN_VAR, Out: 0},
				{Op: jit.EEOP_SCALARARRAYOP, Out: 1, Negate: i%2 == 1},
			}, []jit.Value{jit.IntList(jit.ClassInt, elems, i > 1)}, rows)
		}
	}
}

func TestDecimalList(t *testing.T) {
	var rows [][][]byte
	for m := int64(-30); m < 130; m++ {
		for _, scale := range []int32{0, 1, 2, 3} {
			rows = append(rows, [][]byte{text(string(encodeNumeric(jit.Decimal{Mantissa: m * pow(int(scale)) / 10, Scale: scale}, false)))})
			rows = append(rows, [][]byte{text(string(encodeNumeric(jit.Decimal{Mantissa: m, Scale: scale}, false)))})
		}
	}
	rows = append(rows, [][]byte{nil})
	for _, d := range []jit.Decimal{{Mantissa: 0, Scale: 19}, {Mantissa: 0, Scale: 20}, {Mantissa: 0, Scale: 21}, {Mantissa: 1 << 62, Scale: 0}, {Mantissa: 1 << 62, Scale: 2}} {
		rows = append(rows, [][]byte{text(string(encodeNumeric(d, false)))})
	}
	for _, n := range []int{0, 1, 5, 8, 9, 20} {
		for i := range 4 {
			elems := make([]jit.Decimal, n)
			for k := range elems {
				elems[k] = jit.Decimal{Mantissa: int64(5*k - 10), Scale: int32(k % 3)}
			}
			list, ok := jit.DecList(elems, i > 1)
			if !ok {
				t.Fatal("no common scale")
			}
			checkAll(t, []jit.Column{{Len: -1, Align: 4, Kind: jit.ColumnNumeric}}, []jit.Class{jit.ClassDec, jit.ClassBool}, []jit.Step{
				{Op: jit.EEOP_SCAN_VAR, Out: 0},
				{Op: jit.EEOP_SCALARARRAYOP, Out: 1, Negate: i%2 == 1},
			}, []jit.Value{list}, rows)
		}
	}
}

func pow(n int) int64 {
	p := int64(1)
	for range n {
		p *= 10
	}
	return p
}

// TestLogic has all combinations of true, false and NULL for the arguments of AND, OR and
// what looks at their result.
func TestLogic(t *testing.T) {
	var rows [][][]byte
	for i := range 81 {
		var row [][]byte
		for n := i; len(row) < 4; n /= 3 {
			row = append(row, [][]byte{nil, {0}, {1}}[n%3])
		}
		rows = append(rows, row)
	}
	c := jit.Column{Len: 1, Align: 1, Kind: jit.ColumnBool}
	for _, first := range []jit.Op{jit.EEOP_BOOL_AND_STEP_FIRST, jit.EEOP_BOOL_OR_STEP_FIRST} {
		for n := 2; n <= 4; n++ {
			for op := jit.EEOP_NULLTEST_ISNULL; op <= jit.EEOP_BOOLTEST_IS_NOT_FALSE; op++ {
				for _, not := range []bool{false, true} {
					regs := []jit.Class{jit.ClassBool, jit.ClassBool} // the arguments, one after the other; anynull
					var steps []jit.Step
					for i := range n {
						step := jit.Step{Op: first + 1, Out: 2, Args: [2]jit.Reg{0, 1}, Jump: 2 * n}
						if i == 0 {
							step.Op = first
						} else if i == n-1 {
							step.Op, step.Jump = first+2, 0
						}
						steps = append(steps, jit.Step{Op: jit.EEOP_SCAN_VAR, Num: i}, step)
					}
					if not {
						steps = append(steps, jit.Step{Op: jit.EEOP_BOOL_NOT_STEP, Out: 2, Args: [2]jit.Reg{2}})
					}
					steps = append(steps, jit.Step{Op: op, Out: 3, Args: [2]jit.Reg{2}})
					t.Run(fmt.Sprintf("%d/%d/%d/%v", first, n, op, not), func(t *testing.T) {
						checkAll(t, []jit.Column{c, c, c, c}, append(regs, jit.ClassBool, jit.ClassBool), steps, nil, rows)
					})
				}
			}
		}
	}
}

// TestIntegerOverflow has the arithmetic at the limits of the types, also with a NULL,
// which hides an overflow.
func TestIntegerOverflow(t *testing.T) {
	limits := []int64{0, 1, -1, 2, -2, 1<<15 - 1, -1 << 15, 1 << 15, 1<<31 - 1, -1 << 31, 1 << 31, 1 << 32, 1<<63 - 1, -1 << 63, -1<<63 + 1, 1 << 62}
	var rows [][][]byte
	for _, a := range limits {
		for _, b := range limits {
			for _, c := range [][]byte{nil, {1}} {
				rows = append(rows, [][]byte{le.AppendUint64(nil, uint64(a)), le.AppendUint64(nil, uint64(b)), c})
			}
		}
	}
	int8Column := jit.Column{Len: 8, Align: 1, Kind: jit.ColumnInt8}
	for _, width := range []uint8{2, 4, 8} {
		for _, fn := range []jit.Fn{jit.FnAdd, jit.FnSub, jit.FnMul, jit.FnNeg} {
			// CASE WHEN c IS NOT NULL THEN a END has the value of a, or is NULL.
			steps := []jit.Step{
				{Op: jit.EEOP_SCAN_VAR, Out: 0, Num: 2},
				{Op: jit.EEOP_SCAN_VAR, Out: 1, Num: 0},
				{Op: jit.EEOP_JUMP_IF_NOT_NULL, Args: [2]jit.Reg{0}, Jump: 4},
				{Op: jit.EEOP_CONST, Out: 1},
				{Op: jit.EEOP_SCAN_VAR, Out: 2, Num: 1},
				{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: fn, Width: width, Out: 3, Args: [2]jit.Reg{1, 2}},
				{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnLt, Out: 4, Args: [2]jit.Reg{3, 2}},
			}
			if fn == jit.FnNeg {
				steps[5] = jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_1, Fn: fn, Width: width, Out: 3, Args: [2]jit.Reg{1}}
			}
			checkAll(t, []jit.Column{int8Column, int8Column, {Len: 1, Align: 1, Kind: jit.ColumnBool}},
				[]jit.Class{jit.ClassBool, jit.ClassInt, jit.ClassInt, jit.ClassInt, jit.ClassBool}, steps, []jit.Value{{Class: jit.ClassInt, Null: true}}, rows)
		}
	}
}

// TestDecimalArithmetic has pairs of decimals of different scales.
func TestDecimalArithmetic(t *testing.T) {
	var some []jit.Decimal
	for _, m := range []int64{0, 1, -1, 10, 99, 100, 123456789, 1<<62 - 1, -1 << 62, 1<<63 - 1, 1000000000000000000} {
		for _, scale := range []int32{0, 1, 4, 18, 19, 63, 64, 255, 256} {
			some = append(some, jit.Decimal{Mantissa: m, Scale: scale})
		}
	}
	var rows [][][]byte
	for i, a := range some {
		for k, b := range some {
			if (i+k)%4 == 0 {
				rows = append(rows, [][]byte{text(string(encodeNumeric(a, false))), text(string(encodeNumeric(b, i%2 == 0)))})
			}
		}
	}
	c := jit.Column{Len: -1, Align: 4, Kind: jit.ColumnNumeric}
	for _, fn := range []jit.Fn{jit.FnAdd, jit.FnSub, jit.FnMul} {
		for _, cmp := range []jit.Fn{jit.FnEq, jit.FnLt, jit.FnGe} {
			checkAll(t, []jit.Column{c, c}, []jit.Class{jit.ClassDec, jit.ClassDec, jit.ClassDec, jit.ClassBool}, []jit.Step{
				{Op: jit.EEOP_SCAN_VAR, Out: 0, Num: 0},
				{Op: jit.EEOP_SCAN_VAR, Out: 1, Num: 1},
				{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: fn, Out: 2, Args: [2]jit.Reg{0, 1}},
				{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: cmp, Out: 3, Args: [2]jit.Reg{2, 0}},
			}, nil, rows)
		}
	}
}

// TestTrimmedConstants has a CASE of two bpchar constants, so that the length without
// blanks belongs to neither.
func TestTrimmedConstants(t *testing.T) {
	var rows [][][]byte
	for _, s := range []string{"a", "a  ", "bcd", "bcd ", "b"} {
		for _, b := range [][]byte{nil, {0}, {1}} {
			rows = append(rows, [][]byte{b, text(s)})
		}
	}
	checkAll(t, []jit.Column{{Len: 1, Align: 1, Kind: jit.ColumnBool}, textColumn},
		[]jit.Class{jit.ClassBool, jit.ClassStr, jit.ClassStr, jit.ClassBool}, []jit.Step{
			{Op: jit.EEOP_SCAN_VAR, Out: 0},
			{Op: jit.EEOP_SCAN_VAR, Out: 1, Num: 1},
			{Op: jit.EEOP_JUMP_IF_NOT_TRUE, Args: [2]jit.Reg{0}, Jump: 5},
			{Op: jit.EEOP_CONST, Out: 2, Num: 0},
			{Op: jit.EEOP_JUMP, Jump: 6},
			{Op: jit.EEOP_CONST, Out: 2, Num: 1},
			{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnEq, Out: 3, Args: [2]jit.Reg{1, 2}, Trim: [2]bool{true, true}},
		}, []jit.Value{{Class: jit.ClassStr, Str: "a "}, {Class: jit.ClassStr, Str: "bcd  "}}, rows)
}

// TestPageEnd has tuples that are cut off at each byte, where the page ends too: what reads
// behind the tuple crashes.
func TestPageEnd(t *testing.T) {
	compressed := longVarlena([]byte("\x00\x00\x00\x00compressed"))
	compressed[0] |= 2
	padded := func(b []byte) []byte { return append(make([]byte, 3), b...) }
	varlenas := [][]byte{shortVarlena([]byte("abc  ")), shortVarlena(nil), longVarlena([]byte("abcdefghi   ")), longVarlena(nil), compressed, toastPointer(3000),
		padded(longVarlena([]byte("abc"))), {0, 0, 0, 0, 0, 0, 0, 0}, {0}, {1}, {1, 18}, {2, 0, 0, 0}, {0xFE, 0xFF, 0xFF, 0xFF},
		shortVarlena(encodeNumeric(jit.Decimal{Mantissa: 1234567, Scale: 2}, false)), shortVarlena(encodeNumeric(jit.Decimal{Mantissa: -1234567, Scale: 2}, true)),
		longVarlena(encodeNumeric(jit.Decimal{Mantissa: 5, Scale: 70}, true)), shortVarlena([]byte{0, 0}), shortVarlena([]byte{2, 0x80})}
	for _, k := range []jit.ColumnKind{jit.ColumnText, jit.ColumnNumeric, jit.ColumnName, jit.ColumnChar, jit.ColumnInt8, jit.ColumnInt4, jit.ColumnInt2, jit.ColumnBool, jit.ColumnOpaque} {
		c := jit.Column{Len: -1, Align: 4, Kind: k}
		data := varlenas
		if k != jit.ColumnOpaque && k != jit.ColumnText && k != jit.ColumnNumeric {
			c.Len, c.Align = columnTypes[k].len, columnTypes[k].align
			data = [][]byte{make([]byte, 72), []byte(strings.Repeat("a", 72))}
		}
		kp := jit.KernelProgram{Columns: []jit.Column{{Len: 1, Align: 1}, c}, Steps: []jit.Step{{Op: jit.EEOP_SCAN_FETCHSOME, Num: 2}}}
		if k != jit.ColumnOpaque {
			kp.Regs = []jit.Class{k.Class()}
			kp.Steps = append(kp.Steps, jit.Step{Op: jit.EEOP_SCAN_VAR, Num: 1})
			kp.Results = []jit.Reg{0}
		}
		kp.Steps = append(kp.Steps, jit.Step{Op: jit.EEOP_DONE_RETURN})
		p, err := jit.NewKernelProgram(kp)
		if err != nil {
			t.Fatal(err)
		}
		var total verdicts
		for _, v := range variants {
			cmp := compare(t, p, nil, v)
			tp := newTestPage(t)
			for _, d := range data {
				d = append([]byte{7}, d...)
				for n := range len(d) + 1 {
					clear(tp.page)
					start := copy(tp.page[jit.PageSize-n:], d[:n])
					start = jit.PageSize - start
					row := jit.Row{Natts: 2, Data: uint16(start), End: jit.PageSize}
					withBitmap, withNull := row, row
					withBitmap.Bitmap, withNull.Bitmap = 100, 101
					tp.page[100], tp.page[101] = 3, 1
					tp.rows = append(tp.rows[:0], row, withBitmap, withNull)
					total.add(cmp.run(tp, 0, 3))
				}
			}
		}
		if total.pass < len(data)*len(variants) {
			t.Errorf("kind %d: %v", k, total)
		}
	}
}

// TestRowBounds has the limits of the fields of a row.
func TestRowBounds(t *testing.T) {
	const columns = 9
	kp := jit.KernelProgram{Steps: []jit.Step{{Op: jit.EEOP_SCAN_FETCHSOME, Num: columns}, {Op: jit.EEOP_DONE_RETURN}}}
	for range columns {
		kp.Columns = append(kp.Columns, jit.Column{Len: 1, Align: 1})
	}
	p, err := jit.NewKernelProgram(kp)
	if err != nil {
		t.Fatal(err)
	}
	var rows []jit.Row
	for _, end := range []uint16{0, 1, 8, 9, 10, 1000, jit.PageSize - 1, jit.PageSize, jit.PageSize + 1, 65535} {
		for size := -1; size <= columns+1; size++ {
			data := uint16(int(end) - size)
			for _, natts := range []uint16{0, columns - 1, columns, 16, 17, 65535} {
				rows = append(rows, jit.Row{Natts: natts, Data: data, End: end})
				for gap := -1; gap <= 4; gap++ {
					rows = append(rows, jit.Row{Natts: natts, Data: data, End: end, Bitmap: uint16(int(data) - gap)})
				}
			}
		}
	}
	tp := newTestPage(t)
	for i := range tp.page {
		tp.page[i] = byte(i)
	}
	for _, v := range variants {
		cmp := compare(t, p, nil, v)
		for from := 0; from < len(rows); from += jit.MaxRows {
			tp.rows = append(tp.rows[:0], rows[from:min(from+jit.MaxRows, len(rows))]...)
			cmp.run(tp, 0, len(tp.rows))
		}
	}
}
