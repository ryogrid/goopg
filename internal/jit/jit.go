// Package jit is the provider-independent part of the JIT compiler, a port of
// src/backend/jit/jit.c and src/include/jit/jit.h. The code generator is a Provider
// that registers itself; without one, everything here answers "not available".
//
// Design: docs/design/jit/02-control-flow.md.
package jit

import (
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Flags says what JIT operations to perform.
type Flags int

const (
	PGJIT_NONE    Flags = 0
	PGJIT_PERFORM Flags = 1 << 0
	PGJIT_OPT3    Flags = 1 << 1
	PGJIT_INLINE  Flags = 1 << 2
	PGJIT_EXPR    Flags = 1 << 3
	PGJIT_DEFORM  Flags = 1 << 4
)

// Settings are the jit* parameters of a session that has jit = on. With jit = off there
// are none: a nil *Settings.
type Settings struct {
	Expressions       bool    // jit_expressions
	TupleDeforming    bool    // jit_tuple_deforming
	AboveCost         float64 // jit_above_cost; negative: never
	OptimizeAboveCost float64 // jit_optimize_above_cost; likewise
	InlineAboveCost   float64 // jit_inline_above_cost; likewise
	DumpBitcode       bool    // jit_dump_bitcode
}

// Flags decides for a plan with the given total cost, as standard_planner does
// (planner.c:586).
func (s *Settings) Flags(totalCost float64) Flags {
	if s == nil || s.AboveCost < 0 || !(totalCost > s.AboveCost) {
		return PGJIT_NONE
	}
	f := PGJIT_PERFORM
	if s.OptimizeAboveCost >= 0 && totalCost > s.OptimizeAboveCost {
		f |= PGJIT_OPT3
	}
	if s.InlineAboveCost >= 0 && totalCost > s.InlineAboveCost {
		f |= PGJIT_INLINE
	}
	if s.Expressions {
		f |= PGJIT_EXPR
	}
	if s.TupleDeforming {
		f |= PGJIT_DEFORM
	}
	return f
}

var logger atomic.Pointer[slog.Logger]

// SetLogger has debug messages about kernels written to l.
func SetLogger(l *slog.Logger) { logger.Store(l) }

// Logger returns the logger of the server.
func Logger() *slog.Logger {
	if l := logger.Load(); l != nil {
		return l
	}
	return slog.Default()
}

// Provider generates code (JitProviderCallbacks). Its methods are called by many
// goroutines at once, except Init.
type Provider interface {
	// Init is called once, before the provider is first used
	// (_PG_jit_provider_init). An error disables the provider.
	Init() error
	// Supports reports whether Compile can translate all of p. It must be cheap: a
	// plain EXPLAIN asks it as well.
	Supports(p Program, flags Flags) bool
	// Compile translates p and adds the times that it took to instr. The number of
	// functions is counted by the caller.
	Compile(p Program, flags Flags, instr *Instrumentation) (Code, error)
}

// Dumper is a Provider that can write what it generates to files.
type Dumper interface {
	// CompileDump is Compile that writes prefix.<generation>.bc, the module as generated,
	// and prefix.<generation>.optimized.bc.
	CompileDump(p Program, flags Flags, instr *Instrumentation, prefix string) (Code, error)
}

// Program is the provider-independent description of a kernel.
type Program interface {
	// Key is canonical: programs with the same key have the same code and the same
	// layout of the state block.
	Key() string
	// Functions is the number of functions PostgreSQL would generate for the
	// expressions and for deforming tuples.
	Functions() (expressions, deforms int)
}

// Code is what a provider has generated for a program.
type Code interface {
	// Call judges the tuples of a page, see StateHeader. rows is an array of Row, and
	// block a state block from Alloc.
	Call(page []byte, rows unsafe.Pointer, block []byte) int32
	// Alloc returns zeroed memory for a state block, aligned to 8 bytes, that the code
	// can use.
	Alloc(size int) Memory
	// Size is about how much memory it takes, in bytes.
	Size() int
	// Free gives the code back. No call is running or will follow.
	Free()
}

// Memory is a Block that holds a state block.
type Memory interface {
	Block
	Bytes() []byte // of at least the size asked for
}

// The provider is that of the whole server, unlike PostgreSQL's, which each backend
// loads for itself.
var (
	registered atomic.Pointer[providerState]
	regMu      sync.Mutex
)

type providerState struct {
	Provider
	cache  *cache
	once   sync.Once
	failed atomic.Bool
}

// Register makes p the provider of the server, unless the environment asks for the
// Interpreter. It is called from an init function.
func Register(p Provider) {
	regMu.Lock()
	defer regMu.Unlock()
	if s := registered.Load(); s != nil {
		if _, ok := s.Provider.(Interpreter); ok {
			return
		}
		panic("jit: a provider is registered already")
	}
	registered.Store(newProvider(p, maxCacheSize))
}

func newProvider(p Provider, cacheSize int64) *providerState {
	return &providerState{Provider: p, cache: newCache(p, cacheSize)}
}

// waiting has operators start their compilations at once and wait for them, for tests that
// have to know what is compiled. A server does so with waitEnv set.
var waiting atomic.Bool

const waitEnv = "GOOPG_JIT_WAIT"

func init() { waiting.Store(os.Getenv(waitEnv) != "") }

// Waiting reports whether operators are to wait for their kernels.
func Waiting() bool { return waiting.Load() }

// SetWaiting sets it, and returns the function that takes that back.
func SetWaiting(on bool) (restore func()) {
	old := waiting.Swap(on)
	return func() { waiting.Store(old) }
}

// ReplaceProvider is for tests: it makes p the provider, or none if p is nil, until
// the returned function is called. Operators wait for their kernels so long, and a kernel
// that no statement uses is freed (SetCacheSize).
func ReplaceProvider(p Provider) (restore func()) {
	regMu.Lock()
	defer regMu.Unlock()
	var s *providerState
	if p != nil {
		s = newProvider(p, 0)
	}
	old, wait := registered.Swap(s), SetWaiting(true)
	return func() { registered.Store(old); wait() }
}

// HasProvider reports whether a provider is registered that has not failed. It does not
// initialise it.
func HasProvider() bool {
	s := registered.Load()
	return s != nil && !s.failed.Load()
}

// Available is provider_init: it initialises the provider if that has not been done. The
// error of a failure is returned once, to the caller that met it; from then on the
// provider is not available. The caller has checked that jit is on.
func Available() (bool, error) {
	p, err := provider()
	return p != nil, err
}

func provider() (*providerState, error) {
	s := registered.Load()
	if s == nil {
		return nil, nil
	}
	var err error
	s.once.Do(func() {
		s.failed.Store(true) // stays if Init panics
		if err = s.Init(); err == nil {
			s.failed.Store(false)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("could not initialize the JIT provider: %w", err)
	}
	if s.failed.Load() {
		return nil, nil
	}
	return s, nil
}

// maxLoggedFailures bounds the memory of logFailure.
const maxLoggedFailures = 100

var logged struct {
	sync.Mutex
	messages map[string]bool
}

// logFailure reports that a program could not be compiled, each message once.
func logFailure(err error) {
	msg := err.Error()
	logged.Lock()
	defer logged.Unlock()
	if logged.messages[msg] || len(logged.messages) >= maxLoggedFailures {
		return
	}
	if logged.messages == nil {
		logged.messages = map[string]bool{}
	}
	logged.messages[msg] = true
	slog.Error("JIT compilation failed, using the interpreter", "err", msg)
}
