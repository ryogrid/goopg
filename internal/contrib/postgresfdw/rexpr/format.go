package rexpr

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

func quoteIdent(s string) string { return sqlkeywords.QuoteIdentifier(s) }

// FormatType is format_type_extended as postgres_fdw calls it: with the typmod
// given, and schema-qualified unless the type is built in.
func (c *Catalog) FormatType(oid uint32, typmod int32) string {
	t := c.Type(oid)
	if t == nil {
		return "???"
	}
	suffix := ""
	if t.Subscript == 'a' {
		if e := c.Type(t.Elem); e != nil {
			t, suffix = e, "[]"
		}
	}
	name := ""
	with := typmod >= 0
	switch t.OID {
	case bitOID:
		if with {
			name = "bit"
		}
	case bpcharOID:
		if with {
			name = "character"
		}
	case boolOID:
		name = "boolean"
	case float4OID:
		name = "real"
	case float8OID:
		name = "double precision"
	case int2OID:
		name = "smallint"
	case int4OID:
		name = "integer"
	case int8OID:
		name = "bigint"
	case numericOID:
		name = "numeric"
	case intervalOID:
		name = "interval"
	case varbitOID:
		name = "bit varying"
	case varcharOID:
		name = "character varying"
	case jsonOID:
		name = "json"
	case timeOID, timestampOID:
		name = strings.TrimSuffix(t.Name, "tz")
		if !with {
			name += " without time zone"
		}
	case timetzOID, timestamptzOID:
		name = strings.TrimSuffix(t.Name, "tz")
		if !with {
			name += " with time zone"
		}
	}
	if name == "" {
		schema := t.Schema
		if schema == "" && t.OID >= FirstGenbkiObjectID {
			schema = "pg_catalog"
		}
		name = quoteIdent(t.Name)
		if schema != "" {
			name = quoteIdent(schema) + "." + name
		}
	}
	if with {
		name += typmodOut(t.OID, typmod)
	}
	return name + suffix
}

// typmodOut is the type's typmodout function.
func typmodOut(oid uint32, typmod int32) string {
	switch oid {
	case bpcharOID, varcharOID:
		if typmod > 4 {
			return fmt.Sprintf("(%d)", typmod-4)
		}
		return ""
	case numericOID:
		if typmod < 4 {
			return ""
		}
		scale := (typmod - 4) & 0x7ff
		return fmt.Sprintf("(%d,%d)", (typmod-4)>>16&0xffff, (scale^1024)-1024)
	case timeOID, timestampOID:
		return fmt.Sprintf("(%d) without time zone", typmod)
	case timetzOID, timestamptzOID:
		return fmt.Sprintf("(%d) with time zone", typmod)
	case intervalOID:
		fields := intervalFields[typmod>>16&0x7fff]
		if p := typmod & 0xffff; p != 0xffff {
			return fmt.Sprintf("%s(%d)", fields, p)
		}
		return fields
	}
	return fmt.Sprintf("(%d)", typmod)
}

// intervalFields is intervaltypmodout's switch; the bits are INTERVAL_MASK of
// MONTH 1, YEAR 2, DAY 3, HOUR 10, MINUTE 11 and SECOND 12.
var intervalFields = map[int32]string{
	1 << 2: " year", 1 << 1: " month", 1 << 3: " day", 1 << 10: " hour", 1 << 11: " minute", 1 << 12: " second",
	1<<2 | 1<<1: " year to month", 1<<3 | 1<<10: " day to hour", 1<<3 | 1<<10 | 1<<11: " day to minute",
	1<<3 | 1<<10 | 1<<11 | 1<<12: " day to second", 1<<10 | 1<<11: " hour to minute",
	1<<10 | 1<<11 | 1<<12: " hour to second", 1<<11 | 1<<12: " minute to second",
}

// IsRowType is type_is_rowtype.
func (c *Catalog) IsRowType(oid uint32) bool { return oid == recordOID || c.isComplex(oid) }
