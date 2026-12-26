package vacuum

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
)

// Rewrite copies a heap into a new file for VACUUM FULL and CLUSTER, with the
// versions that older snapshots still see and with the transactions that made
// them (heapam_relation_copy_for_cluster and rewriteheap.c).
type Rewrite struct {
	Pool      *storage.Pool
	Mgr       *transam.Manager
	MultiXact *multixact.Store
	Old       storage.RelFileNode
	Cutoffs   Cutoffs
	// Reserve is the space that stays free on each page (fillfactor).
	Reserve int
	// Order has the tuples in the order to write them in; nil is that of the heap.
	Order []storage.ItemPointer
	// Reform changes a tuple on the way, if set.
	Reform func(tup []byte) ([]byte, error)
	Delay  *Delay
	// Append adds a page to the new file.
	Append func(blk storage.BlockNumber, page storage.Page) error
}

// RewriteStats is what Rewrite.Run has done.
type RewriteStats struct {
	Live, RecentlyDead, Removed int
	OldPages, Pages             storage.BlockNumber
	// The oldest ids in the new file.
	FrozenXID storage.TransactionID
	MinMulti  multixact.MultiXactId
}

// chainKey names a version of a row by its xmin and its old place: the xmax and
// the t_ctid of the version before it.
type chainKey struct {
	xid storage.TransactionID
	tid storage.ItemPointer
}

type waitingTuple struct {
	tup []byte
	old storage.ItemPointer
}

type heapRewriter struct {
	*Rewrite
	freeze  freezer
	counter tupleCounter
	left    oldest
	stats   RewriteStats
	page    storage.Page
	tuples  int
	blk     storage.BlockNumber
	// waiting has the versions whose successor is not written yet, under its key.
	waiting map[chainKey]waitingTuple
	written map[chainKey]storage.ItemPointer
}

type tupleFate int

const (
	fateDead tupleFate = iota
	fateRecentlyDead
	fateLive
)

const (
	offCTID     = 12
	offInfomask = 18
)

// Run copies the heap.
func (r *Rewrite) Run() (RewriteStats, error) {
	w := &heapRewriter{Rewrite: r,
		freeze:  freezer{cut: r.Cutoffs, mxs: r.MultiXact, rel: r.Old, running: r.Mgr.IsXIDActive, committed: storage.XidCommitted},
		counter: tupleCounter{mxs: r.MultiXact, running: r.Mgr.IsXIDActive, committed: storage.XidCommitted},
		left:    oldest{r.Cutoffs.OldestXmin, r.Cutoffs.OldestMxact},
		page:    make(storage.Page, storage.BlockSize),
		waiting: map[chainKey]waitingTuple{}, written: map[chainKey]storage.ItemPointer{},
	}
	if err := storage.InitPage(w.page); err != nil {
		return w.stats, err
	}
	err := r.Scan(w.tuple)
	if err == nil {
		err = w.finish()
	}
	w.stats.FrozenXID, w.stats.MinMulti = w.left.xid, w.left.multi
	return w.stats, err
}

// Scan calls fn for each tuple of the old file, in the given order. fn must not
// keep the tuple.
func (r *Rewrite) Scan(fn func(tid storage.ItemPointer, tup []byte) error) error {
	page := make(storage.Page, storage.BlockSize)
	read := func(blk storage.BlockNumber) error {
		if r.Delay != nil {
			if err := r.Delay.Point(); err != nil {
				return err
			}
		}
		slot, err := r.Pool.Pin(storage.BufferTag{Rel: r.Old, Block: blk})
		if err != nil {
			return err
		}
		slot.RLock()
		copy(page, slot.Page())
		slot.RUnlock()
		r.Pool.Unpin(slot)
		return nil
	}
	if r.Order != nil {
		for i, tid := range r.Order {
			if i == 0 || tid.Block != r.Order[i-1].Block {
				if err := read(tid.Block); err != nil {
					return err
				}
			}
			item, err := storage.PageGetItemID(page, tid.Offset)
			if err != nil {
				return err
			}
			if err := fn(tid, page[item.Offset:int(item.Offset)+int(item.Length)]); err != nil {
				return err
			}
		}
		return nil
	}
	n, err := r.Pool.NBlocks(r.Old)
	if err != nil {
		return err
	}
	for blk := storage.BlockNumber(0); blk < n; blk++ {
		if err := read(blk); err != nil {
			return err
		}
		if storage.IsNew(page) {
			continue
		}
		if err := storage.EachNormalTuple(page, func(slot uint16, _ int, tup []byte) error {
			return fn(storage.ItemPointer{Block: blk, Offset: slot}, tup)
		}); err != nil {
			return err
		}
	}
	return nil
}

// Dead reports whether no transaction sees the tuple any more.
func (r *Rewrite) Dead(tup []byte) bool {
	c := tupleCounter{mxs: r.MultiXact, running: r.Mgr.IsXIDActive, committed: storage.XidCommitted}
	return c.fate(readHeader(tup), r.Cutoffs.OldestXmin) == fateDead
}

// fate is HeapTupleSatisfiesVacuum. What a running transaction has inserted is
// live and what it has deleted is not dead yet: that can only be our own.
func (c tupleCounter) fate(h header, horizon storage.TransactionID) tupleFate {
	if !h.xminFrozen() && h.infomask&storage.HeapXminCommitted == 0 && !c.running(h.xmin) && !c.didCommit(h.xmin) {
		return fateDead
	}
	x := c.deleter(h)
	switch {
	case x == storage.InvalidTransactionID:
		return fateLive
	case c.running(x):
		return fateRecentlyDead
	case !c.didCommit(x):
		return fateLive
	case storage.XIDPrecedes(x, horizon):
		return fateDead
	}
	return fateRecentlyDead
}

// tuple is rewrite_heap_tuple, or rewrite_heap_dead_tuple.
func (w *heapRewriter) tuple(tid storage.ItemPointer, old []byte) error {
	h := readHeader(old)
	fate := w.counter.fate(h, w.Cutoffs.OldestXmin)
	switch fate {
	case fateDead:
		w.stats.Removed++
		// The version before it can only have been kept because transactions do
		// not end in the order of their xids. Nobody sees that one either.
		key := chainKey{h.xmin, tid}
		if _, ok := w.waiting[key]; ok {
			delete(w.waiting, key)
			w.stats.Removed++
			w.stats.RecentlyDead--
		}
		return nil
	case fateRecentlyDead:
		w.stats.RecentlyDead++
	default:
		w.stats.Live++
	}

	tup := append([]byte(nil), old...)
	if w.Reform != nil {
		var err error
		if tup, err = w.Reform(tup); err != nil {
			return err
		}
	}
	plan := tupleFreeze{xmax: uint32(h.xmax), infomask2: h.infomask2 &^ (storage.HeapHotUpdated | storage.HeapOnlyTuple), infomask: h.infomask}
	if _, err := w.freeze.prepare(h, &plan, &w.left); err != nil {
		return err
	}
	le := binary.LittleEndian
	le.PutUint32(tup[4:], plan.xmax)
	// The number of attributes is that of the new tuple.
	attrs := le.Uint16(tup[offInfomask:]) & storage.HeapNattsMask
	le.PutUint16(tup[offInfomask:], plan.infomask2&^storage.HeapNattsMask|attrs)
	const shape = storage.HeapHasNull | storage.HeapHasVarWidth | storage.HeapHasExternal
	le.PutUint16(tup[offInfomask+2:], plan.infomask&^shape|le.Uint16(tup[offInfomask+2:])&shape)

	next := getCTID(old)
	// A row that went to another partition has no next version here.
	if x := w.counter.deleter(h); fate == fateRecentlyDead && next != tid && !storage.IsMovedToAnotherPartition(next) {
		key := chainKey{x, next}
		to, ok := w.written[key]
		if !ok {
			w.waiting[key] = waitingTuple{tup, tid}
			return nil
		}
		delete(w.written, key)
		return w.write(tup, tid, to)
	}
	return w.write(tup, tid, storage.ItemPointer{})
}

// write puts the tuple into the new file and then the versions before it that
// waited for its place. next is its t_ctid, or zero for its own place.
func (w *heapRewriter) write(tup []byte, old, next storage.ItemPointer) error {
	for {
		tid, err := w.insert(tup, next)
		if err != nil {
			return err
		}
		h := readHeader(tup)
		if h.xminFrozen() || storage.XIDPrecedes(h.xmin, w.Cutoffs.OldestXmin) {
			return nil // nobody keeps a version before it
		}
		key := chainKey{h.xmin, old}
		before, ok := w.waiting[key]
		if !ok {
			w.written[key] = tid
			return nil
		}
		delete(w.waiting, key)
		tup, old, next = before.tup, before.old, tid
	}
}

// insert is raw_heap_insert.
func (w *heapRewriter) insert(tup []byte, next storage.ItemPointer) (storage.ItemPointer, error) {
	size := (len(tup) + 7) &^ 7
	if size > storage.MaxHeapTupleSize {
		return storage.ItemPointer{}, fmt.Errorf("row is too big: size %d, maximum size %d", size, storage.MaxHeapTupleSize)
	}
	if w.tuples > 0 && size+w.Reserve > storage.PageGetHeapFreeSpace(w.page) {
		if err := w.flush(); err != nil {
			return storage.ItemPointer{}, err
		}
	}
	tid := storage.ItemPointer{Block: w.blk, Offset: uint16(w.tuples + 1)}
	if next == (storage.ItemPointer{}) {
		next = tid
	}
	putCTID(tup, next)
	slot, err := storage.PageAddItemRaw(w.page, tup)
	if err != nil {
		return tid, err
	}
	if slot != tid.Offset {
		return tid, fmt.Errorf("failed to add tuple")
	}
	w.tuples++
	return tid, nil
}

func (w *heapRewriter) flush() error {
	if err := w.Append(w.blk, w.page); err != nil {
		return err
	}
	w.blk++
	w.tuples = 0
	clear(w.page)
	return storage.InitPage(w.page)
}

// finish writes the versions whose successor is not there: its insert was rolled
// back, or it is gone.
func (w *heapRewriter) finish() error {
	for _, t := range w.waiting {
		if _, err := w.insert(t.tup, storage.ItemPointer{}); err != nil {
			return err
		}
	}
	if w.tuples > 0 {
		if err := w.flush(); err != nil {
			return err
		}
	}
	w.stats.Pages = w.blk
	var err error
	w.stats.OldPages, err = w.Pool.NBlocks(w.Old)
	return err
}

func getCTID(tup []byte) storage.ItemPointer {
	le := binary.LittleEndian
	return storage.ItemPointer{Block: storage.BlockNumber(uint32(le.Uint16(tup[offCTID:]))<<16 | uint32(le.Uint16(tup[offCTID+2:]))), Offset: le.Uint16(tup[offCTID+4:])}
}

func putCTID(tup []byte, tid storage.ItemPointer) {
	le := binary.LittleEndian
	le.PutUint16(tup[offCTID:], uint16(uint32(tid.Block)>>16))
	le.PutUint16(tup[offCTID+2:], uint16(tid.Block))
	le.PutUint16(tup[offCTID+4:], tid.Offset)
}
