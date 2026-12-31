package jit

import (
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// joinSample is `o.a < i.a AND o.b = i.b`, with b a bpchar on the inner side.
func joinSample() KernelProgram {
	return KernelProgram{
		Kind:    KernelJoin,
		Columns: []Column{{Kind: ColumnInt8}, {Kind: ColumnText}, {}},
		Consts:  []Const{{Class: ClassInt}, {Class: ClassStr}},
		Regs:    []Class{ClassInt, ClassInt, ClassBool, ClassStr, ClassStr, ClassBool},
		Steps: []Step{
			{Op: EEOP_OUTER_VAR, Out: 0, Num: 0},
			{Op: EEOP_INNER_VAR, Out: 1, Num: 0},
			{Op: EEOP_FUNCEXPR_STRICT_2, Fn: FnLt, Out: 2, Args: [2]Reg{0, 1}},
			{Op: EEOP_QUAL, Args: [2]Reg{2}},
			{Op: EEOP_OUTER_VAR, Out: 3, Num: 1},
			{Op: EEOP_INNER_VAR, Out: 4, Num: 1},
			{Op: EEOP_FUNCEXPR_STRICT_2, Fn: FnEq, Trim: [2]bool{false, true}, Out: 5, Args: [2]Reg{3, 4}},
			{Op: EEOP_QUAL, Args: [2]Reg{5}},
			{Op: EEOP_DONE_RETURN},
		},
	}
}

func TestInterpreterJoin(t *testing.T) {
	st := newState(t, joinSample(), Value{Class: ClassInt, Int: 5}, Value{Class: ClassStr, Str: "x"})
	b := NewJoinBlock(st.kernel.Program.(*KernelProgram))
	row := func(a, s Value) {
		b.Set(0, b.Rows, &a)
		b.Set(1, b.Rows, &s)
		b.Rows++
	}
	num := func(n int64) Value { return Value{Class: ClassInt, Int: n} }
	str := func(s string) Value { return Value{Class: ClassStr, Str: s} }
	row(num(6), str("x"))
	row(num(5), str("x"))
	row(num(7), str("x  "))
	row(num(7), str("y"))
	row(Value{Class: ClassInt, Null: true}, str("x"))
	row(num(7), Value{Class: ClassStr, Null: true})
	row(num(8), str("x"))
	b.Columns[1].State[6] = CellRedo
	row(num(1), str("x"))
	b.Columns[1].State[7] = CellRedo // rejected before it is read
	check := func(first, count int, want ...uint16) {
		t.Helper()
		if sel := st.RunJoin(b, first, count); !slices.Equal(sel, want) {
			t.Errorf("rows %d to %d: %v, want %v", first, count, sel, want)
		}
	}
	check(0, 8, 0, 2, 6|SelRedo)
	check(1, 6, 2)
	check(3, 3)
	if fits, err := st.SetConsts([]Value{num(0), {Class: ClassStr, Null: true}}); !fits || err != nil {
		t.Fatal(fits, err)
	}
	check(0, 8, 6|SelRedo, 7|SelRedo)
	for b.Rows < BlockRows {
		row(num(0), str(""))
	}
	row0 := b.Size()
	b.Columns[1].State[BlockRows-1] = CellRedo
	b.Columns[0].Val[BlockRows-1] = 1
	check(1000, BlockRows, 1023|SelRedo)
	if row0 < 2*int64(unsafe.Sizeof(BlockColumn{})) {
		t.Errorf("a size of %d", row0)
	}
}

func TestJoinProgramValidation(t *testing.T) {
	p, err := NewKernelProgram(joinSample())
	if err != nil {
		t.Fatal(err)
	}
	if e, d := p.Functions(); e != 1 || d != 0 {
		t.Errorf("%d, %d functions", e, d)
	}
	if l := p.Layout(); l.Data != l.Sel+2*BlockRows {
		t.Errorf("layout %+v", l)
	}
	for name, change := range map[string]func(p *KernelProgram){
		"no tuple":                   func(p *KernelProgram) { p.Steps[1].Op = EEOP_SCAN_VAR },
		"there is no tuple":          func(p *KernelProgram) { p.Steps[0] = Step{Op: EEOP_SCAN_FETCHSOME, Num: 1} },
		"there is no join":           func(p *KernelProgram) { p.Kind = KernelScan; p.Columns = nil },
		"column 0":                   func(p *KernelProgram) { p.Columns[0].Len = 8 },
		"column 2":                   func(p *KernelProgram) { p.Columns[2].Kind = numColumnKinds },
		"results":                    func(p *KernelProgram) { p.Results = []Reg{1} },
		"has not been fetched":       func(p *KernelProgram) { p.Steps[1].Num = 3 },
		"no such constant":           func(p *KernelProgram) { p.Steps[0].Num = 2 },
		"the result is not of class": func(p *KernelProgram) { p.Steps[1].Num = 1 },
	} {
		bad := joinSample()
		change(&bad)
		if _, err := NewKernelProgram(bad); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
