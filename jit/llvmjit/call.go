package llvmjit

/*
#include <stdint.h>
#include <stdlib.h>

typedef int32_t (*goopg_kernel)(const uint8_t *, const uint8_t *, void *);

static inline int32_t goopg_call_kernel(uintptr_t fn, const void *page, const void *rows, uintptr_t st) {
	return ((goopg_kernel) fn)(page, rows, (void *) st);
}

#cgo noescape goopg_call_kernel
#cgo nocallback goopg_call_kernel
*/
import "C"

import (
	"sync/atomic"
	"unsafe"
)

// callKernel enters the machine code at fn (03 §4.1). The code must not call back into Go.
// page and rows are Go memory, st is C memory: cgo checks and escapes pointers, which for
// st would cost as much as the call.
func callKernel(fn uintptr, page, rows unsafe.Pointer, st uintptr) int32 {
	return int32(C.goopg_call_kernel(C.uintptr_t(fn), page, rows, C.uintptr_t(st)))
}

// cMemory is a state block in C memory.
type cMemory []byte

var cBlocks atomic.Int64 // the blocks that have not been freed, for the tests

// allocMemory returns size zeroed bytes. The pages of a large block that are never touched
// cost nothing. Without memory it panics, where the Go runtime would end the server.
func allocMemory(size int) cMemory {
	size = max(size, 1)
	p := C.calloc(1, C.size_t(size))
	if p == nil {
		panic("jit: out of memory")
	}
	m := unsafe.Slice((*byte)(p), size)
	cBlocks.Add(1)
	return m
}

func (m cMemory) Bytes() []byte { return m }

func (m cMemory) Free() {
	cBlocks.Add(-1)
	C.free(unsafe.Pointer(&m[0]))
}
