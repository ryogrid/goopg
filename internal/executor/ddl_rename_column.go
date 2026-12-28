package executor

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// renameColumnInTree is renameatt_internal (tablecmds.c) for a table and all
// that inherit from it. Every table is checked before the first is changed.
func (o *ddlOp) renameColumnInTree(tbl *catalog.Table, colIdx int, newName string) error {
	old := tbl.Columns[colIdx].Name
	tree, parents := o.inheritanceTree(tbl)
	im, isIM := underlyingInMemory(o.ctx.Catalog)
	for _, child := range tree[1:] {
		if err := o.ctx.acquireDDLLockTxn(o.ctx.Catalog.RelFileNode(child), lmgr.AccessExclusiveLock); err != nil {
			return err
		}
	}
	at := make([]int, len(tree))
	at[0] = colIdx
	for i := 1; i <= len(tree); i++ {
		n := i % len(tree) // the named table last
		t := tree[n]
		if n > 0 {
			at[n] = columnNumber(t, old)
			if at[n] < 0 {
				return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" does not exist", old)}
			}
		}
		if isIM && columnParents(im, t, old) > parents[t.OID] {
			return &ExecError{Code: "42P16", Message: fmt.Sprintf("cannot rename inherited column \"%s\"", old)}
		}
		if columnNumber(t, newName) >= 0 {
			return &ExecError{Code: "42701", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" already exists", newName, t.Name)}
		}
	}
	for n, t := range tree {
		if err := o.renameOneColumn(t, at[n], newName); err != nil {
			return err
		}
	}
	return nil
}

// inheritanceTree is find_all_inheritors: tbl, the tables below it, and for
// each the number of its parents inside the tree.
func (o *ddlOp) inheritanceTree(tbl *catalog.Table) ([]*catalog.Table, map[uint32]int) {
	tree, parents := []*catalog.Table{tbl}, map[uint32]int{}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return tree, parents
	}
	dbOid := catalog.NamespaceDBOid(tbl.DBOid)
	for i := 0; i < len(tree); i++ {
		children := im.InheritanceChildren(tree[i].OID, dbOid)
		for _, p := range im.PartitionChildren(tree[i].OID, dbOid) {
			known := false
			for _, c := range children {
				known = known || c.OID == p.OID
			}
			if !known {
				children = append(children[:len(children):len(children)], p)
			}
		}
		for _, c := range children {
			parents[c.OID]++
			if parents[c.OID] == 1 && c.OID != tbl.OID {
				tree = append(tree, c)
			}
		}
	}
	return tree, parents
}

// columnParents is attinhcount: how many parents of t have the column, not
// counting those in without.
func columnParents(im *catalog.InMemory, t *catalog.Table, col string, without ...map[uint32]bool) int {
	oids := t.InheritsParentOIDs
	if t.PartitionParentOID != 0 {
		oids = []uint32{t.PartitionParentOID}
	}
	n := 0
	for _, oid := range oids {
		if len(without) > 0 && without[0][oid] {
			continue
		}
		if p, ok := im.LookupTableByOID(oid, catalog.NamespaceDBOid(t.DBOid)); ok && columnNumber(p, col) >= 0 {
			n++
		}
	}
	return n
}

func columnNumber(t *catalog.Table, name string) int {
	for i, c := range t.Columns {
		if !c.Dropped && c.Name == name {
			return i
		}
	}
	return -1
}

func (o *ddlOp) renameOneColumn(tbl *catalog.Table, at int, newName string) error {
	old := tbl.Columns[at].Name
	im, isIM := underlyingInMemory(o.ctx.Catalog)
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		cols, key, exprs := tbl.Columns, tbl.PartitionKey, tbl.PartitionKeyExprs
		sess.RecordSavepointUndo(func() {
			tbl.Columns, tbl.PartitionKey, tbl.PartitionKeyExprs = cols, key, exprs
		})
	}

	// Statements in progress read the old slices, so each change makes a copy.
	before := tbl.Columns
	tbl.Columns = append([]catalog.Column(nil), tbl.Columns...)
	tbl.Columns[at].Name = newName
	renamePartitionKeyColumn(tbl, old, newName)
	renameSequenceOwnerColumn(o.ctx, tbl, old, newName)
	renameInConstraints(o.ctx, tbl, old, newName)
	renameInTriggers(o.ctx, tbl, old, newName)
	exprIndexes := renameInIndexes(o.ctx, tbl, old, newName)
	statistics := renameInStatistics(o.ctx, tbl, old, newName)
	if err := renameInPublications(o.ctx, tbl, old, newName); err != nil {
		return err
	}
	if isIM {
		// Stored views refer to the columns of a table by name. RENAME COLUMN of
		// a view changes only its own output column, not the query below it.
		if tbl.View == nil {
			im.RenameColumnInViews(tbl.Name, old, newName)
		}
		if err := followColumnInViews(o.ctx, im, tbl.OID, columnChange{kind: 'r', columns: before}); err != nil {
			return err
		}
	}
	if !catalogHeapSyncAvailable(o.ctx) {
		return nil
	}
	if err := o.ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	for _, db := range tableCatalogDBOids(o.ctx) {
		deleteCatalogRowsForOID(o.ctx, db, tbl.OID, o.ctx.Tx.XID)
	}
	if err := syncTableToCatalogHeap(o.ctx, tbl); err != nil {
		return fmt.Errorf("DDL catalog sync: %w", err)
	}
	for _, idx := range exprIndexes {
		if err := rewriteIndexCatalogRows(o.ctx, idx); err != nil {
			return err
		}
	}
	for _, st := range statistics {
		stampStatisticExtRows(o.ctx, st.OID, o.ctx.Tx.XID)
		if err := syncStatisticExtRow(o.ctx, st); err != nil {
			return err
		}
	}
	return nil
}

// renameInConstraints follows the new name into the expressions of tbl's CHECKs
// and generated columns, its NOT NULL constraints and the foreign keys from and
// to it. goopg keeps them as text and by name, PostgreSQL by column number.
func renameInConstraints(ctx *Context, tbl *catalog.Table, old, newName string) {
	checks, named, notNull := tbl.CheckConstraints, tbl.NamedChecks, tbl.NotNullConstraints
	recordCatalogUndo(ctx, func() {
		tbl.CheckConstraints, tbl.NamedChecks, tbl.NotNullConstraints = checks, named, notNull
	})
	for i := range tbl.Columns { // a copy already
		tbl.Columns[i].GeneratedExpr = renameInText(tbl.Columns[i].GeneratedExpr, old, newName)
	}
	tbl.CheckConstraints, tbl.NamedChecks = slices.Clone(checks), slices.Clone(named)
	for i := range tbl.CheckConstraints {
		tbl.CheckConstraints[i] = renameInText(tbl.CheckConstraints[i], old, newName)
	}
	for i := range tbl.NamedChecks {
		tbl.NamedChecks[i].Expr = renameInText(tbl.NamedChecks[i].Expr, old, newName)
	}
	tbl.NotNullConstraints = slices.Clone(notNull)
	for i := range tbl.NotNullConstraints {
		if tbl.NotNullConstraints[i].ColName == old {
			tbl.NotNullConstraints[i].ColName = newName
		}
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	for _, t := range im.UserTableHandles(dbOid) {
		fks := t.ForeignKeys
		renamed := slices.Clone(fks)
		for i := range renamed {
			fk := &renamed[i]
			if t.OID == tbl.OID {
				fk.Columns = renameInList(fk.Columns, old, newName)
				fk.OnDeleteSetCols = renameInList(fk.OnDeleteSetCols, old, newName)
			}
			if fk.RefOID == tbl.OID || fk.RefOID == 0 && im.LookupTableByNameAnySchema(fk.RefTable, dbOid) == tbl {
				fk.RefColumns = renameInList(fk.RefColumns, old, newName)
			}
		}
		if len(fks) > 0 {
			recordCatalogUndo(ctx, func() { t.ForeignKeys = fks })
			t.ForeignKeys = renamed
		}
	}
}

// renameInIndexes returns the indexes whose pg_index rows hold the old name.
func renameInIndexes(ctx *Context, tbl *catalog.Table, old, newName string) (withText []*catalog.Index) {
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		was := *idx
		recordCatalogUndo(ctx, func() {
			idx.Columns, idx.IncludeColumns = was.Columns, was.IncludeColumns
			idx.ColExprs, idx.ColExprStrings = was.ColExprs, was.ColExprStrings
			idx.Predicate, idx.PredicateString = was.Predicate, was.PredicateString
		})
		idx.Columns = renameInList(idx.Columns, old, newName)
		idx.IncludeColumns = renameInList(idx.IncludeColumns, old, newName)
		text := false
		if idx.Predicate != nil && exprUsesColumn(idx.Predicate, old) {
			idx.Predicate = renameColumnRefs(reflect.ValueOf(&idx.Predicate).Elem(), old, newName).Interface().(parser.Expr)
			idx.PredicateString = defaultExprToSQL(idx.Predicate)
			text = true
		}
		idx.ColExprs, idx.ColExprStrings = slices.Clone(idx.ColExprs), slices.Clone(idx.ColExprStrings)
		for i, e := range idx.ColExprs {
			if e == nil || !exprUsesColumn(*e, old) {
				continue
			}
			renamed := renameColumnRefs(reflect.ValueOf(e).Elem(), old, newName).Interface().(parser.Expr)
			idx.ColExprs[i] = &renamed
			if i < len(idx.ColExprStrings) {
				idx.ColExprStrings[i] = defaultExprToSQL(renamed)
			}
			text = true
		}
		if text {
			withText = append(withText, idx)
		}
	}
	return withText
}

// renameInStatistics returns the statistics objects whose rows hold the old name.
func renameInStatistics(ctx *Context, tbl *catalog.Table, old, newName string) (withText []*catalog.StatisticsObject) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	for _, st := range im.StatisticsObjectsForTable(tbl.OID, ctxSeqDBOid(ctx)) {
		cols, exprs := st.Columns, st.Exprs
		recordCatalogUndo(ctx, func() { st.Columns, st.Exprs = cols, exprs })
		st.Columns = renameInList(cols, old, newName)
		st.Exprs = slices.Clone(exprs)
		text := false
		for i, e := range exprs {
			st.Exprs[i] = renameInText(e, old, newName)
			text = text || st.Exprs[i] != e
		}
		if text {
			withText = append(withText, st)
		}
	}
	return withText
}

// renameInText leaves a text without the column, or one it cannot read, as it is.
func renameInText(text, old, newName string) string {
	if text == "" {
		return text
	}
	e, err := parser.ParseExpr(text)
	if err != nil || !exprUsesColumn(e, old) {
		return text
	}
	renamed := renameColumnRefs(reflect.ValueOf(&e).Elem(), old, newName).Interface().(parser.Expr)
	out := catalog.FormatExprForAttrdef(renamed)
	if strings.HasPrefix(text, "(") && !strings.HasPrefix(out, "(") {
		out = "(" + out + ")"
	}
	return out
}

func renamePartitionKeyColumn(tbl *catalog.Table, old, newName string) {
	tbl.PartitionKey = renameInList(tbl.PartitionKey, old, newName)
	if len(tbl.PartitionKeyExprs) > 0 {
		exprs := make([]parser.Expr, len(tbl.PartitionKeyExprs))
		for i, e := range tbl.PartitionKeyExprs {
			if e != nil {
				exprs[i] = renameColumnRefs(reflect.ValueOf(e), old, newName).Interface().(parser.Expr)
			}
		}
		tbl.PartitionKeyExprs = exprs
	}
}

func renameInList(names []string, old, newName string) []string {
	var out []string
	for i, n := range names {
		if n == old {
			if out == nil {
				out = append([]string(nil), names...)
			}
			out[i] = newName
		}
	}
	if out == nil {
		return names
	}
	return out
}

// renameColumnRefs copies a parsed expression of one table with the references
// to a column renamed. It goes by reflection so that no node type is forgotten.
func renameColumnRefs(v reflect.Value, old, newName string) reflect.Value {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(renameColumnRefs(v.Elem(), old, newName))
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(renameColumnRefs(v.Elem(), old, newName))
		if ref, ok := out.Interface().(*parser.ColumnRef); ok && ref.Column == old {
			ref.Column = newName
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(renameColumnRefs(v.Index(i), old, newName))
		}
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				out.Field(i).Set(renameColumnRefs(v.Field(i), old, newName))
			}
		}
		return out
	}
	return v
}

// anyColumnRef reports whether a column reference of an expression passes test.
func anyColumnRef(v reflect.Value, test func(*parser.ColumnRef) bool) bool {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return false
		}
		if v.Kind() == reflect.Pointer {
			if ref, ok := v.Interface().(*parser.ColumnRef); ok {
				return test(ref)
			}
		}
		return anyColumnRef(v.Elem(), test)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if anyColumnRef(v.Index(i), test) {
				return true
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() && anyColumnRef(v.Field(i), test) {
				return true
			}
		}
	}
	return false
}
