package executor

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/fixedgeo"
	"github.com/goopg/goopg/internal/nodes"
)

// User-table array columns (e.g. `p int4[]`) carry catalog.Type{Name:"int4",
// IsArray:true}: Name holds the ELEMENT type and IsArray marks the array-ness.
// Their runtime value is the array text literal "{1,2,3}" produced by the
// array_construct evaluator (expr.go) as a KindString datum.
//
// On disk an array is a PG-native ArrayType varlena blob so the heap layout,
// pg_attribute.atttypid (_int4 = OID 1007) and any external reader stay
// PG-faithful. The blob round-trips back to the same "{1,2,3}" text on read.
// M0118-0002 (predicate-gin enabler, design 0118-0138).
//
// Layout of a 1-D, no-NULL ArrayType (n dimensions have n dims, then n lbounds):
//
//	[0:4]   varlena header   = total_size << 2   (uncompressed, LE)
//	[4:8]   ndim             = 1
//	[8:12]  dataoffset       = 0   (no null bitmap)
//	[12:16] elemtype         = element pg_type OID
//	[16:20] dims[0]          = element count
//	[20:24] lbound[0]        = 1   (PG arrays are 1-based by default)
//	[24:]   element data, each at its typalign boundary (relative to offset 24,
//	        which is already MAXALIGN'd so 8-byte elements stay aligned)
const arrayHeaderSize = 24 // bytes 0..23: varlena + ndim + dataoffset + elemtype + dims[0] + lbound[0]

// arrayElemTypeInfo returns the element pg_type OID, fixed byte width (-1 for
// varlena), and storage alignment for an array element type name. ok is false
// for an unsupported element type.
// The table itself lives in internal/pgarray so the logical-replication decoder
// (internal/wal/pgoutput.go), which cannot import the executor, reads the same
// on-disk blobs through the same element table and renderer. M0119-0006.
func arrayElemTypeInfo(elemName string) (oid uint32, size, align int, varlena, ok bool) {
	return array.ElemTypeInfo(elemName)
}

// encodeArrayValuePG encodes an array-typed datum (t.IsArray) into a PG-native
// ArrayType varlena blob. A pre-built blob (KindBytes) passes through verbatim
// — that is how catalog seeders inject ready-made arrays.
func encodeArrayValuePG(t catalog.Type, d Datum) ([]byte, error) {
	return encodeArrayValuePGCtx(t, d, nil, 0)
}

// encodeArrayValuePGCtx is the ctx+pos-carrying sibling of encodeArrayValuePG:
// a reg* element resolves its name→OID through the session catalog
// (regIdentifierInput), so the heap-write paths thread their Context in; the
// no-ctx wrapper (nil ctx, pos 0) is what the test/codec callers that never
// write a user reg*[] column use. M0119-0006 reg* element slice.
func encodeArrayValuePGCtx(t catalog.Type, d Datum, ctx *Context, pos int) ([]byte, error) {
	if d.Kind == KindBytes {
		return d.BytesValue(), nil
	}
	name := t.Name
	if name == "char" && len(t.Args) == 0 {
		name = array.CharElem
	}
	oid, _, align, varlena, ok := arrayElemTypeInfo(name)
	var user storedType
	if t.Class != 0 {
		if ctx == nil {
			ctx = &Context{}
		}
		if user = ctx.storedType(&t); user == nil {
			return nil, unresolvedType(t.Name)
		}
		oid, align, varlena, ok = user.elemOID(), catalog.PhysicalTypeAlignName(catalog.Type{Class: t.Class}), false, true
	}
	if !ok {
		// Unknown element type: fall back to a text-element array so the value
		// still round-trips (the executor never type-checks element contents).
		oid, align, varlena = 25, 4, true
	}
	dims, lower := []int(nil), []int{1}
	var elems []string
	var isNull []bool
	if text := d.StringValue(); arrayTextIsMultiDim(text) {
		v, perr := array.Parse(text, array.ElemDelim(t.Name))
		if perr != nil {
			return nil, arrayInputError(perr, pos)
		}
		dims, lower = v.Dims, v.Lower
		for _, e := range v.Elems {
			elems, isNull = append(elems, e.Text), append(isNull, e.Null)
		}
	} else {
		for _, pe := range parseTextArrayElemsDelim(text, array.ElemDelim(t.Name)) {
			// ReadArrayStr: only the unquoted, unescaped token NULL (any case)
			// is a NULL element; "NULL" quoted is the four-letter string.
			elems, isNull = append(elems, pe.Text), append(isNull, !pe.Quoted && strings.EqualFold(pe.Text, "NULL"))
		}
		dims = []int{len(elems)}
	}
	if len(elems) == 0 {
		return emptyArrayTypeBytes(oid), nil
	}
	if len(t.Args) > 0 {
		for i, e := range elems {
			if isNull[i] {
				continue
			}
			ce, err := applyArrayElemTypmod(ctx, t, e)
			if err != nil {
				return nil, err
			}
			elems[i] = ce
		}
	}
	// A NULL element sets no bit in the null bitmap and takes no data
	// (array_in / construct_md_array). The bitmap follows lbound[0] and
	// dataoffset is ARR_OVERHEAD_WITHNULLS = MAXALIGN(24 + ceil(n/8));
	// an array without NULLs keeps dataoffset 0 and no bitmap.
	// M0149-0046a.
	hasNulls := false
	for _, n := range isNull {
		if n {
			hasNulls = true
			break
		}
	}
	var bitmap []byte
	if hasNulls {
		bitmap = make([]byte, (len(elems)+7)/8)
	}
	var body []byte
	for i, e := range elems {
		if isNull[i] {
			continue
		}
		if hasNulls {
			bitmap[i/8] |= 1 << (i % 8)
		}
		// Align this element relative to the body start (MAXALIGN'd in
		// both layouts, so body-relative alignment matches PG).
		if pad := alignPad(len(body), align); pad > 0 {
			body = append(body, make([]byte, pad)...)
		}
		var eb []byte
		var err error
		if user != nil {
			eb, err = user.encodeElem(e, pos)
		} else {
			eb, err = encodeArrayElem(name, e, varlena, ctx, pos)
		}
		if err != nil {
			return nil, err
		}
		body = append(body, eb...)
	}
	// Upstream construct_md_array (postgres/src/backend/utils/adt/arrayfuncs.c)
	// re-aligns the running length AFTER each element, the last one included, so
	// a PG array's VARSIZE is padded up to the element alignment. goopg used to
	// stop at the final element, which was invisible to any reader (elements are
	// found by count, never by scanning to the end) but made the blob a different
	// SIZE from the one PG writes for the same value — visible to pg_column_size,
	// to a byte-compare against a PG-written tuple, and to pg_amcheck. Pinned on
	// PG 18.3: a 1-element timetz array is 40 bytes = MAXALIGN(24 + 12), a
	// 1-element `\x01` bytea array is 32 = align4(24 + 5). M0119-0006.
	if pad := alignPad(len(body), align); pad > 0 {
		body = append(body, make([]byte, pad)...)
	}
	header := arrayHeaderSize + 8*(len(dims)-1)
	dataStart := header
	dataOffset := 0
	if hasNulls {
		dataStart = header + len(bitmap)
		dataStart += alignPad(dataStart, 8) // MAXALIGN
		dataOffset = dataStart
	}
	total := dataStart + len(body)
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total)<<2)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(dims)))
	binary.LittleEndian.PutUint32(buf[8:12], uint32(dataOffset)) // 0 = no nulls
	binary.LittleEndian.PutUint32(buf[12:16], oid)               // elemtype
	for i := range dims {
		binary.LittleEndian.PutUint32(buf[16+4*i:], uint32(int32(dims[i])))
		binary.LittleEndian.PutUint32(buf[16+4*(len(dims)+i):], uint32(int32(lower[i])))
	}
	copy(buf[header:], bitmap)
	copy(buf[dataStart:], body)
	return buf, nil
}

// applyArrayElemTypmod applies an array column's declared typmod to one
// element, as PG's array_in does by calling the element type's input function
// with the column's typmod for every element (arrayfuncs.c ReadArrayStr →
// InputFunctionCallSafe(..., typmod)): varchar(n) and char(n) check the length
// (trailing spaces trimmed first) and char(n) pads; numeric(p,s) rounds and
// checks the precision (apply_typmod); the types of time round theirs. The scalar arms are the same code the
// column paths use. M0149-0001h1a46.
func applyArrayElemTypmod(ctx *Context, t catalog.Type, e string) (string, error) {
	t.IsArray = false
	switch t.Name {
	case "interval":
		d, err := roundIntervalDatumToTypmod(NewStringDatum(e), intervalColumnTypmod(t))
		if err != nil {
			return "", err
		}
		return fieldText(ctx, t, d), nil
	case "timestamp", "timestamp without time zone", "timestamptz", "timestamp with time zone":
		d, err := evalCast(NewStringDatum(e), t.Name, 0, ctx)
		if err != nil {
			return "", err
		}
		return fieldText(ctx, t, roundTimestampDatumToPrecision(d, timeColumnPrecision(t))), nil
	case "time", "time without time zone", "timetz", "time with time zone":
		d, err := evalCast(NewStringDatum(e), t.Name, 0, ctx)
		if err != nil {
			return "", err
		}
		return fieldText(ctx, t, roundTimeDatumToPrecision(d, timeColumnPrecision(t))), nil
	case "bit", "varbit", "bit varying":
		return coerceTextLikeDatum(t, NewStringDatum(e))
	case "varchar", "character varying":
		return coerceTextLikeDatum(catalog.Type{Name: "varchar", Args: t.Args}, NewStringDatum(e))
	case "bpchar", "char", "character":
		return coerceTextLikeDatum(catalog.Type{Name: "bpchar", Args: t.Args}, NewStringDatum(e))
	case "numeric", "decimal":
		prec, scale, ok := numericColumnTypmod(t)
		if !ok {
			return e, nil
		}
		d, err := applyNumericTypmod(NewStringDatum(strings.TrimSpace(e)), prec, scale)
		if err != nil {
			return "", err
		}
		if d.Kind == KindNumeric {
			return numericText(d), nil
		}
		return e, nil
	}
	name, datetime := datetimeElemName(t.Name)
	if !datetime || len(t.Args) == 0 {
		return e, nil
	}
	d, err := evalCast(NewStringDatum(e), name, 0, nil)
	if err != nil {
		return "", err
	}
	switch name {
	case "time", "timetz":
		d = roundTimeDatumToPrecision(d, t.Args[0])
	case "timestamp", "timestamptz":
		d = roundTimestampDatumToPrecision(d, t.Args[0])
	case "interval":
		if d, err = roundIntervalDatumToTypmod(d, intervalColumnTypmod(t)); err != nil {
			return "", err
		}
	}
	return outputTextStyled(nil, catalog.Type{Name: name}, d, &CanonicalOutputStyle), nil
}

// coerceArrayTextTypmod applies an array column's element typmod to an array literal
// before the row is stored, so the row a RETURNING clause or a trigger sees already
// holds the rounded / padded elements, as it does in PG (the input function ran with the
// typmod). It reports ok=false for a value it leaves to the codec, which applies the
// same typmod again (applyArrayElemTypmod is idempotent). M0149-0001h1a46.
func coerceArrayTextTypmod(ctx *Context, t catalog.Type, text string) (string, bool, error) {
	if len(t.Args) == 0 {
		return "", false, nil
	}
	delim := array.ElemDelim(t.Name)
	v, perr := array.Parse(text, delim)
	if perr != nil {
		return "", false, nil
	}
	for i := range v.Elems {
		if e := &v.Elems[i]; !e.Null {
			var err error
			if e.Text, err = applyArrayElemTypmod(ctx, t, e.Text); err != nil {
				return "", false, err
			}
		}
	}
	return v.Text(delim), true, nil
}

func alignPad(off, align int) int {
	if align <= 1 {
		return 0
	}
	mask := align - 1
	return ((off + mask) &^ mask) - off
}

// encodeArrayElem encodes one array element to its PG in-array representation.
// Fixed-length elements are stored raw (no per-element length header); varlena
// elements use a 4-byte varlena header (the form decodeTextArray expects).
func encodeArrayElem(elemName, e string, varlena bool, ctx *Context, pos int) ([]byte, error) {
	lower := elemName
	if varlena {
		// numeric is the one varlena element whose body is NOT the text the
		// user typed: like the scalar arm in encodeValuePG it stores PG's
		// base-10000 NumericData, so the varlena header wraps that body
		// instead of the decimal string. Every other varlena element type
		// goopg supports (text/varchar/bpchar) IS its own text.
		if lower == "numeric" || lower == "decimal" {
			body, nerr := nodes.NumericBodyFromText(strings.TrimSpace(e))
			if nerr != nil {
				return nil, &ExecError{Code: "22P02",
					Message: fmt.Sprintf("invalid input syntax for type numeric: \"%s\"", e)}
			}
			return array4ByteVarlenaBytes(body), nil
		}
		if lower == "bytea" {
			// Sibling of encodeValuePG's "bytea" arm: an element arrives as the
			// TEXT inside the array literal, which upstream routes through
			// byteain, and the stored body is the RAW bytes. Note the header is
			// array4ByteVarlenaBytes, not the scalar arm's varlenaPayloadBytes:
			// a scalar bytea may use PG's 1-byte short header, while inside an
			// array body the elements are the always-4-byte form at align 4
			// (pinned on PG 18.3: three 1-byte bytea elements make a 48-byte
			// array = 24-byte header + 3 × MAXALIGN-padded 8).
			raw, err := byteaIn(e, 0)
			if err != nil {
				return nil, err
			}
			return array4ByteVarlenaBytes(raw), nil
		}
		return array4ByteVarlena(e), nil
	}
	switch lower {
	case "date", "time", "timestamp", "timestamptz", "timetz":
		// The date-time element images, delegated to the SCALAR encoder rather
		// than re-derived here (Hard-won Rule #2 — the element and the column
		// must produce identical bytes, and every one of these arms already
		// accepts the KindString an array element always is: date/timestamp go
		// through parseCopyTimestamp plus the ±infinity literals, time through
		// parseTimeString, timetz through parseTimeTZString). The widths the
		// element table declares (4/8/8/8/12) are exactly what those arms
		// return, which is what keeps the array body self-describing.
		// date and the timestamps need the session's zone and DateStyle, which the
		// scalar encoder's text arm does not see, so array_in's element input runs
		// here when a session is at hand.
		if ctx != nil && (lower == "date" || lower == "timestamp" || lower == "timestamptz") {
			v, err := evalCast(NewStringDatum(e), lower, pos, ctx)
			if err != nil {
				return nil, err
			}
			return encodeValuePG(catalog.Type{Name: lower}, v)
		}
		return encodeValuePG(catalog.Type{Name: lower}, NewStringDatum(e))
	case "money":
		// Element sibling of encodeValuePG's money arm (8-byte Cash; reached
		// only in a fixed_length_money cluster). M0149-0001k5.
		c, err := moneyCents(NewStringDatum(e))
		if err != nil {
			return nil, err
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], uint64(c))
		return b[:], nil
	case "point", "lseg", "box", "line", "circle", "tid":
		// Element sibling of encodeValuePG's fixedgeo arm (reached only when
		// pgarray.ElemTypeInfo admits the type, i.e. in a
		// fixed_length_geometric_tid cluster). M0149-0001k3.
		return fixedgeo.Encode(lower, e)
	case "uuid":
		// Sibling of encodeValuePG's "uuid" arm: pg_uuid_t, 16 raw bytes.
		s := normalizeUUIDStr(strings.TrimSpace(e))
		raw, ok := uuidBytesFromCanonical(s)
		if !ok || !isValidUUIDStr(s) {
			return nil, &ExecError{Code: "22P02",
				Message: fmt.Sprintf("invalid input syntax for type uuid: \"%s\"", e)}
		}
		return append([]byte(nil), raw[:]...), nil
	case "interval":
		// Sibling of encodeValuePG's "interval" arm: {time int64, day int32,
		// month int32}. An array element always arrives as the text inside the
		// array literal, so interval_in's tokenizer is the only entry point.
		months, days, micros, ok := parser.ParseIntervalBody(strings.TrimSpace(e))
		if !ok {
			return nil, intervalInputExecError(strings.TrimSpace(e), "second", 0)
		}
		var b [16]byte
		binary.LittleEndian.PutUint64(b[0:8], uint64(micros))
		binary.LittleEndian.PutUint32(b[8:12], uint32(days))
		binary.LittleEndian.PutUint32(b[12:16], uint32(months))
		return b[:], nil
	case "int2", "smallint":
		v, err := strconv.ParseInt(strings.TrimSpace(e), 10, 64)
		if err != nil {
			return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type smallint: \"%s\"", e)}
		}
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], uint16(int16(v)))
		return b[:], nil
	case "int4", "integer", "int", "serial", "serial4":
		v, err := strconv.ParseInt(strings.TrimSpace(e), 10, 64)
		if err != nil {
			return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type integer: \"%s\"", e)}
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(int32(v)))
		return b[:], nil
	case "int8", "bigint", "bigserial", "serial8":
		v, err := strconv.ParseInt(strings.TrimSpace(e), 10, 64)
		if err != nil {
			return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type bigint: \"%s\"", e)}
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], uint64(v))
		return b[:], nil
	case "oid":
		v, err := strconv.ParseUint(strings.TrimSpace(e), 10, 64)
		if err != nil {
			return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type oid: \"%s\"", e)}
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(v))
		return b[:], nil
	case "float4", "real":
		f, err := strconv.ParseFloat(strings.TrimSpace(e), 32)
		if err != nil {
			return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type real: \"%s\"", e)}
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], math.Float32bits(float32(f)))
		return b[:], nil
	case "float8", "double precision", "double", "float":
		f, err := strconv.ParseFloat(strings.TrimSpace(e), 64)
		if err != nil {
			return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type double precision: \"%s\"", e)}
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], math.Float64bits(f))
		return b[:], nil
	case "bool", "boolean":
		switch strings.ToLower(strings.TrimSpace(e)) {
		case "t", "true", "1", "y", "yes", "on":
			return []byte{1}, nil
		default:
			return []byte{0}, nil
		}
	case array.CharElem:
		return []byte{array.CharIn(e)}, nil
	case "name":
		// Sibling of encodeValuePG's scalar "name" arm (and pgarray's decode
		// arm): NameData, 64 bytes NUL-padded, the input truncated to
		// NAMEDATALEN-1 = 63 bytes as namein does. M0149-0001j.
		if len(e) > 63 {
			e = e[:63]
		}
		b := make([]byte, 64)
		copy(b, e)
		return b, nil
	case "regproc", "regprocedure", "regclass", "regtype", "regrole", "regcollation":
		// Sibling of the scalar reg* arm in encodeValuePG (66th–68th slices,
		// deferral 1306): an array element arrives as the text inside the array
		// literal, so it resolves through the SAME regIdentifierInput the
		// scalar path uses (parseDashOrOid "-"/numeric first, then the per-type
		// catalog lookup), which yields the family's own miss SQLSTATEs (42P01
		// regclass, 42704 regtype/regrole/regcollation, 42883 regproc/
		// regprocedure, 42602 invalid-name-syntax) rather than a 22P02 wrap.
		// The stored body is the resolved 4-byte LE OID (typlen 4, align 'i'),
		// exactly the scalar family's image. A nil ctx (no-catalog writers such
		// as the toast/index-key paths that never carry a user reg*[] name)
		// resolves "-"/numeric and errors on a name, never silently storing it.
		d, err := regIdentifierInput(NewStringDatum(e), elemName, ctx, pos)
		if err != nil {
			return nil, err
		}
		oid, err := regIdentifierOIDFromDatum(d, elemName)
		if err != nil {
			return nil, err
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], oid)
		return b[:], nil
	default:
		return array4ByteVarlena(e), nil
	}
}

// array4ByteVarlena serialises a text element with the always-4-byte varlena
// header used inside array data (PG never uses the 1-byte short header for
// elements stored with 'i' alignment in an array body).
func array4ByteVarlena(s string) []byte {
	return array4ByteVarlenaBytes([]byte(s))
}

// array4ByteVarlenaBytes is array4ByteVarlena over an arbitrary body — used by
// the numeric element arm, whose body is a NumericData image rather than text.
func array4ByteVarlenaBytes(body []byte) []byte {
	total := len(body) + 4
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total)<<2)
	copy(buf[4:], body)
	return buf
}

// decodeArrayValuePG inverts encodeArrayValuePG: it reads the ArrayType varlena
// at the head of data and renders the canonical PG array text "{e1,e2,...}",
// returning it as a KindString datum plus the number of bytes consumed.
// arrayOutputStyle names the roles in an aclitem, which is text inside the
// server. Nothing else in a tuple depends on the session.
func arrayOutputStyle(ctx *Context) array.OutputStyle {
	return array.OutputStyle{RegAsOID: true, RegOut: arrayRegOutRenderer(ctx)}
}

func arrayRegOutRenderer(ctx *Context) func(typeName string, oid uint32) string {
	if ctx == nil || ctx.Catalog == nil {
		return nil
	}
	return func(typeName string, oid uint32) string { return RegOutSession(ctx, typeName, oid) }
}

// colsHaveArray reports whether a scan needs arrayOutputStyle.
func colsHaveArray(cols []catalog.Column) bool {
	for i := range cols {
		if cols[i].Type.Name == "aclitem" {
			return true
		}
	}
	return false
}

func decodeArrayValuePG(t catalog.Type, data []byte) (Datum, int, error) {
	return decodeArrayValuePGStyled(t, data, array.DefaultOutputStyle())
}

// decodeArrayValuePGStyled is decodeArrayValuePG with the names of roles.
func decodeArrayValuePGStyled(t catalog.Type, data []byte, st array.OutputStyle) (Datum, int, error) {
	payload, consumed, err := decodePhysicalPGVarlena(data)
	if err != nil {
		return Datum{}, 0, err
	}
	// payload starts at ndim (the varlena header was stripped):
	//   [0:4] ndim [4:8] dataoffset [8:12] elemtype [12:16] dims[0] [16:20] lbound[0]
	// The rendering itself lives in internal/pgarray, shared with the pgoutput
	// decoder (M0119-0006).
	text, err := array.RenderTextStyled(t.Name, payload, st)
	if err != nil {
		return Datum{}, 0, err
	}
	return NewStringDatum(text), consumed, nil
}

// quoteArrayTextElem applies PG array-output quoting: an element is double-
// quoted when empty, equal to the literal NULL, or containing a character that
// would otherwise be ambiguous ({ } , " \ or whitespace).
func quoteArrayTextElem(s string) string { return array.QuoteTextElem(s) }

// arrayInputError is an error of array_in at pos.
func arrayInputError(e *array.InputError, pos int) error {
	return &ExecError{Code: e.Code, Pos: pos, Message: e.Message, Detail: e.Detail}
}
