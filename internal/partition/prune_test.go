package partition

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

func matching(t *testing.T, d *Desc, steps []Step) string {
	t.Helper()
	in, err := d.Matching(nil, steps, func(_ int, a *Arg) (Arg, error) { return *a, nil })
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i, p := range d.Parts {
		if in[i] {
			out = append(out, p.Name)
		}
	}
	return strings.Join(out, " ")
}

func on(key int, op Cmp, v Value) Clause { return Clause{Key: key, Op: op, Arg: Arg{Value: v}} }

// both adds the steps for clauses that all hold, and returns the last one.
func (s *StepList) both(nullKeys, notNullKeys uint32, clauses ...Clause) int {
	byKey := make([][]Clause, len(s.Key.Cols))
	for _, c := range clauses {
		byKey[c.Key] = append(byKey[c.Key], c)
	}
	steps := s.AddClauses(byKey, nullKeys, notNullKeys)
	if len(steps) == 0 {
		return -1
	}
	if len(steps) > 1 {
		return s.AddCombine(Intersect, steps)
	}
	return steps[0]
}

func TestPruneKnownCases(t *testing.T) {
	ranges := table(t, Range, []KeyCol{intCol()}, rng(vals(lo), vals(n(1))), rng(vals(n(1)), vals(n(10))), rng(vals(n(15)), vals(n(20))), def())
	two := table(t, Range, []KeyCol{intCol(), intCol()},
		rng(vals(n(1), n(1)), vals(n(5), n(3))), rng(vals(n(5), n(3)), vals(n(5), n(9))), rng(vals(n(5), n(9)), vals(n(5), hi)), rng(vals(n(8), lo), vals(hi, hi)), def())
	lists := table(t, List, []KeyCol{intCol()}, list(n(1), n(2)), list(n(3), null), def())
	hashes := table(t, Hash, []KeyCol{intCol(), intCol()}, mod(2, 0), mod(2, 1))
	for _, c := range []struct {
		name        string
		d           *Desc
		null, notNl uint32
		clauses     []Clause
		want        string
	}{
		{"below all", ranges, 0, 0, []Clause{on(0, CmpLT, n(0))}, "p0"},
		{"up to a bound", ranges, 0, 0, []Clause{on(0, CmpLT, n(1))}, "p0"},
		{"with a bound", ranges, 0, 0, []Clause{on(0, CmpLE, n(1))}, "p0 p1"},
		{"in a gap", ranges, 0, 0, []Clause{on(0, CmpEq, n(12))}, "p3"},
		{"between", ranges, 0, 0, []Clause{on(0, CmpGE, n(2)), on(0, CmpLT, n(9))}, "p1"},
		{"nothing between", ranges, 0, 0, []Clause{on(0, CmpGT, n(9)), on(0, CmpLT, n(2))}, "p1"},
		{"NULL has no comparison", ranges, 0, 0, []Clause{on(0, CmpEq, null)}, ""},
		{"IS NULL in a range", ranges, 1, 0, nil, "p3"},
		{"a prefix", two, 0, 0, []Clause{on(0, CmpEq, n(5))}, "p0 p1 p2 p4"},
		{"greater than a prefix", two, 0, 0, []Clause{on(0, CmpGT, n(5))}, "p3 p4"},
		{"less than a prefix", two, 0, 0, []Clause{on(0, CmpLT, n(5))}, "p0 p4"},
		{"both columns", two, 0, 0, []Clause{on(0, CmpEq, n(5)), on(1, CmpEq, n(4))}, "p1"},
		{"only the second column", two, 0, 0, []Clause{on(1, CmpEq, n(4))}, "p0 p1 p2 p3 p4"},
		// PostgreSQL 18.3 leaves the default partition out.
		{"beyond (5, MAXVALUE)", two, 0, 0, []Clause{on(0, CmpEq, n(6)), on(1, CmpLT, n(7))}, "p4"},
		{"list", lists, 0, 0, []Clause{on(0, CmpEq, n(3))}, "p1"},
		{"no list", lists, 0, 0, []Clause{on(0, CmpEq, n(7))}, "p2"},
		{"<> of a list", lists, 0, 0, []Clause{{Key: 0, Op: CmpEq, Ne: true, Arg: Arg{Value: n(1)}}}, "p0 p1 p2"},
		{"IS NULL of a list", lists, 1, 0, nil, "p1"},
		{"IS NOT NULL of a list", lists, 0, 1, nil, "p0 p1 p2"},
		{"half a hash key", hashes, 0, 0, []Clause{on(0, CmpEq, n(1))}, "p0 p1"},
		{"no order in a hash", hashes, 0, 0, []Clause{on(0, CmpLT, n(1)), on(1, CmpLT, n(1))}, "p0 p1"},
	} {
		s := StepList{Key: c.d.Key}
		s.both(c.null, c.notNl, c.clauses...)
		if got := matching(t, c.d, s.Steps); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}

	// a IS NOT NULL AND (a > 20 OR a > 21), with a gap at the upper end:
	// PostgreSQL 18.3 finds nothing.
	s := StepList{Key: ranges.Key}
	or := s.AddCombine(Union, []int{s.both(0, 0, on(0, CmpGT, n(20))), s.both(0, 0, on(0, CmpGT, n(21)))})
	s.AddCombine(Intersect, []int{or, s.both(0, 1)})
	if got := matching(t, ranges, s.Steps); got != "p3" {
		t.Errorf("IS NOT NULL with a gap at the end: %s", got)
	}
}

// TestPruneLosesNoKey takes random clauses over random tables: the partition of
// every key that satisfies them must be among the matching ones.
func TestPruneLosesNoKey(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	const top = 7
	holds := func(c Clause, key []Value) bool {
		v := key[c.Key]
		if v.Kind == Null || c.Arg.Value.Kind == Null {
			return false
		}
		d := v.Int - c.Arg.Value.Int
		switch c.Op {
		case CmpLT:
			return d < 0
		case CmpLE:
			return d <= 0
		case CmpGE:
			return d >= 0
		case CmpGT:
			return d > 0
		}
		return c.Ne != (d == 0)
	}
	pruned := 0
	for round := range 6000 {
		cols := []KeyCol{intCol(), intCol()}
		var bounds []*Bound
		strategy := Strategy(0)
		switch round % 3 {
		case 0:
			strategy = Range
			point := func() []Value {
				p := vals(n(r.Int63n(top)), n(r.Int63n(top)))
				if x := r.Intn(8); x == 0 {
					p[1] = lo
				} else if x == 1 {
					p[1] = hi
				}
				return p
			}
			k := &Key{Strategy: Range, Cols: cols}
			var points [][]Value
			for range 2 + r.Intn(5) {
				points = append(points, point())
			}
			slices.SortFunc(points, func(a, b []Value) int { c, _ := k.CompareLower(nil, a, b); return c })
			points = slices.CompactFunc(points, func(a, b []Value) bool { c, _ := k.CompareLower(nil, a, b); return c == 0 })
			for i := 0; i+1 < len(points); i++ {
				if r.Intn(4) > 0 {
					bounds = append(bounds, rng(points[i], points[i+1]))
				}
			}
		case 1:
			strategy, cols = List, cols[:1]
			in := make([][]Value, 3)
			for v := range int64(top + 1) {
				at := r.Intn(4)
				if at < 3 && v == top {
					in[at] = append(in[at], null)
				} else if at < 3 {
					in[at] = append(in[at], n(v))
				}
			}
			for _, vs := range in {
				if len(vs) > 0 {
					bounds = append(bounds, list(vs...))
				}
			}
		case 2:
			strategy = Hash
			bounds = []*Bound{mod(2, 0), mod(4, 1), mod(4, 3)}
		}
		if strategy != Hash && r.Intn(2) == 0 || len(bounds) == 0 {
			if strategy == Hash {
				continue
			}
			bounds = append(bounds, def())
		}
		d := table(t, strategy, cols, bounds...)

		s := StepList{Key: d.Key}
		type arm struct {
			clauses     []Clause
			null, notNl uint32
		}
		arms := make([]arm, 1+r.Intn(2))
		var ids []int
		for i := range arms {
			a := &arms[i]
			for range 1 + r.Intn(3) {
				k := r.Intn(len(cols))
				if x := r.Intn(12); x == 0 {
					a.null |= 1 << k
				} else if x == 1 {
					a.notNl |= 1 << k
				} else {
					c := on(k, Cmp(1+r.Intn(5)), n(r.Int63n(top)))
					if r.Intn(2) == 0 || strategy == Hash {
						c.Op = CmpEq
						c.Ne = strategy == List && r.Intn(3) == 0
					}
					a.clauses = append(a.clauses, c)
				}
			}
			for k := range cols {
				compared := slices.ContainsFunc(a.clauses, func(c Clause) bool { return c.Key == k })
				if compared || a.notNl&(1<<k) != 0 {
					a.null &^= 1 << k // the caller finds the contradiction
				}
			}
			id := s.both(a.null, a.notNl, a.clauses...)
			if id < 0 {
				id = s.AddCombine(Union, nil)
			}
			ids = append(ids, id)
		}
		if len(ids) > 1 {
			s.AddCombine(Union, ids)
		}
		in := " " + matching(t, d, s.Steps) + " "
		if strings.Count(in, "p") < len(d.Parts) {
			pruned++
		}
		key := make([]Value, len(cols))
		var try func(i int)
		try = func(i int) {
			if i < len(key) {
				for v := range int64(top + 1) {
					key[i] = n(v)
					if v == top {
						key[i] = null
					}
					try(i + 1)
				}
				return
			}
			if !slices.ContainsFunc(arms, func(a arm) bool {
				for k := range key {
					bit, isNull := uint32(1)<<k, key[k].Kind == Null
					if a.null&bit != 0 && !isNull || a.notNl&bit != 0 && isNull {
						return false
					}
				}
				return !slices.ContainsFunc(a.clauses, func(c Clause) bool { return !holds(c, key) })
			}) {
				return
			}
			if p := route(d, key...); p != "-" && !strings.Contains(in, " "+p+" ") {
				t.Fatalf("round %d: %s of key %v is not in%s\n%s\n%+v", round, p, key, in, describeBounds(d), arms)
			}
		}
		try(0)
	}
	if pruned < 1000 {
		t.Errorf("only %d rounds left out a partition", pruned)
	}
}

func describeBounds(d *Desc) string {
	var out []string
	for i, p := range d.Parts {
		out = append(out, fmt.Sprintf("%s %+v", p.Name, *d.Spec(i)))
	}
	return strings.Join(out, "\n")
}
