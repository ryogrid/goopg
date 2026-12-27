package xlog

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/ranges"
)

// RowDef has the attributes of a composite type or of the row type of a relation by
// number, for the values in a tuple. That of a range or multirange type has two, the
// bounds.
type RowDef struct {
	OID   uint32
	Attrs []AttrDef
}

type AttrDef struct {
	Name    string
	Dropped bool
	Type    catalog.Type
	Enum    *catalog.EnumType `json:",omitempty"`
	Row     *RowDef           `json:",omitempty"`
	// Of a dropped attribute whose type is not known.
	Len   int16
	Align byte
}

func rowDefFor(c *catalog.InMemory, t catalog.Type, db uint32) *RowDef {
	if catalog.IsRangeClass(t.Class) {
		return rangeDefFor(c, t, db)
	} else if t.Class != catalog.ClassComposite {
		return nil
	}
	rt, ok := c.RowTypeOf(t, db)
	if !ok {
		return nil
	}
	def := &RowDef{OID: rt.OID, Attrs: make([]AttrDef, len(rt.Attrs))}
	for i := range rt.Attrs {
		a := &rt.Attrs[i]
		def.Attrs[i] = AttrDef{Name: a.Name, Dropped: a.Dropped, Type: a.Type, Len: a.Len, Align: a.Align}
		if !a.Dropped {
			def.Attrs[i].Enum, def.Attrs[i].Row = c.EnumOfColumn(&a.Column, db), rowDefFor(c, a.Type, db)
		}
	}
	return def
}

func rangeDefFor(c *catalog.InMemory, t catalog.Type, db uint32) *RowDef {
	r, multi := c.RangeOf(t, db)
	if r == nil {
		return nil
	}
	oid := r.OID
	if multi {
		oid = r.MultirangeOID
	}
	bound := AttrDef{Name: r.Sub.Name, Type: r.Sub.Type, Enum: c.EnumOfColumn(&r.Sub, db), Row: rowDefFor(c, r.Sub.Type, db)}
	return &RowDef{OID: oid, Attrs: []AttrDef{bound, bound}}
}

// sameRow says that two states of a row type give the same text.
func sameRow(a, b *RowDef) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && a.OID == b.OID && slices.EqualFunc(a.Attrs, b.Attrs, func(x, y AttrDef) bool {
		return x.Dropped == y.Dropped && x.Type.Name == y.Type.Name && x.Type.IsArray == y.Type.IsArray &&
			x.Type.RowTypeOID == y.Type.RowTypeOID && slices.Equal(x.Type.Args, y.Type.Args) &&
			sameLabels(x.Enum, y.Enum) && sameRow(x.Row, y.Row)
	})
}

// userValue is a value of a type with a stored form of its own.
type userValue struct {
	t    *catalog.Type
	enum *catalog.EnumType
	row  *RowDef
}

// decode gives the text of the value at the start of data and its length.
func (u userValue) decode(data []byte, regOut func(string, uint32) string) ([]byte, int, error) {
	if u.t.Class == catalog.ClassEnum && !u.t.IsArray {
		if len(data) < 4 {
			return nil, 0, fmt.Errorf("enum: short read")
		}
		text, err := u.text(data[:4], regOut)
		return text, 4, err
	}
	payload, n, err := pgoDecodePhysicalVarlena(data)
	if err != nil {
		return nil, 0, err
	}
	text, err := u.text(payload, regOut)
	return text, n, err
}

// text is the text of a value whose length has been read.
func (u userValue) text(payload []byte, regOut func(string, uint32) string) ([]byte, error) {
	if u.t.IsArray {
		elem := *u.t
		elem.IsArray = false
		e := userValue{t: &elem, enum: u.enum, row: u.row}
		s, err := array.RenderTextStyled(u.t.Name, payload, array.OutputStyle{Elem: &array.ElemReader{
			Align: catalog.PhysicalTypeAlignName(elem),
			Text: func(data []byte) (string, int, error) {
				text, n, err := e.decode(data, regOut)
				return string(text), n, err
			},
		}})
		return []byte(s), err
	}
	if u.t.Class == catalog.ClassEnum {
		if oid := binary.LittleEndian.Uint32(payload); u.enum != nil {
			if v := u.enum.ByOID(oid); v != nil {
				return []byte(v.Label), nil
			}
		}
		return nil, fmt.Errorf("invalid internal value for enum: %d", binary.LittleEndian.Uint32(payload))
	}
	if u.row == nil {
		return nil, fmt.Errorf("the attributes of type %s are not known", u.t.Name)
	}
	if u.t.Class != catalog.ClassComposite {
		return u.row.rangeText(payload, catalog.IsMultirangeClass(u.t.Class), regOut)
	}
	return u.row.text(payload, regOut)
}

// rangeText is range_out or multirange_out.
func (r *RowDef) rangeText(p []byte, multi bool, regOut func(string, uint32) string) ([]byte, error) {
	parts, err := ranges.Read(p, multi, r.OID, catalog.PhysicalTypeAlignName(r.Attrs[0].Type))
	if err != nil {
		return nil, err
	}
	var out []byte
	for i, part := range parts {
		var texts [2]string
		off := 0
		for j := range r.Attrs {
			if part.Bitmap()>>j&1 == 0 {
				continue
			}
			text, end, err := r.Attrs[j].decode(part.Bounds, off, regOut)
			if err != nil {
				return nil, err
			}
			texts[j], off = string(text), end
		}
		if i > 0 {
			out = append(out, ',')
		}
		out = ranges.AppendText(out, part.Flags, texts[0], texts[1])
	}
	if multi {
		out = append(append([]byte{'{'}, out...), '}')
	}
	return out, nil
}

// text is record_out of a stored value without its length.
func (r *RowDef) text(p []byte, regOut func(string, uint32) string) ([]byte, error) {
	const header = storage.SizeOfHeapTupleHeaderData - 4
	bad := fmt.Errorf("invalid composite value")
	if len(p) < header {
		return nil, bad
	}
	natts, hoff := int(binary.LittleEndian.Uint16(p[14:])&storage.HeapNattsMask), int(p[18])-4
	if hoff < header || hoff > len(p) || header+(natts+7)/8 > len(p) {
		return nil, bad
	}
	var bitmap []byte
	if binary.LittleEndian.Uint16(p[16:])&storage.HeapHasNull != 0 {
		bitmap = p[header:]
	}
	data, off := p[hoff:], 0
	out := []byte{'('}
	first := true
	for i := range r.Attrs {
		a := &r.Attrs[i]
		if !a.Dropped {
			if !first {
				out = append(out, ',')
			}
			first = false
		}
		if i >= natts || bitmap != nil && bitmap[i/8]>>(i%8)&1 == 0 {
			continue
		}
		text, n, err := a.decode(data, off, regOut)
		if err != nil {
			return nil, fmt.Errorf("attribute \"%s\": %w", a.Name, err)
		}
		if off = n; !a.Dropped {
			out = array.QuoteRecordField(append(out, text...), len(out))
		}
	}
	return append(out, ')'), nil
}

// decode reads the attribute that begins at off or after the padding there, and gives
// the offset of its end.
func (a *AttrDef) decode(data []byte, off int, regOut func(string, uint32) string) ([]byte, int, error) {
	align, varlena := catalog.PhysicalTypeAlignName(a.Type), catalog.PhysicalTypeIsVarlena(a.Type)
	untyped := a.Dropped && a.Type.Name == ""
	if untyped {
		align, varlena = map[byte]int{'c': 1, 's': 2, 'i': 4, 'd': 8}[a.Align], a.Len < 0
	}
	off = catalog.AttAlignPointer(data, off, align, varlena)
	if off >= len(data) {
		return nil, 0, fmt.Errorf("the value is truncated")
	}
	var text []byte
	var n int
	var err error
	switch {
	case untyped && !varlena:
		n = int(a.Len)
	case untyped:
		_, n, err = pgoDecodePhysicalVarlena(data[off:])
	case a.Type.Class != 0:
		text, n, err = userValue{t: &a.Type, enum: a.Enum, row: a.Row}.decode(data[off:], regOut)
	default:
		text, n, err = pgoDecodePhysicalValue(a.Type, data[off:], regOut)
	}
	return text, off + n, err
}
