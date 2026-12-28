package analyzer

import (
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// AnalyzeNames tells the ColumnParams of cat which references in stmt are columns. Analyze
// leaves to the planner what MERGE and the changes in WITH read, and RETURNING of INSERT and
// UPDATE. So are the errors: one does not keep the rest from being looked at.
func AnalyzeNames(stmt parser.Stmt, cat catalog.Catalog) {
	_ = Analyze(stmt, cat)
	nameChange(stmt, &scope{cat: cat}, true)
}

// nameChange looks at the expressions of an INSERT, UPDATE, DELETE or MERGE in the scope
// outer, and returns the columns of its RETURNING list.
func nameChange(stmt parser.Stmt, outer *scope, stmtRoot bool) []catalog.Column {
	var target parser.RangeVar
	var with *parser.WithClause
	var from []parser.RangeVar
	var returning []parser.ResTarget
	var options []parser.ReturningOption
	switch s := stmt.(type) {
	case *parser.InsertStmt:
		target, with, returning, options = s.Target, s.With, s.Returning, s.ReturningOptions
	case *parser.UpdateStmt:
		target, with, from, returning, options = s.Target, s.With, s.From, s.Returning, s.ReturningOptions
	case *parser.DeleteStmt:
		target, with, from, returning, options = s.Target, s.With, s.Using, s.Returning, s.ReturningOptions
	case *parser.MergeStmt:
		target, with, from, returning, options = s.Target, s.With, []parser.RangeVar{s.Source}, s.Returning, s.ReturningOptions
	default:
		return nil
	}
	ctes := &scope{cat: outer.cat, parent: outer}
	_ = analyzeWith(with, ctes, stmtRoot)
	tbl, err := lookupTable(outer.cat, target)
	if err != nil {
		return nil
	}
	rel := scopeRel{table: tbl, alias: target.Alias}
	both := &scope{cat: outer.cat, parent: ctes, rels: []scopeRel{rel}}
	_ = both.addFromList(from)

	switch s := stmt.(type) {
	case *parser.InsertStmt:
		if s.Select != nil {
			_ = analyzeSelectWithParent(s.Select, outer.cat, ctes)
		}
		for _, row := range s.Rows {
			nameExprs(row, ctes)
		}
		for _, p := range s.ColumnPaths {
			namePath(p, ctes)
		}
		nameConflict(s.OnConflict, rel, ctes)
	case *parser.UpdateStmt:
		nameExprs([]parser.Expr{s.Where}, both)
		nameAssigns(s.Set, both)
	case *parser.DeleteStmt:
		nameExprs([]parser.Expr{s.Where}, both)
	case *parser.MergeStmt:
		source := &scope{cat: outer.cat, parent: ctes, rels: both.rels[1:]}
		only := &scope{cat: outer.cat, parent: ctes, rels: both.rels[:1]}
		nameExprs([]parser.Expr{s.On}, both)
		for _, c := range s.Clauses {
			sees := both
			switch { // setNamespaceForMergeWhen
			case c.BySource:
				sees = only
			case !c.Matched:
				sees = source
			}
			nameExprs([]parser.Expr{c.Condition}, sees)
			nameAssigns(c.UpdateAssigns, sees)
			nameExprs(c.InsertValues, sees)
			for _, p := range c.InsertColumnPaths {
				namePath(p, sees)
			}
		}
	}

	names, err := ReturningNames(options, func(name string) bool {
		return slices.ContainsFunc(both.rels, func(r scopeRel) bool { return r.alias == name || r.alias == "" && r.table.Name == name })
	})
	if err != nil {
		return nil
	}
	for _, name := range names {
		if name != "" {
			both.rels = append(both.rels, scopeRel{table: tbl, alias: name, qualifiedOnly: true, rowVersion: true})
		}
	}
	var out []catalog.Column
	for _, t := range returning {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			out = append(out, expandInnerStarColumns(star, both)...)
			continue
		}
		nameExprs([]parser.Expr{t.Expr}, both)
		typ, _ := analyzeExpr(t.Expr, both)
		out = append(out, catalog.Column{Name: parser.OutputName(t), Type: typ})
	}
	return out
}

func nameConflict(oc *parser.OnConflictClause, rel scopeRel, ctes *scope) {
	if oc == nil {
		return
	}
	target := &scope{cat: ctes.cat, parent: ctes, rels: []scopeRel{rel}}
	if oc.Target != nil {
		nameExprs(oc.Target.Exprs, target)
		nameExprs([]parser.Expr{oc.Target.Where}, target)
	}
	target = &scope{cat: ctes.cat, parent: ctes, rels: []scopeRel{rel, {table: rel.table, alias: "excluded", noSystem: true}}}
	nameAssigns(oc.UpdateSet, target)
	nameExprs([]parser.Expr{oc.UpdateWhere}, target)
}

func nameAssigns(set []parser.UpdateAssign, ctx *scope) {
	for i := range set {
		nameExprs([]parser.Expr{set[i].Expr}, ctx)
		for _, t := range set[i].Targets() {
			namePath(t.Path, ctx)
		}
	}
}

func namePath(path []parser.Indirection, ctx *scope) {
	for _, p := range path {
		if s := p.Subscript; s != nil {
			nameExprs([]parser.Expr{s.Index, s.Upper}, ctx)
		}
	}
}

// nameSelect looks at what analyzeSelectStmt has not: DISTINCT ON and the clauses of aggregates,
// and the whole query if it has failed.
func nameSelect(s *parser.SelectStmt, ctx *scope, failed bool) {
	nameExprs(s.DistinctOn, ctx)
	in := *s
	in.With, in.From, in.FromExprs, in.SetOp, in.SetOpOperand = nil, nil, nil, nil, nil
	nameRefs(reflect.ValueOf(in), ctx, failed, 0)
}

// nameExprs looks at each reference by itself if an expression has an error.
func nameExprs(list []parser.Expr, ctx *scope) {
	for _, e := range list {
		if e == nil {
			continue
		}
		_, err := analyzeExpr(e, ctx)
		nameRefs(reflect.ValueOf(&e).Elem(), ctx, err != nil, 0)
	}
}

// nameRefs looks at the references in v one by one, or only at those in FILTER and in the
// ORDER BY of aggregates.
func nameRefs(v reflect.Value, ctx *scope, all bool, depth int) {
	if depth > parser.MaxWalkDepth {
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() || !v.CanInterface() {
			return
		}
		switch x := v.Interface().(type) {
		case *parser.ColumnRef:
			if all {
				_, _ = analyzeExpr(x, ctx)
			}
			return
		case *parser.SelectStmt:
			if all {
				_ = analyzeSelectWithParent(x, ctx.cat, ctx)
			}
			return
		case *parser.FuncCall:
			nameRefs(reflect.ValueOf(x.Args), ctx, all, depth+1)
			nameRefs(reflect.ValueOf(&x.Filter).Elem(), ctx, true, depth+1)
			nameRefs(reflect.ValueOf(x.OrderBy), ctx, true, depth+1)
			nameRefs(reflect.ValueOf(x.WithinGroup), ctx, true, depth+1)
			nameRefs(reflect.ValueOf(x.Over), ctx, all, depth+1)
			return
		}
		nameRefs(v.Elem(), ctx, all, depth+1)
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Field(i); f.CanInterface() {
				nameRefs(f, ctx, all, depth+1)
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			nameRefs(v.Index(i), ctx, all, depth+1)
		}
	}
}
