package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// resyncCatalogClassACL rewrites a system relation's pg_class heap row —
// the one initdb wrote — with the relation's stored ACL as its relacl, the
// other columns kept. A GRANT or REVOKE on a system catalog changes that row
// in PostgreSQL (ExecGrant_Relation's heap_modify_tuple), so pg_dump sees the
// change and it survives a restart (reloadACLColumn). M0110-0001s.
func resyncCatalogClassACL(ctx *Context, im *catalog.InMemory, relOID uint32) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	heapDBOid := tableCatalogHeapDBOid(ctx)
	rel := classHeap(heapDBOid)
	if ctx.Pool == nil || !ctx.Pool.Exists(rel) {
		return nil
	}
	cols := pgClassColumnsPG18()
	var row Row
	eachCatalogTuple(ctx, rel, func(ht storage.HeapTuple) {
		if row != nil || !catalogTupleLive(ctx, ht.Header) {
			return
		}
		if r, err := catalog.DecodePGClassPhysicalRow(ht.Data); err != nil || r.OID != relOID {
			return
		}
		d := make(Row, len(cols))
		natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
		if DecodeRowIntoMctxPGTuple(d, cols, ht.Data, ht.Bitmap, natts, nil) == nil {
			row = d
		}
	})
	if row == nil {
		return nil // no initdb row to change (a relation goopg has no heap row for)
	}
	row[pgClassColumnIndex("relacl")] = storedACLDatum(im, catalog.ObjectACLKey(heapDBOid, relOID))
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	for _, dbOid := range tableCatalogDBOids(ctx) {
		stampPgClassRow(ctx, dbOid, relOID, ctx.Tx.XID)
	}
	tid, err := writeHeapRowCanonical(ctx, rel, cols, row)
	if err != nil {
		return fmt.Errorf("pg_class relacl resync for %d: %w", relOID, err)
	}
	if err := insertPgClassOidIndexEntry(ctx, relOID, tid); err != nil {
		return fmt.Errorf("pg_class_oid_index resync for %d: %w", relOID, err)
	}
	if err := insertPgClassRelnameNspIndexEntry(ctx, row[1].StringValue(), uint32(row[2].Int), tid); err != nil {
		return fmt.Errorf("pg_class_relname_nsp_index resync for %d: %w", relOID, err)
	}
	if ctx.TxnMgr != nil {
		ctx.TxnMgr.SetRelcacheInvalPending()
	}
	if heapDBOid == catalog.DefaultDBOid {
		if err := mirrorTouchedCatalogsToPostgresDB(ctx); err != nil {
			return fmt.Errorf("mirror catalogs to postgres db: %w", err)
		}
	}
	return nil
}
