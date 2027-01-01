package jit

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// aggSample is count(*), sum(a), min(a::numeric), count(*) FILTER (WHERE b) for a <> 0.
func aggSample() KernelProgram {
	return KernelProgram{
		Kind:    KernelAgg,
		Columns: []Column{{Len: 8, Align: 8, Kind: ColumnInt8}, {Len: 1, Align: 1, Kind: ColumnBool}},
		Consts:  []Const{{Class: ClassInt}},
		Regs:    []Class{ClassInt, ClassInt, ClassBool, ClassDec, ClassBool},
		Steps: []Step{
			{Op: EEOP_SCAN_FETCHSOME, Num: 2},
			{Op: EEOP_SCAN_VAR, Out: 0, Num: 0},
			{Op: EEOP_CONST, Out: 1, Num: 0},
			{Op: EEOP_FUNCEXPR_STRICT_2, Fn: FnNe, Out: 2, Args: [2]Reg{0, 1}},
			{Op: EEOP_QUAL, Args: [2]Reg{2}},
			{Op: EEOP_FUNCEXPR_STRICT_1, Fn: FnIntToDec, Out: 3, Args: [2]Reg{0}},
			{Op: EEOP_SCAN_VAR, Out: 4, Num: 1},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 0},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 1, Args: [2]Reg{0}},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 2, Args: [2]Reg{3}},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 3, Args: [2]Reg{4}},
			{Op: EEOP_DONE_RETURN},
		},
		Aggs: []Agg{{Fn: AggCountStar}, {AggSum, ClassInt}, {AggMin, ClassDec}, {AggCount, ClassBool}},
	}
}

func TestInterpreterAgg(t *testing.T) {
	st := newState(t, aggSample(), Value{Class: ClassInt})
	row := func(a int64, b byte) tuple {
		return tuple{data: append((*[8]byte)(unsafe.Pointer(&a))[:], b)}
	}
	page, rows := pageOf(2, row(5, 1), row(0, 1), row(math.MaxInt64-6, 0), row(2, 1), row(1, 1), tuple{bitmap: []byte{2}, data: []byte{1}})
	run := func(first, count, stop, passed int, want ...AggState) {
		t.Helper()
		if s, n := st.RunAgg(page, unsafe.Pointer(&rows[0]), first, count); s != stop || n != passed {
			t.Errorf("rows %d to %d: stop %d, %d passed, want %d, %d", first, count, s, n, stop, passed)
		}
		if got := st.GroupAggs(0); !reflect.DeepEqual(got, want) {
			t.Errorf("states %+v, want %+v", got, want)
		}
	}
	run(0, 0, 0, 0, make([]AggState, 4)...)
	// The sum overflows in the row 3, which leaves all states as they were.
	before := []AggState{{Count: 2}, {Count: 2, Val: math.MaxInt64 - 1}, {Count: 2, Val: 5}, {Count: 1}}
	run(0, len(rows), 3, 2, before...)
	run(3, len(rows), 3, 0, before...)
	run(4, len(rows), len(rows), 1, AggState{Count: 3}, AggState{Count: 3, Val: math.MaxInt64}, AggState{Count: 3, Val: 1}, AggState{Count: 2})
	clear(st.GroupAggs(0))
	run(1, 2, 2, 0, make([]AggState, 4)...)

	p := aggSample()
	p.NoBitmap = true
	st = newState(t, p, Value{Class: ClassInt})
	run(4, len(rows), 5, 1, AggState{Count: 1}, AggState{Count: 1, Val: 1}, AggState{Count: 1, Val: 1}, AggState{Count: 1})
}

// The scale of a sum is the largest of all values, that of a minimum its own. Of equal
// values the last one stays.
func TestAdvanceDecimal(t *testing.T) {
	values := []regValue{{val: 15, aux: 1}, {null: true}, {val: 150, aux: 2}, {val: 2}, {val: 200, aux: 2}, {val: 20, aux: 1}}
	for fn, want := range map[AggFn]AggState{
		AggSum: {Count: 5, Val: 900, Scale: 2},
		AggMin: {Count: 5, Val: 150, Scale: 2},
		AggMax: {Count: 5, Val: 20, Scale: 1},
	} {
		var st AggState
		for _, v := range values {
			if !st.advance(Agg{fn, ClassDec}, v) {
				t.Fatal(fn, v)
			}
		}
		if st != want {
			t.Errorf("%d: %+v, want %+v", fn, st, want)
		}
		if st.advance(Agg{fn, ClassDec}, regValue{val: 1, aux: 30}) {
			t.Errorf("%d: a scale of 30 fits", fn)
		}
	}
}

func TestAggProgramValidation(t *testing.T) {
	p, err := NewKernelProgram(aggSample())
	if err != nil {
		t.Fatal(err)
	}
	if e, d := p.Functions(); e != 2 || d != 1 {
		t.Errorf("%d, %d functions", e, d)
	}
	if l := p.Layout(); l.Aggs != l.Sel || l.Data != l.Aggs+4*aggStateSize {
		t.Errorf("layout %+v", l)
	}
	other := aggSample()
	other.Aggs[2].Fn = AggMax
	if q, err := NewKernelProgram(other); err != nil || q.Key() == p.Key() {
		t.Error("the aggregates are not in the key", err)
	}
	for name, change := range map[string]func(p *KernelProgram){
		"0 aggregates":             func(p *KernelProgram) { p.Aggs = nil },
		"4 aggregates":             func(p *KernelProgram) { p.Kind = KernelScan },
		"65 aggregates":            func(p *KernelProgram) { p.Aggs = make([]Agg, MaxAggs+1) },
		"results":                  func(p *KernelProgram) { p.Results = []Reg{0} },
		"4 aggregates, 3 steps":    func(p *KernelProgram) { p.Steps = slices.Delete(p.Steps, 10, 11) },
		"aggregate 1 after 0":      func(p *KernelProgram) { p.Steps[7], p.Steps[8] = p.Steps[8], p.Steps[7] },
		"conditional":              func(p *KernelProgram) { p.Steps[6] = Step{Op: EEOP_JUMP_IF_NOT_TRUE, Args: [2]Reg{2}, Jump: 9} },
		"no such aggregate":        func(p *KernelProgram) { p.Steps[7].Num = 4 },
		"an argument of count(*)":  func(p *KernelProgram) { p.Aggs[0].Class = ClassInt },
		"aggregate {Fn:3 Class:5}": func(p *KernelProgram) { p.Aggs[2].Class = ClassStr },
		"argument 0":               func(p *KernelProgram) { p.Steps[9].Args[0] = 0 },
	} {
		bad := aggSample()
		change(&bad)
		if _, err := NewKernelProgram(bad); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
