package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// binaryElemOID is the OID of an array's element type if the type has a binary form here.
func binaryElemOID(ctx *Context, elem catalog.Type) uint32 {
	if elem.Name == "char" && len(elem.Args) == 0 {
		return catalog.OIDChar
	}
	if oid, _, _, _, ok := array.ElemTypeInfo(elem.Name); ok {
		return oid
	}
	if ctx == nil {
		return 0
	}
	oid := functionCatalog(ctx).TypeOID(elem)
	if oid < parsefunc.FirstGenbkiObjectID && !binaryRecvTypes[elem.Name] && !binaryTextTypes[elem.Name] {
		if _, isRange := lookupRangeTypeForIO(elem.Name, ctx); !isRange && !isMultirangeTypeName(ctx, elem.Name) {
			return 0
		}
	}
	return oid
}

// arraySendBinary is array_send.
func arraySendBinary(ctx *Context, t catalog.Type, d Datum) ([]byte, error) {
	elem := t
	elem.IsArray = false
	oid := binaryElemOID(ctx, elem)
	if oid == 0 {
		return nil, rejectBinaryCopyArray(t)
	}
	text := d.Format()
	if d.Kind == KindString {
		text = d.StringValue()
	}
	v, perr := array.Parse(text, array.ElemDelim(elem.Name))
	if perr != nil {
		return nil, arrayInputError(perr, 0)
	}
	hasNull := int32(0)
	for _, e := range v.Elems {
		if e.Null {
			hasNull = 1
		}
	}
	out := make([]byte, 0, 20+8*len(v.Elems))
	out = appendInt32(out, int32(len(v.Dims)))
	out = appendInt32(out, hasNull)
	out = appendInt32(out, int32(oid))
	for i := range v.Dims {
		out = appendInt32(out, int32(v.Dims[i]))
		out = appendInt32(out, int32(v.Lower[i]))
	}
	for _, e := range v.Elems {
		if e.Null {
			out = appendInt32(out, -1)
			continue
		}
		// The element's input function, so that its send function gets what it expects.
		ed, ok := elemInput(ctx, elem.Name, e.Text)
		if !ok {
			var err error
			if ctx == nil || receivedWithoutCatalog(elem) {
				ed, err = copyTextToDatum(elem, []byte(e.Text), "")
			} else {
				ed, err = typedFieldInput(ctx, elem, e.Text, 0)
			}
			if err != nil {
				return nil, err
			}
		}
		b, err := sendValue(ctx, elem, ed)
		if err != nil {
			return nil, err
		}
		out = append(appendInt32(out, int32(len(b))), b...)
	}
	return out, nil
}

// arrayRecvBinary is array_recv. It returns the text of array_out, which is how goopg
// carries an array.
func arrayRecvBinary(ctx *Context, t catalog.Type, payload []byte) (Datum, error) {
	elem := t
	elem.IsArray = false
	oid := binaryElemOID(ctx, elem)
	if oid == 0 {
		return Datum{}, rejectBinaryCopyArray(t)
	}
	m := message{buf: payload}
	ndim, flags, got := m.int32(), m.int32(), uint32(m.int32())
	switch {
	case m.err != nil:
		return Datum{}, m.err
	case ndim < 0:
		return Datum{}, &ExecError{Code: "22P03", Message: fmt.Sprintf("invalid number of dimensions: %d", ndim)}
	case ndim > 6: // MAXDIM
		return Datum{}, &ExecError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (6)", ndim)}
	case flags != 0 && flags != 1:
		return Datum{}, &ExecError{Code: "22P03", Message: "invalid array flags"}
	case got != oid && got < parsefunc.FirstGenbkiObjectID && oid < parsefunc.FirstGenbkiObjectID:
		// Only the OIDs of built-in types are the same everywhere.
		return Datum{}, &ExecError{Code: "42804", Message: fmt.Sprintf("binary data has array element type %d (%s) instead of expected %d (%s)",
			got, formatTypeWithTypmod(ctx, got, -1), oid, formatTypeWithTypmod(ctx, oid, -1))}
	}
	var v array.Value
	items := int64(1)
	for i := int32(0); i < ndim; i++ {
		dim, lower := m.int32(), m.int32()
		if m.err != nil {
			return Datum{}, m.err
		}
		// ArrayGetNItems and ArrayCheckBounds
		if items *= int64(dim); dim < 0 || items > 134217727 {
			return Datum{}, &ExecError{Code: "54000", Message: "array size exceeds the maximum allowed (134217727)"}
		}
		if int64(lower)+int64(dim) > 1<<31-1 {
			return Datum{}, &ExecError{Code: "54000", Message: fmt.Sprintf("array lower bound is too large: %d", lower)}
		}
		v.Dims, v.Lower = append(v.Dims, int(dim)), append(v.Lower, int(lower))
	}
	if ndim == 0 || items == 0 {
		return NewStringDatum("{}"), m.end()
	}
	for ; items > 0; items-- {
		size := m.int32()
		if m.err != nil {
			return Datum{}, m.err
		}
		if size == -1 {
			if err := checkNullOf(ctx, elem); err != nil {
				return Datum{}, err
			}
			v.Elems = append(v.Elems, array.Elem{Null: true})
			continue
		}
		if size < -1 || int(size) > len(m.buf) {
			return Datum{}, &ExecError{Code: "22P03", Message: "insufficient data left in message"}
		}
		ed, err := recvValue(ctx, elem, m.bytes(int(size)))
		if err != nil {
			return Datum{}, leftoverError(err, "improper binary format in array element %d", len(v.Elems)+1)
		}
		// The canonical styles in which goopg stores arrays.
		v.Elems = append(v.Elems, array.Elem{Text: outputTextStyled(ctx, elem, ed, &CanonicalOutputStyle)})
	}
	if err := m.end(); err != nil {
		return Datum{}, err
	}
	return NewStringDatum(v.Text(array.ElemDelim(elem.Name))), nil
}
