package jit

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// groupSample is count(*), sum(a) GROUP BY s, a::numeric, with room for groups groups.
func groupSample(groups int) KernelProgram {
	return KernelProgram{
		Kind:    KernelAgg,
		Columns: []Column{{Len: 8, Align: 8, Kind: ColumnInt8}, {Len: -1, Align: 1, Kind: ColumnText}},
		Regs:    []Class{ClassInt, ClassStr, ClassDec},
		Steps: []Step{
			{Op: EEOP_SCAN_FETCHSOME, Num: 2},
			{Op: EEOP_SCAN_VAR, Out: 0, Num: 0},
			{Op: EEOP_SCAN_VAR, Out: 1, Num: 1},
			{Op: EEOP_FUNCEXPR_STRICT_1, Fn: FnIntToDec, Out: 2, Args: [2]Reg{0}},
			{Op: EEOP_GROUP_LOOKUP},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 0},
			{Op: EEOP_AGG_PLAIN_TRANS, Num: 1, Args: [2]Reg{0}},
			{Op: EEOP_DONE_RETURN},
		},
		Aggs:   []Agg{{Fn: AggCountStar}, {AggSum, ClassInt}},
		Keys:   []Reg{1, 2},
		Groups: groups,
	}
}

func groupTuple(a int64, s string) tuple {
	return tuple{data: append(binary.LittleEndian.AppendUint64(nil, uint64(a)), short(s)...)}
}

func TestInterpreterGroups(t *testing.T) {
	st := newState(t, groupSample(4))
	const long1, long2 = "a string of 25 characters", "a string of 25 characterz"
	page, rows := pageOf(2, groupTuple(5, "R"), groupTuple(5, "R"), groupTuple(5, long1), groupTuple(5, long2), groupTuple(5, "R\x00"),
		groupTuple(5, long1), groupTuple(6, "R"), tuple{bitmap: []byte{0}}, groupTuple(5, "R"), groupTuple(7, ""))
	run := func(first, stop, passed int, unknown bool) {
		t.Helper()
		s, n := st.RunAgg(page, unsafe.Pointer(&rows[0]), first, len(rows))
		if s != stop || n != passed || st.UnknownKey() != unknown {
			t.Fatalf("from row %d: stop %d, %d passed, unknown %v, want %d, %d, %v", first, s, n, st.UnknownKey(), stop, passed, unknown)
		}
	}
	add := func(group int, want bool) {
		t.Helper()
		if got := st.AddKey(page, group); got != want || st.UnknownKey() == want {
			t.Fatalf("group %d was added: %v", group, got)
		}
	}
	for range 2 {
		run(0, 0, 0, true)
		add(0, true)
		run(0, 2, 2, true)
		run(2, 2, 0, true) // the caller can ask again
		add(1, true)
		run(3, 3, 0, true)
		add(3, true)
		run(3, 4, 1, true)
		run(5, 6, 1, true)
		add(0, true) // another key of the group 0
		run(6, 7, 1, true)
		add(2, false) // the table is full
		run(8, 9, 1, true)
		want := [][]AggState{{{Count: 4}, {Count: 4, Val: 21}}, {{Count: 1}, {Count: 1, Val: 5}}, make([]AggState, 2), {{Count: 1}, {Count: 1, Val: 5}}}
		for g := range want {
			if got := st.GroupAggs(g); !slices.Equal(got, want[g]) {
				t.Errorf("group %d: %+v, want %+v", g, got, want[g])
			}
		}
		st.ForgetKeys()
		if l := st.layout; st.UnknownKey() || len(bytes.Trim(st.block[l.Groups.Index:l.Groups.Keys], "\x00")) > 0 || len(bytes.Trim(st.block[l.Aggs:l.Data], "\x00")) > 0 {
			t.Fatal("something is left of the groups")
		}
	}
}

// All keys are found again, whatever their hash is, until there is no room for them.
func TestGroupTable(t *testing.T) {
	const groups = 256
	st := newState(t, groupSample(groups))
	for i := range 2 * groups {
		size := i % 100
		page, rows := pageOf(2, groupTuple(int64(i/7), strings.Repeat(fmt.Sprint(i%10), size)))
		run := func() int {
			stop, _ := st.RunAgg(page, unsafe.Pointer(&rows[0]), 0, 1)
			return stop
		}
		if run() != 0 {
			t.Fatalf("key %d was known", i)
		}
		used := st.table
		if room := used.keys < groups && (size <= 8 || used.strings+size <= groupStringBytes*groups); st.AddKey(page, i%groups) != room {
			t.Fatalf("key %d: there is room: %v, %+v", i, room, used)
		} else if !room && st.table != used {
			t.Fatalf("key %d has changed the table", i)
		} else if room && run() != 1 {
			t.Fatalf("key %d was not found", i)
		}
	}
	if st.table.keys != groups {
		t.Errorf("%+v", st.table)
	}
}

func TestGroupProgramValidation(t *testing.T) {
	p, err := NewKernelProgram(groupSample(16))
	if err != nil {
		t.Fatal(err)
	}
	if e, d := p.Functions(); e != 3 || d != 1 {
		t.Errorf("%d, %d functions", e, d)
	}
	keys := map[string]bool{p.Key(): true}
	for _, change := range []func(p *KernelProgram){
		func(p *KernelProgram) { p.Groups = 32 },
		func(p *KernelProgram) { p.Keys = []Reg{2, 1} },
		func(p *KernelProgram) { p.Keys = []Reg{1} },
		func(p *KernelProgram) { p.Keys, p.Aggs, p.Steps = []Reg{1}, nil, slices.Delete(p.Steps, 5, 7) },
	} {
		other := groupSample(16)
		change(&other)
		q, err := NewKernelProgram(other)
		if err != nil || keys[q.Key()] {
			t.Error("the same key", err)
			continue
		}
		keys[q.Key()] = true
	}
	for name, change := range map[string]func(p *KernelProgram){
		"0 keys":                func(p *KernelProgram) { p.Keys = nil },
		"17 keys":               func(p *KernelProgram) { p.Keys = make([]Reg, MaxKeys+1) },
		"room for 0 groups":     func(p *KernelProgram) { p.Groups = 0 },
		"room for 24 groups":    func(p *KernelProgram) { p.Groups = 24 },
		"room for 65536 groups": func(p *KernelProgram) { p.Groups = 2 * MaxGroups },
		"key 1 is register 9":   func(p *KernelProgram) { p.Keys[1] = 9 },
		"key 0 is not a column": func(p *KernelProgram) { p.Steps[1] = Step{Op: EEOP_ASSIGN_TMP, Out: 1, Args: [2]Reg{1}} },
		"key 1 is not set":      func(p *KernelProgram) { p.Steps[3], p.Steps[4] = p.Steps[4], p.Steps[3] },
		"late":                  func(p *KernelProgram) { p.Steps[4], p.Steps[5] = p.Steps[5], p.Steps[4] },
		"another lookup":        func(p *KernelProgram) { p.Steps = slices.Insert(p.Steps, 5, p.Steps[4]) },
		"keys without a lookup": func(p *KernelProgram) { p.Steps = slices.Delete(p.Steps, 4, 5) },
	} {
		bad := groupSample(16)
		change(&bad)
		if _, err := NewKernelProgram(bad); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	scan := groupSample(16)
	scan.Kind, scan.Aggs, scan.Steps = KernelScan, nil, slices.Delete(scan.Steps, 4, 7)
	if _, err := NewKernelProgram(scan); err == nil {
		t.Error("a scan with keys")
	}
}
