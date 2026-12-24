package executor

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// foreignKeyIndex is the index of the referenced table that a foreign key
// relies on (pg_constraint.conindid), nil if there is none:
// transformFkeyGetPrimaryKey, transformFkeyCheckAttrs.
func foreignKeyIndex(ctx *Context, fk *catalog.ForeignKey, ref *catalog.Table) *catalog.Index {
	indexes := slices.Clone(ctx.Catalog.IndexesOnTable(ref, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)))
	slices.SortFunc(indexes, func(a, b *catalog.Index) int { return cmp.Compare(a.OID, b.OID) })
	for _, idx := range indexes {
		if len(fk.RefColumns) == 0 {
			if idx.Primary {
				return idx
			}
			continue
		}
		if !idx.Unique || idx.HasPredicate || len(idx.Columns) != len(fk.RefColumns) {
			continue
		}
		if !slices.ContainsFunc(fk.RefColumns, func(c string) bool {
			return !slices.ContainsFunc(idx.Columns, func(k string) bool { return strings.EqualFold(k, c) })
		}) {
			return idx
		}
	}
	return nil
}

// dropIndexObject is an index with the foreign keys that rely on it. It only
// finds them: the caller drops the index.
func (d *foreignDDL) dropIndexObject(o *ddlOp, idx *catalog.Index) *dropObject {
	return &dropObject{class: depClassClass, oid: idx.OID, desc: "index " + d.qualified(idx.Schema, idx.Name), auto: true,
		deps: func() (out []*dropObject) {
			for _, part := range d.im.IndexPartitionChildren(idx.OID, d.dbOid) {
				out = append(out, d.dropIndexObject(o, part))
			}
			for _, ref := range d.im.FindFKsReferencingTable(idx.Table) {
				if on := foreignKeyIndex(d.ctx, &ref.FK, idx.Table); on != nil && on.OID == idx.OID {
					out = append(out, d.dropForeignKeyObject(o, ref))
				}
			}
			return out
		}}
}

// dropIndexDependents is the part of DROP INDEX for the foreign keys.
func (o *ddlOp) dropIndexDependents(idx *catalog.Index, behavior parser.DropBehavior) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	return o.performDeletions([]*dropObject{d.dropIndexObject(o, idx)}, behavior)
}

// primaryKeyViews are the views that group by the primary key idx and read
// other columns of its table (check_functional_grouping).
func (d *foreignDDL) primaryKeyViews(o *ddlOp, tbl *catalog.Table, idx *catalog.Index) (out []*dropObject) {
	if !idx.Primary {
		return nil
	}
	for _, v := range d.im.UserRelations(d.dbOid) {
		if v.View == nil {
			continue
		}
		cat := optimizer.ViewCatalog(o.planCatalog(), v)
		if eachQuery(reflect.ValueOf(v.View), func(q *parser.SelectStmt) bool { return groupsByKey(q, cat, d.dbOid, tbl, idx) }) {
			out = append(out, d.dropTableObject(o, v))
		}
	}
	return out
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

// dropSequenceDependents drops the defaults and functions that use a sequence.
func (o *ddlOp) dropSequenceDependents(seq *catalog.Table, behavior parser.DropBehavior) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	name := sequenceName(seq)
	for _, tbl := range d.im.UserTableHandles(d.dbOid) {
		for _, c := range tbl.Columns {
			if c.IdentityColumn && !c.Dropped && columnSequence(d.im, tbl, c.Name, d.dbOid) == name {
				column := fmt.Sprintf("column %s of %s", pgQuoteIdent(c.Name), d.relationDesc(tbl))
				return &ExecError{Code: "2BP01",
					Message: fmt.Sprintf("cannot drop sequence %s because %s requires it", d.qualified(seq.Schema, seq.Name), column),
					Hint:    fmt.Sprintf("You can drop %s instead.", column)}
			}
		}
	}
	root := d.dropSequenceObject(o, seq)
	root.drop = nil
	return o.performDeletions([]*dropObject{root}, behavior)
}

// setColumnDefault is ATExecColumnDefault; def is nil for DROP DEFAULT.
func (o *ddlOp) setColumnDefault(tbl *catalog.Table, column string, def parser.Expr, recurse bool) error {
	at := tableColumnIndex(tbl, column)
	if at < 0 && isSystemColumn(strings.ToLower(column)) {
		return &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot alter system column \"%s\"", column)}
	}
	if at < 0 || tbl.Columns[at].Dropped {
		return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", column, tbl.Name)}
	}
	c := tbl.Columns[at]
	if c.IdentityColumn {
		e := &ExecError{Code: "42601", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" is an identity column", column, tbl.Name)}
		if def == nil {
			e.Hint = "Use ALTER TABLE ... ALTER COLUMN ... DROP IDENTITY instead."
		}
		return e
	}
	if c.GeneratedExpr != "" {
		e := &ExecError{Code: "42601", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" is a generated column", column, tbl.Name)}
		switch {
		case def != nil:
			e.Hint = "Use ALTER TABLE ... ALTER COLUMN ... SET EXPRESSION instead."
		case !c.GeneratedVirtual:
			e.Hint = "Use ALTER TABLE ... ALTER COLUMN ... DROP EXPRESSION instead."
		}
		return e
	}
	if catalog.IsSerialTypeName(c.Type.Name) {
		c.Type.Name = serialBaseType(c.Type.Name) // the word stands for its default, too
	}
	c.DefaultExpr, c.StoredExpr = def, ""
	was := tbl.Columns
	recordCatalogUndo(o.ctx, func() { tbl.Columns = was })
	tbl.Columns = slices.Clone(was)
	tbl.Columns[at] = c
	if err := rewriteTableCatalogRows(o.ctx, tbl); err != nil || !recurse {
		return err
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	dbOid := catalog.NamespaceDBOid(tbl.DBOid)
	for _, child := range append(slices.Clone(im.PartitionChildren(tbl.OID, dbOid)), im.InheritanceChildren(tbl.OID, dbOid)...) {
		if err := o.setColumnDefault(child, column, def, true); err != nil {
			return err
		}
	}
	return nil
}

// dropKeysToColumn is the part of DROP COLUMN for the foreign keys that refer to
// the column.
func (o *ddlOp) dropKeysToColumn(tbl *catalog.Table, at int, behavior parser.DropBehavior) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	column := tbl.Columns[at].Name
	root := &dropObject{class: depClassClass, oid: tbl.OID, sub: at + 1, desc: "column " + pgQuoteIdent(column) + " of " + d.relationDesc(tbl),
		deps: func() (out []*dropObject) {
			for _, ref := range d.im.FindFKsReferencingTable(tbl) {
				names := ref.FK.RefColumns
				if on := foreignKeyIndex(d.ctx, &ref.FK, tbl); len(names) == 0 && on != nil {
					names = on.Columns
				}
				if slices.ContainsFunc(names, func(c string) bool { return strings.EqualFold(c, column) }) {
					out = append(out, d.dropForeignKeyObject(o, ref))
				}
			}
			return out
		}}
	return o.performDeletions([]*dropObject{root}, behavior)
}
