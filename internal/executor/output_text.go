package executor

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
	"github.com/goopg/goopg/internal/utils/misc"
)

// OutputStyle holds the settings output functions depend on.
type OutputStyle struct {
	DateStyle, DateOrder string
	Zone                 string
	Interval             datetime.IntervalStyle
	FloatDigits          int // extra_float_digits
	ByteaOutput          string
	Monetary             string // lc_monetary
	// QualifyNames writes the names of all objects outside of pg_catalog with their
	// schema, as under an empty search_path.
	QualifyNames bool
	// RegAsOID writes reg* values as numbers.
	RegAsOID bool
}

// CanonicalOutputStyle is the style of the text values have inside the server.
var CanonicalOutputStyle = OutputStyle{DateStyle: "ISO", DateOrder: "MDY", Zone: "UTC", FloatDigits: 1, ByteaOutput: "hex", Monetary: "C"}

// styleNeeds are the settings the output function of a type reads.
type styleNeeds uint8

const (
	needDateStyle styleNeeds = 1 << iota
	needZone
	needInterval
	needFloatDigits
	needBytea
	needMonetary
	needAll = needDateStyle | needZone | needInterval | needFloatDigits | needBytea | needMonetary
)

var outputSettings = [...]struct {
	need styleNeeds
	name string
	set  func(*OutputStyle, string)
}{
	{needDateStyle, "datestyle", func(s *OutputStyle, v string) { s.DateStyle, s.DateOrder = misc.ParseDateStyleValue(v) }},
	{needZone, "timezone", func(s *OutputStyle, v string) { s.Zone = v }},
	{needInterval, "intervalstyle", func(s *OutputStyle, v string) { s.Interval = datetime.ParseIntervalStyle(v) }},
	{needFloatDigits, "extra_float_digits", func(s *OutputStyle, v string) {
		if n, err := strconv.Atoi(v); err == nil {
			s.FloatDigits = n
		}
	}},
	{needBytea, "bytea_output", func(s *OutputStyle, v string) { s.ByteaOutput = strings.ToLower(v) }},
	{needMonetary, "lc_monetary", func(s *OutputStyle, v string) { s.Monetary = v }},
}

// outputStyleFor reads the settings needs asks for; the others have their
// defaults.
func outputStyleFor(ctx *Context, needs styleNeeds) OutputStyle {
	st := CanonicalOutputStyle
	if needs == 0 || ctx == nil || ctx.GetSetting == nil {
		return st
	}
	for i := range outputSettings {
		if s := &outputSettings[i]; needs&s.need != 0 {
			if v, ok := ctx.GetSetting(s.name); ok {
				s.set(&st, v)
			}
		}
	}
	return st
}

type outputKind uint8

const (
	outputPlain outputKind = iota // the text of the Datum is the type's
	outputByDatum                 // a type the Datum has to tell
	outputFloat
	outputGeometric
	outputBpchar
	outputInet
	outputDate
	outputTimestamp
	outputTimestampTZ
	outputTime
	outputTimeTZ
	outputInterval
	outputBytea
	outputMoney
	outputReg
	outputXid8
	outputArray
	outputRecord
	outputRange
	outputMultirange
	outputAnyarray
)

// outputFunc is the output function of a type.
type outputFunc struct {
	kind  outputKind
	bits  int // of a float
	needs styleNeeds
	typ   catalog.Type
	// Of an array, record or range: the functions of the element, the fields or the
	// bounds, and whether there are reg* values in it.
	parts []outputFunc
	delim byte
	names bool
}

// outputFuncFor finds the output function of a type; that of a domain is its
// base type's.
func outputFuncFor(ctx *Context, typ catalog.Type) outputFunc {
	f := outputFunc{typ: typ}
	if typ.IsArray || strings.HasSuffix(typ.Name, "[]") {
		if nested, ok := nestedOutputFunc(ctx, typ); ok {
			return nested
		}
		return f
	}
	switch name := typ.Name; name {
	case "int4", "int8", "int2", "text", "varchar", "bool", "numeric", "integer", "int", "bigint", "smallint", "oid", "name", "decimal", "boolean", "character varying":
	case "float8", "double precision", "double", "float":
		f.kind, f.bits, f.needs = outputFloat, 64, needFloatDigits
	case "float4", "real":
		f.kind, f.bits, f.needs = outputFloat, 32, needFloatDigits
	case "point", "lseg", "box", "path", "polygon", "circle", "line":
		f.kind, f.needs = outputGeometric, needFloatDigits
	case "char", "bpchar", "character":
		f.kind = outputBpchar
	case "inet":
		f.kind = outputInet
	case "date":
		f.kind, f.needs = outputDate, needDateStyle
	case "timestamp", "timestamp without time zone":
		f.kind, f.needs = outputTimestamp, needDateStyle
	case "timestamptz", "timestamp with time zone":
		f.kind, f.needs = outputTimestampTZ, needDateStyle|needZone
	case "time", "time without time zone":
		f.kind = outputTime
	case "timetz", "time with time zone":
		f.kind = outputTimeTZ
	case "interval":
		f.kind, f.needs = outputInterval, needInterval
	case "bytea":
		f.kind, f.needs = outputBytea, needBytea
	case "money":
		f.kind, f.needs = outputMoney, needMonetary
	case "xid8":
		f.kind = outputXid8
	case "anyarray":
		f.kind = outputAnyarray
	default:
		if isRegIdentifierTypeName(name) {
			f.kind, f.names = outputReg, true
			break
		}
		if nested, ok := nestedOutputFunc(ctx, typ); ok {
			return nested
		}
		if catalog.TypeNameToOID(name) != catalog.OIDText {
			break
		}
		if c, err := domainOfType(ctx, typ.Name); err == nil && c != nil {
			return outputFuncFor(ctx, c.base)
		}
		f.kind = outputByDatum
	}
	return f
}

// append is OutputFunctionCall. A Datum that is not of the type's kind is text
// that the function has written already, or a literal.
func (f *outputFunc) append(dst []byte, d Datum, st *OutputStyle, ctx *Context) []byte {
	switch f.kind {
	case outputAnyarray:
		if d.Kind == KindString {
			if text, ok := anyarrayOut(ctx, d.StringValue()); ok {
				return append(dst, text...)
			}
		}
	case outputFloat:
		return appendFloatOut(dst, d, f.bits, st.FloatDigits)
	case outputGeometric:
		if st.FloatDigits <= 0 && d.Kind == KindString {
			return appendFloatsOfText(dst, d.StringValue(), st.FloatDigits)
		}
	case outputBpchar:
		if d.Kind == KindString {
			return append(dst, catalog.PadBpchar(f.typ, d.StringValue())...)
		}
	case outputDate, outputTimestamp, outputTimestampTZ:
		if d.Kind == KindTime {
			if text, ok := infiniteTimeText(d); ok {
				return append(dst, text...)
			}
			switch f.kind {
			case outputDate:
				return append(dst, misc.FormatDate(d.TimeValue(), st.DateStyle, st.DateOrder)...)
			case outputTimestamp:
				return misc.AppendTimestamp(dst, d.TimeValue(), st.DateStyle, st.DateOrder)
			}
			return append(dst, misc.FormatTimestampTZ(d.TimeValue(), st.DateStyle, st.DateOrder, st.Zone)...)
		}
	case outputTime:
		if d.Kind == KindTime {
			return append(dst, datetime.FormatTime(pgTimeMicros(d.TimeValue()))...)
		}
	case outputTimeTZ:
		if d.Kind == KindTime {
			return append(dst, datetime.FormatTimeTZ(pgTimeMicros(d.TimeValue()), int32(-d.TimeTZOffsetSecs()))...)
		}
	case outputInterval:
		if d.Kind == KindInterval {
			return append(dst, datetime.EncodeInterval(d.IntervalMonthsValue(), d.IntervalDaysValue(), d.IntervalMicrosValue(), st.Interval)...)
		}
	case outputBytea:
		if d.Kind == KindBytes {
			return append(dst, array.ByteaOutStyled(d.BytesValue(), st.ByteaOutput)...)
		}
	case outputMoney:
		return append(dst, MoneyTextLocale(d, st.Monetary)...)
	case outputReg:
		if d.Kind == KindInt {
			return append(dst, regOutStyled(ctx, f.typ.Name, uint32(d.Int), st)...)
		}
	case outputXid8:
		if d.Kind == KindInt { // a uint64 in an int64
			return strconv.AppendUint(dst, uint64(d.Int), 10)
		}
	case outputByDatum:
		return appendByDatum(dst, d, ctx)
	case outputArray, outputRecord, outputRange, outputMultirange:
		if d.Kind == KindString {
			return f.appendNested(dst, d.StringValue(), st, ctx)
		}
	}
	switch d.Kind {
	case KindTime, KindInterval:
		return appendByDatum(dst, d, ctx) // an expression the planner gave another type
	}
	return d.AppendValueText(dst)
}

func regOutStyled(ctx *Context, typeName string, oid uint32, st *OutputStyle) string {
	switch {
	case st.RegAsOID:
		if oid == 0 {
			return "-"
		}
		return strconv.FormatUint(uint64(oid), 10)
	case ctx == nil:
		return RegOut(typeName, oid, nil, st.QualifyNames)
	case st.QualifyNames:
		return RegOut(typeName, oid, ctx.Catalog, true, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	}
	return RegOutSession(ctx, typeName, oid)
}

// appendByDatum writes a value whose type is not known.
func appendByDatum(dst []byte, d Datum, ctx *Context) []byte {
	switch d.Kind {
	case KindTime:
		st := outputStyleFor(ctx, needDateStyle|needZone)
		return append(dst, formatTimeDatumDateStyle(d, st.DateStyle, st.DateOrder, st.Zone)...)
	case KindInterval:
		st := outputStyleFor(ctx, needInterval)
		return append(dst, datetime.EncodeInterval(d.IntervalMonthsValue(), d.IntervalDaysValue(), d.IntervalMicrosValue(), st.Interval)...)
	case KindBytes:
		st := outputStyleFor(ctx, needBytea)
		return append(dst, array.ByteaOutStyled(d.BytesValue(), st.ByteaOutput)...)
	}
	return d.AppendValueText(dst)
}

// OutputText is OidOutputFunctionCall under the settings of the session: the text of
// a value of type typ that is not NULL. All text the user sees comes from here
// or from RowOutput.
func OutputText(ctx *Context, typ catalog.Type, d Datum) string {
	f := outputFuncFor(ctx, typ)
	if f.kind == outputPlain {
		switch d.Kind {
		case KindString:
			return d.StringValue()
		case KindTime, KindInterval, KindBytes:
		default:
			return string(d.AppendValueText(nil))
		}
	}
	st := outputStyleFor(ctx, f.needs)
	return string(f.append(nil, d, &st, ctx))
}

// exprText is OutputText for the value of an expression.
func exprText(ctx *Context, e optimizer.Expr, d Datum) string {
	t, ok := optimizer.ExprResultType(e)
	if !ok {
		t = optimizer.ExprType(e)
	}
	return OutputText(ctx, t, d)
}

// castText is the cast of a value to text. It is not the output function for bool
// (booltext), char(n) (rtrim1) and inet (network_show, always with the netmask).
func castText(ctx *Context, typ catalog.Type, d Datum) string {
	switch f := outputFuncFor(ctx, typ); {
	case d.Kind == KindBool:
		return strconv.FormatBool(d.BoolValue())
	case f.kind == outputBpchar && d.Kind == KindString:
		return bcTrimRight(d.StringValue())
	case f.kind == outputInet && d.Kind == KindString:
		return networkShow(d.StringValue())
	}
	return OutputText(ctx, typ, d)
}

// castNeedsType reports a type whose cast to text cannot be done from the Datum alone.
func castNeedsType(ctx *Context, typ catalog.Type) bool {
	f := outputFuncFor(ctx, typ)
	return f.needsType()
}

func (f *outputFunc) needsType() bool {
	return f.kind != outputPlain && f.kind != outputByDatum && f.kind != outputBpchar
}

// typedCastText is castText if castNeedsType.
func typedCastText(ctx *Context, typ catalog.Type, d Datum) (string, bool) {
	f := outputFuncFor(ctx, typ)
	switch {
	case !f.needsType():
		return "", false
	case d.Kind == KindBool:
		return strconv.FormatBool(d.BoolValue()), true
	case f.kind == outputInet && d.Kind == KindString:
		return networkShow(d.StringValue()), true
	}
	st := outputStyleFor(ctx, f.needs)
	var buf [64]byte
	return string(f.append(buf[:0], d, &st, ctx)), true
}

// elemType is the element type of an array type.
func elemType(t catalog.Type) catalog.Type {
	switch {
	case t.IsArray:
	case t.Name == "int2vector":
		return catalog.Type{Name: "int2"}
	case t.Name == "oidvector":
		return catalog.Type{Name: "oid"}
	}
	// The fields of an array of anonymous records stay with its elements.
	return catalog.Type{Name: strings.TrimSuffix(t.Name, "[]"), Args: t.Args, Record: t.Record}
}

// recordOf is the text of an anonymous record whose fields have the given types.
func recordOf(ctx *Context, types []catalog.Type, row Row) string {
	parts := make([]string, len(row))
	for i, d := range row {
		if d.IsNull() {
			continue
		}
		var t catalog.Type
		if i < len(types) {
			t = types[i]
		}
		parts[i] = recordFieldQuote(recordFieldText(ctx, t, d))
	}
	return "(" + strings.Join(parts, ",") + ")"
}

// recordFieldText is the text of a field of an anonymous record.
func recordFieldText(ctx *Context, typ catalog.Type, d Datum) string {
	return OutputText(ctx, typ, valueOfLiteral(ctx, typ, d))
}

func schemaTypes(sch optimizer.Schema) []catalog.Type {
	out := make([]catalog.Type, len(sch))
	for i, c := range sch {
		out[i] = c.Type
	}
	return out
}

// outputTextStyled is OutputText under a given style.
func outputTextStyled(ctx *Context, typ catalog.Type, d Datum, st *OutputStyle) string {
	f := outputFuncFor(ctx, typ)
	return string(f.append(nil, d, st, ctx))
}

// inputOfText is the value of a Datum that still is the input text of its type, like
// a default or a parameter the client sent.
func inputOfText(ctx *Context, typ catalog.Type, d Datum) (Datum, error) {
	if d.Kind != KindString || typ.IsArray || typ.Name == "" || isTextTypeName(typ.Name) {
		return d, nil
	}
	v, err := evalCast(d, typ.Name, 0, ctx)
	if err != nil || v.IsNull() {
		return d, err
	}
	return v, nil
}

// RowOutput holds the output functions of the columns of a result.
type RowOutput struct {
	ctx   *Context
	funcs []outputFunc
	needs styleNeeds
	raw   [len(outputSettings)]string
	st    OutputStyle
	buf   []byte
}

// NewRowOutput finds the output functions of the types.
func NewRowOutput(ctx *Context, n int, typ func(i int) catalog.Type) *RowOutput {
	r := &RowOutput{ctx: ctx, funcs: make([]outputFunc, n)}
	for i := range r.funcs {
		r.funcs[i] = outputFuncFor(ctx, typ(i))
		r.needs |= r.funcs[i].needs
	}
	r.st = CanonicalOutputStyle
	r.NextRow()
	return r
}

// NextRow notices settings the row before has changed (set_config).
func (r *RowOutput) NextRow() {
	if r.needs == 0 || r.ctx == nil || r.ctx.GetSetting == nil {
		return
	}
	for i := range outputSettings {
		if s := &outputSettings[i]; r.needs&s.need != 0 {
			if v, ok := r.ctx.GetSetting(s.name); ok && v != r.raw[i] {
				r.raw[i] = v
				s.set(&r.st, v)
			}
		}
	}
}

// Append writes the text of column i, which is not NULL. A column that is not in the
// schema has the text its Datum has.
func (r *RowOutput) Append(dst []byte, i int, d Datum) []byte {
	if i >= len(r.funcs) {
		return d.AppendValueText(dst)
	}
	return r.funcs[i].append(dst, d, &r.st, r.ctx)
}

// text is Append for a caller that copies the text before the next call.
func (r *RowOutput) text(i int, d Datum) []byte {
	r.buf = r.Append(r.buf[:0], i, d)
	return r.buf
}

// appendFloatOut is float4out and float8out. A float is a number or its text
// here.
func appendFloatOut(dst []byte, d Datum, bits, digits int) []byte {
	var v float64
	if d.Kind == KindInt {
		if v = float64(d.Int); bits == 32 {
			v = float64(float32(d.Int))
		}
	} else {
		text := d.Format()
		if digits > 0 && isShortestFloatText(text, bits) {
			return append(dst, text...)
		}
		var err error
		if v, err = strconv.ParseFloat(text, bits); err != nil {
			return append(dst, text...)
		}
	}
	return append(dst, floatOut(v, bits, digits)...)
}

// isShortestFloatText reports whether PGFloatOut would write the number as it
// stands: in fixed notation, with nothing to drop, and with no more digits than
// every float of the size keeps (DBL_DIG, FLT_DIG), so that no other such number
// reads as the same float.
func isShortestFloatText(s string, bits int) bool {
	limit := 15
	if bits == 32 {
		limit = 6
	}
	s = strings.TrimPrefix(s, "-")
	digits, point := 0, -1
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '.' && point < 0:
			point = i
		case c < '0' || c > '9':
			return false
		case digits > 0 || c != '0':
			digits++
		case point >= 0 && i-point > 3:
			return false // below 0.0001
		}
	}
	whole := s
	if point >= 0 {
		if whole = s[:point]; s[len(s)-1] == '0' || point == len(s)-1 {
			return false
		}
	}
	return digits <= limit && whole != "" && (whole[0] != '0' || whole == "0")
}

// floatOut is float8out_internal: the shortest text that reads back as v, or %.*g when
// extra_float_digits is not positive.
func floatOut(v float64, bits, digits int) string {
	if digits > 0 || v != v || v-v != 0 {
		return PGFloatOut(v, bits)
	}
	precision := 15 // DBL_DIG
	if bits == 32 {
		precision = 6 // FLT_DIG
	}
	return strconv.FormatFloat(v, 'g', max(precision+digits, 1), 64)
}

// appendFloatsOfText copies the text of a geometric value and writes its
// coordinates again.
func appendFloatsOfText(dst []byte, text string, digits int) []byte {
	for len(text) > 0 {
		n := strings.IndexAny(text, "()[]{}<>,")
		if n < 0 {
			n = len(text)
		}
		if v, err := strconv.ParseFloat(text[:n], 64); err == nil {
			dst = append(dst, floatOut(v, 64, digits)...)
		} else {
			dst = append(dst, text[:n]...)
		}
		if n < len(text) {
			dst = append(dst, text[n])
			n++
		}
		text = text[n:]
	}
	return dst
}

// anyarrayOut is array_out for a value of the anyarray pseudo-type, such as
// pg_attribute.attmissingval or pg_statistic.stavalues*: the element type
// comes from the array header, not from the column (anyarray_out,
// arrayfuncs.c). The value is the ArrayType without its varlena header, as
// the heap decoder leaves it. Elements are rendered as the session's array
// output function of the element type would (DateStyle, TimeZone, ...). An
// element of an enum or of an array type is read as well, the latter as
// array_out of each element; ok is false for any other element type, and
// the caller then prints what it has. M0150-0030.
func anyarrayOut(ctx *Context, raw string) (string, bool) {
	payload := []byte(raw)
	if len(payload) < 20 || payload[0] == '{' {
		return "", false
	}
	oid := binary.LittleEndian.Uint32(payload[8:12])
	st := arrayOutputStyle(ctx)
	name := catalog.OIDToTypeName(oid)
	switch {
	case catalog.TypeNameToOID(name) == oid:
	case anyarrayEnumElem(ctx, oid, &name, &st):
	default:
		inner, isArray := catalog.BaseOIDForArray(oid)
		if !isArray {
			return "", false
		}
		align := 4
		if _, _, a, _, ok := array.ElemTypeInfo(catalog.OIDToTypeName(inner)); ok && a == 8 {
			align = 8
		}
		st.Elem = &array.ElemReader{Align: align, Text: func(data []byte) (string, int, error) {
			body, n, err := decodePhysicalPGVarlena(data)
			if err != nil {
				return "", 0, err
			}
			text, ok := anyarrayOut(ctx, string(body))
			if !ok {
				return "", 0, fmt.Errorf("anyarray: element of type %d", oid)
			}
			return text, n, nil
		}}
		text, err := array.RenderTextStyled(name, payload, st)
		return text, err == nil
	}
	text, err := array.RenderTextStyled(name, payload, st)
	if err != nil {
		return "", false
	}
	f := outputFuncFor(ctx, catalog.Type{Name: name, IsArray: true})
	session := outputStyleFor(ctx, f.needs)
	return string(f.append(nil, NewStringDatum(text), &session, ctx)), true
}

// anyarrayEnumElem sets the element reader of an array whose element type is
// the enum oid.
func anyarrayEnumElem(ctx *Context, oid uint32, name *string, st *array.OutputStyle) bool {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return false
	}
	et, ok := im.LookupEnumByOID(oid)
	if !ok {
		return false
	}
	s := ctx.enumState(et.Name)
	if s == nil {
		return false
	}
	*name, *st = et.Name, s.arrayStyle(*st)
	return true
}
