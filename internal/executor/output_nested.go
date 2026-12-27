package executor

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/ranges"
)

// Arrays, records of a named type and ranges are text inside the server too.
// This text does not depend on settings: elements, fields and bounds are written in
// fieldStyle, reg* values as OIDs. Their output function replaces the parts that
// look different in the session's style. An anonymous record has no type that
// tells its fields apart, so its text is in the style of the session at once.

// fieldStyle is CanonicalOutputStyle for a value within another.
var fieldStyle = func() OutputStyle {
	st := CanonicalOutputStyle
	st.RegAsOID = true
	return st
}()

// fieldText is the text of a value within an array, a named record or a range.
func fieldText(ctx *Context, typ catalog.Type, d Datum) string {
	return outputTextStyled(ctx, typ, valueOfLiteral(ctx, typ, d), &fieldStyle)
}

// valueOfLiteral is d, or its value if it is an untyped literal that still has to
// go through the input function.
func valueOfLiteral(ctx *Context, typ catalog.Type, d Datum) Datum {
	if d.Kind != KindString || typ.IsArray {
		return d
	}
	name := typ.Name
	switch {
	case name == "date" || name == "timestamp" || name == "timestamptz":
		if v, err := inputOfText(ctx, typ, d); err == nil {
			return v
		}
	case isRegIdentifierTypeName(name):
		if v, err := regIdentifierInput(d, name, ctx, 0); err == nil {
			return v
		}
	}
	return d
}

// nestedOutputFunc is the output function of a type that holds values of other
// types, or false if typ is not one or its text never depends on settings.
func nestedOutputFunc(ctx *Context, typ catalog.Type) (outputFunc, bool) {
	f := outputFunc{typ: typ}
	if typ.IsArray || strings.HasSuffix(typ.Name, "[]") {
		elem := elemType(typ)
		f.kind, f.parts = outputArray, []outputFunc{outputFuncFor(ctx, elem)}
		f.delim = array.ElemDelim(elem.Name)
	} else if info, ok := lookupRangeTypeForIO(typ.Name, ctx); ok {
		f.kind, f.parts = outputRange, []outputFunc{outputFuncFor(ctx, catalog.Type{Name: info.subtype})}
	} else if r, ok := multirangeElement(ctx, typ.Name); ok {
		f.kind, f.parts = outputMultirange, []outputFunc{outputFuncFor(ctx, catalog.Type{Name: r})}
	} else if fields, ok := compositeCastTarget(ctx, columnTypeName(ctx, typ)); ok {
		f.kind = outputRecord
		for _, c := range fields {
			f.parts = append(f.parts, outputFuncFor(ctx, c.Type))
		}
	} else {
		return f, false
	}
	for _, p := range f.parts {
		f.needs |= p.needs &^ needMonetary
		f.names = f.names || p.names
	}
	return f, f.needs != 0 || f.names
}

// domainInputType is the base type of a domain, else typeName: an element or field that
// is stored has been checked and is a value of the base type.
func domainInputType(ctx *Context, typeName string) (string, error) {
	c, err := domainOfType(ctx, typeName)
	if c == nil || err != nil {
		return typeName, err
	}
	name := c.base.Name
	if len(c.base.Args) > 0 && bpcharCatalogType(c.base) {
		name = "bpchar" // "char" alone is the type of one byte
	}
	if c.base.IsArray {
		name += "[]"
	}
	return name, nil
}

// elemInput is the value of an element of an array, whose text is canonical, for the
// types whose values are not text or numbers.
func elemInput(ctx *Context, typeName, text string) (Datum, bool) {
	if !hasInputValue(typeName) {
		return Datum{}, false
	}
	d, err := typedFieldInput(ctx, catalog.Type{Name: typeName}, text, 0)
	return d, err == nil && d.Kind != KindString
}

// hasInputValue reports a type for elemInput.
func hasInputValue(typeName string) bool {
	name := typeName
	_, datetime := datetimeElemName(name)
	return datetime || name == "bytea" || isRegIdentifierTypeName(name)
}

// isCanonical reports that the settings in needs do not change the canonical text.
func (st *OutputStyle) isCanonical(needs styleNeeds) bool {
	c := &CanonicalOutputStyle
	return (needs&needDateStyle == 0 || st.DateStyle == c.DateStyle) &&
		(needs&needZone == 0 || st.Zone == "UTC" || st.Zone == "GMT" || st.Zone == "Etc/UTC") &&
		(needs&needInterval == 0 || st.Interval == c.Interval) &&
		(needs&needFloatDigits == 0 || st.FloatDigits > 0) &&
		(needs&needBytea == 0 || !strings.EqualFold(st.ByteaOutput, "escape"))
}

// appendNested writes the text of an array, record or range in another style.
func (f *outputFunc) appendNested(dst []byte, text string, st *OutputStyle, ctx *Context) []byte {
	if (!f.names || st.RegAsOID) && st.isCanonical(f.needs) {
		return append(dst, text...)
	}
	switch f.kind {
	case outputArray:
		if out, ok := f.appendArray(dst, text, st, ctx); ok {
			return out
		}
	case outputRecord:
		vals, nulls, err := parseRecordText(text)
		if err != nil || len(vals) != len(f.parts) {
			break
		}
		dst = append(dst, '(')
		for i, v := range vals {
			if i > 0 {
				dst = append(dst, ',')
			}
			if !nulls[i] {
				dst = append(dst, recordFieldQuote(f.parts[i].restyle(v, st, ctx))...)
			}
		}
		return append(dst, ')')
	case outputMultirange:
		texts, err := splitMultirange(text, 0)
		if err != nil {
			break
		}
		dst = append(dst, '{')
		for i, t := range texts {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = f.parts[0].appendNested(dst, t, st, ctx)
		}
		return append(dst, '}')
	case outputRange:
		flags, lower, upper, err := rangeParse(text, 0)
		if err != nil || flags&rangeFlagEmpty != 0 {
			break
		}
		if rangeHasLbound(flags) {
			lower = f.parts[0].restyle(lower, st, ctx)
		}
		if rangeHasUbound(flags) {
			upper = f.parts[0].restyle(upper, st, ctx)
		}
		return ranges.AppendText(dst, flags, lower, upper)
	}
	return append(dst, text...)
}

// appendArray copies the braces, bounds and delimiters of an array and writes its
// elements again.
func (f *outputFunc) appendArray(dst []byte, text string, st *OutputStyle, ctx *Context) ([]byte, bool) {
	start := len(dst)
	i := strings.IndexByte(text, '{')
	if i < 0 {
		return dst, false
	}
	dst = append(dst, text[:i]...)
	for i < len(text) {
		switch c := text[i]; c {
		case '{', '}', f.delim:
			dst = append(dst, c)
			i++
			continue
		}
		var elem string
		if text[i] == '"' {
			var b strings.Builder
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' && i+1 < len(text) {
					i++
				}
				b.WriteByte(text[i])
			}
			if i == len(text) {
				return dst[:start], false
			}
			i++
			elem = b.String()
		} else {
			from := i
			for i < len(text) && text[i] != f.delim && text[i] != '}' && text[i] != '{' {
				i++
			}
			if elem = text[from:i]; strings.EqualFold(elem, "NULL") {
				dst = append(dst, "NULL"...)
				continue
			}
		}
		dst = append(dst, array.QuoteTextElemDelim(f.parts[0].restyle(elem, st, ctx), f.delim)...)
	}
	return dst, true
}

// restyle writes the canonical text of a value in another style. Text that is not
// canonical was written under the session's settings and stays.
func (f *outputFunc) restyle(text string, st *OutputStyle, ctx *Context) string {
	d := NewStringDatum(text)
	switch f.kind {
	case outputArray, outputRecord, outputRange, outputMultirange:
		return string(f.appendNested(nil, text, st, ctx))
	case outputFloat, outputGeometric:
	case outputDate, outputTimestamp, outputTimestampTZ:
		if st.isCanonical(f.needs) || len(text) < 10 || strings.IndexByte(text, '-') < 4 {
			return text
		}
		v, err := evalCast(d, f.typ.Name, 0, nil)
		if err != nil || v.Kind != KindTime {
			return text
		}
		d = v
	case outputInterval:
		v, err := evalCast(d, "interval", 0, nil)
		if err != nil || v.Kind != KindInterval || v.Format() != text {
			return text
		}
		d = v
	case outputBytea:
		b, err := byteaIn(text, 0)
		if err != nil || !strings.HasPrefix(text, `\x`) {
			return text
		}
		d = NewBytesDatum(b)
	case outputReg:
		oid, err := strconv.ParseUint(text, 10, 32)
		if err != nil {
			return text
		}
		d = NewIntDatum(int64(oid))
	default:
		return text
	}
	return string(f.append(nil, d, st, ctx))
}
