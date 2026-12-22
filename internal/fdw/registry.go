// Package fdw keeps the foreign-data wrapper routines that are linked into the
// server. It stands for the dynamic loader: a handler function of LANGUAGE C is
// a name here, and calling it yields the registered object.
package fdw

import (
	"path"
	"strings"
	"sync"
)

type key struct{ library, symbol string }

var (
	mu       sync.RWMutex
	routines = map[key]any{}
)

// Register makes routine the FdwRoutine that the handler function symbol of a
// library returns. The object implements optimizer.FdwPlanRoutine and
// executor.FdwExecRoutine; this package does not import either.
func Register(library, symbol string, routine any) {
	mu.Lock()
	defer mu.Unlock()
	routines[key{LibraryName(library), symbol}] = routine
}

// Unregister undoes Register, for tests.
func Unregister(library, symbol string) {
	mu.Lock()
	defer mu.Unlock()
	delete(routines, key{LibraryName(library), symbol})
}

// Lookup returns the routine of a handler function, or nil.
func Lookup(library, symbol string) any {
	mu.RLock()
	defer mu.RUnlock()
	return routines[key{LibraryName(library), symbol}]
}

// LibraryName is the name of a library without directory and suffix:
// '$libdir/postgres_fdw' and '/usr/lib/postgres_fdw.so' are the same module.
func LibraryName(library string) string {
	return strings.TrimSuffix(path.Base(library), ".so")
}
