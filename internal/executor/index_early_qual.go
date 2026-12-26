package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// indexEarlyQual is the condition of a Filter above an index scan that the scan judges
// as soon as it has the columns that the condition reads, as ExecScan does with
// Scan.plan.qual on a slot that deforms lazily. A tuple that fails is not decoded
// further. As with scanPrefilter, a value that has to be detoasted or an error leaves
// the row to the Filter.
type indexEarlyQual struct {
	pf       scanPrefilter
	info     []colTypeInfo // colInfo without the columns before MaxCols that pf does not read
	slab     exprTreeSlab
	idx      int32
	slot     SlotView
	slotRow  *Datum // the row that slot shows
	judged   bool   // the row that Next returned has passed
	removed  *int64 // the Filter's count
	rejected int
}

// earlyQualFor hands the predicate of a Filter to the index scan child, if it is one.
func earlyQualFor(pred optimizer.Expr, child any) *indexEarlyQual {
	if a, ok := child.(*opAdapterState); ok {
		child = a.op
	}
	if in, ok := child.(*instrumentedOp); ok {
		child = in.inner
	}
	o, ok := child.(*indexScanOp)
	if !ok || pred == nil || o.plan.Table == nil || o.plan.Cond != nil {
		return nil
	}
	switch o.plan.Table.OID { // renderHeapACLColumnInto
	case catalog.TypeRelationId, catalog.AttributeRelationId, catalog.PgDatabaseRelationOID, catalog.LargeObjectMetadataRelationId:
		return nil
	}
	pf, ok := planScanPrefilter(pred, len(o.plan.Table.Columns))
	if !ok {
		return nil
	}
	o.early = &indexEarlyQual{pf: pf, idx: noExpr}
	return o.early
}

// open prepares the condition for the scan with the types info.
func (q *indexEarlyQual) open(ctx *Context, info []colTypeInfo, enums bool) {
	q.slab, q.idx, q.judged = q.slab[:0], noExpr, false
	if enums || q.pf.MaxCols > len(info) {
		return // applyEnumColumns comes later
	}
	q.idx = q.slab.buildQual(q.pf.pred, ctx)
	q.info = prefilterSkipInfo(info, q.pf.MaxCols, q.pf.pred)
}

// rejects judges the tuple whose first columns it decodes into o.scanRow. next and off
// are where the decoding goes on for a tuple that it does not reject.
func (q *indexEarlyQual) rejects(o *indexScanOp, tuple *storage.HeapTuple, natts int) (reject bool, next, off int, err error) {
	q.judged = false
	if q.idx == noExpr {
		return false, 0, 0, nil
	}
	info := q.info
	if info == nil {
		info = o.colInfo
	}
	off, err = decodeRowRangeInfo(o.scanRow, o.plan.Table.Columns, info, tuple.Data, tuple.Bitmap, natts, nil, o.arrayStyle, 0, q.pf.MaxCols, 0)
	if err != nil {
		return false, 0, 0, err
	}
	if !needsDetoastPrefix(o.scanRow, q.pf.MaxCols) {
		if q.slotRow != &o.scanRow[0] {
			q.slot, q.slotRow = rowSlotView(o.scanRow), &o.scanRow[0]
		}
		if v, err := evalFastExpr(q.slab, q.idx, q.slot, o.ctx); err == nil {
			if v.IsNull() || v.Kind != KindBool || !v.BoolValue() {
				if q.removed != nil {
					*q.removed++
				}
				return true, 0, 0, nil
			}
			q.judged = true
		}
	}
	if q.info != nil {
		return false, 0, 0, nil // without the columns that were skipped
	}
	return false, q.pf.MaxCols, off, nil
}
