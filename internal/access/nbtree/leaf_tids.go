package nbtree

import "github.com/goopg/goopg/internal/storage"

// LeafHeapTIDs calls fn for each heap TID on p, if it is a leaf page in use, and
// says whether its entry is marked as dead.
func LeafHeapTIDs(p storage.Page, fn func(tid storage.ItemPointer, dead bool)) error {
	if len(p) < storage.BlockSize || storage.MustHeader(p).Upper() == 0 {
		return nil
	}
	if op := readOpaque(p); !op.IsLeaf() || op.IsDeleted() || op.IsHalfDead() {
		return nil
	}
	count, err := PGDataItemCount(p)
	if err != nil {
		return err
	}
	for slot := uint16(1); int(slot) <= count; slot++ {
		dead, err := pgItemIsDead(p, slot)
		if err != nil {
			return err
		}
		raw, err := pgGetItemRawAllowDeadNoCopy(p, slot)
		if err != nil {
			return err
		}
		if !BTreeTupleIsPosting(raw) {
			fn(PGIndexTupleTID(raw), dead)
			continue
		}
		off := BTreeTupleGetPostingOffset(raw)
		for range BTreeTupleGetNPosting(raw) {
			if off+6 > len(raw) {
				break
			}
			fn(PGItemPointerAt(raw[off:off+6]), dead)
			off += 6
		}
	}
	return nil
}
