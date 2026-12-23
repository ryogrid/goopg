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
//   - "depend": the pg_depend rows, without which DROP leaves behind what
//     belongs to the table
//   - "primarykey": the pg_constraint row of the primary key
func catalogGaps(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) (gaps []string) {
	if tbl.OID < catalog.FirstUserOID || tbl.Virtual {
		return nil
	}
	if childrenUnnoted(ctx, im, tbl) {
		gaps = append(gaps, "children")
	}
	if !tbl.Temp && dependUnnoted(ctx, tbl) {
		gaps = append(gaps, "depend")
	}
	if primaryKeyUnnoted(ctx, im, tbl) {
		gaps = append(gaps, "primarykey")
	}
	return gaps
}

// dependUnnoted looks for the row of the table and its schema.
func dependUnnoted(ctx *Context, tbl *catalog.Table) bool {
	unnoted := true
	eachCatalogTuple(ctx, pgDependRel(ctx), func(ht storage.HeapTuple) {
		if r, ok := decodeDependRow(ht.Data); ok && r.obj == (dependObject{class: catalog.RelationRelationId, oid: tbl.OID}) && r.ref.class == pgNamespaceRelOID {
			unnoted = false
		}
	})
	return unnoted
}

func primaryKeyUnnoted(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) bool {
	missing := false
	for _, idx := range im.IndexesOnTable(tbl, ctxSeqDBOid(ctx)) {
		missing = missing || idx.Primary
	}
	if missing {
		eachConstraint(ctx, tbl.OID, func(row Row) { missing = missing && row[3].StringValue() != "p" })
	}
	return missing
}

// eachConstraint calls read for the stored constraints of a table.
func eachConstraint(ctx *Context, relOID uint32, read func(Row)) {
	const conrelidOffset = 80 // the columns up to conrelid are fixed and not null
	cols := PGConstraintColumnsPG18()
	eachCatalogTuple(ctx, pgConstraintTableRel(ctx), func(ht storage.HeapTuple) {
		if len(ht.Data) < conrelidOffset+4 || binary.LittleEndian.Uint32(ht.Data[conrelidOffset:]) != relOID {
			return
		}
		row := make(Row, len(cols))
		if DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil) == nil {
			read(row)
		}
	})
}

func childrenUnnoted(ctx *Context, im *catalog.InMemory, tbl *catalog.Table) (unnoted bool) {
	if tbl.PartitionMethod == "" && !im.HasInheritanceChildren(tbl.OID) {
		return false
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
			!row[classSubclassIdx].BoolValue() {
			unnoted = true
		}
	})
	return unnoted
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
