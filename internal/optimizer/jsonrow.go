package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// JSONRowFuncName is the internal function that makes the JSON object of a row
// whose fields are known: its arguments are RowExpr.NotNullElem and then the name
// and the value of each field. A record that has been evaluated is text and does
// not know the names and types of its fields any more.
const JSONRowFuncName = "__goopg_json_row"

// jsonRow replaces a row constructor or a whole-row reference by the call that
// makes its JSON object, also within the row. Other expressions stay.
func jsonRow(e Expr) Expr {
	elems, ok := anonymousRowElems(e)
	if !ok {
		return e
	}
	notNull, names := 0, []string(nil)
	if r, ok := e.(*RowExpr); ok {
		notNull, names = r.NotNullElem, r.FieldNames
	}
	if names == nil {
		notNull = -1 // ROW(...) is never NULL
	}
	args := []Expr{&IntegerConst{pos: e.Pos(), Value: int64(notNull)}}
	for i, el := range elems {
		name := fmt.Sprintf("f%d", i+1)
		if i < len(names) {
			name = names[i]
		}
		args = append(args, &StringConst{pos: e.Pos(), Value: name}, jsonRow(el))
	}
	return &FuncCall{pos: e.Pos(), Name: JSONRowFuncName, Args: args, ReturnType: "json"}
}

// jsonFunctionArgs prepares the arguments of the functions that make JSON of any
// value. to_json and to_jsonb take anyelement, which an untyped literal is not.
func jsonFunctionArgs(cat catalog.Catalog, fc *FuncCall, x *parser.FuncCall, resolve func(parser.Expr) (Expr, error)) error {
	name := strings.TrimPrefix(strings.ToLower(fc.Name), "pg_catalog.")
	switch name {
	case parser.JSONIsPredicateFunc:
		return jsonIsPredicateArg(cat, fc)
	case "to_json", "row_to_json", "array_to_json":
		fc.ReturnType = "json"
	case "to_jsonb":
		fc.ReturnType = "jsonb"
	case "json_build_array", "json_build_object", "jsonb_build_array", "jsonb_build_object":
		return jsonBuildArgs(fc, name, x, resolve)
	case "json_populate_record", "jsonb_populate_record", "json_populate_recordset", "jsonb_populate_recordset":
		if fc.RoutineOID != 0 {
			return nil
		}
		var err error
		fc.Args, err = populateRecordArgs(cat, name, fc.Args)
		return err
	default:
		return nil
	}
	if len(fc.Args) == 0 {
		return nil
	}
	if strings.HasPrefix(name, "to_") {
		if err := checkAnyElement(fc.Args[0]); err != nil {
			return err
		}
	}
	fc.Args[0] = jsonRow(fc.Args[0])
	return nil
}

// jsonBuildArgs is jsonFunctionArgs for the functions of (VARIADIC "any").
func jsonBuildArgs(fc *FuncCall, name string, x *parser.FuncCall, resolve func(parser.Expr) (Expr, error)) error {
	fc.ReturnType, _, _ = strings.Cut(name, "_")
	fc.Variadic = slices.Contains(x.Variadic, true) || x.VariadicArray != nil
	if !fc.Variadic {
		for i, arg := range fc.Args {
			fc.Args[i] = jsonRow(arg)
		}
		return nil
	}
	if x.VariadicArray != nil { // Args has its elements, each with a type of its own
		arr, err := resolve(x.VariadicArray)
		if err != nil {
			return err
		}
		n := len(fc.Args)
		for n > 0 && x.Variadic[n-1] {
			n--
		}
		fc.Args = append(fc.Args[:n:n], arr)
	}
	if len(fc.Args) != 1 {
		return noSuchFunction(name, fc.Args, fc.pos)
	}
	arg := fc.Args[0]
	if t, ok := ExprResultType(arg); checkAnyElement(arg) != nil || ok && !t.IsArray && !strings.HasSuffix(t.Name, "[]") {
		return &PlanError{Pos: arg.Pos(), Code: "42804", Message: "VARIADIC argument must be an array"}
	}
	return nil
}

func noSuchFunction(name string, args []Expr, pos int) error {
	types := make([]string, len(args))
	for i, arg := range args {
		name, dims, _ := strings.Cut(typeNameWithArray(exprType(arg)), "[")
		if types[i] = catalog.ArgTypeDisplayAlias(name); dims != "" {
			types[i] += "[]"
		}
	}
	return &PlanError{Pos: pos, Code: "42883", Message: fmt.Sprintf("function %s(%s) does not exist", name, strings.Join(types, ", ")),
		Hint: "No function matches the given name and argument types. You might need to add explicit type casts."}
}

// untypedLiteral says that e is a string or NULL of type unknown.
func untypedLiteral(e Expr) bool {
	typ := "text"
	if lit, ok := e.(*StringConst); ok && !lit.BitString {
		typ = lit.Type.Name
	} else if null, ok := e.(*NullConst); ok {
		typ = null.Type.Name
	}
	return typ == "" || typ == UnknownTypeName
}

func checkAnyElement(arg Expr) error {
	if untypedLiteral(arg) {
		return &PlanError{Code: "42804", Message: "could not determine polymorphic type because input has type unknown"}
	}
	return nil
}

// jsonAggregate describes json_agg and its relatives.
type jsonAggregate struct {
	JSONB, Object, Strict, Unique bool
}

// JSONAggregate reports whether name is one of them.
func JSONAggregate(name string) (jsonAggregate, bool) {
	var a jsonAggregate
	switch name {
	case "json_agg", "json_agg_strict", "jsonb_agg", "jsonb_agg_strict":
	case "json_object_agg", "json_object_agg_strict", "json_object_agg_unique", "json_object_agg_unique_strict",
		"jsonb_object_agg", "jsonb_object_agg_strict", "jsonb_object_agg_unique", "jsonb_object_agg_unique_strict":
		a.Object = true
	default:
		return a, false
	}
	a.JSONB = strings.HasPrefix(name, "jsonb")
	a.Strict = strings.HasSuffix(name, "_strict")
	a.Unique = strings.Contains(name, "_unique")
	return a, true
}

func (a jsonAggregate) resultType() catalog.Type {
	if a.JSONB {
		return catalog.Type{Name: "jsonb"}
	}
	return catalog.Type{Name: "json"}
}

// args checks and prepares the arguments of a call of name.
func (a jsonAggregate) args(name string, args []Expr, distinct bool, pos int) error {
	want := 1
	if a.Object {
		want = 2
	}
	if len(args) != want {
		return noSuchFunction(name, args, pos)
	}
	if !a.Object {
		if err := checkAnyElement(args[0]); err != nil {
			return err
		}
	}
	for i, arg := range args {
		args[i] = jsonRow(arg)
		if distinct && args[i] != arg {
			return &PlanError{Pos: arg.Pos(), Code: "0A000", Message: fmt.Sprintf("DISTINCT of rows is not supported in %s", name)}
		}
	}
	return nil
}

// textSearchConversion reports the functions that read a text with a configuration. Their
// procost is 100.
func textSearchConversion(name string) bool {
	switch strings.TrimPrefix(strings.ToLower(name), "pg_catalog.") {
	case "to_tsvector", "to_tsquery", "plainto_tsquery", "phraseto_tsquery", "websearch_to_tsquery":
		return true
	}
	return false
}

// regconfigArg makes the literal that names the configuration a regconfig, as parse
// analysis does: it is looked up once, and a foreign scan can tell whether to ship it.
func regconfigArg(fc *FuncCall) {
	if len(fc.Args) != 2 || !textSearchConversion(fc.Name) {
		return
	}
	if c, ok := fc.Args[0].(*StringConst); ok && c.IsUntyped() {
		fc.Args[0] = NewCastExpr(c.Pos(), c, "regconfig", true)
	}
}

// jsonIsPredicateArg is transformJsonIsPredicate (parse_expr.c) on the
// resolved operand of IS JSON: a string type (coerced to text), unknown, json,
// jsonb or bytea; anything else is 42804 with no position. M0150-0085.
func jsonIsPredicateArg(cat catalog.Catalog, fc *FuncCall) error {
	if len(fc.Args) != 2 {
		return nil
	}
	t := exprType(fc.Args[0])
	base := t
	if cat != nil && !t.IsArray {
		if d, ok := cat.LookupDomain(t.Name); ok && d != nil {
			base = d.Base
		}
	}
	// The internal "char" (OID 18, typcategory Z) is not a string type to
	// transformJsonParseArg; goopg's name for it is "char" without a typmod
	// (bare CHAR always carries its length, pgTypeofDisplayName). M0150-0151.
	internalChar := !base.IsArray && strings.EqualFold(base.Name, "char") && len(base.Args) == 0
	if !base.IsArray && !internalChar {
		switch strings.ToLower(base.Name) {
		case "", UnknownTypeName, "text", "varchar", "bpchar", "char", "name", "citext", "json", "jsonb", "bytea":
			return nil
		}
	}
	// format_type_be of the operand's own type (a domain by its name).
	display := pgTypeofDisplayName(catalog.Type{Name: t.Name, IsArray: t.IsArray, Args: t.Args})
	if oid := domainOf(cat, fc.Args[0]).Type; oid != 0 { // a column over a domain
		if c := domainCatalog(cat); c != nil {
			if name := c.GoopgTypeName(oid); name != "" {
				display = name
			}
		}
	}
	return &PlanError{Code: "42804", Message: fmt.Sprintf("cannot use type %s in IS JSON predicate", display)}
}
