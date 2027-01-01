package llvmjit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
)

func TestVersionAndTarget(t *testing.T) {
	if !strings.HasPrefix(Version(), "23.") {
		t.Errorf("LLVM version %q, want 23", Version())
	}
	h := HostTarget()
	if !strings.HasPrefix(h.Triple, "x86_64-") || h.CPU == "" || !strings.Contains(h.Features, "+sse2") {
		t.Errorf("unexpected host %+v", h)
	}
}

// filter is `a = 1`, with a as the result.
func filter(t testing.TB) (*jit.KernelProgram, []jit.Value) {
	t.Helper()
	p, err := jit.NewKernelProgram(jit.KernelProgram{
		Columns: []jit.Column{{Len: 4, Align: 4, Kind: jit.ColumnInt4}},
		Consts:  []jit.Const{{Class: jit.ClassInt}},
		Regs:    []jit.Class{jit.ClassInt, jit.ClassInt, jit.ClassBool},
		Steps: []jit.Step{
			{Op: jit.EEOP_SCAN_FETCHSOME, Num: 1},
			{Op: jit.EEOP_SCAN_VAR, Out: 0},
			{Op: jit.EEOP_CONST, Out: 1},
			{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnEq, Out: 2, Args: [2]jit.Reg{0, 1}},
			{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{2}},
			{Op: jit.EEOP_DONE_RETURN},
		},
		Results: []jit.Reg{0},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, []jit.Value{{Class: jit.ClassInt, Int: 1}}
}

// filterPage has rows with a = 0, 1, 2, 0, 1, 2, ...
func filterPage() ([]byte, []jit.Row) {
	page, rows := make([]byte, jit.PageSize), make([]jit.Row, 100)
	for i := range rows {
		at := jit.PageSize - 8*(i+1)
		page[at] = byte(i % 3)
		rows[i] = jit.Row{Slot: uint16(i + 1), Natts: 1, Data: uint16(at), End: uint16(at + 4)}
	}
	return page, rows
}

// useFilter compiles filter for a statement, runs it and ends the statement.
func useFilter(t testing.TB, flags jit.Flags) (code string) {
	p, values := filter(t)
	c := jit.New(flags)
	defer c.Release()
	k, err := c.Compile(context.Background(), t, 0, p)
	if k == nil || err != nil {
		t.Errorf("no kernel, %v", err)
		return ""
	}
	st, err := k.NewState(values)
	if err != nil {
		t.Error(err)
		return ""
	}
	c.Own(st)
	page, rows := filterPage()
	sel := st.Run(page, unsafe.Pointer(&rows[0]), 0, len(rows))
	if len(sel) != 33 || sel[0] != 1 || sel[32] != 97 || st.Result(0).Val[32] != 1 {
		t.Errorf("selected %v", sel)
	}
	if i := c.Instrumentation(); i.CreatedFunctions != 2 {
		t.Errorf("%+v", i)
	}
	return fmt.Sprintf("%T", k.Code)
}

// The provider registers itself, and stands back if the environment asks for the
// interpreter. That is decided when the process starts, so it takes another one.
func TestRegistration(t *testing.T) {
	const child = "GOOPG_TEST_REGISTRATION"
	if os.Getenv(child) != "" {
		if ok, err := jit.Available(); !ok || err != nil {
			t.Fatal(ok, err)
		}
		fmt.Println("code:", useFilter(t, flagsLess))
		return
	}
	for provider, want := range map[string]string{"": "*llvmjit.code", "interp": "*jit.interpreted"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRegistration$")
		cmd.Env = append(os.Environ(), child+"=1", "GOOPG_JIT_PROVIDER="+provider)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "code: "+want+"\n") {
			t.Errorf("GOOPG_JIT_PROVIDER=%s: %v, want %s\n%s", provider, err, want, out)
		}
	}
}

// CompileDump writes the module before and after the passes. A file that cannot be written does
// no harm.
func TestCompileDump(t *testing.T) {
	p, _ := filter(t)
	dir := t.TempDir()
	for _, prefix := range []string{dir + "/42", dir + "/missing/42"} {
		c, err := provider{}.CompileDump(p, flagsLess, new(jit.Instrumentation), prefix)
		if err != nil {
			t.Fatal(err)
		}
		c.Free()
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("files %v", files)
	}
	var texts []string
	for i, name := range []*regexp.Regexp{regexp.MustCompile(`^42\.(\d+)\.bc$`), regexp.MustCompile(`^42\.(\d+)\.optimized\.bc$`)} {
		m := name.FindStringSubmatch(files[i].Name())
		if m == nil {
			t.Fatalf("file %s, want %s", files[i].Name(), name)
		}
		data, err := os.ReadFile(dir + "/" + files[i].Name())
		if err != nil {
			t.Fatal(err)
		}
		ctx := llvm.NewContext()
		defer ctx.Close()
		mod, err := ir.ParseBitcodeBytes(ctx, data)
		if err != nil {
			t.Fatal(err)
		}
		defer mod.Close()
		if text := mod.String(); !strings.Contains(text, "@kernel_"+m[1]+"_0(") {
			t.Errorf("%s does not define its kernel:\n%s", files[i].Name(), text)
		} else {
			texts = append(texts, text)
		}
	}
	if len(texts) == 2 && texts[0] == texts[1] {
		t.Error("the passes have changed nothing")
	}
}

// Generated code, the library too, can call only what LLVM needs for itself.
func TestCheckSymbols(t *testing.T) {
	s := testSessions()[0]
	calling := func(callee string) error {
		o, err := s.object(optLess, new(jit.Instrumentation), nil, func(m *ir.Module) {
			sh := newShared(m.Context())
			e := sh.function(m, "f", sh.i32)
			e.MoveToEnd(e.block("entry"))
			e.Ret(e.call(m.NewFunction(callee, m.Context().Fn(sh.i32, nil, false))))
			e.Close()
		})
		if err == nil {
			o.Close()
		}
		return err
	}
	if err := calling("memcmp"); err != nil {
		t.Error(err)
	}
	if err := calling("getpid"); err == nil || !strings.Contains(err.Error(), "getpid") {
		t.Errorf("a call of getpid: %v", err)
	}
}

type stuckTracker struct{}

func (stuckTracker) Remove() error { return errors.New("stuck") }

// An error while code is released is logged: nobody could handle it.
func TestFailedRelease(t *testing.T) {
	var log strings.Builder
	old := jit.Logger()
	jit.SetLogger(slog.New(slog.NewTextHandler(&log, nil)))
	defer jit.SetLogger(old)
	(&code{tracker: stuckTracker{}}).Free()
	if !strings.Contains(log.String(), "stuck") {
		t.Errorf("log: %q", log.String())
	}
}

// What a kernel relies on is checked before each call.
func TestCallChecks(t *testing.T) {
	p, values := filter(t)
	c, err := testSessions()[0].compile(p, flagsLess, new(jit.Instrumentation), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Free()
	st, err := (&jit.Kernel{Program: p, Code: c}).NewState(values)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Free()
	page, _ := filterPage()
	rows := make([]jit.Row, jit.MaxRows+1)
	block := make([]byte, p.Layout().Data)
	header := (*jit.StateHeader)(unsafe.Pointer(&block[0]))
	for name, call := range map[string]func(){
		"too many rows":    func() { st.Run(page, unsafe.Pointer(&rows[0]), 0, jit.MaxRows+1) },
		"half a page":      func() { st.Run(page[:4096], unsafe.Pointer(&rows[0]), 0, 1) },
		"rows from 2 to 1": func() { st.Run(page, unsafe.Pointer(&rows[0]), 2, 1) },
		"292 rows, directly": func() {
			*header = jit.StateHeader{Count: jit.MaxRows + 1}
			c.Call(page, unsafe.Pointer(&rows[0]), block)
		},
		"row -1": func() { *header = jit.StateHeader{First: -1, Count: 1}; c.Call(page, unsafe.Pointer(&rows[0]), block) },
		"a full block": func() {
			*header = jit.StateHeader{Count: 1, NSel: jit.MaxRows}
			c.Call(page, unsafe.Pointer(&rows[0]), block)
		},
		"a short block": func() {
			*header = jit.StateHeader{Count: 1}
			c.Call(page, unsafe.Pointer(&rows[0]), block[:len(block)-8])
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: the call was made", name)
				}
			}()
			call()
		}()
	}
	if n := len(st.Run(page, unsafe.Pointer(&rows[0]), 5, 5)); n != 0 {
		t.Errorf("no rows: %d selected", n)
	}
}

// A compilation that fails, here with a panic, gives everything back.
func TestFailedCompilation(t *testing.T) {
	s, err := hostSession()
	if err != nil {
		t.Fatal(err)
	}
	p, _ := filter(t)
	broken := *p
	broken.Steps = append([]jit.Step{{Op: 200}}, p.Steps...)
	if supports(&broken) {
		t.Fatal("operation 200 is supported")
	}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("operation 200 was compiled")
			}
		}()
		s.compile(&broken, flagsLess, new(jit.Instrumentation), nil)
	}()
	useFilter(t, flagsLess)
}

// Many statements at once compile, run and release; run it with -race.
func TestConcurrentUse(t *testing.T) {
	before := cBlocks.Load()
	rounds := 40
	if testing.Short() {
		rounds = 5
	}
	var wg sync.WaitGroup
	for g := range 2 * runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := range rounds {
				flags := flagsLess
				if (g+i)%4 == 0 {
					flags |= jit.PGJIT_OPT3
				}
				useFilter(t, flags)
			}
		})
	}
	wg.Wait()
	if n := cBlocks.Load() - before; n != 0 {
		t.Errorf("%d state blocks were not freed", n)
	}
}

// A statement and its workers share one kernel, and the last to end frees it.
func TestWorkersShareKernel(t *testing.T) {
	p, values := filter(t)
	c := jit.New(flagsLess)
	page, rows := filterPage()
	var wg sync.WaitGroup
	for range 8 {
		c.Retain()
		wg.Go(func() {
			defer c.Release()
			k, err := c.Compile(context.Background(), t, 0, p)
			if k == nil || err != nil {
				t.Error("no kernel", err)
				return
			}
			st, err := k.NewState(values)
			if err != nil {
				t.Error(err)
				return
			}
			c.Own(st)
			for range 500 {
				if n := len(st.Run(page, unsafe.Pointer(&rows[0]), 0, len(rows))); n != 33 {
					t.Errorf("%d rows", n)
					return
				}
			}
		})
	}
	c.Release()
	wg.Wait()
}

// The memory of the process does not grow with the number of compilations.
func TestNoLeak(t *testing.T) {
	cycles := 1000
	if s := os.Getenv("GOOPG_JIT_LEAK_CYCLES"); s != "" {
		fmt.Sscan(s, &cycles)
	}
	if testing.Short() {
		cycles = 300
	}
	r := rand.New(rand.NewSource(1))
	var programs []*jit.KernelProgram
	for len(programs) < 20 {
		kp, _ := randomProgram(r, shape{columns: 5, conjuncts: 2, depth: 2, results: 3})
		if p, err := jit.NewKernelProgram(kp); err == nil {
			programs = append(programs, p)
		}
	}
	run := func(n int) {
		for i := range n {
			c, err := testSessions()[0].compile(programs[i%len(programs)], flagsLess, new(jit.Instrumentation), nil)
			if err != nil {
				t.Fatal(err)
			}
			c.Free()
		}
	}
	run(cycles / 4)
	before := residentBytes(t)
	run(cycles)
	grown := residentBytes(t) - before
	t.Logf("%d cycles: %d kB more", cycles, grown>>10)
	if grown > 16<<20 {
		t.Errorf("%d cycles took %d MB", cycles, grown>>20)
	}
}

func residentBytes(t *testing.T) int64 {
	runtime.GC()
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		t.Skip(err)
	}
	var size, resident int64
	if _, err := fmt.Sscan(string(b), &size, &resident); err != nil {
		t.Fatal(err)
	}
	return resident * int64(os.Getpagesize())
}
