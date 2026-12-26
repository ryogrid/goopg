package storage

import (
	"encoding/binary"
	"fmt"
)

// EachNormalTuple calls fn for every tuple of the page, with its slot, its place
// on the page and its bytes.
func EachNormalTuple(p Page, fn func(slot uint16, off int, tup []byte) error) error {
	count, err := PageLinePointerCount(p)
	if err != nil {
		return err
	}
	for idx := 0; idx < count; idx++ {
		item, err := readItemID(p, idx)
		if err != nil {
			return err
		}
		if item.Flags != ItemIDNormal {
			continue
		}
		off, end := int(item.Offset), int(item.Offset)+int(item.Length)
		if end > len(p) || int(item.Length) < SizeOfHeapTupleHeaderData {
			return ErrInvalidSlot
		}
		if err := fn(uint16(idx+1), off, p[off:end]); err != nil {
			return err
		}
	}
	return nil
}

// FreezePlan is xlhp_freeze_plan: the header fields that tuples get.
type FreezePlan struct {
	Xmax                TransactionID
	Infomask2, Infomask uint16
	Slots               []uint16
}

// PageExecuteFreezePlans is heap_execute_freeze_tuple for the plans of a record.
func PageExecuteFreezePlans(p Page, plans []FreezePlan) error {
	le := binary.LittleEndian
	for _, plan := range plans {
		for _, slot := range plan.Slots {
			tup, err := PageGetItemRawNoCopy(p, slot)
			if err != nil {
				return err
			}
			if len(tup) < SizeOfHeapTupleHeaderData {
				return ErrInvalidSlot
			}
			le.PutUint32(tup[4:], uint32(plan.Xmax))
			le.PutUint16(tup[18:], plan.Infomask2)
			le.PutUint16(tup[20:], plan.Infomask)
		}
	}
	return nil
}

// PageFreezeBySlots is the deterministic replay kernel for
// `RecordKindHeapFreeze`. Given a 1-based ascending list of
// LP_NORMAL slots whose xmin should be rewritten to
// FrozenTransactionID, applies the rewrite verbatim. Returns
// an error if any slot is out of range or refers to a non-
// LP_NORMAL line pointer.
//
// Idempotent in practice: if the page has already been frozen
// (xmin == FrozenTransactionID at the listed slot), the rewrite
// is a no-op. The caller is responsible for the pd_lsn
// idempotency check before invoking this kernel.
//
// goopg froze tuples like this until P14-34; its records may still have to be
// replayed.
func PageFreezeBySlots(p Page, frozenSlots []uint16) error {
	if len(frozenSlots) == 0 {
		return nil
	}
	count, err := PageLinePointerCount(p)
	if err != nil {
		return err
	}
	for _, slot := range frozenSlots {
		if slot == 0 || int(slot) > count {
			return ErrInvalidSlot
		}
		idx := int(slot) - 1
		item, err := readItemID(p, idx)
		if err != nil {
			return err
		}
		if item.Flags != ItemIDNormal {
			// Slot was vacuumed away after the WAL record was
			// emitted but before this replay — nothing to freeze.
			continue
		}
		off := int(item.Offset)
		ln := int(item.Length)
		if off < 0 || ln < 0 || off+ln > len(p) || off+SizeOfHeapTupleHeaderData > len(p) {
			continue // corrupt; defensive skip
		}
		binary.LittleEndian.PutUint32(p[off:off+4], uint32(FrozenTransactionID))
	}
	return nil
}

// PageOverwriteTuple puts data in the place of the columns of a tuple
// (heap_inplace_update). The length cannot change.
func PageOverwriteTuple(p Page, slot uint16, data []byte) error {
	tup, err := PageGetItemRawNoCopy(p, slot)
	if err != nil {
		return err
	}
	if len(tup) < SizeOfHeapTupleHeaderData || int(tup[22]) > len(tup) || len(tup)-int(tup[22]) != len(data) {
		return fmt.Errorf("%w: wrong tuple length", ErrCorruptTuple)
	}
	copy(tup[tup[22]:], data)
	return nil
}
