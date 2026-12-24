package optimizer

import (
	"errors"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// MathFunction is an overload of a mathematical function: the name in pg_proc and
// the types.
type MathFunction struct {
	Name   string
	Args   []string
	Result string
}

// mathFunctionNames are the functions that the executor runs by their overload.
var mathFunctionNames = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.Fields(`abs ceil ceiling floor sign sqrt exp ln log log10 round trunc power pow
		gcd lcm mod div scale min_scale trim_scale factorial cbrt degrees radians sin cos tan cot asin acos atan
		sind cosd tand cotd asind acosd atand sinh cosh tanh asinh acosh atanh erf erfc gamma lgamma atan2 atan2d pi width_bucket`) {
		m[n] = true
	}
	return m
}()

// IsMathFunctionName tells whether resolveMathCall chooses the overload of name.
func IsMathFunctionName(name string) bool {
	return mathFunctionNames[strings.TrimPrefix(strings.ToLower(name), "pg_catalog.")]
}

// resolveMathCall casts the arguments of a mathematical function to the types of
// the overload that they select, which FuncCall.Math tells the executor. A call
// with an argument whose type goopg does not know is left alone.
func resolveMathCall(fc *FuncCall, x *parser.FuncCall, cat catalog.Catalog) (err error) {
	called := x.Name
	if called.Schema != "" && called.Schema != "pg_catalog" || fc.ReturnType != "" || fc.Op != nil || fc.Star || x.VariadicArray != nil || slices.Contains(x.Variadic, true) {
		return nil
	}
	if !mathFunctionNames[called.Name] {
		return checkBuiltinCall(fc, called, cat)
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
	t := argTyper{c}
	given := t.args(fc.Args)
	fn, err := c.ResolveFunction(parsefunc.FuncName{Schema: called.Schema, Name: called.Name}, given)
	if err != nil {
		var e *parsefunc.Error
		if errors.As(err, &e) && e.Code != "42883" && e.Code != "42725" {
			return nil
		}
		return analysisError(fc.Pos(), err)
	}
	numbers := []uint32{parsefunc.Int2OID, parsefunc.Int4OID, parsefunc.Int8OID, parsefunc.NumericOID, parsefunc.Float4OID, parsefunc.Float8OID}
	if fn.ProcInfo == nil || fn.OID >= parsefunc.FirstGenbkiObjectID || slices.ContainsFunc(fn.Declared, func(o uint32) bool { return !slices.Contains(numbers, o) }) {
		return nil // trunc(macaddr), width_bucket(anycompatible, anycompatiblearray)
	}
	fc.Args = slices.Clone(fc.Args)
	if len(given) == 1 && (called.Name == "round" || called.Name == "trunc") && fn.Declared[0] == parsefunc.NumericOID {
		// A function in SQL, which is inlined.
		if fn, err = c.ResolveFunction(parsefunc.FuncName{Name: called.Name}, []parsefunc.Arg{{Type: parsefunc.NumericOID}, {Type: parsefunc.Int4OID}}); err != nil {
			return analysisError(fc.Pos(), err)
		}
		fc.Args = append(fc.Args, &IntegerConst{pos: fc.Pos()})
		given = append(given, parsefunc.Arg{Type: parsefunc.Int4OID})
	}
	o := &MathFunction{Name: called.Name, Args: make([]string, len(fc.Args)), Result: c.GoopgTypeName(fn.Result)}
	for i, a := range fc.Args {
		o.Args[i] = c.GoopgTypeName(fn.Declared[i])
		if fc.Args[i], err = coerceArgument(cat, c, a, given[i].Type, fn.Declared[i]); err != nil {
			return err
		}
		if t := paramTyper(cat); t != nil {
			deduceNode(t, fc.Args[i])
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

// checkBuiltinCall refuses a call of a built-in function with types that none of its
// overloads takes. The functions of the executor look at the values only.
func checkBuiltinCall(fc *FuncCall, called parser.ObjectName, cat catalog.Catalog) (err error) {
	if cat == nil || len(catalog.BuiltinProcSignatures(called.Name)) == 0 {
		return nil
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
	_, err = c.ResolveFunction(parsefunc.FuncName{Schema: called.Schema, Name: called.Name}, argTyper{c}.args(fc.Args))
	var e *parsefunc.Error
	if errors.As(err, &e) && e.Code != "42883" && (e.Code != "42725" || called.Name != "extract") {
		return nil // the types of goopg are not certain enough for these
	}
	if err != nil {
		return analysisError(fc.Pos(), err)
	}
	return nil
}

func checkExtract(e *ExtractExpr, cat catalog.Catalog) error {
	field := &StringConst{Value: e.Field, Type: catalog.Type{Name: UnknownTypeName}}
	return checkBuiltinCall(&FuncCall{pos: e.pos, Args: []Expr{field, e.Source}}, parser.ObjectName{Schema: "pg_catalog", Name: "extract"}, cat)
}
