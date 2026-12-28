package executor

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

// visibleTuple is a tuple of the page of a scan that the snapshot sees. What another
// session can change while the page is pinned (xmax, the infomasks) was read under the
// content lock; the body of the tuple cannot change, since pruning waits for the pin.
type visibleTuple struct {
	slot  uint16
	natts uint16
	// Where the null bitmap (0 without one), the data and the end of the tuple are.
	bitmap, data, end uint16
	external          bool // HEAP_HASEXTERNAL
	hint              bool // xmin has committed, and the page does not say so yet
}

// body returns the data and the null bitmap of the tuple in the page.
func (v *visibleTuple) body(page storage.Page) (data, bitmap []byte) {
	if v.bitmap != 0 {
		bitmap = page[v.bitmap:v.data:v.data]
	}
	return page[v.data:v.end:v.end], bitmap
}

func newVisibleTuple(tuple *storage.HeapTuple, at int, slot uint16) visibleTuple {
	h := &tuple.Header
	v := visibleTuple{
		slot: slot, natts: h.Infomask2 & storage.HeapNattsMask, external: h.Infomask&storage.HeapHasExternal != 0,
		data: uint16(at + int(h.Hoff)), end: uint16(at + int(h.Hoff) + len(tuple.Data)),
	}
	if tuple.Bitmap != nil {
		v.bitmap = uint16(at + storage.SizeOfHeapTupleHeaderData)
	}
	return v
}

// preparePage is heap_prepare_pagescan: it finds the visible tuples of the page under
// one share lock, which it releases before the scan returns a row. The pruning is done
// where the page is pinned.
func (o *seqScanOp) preparePage() error {
	o.vis, o.visAt, o.visXIDs = o.vis[:0], 0, o.visXIDs[:0]
	if o.pinned != nil {
		o.pinned.RLock()
	}
	hints, err := o.collectVisible(o.activePage)
	if o.pinned != nil {
		o.pinned.RUnlock()
	}
	if err != nil || !hints || o.pinned == nil {
		return err
	}
	// Hint bits need the exclusive lock here (SetHintBits needs the shared one). They
	// are not in the WAL.
	o.pinned.Lock()
	for i := range o.vis {
		if o.vis[i].hint {
			storage.SetXminHintBit(o.activePage, o.vis[i].slot, true)
		}
	}
	o.ctx.Pool.MarkDirtyHintBit(o.pinned)
	o.pinned.Unlock()
	return nil
}

// collectVisible is page_collect_tuples. It reports whether hint bits can be set.
func (o *seqScanOp) collectVisible(page storage.Page) (hints bool, err error) {
	if storage.IsNew(page) {
		return false, nil
	}
	lines, err := storage.PageLinePointerCount(page)
	if err != nil {
		return false, err
	}
	ctx := o.ctx
	// A standby cannot trust the flag: its snapshot can be older than the primary's
	// horizon.
	allVisible := storage.PageIsAllVisible(page) && (ctx.TxnMgr == nil || !ctx.TxnMgr.InRecovery())
	serializable := ssiActive(ctx)
	combo := ctx.comboStore()
	tuple := &o.pageTuple
	for slot := uint16(1); int(slot) <= lines; slot++ {
		at, err := storage.PageHeapTupleAt(page, slot, tuple)
		if err != nil {
			continue // not a tuple, or what a partial write left
		}
		h := &tuple.Header
		visible := allVisible || transam.TupleVisibleSubxactPtr(h, &o.snap, ctx.Tx.XID, ctx.TxnMgr, o.cmdID, combo, ctx.MultiXact)
		if serializable {
			if err := o.checkConflictOut(tuple, slot, visible); err != nil {
				return false, err
			}
		}
		if !visible {
			continue
		}
		v := newVisibleTuple(tuple, at, slot)
		// A row of this transaction can still be rolled back to a savepoint.
		if h.Infomask&(storage.HeapXminCommitted|storage.HeapXminInvalid) == 0 && !allVisible && !transam.IsSelfXID(h.Xmin, ctx.Tx.XID, ctx.TxnMgr) {
			v.hint, hints = true, true
		}
		o.vis = append(o.vis, v)
		if o.gistSSIIdxOID != 0 {
			o.visXIDs = append(o.visXIDs, [2]storage.TransactionID{h.Xmin, h.Xmax})
		}
	}
	return hints, nil
}

// checkConflictOut is HeapCheckForSerializableConflictOut, with the predicate lock of a
// visible tuple. An error means that this reader completes a dangerous structure whose
// writer has committed (40001).
func (o *seqScanOp) checkConflictOut(tuple *storage.HeapTuple, slot uint16, visible bool) error {
	switch {
	case o.gistSSIIdxOID != 0:
		// Only a tuple in the region that the scan looks for is a conflict (design
		// 0118-0137); for a visible one Next does the rest once it is decoded.
		if visible || !o.gistTupleMatches(*tuple) {
			return nil
		}
	case o.ginSSIIdxOID != 0:
		// The INSERT finds the conflict on the page of the search key (design 0118-0140).
		return nil
	case visible:
		return ssiRecordTupleRead(o.ctx, o.rel, o.curBlock, slot, tuple.Header.Xmin, tuple.Header.Xmax)
	}
	return ssiRecordInvisibleTupleRead(o.ctx, o.rel, tuple.Header.Xmin)
}

// preparePage finds the visible tuples among those that the bitmap names, under one
// share lock.
func (o *bitmapHeapScanOp) preparePage(page *BitmapPageResult) error {
	o.pinned.RLock()
	defer o.pinned.RUnlock()
	if page.Lossy {
		return o.collectLossy()
	}
	n := tbmExtractPageTuple(page.internalPage, o.offsets[:cap(o.offsets)])
	if n > cap(o.offsets) {
		o.offsets = make([]uint16, n)
		tbmExtractPageTuple(page.internalPage, o.offsets)
	}
	ctx := o.ctx
	for _, offset := range o.offsets[:n] {
		item, err := storage.PageGetItemID(o.pageBuf, offset)
		if err != nil || item.Flags == storage.ItemIDUnused || item.Flags == storage.ItemIDDead {
			continue // the tuple was removed
		}
		tuple, slot, found := followHOTChainNoCopy(o.pageBuf, offset, o.snap, ctx.Tx.XID, ctx.MultiXact, o.cmdID, ctx.comboStore(), ctx.subxactResolver())
		if !found {
			if ssiActive(ctx) && item.Flags == storage.ItemIDNormal {
				if storage.PageGetHeapTupleNoCopyInto(o.pageBuf, offset, &o.pageTuple) == nil {
					if err := ssiRecordInvisibleTupleRead(ctx, o.rel, o.pageTuple.Header.Xmin); err != nil {
						return err
					}
				}
			}
			continue
		}
		if err := ssiRecordTupleRead(ctx, o.rel, o.pageBlock, slot, tuple.Header.Xmin, tuple.Header.Xmax); err != nil {
			return err
		}
		if slot != offset {
			if item, err = storage.PageGetItemID(o.pageBuf, slot); err != nil {
				return err
			}
		}
		o.vis = append(o.vis, newVisibleTuple(&tuple, int(item.Offset), slot))
	}
	return nil
}

// collectLossy looks at each tuple of the page, as the bitmap has only the page. The
// recheck of the condition decides which of them the scan returns.
func (o *bitmapHeapScanOp) collectLossy() error {
	lines, err := storage.PageLinePointerCount(o.pageBuf)
	if err != nil {
		return err
	}
	ctx, tuple := o.ctx, &o.pageTuple
	for slot := uint16(1); int(slot) <= lines; slot++ {
		at, err := storage.PageHeapTupleAt(o.pageBuf, slot, tuple)
		if err != nil {
			continue
		}
		if !transam.TupleVisibleSubxactPtr(&tuple.Header, &o.snap, ctx.Tx.XID, ctx.subxactResolver(), o.cmdID, ctx.comboStore(), ctx.MultiXact) {
			if err := ssiRecordInvisibleTupleRead(ctx, o.rel, tuple.Header.Xmin); err != nil {
				return err
			}
			continue
		}
		if err := ssiRecordTupleRead(ctx, o.rel, o.pageBlock, slot, tuple.Header.Xmin, tuple.Header.Xmax); err != nil {
			return err
		}
		o.vis = append(o.vis, newVisibleTuple(tuple, at, slot))
	}
	return nil
}
