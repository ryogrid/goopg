package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// insteadOfTriggers fires the INSTEAD OF triggers of view for one row
// (ExecIRInsertTriggers and the like). ok is false if one of them returned NULL:
// the row does not count then. The row returned is what RETURNING reads, for
// INSERT and UPDATE that of the triggers. check is the condition of a view above
// that has a check option.
func insteadOfTriggers(ctx *Context, view *catalog.Table, event string, oldRow, newRow Row, check optimizer.Expr, checkNames []string) (row Row, ok bool, err error) {
	row, ok, err = fireTriggers(ctx, view, "instead of", event, oldRow, newRow)
	if err != nil || !ok || check == nil {
		return row, ok, err
	}
	if err := checkViewCheckOption(ctx, check, checkNames, row); err != nil {
		return nil, false, withFailingRow(ctx, err, view.Columns, row)
	}
	return row, true, nil
}

// changeViewRows calls change for the rows of a view that an UPDATE or DELETE
// is about, joined with those of FROM or USING. The rows are read before the
// first trigger fires: PostgreSQL's scan has a snapshot in which the changes of
// the triggers are not visible. Every row of the join counts, unlike with a table.
func changeViewRows(ctx *Context, view *catalog.Table, child optimizer.Node, from []optimizer.Node, pred optimizer.Expr, change func(row, from Row) error) error {
	rows, err := collectNodeRows(child, ctx)
	if err != nil {
		return err
	}
	if len(from) == 0 {
		for _, row := range rows {
			if err := change(row, nil); err != nil {
				return err
			}
		}
		return nil
	}
	m := &dmlMember{tbl: view, cols: view.Columns}
	sets, err := joinSets(ctx, view, []*dmlMember{m}, from, pred)
	if err != nil {
		return err
	}
	type pair struct{ row, from Row }
	var pairs []pair
	for _, row := range rows {
		if ok, err := allHold(ctx, m.own, rowSlotView(row)); err != nil {
			return err
		} else if !ok {
			continue
		}
		err := joinRows(sets, nil, func(from Row) error {
			ok, err := allHold(ctx, m.joint, rowSlotView(mergedRow(row, from)))
			if ok {
				pairs = append(pairs, pair{row, from})
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	for _, p := range pairs {
		if err := change(p.row, p.from); err != nil {
			return err
		}
	}
	return nil
}

func (o *updateOp) updateViewRow(row, from Row) error {
	view := o.plan.Table
	newRow, err := o.newViewRow(row, from)
	if err != nil {
		return err
	}
	newRow, ok, err := insteadOfTriggers(o.ctx, view, "update", row, newRow, o.plan.ViewCheckQual, o.plan.ViewCheckNames)
	if err != nil || !ok {
		return err
	}
	o.rowsAffected++
	if o.merge != nil {
		return o.merge.op.collectReturningRow(optimizer.MergeActionUpdate, view, row, newRow, from, storage.ItemPointer{}, storage.ItemPointer{}, true)
	}
	return o.appendUpdateRetRowWithFrom(row, newRow, from)
}

// newViewRow is newVersion for a view.
func (o *updateOp) newViewRow(row, from Row) (Row, error) {
	read := withJoined(row, from)
	clear(o.ctx.MultiAssignSubqCache)
	newRow := cloneRow(row)
	isSet := func(i int) bool { return i < len(o.plan.Set) && o.plan.Set[i] != nil }
	for i := range newRow {
		if !isSet(i) {
			continue
		}
		v, err := evalExpr(o.plan.Set[i], read, o.ctx)
		if err != nil {
			return nil, err
		}
		newRow[i] = v.MaterializeArena()
	}
	return newRow, coerceRowForConstraintChecks(o.plan.Table.Columns, newRow, isSet, o.ctx, o.plan.Pos())
}

func (o *deleteOp) deleteViewRow(row, from Row) error {
	if _, ok, err := insteadOfTriggers(o.ctx, o.plan.Table, "delete", row, nil, nil, nil); err != nil || !ok {
		return err
	}
	o.rowsAffected++
	if o.merge != nil {
		return o.merge.op.collectReturningRow(optimizer.MergeActionDelete, o.plan.Table, row, nil, from, storage.ItemPointer{}, storage.ItemPointer{}, true)
	}
	return o.appendDeleteRetRowWithUsing(row, from)
}

// declaredTypeOfOrigin is the domain that a column of a new view is of, because
// it shows a column of that domain.
func declaredTypeOfOrigin(ctx *Context, sc optimizer.SchemaColumn) string {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || sc.OrigTable == 0 || sc.OrigCol <= 0 {
		return ""
	}
	tbl, ok := im.LookupTableByOID(sc.OrigTable, ctxSeqDBOid(ctx))
	if !ok {
		return ""
	}
	for i := range tbl.Columns {
		if int16(tbl.Columns[i].Ordinal)+1 == sc.OrigCol {
			return tbl.Columns[i].DeclaredTypeName
		}
	}
	return ""
}
