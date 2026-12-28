package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// mergedColumn is the column that JOIN USING or NATURAL makes of the two equally
// named ones, if it is not simply the one of the table that has the name:
// COALESCE(left, right) of a FULL JOIN, or a column with a cast to the common type
// of both (buildMergedJoinVar, parse_clause.c). The binding whose column the
// unqualified name and * would mean carries it; the qualified name is the
// table's own.
type mergedColumn struct {
	col  int
	expr Expr // as if the binding were at offset 0
}

// mergeColumn gives the bindings of a join the merged column col, if it needs one.
func mergeColumn(pos int, typ parser.JoinType, col string, bindings []rangeBinding, leftCtx, rightCtx *resolveContext) error {
	ref := &parser.ColumnRef{Column: col}
	l, err := resolveColumnRef(ref, leftCtx)
	if err != nil {
		return err
	}
	r, err := resolveColumnRef(ref, rightCtx)
	if err != nil {
		return err
	}
	pair := []Expr{l, r}
	lt, rt := exprType(l), exprType(r)
	if err := coerceCommonType("JOIN/USING", pair); err != nil {
		// transformJoinUsingClause has looked for the operator before.
		return &PlanError{Code: "42883", Message: fmt.Sprintf("operator does not exist: %s = %s",
			commonTypeDisplayName(commonTypeCanonical(exprType(l).Name)), commonTypeDisplayName(commonTypeCanonical(exprType(r).Name))),
			Hint: "No operator matches the given name and argument types. You might need to add explicit type casts."}
	}
	if err, ok := checkComparisonExists(leftCtx.cat, 0, "=", l, r).(*PlanError); ok {
		return err
	}
	if typeNameWithArray(lt) != typeNameWithArray(rt) || !slices.Equal(lt.Args, rt.Args) { // select_common_typmod
		for i, t := range []catalog.Type{lt, rt} {
			if pair[i] == []Expr{l, r}[i] && len(t.Args) > 0 {
				name := typeNameWithArray(withoutTypmod(t))
				pair[i] = &CastExpr{pos: pos, Operand: pair[i], TargetType: name, SourceType: name}
			}
		}
	}
	var e Expr
	carriers := bindings[:len(leftCtx.bindings)]
	switch typ {
	case parser.JoinFull:
		e = &FuncCall{pos: pos, Name: "coalesce", Args: pair}
	case parser.JoinRight:
		carriers = bindings[len(leftCtx.bindings):]
		if e = pair[1]; e == r {
			return nil
		}
	default:
		if e = pair[0]; e == l {
			return nil
		}
		if typ != parser.JoinLeft && pair[1] == r {
			e = r // prefer the one without a cast
		}
	}
	for k := range carriers {
		b := &carriers[k]
		if b.qualifiedOnly || b.pulledHidden || b.hidesColumn(col) {
			continue
		}
		for i, c := range b.table.Columns {
			if c.Name == col {
				kept := slices.DeleteFunc(slices.Clone(b.merged), func(m mergedColumn) bool { return m.col == i })
				b.merged = append(kept, mergedColumn{col: i, expr: shiftMergedColumn(e, -b.offset, 0)})
				return nil
			}
		}
	}
	return &PlanError{Pos: pos, Code: "XX000", Message: "column \"" + col + "\" of a JOIN has no table"}
}

func (b *rangeBinding) hidesColumn(name string) bool {
	return slices.ContainsFunc(b.usingHidden, func(h string) bool { return h == name })
}

// mergedAt is the merged column that column i of b stands for, read from a
// subquery level below, or nil.
func (b *rangeBinding) mergedAt(i, level int) Expr {
	for _, m := range b.merged {
		if m.col == i {
			return shiftMergedColumn(m.expr, b.offset, level)
		}
	}
	return nil
}

// shiftMergedColumn shifts the columns of a merged column's expression and reads them
// from a subquery level below.
func shiftMergedColumn(e Expr, by, level int) Expr {
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		if c, isCol := x.(*ColumnRef); isCol {
			moved := *c
			moved.Index += by
			if level > 0 {
				return outerRefOf(&moved, level)
			}
			return &moved
		}
		return x
	}})
	if !ok {
		panic("shiftMergedColumn: a merged column is not cloneable") // COALESCE and casts of columns
	}
	return out
}

// isMergedColumn reports whether x is the unqualified name of a merged column.
func isMergedColumn(x *parser.ColumnRef, ctx *resolveContext) bool {
	if namesTable(x, ctx) {
		return false
	}
	if u, _ := usingAliasOf(ctx, x.Table, x.Schema); u != nil {
		at := slices.IndexFunc(u.table.Columns, func(c catalog.Column) bool { return c.Name == x.Column })
		if at < 0 {
			return false
		}
		_, plain := u.cols[at].(*ColumnRef)
		return !plain
	}
	for i := range ctx.bindings {
		b := &ctx.bindings[i]
		for _, m := range b.merged {
			if !b.hidesColumn(x.Column) && b.table.Columns[m.col].Name == x.Column {
				return true
			}
		}
	}
	return false
}

// usingAlias is the alias of JOIN USING (join_using_alias): a name for the merged
// columns only. cols are as if the binding that carries it were at offset 0.
type usingAlias struct {
	table *catalog.Table
	cols  []Expr
}

// addUsingAlias gives the first binding of ctx, the join j, its USING alias.
func addUsingAlias(j parser.JoinExpr, using []string, ctx *resolveContext) error {
	first := &ctx.bindings[0]
	u := usingAlias{table: &catalog.Table{Name: j.UsingAlias}}
	for _, name := range using {
		e, err := resolveColumnRef(&parser.ColumnRef{Column: name}, ctx)
		if err != nil {
			return err
		}
		u.table.Columns = append(u.table.Columns, catalog.Column{Name: name, Type: exprType(e), Domain: domainOf(ctx.cat, e)})
		u.cols = append(u.cols, shiftMergedColumn(e, -first.offset, 0))
	}
	first.usingAs = append(slices.Clip(first.usingAs), u)
	return nil
}

// usingAliasOf is the USING alias with this name in ctx and the offset of its
// binding, or nil.
func usingAliasOf(ctx *resolveContext, name, schema string) (*usingAlias, int) {
	if schema != "" || name == "" {
		return nil, 0
	}
	for i := range ctx.bindings {
		b := &ctx.bindings[i]
		for k := range b.usingAs {
			if b.usingAs[k].table.Name == name {
				return &b.usingAs[k], b.offset
			}
		}
	}
	return nil, 0
}

// namesTable reports whether x is a table's own column by its name, not one that
// a join has merged.
func namesTable(x *parser.ColumnRef, ctx *resolveContext) bool {
	if x.Table == "" {
		return x.Schema != ""
	}
	u, _ := usingAliasOf(ctx, x.Table, x.Schema)
	return u == nil
}

// withoutUsingAlias is x for u.x, if e is that and both mean the same column.
func withoutUsingAlias(e parser.Expr, ctx *resolveContext) parser.Expr {
	c, ok := e.(*parser.ColumnRef)
	if !ok || ctx == nil {
		return e
	}
	if u, _ := usingAliasOf(ctx, c.Table, c.Schema); u == nil {
		return e
	}
	plain := parser.NewColumnRef(c.Pos(), []string{c.Column})
	a, err := resolveColumnRef(c, ctx)
	b, err2 := resolveColumnRef(plain, ctx)
	if err != nil || err2 != nil || !exprEqual(a, b) {
		return e
	}
	return plain
}

func readsOwnRow(e Expr) bool {
	reads := false
	walkExprTree(e, func(x Expr) {
		if _, ok := x.(*ColumnRef); ok {
			reads = true
		}
	})
	return reads
}

// usingRead is the equality that USING or NATURAL stands for.
type usingRead struct {
	pos         int
	left, right Expr
}

// usingColumns are the columns with a merged name, of the join at pos. PostgreSQL
// gives them no position; here it tells where a condition comes from
// (foreignNeed), and so the two sides have different ones, both in the word JOIN.
func usingColumns(pos int, name string, left, right *resolveContext) (l, r Expr, err error) {
	if l, err = resolveColumnRef(&parser.ColumnRef{Column: name}, left); err != nil {
		return nil, nil, err
	}
	if r, err = resolveColumnRef(&parser.ColumnRef{Column: name}, right); err != nil {
		return nil, nil, err
	}
	for i, e := range []Expr{l, r} {
		walkExprTree(e, func(x Expr) {
			if c, ok := x.(*ColumnRef); ok {
				c.pos = pos + i
			}
		})
	}
	return l, r, nil
}

// joinedBindings is what the joins of one FROM item make of its n bindings: the
// columns of *. nil means all columns, binding by binding.
type joinedBindings struct {
	n    int
	cols []analyzer.JoinColumn
}

func joinedColumnsOf(bindings []rangeBinding) []analyzer.JoinColumn {
	if bindings[0].joined != nil {
		return bindings[0].joined.cols
	}
	var cols []analyzer.JoinColumn
	for i, b := range bindings {
		add := func(k int) {
			cols = append(cols, analyzer.JoinColumn{Rel: i, Col: k, Name: b.table.Columns[k].Name})
		}
		if b.star != nil {
			for _, k := range b.star {
				add(k)
			}
			continue
		}
		for k := range b.table.Columns {
			add(k)
		}
	}
	return cols
}

// joinBindings returns the columns of the join of left and right, and the names
// that it merges.
func joinBindings(j parser.JoinExpr, left, right []rangeBinding) (*joinedBindings, []string, error) {
	if !j.Natural && len(j.Using) == 0 && left[0].joined == nil && right[0].joined == nil {
		return nil, nil, nil
	}
	cols, using, err := analyzer.JoinColumns(j, joinedColumnsOf(left), analyzer.ShiftJoinColumns(joinedColumnsOf(right), len(left)))
	if err != nil {
		return nil, nil, toPlanError(err)
	}
	return &joinedBindings{n: len(left) + len(right), cols: cols}, using, nil
}

// oldJoinOrder puts the merged columns of all joins first (StarExpr.OldJoinOrder).
func oldJoinOrder(bindings []rangeBinding, exprs []Expr, schema Schema) {
	var front, rest []int
	for i, c := range schema {
		if slices.ContainsFunc(bindings, func(b rangeBinding) bool { return b.hidesColumn(c.Name) }) {
			front = append(front, i)
		} else {
			rest = append(rest, i)
		}
	}
	e, s := slices.Clone(exprs), slices.Clone(schema)
	for at, i := range append(front, rest...) {
		exprs[at], schema[at] = e[i], s[i]
	}
}

// joinedContext is the scope of the join j of left and right, whose columns
// follow left's. j.Using becomes the names that the join merges.
func joinedContext(j *parser.JoinExpr, left, right *resolveContext) (*resolveContext, error) {
	n := len(left.bindings)
	joined, using, err := joinBindings(*j, left.bindings, right.bindings)
	if err != nil {
		return nil, err
	}
	j.Using = using
	bindings := slices.Concat(left.bindings, right.bindings)
	bindings[n].joined, bindings[0].joined = nil, joined
	reads := slices.Concat(left.bindings[0].usingReads, right.bindings[0].usingReads)
	for _, col := range using {
		l, r, err := usingColumns(j.Pos(), col, left, right)
		if err != nil {
			return nil, err
		}
		reads = append(reads, usingRead{j.Pos(), l, r})
	}
	bindings[n].usingReads, bindings[0].usingReads = nil, reads
	if len(using) > 0 {
		// The merged column is the right side's for a RIGHT JOIN and the left
		// side's otherwise, or mergeColumn's. The unqualified name does not mean the
		// other side's; right itself, which the join's condition uses, has it.
		hide := bindings[n:]
		if j.WrittenType() == parser.JoinRight {
			hide = bindings[:n]
		}
		for i := range hide {
			hide[i].usingHidden = append(slices.Clip(hide[i].usingHidden), using...)
		}
		for _, col := range using {
			if err := mergeColumn(j.Pos(), j.WrittenType(), col, bindings, left, right); err != nil {
				return nil, err
			}
		}
	}
	ctx := newResolveContext(bindings, right.schema, left.settings)
	ctx.cat, ctx.rtScope = left.cat, left.rtScope
	if j.UsingAlias != "" {
		if err := addUsingAlias(*j, using, ctx); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}
