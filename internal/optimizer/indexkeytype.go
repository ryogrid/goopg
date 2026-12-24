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
// The executor (probeBound) turns the value into the column's type and changes
// the operator where the value lies between two values of that type. A pair that
// PG can use is refused, a timestamptz value for a timestamp column: the order
// of the instants is not that of the column where a zone turns its clock, so
// PG's own index scan can miss rows. See lossyRangeKey for its ranges.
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
		return true
	case catalog.OIDNumeric, catalog.OIDFloat4, catalog.OIDFloat8:
		return c == catalog.OIDFloat4 || c == catalog.OIDFloat8
	case catalog.OIDTimestampTZ:
		return c == catalog.OIDDate
	case catalog.OIDDate, catalog.OIDTimestamp:
		return c == catalog.OIDDate || c == catalog.OIDTimestamp || c == catalog.OIDTimestampTZ
	case catalog.OIDText, catalog.OIDVarChar:
		return c != catalog.OIDBpChar
	case catalog.OIDBpChar:
		// The cast to text removes the trailing blanks.
		return c != catalog.OIDText && c != catalog.OIDVarChar && c != catalog.OIDName
	}
	return true
}

// crossTypeKey reports whether val is another type than col of the operator
// families float_ops and datetime_ops, and can be a key for col.
func crossTypeKey(col, val catalog.Type) bool {
	if col.IsArray || val.IsArray || !indexKeyTypeFits(col, val) {
		return false
	}
	c, v := catalog.TypeNameToOID(strings.TrimSpace(col.Name)), catalog.TypeNameToOID(strings.TrimSpace(val.Name))
	switch c {
	case catalog.OIDFloat4, catalog.OIDFloat8:
		return v == catalog.OIDFloat4 || v == catalog.OIDFloat8
	case catalog.OIDDate, catalog.OIDTimestamp, catalog.OIDTimestampTZ:
		return c != v && (v == catalog.OIDDate || v == catalog.OIDTimestamp || v == catalog.OIDTimestampTZ)
	}
	return false
}

// keyChangesOperator reports whether the probe for `col op val` can have
// another operator than op: a date is `< '2020-01-01 12:00'` if it is
// `<= '2020-01-01'`. What evaluates the operator itself on an index entry, or
// takes one operator for several keys, cannot use such a key.
func keyChangesOperator(col catalog.Column, val Expr) bool {
	if c, isCast := val.(*CastExpr); isCast {
		return crossTypeKey(col.Type, catalog.Type{Name: c.TargetType})
	}
	return !isUnknownTypedArg(val) && crossTypeKey(col.Type, exprType(val))
}

// lossyRangeKey reports whether the timestamptz val can bound a scan for the
// timestamp column col. The bound can admit more rows, so the clause must be
// checked again.
func lossyRangeKey(col catalog.Column, val Expr) bool {
	if col.Type.IsArray || catalog.TypeNameToOID(strings.TrimSpace(col.Type.Name)) != catalog.OIDTimestamp || !isIndexKeyOperand(val) {
		return false
	}
	if c, isCast := val.(*CastExpr); isCast {
		return commonTypeCanonical(c.TargetType) == "timestamptz"
	}
	return scalarTypeName(val) == "timestamptz"
}

// comparedColumn is the column e consists of, below the cast to the type in
// which it is compared, and that type.
func comparedColumn(e Expr) (cr *ColumnRef, to string, ok bool) {
	if c, isCast := e.(*CastExpr); isCast && c.Compared {
		to = c.TargetType
	}
	cr, ok = BelowComparedCast(e).(*ColumnRef)
	return cr, to, ok
}

// keyComparedAs gives the value for a column that is compared in the type to
// the same cast, so that the key says how it is compared.
func keyComparedAs(val Expr, to string) Expr {
	if to == "" {
		return val
	}
	if c, isCast := val.(*CastExpr); isCast && c.Compared {
		return val
	}
	from := scalarTypeName(val)
	if from == "" || from == to {
		return val
	}
	return &CastExpr{pos: val.Pos(), Operand: val, TargetType: to, SourceType: from, Compared: true}
}

// isKeyOperand reports whether the index key was made of the operand e.
func isKeyOperand(e, key Expr) bool {
	if e == key {
		return true
	}
	c, isCast := key.(*CastExpr)
	return isCast && c.Compared && c.Operand == e
}
