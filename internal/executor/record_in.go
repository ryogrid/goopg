package executor

// record_in for composite (row) types (postgres/src/backend/utils/adt/
// rowtypes.c): a value cast or assigned to a composite type has each field
// run through its field type's input function and the record re-rendered by
// record_out. goopg carried a composite as the text it was built from, so
// ROW(1.0, 'a', 1) into a (float8, text, int4) type stayed "(1.0,a,1)" where
// PG stores and prints (1,a,1), and an array field kept its input spelling
// ("{a, b, c}" for PG's {a,b,c}). subscription/t/002_types.pl compares
// exactly those texts (M0149-0046c).

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// compositeCastTarget reports the field columns when targetType names a
// composite type in ctx's catalog. A built-in type name answers false
// without a catalog lookup.
func compositeCastTarget(ctx *Context, targetType string) ([]catalog.Column, bool) {
	if ctx == nil || ctx.Catalog == nil || targetType == "" {
		return nil, false
	}
	base := compositeFieldBaseTypeName(targetType)
	// TypeNameToOID falls back to text for a name it does not know, so a
	// built-in is a name mapping elsewhere (or text itself).
	if oid := catalog.TypeNameToOID(base); oid != catalog.OIDText || base == "text" || base == "record" {
		return nil, false
	}
	return catalog.OwnCompositeColumns(ctxPlanCatalogBase(ctx), catalog.Type{Name: targetType})
}

// columnTypeName is the name by which the functions here find the type of a column. The
// type of a table has its schema if another one is found by the name alone.
func columnTypeName(ctx *Context, typ catalog.Type) string {
	if typ.RowTypeOID == 0 || ctx == nil || ctx.Catalog == nil {
		return typ.Name
	}
	if t, ok := ctxPlanCatalogBase(ctx).LookupTable(parser.ObjectName{Name: typ.Name}); ok && t.RowTypeOID == typ.RowTypeOID {
		return typ.Name
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if t, _, ok := im.LookupTableByRowTypeOID(typ.RowTypeOID); ok && t.Schema != "" {
			return t.Schema + "." + t.Name
		}
	}
	return typ.Name
}

// recordIn normalises a composite value's text s against the type's fields
// (record_in + record_out). A field count other than the type's is PG's
// 22P02 "malformed record literal" with "Too few columns." / "Too many
// columns.".
func recordIn(ctx *Context, typeName, s string, fields []catalog.Column, pos int) (string, error) {
	vals, nulls, err := parseRecordText(s)
	if err != nil {
		return "", malformedRecord(s, pos, capitalizeDetail(err.Error()))
	}
	if len(vals) == 0 && len(fields) == 1 {
		vals, nulls = []string{""}, []bool{true} // "()" of a record with one column
	}
	if len(vals) < len(fields) {
		return "", malformedRecord(s, pos, "Too few columns.")
	}
	if len(vals) > len(fields) {
		return "", malformedRecord(s, pos, "Too many columns.")
	}
	parts := make([]string, len(fields))
	for i := range fields {
		typ := columnDeclaredType(ctx, fields[i])
		if nulls[i] {
			if err := checkNullOf(ctx, typ); err != nil {
				if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
					ee.Pos = pos
				}
				return "", err
			}
			continue
		}
		d, err := typedFieldInput(ctx, typ, vals[i], pos)
		if err == nil {
			d, err = applyColumnLength(ctx, fields[i].Name, fields[i].Type, d)
		}
		if err != nil {
			if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
				ee.Pos = pos
			}
			return "", err
		}
		if !d.IsNull() {
			parts[i] = recordFieldQuote(fieldText(ctx, fields[i].Type, d))
		}
	}
	return "(" + strings.Join(parts, ",") + ")", nil
}

// typedFieldInput is one field's (or array element's) input function: an
// array field re-renders element by element, a composite field recurses,
// everything else goes through evalCast to the field type.
func typedFieldInput(ctx *Context, typ catalog.Type, text string, pos int) (Datum, error) {
	typ.Name = columnTypeName(ctx, typ)
	if len(typ.Args) > 0 && strings.EqualFold(typ.Name, "char") {
		typ.Name = "bpchar" // char(n); "char" alone is the type of one byte
	}
	if typ.IsArray {
		s, err := arrayInElems(ctx, strings.TrimSuffix(valueTypeName(typ), "[]"), text, pos)
		if err != nil {
			return Datum{}, err
		}
		return NewStringDatum(s), nil
	}
	if c, err := domainOfType(ctx, typ.Name); c != nil || err != nil {
		if err != nil {
			return Datum{}, err
		}
		// domain_in: the literal is input as the base type with its typmod.
		return c.coerce(ctx, NewStringDatum(text), optimizer.NewCastExpr(pos, nil, typ.Name, false))
	}
	if fields, ok := compositeCastTarget(ctx, typ.Name); ok {
		s, err := recordIn(ctx, typ.Name, text, fields, pos)
		if err != nil {
			return Datum{}, err
		}
		return NewStringDatum(s), nil
	}
	if et, ok := enumInputType(ctx, typ.Name); ok {
		return enumIn(ctx, et, text, pos)
	}
	if isRegIdentifierTypeName(typ.Name) {
		return regIdentifierInput(NewStringDatum(text), typ.Name, ctx, pos)
	}
	name := valueTypeName(typ)
	if name == "interval" && len(typ.Args) > 0 { // the fields say how '3 4' is read
		return applyIntervalCastTypmod(ctx, NewStringDatum(text), typ.Args[0], pos)
	}
	// typ is no array here, so '{...}' is a scalar's text (M0150-0129).
	if d, ok, err := scalarNumericBraceIn(NewStringDatum(text), name, pos); ok {
		return d, err
	}
	return evalCast(NewStringDatum(text), name, pos, ctx)
}

// checkNullOf refuses a NULL element or field whose type is a domain that does
// not allow it.
func checkNullOf(ctx *Context, typ catalog.Type) error {
	if typ.IsArray {
		return nil
	}
	c, err := domainOfType(ctx, typ.Name)
	if c == nil || err != nil {
		return err
	}
	return c.check(ctx, NullDatum)
}

// enumInputType finds the enum type typeName stands for, in the session's
// database first. A built-in name costs no catalog lookup.
func enumInputType(ctx *Context, typeName string) (*catalog.EnumType, bool) {
	if ctx == nil || typeName == "" || typeName == "text" {
		return nil, false
	}
	if oid := catalog.TypeNameToOID(typeName); oid != catalog.OIDText || typeName == "text" {
		return nil, false
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, false
	}
	if et, ok := im.LookupEnum(typeName, ctx.CurrentDatabaseOid); ok {
		return et, true
	}
	return im.LookupEnum(typeName)
}

// enumIn is enum_in (enum.c): label must be one of the type's labels, spelled
// exactly, and not one this transaction added.
func enumIn(ctx *Context, et *catalog.EnumType, label string, pos int) (Datum, error) {
	if v := et.ByLabel(label); v != nil {
		if err := checkSafeEnumUse(ctx, et, *v, pos); err != nil {
			return NullDatum, err
		}
		return NewEnumDatum(v), nil
	}
	return NullDatum, &ExecError{Code: "22P02", Pos: pos,
		Message: fmt.Sprintf("invalid input value for enum %s: \"%s\"", enumDisplayName(ctx, et), label)}
}

// arrayInElems is array_in + array_out for an array of elemType: each element that is
// not NULL goes through the input function of its type.
func arrayInElems(ctx *Context, elemType, text string, pos int) (string, error) {
	delim := array.ElemDelim(elemType)
	v, perr := array.Parse(text, delim)
	if perr != nil {
		return "", arrayInputError(perr, pos)
	}
	typ := catalog.Type{Name: elemType}
	for i := range v.Elems {
		e := &v.Elems[i]
		if e.Null {
			if err := checkNullOf(ctx, typ); err != nil {
				return "", err
			}
			continue
		}
		d, err := typedFieldInput(ctx, typ, e.Text, pos)
		if err != nil {
			return "", err
		}
		if e.Null = d.IsNull(); !e.Null {
			e.Text = fieldText(ctx, typ, d)
		}
	}
	return v.Text(delim), nil
}

// castNeedsElementType tells whether the elements of an array have to be cast
// from their type, because the text of one means another value in the type to.
func castNeedsElementType(from, to string) bool {
	switch canonicalNumberType(strings.TrimSuffix(from, "[]")) {
	case "float4":
		return canonicalNumberType(to) == "float8" || isNumberBelowFloat(to)
	case "float8", "numeric", "decimal":
		return isNumberBelowFloat(to) || canonicalNumberType(to) == "float4"
	case "timestamptz", "timestamp with time zone":
		switch to {
		case "date", "timestamp", "timestamp without time zone":
			return true
		}
	}
	return false
}

// isNumberBelowFloat reports a type that rounds a float or a numeric.
func isNumberBelowFloat(to string) bool {
	switch to {
	case "int2", "int4", "int8", "smallint", "integer", "int", "bigint", "numeric", "decimal":
		return true
	}
	return false
}

// castArrayElements is the cast of an array by that of its elements.
func castArrayElements(ctx *Context, text, from, to string, pos int) (string, error) {
	v, perr := array.Parse(text, array.ElemDelim(from))
	if perr != nil {
		return "", arrayInputError(perr, pos)
	}
	for i := range v.Elems {
		e := &v.Elems[i]
		if e.Null {
			continue
		}
		d, err := typedFieldInput(ctx, catalog.Type{Name: from}, e.Text, pos)
		if err == nil {
			d, err = evalCastTyped(d, to, from, pos, ctx)
		}
		if err != nil {
			return "", err
		}
		e.Text = fieldText(ctx, catalog.Type{Name: to}, d)
	}
	return v.Text(array.ElemDelim(to)), nil
}

// capitalizeDetail turns the record tokenizer's lower-case reason into PG's
// DETAIL spelling ("Missing left parenthesis.").
func capitalizeDetail(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

// rangeColumnType reports whether typeName is a range or multirange type (a built-in or
// one of CREATE TYPE … AS RANGE), for range_in at assignment and in array
// casts (M0149-0046d). Built-in scalar names answer false without a catalog
// lookup.
func rangeColumnType(ctx *Context, typeName string) bool {
	lower := strings.TrimSpace(typeName)
	if _, ok := builtinRangeTypes[lower]; ok || isMultirangeTypeName(nil, lower) {
		return true
	}
	if oid := catalog.TypeNameToOID(lower); oid != catalog.OIDText || lower == "text" {
		return false
	}
	_, ok := lookupRangeTypeForIO(lower, ctx)
	return ok || isMultirangeTypeName(ctx, lower)
}

// quotedArrayElems splits the text of an array into the texts of its elements,
// quoted as they are in the array.
func quotedArrayElems(text, elemType string) []string {
	var elems []string
	for _, e := range parseTextArrayElemsDelim(text, array.ElemDelim(elemType)) {
		if !e.Quoted && strings.EqualFold(strings.TrimSpace(e.Text), "NULL") {
			elems = append(elems, "NULL")
		} else {
			elems = append(elems, quoteArrayTextElem(e.Text))
		}
	}
	return elems
}
