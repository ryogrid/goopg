package executor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// toastOIDCounter gives the chunk_ids of new TOAST values. It is one for all
// databases, starts at 0 in each process and is not stored: toastNewID sees to
// it that no value gets the chunk_id of one that is already in the relation.
// Two values with one chunk_id are read as one, without an error.
var toastOIDCounter atomic.Int64

// toastIDs holds what this process knows about the chunk_ids in the TOAST
// relations that it has written to: storage.RelFileNode -> *toastRelIDs.
var toastIDs sync.Map

type toastRelIDs struct {
	passed atomic.Bool // the counter is past all chunk_ids of the relation
	mu     sync.Mutex  // for the scans and used
	used   toastIDSet  // from the wraparound of the counter on
}

// toastNewID returns a chunk_id that is not in use in toastRel, as
// toast_save_datum does with GetNewOidWithIndex. There is no index on chunk_id
// here. So the first value that a process stores in a relation moves the
// counter past the chunk_ids that are there, which takes one scan. Doing it
// here and not when the server starts covers all databases, the promotion of a
// standby, and files copied from elsewhere.
func toastNewID(ctx *Context, toastRel storage.RelFileNode) (uint32, error) {
	v, ok := toastIDs.Load(toastRel)
	if !ok {
		v, _ = toastIDs.LoadOrStore(toastRel, &toastRelIDs{})
	}
	ids := v.(*toastRelIDs)
	if !ids.passed.Load() {
		if err := ids.pass(ctx, toastRel); err != nil {
			return 0, err
		}
	}
	n := toastOIDCounter.Add(1)
	if n <= math.MaxUint32 {
		return uint32(n), nil
	}
	return ids.unused(ctx, toastRel, n)
}

func (ids *toastRelIDs) pass(ctx *Context, toastRel storage.RelFileNode) error {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	if ids.passed.Load() {
		return nil
	}
	var last uint32
	if err := scanToastIDs(ctx, toastRel, func(id uint32) { last = max(last, id) }); err != nil {
		return err
	}
	for cur := toastOIDCounter.Load(); cur < int64(last); cur = toastOIDCounter.Load() {
		if toastOIDCounter.CompareAndSwap(cur, int64(last)) {
			break
		}
	}
	ids.passed.Store(true)
	return nil
}

// unused is for a counter n that has wrapped around: it looks each chunk_id up
// in the set of those in use.
func (ids *toastRelIDs) unused(ctx *Context, toastRel storage.RelFileNode, n int64) (uint32, error) {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	if ids.used == nil {
		used := toastIDSet{}
		if err := scanToastIDs(ctx, toastRel, func(id uint32) { used.add(id) }); err != nil {
			return 0, err
		}
		ids.used = used
	}
	for {
		if id := uint32(n); id != 0 && ids.used.add(id) {
			return id, nil
		}
		n = toastOIDCounter.Add(1)
	}
}

// toastIDSet is a set of chunk_ids: a bitmap for each 65536 of them.
type toastIDSet map[uint16]*[1024]uint64

// add reports whether id is new in the set.
func (s toastIDSet) add(id uint32) bool {
	part := s[uint16(id>>16)]
	if part == nil {
		part = new([1024]uint64)
		s[uint16(id>>16)] = part
	}
	word, bit := &part[id>>6&1023], uint64(1)<<(id&63)
	isNew := *word&bit == 0
	*word |= bit
	return isNew
}

// scanToastIDs calls fn for the chunk_id of every tuple in toastRel, visible or
// not. Only the chunk_id is read, so a chunk with damaged data counts, too. One
// whose chunk_id cannot be read belongs to no value that could be mixed up: it
// is reported in the log.
func scanToastIDs(ctx *Context, toastRel storage.RelFileNode, fn func(id uint32)) error {
	pool := ctx.Pool
	// NBlocks would create the file.
	if !pool.Exists(toastRel) {
		return nil
	}
	nBlocks, err := pool.NBlocks(toastRel)
	if err != nil {
		return err
	}
	readPage := func(blk storage.BlockNumber) error {
		slot, err := pool.Pin(storage.BufferTag{Rel: toastRel, Block: blk})
		if err != nil {
			return err
		}
		defer pool.Unpin(slot)
		slot.RLock()
		defer slot.RUnlock()
		page := slot.Page()
		if storage.IsNew(page) {
			return nil
		}
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			return &ExecError{Code: "XX001", Message: fmt.Sprintf("invalid page in block %d of relation %d: %v", blk, toastRel.RelOid, err)}
		}
		for s := uint16(1); s <= uint16(count); s++ {
			id, err := toastChunkID(page, s)
			if errors.Is(err, storage.ErrUnsupportedItem) {
				continue // not a tuple: unused, dead or redirected
			}
			if err != nil {
				slog.Warn("TOAST chunk without a readable chunk_id", "err", unreadableTuple(toastRel, storage.ItemPointer{Block: blk, Offset: s}, err))
				continue
			}
			fn(id)
		}
		return nil
	}
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		if err := checkInterrupts(ctx); err != nil {
			return err
		}
		if err := readPage(blk); err != nil {
			return err
		}
	}
	return nil
}

// toastChunkID reads the first column of a tuple of a TOAST table.
func toastChunkID(page storage.Page, slot uint16) (uint32, error) {
	t, err := storage.PageGetHeapTupleNoCopy(page, slot)
	if err != nil {
		return 0, err
	}
	if len(t.Data) < 4 || len(t.Bitmap) > 0 && t.Bitmap[0]&1 == 0 {
		return 0, errors.New("it has no chunk_id")
	}
	return binary.LittleEndian.Uint32(t.Data), nil
}
