package executor

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// PL/pgSQL variable binding over a parsed SQL tree (M0146-0072, P15-28).
//
// PostgreSQL plans every PL/pgSQL expression and statement as a query whose variable
// references are parameters (pl_exec.c exec_prepare_plan, plpgsql_param_ref). These
// helpers return a copy of the tree with every reference to a variable replaced by a
// typed literal of the variable's current value. The copy is copy-on-write: only nodes on
// a path to a replaced reference are cloned, so the routine's cached body AST is never
// modified.

// bindStatement puts the values of the variables into stmt. A statement without
// variables in PostgreSQL, a utility command, is left as it is, but not the query in it.
func (f *plpgsqlFrame) bindStatement(ctx *Context, stmt parser.Stmt) (parser.Stmt, error) {
	f.bindCatalog(ctx)
	switch x := stmt.(type) {
	case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt, *parser.CallStmt:
		names := &frameNames{f: f}
		out, both := bindParamNames(ctxPlanCatalog(ctx), stmt, names)
		if names.err != nil {
			return nil, names.err
		}
		if ins, ok := stmt.(*parser.InsertStmt); ok && ins.OnConflict != nil && ins.OnConflict.Target != nil && both == nil {
			for _, c := range ins.OnConflict.Target.Columns { // expressions in the grammar of PostgreSQL
				if x := parser.NewColumnRef(0, []string{c}); c != "" && names.param(x) != nil {
					both = x
				}
			}
		}
		switch f.conflict {
		case "use_column":
			return out, nil
		case "use_variable":
			if both != nil {
				nv, _ := rewriteExprValue(reflect.ValueOf(out), func(e parser.Expr) (parser.Expr, bool) {
					if x, ok := e.(*parser.ColumnRef); ok {
						to := names.param(x)
						return to, to != nil
					}
					return nil, false
				}, 0)
				return nv.Interface().(parser.Stmt), nil
			}
		}
		if both != nil {
			name := both.Column
			if both.Table != "" {
				name = both.Table + "." + name
			}
			return nil, &ExecError{Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", name),
				Detail: "It could refer to either a PL/pgSQL variable or a table column."}
		}
		return out, nil
	case *parser.ExplainStmt:
		inner, err := f.bindStatement(ctx, x.Inner)
		if err != nil {
			return nil, err
		}
		out := *x
		out.Inner = inner
		return &out, nil
	case *parser.CreateTableStmt:
		if x.SelectSource == nil {
			return stmt, nil
		}
		inner, err := f.bindSelect(ctx, x.SelectSource)
		if err != nil {
			return nil, err
		}
		out := *x
		out.SelectSource = inner
		return &out, nil
	}
	return stmt, nil
}

// bindSelect is bindStatement for a query in an expression.
func (f *plpgsqlFrame) bindSelect(ctx *Context, s *parser.SelectStmt) (*parser.SelectStmt, error) {
	if s == nil || f == nil {
		return s, nil
	}
	out, err := f.bindStatement(ctx, s)
	if err != nil {
		return nil, err
	}
	return out.(*parser.SelectStmt), nil
}

// frameNames are the names that a query can use for the variables of a frame.
type frameNames struct {
	f   *plpgsqlFrame
	err error
}

// param is plpgsql_post_column_ref: a variable, a field of a record or row variable, or
// one of these with the name of the function.
func (n *frameNames) param(x *parser.ColumnRef) parser.Expr {
	if x.Column == "" || x.Column == "*" {
		return nil
	}
	table, qualified := x.Table, n.f.function != ""
	switch {
	case x.Schema != "":
		if !qualified || x.Schema != n.f.function {
			return nil
		}
	case qualified && table == n.f.function && !n.f.isRecordVar(table):
		table = ""
	}
	if table == "" {
		if fi, ok := n.f.lookup(x.Column); ok && !strings.HasPrefix(x.Column, "_old_") && !strings.HasPrefix(x.Column, "_new_") {
			if strings.EqualFold(n.f.types[fi].Name, "record") && !n.f.values[fi].IsNull() {
				return n.star(parser.NewStarExpr(x.Pos(), "", x.Column))
			}
			return n.literal(x.Pos(), fi)
		}
		if n.f.trig == nil && x.Column == "found" {
			return parser.NewBooleanConst(x.Pos(), n.f.found)
		}
		return nil
	}
	trigRow := n.f.trig != nil && (table == "old" || table == "new")
	if !trigRow && !n.f.isRecordVar(table) {
		return nil
	}
	if e := n.field(x.Pos(), table, x.Column); e != nil {
		return e
	}
	if n.err == nil {
		n.err = &ExecError{Code: "42703", Message: fmt.Sprintf("record %q has no field %q", table, x.Column)}
	}
	return nil
}

func (n *frameNames) field(pos int, table, column string) parser.Expr {
	if fi, ok := n.f.lookup("_" + table + "_" + column); ok {
		return n.literal(pos, fi)
	}
	if le, err := lowerPLpgSQLExpr(&parser.ColumnRef{Table: table, Column: column}, n.f); err == nil {
		d, err := evalExpr(le, n.f.values, NewContext())
		if err != nil {
			n.err = err
			return nil
		}
		return typedDatumLiteral(pos, d, optimizer.ExprType(le), n.f.cat)
	}
	return nil
}

// fields are the columns of `x.*` for a record variable x.
func (n *frameNames) fields(x *parser.StarExpr) (out []parser.ResTarget) {
	if x.Schema != "" {
		return nil
	}
	table := x.Table
	var names []string
	if n.f.trig != nil && (table == "old" || table == "new") {
		for _, c := range n.f.trig.Cols {
			if !c.Dropped {
				names = append(names, c.Name)
			}
		}
	} else {
		for _, c := range n.f.compositeVarFields[table] {
			names = append(names, c.Name)
		}
	}
	for _, name := range names {
		e := n.field(x.Pos(), table, name)
		if e == nil {
			return nil
		}
		out = append(out, parser.ResTarget{Alias: name, Expr: e})
	}
	return out
}

// star is a record variable as one value.
func (n *frameNames) star(x *parser.StarExpr) parser.Expr {
	fields := n.fields(x)
	if fields == nil {
		return nil
	}
	if fi, ok := n.f.lookup(x.Table); ok && !strings.EqualFold(n.f.types[fi].Name, "record") {
		return n.literal(x.Pos(), fi)
	}
	row := make([]parser.Expr, len(fields))
	for i, t := range fields {
		row[i] = t.Expr
	}
	return parser.NewRowExpr(x.Pos(), row)
}

func (n *frameNames) literal(pos, i int) parser.Expr {
	return typedDatumLiteral(pos, n.f.values[i], n.f.types[i], n.f.cat)
}

// rewriteParserExpr returns a copy of e in which every expression node for
// which repl returns (replacement, true) is replaced. The copy is
// copy-on-write: only nodes on a path to a replacement are cloned, so e
// itself is never modified. Used for PL/pgSQL variable binding
// (M0146-0072) and trigger WHEN binding (M0146-0077).
func rewriteParserExpr(e parser.Expr, repl func(parser.Expr) (parser.Expr, bool)) parser.Expr {
	if e == nil {
		return e
	}
	nv, changed := rewriteExprValue(reflect.ValueOf(&e).Elem(), repl, 0)
	if !changed {
		return e
	}
	return nv.Interface().(parser.Expr)
}

// rewriteExprValue is parser.RewriteExprValue.
func rewriteExprValue(v reflect.Value, repl func(parser.Expr) (parser.Expr, bool), depth int) (reflect.Value, bool) {
	return parser.RewriteExprValue(v, repl, depth)
}

// typedDatumLiteral spells d as a literal of type t — PG's parameter of the
// variable's declared type.
func typedDatumLiteral(pos int, d Datum, t catalog.Type, cat catalog.Catalog) parser.Expr {
	if d.Kind == KindInt && isIntegerTypeName(t.Name) && !t.IsArray && parsefunc.BuiltinTypeName(t.Name) == "int4" {
		if d.Int < 0 {
			return parser.NewCastExpr(pos, parser.NewStringConst(pos, strconv.FormatInt(d.Int, 10)), parser.ObjectName{Name: "int4"}, nil)
		}
		return parser.NewIntegerConst(pos, d.Int)
	}
	if e, err := parser.ParseExpr(typedSQLLiteral(d, t, cat)); err == nil {
		return e
	}
	return parser.NewStringConst(pos, literalText(t, d))
}
