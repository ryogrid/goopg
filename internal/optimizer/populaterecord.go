package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// IsPopulateRecordFunc reports json_populate_record, json_populate_recordset and their
// jsonb twins. The type of the first argument is that of the result.
func IsPopulateRecordFunc(name string) bool {
	switch strings.ToLower(name) {
	case "json_populate_record", "json_populate_recordset", "jsonb_populate_record", "jsonb_populate_recordset":
		return true
	}
	return false
}

// PopulateRecordColumns are the columns of the rows that name makes of the argument arg,
// nil if only the query can tell them (get_record_type_from_argument).
func PopulateRecordColumns(cat catalog.Catalog, name string, arg Expr) ([]catalog.Column, error) {
	t := exprType(arg)
	if cols, ok := catalog.CompositeColumns(cat, t); ok {
		return cols, nil
	}
	if row, ok := arg.(*FuncCall); ok && strings.EqualFold(row.Name, "row") {
		cols := make([]catalog.Column, len(row.Args))
		for i, a := range row.Args {
			cols[i] = catalog.Column{Name: fmt.Sprintf("f%d", i+1), Type: exprType(a), Ordinal: i}
			if untypedLiteral(a) {
				cols[i].Type = catalog.Type{Name: "text"}
			}
		}
		return cols, nil
	}
	if err := checkAnyElement(arg); err != nil {
		return nil, err
	}
	if t.Name == "record" && !t.IsArray {
		return nil, nil
	}
	return nil, &PlanError{Code: "42804", Message: fmt.Sprintf("first argument of %s must be a row type", strings.ToLower(name))}
}

// populateRecordArgs checks the arguments and adds the one with a default.
func populateRecordArgs(cat catalog.Catalog, name string, args []Expr) ([]Expr, error) {
	if len(args) == 0 {
		return args, nil // no function has none
	}
	if _, err := PopulateRecordColumns(cat, name, args[0]); err != nil {
		return nil, err
	}
	if len(args) == 2 && strings.HasPrefix(strings.ToLower(name), "json_") {
		args = append(args[:2:2], &BooleanConst{})
	}
	return args, nil
}

// populateRecordRoutine is the routine for a call of name whose arguments are args.
func populateRecordRoutine(name string, args []Expr) *catalog.Routine {
	r := &catalog.Routine{Schema: "pg_catalog", Name: strings.ToLower(name), Language: "internal", ReturnType: exprType(args[0]),
		Volatile: "s", Parallel: "s", Cost: "1"}
	if strings.HasSuffix(r.Name, "set") {
		r.ReturnsSet, r.Rows = true, "100"
	}
	return r
}

// bindPopulateRecord is bindTableFunc for these functions.
func bindPopulateRecord(cat catalog.Catalog, tf *parser.TableFuncRef, name string, args []parser.Expr, ctx *resolveContext) (*boundCall, error) {
	out := make([]Expr, len(args))
	for i, a := range args {
		var err error
		if out[i], err = resolveExpr(a, ctx); err != nil {
			return nil, err
		}
	}
	if err := coerceSetFuncArgs(cat, name, out, tf.Pos()); err != nil {
		return nil, err
	}
	out, err := populateRecordArgs(cat, name, out)
	if err != nil {
		return nil, err
	}
	return &boundCall{routine: populateRecordRoutine(name, out), args: out}, nil
}
