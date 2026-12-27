package optimizer

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// overlapTrace runs a loop over keys whose bodies wait twice, unless wait is false,
// and notes what they do. The error is that which ends planning.
func overlapTrace(st *planState, keys []any, fail map[int]int, wait bool) (_ string, err error) {
	var trace []string
	defer func() {
		if r := recover(); r != nil {
			err = r.(wrapperFailed).err
		}
	}()
	err = st.overlappedErr(keys, func(i int) error {
		for step := range 3 {
			trace = append(trace, fmt.Sprintf("%d%c", i, 'a'+step))
			if n, ok := fail[i]; ok && n == step {
				return noteFdwError(&stmtCatalog{st: st}, fmt.Errorf("error of %d", i))
			}
			if wait && step < 2 && st.overlap != nil {
				st.overlap.wait(st)
			}
		}
		return nil
	})
	return strings.Join(trace, " "), err
}

func TestOverlappedOrder(t *testing.T) {
	for _, c := range []struct {
		name string
		keys []any
		want string
	}{
		{"three servers", []any{1, 2, 3}, "0a 1a 2a 0b 1b 2b 0c 1c 2c"},
		{"two partitions on a server", []any{1, 2, 1}, "0a 1a 0b 1b 0c 2a 1c 2b 2c"},
		{"one server", []any{1, 1}, "0a 0b 0c 1a 1b 1c"},
		{"one server and local ones", []any{nil, 1, nil}, "0a 0b 0c 1a 1b 1c 2a 2b 2c"},
		{"local ones first", []any{1, nil, 2}, "1a 1b 1c 0a 2a 0b 2b 0c 2c"},
		{"no server", []any{nil, nil}, "0a 0b 0c 1a 1b 1c"},
		{"nothing", nil, ""},
	} {
		if got, err := overlapTrace(&planState{catching: true}, c.keys, nil, true); got != c.want || err != nil {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	ran := 0
	if !(*planState)(nil).overlapped([]any{1, 2}, func(int) bool { ran++; return true }) || ran != 2 {
		t.Errorf("without a planState: %d runs", ran)
	}
}

// Whatever fails at whatever step, the error is that of the plain loop.
func TestOverlappedErrors(t *testing.T) {
	keySets := [][]any{{1, 2, 3, 4}, {1, 2, 1, 2}, {1, nil, 2, 3}, {1, 1, 2, 2}, {nil, 1, 2, nil}}
	for _, keys := range keySets {
		for a := range len(keys) {
			for b := range len(keys) {
				for step := range 9 {
					fail := map[int]int{a: step % 3}
					fail[b] = step / 3
					plain, over := &planState{catching: true}, &planState{catching: true}
					_, want := overlapTrace(plain, make([]any, len(keys)), fail, false)
					trace, got := overlapTrace(over, keys, fail, true)
					if got == nil || got.Error() != want.Error() || over.fdwErr != got || plain.fdwErr != want {
						t.Fatalf("keys %v, fail %v: %v, noted %v; want %v\n%s", keys, fail, got, over.fdwErr, want, trace)
					}
					if over.overlap != nil {
						t.Fatal("the loop is still there")
					}
				}
			}
		}
	}
	// An error noted before the loop stays.
	st := &planState{catching: true, fdwErr: errors.New("before")}
	if _, err := overlapTrace(st, []any{1, 2}, map[int]int{1: 1}, true); err == nil || st.fdwErr.Error() != "before" {
		t.Errorf("%v, noted %v", err, st.fdwErr)
	}
}

// What a relation notes without ending the loop counts as it does in a plain one.
func TestOverlappedNotedErrors(t *testing.T) {
	st := &planState{}
	ok := st.overlapped([]any{1, 2, 3}, func(i int) bool {
		if i != 1 {
			st.overlap.wait(st)
		}
		if st.fdwErr != nil {
			t.Errorf("%d sees %v", i, st.fdwErr)
		}
		st.fdwErr = fmt.Errorf("error of %d", i)
		st.overlap.wait(st)
		return true
	})
	if !ok || st.fdwErr == nil || st.fdwErr.Error() != "error of 0" {
		t.Errorf("%v, %v", ok, st.fdwErr)
	}
}

// A relation that declines before one with an error ends the loop as in a plain one.
func TestOverlappedDeclines(t *testing.T) {
	for _, first := range []int{0, 2} { // which of them is done first
		st := &planState{catching: true}
		if st.overlapped([]any{1, 2, 3}, func(i int) bool {
			if i != first {
				st.overlap.wait(st)
			}
			if i == 2 {
				noteFdwError(&stmtCatalog{st: st}, errors.New("error"))
			}
			return i != 0
		}) || st.fdwErr != nil {
			t.Errorf("first %d: %v", first, st.fdwErr)
		}
	}
}

func TestNoteFdwError(t *testing.T) {
	remote := errors.New("remote")
	for _, c := range []struct {
		name string
		st   planState
		want error
	}{
		{"nobody catches a panic", planState{}, nil},
		{"the first error", planState{catching: true, fdwErr: errors.New("before")}, errors.New("before")},
		{"after a FULL JOIN", planState{catching: true, fdwErr: errFullJoinConditions}, errFullJoinConditions},
		{"in a hashed EXISTS", planState{catching: true, hashedExists: true, fdwErr: errFullJoinConditions}, remote},
	} {
		var raised error
		func() {
			defer func() { errorOfPanic(recover(), &raised) }()
			if err := noteFdwError(&stmtCatalog{st: &c.st}, remote); err != remote {
				t.Errorf("%s: returned %v", c.name, err)
			}
		}()
		if fmt.Sprint(raised) != fmt.Sprint(c.want) {
			t.Errorf("%s: %v, want %v", c.name, raised, c.want)
		}
	}
}

func TestOverlappedEnds(t *testing.T) {
	var unwound []int
	st := &planState{}
	loop := func(end func()) {
		st.overlapped([]any{1, 2, 3}, func(i int) bool {
			defer func() { unwound = append(unwound, i) }()
			st.overlap.wait(st)
			if i == 1 {
				end()
			}
			st.overlap.wait(st)
			return true
		})
	}
	func() {
		defer func() {
			if r := recover(); r != "end" {
				t.Errorf("recovered %v", r)
			}
		}()
		loop(func() { panic("end") })
	}()
	slices.Sort(unwound)
	if !slices.Equal(unwound, []int{0, 1, 2}) || st.overlap != nil {
		t.Errorf("unwound %v, %v", unwound, st.overlap)
	}
}

// A loop in a loop is a plain one that gives up the turn of the outer one, and a
// callback for another query level does not give it up.
func TestOverlappedNested(t *testing.T) {
	var trace []string
	st := &planState{}
	st.overlapped([]any{1, 2}, func(i int) bool {
		return st.overlapped([]any{1, 2}, func(j int) bool {
			trace = append(trace, fmt.Sprintf("%d%d", i, j))
			st.overlap.wait(st)
			return true
		})
	})
	if got := strings.Join(trace, " "); got != "00 10 01 11" {
		t.Errorf("nested: %s", got)
	}

	trace = nil
	st.overlapped([]any{1, 2}, func(i int) bool {
		draft := st.draft
		st.depth++
		trace = append(trace, fmt.Sprintf("%da", i))
		st.overlap.wait(st)
		st.depth--
		st.draft = new(bool)
		trace = append(trace, fmt.Sprintf("%db", i))
		st.overlap.wait(st)
		st.draft = draft
		trace = append(trace, fmt.Sprintf("%dc", i))
		return true
	})
	if got := strings.Join(trace, " "); got != "0a 0b 0c 1a 1b 1c" {
		t.Errorf("another level: %s", got)
	}
}

// Which side of a derived equality is on the left in a statement is decided by the first
// relation that asks (derive), so relations with one between them are not overlapped.
func TestDeriveTogether(t *testing.T) {
	rels := []*RelOptInfo{{Relids: 1}, {Relids: 2}, {Relids: 4}}
	class := func(relids RelSet, id int) *restrictInfo {
		return &restrictInfo{relids: relids, isEquijoin: true, ecID: id}
	}
	for _, c := range []struct {
		keys []any
		ri   *restrictInfo
		want bool
	}{
		{[]any{1, 2, 3}, class(1|4, 0), true},
		{[]any{1, 2, 1}, class(1|4, 0), false},
		{[]any{nil, 2, 3}, class(1|2, 0), true},
		{[]any{1, 2, 3}, class(1|8, 0), false}, // with a table of this server
		{[]any{1, 2, 3}, class(1|2, noEquivClass), false},
		{[]any{1, 2, 3}, nil, false},
	} {
		s := &searchCtx{clauses: &restrictInfoList{all: []*restrictInfo{c.ri}}}
		if got := s.deriveTogether(rels, c.keys); got != c.want {
			t.Errorf("keys %v, %+v: %v", c.keys, c.ri, got)
		}
	}
}

// Reached tells which relations a plain loop had come to.
func TestOverlappedReached(t *testing.T) {
	for _, tc := range []struct {
		fails int
		want  string
	}{{-1, "0+ 1+ 2+ 3+"}, {0, "0+ 1- 2- 3-"}, {1, "0+ 1+ 2- 3-"}, {2, "0+ 1+ 2+ 3-"}, {3, "0+ 1+ 2+ 3+"}} {
		var got []string
		st := &planState{}
		env := &FdwEnv{Cat: &stmtCatalog{st: st}}
		st.overlapped([]any{1, 2, 1, 3}, func(i int) bool {
			env.Reached(func(reached bool) {
				got = append(got, fmt.Sprintf("%d%s", i, map[bool]string{true: "+", false: "-"}[reached]))
			})
			env.Wait()
			return i != tc.fails
		})
		slices.Sort(got)
		// A relation that was not begun does not ask.
		want := slices.DeleteFunc(strings.Fields(tc.want), func(w string) bool { return !slices.Contains(got, w) && w[1] == '-' })
		if !slices.Equal(got, want) {
			t.Errorf("%d fails: %v, want %v", tc.fails, got, want)
		}
	}
}

// TestOverlappedReachedPanic: the answers of Reached are given too if a relation ends the
// loop by a panic that is not the wrapper's, as a cancel request does.
func TestOverlappedReachedPanic(t *testing.T) {
	var got []string
	st := &planState{}
	env := &FdwEnv{Cat: &stmtCatalog{st: st}}
	func() {
		defer func() {
			if r := recover(); r != "canceled" {
				t.Errorf("recovered %v", r)
			}
		}()
		st.overlapped([]any{1, 2, 3}, func(i int) bool {
			env.Reached(func(reached bool) { got = append(got, fmt.Sprint(i, reached)) })
			env.Wait()
			if i == 1 {
				panic("canceled")
			}
			return true
		})
	}()
	slices.Sort(got)
	if want := []string{"0 true", "1 true", "2 false"}; !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}
