package executor

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// TestSortBoundKeepsTheOrder compares a sort whose reader takes only n rows
// with the first n rows of the whole one, in every way the sort stores rows.
// Column 2 is the position in the input: equal rows must stay in order.
func TestSortBoundKeepsTheOrder(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	var rows []Row
	for i := range 3000 {
		k := NewStringDatum(fmt.Sprint(rng.Intn(400)))
		if i%97 == 0 {
			k = NullDatum
		}
		rows = append(rows, Row{k, NewIntDatum(int64(rng.Intn(5))), NewIntDatum(int64(i))})
	}
	col := func(i int, typ string) optimizer.Expr {
		return &optimizer.ColumnRef{Index: i, Type: catalog.Type{Name: typ}}
	}
	plan := &optimizer.Sort{Keys: []optimizer.SortKey{
		{Expr: col(1, "int4"), Desc: true},
		{Expr: col(0, "text"), NullsFirst: true},
	}}
	run := func(bound int64, prepare func(*sortOp)) ([]int64, string) {
		t.Helper()
		s := newSortOp(plan, &fakeBorrowSource{rows: rows})
		if prepare != nil {
			prepare(s)
		}
		setTupleBound(s, bound)
		ctx := &Context{Ctx: context.Background()}
		if err := s.Open(ctx); err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var out []int64
		for bound < 0 || int64(len(out)) < bound {
			slot, err := s.Next()
			if err == EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, slot.Get(2).Int)
		}
		return out, ctx.SortStats[plan].Method
	}
	all, _ := run(-1, nil)
	// A merge of spilled chunks does not keep the order of equal rows.
	sameKeys := func(a, b int64) bool {
		return rows[a][1].Int == rows[b][1].Int && rows[a][0].IsNull() == rows[b][0].IsNull() &&
			(rows[a][0].IsNull() || rows[a][0].StringValue() == rows[b][0].StringValue())
	}
	for _, n := range []int64{1, 2, 31, 100, 1400, 1500, 2999, 3000, 5000} {
		want := all[:min(n, 3000)]
		for name, prepare := range map[string]func(*sortOp){
			"plain":   nil,
			"live":    func(s *sortOp) { s.live = []bool{true, true, true} },
			"compact": func(s *sortOp) { s.live, s.compactOut = []bool{true, true, true}, true },
			"tids":    func(s *sortOp) { s.wantCTIDs = true },
			"spill":   func(s *sortOp) { s.chunkLimitBytes = 20000 },
		} {
			got, method := run(n, prepare)
			if name == "spill" {
				if !slices.EqualFunc(got, want, sameKeys) {
					t.Errorf("%s, bound %d: keys differ from the whole sort", name, n)
				}
				continue
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, bound %d: rows differ from the whole sort", name, n)
			}
			wantMethod := "quicksort"
			if 2*n < 3000 { // tuplesort has its heap beyond 2 * bound rows
				wantMethod = "top-N heapsort"
			}
			if method != wantMethod {
				t.Errorf("%s, bound %d: Sort Method %q, want %q", name, n, method, wantMethod)
			}
		}
	}
}

// TestIncrementalSortBound does the same for a sort by groups.
func TestIncrementalSortBound(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	var rows []Row
	for i := range 2000 {
		rows = append(rows, Row{NewIntDatum(int64(i / 700)), NewIntDatum(int64(rng.Intn(50))), NewIntDatum(int64(i))})
	}
	keys := []optimizer.SortKey{{Expr: deformCol(0)}, {Expr: deformCol(1)}}
	run := func(bound int64) []int64 {
		t.Helper()
		s := newIncrementalSortOp(&fakeBorrowSource{rows: rows}, nil, keys, 1)
		setTupleBound(s, bound)
		if err := s.Open(&Context{Ctx: context.Background()}); err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var out []int64
		for bound < 0 || int64(len(out)) < bound {
			slot, err := s.Next()
			if err == EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, slot.Get(2).Int)
		}
		return out
	}
	all := run(-1)
	for _, n := range []int64{1, 40, 350, 699, 700, 701, 1500, 2000, 9000} {
		if got, want := run(n), all[:min(n, 2000)]; !slices.Equal(got, want) {
			t.Errorf("bound %d: rows differ from the whole sort", n)
		}
	}
}
