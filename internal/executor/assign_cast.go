package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

func init() { optimizer.EvalAssignedConst = evalAssignedConst }

// evalAssignedConst is optimizer.EvalAssignedConst. What needs more than the
// catalog and the settings fails later, when the statement runs.
func evalAssignedConst(cat catalog.Catalog, x *optimizer.CastExpr) (err error) {
	inLength := false // the function of the length coercion has no position
	defer func() {
		if recover() != nil {
			err = nil
		}
		if ee, ok := err.(*ExecError); ok {
			if lit, isLit := x.Operand.(*optimizer.StringConst); isLit && ee.Pos == 0 && !inLength {
				ee.Pos = lit.Pos()
			}
			err = &optimizer.PlanError{Code: ee.Code, Message: ee.Message, Detail: ee.Detail, Hint: ee.Hint, Context: ee.Context, Pos: ee.Pos}
		}
	}()
	ctx := planningContext(cat)
	im, _ := sessionTypeScope(cat)
	v, err := evalExprSlot(x.Operand, nil, ctx)
	if err != nil {
		return err
	}
	base := *x
	if x.Assigned.DeclaredTypeName != "" {
		if im != nil {
			if t, ok := im.DomainBaseType(x.TargetType, ctx.CurrentDatabaseOid); ok {
				// The constraints are checked when the statement runs.
				base.Assigned = &catalog.Column{Name: x.Assigned.Name, Type: t}
				if base.TargetType = t.Name; t.IsArray {
					base.TargetType += "[]"
				}
			}
		}
	}
	_, err = evalAssignment(ctx, &base, v)
	if err != nil && len(base.Assigned.Type.Args) > 0 {
		plain := *base.Assigned
		plain.Type.Args = nil
		without := base
		without.Assigned = &plain
		_, perr := evalAssignment(ctx, &without, v)
		inLength = perr == nil
	}
	if lit, ok := x.Operand.(*optimizer.StringConst); ok {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 && (ee.Code == "23514" || ee.Code == "23502") {
			ee.Pos = lit.Pos() // a constraint of an element, found by the input function
		}
	}
	return err
}

// planningContext is a Context with the catalogs and the settings that a statement is
// planned with, and nothing else.
func planningContext(cat catalog.Catalog) *Context {
	ctx := &Context{CmdID: storage.InvalidCommandId, Catalog: cat, PlanCatalog: cat}
	for c := cat; c != nil; {
		if sp, ok := c.(*catalog.SearchPathCatalog); ok {
			ctx.CurrentDatabaseOid, ctx.GetSetting = catalog.NamespaceDBOid(sp.DBOid), sp.Settings
		}
		if im, ok := c.(*catalog.InMemory); ok {
			ctx.Catalog = im // the functions ask for this type
			break
		}
		u, ok := c.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			break
		}
		c = u.Unwrap()
	}
	session := ctx.GetSetting
	ctx.GetSetting = func(name string) (string, bool) {
		if v := optimizer.LiteralSetting(cat, strings.ToLower(name)); v != "" {
			return v, true
		}
		if session == nil {
			return "", false
		}
		return session(name)
	}
	return ctx
}

// evalAssignment converts v to the type and the length of the column x.Assigned.
func evalAssignment(ctx *Context, x *optimizer.CastExpr, v Datum) (Datum, error) {
	cast := *x
	cast.Assigned = nil
	col := x.Assigned
	if col.DeclaredTypeName != "" || v.IsNull() {
		return evalCastValue(ctx, &cast, v) // with the length of the domain
	}
	if len(col.Type.Args) > 0 && !col.Type.IsArray && strings.EqualFold(col.Type.Name, "interval") {
		cast.Typmod = col.Type.Args[0] // the input function needs the fields
		return evalCastValue(ctx, &cast, v)
	}
	cast.Typmod = 0 // an assignment does not cut
	v, err := evalCastValue(ctx, &cast, v)
	if err != nil {
		return NullDatum, err
	}
	return applyColumnLength(ctx, col.Name, col.Type, v)
}

// applyColumnLength gives v the length of a type, as the input function does.
func applyColumnLength(ctx *Context, name string, t catalog.Type, v Datum) (Datum, error) {
	if len(t.Args) == 0 || v.IsNull() {
		return v, nil
	}
	cols, row := []catalog.Column{{Name: name, Type: t}}, Row{v}
	if err := coerceRowForConstraintChecks(cols, row, func(int) bool { return true }, ctx, 0); err != nil {
		return NullDatum, err
	}
	if v = row[0]; v.Kind != KindString || t.IsArray {
		return v, nil
	}
	s, err := coerceTextLikeDatum(t, v)
	if err != nil {
		return NullDatum, err
	}
	return NewStringDatum(catalog.PadBpchar(t, s)), nil
}

// uncheckedColumns selects the columns of a new row whose domains are not checked
// yet: a value that is assigned was checked when it was coerced.
func uncheckedColumns(cols []catalog.Column, uncertain []int, missing []bool) func(*catalog.Column) bool {
	var names map[string]bool
	add := func(i int) {
		if names == nil {
			names = map[string]bool{}
		}
		names[cols[i].Name] = true
	}
	for _, i := range uncertain {
		add(i)
	}
	for i, m := range missing {
		if m && cols[i].DeclaredTypeName != "" {
			add(i)
		}
	}
	return func(c *catalog.Column) bool { return c.GeneratedExpr != "" || names[c.Name] }
}
