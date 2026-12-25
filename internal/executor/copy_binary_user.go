package executor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// The send and receive functions of the types that hold values of other types: composite
// types, ranges, multiranges and domains.

// receivedWithoutCatalog reports a built-in type that is no array, range or multirange.
func receivedWithoutCatalog(t catalog.Type) bool {
	return !t.IsArray && (binaryRecvTypes[t.Name] || binaryTextTypes[t.Name])
}

// sendValue is the send function of t. Without ctx only built-in types are known.
func sendValue(ctx *Context, t catalog.Type, d Datum) ([]byte, error) {
	if elem, ok := strings.CutSuffix(t.Name, "[]"); ok {
		t.Name, t.IsArray = elem, true
	}
	if t.IsArray {
		return arraySendBinary(ctx, t, d)
	}
	if ctx == nil || receivedWithoutCatalog(t) {
		return datumToCopyBinary(t, d)
	}
	name := columnTypeName(ctx, t)
	if c, err := domainOfType(ctx, name); err != nil {
		return nil, err
	} else if c != nil {
		return sendValue(ctx, c.base, d)
	}
	if fields, ok := compositeCastTarget(ctx, name); ok {
		return recordSend(ctx, fields, d)
	}
	if elem, ok := multirangeElementType(ctx, name); ok {
		parts, err := splitMultirange(d.StringValue(), 0)
		if err != nil {
			return nil, err
		}
		out := appendInt32(nil, int32(len(parts)))
		for _, p := range parts {
			b, err := sendValue(ctx, catalog.Type{Name: elem}, NewStringDatum(p))
			if err != nil {
				return nil, err
			}
			out = append(appendInt32(out, int32(len(b))), b...)
		}
		return out, nil
	}
	if _, ok := lookupRangeTypeForIO(name, ctx); ok {
		return rangeSend(ctx, name, d)
	}
	if baseTypeNamed(ctx, name) != nil { // checkBinaryBase
		return []byte(d.StringValue()), checkBinaryText(ctx, name, true)
	}
	if !hasBinaryForm(ctx, name) {
		return nil, noBinaryForm(t)
	}
	return datumToCopyBinary(t, d)
}

// recvValue is the receive function of t.
func recvValue(ctx *Context, t catalog.Type, payload []byte) (Datum, error) {
	if t.IsArray {
		return arrayRecvBinary(ctx, t, payload)
	}
	if ctx == nil || receivedWithoutCatalog(t) {
		return copyBinaryToDatum(t, payload)
	}
	name := columnTypeName(ctx, t)
	if c, err := domainOfType(ctx, name); err != nil {
		return NullDatum, err
	} else if c != nil {
		d, err := recvValue(ctx, c.base, payload)
		if err == nil {
			err = c.check(ctx, d)
		}
		return d, err
	}
	if fields, ok := compositeCastTarget(ctx, name); ok {
		return recordRecv(ctx, name, fields, payload)
	}
	if elem, ok := multirangeElementType(ctx, name); ok {
		m := message{buf: payload}
		parts := make([]string, 0, 4)
		for n := m.int32(); n > 0 && m.err == nil; n-- {
			b := m.bytes(int(m.int32()))
			if m.err != nil {
				break
			}
			r, err := recvValue(ctx, catalog.Type{Name: elem}, b)
			if err != nil {
				return NullDatum, err
			}
			parts = append(parts, r.StringValue())
		}
		if err := m.end(); err != nil {
			return NullDatum, err
		}
		return evalCast(NewStringDatum("{"+strings.Join(parts, ",")+"}"), name, 0, ctx)
	}
	if _, ok := lookupRangeTypeForIO(name, ctx); ok {
		return rangeRecv(ctx, name, payload)
	}
	if et, ok := enumInputType(ctx, name); ok {
		_, err := enumIn(ctx, et, string(payload), 0)
		return NewStringDatum(string(payload)), err
	}
	if baseTypeNamed(ctx, name) != nil {
		if err := checkBinaryText(ctx, name, false); err != nil {
			return NullDatum, err
		}
		return copyBinaryToDatum(catalog.Type{Name: "text"}, payload)
	}
	if !hasBinaryForm(ctx, name) {
		return NullDatum, noBinaryForm(t)
	}
	return copyBinaryToDatum(t, payload)
}

// baseTypeNamed is the base type a user made with name, or nil. hstore is one with values of
// its own.
func baseTypeNamed(ctx *Context, name string) *catalog.CompositeType {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || isHstoreTypeName(name) {
		return nil
	}
	if ct := im.LookupCompositeType(name, ctx.CurrentDatabaseOid); ct != nil && ct.Base != nil {
		return ct
	}
	return nil
}

// checkBinaryText checks that the send or receive function of the base type name
// (getTypeBinaryOutputInfo, getTypeBinaryInputInfo) is that of a string type, whose binary
// form is the text. goopg keeps the values of such a type as text and cannot run another one.
func checkBinaryText(ctx *Context, name string, send bool) error {
	ct := baseTypeNamed(ctx, name)
	fn, direction, suffix := ct.Base.Receive, "input", "recv"
	if send {
		fn, direction, suffix = ct.Base.Send, "output", "send"
	}
	if fn == 0 {
		return &ExecError{Code: "42883", Message: fmt.Sprintf("no binary %s function available for type %s", direction, formatTypeWithTypmod(ctx, ct.OID, -1))}
	}
	if r := routineRegistry(ctx).LookupByOID(fn); r != nil && r.Language == "internal" {
		switch strings.TrimSuffix(strings.TrimSpace(r.Body), suffix) {
		case "varchar", "text", "bpchar", "unknown":
			return nil
		}
	}
	return noBinaryForm(catalog.Type{Name: ct.Name})
}

// checkBinaryBase refuses a column at the start of a binary COPY, whether or not there are
// rows. The elements of an array are looked up with the first value.
func checkBinaryBase(ctx *Context, c catalog.Column, send bool) error {
	t := columnDeclaredType(ctx, c)
	if t.IsArray || receivedWithoutCatalog(t) {
		return nil
	}
	name := columnTypeName(ctx, t)
	if d, err := domainOfType(ctx, name); err != nil {
		return err
	} else if d != nil {
		if d.base.IsArray {
			return nil
		}
		name = columnTypeName(ctx, d.base)
	}
	if baseTypeNamed(ctx, name) == nil {
		return nil
	}
	return checkBinaryText(ctx, name, send)
}

// hasBinaryForm reports a type that datumToCopyBinary and copyBinaryToDatum know, or an enum.
func hasBinaryForm(ctx *Context, name string) bool {
	switch name {
	case "", "smallserial", "serial2", "int", "serial", "serial4", "bigserial", "serial8", "double", "float",
		"time without time zone", "time with time zone", "bit varying", "cstring":
		return true
	}
	if binaryRecvTypes[name] || binaryTextTypes[name] || isHstoreTypeName(name) {
		return true
	}
	_, enum := enumInputType(ctx, name)
	return enum
}

func noBinaryForm(t catalog.Type) error {
	return &ExecError{Code: "0A000", Message: "binary COPY of type " + t.Name + " is not supported"}
}

func multirangeElementType(ctx *Context, name string) (string, bool) {
	if !isMultirangeTypeName(ctx, name) {
		return "", false
	}
	return multirangeElement(ctx, name)
}

// message reads as the pq_getmsg functions do; after an error it gives zeros.
type message struct {
	buf []byte
	err error
}

func (m *message) bytes(n int) []byte {
	if m.err != nil {
		return nil
	}
	if n < 0 || n > len(m.buf) {
		m.err = &ExecError{Code: "08P01", Message: "insufficient data left in message"}
		return nil
	}
	b := m.buf[:n]
	m.buf = m.buf[n:]
	return b
}

func (m *message) int32() int32 {
	b := m.bytes(4)
	if b == nil {
		return 0
	}
	return int32(binary.BigEndian.Uint32(b))
}

func (m *message) end() error {
	if m.err == nil && len(m.buf) != 0 {
		m.err = &ExecError{Code: "22P03", Message: "incorrect binary data format"}
	}
	return m.err
}

// leftoverError is err, or if a receive function did not take all bytes the message of
// the function that called it.
func leftoverError(err error, format string, n int) error {
	var ee *ExecError
	if errors.As(err, &ee) && ee.Code == "22P03" && ee.Message == "incorrect binary data format" {
		return &ExecError{Code: "22P03", Message: fmt.Sprintf(format, n)}
	}
	return err
}

// recordSend is record_send.
func recordSend(ctx *Context, fields []catalog.Column, d Datum) ([]byte, error) {
	vals, nulls, err := parseRecordText(d.StringValue())
	if err != nil {
		return nil, err
	}
	types := functionCatalog(ctx)
	out := appendInt32(nil, int32(len(fields)))
	for i, f := range fields {
		typ := columnDeclaredType(ctx, f)
		oid := types.TypeOID(typ)
		if oid == 0 {
			return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for type %s", typ.Name)}
		}
		out = appendInt32(out, int32(oid))
		if i >= len(vals) || nulls[i] {
			out = appendInt32(out, -1)
			continue
		}
		v, err := typedFieldInput(ctx, typ, vals[i], 0)
		if err != nil {
			return nil, err
		}
		b, err := sendValue(ctx, typ, v)
		if err != nil {
			return nil, err
		}
		out = append(appendInt32(out, int32(len(b))), b...)
	}
	return out, nil
}

// recordRecv is record_recv.
func recordRecv(ctx *Context, name string, fields []catalog.Column, payload []byte) (Datum, error) {
	m := message{buf: payload}
	n := m.int32()
	if m.err != nil {
		return NullDatum, m.err
	}
	if int(n) != len(fields) {
		return NullDatum, &ExecError{Code: "42804", Message: fmt.Sprintf("wrong number of columns: %d, expected %d", n, len(fields))}
	}
	types := functionCatalog(ctx)
	parts := make([]string, len(fields))
	for i, f := range fields {
		typ := columnDeclaredType(ctx, f)
		oid, got := types.TypeOID(typ), uint32(m.int32())
		if m.err != nil {
			return NullDatum, m.err
		}
		// Only the OIDs of built-in types are the same everywhere.
		if got != oid && got < parsefunc.FirstGenbkiObjectID && oid < parsefunc.FirstGenbkiObjectID {
			return NullDatum, &ExecError{Code: "42804", Message: fmt.Sprintf("binary data has type %d (%s) instead of expected %d (%s) in record column %d",
				got, formatTypeWithTypmod(ctx, got, -1), oid, formatTypeWithTypmod(ctx, oid, -1), i+1)}
		}
		size := m.int32()
		if m.err != nil {
			return NullDatum, m.err
		}
		if size == -1 {
			if err := checkNullOf(ctx, typ); err != nil {
				return NullDatum, err
			}
			continue
		}
		if size < -1 || int(size) > len(m.buf) {
			return NullDatum, &ExecError{Code: "22P03", Message: "insufficient data left in message"}
		}
		v, err := recvValue(ctx, typ, m.bytes(int(size)))
		if err != nil {
			return NullDatum, leftoverError(err, "improper binary format in record column %d", i+1)
		}
		if v, err = applyColumnLength(ctx, f.Name, f.Type, v); err != nil {
			return NullDatum, err
		}
		parts[i] = recordFieldQuote(fieldText(ctx, f.Type, v))
	}
	if err := m.end(); err != nil {
		return NullDatum, err
	}
	return NewStringDatum("(" + strings.Join(parts, ",") + ")"), nil
}

// rangeSend is range_send.
func rangeSend(ctx *Context, name string, d Datum) ([]byte, error) {
	r, err := rangeDeserialize(name, d.StringValue(), 0, ctx)
	if err != nil {
		return nil, err
	}
	if r.empty {
		return []byte{rangeFlagEmpty}, nil
	}
	out := []byte{0}
	for _, b := range []struct {
		bound    rangeBound
		inc, inf byte
	}{{r.lower, rangeFlagLbInc, rangeFlagLbInf}, {r.upper, rangeFlagUbInc, rangeFlagUbInf}} {
		if b.bound.infinite {
			out[0] |= b.inf
			continue
		}
		if b.bound.inclusive {
			out[0] |= b.inc
		}
		v, err := sendValue(ctx, catalog.Type{Name: r.info.subtype}, b.bound.val)
		if err != nil {
			return nil, err
		}
		out = append(appendInt32(out, int32(len(v))), v...)
	}
	return out, nil
}

// rangeRecv is range_recv.
func rangeRecv(ctx *Context, name string, payload []byte) (Datum, error) {
	info, _ := lookupRangeTypeForIO(name, ctx)
	m := message{buf: payload}
	b := m.bytes(1)
	if m.err != nil {
		return NullDatum, &ExecError{Code: "08P01", Message: "no data left in message"}
	}
	flags := b[0] & (rangeFlagEmpty | rangeFlagLbInc | rangeFlagLbInf | rangeFlagUbInc | rangeFlagUbInf)
	bound := func() (Datum, error) {
		v := m.bytes(int(m.int32()))
		if m.err != nil {
			return NullDatum, m.err
		}
		return recvValue(ctx, catalog.Type{Name: info.subtype}, v)
	}
	var err error
	lower := rangeBound{lower: true, infinite: flags&rangeFlagLbInf != 0, inclusive: flags&rangeFlagLbInc != 0}
	upper := rangeBound{infinite: flags&rangeFlagUbInf != 0, inclusive: flags&rangeFlagUbInc != 0}
	if rangeHasLbound(flags) {
		if lower.val, err = bound(); err != nil {
			return NullDatum, err
		}
	}
	if rangeHasUbound(flags) {
		if upper.val, err = bound(); err != nil {
			return NullDatum, err
		}
	}
	if err := m.end(); err != nil {
		return NullDatum, err
	}
	s, err := rangeMakeText(info, lower, upper, flags&rangeFlagEmpty != 0, 0, ctx)
	return NewStringDatum(s), err
}
