package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// valueWindowFunc is lag, lead, first_value, last_value or nth_value: its result has the
// type of its first argument, or for a default of another type the one common to both.
func valueWindowFunc(cat catalog.Catalog, pos int, name string, args []Expr) (w WindowFunc, err error) {
	w = WindowFunc{pos: pos, Name: name, Type: exprType(args[0]), Args: args}
	if cat == nil {
		return w, nil
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			err = nil
		}
	}()
	c := parsefunc.NewCatalog(cat)
	given := argTyper{c}.args(args)
	fn, err := c.ResolveFunction(parsefunc.FuncName{Name: name}, given)
	if err != nil {
		return w, analysisError(pos, err)
	}
	types := make([]uint32, len(given))
	for i, g := range given {
		types[i] = g.Type
	}
	if err := c.Enforce(fn, types); err != nil {
		return w, analysisError(0, err)
	}
	for i := range args {
		if args[i], err = coerceArgument(cat, c, args[i], types[i], fn.Declared[i]); err != nil {
			return w, err
		}
	}
	if t := c.GetBaseType(fn.Result); c.TypeOID(w.Type) != t {
		w.Type = catalog.Type{Name: c.GoopgTypeName(t)}
	}
	return w, nil
}
