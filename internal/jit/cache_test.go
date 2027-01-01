package jit_test

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/jit/jittest"
)

// useCache compiles p in a statement of its own, and returns its context and kernel.
func useCache(t *testing.T, flags jit.Flags, p *jittest.Program) (*jit.Context, *jit.Kernel) {
	t.Helper()
	c := jit.New(flags)
	k, err := c.Compile(context.Background(), 1, 0, p)
	if k == nil || err != nil {
		t.Fatalf("%+v: %v, %v", p, k, err)
	}
	return c, k
}

// A kernel stays for the next statement, which counts its functions but no time.
func TestCache(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	restore := jit.SetCacheSize(1 << 20)
	first, k := useCache(t, all, &jittest.Program{Name: "p", Expressions: 1})
	first.Release()
	if st := jit.Cache(); st.Kernels != 1 || st.Idle != 1 || st.Size < jittest.CodeSize || p.Freed.Load() != 0 {
		t.Errorf("%+v, %d freed", st, p.Freed.Load())
	}
	second, k2 := useCache(t, all, &jittest.Program{Name: "p", Expressions: 1})
	third, k3 := useCache(t, all, &jittest.Program{Name: "p", Expressions: 1})
	if k2 != k || k3 != k || p.Compiled.Load() != 1 {
		t.Errorf("%d compilations", p.Compiled.Load())
	}
	if got, want := second.Instrumentation(), (jit.Instrumentation{CreatedFunctions: 1}); got != want {
		t.Errorf("instrumentation %+v, want %+v", got, want)
	}
	if st := jit.Cache(); st.Idle != 0 || st.Hits != 2 || st.Misses != 1 {
		t.Errorf("%+v", st)
	}

	// What is in use stays in any case.
	restore()
	second.Release()
	if st := jit.Cache(); st.Kernels != 1 || p.Freed.Load() != 0 {
		t.Errorf("%+v, %d freed", st, p.Freed.Load())
	}
	third.Release()
	if st := jit.Cache(); st.Kernels != 0 || st.Size != 0 || p.Freed.Load() != 1 {
		t.Errorf("%+v, %d freed", st, p.Freed.Load())
	}
}

// All that changes the code separates kernels. One with all the code also serves those who
// need less.
func TestCacheKey(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	defer jit.SetCacheSize(1 << 20)()
	want := int32(0)
	for _, x := range []struct {
		flags jit.Flags
		prog  jittest.Program
		isNew bool
	}{
		{all, jittest.Program{Name: "p"}, true},
		{all, jittest.Program{Name: "q"}, true},
		{all &^ jit.PGJIT_DEFORM, jittest.Program{Name: "p"}, true},
		{all | jit.PGJIT_OPT3, jittest.Program{Name: "p", Narrow: true}, true},
		{all | jit.PGJIT_OPT3, jittest.Program{Name: "p"}, true},
		{all | jit.PGJIT_OPT3, jittest.Program{Name: "p", Narrow: true}, false},
		{all, jittest.Program{Name: "p", Narrow: true}, false},
		{all, jittest.Program{Name: "p"}, false},
	} {
		c, k := useCache(t, x.flags, &x.prog)
		if x.isNew {
			want++
		} else if k.Program.(*jittest.Program).Narrow {
			t.Errorf("%+v has a narrow kernel", x)
		}
		c.Release()
		if n := p.Compiled.Load(); n != want {
			t.Fatalf("%+v: %d compilations, want %d", x, n, want)
		}
	}
}

// A statement that dumps its modules has them compiled anew, and for itself alone.
func TestCacheDump(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	defer jit.SetCacheSize(1 << 20)()
	use := func(dump string, narrow bool) int32 {
		c := jit.New(all)
		defer c.Release()
		c.Dump(dump)
		if k, err := c.Compile(context.Background(), 1, 0, &jittest.Program{Name: "p", Narrow: narrow}); k == nil || err != nil {
			t.Fatalf("%v, %v", k, err)
		}
		return p.Compiled.Load()
	}
	if n := use("", false); n != 1 || p.Dumped.Load() != nil {
		t.Errorf("without a dump: %d compilations", n)
	}
	for want := int32(2); want <= 4; want++ {
		if n := use("dir/7", want == 4); n != want || *p.Dumped.Load() != "dir/7" {
			t.Errorf("%d compilations, want %d; prefix %q", n, want, *p.Dumped.Load())
		}
	}
	if n := use("", false); n != 4 || jit.Cache().Kernels != 4 {
		t.Errorf("%d compilations, %+v", n, jit.Cache())
	}
	jit.SetCacheSize(0)()
	if st := jit.Cache(); st.Kernels != 0 || st.Size != 0 || p.Freed.Load() != 4 {
		t.Errorf("%+v, %d freed", st, p.Freed.Load())
	}
}

// Beyond the limit the kernels go that have not been used for the longest time.
func TestCacheEviction(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	defer jit.SetCacheSize(3*jittest.CodeSize + 100)()
	use := func(name string) (compiled bool) {
		n := p.Compiled.Load()
		c, _ := useCache(t, all, &jittest.Program{Name: name})
		c.Release()
		return p.Compiled.Load() > n
	}
	use("a")
	use("b")
	use("c")
	use("a")
	held, _ := useCache(t, all, &jittest.Program{Name: "c"})
	defer held.Release()
	if !use("d") || p.Freed.Load() != 1 || use("a") || use("d") || use("c") || !use("b") {
		t.Errorf("%d freed, %+v", p.Freed.Load(), jit.Cache())
	}
	if st := jit.Cache(); st.Kernels != 3 || st.Size > 3*jittest.CodeSize+100 {
		t.Errorf("%+v", st)
	}
}

// Sessions that want the same kernel at the same time have it compiled once. It goes on if
// all of them end, and the next one has it.
func TestCacheOneCompilation(t *testing.T) {
	p := (&jittest.Provider{Gate: make(chan struct{})}).Install(t)
	defer jit.SetCacheSize(1 << 20)()
	prog := &jittest.Program{Name: "p", Expressions: 1}
	contexts := make([]*jit.Context, 8)
	for i := range contexts {
		contexts[i] = jit.New(all)
		e, err := contexts[i].Entry(1, 0, prog)
		if err != nil {
			t.Fatal(err)
		}
		e.Start(prog)
	}
	waitFor(t, "the compiler", func() bool { return p.Started.Load() > 0 })
	for _, c := range contexts[:4] {
		c.Release()
	}
	close(p.Gate)
	timed := 0
	for _, c := range contexts[4:] {
		if err := c.Wait(context.Background()); err != nil {
			t.Error(err)
		}
		if n := c.Instrumentation(); n.CreatedFunctions != 1 {
			t.Errorf("%+v", n)
		} else if n.Emission > 0 {
			timed++
		}
		c.Release()
	}
	if timed > 1 || p.Started.Load() != 1 {
		t.Errorf("%d compilations, %d with times", p.Started.Load(), timed)
	}

	p.Gate = make(chan struct{})
	other := &jittest.Program{Name: "q"}
	c := jit.New(all)
	e, _ := c.Entry(1, 0, other)
	e.Start(other)
	waitFor(t, "the compiler", func() bool { return p.Started.Load() == 2 })
	c.Release()
	close(p.Gate)
	waitFor(t, "the end of the compilation", func() bool { return jit.Compiling() == 0 })
	c, _ = useCache(t, all, other)
	c.Release()
	if p.Started.Load() != 2 {
		t.Error("compiled again")
	}
}

// Statements come and go while kernels are compiled, used and evicted; run it with -race.
// The kernels say if they are called after they have been freed, or freed twice.
func TestCacheConcurrent(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	restore := jit.SetCacheSize(5 * jittest.CodeSize)
	fails := []string{"", "", "", "", "broken"}
	rounds := 3000
	if testing.Short() {
		rounds = 300
	}
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			r := rand.New(rand.NewSource(int64(g)))
			for range rounds {
				c := jit.New(all)
				for range 1 + r.Intn(3) {
					n := r.Intn(12)
					prog := &jittest.Program{Name: fmt.Sprint(n), Fail: fails[n%len(fails)], Narrow: r.Intn(3) == 0}
					e, err := c.Entry(n, 0, prog)
					if err != nil {
						t.Error(err)
						continue
					}
					e.Start(prog)
					if prog.Narrow && r.Intn(2) == 0 {
						e.Replace(&jittest.Program{Name: prog.Name, Fail: prog.Fail})
					}
					if r.Intn(2) == 0 {
						_ = e.Wait(context.Background())
					}
					if k, _ := e.Kernel(); k != nil {
						k.Code.Call(nil, nil, nil)
					}
				}
				c.Release()
			}
		})
	}
	wg.Wait()
	waitFor(t, "the end of the compilations", func() bool { return jit.Compiling() == 0 })
	if st := jit.Cache(); st.Idle != st.Kernels || st.Size > 5*jittest.CodeSize || st.Hits == 0 {
		t.Errorf("%+v", st)
	}
	restore()
	if st := jit.Cache(); st.Kernels != 0 || st.Size != 0 || p.Freed.Load() != p.Compiled.Load() {
		t.Errorf("%+v, %d compiled, %d freed", st, p.Compiled.Load(), p.Freed.Load())
	}
}
