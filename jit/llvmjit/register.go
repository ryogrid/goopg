package llvmjit

import "github.com/goopg/goopg/internal/jit"

// With GOOPG_JIT_PROVIDER=interp, package jit has made its interpreter the provider before
// this runs, and Register leaves it in place.
func init() { jit.Register(provider{}) }
