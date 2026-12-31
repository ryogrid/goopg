// Package llvmjit is goopg's LLVM JIT provider, the counterpart of PostgreSQL's
// src/backend/jit/llvm. It is the only package with cgo and the only one that
// imports go-llvm.
//
// Design: docs/design/jit/04-provider-llvm.md.
package llvmjit

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm"
	"github.com/kkkunny/go-llvm/ir"
	orc "github.com/kkkunny/go-llvm/jit"
	"github.com/kkkunny/go-llvm/pass"
	"github.com/kkkunny/go-llvm/target"
)

// Version returns the version of the LLVM that the provider was built with.
func Version() string { return llvm.Version }

// Host describes the machine that code is generated for.
type Host struct {
	Triple   string
	CPU      string
	Features string
}

// HostTarget returns the triple, CPU and CPU features of this machine.
func HostTarget() Host {
	return Host{
		Triple:   target.DefaultTriple(),
		CPU:      target.HostCPUName(),
		Features: target.HostCPUFeatures(),
	}
}

// provider implements jit.Provider (_PG_jit_provider_init).
type provider struct{}

// The session of the process, for the machine that it runs on. PostgreSQL has one in each
// backend.
var hostSession = sync.OnceValues(func() (*session, error) { return newSession(HostTarget()) })

func (provider) Init() error {
	_, err := hostSession()
	return err
}

func (provider) Supports(p jit.Program, _ jit.Flags) bool {
	k, ok := p.(*jit.KernelProgram)
	return ok && supports(k)
}

func (provider) Compile(p jit.Program, flags jit.Flags, instr *jit.Instrumentation) (jit.Code, error) {
	k, ok := p.(*jit.KernelProgram)
	if !ok {
		return nil, fmt.Errorf("a program of type %T", p)
	}
	s, err := hostSession()
	if err != nil {
		return nil, err
	}
	return s.compile(k, flags, instr)
}

// session is what llvm_session_initialize sets up. It is safe for concurrent use.
type session struct {
	host   Host
	native target.Target
	lljit  *orc.LLJIT

	// compiling bounds the memory and the processors that compilations take.
	compiling  chan struct{}
	generation atomic.Uint64

	// dump, if set, gets each module as generated, and after the passes. It is for
	// jit_dump_bitcode, which does not reach a provider yet, and for the tests.
	dump func(name string, optimized bool, mod *ir.Module)

	mu       sync.Mutex
	machines [2][]*target.TargetMachine // that are not in use, by optLevel
}

func newSession(host Host) (*session, error) {
	if err := target.InitNative(); err != nil {
		return nil, err
	}
	native, err := target.NativeTarget()
	if err != nil {
		return nil, err
	}
	s := &session{host: host, native: native, compiling: make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2))}
	// The first machine shows whether the target works.
	tm, err := s.machine(optLess)
	if err != nil {
		return nil, err
	}
	s.putMachine(optLess, tm)
	s.lljit, err = orc.NewLLJIT()
	return s, err
}

// optLevel is PostgreSQL's choice between llvm_opt0_targetmachine and
// llvm_opt3_targetmachine. Code generation without optimisation makes code that is slower
// than Go's, so the lower one is Less.
type optLevel int

const (
	optLess optLevel = iota
	optAggressive
)

// The passes for the two levels. PostgreSQL's lower one is little more than mem2reg, and
// the generated code is in SSA form already. More passes there made it at most 10 % faster,
// if at all, for as much more compile time.
var passes = [2]string{
	optLess:       "function(early-cse)",
	optAggressive: "default<O3>",
}

// machine takes a target machine from the pool: it is not safe for concurrent use.
func (s *session) machine(level optLevel) (*target.TargetMachine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if free := s.machines[level]; len(free) > 0 {
		s.machines[level] = free[:len(free)-1]
		return free[len(free)-1], nil
	}
	codegen := target.OptLess
	if level == optAggressive {
		codegen = target.OptAggressive
	}
	return target.NewTargetMachine(s.native, s.host.Triple, s.host.CPU, s.host.Features, codegen, target.RelocPIC, target.CodeModelJITDefault)
}

func (s *session) putMachine(level optLevel, tm *target.TargetMachine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.machines[level] = append(s.machines[level], tm)
}

// code is a kernel in the memory of the LLJIT.
type code struct {
	entry   uintptr
	size    int // of the state block, without data
	input   int // the length of the page, or -1 for the strings of a join
	maxRows int32
	tracker orc.ResourceTracker
}

// Call implements jit.Code. The kernel relies on what is checked here.
func (c *code) Call(page []byte, rows unsafe.Pointer, block []byte) int32 {
	h := (*jit.StateHeader)(unsafe.Pointer(&block[0]))
	if c.input >= 0 && len(page) != c.input || len(block) < c.size ||
		h.First < 0 || h.First > h.Count || h.Count > c.maxRows || h.NSel < 0 || h.NSel > c.maxRows-(h.Count-h.First) {
		panic(fmt.Sprintf("jit: a page of %d bytes, a block of %d with %+v", len(page), len(block), *h))
	}
	return callKernel(c.entry, unsafe.Pointer(unsafe.SliceData(page)), rows, uintptr(unsafe.Pointer(h)))
}

// Alloc implements jit.Code.
func (c *code) Alloc(size int) jit.Memory { return allocMemory(size) }

// Free implements jit.Code (llvm_release_context).
func (c *code) Free() {
	if err := c.tracker.Remove(); err != nil {
		panic(err)
	}
}

// compile is llvm_compile_module, for a module with one kernel. A panic of go-llvm, which
// is how it reports a wrong use, goes to package jit as a failure; all is given back then.
func (s *session) compile(p *jit.KernelProgram, flags jit.Flags, instr *jit.Instrumentation) (*code, error) {
	s.compiling <- struct{}{}
	defer func() { <-s.compiling }()

	level := optLess
	if flags&jit.PGJIT_OPT3 != 0 && len(p.Columns) <= jit.MaxOptimized {
		level = optAggressive
	}
	tm, err := s.machine(level)
	if err != nil {
		return nil, err
	}
	defer s.putMachine(level, tm)

	name := fmt.Sprintf("kernel_%d_0", s.generation.Add(1)) // llvm_expand_funcname
	object, err := s.object(p, name, tm, level, flags, instr)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	defer func() { instr.Emission += time.Since(start) }()
	if err := checkSymbols(object.Bytes()); err != nil {
		object.Close()
		return nil, err
	}
	c := &code{size: p.Layout().Data, input: jit.PageSize, maxRows: jit.MaxRows, tracker: s.lljit.NewResourceTracker()}
	if p.Kind == jit.KernelJoin {
		c.input, c.maxRows = -1, jit.BlockRows
	}
	if err := c.tracker.AddObjectFile(object); err != nil {
		c.tracker.Remove()
		return nil, err
	}
	entry, err := s.lljit.Lookup(name)
	if err != nil {
		c.tracker.Remove()
		return nil, err
	}
	c.entry = uintptr(entry)
	return c, nil
}

// object generates the kernel, optimises it (llvm_optimize_module) and returns the object
// file.
func (s *session) object(p *jit.KernelProgram, name string, tm *target.TargetMachine, level optLevel, flags jit.Flags, instr *jit.Instrumentation) (*llvm.MemoryBuffer, error) {
	ctx := llvm.NewContext()
	defer ctx.Close() // and with it the module
	mod, err := generate(ctx, tm, p, name, flags, instr)
	if err != nil {
		return nil, err
	}
	defer mod.Close()
	if s.dump != nil {
		s.dump(name, false, mod)
	}
	start := time.Now()
	if err := pass.RunPasses(mod, passes[level], pass.WithTargetMachine(tm)); err != nil {
		return nil, err
	}
	optimized := time.Now()
	instr.Optimization += optimized.Sub(start)
	if s.dump != nil {
		s.dump(name, true, mod)
	}
	object, err := tm.Emit(mod, target.ObjectFile)
	instr.Emission += time.Since(optimized)
	return object, err
}

// generate makes the module and verifies it.
func generate(ctx *llvm.Context, tm *target.TargetMachine, p *jit.KernelProgram, name string, flags jit.Flags, instr *jit.Instrumentation) (*ir.Module, error) {
	start := time.Now()
	defer func() { instr.Generation += time.Since(start) }()
	mod := ir.NewModule(ctx, "goopg")
	tm.ApplyTo(mod)
	compileKernel(mod, p, name, flags, instr)
	if err := mod.Verify(); err != nil {
		return nil, fmt.Errorf("%w\n%s", err, p)
	}
	return mod, nil
}
