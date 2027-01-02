package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// A column GRANT on an initdb catalog (002_pg_dump: GRANT SELECT (proname, …)
// ON TABLE pg_proc TO public). goopg answers such a catalog from a virtual
// table whose column order is its own, so the position of the column there is
// not its attnum, and rebuilding its pg_attribute row from that column wrote
// another column's row — pg_proc ended with attnum 8 renamed proacl, and
// `pg_dump -n pg_catalog` failed "column proacl specified more than once".
// PostgreSQL's layout is the pg_attribute heap initdb wrote, so the attnum
// and the row come from there, and only attacl changes (ExecGrant_Attribute).
// M0110-0001p.

// isInitdbCatalog reports a relation of PG's initdb that goopg computes.
func isInitdbCatalog(tbl *catalog.Table) bool {
	return tbl != nil && tbl.Virtual && tbl.OID != 0 && tbl.OID < catalog.FirstUserOID
}

// catalogAttributeRow returns the live pg_attribute row of relOID whose
// column match accepts, decoded in PG's layout, with its attnum.
func catalogAttributeRow(ctx *Context, relOID uint32, match func(catalog.PGAttributeRow) bool) (Row, int16, bool) {
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.AttributeRelationId, Fork: storage.MainFork}
	if ctx.Pool == nil || !ctx.Pool.Exists(rel) {
		return nil, 0, false
	}
	cols := pgAttributeColumnsPG18()
	var out Row
	var attNum int16
	eachCatalogTuple(ctx, rel, func(ht storage.HeapTuple) {
		if out != nil || !catalogTupleLive(ctx, ht.Header) {
			return
		}
		r, err := catalog.DecodePGAttributePhysicalRow(ht.Data)
		if err != nil || r.AttRelID != relOID || r.AttIsDropped || !match(r) {
			return
		}
		row := make(Row, len(cols))
		if DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil) != nil {
			return
		}
		out, attNum = cloneRowOwned(row), int16(r.AttNum)
	})
	return out, attNum, out != nil
}

// catalogColumnAttNum is the attnum of a user column of an initdb catalog, 0
// if it has none of that name.
func catalogColumnAttNum(ctx *Context, tbl *catalog.Table, name string) int16 {
	_, n, ok := catalogAttributeRow(ctx, tbl.OID, func(r catalog.PGAttributeRow) bool { return r.AttNum > 0 && r.AttName == name })
	if !ok {
		return 0
	}
	return n
}

// resyncCatalogAttrACL rewrites an initdb catalog's pg_attribute row with the
// column's stored ACL as its attacl, the other attributes kept.
func resyncCatalogAttrACL(ctx *Context, im *catalog.InMemory, tbl *catalog.Table, attNum int16) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	row, _, ok := catalogAttributeRow(ctx, tbl.OID, func(r catalog.PGAttributeRow) bool { return r.AttNum == int32(attNum) })
	if !ok {
		return nil
	}
	cols := pgAttributeColumnsPG18()
	for i, c := range cols {
		if c.Name == "attacl" {
			row[i] = storedACLDatum(im, catalog.ColumnACLKey(tbl.DBOid, tbl.OID, attNum))
		}
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	deleteAttributeFromCatalogHeap(ctx, tableCatalogHeapDBOid(ctx), tbl.OID, attNum, ctx.Tx.XID)
	attrRel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.AttributeRelationId, Fork: storage.MainFork}
	tid, err := writeHeapRowCanonical(ctx, attrRel, cols, row)
	if err != nil {
		return err
	}
	if err := insertPgAttributeIndexEntries(ctx, tbl.OID, attNum, row[1].StringValue(), tid); err != nil {
		return err
	}
	if ctx.TxnMgr != nil {
		ctx.TxnMgr.SetRelcacheInvalPending()
	}
	_ = mirrorCatalogRelToPostgresDB(ctx, catalog.AttributeRelationId)
	return nil
}
