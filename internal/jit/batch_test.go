package jit

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

// batchSample is count(*), sum(a), count(s <> 'x') for up to 3 groups.
func batchSample() KernelProgram {
	return KernelProgram{
		Kind:    KernelAggBatch,
		Columns: []Column{{Kind: ColumnInt8}, {Kind: ColumnText}},
		Consts:  []Const{{Class: ClassStr}},
		Regs:    []Class{ClassInt, ClassStr, ClassStr, ClassBool},
		Steps: []Step{
			{Op: EEOP_INNER_VAR, Out: 0, Num: 0},
			{Op: EEOP_INNER_VAR, Out: 1, Num: 1},
			{Op: EEOP_CONST, Out: 2, Num: 0},
			{Op: EEOP_FUNCEXPR_STRICT_2, Fn: FnNe, Out: 3, Args: [2]Reg{1, 2}},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 0},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 1, Args: [2]Reg{0}},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 2, Args: [2]Reg{3}},
			{Op: EEOP_DONE_RETURN},
		},
		Aggs:   []Agg{{Fn: AggCountStar}, {AggSum, ClassInt}, {AggCount, ClassBool}},
		Groups: 3,
	}
}

func TestInterpreterBatch(t *testing.T) {
	st := newState(t, batchSample(), Value{Class: ClassStr, Str: "x"})
	b := NewRowBlock(st.program())
	row := func(group int, a, s Value) {
		b.Set(0, b.Rows, &a)
		b.Set(1, b.Rows, &s)
		b.SetGroup(b.Rows, group)
		b.Rows++
	}
	num := func(n int64) Value { return Value{Class: ClassInt, Int: n} }
	str := func(s string) Value { return Value{Class: ClassStr, Str: s} }
	run := func(first, stop int, want ...[]AggState) {
		t.Helper()
		if s := st.RunBatch(b, first); s != stop {
			t.Errorf("from row %d: stop %d, want %d", first, s, stop)
		}
		for g := range want {
			if got := st.GroupAggs(g); !reflect.DeepEqual(got, want[g]) {
				t.Errorf("group %d: %+v, want %+v", g, got, want[g])
			}
		}
	}
	none := make([]AggState, 3)
	run(0, 0, none, none, none)
	row(2, num(5), str("y"))
	row(0, num(math.MaxInt64), str("x"))
	row(0, num(1), str("x")) // an overflow
	row(2, num(-6), Value{Class: ClassStr, Null: true})
	row(1, Value{Class: ClassInt, Null: true}, str("long enough to be somewhere"))
	first := []AggState{{Count: 1}, {Count: 1, Val: math.MaxInt64}, {Count: 0}}
	run(0, 2, first, none, []AggState{{Count: 1}, {Count: 1, Val: 5}, {Count: 1}})
	run(3, 5, first, []AggState{{Count: 1}, {}, {Count: 1}}, []AggState{{Count: 2}, {Count: 2, Val: -1}, {Count: 1}})

	if b.Group(3) != 2 || b.Group(4) != 1 {
		t.Error("the groups", b.Group(3), b.Group(4))
	}
	if v := b.Value(0, 3, ColumnInt8); !reflect.DeepEqual(v, num(-6)) {
		t.Error("a value", v)
	}
	if v := b.Value(1, 4, ColumnText); !reflect.DeepEqual(v, str("long enough to be somewhere")) {
		t.Error("a string", v)
	}
	b.Columns[0].State[0] = CellRedo
	run(0, 0)
	panics := func(what string, f func()) {
		defer func() {
			if recover() == nil {
				t.Errorf("no panic for %s", what)
			}
		}()
		f()
	}
	panics("a row behind the last", func() { st.RunBatch(b, 6) })
	b.SetGroup(1, 3)
	panics("a group too many", func() { st.RunBatch(b, 0) })
	b.SetGroup(1, -1)
	panics("a negative group", func() { st.RunBatch(b, 0) })
	b.SetGroup(1, 0)
	b.Groups = new(BlockColumn)
	panics("groups somewhere else", func() { st.RunBatch(b, 0) })
	b = NewRowBlock(st.program())
	run(0, 0)
	if b.Clear(); b.Rows != 0 || len(b.Strings) != 0 {
		t.Error("not empty")
	}
}

func TestBatchProgramValidation(t *testing.T) {
	p, err := NewKernelProgram(batchSample())
	if err != nil {
		t.Fatal(err)
	}
	if e, d := p.Functions(); e != 1 || d != 0 {
		t.Errorf("%d, %d functions", e, d)
	}
	if l := p.Layout(); l.Aggs != l.Sel || l.Data != l.Aggs+3*3*aggStateSize {
		t.Errorf("layout %+v", l)
	}
	for name, change := range map[string]func(p *KernelProgram){
		"room for 0 groups":     func(p *KernelProgram) { p.Groups = 0 },
		"room for -1 groups":    func(p *KernelProgram) { p.Groups = -1 },
		"room for 32769 groups": func(p *KernelProgram) { p.Groups = MaxGroups + 1 },
		"1 keys":                func(p *KernelProgram) { p.Keys = []Reg{0} },
		"0 aggregates":          func(p *KernelProgram) { p.Aggs = nil },
		"the rows have passed":  func(p *KernelProgram) { p.Steps[4] = Step{Op: EEOP_QUAL, Args: [2]Reg{3}} },
		"there is no join":      func(p *KernelProgram) { p.Steps[2].Op = EEOP_OUTER_VAR },
		"there is no tuple":     func(p *KernelProgram) { p.Steps[0].Op = EEOP_SCAN_VAR },
		"column 0":              func(p *KernelProgram) { p.Columns[0].Len = 8 },
		"there is no block": func(p *KernelProgram) {
			p.Kind, p.Groups, p.Columns = KernelAgg, 0, []Column{{Len: 8, Align: 8, Kind: ColumnInt8}, {Len: -1, Align: 1, Kind: ColumnText}}
		},
	} {
		bad := batchSample()
		change(&bad)
		if _, err := NewKernelProgram(bad); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
