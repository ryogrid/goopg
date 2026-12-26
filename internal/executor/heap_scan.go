package executor

import (
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// unreadableTuple is the error for a row of the heap that cannot be decoded. No
// scan may pass over one: a DELETE would leave the row and report success, and a
// check of a constraint would accept what the row forbids.
func unreadableTuple(rel storage.RelFileNode, ptr storage.ItemPointer, err error) error {
	return &ExecError{Code: "XX001", Message: fmt.Sprintf("could not read tuple (%d,%d) of relation %d: %v", ptr.Block, ptr.Offset, rel.RelOid, err)}
}

// scanHeap calls fn for each row of rel that see accepts, until fn is done. No
// page is locked meanwhile, and the row belongs to fn.
func scanHeap(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, see func(h *storage.HeapTupleHeader) bool, fn func(ptr storage.ItemPointer, tuple storage.HeapTuple, row Row) (done bool, err error)) error {
	n, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	buf := make(storage.Page, storage.BlockSize)
	for blk := storage.BlockNumber(0); blk < n; blk++ {
		if err := checkInterrupts(ctx); err != nil {
			return err
		}
		if err := readPageCopy(ctx, rel, blk, buf); err != nil {
			return err
		}
		if storage.IsNew(buf) {
			continue
		}
		count, err := storage.PageLinePointerCount(buf)
		if err != nil {
			return &ExecError{Code: "XX001", Message: fmt.Sprintf("invalid page in block %d of relation %d: %v", blk, rel.RelOid, err)}
		}
		for i := uint16(1); i <= uint16(count); i++ {
			ptr := storage.ItemPointer{Block: blk, Offset: i}
			tuple, err := storage.PageGetHeapTuple(buf, i)
			if errors.Is(err, storage.ErrUnsupportedItem) {
				continue // not a tuple: unused, dead or redirected
			}
			if err != nil {
				return unreadableTuple(rel, ptr, err)
			}
			if !see(&tuple.Header) {
				continue
			}
			row, err := DecodeHeapTupleRow(cols, tuple, nil)
			if err != nil {
				return unreadableTuple(rel, ptr, err)
			}
			if done, err := fn(ptr, tuple, row); done || err != nil {
				return err
			}
		}
	}
	return nil
}
