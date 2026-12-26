package catalog

import "strconv"

// OpclassAcceptsType reports whether a built-in operator class can be the one
// of an index column of type typeOID (IsBinaryCoercible to opcintype,
// ResolveOpClass in indexcmds.c). It says yes to what it does not know: classes
// and types made by users.
func OpclassAcceptsType(classOID uint32, typeName string) bool {
	const text, varchar = 25, 1043
	typeOID := TypeNameToOID(typeName)
	if typeOID == 0 || typeOID >= FirstUserOID || typeOID == text && typeName != "text" {
		return true // the last: a name TypeNameToOID does not know
	}
	oid := strconv.FormatUint(uint64(classOID), 10)
	for _, r := range seedPgOpclassRows {
		if r[0] != oid {
			continue
		}
		in, _ := strconv.ParseUint(r[6], 10, 32)
		switch uint32(in) {
		case typeOID:
			return true
		case text:
			return typeOID == varchar
		case 26: // oid: the reg* types
			return typeOID == 24 || typeOID == 4096 || typeOID == 4089 || typeOID == 4191 ||
				typeOID >= 2202 && typeOID <= 2206 || typeOID == 3734 || typeOID == 3769
		case 869: // inet
			return typeOID == 650
		case 1560, 1562: // bit, varbit
			return typeOID == 1560 || typeOID == 1562
		case 2277, 2249, 3500, 3831, 4537: // anyarray, record, anyenum, anyrange, anymultirange
			return true
		}
		return false
	}
	return true
}

// DefaultOpclassOID is the built-in default operator class whose input type is typeOID, or 0.
func DefaultOpclassOID(am, typeOID uint32) uint32 {
	m, in := strconv.FormatUint(uint64(am), 10), strconv.FormatUint(uint64(typeOID), 10)
	return seedRowOID(seedPgOpclassRows, func(r []string) bool { return r[1] == m && r[6] == in && r[7] == "t" })
}

// BuiltinOpclass is a built-in operator class and its input type, or 0.
func BuiltinOpclass(name string, am uint32) (oid, inType uint32) {
	m := strconv.FormatUint(uint64(am), 10)
	oid = seedRowOID(seedPgOpclassRows, func(r []string) bool {
		if r[1] != m || r[2] != name {
			return false
		}
		in, _ := strconv.ParseUint(r[6], 10, 32)
		inType = uint32(in)
		return true
	})
	return oid, inType
}
