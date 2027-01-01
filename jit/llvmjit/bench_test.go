package llvmjit

import (
	"fmt"
	"math/rand"
	"os"
	"slices"
	"testing"
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm/ir"
)

// scanProgram reads n columns of a table like lineitem and returns up to 64 of them, with a
// condition on the first.
func scanProgram(t testing.TB, n int, kinds ...jit.ColumnKind) (*jit.KernelProgram, []jit.Value) {
	p := jit.KernelProgram{
		Consts: []jit.Const{{Class: jit.ClassInt}},
		Regs:   []jit.Class{jit.ClassInt, jit.ClassInt, jit.ClassBool},
		Steps: []jit.Step{
			{Op: jit.EEOP_SCAN_FETCHSOME, Num: 1},
			{Op: jit.EEOP_SCAN_VAR, Out: 0},
			{Op: jit.EEOP_CONST, Out: 1},
			{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnGe, Out: 2, Args: [2]jit.Reg{0, 1}},
			{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{2}},
		},
	}
	for i := range n {
		k := jit.ColumnInt4
		if i > 0 {
			k = kinds[i%len(kinds)]
		}
		c := columnTypes[k]
		p.Columns = append(p.Columns, jit.Column{Len: c.len, Align: c.align, Kind: k})
	}
	if n > 1 {
		p.Steps = append(p.Steps, jit.Step{Op: jit.EEOP_SCAN_FETCHSOME, Num: n})
	}
	for i := range min(n, jit.MaxResults) {
		p.Regs = append(p.Regs, p.Columns[i].Kind.Class())
		r := jit.Reg(len(p.Regs) - 1)
		p.Steps = append(p.Steps, jit.Step{Op: jit.EEOP_SCAN_VAR, Num: i, Out: r})
		p.Results = append(p.Results, r)
	}
	p.Steps = append(p.Steps, jit.Step{Op: jit.EEOP_DONE_RETURN})
	prog, err := jit.NewKernelProgram(p)
	if err != nil {
		t.Fatal(err)
	}
	return prog, []jit.Value{{Class: jit.ClassInt, Int: -1 << 40}}
}

var benchKinds = map[string][]jit.ColumnKind{
	"fixed": {jit.ColumnInt4, jit.ColumnInt8, jit.ColumnDate},
	"mixed": {jit.ColumnInt4, jit.ColumnNumeric, jit.ColumnNumeric, jit.ColumnDate, jit.ColumnText},
}

// Compile times by the number of columns (03 §3.4).
func BenchmarkCompile(b *testing.B) {
	for _, kinds := range []string{"fixed", "mixed"} {
		for _, n := range []int{1, 4, 16, 64, 200} {
			p, _ := scanProgram(b, n, benchKinds[kinds]...)
			for _, bitmap := range []bool{true, false} {
				b.Run(fmt.Sprintf("%s/columns=%d/bitmap=%v", kinds, n, bitmap), func(b *testing.B) {
					p.NoBitmap = !bitmap
					var instr jit.Instrumentation
					for range b.N {
						c, err := testSessions()[0].compile(p, flagsLess, &instr, nil)
						if err != nil {
							b.Fatal(err)
						}
						c.Free()
					}
					ms := func(d interface{ Seconds() float64 }) float64 { return d.Seconds() * 1000 / float64(b.N) }
					b.ReportMetric(ms(instr.Generation), "ms-gen")
					b.ReportMetric(ms(instr.Optimization), "ms-opt")
					b.ReportMetric(ms(instr.Emission), "ms-emit")
				})
			}
		}
	}
}

// The generated code, with every row passing.
func BenchmarkRun(b *testing.B) {
	for _, kinds := range []string{"fixed", "mixed"} {
		for _, n := range []int{4, 16} {
			p, values := scanProgram(b, n, benchKinds[kinds]...)
			for _, nulls := range []int{0, 1} {
				tp := newTestPage(b)
				tp.fillRealistic(rand.New(rand.NewSource(1)), p.Columns, nulls)
				b.Run(fmt.Sprintf("%s/columns=%d/nulls=%d", kinds, n, nulls), func(b *testing.B) { benchRun(b, p, values, tp) })
			}
		}
	}
}

// storeSales is the qual of BenchmarkStoreSalesQualBatch of internal/executor:
//
//	quantity BETWEEN 1 AND 20 AND sales_price > 10 AND ext_sales_price < 500
//
// on tuples with the columns of TPC-DS's store_sales up to ss_ext_sales_price. That
// benchmark begins with rows that have been deformed.
func storeSales(t testing.TB) (*jit.KernelProgram, []jit.Value) {
	i4 := jit.Column{Len: 4, Align: 4, Kind: jit.ColumnInt4}
	num := jit.Column{Len: -1, Align: 4, Kind: jit.ColumnNumeric}
	p := jit.KernelProgram{Columns: slices.Concat(slices.Repeat([]jit.Column{i4}, 11), slices.Repeat([]jit.Column{num}, 5))}
	var values []jit.Value
	fetched := 0
	for _, q := range []struct {
		column int
		fn     jit.Fn
		value  jit.Value
	}{
		{10, jit.FnGe, jit.Value{Class: jit.ClassInt, Int: 1}},
		{10, jit.FnLe, jit.Value{Class: jit.ClassInt, Int: 20}},
		{13, jit.FnGt, jit.Value{Class: jit.ClassDec, Int: 10}},
		{15, jit.FnLt, jit.Value{Class: jit.ClassDec, Int: 500}},
	} {
		if n := q.column + 1; n > fetched {
			p.Steps = append(p.Steps, jit.Step{Op: jit.EEOP_SCAN_FETCHSOME, Num: n})
			fetched = n
		}
		r := jit.Reg(len(p.Regs))
		p.Regs = append(p.Regs, q.value.Class, q.value.Class, jit.ClassBool)
		p.Steps = append(p.Steps,
			jit.Step{Op: jit.EEOP_SCAN_VAR, Num: q.column, Out: r},
			jit.Step{Op: jit.EEOP_CONST, Num: len(values), Out: r + 1},
			jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: q.fn, Out: r + 2, Args: [2]jit.Reg{r, r + 1}},
			jit.Step{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{r + 2}})
		p.Consts = append(p.Consts, q.value.Const())
		values = append(values, q.value)
	}
	p.Steps = append(p.Steps, jit.Step{Op: jit.EEOP_DONE_RETURN})
	prog, err := jit.NewKernelProgram(p)
	if err != nil {
		t.Fatal(err)
	}
	return prog, values
}

func BenchmarkStoreSales(b *testing.B) {
	p, values := storeSales(b)
	tp := newTestPage(b)
	r := rand.New(rand.NewSource(1))
	i4 := func(n int) []byte { return le.AppendUint32(nil, uint32(n)) }
	price := func(n int) []byte {
		return shortVarlena(encodeNumeric(jit.Decimal{Mantissa: int64(r.Intn(n)), Scale: 2}, false))
	}
	tp.fillWith(func(j int) []byte {
		switch {
		case j < 10:
			return i4(r.Intn(100000))
		case j == 10:
			return i4(1 + r.Intn(100))
		case j == 15:
			return price(100000)
		}
		return price(20000)
	}, p.Columns, func(int) bool { return false })
	benchRun(b, p, values, tp)
}

// BenchmarkAgg is a part of the aggregates of TPC-DS Q28 and TPC-H Q1: count(*), the sums of
// a quantity and of price * (1 - discount), and min(price), over all rows.
func BenchmarkAgg(b *testing.B) {
	kp, one := aggProgram()
	p, err := jit.NewKernelProgram(kp)
	if err != nil {
		b.Fatal(err)
	}
	r := rand.New(rand.NewSource(1))
	price := func(n int) []byte {
		return shortVarlena(encodeNumeric(jit.Decimal{Mantissa: int64(r.Intn(n)), Scale: 2}, false))
	}
	tp := newTestPage(b)
	tp.fillWith(func(j int) []byte {
		switch j {
		case 0:
			return le.AppendUint32(nil, uint32(r.Intn(100)))
		case 1:
			return price(100000)
		}
		return price(11)
	}, p.Columns, func(int) bool { return false })
	benchRun(b, p, []jit.Value{one}, tp)
}

// BenchmarkBatch is BenchmarkAgg for the rows of a block, with GROUP BY.
func BenchmarkBatch(b *testing.B) {
	for _, groups := range []int{1, 100, 10000} {
		for _, flags := range []jit.Flags{flagsLess, flagsLess | jit.PGJIT_OPT3} {
			b.Run(fmt.Sprintf("groups=%d/O3=%v", groups, flags&jit.PGJIT_OPT3 != 0), func(b *testing.B) {
				kp, one := aggProgram()
				kp.Kind, kp.Groups, kp.Steps = jit.KernelAggBatch, groups, slices.Clone(kp.Steps[1:])
				for i := range kp.Columns {
					kp.Columns[i] = jit.Column{Kind: kp.Columns[i].Kind}
					kp.Steps[i].Op = jit.EEOP_INNER_VAR
				}
				p, err := jit.NewKernelProgram(kp)
				if err != nil {
					b.Fatal(err)
				}
				code, err := testSessions()[0].compile(p, flags, new(jit.Instrumentation), nil)
				if err != nil {
					b.Fatal(err)
				}
				defer code.Free()
				st, err := (&jit.Kernel{Program: p, Code: code}).NewState([]jit.Value{one})
				if err != nil {
					b.Fatal(err)
				}
				defer st.Free()
				r := rand.New(rand.NewSource(1))
				block := jit.NewRowBlock(p)
				for i := range jit.BlockRows {
					for c, v := range []jit.Value{{Class: jit.ClassInt, Int: r.Int63n(100)}, {Class: jit.ClassDec, Int: r.Int63n(100000), Scale: 2}, {Class: jit.ClassDec, Int: r.Int63n(11), Scale: 2}} {
						block.Set(c, i, &v)
					}
					block.SetGroup(i, r.Intn(groups))
					block.Rows++
				}
				for b.Loop() {
					if st.RunBatch(block, 0) != block.Rows {
						b.Fatal("a row for Go")
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/jit.BlockRows, "ns/row")
			})
		}
	}
}

func aggProgram() (kp jit.KernelProgram, one jit.Value) {
	num := jit.Column{Len: -1, Align: 4, Kind: jit.ColumnNumeric}
	one = jit.Value{Class: jit.ClassDec, Int: 1}
	return jit.KernelProgram{
		Kind:    jit.KernelAgg,
		Columns: []jit.Column{{Len: 4, Align: 4, Kind: jit.ColumnInt4}, num, num},
		Consts:  []jit.Const{one.Const()},
		Regs:    []jit.Class{jit.ClassInt, jit.ClassDec, jit.ClassDec, jit.ClassDec, jit.ClassDec, jit.ClassDec},
		Steps: []jit.Step{
			{Op: jit.EEOP_SCAN_FETCHSOME, Num: 3},
			{Op: jit.EEOP_SCAN_VAR, Out: 0, Num: 0},
			{Op: jit.EEOP_SCAN_VAR, Out: 1, Num: 1},
			{Op: jit.EEOP_SCAN_VAR, Out: 2, Num: 2},
			{Op: jit.EEOP_CONST, Out: 3},
			{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnSub, Out: 4, Args: [2]jit.Reg{3, 2}},
			{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnMul, Out: 5, Args: [2]jit.Reg{1, 4}},
			{Op: jit.EEOP_AGG_PLAIN_TRANS, Num: 0},
			{Op: jit.EEOP_AGG_PLAIN_TRANS, Num: 1, Args: [2]jit.Reg{0}},
			{Op: jit.EEOP_AGG_PLAIN_TRANS, Num: 2, Args: [2]jit.Reg{5}},
			{Op: jit.EEOP_AGG_PLAIN_TRANS, Num: 3, Args: [2]jit.Reg{1}},
			{Op: jit.EEOP_DONE_RETURN},
		},
		Aggs: []jit.Agg{{Fn: jit.AggCountStar}, {Fn: jit.AggSum, Class: jit.ClassInt}, {Fn: jit.AggSum, Class: jit.ClassDec}, {Fn: jit.AggMin, Class: jit.ClassDec}},
	}, one
}

func benchRun(b *testing.B, p *jit.KernelProgram, values []jit.Value, tp *testPage) {
	c, err := testSessions()[0].compile(p, flagsLess, new(jit.Instrumentation), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Free()
	st, err := (&jit.Kernel{Program: p, Code: c}).NewState(values)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Free()
	rows := unsafe.Pointer(&tp.rows[0])
	b.ResetTimer()
	for range b.N {
		if p.Kind == jit.KernelAgg {
			clear(st.GroupAggs(0))
			st.RunAgg(tp.page, rows, 0, len(tp.rows))
		} else {
			st.Run(tp.page, rows, 0, len(tp.rows))
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(tp.rows)), "ns/row")
}

// With GOOPG_JIT_DUMP set to a directory, TestDump writes the modules of the benchmarks
// there, for llc and opt.
func TestDump(t *testing.T) {
	dir := os.Getenv("GOOPG_JIT_DUMP")
	if dir == "" {
		t.Skip("GOOPG_JIT_DUMP is not set")
	}
	s, err := newSession(HostTarget())
	if err != nil {
		t.Fatal(err)
	}
	for kinds := range benchKinds {
		for _, n := range []int{1, 4, 16, 64} {
			p, _ := scanProgram(t, n, benchKinds[kinds]...)
			dump := func(_ uint64, optimized bool, mod *ir.Module) {
				name := fmt.Sprintf("%s/%s-%d", dir, kinds, n)
				if optimized {
					name += "-optimized"
				}
				if err := os.WriteFile(name+".ll", []byte(mod.String()), 0o644); err != nil {
					t.Error(err)
				}
			}
			if c, err := s.compile(p, flagsLess, new(jit.Instrumentation), dump); err != nil {
				t.Error(err)
			} else {
				c.Free()
			}
		}
	}
}
