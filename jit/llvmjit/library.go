package llvmjit

import (
	"github.com/goopg/goopg/internal/jit"
	"github.com/kkkunny/go-llvm/ir"
)

// The functions that kernels call are the counterpart of llvmjit_types.c. Compiling
// decode_numeric takes as long as 15 integer columns, so the session does it once, and
// kernels refer to it. For the optimizer to inline them, a kernel that is compiled with
// PGJIT_OPT3 has its own copies.

type libraryUse int

const (
	libraryInternal libraryUse = iota // each module has its copies
	libraryDeclared                   // the module refers to those of the session
	libraryDefined                    // the module is the library
)

const libraryPrefix = "goopg_jit_"

var library = map[string]func(*emitter) ir.Function{
	"varsize_any":     (*emitter).varsizeAny,
	"decode_numeric":  (*emitter).decodeNumeric,
	"str_equal":       (*emitter).strEqual,
	"str_compare":     (*emitter).strCompare,
	"str_hash":        (*emitter).strHash,
	"bctruelen":       (*emitter).bcTruelen,
	"namestrlen":      (*emitter).nameLength,
	"list_search":     (*emitter).searchInt,
	"list_linear_str": (*emitter).linearStr,
	"list_search_str": (*emitter).searchStr,
}

// addLibrary compiles the library into the session.
func (s *session) addLibrary() error {
	object, err := s.object("library", optLess, new(jit.Instrumentation), func(mod *ir.Module) {
		sh := newShared(mod.Context())
		sh.library = libraryDefined
		e := &emitter{ctx: mod.Context(), mod: mod, shared: sh}
		for _, function := range library {
			function(e)
		}
	})
	if err != nil {
		return err
	}
	tracker := s.lljit.NewResourceTracker()
	return tracker.AddObjectFile(object)
}
