package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// A composite value is stored as in PostgreSQL: a tuple with the header of one in a
// table, whose first fields are the length, the typmod and the OID of the row type
// (DatumTupleFields). Its attributes are found by their number. In memory it is the
// text that record_out makes, or a rowValue, from which that text is made on demand.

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
	visible  []int // the attributes that are not dropped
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
		d.visible = append(d.visible, i)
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
	v, n, err := s.read(data, st)
	if err != nil {
		return NullDatum, 0, err
	}
	v.stored = bytes.Clone(v.stored)
	return v.datum(), n, nil
}

// text is record_out of the value at the start of data.
func (s *rowState) text(data []byte, st array.OutputStyle) (string, int, error) {
	v, n, err := s.read(data, st)
	if err != nil {
		return "", 0, err
	}
	text, err := v.out()
	return text, n, err
}

// rowValue is a composite value that was read from a table or an index. Its text costs
// more than reading the whole row of the table, and count(v) or (v).a do not need it.
// It belongs to the goroutine that read it: others get the text (MaterializeArena).
type rowValue struct {
	state  *rowState
	desc   *rowDesc
	stored []byte // without the length
	st     array.OutputStyle
	text   string
}

// datum is a string for all that do not ask for rowValueOf. Its ArenaID makes
// operators that keep a row copy it.
func (v *rowValue) datum() Datum {
	return Datum{Kind: KindString, ArenaID: mmgr.NoContextID, Buf: unsafe.Slice((*byte)(unsafe.Pointer(v)), unsafe.Sizeof(*v))}
}

func rowValueOf(d *Datum) *rowValue {
	if d.ArenaID != mmgr.NoContextID {
		return nil
	}
	return (*rowValue)(unsafe.Pointer(unsafe.SliceData(d.Buf)))
}

// rowValueText is (*rowValue).out, set at the start since that uses Datum.StringValue.
var rowValueText func(*rowValue) (string, error)

func init() { rowValueText = (*rowValue).out }

// String panics if an attribute cannot be read. read has checked their sizes.
func (v *rowValue) String() string {
	if v.text == "" { // the shortest is ()
		text, err := rowValueText(v)
		if err != nil {
			panic(fmt.Errorf("composite value of type %s: %w", v.state.typ.Name, err))
		}
		v.text = text
	}
	return v.text
}

// read checks the value at the start of data. The result aliases data.
func (s *rowState) read(data []byte, st array.OutputStyle) (*rowValue, int, error) {
	st.Elem = nil
	p, n, err := decodePhysicalPGVarlena(data)
	if err != nil {
		return nil, 0, err
	}
	r, err := parseRowImage(p)
	if err != nil {
		return nil, 0, err
	}
	d := s.seen.Load()
	if r.natts > len(d.cols) {
		if d = s.refresh(); r.natts > len(d.cols) {
			return nil, 0, &ExecError{Code: "XX000", Message: fmt.Sprintf("a value of type %s has %d attributes", s.typ.Name, r.natts)}
		}
	}
	if r.oid != d.oid {
		return nil, 0, &ExecError{Code: "XX000", Message: fmt.Sprintf("a value of type %s has the type OID %d", s.typ.Name, r.oid)}
	}
	w := attrWalk{rowImage: r}
	for i := range r.natts {
		if _, err := w.next(i, &d.info[i]); err != nil {
			return nil, 0, err
		}
	}
	return &rowValue{state: s, desc: d, stored: p, st: st}, n, nil
}

func (v *rowValue) out() (string, error) {
	out := append(make([]byte, 0, 2*len(v.stored)), '(')
	err := v.fields(func(n int, d Datum) error {
		if n > 0 {
			out = append(out, ',')
		}
		if !d.IsNull() {
			start := len(out)
			out = array.QuoteRecordField(v.desc.out[v.desc.visible[n]].append(out, d, &fieldStyle, v.state.ctx), start)
		}
		return nil
	})
	return string(append(out, ')')), err
}

// field is the attribute that is number n of those that are not dropped.
func (v *rowValue) field(n int) (Datum, error) {
	d := v.desc
	if n < 0 || n >= len(d.visible) {
		return NullDatum, nil
	}
	r, err := parseRowImage(v.stored)
	if err != nil {
		return NullDatum, err
	}
	i := d.visible[n]
	w := attrWalk{rowImage: r}
	for j := range min(i, r.natts) {
		if _, err := w.next(j, &d.info[j]); err != nil {
			return NullDatum, err
		}
	}
	row := d.row()
	defer d.rows.Put(row)
	_, err = decodeRowRangeInfo(*row, d.cols, d.info, r.data, r.bitmap, r.natts, nil, v.st, i, i+1, w.off)
	return (*row)[i], err
}

// isOf tells whether v can be stored as it is in a column of type t.
func (v *rowValue) isOf(ctx *Context, t *catalog.Type) bool {
	if t.Class != catalog.ClassComposite || t.IsArray {
		return false
	}
	s := ctx.rowState(t)
	return s != nil && s.seen.Load() == v.desc
}

// fields gives the attributes that are not dropped to f.
func (v *rowValue) fields(f func(i int, d Datum) error) error {
	r, err := parseRowImage(v.stored)
	if err != nil {
		return err
	}
	d := v.desc
	row := d.row()
	defer d.rows.Put(row)
	if _, err := decodeRowRangeInfo(*row, d.cols, d.info, r.data, r.bitmap, r.natts, nil, v.st, 0, len(d.cols), 0); err != nil {
		return err
	}
	for n, i := range d.visible {
		if err := f(n, (*row)[i]); err != nil {
			return err
		}
	}
	return nil
}

func (d *rowDesc) row() *Row {
	if row, _ := d.rows.Get().(*Row); row != nil {
		return row
	}
	row := make(Row, len(d.cols))
	return &row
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
	if len(vals) > len(d.visible) {
		if d = s.refresh(); len(vals) > len(d.visible) {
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
	var out []byte
	if v := rowValueOf(&d); v != nil && v.isOf(ctx, t) {
		out = make([]byte, 4+len(v.stored))
		binary.LittleEndian.PutUint32(out, uint32(len(out))<<2)
		copy(out[4:], v.stored)
	} else {
		var err error
		if out, err = s.encode(d.StringValue(), pos); err != nil {
			return nil, err
		}
	}
	if len(out)-3 <= 127 {
		return varlenaBytes(out[4:]), nil
	}
	return out, nil
}
