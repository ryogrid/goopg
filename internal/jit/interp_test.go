package jit

import (
	"encoding/binary"
	"math"
	"math/big"
	"math/rand"
	"reflect"
	"slices"
	"testing"
	"unsafe"
)

// newState compiles p with the interpreter.
func newState(t testing.TB, p KernelProgram, values ...Value) *State {
	t.Helper()
	prog, err := NewKernelProgram(p)
	if err != nil {
		t.Fatal(err)
	}
	code, err := Interpreter{}.Compile(prog, PGJIT_PERFORM|PGJIT_EXPR, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := (&Kernel{Program: prog, Code: code}).NewState(values)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Free)
	return st
}

// tuple is the data of a tuple, with its null bitmap.
type tuple struct{ bitmap, data []byte }

// pageOf puts tuples into a page from its end, like PageAddItem.
func pageOf(natts int, tuples ...tuple) (page []byte, rows []Row) {
	page = make([]byte, PageSize)
	at := PageSize
	for i, tp := range tuples {
		end := at
		at = (at - len(tp.data)) &^ 7
		r := Row{Slot: uint16(i + 1), Natts: uint16(natts), Data: uint16(at), End: uint16(at + len(tp.data))}
		copy(page[at:end], tp.data)
		if tp.bitmap != nil {
			at = (at - len(tp.bitmap)) &^ 7
			r.Bitmap = uint16(at)
			copy(page[at:], tp.bitmap)
		}
		rows = append(rows, r)
	}
	return page, rows
}

func int4(v int32) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(v)) }

func short(s string) []byte { return append([]byte{byte(len(s)+1)<<1 | 1}, s...) }

func long(s string) []byte { return append(int4(int32(len(s)+4)<<2), s...) }

func TestInterpreter(t *testing.T) {
	st := newState(t, sample(), Value{Class: ClassInt, Int: 1}, Value{Class: ClassStr, Str: "x"})
	pad := make([]byte, 4)
	row := func(a int32, rest ...byte) tuple {
		return tuple{data: slices.Concat(int4(a), pad, make([]byte, 8), rest)}
	}
	page, rows := pageOf(3,
		row(1, short("abc")...),
		row(2, short("abc")...),
		row(1, long("long")...),
		row(1, short("x ")...), // equal to x without the blank
		row(1, short("w ")...),
		row(1),           // the string is missing
		row(1, 1, 18, 0), // half a TOAST pointer
		tuple{bitmap: []byte{0b011}, data: row(1).data},                    // b is NULL
		tuple{bitmap: []byte{0b101}, data: append(int4(1), short("a")...)}, // the column between is NULL
		tuple{bitmap: []byte{0b110}, data: append(make([]byte, 8), short("a")...)},
		row(2, 1, 18, 0), // rejected before the damage is reached
	)
	sel := slices.Clone(st.Run(page, unsafe.Pointer(&rows[0]), 0, len(rows)))
	if want := []uint16{0, 2, 4, 5 | SelRedo, 6 | SelRedo, 8}; !reflect.DeepEqual(sel, want) {
		t.Fatalf("selected %v, want %v", sel, want)
	}
	for k, want := range map[int]string{0: "abc", 1: "long", 2: "w ", 5: "a"} {
		a, b := st.Result(0), st.Result(1)
		if got := string(page[b.Val[k]:][:b.Aux[k]]); a.Val[k] != 1 || a.Null[k] != 0 || b.Null[k] != 0 || got != want {
			t.Errorf("entry %d: %d, %q, want %q", k, a.Val[k], got, want)
		}
	}
	if sel := st.Run(page, unsafe.Pointer(&rows[0]), 2, 5); !reflect.DeepEqual(sel, []uint16{2, 4}) {
		t.Errorf("rows 2 to 5: %v", sel)
	}
	p := sample()
	p.NoBitmap = true
	if sel := newState(t, p, Value{Class: ClassInt, Int: 1}, Value{Class: ClassStr, Str: "x"}).Run(page, unsafe.Pointer(&rows[0]), 6, 10); !reflect.DeepEqual(sel, []uint16{6 | SelRedo, 7 | SelRedo, 8 | SelRedo, 9 | SelRedo}) {
		t.Errorf("NoBitmap: %v", sel)
	}
	if fits, err := st.SetConsts([]Value{{Class: ClassInt, Null: true}, {Class: ClassStr, Str: "x"}}); !fits || err != nil {
		t.Errorf("SetConsts = %v, %v", fits, err)
	}
	if sel := st.Run(page, unsafe.Pointer(&rows[0]), 0, 5); len(sel) != 0 {
		t.Errorf("a = NULL: %v", sel)
	}
	if fits, err := st.SetConsts([]Value{{Class: ClassInt}, {Class: ClassStr, Str: "longer than before"}}); fits || err != nil {
		t.Errorf("SetConsts = %v, %v", fits, err)
	}
	if _, err := st.SetConsts([]Value{{Class: ClassInt}, {Class: ClassInt}}); err == nil {
		t.Error("SetConsts takes an integer for a string")
	}
}

// Whatever is in the page and in the rows, the interpreter stays within the bounds.
func FuzzInterpreterDamage(f *testing.F) {
	f.Add(int64(1))
	f.Fuzz(func(t *testing.T, seed int64) {
		rnd := rand.New(rand.NewSource(seed))
		p := KernelProgram{Steps: []Step{{Op: EEOP_SCAN_FETCHSOME}}}
		for range 1 + rnd.Intn(12) {
			c := Column{Len: []int16{-1, -1, -1, 1, 2, 4, 8, 16, 64}[rnd.Intn(9)], Align: 1 << rnd.Intn(4)}
			for k := range numColumnKinds {
				if columnKinds[k].len == c.Len && rnd.Intn(3) > 0 {
					c.Kind = k
				}
			}
			p.Columns = append(p.Columns, c)
			p.Regs = append(p.Regs, c.Kind.Class())
			p.Steps = append(p.Steps, Step{Op: EEOP_SCAN_VAR, Num: len(p.Columns) - 1, Out: Reg(len(p.Regs) - 1)})
			if c.Kind != ColumnOpaque {
				p.Results = append(p.Results, Reg(len(p.Regs)-1))
			}
		}
		p.Steps[0].Num = len(p.Columns)
		p.Steps = append(p.Steps, Step{Op: EEOP_DONE_RETURN})
		st := newState(t, p)
		page := make([]byte, PageSize)
		for i := range page {
			page[i] = byte([]int{0, 1, 3, 5, 7, 18, 32, rnd.Intn(256)}[rnd.Intn(8)])
		}
		rows := make([]Row, 1+rnd.Intn(MaxRows))
		for i := range rows {
			r := &rows[i]
			r.Data = uint16(rnd.Intn(PageSize + 16))
			r.End = r.Data + uint16(rnd.Intn(200)) - 4
			r.Natts = uint16(rnd.Intn(16))
			if rnd.Intn(2) == 0 {
				r.Bitmap = r.Data - uint16(rnd.Intn(8))
			}
		}
		for k, s := range st.Run(page, unsafe.Pointer(&rows[0]), 0, len(rows)) {
			for i := range p.Results {
				c := st.Result(i)
				if p.Regs[p.Results[i]] != ClassStr || s&SelRedo != 0 || c.Null[k] != 0 {
					continue
				}
				if r := rows[s]; c.Val[k] < int64(r.Data) || c.Val[k]+int64(c.Aux[k]) > int64(r.End) {
					t.Fatalf("row %+v: a string of %d bytes at %d", r, c.Aux[k], c.Val[k])
				}
			}
		}
	})
}

// decodeNumeric gives the exact value or none.
func TestDecodeNumeric(t *testing.T) {
	le := binary.LittleEndian
	rnd := rand.New(rand.NewSource(1))
	decoded := 0
	for range 100000 {
		scale, weight, negative := rnd.Intn(40), rnd.Intn(8)-3, rnd.Intn(2) == 0
		var b []byte
		if rnd.Intn(2) == 0 {
			h := 0x8000 | scale<<7 | weight&0x7F
			if negative {
				h |= 0x2000
			}
			b = le.AppendUint16(b, uint16(h))
		} else {
			h := scale
			if negative {
				h |= 0x4000
			}
			b = le.AppendUint16(le.AppendUint16(b, uint16(h)), uint16(int16(weight)))
		}
		sum := new(big.Rat)
		n := rnd.Intn(8)
		for i := range n {
			d := []int{0, 1, 10, 100, 1000, 9999, 5000, rnd.Intn(10000)}[rnd.Intn(8)]
			b = le.AppendUint16(b, uint16(d))
			f := new(big.Rat).SetInt64(int64(d))
			ten := new(big.Rat).SetInt64(10000)
			for e := weight - i; e != 0; {
				if e > 0 {
					f.Mul(f, ten)
					e--
				} else {
					f.Quo(f, ten)
					e++
				}
			}
			sum.Add(sum, f)
		}
		if negative {
			sum.Neg(sum)
		}
		m, sc, ok := decodeNumeric(b)
		pow := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
		want := new(big.Rat).Mul(sum, new(big.Rat).SetInt(pow))
		exact := want.IsInt() && want.Num().IsInt64() && want.Num().Int64() != math.MinInt64
		if ok {
			decoded++
			if !exact || want.Num().Int64() != m || int(sc) != scale {
				t.Fatalf("% x: %d, scale %d, want %v", b, m, sc, want)
			}
		} else if exact && n <= MaxNumericDigits && scale <= 18 && weight <= 3 && 4*weight+scale <= 18 {
			t.Fatalf("% x: not decoded, but it is %v", b, want)
		}
	}
	if decoded < 20000 {
		t.Errorf("only %d decoded", decoded)
	}
	for _, b := range [][]byte{nil, {0}, {0, 0}, {0, 0, 0}, {0, 0xC0}, {0, 0xD0, 0, 0}, {0, 0xF0}, {0x34, 0x32}, []byte("12.5"), []byte("1234567890"),
		{0, 0x80, 0x10, 0x27}, {0, 1, 0, 0}} {
		if m, sc, ok := decodeNumeric(b); ok {
			t.Errorf("% x: %d, scale %d", b, m, sc)
		}
	}
}

func TestInt64Overflow(t *testing.T) {
	edge := []int64{math.MinInt64, math.MinInt64 + 1, -1 << 32, -1<<31 - 1, -3, -1, 0, 1, 2, 1 << 31, 3037000500, 1 << 32, math.MaxInt64 - 1, math.MaxInt64}
	rnd := rand.New(rand.NewSource(1))
	for range 200 {
		edge = append(edge, int64(rnd.Uint64())>>rnd.Intn(64))
	}
	for _, a := range edge {
		for _, b := range edge {
			x, y := big.NewInt(a), big.NewInt(b)
			for name, c := range map[string]struct {
				fn   func(a, b int64) (int64, bool)
				want *big.Int
			}{
				"+": {addInt64, new(big.Int).Add(x, y)},
				"-": {subInt64, new(big.Int).Sub(x, y)},
				"*": {mulInt64, new(big.Int).Mul(x, y)},
			} {
				if got, ok := c.fn(a, b); ok != c.want.IsInt64() || ok && got != c.want.Int64() {
					t.Fatalf("%d %s %d = %d, %v", a, name, b, got, ok)
				}
			}
		}
	}
}

// Register keeps the interpreter that the environment asked for.
func TestInterpreterIsNotReplaced(t *testing.T) {
	defer ReplaceProvider(Interpreter{})()
	Register(nil)
	if p, err := provider(); p.Provider != (Interpreter{}) || err != nil {
		t.Errorf("the provider is %v, %v", p, err)
	}
}
