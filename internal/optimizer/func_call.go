package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// routineCall is a call as it is written.
type routineCall struct {
	pos      int
	name     parser.ObjectName
	args     []parser.Expr
	argNames []string
	variadic bool // the last argument is marked VARIADIC
}

func funcCallAsWritten(x *parser.FuncCall) routineCall {
	rc := routineCall{pos: x.Pos(), name: x.Name, args: x.Args, argNames: x.ArgNames, variadic: x.ExplicitArray()}
	if x.VariadicArray != nil {
		n := len(x.Args)
		for n > 0 && x.Variadic[n-1] {
			n--
		}
		rc.args = append(x.Args[:n:n], x.VariadicArray)
		rc.variadic = true
	}
	return rc
}

// boundCall is what a routineCall means.
type boundCall struct {
	routine *catalog.Routine // nil for a built-in function
	// args are the values of all input parameters. For a built-in function
	// they are builtinArgs.
	args        []Expr
	builtinArgs []parser.Expr
	cast        string // the type that a cast written as a call converts to
	result      uint32
	resultType  string
	spread      bool // VARIADIC "any": the arguments are not collected
}

// bindRoutineCall is ParseFuncOrColumn for a name that a routine of the user
// has, and expand_function_arguments. It returns nil when goopg's dispatch by
// name decides: the name is that of a built-in function only, or the call can
// be `column(row)`. resolve resolves an argument.
func bindRoutineCall(cat catalog.Catalog, rc routineCall, resolve func(parser.Expr) (Expr, error)) (*boundCall, error) {
	if cat == nil {
		return nil, nil
	}
	user := false
	if rs := cat.Routines(); rs != nil {
		user = rs.HasName(rc.name.Name)
	}
	if !user && rc.argNames == nil {
		return nil, nil
	}
	c := parsefunc.NewCatalog(cat)
	if user && !c.HasUserRoutine(rc.name.Schema, rc.name.Name) && rc.argNames == nil && c.IsBuiltinFunction(rc.name.Name) {
		return nil, nil
	}
	args := make([]Expr, len(rc.args))
	for i, a := range rc.args {
		var err error
		if args[i], err = resolve(a); err != nil {
			return nil, err
		}
	}
	name := parsefunc.FuncName{Schema: rc.name.Schema, Name: rc.name.Name, ArgNames: givenNames(rc.argNames), Variadic: rc.variadic}
	return bindFunction(c, rc, name, args, resolve)
}

// givenNames drops the entries of the positional arguments.
func givenNames(names []string) []string {
	for i, n := range names {
		if n != "" {
			return names[i:]
		}
	}
	return nil
}

func bindFunction(c *parsefunc.Catalog, rc routineCall, name parsefunc.FuncName, args []Expr, resolve func(parser.Expr) (Expr, error)) (bc *boundCall, err error) {
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(parsefunc.Unresolved)
			if !ok {
				panic(p)
			}
			bc, err = nil, &PlanError{Pos: rc.pos, Code: "0A000", Message: "cannot resolve function " + name.String() + ": " + u.Reason}
		}
	}()
	t := argTyper{c}
	given := t.args(args)
	fn, err := c.ResolveFunction(name, given)
	if err != nil {
		if e, ok := err.(*parsefunc.Error); ok && e.Code == "42883" && len(args) == 1 && name.Schema == "" && !rc.variadic &&
			name.ArgNames == nil && c.IsRowType(given[0].Type) {
			return nil, nil
		}
		return nil, analysisError(rc.pos, err)
	}
	if fn.Coercion != nil {
		return &boundCall{args: args, cast: c.GoopgTypeName(fn.Result), result: fn.Result}, nil
	}
	defaults, err := parseDefaults(fn)
	if err != nil {
		return nil, err
	}
	if fn.OID < parsefunc.FirstGenbkiObjectID || fn.Kind == 'a' {
		if name.ArgNames == nil {
			return nil, nil
		}
		in := make([]parser.Expr, len(fn.Params))
		for i, p := range fn.Params {
			if i < len(rc.args) {
				in[p] = rc.args[i]
			} else {
				in[p] = defaults[p]
			}
		}
		return &boundCall{builtinArgs: in}, nil
	}
	r := c.Routine(fn.OID)
	if r == nil {
		parsefunc.Fail("its catalog entry is gone")
	}
	actual := make([]uint32, len(fn.Params))
	for i, g := range given {
		actual[i] = g.Type
	}
	for i := len(args); i < len(fn.Params); i++ {
		d, err := resolve(defaults[fn.Params[i]])
		if err != nil {
			return nil, err
		}
		args = append(args, d)
		actual[i] = t.typeOf(d)
	}
	if err := c.Enforce(fn, actual); err != nil {
		return nil, analysisError(0, err)
	}
	in := make([]Expr, len(args))
	for i, p := range fn.Params {
		in[p] = coerceArgument(c, args[i], actual[i], fn.Declared[i])
	}
	bc = &boundCall{routine: r, args: in, result: fn.Result, resultType: c.GoopgTypeName(fn.Result)}
	switch {
	case fn.NVArgs > 0 && fn.Variadic != parsefunc.AnyOID:
		n := len(in) - fn.NVArgs
		elem := fn.Declared[n]
		if parsefunc.IsPolymorphic(elem) {
			elem = actual[n]
		}
		if e := c.Type(elem); e == nil || e.Array == 0 {
			return nil, &PlanError{Pos: args[n].Pos(), Code: "42704", Message: "could not find array type for data type " + c.FormatTypeBE(elem)}
		}
		arr := &FuncCall{pos: args[n].Pos(), Name: "array_construct", Args: in[n:], ReturnType: c.GoopgTypeName(c.Type(elem).Array)}
		bc.args = append(in[:n:n], arr)
	case fn.Variadic == parsefunc.AnyOID:
		bc.spread = true
		if n := len(given) - 1; rc.variadic && c.GetBaseElementType(actual[n]) == 0 {
			return nil, &PlanError{Pos: args[n].Pos(), Code: "42804", Message: "VARIADIC argument must be an array"}
		}
	}
	return bc, nil
}

// parseDefaults returns the default expressions by parameter.
func parseDefaults(fn *parsefunc.Function) (map[int]parser.Expr, error) {
	if len(fn.Declared) == 0 || len(fn.DefaultSQL) == 0 {
		return nil, nil
	}
	stmts, err := parser.Parse("SELECT " + strings.Join(fn.DefaultSQL, ", "))
	if err != nil {
		return nil, err
	}
	targets := stmts[0].(*parser.SelectStmt).Targets
	out := make(map[int]parser.Expr, len(targets))
	first := len(fn.ArgTypes) - len(targets)
	for i, t := range targets {
		out[first+i] = t.Expr
	}
	return out, nil
}

// coerceArgument is make_fn_arguments for one argument.
func coerceArgument(c *parsefunc.Catalog, e Expr, from, to uint32) Expr {
	if from == to || to == parsefunc.AnyOID || parsefunc.IsPolymorphic(to) || c.IsRowType(from) || c.IsRowType(to) || from != parsefunc.UnknownOID && c.IsBinaryCoercible(from, to) {
		return e
	}
	name := c.GoopgTypeName(to)
	if n, ok := e.(*NullConst); ok {
		return &NullConst{pos: n.pos, Type: catalog.Type{Name: name}}
	}
	return &CastExpr{pos: e.Pos(), Operand: e, TargetType: name, SourceType: exprType(e).Name}
}

// checkPlainFunction refuses what only aggregate and window functions take.
func checkPlainFunction(x *parser.FuncCall) error {
	name := x.Name.String()
	what := ""
	switch {
	case x.Star:
		what = name + "(*)"
	case x.Distinct:
		what = "DISTINCT"
	case len(x.WithinGroup) > 0:
		what = "WITHIN GROUP"
	case len(x.OrderBy) > 0:
		what = "ORDER BY"
	case x.Filter != nil:
		what = "FILTER"
	default:
		return nil
	}
	return &PlanError{Pos: x.Pos(), Code: "42809", Message: what + " specified, but " + name + " is not an aggregate function"}
}
