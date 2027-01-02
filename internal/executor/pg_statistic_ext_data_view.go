package executor

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// pgStatisticExtDataViewRows are the rows of pg_catalog.pg_statistic_ext_data:
// the live tuples of the database's 3429 heap, which ANALYZE writes
// (syncStatisticExtDataRow), each cell in its type's text form. The relation
// did not exist for queries, LOCK or COPY, so `pg_dump --schema pg_catalog`
// failed (002_pg_dump, M0110-0001k).
func pgStatisticExtDataViewRows(ctx *Context) [][]string {
	if ctx == nil || ctx.Pool == nil {
		return nil
	}
	rel := pgStatisticExtDataRel(ctx)
	if !ctx.Pool.Exists(rel) {
		return nil
	}
	cols := PGStatisticExtDataColumnsPG18()
	var out [][]string
	eachCatalogTuple(ctx, rel, func(ht storage.HeapTuple) {
		if !catalogTupleLive(ctx, ht.Header) {
			return
		}
		row := make(Row, len(cols))
		if DecodeRowIntoMctxPGTuple(row, cols, ht.Data, ht.Bitmap, int(ht.Header.Infomask2&storage.HeapNattsMask), nil) != nil {
			return
		}
		nd, deps, mcv, expr, err := DecodeStatisticExtDataPayloads(row)
		if err != nil {
			return
		}
		cells := []string{fmt.Sprint(row[0].Int), "f", catalog.VirtualNull, catalog.VirtualNull, catalog.VirtualNull, catalog.VirtualNull}
		if row[1].BoolValue() {
			cells[1] = "t"
		}
		if nd != nil {
			if s, err := pgNDistinctOut(nd); err == nil {
				cells[2] = s
			}
		}
		if deps != nil {
			if s, err := pgDependenciesOut(deps); err == nil {
				cells[3] = s
			}
		}
		if mcv != nil {
			if body, err := skipExtVarlenaHeader(mcv); err == nil {
				cells[4] = `\x` + hex.EncodeToString(body) // pg_mcv_list_out is byteaout
			}
		}
		_ = expr // expression statistics are not built (buildAndStoreExtStatistics)
		out = append(out, cells)
	})
	return out
}

// pgNDistinctOut is mvdistinct.c pg_ndistinct_out.
func pgNDistinctOut(varlena []byte) (string, error) {
	nd, err := deserializeExtNDistinct(varlena)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, item := range nd.Items {
		if i > 0 {
			b.WriteString(", ")
		}
		for j, a := range item.Attrs {
			if j == 0 {
				b.WriteByte('"')
			} else {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%d", a)
		}
		fmt.Fprintf(&b, "\": %d", int(item.NDistinct))
	}
	b.WriteByte('}')
	return b.String(), nil
}

// pgDependenciesOut is dependencies.c pg_dependencies_out.
func pgDependenciesOut(varlena []byte) (string, error) {
	deps, err := deserializeExtDependencies(varlena)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, d := range deps.Deps {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('"')
		for j, a := range d.Attrs {
			if j == len(d.Attrs)-1 {
				b.WriteString(" => ")
			} else if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%d", a)
		}
		fmt.Fprintf(&b, "\": %f", d.Degree)
	}
	b.WriteByte('}')
	return b.String(), nil
}
