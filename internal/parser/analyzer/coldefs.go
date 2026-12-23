package analyzer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ResolveColumnDefinition gives the column that an entry of a column definition
// list describes. The executor sets it, which knows the types and collations.
var ResolveColumnDefinition func(cat catalog.Catalog, d parser.ColumnDefinition) (catalog.Column, error)

// recordFunctions are the built-in functions whose result only the query
// describes.
var recordFunctions = map[string]bool{
	"json_to_record": true, "json_to_recordset": true, "jsonb_to_record": true, "jsonb_to_recordset": true,
}

// IsRecordFunction reports the built-in functions that need a column definition
// list.
func IsRecordFunction(name string) bool { return recordFunctions[strings.ToLower(name)] }

// DefinedColumns are the columns of a column definition list, with the checks of
// addRangeTableEntryForFunction.
func DefinedColumns(cat catalog.Catalog, defs []parser.ColumnDefinition) ([]catalog.Column, error) {
	cols := make([]catalog.Column, len(defs))
	for i, d := range defs {
		if d.SetOf {
			return nil, analyzeError(d.Pos(), "42P16", fmt.Sprintf("column \"%s\" cannot be declared SETOF", d.Name))
		}
		cols[i] = catalog.Column{Name: d.Name, Type: catalog.Type{Name: strings.ToLower(d.Type.Name), Args: d.Type.Args, IsArray: d.Type.IsArray}}
		if ResolveColumnDefinition != nil {
			c, err := ResolveColumnDefinition(cat, d)
			if err != nil {
				return nil, err
			}
			cols[i] = c
		}
		cols[i].Ordinal = i
	}
	seen := map[string]bool{}
	for _, c := range cols {
		if seen[c.Name] {
			return nil, analyzeError(-1, "42701", fmt.Sprintf("column name \"%s\" specified more than once", c.Name))
		}
		seen[c.Name] = true
	}
	return cols, nil
}

type functionResult uint8

const (
	resultUnknown functionResult = iota
	resultScalar
	resultRecord      // described by nothing but the query
	resultOutColumns  // a record of the OUT parameters
	resultNamedRecord // a composite type
)

// functionResultClass is get_expr_result_type for a function in FROM.
func functionResultClass(cat catalog.Catalog, schema string, tf *parser.TableFuncRef) functionResult {
	if IsRecordFunction(tf.Name) {
		return resultRecord
	}
	if cat == nil {
		return resultScalar
	}
	if r := rangeRoutine(cat, schema, tf); r != nil {
		outs := 0
		for _, m := range r.ArgModes {
			if m == "o" || m == "b" {
				outs++
			}
		}
		_, composite := catalog.CompositeColumns(cat, r.ReturnType)
		switch {
		case outs > 1:
			return resultOutColumns
		case strings.EqualFold(r.ReturnType.Name, "record") && !r.ReturnType.IsArray && outs == 0:
			return resultRecord
		case composite:
			return resultNamedRecord
		}
		return resultScalar
	}
	if name := strings.ToLower(tf.Name); cat != nil && !catalog.IsBuiltinProcName(name) && cat.Routines().LookupByName(parser.ObjectName{Name: name}) == nil {
		return resultUnknown // the planner reports it
	}
	if fn := *tf; len(tableFuncBaseColumns(&fn, "", nil)) > 1 {
		return resultOutColumns
	}
	return resultScalar
}

// checkColumnDefinitions checks where rv has a column definition list and where
// it needs one (transformRangeFunction, addRangeTableEntryForFunction).
func checkColumnDefinitions(cat catalog.Catalog, rv parser.RangeVar) error {
	tf := rv.TableFunc
	if tf == nil || rv.OfTarget {
		return nil
	}
	fns, schema := tf.RowsFuncs, ""
	if len(fns) == 0 {
		schema = rv.Schema
		fns = []parser.RowsFromEntry{{Name: tf.Name, Args: tf.Args, ArgNames: tf.ArgNames, Variadic: tf.Variadic}}
	}
	single := &parser.TableFuncRef{}
	check := func(pos int, f parser.RowsFromEntry) error {
		*single = parser.TableFuncRef{Name: f.Name, Args: f.Args, ArgNames: f.ArgNames, Variadic: f.Variadic}
		class := functionResultClass(cat, schema, single)
		if len(f.ColDefs) == 0 {
			if class == resultRecord {
				return analyzeError(pos, "42601", "a column definition list is required for functions returning \"record\"")
			}
			return nil
		}
		at := f.ColDefs[0].Pos()
		switch class {
		case resultOutColumns:
			return analyzeError(at, "42601", "a column definition list is redundant for a function with OUT parameters")
		case resultNamedRecord:
			return analyzeError(at, "42601", "a column definition list is redundant for a function returning a named composite type")
		case resultScalar:
			return analyzeError(at, "42601", "a column definition list is only allowed for functions returning \"record\"")
		}
		if class == resultUnknown {
			return nil
		}
		_, err := DefinedColumns(cat, f.ColDefs)
		return err
	}
	if len(tf.ColDefs) > 0 {
		at, calls := tf.ColDefs[0].Pos(), 0
		for _, f := range fns {
			if len(f.ColDefs) > 0 {
				return analyzeError(at, "42601", "multiple column definition lists are not allowed for the same function")
			}
			if strings.EqualFold(f.Name, "unnest") {
				calls += len(f.Args)
			} else {
				calls++
			}
		}
		switch {
		case calls != 1 && len(tf.RowsFuncs) > 0:
			return &AnalyzeError{Pos: at, Code: "42601", Message: "ROWS FROM() with multiple functions cannot have a column definition list",
				Hint: "Put a separate column definition list for each function inside ROWS FROM()."}
		case calls != 1:
			return &AnalyzeError{Pos: at, Code: "42601", Message: "UNNEST() with multiple arguments cannot have a column definition list",
				Hint: "Use separate UNNEST() calls inside ROWS FROM(), and attach a column definition list to each one."}
		case tf.WithOrdinality:
			return &AnalyzeError{Pos: at, Code: "42601", Message: "WITH ORDINALITY cannot be used with a column definition list",
				Hint: "Put the column definition list inside ROWS FROM()."}
		}
		f := fns[0]
		f.ColDefs = tf.ColDefs
		return check(tf.Pos(), f)
	}
	for _, f := range fns {
		pos := tf.Pos()
		if len(tf.RowsFuncs) > 0 {
			pos = f.Pos()
		}
		if err := check(pos, f); err != nil {
			return err
		}
	}
	return nil
}
