package executor

import (
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
)

// typedStatValueTypes are the column types whose pg_statistic stavalues goopg
// writes as an anyarray of the column's own type (M0149-0001j), as PG's
// update_attstats (analyze.c) does. Every other type keeps the legacy
// text-element blob.
//
// ANALYZE keeps its values as text, and for the date-time types that text
// follows the analysing session's DateStyle / TimeZone / IntervalStyle. The
// array encoder parses elements under the boot defaults (ISO, MDY, UTC), so
// a non-default rendering could parse to a different value (a DMY
// "05/11/2026" read as May 11). pgStatValuesBytes therefore keeps a typed
// blob only when it decodes back to exactly the strings it was built from,
// which is the case precisely when the session rendered in the canonical
// style. Any other session falls back to the legacy blob: a PG node reads
// that as no statistics, never as wrong ones.
var typedStatValueTypes = map[string]string{
	"int2": "int2", "smallint": "int2",
	"int4": "int4", "int": "int4", "integer": "int4",
	"int8": "int8", "bigint": "int8",
	"oid":     "oid",
	"numeric": "numeric", "decimal": "numeric",
	"float8": "float8", "double precision": "float8",
	"text":    "text",
	"varchar": "varchar", "character varying": "varchar",
	"bpchar": "bpchar", "character": "bpchar", "char": "bpchar",
	"date": "date",
	"time": "time", "time without time zone": "time",
	"timetz": "timetz", "time with time zone": "timetz",
	"timestamp": "timestamp", "timestamp without time zone": "timestamp",
	"timestamptz": "timestamptz", "timestamp with time zone": "timestamptz",
	"interval": "interval",
	"bool":     "bool", "boolean": "bool", // ANALYZE renders t / f, as boolout does
	"name":  "name",  // NameData element (64 bytes, typalign 'c')
	"money": "money", // cash_out text; the 8-byte Cash element under fixed_length_money
}

// pgStatValuesBytes renders a pg_statistic stavalues slot for a column of type
// colType: a 1-D anyarray of the column's own element type for the
// typedStatValueTypes, built by goopg's array codec from the values' text
// form; otherwise (or if any value fails the type's input) the legacy
// text-element blob. The blob always carries a 4-byte varlena header, the
// form the pg_statistic row writer and catalog.DecodePGStatisticRow expect.
//
// enc is for a column of a type of the user, see statEncoderOf.
func pgStatValuesBytes(colType catalog.Type, enc statEncoder, vals []string) []byte {
	if enc != nil {
		if blob, ok := enc(vals); ok {
			return blob
		}
		return pgTextArrayBytes(vals)
	}
	if colType.IsArray {
		if blob, ok := pgArrayOfArraysBytes(colType, nil, vals); ok {
			return blob
		}
	} else if name, ok := typedStatValueTypes[colType.Name]; ok {
		if blob, ok := pgTypedArrayBytes(catalog.Type{Name: name, IsArray: true}, vals); ok {
			if back, ok := decodeTypedStatValues(blob); ok && slices.Equal(back, vals) {
				return blob
			}
		}
	}
	return pgTextArrayBytes(vals)
}

// statEncoder makes the array of values of a column whose type has a Class, or false.
type statEncoder func(vals []string) ([]byte, bool)

// statEncoderOf is nil for a built-in type.
func statEncoderOf(ctx *Context, col *catalog.Column, db uint32) statEncoder {
	t := col.Type
	if et := ctx.inMemory().EnumOfColumn(col, db); et != nil {
		return func(vals []string) ([]byte, bool) {
			if t.IsArray {
				return pgArrayOfArraysBytes(t, et, vals)
			}
			return pgEnumArrayBytes(et, vals)
		}
	}
	if t.Class == 0 || t.Class == catalog.ClassEnum || col.Dropped {
		return nil
	}
	return func(vals []string) ([]byte, bool) {
		s := ctx.storedType(&t)
		if s == nil {
			return nil, false
		}
		if !t.IsArray {
			t := t
			t.IsArray = true
			blob, err := encodeArrayValuePGCtx(t, NewStringDatum(formatTextArray(vals)), ctx, 0)
			return blob, err == nil
		}
		var data []byte
		for _, val := range vals {
			enc, err := encodeArrayValuePGCtx(t, NewStringDatum(val), ctx, 0)
			if err != nil {
				return nil, false
			}
			align := catalog.PhysicalTypeAlignName(catalog.Type{Class: t.Class})
			data = append(appendPadding(data, align), enc...)
		}
		blob := singletonArray(s.arrayTypeOID(), data)
		binary.LittleEndian.PutUint32(blob[16:20], uint32(len(vals)))
		return blob, true
	}
}

// RowStatValues reads an array of values of a composite type, or of arrays of one or of
// a range type, in pg_statistic.
func RowStatValues(im *catalog.InMemory, db uint32, blob []byte) ([]string, bool) {
	if len(blob) < 24 {
		return nil, false
	}
	oid := binary.LittleEndian.Uint32(blob[12:])
	t, ok := im.RowTypeName(oid)
	if !ok {
		if t, ok = im.RangeTypeName(oid); !ok {
			return nil, false
		}
	}
	ctx := &Context{Catalog: im, CurrentDatabaseOid: db}
	s := ctx.storedType(&t)
	if s == nil {
		return nil, false
	}
	if !t.IsArray {
		t.IsArray = true
		d, _, err := s.decode(&t, blob, array.DefaultOutputStyle())
		return parseTextArray(d.StringValue()), err == nil
	}
	n := int(binary.LittleEndian.Uint32(blob[16:]))
	var vals []string
	align := catalog.PhysicalTypeAlignName(catalog.Type{Class: t.Class})
	for at := 24; len(vals) < n; {
		at = alignPhysicalPGOffset(at, align)
		if at >= len(blob) {
			return nil, false
		}
		d, size, err := s.decode(&t, blob[at:], array.DefaultOutputStyle())
		if err != nil {
			return nil, false
		}
		vals = append(vals, d.StringValue())
		at += size
	}
	return vals, true
}

// pgArrayOfArraysBytes is an array of the values of an array column (of the enum et
// or a built-in type).
func pgArrayOfArraysBytes(colType catalog.Type, et *catalog.EnumType, vals []string) ([]byte, bool) {
	arrayOID, elemType := catalog.ArrayOIDForBase(catalog.TypeNameToOID(colType.Name)), catalog.Type{Name: colType.Name, Args: colType.Args, IsArray: true}
	if name := strings.TrimSuffix(valueTypeName(elemType), "[]"); name == "char" {
		arrayOID = catalog.OIDArrayChar
	}
	_, _, align, _, ok := arrayElemTypeInfo(colType.Name)
	if et != nil {
		arrayOID, elemType.Name, align, ok = et.ArrayOID, "oid", 4, true
	}
	if !ok || arrayOID == 0 {
		return nil, false
	}
	var data []byte
	for _, val := range vals {
		if et != nil {
			val, ok = mapArrayElems(val, func(label string) (string, bool) {
				v := et.ByLabel(label)
				if v == nil {
					return "", false
				}
				return strconv.FormatUint(uint64(v.OID), 10), true
			})
			if !ok {
				return nil, false
			}
		}
		enc, err := encodeValuePG(elemType, NewStringDatum(val))
		if err != nil {
			return nil, false
		}
		payload, _, err := decodePhysicalPGVarlena(enc)
		if err != nil || len(payload) < 12 {
			return nil, false
		}
		for align > 4 && len(data)%align != 0 {
			data = append(data, 0)
		}
		at := len(data)
		data = binary.LittleEndian.AppendUint32(data, uint32(4+len(payload))<<2)
		data = append(data, payload...)
		if et != nil {
			binary.LittleEndian.PutUint32(data[at+12:], et.OID)
		} else if back, _, err := decodeArrayValuePG(elemType, data[at:]); err != nil || back.StringValue() != val {
			return nil, false
		}
		for len(data)%4 != 0 {
			data = append(data, 0)
		}
	}
	blob := singletonArray(arrayOID, data)
	binary.LittleEndian.PutUint32(blob[16:20], uint32(len(vals)))
	return blob, true
}

func isArrayOID(oid uint32) bool {
	_, ok := catalog.BaseOIDForArray(oid)
	return ok
}

// decodeArrayOfArrays reads what pgArrayOfArraysBytes wrote. The elements of a type
// of the user are the OIDs of labels, see EnumStatLabels.
func decodeArrayOfArrays(blob []byte) (vals []string, ok bool) {
	n := int(binary.LittleEndian.Uint32(blob[16:20]))
	for at := 24; len(vals) < n; {
		at = (at + 3) &^ 3
		if at+16 > len(blob) {
			return nil, false
		}
		elem := binary.LittleEndian.Uint32(blob[at+12:])
		t := catalog.Type{Name: catalog.OIDToTypeName(elem), IsArray: true}
		if elem >= catalog.FirstUserOID {
			t.Name = "oid"
		}
		if _, _, align, _, _ := arrayElemTypeInfo(t.Name); align > 4 {
			at = (at + align - 1) &^ (align - 1)
		}
		if at+16 > len(blob) {
			return nil, false
		}
		d, size, err := decodeArrayValuePG(t, blob[at:])
		if err != nil {
			return nil, false
		}
		vals = append(vals, d.StringValue())
		at += size
	}
	return vals, true
}

// mapArrayElems replaces the elements of an array's text form, or returns false.
func mapArrayElems(text string, to func(string) (string, bool)) (string, bool) {
	v, err := array.Parse(text, ',')
	if err != nil {
		return "", false
	}
	for i := range v.Elems {
		if e := &v.Elems[i]; !e.Null {
			t, ok := to(e.Text)
			if !ok {
				return "", false
			}
			e.Text = t
		}
	}
	return v.Text(','), true
}

// EnumStatLabels replaces the OIDs in statistics of a column of et or an array of it
// by the labels. It returns false if one does not exist.
func EnumStatLabels(et *catalog.EnumType, vals []string) bool {
	label := func(s string) (string, bool) {
		oid, err := strconv.ParseUint(s, 10, 32)
		if v := et.ByOID(uint32(oid)); err == nil && v != nil {
			return v.Label, true
		}
		return "", false
	}
	for i, s := range vals {
		var ok bool
		if strings.HasSuffix(s, "}") {
			vals[i], ok = mapArrayElems(s, label)
		} else {
			vals[i], ok = label(s)
		}
		if !ok {
			return false
		}
	}
	return true
}

// pgEnumArrayBytes is the array of labels, or ok=false if one does not exist.
func pgEnumArrayBytes(et *catalog.EnumType, labels []string) (blob []byte, ok bool) {
	var oids []byte
	for _, l := range labels {
		v := et.ByLabel(l)
		if v == nil {
			return nil, false
		}
		oids = binary.LittleEndian.AppendUint32(oids, v.OID)
	}
	blob = singletonArray(et.OID, oids)
	binary.LittleEndian.PutUint32(blob[16:20], uint32(len(labels)))
	return blob, true
}

// pgTypedArrayBytes encodes vals as a PG ArrayType of arrType's element type
// with a 4-byte varlena header, or ok=false if the codec rejects a value.
func pgTypedArrayBytes(arrType catalog.Type, vals []string) ([]byte, bool) {
	enc, err := encodeValuePG(arrType, NewStringDatum(formatTextArray(vals)))
	if err != nil {
		return nil, false
	}
	payload, n, err := decodePhysicalPGVarlena(enc)
	if err != nil || n != len(enc) {
		return nil, false
	}
	full := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(full[0:4], uint32(len(full))<<2)
	copy(full[4:], payload)
	return full, true
}

// decodeTypedStatValues is catalog.StatValuesDecoder: it renders a typed
// stavalues blob (a 4-byte-header ArrayType) back to the per-element text
// ANALYZE produced. ok=false leaves the caller on its legacy text decoder.
func decodeTypedStatValues(blob []byte) ([]string, bool) {
	if len(blob) < 24 {
		return nil, false
	}
	if oid := binary.LittleEndian.Uint32(blob[12:16]); oid >= catalog.FirstUserOID || isArrayOID(oid) {
		return decodeArrayOfArrays(blob)
	}
	elem := catalog.OIDToTypeName(binary.LittleEndian.Uint32(blob[12:16]))
	if _, ok := typedStatValueTypes[elem]; !ok {
		return nil, false
	}
	d, _, err := decodePhysicalPGValueMctx(catalog.Type{Name: elem, IsArray: true}, blob, nil)
	if err != nil || d.IsNull() {
		return nil, false
	}
	return parseTextArray(d.StringValue()), true
}

func init() {
	catalog.StatValuesDecoder = decodeTypedStatValues
}

// statValueText renders one ANALYZE sample value (an MCV, a histogram bound,
// an imported statistic or an index endpoint) as the column type's output
// function does. A time / timetz value is a KindTime Datum like a timestamp,
// so formatDatumDateStyle alone rendered `23:00` as "1970-01-01 23:00:00" and
// dropped timetz's zone. Those two go through time_out / timetz_out, exactly
// as COPY TO's arms do (copy_text.go); every other type keeps
// formatDatumDateStyle. M0149-0001j.
func statValueText(d Datum, colType catalog.Type, ctx *Context) string {
	if isMoneyTypeName(colType.Name) && !colType.IsArray && !d.IsNull() {
		// cash_out: money statistics read like PG's pg_stats ("$12.34"),
		// and the optimizer compares them through cash_in. M0149-0001k5.
		return MoneyText(d)
	}
	if d.Kind == KindBytes && isByteaType(colType.Name) && !colType.IsArray {
		return "\\x" + hex.EncodeToString(d.BytesValue())
	}
	if d.Kind == KindTime && !colType.IsArray {
		switch colType.Name {
		case "time", "time without time zone":
			return datetime.FormatTime(pgTimeMicros(d.TimeValue()))
		case "timetz", "time with time zone":
			return datetime.FormatTimeTZ(pgTimeMicros(d.TimeValue()), int32(-d.TimeTZOffsetSecs()))
		}
	}
	return formatDatumDateStyle(d, ctx)
}
