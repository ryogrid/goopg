package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The overloads of the mathematical functions, chosen as func_get_detail and
// func_select_candidate do. The arguments get the casts that the choice implies,
// and FuncCall.Math tells the executor which one it is.

// MathFunction is an overload: the name in pg_proc and the types.
type MathFunction struct {
	Name   string
	Args   []string
	Result string
}

func mathOverloads(result string, args ...[]string) []MathFunction {
	out := make([]MathFunction, len(args))
	for i, a := range args {
		out[i] = MathFunction{Args: a, Result: result}
		if result == "" {
			out[i].Result = a[0]
		}
	}
	return out
}

// mathFunctions is what pg_proc has for these names.
var mathFunctions = func() map[string][]MathFunction {
	m := map[string][]MathFunction{}
	set := func(overloads []MathFunction, names ...string) {
		for _, n := range names {
			m[n] = slices.Clone(overloads)
			for i := range m[n] {
				m[n][i].Name = n
			}
		}
	}
	one := func(types ...string) (out [][]string) {
		for _, t := range types {
			out = append(out, []string{t})
		}
		return out
	}
	two := func(types ...string) (out [][]string) {
		for _, t := range types {
			out = append(out, []string{t, t})
		}
		return out
	}
	either := mathOverloads("", one("float8", "numeric")...)
	set(mathOverloads("", one("float8", "float4", "int8", "int4", "int2", "numeric")...), "abs")
	set(either, "ceil", "ceiling", "floor", "sign", "sqrt", "exp", "ln", "log10")
	set(append(slices.Clone(either), MathFunction{Args: []string{"numeric", "int4"}, Result: "numeric"}), "round", "trunc")
	set(append(slices.Clone(either), MathFunction{Args: []string{"numeric", "numeric"}, Result: "numeric"}), "log")
	set(mathOverloads("", two("float8", "numeric")...), "power", "pow")
	set(mathOverloads("", two("int4", "int8", "numeric")...), "gcd", "lcm")
	set(mathOverloads("", two("int2", "int4", "int8", "numeric")...), "mod")
	set(mathOverloads("", two("numeric")...), "div")
	set(mathOverloads("int4", one("numeric")...), "scale", "min_scale")
	set(mathOverloads("", one("numeric")...), "trim_scale")
	set(mathOverloads("numeric", one("int8")...), "factorial")
	set(mathOverloads("", one("float8")...), "cbrt", "degrees", "radians", "sin", "cos", "tan", "cot", "asin", "acos", "atan",
		"sind", "cosd", "tand", "cotd", "asind", "acosd", "atand", "sinh", "cosh", "tanh", "asinh", "acosh", "atanh",
		"erf", "erfc", "gamma", "lgamma")
	set(mathOverloads("", two("float8")...), "atan2", "atan2d")
	set([]MathFunction{{Result: "float8"}}, "pi")
	set([]MathFunction{
		{Args: []string{"float8", "float8", "float8", "int4"}, Result: "int4"},
		{Args: []string{"numeric", "numeric", "numeric", "int4"}, Result: "int4"},
	}, "width_bucket")
	return m
}()

// IsMathFunctionName tells whether resolveMathCall chooses the overload of name.
func IsMathFunctionName(name string) bool {
	return mathFunctions[strings.TrimPrefix(strings.ToLower(name), "pg_catalog.")] != nil
}

func mathFunctionName(fc *FuncCall) string {
	name := strings.TrimPrefix(strings.ToLower(fc.Name), "pg_catalog.")
	if mathFunctions[name] == nil || fc.ReturnType != "" || fc.Op != nil || fc.Star || fc.Variadic {
		return ""
	}
	return name
}

// mathArgType is the type of an argument as pg_type names it, "unknown" for an
// untyped literal or parameter. ok is false if goopg does not know it.
func mathArgType(e Expr) (name string, ok bool) {
	if isUnknownTypedArg(e) {
		return UnknownTypeName, true
	}
	t := exprType(e)
	if _, isParam := e.(*ParamRef); isParam && (t.Name == "" || t.Name == UnknownTypeName) {
		return UnknownTypeName, true
	}
	known, sure := ExprResultType(e)
	if t.Name == "" || t.Name == UnknownTypeName {
		t = known
	}
	name = commonTypeCanonical(t.Name)
	if category, _, _ := commonTypeCategory(name); category != 'N' && (!sure || commonTypeCanonical(known.Name) != name) || name == "" || name == UnknownTypeName {
		return "", false
	}
	if t.IsArray {
		name += "[]"
	}
	return name, true
}

// selectMathOverload returns the overload for arguments of these types.
// ambiguous says that there are several and none is best.
func selectMathOverload(overloads []MathFunction, types []string) (best *MathFunction, ambiguous bool) {
	var candidates []*MathFunction
	for i := range overloads {
		o := &overloads[i]
		if len(o.Args) != len(types) {
			continue
		}
		if slices.Equal(o.Args, types) {
			return o, false
		}
		if mathCoercible(types, o.Args) {
			candidates = append(candidates, o)
		}
	}
	// keep retains the candidates with the most arguments that fit.
	keep := func(fits func(from, to string) bool) {
		most := -1
		var kept []*MathFunction
		for _, o := range candidates {
			n := 0
			for i, t := range types {
				if t != UnknownTypeName && fits(t, o.Args[i]) {
					n++
				}
			}
			if n > most {
				most, kept = n, nil
			}
			if n == most {
				kept = append(kept, o)
			}
		}
		candidates = kept
	}
	if len(candidates) > 1 {
		keep(func(from, to string) bool { return from == to })
	}
	if len(candidates) > 1 {
		keep(func(from, to string) bool { return from == to || to == "float8" })
	}
	if len(candidates) > 1 && slices.Contains(types, UnknownTypeName) {
		// All are of the numeric category: the preferred type wins where one accepts it.
		for i, t := range types {
			if t != UnknownTypeName {
				continue
			}
			var preferred []*MathFunction
			for _, o := range candidates {
				if o.Args[i] == "float8" {
					preferred = append(preferred, o)
				}
			}
			if len(preferred) > 0 {
				candidates = preferred
			}
		}
	}
	if len(candidates) > 1 {
		// Unknown arguments are taken to have the type of the others.
		known := ""
		for _, t := range types {
			if t != UnknownTypeName {
				if known != "" && known != t {
					return nil, true
				}
				known = t
			}
		}
		var kept []*MathFunction
		for _, o := range candidates {
			if known != "" && !slices.ContainsFunc(o.Args, func(a string) bool { return !implicitlyCoercible(known, a) }) {
				kept = append(kept, o)
			}
		}
		if len(kept) != 1 {
			return nil, true
		}
		candidates = kept
	}
	if len(candidates) == 0 {
		return nil, false
	}
	return candidates[0], false
}

func mathCoercible(from, to []string) bool {
	for i, f := range from {
		if f != UnknownTypeName && !implicitlyCoercible(f, to[i]) {
			return false
		}
	}
	return true
}

// resolveMathCall casts the arguments of a mathematical function to the types of
// the overload that they select. Arguments whose types goopg does not know are
// left alone, and calls that a function of the user with the name takes.
func resolveMathCall(fc *FuncCall, called parser.ObjectName, cat catalog.Catalog) error {
	builtin := *fc
	builtin.ReturnType = ""
	name := mathFunctionName(&builtin)
	if name == "" {
		return nil
	}
	types := make([]string, len(fc.Args))
	for i, a := range fc.Args {
		var ok bool
		if types[i], ok = mathArgType(a); !ok || strings.HasPrefix(types[i], "macaddr") {
			return nil
		}
	}
	o, ambiguous := selectMathOverload(mathFunctions[name], types)
	if name == "trunc" && len(types) == 1 && types[0] == UnknownTypeName {
		o, ambiguous = nil, true // trunc(macaddr) and trunc(macaddr8) are as good
	}
	if cat != nil && cat.Routines() != nil {
		if users := cat.Routines().LookupByName(called); len(users) > 0 {
			if o == nil || slices.Contains(types, UnknownTypeName) || slices.ContainsFunc(users, func(r *catalog.Routine) bool {
				return slices.EqualFunc(r.ArgTypes, types, func(t catalog.Type, name string) bool {
					return !t.IsArray && commonTypeCanonical(t.Name) == name
				})
			}) {
				return nil
			}
			fc.ReturnType = "" // of the user's functions
		}
	}
	if o == nil {
		shown := make([]string, len(types))
		for i, t := range types {
			base, array := strings.CutSuffix(t, "[]")
			shown[i] = catalog.ArgTypeDisplayAlias(base)
			if array {
				shown[i] += "[]"
			}
		}
		err := &PlanError{Pos: fc.Pos(), Code: "42883", Message: fmt.Sprintf("function %s(%s) does not exist", fc.Name, strings.Join(shown, ", ")),
			Hint: "No function matches the given name and argument types. You might need to add explicit type casts."}
		if ambiguous {
			err.Code = "42725"
			err.Message = fmt.Sprintf("function %s(%s) is not unique", fc.Name, strings.Join(shown, ", "))
			err.Hint = "Could not choose a best candidate function. You might need to add explicit type casts."
		}
		return err
	}
	for i, a := range fc.Args {
		if types[i] != o.Args[i] {
			fc.Args[i] = &CastExpr{pos: a.Pos(), Operand: a, TargetType: o.Args[i], SourceType: types[i]}
		}
	}
	fc.Math = o
	return nil
}

// mathCastOps is what qualEvalOps counts for the casts of resolveMathCall.
func mathCastOps(exprs []Expr) (ops float64) {
	for _, e := range exprs {
		walkExprRefs(e, scopeSignal, exprVisitor{Visit: func(x Expr) bool {
			if fc, ok := x.(*FuncCall); ok && fc.Math != nil {
				for _, a := range fc.Args {
					if cast, ok := a.(*CastExpr); ok {
						ops += numericFamilyCastOps(cast)
					}
				}
			}
			return true
		}})
	}
	return ops
}
