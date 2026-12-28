package executor

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// hideParams keeps the parameters of a function from the statement of an EXECUTE in
// it, until the returned function is called.
func hideParams(ctx *Context) (restore func()) {
	cat, params := ctx.PlanCatalog, ctx.Params
	if sp, ok := cat.(*catalog.SearchPathCatalog); ok && (sp.ParamTypes != nil || sp.ParamValueOf != nil) {
		cp := *sp
		cp.ParamTypes, cp.ParamValueOf = nil, nil
		ctx.PlanCatalog = &cp
	}
	ctx.Params = nil
	return func() { ctx.PlanCatalog, ctx.Params = cat, params }
}

// refuseParams reports the first $n in the statement of an EXECUTE, whose USING values
// are in the text already. EXPLAIN (GENERIC_PLAN) may have them.
func refuseParams(stmt parser.Stmt, query string) error {
	if x, ok := stmt.(*parser.ExplainStmt); ok && x.Options.GenericPlan {
		return nil
	}
	var first *parser.ParamRef
	rewriteExprValue(reflect.ValueOf(stmt), func(e parser.Expr) (parser.Expr, bool) {
		if p, ok := e.(*parser.ParamRef); ok && (first == nil || p.Pos() < first.Pos()) {
			first = p
		}
		return nil, false
	}, 0)
	if first == nil {
		return nil
	}
	return &ExecError{Code: "42P02", Message: fmt.Sprintf("there is no parameter $%d", first.Number), InternalQuery: query, InternalPos: first.Pos()}
}

// assignQueryValue converts a value of a query's column to the type of the variable
// that takes it (exec_cast_value).
func assignQueryValue(ctx *Context, v Datum, from, to catalog.Type, name string) (Datum, error) {
	if v.IsNull() || to.Name == "" || from.Name == to.Name && from.IsArray == to.IsArray && len(to.Args) == 0 || strings.EqualFold(to.Name, "record") && !to.IsArray {
		return v, nil
	}
	cat := parsefunc.NewCatalog(ctxPlanCatalog(ctx))
	src, dst := cat.TypeOID(from), cat.TypeOID(to)
	if src == 0 || dst == 0 || src == dst && len(to.Args) == 0 {
		return v, nil
	}
	if out, done, err := userCast(ctx, v, from, to, parsefunc.CoerceAssignment); err != nil {
		return v, err
	} else if done {
		return plpgsqlAssignCoerce(out, to, 0, fmt.Sprintf("variable %q", name), ctx)
	}
	if out, done, err := castVariable(ctx, v, from, to); done || err != nil {
		return out, err
	}
	if src != dst && !to.IsArray {
		if isTextTypeName(to.Name) || to.Name == "name" {
			v = NewStringDatum(castText(ctx, from, v))
		}
	}
	v, done, err := assignTyped(ctx, v, from, to)
	if err == nil && !done {
		v, err = inputOfOtherType(ctx, v, from, to)
	}
	if err != nil {
		return v, err
	}
	return plpgsqlAssignCoerce(v, to, 0, fmt.Sprintf("variable %q", name), ctx)
}

// assignQueryRow is assignQueryValue for the whole row of a query: targets are its
// variables, or the only one is a record or of a composite type.
func (f *plpgsqlFrame) assignQueryRow(ctx *Context, targets []string, row Row, schema optimizer.Schema) (Row, optimizer.Schema, error) {
	if len(row) == 0 {
		return row, schema, nil
	}
	types := make([]catalog.Type, len(targets))
	for i, t := range targets {
		if idx, ok := f.lookup(t); ok {
			types[i] = f.types[idx]
		}
	}
	names := targets
	if len(targets) == 1 && f.isRecordVar(targets[0]) {
		fields := fieldsOfType(ctx, types[0])
		if len(fields) == 0 || types[0].IsArray {
			return row, schema, nil
		}
		types, names = make([]catalog.Type, len(fields)), make([]string, len(fields))
		for i, fd := range fields {
			types[i], names[i] = declaredFieldType(ctx, fd), fd.Name
		}
	}
	out, cols := make(Row, len(types)), make(optimizer.Schema, len(types))
	for i, t := range types {
		out[i] = NullDatum
		if i >= len(row) || i >= len(schema) {
			cols[i] = optimizer.SchemaColumn{Name: names[i], Type: t}
			continue
		}
		var err error
		if out[i], err = assignQueryValue(ctx, row[i], schema[i].Type, t, names[i]); err != nil {
			return nil, nil, err
		}
		cols[i] = schema[i]
		cols[i].Name = names[i]
		if t.Name != "" {
			cols[i].Type = t
		}
	}
	return out, cols, nil
}

// assignRow assigns the first row of a query to the targets of INTO or of a FOR loop:
// a record, or variables that each take a column.
func (f *plpgsqlFrame) assignRow(ctx *Context, targets []string, row Row, schema optimizer.Schema) error {
	if mapped := f.triggerRowTargets(targets); slices.ContainsFunc(mapped, func(t string) bool { return strings.Contains(t, ".") || f.isTriggerField(t) }) {
		return f.assignTargets(ctx, mapped, row, schema)
	}
	old := f.valuesToRestore(ctx, targets)
	row, schema, err := f.assignQueryRow(ctx, f.triggerRowTargets(targets), row, schema)
	if err != nil {
		return err
	}
	bindSelectIntoRow(targets, row, schema, f, ctx)
	return f.checkVariables(ctx, targets, old)
}

// assignTargets is assignRow for targets of which some are fields of records. Each is
// checked and stored before the next one (exec_move_row_from_fields).
func (f *plpgsqlFrame) assignTargets(ctx *Context, targets []string, row Row, schema optimizer.Schema) error {
	for i, t := range targets {
		v, from := NullDatum, catalog.Type{}
		if i < len(row) && i < len(schema) {
			v, from = row[i], schema[i].Type
		}
		name, field, dotted := strings.Cut(t, ".")
		if !dotted {
			idx, ok := f.lookup(name)
			if !ok && f.isTriggerField(name) {
				return &ExecError{Code: "42703", Message: fmt.Sprintf("record \"%s\" has no field \"%s\"", name[1:4], name[5:])}
			}
			if !ok {
				return &ExecError{Code: "42601", Message: fmt.Sprintf("\"%s\" is not a known variable", name)}
			}
			v, err := assignQueryValue(ctx, v, from, f.types[idx], name)
			if err == nil {
				err = f.setVariable(ctx, idx, name, v)
			}
			if err != nil {
				return err
			}
			continue
		}
		idx, n, typ, err := f.fieldOf(ctx, name, field, 0)
		if err != nil {
			return err
		}
		if v, err = assignQueryValue(ctx, v, from, typ, field); err != nil {
			return err
		}
		if err := f.setField(ctx, idx, n, name, field, typ, v); err != nil {
			return err
		}
	}
	return nil
}
