package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// M0148-0001c3 — a partial index holds only the rows its predicate admits.
//
// ExecInsertIndexTuples (execIndexing.c) evaluates each partial index's
// predicate against the new tuple and skips the index when it is not
// satisfied (`if (!ExecQual(predicate, econtext)) continue;`); uniqueness and
// ON CONFLICT arbitration therefore apply only among admitted rows. goopg
// filtered rows only at CREATE INDEX time, so every later INSERT / UPDATE /
// COPY / MERGE filed an entry for every row: a partial UNIQUE index rejected
// `(1,-1),(1,-2)` under `ON up (a) WHERE b > 0`, and a scan that relied on
// the predicate returned rows outside it.

// partialIndexAdmits reports whether row, laid out as cols, belongs in idx.
// An index that a failed concurrent build left not ready gets no entries and
// checks nothing (ii_ReadyForInserts). Any other plain index admits everything.
// A predicate that cannot be resolved admits
// too — the index then holds a superset, which every reader that cannot prove
// the predicate already treats as unusable. Its evaluation error is the
// statement's.
func partialIndexAdmits(ctx *Context, idx *catalog.Index, tbl *catalog.Table, cols []catalog.Column, row Row) (bool, error) {
	if idx != nil && idx.NotReady {
		return false, nil
	}
	if idx == nil || !idx.HasPredicate || tbl == nil {
		return true, nil
	}
	pred, err := indexPredicate(ctx.inMemory(), idx, tbl)
	if err != nil || pred == nil {
		return true, nil
	}
	if needsDetoast(row) {
		if row, err = DetoastRow(ctx, ctx.Catalog.RelFileNode(tbl), cols, row); err != nil {
			return false, err
		}
	}
	pv, err := evalExpr(pred, tableLayoutRow(tbl, cols, row), ctx)
	if err != nil {
		return false, err
	}
	return !pv.IsNull() && pv.Kind == KindBool && pv.BoolValue(), nil
}

// indexPredicate is the predicate of idx over the columns of tbl, the table of the
// index or its catalog entry in another version.
func indexPredicate(im *catalog.InMemory, idx *catalog.Index, tbl *catalog.Table) (optimizer.Expr, error) {
	if idx.Table != tbl {
		return optimizer.ResolveIndexPredicateOf(storedExprCatalog(im, tbl), idx, tbl)
	}
	x := indexExprsOf(im, idx)
	return x.admits, x.predicateErr
}

// tableLayoutRow re-lays row (one value per cols entry) out in tbl.Columns
// order, which is the layout ResolveIndexPredicate's column references index.
// A column cols does not carry is NULL.
func tableLayoutRow(tbl *catalog.Table, cols []catalog.Column, row Row) Row {
	same := len(cols) == len(tbl.Columns)
	for i := 0; same && i < len(cols); i++ {
		same = cols[i].Name == tbl.Columns[i].Name
	}
	if same && len(row) >= len(tbl.Columns) {
		return row
	}
	out := make(Row, len(tbl.Columns))
	for i, tc := range tbl.Columns {
		out[i] = NullDatum
		for j, c := range cols {
			if j < len(row) && c.Name == tc.Name {
				out[i] = row[j]
				break
			}
		}
	}
	return out
}

// indexPredicateColumns lists the columns idx's predicate reads — part of
// the index's attributes for HOT purposes (RelationGetIndexAttrBitmap adds
// the predicate's Vars), since changing one can move the row into or out of
// the index.
func indexPredicateColumns(im *catalog.InMemory, idx *catalog.Index, tbl *catalog.Table) []string {
	if idx == nil || !idx.HasPredicate || tbl == nil {
		return nil
	}
	pred, err := indexPredicate(im, idx, tbl)
	if err != nil || pred == nil {
		return nil
	}
	var out []string
	optimizer.WalkExprTree(pred, func(e optimizer.Expr) {
		if cr, ok := e.(*optimizer.ColumnRef); ok {
			out = append(out, cr.Name)
		}
	})
	return out
}

// indexExpressionColumns lists the table columns idx's key expressions read
// (RelationGetIndexAttrBitmap's pull_varattnos over indexprs): changing one
// changes the stored key, so it blocks a HOT update. An expression that
// cannot be resolved answers every column, the safe side. M0148-0001c3a8b.
func indexExpressionColumns(im *catalog.InMemory, idx *catalog.Index, tbl *catalog.Table) []string {
	if idx == nil || tbl == nil {
		return nil
	}
	var out []string
	for i, name := range idx.Columns {
		if name != "" || i >= len(idx.ColExprs) || idx.ColExprs[i] == nil {
			continue
		}
		e, _ := indexKeyExpr(im, idx, i)
		if e == nil {
			all := make([]string, 0, len(tbl.Columns))
			for _, c := range tbl.Columns {
				all = append(all, c.Name)
			}
			return all
		}
		optimizer.WalkExprTree(e, func(x optimizer.Expr) {
			if cr, ok := x.(*optimizer.ColumnRef); ok {
				out = append(out, cr.Name)
			}
		})
	}
	return out
}
