// Command goopg is the server built with the LLVM JIT provider. Apart from
// that it is the same as cmd/goopg of the root module.
package main

import (
	"github.com/goopg/goopg/internal/goopgmain"
	_ "github.com/goopg/goopg/jit/llvmjit"
)

func main() {
	goopgmain.Main()
}
