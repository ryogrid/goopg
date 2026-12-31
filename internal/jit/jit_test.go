package jit_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/jit/jittest"
)

const all = jit.PGJIT_PERFORM | jit.PGJIT_EXPR | jit.PGJIT_DEFORM

// TestFlags: the rows follow planner.c:586-609.
func TestFlags(t *testing.T) {
	const (
		P, O, I = jit.PGJIT_PERFORM, jit.PGJIT_OPT3, jit.PGJIT_INLINE
		E, D    = jit.PGJIT_EXPR, jit.PGJIT_DEFORM
	)
	if P != 1 || O != 2 || I != 4 || E != 8 || D != 16 {
		t.Error("the values differ from jit.h")
	}
	for _, tc := range []struct {
		name                    string
		above, optimize, inline float64
		expr, deform            bool
		cost                    float64
		want                    jit.Flags
	}{
		{"below", 100, 500, 500, true, true, 99, 0},
		{"equal", 100, 500, 500, true, true, 100, 0},
		{"above", 100, 500, 500, true, true, 100.01, P | E | D},
		{"zero cost at threshold zero", 0, 0, 0, true, true, 0, 0},
		{"threshold zero", 0, 0, 0, true, true, 0.01, P | O | I | E | D},
		{"disabled", -1, 0, 0, true, true, 1e9, 0},
		{"optimize only", 100, 500, 1000, true, true, 600, P | O | E | D},
		{"inline only", 100, 1000, 500, true, true, 600, P | I | E | D},
		{"optimize and inline disabled", 100, -1, -1, true, true, 1e9, P | E | D},
		{"optimize below above", 100, 10, 10, true, true, 50, 0},
		{"no expressions", 100, -1, -1, false, true, 200, P | D},
		{"no deforming", 100, -1, -1, true, false, 200, P | E},
		{"neither", 100, -1, -1, false, false, 200, P},
	} {
		s := &jit.Settings{Expressions: tc.expr, TupleDeforming: tc.deform,
			AboveCost: tc.above, OptimizeAboveCost: tc.optimize, InlineAboveCost: tc.inline}
		if got := s.Flags(tc.cost); got != tc.want {
			t.Errorf("%s: %b, want %b", tc.name, got, tc.want)
		}
	}
	if got := (*jit.Settings)(nil).Flags(1e9); got != 0 {
		t.Errorf("jit = off: %b", got)
	}
}

func TestProviderMissing(t *testing.T) {
	t.Cleanup(jit.ReplaceProvider(nil))
	if ok, err := jit.Available(); ok || err != nil || jit.HasProvider() {
		t.Errorf("Available = %v, %v", ok, err)
	}
	c := jit.New(all)
	defer c.Release()
	if k, err := c.Compile(context.Background(), "n", 0, &jittest.Program{Name: "p"}); k != nil || err != nil {
		t.Errorf("Compile = %v, %v", k, err)
	}
}

// TestProviderBroken: one caller gets the error, and the provider is not tried again.
func TestProviderBroken(t *testing.T) {
	p := (&jittest.Provider{InitErr: errors.New("no such CPU")}).Install(t)
	if !jit.HasProvider() || p.Inits.Load() != 0 {
		t.Error("HasProvider has initialised the provider")
	}
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		n  int
	)
	for range 8 {
		wg.Go(func() {
			ok, err := jit.Available()
			mu.Lock()
			defer mu.Unlock()
			if ok {
				t.Error("available")
			}
			if err != nil {
				n++
				if want := "could not initialize the JIT provider: no such CPU"; err.Error() != want {
					t.Errorf("%q, want %q", err, want)
				}
			}
		})
	}
	wg.Wait()
	if n != 1 || p.Inits.Load() != 1 || jit.HasProvider() {
		t.Errorf("%d errors, %d Inits, HasProvider %v", n, p.Inits.Load(), jit.HasProvider())
	}
}

func TestRegisterTwice(t *testing.T) {
	t.Cleanup(jit.ReplaceProvider(nil))
	p := &jittest.Provider{}
	jit.Register(p)
	if ok, err := jit.Available(); !ok || err != nil {
		t.Errorf("Available = %v, %v", ok, err)
	}
	defer func() {
		if recover() == nil {
			t.Error("a second provider was accepted")
		}
	}()
	jit.Register(p)
}

// TestCompile: workers share a kernel, other nodes, roles and programs have their own.
func TestCompile(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	before := jit.OpenContexts()
	c := jit.New(all)
	type node struct{ _ int }
	a, b := &node{}, &node{}
	compile := func(n any, role jit.Role, key string) *jit.Kernel {
		k, err := c.Compile(context.Background(), n, role, &jittest.Program{Name: key, Expressions: 2, Deforms: 1})
		if k == nil || err != nil {
			t.Errorf("Compile = %v, %v", k, err)
		}
		return k
	}
	kernels := make([]*jit.Kernel, 8)
	var wg sync.WaitGroup
	for i := range kernels {
		c.Retain()
		wg.Go(func() {
			defer c.Release()
			kernels[i] = compile(a, 0, "x")
		})
	}
	wg.Wait()
	for _, k := range kernels {
		if k != kernels[0] {
			t.Error("the workers have different kernels")
		}
	}
	if compile(b, 0, "x") == kernels[0] || compile(a, 1, "x") == kernels[0] || compile(a, 0, "y") == kernels[0] {
		t.Error("a kernel was taken for another node, role or program")
	}
	want := jit.Instrumentation{CreatedFunctions: 12}
	for range 4 {
		want.Add(jittest.Times)
	}
	if got := c.Instrumentation(); got != want {
		t.Errorf("instrumentation %+v, want %+v", got, want)
	}
	if p.Compiled.Load() != 4 || p.Freed.Load() != 0 {
		t.Errorf("%d compiled, %d freed", p.Compiled.Load(), p.Freed.Load())
	}
	c.Release()
	if p.Freed.Load() != 4 || jit.OpenContexts() != before {
		t.Errorf("%d freed, %d contexts left", p.Freed.Load(), jit.OpenContexts()-before)
	}
	if k, err := c.Compile(context.Background(), a, 0, &jittest.Program{Name: "late"}); k != nil || err != nil {
		t.Errorf("Compile after the release = %v, %v", k, err)
	}
}

// TestCompileDeclined: in all these cases the operator uses its ordinary code.
func TestCompileDeclined(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	for _, tc := range []struct {
		name  string
		flags jit.Flags
		prog  jittest.Program
	}{
		{"no flags", 0, jittest.Program{}},
		{"no PERFORM", jit.PGJIT_EXPR, jittest.Program{}},
		{"no EXPR", jit.PGJIT_PERFORM | jit.PGJIT_DEFORM, jittest.Program{}},
		{"unsupported", all, jittest.Program{Unsupported: true}},
		{"error", all, jittest.Program{Fail: "broken"}},
		{"panic", all, jittest.Program{Fail: "panic"}},
	} {
		c := jit.New(tc.flags)
		tc.prog.Expressions = 1
		for range 2 {
			if k, err := c.Compile(context.Background(), 1, 0, &tc.prog); k != nil || err != nil {
				t.Errorf("%s: Compile = %v, %v", tc.name, k, err)
			}
		}
		if got := c.Instrumentation(); got != (jit.Instrumentation{}) {
			t.Errorf("%s: instrumentation %+v", tc.name, got)
		}
		c.Release()
	}
	if p.Compiled.Load() != 0 {
		t.Error("something was compiled")
	}
	var none *jit.Context
	if k, err := none.Compile(context.Background(), 1, 0, &jittest.Program{}); k != nil || err != nil {
		t.Errorf("nil context: %v, %v", k, err)
	}
	none.Retain()
	none.Release()
	none.FreeBlock(nil)
}

func TestCompileCancel(t *testing.T) {
	p := &jittest.Provider{Gate: make(chan struct{})}
	p.Install(t)
	c := jit.New(all)
	defer c.Release()
	first := make(chan *jit.Kernel)
	go func() {
		k, _ := c.Compile(context.Background(), 1, 0, &jittest.Program{Name: "p"})
		first <- k
	}()
	for p.Started.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Compile(ctx, 1, 0, &jittest.Program{Name: "p"}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	close(p.Gate)
	if <-first == nil {
		t.Error("the first caller has no kernel")
	}
}

func TestPrepare(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	c := jit.New(all)
	defer c.Release()
	for range 2 { // the second is the same program
		if err := c.Prepare(1, 0, &jittest.Program{Name: "p", Expressions: 2, Deforms: 1}); err != nil {
			t.Error(err)
		}
	}
	_ = c.Prepare(2, 0, &jittest.Program{Name: "p", Expressions: 2, Unsupported: true})
	if got, want := c.Instrumentation(), (jit.Instrumentation{CreatedFunctions: 3}); got != want {
		t.Errorf("instrumentation %+v, want %+v", got, want)
	}
	if p.Compiled.Load() != 0 {
		t.Error("the provider was asked to compile")
	}
}

type block struct {
	name string
	log  *[]string
}

func (b *block) Free() { *b.log = append(*b.log, b.name) }

// TestRelease: a worker that still runs keeps blocks and code, as after a panic of the
// leader.
func TestRelease(t *testing.T) {
	p := (&jittest.Provider{}).Install(t)
	c := jit.New(all)
	if _, err := c.Compile(context.Background(), 1, 0, &jittest.Program{Name: "p"}); err != nil {
		t.Fatal(err)
	}
	var log []string
	a, b := &block{"a", &log}, &block{"b", &log}
	c.Own(a)
	c.Own(b)
	c.FreeBlock(a)
	c.FreeBlock(a)
	c.Retain()
	c.Release()
	if got := strings.Join(log, ""); got != "a" || p.Freed.Load() != 0 {
		t.Errorf("while a worker runs: blocks %q, %d kernels freed", got, p.Freed.Load())
	}
	c.Release()
	if got := strings.Join(log, ""); got != "ab" || p.Freed.Load() != 1 {
		t.Errorf("at the end: blocks %q, %d kernels freed", got, p.Freed.Load())
	}
	c.FreeBlock(b)
	if len(log) != 2 {
		t.Error("a block was freed twice")
	}
	defer func() {
		if recover() == nil {
			t.Error("a second release was accepted")
		}
	}()
	c.Release()
}
