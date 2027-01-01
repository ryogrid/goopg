package llvmjit

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"sync"
	"testing"
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
)

// randomBlock returns a block of n rows in guarded memory: strings read beyond their end
// fault at the last one.
func randomBlock(t testing.TB, r *rand.Rand, p *jit.KernelProgram, n int) *testPage {
	b := jit.NewRowBlock(p)
	g := &generator{Rand: r}
	for i := range n {
		for c, column := range p.Columns {
			v := jit.Value{Null: r.Intn(8) == 0}
			if class := column.Kind.Class(); class != jit.ClassNone && !v.Null {
				v = g.value(class)
			}
			b.Set(c, i, &v)
			if r.Intn(40) == 0 {
				b.Columns[c].State[i] = jit.CellRedo
			}
		}
		if b.Groups != nil {
			b.SetGroup(i, r.Intn(p.Groups))
		}
		b.Rows++
	}
	all := b.Columns
	if b.Groups != nil {
		all = all[:len(all)+1]
	}
	if len(all) > 0 {
		size := int(unsafe.Sizeof(jit.BlockColumn{}))
		columns := unsafe.Slice((*jit.BlockColumn)(unsafe.Pointer(&guarded(t, size*len(all))[0])), len(all))
		copy(columns, all)
		if b.Columns = columns[:len(b.Columns)]; b.Groups != nil {
			b.Groups = &columns[len(columns)-1]
		}
	}
	if len(b.Strings) > 0 {
		strs := guarded(t, len(b.Strings))
		copy(strs, b.Strings)
		b.Strings = strs
	}
	return &testPage{block: b}
}

// TestRandomJoins is TestRandomPrograms for the join filter, with several outer rows.
func TestRandomJoins(t *testing.T) {
	n := 400
	if testing.Short() {
		n = 40
	}
	if s := os.Getenv("GOOPG_JIT_PROGRAMS"); s != "" {
		fmt.Sscan(s, &n)
	}
	const groups = 4
	var mu sync.Mutex
	var all verdicts
	t.Run("group", func(t *testing.T) {
		for g := range groups {
			t.Run(fmt.Sprint(g), func(t *testing.T) {
				t.Parallel()
				for i := range n / groups {
					v := randomJoinRun(t, int64(groups*i+g))
					mu.Lock()
					all.add(v)
					mu.Unlock()
				}
			})
		}
	})
	t.Log(all)
	if all.pass*4 < all.rows || all.redo*3 > all.rows {
		t.Error("too few rows pass")
	}
}

// TestRandomBatches is TestRandomAggregates for the rows of a block, whose groups are known.
func TestRandomBatches(t *testing.T) {
	n := 400
	if testing.Short() {
		n = 40
	}
	if s := os.Getenv("GOOPG_JIT_PROGRAMS"); s != "" {
		fmt.Sscan(s, &n)
	}
	const parts = 4
	var mu sync.Mutex
	var all verdicts
	t.Run("group", func(t *testing.T) {
		for part := range parts {
			t.Run(fmt.Sprint(part), func(t *testing.T) {
				t.Parallel()
				for i := range n / parts {
					v := randomBatchRun(t, int64(parts*i+part))
					mu.Lock()
					all.add(v)
					mu.Unlock()
				}
			})
		}
	})
	t.Log(all)
	if all.pass*3 < all.rows {
		t.Error("too few rows pass")
	}
}

// FuzzBatch looks for seeds with which the two differ.
func FuzzBatch(f *testing.F) {
	for seed := range int64(20) {
		f.Add(-1 - seed)
	}
	f.Fuzz(func(t *testing.T, seed int64) { randomBatchRun(t, seed) })
}

func randomBatchRun(t *testing.T, seed int64) (all verdicts) {
	r := rand.New(rand.NewSource(seed))
	kp, values := randomBatch(r, shape{columns: 8, results: 6})
	p, err := jit.NewKernelProgram(kp)
	if err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
		at := r.Intn(len(variants))
		comparisons := []*comparison{compare(t, p, values, variants[at]), compare(t, p, values, variants[(at+1)%len(variants)])}
		for _, rows := range []int{0, 1, 2 + r.Intn(200), jit.BlockRows - 1, jit.BlockRows} {
			tp := randomBlock(t, r, p, rows)
			for range 2 {
				for n := range min(p.Groups, 4) {
					for i, a := range p.Aggs {
						st := randomState(r, a)
						for _, c := range comparisons {
							c.want.GroupAggs(n)[i], c.got.GroupAggs(n)[i] = st, st
						}
					}
				}
				first := r.Intn(rows + 1)
				for _, c := range comparisons {
					all.add(c.runBatch(tp.block, first))
				}
			}
		}
	})
	return all
}

// runBatch has both aggregate the rows from first on, and go on behind each redo row.
func (c *comparison) runBatch(b *jit.RowBlock, first int) (v verdicts) {
	c.t.Helper()
	v.rows = b.Rows - first
	for {
		stop := c.want.RunBatch(b, first)
		if got := c.got.RunBatch(b, first); got != stop || !bytes.Equal(c.spies[0].block, c.spies[1].block) {
			c.t.Fatalf("%s: rows %d to %d: stop %d, want %d\ncolumns %+v\n%s", c.name, first, b.Rows, got, stop, c.p.Columns, c.p)
		}
		v.pass += stop - first
		if stop == b.Rows {
			return v
		}
		v.redo++
		first = stop + 1
	}
}

func randomJoinRun(t *testing.T, seed int64) (all verdicts) {
	r := rand.New(rand.NewSource(seed))
	kp, values := randomJoin(r, shape{columns: 8, conjuncts: 3, depth: 3})
	p, err := jit.NewKernelProgram(kp)
	if err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
		at := r.Intn(len(variants))
		comparisons := []*comparison{compare(t, p, values, variants[at]), compare(t, p, values, variants[(at+1)%len(variants)])}
		for _, rows := range []int{0, 1, 2 + r.Intn(200), jit.BlockRows - 1, jit.BlockRows} {
			tp := randomBlock(t, r, p, rows)
			for range 3 {
				first, count := 0, rows
				if r.Intn(2) == 0 {
					first = r.Intn(rows + 1)
					count = first + r.Intn(rows-first+1)
				}
				for _, c := range comparisons {
					all.add(c.run(tp, first, count))
				}
				// Another outer row.
				next := slices.Clone(values)
				for i, c := range p.Consts {
					if c.Elems == 0 {
						next[i] = (&generator{Rand: r}).value(c.Class)
						if len(next[i].Str) > len(values[i].Str) {
							next[i].Str = next[i].Str[:len(values[i].Str)]
						}
					}
				}
				for _, c := range comparisons {
					for _, st := range []*jit.State{c.want, c.got} {
						if fits, err := st.SetConsts(next); !fits || err != nil {
							t.Fatal(fits, err)
						}
					}
				}
			}
		}
	})
	return all
}

// joinOf is `o.0 op i.0 AND o.1 op i.1 ...`.
func joinOf(t testing.TB, op jit.Fn, kinds ...jit.ColumnKind) *jit.KernelProgram {
	p := jit.KernelProgram{Kind: jit.KernelJoin}
	reg := func(c jit.Class) jit.Reg {
		p.Regs = append(p.Regs, c)
		return jit.Reg(len(p.Regs) - 1)
	}
	for i, k := range kinds {
		p.Columns = append(p.Columns, jit.Column{Kind: k})
		p.Consts = append(p.Consts, jit.Const{Class: k.Class()})
		o, in, is := reg(k.Class()), reg(k.Class()), reg(jit.ClassBool)
		p.Steps = append(p.Steps, jit.Step{Op: jit.EEOP_OUTER_VAR, Out: o, Num: i}, jit.Step{Op: jit.EEOP_INNER_VAR, Out: in, Num: i},
			jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: op, Out: is, Args: [2]jit.Reg{o, in}}, jit.Step{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{is}})
	}
	p.Steps = append(p.Steps, jit.Step{Op: jit.EEOP_DONE_RETURN})
	kp, err := jit.NewKernelProgram(p)
	if err != nil {
		t.Fatal(err)
	}
	return kp
}

func BenchmarkJoin(b *testing.B) {
	for _, bench := range []struct {
		name  string
		op    jit.Fn
		kinds []jit.ColumnKind
	}{
		{"int=", jit.FnEq, []jit.ColumnKind{jit.ColumnInt8}},
		{"int<", jit.FnLt, []jit.ColumnKind{jit.ColumnInt8}},
		{"int<,int<,int<", jit.FnLt, []jit.ColumnKind{jit.ColumnInt8, jit.ColumnInt8, jit.ColumnInt8}},
		{"dec<", jit.FnLt, []jit.ColumnKind{jit.ColumnNumeric}},
		{"str=", jit.FnEq, []jit.ColumnKind{jit.ColumnText}},
	} {
		for _, flags := range []jit.Flags{flagsLess, flagsLess | jit.PGJIT_OPT3} {
			b.Run(fmt.Sprintf("%s/O3=%v", bench.name, flags&jit.PGJIT_OPT3 != 0), func(b *testing.B) {
				p := joinOf(b, bench.op, bench.kinds...)
				value := func(class jit.Class, i int) jit.Value {
					if class == jit.ClassStr {
						return jit.Value{Class: class, Str: fmt.Sprintf("AAAAAAAA%08d", i)}
					}
					return jit.Value{Class: class, Int: int64(i)}
				}
				block := jit.NewRowBlock(p)
				for i := range jit.BlockRows {
					for c, column := range p.Columns {
						v := value(column.Kind.Class(), i)
						block.Set(c, i, &v)
					}
					block.Rows++
				}
				var values []jit.Value
				for _, c := range p.Consts {
					values = append(values, value(c.Class, 5000))
				}
				var instr jit.Instrumentation
				code, err := testSessions()[0].compile(p, flags, &instr, nil)
				if err != nil {
					b.Fatal(err)
				}
				defer code.Free()
				st, err := (&jit.Kernel{Program: p, Code: code}).NewState(values)
				if err != nil {
					b.Fatal(err)
				}
				defer st.Free()
				for b.Loop() {
					if _, err := st.SetConsts(values); err != nil {
						b.Fatal(err)
					}
					if len(st.RunJoin(block, 0, jit.BlockRows)) != 0 {
						b.Fatal("a pair passes")
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/jit.BlockRows, "ns/pair")
			})
		}
	}
}
