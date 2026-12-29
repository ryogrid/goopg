package optimizer

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// valueWindowFunc is lag, lead, first_value, last_value or nth_value: its result has the
// type of its first argument, or for a default of another type the one common to both.
func valueWindowFunc(cat catalog.Catalog, pos int, name string, args []Expr) (w WindowFunc, err error) {
	w = WindowFunc{pos: pos, Name: name, Type: typeWithoutTypmod(exprType(args[0])), Args: args}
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
	w.domain = domainOIDs(c, fn.Result)
	if t := c.GetBaseType(fn.Result); c.TypeOID(w.Type) != t {
		w.Type = catalog.Type{Name: c.GoopgTypeName(t)}
	}
	return w, nil
}

// userWindowFunc is a call of an aggregate that a user created. It is empty for
// every other function.
func userWindowFunc(fc *parser.FuncCall, inputCtx *resolveContext, agg *aggregateSurface) (w WindowFunc, err error) {
	cat := inputCtx.cat
	if cat == nil || len(cat.UserAggregatesNamed(fc.Name)) == 0 {
		return w, nil
	}
	var args, sorted []Expr
	for _, a := range fc.Args {
		e, err := resolveExprForWindowInput(a, inputCtx, agg)
		if err != nil {
			return w, err
		}
		args = append(args, e)
	}
	for _, s := range fc.WithinGroup {
		e, err := resolveExprForWindowInput(s.Expr, inputCtx, agg)
		if err != nil {
			return w, err
		}
		sorted = append(sorted, e)
	}
	ua, result, err := resolveUserAggregate(cat, fc, args, sorted)
	if ua == nil || err != nil {
		return w, err
	}
	refuse := func(format string, a ...any) (WindowFunc, error) {
		return w, &PlanError{Pos: fc.Pos(), Code: "0A000", Message: fmt.Sprintf(format, a...)}
	}
	switch {
	case len(sorted) > 0:
		return refuse("OVER is not supported for ordered-set aggregate %s", fc.Name.String())
	case fc.Distinct:
		return refuse("DISTINCT is not implemented for window functions")
	case len(fc.OrderBy) > 0:
		return refuse("aggregate ORDER BY is not implemented for window functions")
	}
	var filter Expr
	if fc.Filter != nil {
		if filter, err = resolveExprForWindowInput(fc.Filter, inputCtx, agg); err == nil {
			err = coerceToBoolean(cat, &filter, "FILTER")
		}
		if err != nil {
			return w, err
		}
	}
	args, collected, err := collectVariadic(ua, args, fc.ExplicitArray(), fc.Pos())
	if err != nil {
		return w, err
	}
	if ua, err = inputCtx.collateAggregate(ua, fc); err != nil {
		return w, err
	}
	name := strings.ToLower(fc.Name.Name)
	if parsefunc.IsBuiltinFunction(name) { // what goes by the name must not take it for that one
		name = cmp.Or(fc.Name.Schema, "public") + "." + name
	}
	w = WindowFunc{pos: fc.Pos(), Name: name, Type: result, Args: args,
		Star: fc.Star, Filter: filter, UserAgg: ua, ExplicitArray: collected || fc.ExplicitArray()}
	if len(args) > 0 {
		w.InputType = exprType(args[0])
	}
	return w, nil
}
