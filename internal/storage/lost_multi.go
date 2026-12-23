package storage

import "encoding/binary"

// LostMulti is what a page tells about a tuple whose xmax is a MultiXactId that
// is not in pg_multixact.
type LostMulti struct {
	Slot uint16
	// LockOnly: the multi had no updater. Nobody holds a lock from before a
	// restart.
	LockOnly bool
	// Updater is the xmin of the version that t_ctid points to, or
	// InvalidTransactionID if the page does not have it (Next then says where it
	// is) or if it is not the tuple's successor.
	Updater TransactionID
	// Next is t_ctid, if it is on another page.
	Next ItemPointer
}

// PageLostMultis lists such tuples of a heap page. known says whether a multi is
// in pg_multixact. Tuples whose insertion was rolled back do not matter.
func PageLostMultis(p Page, blk BlockNumber, known func(TransactionID) bool) (lost []LostMulti, highest TransactionID, err error) {
	count, err := PageLinePointerCount(p)
	if err != nil {
		return nil, 0, err
	}
	for slot := uint16(1); int(slot) <= count; slot++ {
		item, err := PageGetItemID(p, slot)
		if err != nil || item.Flags != ItemIDNormal {
			continue
		}
		t, err := PageGetHeapTupleNoCopy(p, slot)
		if err != nil {
			return nil, 0, err
		}
		h := t.Header
		if !IsHeapTupleXmaxMulti(h.Infomask) || h.Xmax == InvalidTransactionID || known(h.Xmax) {
			continue
		}
		highest = max(highest, h.Xmax)
		if xminAborted(h) {
			continue
		}
		m := LostMulti{Slot: slot, LockOnly: IsHeapTupleLockOnly(h.Infomask) || h.Infomask&HeapXmaxInvalid != 0}
		switch self := (ItemPointer{Block: blk, Offset: slot}); {
		case m.LockOnly || h.CTID == self || IsMovedToAnotherPartition(h.CTID):
		case h.CTID.Block != blk:
			m.Next = h.CTID
		default:
			m.Updater = SuccessorXmin(p, h.CTID.Offset, h.IsHotUpdated())
			if m.Updater != InvalidTransactionID && successorOfOther(p, blk, slot, h.CTID, m.Updater) {
				m.Updater = InvalidTransactionID
			}
		}
		lost = append(lost, m)
	}
	return lost, highest, nil
}

// SuccessorXmin is the xmin of the tuple in slot if an update can have put it
// there, or InvalidTransactionID. hot: it was a HOT update.
func SuccessorXmin(p Page, slot uint16, hot bool) TransactionID {
	t, err := PageGetHeapTupleNoCopy(p, slot)
	if err != nil || t.Header.IsHeapOnly() != hot {
		return InvalidTransactionID
	}
	return t.Header.Xmin
}

// successorOfOther says that another tuple of the page than slot is the one that
// xmin replaced with the tuple at next: the line pointer was used again.
func successorOfOther(p Page, blk BlockNumber, slot uint16, next ItemPointer, xmin TransactionID) bool {
	count, _ := PageLinePointerCount(p)
	for other := uint16(1); int(other) <= count; other++ {
		if other == slot || next == (ItemPointer{Block: blk, Offset: other}) {
			continue
		}
		t, err := PageGetHeapTupleNoCopy(p, other)
		if err == nil && t.Header.CTID == next && t.Header.Xmax == xmin && !IsHeapTupleXmaxMulti(t.Header.Infomask) &&
			!IsHeapTupleLockOnly(t.Header.Infomask) {
			return true
		}
	}
	return false
}

// PageReplaceLostMulti puts the plain xid xmax in the place of the multi: the
// updater, or InvalidTransactionID if there is none, as FreezeMultiXactId does.
func PageReplaceLostMulti(p Page, slot uint16, xmax TransactionID) error {
	item, err := PageGetItemID(p, slot)
	if err != nil {
		return err
	}
	if item.Flags != ItemIDNormal {
		return ErrUnsupportedItem
	}
	h := p[item.Offset:]
	binary.LittleEndian.PutUint32(h[4:], uint32(xmax))
	mask, mask2 := binary.LittleEndian.Uint16(h[20:]), binary.LittleEndian.Uint16(h[18:])
	mask &^= HeapXmaxIsMulti | HeapXmaxLockOnly | HeapXmaxLockMask | HeapXmaxCommitted | HeapXmaxInvalid
	if xmax == InvalidTransactionID {
		mask |= HeapXmaxInvalid
		mask2 &^= HeapHotUpdated | HeapKeysUpdated
	} else {
		if xmax < FirstNormalTransactionID {
			mask |= HeapXmaxCommitted
		}
		pageSetPrunablePG(p, xmax)
		PageClearAllVisible(p)
	}
	binary.LittleEndian.PutUint16(h[20:], mask)
	binary.LittleEndian.PutUint16(h[18:], mask2)
	return nil
}
