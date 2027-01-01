package executor

import (
	"encoding/binary"
	"fmt"
	"sync"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// The TOAST relation of a table and its unique index on (chunk_id, chunk_seq).
// They have files and catalog rows of their own, as in PostgreSQL
// (create_toast_table, toasting.c), but are not in goopg's list of tables: the
// table knows them (catalog.Table.ToastOID, ToastIndexOID).

// toastIndexOIDOffset is what the file number of the index is from that of the table,
// as toastRelOIDOffset for the relation.
const toastIndexOIDOffset = 2 * toastRelOIDOffset

// toastIndexOverrides are the indexes that have another file number: after
// REINDEX, or a PostgreSQL server's. toastOverrideKey -> uint32
var toastIndexOverrides sync.Map

// RegisterToastIndexOverride records the file number of the index of the TOAST
// relation that the table with the file mainRel has, 0 for the usual one.
func RegisterToastIndexOverride(mainRel storage.RelFileNode, fileOID uint32) {
	k := toastOverrideKey{mainRel.DBOid, mainRel.RelOid}
	if fileOID == 0 || fileOID == mainRel.RelOid+toastIndexOIDOffset {
		toastIndexOverrides.Delete(k)
		return
	}
	toastIndexOverrides.Store(k, fileOID)
}

// ToastIndexFor is the file of the index of the TOAST relation of mainRel.
func ToastIndexFor(mainRel storage.RelFileNode) storage.RelFileNode {
	rel := storage.RelFileNode{TblOid: mainRel.TblOid, DBOid: mainRel.DBOid, RelOid: mainRel.RelOid + toastIndexOIDOffset, Fork: storage.MainFork}
	if v, ok := toastIndexOverrides.Load(toastOverrideKey{mainRel.DBOid, mainRel.RelOid}); ok {
		rel.RelOid = v.(uint32)
	}
	return rel
}

// setToastIndexFile makes file the index of tbl's TOAST relation until the
// transaction is rolled back.
func setToastIndexFile(ctx *Context, tbl *catalog.Table, file uint32) {
	main := ctx.Catalog.RelFileNode(tbl)
	prev, prevFile := tbl.ToastIndexFileNode, tbl.ToastIndexFileOID()
	tbl.ToastIndexFileNode = file
	RegisterToastIndexOverride(main, file)
	recordCatalogUndo(ctx, func() {
		tbl.ToastIndexFileNode = prev
		RegisterToastIndexOverride(main, prevFile)
	})
}

// toastTableOf describes tbl's TOAST relation as a table and its index.
func toastTableOf(ctx *Context, tbl *catalog.Table) (*catalog.Table, *catalog.Index) {
	name := fmt.Sprintf("pg_toast_%d", tbl.OID)
	index := name + "_index"
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		name, index = im.ToastRelNames(tbl)
	}
	toast := catalog.ToastTableNamed(tbl, name)
	return toast, toastIndexOf(toast, tbl.ToastIndexOID(), tbl.ToastIndexFileOID(), index)
}

func toastIndexOf(toast *catalog.Table, oid, file uint32, name string) *catalog.Index {
	return &catalog.Index{
		OID: oid, RelFileNodeOID: file, DBOid: toast.DBOid, Schema: "pg_toast", Name: name, Table: toast,
		Tablespace: toast.Tablespace, Columns: []string{"chunk_id", "chunk_seq"},
		Method: "btree", Unique: true, Primary: true,
	}
}

// toastKeyDesc describes the keys of every TOAST index: oid_ops, int4_ops.
var toastKeyDesc = func() *nbtree.PGIndexKeyDesc {
	attr := nbtree.PGIndexAttr{Len: 4, ByVal: true, AlignBy: 4, Storage: 'p'}
	return nbtree.NewPGIndexKeyDesc([]nbtree.PGKeyAttr{
		{PGIndexAttr: attr, Compare: nbtree.PGCompareOID},
		{PGIndexAttr: attr, Compare: nbtree.PGCompareInt4, IntWidth: 4},
	})
}()

// toastKey is an entry or, without a chunk_seq, a bound of a TOAST index.
func toastKey(id uint32, tid storage.ItemPointer, seq ...int32) ([]byte, error) {
	var image [8]byte
	binary.LittleEndian.PutUint32(image[:], id)
	values, isnull := [][]byte{image[:4], image[4:]}, make([]bool, 2)
	if len(seq) > 0 {
		binary.LittleEndian.PutUint32(image[4:], uint32(seq[0]))
		return nbtree.FormPGIndexTuple(toastKeyDesc.Physical(), values, isnull, tid)
	}
	key, err := nbtree.FormPGIndexTuple(toastKeyDesc.Physical()[:1], values[:1], isnull[:1], tid)
	if err != nil {
		return nil, err
	}
	return key, nbtree.BTreeTupleSetNAtts(key, 1, false)
}

// toastKeySeq is the chunk_seq in an entry of a TOAST index.
func toastKeySeq(key []byte) int32 { return int32(binary.LittleEndian.Uint32(key[12:])) }

func toastIndexOptions(ctx *Context) nbtree.Options {
	return nbtree.Options{KeyDesc: toastKeyDesc, PlainItems: true, LogSplit: nbtree.PoolLogSplit(ctx.Pool)}
}

// createToastIndex makes the empty index of a new TOAST relation in the file
// rel. The caller has set the persistence of the file.
func createToastIndex(ctx *Context, rel storage.RelFileNode, unlogged bool) error {
	opts := toastIndexOptions(ctx)
	opts.CreateXID = ctx.Tx.XID
	if _, err := nbtree.CreateWithOptions(ctx.Pool, rel, opts); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if unlogged {
		rel.Fork = storage.InitFork
		if _, err := nbtree.CreateWithOptions(ctx.Pool, rel, opts); err != nil {
			return &ExecError{Code: "XX000", Message: err.Error()}
		}
	}
	return nil
}

// toastFiles is a TOAST relation that a statement uses.
type toastFiles struct {
	rel, indexRel storage.RelFileNode
	oid           uint32
	index         *nbtree.BTree
}

// openToast opens the TOAST relation of the table with the file mainRel for the
// statement. The lock keeps the file of the index from REINDEX; a writer of the
// table has locked the relation too (acquireWriteLockTxn).
func (ctx *Context) openToast(mainRel storage.RelFileNode) (*toastFiles, error) {
	mainRel.Fork = storage.MainFork
	indexRel := ToastIndexFor(mainRel)
	if t := ctx.toastFiles[mainRel]; t != nil && t.indexRel == indexRel {
		return t, nil
	}
	for {
		if err := ctx.acquireRelLockMaybeTransient(indexRel, lmgr.AccessShareLock); err != nil {
			return nil, err
		}
		now := ToastIndexFor(mainRel)
		if now == indexRel {
			break
		}
		indexRel = now
	}
	rel := ToastRelFor(mainRel)
	t := &toastFiles{rel: rel, oid: ctx.relidOf(rel), indexRel: indexRel}
	var err error
	if ctx.Pool.Exists(indexRel) {
		t.index, err = nbtree.OpenWithOptions(ctx.Pool, indexRel, toastIndexOptions(ctx))
	}
	if t.index == nil {
		if t.index, err = buildMissingToastIndex(ctx, t.rel, indexRel); err != nil {
			return nil, err
		}
	}
	if ctx.toastFiles == nil {
		ctx.toastFiles = map[storage.RelFileNode]*toastFiles{}
	}
	ctx.toastFiles[mainRel] = t
	return t, nil
}

var toastIndexBuild sync.Mutex

// buildMissingToastIndex makes the index of a TOAST relation without one, such as
// that of a work file, from the chunks in the relation.
func buildMissingToastIndex(ctx *Context, rel, indexRel storage.RelFileNode) (*nbtree.BTree, error) {
	toastIndexBuild.Lock()
	defer toastIndexBuild.Unlock()
	opts := toastIndexOptions(ctx)
	if ctx.Pool.Exists(indexRel) {
		n, err := ctx.Pool.NBlocks(indexRel)
		if err == nil && n > 0 {
			var index *nbtree.BTree
			if index, err = nbtree.OpenWithOptions(ctx.Pool, indexRel, opts); err == nil {
				return index, nil
			}
		}
		if err != nil {
			return nil, &ExecError{Code: "XX001", Message: fmt.Sprintf("index %d of TOAST relation %d: %v", indexRel.RelOid, rel.RelOid, err)}
		}
	}
	entries, err := toastIndexEntries(ctx, rel)
	if err != nil {
		return nil, err
	}
	if ctx.Pool.RelUnlogged(rel) {
		ctx.Pool.SetRelUnlogged(indexRel, true)
	}
	index, err := nbtree.BulkCreateWithOptions(ctx.Pool, indexRel, entries, opts)
	if err != nil {
		return nil, &ExecError{Code: "XX000", Message: err.Error()}
	}
	return index, nil
}

// toastIndexEntries has the index entry of every chunk in the relation: also of
// the deleted ones, which a row that an old snapshot sees may still need.
func toastIndexEntries(ctx *Context, rel storage.RelFileNode) (entries []nbtree.BulkEntry, err error) {
	err = scanToastChunks(ctx, rel, func(tid storage.ItemPointer, id uint32, seq int32) error {
		key, err := toastKey(id, tid, seq)
		entries = append(entries, nbtree.BulkEntry{Key: key, Ptr: tid})
		return err
	})
	return entries, err
}

// ensureToastRelation gives tbl its TOAST relation if it needs one now
// (AlterTableCreateToastTable).
func ensureToastRelation(ctx *Context, tbl *catalog.Table) error {
	if tbl.HasToast || ctx.Pool == nil || !catalog.TableHasToastRelation(tbl) {
		return nil
	}
	main := ctx.Catalog.RelFileNode(tbl)
	if tbl.PGToastRelOID == 0 {
		giveToastRelationOIDs(ctx, tbl, main)
	}
	if err := createToastFiles(ctx, tbl, ToastRelFor(main), ToastIndexFor(main), createdRelationStorage); err != nil {
		return err
	}
	tbl.HasToast = true
	recordCatalogUndo(ctx, func() { tbl.HasToast = false })
	return nil
}

// giveToastRelationOIDs gives tbl's TOAST relation and its index OIDs of their
// own from the OID counter, each with the file of the same number, as
// create_toast_table (toasting.c) does through heap_create_with_catalog and
// index_create: the TOAST relation first, then its index. Before, they were
// the table's OID plus toastRelOIDOffset and toastIndexOIDOffset, numbers no
// PostgreSQL server would give. A rollback takes them back; the OIDs stay
// used, as in PostgreSQL. M0150-0088.
func giveToastRelationOIDs(ctx *Context, tbl *catalog.Table, main storage.RelFileNode) {
	rel, index := ctx.Catalog.AllocOID(), ctx.Catalog.AllocOID()
	prevRel, prevRelFile := tbl.PGToastRelOID, tbl.PGToastRelFileNode
	prevIndex, prevIndexFile := tbl.ToastIndexOIDOverride, tbl.ToastIndexFileNode
	tbl.PGToastRelOID, tbl.PGToastRelFileNode = rel, rel
	tbl.ToastIndexOIDOverride, tbl.ToastIndexFileNode = index, index
	RegisterToastRelOverride(main, rel)
	RegisterToastIndexOverride(main, index)
	recordCatalogUndo(ctx, func() {
		tbl.PGToastRelOID, tbl.PGToastRelFileNode = prevRel, prevRelFile
		tbl.ToastIndexOIDOverride, tbl.ToastIndexFileNode = prevIndex, prevIndexFile
		RegisterToastRelOverride(main, 0)
		RegisterToastIndexOverride(main, 0)
	})
}

// createToastFiles makes the empty files of the TOAST relation of tbl, with the
// persistence of the table. created schedules their removal at abort.
func createToastFiles(ctx *Context, tbl *catalog.Table, rel, index storage.RelFileNode, created func(*Context, storage.RelFileNode, bool) bool) error {
	for _, r := range []storage.RelFileNode{rel, index} {
		if tbl.Temp {
			if backend, ok := tempBackendNumber(tbl.TempOwner); ok {
				ctx.Pool.SetRelTemp(r, backend)
			}
		} else if tbl.Unlogged {
			ctx.Pool.SetRelUnlogged(r, true)
		}
		if err := ctx.Pool.CreateFile(r); err != nil {
			return &ExecError{Code: "XX000", Message: err.Error()}
		}
		created(ctx, r, r == rel)
	}
	if err := createToastIndex(ctx, index, tbl.Unlogged); err != nil {
		return err
	}
	if tbl.Unlogged {
		return createInitFork(ctx, rel)
	}
	return nil
}

// dropTableStorage schedules the files of a table and of its TOAST relation,
// which goes with it (heap_drop_with_catalog), for removal at commit.
func dropTableStorage(ctx *Context, main storage.RelFileNode) error {
	if err := dropRelationStorage(ctx, main, true); err != nil || ctx.Pool == nil {
		return err
	}
	if rel := ToastRelFor(main); ctx.Pool.Exists(rel) {
		if err := dropRelationStorage(ctx, rel, true); err != nil {
			return err
		}
	}
	if index := ToastIndexFor(main); ctx.Pool.Exists(index) {
		return dropRelationStorage(ctx, index, false)
	}
	return nil
}

// createInitFork makes the empty init fork of an unlogged heap.
func createInitFork(ctx *Context, rel storage.RelFileNode) error {
	rel.Fork = storage.InitFork
	if err := ctx.Pool.CreateFile(rel); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	if err := ctx.Pool.LogSmgrCreate(rel, ctx.Tx.XID); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	return nil
}

// toastCatalogRows is what the catalogs should have of tbl's TOAST relation.
func toastCatalogRows(ctx *Context, tbl *catalog.Table) (rows catalog.ToastCatalogRows, toast *catalog.Table, idx *catalog.Index) {
	if !tbl.HasToast {
		return rows, nil, nil
	}
	toast, idx = toastTableOf(ctx, tbl)
	rows.RelOID, rows.IndexOID = toast.OID, idx.OID
	rows.State = fmt.Sprint(toast.Name, toast.FileOID(), idx.Name, idx.FileOID(), toast.Owner, toast.Tablespace, indexPersistence(idx), tbl.ToastReloptions)
	return rows, toast, idx
}

// NoteToastRows records that the catalogs have the rows of tbl's TOAST relation.
func NoteToastRows(ctx *Context, tbl *catalog.Table) {
	tbl.ToastRows, _, _ = toastCatalogRows(ctx, tbl)
}

// syncToastCatalogRows writes the catalog rows of tbl's TOAST relation and its
// index if they have changed.
func syncToastCatalogRows(ctx *Context, tbl *catalog.Table) error {
	want, toast, idx := toastCatalogRows(ctx, tbl)
	old := tbl.ToastRows
	if want == old || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	tbl.ToastRows = want
	recordCatalogUndo(ctx, func() { tbl.ToastRows = old })
	same := want.RelOID == old.RelOID && want.IndexOID == old.IndexOID
	if same {
		for _, dbOid := range tableCatalogDBOids(ctx) {
			stampPgClassRow(ctx, dbOid, old.RelOID, ctx.Tx.XID)
			stampPgClassRow(ctx, dbOid, old.IndexOID, ctx.Tx.XID)
		}
	} else if err := deleteToastCatalogRows(ctx, old); err != nil {
		return err
	}
	if toast == nil {
		return nil
	}
	if err := writeToastClassRow(ctx, tbl, toast); err != nil {
		return err
	}
	if same {
		if _, err := writeIndexClassRow(ctx, idx); err != nil {
			return err
		}
	} else {
		if err := writeToastAttributeRows(ctx, toast); err != nil {
			return err
		}
		if err := writeIndexCatalogRows(ctx, idx); err != nil {
			return err
		}
	}
	if tableCatalogHeapDBOid(ctx) == catalog.DefaultDBOid {
		if err := mirrorTouchedCatalogsToPostgresDB(ctx); err != nil {
			return fmt.Errorf("mirror catalogs to postgres db: %w", err)
		}
	}
	return nil
}

func writeToastClassRow(ctx *Context, tbl, toast *catalog.Table) error {
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	row := buildUserPGClassRow(ctx.Catalog, toast, dbOid)
	for i, c := range pgClassColumnsPG18() {
		switch c.Name {
		case "relkind":
			row[i] = NewStringDatum("t")
		case "relreplident":
			row[i] = NewStringDatum("n")
		case "relhasindex":
			row[i] = NewBoolDatum(true)
		case "reloptions":
			if len(tbl.ToastReloptions) > 0 {
				row[i] = NewBytesDatum(pgTextArrayBytes(tbl.ToastReloptions))
			}
		}
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.RelationRelationId, Fork: storage.MainFork}
	tid, err := writeHeapRowCanonical(ctx, rel, pgClassColumnsPG18(), row)
	if err != nil {
		return fmt.Errorf("pg_class for TOAST relation: %w", err)
	}
	if err := insertPgClassOidIndexEntry(ctx, toast.OID, tid); err != nil {
		return fmt.Errorf("pg_class_oid_index for TOAST relation: %w", err)
	}
	if err := insertPgClassRelnameNspIndexEntry(ctx, toast.Name, uint32(row[2].Int), tid); err != nil {
		return fmt.Errorf("pg_class_relname_nsp_index for TOAST relation: %w", err)
	}
	return nil
}

func writeToastAttributeRows(ctx *Context, toast *catalog.Table) error {
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.AttributeRelationId, Fork: storage.MainFork}
	var rows []Row
	for _, c := range toast.Columns {
		rows = append(rows, buildUserPGAttributeRow(ctx.Catalog, toast, c))
	}
	im, _ := underlyingInMemory(ctx.Catalog)
	for _, row := range append(rows, buildUserPGSystemAttributeRows(im, toast)...) {
		tid, err := writeHeapRowCanonical(ctx, rel, pgAttributeColumnsPG18(), row)
		if err != nil {
			return fmt.Errorf("pg_attribute for TOAST relation: %w", err)
		}
		if err := insertPgAttributeIndexEntries(ctx, toast.OID, int16(row[4].Int), row[1].StringValue(), tid); err != nil {
			return fmt.Errorf("pg_attribute_relid_attnum_index for TOAST relation: %w", err)
		}
	}
	return nil
}

// deleteToastCatalogRows deletes the rows of a TOAST relation and its index.
func deleteToastCatalogRows(ctx *Context, rows catalog.ToastCatalogRows) error {
	if rows.RelOID == 0 || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	for _, dbOid := range tableCatalogDBOids(ctx) {
		stampPgClassRow(ctx, dbOid, rows.RelOID, ctx.Tx.XID)
		stampPgClassRow(ctx, dbOid, rows.IndexOID, ctx.Tx.XID)
		stampPgAttributeRows(ctx, dbOid, ctx.Tx.XID, rows.RelOID, rows.IndexOID)
		stampIndexRowsForIndexOID(ctx, dbOid, rows.IndexOID, ctx.Tx.XID)
	}
	return dropRelationDepend(ctx, rows.RelOID, rows.IndexOID)
}

// rebuildToastIndex is reindex_index for the index of tbl's TOAST relation. With
// newOID the index is replaced by a new one, as with CONCURRENTLY.
func rebuildToastIndex(ctx *Context, tbl *catalog.Table, newOID bool) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || !catalog.TableHasToastRelation(tbl) {
		return nil
	}
	main := ctx.Catalog.RelFileNode(tbl)
	if ctx.Pool == nil || !tbl.HasToast {
		return nil
	}
	rel := ToastRelFor(main)
	if err := ctx.acquireRelLockHeld(rel, lmgr.ShareLock); err != nil {
		return err
	}
	if err := ctx.lockRelationExclusive(ToastIndexFor(main)); err != nil {
		return err
	}
	old := ToastIndexFor(main)
	entries, err := toastIndexEntries(ctx, rel)
	if err != nil {
		return err
	}
	toast, idx := toastTableOf(ctx, tbl)
	file := newRelFileNumber(ctx, old)
	createdRelationStorage(ctx, file, false)
	markIndexUnlogged(ctx, idx, file)
	opts := toastIndexOptions(ctx)
	opts.CreateXID = ctx.Tx.XID
	if _, err := nbtree.BulkCreateWithOptions(ctx.Pool, file, entries, opts); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if err := buildEmptyIndexInitFork(ctx, idx, file, opts); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if newOID {
		recordCatalogUndo(ctx, im.ReassignToastIndexOID(tbl, file.RelOid))
	}
	setToastIndexFile(ctx, tbl, file.RelOid)
	im.NoteRelfilenumber(toast.DBOid, file.RelOid, tbl.ToastIndexOID())
	if err := dropRelationStorage(ctx, old, false); err != nil {
		return err
	}
	return syncToastCatalogRows(ctx, tbl)
}
