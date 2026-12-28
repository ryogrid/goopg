package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// UPDATE ... FROM, DELETE ... USING and MERGE ... USING plan a join without alias
// as a subquery that returns all columns of its tables, one table after the other,
// and then the system columns that the statement reads. The tables are visible in
// the statement.

// groupedJoinTables calls visit for the tables of a join, in their order.
func groupedJoinTables(f parser.FromExpr, visit func(parser.RangeVar)) {
	operand := func(rv parser.RangeVar) {
		if inner, ok := rv.GroupedJoin(); ok {
			groupedJoinTables(inner, visit)
		} else {
			visit(rv)
		}
	}
	operand(f.Base)
	for _, j := range f.Joins {
		operand(j.Right)
	}
}

// withGroupedJoinColumns gives the subquery that stands for a join its columns.
func withGroupedJoinColumns(rv parser.RangeVar, cat catalog.Catalog, scope *rtableScope) (parser.RangeVar, error) {
	rels, err := groupedJoinRelations(rv, cat)
	if err != nil {
		return rv, err
	}
	join, ok := rv.GroupedJoin()
	if !ok || len(rels) == 0 {
		return rv, nil
	}
	sub := *rv.Subquery
	sub.Targets = nil
	var system []parser.ResTarget
	i := 0
	groupedJoinTables(join, func(t parser.RangeVar) {
		r := rels[i]
		i++
		schema, name := "", r.Alias
		if name == "" {
			schema, name = t.Schema, r.Table.Name
		}
		sub.Targets = append(sub.Targets, parser.ResTarget{Expr: parser.NewStarExpr(rv.Pos(), schema, name)})
		for _, col := range groupedJoinSystemColumns(rangeBinding{table: r.Table, alias: r.Alias}, scope) {
			parts := []string{name, col}
			if schema != "" {
				parts = []string{schema, name, col}
			}
			system = append(system, parser.ResTarget{Expr: parser.NewColumnRef(rv.Pos(), parts)})
		}
	})
	sub.Targets = append(sub.Targets, system...)
	rv.Subquery = &sub
	return rv, nil
}

// groupedJoinBindings are the tables of a join that whole stands for, a subquery
// with width columns; nil if rv is something else.
func groupedJoinBindings(rv parser.RangeVar, cat catalog.Catalog, whole rangeBinding, width int, scope *rtableScope) ([]rangeBinding, error) {
	rels, err := groupedJoinRelations(rv, cat)
	if err != nil {
		return nil, err
	}
	join, ok := rv.GroupedJoin()
	if !ok || len(rels) == 0 {
		return nil, nil
	}
	tables := make([]rangeBinding, len(rels))
	at := 0
	for i, r := range rels {
		tables[i] = rangeBinding{table: r.Table, alias: r.Alias, offset: whole.offset + at, sourceIdx: whole.sourceIdx + int16(i), scalar: r.Scalar}
		at += len(r.Table.Columns)
	}
	for i := range tables {
		for _, name := range groupedJoinSystemColumns(tables[i], scope) {
			if name == "ctid" {
				tables[i].ctidColIdx = whole.offset + at - tables[i].offset
			} else {
				tables[i].tableOidColIdx = whole.offset + at - tables[i].offset
			}
			at++
		}
	}
	if at != width {
		return nil, &PlanError{Pos: rv.Pos(), Code: "XX000", Message: "unexpected number of columns of a join"}
	}
	// The plan of the join knows the types of computed columns better than the
	// analyzer.
	for i := range tables {
		t := tables[i].table
		for k := range t.Columns {
			planned := whole.table.Columns[tables[i].offset-whole.offset+k].Type
			if sameTypeAs(t.Columns[k].Type, planned) {
				continue
			}
			if tables[i].table == t {
				cp := *t
				cp.Columns = slices.Clone(t.Columns)
				tables[i].table = &cp
			}
			tables[i].table.Columns[k].Type = planned
		}
	}
	var contextOf func(f parser.FromExpr) (*resolveContext, error)
	operand := func(rv parser.RangeVar) (*resolveContext, error) {
		if inner, ok := rv.GroupedJoin(); ok {
			return contextOf(inner)
		}
		ctx := newResolveContext(slices.Clone(tables[:1]), nil, PlannerSettings{})
		ctx.cat, ctx.rtScope = cat, scope
		tables = tables[1:]
		return ctx, nil
	}
	contextOf = func(f parser.FromExpr) (*resolveContext, error) {
		left, err := operand(f.Base)
		for _, j := range f.Joins {
			if err != nil {
				return nil, err
			}
			var right *resolveContext
			if right, err = operand(j.Right); err == nil {
				if left, err = joinedContext(&j, left, right); err == nil {
					belowJoin(j, left.bindings)
				}
			}
		}
		return left, err
	}
	ctx, err := contextOf(join)
	if err != nil {
		return nil, err
	}
	return ctx.bindings, nil
}
