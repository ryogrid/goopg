package optimizer

import (
	"reflect"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// planCall is transformCallStmt.
func planCall(s *parser.CallStmt, cat catalog.Catalog) (Node, error) {
	for _, a := range s.Args {
		pos := -1
		if parserExprHasNode(reflect.ValueOf(a), 0, func(x any) bool {
			switch e := x.(type) {
			case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
				pos = e.(parser.Expr).Pos()
			case *parser.InExpr:
				if e.Subquery != nil {
					pos = e.Pos()
				}
			}
			return pos >= 0
		}) {
			return nil, &PlanError{Pos: max(pos, 0), Code: "0A000", Message: "cannot use subquery in CALL argument"}
		}
	}
	ctx := &resolveContext{cat: cat, parent: planParentOf(cat), settings: DefaultPlannerSettings()}
	rc := routineCall{pos: s.NamePos, name: s.Name, args: s.Args, argNames: s.ArgNames, variadic: s.Variadic, call: true}
	bc, err := bindRoutineCall(cat, rc, func(a parser.Expr) (Expr, error) { return resolveExpr(a, ctx) })
	if err != nil {
		return nil, err
	}
	return &Call{pos: s.Pos(), Stmt: s, Func: bc.call(s.NamePos, s.Name.String())}, nil
}

// bindTableFunc is bindRoutineCall for a function in FROM.
func bindTableFunc(cat catalog.Catalog, schema string, tf *parser.TableFuncRef, name string, args []parser.Expr, argNames []string, variadic bool, lateral *resolveContext) (*boundCall, error) {
	rc := routineCall{pos: tf.Pos(), name: parser.ObjectName{Schema: schema, Name: name}, args: args, argNames: argNames, variadic: variadic}
	// The arguments see the FROM items to the left and the outer queries.
	ctx := &resolveContext{cat: cat, parent: planParentOf(cat), settings: DefaultPlannerSettings()}
	if lateral != nil {
		ctx = lateral
		if lateral.parent == nil {
			cp := *lateral
			cp.parent = planParentOf(cat)
			ctx = &cp
		}
	}
	return bindRoutineCall(cat, rc, func(a parser.Expr) (Expr, error) { return resolveExpr(a, ctx) })
}

// planUserTableFunc plans a call of a user's function in FROM.
func planUserTableFunc(rv parser.RangeVar, cat catalog.Catalog, bound *boundCall, sourceIdx int16) (Node, rangeBinding, error) {
	tf, r := rv.TableFunc, bound.routine
	if r == nil {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "0A000", Message: "a cast is not supported as a function in FROM"}
	}
	if len(tf.ColDefs) > 0 {
		return planRecordRoutine(rv, cat, r, bound.args, sourceIdx)
	}
	alias := rv.Alias
	if alias == "" {
		alias = tf.Name
	}
	aliases := rv.Columns
	if tf.WithOrdinality && len(aliases) > 0 {
		aliases = aliases[:len(aliases)-1]
	}
	cols := userRoutineColumnSchema(cat, r, alias, aliases)
	if len(aliases) > len(cols) {
		have, want := len(cols), len(rv.Columns)
		if tf.WithOrdinality {
			have++
		}
		return nil, rangeBinding{}, tooManyColumnAliases(alias, have, want)
	}
	var schema Schema
	for _, c := range cols {
		schema = append(schema, SchemaColumn{Name: c.Name, Type: c.Type, SourceTableIdx: sourceIdx})
	}
	var node Node
	if r.ReturnsSet || r.OID == 0 && r.Language == "internal" {
		node = &UserSrfScan{pos: tf.Pos(), Routine: r, Args: bound.args, Alias: alias, schema: schema, Row: catalog.RoutineReturnsRow(cat, r)}
	} else {
		// One call and one row, a row of NULLs for a NULL result
		// (ExecMakeTableFunctionResult, execSRF.c).
		node = &ScalarFuncScan{pos: tf.Pos(), Func: bound.call(tf.Pos(), strings.ToLower(tf.Name)), schema: schema, Row: catalog.RoutineReturnsRow(cat, r)}
	}
	b := rangeBinding{table: &catalog.Table{Name: alias, Columns: cols}, alias: alias, offset: 0, sourceIdx: sourceIdx}
	if c := parsefunc.NewCatalog(cat); c.IsComplex(c.TypeOID(r.ReturnType)) {
		b.returns, b.returnsOID = r.ReturnType.Name, c.TypeOID(r.ReturnType)
	}
	if tf.WithOrdinality {
		n, nb := wrapOrdinality(node, b, rv, sourceIdx)
		return n, nb, nil
	}
	return node, b, nil
}

func init() { analyzer.RangeFunction = rangeFunction }

// rangeFunction finds the function behind a call in FROM for the analyzer. The
// columns that its arguments may name are not known there; without them the
// number of arguments decides.
func rangeFunction(cat catalog.Catalog, schema string, tf *parser.TableFuncRef) *catalog.Routine {
	bound, err := bindTableFunc(cat, schema, tf, tf.Name, tf.Args, tf.ArgNames, tf.Variadic, nil)
	if err == nil {
		if bound == nil {
			return nil
		}
		return bound.routine
	}
	return parsefunc.NewCatalog(cat).RoutineByArity(parsefunc.FuncName{Schema: schema, Name: tf.Name, NArgs: len(tf.Args), Variadic: tf.Variadic})
}

// expandsAsUserSRF reports whether a call of r in a select list makes a row for
// each result. A set-returning C function of a library that is not built into
// goopg has no results to expand.
func expandsAsUserSRF(r *catalog.Routine) bool {
	if !r.ReturnsSet {
		return false
	}
	switch strings.ToLower(r.Language) {
	case "sql", "plpgsql":
		return true
	case "c":
		m, ok := extension.FindModule(r.Probin)
		return ok && m.Symbols != nil
	}
	return false
}
