package executor

import (
	"math"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// The statistics of index expressions (docs/design/postgres-fdw/17-expression-indexes.md).

// expressionIndexes returns the indexes of tbl for which ANALYZE has something to do.
func expressionIndexes(ctx *Context, tbl *catalog.Table) []*catalog.Index {
	var out []*catalog.Index
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if idx != nil && indexHasExprKey(idx) && !idx.Invalid {
			out = append(out, idx)
		}
	}
	return out
}

// IndexKeyRelation is idx as a relation of its key columns, without statistics,
// and the expressions among them, nil for a column. ANALYZE has nothing to do
// for a column: its statistics are the table's.
func IndexKeyRelation(im *catalog.InMemory, idx *catalog.Index) (*catalog.Table, []optimizer.Expr) {
	names := pgDeduplicateColNames(append(indexNameColumnsPtr(idx.Columns, idx.ColExprs), idx.IncludeColumns...))
	none := 0
	keys := &catalog.Table{Schema: idx.Schema, Name: idx.Name, OID: idx.OID, Columns: make([]catalog.Column, len(idx.Columns))}
	exprs := make([]optimizer.Expr, len(idx.Columns))
	for i := range idx.Columns {
		col := catalog.Column{StatTarget: &none}
		if key, e, ok := pgIndexExprKey(im, idx, i); ok {
			col, exprs[i] = *key, e
		}
		col.Name, col.Ordinal = names[i], i
		keys.Columns[i] = col
	}
	return keys, exprs
}

// computeIndexStats is compute_index_stats: the statistics of the expressions
// of each index over the sampled rows that are in it. An index with none of
// them has nil and keeps what it had.
func computeIndexStats(ctx *Context, indexes []*catalog.Index, sample []Row, target int, totalRows int64) ([]*catalog.Table, error) {
	out := make([]*catalog.Table, len(indexes))
	for n, idx := range indexes {
		var pred optimizer.Expr
		if idx.HasPredicate {
			var err error
			if pred, err = optimizer.ResolveIndexPredicateOf(storedPlanCatalog(ctx), idx, idx.Table); err != nil {
				return nil, err
			}
		}
		keys, exprs := IndexKeyRelation(ctx.inMemory(), idx)
		var rows []Row
		for _, row := range sample {
			if err := checkInterrupts(ctx); err != nil {
				return nil, err
			}
			if pred != nil {
				v, err := evalExpr(pred, row, ctx)
				if err != nil {
					return nil, err
				}
				if v.IsNull() || !v.BoolValue() {
					continue
				}
			}
			values := make(Row, len(exprs))
			for i, e := range exprs {
				if e == nil {
					continue
				}
				v, err := evalExpr(e, row, ctx)
				if err != nil {
					return nil, err
				}
				values[i] = ownComputedValue(v)
			}
			rows = append(rows, values)
		}
		if len(rows) == 0 {
			continue
		}
		total := int64(math.Ceil(float64(len(rows)) / float64(len(sample)) * float64(totalRows)))
		keys.Stats = &catalog.TableStats{RowCount: total, Analyzed: true}
		keys.Stats.Columns = computeSampleStats(keys, rows, target, total, false, ctx)
		for i := range exprs {
			if cs := &keys.Stats.Columns[i]; exprs[i] != nil && colTypeDescriptor(keys.Columns[i].Type).TypLen < 0 {
				cs.AvgWidth = computedWidth(rows, i, cs.AvgWidth)
			}
		}
		out[n] = keys
	}
	return out, nil
}

// computedWidth is the average width of computed values. Unlike values from a
// stored row they have no short headers (VARSIZE_ANY).
func computedWidth(rows []Row, col int, avg float64) float64 {
	short, n := 0, 0
	for _, r := range rows {
		if d := r[col]; !d.IsNull() {
			n++
			if d.Kind == KindNumeric || datumVariablePayloadWidth(d) <= pgVarlenaShortMaxBody {
				short++
			}
		}
	}
	if n == 0 {
		return avg
	}
	return avg + 3*float64(short)/float64(n)
}

// setIndexKeyRelation stores the statistics of the expressions of idx, in
// pg_statistic too.
func setIndexKeyRelation(ctx *Context, idx *catalog.Index, keys *catalog.Table) error {
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		old := idx.KeyRelation
		recordCatalogUndo(ctx, func() { im.SetIndexKeyRelation(idx, old) })
		im.SetIndexKeyRelation(idx, keys)
	}
	return writeIndexStatistics(ctx, idx)
}

// writeIndexStatistics writes the rows of pg_statistic for the expressions of idx.
func writeIndexStatistics(ctx *Context, idx *catalog.Index) error {
	keys := idx.KeyRelation
	if keys == nil || ctx.Pool == nil {
		return nil
	}
	own := *keys
	own.OID = idx.OID // REINDEX CONCURRENTLY gives a new one
	collected := func(i int) bool {
		return i < len(keys.Stats.Columns) && keys.Columns[i].StatTarget == nil && keys.Stats.Columns[i].Collected()
	}
	first := removeStatisticsRows(ctx, idx.OID, func(attnum int16, _ bool) bool { return collected(int(attnum) - 1) })
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.StatisticRelationId, Fork: storage.MainFork}
	for i, cs := range keys.Stats.Columns {
		if !collected(i) {
			continue
		}
		if err := writeColumnStatRow(ctx, rel, pgStatisticColumnsPG18(), &own, keys.Columns[i], cs, false); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// dropIndexStatistics is RemoveStatistics for an index.
func dropIndexStatistics(ctx *Context, idx *catalog.Index, oid uint32) error {
	if idx.KeyRelation == nil {
		return nil
	}
	return removeStatisticsRows(ctx, oid, func(int16, bool) bool { return true })
}

// forgetIndexStatistics removes the statistics of the indexes with an expression
// that uses column number col, which has a new type: PG builds these indexes anew.
func forgetIndexStatistics(ctx *Context, tbl *catalog.Table, col int) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	for _, idx := range expressionIndexes(ctx, tbl) {
		old := idx.KeyRelation
		uses := append(append(indexExpressionColumns(ctx.inMemory(), idx, tbl), indexPredicateColumns(ctx.inMemory(), idx, tbl)...), idx.Columns...)
		if old == nil || !slices.Contains(uses, tbl.Columns[col].Name) {
			continue
		}
		if err := dropIndexStatistics(ctx, idx, idx.OID); err != nil {
			return err
		}
		recordCatalogUndo(ctx, func() { im.SetIndexKeyRelation(idx, old) })
		im.SetIndexKeyRelation(idx, nil)
	}
	return nil
}

// RestoreIndexKeyRelation gives idx the statistics that pg_statistic has for its
// key columns, by number from 0.
func RestoreIndexKeyRelation(cat *catalog.InMemory, idx *catalog.Index, columns map[int]catalog.ColumnStats) {
	keys, exprs := IndexKeyRelation(cat, idx)
	keys.Stats = &catalog.TableStats{Analyzed: true, Columns: make([]catalog.ColumnStats, len(exprs))}
	if !slices.ContainsFunc(exprs, func(e optimizer.Expr) bool { return e != nil }) {
		return
	}
	for i, cs := range columns {
		if i < len(exprs) && exprs[i] != nil {
			keys.Stats.Columns[i] = cs
		}
	}
	cat.SetIndexKeyRelation(idx, keys)
}
