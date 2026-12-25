package executor

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// arraySendBinary is array_send (arrayfuncs.c) for an array
// column: ndim (int4), the has-nulls flag (int4), the element type OID
// (int4), then per dimension its length and lower bound (int4 each), then
// each element as an int4 length (-1 for NULL) followed by the element's
// own send format. An empty array is ndim 0 with no dimension entries.
// elemType is the column's catalog.Type with IsArray cleared.
func arraySendBinary(t catalog.Type, d Datum) ([]byte, error) {
	elemType := t
	elemType.IsArray = false
	elemOID, _, _, _, ok := array.ElemTypeInfo(elemType.Name)
	if !ok {
		return nil, rejectBinaryCopyArray(t)
	}
	text := d.Format()
	if d.Kind == KindString {
		text = d.StringValue()
	}
	a, err := readArray(text, array.ElemDelim(elemType.Name))
	if err != nil {
		return nil, err
	}
	elems := a.elems
	out := make([]byte, 0, 20+8*len(elems))
	if len(elems) == 0 {
		out = appendInt32(out, 0)
		out = appendInt32(out, 0)
		out = appendInt32(out, int32(elemOID))
		return out, nil
	}
	hasNull := false
	for _, e := range elems {
		if e.isNull() {
			hasNull = true
		}
	}
	out = appendInt32(out, int32(len(a.dims)))
	if hasNull {
		out = appendInt32(out, 1)
	} else {
		out = appendInt32(out, 0)
	}
	out = appendInt32(out, int32(elemOID))
	for k, d := range a.dims {
		out = appendInt32(out, int32(d))
		out = appendInt32(out, int32(a.lbounds[k]))
	}
	for _, e := range elems {
		if e.isNull() {
			out = appendInt32(out, -1)
			continue
		}
		// COPY's text input for the element type (array_in's element
		// input), so every element arrives as the Datum its send expects.
		ed, ok := elemInput(nil, elemType.Name, e.Text)
		if !ok {
			var err error
			if ed, err = copyTextToDatum(elemType, []byte(e.Text), ""); err != nil {
				return nil, err
			}
		}
		b, err := datumToCopyBinary(elemType, ed)
		if err != nil {
			return nil, err
		}
		out = appendInt32(out, int32(len(b)))
		out = append(out, b...)
	}
	return out, nil
}

// arrayRecvBinary is array_recv: it checks the
// element type OID against the column's element type, as array_recv does
// ("binary data has array element type %u (%s) instead of expected %u
// (%s)"), decodes each element with its receive function, and returns
// array_out's text, which is how goopg carries an array value.
func arrayRecvBinary(t catalog.Type, payload []byte) (Datum, error) {
	elemType := t
	elemType.IsArray = false
	elemOID, _, _, _, ok := array.ElemTypeInfo(elemType.Name)
	if !ok {
		return Datum{}, rejectBinaryCopyArray(t)
	}
	bad := func() (Datum, error) {
		return Datum{}, &ExecError{Code: "22P03", Message: "incorrect binary data format"}
	}
	if len(payload) < 12 {
		return bad()
	}
	ndim := int32(binary.BigEndian.Uint32(payload[0:4]))
	gotOID := binary.BigEndian.Uint32(payload[8:12])
	if gotOID != elemOID {
		return Datum{}, &ExecError{Code: "42804", Message: fmt.Sprintf("binary data has array element type %d instead of expected %d", gotOID, elemOID)}
	}
	if ndim == 0 {
		return NewStringDatum("{}"), nil
	}
	if ndim < 0 {
		return Datum{}, &ExecError{Code: "22P03", Message: fmt.Sprintf("invalid number of dimensions: %d", ndim)}
	}
	if ndim > array.MaxDim {
		return Datum{}, &ExecError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", ndim, array.MaxDim)}
	}
	off := 12 + 8*int(ndim)
	if len(payload) < off {
		return bad()
	}
	a := mdArray{dims: make([]int, ndim), lbounds: make([]int, ndim)}
	n := 1
	for k := range a.dims {
		a.dims[k] = int(int32(binary.BigEndian.Uint32(payload[12+8*k:])))
		a.lbounds[k] = int(int32(binary.BigEndian.Uint32(payload[16+8*k:])))
	}
	if err := checkArrayBounds(a.dims, a.lbounds); err != nil {
		return Datum{}, err
	}
	for _, d := range a.dims {
		n *= d
	}
	if n == 0 {
		return NewStringDatum("{}"), nil
	}
	if n > (len(payload)-off)/4 {
		return bad()
	}
	a.elems = make([]textArrayElem, n)
	for i := 0; i < n; i++ {
		if off+4 > len(payload) {
			return bad()
		}
		l := int(int32(binary.BigEndian.Uint32(payload[off : off+4])))
		off += 4
		if l < 0 {
			a.elems[i] = newArrayElem("", true)
			continue
		}
		if off+l > len(payload) {
			return bad()
		}
		ed, err := copyBinaryToDatum(elemType, payload[off:off+l])
		if err != nil {
			return Datum{}, err
		}
		off += l
		// array_out's element output: the element type's text form in the
		// canonical ISO / hex styles goopg stores arrays in.
		a.elems[i] = newArrayElem(outputTextStyled(nil, elemType, ed, &CanonicalOutputStyle), false)
	}
	if off != len(payload) {
		return bad()
	}
	return NewStringDatum(a.text(array.ElemDelim(elemType.Name))), nil
}
