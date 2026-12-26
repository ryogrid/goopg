package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/optimizer"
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

// loadPLpgSQL loads plpgsql.so when the session first uses the language.
func (ctx *Context) loadPLpgSQL() {
	if ctx == nil || ctx.plpgsqlLoaded {
		return
	}
	ctx.plpgsqlLoaded = true
	if m, ok := extension.FindModule("plpgsql"); ok {
		ctx.LoadLibrary(m)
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
		return f, true, missingSymbolError(r)
	}
	f, ok = extension.Symbol(r.Probin, r.Symbol()).(CFunction)
	if !ok {
		return f, true, &ExecError{Code: "0A000",
			Message: fmt.Sprintf("function \"%s\" of library \"%s\" is not implemented", r.Symbol(), m.Name)}
	}
	return f, true, nil
}

// missingSymbolError is load_external_function's error for a library without the
// function.
func missingSymbolError(r *catalog.Routine) error {
	file := r.Probin
	if m, ok := extension.FindModule(r.Probin); ok {
		file = m.ExpandedPath()
	}
	return &ExecError{Code: "42883",
		Message: fmt.Sprintf("could not find function \"%s\" in file \"%s\"", r.Symbol(), file)}
}

// checkCFunction is fmgr_c_validator. A library that is not built into goopg is
// accepted without a look, because its functions can only be stubs.
func (o *ddlOp) checkCFunction(r *catalog.Routine) error {
	m, ok := extension.FindModule(r.Probin)
	if !ok {
		return nil
	}
	o.ctx.LoadLibrary(m)
	if m.Symbols != nil && !m.HasSymbol(r.Symbol()) {
		return missingSymbolError(r)
	}
	return nil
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

// evalCFunctionSetof runs a C function that is called where a set is expected.
func evalCFunctionSetof(r *catalog.Routine, args []Datum, ctx *Context) ([]Row, error) {
	f, known, err := lookupCFunction(ctx, r)
	if err != nil {
		return nil, err
	}
	if !known {
		_, err := extension.Resolve(r.Probin, false)
		if err == nil {
			err = missingSymbolError(r)
		}
		return nil, extensionError(err)
	}
	restore, err := enterRoutineConfig(r, ctx, 0)
	if err != nil {
		return nil, err
	}
	defer restore()
	if args, err = coerceCArgs(r, args, 0, ctx); err != nil {
		return nil, err
	}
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

// setCallArgs keeps the expressions of the arguments for the C functions that need the
// type of one (get_fn_expr_argtype), until the returned function is called.
func (ctx *Context) setCallArgs(args []optimizer.Expr) func() {
	if ctx == nil {
		return func() {}
	}
	saved := ctx.callArgs
	ctx.callArgs = args
	return func() { ctx.callArgs = saved }
}

// coerceCArgs converts the arguments to the parameter types: an untyped literal
// arrives as text.
func coerceCArgs(r *catalog.Routine, args []Datum, pos int, ctx *Context) ([]Datum, error) {
	types, _ := routineInputParams(r)
	out := make([]Datum, len(args))
	for i, a := range args {
		if i < len(types) && !a.IsNull() {
			var err error
			if t := types[i].Name; a.Kind == KindString && strings.HasPrefix(t, "reg") {
				if a, err = regIdentifierInput(a, t, ctx, pos); err != nil {
					return nil, err
				}
			} else if a, err = evalCast(a, types[i].Name, pos, ctx); err != nil {
				return nil, err
			}
		}
		out[i] = a
	}
	return out, nil
}

// postgres_fdw_handler returns a pointer to its FdwRoutine. goopg finds that
// struct with fdw.Lookup, so the value only has to be not null.
func init() {
	RegisterCFunction("postgres_fdw", "postgres_fdw_handler",
		CFunction{Scalar: func(*Context, []Datum) (Datum, error) { return NewIntDatum(1), nil }})
}

// CheckDisplayable is the output function of the handler pseudo-types: a value
// of one of them has no text form.
func CheckDisplayable(schema optimizer.Schema, row Row) error {
	for i, c := range schema {
		switch c.Type.Name {
		case "fdw_handler", "index_am_handler", "table_am_handler", "tsm_handler", "language_handler":
			if i < len(row) && !row[i].IsNull() {
				return &ExecError{Code: "0A000", Message: "cannot display a value of type " + c.Type.Name}
			}
		}
	}
	return nil
}
