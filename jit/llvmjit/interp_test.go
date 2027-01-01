package llvmjit

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"syscall"
	"testing"
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
)

// The generated code against the interpreter, which defines what a program means.

const flagsLess = jit.PGJIT_PERFORM | jit.PGJIT_EXPR | jit.PGJIT_DEFORM

// guarded returns n bytes that end at a page that cannot be accessed, and if n is a
// multiple of the page size also begin behind one.
func guarded(t testing.TB, n int) []byte {
	size := (n + 4095) &^ 4095
	m, err := syscall.Mmap(-1, 0, size+2*4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		t.Fatal(err)
	}
	for _, guard := range [][]byte{m[:4096], m[4096+size:]} {
		if err := syscall.Mprotect(guard, syscall.PROT_NONE); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { syscall.Munmap(m) })
	return m[4096+size-n : 4096+size : 4096+size]
}

func newTestPage(t testing.TB) *testPage {
	rows := guarded(t, jit.MaxRows*int(rowSize))
	return &testPage{page: guarded(t, jit.PageSize), rows: unsafe.Slice((*jit.Row)(unsafe.Pointer(&rows[0])), jit.MaxRows)[:0]}
}

// atEnd moves the rows to the end of their memory, so that reading behind them faults.
func (tp *testPage) atEnd() {
	if n := len(tp.rows); n > 0 {
		all := tp.rows[:jit.MaxRows]
		copy(all[jit.MaxRows-n:], tp.rows)
		tp.rows = all[jit.MaxRows-n:]
	}
}

func (tp *testPage) reset() {
	if n := len(tp.rows); n > 0 {
		first := unsafe.Add(unsafe.Pointer(&tp.rows[0]), -int(rowSize)*(jit.MaxRows-n))
		tp.rows = unsafe.Slice((*jit.Row)(first), jit.MaxRows)[:0]
	}
}

// spy is a Code whose state block the test can see. It is in guarded memory.
type spy struct {
	jit.Code
	t     testing.TB
	block []byte
}

type spyMemory struct{ b []byte }

func (m spyMemory) Bytes() []byte { return m.b }
func (m spyMemory) Free()         {}

func (s *spy) Alloc(size int) jit.Memory {
	s.block = guarded(s.t, (size+7)&^7)
	return spyMemory{s.block}
}

var testSessions = sync.OnceValue(func() (s [2]*session) {
	var err error
	if s[0], err = hostSession(); err == nil {
		s[1], err = newSession(Host{Triple: HostTarget().Triple, CPU: "x86-64"})
	}
	if err != nil {
		panic(err)
	}
	return s
})

// variant is a way to compile a program.
type variant struct {
	name     string
	session  int
	flags    jit.Flags
	noBitmap bool // jit.KernelProgram.NoBitmap
}

var variants = []variant{
	{"host", 0, flagsLess, false},
	{"host O3 no bitmap", 0, flagsLess | jit.PGJIT_OPT3, true},
	{"generic", 1, flagsLess, false},
	{"generic O3", 1, flagsLess | jit.PGJIT_OPT3, false},
	{"no deforming", 0, flagsLess &^ jit.PGJIT_DEFORM, false},
	{"no deforming no bitmap", 0, flagsLess &^ jit.PGJIT_DEFORM, true},
}

// verdicts counts the rows by what the program said.
type verdicts struct{ rows, pass, redo int }

func (v *verdicts) add(o verdicts) { v.rows += o.rows; v.pass += o.pass; v.redo += o.redo }

func (v verdicts) String() string {
	return fmt.Sprintf("%d rows, %.1f %% pass, %.1f %% redo", v.rows, 100*float64(v.pass)/float64(v.rows), 100*float64(v.redo)/float64(v.rows))
}

// comparison runs a program both ways.
type comparison struct {
	t         testing.TB
	p         *jit.KernelProgram
	want, got *jit.State
	spies     [2]*spy
	keys      int // that were unknown
	added     int // those in the table
	name      string
}

func compare(t testing.TB, p *jit.KernelProgram, values []jit.Value, v variant) *comparison {
	t.Helper()
	if v.noBitmap {
		other := *p
		other.NoBitmap = true
		p = &other
	}
	interpreted, err := jit.Interpreter{}.Compile(p, v.flags, nil)
	if err != nil {
		t.Fatal(err)
	}
	var instr jit.Instrumentation
	compiled, err := testSessions()[v.session].compile(p, v.flags, &instr, nil)
	if err != nil {
		t.Fatalf("%s: %v", v.name, err)
	}
	t.Cleanup(compiled.Free)
	c := &comparison{t: t, p: p, name: v.name, spies: [2]*spy{{Code: interpreted, t: t}, {Code: compiled, t: t}}}
	for i, state := range []**jit.State{&c.want, &c.got} {
		if *state, err = (&jit.Kernel{Program: p, Code: c.spies[i]}).NewState(values); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// run has both judge the rows. All of the state block must be the same afterwards, also
// what is not to be written.
func (c *comparison) run(tp *testPage, first, count int) (v verdicts) {
	c.t.Helper()
	if c.p.Kind == jit.KernelAgg {
		return c.runAgg(tp, first, count)
	}
	l := c.p.Layout()
	for _, s := range c.spies {
		for i := range s.block[l.Sel:l.Data] {
			s.block[l.Sel+i] = 0xA5
		}
	}
	var want, got []uint16
	if tp.block != nil {
		want, got = c.want.RunJoin(tp.block, first, count), c.got.RunJoin(tp.block, first, count)
	} else {
		rows := unsafe.Pointer(unsafe.SliceData(tp.rows))
		want, got = c.want.Run(tp.page, rows, first, count), c.got.Run(tp.page, rows, first, count)
	}
	if !bytes.Equal(c.spies[0].block, c.spies[1].block) {
		c.t.Fatalf("%s: %s\n%s", c.name, c.difference(tp, want, got), c.p)
	}
	v.rows = count - first
	for _, s := range want {
		if s&jit.SelRedo != 0 {
			v.redo++
		} else {
			v.pass++
		}
	}
	return v
}

// runAgg has both aggregate the rows, and go on behind each redo row, or with it if only its
// key was unknown. The states stay from one call to the next.
func (c *comparison) runAgg(tp *testPage, first, count int) (v verdicts) {
	c.t.Helper()
	rows := unsafe.Pointer(unsafe.SliceData(tp.rows))
	v.rows = count - first
	for {
		stop, passed := c.want.RunAgg(tp.page, rows, first, count)
		if got, n := c.got.RunAgg(tp.page, rows, first, count); got != stop || n != passed || !bytes.Equal(c.spies[0].block, c.spies[1].block) {
			c.t.Fatalf("%s: rows %d to %d: stop %d, %d passed, states %+v; want %d, %d, %+v\ncolumns %+v\n%s", c.name, first, count,
				got, n, c.got.GroupAggs(0), stop, passed, c.want.GroupAggs(0), c.p.Columns, c.p)
		}
		v.pass += passed
		if stop == count {
			return v
		}
		if first = stop; c.addKey(tp.page) {
			continue
		}
		v.redo++
		first = stop + 1
	}
}

// addKey gives an unknown key a group. Some groups have several keys.
func (c *comparison) addKey(page []byte) bool {
	if !c.want.UnknownKey() {
		return false
	}
	group := c.keys * 5 % (c.p.Groups * 3 / 4)
	added := c.want.AddKey(page, group)
	if got := c.got.AddKey(page, group); got != added || !bytes.Equal(c.spies[0].block, c.spies[1].block) {
		c.t.Fatalf("%s: the key was added: %v, want %v", c.name, got, added)
	}
	if c.keys++; !added && c.keys%3 == 0 {
		c.want.ForgetKeys()
		c.got.ForgetKeys()
		c.added = 0
		l := c.p.Layout()
		for _, b := range c.spies[0].block[l.Groups.Index:l.Groups.Keys] {
			if b != 0 {
				c.t.Fatalf("%s: a key was not forgotten", c.name)
			}
		}
		for _, b := range c.spies[0].block[l.Aggs:l.Data] {
			if b != 0 {
				c.t.Fatalf("%s: a state was not cleared", c.name)
			}
		}
	}
	if added {
		if c.added++; c.keys%4 == 0 {
			c.changeKey()
		}
	}
	return added
}

// changeKey changes a bit of the key that was added last. The hash of the row leads to that
// key as before, and only the comparison finds the difference.
func (c *comparison) changeKey() {
	l := c.p.Layout().Groups
	i := c.keys / 4 % len(c.p.Keys)
	at := l.Keys + l.KeySize*(c.added-1) + jit.GroupKeyHeader + jit.GroupKeySize*i
	aux := int32(le.Uint32(c.spies[0].block[at+jit.GroupKeyAux:]))
	switch {
	case c.p.Regs[c.p.Keys[i]] == jit.ClassStr && aux > 8:
		at = int(le.Uint32(c.spies[0].block[at+jit.GroupKeyOff:])) + int(aux) - 1 // the last byte
	case c.keys%8 == 0:
		at += jit.GroupKeyAux
	}
	for _, s := range c.spies {
		s.block[at] ^= 1
	}
}

func (c *comparison) setStates(states []jit.AggState) {
	if len(states) == 0 {
		return
	}
	copy(c.want.GroupAggs(0), states)
	copy(c.got.GroupAggs(0), states)
}

func (c *comparison) difference(tp *testPage, want, got []uint16) string {
	for k := range max(len(want), len(got)) {
		if k >= len(want) || k >= len(got) || want[k] != got[k] {
			row := -1
			for _, s := range [][]uint16{want, got} {
				if k < len(s) && (row < 0 || int(s[k]&^jit.SelRedo) < row) {
					row = int(s[k] &^ jit.SelRedo)
				}
			}
			if tp.block != nil {
				return fmt.Sprintf("entry %d: selected %v, want %v; row %d; columns %+v", k, got[k:min(k+3, len(got))], want[k:min(k+3, len(want))], row, c.p.Columns)
			}
			r := tp.rows[row]
			data := []byte("outside")
			if r.Data <= r.End && r.End <= jit.PageSize {
				data = tp.page[r.Data:r.End]
			}
			return fmt.Sprintf("entry %d: selected %v, want %v; row %d %+v: % x\ncolumns %+v", k, got[k:min(k+3, len(got))], want[k:min(k+3, len(want))], row, r, data, c.p.Columns)
		}
	}
	for i := range c.spies[0].block {
		if a, b := c.spies[0].block[i], c.spies[1].block[i]; a != b {
			return fmt.Sprintf("byte %d of the block is %#x, want %#x; layout %+v", i, b, a, c.p.Layout())
		}
	}
	return "?"
}

// TestRandomPrograms is the main test: random programs, on tuples as they are stored, and
// after damage to them. GOOPG_JIT_PROGRAMS is their number for a longer run.
func TestRandomPrograms(t *testing.T) { randomRuns(t, randomProgram) }

// TestRandomAggregates is the same with aggregates. A row of which only the transition of
// one overflows must leave the states of all as they are.
func TestRandomAggregates(t *testing.T) { randomRuns(t, randomAgg) }

// TestRandomGroups is the same with keys.
func TestRandomGroups(t *testing.T) { randomRuns(t, randomGroups) }

type programs func(*rand.Rand, shape) (jit.KernelProgram, []jit.Value)

func randomRuns(t *testing.T, program programs) {
	n := 800
	if testing.Short() {
		n = 60
	}
	if s := os.Getenv("GOOPG_JIT_PROGRAMS"); s != "" {
		fmt.Sscan(s, &n)
	}
	const groups = 4
	var mu sync.Mutex
	var sound, damaged verdicts
	t.Run("group", func(t *testing.T) {
		for g := range groups {
			t.Run(fmt.Sprint(g), func(t *testing.T) {
				t.Parallel()
				for i := range n / groups {
					a, b := randomRun(t, program, int64(groups*i+g))
					mu.Lock()
					sound.add(a)
					damaged.add(b)
					mu.Unlock()
				}
			})
		}
	})
	t.Logf("sound tuples: %v", sound)
	t.Logf("damaged tuples: %v", damaged)
	// A test that compares redo with redo proves nothing.
	share := func(n int, v verdicts) float64 { return float64(n) / float64(max(v.rows, 1)) }
	if share(sound.pass, sound) < 0.25 || share(sound.redo, sound) > 0.35 || share(damaged.pass, damaged) < 0.1 {
		t.Error("too few rows pass")
	}
}

// randomRun compares one random program, compiled in two ways.
func randomRun(t *testing.T, program programs, seed int64) (sound, damaged verdicts) {
	r := rand.New(rand.NewSource(seed))
	sh := shape{columns: 12, conjuncts: 3, depth: 3, results: 6}
	if r.Intn(20) == 0 {
		sh = shape{columns: jit.MaxColumns, conjuncts: 5, depth: 4, results: jit.MaxResults}
	}
	kp, values := program(r, sh)
	p, err := jit.NewKernelProgram(kp)
	if err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
		tp := newTestPage(t)
		at := r.Intn(len(variants))
		comparisons := []*comparison{compare(t, p, values, variants[at]), compare(t, p, values, variants[(at+1+r.Intn(len(variants)-1))%len(variants)])}
		for range 6 {
			tp.reset()
			tp.fill(r, p.Columns, 1+r.Intn(jit.MaxRows))
			if len(tp.rows) == 0 {
				continue
			}
			tp.atEnd()
			first := 0
			if r.Intn(3) == 0 {
				first = r.Intn(len(tp.rows))
			}
			states := make([]jit.AggState, len(p.Aggs))
			for i, a := range p.Aggs {
				states[i] = randomState(r, a)
			}
			for _, c := range comparisons {
				c.setStates(states)
				sound.add(c.run(tp, first, len(tp.rows)))
			}
			tp.damage(r)
			for _, c := range comparisons {
				damaged.add(c.run(tp, 0, len(tp.rows)))
			}
		}
	})
	return sound, damaged
}

// FuzzKernel compares the program and page that a seed makes, after changes to the bytes of
// the tuples and to the rows. The gate runs it on these inputs only; for more:
//
//	go test -run '^$' -fuzz FuzzKernel -fuzztime 5m -parallel 4 ./llvmjit
func FuzzKernel(f *testing.F) {
	for seed := range int64(20) {
		f.Add(seed, []byte{})
		f.Add(seed, []byte{0, 0, 0, 1, 1, 9, 0xFF, 2, 0x80, 3, 3, 0xFF})
	}
	f.Fuzz(func(t *testing.T, seed int64, changes []byte) {
		r := rand.New(rand.NewSource(seed))
		kp, values := []programs{randomProgram, randomAgg, randomGroups}[uint64(seed)%3](r, shape{columns: 8, conjuncts: 2, depth: 3, results: 4})
		p, err := jit.NewKernelProgram(kp)
		if err != nil {
			t.Fatal(err)
		}
		tp := newTestPage(t)
		tp.fill(r, p.Columns, 1+r.Intn(20))
		if len(tp.rows) == 0 {
			return
		}
		tp.atEnd()
		// Each change is the number of a row, a position and a byte.
		for ; len(changes) >= 3; changes = changes[3:] {
			row := &tp.rows[int(changes[0])%len(tp.rows)]
			at, b := int(changes[1]), changes[2]
			switch {
			case at < 240:
				if at += int(row.Data); at < jit.PageSize {
					tp.page[at] = b
				}
			case at < 248:
				fields := unsafe.Slice((*byte)(unsafe.Pointer(&row.Natts)), 8)
				fields[at-240] = b
			default:
				if at += int(row.Bitmap) - 248; at < jit.PageSize {
					tp.page[at] = b
				}
			}
		}
		compare(t, p, values, variants[int(uint64(seed)%uint64(len(variants)))]).run(tp, 0, len(tp.rows))
	})
}
