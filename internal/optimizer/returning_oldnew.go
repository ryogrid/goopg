package optimizer

import (
	"reflect"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// resolveReturning resolves the RETURNING list of an INSERT, UPDATE or DELETE
// whose target is the first relation of ctx. It is transformReturningClause:
// `old` and `new` name the row before and after the change, unless a relation
// of the statement has that name. The third result is Insert.OldNewAt.
func resolveReturning(targets []parser.ResTarget, ctx *resolveContext) ([]Expr, Schema, int, error) {
	return resolveReturningOf(targets, ctx, ctx.bindings[0])
}

// resolveReturningOf is resolveReturning for any place of the target in ctx.
func resolveReturningOf(targets []parser.ResTarget, ctx *resolveContext, target rangeBinding) ([]Expr, Schema, int, error) {
	var refs foreignRefs
	for _, t := range targets {
		refs.collect(reflect.ValueOf(t.Expr), false)
	}
	bindings, schema := ctx.bindings, ctx.schema
	ctx.bindings = bindings[:len(bindings):len(bindings)]
	ctx.schema = schema[:len(schema):len(schema)]
	defer func() { ctx.bindings, ctx.schema = bindings, schema }()

	at := len(schema)
	next := int16(0)
	for _, b := range bindings {
		next = max(next, b.sourceIdx)
	}
	wanted := false
	for i, name := range []string{"old", "new"} {
		if !refs.names(name) || relationNamed(bindings, name) {
			continue
		}
		wanted = true
		b := target
		n := len(b.table.Columns)
		ctx.bindings = append(ctx.bindings, rangeBinding{table: b.table, star: b.star, view: b.view, alias: name, offset: at + i*(n+1),
			sourceIdx: next + int16(i) + 1, qualifiedOnly: true, mergeRowKind: i + 1, ctidColIdx: n})
	}
	if wanted {
		for i := int16(1); i <= 2; i++ {
			ctx.schema = append(ctx.schema, tableSchemaWithSource(target.table, next+i)...)
			ctx.schema = append(ctx.schema, SchemaColumn{Name: "ctid", Type: catalog.Type{Name: "tid"}, SourceTableIdx: next + i})
		}
	}
	exprs, out, err := resolveTargets(targets, ctx)
	if err != nil || !wanted {
		return exprs, out, 0, err
	}
	// A column can have the name too.
	oldRead, newRead := oldNewColumns(exprs, len(target.table.Columns), at)
	for i := range oldRead {
		if oldRead[i] || newRead[i] {
			return exprs, out, at, nil
		}
	}
	return exprs, out, 0, nil
}

func relationNamed(bindings []rangeBinding, name string) bool {
	for _, b := range bindings {
		if b.alias == name || b.alias == "" && b.table.Name == name {
			return true
		}
	}
	return false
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

// oldNewColumns marks the columns, n and then ctid, that exprs read of the old
// and of the new row.
func oldNewColumns(exprs []Expr, n, at int) (oldRead, newRead []bool) {
	read := make([]bool, at+2*(n+1))
	AddColumns(exprs, read)
	oldRead, newRead = read[at:at+n+1], read[at+n+1:]
	for _, e := range exprs {
		WalkExprHostScope(e, func(x Expr) {
			if w, ok := x.(*MergeWholeRowRef); ok {
				row := newRead
				if w.IsOld {
					row = oldRead
				}
				for i := range row[:n] {
					row[i] = true
				}
			}
		})
	}
	return oldRead, newRead
}

// ReturnedColumns marks the columns, n and then ctid, that RETURNING exprs read
// of the row that the change left, or for a DELETE of the deleted one. at is
// Insert.OldNewAt, and width how many columns of exprs' coordinates are those: n
// if other relations' columns follow and no ctid.
func ReturnedColumns(exprs []Expr, n, width, at int, deleted bool) []bool {
	out := make([]bool, n+1)
	AddColumns(exprs, out[:width])
	if at == 0 {
		return out
	}
	oldRead, newRead := oldNewColumns(exprs, n, at)
	if deleted {
		newRead = oldRead
	}
	for i := range out {
		out[i] = out[i] || newRead[i]
	}
	return out
}
