package parsefunc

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
	case BitOID:
		if with {
			name = "bit"
		}
	case BpcharOID:
		if with {
			name = "character"
		}
	case BoolOID:
		name = "boolean"
	case Float4OID:
		name = "real"
	case Float8OID:
		name = "double precision"
	case Int2OID:
		name = "smallint"
	case Int4OID:
		name = "integer"
	case Int8OID:
		name = "bigint"
	case NumericOID:
		name = "numeric"
	case IntervalOID:
		name = "interval"
	case VarbitOID:
		name = "bit varying"
	case VarcharOID:
		name = "character varying"
	case JSONOID:
		name = "json"
	case TimeOID, TimestampOID:
		name = strings.TrimSuffix(t.Name, "tz")
		if !with {
			name += " without time zone"
		}
	case TimetzOID, TimestamptzOID:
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
	case BpcharOID, VarcharOID:
		if typmod > 4 {
			return fmt.Sprintf("(%d)", typmod-4)
		}
		return ""
	case NumericOID:
		if typmod < 4 {
			return ""
		}
		scale := (typmod - 4) & 0x7ff
		return fmt.Sprintf("(%d,%d)", (typmod-4)>>16&0xffff, (scale^1024)-1024)
	case TimeOID, TimestampOID:
		return fmt.Sprintf("(%d) without time zone", typmod)
	case TimetzOID, TimestamptzOID:
		return fmt.Sprintf("(%d) with time zone", typmod)
	case IntervalOID:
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
func (c *Catalog) IsRowType(oid uint32) bool { return oid == RecordOID || c.IsComplex(oid) }

// typeSchemaVisible reports a schema where a type is found without naming it:
// one of the search path, or the temporary schema of the session.
func (c *Catalog) typeSchemaVisible(schema string) bool {
	return c.schemaPosition(schema) >= 0 || c.mem != nil && schema == c.mem.OwnTempSchema()
}

// FormatTypeBE is format_type_be: the schema is shown for types outside
// search_path.
func (c *Catalog) FormatTypeBE(oid uint32) string {
	s := c.FormatTypeWithTypemod(oid)
	switch s { // unlike with a type modifier of -1
	case "bpchar", "bpchar[]":
		return strings.Replace(s, "bpchar", "character", 1)
	case `"bit"`, `"bit"[]`:
		return strings.Replace(s, `"bit"`, "bit", 1)
	}
	return s
}

// FormatTypeWithTypemod is format_type_with_typemod for a type modifier of -1.
func (c *Catalog) FormatTypeWithTypemod(oid uint32) string {
	s := c.FormatType(oid, -1)
	if t := c.Type(oid); t != nil && t.Elem != 0 {
		if e := c.Type(t.Elem); e != nil && t.Subscript == 'a' {
			t = e
		}
		if t.Schema != "" && c.typeSchemaVisible(t.Schema) {
			s = strings.TrimPrefix(s, quoteIdent(t.Schema)+".")
		}
	} else if t != nil && t.Schema != "" && c.typeSchemaVisible(t.Schema) {
		s = strings.TrimPrefix(s, quoteIdent(t.Schema)+".")
	}
	return s
}

// DomainReference is the name by which goopg finds a domain, or the array of
// one, among those of all schemas; "" for any other type.
func (c *Catalog) DomainReference(oid uint32) string {
	if c.mem == nil || oid < FirstGenbkiObjectID {
		return ""
	}
	if d, ok := c.mem.LookupDomainByOID(oid); ok {
		return c.mem.DomainReference(d)
	}
	if d, ok := c.mem.LookupDomainByArrayOID(oid); ok {
		return c.mem.DomainReference(d) + "[]"
	}
	return ""
}

// GoopgTypeName is the name goopg's planner and executor use for a type.
func (c *Catalog) GoopgTypeName(oid uint32) string {
	if name := c.DomainReference(oid); name != "" {
		return name
	}
	t := c.Type(oid)
	if t == nil {
		Fail("type of an operand")
	}
	if t.Subscript == 'a' && oid != Int2VectorOID && oid != OIDVectorOID {
		if e := c.Type(t.Elem); e != nil {
			return c.rowTypeReference(t.Elem, e) + "[]"
		}
	}
	return c.rowTypeReference(oid, t)
}

// rowTypeReference has the schema of a composite type if the name alone is that of
// another one: tables in several schemas can have it.
func (c *Catalog) rowTypeReference(oid uint32, t *TypeInfo) string {
	if oid >= FirstGenbkiObjectID && t.TypType == 'c' && t.Schema != "" && c.userType(t.Name, false) != oid {
		return t.Schema + "." + t.Name
	}
	return t.Name
}

// IntervalFieldsTypmod is the type modifier of `interval 'x' day to second` and the like.
func IntervalFieldsTypmod(fields string) (int32, bool) {
	for mask, name := range intervalFields {
		if name != "" && strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(fields)) {
			return mask<<16 | 0xffff, true
		}
	}
	return -1, false
}
