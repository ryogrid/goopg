// Package llvmjit is goopg's LLVM JIT provider, the counterpart of PostgreSQL's
// src/backend/jit/llvm. It is the only package with cgo and the only one that
// imports go-llvm.
//
// Design: docs/design/jit/04-provider-llvm.md.
package llvmjit

import (
	"github.com/kkkunny/go-llvm"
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
