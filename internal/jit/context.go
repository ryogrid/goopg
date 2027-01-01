package jit

import (
	"context"
	"maps"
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
	dump  string // see Dump
	refs  atomic.Int32

	mu      sync.Mutex
	entries map[string]*Entry // by Program.Key
	blocks  map[Block]struct{}
}

// Role tells the kernels of one plan node apart.
type Role int

// Entry is one program of a statement: all plan nodes and workers that have the same
// program share its kernel.
type Entry struct {
	c    *Context
	prov *providerState
	work atomic.Int64

	first, second version // of Start and of Replace

	// Under the lock of c.
	uses      map[use]struct{} // that Instrumentation counts
	functions int              // for each of them
	prepared  bool             // they are counted even without a kernel
}

// version is one compilation of the program, by this statement or an earlier one.
type version struct {
	kernel atomic.Pointer[cached] // nil until it is started
	mine   bool                   // this statement has started the compiler; under the lock of the context
}

// ready returns the kernel, which is nil if the compilation has failed. ok is false if it
// has not been started or is not over.
func (v *version) ready() (k *Kernel, ok bool) {
	if c := v.kernel.Load(); c != nil && isClosed(c.done) {
		return c.kernel, true
	}
	return nil, false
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
	c := &Context{flags: flags}
	c.refs.Store(1)
	open.Add(1)
	if fn := testHookNew.Load(); fn != nil {
		(*fn)(c)
	}
	return c
}

// Dump has each program of the statement compiled anew, even if an earlier statement has left
// the kernel, and written to files whose names begin with prefix (jit_dump_bitcode). It is
// called before the context is used.
func (c *Context) Dump(prefix string) { c.dump = prefix }

// Flags are those the statement was started with.
func (c *Context) Flags() Flags {
	if c == nil {
		return PGJIT_NONE
	}
	return c.flags
}

// Instrumentation is the sum over the statement and its workers. The functions are counted
// as PostgreSQL does, for each plan node, also if they share a kernel or an earlier statement
// has left it; the times are those of the compilations that this statement has started. What
// is being compiled is not in it (Wait).
func (c *Context) Instrumentation() Instrumentation {
	if c == nil {
		return Instrumentation{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var sum Instrumentation
	for _, e := range c.entries {
		counts := e.prepared
		for _, v := range []*version{&e.first, &e.second} {
			if k, _ := v.ready(); k != nil {
				counts = true
				if v.mine {
					sum.Add(v.kernel.Load().instr)
				}
			}
		}
		if counts {
			sum.CreatedFunctions += e.functions * len(e.uses)
		}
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
	c.mu.Unlock()
	open.Add(-1)
	for b := range blocks {
		b.Free()
	}
	for _, e := range entries {
		for _, v := range []*version{&e.first, &e.second} {
			if k := v.kernel.Load(); k != nil {
				e.prov.cache.release(k)
			}
		}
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
func (c *Context) supporting(p Program) (*providerState, error) {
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
		e = &Entry{c: c, prov: prov, uses: map[use]struct{}{}, functions: functions(p, c.flags)}
		c.entries[p.Key()] = e
	}
	e.uses[use{node, role}] = struct{}{}
	return e, nil
}

// AddWork adds to the work that has been done without the kernel, in a unit of the callers'
// choice, and returns the sum.
func (e *Entry) AddWork(n int64) int64 { return e.work.Add(n) }

// Start has p compiled in the background, unless that has been started or the cache of the
// provider has the kernel. p is the program of the entry, or one that differs from it only in
// what is not part of the key.
func (e *Entry) Start(p Program) { e.start(&e.first, p) }

// Replace has p compiled in the background, once, for an operator to which the kernel of
// Start leaves too much. The program can differ from that of Start as described there.
func (e *Entry) Replace(p Program) { e.start(&e.second, p) }

func (e *Entry) start(v *version, p Program) {
	c := e.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if v.kernel.Load() != nil || c.refs.Load() <= 0 {
		return
	}
	k, mine := e.prov.cache.acquire(p, c.flags, c.dump)
	v.mine = mine
	v.kernel.Store(k)
}

// Kernel returns the kernel, that of Replace as soon as there is one, or nil if the program
// could not be compiled. ok is false if it is not known yet.
func (e *Entry) Kernel() (k *Kernel, ok bool) {
	if k, _ := e.second.ready(); k != nil {
		return k, true
	}
	return e.first.ready()
}

// Wait waits until the compilations that have been started are over, or ctx is.
func (e *Entry) Wait(ctx context.Context) error {
	for _, v := range []*version{&e.first, &e.second} {
		k := v.kernel.Load()
		if k == nil {
			continue
		}
		select {
		case <-k.done:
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
	e.functions, e.prepared = functions(p, e.c.flags), true
}

func functions(p Program, flags Flags) int {
	n, deforms := p.Functions()
	if flags&PGJIT_DEFORM != 0 {
		n += deforms
	}
	return n
}
