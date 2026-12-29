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
		stmt, err := f.bindCurrentOf(stmt)
		if err != nil {
			return nil, err
		}
		if len(f.params) > 0 || f.resultVar != nil {
			v, _ := rewriteExprValue(reflect.ValueOf(stmt), func(e parser.Expr) (parser.Expr, bool) {
				if x, ok := e.(*parser.ParamRef); ok && f.numbered(x.Number) != nil {
					return names.literal(x.Pos(), f.numbered(x.Number).slot), true
				}
				return nil, false
			}, 0)
			stmt = v.Interface().(parser.Stmt)
		}
		wins := noneWins
		switch f.conflict {
		case "use_column":
			wins = columnWins
		case "use_variable":
			wins = parameterWins
		}
		out, both, several := bindParamNames(ctxPlanCatalog(ctx), stmt, names, wins)
		if names.err != nil {
			return nil, names.err
		}
		if ins, ok := stmt.(*parser.InsertStmt); ok && wins != columnWins && ins.OnConflict != nil && ins.OnConflict.Target != nil && both == nil {
			for _, c := range ins.OnConflict.Target.Columns { // expressions in the grammar of PostgreSQL
				x := parser.NewColumnRef(0, []string{c})
				if c == "" || names.param(x) == nil {
					continue
				}
				if wins == parameterWins {
					return nil, &ExecError{Code: "42P10", Message: "there is no unique or exclusion constraint matching the ON CONFLICT specification"}
				}
				both = x
			}
		}
		if several { // colNameToVar, before the variable is looked up
			return nil, &ExecError{Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", both.Column)}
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

// forget drops the error of a name that was only looked up.
func (n *frameNames) forget() { n.err = nil }

// param is plpgsql_post_column_ref: a variable, a field of a record or row variable, or
// one of these with the name of the function.
func (n *frameNames) param(x *parser.ColumnRef) parser.Expr {
	if x.Column == "" || x.Column == "*" {
		return nil
	}
	name, field, ok := n.f.resolveColumn(x)
	switch {
	case !ok:
		if x.Column == "found" && x.Schema == "" && (x.Table == "" || x.Table == n.f.function) {
			return parser.NewBooleanConst(x.Pos(), n.f.found)
		}
		return nil
	case field == "":
		if strings.HasPrefix(name, "_old_") || strings.HasPrefix(name, "_new_") {
			return nil
		}
		fi, _ := n.f.lookup(name)
		if n.f.types[fi].Name == "record" && !n.f.values[fi].IsNull() {
			return n.row(x.Pos(), name)
		}
		return n.literal(x.Pos(), fi)
	}
	if e := n.field(x.Pos(), name, field); e != nil {
		return e
	}
	if n.err == nil {
		n.err = n.f.noField(name, field)
	}
	return nil
}

func (n *frameNames) field(pos int, table, column string) parser.Expr {
	if fi, ok := n.f.cell(table, column); ok {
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
	if table, ok := n.f.resolveStar(x); ok {
		return n.fieldsOf(x.Pos(), table)
	}
	return nil
}

func (n *frameNames) fieldsOf(pos int, table string) (out []parser.ResTarget) {
	var names []string
	if n.f.isTriggerRow(table) {
		for _, c := range n.f.trig.Cols {
			if !c.Dropped {
				names = append(names, c.Name)
			}
		}
	} else {
		for _, c := range n.f.fieldsOf(table) {
			names = append(names, c.Name)
		}
	}
	for _, name := range names {
		e := n.field(pos, table, name)
		if e == nil {
			return nil
		}
		out = append(out, parser.ResTarget{Alias: name, Expr: e})
	}
	return out
}

// star is a record variable as one value.
func (n *frameNames) star(x *parser.StarExpr) parser.Expr {
	if name, ok := n.f.resolveStar(x); ok {
		return n.row(x.Pos(), name)
	}
	return nil
}

// row is the record variable name as one value.
func (n *frameNames) row(pos int, name string) parser.Expr {
	fields := n.fieldsOf(pos, name)
	if fields == nil {
		return nil
	}
	if fi, ok := n.f.lookup(name); ok && n.f.types[fi].Name != "record" {
		return n.literal(pos, fi)
	}
	row := make([]parser.Expr, len(fields))
	for i, t := range fields {
		row[i] = t.Expr
	}
	return parser.NewRowExpr(pos, row)
}

func (n *frameNames) literal(pos, i int) parser.Expr {
	e := typedDatumLiteral(pos, n.f.values[i], n.f.types[i], n.f.cat)
	if name := n.f.collations[i]; name != "" {
		c := parser.NewCollateExpr(pos, e, parser.ObjectName{Name: name})
		c.Implicit = true
		return c
	}
	return e
}

// variableRef reads the variable in slot i. One with a collation needs the planner.
func (f *plpgsqlFrame) variableRef(i int, x *parser.ColumnRef) (optimizer.Expr, error) {
	if f.collations[i] != "" {
		return nil, wrapNeedsSQL(&ExecError{Code: "0A000", Pos: x.Pos(), Message: "a variable with COLLATE is read by the interpreter"})
	}
	return &optimizer.ColumnRef{Index: i, Name: x.Column, Type: f.types[i]}, nil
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
