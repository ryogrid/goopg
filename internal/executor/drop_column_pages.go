package executor

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// columnRemover takes one attribute out of stored tuples. goopg's column
// numbers have no gaps, so unlike in PostgreSQL a dropped column cannot stay
// in the tuples. Every tuple keeps its place, its header and its version
// chain, so indexes and older snapshots go on working.
type columnRemover struct {
	cols []catalog.Column
	info []colTypeInfo
	drop int
	// toasted has the identifiers of the dropped values kept out of line.
	toasted map[uint32]struct{}
}

func newColumnRemover(cols []catalog.Column, drop int) *columnRemover {
	return &columnRemover{cols: cols, info: resolveColTypeInfo(cols), drop: drop, toasted: map[uint32]struct{}{}}
}

// page changes all tuples of a page and gives the room to its free space.
func (r *columnRemover) page(blk storage.BlockNumber, p storage.Page) error {
	if storage.IsNew(p) {
		return nil
	}
	count, err := storage.PageLinePointerCount(p)
	if err != nil {
		return &ExecError{Code: "XX001", Message: fmt.Sprintf("invalid page in block %d: %v", blk, err)}
	}
	for i := uint16(1); i <= uint16(count); i++ {
		t, err := storage.PageGetHeapTuple(p, i)
		if errors.Is(err, storage.ErrUnsupportedItem) {
			continue
		}
		if err == nil {
			if err = r.tuple(&t); err == nil {
				var raw []byte
				if raw, err = t.MarshalBinary(); err == nil {
					err = storage.PageReplaceItemRaw(p, i, raw)
				}
			}
		}
		if err != nil {
			return &ExecError{Code: "XX001", Message: fmt.Sprintf("could not remove column \"%s\" from tuple (%d,%d): %v", r.cols[r.drop].Name, blk, i, err)}
		}
	}
	if _, err := storage.PruneHeapPageBySlots(p, nil, nil); err != nil {
		return &ExecError{Code: "XX001", Message: fmt.Sprintf("invalid page in block %d: %v", blk, err)}
	}
	return nil
}

func (r *columnRemover) tuple(t *storage.HeapTuple) error {
	natts := int(t.Header.Infomask2 & storage.HeapNattsMask)
	if natts > len(r.cols) {
		// Written by a transaction whose ADD COLUMN was rolled back. No one
		// sees the row.
		natts = len(r.cols)
	}
	if r.drop >= natts {
		return nil // older than the column
	}
	isNull := func(i int) bool {
		return len(t.Bitmap) > 0 && t.Bitmap[i/8]>>(i%8)&1 == 0
	}
	data := make([]byte, 0, len(t.Data))
	bitmap := make([]byte, (natts-1+7)/8)
	off, nulls := 0, false
	for i := 0; i < natts; i++ {
		to := i
		if i > r.drop {
			to--
		}
		if isNull(i) {
			nulls = nulls || i != r.drop
			continue
		}
		if i != r.drop {
			bitmap[to/8] |= 1 << (to % 8)
		}
		ci := &r.info[i]
		off = catalog.AttAlignPointer(t.Data, off, ci.align, ci.isVarlena)
		if off >= len(t.Data) {
			continue // reads as NULL, as before
		}
		value := t.Data[off:]
		n, err := r.length(i, value)
		if err != nil {
			return err
		}
		if n > len(value) {
			return fmt.Errorf("column \"%s\" is truncated", r.cols[i].Name)
		}
		off += n
		if i == r.drop {
			continue
		}
		// att_align_datum: a varlena with a one-byte header is not aligned.
		if !(ci.isVarlena && ci.attLen == -1 && value[0]&1 == 1) {
			for ci.align > 1 && len(data)%ci.align != 0 {
				data = append(data, 0)
			}
		}
		data = append(data, value[:n]...)
	}
	if !nulls {
		bitmap = nil
	}
	hoff := storage.DefaultHeapTupleHoff
	t.Header.Infomask &^= storage.HeapHasNull
	if bitmap != nil {
		t.Header.Infomask |= storage.HeapHasNull
		hoff = (storage.SizeOfHeapTupleHeaderData + len(bitmap) + 7) &^ 7
	}
	t.Header.Hoff = uint8(hoff)
	t.Header.Infomask2 = t.Header.Infomask2&^storage.HeapNattsMask | uint16(natts-1)
	t.Bitmap, t.Data = bitmap, data
	return nil
}

// length is the size of column i's value at the start of data.
func (r *columnRemover) length(i int, data []byte) (int, error) {
	ci := &r.info[i]
	if ci.intWidth != 0 {
		return int(ci.intWidth), nil
	}
	if r.cols[i].Type.Class != 0 && ci.attLen > 0 {
		return int(ci.attLen), nil
	}
	if ci.isVarlena && ci.attLen == -1 {
		if n, ok := physicalPGVarlenaSize(data); ok {
			return n, nil
		}
	}
	d, n, err := decodePhysicalPGValueLowered(&r.cols[i].Type, ci.lower, data, nil, array.DefaultOutputStyle())
	if err != nil {
		return 0, err
	}
	if i == r.drop && d.Kind == KindToastPointer {
		if ptr, err := varatt.ParsePointer(d.BytesValue()); err == nil {
			r.toasted[ptr.ValueID] = struct{}{}
		}
	}
	return n, nil
}

// toastPage frees the chunks of the dropped values, which nothing refers to
// any more.
func (r *columnRemover) toastPage(blk storage.BlockNumber, p storage.Page) error {
	if storage.IsNew(p) || len(r.toasted) == 0 {
		return nil
	}
	count, err := storage.PageLinePointerCount(p)
	if err != nil {
		return &ExecError{Code: "XX001", Message: fmt.Sprintf("invalid page in block %d of a TOAST relation: %v", blk, err)}
	}
	var gone []uint16
	for i := uint16(1); i <= uint16(count); i++ {
		t, err := storage.PageGetHeapTuple(p, i)
		if err != nil || len(t.Data) < 4 {
			continue
		}
		if _, ok := r.toasted[binary.LittleEndian.Uint32(t.Data)]; ok {
			gone = append(gone, i)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	if _, err := storage.PruneHeapPageBySlots(p, gone, nil); err != nil {
		return &ExecError{Code: "XX001", Message: fmt.Sprintf("invalid page in block %d of a TOAST relation: %v", blk, err)}
	}
	return nil
}
