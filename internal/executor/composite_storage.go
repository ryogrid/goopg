package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// A composite value is stored as in PostgreSQL: a tuple with the header of one in a
// table, whose first fields are the length, the typmod and the OID of the row type
// (DatumTupleFields). Its attributes are found by their number. In memory it is the
// text that record_out makes.

// rowState is a composite type, or the row type of a relation, as the statement sees it.
type rowState struct {
	ctx  *Context
	typ  catalog.Type
	seen atomic.Pointer[rowDesc]
}

// rowDesc has the attributes of a row type by number.
type rowDesc struct {
	oid      uint32
	arrayOID uint32
	cols     []catalog.Column
	info     []colTypeInfo
	out      []outputFunc
	visible  int // attributes that are not dropped
	rows     sync.Pool

	checkOrder sync.Once
	noOrder    error // see recordOrderError
}

type rowStateKey struct {
	name string
	oid  uint32
}

func rowKeyOf(t *catalog.Type) rowStateKey {
	if t.RowTypeOID != 0 {
		return rowStateKey{oid: t.RowTypeOID} // the relation can have several spellings
	}
	return rowStateKey{name: t.Name}
}

// rowState finds the type of a column of ClassComposite, or nil.
func (ctx *Context) rowState(t *catalog.Type) *rowState {
	key := rowKeyOf(t)
	if s, ok := ctx.rowStates[key]; ok {
		return s
	}
	var s *rowState
	if im := ctx.inMemory(); im != nil {
		if d := newRowDesc(ctx, im, *t); d != nil {
			s = &rowState{ctx: ctx, typ: catalog.Type{Name: t.Name, RowTypeOID: t.RowTypeOID, Class: t.Class}}
			s.seen.Store(d)
		}
	}
	if ctx.rowStates == nil {
		ctx.rowStates = map[rowStateKey]*rowState{}
	}
	ctx.rowStates[key] = s
	return s
}

func newRowDesc(ctx *Context, im *catalog.InMemory, t catalog.Type) *rowDesc {
	rt, ok := im.RowTypeOf(t, ctx.CurrentDatabaseOid)
	if !ok {
		return nil
	}
	return rowDescOf(ctx, rt)
}

func rowDescOf(ctx *Context, rt *catalog.RowType) *rowDesc {
	d := &rowDesc{oid: rt.OID, arrayOID: rt.ArrayOID, cols: make([]catalog.Column, len(rt.Attrs)), out: make([]outputFunc, len(rt.Attrs))}
	for i := range rt.Attrs {
		d.cols[i] = rt.Attrs[i].Column
	}
	d.info = ctx.resolveColTypes(d.cols)
	for i := range rt.Attrs {
		a := &rt.Attrs[i]
		if a.Dropped {
			if a.Type.Name == "" {
				align, err := nbtree.PGAlignBy(a.Align)
				if err != nil {
					align = 4
				}
				d.info[i] = colTypeInfo{align: int(align), attLen: a.Len, isVarlena: a.Len < 0, skip: true, skipLen: a.Len}
			}
			continue
		}
		d.visible++
		d.out[i] = outputFuncFor(ctx, a.Type)
	}
	return d
}

// refresh takes the type with all changes that are made. After waiting for a lock and
// in a unique check a statement reads rows newer than itself.
func (s *rowState) refresh() *rowDesc {
	if d := newRowDesc(s.ctx, s.ctx.inMemory().Live(), s.typ); d != nil {
		s.seen.Store(d)
	}
	return s.seen.Load()
}

// rowImage is a composite value as it is stored, after its length.
type rowImage struct {
	oid    uint32
	natts  int
	bitmap []byte
	data   []byte
}

func parseRowImage(p []byte) (rowImage, error) {
	const header = storage.SizeOfHeapTupleHeaderData - 4
	if len(p) < header {
		return rowImage{}, fmt.Errorf("invalid composite value")
	}
	r := rowImage{oid: binary.LittleEndian.Uint32(p[4:]), natts: int(binary.LittleEndian.Uint16(p[14:]) & storage.HeapNattsMask)}
	hoff := int(p[18]) - 4
	if hoff < header || hoff > len(p) {
		return rowImage{}, fmt.Errorf("invalid composite value")
	}
	if binary.LittleEndian.Uint16(p[16:])&storage.HeapHasNull != 0 {
		n := (r.natts + 7) / 8
		if header+n > hoff {
			return rowImage{}, fmt.Errorf("invalid composite value")
		}
		r.bitmap = p[header : header+n]
	}
	r.data = p[hoff:]
	return r, nil
}

func (s *rowState) decode(t *catalog.Type, data []byte, st array.OutputStyle) (Datum, int, error) {
	if len(data) >= 13 && data[0] == 0x01 { // a TOAST pointer
		return NewToastPointerDatum(bytes.Clone(data[1:13])), 13, nil
	}
	if t.IsArray {
		st.Elem = &array.ElemReader{Align: 8, Text: func(data []byte) (string, int, error) { return s.text(data, st) }}
		return decodeArrayValuePGStyled(*t, data, st)
	}
	text, n, err := s.text(data, st)
	if err != nil {
		return NullDatum, 0, err
	}
	return NewStringDatum(text), n, nil
}

// text is record_out of the value at the start of data.
func (s *rowState) text(data []byte, st array.OutputStyle) (string, int, error) {
	st.Elem = nil
	p, n, err := decodePhysicalPGVarlena(data)
	if err != nil {
		return "", 0, err
	}
	v, err := parseRowImage(p)
	if err != nil {
		return "", 0, err
	}
	d := s.seen.Load()
	if v.natts > len(d.cols) {
		d = s.refresh()
	}
	if v.oid != d.oid {
		return "", 0, &ExecError{Code: "XX000", Message: fmt.Sprintf("a value of type %s has the type OID %d", s.typ.Name, v.oid)}
	}
	row, _ := d.rows.Get().(*Row)
	if row == nil {
		r := make(Row, len(d.cols))
		row = &r
	}
	defer d.rows.Put(row)
	if _, err := decodeRowRangeInfo(*row, d.cols, d.info, v.data, v.bitmap, v.natts, nil, st, 0, len(d.cols), 0); err != nil {
		return "", 0, err
	}
	out := append(make([]byte, 0, 2*len(v.data)+16), '(')
	first := true
	for i := range d.cols {
		if d.cols[i].Dropped {
			continue
		}
		if !first {
			out = append(out, ',')
		}
		first = false
		if (*row)[i].IsNull() {
			continue
		}
		start := len(out)
		out = array.QuoteRecordField(d.out[i].append(out, (*row)[i], &fieldStyle, s.ctx), start)
	}
	return string(append(out, ')')), n, nil
}

func (s *rowState) elemOID() uint32 { return s.seen.Load().oid }

func (s *rowState) encodeElem(text string, pos int) ([]byte, error) { return s.encode(text, pos) }

// encode is heap_form_tuple and heap_copy_tuple_as_datum for the text of a value that
// has gone through record_in, with a length of four bytes.
func (s *rowState) encode(text string, pos int) ([]byte, error) {
	d := s.seen.Load()
	vals, nulls, err := parseRecordText(text)
	if err != nil {
		return nil, malformedRecord(text, pos, capitalizeDetail(err.Error()))
	}
	if len(vals) > d.visible {
		if d = s.refresh(); len(vals) > d.visible {
			return nil, malformedRecord(text, pos, "Too many columns.")
		}
	}
	row := make(Row, len(d.cols))
	next, null := 0, false
	for i := range row {
		// A text from before ALTER TYPE ADD ATTRIBUTE ends earlier.
		if !d.cols[i].Dropped && next < len(vals) {
			if !nulls[next] {
				row[i] = NewStringDatum(vals[next])
			}
			next++
		}
		null = null || row[i].IsNull()
	}
	hoff := storage.SizeOfHeapTupleHeaderData
	var infomask uint16
	if null {
		infomask = storage.HeapHasNull
		hoff += (len(row) + 7) / 8
	}
	hoff = (hoff + 7) &^ 7
	if pgRowHasVarWidth(d.cols, row) {
		infomask |= storage.HeapHasVarWidth
	}
	out, err := appendRowPGCtx(make([]byte, hoff, hoff+len(text)+16), d.cols, row, s.ctx, pos)
	if err != nil {
		return nil, err
	}
	binary.LittleEndian.PutUint32(out, uint32(len(out))<<2)
	binary.LittleEndian.PutUint32(out[4:], 0xFFFFFFFF) // no typmod
	binary.LittleEndian.PutUint32(out[8:], d.oid)
	binary.LittleEndian.PutUint32(out[12:], 0xFFFFFFFF) // no t_ctid
	binary.LittleEndian.PutUint16(out[18:], uint16(len(row)))
	binary.LittleEndian.PutUint16(out[20:], infomask)
	out[22] = byte(hoff)
	if null {
		copy(out[storage.SizeOfHeapTupleHeaderData:], NullBitmapPG(row))
	}
	return out, nil
}

// encodeRowValue is the stored form of a value of the composite type t.
func encodeRowValue(ctx *Context, t *catalog.Type, d Datum, pos int) ([]byte, error) {
	s := ctx.rowState(t)
	if s == nil {
		return nil, unresolvedType(t.Name)
	}
	if d.Kind != KindString {
		return nil, fmt.Errorf("expected a value of type %s, got kind %d", t.Name, d.Kind)
	}
	out, err := s.encode(d.StringValue(), pos)
	if err != nil {
		return nil, err
	}
	if len(out)-3 <= 127 {
		return varlenaBytes(out[4:]), nil
	}
	return out, nil
}
