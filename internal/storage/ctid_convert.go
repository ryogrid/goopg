package storage

// PageConvertCTIDs rewrites the t_ctid of the tuples that an older goopg wrote:
// it stored the block number as one little-endian number. matters picks the
// tuples whose update or delete is not settled yet; nobody follows the t_ctid of
// the others. blk is the page's block, nblocks the size of its relation. It
// returns how many were changed; a second pass over the page changes none.
func PageConvertCTIDs(p Page, blk, nblocks BlockNumber, matters func(HeapTupleHeader) bool) (changed int, err error) {
	count, err := PageLinePointerCount(p)
	if err != nil {
		return 0, err
	}
	for slot := uint16(1); int(slot) <= count; slot++ {
		item, err := PageGetItemID(p, slot)
		if err != nil || item.Flags != ItemIDNormal {
			continue
		}
		t, err := PageGetHeapTupleNoCopy(p, slot)
		if err != nil {
			return changed, err
		}
		h := t.Header
		old := h.CTID.Block<<16 | h.CTID.Block>>16
		// A block number read in the wrong way is behind the end of the relation,
		// unless that has more than 65536 blocks.
		if h.Xmax == InvalidTransactionID || h.Infomask&HeapXmaxInvalid != 0 || IsHeapTupleLockOnly(h.Infomask) ||
			old == h.CTID.Block || old >= nblocks || h.CTID.Block == blk || !matters(h) {
			continue
		}
		if err := PageSetHeapTupleCtid(p, slot, ItemPointer{Block: old, Offset: h.CTID.Offset}); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}
