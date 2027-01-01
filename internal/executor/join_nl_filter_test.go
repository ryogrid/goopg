package executor

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// nlFilterCase is a nested loop to run with and without its nlFilter.
type nlFilterCase struct {
	plan         optimizer.Join
	outer, inner []Row
	workMem      int64
	limit        int    // stop after so many rows, 0 for all
	analyze      bool   // with the counters of EXPLAIN ANALYZE
	next         func() // called before each row, if set
}

// run returns all that can be seen of the join, and whether the filter, or a kernel for
// it if withJit is set, was used.
func (c *nlFilterCase) run(t *testing.T, withJit bool) (seen []string, used bool) {
	t.Helper()
	ctx := &Context{WorkMem: c.workMem}
	if withJit {
		ctx.jit = jit.New(jit.PGJIT_PERFORM | jit.PGJIT_EXPR | jit.PGJIT_DEFORM)
		defer ctx.EndJit()
	}
	left := &rowsOp{rows: c.outer, schema: nlFilterSchema(&c.plan, 0)}
	child := newCountingOp(c.inner, nlFilterSchema(&c.plan, 2))
	var right Operator = newMaterializeOp(child)
	st := &nodeStats{}
	if c.analyze {
		right = &instrumentedOp{inner: right, stats: st}
	}
	plan := c.plan
	plan.Left, plan.Right = valuesNode(0), &optimizer.Materialize{Child: valuesNode(0)}
	o := newJoinOp(&plan, left, right)
	var removed int64
	if c.analyze {
		o.setJoinFilterRemoveCounter(&removed)
	}
	if err := o.Open(ctx); err != nil {
		t.Fatal(err)
	}
	for c.limit == 0 || len(seen) < c.limit {
		if c.next != nil {
			c.next()
		}
		slot, err := o.Next()
		if err == EOF {
			break
		}
		if err != nil {
			seen = append(seen, "ERROR "+err.Error())
			break
		}
		row := ""
		for i := range slot.Width() {
			d := slot.Get(i)
			if d.IsNull() {
				row += "NULL|"
			} else {
				row += datumToString(d) + "|"
			}
		}
		seen = append(seen, row)
	}
	if f := o.nlStream.filter; f != nil {
		used = len(f.keys) > 0
	}
	if j := o.nlStream.jit; j != nil {
		used = j.rows > 0 && !j.off
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	return append(seen, fmt.Sprintf("child read %d, removed %d, inner rows %d, loops %d", child.nexts, removed, st.rowsOut, st.loops)), used
}

func (c *nlFilterCase) compare(t *testing.T, withJit bool) (used bool) {
	t.Helper()
	defer func(old bool) { nlFilterDisabled = old }(nlFilterDisabled)
	nlFilterDisabled = withJit
	got, used := c.run(t, withJit)
	nlFilterDisabled = true
	want, _ := c.run(t, false)
	if !slices.Equal(got, want) {
		i := 0
		for i < len(got) && i < len(want) && got[i] == want[i] {
			i++
		}
		t.Fatalf("%v join on %v of %d and %d rows: line %d of %d, %d\n got %q\nwant %q", c.plan.Type, c.plan.Predicate,
			len(c.outer), len(c.inner), i, len(got), len(want), got[i:min(i+3, len(got))], want[i:min(i+3, len(want))])
	}
	return used
}

// nlFilterSchema gives the two columns of a side the types that the predicate has for them.
func nlFilterSchema(p *optimizer.Join, from int) optimizer.Schema {
	s := batchSchema("c", 2)
	optimizer.WalkExprTree(p.Predicate, func(e optimizer.Expr) {
		if c, ok := e.(*optimizer.ColumnRef); ok && c.Index >= from && c.Index < from+2 {
			s[c.Index-from].Type = c.Type
		}
	})
	return s
}

func nlFilterCol(i int, typ string, mod int) *optimizer.ColumnRef {
	t := catalog.Type{Name: typ}
	if mod > 0 {
		t.Args = []int64{int64(mod)}
	}
	return &optimizer.ColumnRef{Index: i, Type: t}
}

func binary2(op parser.OpCode, l, r optimizer.Expr) optimizer.Expr {
	return &optimizer.BinaryOp{Op: op, Left: l, Right: r}
}

// TestNLFilterAgrees runs random joins of all kinds with and without the filter: the rows
// and their order, the error that ends the join, what was read of the inner side, and the
// counts of EXPLAIN ANALYZE have to be the same.
func TestNLFilterAgrees(t *testing.T) { testNLJoins(t, false, false) }

// The same joins with a kernel, which has no part in the first pairs.
func TestNLJitAgrees(t *testing.T) {
	useJoinKernels(t, 70)
	testNLJoins(t, true, false)
}

// The same with a kernel that is ready only after some rows.
func TestNLJitComesLate(t *testing.T) {
	useJoinKernels(t, 70)
	testNLJoins(t, true, true)
}

func testNLJoins(t *testing.T, withJit, late bool) {
	rng := rand.New(rand.NewSource(1))
	dec := func(m int64, scale int16) Datum { return Datum{Kind: KindNumeric, Int: m, Scale: scale} }
	pick := func(vals ...Datum) func() Datum { return func() Datum { return vals[rng.Intn(len(vals))] } }
	number := func(n int) func() Datum { return func() Datum { return NewIntDatum(int64(rng.Intn(n))) } }
	text := func(n int, pads ...string) func() Datum {
		return func() Datum {
			return NewStringDatum(fmt.Sprintf("AAAAAAAA%04d%s", rng.Intn(n), pads[rng.Intn(len(pads))]))
		}
	}
	keys := []struct {
		name, outer, inner string
		mods               [2]int
		outerVal, innerVal func() Datum
		used               bool // the filter has to be used in one of the joins
	}{
		{"int", "int4", "int8", [2]int{}, number(500), number(500), true},
		{"few ints", "int4", "int4", [2]int{}, number(3), number(3), true},
		{"text", "text", "varchar", [2]int{}, text(400, ""), text(400, ""), true},
		{"bpchar", "bpchar", "bpchar", [2]int{16, 14}, text(400, "    "), text(400, "  "), true},
		{"bpchar and text", "bpchar", "text", [2]int{16, 0}, text(300, "  "), text(300, " ", ""), true},
		{"odd strings", "text", "text", [2]int{},
			pick(NewStringDatum(""), NewStringDatum("0/1"), NewStringDatum("(1)"), NewStringDatum("{1}"), NewStringDatum("12345678-1234-1234-1234-123456789abc")),
			pick(NewStringDatum(""), NewStringDatum("0/01"), NewStringDatum("(1 )"), NewStringDatum("{1}"), NewStringDatum("12345678-1234-1234-1234-123456789ABC")), true},
		{"numeric", "numeric", "numeric", [2]int{}, pick(dec(10, 1), dec(100, 2), dec(-5, 1), dec(0, 3), dec(1<<62, 0)),
			pick(dec(1, 0), dec(-50, 2), dec(0, 0), dec(7, 0), dec(1<<61, 0), dec(3, 9), dec(4, 2), dec(5, 5)), true},
		{"numeric and int", "numeric", "int4", [2]int{}, pick(dec(10, 1), dec(2000, 2), dec(25, 1), dec(300, 0)), number(320), true},
		{"mixed numbers", "numeric", "numeric", [2]int{}, pick(dec(10, 1), NewIntDatum(20)), pick(dec(200, 1), NewIntDatum(1), NewIntDatum(3)), true},
		{"date", "date", "timestamp", [2]int{}, pick(Datum{Kind: KindTime, Int: 86400, TimeSub: TimeSubDate}),
			pick(Datum{Kind: KindTime, Int: 86400, TimeSub: TimeSubTimestamp}, Datum{Kind: KindTime, Int: 5, TimeSub: TimeSubTimestamp}), true},
		{"special numbers", "numeric", "numeric", [2]int{}, pick(dec(10, 1), NewStringDatum("NaN")), pick(dec(1, 0), NewStringDatum("NaN")), false},
		{"timetz", "timetz", "timetz", [2]int{}, pick(Datum{Kind: KindTime, Int: 5, Scale: 1}), pick(Datum{Kind: KindTime, Int: 5, Scale: 1}), false},
	}
	kinds := []struct {
		name            string
		typ             optimizer.JoinType
		unique, noMatch bool
	}{
		{"inner", optimizer.JoinTypeInner, false, false},
		{"left", optimizer.JoinTypeLeft, false, false},
		{"right", optimizer.JoinTypeRight, false, false},
		{"full", optimizer.JoinTypeFull, false, false},
		{"semi", optimizer.JoinTypeSemi, false, false},
		{"anti", optimizer.JoinTypeAnti, false, false},
		{"inner unique", optimizer.JoinTypeInner, true, false},
		{"left unique", optimizer.JoinTypeLeft, true, false},
		{"left no match", optimizer.JoinTypeLeft, false, true},
		{"right no match", optimizer.JoinTypeRight, false, true},
	}
	sizes := []int{0, 1, 2, 63, 64, 65, 300, nlFilterBlock - 1, nlFilterBlock, nlFilterBlock + 1, 2*nlFilterBlock + 5}
	for _, k := range keys {
		t.Run(k.name, func(t *testing.T) {
			used := false
			for _, j := range kinds {
				for round := range 20 {
					l, r := optimizer.Expr(nlFilterCol(0, k.outer, k.mods[0])), optimizer.Expr(nlFilterCol(2, k.inner, k.mods[1]))
					if round%2 == 1 {
						l, r = r, l
					}
					c := nlFilterCase{plan: optimizer.Join{Type: j.typ, Algo: optimizer.JoinAlgoNestedLoop, InnerUnique: j.unique, NoMatch: j.noMatch}}
					op := parser.OpEq
					if withJit {
						op = []parser.OpCode{parser.OpEq, parser.OpNe, parser.OpLt, parser.OpGe}[rng.Intn(4)]
					}
					c.plan.Predicate = binary2(op, l, r)
					lv, rv := nlFilterCol(1, "int4", 0), nlFilterCol(3, "int4", 0)
					// It raises an error if both are equal.
					fails := binary2(parser.OpGt, binary2(parser.OpDiv, lv, binary2(parser.OpSub, lv, rv)), &optimizer.IntegerConst{Value: 0})
					switch rng.Intn(5) {
					case 0:
						c.plan.Predicate = binary2(parser.OpAnd, c.plan.Predicate, fails)
					case 1: // an integer comparison before it
						c.plan.Predicate = binary2(parser.OpAnd, binary2(parser.OpLe, lv, rv), c.plan.Predicate)
					case 2:
						c.plan.Predicate = binary2(parser.OpAnd, fails, c.plan.Predicate)
					}
					values := []int{100, 1 << 20}[rng.Intn(2)]
					row := func(v func() Datum) Row {
						d := v()
						if rng.Intn(10) == 0 {
							d = NullDatum
						}
						return Row{d, NewIntDatum(int64(rng.Intn(values)))}
					}
					for range rng.Intn(25) {
						c.outer = append(c.outer, row(k.outerVal))
					}
					for range sizes[rng.Intn(len(sizes))] {
						c.inner = append(c.inner, row(k.innerVal))
					}
					c.workMem = []int64{0, 1 << 30, 2000, 100 << 10, 200 << 10}[rng.Intn(5)]
					c.analyze = rng.Intn(2) == 0
					if rng.Intn(4) == 0 {
						c.limit = 1 + rng.Intn(30)
					}
					end := func() {}
					if late {
						c.next, end = kernelAfter(t, 1+rng.Intn(40))
					}
					if c.compare(t, withJit) {
						used = true
					}
					end()
				}
			}
			if k.used && !used {
				t.Error("the filter was never used")
			}
		})
	}
}

// The filter looks at a cached row only from the second outer row on.
func TestNLFilterNotInFirstPass(t *testing.T) {
	c := nlFilterCase{outer: seqRows(1, "l"), inner: seqRows(3000, "r")}
	c.plan = *nlJoinPlan(optimizer.JoinTypeInner, 2)
	if _, used := c.run(t, false); used {
		t.Error("the filter was filled for one outer row")
	}
	c.outer = seqRows(2, "l")
	if _, used := c.run(t, false); !used {
		t.Error("the filter was not used")
	}
}

// The filter counts against work_mem, and the join does without it if it does not fit.
func TestNLFilterWorkMem(t *testing.T) {
	c := nlFilterCase{outer: seqRows(5, "l"), inner: seqRows(3000, "r")}
	c.plan = *nlJoinPlan(optimizer.JoinTypeInner, 2)
	child := newMaterializeOp(&rowsOp{rows: c.inner, schema: batchSchema("r", 2)})
	if err := child.Open(&Context{}); err != nil {
		t.Fatal(err)
	}
	readAll(t, child)
	size := child.buf.bytes
	for _, x := range []struct {
		workMem int64
		used    bool
	}{{size - 1, false}, {size, false}, {size + 3000*nlFilterRowBytes - 1, false}, {size + 3000*nlFilterRowBytes, true}} {
		c.workMem = x.workMem
		if _, used := c.run(t, false); used != x.used {
			t.Errorf("used with %d bytes for %d: %v", x.workMem, size, used)
		}
		c.compare(t, false)
	}
}

func BenchmarkNLFilter(b *testing.B) {
	for _, strs := range []bool{false, true} {
		for _, rows := range []int{1, 2, 4, 16, 128, 1024, 16384, 262144} {
			for _, off := range []bool{true, false} {
				b.Run(fmt.Sprintf("str=%v/inner=%d/off=%v", strs, rows, off), func(b *testing.B) {
					nlFilterDisabled = off
					defer func() { nlFilterDisabled = false }()
					plan := nlJoinPlan(optimizer.JoinTypeInner, 2)
					val := func(i int) Datum { return NewIntDatum(int64(i)) }
					if strs {
						plan.Predicate = binary2(parser.OpEq, nlFilterCol(0, "text", 0), nlFilterCol(2, "text", 0))
						val = func(i int) Datum { return NewStringDatum(fmt.Sprintf("AAAAAAAA%08d", i)) }
					}
					inner := make([]Row, rows)
					for i := range inner {
						inner[i] = Row{val(i), NewStringDatum(strings.Repeat("x", 20))}
					}
					outer := make([]Row, max(2, b.N/rows))
					for i := range outer {
						outer[i] = Row{val(rows + i), NullDatum}
					}
					o := newJoinOp(plan, &rowsOp{rows: outer, schema: batchSchema("l", 2)},
						newMaterializeOp(&rowsOp{rows: inner, schema: batchSchema("r", 2)}))
					if err := o.Open(&Context{}); err != nil {
						b.Fatal(err)
					}
					b.ResetTimer()
					for {
						if _, err := o.Next(); err != nil {
							break
						}
					}
				})
			}
		}
	}
}

// BenchmarkNLFilterUseless has joins that gain nothing from the filter: a semi join that
// stops at the first cached row but for its first outer row, and one in which all rows
// are equal.
func BenchmarkNLFilterUseless(b *testing.B) {
	for _, outerRows := range []int{2, 100, 10000} {
		for _, jt := range []optimizer.JoinType{optimizer.JoinTypeSemi, optimizer.JoinTypeInner} {
			for _, off := range []bool{true, false} {
				b.Run(fmt.Sprintf("%v/outer=%d/off=%v", jt, outerRows, off), func(b *testing.B) {
					nlFilterDisabled = off
					defer func() { nlFilterDisabled = false }()
					inner := make([]Row, 2000)
					for i := range inner {
						inner[i] = Row{NewIntDatum(1), NullDatum}
					}
					outer := make([]Row, outerRows)
					for i := range outer {
						outer[i] = Row{NewIntDatum(1), NullDatum}
					}
					if jt == optimizer.JoinTypeSemi {
						outer[0][0].Int = 0
					} else {
						inner = inner[:100]
					}
					for b.Loop() {
						o := newJoinOp(nlJoinPlan(jt, 2), &rowsOp{rows: outer, schema: batchSchema("l", 2)},
							newMaterializeOp(&rowsOp{rows: inner, schema: batchSchema("r", 2)}))
						if err := o.Open(&Context{}); err != nil {
							b.Fatal(err)
						}
						for {
							if _, err := o.Next(); err != nil {
								break
							}
						}
						_ = o.Close()
					}
				})
			}
		}
	}
}
