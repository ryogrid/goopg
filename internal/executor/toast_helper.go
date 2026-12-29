package executor

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/goopg/goopg/internal/access/common/pglz"
	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

const (
	// toastTupleTarget is TOAST_TUPLE_THRESHOLD, the size over which a tuple is
	// made shorter, and TOAST_TUPLE_TARGET, the size it should then have.
	toastTupleTarget = 2032
	// toastTupleTargetMain is TOAST_TUPLE_TARGET_MAIN, the size over which also
	// columns with the storage MAIN go out of line.
	toastTupleTargetMain = 8160
)

// toastAttr is ToastAttrInfo: a column of a tuple that is made shorter.
type toastAttr struct {
	stored         []byte // the value as in the row, nil for NULL
	align          int
	storage        byte // 0 if the value stays as it is
	incompressible bool
}

// packable: a short length takes no padding before it.
func (a *toastAttr) packed() bool {
	return a.storage != 0 && a.stored[0]&1 == 1
}

// toastTuple is heap_toast_insert_or_update for a row whose tuple is longer than
// the threshold: it compresses the values and moves them out of line, the widest
// first, until the tuple is short enough, and appends the data of the tuple to
// out, whose length is that of the header.
func toastTuple(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, row Row, out []byte) (data []byte, external bool, err error) {
	attrs := make([]toastAttr, len(cols))
	for i := range cols {
		c, d, a := &cols[i], &row[i], &attrs[i]
		if d.IsNull() {
			continue
		}
		a.align = physicalPGTypeAlign(c.Type)
		if d.Kind == KindToastPointer {
			a.stored, a.align, external = d.BytesValue(), 1, true
			continue
		}
		if a.stored, err = encodeValuePGCtx(c.Type, *d, ctx, 0); err != nil {
			return nil, false, err
		}
		if packableShortColumn(c, a.stored) {
			a.align = 1
		}
		if pgPhysicalTypeIsVarlena(c.Type) {
			if a.storage = effectiveAttStorage(c); a.storage == 'p' {
				a.storage = 0
			}
		}
	}
	size := func() (off int) {
		for i := range attrs {
			if a := &attrs[i]; a.stored != nil {
				off = alignPhysicalPGOffset(off, a.align) + len(a.stored)
			}
		}
		return off
	}
	// widest is toast_tuple_find_biggest_attribute.
	widest := func(toCompress, main bool) *toastAttr {
		var found *toastAttr
		most := (varatt.PointerSize + 7) &^ 7
		for i := range attrs {
			a := &attrs[i]
			if a.storage == 0 || (a.storage == 'm') != main ||
				toCompress && (a.incompressible || varatt.IsCompressed(a.stored)) || varatt.IsExternal(a.stored) {
				continue
			}
			if n := toastedSize(a.stored); n > most {
				found, most = a, n
			}
		}
		return found
	}
	compress := func(a *toastAttr) {
		if c := compressStored(a.stored); c != nil {
			a.stored, a.align = c, 4
		} else {
			a.incompressible = true
		}
	}
	var toast *toastFiles
	externalize := func(a *toastAttr) (err error) {
		if toast == nil {
			if toast, err = ctx.openToast(rel); err != nil {
				return err
			}
		}
		a.stored, err = toastSave(ctx, toast, a.stored)
		a.align, external = 1, true
		return err
	}

	target := toastTupleTarget
	if t := ctx.tableOfFile(rel); t != nil && t.ToastTupleTarget != 0 {
		target = t.ToastTupleTarget
	}
	target -= len(out)
	for size() > target {
		a := widest(true, false)
		if a == nil {
			break
		}
		if a.storage == 'x' {
			compress(a)
		} else {
			a.incompressible = true
		}
		if toastedSize(a.stored) > target {
			if err := externalize(a); err != nil {
				return nil, false, err
			}
		}
	}
	for size() > target {
		a := widest(false, false)
		if a == nil {
			break
		}
		if err := externalize(a); err != nil {
			return nil, false, err
		}
	}
	for size() > target {
		a := widest(true, true)
		if a == nil {
			break
		}
		compress(a)
	}
	for size() > toastTupleTargetMain-len(out) {
		a := widest(false, true)
		if a == nil {
			break
		}
		if err := externalize(a); err != nil {
			return nil, false, err
		}
	}

	for i := range attrs {
		a := &attrs[i]
		if a.stored == nil {
			continue
		}
		for end := alignPhysicalPGOffset(len(out), a.align); len(out) < end; {
			out = append(out, 0)
		}
		out = append(out, a.stored...)
	}
	return out, external, nil
}

// toastedSize is the size of a value with a length word of 4 bytes, which it has
// while the tuple is made shorter.
func toastedSize(stored []byte) int {
	if stored[0]&1 == 1 && !varatt.IsExternal(stored) {
		return len(stored) + 3
	}
	return len(stored)
}

// compressStored is toast_compress_datum: nil if the value does not get shorter.
func compressStored(stored []byte) []byte {
	raw, _, err := decodePhysicalPGVarlena(stored)
	if err != nil {
		return nil
	}
	if c := pglz.Compress(raw); c != nil && len(c)+8 < len(raw)-2 {
		return pglz.BuildCompressedVarlena(c, len(raw))
	}
	return nil
}

// toastSave is toast_save_datum: it writes the chunks of a value, compressed or
// not, and returns the pointer to it.
func toastSave(ctx *Context, toast *toastFiles, stored []byte) ([]byte, error) {
	compressed := varatt.IsCompressed(stored)
	var data []byte
	var rawSize int
	if compressed {
		data = stored[4:]
		rawSize = int(binary.LittleEndian.Uint32(data) &^ (3 << 30))
	} else {
		var err error
		if data, _, err = decodePhysicalPGVarlena(stored); err != nil {
			return nil, err
		}
		rawSize = len(data)
	}
	id, err := toastNewID(toast)
	if err != nil {
		return nil, err
	}
	ptr := varatt.NewPointer(rawSize, len(data), compressed, id, toast.oid)
	recordRelInsert(ctx, toast.oid, int64((len(data)+ToastMaxChunkSize-1)/ToastMaxChunkSize))
	xmin, cid := effectiveWriterXID(ctx), ctx.outputCommandID()
	for seq := int32(0); len(data) > 0; seq++ {
		if err := checkInterrupts(ctx); err != nil {
			return nil, err
		}
		chunk := data[:min(len(data), ToastMaxChunkSize)]
		data = data[len(chunk):]
		body := make([]byte, 12, 12+len(chunk))
		binary.LittleEndian.PutUint32(body, id)
		binary.LittleEndian.PutUint32(body[4:], uint32(seq))
		binary.LittleEndian.PutUint32(body[8:], uint32(4+len(chunk))<<2)
		tuple := storage.NewHeapTuple(xmin, storage.InvalidTransactionID, append(body, chunk...))
		tuple.Header.SetNatts(len(toastCols))
		tuple.Header.Infomask |= storage.HeapXmaxInvalid | storage.HeapHasVarWidth
		tuple.Header.SetCmin(cid)
		tid, err := writeHeapTupleToRel(ctx, toast.rel, tuple)
		if err != nil {
			return nil, err
		}
		key, err := toastKey(id, tid, seq)
		if err != nil {
			return nil, err
		}
		if err := toast.index.Insert(key, tid); err != nil {
			return nil, err
		}
	}
	return ptr.Append(make([]byte, 0, varatt.PointerSize)), nil
}

// formHeapData appends the data of the tuple for row to header, with long values
// compressed or out of line. external says that there are pointers in it.
func formHeapData(ctx *Context, rel storage.RelFileNode, cols []catalog.Column, row Row, header []byte) (data []byte, external bool, err error) {
	data, err = appendRowPGCtx(header, cols, row, ctx, 0)
	if external = pgRowHasExternal(cols, row); err == nil && len(data) > toastTupleTarget && ctx != nil && ctx.Pool != nil {
		data, external, err = toastTuple(ctx, rel, cols, row, data[:len(header)])
	}
	if ee := (*ExecError)(nil); err != nil {
		if errors.As(err, &ee) {
			return nil, false, ee
		}
		return nil, false, &ExecError{Code: "XX000", Message: err.Error()}
	}
	if len(data) > storage.MaxHeapTupleSize {
		return nil, false, &ExecError{Code: "54000", Message: fmt.Sprintf("row is too big: size %d, maximum size %d", (len(data)+7)&^7, storage.MaxHeapTupleSize)}
	}
	return data, external, nil
}
