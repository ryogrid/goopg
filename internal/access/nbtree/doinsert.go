package nbtree

import (
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/storage"
)

// DuplicateChecker says what a unique index does with an entry of the same key.
type DuplicateChecker interface {
	// Conflicts reports that the heap row at ptr, or a later version of it on its
	// page, keeps the key from being inserted now. The caller holds the latch of a
	// leaf page, so it must not wait for a transaction.
	Conflicts(ptr storage.ItemPointer) (bool, error)
}

// UniqueCheck is IndexUniqueCheck (genam.h).
type UniqueCheck int

const (
	// UniqueYes inserts the entry only without a conflict.
	UniqueYes UniqueCheck = iota
	// UniquePartial inserts it anyway: the caller looks at the conflict later.
	UniquePartial
)

var errNeedsSplit = errors.New("btree: insert needs split")

// Insert places (key, ptr) into the leaf where it belongs, splitting
// pages on the way up if needed.
func (bt *BTree) Insert(key []byte, ptr storage.ItemPointer) error {
	_, err := bt.doInsert(key, ptr, nil, UniquePartial)
	return err
}

// InsertUnique is Insert for a unique index. dup is asked about each entry with the
// same key; conflict is its answer. As in _bt_doinsert the leaf where the first such
// entry would be stays latched from the check to the insertion, and all inserters of
// a key begin there, so none misses the entry of another. A key with a NULL is not
// checked, unless Options.NullsNotDistinct is set.
func (bt *BTree) InsertUnique(key []byte, ptr storage.ItemPointer, dup DuplicateChecker, mode UniqueCheck) (conflict bool, err error) {
	if !bt.nullsNotDistinct && bt.format().keyHasNull(key) {
		dup = nil
	}
	return bt.doInsert(key, ptr, dup, mode)
}

// doInsert is _bt_doinsert. No tree-wide lock is taken (M0122-0010 gap 8): the page
// latches alone order concurrent inserts and splits. A split keeps its left page
// latched through the parent insert (child before parent), re-finds the parent by
// downlink (getStackBuf), and lifts a new root with both halves latched; vacuum
// latches in the same order and re-finds the parent the same way.
func (bt *BTree) doInsert(key []byte, ptr storage.ItemPointer, dup DuplicateChecker, mode UniqueCheck) (conflict bool, err error) {
	bt.stats.inserts.Add(1) // M0055-0001
	f := bt.format()
	it := item{ptr: ptr, key: key}
	raw := f.marshal(it) // a copy
	if f.tupleKeys() {
		it.key = raw
	} else {
		it.key = append([]byte(nil), key...)
	}

	// _bt_findinsertloc's 1/3-of-a-page restriction. The LEAF bound is the tighter
	// one: it leaves room for the tiebreaker heap TID _bt_truncate may append to a
	// separator derived from this row, which is what makes the split path's pivot
	// check and the bulk loader's separator reserve sound.
	if err := CheckPGBTThirdPage(true, MaxAlign(f.bodySize(it.key))); err != nil {
		return false, err
	}

	// The search for duplicates begins at the first entry with the key whatever its
	// heap TID (a scan key without scantid): the zero TID sorts before all others.
	search := it.key
	if dup != nil && f.tupleKeys() {
		search = append([]byte(nil), raw...)
		PutPGItemPointer(search, storage.ItemPointer{})
	}

	held := wlatch{bt: bt}
	defer held.release()
	for useCache := true; ; useCache = false {
		var path []storage.BlockNumber
		blk, cached := storage.BlockNumber(0), false
		if useCache {
			blk, cached = bt.latchCachedRightmost(&held, search, it)
		}
		if !cached {
			if blk, path, err = bt.latchLeaf(&held, search, dup != nil); err != nil {
				return false, err
			}
		}
		at := -1
		if dup != nil {
			if conflict, at, err = bt.checkUnique(held.s.Page(), search, dup); err != nil {
				return false, err
			}
			if conflict && mode == UniqueYes {
				return true, nil
			}
			// Many versions of a row can take more than a page.
			from := blk
			if blk, err = bt.stepRight(&held, blk, path, it.key); err != nil {
				return false, err
			}
			if blk != from {
				at = -1
			}
		}
		p := held.s.Page()
		if op := readOpaque(p); !op.IsLeaf() {
			return false, fmt.Errorf("btree: block %d of %+v is not a leaf", blk, bt.rel)
		} else if bt.panicBeforeLeafWrite == nil && !bt.DebugVerifyFastPathInserts && f.pageHasSpaceFor(p, it) {
			if at < 0 {
				if at, err = f.lowerBound(p, it.key); err != nil {
					return false, err
				}
			}
			if where, ierr := insertItemAt(f, p, at, it, raw); ierr == nil {
				if op.Next == storage.InvalidBlockNumber {
					bt.rightmostLeafBlk.Store(uint64(blk))
				}
				return conflict, bt.logInsert(held.s, blk, where, it, raw)
			}
			// pageHasSpaceFor and the page disagree, or the page has to be
			// rewritten (errPostingNeedsRewrite).
		}
		if cached {
			// The way to a split's parents is not known.
			held.release()
			continue
		}
		bt.stats.splits.Add(1) // M0055-0001: inserts that find no room on the leaf
		var none wlatch
		return conflict, bt.insertLatched(&held, &none, blk, path, it, storage.InvalidBlockNumber)
	}
}

// latchCachedRightmost latches the leaf that was the rightmost one at the last insert,
// if it still is, has room for it, and search belongs there. As _bt_search_insert does,
// it forgets the page otherwise, and does not wait for another backend.
func (bt *BTree) latchCachedRightmost(held *wlatch, search []byte, it item) (storage.BlockNumber, bool) {
	blk := storage.BlockNumber(bt.rightmostLeafBlk.Load())
	if blk == 0 {
		return 0, false
	}
	s, err := bt.pool.Pin(storage.BufferTag{Rel: bt.rel, Block: blk})
	if err == nil {
		if s.TryLock() {
			bt.recordContentMuLock(blk, s.Page())
			held.hold(s)
			if bt.belongsOnRightmost(s.Page(), search, it) {
				return blk, true
			}
			held.release()
		} else {
			bt.pool.Unpin(s)
		}
	}
	bt.rightmostLeafBlk.Store(0)
	return 0, false
}

func (bt *BTree) belongsOnRightmost(p storage.Page, search []byte, it item) bool {
	// A page that is being deleted, or has an unfinished split, is for the descent
	// to handle (review/260831-2 NB-5).
	op := readOpaque(p)
	if !op.IsLeaf() || op.Next != storage.InvalidBlockNumber || op.IsDeleted() || op.IsHalfDead() || op.HasIncompleteSplit() {
		return false
	}
	f := bt.format()
	if !f.pageHasSpaceFor(p, it) {
		return false
	}
	// An entry equal to the first one can have others on the page to the left.
	n, err := PGDataItemCount(p)
	if err != nil || n == 0 {
		return false
	}
	first, err := pgGetItemRawAllowDeadNoCopy(p, 1)
	if err != nil {
		return false
	}
	res, err := f.compareEntry(first, search)
	return err == nil && res < 0
}

// latchLeaf descends to the leaf where search belongs and latches it: the first such leaf
// with firstEqual, which matters in the blob format, where separators have no heap TID.
func (bt *BTree) latchLeaf(held *wlatch, search []byte, firstEqual bool) (blk storage.BlockNumber, path []storage.BlockNumber, err error) {
	if blk, path, err = bt.descendWith(search, true, false, true, false, firstEqual); err != nil {
		return 0, nil, err
	}
	s, err := bt.pinW(blk)
	if err != nil {
		return 0, nil, err
	}
	held.hold(s)
	blk, err = bt.stepRight(held, blk, path, search)
	return blk, path, err
}

// stepRight goes from the latched leaf blk to the one where key belongs, if a split or
// a deletion has moved its range, or if equal entries fill the leaf. It keeps the page
// it comes from latched until it has the next (_bt_stepright), so that another inserter
// of the key cannot pass.
func (bt *BTree) stepRight(held *wlatch, blk storage.BlockNumber, path []storage.BlockNumber, key []byte) (storage.BlockNumber, error) {
	left := wlatch{bt: bt}
	defer left.release()
	for {
		p := held.s.Page()
		op := readOpaque(p)
		if op.HasIncompleteSplit() {
			held.release()
			if err := bt.finishSplit(blk, path); err != nil {
				return 0, err
			}
			s, err := bt.pinW(blk)
			if err != nil {
				return 0, err
			}
			held.hold(s)
			continue
		}
		if !op.isUnlinked() { // else _bt_moveright's P_IGNORE arm
			left.release()
			if !itemOvershootsHighKey(bt.format(), p, op, key) {
				return blk, nil
			}
		}
		if op.Next == storage.InvalidBlockNumber {
			return 0, errFellOffEnd
		}
		s, err := bt.pinW(op.Next)
		if err != nil {
			return 0, err
		}
		if left.s == nil {
			left.hold(held.take())
		} else {
			held.release()
		}
		held.hold(s)
		blk = op.Next
	}
}

// checkUnique is _bt_check_unique for the latched leaf p, where the first entry with
// the key of search would be. at is where an entry with that key goes on the page, or
// -1 if there are such entries already.
func (bt *BTree) checkUnique(p storage.Page, search []byte, dup DuplicateChecker) (conflict bool, at int, err error) {
	f := bt.format()
	first, err := f.lowerBound(p, search)
	if err != nil {
		return false, 0, err
	}
	at = first
	right := storage.Page(nil)
	var pinned *storage.Slot
	defer func() {
		if pinned != nil {
			bt.unpinR(pinned)
		}
	}()
	for {
		n, err := PGDataItemCount(p)
		if err != nil {
			return false, 0, err
		}
		for i := first; i < n; i++ {
			raw, err := pgGetItemRawAllowDeadNoCopy(p, uint16(i+1))
			if err != nil {
				return false, 0, err
			}
			if same, err := f.sameKey(raw, search); err != nil || !same {
				return false, at, err
			}
			at = -1
			if dead, err := pgItemIsDead(p, uint16(i+1)); err != nil {
				return false, 0, err
			} else if dead {
				continue
			}
			if conflict, err := f.anyConflict(raw, dup); err != nil || conflict {
				return conflict, at, err
			}
		}
		// An entry with the key can be on the next page only if the high key has
		// the key too.
		op := readOpaque(p)
		if op.Next == storage.InvalidBlockNumber {
			return false, at, nil
		}
		if hk, ok, err := f.pageHighKeyNoCopy(p); err != nil || !ok {
			return false, at, err
		} else if f.compareKeyAttrs(hk, search) != 0 {
			return false, at, nil
		}
		for next := op.Next; ; {
			s, err := bt.pinR(next)
			if err != nil {
				return false, 0, err
			}
			if pinned != nil {
				bt.unpinR(pinned)
			}
			pinned, right = s, s.Page()
			if op := readOpaque(right); !op.isUnlinked() {
				break
			} else if next = op.Next; next == storage.InvalidBlockNumber {
				return false, 0, errFellOffEnd
			}
		}
		p, first = right, 0
	}
}

// anyConflict asks dup about each heap TID of an entry.
func (f indexFormat) anyConflict(raw []byte, dup DuplicateChecker) (bool, error) {
	if !isPostingRaw(raw) {
		it, err := f.parseNoCopy(raw)
		if err != nil {
			return false, err
		}
		return dup.Conflicts(it.ptr)
	}
	start, n, err := postingBounds(raw)
	for i := 0; i < n && err == nil; i++ {
		conflict, cerr := dup.Conflicts(PGItemPointerAt(raw[start+i*SizeOfItemPointerData:]))
		if cerr != nil || conflict {
			return conflict, cerr
		}
	}
	return false, err
}

// lowerBound is _bt_binsrch_insert: the 0-based index of the first data item of p that
// does not sort before key. It compares on the page. A dead item keeps its key and
// place.
func (f indexFormat) lowerBound(p storage.Page, key []byte) (int, error) {
	n, err := PGDataItemCount(p)
	if err != nil {
		return 0, err
	}
	pp, err := newPageProbe(p)
	if err != nil {
		return 0, err
	}
	low, high := 0, n
	for low < high {
		mid := int(uint(low+high) >> 1)
		raw, err := pp.rawAllowDead(uint16(mid + 1))
		if err != nil {
			return 0, err
		}
		res, err := f.compareEntry(raw, key)
		if err != nil {
			return 0, err
		}
		if res < 0 {
			low = mid + 1
		} else {
			high = mid
		}
	}
	return low, nil
}

// compareEntry orders an item of a page and a key. A posting list has the place of its
// first heap TID.
func (f indexFormat) compareEntry(raw, key []byte) (int, error) {
	if f.tupleKeys() && !isPostingRaw(raw) {
		if !probeTupleOK(raw) {
			return 0, fmt.Errorf("btree: malformed index tuple of %d bytes", len(raw))
		}
		return f.compare(raw, key), nil
	}
	if !isPostingRaw(raw) {
		it, err := f.parseNoCopy(raw)
		return f.compare(it.key, key), err
	}
	first, _, err := f.parsePostingRaw(raw)
	return f.compare(first, key), err
}

// sameKey reports that an item of a leaf has the key attributes of key.
func (f indexFormat) sameKey(raw, key []byte) (bool, error) {
	switch {
	case isPostingRaw(raw):
		k, _, err := f.parsePostingRaw(raw)
		return f.compareKeyAttrs(k, key) == 0, err
	case f.tupleKeys():
		return f.compareKeyAttrs(raw, key) == 0, nil
	}
	it, err := f.parseNoCopy(raw)
	return f.compareKeyAttrs(it.key, key) == 0, err
}

// keyHasNull is BTScanInsert's anynullkeys. The blob format has no key for a NULL.
func (f indexFormat) keyHasNull(key []byte) bool {
	if !f.tupleKeys() || len(key) < SizeOfIndexTupleData || pgTInfo(key)&IndexNullMask == 0 {
		return false
	}
	for i := range f.desc.NKeyAtts() {
		if key[SizeOfIndexTupleData+i/8]&(1<<uint(i%8)) == 0 {
			return true
		}
	}
	return false
}
