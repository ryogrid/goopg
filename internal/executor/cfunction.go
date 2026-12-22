package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/extension"
)

// LANGUAGE c functions whose library is built into goopg: fmgr_info_C_lang and
// the part of dfmgr.c it uses.

// CFunction is the Go implementation of a C function. Exactly one of the
// fields is set: Scalar, or SRF for a set-returning function.
//
// args has one entry per input parameter, defaults filled in. The caller has
// handled STRICT: a strict function is never called with a NULL argument. An
// SRF row has one value per result column.
type CFunction struct {
	Scalar func(ctx *Context, args []Datum) (Datum, error)
	SRF    func(ctx *Context, args []Datum) ([]Row, error)
}

// RegisterCFunction installs the implementation of a symbol that an
// extension.Module lists. Call it from an init function:
//
//	func init() {
//		executor.RegisterCFunction("postgres_fdw", "postgres_fdw_disconnect",
//			executor.CFunction{Scalar: disconnect})
//	}
//
// Calling a listed symbol that nobody has registered raises an error.
func RegisterCFunction(library, symbol string, f CFunction) {
	if (f.Scalar == nil) == (f.SRF == nil) {
		panic(fmt.Sprintf("executor: C function %q must have either Scalar or SRF", symbol))
	}
	extension.RegisterSymbol(library, symbol, f)
}

// LoadLibrary makes a built-in library part of the session (internal_load_library)
// and passes the warnings of its _PG_init to the client.
func (ctx *Context) LoadLibrary(m *extension.Module) {
	if ctx == nil || ctx.LoadModule == nil {
		return
	}
	for _, w := range ctx.LoadModule(m.Name) {
		ctx.AddWarningFields(w.SQLState(), w.Msg, w.Detail, w.Hint, "")
	}
}

// lookupCFunction finds the implementation of a LANGUAGE c routine and loads its
// library. known is false for a library that goopg does not dispatch through;
// such functions keep their stub (dispatchStoredRoutineByLanguage).
func lookupCFunction(ctx *Context, r *catalog.Routine) (f CFunction, known bool, err error) {
	if !strings.EqualFold(r.Language, "c") {
		return f, false, nil
	}
	m, ok := extension.FindModule(r.Probin)
	if !ok || m.Symbols == nil {
		return f, false, nil
	}
	ctx.LoadLibrary(m)
	if !m.HasSymbol(r.Symbol()) {
		return f, true, missingSymbol(m, r.Symbol())
	}
	f, ok = extension.Symbol(r.Probin, r.Symbol()).(CFunction)
	if !ok {
		return f, true, &ExecError{Code: "0A000",
			Message: fmt.Sprintf("function \"%s\" of library \"%s\" is not implemented", r.Symbol(), m.Name)}
	}
	return f, true, nil
}

// missingSymbol is load_external_function's error.
func missingSymbol(m *extension.Module, symbol string) error {
	return &ExecError{Code: "42883",
		Message: fmt.Sprintf("could not find function \"%s\" in file \"%s\"", symbol, m.ExpandedPath())}
}

// callCScalar is a call in an expression.
func callCScalar(f CFunction, r *catalog.Routine, args []Datum, ctx *Context) (Datum, error) {
	if f.Scalar == nil {
		return NullDatum, &ExecError{Code: "0A000", Message: "set-valued function called in context that cannot accept a set"}
	}
	if r.Strict && anyNull(args) {
		return NullDatum, nil
	}
	return f.Scalar(ctx, args)
}

// callCSRF is a call that returns a set of rows.
func callCSRF(f CFunction, r *catalog.Routine, args []Datum, ctx *Context) ([]Row, error) {
	if r.Strict && anyNull(args) {
		return nil, nil
	}
	if f.SRF != nil {
		return f.SRF(ctx, args)
	}
	d, err := f.Scalar(ctx, args)
	if err != nil {
		return nil, err
	}
	return []Row{{d}}, nil
}
