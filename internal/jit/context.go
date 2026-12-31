package jit

import (
	"context"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// Context is JitContext: what one execution of a plan has compiled. The statement and its
// parallel workers share it, and each of them holds a reference. The last one to go frees
// the state blocks and the code, so neither is freed while a worker can still run.
//
// An operator needs no reference of its own. Its Close does not run after a panic, so a
// count kept by operators would never come back to zero.
//
// Nobody has to wait for the compiler. An operator gets an Entry for its program, starts the
// compilation when it is worth it, goes on with its ordinary code, and looks from time to
// time whether the kernel is there.
//
// The methods accept a nil *Context, which compiles nothing.
type Context struct {
	flags Flags
	refs  atomic.Int32

	mu       sync.Mutex
	instr    Instrumentation   // the times
	entries  map[string]*Entry // by Program.Key
	blocks   map[Block]struct{}
	released chan struct{} // closed when the last reference has gone
}

// Role tells the kernels of one plan node apart.
type Role int

// Entry is one program of a statement: all plan nodes and workers that have the same
// program share its kernel.
type Entry struct {
	c    *Context
	prov Provider
	work atomic.Int64

	first, second version // of Start and of Replace

	// Under the lock of c.
	uses    map[use]struct{} // that Instrumentation counts
	counted int              // the functions for each of them, if there is a kernel or Prepare was called
}

// version is one compilation of the program.
type version struct {
	done chan struct{} // closed when kernel is final

	// Under the lock of the context, kernel only until done is closed.
	started bool
	kernel  *Kernel // nil if the compilation has failed
}

type use struct {
	node any // the plan node, by identity
	role Role
}

// Kernel is a compiled program. It lives as long as its Context.
type Kernel struct {
	Program Program
	Code    Code
}

// Block is memory that an operator needs for its kernel and that the Go runtime does not
// manage.
type Block interface{ Free() }

var open atomic.Int64

// OpenContexts is the number of contexts that have not been released
// (llvm_jit_context_in_use_count). With no statement running it is 0.
func OpenContexts() int64 { return open.Load() }

// testHookNew, if set, is called with each new context.
var testHookNew atomic.Pointer[func(*Context)]

// SetTestHook has fn called for each context that a statement creates, until the returned
// function is called.
func SetTestHook(fn func(*Context)) (restore func()) {
	old := testHookNew.Swap(&fn)
	return func() { testHookNew.Store(old) }
}

// New returns a context with one reference.
func New(flags Flags) *Context {
	c := &Context{flags: flags, released: make(chan struct{})}
	c.refs.Store(1)
	open.Add(1)
	if fn := testHookNew.Load(); fn != nil {
		(*fn)(c)
	}
	return c
}

// Flags are those the statement was started with.
func (c *Context) Flags() Flags {
	if c == nil {
		return PGJIT_NONE
	}
	return c.flags
}

// Instrumentation is the sum over the statement and its workers. The functions are counted
// as PostgreSQL does, for each plan node, also if they share a kernel. What is being compiled
// is not in it (Wait).
func (c *Context) Instrumentation() Instrumentation {
	if c == nil {
		return Instrumentation{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	sum := c.instr
	for _, e := range c.entries {
		sum.CreatedFunctions += e.counted * len(e.uses)
	}
	return sum
}

// Retain adds a reference; the caller holds one, or knows someone who does.
func (c *Context) Retain() {
	if c != nil {
		c.refs.Add(1)
	}
}

// Release drops a reference (jit_release_context).
func (c *Context) Release() {
	if c == nil {
		return
	}
	switch n := c.refs.Add(-1); {
	case n > 0:
		return
	case n < 0:
		panic("jit: context released twice")
	}
	c.mu.Lock()
	entries, blocks := c.entries, c.blocks
	c.entries, c.blocks = nil, nil
	var kernels []*Kernel
	for _, e := range entries {
		for _, v := range []*version{&e.first, &e.second} {
			if v.kernel != nil {
				kernels = append(kernels, v.kernel)
			}
		}
	}
	close(c.released) // from here on, compile frees what it has made
	c.mu.Unlock()
	open.Add(-1)
	for b := range blocks {
		b.Free()
	}
	for _, k := range kernels {
		k.Code.Free()
	}
}

// Own registers a block, which FreeBlock frees, or else the end of the context.
func (c *Context) Own(b Block) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocks == nil {
		c.blocks = map[Block]struct{}{}
	}
	c.blocks[b] = struct{}{}
}

// FreeBlock frees a block, unless that has been done.
func (c *Context) FreeBlock(b Block) {
	if c == nil {
		return
	}
	c.mu.Lock()
	_, ok := c.blocks[b]
	delete(c.blocks, b)
	c.mu.Unlock()
	if ok {
		b.Free()
	}
}

// supporting returns the provider if it is to compile p (the tests of jit_compile_expr).
func (c *Context) supporting(p Program) (Provider, error) {
	const need = PGJIT_PERFORM | PGJIT_EXPR
	if c.Flags()&need != need || c.refs.Load() <= 0 {
		return nil, nil
	}
	prov, err := provider()
	if prov == nil || !prov.Supports(p, c.flags) {
		return nil, err
	}
	return prov, nil
}

// Entry returns the entry of p, which belongs to the plan node in the given role. It is nil
// if the ordinary code of the operator has to be used. The caller has a reference to c for
// as long as it uses the entry or the kernel.
func (c *Context) Entry(node any, role Role, p Program) (*Entry, error) {
	prov, err := c.supporting(p)
	if prov == nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[p.Key()]
	if e == nil {
		if c.entries == nil {
			c.entries = map[string]*Entry{}
		}
		e = &Entry{c: c, prov: prov, uses: map[use]struct{}{}}
		e.first.done, e.second.done = make(chan struct{}), make(chan struct{})
		c.entries[p.Key()] = e
	}
	e.uses[use{node, role}] = struct{}{}
	return e, nil
}

// AddWork adds to the work that has been done without the kernel, in a unit of the callers'
// choice, and returns the sum.
func (e *Entry) AddWork(n int64) int64 { return e.work.Add(n) }

// Start has p compiled in the background, unless that has been started. p is the program of
// the entry, or one that differs from it only in what is not part of the key.
func (e *Entry) Start(p Program) { e.start(&e.first, p) }

// Replace has p compiled in the background, once, for an operator to which the kernel of
// Start leaves too much. The program can differ from that of Start as described there.
func (e *Entry) Replace(p Program) { e.start(&e.second, p) }

func (e *Entry) start(v *version, p Program) {
	c := e.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if v.started || c.isReleased() {
		return
	}
	v.started = true
	compiling.Add(1)
	go e.compile(v, p)
}

// Kernel returns the kernel, that of Replace as soon as there is one, or nil if the program
// could not be compiled. ok is false if it is not known yet.
func (e *Entry) Kernel() (k *Kernel, ok bool) {
	select {
	case <-e.second.done:
		if e.second.kernel != nil {
			return e.second.kernel, true
		}
	default:
	}
	select {
	case <-e.first.done:
		return e.first.kernel, true
	default:
		return nil, false
	}
}

// Wait waits until the compilations that have been started are over, or ctx is.
func (e *Entry) Wait(ctx context.Context) error {
	for _, v := range []*version{&e.first, &e.second} {
		e.c.mu.Lock()
		started := v.started
		e.c.mu.Unlock()
		if !started {
			continue
		}
		select {
		case <-v.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Wait waits for all compilations that have been started.
func (c *Context) Wait(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	entries := slices.Collect(maps.Values(c.entries))
	c.mu.Unlock()
	for _, e := range entries {
		if err := e.Wait(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (c *Context) isReleased() bool {
	select {
	case <-c.released:
		return true
	default:
		return false
	}
}

// slots bounds the memory and the processors that compilations take.
var slots = sync.OnceValue(func() chan struct{} { return make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2)) })

var compiling atomic.Int64

// Compiling is the number of compilations that run or wait for their turn. They can go on
// after the end of their statement, which nobody waits for.
func Compiling() int64 { return compiling.Load() }

// compile is the goroutine of a compilation. It has no reference to the context: if that is
// released meanwhile, the code is freed here. A compilation cannot be interrupted, but one
// that waits for its turn ends with the context.
func (e *Entry) compile(v *version, p Program) {
	defer compiling.Add(-1)
	defer close(v.done)
	c := e.c
	select {
	case slots() <- struct{}{}:
		defer func() { <-slots() }()
	case <-c.released:
		return
	}
	if c.isReleased() {
		return
	}
	var instr Instrumentation
	code, err := compile(e.prov, p, c.flags, &instr)
	if err != nil {
		logFailure(err)
		return
	}
	c.mu.Lock()
	released := c.isReleased()
	if !released {
		v.kernel = &Kernel{Program: p, Code: code}
		e.counted = functions(p, c.flags)
		c.instr.Add(instr)
	}
	c.mu.Unlock()
	if released {
		discard(code)
	}
}

// discard frees code in the goroutine of its compilation, where a panic would end the
// server.
func discard(code Code) {
	defer func() {
		if r := recover(); r != nil {
			logFailure(fmt.Errorf("panic: %v", r))
		}
	}()
	code.Free()
}

// Compile returns the kernel of p and waits for it, until ctx ends. A nil kernel without an
// error means that the ordinary code of the operator has to be used.
func (c *Context) Compile(ctx context.Context, node any, role Role, p Program) (*Kernel, error) {
	e, err := c.Entry(node, role, p)
	if e == nil {
		return nil, err
	}
	e.Start(p)
	if err := e.Wait(ctx); err != nil {
		return nil, err
	}
	k, _ := e.Kernel()
	return k, nil
}

// Prepare counts the functions that Start would create, for a plain EXPLAIN.
func (e *Entry) Prepare(p Program) {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	e.counted = functions(p, e.c.flags)
}

func functions(p Program, flags Flags) int {
	n, deforms := p.Functions()
	if flags&PGJIT_DEFORM != 0 {
		n += deforms
	}
	return n
}

// compile is Provider.Compile; a panic is a failure like others.
func compile(prov Provider, p Program, flags Flags, instr *Instrumentation) (code Code, err error) {
	defer func() {
		if r := recover(); r != nil {
			code, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return prov.Compile(p, flags, instr)
}
