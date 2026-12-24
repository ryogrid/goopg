package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// expandVirtual is expand_virtual_generated_columns for a condition: a virtual
// generated column of a table is replaced by its expression. So the condition is
// folded if the column is constant, and is estimated and printed as in PostgreSQL,
// which has no statistics of the column. always says which relations no outer
// join below the condition can replace by NULLs; nil is every one.
//
// goopg stores the column, so its value stays right where the expression is not
// put in: outside conditions, and where an outer join can make NULLs of the row and
// the expression does not turn them into NULL (PostgreSQL needs a PlaceHolderVar
// there). A foreign scan and a child read through its parent compute their columns
// themselves (foreignvirtual.go).
func expandVirtual(e Expr, bindings []rangeBinding, always func(b *rangeBinding) bool, cat catalog.Catalog) (Expr, error) {
	if !hasVirtual(bindings, cat) {
		return e, nil
	}
	if and, ok := e.(*BinaryOp); ok && and.Op == parser.OpAnd {
		var err error
		if and.Left, err = expandVirtual(and.Left, bindings, always, cat); err != nil {
			return nil, err
		}
		and.Right, err = expandVirtual(and.Right, bindings, always, cat)
		return e, err
	}
	reads, wholeRow := false, false
	if !walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
		if cr, ok := x.(*ColumnRef); ok {
			b, _ := virtualBinding(bindings, cr, cat)
			reads = reads || b != nil
		}
		if row, ok := x.(*RowExpr); ok && !row.Constructor {
			wholeRow = true
		}
		return true
	}}) || !reads {
		return e, nil // the same node: conditions are known by it
	}
	var failed error
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		cr, isCol := x.(*ColumnRef)
		if !isCol {
			return x
		}
		b, tbl := virtualBinding(bindings, cr, cat)
		if b == nil {
			return x
		}
		value, err := assignedVirtual(cat, tbl, cr.Index-b.offset)
		if err != nil {
			failed = err
			return x
		}
		// Whether a whole row is NULL is seen by its columns.
		if always != nil && !always(b) && (wholeRow || !nullOfRow(value, cat)) {
			return x
		}
		moved, ok := CloneExprReplacingColumnRefs(value, func(c *ColumnRef) Expr {
			return &ColumnRef{pos: cr.pos, Index: b.offset + c.Index, Name: b.relation().Columns[c.Index].Name, Type: c.Type, SourceTableIdx: b.sourceIdx}
		})
		if !ok {
			return x
		}
		return moved
	}})
	if failed != nil {
		return nil, failed
	}
	if !ok {
		return e, nil
	}
	return out, nil
}

// neverNullRow is expandVirtual's always for the conditions above the FROM clause.
func neverNullRow(b *rangeBinding) bool { return b.neverNull }

// expandVirtualBody is expandVirtual for the WHERE clause of a pulled up subquery.
func expandVirtualBody(e Expr, body *parser.SelectStmt, bindings []rangeBinding, cat catalog.Catalog) (Expr, error) {
	if !hasVirtual(bindings, cat) {
		return e, nil
	}
	own := append([]rangeBinding(nil), bindings...)
	markNeverNull(own, body.FromExprs)
	return expandVirtual(e, own, neverNullRow, cat)
}

// expandVirtualOn is expandVirtual for the ON clause of a join of item's first k
// joined relations with right: only the joins below can have made NULLs.
func expandVirtualOn(e Expr, bindings []rangeBinding, item parser.FromExpr, k int, right parser.RangeVar, cat catalog.Catalog) (Expr, error) {
	if !hasVirtual(bindings, cat) {
		return e, nil
	}
	below := append([]rangeBinding(nil), bindings...)
	markNeverNull(below, []parser.FromExpr{{Base: item.Base, Joins: append(item.Joins[:k:k], parser.JoinExpr{Right: right, Type: parser.JoinInner})}})
	return expandVirtual(e, below, neverNullRow, cat)
}

func hasVirtual(bindings []rangeBinding, cat catalog.Catalog) bool {
	for i := range bindings {
		if storedTable(&bindings[i], cat) != nil {
			return true
		}
	}
	return false
}

// storedTable is the table of a binding if it is a local one with virtual columns,
// with its own column names.
func storedTable(b *rangeBinding, cat catalog.Catalog) *catalog.Table {
	tbl := b.relation()
	if tbl == nil || tbl.OID == 0 || tbl.Virtual || tbl.View != nil || tbl.ForeignServerName != "" ||
		!slices.ContainsFunc(tbl.Columns, func(c catalog.Column) bool { return isVirtual(&c) }) {
		return nil
	}
	if im := inMemoryCat(cat); im != nil && b.base == nil {
		// The tables of a join in parentheses have the names of the query.
		if own, ok := im.LookupTableByOID(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid)); ok && len(own.Columns) == len(tbl.Columns) {
			return own
		}
	}
	return tbl
}

// virtualBinding is the relation of cr if cr is a virtual column of its table.
func virtualBinding(bindings []rangeBinding, cr *ColumnRef, cat catalog.Catalog) (*rangeBinding, *catalog.Table) {
	for i := range bindings {
		b := &bindings[i]
		if cr.SourceTableIdx != b.sourceIdx {
			continue
		}
		tbl := storedTable(b, cat)
		if tbl == nil {
			continue
		}
		if at := cr.Index - b.offset; at >= 0 && at < len(tbl.Columns) && isVirtual(&tbl.Columns[at]) && (tbl.Columns[at].Name == cr.Name || b.table.Columns[at].Name == cr.Name) {
			return b, tbl
		}
	}
	return nil, nil
}

// nullOfRow reports that e is NULL if its row is: it reads a column and is strict
// for it.
func nullOfRow(e Expr, cat catalog.Catalog) bool {
	p := newProver(cat, nil)
	if p == nil {
		return false
	}
	null := false
	walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
		if cr, ok := x.(*ColumnRef); ok && !null {
			null = p.strictFor(e, cr, false)
		}
		return true
	}})
	return null
}

// addVirtualSources adds to the needed names the columns that the expressions of
// needed virtual columns read: expandVirtual puts them in the conditions. A name
// counts for every relation, so more than necessary may be kept.
func addVirtualSources(ctx *resolveContext, cat catalog.Catalog) {
	set := ctx.neededCols
	tables := map[*catalog.Table]bool{}
	named := func(schema, name string) {
		if t, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: name}); ok {
			tables[t] = true
		}
	}
	for i := range ctx.bindings {
		if t := storedTable(&ctx.bindings[i], cat); t != nil {
			tables[t] = true
		}
	}
	for k := range set {
		if rest, ok := strings.CutPrefix(k, neededViewPrefix); ok {
			schema, name, _ := strings.Cut(rest, "\x00")
			named(schema, name)
		}
	}
	var bodies func([]*pulledDerivedRel)
	bodies = func(pulled []*pulledDerivedRel) {
		for _, r := range pulled {
			if r.body != nil {
				for _, rv := range groupedFromItems(r.body.From) {
					if rv.Subquery == nil && rv.TableFunc == nil && rv.Name != "" {
						named(rv.Schema, rv.Name)
					}
				}
			}
			bodies(r.inner)
		}
	}
	bodies(ctx.pulledDerived)
	var read []string
	for t := range tables {
		for i := range t.Columns {
			if !isVirtual(&t.Columns[i]) || !set[t.Columns[i].Name] {
				continue
			}
			e, err := VirtualColumnExpr(cat, t, i)
			if err != nil {
				continue // expandVirtual fails with it
			}
			walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
				if cr, ok := x.(*ColumnRef); ok {
					read = append(read, cr.Name)
				}
				return true
			}})
		}
	}
	for _, name := range read {
		set[name] = true
		set[neededUnqualKey(name)] = true
	}
}
