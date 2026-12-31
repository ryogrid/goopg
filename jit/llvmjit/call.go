package llvmjit

/*
#include <stdint.h>

typedef int64_t (*goopg_kernel)(void *);

static inline int64_t goopg_call_kernel(uintptr_t fn, uintptr_t arg) {
	return ((goopg_kernel) fn)((void *) arg);
}

#cgo noescape goopg_call_kernel
#cgo nocallback goopg_call_kernel
*/
import "C"

// callKernel calls the compiled function at fn with a pointer to C memory.
// The function must not call back into Go. The arguments are uintptr because
// cgo checks and escapes pointers, which costs more than the call.
func callKernel(fn, arg uintptr) int64 {
	return int64(C.goopg_call_kernel(C.uintptr_t(fn), C.uintptr_t(arg)))
}
