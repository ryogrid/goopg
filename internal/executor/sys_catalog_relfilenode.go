package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// setCatalogRelfilenode records fileNode as the relfilenode of the system
// relation relOID in the connection's catalog heap database — the catalog
// half of RelationSetNewRelfilenumber for a non-mapped catalog relation
// (relcache.c): the relation's own pg_class row gets the new relfilenode
// (a heap UPDATE, with entries in both pg_class indexes), and the in-memory
// map every catalog-index writer resolves its file through
// (catalogRelFileOID) moves with it. A ROLLBACK restores the map through the
// session's undo; the heap row version is transactional already.
//
// Mapped catalogs (pg_class.relfilenode 0: pg_class, pg_attribute, pg_proc,
// pg_type and the shared catalogs) go through pg_filenode.map instead and are
// refused here. M0095-0004n2e1.
func setCatalogRelfilenode(ctx *Context, relOID, fileNode uint32) error {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return fmt.Errorf("catalog relfilenode: no in-memory catalog")
	}
	heapDB := tableCatalogHeapDBOid(ctx)
	classRel := storage.RelFileNode{DBOid: heapDB, RelOid: catalog.RelationRelationId, Fork: storage.MainFork}
	tid, ht, found := catalogRowByOID(ctx, classRel, relOID)
	if !found {
		return fmt.Errorf("catalog relfilenode: no pg_class row for relation %d", relOID)
	}
	cols := pgClassColumnsPG18()
	natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
	row := make(Row, len(cols))
	if err := DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, natts, nil); err != nil {
		return fmt.Errorf("catalog relfilenode: decode pg_class row %d: %w", relOID, err)
	}
	const relfilenodeCol = 7
	if row[relfilenodeCol].Int == 0 {
		return fmt.Errorf("catalog relfilenode: relation %d is a mapped catalog", relOID)
	}
	row[relfilenodeCol] = NewIntDatum(int64(fileNode))
	newTID, err := updateHeapRowCanonicalPG(ctx, classRel, cols, tid, row)
	if err != nil {
		return fmt.Errorf("catalog relfilenode: pg_class update for %d: %w", relOID, err)
	}
	if err := insertPgClassOidIndexEntry(ctx, relOID, newTID); err != nil {
		return err
	}
	if err := insertPgClassRelnameNspIndexEntry(ctx, row[1].StringValue(), uint32(row[2].Int), newTID); err != nil {
		return err
	}
	undo := im.SetCatalogRelFileNode(heapDB, relOID, fileNode)
	if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(undo)
	}
	if ctx.TxnMgr != nil {
		ctx.TxnMgr.SetRelcacheInvalPending()
	}
	if heapDB == catalog.DefaultDBOid {
		return mirrorTouchedCatalogsToPostgresDB(ctx)
	}
	return nil
}

// commentDBOid is the database a COMMENT ON (or a comment lookup) of the
// connection acts in: pg_description is per-database. M0110-0001a1.
func commentDBOid(ctx *Context) uint32 {
	return catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
}
