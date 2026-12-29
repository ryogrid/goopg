package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/storage"
)

// fetchToastSlice is heap_fetch_toast_slice: it appends length bytes, from offset
// on, of those that are stored for ptr to result.
func fetchToastSlice(ctx *Context, mainRel storage.RelFileNode, ptr varatt.Pointer, offset, length int, result []byte) ([]byte, error) {
	id, size := ptr.ValueID, ptr.Size()
	if length == 0 {
		return result, nil
	}
	toast, err := ctx.openToast(mainRel)
	if err != nil {
		return nil, err
	}
	corrupted := func(format string, args ...any) error {
		return &ExecError{Code: "XX001", Message: fmt.Sprintf(format, args...) +
			fmt.Sprintf(" for toast value %d in %s", id, toastRelationName(ctx, toast.rel))}
	}
	last := (size - 1) / ToastMaxChunkSize
	start, end := offset/ToastMaxChunkSize, (offset+length-1)/ToastMaxChunkSize
	low, err := toastKey(id, storage.ItemPointer{}, int32(start))
	if err != nil {
		return nil, err
	}
	high, err := toastKey(id, storage.ItemPointer{})
	if err != nil {
		return nil, err
	}
	type entry struct {
		tid storage.ItemPointer
		seq int32
	}
	var few [8]entry
	entries := few[:0]
	err = toast.index.RangeScan(low, high, func(key []byte, tid storage.ItemPointer) (bool, error) {
		seq := toastKeySeq(key)
		if int(seq) > end {
			return false, nil
		}
		entries = append(entries, entry{tid, seq})
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	result = slices.Grow(result, length)
	next := start
	var slot *storage.Slot
	var block storage.BlockNumber
	release := func() {
		if slot != nil {
			slot.RUnlock()
			ctx.Pool.Unpin(slot)
			slot = nil
		}
	}
	defer release()
	for i, e := range entries {
		if i&63 == 63 {
			release()
			if err := checkInterrupts(ctx); err != nil {
				return nil, err
			}
		}
		if slot == nil || block != e.tid.Block {
			release()
			if slot, err = ctx.Pool.Pin(storage.BufferTag{Rel: toast.rel, Block: e.tid.Block}); err != nil {
				return nil, err
			}
			slot.RLock()
			block = e.tid.Block
		}
		chunk, ok, err := visibleToastChunk(ctx, slot.Page(), e.tid.Offset, id, e.seq)
		if err != nil {
			return nil, unreadableTuple(toast.rel, e.tid, err)
		}
		if !ok {
			continue // an entry that VACUUM has yet to remove
		}
		if int(e.seq) != next {
			return nil, corrupted("unexpected chunk number %d (expected %d)", e.seq, next)
		}
		want := ToastMaxChunkSize
		if next == last {
			want = size - last*ToastMaxChunkSize
		}
		if len(chunk) != want {
			return nil, corrupted("unexpected chunk size %d (expected %d) in chunk %d of %d", len(chunk), want, next, last+1)
		}
		if next == end {
			chunk = chunk[:offset+length-end*ToastMaxChunkSize]
		}
		if next == start {
			chunk = chunk[offset-start*ToastMaxChunkSize:]
		}
		result = append(result, chunk...)
		next++
	}
	if next != end+1 {
		return nil, corrupted("missing chunk number %d", next)
	}
	return result, nil
}

// visibleToastChunk returns the data of the chunk in a line of page if it is
// visible to SnapshotToast (HeapTupleSatisfiesToast): the row that names the value
// is visible, so only a chunk that was never there is not.
func visibleToastChunk(ctx *Context, page storage.Page, line uint16, id uint32, seq int32) ([]byte, bool, error) {
	t, err := storage.PageGetHeapTupleNoCopy(page, line)
	if err != nil {
		return nil, false, nil // the line is dead or unused
	}
	h := &t.Header
	if h.Infomask&storage.HeapXminCommitted == 0 && (h.Infomask&storage.HeapXminInvalid != 0 || h.Xmin == storage.InvalidTransactionID) {
		return nil, false, nil
	}
	gotID, gotSeq, data, err := toastChunk(page, line)
	if err != nil {
		return nil, false, err
	}
	if gotID != id || gotSeq != seq {
		return nil, false, nil
	}
	chunk, _, err := decodePhysicalPGVarlena(data)
	return chunk, err == nil, err
}

// toastRelationName is the name of the TOAST relation with the file rel.
func toastRelationName(ctx *Context, rel storage.RelFileNode) string {
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if t, ok := im.ToastParentTable(im.RelidByRelfilenumber(rel), rel.DBOid); ok {
			name, _ := im.ToastRelNames(t)
			return name
		}
	}
	return fmt.Sprintf("pg_toast_%d", rel.RelOid-toastRelOIDOffset)
}
