package jit

import (
	"context"
	"fmt"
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
// The methods accept a nil *Context, which compiles nothing.
type Context struct {
	flags Flags
	refs  atomic.Int32

	mu      sync.Mutex
	instr   Instrumentation
	entries map[entryKey]*entry
	blocks  map[Block]struct{}
}

// Role tells the kernels of one plan node apart.
type Role int

type entryKey struct {
	node    any // the plan node, by identity
	role    Role
	program string // Program.Key
}

// entry is a kernel that is compiled, or being compiled until done is closed. The kernel
// is nil if the compilation failed or was not asked for (Prepare).
type entry struct {
	done   chan struct{}
	kernel *Kernel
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

// Flags are those the statement was started with.
func (c *Context) Flags() Flags {
	if c == nil {
		return PGJIT_NONE
	}
	return c.flags
}

// Instrumentation is the sum over the statement and its workers.
func (c *Context) Instrumentation() Instrumentation {
	if c == nil {
		return Instrumentation{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.instr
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
		if e.kernel != nil {
			e.kernel.Code.Free()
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

// claim returns the entry of a key, and whether the caller has made it and has to close
// done.
func (c *Context) claim(k entryKey) (e *entry, mine bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[k]; e != nil {
		return e, false
	}
	if c.entries == nil {
		c.entries = map[entryKey]*entry{}
	}
	e = &entry{done: make(chan struct{})}
	c.entries[k] = e
	return e, true
}

// Compile returns the kernel of p, which belongs to the plan node in the given role. The
// first caller compiles it, others wait for it or until ctx ends. A nil kernel without an
// error means that the ordinary code of the operator has to be used.
func (c *Context) Compile(ctx context.Context, node any, role Role, p Program) (*Kernel, error) {
	prov, err := c.supporting(p)
	if prov == nil {
		return nil, err
	}
	e, mine := c.claim(entryKey{node, role, p.Key()})
	if !mine {
		select {
		case <-e.done:
			return e.kernel, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer close(e.done)
	var instr Instrumentation
	code, err := compile(prov, p, c.flags, &instr)
	if err != nil {
		logFailure(err)
		return nil, nil
	}
	instr.CreatedFunctions = functions(p, c.flags)
	e.kernel = &Kernel{Program: p, Code: code}
	c.mu.Lock()
	c.instr.Add(instr)
	c.mu.Unlock()
	return e.kernel, nil
}

// Prepare counts the functions that Compile would create, for a plain EXPLAIN.
func (c *Context) Prepare(node any, role Role, p Program) error {
	prov, err := c.supporting(p)
	if prov == nil {
		return err
	}
	e, mine := c.claim(entryKey{node, role, p.Key()})
	if !mine {
		return nil
	}
	close(e.done)
	c.mu.Lock()
	c.instr.CreatedFunctions += functions(p, c.flags)
	c.mu.Unlock()
	return nil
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
