package nbtree

import (
	"slices"
	"sync"

	"github.com/goopg/goopg/internal/storage"
)

// ParallelScan is the position that the participants of a parallel index scan
// share (BTParallelScanDescData). A participant that wants a page takes the
// position for itself (_bt_parallel_seize), reads the links of the page and
// passes the position on (_bt_parallel_release) before it looks at the entries.
//
// So one participant alone reads each page, and the page after it is the
// neighbour that it had then. The new right half of a page that splits later has
// entries that were read on that page; nobody goes there. Participants that walk
// the pages each for itself and only claim them, as goopg had it, find that half
// unclaimed and return its rows a second time.
//
// All cursors that share it have the same bounds and the same direction.
type ParallelScan struct {
	mu      sync.Mutex
	started bool
	done    bool
	// next is the page after last, the one that was read last. A backward scan
	// has to validate it (lockAndValidateLeft).
	next, last storage.BlockNumber
	pages      uint64
	// lo is where a forward scan starts, or where Jump has sent it to.
	lo          []byte
	loExclusive bool
}

// Pages returns the number of pages that the participants have read.
func (s *ParallelScan) Pages() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pages
}

// finish says that no page after those read has entries of the scan
// (_bt_parallel_done).
func (s *ParallelScan) finish() {
	s.mu.Lock()
	s.done = true
	s.mu.Unlock()
}

// took records that the page blk is read by the caller, who has mu.
func (s *ParallelScan) took(blk, next storage.BlockNumber) {
	s.last, s.next = blk, next
	s.done = next == storage.InvalidBlockNumber
	s.pages++
}

// seize returns the next page of a forward scan, pinned and latched, or nil if
// there is none.
func (c *ScanCursor) seize() (*storage.Slot, storage.BlockNumber, error) {
	s := c.shared
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil, storage.InvalidBlockNumber, nil
	}
	if !s.started {
		c.bt.countSearch()
		start, err := c.bt.descendToLowerBound(c.lo, c.loExclusive)
		if err != nil {
			return nil, storage.InvalidBlockNumber, err
		}
		s.started, s.next, s.lo, s.loExclusive = true, start, c.lo, c.loExclusive
	}
	c.lo, c.loExclusive = s.lo, s.loExclusive
	for cur := s.next; cur != storage.InvalidBlockNumber; {
		slot, err := c.bt.pinR(cur)
		if err != nil {
			return nil, storage.InvalidBlockNumber, err
		}
		op := readOpaque(slot.Page())
		if op.isUnlinked() || c.lo != nil && lowerBoundPastPage(c.bt.format(), slot.Page(), c.lo, c.loExclusive) {
			c.bt.unpinR(slot)
			cur = op.Next
			continue
		}
		s.took(cur, op.Next)
		return slot, cur, nil
	}
	s.done = true
	return nil, storage.InvalidBlockNumber, nil
}

// nextShared is Next for a participant of a parallel scan.
func (c *ScanCursor) nextShared(fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) (bool, error) {
	slot, cur, err := c.seize()
	if slot == nil {
		return false, err
	}
	declined := false
	c.page, c.skip, c.read = slot.Page(), 0, cur
	stop, err := c.bt.scanLeafItems(slot, cur, c.lo, c.hi, c.loExclusive, c.hiExclusive, &c.skip, func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error) {
		more, ferr := fn(key, ptr, pos)
		declined = declined || !more
		return more, ferr
	})
	c.page = nil
	c.bt.unpinR(slot)
	if err != nil {
		return false, err
	}
	// A participant that wants no more leaves the rest to the others.
	if stop && !declined {
		c.shared.finish()
	}
	return true, nil
}

// Shared reports whether c is a participant's cursor of a parallel scan.
func (c *ScanCursor) Shared() bool { return c.shared != nil }

// Jump sends a parallel scan to lo, which must be past the entries that c has
// read, if no other participant has gone on from that page in the meantime
// (_bt_parallel_primscan_schedule). Without it the scan reads the pages between.
func (c *ScanCursor) Jump(lo []byte, loExclusive bool) error {
	s := c.shared
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done || s.last != c.read {
		return nil
	}
	c.bt.countSearch()
	start, err := c.bt.descendToLowerBound(lo, loExclusive)
	if err != nil {
		return err
	}
	s.next, s.lo, s.loExclusive = start, slices.Clone(lo), loExclusive // others read it
	return nil
}

// nextShared is Next for a participant of a parallel scan: a page is passed on
// with its left link and itself, by which the next one is validated.
func (c *ReverseScanCursor) nextShared(fn func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error)) (bool, error) {
	slot, cur, err := c.seize()
	if slot == nil {
		return false, err
	}
	declined := false
	stop, err := c.bt.scanLeafItemsReverse(slot, cur, c.lo, c.hi, c.loExclusive, c.hiExclusive, func(key []byte, ptr storage.ItemPointer, pos ScanPos) (bool, error) {
		more, ferr := fn(key, ptr, pos)
		declined = declined || !more
		return more, ferr
	})
	c.bt.unpinR(slot)
	if err != nil {
		return false, err
	}
	if stop && !declined {
		c.shared.finish()
	}
	return true, nil
}

func (c *ReverseScanCursor) seize() (*storage.Slot, storage.BlockNumber, error) {
	s := c.shared
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil, storage.InvalidBlockNumber, nil
	}
	if !s.started {
		if err := c.descend(); err != nil {
			return nil, storage.InvalidBlockNumber, err
		}
		s.started = true
	} else {
		c.stepLeft(s.next, s.last)
	}
	slot, cur, prev, err := c.pinNext()
	if slot == nil {
		s.done = true
		return nil, storage.InvalidBlockNumber, err
	}
	s.took(cur, prev)
	return slot, cur, nil
}
