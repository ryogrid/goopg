package initdb

import (
	"cmp"
	"fmt"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
)

// aclCatalog is a per-database catalog with an ACL column.
type aclCatalog struct {
	name       string
	relOID     uint32
	cols       []catalog.Column
	owner, acl string // column names
	kind       catalog.ACLObjectKind
}

func aclCatalogs() []aclCatalog {
	return []aclCatalog{
		{"pg_class", catalog.RelationRelationId, executor.PGClassColumnsPG18(), "relowner", "relacl", catalog.ACLKindTable},
		{"pg_namespace", 2615, executor.PGNamespaceColumnsPG18(), "nspowner", "nspacl", catalog.ACLKindSchema},
		{"pg_proc", 1255, executor.PGProcColumnsPG18(), "proowner", "proacl", catalog.ACLKindFunction},
		{"pg_type", catalog.TypeRelationId, executor.PGTypeColumnsPG18(), "typowner", "typacl", catalog.ACLKindType},
		{"pg_foreign_data_wrapper", 2328, executor.PGForeignDataWrapperColumnsPG18(), "fdwowner", "fdwacl", catalog.ACLKindForeignDataWrapper},
		{"pg_foreign_server", 1417, executor.PGForeignServerColumnsPG18(), "srvowner", "srvacl", catalog.ACLKindForeignServer},
	}
}

// reloadObjectACLsFromHeap restores the ACL store from the ACL columns of
// every database's catalogs (and pg_attribute.attacl). The store is keyed by
// role name and the columns hold role OIDs, so roles must be loaded. A NULL
// column is acldefault and leaves the store alone. M0146-0161.
//
// The default database comes first. Schema public has the same OID in every
// database and one entry in the store, which is read from that database.
func reloadObjectACLsFromHeap(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog) error {
	if cat == nil {
		return nil
	}
	dbs := []uint32{cat.DBOID()}
	for _, name := range cat.ListDatabases() {
		if oid := cat.DatabaseOid(name); oid != 0 && oid != catalog.DefaultDBOid && oid != catalog.PostgresDBOid && oid != cat.DBOID() {
			dbs = append(dbs, oid)
		}
	}
	for _, db := range dbs {
		if err := reloadObjectACLsForDB(mgr, cat, clog, db, false); err != nil {
			return err
		}
	}
	return reloadParameterACLs(mgr, cat, clog, false)
}

// scanACLRows reads a catalog that is nothing but ACLs. A row that cannot be
// decoded is an error, not a row to skip: it may hold a REVOKE.
func scanACLRows[T any](mgr *storage.Manager, clog *transam.CLog, rel storage.RelFileNode, name string, cols []catalog.Column, replay bool, row func(executor.Row) (T, error)) ([]T, error) {
	var bad error
	raw, err := scanCatalogHeapRows(mgr, rel, clog, name, func(ht storage.HeapTuple, tid storage.ItemPointer) (any, bool, error) {
		d := make(executor.Row, len(cols))
		err := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil)
		var r T
		if err == nil {
			r, err = row(d)
		}
		if err != nil && bad == nil {
			bad = fmt.Errorf("%s row (%d,%d): %w", name, tid.Block, tid.Offset, err)
		}
		return r, replay, err
	})
	if err = cmp.Or(err, bad); err != nil {
		return nil, err
	}
	rows := make([]T, len(raw))
	for i, r := range raw {
		rows[i] = r.(T)
	}
	return rows, nil
}

func reloadDefaultACLs(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, dbOid uint32, replay bool) error {
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: 826, Fork: storage.MainFork}
	rows, err := scanACLRows(mgr, clog, rel, "pg_default_acl", executor.PGDefaultACLColumnsPG18(), replay, func(d executor.Row) (catalog.DefaultACL, error) {
		items, err := executor.DecodeACLItems(d[4].BytesValue())
		if err == nil && len(d[3].StringValue()) != 1 {
			err = fmt.Errorf("defaclobjtype %q", d[3].StringValue())
		}
		if err != nil {
			return catalog.DefaultACL{}, err
		}
		return catalog.DefaultACL{OID: uint32(d[0].Int), RoleOID: uint32(d[1].Int), SchemaOID: uint32(d[2].Int), ObjType: d[3].StringValue()[0], Items: items}, nil
	})
	if err == nil {
		cat.ReplaceDefaultACLs(dbOid, rows)
	}
	return err
}

func reloadParameterACLs(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, replay bool) error {
	rows, err := scanACLRows(mgr, clog, catalog.SharedCatalogRelFileNode(6243), "pg_parameter_acl", executor.PGParameterACLColumnsPG18(), replay, func(d executor.Row) (catalog.ParameterACL, error) {
		items, err := executor.DecodeACLItems(d[2].BytesValue())
		return catalog.ParameterACL{OID: uint32(d[0].Int), Name: d[1].StringValue(), Items: items}, err
	})
	if err == nil {
		cat.ReplaceParameterACLs(rows)
	}
	return err
}

// reloadObjectACLsForDB reloads one database's ACLs. With replay set it is a
// running standby's catalog refresh, which must also see a REVOKE: only
// committed rows count, and a NULL column clears what the store holds.
func reloadObjectACLsForDB(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, dbOid uint32, replay bool) error {
	for _, c := range aclCatalogs() {
		if err := reloadACLColumn(mgr, cat, clog, dbOid, c, replay); err != nil {
			return err
		}
	}
	if err := reloadColumnACLs(mgr, cat, clog, dbOid, replay); err != nil {
		return err
	}
	return reloadDefaultACLs(mgr, cat, clog, dbOid, replay)
}

func columnIndex(cols []catalog.Column, name string) int {
	for i, c := range cols {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// pgPublicNamespaceOID is PG_PUBLIC_NAMESPACE. It and the functions of
// catalog.BuiltinProcHasInitACL are the built-in objects whose ACL a user's GRANT
// is written for.
const pgPublicNamespaceOID = 2200

func reloadACLColumn(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, dbOid uint32, c aclCatalog, replay bool) error {
	defaultDB := dbOid == cat.DBOID()
	ownerCol, aclCol, kindCol := columnIndex(c.cols, c.owner), columnIndex(c.cols, c.acl), columnIndex(c.cols, "relkind")
	type aclRow struct {
		oid, owner uint32
		kind       catalog.ACLObjectKind
		null       bool
		entries    []catalog.ACLEntry
	}
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: c.relOID, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, c.name+" "+c.acl,
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			d := make(executor.Row, len(c.cols))
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			if err := executor.DecodeRowIntoMctxPGTuple(d, c.cols, ht.Data, ht.Bitmap, natts, nil); err != nil {
				return nil, false, errSkipBuiltinRow // a legacy-layout row has no ACL
			}
			r := aclRow{oid: uint32(d[0].Int), owner: uint32(d[ownerCol].Int), kind: c.kind}
			user := r.oid >= catalog.FirstUserOID || c.kind == catalog.ACLKindSchema && r.oid == pgPublicNamespaceOID && defaultDB
			if c.kind == catalog.ACLKindFunction && catalog.BuiltinProcHasInitACL(r.oid) {
				user = defaultDB
			}
			if r.null = executor.ACLColumnIsNull(d[aclCol]); !user || r.null && !replay {
				return nil, false, errSkipBuiltinRow
			}
			if kindCol >= 0 && d[kindCol].StringValue() == "S" {
				r.kind = catalog.ACLKindSequence
			}
			var err error
			if !executor.ACLColumnIsNull(d[aclCol]) {
				r.entries, err = decodeACLEntries(d[aclCol], cat)
			}
			return r, replay, err
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		r := raw.(aclRow)
		if replay && kindCol >= 0 {
			cat.SetTableOwnerDuringReplay(r.oid, cat.RoleNameForOID(r.owner))
		}
		if r.null {
			cat.DropTableACL(r.oid)
			continue
		}
		cat.RestoreObjectACL(r.oid, r.kind, cat.RoleNameForOID(r.owner), r.entries)
	}
	return nil
}

func reloadColumnACLs(mgr *storage.Manager, cat *catalog.InMemory, clog *transam.CLog, dbOid uint32, replay bool) error {
	cols := executor.PGAttributeColumnsPG18()
	relCol, numCol, aclCol := columnIndex(cols, "attrelid"), columnIndex(cols, "attnum"), columnIndex(cols, "attacl")
	type aclRow struct {
		relOID  uint32
		attNum  int16
		entries []catalog.ACLEntry
	}
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: catalog.AttributeRelationId, Fork: storage.MainFork}
	rows, err := scanCatalogHeapRows(mgr, rel, clog, "pg_attribute attacl",
		func(ht storage.HeapTuple, _ storage.ItemPointer) (any, bool, error) {
			d := make(executor.Row, len(cols))
			natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
			if err := executor.DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil); err != nil {
				return nil, false, errSkipBuiltinRow
			}
			r := aclRow{relOID: uint32(d[relCol].Int), attNum: int16(d[numCol].Int)}
			if r.relOID < catalog.FirstUserOID || executor.ACLColumnIsNull(d[aclCol]) && !replay {
				return nil, false, errSkipBuiltinRow
			}
			var err error
			if !executor.ACLColumnIsNull(d[aclCol]) {
				r.entries, err = decodeACLEntries(d[aclCol], cat)
			}
			return r, replay, err
		})
	if err != nil {
		return err
	}
	for _, raw := range rows {
		r := raw.(aclRow)
		cat.RestoreColumnACL(r.relOID, r.attNum, r.entries)
	}
	return nil
}

func decodeACLEntries(d executor.Datum, cat *catalog.InMemory) ([]catalog.ACLEntry, error) {
	items, err := executor.DecodeACLItemArray(d.BytesValue(), cat.RoleNameForOID)
	if err != nil {
		return nil, fmt.Errorf("ACL: %w", err)
	}
	out := make([]catalog.ACLEntry, len(items))
	for i, it := range items {
		out[i] = catalog.ACLEntry{Grantee: it.Grantee, Grantor: it.Grantor, Privileges: it.Privileges}
	}
	return out, nil
}
