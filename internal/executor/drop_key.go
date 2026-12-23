package executor

import (
	"cmp"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// primaryKeyView is a view that groups by the primary key idx and reads other
// columns of its table (check_functional_grouping), nil if there is none.
func (o *ddlOp) primaryKeyView(im *catalog.InMemory, tbl *catalog.Table, idx *catalog.Index) *catalog.Table {
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	for _, v := range im.UserRelations(db) {
		if v.View == nil {
			continue
		}
		cat := optimizer.ViewCatalog(o.planCatalog(), v)
		if eachQuery(reflect.ValueOf(v.View), func(q *parser.SelectStmt) bool { return groupsByKey(q, cat, db, tbl, idx) }) {
			return v
		}
	}
	return nil
}

// eachQuery reports whether test is true for a query in v.
func eachQuery(v reflect.Value, test func(*parser.SelectStmt) bool) bool {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return false
		}
		if v.Kind() == reflect.Pointer && v.CanInterface() {
			if q, ok := v.Interface().(*parser.SelectStmt); ok && test(q) {
				return true
			}
		}
		return eachQuery(v.Elem(), test)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && eachQuery(v.Field(i), test) {
				return true
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			if eachQuery(v.Index(i), test) {
				return true
			}
		}
	}
	return false
}

func groupsByKey(q *parser.SelectStmt, cat catalog.Catalog, dbOid uint32, tbl *catalog.Table, key *catalog.Index) bool {
	if len(q.GroupBy) == 0 {
		return false
	}
	for _, rv := range fromItems(q) {
		if rv.Subquery != nil || rv.Name == "" {
			continue
		}
		if t, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name}, dbOid); !ok || t.OID != tbl.OID {
			continue
		}
		of := func(c *parser.ColumnRef) bool {
			return tableColumnIndex(tbl, c.Column) >= 0 && (c.Table == "" || strings.EqualFold(c.Table, cmp.Or(rv.Alias, rv.Name)))
		}
		grouped := map[string]bool{}
		for _, e := range q.GroupBy {
			if c, ok := e.(*parser.ColumnRef); ok && of(c) {
				grouped[strings.ToLower(c.Column)] = true
			}
		}
		if slices.ContainsFunc(key.Columns, func(c string) bool { return !grouped[strings.ToLower(c)] }) {
			continue
		}
		reads := false
		visit := func(c *parser.ColumnRef) { reads = reads || of(c) && !grouped[strings.ToLower(c.Column)] }
		for _, t := range q.Targets {
			if _, star := t.Expr.(*parser.StarExpr); star {
				return true
			}
			optimizer.ParserColumnRefs(t.Expr, visit)
		}
		optimizer.ParserColumnRefs(q.Having, visit)
		for _, s := range q.OrderBy {
			optimizer.ParserColumnRefs(s.Expr, visit)
		}
		if reads {
			return true
		}
	}
	return false
}

// fromItems are the relations, functions and sub-selects in the FROM of q.
func fromItems(q *parser.SelectStmt) []parser.RangeVar {
	items := slices.Clone(q.From)
	for _, f := range q.FromExprs {
		items = append(items, f.Base)
		for _, j := range f.Joins {
			items = append(items, j.Right)
		}
	}
	return items
}
