package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// externalValues are the pointers in a tuple to values out of line.
func externalValues(ctx *Context, cols []catalog.Column, tup *storage.HeapTuple) ([]varatt.Pointer, error) {
	if tup.Header.Infomask&storage.HeapHasExternal == 0 {
		return nil, nil
	}
	var out []varatt.Pointer
	var row Row
	info, off := ctx.allColTypes(cols), 0
	natts := min(len(cols), int(tup.Header.Infomask2&0x07FF))
	for i := range natts {
		if len(tup.Bitmap) > 0 && tup.Bitmap[i/8]>>(i%8)&1 == 0 {
			continue
		}
		ci := &info[i]
		off = catalog.AttAlignPointer(tup.Data, off, ci.align, ci.isVarlena)
		if off >= len(tup.Data) {
			break
		}
		if ci.isVarlena && varatt.IsExternal(tup.Data[off:]) {
			ptr, err := varatt.ParsePointer(tup.Data[off:])
			if err != nil {
				return nil, &ExecError{Code: "XX001", Message: err.Error()}
			}
			out = append(out, ptr)
			off += varatt.PointerSize
			continue
		}
		if size, ok := skipAttrLen(ci, tup.Data[off:]); ok {
			off += size
			continue
		}
		if row == nil {
			row = make(Row, len(cols))
		}
		var err error
		if off, err = decodeRowRangeInfo(row, cols, info, tup.Data, tup.Bitmap, natts, nil, array.OutputStyle{}, i, i+1, off); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// toastDeleteReplaced deletes the values of a deleted version of a row of rel, old,
// except those that new, the version after it, still has (heap_toast_delete,
// toast_tuple_cleanup).
func toastDeleteReplaced(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, old []varatt.Pointer, new *preparedHeapTuple) error {
	if len(old) == 0 {
		return nil
	}
	var kept []varatt.Pointer
	if new != nil {
		var err error
		if kept, err = externalValues(ctx, cols, &new.tuple); err != nil {
			return err
		}
	}
	for _, ptr := range old {
		if !slices.Contains(kept, ptr) {
			if err := toastDelete(ctx, rel, ptr); err != nil {
				return err
			}
		}
	}
	return nil
}

// toastDeleteNew deletes the values that were stored for tup, a tuple made of row that
// is not placed. Those that row has as pointers belong to the version before.
func toastDeleteNew(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, tup *preparedHeapTuple, row Row) error {
	ptrs, err := externalValues(ctx, cols, &tup.tuple)
	if err != nil {
		return err
	}
	for _, d := range row {
		if d.Kind != KindToastPointer {
			continue
		}
		old, err := varatt.ParsePointer(d.Buf)
		if err != nil {
			return err
		}
		ptrs = slices.DeleteFunc(ptrs, func(p varatt.Pointer) bool { return p == old })
	}
	return toastDeleteReplaced(ctx, rel, cols, ptrs, nil)
}

// toastDelete is toast_delete_datum: it deletes the chunks of a value.
func toastDelete(ctx *Context, mainRel storage.RelFileNode, ptr varatt.Pointer) error {
	toast, err := ctx.openToast(mainRel)
	if err != nil {
		return err
	}
	low, err := toastKey(ptr.ValueID, storage.ItemPointer{}, 0)
	if err != nil {
		return err
	}
	high, err := toastKey(ptr.ValueID, storage.ItemPointer{})
	if err != nil {
		return err
	}
	var tids []storage.ItemPointer
	if err := toast.index.RangeScan(low, high, func(_ []byte, tid storage.ItemPointer) (bool, error) {
		tids = append(tids, tid)
		return true, nil
	}); err != nil {
		return err
	}
	for _, tid := range tids {
		if err := checkInterrupts(ctx); err != nil {
			return err
		}
		if err := toastDeleteChunk(ctx, toast.rel, tid, ptr.ValueID); err != nil {
			return err
		}
	}
	recordRelDelete(ctx, toast.oid, int64(len(tids)))
	return nil
}

func toastDeleteChunk(ctx *Context, rel storage.RelFileNode, tid storage.ItemPointer, id uint32) error {
	s, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: tid.Block})
	if err != nil {
		return err
	}
	defer ctx.Pool.Unpin(s)
	s.Lock()
	defer s.Unlock()
	tup, err := storage.PageGetHeapTuple(s.Page(), tid.Offset)
	if err != nil {
		return nil // an entry that VACUUM has yet to remove
	}
	if got, _, _, err := toastChunk(s.Page(), tid.Offset); err != nil || got != id {
		return err
	}
	switch st, f := ctx.heapTupleUpdateStatus(&tup.Header, tid); st {
	case tmOK:
	case tmInvisible:
		if f.xmax != storage.InvalidTransactionID {
			return nil // deleted before
		}
		// Stored by this command for a row that was not placed, or taken back
		// (heap_abort_speculative).
	default: // simple_heap_delete
		return &ExecError{Code: "XX000", Message: "tuple concurrently updated"}
	}
	xid := effectiveWriterXID(ctx)
	if err := stampUpdaterXmaxNonHOT(ctx, s.Page(), tid.Offset, tup.Header, true); err != nil {
		return err
	}
	return markHeapDeleteDirtyAndClearVM(ctx, s, rel, tid.Block, tid.Offset, xid, nil)
}
