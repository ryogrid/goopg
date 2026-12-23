package executor

import (
	"encoding/binary"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// catalogGaps lists what is missing in the stored catalog rows of tbl, which an
// older version wrote. goopg does not need it, PostgreSQL gives wrong results
// without it.
//   - "children": relhassubclass, without which children and partitions are not
//     looked for
func catalogGaps(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) (gaps []string) {
	if tbl.PartitionMethod == "" && !im.HasInheritanceChildren(tbl.OID) {
		return nil
	}
	oids := []uint32{tbl.OID}
	if tbl.PartitionMethod != "" {
		for _, idx := range im.IndexesOnTable(tbl, ctxSeqDBOid(ctx)) {
			oids = append(oids, idx.OID)
		}
	}
	cols := pgClassColumnsPG18()
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.RelationRelationId, Fork: storage.MainFork}
	eachCatalogTuple(ctx, rel, func(ht storage.HeapTuple) {
		if len(ht.Data) < 4 || !slices.Contains(oids, binary.LittleEndian.Uint32(ht.Data)) {
			return
		}
		row := make(Row, len(cols))
		if DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil) == nil &&
			!row[classSubclassIdx].BoolValue() && gaps == nil {
			gaps = []string{"children"}
		}
	})
	return gaps
}

// eachCatalogTuple calls read for the rows of a catalog that are not deleted.
func eachCatalogTuple(ctx *Context, rel storage.RelFileNode, read func(storage.HeapTuple)) {
	stampCatalogRowsTuple(ctx, rel, storage.InvalidTransactionID, func(ht storage.HeapTuple) bool {
		read(ht)
		return false
	})
}

// fillCatalogGaps writes the catalog rows of tbl anew.
func fillCatalogGaps(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) error {
	if err := rewriteTableCatalogRows(ctx, tbl); err != nil || tbl.PartitionMethod == "" {
		return err
	}
	for _, idx := range im.IndexesOnTable(tbl, ctxSeqDBOid(ctx)) {
		if err := rewriteIndexCatalogRows(ctx, idx); err != nil {
			return err
		}
	}
	return nil
}
