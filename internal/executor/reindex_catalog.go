package executor

import (
	"fmt"
	"sort"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// catalogRebuildColumns names the PG 18 column list of each catalog whose
// indexes REINDEX SYSTEM rebuilds from heap rows (catalogIndexDefs gives the
// keys). Shared catalogs (pg_auth_members, pg_db_role_setting) and mapped
// ones (pg_class) are left out: their relfilenode lives in pg_filenode.map,
// which goopg has no write path for (M0095-0004n2e1 ledger). M0095-0004n2e2.
var catalogRebuildColumns = map[uint32]func() []catalog.Column{
	2606: PGConstraintColumnsPG18,     // pg_constraint
	2611: PGInheritsColumnsPG18,       // pg_inherits
	2619: pgStatisticColumnsPG18,      // pg_statistic
	3381: PGStatisticExtColumnsPG18,   // pg_statistic_ext
	6106: PGPublicationRelColumnsPG18, // pg_publication_rel
	3256: PGPolicyColumnsPG18,         // pg_policy
	2620: PGTriggerColumnsPG18,        // pg_trigger
	2601: PGAccessMethodColumnsPG18,   // pg_am
	2602: PGAmopColumnsPG18,           // pg_amop
	2603: PGAmprocColumnsPG18,         // pg_amproc
	2608: PGDependColumnsPG18,         // pg_depend
	2609: PGDescriptionColumnsPG18,    // pg_description
}

// reindexSystemCatalogs is REINDEX SYSTEM: ReindexMultipleTables
// (indexcmds.c) with REINDEX_OBJECT_SYSTEM runs reindex_relation on every
// system catalog of the current database, and reindex_index rebuilds each
// index into a new relfilenode (RelationSetNewRelfilenumber). goopg rebuilds
// the indexes it can describe — the catalogs of catalogRebuildColumns, whose
// index keys catalogIndexDefs gives — from their heap rows. M0095-0004n2e2.
func (o *reindexOp) reindexSystemCatalogs() error {
	cats := make([]uint32, 0, len(catalogRebuildColumns))
	for c := range catalogRebuildColumns {
		cats = append(cats, c)
	}
	sort.Slice(cats, func(i, j int) bool { return cats[i] < cats[j] })
	for _, c := range cats {
		cols := catalogRebuildColumns[c]()
		for _, d := range catalogIndexDefs[c] {
			if err := o.reindexCatalogIndex(c, d, cols); err != nil {
				return err
			}
		}
		// reindex_relation's REINDEX_REL_PROCESS_TOAST: the catalog's TOAST
		// table index (chunk_id, chunk_seq) is rebuilt with it. M0095-0004n2e3.
		if toastOID, idxOID, ok := catalog.SystemToastIndex(c); ok {
			d := catIdxDef{oid: idxOID, keys: []catIdxKey{{0, catKeyOid}, {1, catKeyInt4}}}
			if err := o.reindexCatalogIndex(toastOID, d, toastRelationColumns()); err != nil {
				return err
			}
		}
	}
	return nil
}

// toastRelationColumns is a TOAST table's row: chunk_id oid, chunk_seq int4,
// chunk_data bytea (toasting.c create_toast_table). M0095-0004n2e3.
func toastRelationColumns() []catalog.Column {
	return []catalog.Column{
		{Name: "chunk_id", Type: catalog.Type{Name: "oid"}, Ordinal: 0},
		{Name: "chunk_seq", Type: catalog.Type{Name: "int4"}, Ordinal: 1},
		{Name: "chunk_data", Type: catalog.Type{Name: "bytea"}, Ordinal: 2},
	}
}

// reindexCatalogIndex rebuilds the catalog index d of catalog catOID into a
// new relfilenode: a fresh btree (metapage, then the leaf root the first
// insert allocates) gets the key of every live heap row, the relation's
// pg_class row names the new file (setCatalogRelfilenode), and the old file
// goes at commit — an abort removes the new one instead. M0095-0004n2e2.
func (o *reindexOp) reindexCatalogIndex(catOID uint32, d catIdxDef, cols []catalog.Column) error {
	ctx := o.ctx
	if ctx.Pool == nil || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	heapDB := tableCatalogHeapDBOid(ctx)
	oldRel := storage.RelFileNode{DBOid: heapDB, RelOid: catalogRelFileOID(ctx, heapDB, d.oid), Fork: storage.MainFork}
	if !ctx.Pool.Exists(oldRel) {
		return nil // no file for this index in this database (never bootstrapped)
	}
	// The new btree starts as the metapage the old one carries, emptied:
	// the same allequalimage, no root (initdb's makeBtreeRootPage shape).
	oldMeta, err := ctx.Pool.Pin(storage.BufferTag{Rel: oldRel, Block: 0})
	if err != nil {
		return err
	}
	oldMeta.Lock()
	allEqual := nbtree.ReadPGMetaPage(oldMeta.Page()).AllEqualImage
	oldMeta.Unlock()
	ctx.Pool.Unpin(oldMeta)

	newRel := oldRel
	newRel.RelOid = ctx.Catalog.AllocOID()
	scheduled := createdRewriteStorage(ctx, newRel, false)
	metaSlot, blk, err := ctx.Pool.PinNew(newRel)
	if err != nil {
		return fmt.Errorf("reindex catalog index %d: extend: %w", d.oid, err)
	}
	if blk != 0 {
		ctx.Pool.Unpin(metaSlot)
		return fmt.Errorf("reindex catalog index %d: new file starts at block %d", d.oid, blk)
	}
	metaSlot.Lock()
	err = nbtree.InitPGMetaPage(metaSlot.Page(), 0, 0, allEqual)
	if err == nil {
		ctx.Pool.MarkDirtyForceFPI(metaSlot)
	}
	metaSlot.Unlock()
	ctx.Pool.Unpin(metaSlot)
	if err != nil {
		return fmt.Errorf("reindex catalog index %d: metapage: %w", d.oid, err)
	}
	if !scheduled {
		pool, fsm, vm := ctx.Pool, ctx.FSM, ctx.VM
		if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
			sess.RecordSavepointUndo(func() { _ = removeRelationStorage(pool, fsm, vm, newRel, false) })
		}
	}
	// pg_class names the new file from here on, and so does every catalog
	// index insert — the rebuild below included.
	if err := setCatalogRelfilenode(ctx, d.oid, newRel.RelOid); err != nil {
		return err
	}
	if err := o.fillCatalogIndex(catOID, d, heapDB, cols); err != nil {
		return err
	}
	if err := dropRelationStorage(ctx, oldRel, false); err != nil {
		return err
	}
	return nil
}

// fillCatalogIndex inserts the key of every live row of catalog catOID's
// heap into index d, as index_build does for a catalog index (the heap scan
// sees every committed row). M0095-0004n2e2.
func (o *reindexOp) fillCatalogIndex(catOID uint32, d catIdxDef, heapDB uint32, cols []catalog.Column) error {
	ctx := o.ctx
	heapRel := storage.RelFileNode{DBOid: heapDB, RelOid: catOID, Fork: storage.MainFork}
	nBlocks, err := ctx.Pool.NBlocks(heapRel)
	if err != nil {
		return err
	}
	type entry struct {
		tid storage.ItemPointer
		row Row
	}
	for b := storage.BlockNumber(0); b < nBlocks; b++ {
		slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: heapRel, Block: b})
		if err != nil {
			return err
		}
		slot.Lock()
		var rows []entry
		count, cerr := storage.PageLinePointerCount(slot.Page())
		if cerr == nil {
			for ln := uint16(1); ln <= uint16(count); ln++ {
				ht, err := storage.PageGetHeapTuple(slot.Page(), ln)
				if err != nil || !catalogTupleLive(ctx, ht.Header) {
					continue
				}
				natts := int(ht.Header.Infomask2 & storage.HeapNattsMask)
				row := make(Row, len(cols))
				if err := DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, natts, nil); err != nil {
					slot.Unlock()
					ctx.Pool.Unpin(slot)
					return unreadableTuple(heapRel, storage.ItemPointer{Block: b, Offset: ln}, err)
				}
				rows = append(rows, entry{storage.ItemPointer{Block: b, Offset: ln}, row})
			}
		}
		slot.Unlock()
		ctx.Pool.Unpin(slot)
		for _, e := range rows {
			tup, err := buildCatalogIndexTuple(d, e.row, e.tid)
			if err != nil {
				return err
			}
			if err := insertCanonicalSysBtreeLeafInDB(ctx, heapDB, d.oid, tup, catalogIndexKeyCmp(d)); err != nil {
				return fmt.Errorf("reindex catalog index %d: %w", d.oid, err)
			}
		}
	}
	return nil
}
