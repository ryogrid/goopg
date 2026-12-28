package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The part of verify_heapam that reads the values of the rows (check_tuple_attribute,
// check_toasted_attribute).

type attributeReport struct {
	blk    storage.BlockNumber
	line   uint16
	attnum int
	msg    string
}

type attributeCheck struct {
	ctx     *Context
	tbl     *catalog.Table
	rel     storage.RelFileNode
	info    []colTypeInfo
	horizon storage.TransactionID
	toast   *toastFiles // nil if the values out of line are not to be read
	reports []attributeReport
}

func newAttributeCheck(ctx *Context, tbl *catalog.Table, rel storage.RelFileNode, checkToast bool) (*attributeCheck, error) {
	c := &attributeCheck{ctx: ctx, tbl: tbl, rel: rel, info: ctx.resolveColTypes(tbl.Columns), horizon: ctx.TxnMgr.OldestXmin()}
	if checkToast && tbl.HasToast {
		var err error
		if c.toast, err = ctx.openToast(rel); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// page checks the rows of a page. Those whose inserter has not committed are left
// out, as a value of theirs can be missing.
func (c *attributeCheck) page(blk storage.BlockNumber, page storage.Page) error {
	if storage.IsNew(page) {
		return nil
	}
	type value struct {
		line   uint16
		attnum int
		ptr    varatt.Pointer
	}
	var values []value
	err := storage.EachNormalTuple(page, func(line uint16, _ int, raw []byte) error {
		tup, err := storage.ParseHeapTuple(raw)
		if err != nil {
			return nil // reported with the header
		}
		if !c.inserted(&tup.Header) {
			return nil
		}
		prunable := c.prunable(&tup.Header)
		c.tuple(blk, line, &tup, len(raw), func(attnum int, ptr varatt.Pointer) {
			if c.toast != nil && !prunable {
				values = append(values, value{line, attnum, ptr})
			}
		})
		return nil
	})
	if err != nil {
		return nil // reported with the page
	}
	for _, v := range values {
		if err := c.value(blk, v.line, v.attnum, v.ptr); err != nil {
			return err
		}
	}
	return nil
}

func (c *attributeCheck) inserted(h *storage.HeapTupleHeader) bool {
	return storage.HeapXminIsFrozen(h.Infomask) || c.ctx.isOwnXID(h.Xmin) || c.ctx.TxnMgr.ClassifyXID(h.Xmin) == transam.XidVisCommitted
}

// prunable is tuple_could_be_pruned: VACUUM may have deleted the chunks.
func (c *attributeCheck) prunable(h *storage.HeapTupleHeader) bool {
	if h.Xmax == storage.InvalidTransactionID || h.Infomask&storage.HeapXmaxInvalid != 0 || storage.IsHeapTupleLockOnly(h.Infomask) {
		return false
	}
	if h.Infomask&storage.HeapXmaxIsMulti != 0 {
		return true
	}
	return storage.XIDPrecedes(h.Xmax, c.horizon) && c.ctx.TxnMgr.ClassifyXID(h.Xmax) == transam.XidVisCommitted
}

// tuple is check_tuple_attribute for the columns of a row of size bytes.
func (c *attributeCheck) tuple(blk storage.BlockNumber, line uint16, tup *storage.HeapTuple, size int, external func(attnum int, ptr varatt.Pointer)) {
	hoff := int(tup.Header.Hoff)
	natts := min(len(c.tbl.Columns), int(tup.Header.Infomask2&0x07FF))
	var row Row
	off := 0
	for i := range natts {
		ci := &c.info[i]
		report := func(format string, args ...any) {
			c.reports = append(c.reports, attributeReport{blk, line, i, fmt.Sprintf(format, args...)})
		}
		attlen := uint32(int32(ci.attLen))
		if hoff+off > size {
			report("attribute with length %d starts at offset %d beyond total tuple length %d", attlen, hoff+off, size)
			return
		}
		if len(tup.Bitmap) > 0 && tup.Bitmap[i/8]>>(i%8)&1 == 0 {
			continue
		}
		off = catalog.AttAlignPointer(tup.Data, off, ci.align, ci.isVarlena)
		if off >= len(tup.Data) {
			report("attribute with length %d ends at offset %d beyond total tuple length %d", attlen, hoff+off+max(int(ci.attLen), 1), size)
			return
		}
		data := tup.Data[off:]
		if ci.isVarlena && data[0] == 1 {
			if len(data) > 1 && data[1] != varatt.TagOnDisk {
				report("toasted attribute has unexpected TOAST tag %d", data[1])
				return
			}
			if off += varatt.PointerSize; off > len(tup.Data) {
				report("attribute with length %d ends at offset %d beyond total tuple length %d", attlen, hoff+off, size)
				return
			}
			ptr, err := varatt.ParsePointer(data)
			if err != nil {
				report("%v", err)
				return
			}
			if method := ptr.ExtInfo >> 30; ptr.Compressed() && method > 1 {
				report("toast value %d has invalid compression method id %d", ptr.ValueID, method)
			}
			switch {
			case tup.Header.Infomask&storage.HeapHasExternal == 0:
				report("toast value %d is external but tuple header flag HEAP_HASEXTERNAL not set", ptr.ValueID)
			case !c.tbl.HasToast:
				report("toast value %d is external but relation has no toast relation", ptr.ValueID)
			default:
				external(i, ptr)
			}
			continue
		}
		if ci.isVarlena {
			n := varlenaSizeAny(data)
			if off += n; n <= 0 || off > len(tup.Data) {
				report("attribute with length %d ends at offset %d beyond total tuple length %d", attlen, hoff+off, size)
				return
			}
			continue
		}
		if n, ok := skipAttrLen(ci, data); ok {
			off += n
			continue
		}
		if ci.attLen > 0 && len(data) < int(ci.attLen) {
			report("attribute with length %d ends at offset %d beyond total tuple length %d", attlen, hoff+off+int(ci.attLen), size)
			return
		}
		if row == nil {
			row = make(Row, len(c.tbl.Columns))
		}
		var err error
		if off, err = decodeRowRangeInfo(row, c.tbl.Columns, c.info, tup.Data, tup.Bitmap, natts, nil, array.OutputStyle{}, i, i+1, off); err != nil {
			return
		}
	}
}

// varlenaSizeAny is VARSIZE_ANY, whatever follows.
func varlenaSizeAny(data []byte) int {
	if data[0]&1 == 1 {
		return int(data[0] >> 1)
	}
	if len(data) < 4 {
		return 4
	}
	return int((uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16 | uint32(data[3])<<24) >> 2)
}

// value is check_toasted_attribute.
func (c *attributeCheck) value(blk storage.BlockNumber, line uint16, attnum int, ptr varatt.Pointer) error {
	report := func(format string, args ...any) {
		c.reports = append(c.reports, attributeReport{blk, line, attnum, fmt.Sprintf("toast value %d ", ptr.ValueID) + fmt.Sprintf(format, args...)})
	}
	size := ptr.Size()
	last, expected, found := int32((size-1)/ToastMaxChunkSize), int32(0), false
	low, err := toastKey(ptr.ValueID, storage.ItemPointer{}, 0)
	if err != nil {
		return err
	}
	high, err := toastKey(ptr.ValueID, storage.ItemPointer{})
	if err != nil {
		return err
	}
	var tids []storage.ItemPointer
	if err := c.toast.index.RangeScan(low, high, func(_ []byte, tid storage.ItemPointer) (bool, error) {
		tids = append(tids, tid)
		return true, nil
	}); err != nil {
		return err
	}
	for _, tid := range tids {
		if err := checkInterrupts(c.ctx); err != nil {
			return err
		}
		seq, chunk, ok, err := c.chunk(tid, ptr.ValueID)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		found = true
		if seq != expected {
			report("index scan returned chunk %d when expecting chunk %d", seq, expected)
		}
		expected = seq + 1
		if seq > last {
			report("chunk %d follows last expected chunk %d", seq, last)
			continue
		}
		want := ToastMaxChunkSize
		if seq == last {
			want = size - int(last)*ToastMaxChunkSize
		}
		if len(chunk) != want {
			report("chunk %d has size %d, but expected size %d", seq, len(chunk), want)
		}
	}
	if !found {
		report("not found in toast table")
	} else if expected <= last {
		report("was expected to end at chunk %d, but ended while expecting chunk %d", last, expected)
	}
	return nil
}

// chunk reads a chunk of the value id that is visible to SnapshotToast.
func (c *attributeCheck) chunk(tid storage.ItemPointer, id uint32) (seq int32, data []byte, ok bool, err error) {
	n, err := c.ctx.Pool.NBlocks(c.toast.rel)
	if err != nil || tid.Block >= n {
		return 0, nil, false, err
	}
	s, err := c.ctx.Pool.Pin(storage.BufferTag{Rel: c.toast.rel, Block: tid.Block})
	if err != nil {
		return 0, nil, false, err
	}
	defer c.ctx.Pool.Unpin(s)
	s.RLock()
	defer s.RUnlock()
	got, seq, _, err := toastChunk(s.Page(), tid.Offset)
	if err != nil || got != id {
		return 0, nil, false, nil
	}
	data, ok, err = visibleToastChunk(c.ctx, s.Page(), tid.Offset, id, seq)
	return seq, slices.Clone(data), ok, err
}
