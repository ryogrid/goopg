package executor

import (
	"fmt"
	"reflect"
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
		if o.columnParents(t, old) > parents[t.OID] {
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

// columnParents is attinhcount: how many parents of t have the column.
func (o *ddlOp) columnParents(t *catalog.Table, col string) int {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return 0
	}
	oids := t.InheritsParentOIDs
	if oid, ok := im.PartitionParentOf(t.OID); ok {
		oids = []uint32{oid}
	}
	n := 0
	for _, oid := range oids {
		if o.parentStillHasColumn(im, oid, t.OID, col) {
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
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	im, isIM := underlyingInMemory(o.ctx.Catalog)
	if sess, ok := o.ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		cols, key, exprs := tbl.Columns, tbl.PartitionKey, tbl.PartitionKeyExprs
		sess.RecordSavepointUndo(func() {
			tbl.Columns, tbl.PartitionKey, tbl.PartitionKeyExprs = cols, key, exprs
		})
		if isIM {
			for _, idx := range im.IndexesOnTable(tbl, dbOid) {
				cols := idx.Columns
				sess.RecordSavepointUndo(func() { idx.Columns = cols })
			}
		}
	}

	// Statements in progress read the old slices, so each change makes a copy.
	tbl.Columns = append([]catalog.Column(nil), tbl.Columns...)
	tbl.Columns[at].Name = newName
	renamePartitionKeyColumn(tbl, old, newName)
	if isIM {
		for _, idx := range im.IndexesOnTable(tbl, dbOid) {
			idx.Columns = renameInList(idx.Columns, old, newName)
		}
		// Stored views refer to the columns of a table by name. RENAME COLUMN of
		// a view changes only its own output column, not the query below it.
		if tbl.View == nil {
			im.RenameColumnInViews(tbl.Name, old, newName)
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
	return nil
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
		if strings.EqualFold(n, old) {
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
