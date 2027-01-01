package jit

import (
	"container/list"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
)

// cache keeps the kernels of a provider for later statements, of all sessions. PostgreSQL has
// none: its code contains addresses of the execution that it was made for. Here constants and
// addresses are in the state block, so equal programs have equal code.
//
// A kernel is held by the contexts that use it. When the last one has gone it is idle, and
// stays until it is the least recently used of more than limit bytes.
type cache struct {
	prov Provider

	mu      sync.Mutex
	limit   int64
	kernels map[string]*cached // also those that are being compiled
	idle    list.List          // of *cached, the least recently used first
	size    int64              // of all that are compiled
	hits    int64
	misses  int64
}

// maxCacheSize is the limit of a server. It is for hundreds of kernels of usual size.
const maxCacheSize = 64 << 20

// cached is a kernel, or its compilation until done is closed.
type cached struct {
	key  string
	done chan struct{}

	// Final when done is closed.
	kernel *Kernel // nil if the compilation has failed
	instr  Instrumentation
	size   int64

	// Under the lock of the cache.
	refs      int           // contexts
	running   bool          // the compiler has begun
	abandoned chan struct{} // closed if the last context goes before that
	elem      *list.Element // in idle
}

func newCache(prov Provider, limit int64) *cache {
	return &cache{prov: prov, limit: limit, kernels: map[string]*cached{}}
}

// cacheKey has all that the code depends on; the processor is that of the server.
func cacheKey(p Program, flags Flags) string {
	b := []byte{byte(flags &^ PGJIT_PERFORM), 0}
	if n, ok := p.(narrower); ok && n.RedoBitmaps() {
		b[1] = 1
	}
	return string(b) + p.Key()
}

// narrower is a program that can have less code than another with the same key.
type narrower interface{ RedoBitmaps() bool }

// acquire returns the kernel of p, or its compilation, which it starts if need be; mine
// reports that. The caller gives it back with release. With dump set (Context.Dump) it always
// starts one, of which no other statement gets the kernel.
func (c *cache) acquire(p Program, flags Flags, dump string) (k *cached, mine bool) {
	key := cacheKey(p, flags)
	c.mu.Lock()
	defer c.mu.Unlock()
	if dump != "" {
		key = "dump " + strconv.FormatInt(c.misses, 10) // like no cacheKey
	} else if key[1] != 0 {
		// The kernel with all the code is better, but not worth waiting for.
		if k := c.kernels[key[:1]+"\x00"+key[2:]]; k != nil && isClosed(k.done) {
			key = k.key
		}
	}
	if k = c.kernels[key]; k != nil {
		c.hits++
		k.refs++
		if k.elem != nil {
			c.idle.Remove(k.elem)
			k.elem = nil
		}
		return k, false
	}
	c.misses++
	k = &cached{key: key, done: make(chan struct{}), refs: 1, abandoned: make(chan struct{})}
	c.kernels[key] = k
	compiling.Add(1)
	go c.compile(k, p, flags, dump)
	return k, true
}

// release gives k back. No code of it is running for the caller.
func (c *cache) release(k *cached) {
	c.mu.Lock()
	if k.refs--; k.refs == 0 && !k.running {
		close(k.abandoned)
		delete(c.kernels, k.key)
	}
	c.settle(k)
	c.unlockEvicting()
}

// settle makes k idle if nothing holds it any more.
func (c *cache) settle(k *cached) {
	if k.refs == 0 && k.kernel != nil && c.kernels[k.key] == k {
		k.elem = c.idle.PushBack(k)
	}
}

// unlockEvicting gives up the lock, and frees the kernels that are too much.
func (c *cache) unlockEvicting() {
	var free []*cached
	for c.size > c.limit && c.idle.Len() > 0 {
		k := c.idle.Remove(c.idle.Front()).(*cached)
		delete(c.kernels, k.key)
		c.size -= k.size
		free = append(free, k)
	}
	c.mu.Unlock()
	for _, k := range free {
		k.kernel.Code.Free()
	}
}

// slots bounds the memory and the processors that compilations take.
var slots = sync.OnceValue(func() chan struct{} { return make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/2)) })

var compiling atomic.Int64

// Compiling is the number of compilations that run or wait for their turn. They can go on
// after the end of their statement, which nobody waits for.
func Compiling() int64 { return compiling.Load() }

// compile is the goroutine of a compilation, which belongs to no statement. It cannot be
// interrupted, but one that waits for its turn ends with the last statement that wants it.
func (c *cache) compile(k *cached, p Program, flags Flags, dump string) {
	defer compiling.Add(-1)
	defer func() {
		if r := recover(); r != nil { // of Code.Free
			logFailure(fmt.Errorf("panic: %v", r))
		}
	}()
	select {
	case slots() <- struct{}{}:
		defer func() { <-slots() }()
	case <-k.abandoned:
		close(k.done)
		return
	}
	c.mu.Lock()
	k.running = k.refs > 0
	c.mu.Unlock()
	if !k.running {
		close(k.done)
		return
	}
	code, err := compile(c.prov, p, flags, &k.instr, dump)
	if err != nil {
		logFailure(err)
	}
	c.mu.Lock()
	if err == nil {
		k.kernel, k.size = &Kernel{Program: p, Code: code}, int64(code.Size()+len(k.key))
		c.size += k.size
	} else {
		delete(c.kernels, k.key) // the next statement tries again
	}
	close(k.done)
	c.settle(k)
	c.unlockEvicting()
}

// compile is Provider.Compile, or CompileDump; a panic is a failure like others.
func compile(prov Provider, p Program, flags Flags, instr *Instrumentation, dump string) (code Code, err error) {
	defer func() {
		if r := recover(); r != nil {
			code, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	if d, ok := prov.(Dumper); ok && dump != "" {
		return d.CompileDump(p, flags, instr, dump)
	}
	return prov.Compile(p, flags, instr)
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// CacheStats is the state of the cache, for tests.
type CacheStats struct {
	Kernels, Idle int   // compiled ones; those that no statement uses
	Size          int64 // in bytes
	Hits, Misses  int64 // of statements that wanted a kernel
}

// Cache returns the state of the provider's cache.
func Cache() CacheStats {
	s := registered.Load()
	if s == nil {
		return CacheStats{}
	}
	c := s.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	st := CacheStats{Idle: c.idle.Len(), Size: c.size, Hits: c.hits, Misses: c.misses}
	for _, k := range c.kernels {
		if k.kernel != nil {
			st.Kernels++
		}
	}
	return st
}

// SetCacheSize changes the limit of the provider's cache, for tests, and returns the function
// that takes that back.
func SetCacheSize(limit int64) (restore func()) {
	c := registered.Load().cache
	set := func(limit int64) int64 {
		c.mu.Lock()
		old := c.limit
		c.limit = limit
		c.unlockEvicting()
		return old
	}
	old := set(limit)
	return func() { set(old) }
}
