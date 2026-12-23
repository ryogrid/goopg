package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// planRecordRoutine plans a function in FROM that returns record. Its columns
// are those of the column definition list.
func planRecordRoutine(rv parser.RangeVar, cat catalog.Catalog, r *catalog.Routine, args []Expr, sourceIdx int16) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	cols, err := analyzer.DefinedColumns(cat, tf.ColDefs)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	alias := rv.Alias
	if alias == "" {
		alias = strings.ToLower(tf.Name)
	}
	schema := make(Schema, len(cols))
	for i, c := range cols {
		schema[i] = SchemaColumn{Name: c.Name, Type: c.Type, SourceTableIdx: sourceIdx}
	}
	node := &UserSrfScan{pos: tf.Pos(), Routine: r, Args: args, Alias: alias, schema: schema, RecordColumns: cols}
	return node, rangeBinding{table: &catalog.Table{Name: alias, Columns: cols}, alias: alias, sourceIdx: sourceIdx}, nil
}

// planJSONRecord plans json_to_record, json_to_recordset and their jsonb twins.
func planJSONRecord(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	name := strings.ToLower(tf.Name)
	typ, _, _ := strings.Cut(name, "_")
	ctx := functionArgContext(lateralCtx, cat)
	args, types := make([]Expr, len(tf.Args)), make([]string, len(tf.Args))
	matches := len(args) == 1
	for i, a := range tf.Args {
		e, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		t := exprType(e)
		_, literal := e.(*StringConst)
		if literal || t.Name == "" || strings.EqualFold(t.Name, "unknown") {
			types[i] = "unknown"
			if e, err = resolveExpr(parser.NewCastExpr(a.Pos(), a, parser.ObjectName{Name: typ}, nil), ctx); err != nil {
				return nil, rangeBinding{}, err
			}
		} else {
			types[i] = pgTypeofDisplayName(t)
			matches = matches && strings.EqualFold(t.Name, typ) && !t.IsArray
		}
		args[i] = e
	}
	if !matches {
		return nil, rangeBinding{}, undefinedFunction(tf.Pos(), name, types)
	}
	r := &catalog.Routine{Schema: "pg_catalog", Name: name, Language: "internal", ReturnType: catalog.Type{Name: "record"},
		Volatile: "s", Parallel: "s", Cost: "1"}
	if strings.HasSuffix(name, "set") {
		r.ReturnsSet, r.Rows = true, "100"
	}
	return planRecordRoutine(rv, cat, r, args, sourceIdx)
}

func functionArgContext(lateralCtx *resolveContext, cat catalog.Catalog) *resolveContext {
	if lateralCtx == nil {
		return &resolveContext{cat: cat, parent: planParentOf(cat), settings: DefaultPlannerSettings()}
	}
	if lateralCtx.parent == nil {
		cp := *lateralCtx
		cp.parent = planParentOf(cat)
		return &cp
	}
	return lateralCtx
}

func argumentTypeNames(args []parser.Expr, lateralCtx *resolveContext, cat catalog.Catalog) []string {
	ctx := functionArgContext(lateralCtx, cat)
	types := make([]string, len(args))
	for i, a := range args {
		types[i] = "unknown"
		if e, err := resolveExpr(a, ctx); err == nil {
			if t := exprType(e); t.Name != "" {
				if _, literal := e.(*StringConst); !literal {
					types[i] = pgTypeofDisplayName(t)
				}
			}
		}
	}
	return types
}

func undefinedFunction(pos int, name string, types []string) *PlanError {
	return &PlanError{Pos: pos, Code: "42883",
		Message: fmt.Sprintf("function %s(%s) does not exist", name, strings.Join(types, ", ")),
		Hint:    "No function matches the given name and argument types. You might need to add explicit type casts."}
}
