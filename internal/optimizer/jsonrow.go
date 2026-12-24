package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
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
func jsonFunctionArgs(fc *FuncCall) error {
	name := strings.TrimPrefix(strings.ToLower(fc.Name), "pg_catalog.")
	switch name {
	case "to_json", "row_to_json", "array_to_json":
		fc.ReturnType = "json"
	case "to_jsonb":
		fc.ReturnType = "jsonb"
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

func checkAnyElement(arg Expr) error {
	lit, ok := arg.(*StringConst)
	untyped := ok && !lit.BitString
	if null, ok := arg.(*NullConst); ok {
		untyped = null.Type.Name == "" || null.Type.Name == "unknown"
	}
	if untyped {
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
		types := make([]string, len(args))
		for i, arg := range args {
			types[i] = catalog.ArgTypeDisplayAlias(typeNameWithArray(exprType(arg)))
		}
		return &PlanError{Pos: pos, Code: "42883", Message: fmt.Sprintf("function %s(%s) does not exist", name, strings.Join(types, ", ")),
			Hint: "No function matches the given name and argument types. You might need to add explicit type casts."}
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
