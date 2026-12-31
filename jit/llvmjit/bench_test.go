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

var benchLevels = map[string]jit.Flags{"less": flagsLess, "O3": flagsLess | jit.PGJIT_OPT3}

// Compile times by the number of columns (03 §3.4).
func BenchmarkCompile(b *testing.B) {
	for _, kinds := range []string{"fixed", "mixed"} {
		for _, n := range []int{1, 4, 16, 64, 200} {
			p, _ := scanProgram(b, n, benchKinds[kinds]...)
			for _, level := range []string{"less", "O3"} {
				b.Run(fmt.Sprintf("%s/columns=%d/%s", kinds, n, level), func(b *testing.B) {
					var instr jit.Instrumentation
					for range b.N {
						c, err := testSessions()[0].compile(p, benchLevels[level], &instr)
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
				for _, level := range []string{"less", "O3"} {
					b.Run(fmt.Sprintf("%s/columns=%d/nulls=%d/%s", kinds, n, nulls, level), func(b *testing.B) {
						benchRun(b, p, values, tp, benchLevels[level])
					})
				}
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
	for _, level := range []string{"less", "O3"} {
		b.Run(level, func(b *testing.B) { benchRun(b, p, values, tp, benchLevels[level]) })
	}
}

func benchRun(b *testing.B, p *jit.KernelProgram, values []jit.Value, tp *testPage, flags jit.Flags) {
	c, err := testSessions()[0].compile(p, flags, new(jit.Instrumentation))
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
		st.Run(tp.page, rows, 0, len(tp.rows))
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
			for level, flags := range benchLevels {
				s.dump = func(_ string, optimized bool, mod *ir.Module) {
					name := fmt.Sprintf("%s/%s-%d", dir, kinds, n)
					if optimized {
						name += "-" + level
					}
					if err := os.WriteFile(name+".ll", []byte(mod.String()), 0o644); err != nil {
						t.Error(err)
					}
				}
				if c, err := s.compile(p, flags, new(jit.Instrumentation)); err != nil {
					t.Error(err)
				} else {
					c.Free()
				}
			}
		}
	}
}
