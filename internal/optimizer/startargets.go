package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// starItem is one column of a `*` that no name stands for, as the second column
// a of a subquery. Expr is the column as it would be written.
type starItem struct {
	parser.Expr
	Rel, Item int // the star in the select list and the column in it, for the key
	value     Expr
}

// expandStars gives each column of a `*` a target of its own, as
// transformTargetList does, for the select lists that need it: GROUP BY positions
// count the columns, and a ProjectSet has one expression to a column.
func expandStars(s *parser.SelectStmt, ctx *resolveContext) (*parser.SelectStmt, error) {
	star, expand := false, len(s.GroupBy) > 0 || s.Having != nil
	for _, t := range s.Targets {
		if isStarTarget(t) {
			star = true
		} else if c, ok := t.Expr.(*parser.ColumnRef); !ok || c == nil {
			expand = true
		}
	}
	for _, o := range s.OrderBy {
		expand = expand || star && returnsSet(o.Expr, ctx.cat) // see withSetKeys
	}
	if !star || !expand && starWatch(ctx.cat) == nil {
		return s, nil
	}
	out := make([]parser.ResTarget, 0, len(s.Targets)+8)
	for i, t := range s.Targets {
		if !isStarTarget(t) {
			out = append(out, t)
			continue
		}
		items, err := starTargets(t, i, ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	c := *s
	c.Targets = out
	return &c, nil
}

// starTargets are the targets that the star t, number n of its list, stands for.
func starTargets(t parser.ResTarget, n int, ctx *resolveContext) ([]parser.ResTarget, error) {
	out, err := writtenStarTargets(t, n, ctx)
	if watch := starWatch(ctx.cat); watch != nil && err == nil {
		known := out
		if slices.ContainsFunc(out, func(t parser.ResTarget) bool { _, ok := t.Expr.(*starItem); return ok }) {
			known = nil
		}
		watch(t.Expr.Pos(), known)
	}
	return out, err
}

func writtenStarTargets(t parser.ResTarget, n int, ctx *resolveContext) ([]parser.ResTarget, error) {
	if is, ok := t.Expr.(*parser.IndirectionStar); ok {
		return fieldTargets(is, n, ctx)
	}
	star := t.Expr.(*parser.StarExpr)
	exprs, schema, err := expandStarTarget(star, ctx)
	if err != nil {
		return nil, err
	}
	names := func(name string, e Expr) [][]string {
		if star.Schema != "" {
			return [][]string{{star.Schema, star.Table, name}}
		}
		if star.Table != "" {
			return [][]string{{star.Table, name}}
		}
		var l [][]string
		if c, ok := e.(*ColumnRef); ok {
			for _, b := range ctx.bindings {
				if b.table == nil || b.qualifiedOnly || c.Index < b.offset || c.Index >= b.offset+len(b.table.Columns) {
					continue
				}
				if q := b.alias; q != "" {
					l = append(l, []string{q, name})
				} else if b.table.Name != "" {
					l = append(l, []string{b.table.Name, name})
				}
			}
		}
		return append(l, []string{name})
	}
	out := make([]parser.ResTarget, len(exprs))
	for i, e := range exprs {
		var written *parser.ColumnRef
		for _, parts := range names(schema[i].Name, e) {
			c := parser.NewColumnRef(star.Pos(), parts)
			if r, err := resolveColumnRef(c, ctx); err == nil && sameColumn(r, e) {
				written = c
				break
			}
		}
		if written != nil {
			out[i] = parser.ResTarget{Expr: written}
			if written.Column != schema[i].Name {
				out[i].Alias = schema[i].Name
			}
			continue
		}
		out[i] = parser.ResTarget{Alias: schema[i].Name, Expr: &starItem{
			Expr: parser.NewColumnRef(star.Pos(), names(schema[i].Name, e)[0]), Rel: n, Item: i, value: e}}
	}
	return out, nil
}

// expandRowStars expands `t.*` and `(expr).*` in the row constructor e, or in the
// ones that IN compares, as transformExpressionList does.
func expandRowStars(e parser.Expr, ctx *resolveContext) (parser.Expr, error) {
	if in, ok := e.(*parser.InExpr); ok {
		c := *in
		c.List = make([]parser.Expr, len(in.List))
		var err error
		changed := false
		expand := func(e parser.Expr) parser.Expr {
			r := e
			if err == nil && e != nil {
				if r, err = expandRowStars(e, ctx); r != e {
					changed = true
				}
			}
			return r
		}
		if _, isRow := rowConstructorElems(in.Operand); !isRow {
			return e, nil
		}
		c.Operand = expand(in.Operand)
		for i, item := range in.List {
			if _, isRow := rowConstructorElems(item); isRow {
				item = expand(item)
			}
			c.List[i] = item
		}
		if err != nil || !changed {
			return e, err
		}
		return &c, nil
	}
	elems, ok := rowConstructorElems(e)
	isStar := func(e parser.Expr) bool {
		switch e.(type) {
		case *parser.StarExpr, *parser.IndirectionStar:
			return true
		}
		return false
	}
	if !ok || !slices.ContainsFunc(elems, isStar) {
		return e, nil
	}
	var out []parser.Expr
	for i, el := range elems {
		if !isStar(el) {
			out = append(out, el)
			continue
		}
		items, err := starTargets(parser.ResTarget{Expr: el}, i, ctx)
		if err != nil {
			return nil, err
		}
		for _, t := range items {
			out = append(out, t.Expr)
		}
	}
	if call, ok := e.(*parser.FuncCall); ok {
		c := *call
		c.Args = out
		return &c, nil
	}
	c := *e.(*parser.RowExpr)
	c.Elems = out
	return &c, nil
}

func sameColumn(a, b Expr) bool {
	if x, ok := a.(*ColumnRef); ok {
		y, ok := b.(*ColumnRef)
		return ok && x.Index == y.Index
	}
	return exprEqual(a, b)
}

// namesRelation reports whether name is that of a FROM item in scope. Then a column
// of it is not a relation's row, though its value can be one.
func namesRelation(ctx *resolveContext, name string) bool {
	for cur := ctx; cur != nil && name != ""; cur = cur.parent {
		if _, ok := findBindingByName(cur.bindings, name); ok || pulledDerivedAliasMatches(cur, name, "") != nil {
			return true
		}
	}
	return false
}

// fieldTargets is ExpandRowReference: `(expr).*` is a FieldSelect for each field.
func fieldTargets(is *parser.IndirectionStar, n int, ctx *resolveContext) ([]parser.ResTarget, error) {
	arg, err := resolveExpr(is.Source, ctx)
	if err != nil {
		return nil, err
	}
	row, isRow := arg.(*RowExpr)
	if isRow {
		// The row of a relation: `(t).*` is `t.*`.
		var rel *parser.StarExpr
		if c, ok := is.Source.(*parser.ColumnRef); ok && !namesRelation(ctx, c.Table) && (c.Table != "" || namesRelation(ctx, c.Column)) {
			rel = &parser.StarExpr{Schema: c.Table, Table: c.Column}
		} else if star, ok := is.Source.(*parser.StarExpr); ok {
			rel = star
		}
		if rel != nil {
			return starTargets(parser.ResTarget{Expr: parser.NewStarExpr(is.Pos(), rel.Schema, rel.Table)}, n, ctx)
		}
	}
	var names []string
	typ := exprType(arg)
	if p, isParam := arg.(*ParamRef); isParam {
		if declared, ok := paramDeclaredType(ctx.cat, p.Number); ok {
			typ = declared
		}
	}
	if isRow {
		names = row.namesOfFields(ctx.cat)
	}
	if names != nil {
	} else if elems, ok := anonymousRowElems(arg); ok {
		for i := range elems {
			names = append(names, fmt.Sprintf("f%d", i+1))
		}
	} else {
		fields, ok := compositeTypeFields(ctx.cat, typ)
		if !ok {
			fields, ok = outParamRecordFields(ctx.cat, arg)
		}
		if !ok {
			if typ.Name == "record" {
				return nil, &PlanError{Code: "42809", Message: "record type has not been registered"}
			}
			return nil, &PlanError{Code: "42809",
				Message: fmt.Sprintf("type %s is not composite", catalog.ArgTypeDisplayAlias(typeNameWithArray(typ)))}
		}
		for _, f := range fields {
			names = append(names, f.name)
		}
	}
	out := make([]parser.ResTarget, len(names))
	for i, name := range names {
		out[i] = parser.ResTarget{Alias: name, Expr: parser.NewFieldSelect(is.Pos(), is.Source, name)}
	}
	return out, nil
}
