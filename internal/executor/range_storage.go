package executor

import (
	"bytes"
	"cmp"
	"fmt"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/ranges"
)

// A range or multirange is stored as in PostgreSQL, with the OID of its type and the
// stored values of its bounds. In memory it is its canonical text, or a storedValue.

// rangeState is a range or multirange type as the statement sees it.
type rangeState struct {
	ctx      *Context
	def      *catalog.StoredRange
	multi    bool
	oid      uint32
	arrayOID uint32
	*rangeLayout
	out  outputFunc // of the subtype
	info builtinRangeType
}

// rangeLayout has the subtype twice, for the bounds as a row.
type rangeLayout struct {
	cols  []catalog.Column
	info  []colTypeInfo
	align int
}

func newRangeLayout(ctx *Context, sub catalog.Column) *rangeLayout {
	l := &rangeLayout{cols: []catalog.Column{sub, sub}, align: catalog.PhysicalTypeAlignName(sub.Type)}
	l.info = ctx.resolveColTypes(l.cols)
	return l
}

// rangeState finds the type of a column of a class of ranges, or nil.
func (ctx *Context) rangeState(t *catalog.Type) *rangeState {
	if s, ok := ctx.rangeStates[t.Name]; ok {
		return s
	}
	im := ctx.inMemory()
	if im == nil && catalog.IsBuiltinRangeType(t.Name) {
		im = catalog.NewInMemory()
	}
	if im == nil {
		return nil
	}
	def, multi := im.RangeOf(*t, ctx.CurrentDatabaseOid)
	if def == nil {
		return nil
	}
	s := &rangeState{ctx: ctx, def: def, multi: multi, oid: def.OID, arrayOID: def.ArrayOID}
	if multi {
		s.oid, s.arrayOID = def.MultirangeOID, def.MultiArrayOID
	}
	s.rangeLayout = newRangeLayout(ctx, def.Sub)
	var ok bool
	if s.info, ok = builtinRangeTypes[def.Name]; !ok {
		s.info = builtinRangeType{subtype: def.Subtype, compare: statCompare(def.Sub.Type, ctx)}
	}
	s.out = outputFuncFor(ctx, def.Sub.Type)
	if ctx.rangeStates == nil {
		ctx.rangeStates = map[string]*rangeState{}
	}
	ctx.rangeStates[t.Name] = s
	return s
}

func (s *rangeState) elemOID() uint32 { return s.oid }

func (s *rangeState) arrayTypeOID() uint32 { return s.arrayOID }

func (s *rangeState) decode(t *catalog.Type, data []byte, st array.OutputStyle) (Datum, int, error) {
	if len(data) >= 13 && data[0] == 0x01 { // a TOAST pointer
		return NewToastPointerDatum(bytes.Clone(data[1:13])), 13, nil
	}
	if t.IsArray {
		st.Elem = &array.ElemReader{Align: catalog.PhysicalTypeAlignName(catalog.Type{Class: t.Class}), Text: func(data []byte) (string, int, error) {
			p, n, err := decodePhysicalPGVarlena(data)
			if err != nil {
				return "", 0, err
			}
			text, err := s.makeText(&storedValue{state: s, stored: p, st: st})
			return text, n, err
		}}
		return decodeArrayValuePGStyled(*t, data, st)
	}
	p, n, err := decodePhysicalPGVarlena(data)
	if err != nil {
		return NullDatum, 0, err
	}
	parts, err := ranges.Read(p, s.multi, s.oid, s.align)
	if err != nil {
		return NullDatum, 0, err
	}
	for i := range parts {
		if _, _, err := s.images(&parts[i]); err != nil {
			return NullDatum, 0, err
		}
	}
	st.Elem = nil
	v := &storedValue{state: s, stored: bytes.Clone(p), st: st}
	return v.datum(), n, nil
}

// images are the stored bounds of a range, nil for one that it does not have.
func (l *rangeLayout) images(p *ranges.Part) (lower, upper []byte, err error) {
	w := attrWalk{rowImage: rowImage{natts: 2, bitmap: []byte{p.Bitmap()}, data: p.Bounds}}
	if lower, err = w.next(0, &l.info[0]); err == nil {
		upper, err = w.next(1, &l.info[1])
	}
	return lower, upper, err
}

// makeText is range_out or multirange_out.
func (s *rangeState) makeText(v *storedValue) (string, error) {
	parts, err := ranges.Read(v.stored, s.multi, s.oid, s.align)
	if err != nil {
		return "", err
	}
	out := make([]byte, 0, 2*len(v.stored))
	if s.multi {
		out = append(out, '{')
	}
	var texts [2]string
	for i := range parts {
		p := &parts[i]
		bounds, err := s.bounds(p, v.st)
		if err != nil {
			return "", err
		}
		for j, d := range bounds {
			if !d.IsNull() {
				texts[j] = string(s.out.append(nil, d, &fieldStyle, s.ctx))
			}
		}
		if i > 0 {
			out = append(out, ',')
		}
		out = ranges.AppendText(out, p.Flags, texts[0], texts[1])
	}
	if s.multi {
		out = append(out, '}')
	}
	return string(out), nil
}

// storedRanges are the values of a storedValue of a range or multirange type; ok is false
// for any other Datum.
func storedRanges(d Datum) (out []rangeValue, ok bool, err error) {
	v := storedValueOf(&d)
	if v == nil {
		return nil, false, nil
	}
	s, ok := v.state.(*rangeState)
	if !ok {
		return nil, false, nil
	}
	parts, err := ranges.Read(v.stored, s.multi, s.oid, s.align)
	out = make([]rangeValue, len(parts))
	for i := range parts {
		bounds, err := s.bounds(&parts[i], v.st)
		if err != nil {
			return nil, false, err
		}
		out[i] = s.info.value(s.def.Name, parts[i].Flags, bounds[0], bounds[1])
	}
	return out, err == nil, err
}

func (s *rangeState) bounds(p *ranges.Part, st array.OutputStyle) (b [2]Datum, err error) {
	_, err = decodeRowRangeInfo(b[:], s.cols, s.rangeLayout.info, p.Bounds, []byte{p.Bitmap()}, 2, nil, st, 0, 2, 0)
	return b, err
}

// encodeElem is range_serialize or make_multirange for a text, with a length of four
// bytes.
func (s *rangeState) encodeElem(text string, pos int) ([]byte, error) {
	if !s.multi {
		p, err := s.part(text, pos)
		if err != nil {
			return nil, err
		}
		return ranges.Write([]ranges.Part{p}, false, s.oid, s.align), nil
	}
	texts, err := splitMultirange(text, pos)
	if err != nil {
		return nil, err
	}
	parts := make([]ranges.Part, 0, len(texts))
	for _, t := range texts {
		p, err := s.part(t, pos)
		if err != nil {
			return nil, err
		}
		if p.Flags&ranges.Empty == 0 {
			parts = append(parts, p)
		}
	}
	return ranges.Write(parts, true, s.oid, s.align), nil
}

// input is range_in.
func (s *rangeState) input(text string, pos int) (Datum, error) {
	stored, err := s.encodeElem(text, pos)
	if err != nil {
		return NullDatum, err
	}
	return (&storedValue{state: s, stored: stored[4:]}).datum(), nil
}

func (s *rangeState) part(text string, pos int) (ranges.Part, error) {
	flags, lower, upper, err := s.info.read(text, pos, s.ctx)
	if err != nil {
		return ranges.Part{}, err
	}
	row := Row{NullDatum, NullDatum}
	if rangeHasLbound(flags) {
		row[0] = lower.val
	}
	if rangeHasUbound(flags) {
		row[1] = upper.val
	}
	bounds, err := appendRowPGCtx(nil, s.cols, row, s.ctx, pos)
	return ranges.Part{Flags: flags, Bounds: bounds}, err
}

// encodeRange is the stored form of a value of the range or multirange type t.
func encodeRange(ctx *Context, t *catalog.Type, d Datum, pos int) ([]byte, error) {
	if ctx == nil {
		ctx = &Context{}
	}
	if v := storedValueOf(&d); v != nil && v.isOf(ctx, t) {
		return v.image(), nil
	}
	s := ctx.rangeState(t)
	if s == nil {
		return nil, unresolvedType(t.Name)
	}
	if d.Kind != KindString {
		return nil, fmt.Errorf("expected a value of type %s, got kind %d", t.Name, d.Kind)
	}
	return shortVarlena(s.encodeElem(d.StringValue(), pos))
}

// rangeOrder is range_cmp and multirange_cmp for stored values.
type rangeOrder struct {
	*rangeLayout
	oid     uint32
	multi   bool
	compare nbtree.PGAttrComparator // of the subtype
}

// newRangeOrder returns nil for a type that does not exist.
func newRangeOrder(im *catalog.InMemory, t catalog.Type, db uint32) (order *rangeOrder, inPGOrder bool) {
	def, multi := im.RangeOf(t, db)
	if def == nil {
		return nil, false
	}
	o := &rangeOrder{oid: def.OID, multi: multi}
	if multi {
		o.oid = def.MultirangeOID
	}
	o.rangeLayout = newRangeLayout(&Context{Catalog: im, CurrentDatabaseOid: db}, def.Sub)
	o.compare, inPGOrder = imageComparator(im, &def.Sub, db)
	return o, inPGOrder
}

func (o *rangeOrder) parse(image []byte) ([]ranges.Part, error) {
	p, _, err := decodePhysicalPGVarlena(image)
	if err != nil {
		return nil, err
	}
	return ranges.Read(p, o.multi, o.oid, o.align)
}

func (o *rangeOrder) compareImages(a, b []byte) int {
	x, xerr := o.parse(a)
	y, yerr := o.parse(b)
	if xerr != nil || yerr != nil {
		return nbtree.CompareKeys(a, b)
	}
	for i := range min(len(x), len(y)) {
		if c := o.compareParts(&x[i], &y[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(x), len(y))
}

func (o *rangeOrder) compareParts(a, b *ranges.Part) int {
	switch ae, be := a.Flags&ranges.Empty != 0, b.Flags&ranges.Empty != 0; {
	case ae && be:
		return 0
	case ae:
		return -1
	case be:
		return 1
	}
	al, au, aerr := o.images(a)
	bl, bu, berr := o.images(b)
	if aerr != nil || berr != nil {
		return nbtree.CompareKeys(a.Bounds, b.Bounds)
	}
	if c := o.compareBounds(al, bl, a.Flags&ranges.LbInc != 0, b.Flags&ranges.LbInc != 0, true); c != 0 {
		return c
	}
	return o.compareBounds(au, bu, a.Flags&ranges.UbInc != 0, b.Flags&ranges.UbInc != 0, false)
}

// compareBounds is range_cmp_bounds for two lower or two upper bounds, nil for infinity.
func (o *rangeOrder) compareBounds(a, b []byte, aInc, bInc, lower bool) int {
	side := 1 // the place of an infinite or exclusive upper bound, from b
	if lower {
		side = -1
	}
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return side
	case b == nil:
		return -side
	}
	if c := o.compare(a, b); c != 0 || aInc == bInc {
		return c
	} else if aInc {
		return side // an exclusive bound is further inside
	}
	return -side
}
