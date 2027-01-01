// Package jittest has a JIT provider for tests, which generates nothing.
package jittest

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
)

// Times are what the provider says each compilation took.
var Times = jit.Instrumentation{
	Generation: 1259 * time.Microsecond, Deform: 34 * time.Microsecond,
	Optimization: 797 * time.Microsecond, Emission: 5048 * time.Microsecond,
}

// Provider compiles every Program. It counts what it has done.
type Provider struct {
	InitErr error         // returned by Init
	Gate    chan struct{} // if set, Compile waits until it is closed

	Inits, Started, Compiled, Freed atomic.Int32

	Dumped atomic.Pointer[string] // the prefix of the last CompileDump
}

// Install makes p the provider for the time of the test.
func (p *Provider) Install(t testing.TB) *Provider {
	t.Cleanup(jit.ReplaceProvider(p))
	return p
}

// Init is jit.Provider's.
func (p *Provider) Init() error {
	p.Inits.Add(1)
	return p.InitErr
}

// Supports is jit.Provider's. The programs of operators are not for it.
func (p *Provider) Supports(prog jit.Program, _ jit.Flags) bool {
	own, ok := prog.(*Program)
	return ok && !own.Unsupported
}

// Compile is jit.Provider's.
func (p *Provider) Compile(prog jit.Program, _ jit.Flags, instr *jit.Instrumentation) (jit.Code, error) {
	p.Started.Add(1)
	if p.Gate != nil {
		<-p.Gate
	}
	switch prog.(*Program).Fail {
	case "", "free":
	case "panic":
		panic("jittest: asked for")
	default:
		return nil, errors.New(prog.(*Program).Fail)
	}
	instr.Add(Times)
	p.Compiled.Add(1)
	return &code{p: p, failFree: prog.(*Program).Fail == "free"}, nil
}

// CompileDump is jit.Dumper's. It writes nothing.
func (p *Provider) CompileDump(prog jit.Program, flags jit.Flags, instr *jit.Instrumentation, prefix string) (jit.Code, error) {
	p.Dumped.Store(&prefix)
	return p.Compile(prog, flags, instr)
}

type code struct {
	p        *Provider
	failFree bool
	freed    atomic.Bool
}

// CodeSize is the size of each kernel.
const CodeSize = 1000

func (*code) Size() int { return CodeSize }

func (c *code) Free() {
	if c.freed.Swap(true) {
		panic("jittest: freed twice")
	}
	c.p.Freed.Add(1)
	if c.failFree {
		panic("jittest: asked for")
	}
}

// Call does nothing, but not after Free.
func (c *code) Call([]byte, unsafe.Pointer, []byte) int32 {
	if c.freed.Load() {
		panic("jittest: called after Free")
	}
	return 0
}

func (*code) Alloc(int) jit.Memory { panic("jittest: no memory") }

// Program is a program without content.
type Program struct {
	Name                 string
	Expressions, Deforms int
	Unsupported          bool
	Narrow               bool   // has less code than another with the same name
	Fail                 string // the error of Compile, "panic", or "free" for a panic of Free
}

// Key is jit.Program's.
func (p *Program) Key() string { return p.Name }

// RedoBitmaps is that of a jit.KernelProgram.
func (p *Program) RedoBitmaps() bool { return p.Narrow }

// Functions is jit.Program's.
func (p *Program) Functions() (expressions, deforms int) { return p.Expressions, p.Deforms }
