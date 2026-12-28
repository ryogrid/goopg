package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// isUserAggregateFunc returns true if fc calls an aggregate that a user created.
// The argument types are not known here: where a function of the same name takes
// as many arguments, resolveUserAggregate decides.
func isUserAggregateFunc(fc *parser.FuncCall, cat catalog.Catalog) bool {
	if fc.Over != nil || cat == nil {
		return false // window functions are not aggregates
	}
	aggs := cat.UserAggregatesNamed(fc.Name)
	if len(aggs) == 0 {
		return false
	}
	if rs := cat.Routines(); (rs == nil || !rs.HasName(fc.Name.Name)) && !DispatchesByName(fc.Name.Name) {
		return true
	}
	n := len(fc.Args) + len(fc.WithinGroup)
	return fc.Star || slices.ContainsFunc(aggs, func(a *catalog.UserAggregate) bool {
		return len(a.ArgTypes) == n || a.Variadic && n >= len(a.ArgTypes)-1
	})
}

// resolveUserAggregate is the part of ParseFuncOrColumn for a name that an
// aggregate of a user has. It returns nil if the call means a built-in one, else
// the result type too, and coerces the arguments; sorted are the ones of WITHIN
// GROUP.
func resolveUserAggregate(cat catalog.Catalog, fc *parser.FuncCall, args, sorted []Expr) (ua *catalog.UserAggregate, result catalog.Type, err error) {
	if cat == nil || len(cat.UserAggregatesNamed(fc.Name)) == 0 {
		return nil, result, nil
	}
	name := fc.Name.String()
	fail := func(code, format string, a ...any) (*catalog.UserAggregate, catalog.Type, error) {
		return nil, catalog.Type{}, &PlanError{Pos: fc.Pos(), Code: code, Message: fmt.Sprintf(format, a...)}
	}
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(parsefunc.Unresolved)
			if !ok {
				panic(p)
			}
			ua, result, err = fail("0A000", "cannot resolve aggregate %s: %s", name, u.Reason)
		}
	}()
	c := parsefunc.NewCatalog(cat)
	t := argTyper{c}
	given := t.args(append(slices.Clone(args), sorted...))
	fn, err := c.ResolveFunction(parsefunc.FuncName{Schema: fc.Name.Schema, Name: fc.Name.Name, Variadic: fc.ExplicitArray()}, given)
	if err != nil {
		return nil, result, analysisError(fc.Pos(), err)
	}
	if watch := functionWatch(cat); watch != nil {
		watch(fc.Pos(), fn.OID, fn.OID < parsefunc.FirstGenbkiObjectID)
	}
	if fn.ProcInfo == nil || fn.Kind != 'a' {
		if fc.Star {
			return fail("42809", "%s(*) specified, but %s is not an aggregate function", name, name)
		}
		return fail("0A000", "calling the function %s, whose name an aggregate has too, is not supported", c.FunctionSignature(fn.OID, name))
	}
	ua, ok := cat.LookupUserAggregateByOID(fn.OID)
	if !ok {
		return nil, result, nil
	}
	ordered := ua.Kind == "o" || ua.Kind == "h"
	switch {
	case len(args)+len(sorted) == 0 && !fc.Star:
		return fail("42809", "%s(*) must be used to call a parameterless aggregate function", name)
	case !ordered && len(sorted) > 0:
		return fail("42809", "%s is not an ordered-set aggregate, so it cannot have WITHIN GROUP", name)
	case ordered && len(sorted) == 0:
		return fail("42809", "WITHIN GROUP is required for ordered-set aggregate %s", name)
	}
	types := make([]uint32, len(given))
	for i, g := range given {
		types[i] = g.Type
	}
	if err := c.Enforce(fn, types); err != nil {
		return nil, result, analysisError(0, err)
	}
	for i := range args {
		if args[i], err = coerceArgument(cat, c, args[i], types[i], fn.Declared[i]); err != nil {
			return nil, result, err
		}
	}
	return withActualTypes(c, ua, fn, types), catalog.Type{Name: c.GoopgTypeName(fn.Result)}, nil
}

// withActualTypes notes the types of a polymorphic aggregate in a call
// (resolve_aggregate_transtype, get_aggregate_argtypes). fn and given are what Enforce
// has left. An argument may itself be of type anyarray, as in pg_stats; then it returns ua.
func withActualTypes(c *parsefunc.Catalog, ua *catalog.UserAggregate, fn *parsefunc.Function, given []uint32) (out *catalog.UserAggregate) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			out = ua
		}
	}()
	declared := make([]uint32, len(ua.ArgTypes))
	for i, t := range ua.ArgTypes {
		declared[i] = c.TypeOID(catalog.Type{Name: t})
	}
	state, moving := c.TypeOID(catalog.Type{Name: ua.SType}), uint32(0)
	if ua.MSType != "" {
		moving = c.TypeOID(catalog.Type{Name: ua.MSType})
	}
	if !slices.ContainsFunc(append(declared, state, moving), parsefunc.IsPolymorphic) {
		return ua
	}
	args := slices.Clone(fn.Declared)
	for i, t := range args {
		if t == parsefunc.AnyOID || parsefunc.IsPolymorphic(t) {
			args[i] = given[i]
		}
	}
	if n := len(args) - fn.NVArgs; fn.NVArgs > 0 && fn.Variadic != parsefunc.AnyOID { // they become an array
		e := c.Type(args[n])
		if e == nil || e.Array == 0 {
			return ua
		}
		args = append(args[:n], e.Array)
	}
	if len(args) != len(declared) {
		return ua
	}
	resolve := func(t uint32) uint32 {
		if !parsefunc.IsPolymorphic(t) {
			return t
		}
		return c.EnforceGenericTypeConsistency(slices.Clone(args), slices.Clone(declared), t)
	}
	cp := *ua
	cp.Actual = &catalog.AggregateTypes{State: resolve(state), MovingState: resolve(moving), Args: args}
	return &cp
}
