package jit

import (
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// sample is `a = 1 AND b < 'x'`, with a and b as results.
func sample() KernelProgram {
	return KernelProgram{
		Columns: []Column{{Len: 4, Align: 4, Kind: ColumnInt4}, {Len: 8, Align: 8}, {Len: -1, Align: 4, Kind: ColumnText}},
		Consts:  []Const{{Class: ClassInt}, {Class: ClassStr}},
		Regs:    []Class{ClassInt, ClassInt, ClassBool, ClassStr, ClassStr, ClassBool},
		Steps: []Step{
			{Op: EEOP_SCAN_FETCHSOME, Num: 1},
			{Op: EEOP_SCAN_VAR, Out: 0, Num: 0},
			{Op: EEOP_CONST, Out: 1, Num: 0},
			{Op: EEOP_FUNCEXPR_STRICT_2, Fn: FnEq, Out: 2, Args: [2]Reg{0, 1}},
			{Op: EEOP_QUAL, Args: [2]Reg{2}},
			{Op: EEOP_SCAN_FETCHSOME, Num: 3},
			{Op: EEOP_SCAN_VAR, Out: 3, Num: 2},
			{Op: EEOP_CONST, Out: 4, Num: 1},
			{Op: EEOP_FUNCEXPR_STRICT_2, Fn: FnLt, Trim: [2]bool{true, false}, Out: 5, Args: [2]Reg{3, 4}},
			{Op: EEOP_QUAL, Args: [2]Reg{5}},
			{Op: EEOP_DONE_RETURN},
		},
		Results: []Reg{0, 3},
	}
}

func TestProgramValidation(t *testing.T) {
	if _, err := NewKernelProgram(sample()); err != nil {
		t.Fatal(err)
	}
	many := func(n int) []Column {
		c := make([]Column, n)
		for i := range c {
			c[i] = Column{Len: 4, Align: 4}
		}
		return c
	}
	for name, change := range map[string]func(p *KernelProgram){
		"kernel kind":              func(p *KernelProgram) { p.Kind = numKernelKinds },
		"0 steps":                  func(p *KernelProgram) { p.Steps = nil },
		"513 steps":                func(p *KernelProgram) { p.Steps = append(make([]Step, MaxSteps), p.Steps[len(p.Steps)-1]) },
		"201 columns":              func(p *KernelProgram) { p.Columns = many(MaxColumns + 1) },
		"65 results":               func(p *KernelProgram) { p.Results = make([]Reg, MaxResults+1) },
		"not EEOP_DONE_RETURN":     func(p *KernelProgram) { p.Steps = p.Steps[:10] },
		"not the last step":        func(p *KernelProgram) { p.Steps[4] = Step{Op: EEOP_DONE_RETURN} },
		"column 0":                 func(p *KernelProgram) { p.Columns[0].Len = 8 },
		"column 1":                 func(p *KernelProgram) { p.Columns[1].Align = 3 },
		"column 2":                 func(p *KernelProgram) { p.Columns[2].Kind = numColumnKinds },
		"constant 0":               func(p *KernelProgram) { p.Consts[0].Class = ClassNone },
		"constant 1":               func(p *KernelProgram) { p.Consts[1].Elems = 100 },
		"register 1":               func(p *KernelProgram) { p.Regs[1] = numClasses },
		"step 0":                   func(p *KernelProgram) { p.Steps[0].Num = 0 },
		"step 1":                   func(p *KernelProgram) { p.Steps[1].Num = 2 }, // fetched later
		"step 2":                   func(p *KernelProgram) { p.Steps[2].Num = 1 }, // of another class
		"step 3":                   func(p *KernelProgram) { p.Steps[3].Args[1] = 4 },
		"argument 1":               func(p *KernelProgram) { p.Regs[4] = ClassInt; p.Steps[3].Args[1] = 4 }, // set later
		"nothing to trim":          func(p *KernelProgram) { p.Steps[3].Trim[0] = true },
		"step 4":                   func(p *KernelProgram) { p.Steps[4].Args[0] = 0 },
		"3 columns, 1 fetched":     func(p *KernelProgram) { p.Steps = append(p.Steps[:5:5], p.Steps[10]); p.Results = nil },
		"result 1 is register 1":   func(p *KernelProgram) { p.Results = []Reg{0, 99} },
		"result 0 is not a column": func(p *KernelProgram) { p.Results[0] = 1 },
		"step 5":                   func(p *KernelProgram) { p.Steps[4] = Step{Op: EEOP_JUMP_IF_NOT_TRUE, Args: [2]Reg{2}, Jump: 9} },
		"step 4 jumps to 4":        func(p *KernelProgram) { p.Steps[4] = Step{Op: EEOP_JUMP, Jump: 4} },
		"step 4 jumps to 11":       func(p *KernelProgram) { p.Steps[4] = Step{Op: EEOP_JUMP, Jump: 11} },
		"cannot be reached":        func(p *KernelProgram) { p.Steps[4] = Step{Op: EEOP_JUMP, Jump: 6} },
		"step 10": func(p *KernelProgram) { // register 5 is not set on the jump
			p.Steps = slices.Insert(p.Steps, 8, Step{Op: EEOP_JUMP_IF_NOT_TRUE, Args: [2]Reg{2}, Jump: 10})
		},
		"step 10 writes to an anynull": func(p *KernelProgram) { // the comparison of the strings
			p.Regs = append(p.Regs, ClassBool)
			p.Steps = slices.Insert(p.Steps, 4,
				Step{Op: EEOP_BOOL_AND_STEP_FIRST, Out: 6, Args: [2]Reg{2, 5}, Jump: 6},
				Step{Op: EEOP_BOOL_AND_STEP_LAST, Out: 6, Args: [2]Reg{2, 5}})
		},
	} {
		p := sample()
		change(&p)
		want := name
		if name == "result 1 is register 1" {
			want = "result 1"
		}
		if _, err := NewKernelProgram(p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Programs that differ only in literals share their key, and all else is in it.
func TestProgramKey(t *testing.T) {
	key := func(change func(p *KernelProgram)) string {
		s := sample()
		change(&s)
		p, err := NewKernelProgram(s)
		if err != nil {
			t.Fatal(err)
		}
		return p.Key()
	}
	keys := map[string]int{key(func(*KernelProgram) {}): 0}
	for i, change := range []func(p *KernelProgram){
		func(p *KernelProgram) { p.Columns[0].Align = 8 },
		func(p *KernelProgram) { p.Columns[1].Len = 16 },
		func(p *KernelProgram) { p.Columns[1].Kind = ColumnInt8 },
		func(p *KernelProgram) { p.Steps[3].Fn = FnNe },
		func(p *KernelProgram) { p.Steps[8].Trim = [2]bool{false, true} },
		func(p *KernelProgram) { p.Steps[4].Args[0], p.Results = 2, nil },
		func(p *KernelProgram) { p.Results = []Reg{3, 0} },
		func(p *KernelProgram) { p.Consts = append(p.Consts, Const{Class: ClassInt}) },
		func(p *KernelProgram) { p.Consts = append(p.Consts, Const{Class: ClassInt, Elems: 3}) },
		func(p *KernelProgram) { p.Consts = append(p.Consts, Const{Class: ClassInt, Elems: 4}) },
		func(p *KernelProgram) { p.Regs = append(p.Regs, ClassDec) },
	} {
		k := key(change)
		if at, ok := keys[k]; ok {
			t.Errorf("change %d has the key of %d", i+1, at)
		}
		keys[k] = i + 1
	}
	long := func(n int) Const {
		elems := make([]int64, n)
		for i := range elems {
			elems[i] = int64(i)
		}
		v := IntList(ClassInt, elems, false)
		return v.Const()
	}
	if long(8) == long(9) || long(9) != long(4000) || long(7) == long(8) {
		t.Error("the length of a list in the key")
	}
}

func TestProgramFunctions(t *testing.T) {
	p, _ := NewKernelProgram(sample())
	if functions(p, PGJIT_PERFORM|PGJIT_EXPR|PGJIT_DEFORM) != 2 || functions(p, PGJIT_PERFORM|PGJIT_EXPR) != 1 {
		t.Error("not one function for the qual and one for deforming")
	}
}

// The parts of the block do not overlap and are aligned.
func TestLayout(t *testing.T) {
	s := sample()
	p, _ := NewKernelProgram(s)
	l := p.Layout()
	at := 0
	part := func(name string, off, size int) {
		if off < at || off >= at+8 || off%8 != 0 {
			t.Errorf("%s at %d, after %d", name, off, at)
		}
		at = off + size
	}
	part("header", 0, int(unsafe.Sizeof(StateHeader{})))
	part("constants", l.Consts, 16*len(s.Consts))
	part("selection", l.Sel, 2*MaxRows)
	for _, r := range l.Results {
		part("val", r.Val, 8*MaxRows)
		part("aux", r.Aux, 4*MaxRows)
		part("null", r.Null, MaxRows)
	}
	part("data", l.Data, 0)
}
