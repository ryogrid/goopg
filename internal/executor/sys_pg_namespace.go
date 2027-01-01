package executor

// B1.1 (docs/design/wal-pg-identical-stream/02c §1): pg_namespace heap
// journaling. Schema DDL writes real pg_namespace heap rows + index entries
// (2684/2685) — the WAL stream carries ordinary XLOG_HEAP_* / XLOG_BTREE_*
// records like PostgreSQL — replacing the bespoke CreateSchema/DropSchema/
// AlterSchemaRename/AlterSchemaOwner RecordKinds. The schema registry stays
// the write-through cache and carries each schema's live heap TID
// (catalog.SchemaHeapTID, doc 02a §3.3/§6).

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// PGNamespaceColumnsPG18 mirrors initdb's pgNamespaceColDefs (Form_pg_namespace,
// postgres/src/include/catalog/pg_namespace.h): oid, nspname, nspowner, nspacl.
// Exported for the initdb reload descriptor.
func PGNamespaceColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "nspname", Type: catalog.Type{Name: "name"}},
		{Name: "nspowner", Type: catalog.Type{Name: "oid"}},
		{Name: "nspacl", Type: catalog.Type{Name: "aclitem[]"}},
	}
}

// buildPGNamespaceRow builds one pg_namespace row. nspacl is NULL until a
// GRANT or REVOKE, as PostgreSQL's NamespaceCreate stores it: an explicit
// empty ACL would deny the owner USAGE on a PG node (M0149-0001g slice 11).
func buildPGNamespaceRow(im *catalog.InMemory, dbOid, oid uint32, name string, owner uint32) Row {
	return Row{
		NewIntDatum(int64(oid)),   // oid
		NewStringDatum(name),      // nspname (name, 63-byte clip in EncodeRowPG)
		NewIntDatum(int64(owner)), // nspowner
		storedACLDatum(im, catalog.ObjectACLKey(dbOid, oid)), // nspacl (M0146-0161)
	}
}

// pgNamespaceRelOID is pg_namespace's relation OID
// (postgres/src/include/catalog/pg_namespace.h CATALOG line).
const pgNamespaceRelOID = 2615

// pgNamespaceRel returns the pg_namespace heap relfile for this connection's
// catalog-write database (same routing as every catalog heap write).
func pgNamespaceRel(ctx *Context) storage.RelFileNode {
	return storage.RelFileNode{
		DBOid:  tableCatalogHeapDBOid(ctx),
		RelOid: pgNamespaceRelOID,
		Fork:   storage.MainFork,
	}
}

// insertPgNamespaceIndexEntries adds the (nspname) and (oid) entries for a
// pg_namespace row at tid into indexes 2684/2685.
func insertPgNamespaceIndexEntries(ctx *Context, name string, oid uint32, tid storage.ItemPointer) error {
	if err := insertPgNamespaceNspnameIndexEntry(ctx, name, tid); err != nil {
		return fmt.Errorf("pg_namespace_nspname_index: %w", err)
	}
	if err := insertPgNamespaceOidIndexEntry(ctx, oid, tid); err != nil {
		return fmt.Errorf("pg_namespace_oid_index: %w", err)
	}
	return nil
}

// mirrorSchemaCatalogFiles propagates the just-written pg_namespace heap +
// index files to the postgres DB's copies (the base/1 → base/5 mirror that
// recovery reads from — doc 02a §2.2 review BLOCKER-3). Schema DDL does not
// pass through syncTableToCatalogHeap's funnel, so it invokes the mirror
// itself. Only relevant when the write landed in DefaultDBOid.
func mirrorSchemaCatalogFiles(ctx *Context) error {
	if tableCatalogHeapDBOid(ctx) != catalog.DefaultDBOid {
		return nil
	}
	return mirrorTouchedCatalogsToPostgresDB(ctx)
}

// SyncCompatSchemaToCatalogHeap is the server parse-recovery fallback's
// entry (dispatch.go registerCompatNoopSchema — CREATE SCHEMA forms the
// parser rejects): journals an already-registered schema's pg_namespace
// row WITHOUT a live transaction by stamping the frozen xid (2), the same
// always-visible provenance initdb bootstrap rows carry. The normal parsed
// path goes through syncSchemaToCatalogHeap under the statement's real xid.
func SyncCompatSchemaToCatalogHeap(pool *storage.Pool, im *catalog.InMemory, currentDBOid uint32, name string) error {
	ctx := NewContext()
	ctx.Pool = pool
	ctx.Catalog = im
	ctx.CurrentDatabaseOid = currentDBOid
	ctx.Tx.XID = storage.FrozenTransactionID
	oid := im.SchemaOID(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	owner := im.SchemaOwnerOID(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	return syncSchemaToCatalogHeap(ctx, im, name, oid, owner)
}

// syncSchemaToCatalogHeap journals CREATE SCHEMA: heap INSERT into
// base/<db>/2615 + both index entries, and seeds the TID cache. The registry
// mutation (RegisterSchema) has already happened — cache and heap are one
// operation inside the DDL (doc 02a §6); on heap failure the caller unwinds
// the registry.
func syncSchemaToCatalogHeap(ctx *Context, im *catalog.InMemory, name string, oid, owner uint32) error {
	tid, err := writeHeapRowCanonical(ctx, pgNamespaceRel(ctx), PGNamespaceColumnsPG18(), buildPGNamespaceRow(im, ctx.CurrentDatabaseOid, oid, name, owner))
	if err != nil {
		return fmt.Errorf("pg_namespace: %w", err)
	}
	if err := insertPgNamespaceIndexEntries(ctx, name, oid, tid); err != nil {
		return err
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	if old, ok := im.SchemaHeapTID(name, dbOid); ok {
		recordCatalogUndo(ctx, func() { im.SetSchemaHeapTID(name, old, dbOid) })
	}
	im.SetSchemaHeapTID(name, catalog.SchemaHeapTID{Block: uint32(tid.Block), Offset: tid.Offset}, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	return mirrorSchemaCatalogFiles(ctx)
}

// updateSchemaCatalogHeapRow journals ALTER SCHEMA (rename/owner): a non-HOT
// heap UPDATE of the schema's row (xl_heap_update) + fresh entries in BOTH
// indexes (non-HOT updates insert into every index, PG semantics; old
// entries stay until vacuum). oldName locates the TID; the row is rewritten
// with newName/owner and the TID cache re-keyed.
func updateSchemaCatalogHeapRow(ctx *Context, im *catalog.InMemory, oldName, newName string, oid, owner uint32) error {
	tid, ok := im.SchemaHeapTID(oldName, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if !ok && oid < catalog.FirstUserOID {
		tid, ok = schemaHeapTIDByScan(ctx, oid)
	}
	if !ok {
		// Pre-conversion data dir (no heap row known): fall back to a fresh
		// INSERT so the heap converges on the new state.
		return syncSchemaToCatalogHeap(ctx, im, newName, oid, owner)
	}
	oldTID := storage.ItemPointer{Block: storage.BlockNumber(tid.Block), Offset: tid.Offset}
	newTID, err := updateHeapRowCanonicalPG(ctx, pgNamespaceRel(ctx), PGNamespaceColumnsPG18(), oldTID, buildPGNamespaceRow(im, ctx.CurrentDatabaseOid, oid, newName, owner))
	if err != nil {
		return fmt.Errorf("pg_namespace update: %w", err)
	}
	if err := insertPgNamespaceIndexEntries(ctx, newName, oid, newTID); err != nil {
		return err
	}
	im.RenameSchemaHeapTID(oldName, newName, catalog.SchemaHeapTID{Block: uint32(newTID.Block), Offset: newTID.Offset}, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	return mirrorSchemaCatalogFiles(ctx)
}

// deleteSchemaCatalogHeapRow journals DROP SCHEMA: a heap DELETE
// (xl_heap_delete via markHeapDeleteDirty) of the schema's row; index
// entries stay until vacuum (PG semantics). Missing TID (pre-conversion
// dir) is a no-op — there is no row to delete.
func deleteSchemaCatalogHeapRow(ctx *Context, im *catalog.InMemory, name string) error {
	tid, ok := im.SchemaHeapTID(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if !ok {
		if oid := im.SchemaOID(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); oid != 0 && oid < catalog.FirstUserOID {
			tid, ok = schemaHeapTIDByScan(ctx, oid)
		}
	}
	if !ok {
		return nil
	}
	return deleteSchemaHeapRowAt(ctx, im, name, tid)
}

// deleteSchemaHeapRowAt deletes the pg_namespace row at tid and forgets
// name's cached TID.
func deleteSchemaHeapRowAt(ctx *Context, im *catalog.InMemory, name string, tid catalog.SchemaHeapTID) error {
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	rel := pgNamespaceRel(ctx)
	slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: storage.BlockNumber(tid.Block)})
	if err != nil {
		return err
	}
	slot.Lock()
	ht, err := storage.PageGetHeapTuple(slot.Page(), tid.Offset)
	if err != nil || catalogTupleDeleted(ctx, ht.Header) {
		// Stale TID — nothing live to delete; drop the cache entry.
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		im.DeleteSchemaHeapTID(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
		return nil
	}
	oldTuple, err := ht.MarshalBinary()
	if err != nil {
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		return err
	}
	xmax := effectiveWriterXID(ctx)
	if err := setTupleDeleted(ctx, slot.Page(), tid.Offset, ht.Header, xmax); err != nil {
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		return err
	}
	derr := markHeapDeleteDirtyAndClearVM(ctx, slot, rel, storage.BlockNumber(tid.Block), tid.Offset, xmax, oldTuple)
	slot.Unlock()
	ctx.Pool.Unpin(slot)
	if derr != nil {
		return derr
	}
	im.DeleteSchemaHeapTID(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	return mirrorSchemaCatalogFiles(ctx)
}
// ApplyTemplateBootstrapSchemaRows makes the new database's copies of the
// bootstrap pg_namespace rows match its template's (createdb copies the
// template's pg_namespace): a row the template dropped is deleted, a renamed
// one is updated to the new name, a re-owned one to the new owner. Runs in
// the new database's catalog transaction, before its user schemas' rows are
// written (a re-created public reuses the name). M0150-0108.
func ApplyTemplateBootstrapSchemaRows(ctx *Context, im *catalog.InMemory, changes []catalog.BootstrapSchemaChange) error {
	for _, ch := range changes {
		switch {
		case ch.Hidden && ch.NewName == "":
			tid, ok := schemaHeapTIDByScan(ctx, ch.OID)
			if !ok {
				continue
			}
			if err := deleteSchemaHeapRowAt(ctx, im, ch.Name, tid); err != nil {
				return err
			}
		case ch.Hidden:
			if err := updateSchemaCatalogHeapRow(ctx, im, ch.Name, ch.NewName, ch.OID, ch.Owner); err != nil {
				return err
			}
		default:
			if err := updateSchemaCatalogHeapRow(ctx, im, ch.Name, ch.Name, ch.OID, ch.Owner); err != nil {
				return err
			}
		}
	}
	return nil
}

// schemaHeapTIDByScan finds the live row of namespace oid in the connection's
// pg_namespace heap. The bootstrap rows (pg_catalog, pg_toast, public,
// information_schema) reach a database with its template's catalog, so no
// CREATE SCHEMA ever recorded their TIDs; without this, DROP SCHEMA public
// deleted nothing (the schema came back at restart) and ALTER SCHEMA public
// inserted a second row for OID 2200 instead of updating the first.
// M0110-0001a.
func schemaHeapTIDByScan(ctx *Context, oid uint32) (catalog.SchemaHeapTID, bool) {
	tid, _, ok := catalogRowByOID(ctx, pgNamespaceRel(ctx), oid)
	return catalog.SchemaHeapTID{Block: uint32(tid.Block), Offset: tid.Offset}, ok
}

// catalogRowByOID finds the live row whose first attribute (a catalog's oid
// column: a fixed int4 at the start of the data area) is oid in the catalog
// heap rel, returning its TID and a copy of the tuple. M0110-0001a,
// M0095-0004n2e1.
func catalogRowByOID(ctx *Context, rel storage.RelFileNode, oid uint32) (storage.ItemPointer, storage.HeapTuple, bool) {
	if ctx.Pool == nil {
		return storage.ItemPointer{}, storage.HeapTuple{}, false
	}
	nBlocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return storage.ItemPointer{}, storage.HeapTuple{}, false
	}
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			continue
		}
		slot.Lock()
		page := slot.Page()
		count, err := storage.PageLinePointerCount(page)
		var found storage.HeapTuple
		foundAt := uint16(0)
		if err == nil {
			for lineNo := uint16(1); lineNo <= uint16(count); lineNo++ {
				ht, err := storage.PageGetHeapTuple(page, lineNo)
				if err != nil || !catalogTupleLive(ctx, ht.Header) || len(ht.Data) < 4 {
					continue
				}
				if binary.LittleEndian.Uint32(ht.Data[:4]) == oid {
					found = ht
					found.Data = append([]byte(nil), ht.Data...)
					found.Bitmap = append([]byte(nil), ht.Bitmap...)
					foundAt = lineNo
					break
				}
			}
		}
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		if foundAt != 0 {
			return storage.ItemPointer{Block: blk, Offset: foundAt}, found, true
		}
	}
	return storage.ItemPointer{}, storage.HeapTuple{}, false
}
