package optimizer

import (
	"errors"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// MathFunction is an overload of a function: the name in pg_proc and the types. The name
// decides for a mathematical function.
type MathFunction struct {
	Name   string
	Args   []string
	Result string
	// Proc is set if the executor calls the function by its OID, and Operator if it runs
	// it as the built-in operator of the function.
	Proc     uint32
	Operator parser.OpCode
	// CastFrom is set for the function of a cast, which runs as the cast from this type
	// to Result.
	CastFrom string
	// Coercion marks a cast that is written as a call.
	Coercion bool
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
	if called.Schema != "" && called.Schema != "pg_catalog" || fc.ReturnType != "" || fc.Op != nil || fc.Star {
		return nil
	}
	// A call written pg_catalog.name, or one the grammar makes of SQL syntax
	// (TRIM, SUBSTRING …: SystemFuncName), names pg_catalog's function, and
	// so does the error for types none of its overloads takes. M0150-0136.
	if called.Schema == "" && (x.CatalogWritten || x.SQLSyntax) {
		called.Schema = "pg_catalog"
	}
	if x.VariadicArray != nil || slices.Contains(x.Variadic, true) {
		// Only for the functions called by OID: goopg knows too little of the others.
		called, whole := *fc, x.VariadicArray == nil
		if a, ok := x.VariadicArray.(*parser.ArrayConstructorExpr); ok && len(a.Elements) > 0 && isArrayType(exprType(fc.Args[len(fc.Args)-1])) {
			n := len(fc.Args) - len(a.Elements) // of a multidimensional array
			called.Args = append(fc.Args[:n:n], &FuncCall{pos: a.Pos(), Name: "array_construct", Args: fc.Args[n:]})
			whole = true
		}
		if err := checkBuiltinCall(&called, x.Name, whole, cat); err == nil && called.Math != nil && called.Math.Proc != 0 {
			fc.Args, fc.Math = called.Args, called.Math
		}
		return nil
	}
	if !mathFunctionNames[called.Name] {
		return checkBuiltinCall(fc, called, false, cat)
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
		return checkBuiltinCall(fc, called, false, cat) // trunc(macaddr), width_bucket(anycompatible, anycompatiblearray)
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

// ResolveOverload is resolveMathCall for an expression of PL/pgSQL.
func ResolveOverload(fc *FuncCall, x *parser.FuncCall, cat catalog.Catalog) error {
	if operatorFunctionsByName[x.Name.Name] {
		return nil
	}
	return resolveMathCall(fc, x, cat)
}

// mathCastOps is what qualEvalOps counts for the casts of resolveMathCall.
func mathCastOps(exprs []Expr) (ops float64) {
	for _, e := range exprs {
		walkExprRefs(e, scopeSignal, exprVisitor{Visit: func(x Expr) bool {
			if fc, ok := x.(*FuncCall); ok && fc.Math != nil {
				for _, a := range fc.Args {
					if cast, ok := a.(*CastExpr); ok {
						ops += castOps(cast)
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
func checkBuiltinCall(fc *FuncCall, called parser.ObjectName, variadic bool, cat catalog.Catalog) (err error) {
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
	given := argTyper{c}.args(fc.Args)
	fn, err := c.ResolveFunction(parsefunc.FuncName{Schema: called.Schema, Name: called.Name, Variadic: variadic}, given)
	var e *parsefunc.Error
	if errors.As(err, &e) && e.Code != "42883" && (e.Code != "42725" || called.Name != "extract" && slices.ContainsFunc(fc.Args, func(a Expr) bool { return !isUntypedLiteral(a) })) {
		return nil // the types of goopg are not certain enough for these
	}
	if err != nil {
		return analysisError(fc.Pos(), err)
	}
	if fn.Coercion != nil && fc.ReturnType == "" { // int4(x) means x::int4
		if from := exprType(fc.Args[0]).Name; from != UnknownTypeName && from != "" {
			fc.Math = &MathFunction{Name: called.Name, CastFrom: from, Result: c.GoopgTypeName(fn.Result), Coercion: true}
		}
		return nil
	}
	if fn.ProcInfo == nil || fn.OID >= parsefunc.FirstGenbkiObjectID || fc.ReturnType != "" {
		return nil
	}
	call := &MathFunction{Name: called.Name}
	switch {
	case parsefunc.Implemented(fn.OID):
		call.Proc = fn.OID
	case called.Name == "overlaps":
		return startsAndEnds(fc, cat)
	case !operatorFunctionsByName[called.Name]:
		if call.Operator = operatorOf(c, fn, fc.Args); len(fc.Args) == 1 && c.IsCastFunction(fn.OID, fn.Declared[0], fn.Result) {
			call.CastFrom = c.GoopgTypeName(fn.Declared[0])
		}
	}
	if fn.OID == multirangeUnnestOID {
		fc.ResultType = multirangeElement(cat, exprType(fc.Args[0])).Name
	}
	if call.Proc == 0 && call.Operator == parser.OpUnknown && call.CastFrom == "" {
		if t := exprType(fc).Name; t == UnknownTypeName {
			fc.ResultType = resultTypeName(c, fn, given)
		}
		return coerceBuiltinArgs(fc, fn, c, given, cat)
	}
	if slices.ContainsFunc(fn.Declared, parsefunc.IsPolymorphic) {
		actual := make([]uint32, len(given))
		for i, g := range given {
			actual[i] = g.Type
		}
		if err := c.Enforce(fn, actual); err != nil {
			return analysisError(0, err)
		}
	}
	defaults, err := parseDefaults(fn, false)
	if err != nil {
		return err
	}
	args := slices.Clone(fc.Args)
	for i := len(args); i < len(fn.Params); i++ {
		d, err := resolveExpr(defaults[fn.Params[i]], &resolveContext{cat: cat, settings: DefaultPlannerSettings()})
		if err != nil {
			return err
		}
		args = append(args, d)
	}
	given = argTyper{c}.args(args)
	for i := range args {
		if args[i], err = coerceArgument(cat, c, args[i], given[i].Type, fn.Declared[i]); err != nil {
			return err
		}
		if t := paramTyper(cat); t != nil {
			deduceNode(t, args[i])
		}
	}
	if n := len(args) - fn.NVArgs; fn.NVArgs > 0 {
		elem := c.Type(fn.Declared[n])
		args = append(args[:n:n], &FuncCall{pos: args[n].Pos(), Name: "array_construct", Args: args[n:], ReturnType: c.GoopgTypeName(elem.Array)})
	}
	call.Result = c.GoopgTypeName(fn.Result)
	fc.Args, fc.Math = args, call
	return nil
}

// IsBpchar tells whether e is a char(n) or a domain over it.
func IsBpchar(e Expr, cat catalog.Catalog) bool {
	c := parsefunc.NewCatalog(cat)
	t := argTyper{c}.typeOf(e)
	return t != 0 && t != parsefunc.UnknownOID && c.GetBaseType(t) == parsefunc.BpcharOID
}

// coerceBuiltinArgs is make_fn_arguments for a function that the executor calls by
// name, as far as the executor cannot do it: untyped literals get the types of the
// parameters ('2' was taken for a number that is missing), and char(n) loses its
// padding when it becomes text.
func coerceBuiltinArgs(fc *FuncCall, fn *parsefunc.Function, c *parsefunc.Catalog, given []parsefunc.Arg, cat catalog.Catalog) error {
	padded := func(i int) bool {
		return given[i].Type != parsefunc.UnknownOID && c.GetBaseType(given[i].Type) == parsefunc.BpcharOID &&
			(fn.Declared[i] == parsefunc.TextOID || fn.Declared[i] == parsefunc.NameOID)
	}
	todo := false
	for i, a := range fc.Args {
		todo = todo || i < len(fn.Declared) && (openLiteral(a) != nil || padded(i))
	}
	if len(fn.Declared) < len(given) || !todo {
		return nil
	}
	actual := make([]uint32, len(given))
	for i, g := range given {
		actual[i] = g.Type
	}
	t := newLiteralTyper(cat)
	args := slices.Clone(fc.Args)
	for i := range args {
		want := fn.Declared[i]
		if padded(i) {
			args[i] = &CastExpr{pos: args[i].Pos(), Operand: args[i], TargetType: c.GoopgTypeName(want), SourceType: "bpchar"}
			continue
		}
		if parsefunc.IsPolymorphic(want) {
			want = c.EnforceGenericTypeConsistency(slices.Clone(actual), slices.Clone(fn.Declared[:len(actual)]), want)
		}
		info := c.Type(want)
		if info == nil || info.TypType == 'p' || strings.HasPrefix(info.Name, "reg") {
			continue // the functions look up the name of a relation themselves
		}
		if err := t.coerce(&args[i], want); err != nil {
			return err
		}
	}
	fc.Args = args
	return nil
}

// operatorFunctionsByName are the functions of operators that the executor runs by name.
var operatorFunctionsByName = map[string]bool{
	"array_append": true, "array_cat": true, "array_prepend": true, "json_extract_path": true, "json_extract_path_text": true,
	"jsonb_extract_path": true, "jsonb_extract_path_text": true, "starts_with": true, "bitand": true, "bitcat": true, "bitnot": true,
	"mul_d_interval": true, "bitor": true, "bitshiftleft": true, "bitshiftright": true, "bitxor": true, "tsquery_or": true,
}

const tsvectorOID, tsqueryOID = 3614, 3615

// operatorOf is the built-in operator that uses the function, if the executor can run it
// on operands of the declared types.
func operatorOf(c *parsefunc.Catalog, fn *parsefunc.Function, args []Expr) parser.OpCode {
	if len(args) != len(fn.Declared) || len(args) == 0 {
		return parser.OpUnknown
	}
	name := c.OperatorOfFunction(fn.OID)
	if fn.Declared[0] == tsvectorOID || fn.Declared[0] == tsqueryOID {
		return parser.OpUnknown // the operator is the call
	}
	if len(args) == 1 {
		return map[string]parser.OpCode{"-": parser.OpUnaryNeg, "+": parser.OpUnaryPos, "~": parser.OpBitNot}[name]
	}
	return parser.ParseBinaryOp(name)
}

// startsAndEnds makes of overlaps(start, interval, ...) the form with ends, as the SQL
// functions of that name do.
func startsAndEnds(fc *FuncCall, cat catalog.Catalog) error {
	args := slices.Clone(fc.Args)
	for i := 1; i < len(args); i += 2 {
		if exprType(args[i]).Name != "interval" {
			continue
		}
		end, ok, err := timeArithCall(args[i].Pos(), parser.OpAdd, args[i-1], args[i])
		if err != nil {
			return err
		}
		if !ok {
			end = &BinaryOp{pos: args[i].Pos(), Op: parser.OpAdd, Left: args[i-1], Right: args[i]}
		}
		args[i] = end
	}
	fc.Args = args
	return checkBuiltinCall(fc, parser.ObjectName{Schema: "pg_catalog", Name: "overlaps"}, false, cat)
}

func checkExtract(e *ExtractExpr, cat catalog.Catalog) error {
	field := &StringConst{Value: e.Field, Type: catalog.Type{Name: UnknownTypeName}}
	return checkBuiltinCall(&FuncCall{pos: e.pos, Args: []Expr{field, e.Source}}, parser.ObjectName{Schema: "pg_catalog", Name: "extract"}, false, cat)
}

// resultTypeName is the type that a call of fn has for these arguments, "" if they
// do not decide a polymorphic one.
func resultTypeName(c *parsefunc.Catalog, fn *parsefunc.Function, given []parsefunc.Arg) string {
	if !parsefunc.IsPolymorphic(fn.Result) {
		return c.GoopgTypeName(fn.Result)
	}
	if len(given) != len(fn.Declared) {
		return ""
	}
	actual := make([]uint32, len(given))
	for i, g := range given {
		actual[i] = g.Type
	}
	own := *fn
	own.Declared = slices.Clone(fn.Declared)
	if c.Enforce(&own, actual) != nil {
		return ""
	}
	name := c.GoopgTypeName(own.Result)
	if strings.HasSuffix(name, "]") {
		return "" // see arrayCallResultType
	}
	return name
}
