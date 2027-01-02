package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// pgStatisticViewRows are the rows of pg_catalog.pg_statistic: the live
// tuples of the current database's pg_statistic heap, as ANALYZE and
// pg_restore_attribute_stats write them, each cell in its type's text form
// (anyarray through anyarray_out). M0150-0142.
func pgStatisticViewRows(ctx *Context) [][]string {
	if ctx == nil || ctx.Pool == nil {
		return nil
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.StatisticRelationId, Fork: storage.MainFork}
	if !ctx.Pool.Exists(rel) {
		return nil
	}
	cols := pgStatisticColumnsPG18()
	// The codec reads a PG array varlena for an array type given as the
	// element with IsArray; "float4[]" by name is not that.
	for i := range cols {
		if elem, ok := strings.CutSuffix(cols[i].Type.Name, "[]"); ok {
			cols[i].Type = catalog.Type{Name: elem, IsArray: true}
		}
	}
	var out [][]string
	eachCatalogTuple(ctx, rel, func(ht storage.HeapTuple) {
		if !catalogTupleLive(ctx, ht.Header) {
			return
		}
		row := make(Row, len(cols))
		if DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil) != nil {
			return
		}
		cells := make([]string, len(cols))
		for i, d := range row {
			if d.IsNull() {
				cells[i] = catalog.VirtualNull
				continue
			}
			cells[i] = OutputText(ctx, cols[i].Type, d)
		}
		out = append(out, cells)
	})
	return out
}
