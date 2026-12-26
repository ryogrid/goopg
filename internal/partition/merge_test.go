package partition

import (
	"fmt"
	"math/rand"
	"testing"
)

func mergeOf(t *testing.T, a, b *Desc, j Join, emptyA, emptyB map[int]bool) (*BoundInfo, [][2]int) {
	t.Helper()
	side := func(d *Desc, empty map[int]bool) Side {
		return Side{d.Bounds, len(d.Parts), func(i int) bool { return empty[i] }}
	}
	info, pairs, err := a.Key.Merge(nil, side(a, emptyA), side(b, emptyB), j)
	if err != nil {
		t.Fatal(err)
	}
	return info, pairs
}

func TestMerge(t *testing.T) {
	one := []KeyCol{intCol()}
	r := func(b ...*Bound) *Desc { return table(t, Range, one, b...) }
	l := func(b ...*Bound) *Desc { return table(t, List, one, b...) }
	to := func(a, b int64) *Bound { return rng(vals(n(a)), vals(n(b))) }
	for _, c := range []struct {
		a, b *Desc
		join Join
		want string
	}{
		{r(to(0, 10), to(10, 20)), r(to(0, 10)), Inner, "[[0 0]]"},
		{r(to(0, 10), to(10, 20)), r(to(0, 10)), Left, "[[0 0] [1 -1]]"},
		{r(to(0, 10)), r(to(0, 10), to(10, 20)), Full, "[[0 0] [-1 1]]"},
		{r(to(0, 10), to(10, 20)), r(to(0, 15), to(15, 20)), Inner, "[]"},
		{r(to(0, 10), to(10, 20)), r(to(2, 8), to(12, 30)), Full, "[[0 0] [1 1]]"},
		{r(to(0, 10), def()), r(to(0, 10), to(10, 20)), Inner, "[[0 0] [1 1]]"},
		{r(to(0, 10), def()), r(to(0, 5), to(10, 20)), Inner, "[[0 0] [1 1]]"},
		{r(to(0, 5), def()), r(to(0, 10)), Inner, "[]"},
		{r(to(0, 10), def()), r(to(0, 10), def()), Left, "[[0 0] [1 1]]"},
		{r(to(0, 10)), r(to(20, 30)), Inner, "[]"},
		{l(list(n(1), n(2)), list(n(3))), l(list(n(2), n(5)), list(n(3), null)), Inner, "[[0 0] [1 1]]"},
		{l(list(n(1), n(2))), l(list(n(1)), list(n(2))), Inner, "[]"},
		{l(list(n(1), null)), l(list(n(1)), list(null)), Full, "[[0 0] [-1 1]]"},
		{l(list(n(1), n(4))), l(list(n(2), n(4))), Full, "[[0 0]]"},
	} {
		if _, got := mergeOf(t, c.a, c.b, c.join, nil, nil); fmt.Sprint(got) != c.want {
			t.Errorf("%s and %s, join %d: got %v, want %s", describeBounds(c.a), describeBounds(c.b), c.join, got, c.want)
		}
	}
}

// TestMergeKeepsPartners looks up random keys: the partitions of the two sides
// that have a key are in one pair, which the merged bounds find.
func TestMergeKeepsPartners(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	merged := map[string]int{}
	for round := 0; round < 8000; round++ {
		st, cols := Range, []KeyCol{intCol()}
		switch {
		case round%3 == 0:
			st = List
		case round%7 == 0:
			cols = append(cols, intCol())
		}
		random := func() *Desc {
			d := table(t, st, cols)
			var bounds []*Bound
			for range 1 + r.Intn(5) {
				b := list()
				if st == Range {
					b = rng(nil, nil)
					for range cols {
						from := r.Intn(9)
						b.Lower, b.Upper = append(b.Lower, n(int64(from))), append(b.Upper, n(int64(from+1+r.Intn(3))))
					}
				} else {
					for range 1 + r.Intn(3) {
						b.Values = append(b.Values, n(int64(r.Intn(8))))
					}
					if r.Intn(8) == 0 {
						b.Values = append(b.Values, null)
					}
				}
				if r.Intn(8) == 0 {
					b = def()
				}
				if CheckNewBound(nil, d, "n", b) == nil {
					bounds = append(bounds, b)
					d = table(t, st, cols, bounds...)
				}
			}
			return d
		}
		a, b := random(), random()
		if len(a.Parts) == 0 || len(b.Parts) == 0 {
			continue
		}
		if r.Intn(3) == 0 { // like the other, but for one partition
			var bounds []*Bound
			for i := range a.Parts {
				if i > 0 || len(a.Parts) == 1 {
					bounds = append(bounds, a.Spec(i))
				}
			}
			b = table(t, st, cols, bounds...)
		}
		emptyA, emptyB := map[int]bool{r.Intn(20): true}, map[int]bool{r.Intn(20): true}
		for _, join := range []Join{Inner, Left, Full} {
			info, pairs := mergeOf(t, a, b, join, emptyA, emptyB)
			if info == nil {
				continue
			}
			merged[fmt.Sprint(st, join)]++
			fail := func(what string, key []Value) {
				t.Fatalf("%s: key %v, join %d of %s (empty %v) and %s (empty %v): pairs %v, bounds %+v", what, key, join,
					describeBounds(a), emptyA, describeBounds(b), emptyB, pairs, info)
			}
			pairOf := func(side, i int) int {
				at := -1
				for p, pair := range pairs {
					if pair[side] == i {
						if at >= 0 {
							fail("two partners", nil)
						}
						at = p
					}
				}
				return at
			}
			joined := &Desc{Key: a.Key, Bounds: info, specs: make([]*Bound, len(pairs))}
			for v := int64(-1); v < 12; v++ {
				for w := int64(-1); w < 12; w++ {
					key := vals(n(v), n(w))[:len(cols)]
					if v == 11 && st == List {
						key = vals(null)
					} else if len(cols) == 1 && w > -1 {
						break
					}
					i, _ := a.Route(nil, key)
					j, _ := b.Route(nil, key)
					has := [2]bool{i >= 0 && !emptyA[i], j >= 0 && !emptyB[j]}
					p, q := -1, -1
					if has[0] {
						p = pairOf(0, i)
					}
					if has[1] {
						q = pairOf(1, j)
					}
					found, _ := joined.Route(nil, key)
					isNull := key[0].Kind == Null
					switch {
					case has[0] && has[1] && !isNull && (p != q || p < 0 || found != p):
						fail("not joined", key)
					case has[0] && !has[1] && join != Inner && (p < 0 || !isNull && found != p):
						fail("outer row lost", key)
					case has[1] && !has[0] && join == Full && (q < 0 || !isNull && found != q):
						fail("inner row lost", key)
					case isNull && (has[0] && join != Inner && p < 0 || has[1] && join == Full && q < 0):
						fail("null lost", key)
					}
				}
			}
		}
	}
	for _, st := range []Strategy{Range, List} {
		for _, join := range []Join{Inner, Left, Full} {
			if merged[fmt.Sprint(st, join)] < 500 {
				t.Errorf("too few merges to say something: %v", merged)
			}
		}
	}
	t.Log(merged)
}
