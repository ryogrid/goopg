package optimizer

import (
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// resolveReturning resolves the RETURNING list of an INSERT, UPDATE or DELETE
// whose target is the first relation of ctx. It is transformReturningClause:
// `old` and `new` name the row before and after the change, unless a relation
// of the statement has that name, or the names that the options give them. The
// third result is Insert.OldNewAt.
func resolveReturning(targets []parser.ResTarget, options []parser.ReturningOption, ctx *resolveContext) ([]Expr, Schema, int, error) {
	return resolveReturningOf(targets, options, ctx, ctx.bindings[0])
}

// resolveReturningOf is resolveReturning for any place of the target in ctx.
func resolveReturningOf(targets []parser.ResTarget, options []parser.ReturningOption, ctx *resolveContext, target rangeBinding) ([]Expr, Schema, int, error) {
	names, err := returningNames(options, ctx.bindings)
	if err != nil {
		return nil, nil, 0, err
	}
	var refs foreignRefs
	for _, t := range targets {
		refs.collect(reflect.ValueOf(t.Expr), false)
	}
	bindings, schema := ctx.bindings, ctx.schema
	ctx.schema = schema[:len(schema):len(schema)]
	defer func() { ctx.bindings, ctx.schema = bindings, schema }()

	at := len(schema)
	next := int16(0)
	ctx.bindings = slices.Clone(bindings)
	for i, b := range bindings {
		next = max(next, b.sourceIdx)
		if b.table == target.table && b.offset == target.offset {
			ctx.bindings[i].neverNull = true // a changed row exists, whatever is NULL in it
		}
	}
	wanted := false
	for i, name := range names {
		if name == "" || !refs.names(name) {
			continue
		}
		wanted = true
		b := target
		n := len(b.table.Columns)
		ctx.bindings = append(ctx.bindings, rangeBinding{table: b.table, base: b.base, star: b.star, viewCols: b.viewCols, view: b.view, alias: name, offset: at + i*(n+1),
			sourceIdx: next + int16(i) + 1, qualifiedOnly: true, mergeRowKind: i + 1, ctidColIdx: n})
	}
	if wanted {
		for i := int16(1); i <= 2; i++ {
			ctx.schema = append(ctx.schema, tableSchemaWithSource(target.table, next+i)...)
			ctx.schema = append(ctx.schema, SchemaColumn{Name: "ctid", Type: catalog.Type{Name: "tid"}, SourceTableIdx: next + i})
		}
	}
	exprs, out, err := resolveTargets(targets, ctx)
	readsTableOid := false
	walkReturning(exprs, func(x Expr, depth int) {
		if t, ok := x.(*TableOidExpr); ok && t.TableOID == target.table.OID && t.Level == depth && t.SourceTableIdx <= 1 {
			t.Returned = true
			readsTableOid = readsTableOid || t.OldNew > 0
		}
	})
	if err != nil || !wanted {
		return exprs, out, 0, err
	}
	// A column can have the name too.
	oldRead, newRead := oldNewColumns(exprs, len(target.table.Columns), at)
	read := readsTableOid || slices.Contains(oldRead, true) || slices.Contains(newRead, true)
	if !read {
		at = 0
	}
	return exprs, out, at, nil
}

func returningNames(options []parser.ReturningOption, bindings []rangeBinding) ([2]string, error) {
	names, err := analyzer.ReturningNames(options, func(name string) bool {
		return slices.ContainsFunc(bindings, func(b rangeBinding) bool {
			return !b.notReferenceable && (b.alias == name || b.alias == "" && b.table.Name == name)
		})
	})
	return names, toPlanError(err)
}

// names reports whether a reference is qualified with name, or is name itself.
func (r *foreignRefs) names(name string) bool {
	if r.whole[name] || len(r.cols[name]) > 0 {
		return true
	}
	for _, quals := range r.cols {
		if quals[name] {
			return true
		}
	}
	return false
}

// walkReturning visits the expressions of a RETURNING list and those of its sublinks,
// which are depth queries below it.
func walkReturning(exprs []Expr, visit func(x Expr, depth int)) {
	inside := func(e Expr, depth int) {
		WalkExprHostScope(e, func(x Expr) { visit(x, depth) })
	}
	for _, e := range exprs {
		WalkExprHostScope(e, func(x Expr) {
			visit(x, 0)
			deepVisitSublinkChildren(x, 0, inside)
		})
	}
}

// oldNewColumns marks the columns, n and then ctid, that exprs read of the old
// and of the new row.
func oldNewColumns(exprs []Expr, n, at int) (oldRead, newRead []bool) {
	read := make([]bool, at+2*(n+1))
	AddColumns(exprs, read)
	oldRead, newRead = read[at:at+n+1], read[at+n+1:]
	walkReturning(exprs, func(x Expr, _ int) {
		// Needs to know whether there is a row.
		if r, ok := x.(*ReturningExpr); ok {
			if r.IsOld {
				oldRead[0] = true
			} else {
				newRead[0] = true
			}
		}
		if w, ok := x.(*MergeWholeRowRef); ok {
			row := newRead
			if w.IsOld {
				row = oldRead
			}
			for i := range row[:n] {
				row[i] = true
			}
			AddColumns(w.Computed, read)
		}
	})
	return oldRead, newRead
}

// ReturnedColumns marks the columns, n and then ctid, that RETURNING exprs read
// of the row that the server returns. The columns of old and new count for every
// command, as in pull_varattnos (deparseReturningList). at is Insert.OldNewAt,
// and width how many columns of exprs' coordinates are those: n if other
// relations' columns follow and no ctid.
func ReturnedColumns(exprs []Expr, n, width, at int) []bool {
	out := make([]bool, n+1)
	AddColumns(exprs, out[:width])
	if at == 0 {
		return out
	}
	oldRead, newRead := oldNewColumns(exprs, n, at)
	for i := range out {
		out[i] = out[i] || oldRead[i] || newRead[i]
	}
	return out
}
