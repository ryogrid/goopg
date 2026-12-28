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

// toastIDs has the TOAST relations whose chunk_ids the counter is past:
// storage.RelFileNode -> *atomic.Bool.
var toastIDs sync.Map

// toastNewID returns a chunk_id that is not in use in the relation, as
// toast_save_datum does with GetNewOidWithIndex. The first value that a process
// stores in a relation moves the counter past the chunk_ids that are there. Doing
// it here and not when the server starts covers all databases, the promotion of a
// standby, and files copied from elsewhere.
func toastNewID(toast *toastFiles) (uint32, error) {
	v, ok := toastIDs.Load(toast.rel)
	if !ok {
		v, _ = toastIDs.LoadOrStore(toast.rel, new(atomic.Bool))
	}
	if passed := v.(*atomic.Bool); !passed.Load() {
		last, err := lastToastID(toast)
		if err != nil {
			return 0, err
		}
		for cur := toastOIDCounter.Load(); cur < int64(last); cur = toastOIDCounter.Load() {
			if toastOIDCounter.CompareAndSwap(cur, int64(last)) {
				break
			}
		}
		passed.Store(true)
	}
	for {
		n := toastOIDCounter.Add(1)
		id := uint32(n)
		if n <= math.MaxUint32 {
			return id, nil
		}
		// The counter has wrapped around.
		if used, err := toastIDUsed(toast, id); err != nil {
			return 0, err
		} else if id != 0 && !used {
			return id, nil
		}
	}
}

// lastToastID is the highest chunk_id in the index, live or dead.
func lastToastID(toast *toastFiles) (id uint32, err error) {
	err = toast.index.ScanFromEnd(func(key []byte, _ storage.ItemPointer) (bool, error) {
		id = binary.LittleEndian.Uint32(key[8:])
		return false, nil
	})
	return id, err
}

// toastIDUsed is toastrel_valueid_exists.
func toastIDUsed(toast *toastFiles, id uint32) (used bool, err error) {
	bound, err := toastKey(id, storage.ItemPointer{})
	if err != nil {
		return false, err
	}
	err = toast.index.RangeScan(bound, bound, func([]byte, storage.ItemPointer) (bool, error) {
		used = true
		return false, nil
	})
	return used, err
}

// scanToastChunks calls fn for every chunk in toastRel, visible or not. One whose
// key cannot be read belongs to no value that could be read: it is reported in
// the log.
func scanToastChunks(ctx *Context, toastRel storage.RelFileNode, fn func(tid storage.ItemPointer, id uint32, seq int32) error) error {
	pool := ctx.Pool
	// NBlocks would create the file.
	if !pool.Exists(toastRel) {
		return nil
	}
	nBlocks, err := pool.NBlocks(toastRel)
	if err != nil {
		return err
	}
	page := make(storage.Page, storage.BlockSize)
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		if err := checkInterrupts(ctx); err != nil {
			return err
		}
		if err := readPageCopy(ctx, toastRel, blk, page); err != nil {
			return err
		}
		if storage.IsNew(page) {
			continue
		}
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			return &ExecError{Code: "XX001", Message: fmt.Sprintf("invalid page in block %d of relation %d: %v", blk, toastRel.RelOid, err)}
		}
		for s := uint16(1); s <= uint16(count); s++ {
			tid := storage.ItemPointer{Block: blk, Offset: s}
			id, seq, _, err := toastChunk(page, s)
			if errors.Is(err, storage.ErrUnsupportedItem) {
				continue // not a tuple: unused, dead or redirected
			}
			if err != nil {
				slog.Warn("TOAST chunk without a readable key", "err", unreadableTuple(toastRel, tid, err))
				continue
			}
			if err := fn(tid, id, seq); err != nil {
				return err
			}
		}
	}
	return nil
}

// toastChunk reads a tuple of a TOAST relation. data is the varlena of the chunk_data.
func toastChunk(page storage.Page, slot uint16) (id uint32, seq int32, data []byte, err error) {
	t, err := storage.PageGetHeapTupleNoCopy(page, slot)
	if err != nil {
		return 0, 0, nil, err
	}
	if len(t.Data) < 8 || len(t.Bitmap) > 0 && t.Bitmap[0]&3 != 3 {
		return 0, 0, nil, errors.New("it has no chunk_id and chunk_seq")
	}
	return binary.LittleEndian.Uint32(t.Data), int32(binary.LittleEndian.Uint32(t.Data[4:])), t.Data[8:], nil
}
