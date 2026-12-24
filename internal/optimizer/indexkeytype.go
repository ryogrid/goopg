package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// indexKeyTypeFits reports whether `column op value` can be an index qual, by
// the types of the two sides. In PG the operator decides: it must be a member of
// the index's operator family, and when the operator found casts the column
// (`(int4)::numeric = numeric`, `(date)::timestamp = timestamp`) it is not. A key
// is formed with the column's type, so using the index then finds other rows
// than the operator does.
//
// Some pairs that PG can use are refused because a key of the column's type
// would not be exact: float4 and float8 with each other, and a timestamptz value
// for a timestamp column.
//
// A type that is not known here (a domain, an enum) is accepted as it is.
func indexKeyTypeFits(col, val catalog.Type) bool {
	if col.IsArray || val.IsArray {
		return col.IsArray == val.IsArray
	}
	c := catalog.TypeNameToOID(strings.TrimSpace(col.Name))
	v := catalog.TypeNameToOID(strings.TrimSpace(val.Name))
	if c == v || c == 0 || v == 0 || strings.EqualFold(val.Name, UnknownTypeName) {
		return true
	}
	switch v {
	case catalog.OIDInt2, catalog.OIDInt4, catalog.OIDInt8:
		if c == catalog.OIDFloat4 {
			return v == catalog.OIDInt2
		}
		return true
	case catalog.OIDNumeric:
		return c == catalog.OIDFloat8
	case catalog.OIDFloat4, catalog.OIDFloat8, catalog.OIDTimestampTZ:
		return false
	case catalog.OIDDate:
		return c == catalog.OIDTimestamp || c == catalog.OIDTimestampTZ
	case catalog.OIDTimestamp:
		return c == catalog.OIDTimestampTZ
	case catalog.OIDText, catalog.OIDVarChar:
		return c != catalog.OIDBpChar
	case catalog.OIDBpChar:
		// The cast to text removes the trailing blanks.
		return c != catalog.OIDText && c != catalog.OIDVarChar && c != catalog.OIDName
	}
	return true
}

// numberFitsFloat4Key reports whether the constant val, if it is a number of the
// statement, which PG compares with a float4 column as a float8, is a float4 too.
func numberFitsFloat4Key(val Expr) bool {
	if _, isNum := val.(*NumericConst); isNum {
		return false
	}
	const exact = 1 << 24
	ic, isInt := val.(*IntegerConst)
	return !isInt || ic.Value >= -exact && ic.Value <= exact
}
