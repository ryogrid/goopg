package catalog

// M0149-0099 — the built-in range and multirange types' pg_type OIDs.
//
// TypeNameToOID fell back to text (25) for every range name, so an
// int4range column was written to pg_attribute with atttypid 25, and the
// restart reload rebuilt it as a text column: range_in canonicalisation,
// range operators and range_out styling were lost after a restart. PG stores
// the range type's own OID (pg_range / pg_type.dat). M0149-0099.

// builtinRangeTypeOIDs maps a built-in range or multirange type name to its
// pg_type OID.
var builtinRangeTypeOIDs = map[string]uint32{
	"int4range": 3904, "numrange": 3906, "tsrange": 3908,
	"tstzrange": 3910, "daterange": 3912, "int8range": 3926,
	"int4multirange": 4451, "nummultirange": 4532, "tsmultirange": 4533,
	"tstzmultirange": 4534, "datemultirange": 4535, "int8multirange": 4536,
}

// builtinRangeArrayOIDs maps each range/multirange array type (typarray) to
// its element type.
var builtinRangeArrayOIDs = map[uint32]uint32{
	3905: 3904, 3907: 3906, 3909: 3908, 3911: 3910, 3913: 3912, 3927: 3926,
	6150: 4451, 6151: 4532, 6152: 4533, 6153: 4534, 6155: 4535, 6157: 4536,
}

var builtinRangeTypeNames = func() map[uint32]string {
	m := make(map[uint32]string, len(builtinRangeTypeOIDs))
	for n, o := range builtinRangeTypeOIDs {
		m[o] = n
	}
	return m
}()

// IsBuiltinRangeType tells the name of a built-in range or multirange type.
func IsBuiltinRangeType(name string) bool {
	_, ok := builtinRangeTypeOIDs[name]
	return ok
}

// rangeTypeOID resolves a range or multirange name, or its array spelling
// (`int4range[]`), to its pg_type OID.
func rangeTypeOID(name string) (uint32, bool) {
	if o, ok := builtinRangeTypeOIDs[name]; ok {
		return o, true
	}
	if len(name) > 2 && name[len(name)-2:] == "[]" {
		if elem, ok := builtinRangeTypeOIDs[name[:len(name)-2]]; ok {
			for arr, e := range builtinRangeArrayOIDs {
				if e == elem {
					return arr, true
				}
			}
		}
	}
	return 0, false
}

// BuiltinRangeTypeAlign reports whether oid is a built-in range, multirange
// or range/multirange array type and, if so, its typalign: 'd' over an
// 8-byte subtype (int8, timestamp, timestamptz), else 'i' — pg_type.dat, and
// the same rule PhysicalTypeAlign's doubleAlignedVarlena pads by.
func BuiltinRangeTypeAlign(oid uint32) (align byte, ok bool) {
	if elem, isArr := builtinRangeArrayOIDs[oid]; isArr {
		oid = elem
	}
	name, ok := builtinRangeTypeNames[oid]
	if !ok {
		return 0, false
	}
	if doubleAlignedVarlena[name] {
		return 'd', true
	}
	return 'i', true
}
