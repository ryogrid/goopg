package executor

import (
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// M0150-0146 — the ctid of a row of a catalog goopg serves as a virtual
// relation (pg_class, pg_proc, pg_namespace, pg_index, pg_database, …).
//
// In PostgreSQL every catalog is a heap and ctid is the row's TID. goopg
// builds these rows from its in-memory catalog, so the scan has no TID of
// its own; most of them have a heap twin on disk, written by initdb and kept
// by the catalog-DDL writes, whose tuples are the rows PG would scan. When
// the statement reads ctid (Values.CTID), the live tuples of that heap are
// keyed by their leading oid / int4 columns — the oid of pg_class, the
// indexrelid of pg_index, objoid/classoid/objsubid of pg_description — and
// each virtual row takes the TID of the first unused tuple with its key.
// A row with no heap twin keeps a NULL ctid, as before.

// sharedCatalogOIDs are PG's shared catalogs (catalog.c IsSharedRelation):
// their heap is global/<oid>, not the database's.
var sharedCatalogOIDs = map[uint32]bool{
	1260: true, 1261: true, 1262: true, 1213: true, 1214: true, 2396: true,
	2964: true, 3592: true, 6000: true, 6100: true, 6243: true,
}

// virtualCatalogKeyColumns is the number of leading columns of tbl that
// are oid or int4: the key a virtual row and a heap tuple are matched by
// (at most six, pg_depend's classid … refobjsubid).
func virtualCatalogKeyColumns(tbl *catalog.Table) int {
	n := 0
	for n < len(tbl.Columns) && n < 6 && !tbl.Columns[n].Type.IsArray {
		switch tbl.Columns[n].Type.Name {
		case "oid", "int4", "integer":
			n++
			continue
		}
		break
	}
	return n
}

// eachCatalogTupleAt calls read with each tuple of rel and its position. The
// position is the scan's: goopg's catalog writes leave t_ctid unset.
func eachCatalogTupleAt(ctx *Context, rel storage.RelFileNode, read func(storage.ItemPointer, storage.HeapTuple)) {
	nBlocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return
	}
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		pinned, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			continue
		}
		pinned.Lock()
		page := pinned.Page()
		if count, err := storage.PageLinePointerCount(page); err == nil {
			for lineNo := uint16(1); lineNo <= uint16(count); lineNo++ {
				if ht, err := storage.PageGetHeapTuple(page, lineNo); err == nil {
					read(storage.ItemPointer{Block: blk, Offset: lineNo}, ht)
				}
			}
		}
		pinned.Unlock()
		ctx.Pool.Unpin(pinned)
	}
}

// virtualCatalogTIDs gives each virtual row of tbl the TID of its tuple in
// the catalog's heap; ok is false at a row without one.
func virtualCatalogTIDs(ctx *Context, tbl *catalog.Table, rows [][]optimizer.Expr) (tids []storage.ItemPointer, ok []bool) {
	if ctx == nil || ctx.Pool == nil || tbl.OID == 0 {
		return nil, nil
	}
	keys := virtualCatalogKeyColumns(tbl)
	if keys == 0 {
		return nil, nil
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: tbl.OID, Fork: storage.MainFork}
	if sharedCatalogOIDs[tbl.OID] {
		rel = catalog.SharedCatalogRelFileNode(tbl.OID)
	}
	if !ctx.Pool.Exists(rel) {
		return nil, nil
	}
	heap := map[string][]storage.ItemPointer{}
	eachCatalogTupleAt(ctx, rel, func(tid storage.ItemPointer, ht storage.HeapTuple) {
		if !catalogTupleLive(ctx, ht.Header) || len(ht.Data) < 4*keys {
			return
		}
		hasNull := ht.Header.Infomask&storage.HeapHasNull != 0
		var b strings.Builder
		for i := 0; i < keys; i++ {
			if hasNull && (i/8 >= len(ht.Bitmap) || ht.Bitmap[i/8]&(1<<(i%8)) == 0) {
				return
			}
			b.WriteString(strconv.FormatUint(uint64(binary.LittleEndian.Uint32(ht.Data[4*i:])), 10))
			b.WriteByte(',')
		}
		k := b.String()
		heap[k] = append(heap[k], tid)
	})
	if len(heap) == 0 {
		return nil, nil
	}
	tids = make([]storage.ItemPointer, len(rows))
	ok = make([]bool, len(rows))
	for r, cells := range rows {
		if len(cells) < keys {
			continue
		}
		var b strings.Builder
		good := true
		for i := 0; i < keys && good; i++ {
			d, err := evalExpr(cells[i], nil, ctx)
			switch {
			case err != nil || d.IsNull():
				good = false
			case d.Kind == KindInt:
				b.WriteString(strconv.FormatUint(uint64(uint32(d.Int)), 10))
			default:
				v, perr := strconv.ParseInt(strings.TrimSpace(d.StringValue()), 10, 64)
				if perr != nil {
					good = false
				}
				b.WriteString(strconv.FormatUint(uint64(uint32(v)), 10))
			}
			b.WriteByte(',')
		}
		if !good {
			continue
		}
		k := b.String()
		if q := heap[k]; len(q) > 0 {
			tids[r], ok[r] = q[0], true
			heap[k] = q[1:]
		}
	}
	return tids, ok
}
