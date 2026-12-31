package llvmjit

import (
	"fmt"
	"math/rand"
	"os"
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
			if !supports(p) {
				continue
			}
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
			if !supports(p) {
				continue
			}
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
			if !supports(p) {
				continue
			}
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
