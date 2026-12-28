package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// pg_proc and pg_constraint are shown to queries from goopg's own catalog, with
// other columns than the rows of their heap have. UPDATE, DELETE and MERGE read
// what a query reads, and the change of a row that they find is refused.
func shownFromCatalog(oid uint32) bool { return oid == pgProcRelOID || oid == pgConstraintRelOID }

// scanShownRows is scanMatching for such a relation.
func scanShownRows(ctx *Context, tbl *catalog.Table, pred optimizer.Expr, fn func(blk storage.BlockNumber, slot uint16, row Row) error) error {
	for _, cells := range virtualRowsOf(ctx, tbl) {
		row := make(Row, len(tbl.Columns))
		for i := range row {
			row[i] = NullDatum
			if i >= len(cells) {
				continue
			}
			v, err := evalExpr(optimizer.TypedVirtualCell(0, cells[i], tbl.Columns[i].Type.Name), nil, ctx)
			if err != nil {
				return err
			}
			row[i] = v
		}
		if pred != nil {
			v, err := evalQual(pred, rowSlotView(row), ctx)
			if err != nil {
				return err
			}
			if v.IsNull() || v.Kind != KindBool || !v.BoolValue() {
				continue
			}
		}
		if err := fn(0, 0, row); err != nil {
			return err
		}
	}
	return nil
}

// refuseCatalogChange is the error for the change of a row that scanShownRows found.
func refuseCatalogChange(tbl *catalog.Table) error {
	if !shownFromCatalog(tbl.OID) {
		return nil
	}
	return &ExecError{Code: "0A000", Message: "changing a row of \"" + tbl.Name + "\" is not supported"}
}
