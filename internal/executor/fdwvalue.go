package executor

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// ForeignInput turns the text of remote values into column values: for each
// column the input function of its type, with the column's typmod and the
// constraints of its domain. The values are the ones a scan of a local table
// with these contents returns.
type ForeignInput struct {
	ctx   *Context
	cols  []catalog.Column
	info  []colTypeInfo // of columns of a user's type
	kinds []foreignInputKind
	style array.OutputStyle
}

type foreignInputKind uint8

const (
	foreignInputAny foreignInputKind = iota
	foreignInputInt2
	foreignInputInt4
	foreignInputInt8
	foreignInputBool
	foreignInputText
	foreignInputVarchar
	foreignInputBpchar
	foreignInputNumeric
	foreignInputFloat4
	foreignInputFloat8
	foreignInputDate
	foreignInputTimestamp
	foreignInputTimestamptz
	foreignInputUUID
)

// NewForeignInput prepares the conversion for the columns of a table.
func NewForeignInput(ctx *Context, cols []catalog.Column) *ForeignInput {
	// The text is in ISO style, whatever the session uses.
	iso := *ctx
	iso.GetSetting = func(name string) (string, bool) {
		if strings.EqualFold(name, "datestyle") {
			return "ISO, MDY", true
		}
		return ctx.FdwSetting(name)
	}
	// The type of an aggregate can have the brackets in its name.
	im, _ := underlyingInMemory(ctx.Catalog)
	for i, c := range cols {
		t := c.Type
		if elem, ok := strings.CutSuffix(t.Name, "[]"); ok {
			t.Name, t.IsArray = elem, true
		}
		if im != nil {
			t.Class = im.TypeClass(t, ctx.CurrentDatabaseOid)
		}
		if t.Name != c.Type.Name || t.Class != c.Type.Class {
			cols = slices.Clone(cols)
			cols[i].Type = t
		}
	}
	in := &ForeignInput{ctx: &iso, info: ctx.colTypes(cols), cols: cols, kinds: make([]foreignInputKind, len(cols)), style: arrayOutputStyle(ctx)}
	for i, c := range cols {
		if c.Type.IsArray || c.DeclaredTypeName != "" {
			continue
		}
		switch c.Type.Name {
		case "numeric", "decimal":
			in.kinds[i] = foreignInputNumeric
		case "varchar", "character varying":
			in.kinds[i] = foreignInputVarchar
		case "bpchar", "char", "character":
			if len(c.Type.Args) > 0 {
				in.kinds[i] = foreignInputBpchar
			}
		}
		if len(c.Type.Args) > 0 {
			continue
		}
		switch c.Type.Name {
		case "int2", "smallint":
			in.kinds[i] = foreignInputInt2
		case "int4", "integer", "int":
			in.kinds[i] = foreignInputInt4
		case "int8", "bigint":
			in.kinds[i] = foreignInputInt8
		case "bool", "boolean":
			in.kinds[i] = foreignInputBool
		case "text":
			in.kinds[i] = foreignInputText
		case "float4", "real":
			in.kinds[i] = foreignInputFloat4
		case "float8", "double precision":
			in.kinds[i] = foreignInputFloat8
		case "date":
			in.kinds[i] = foreignInputDate
		case "timestamp", "timestamp without time zone":
			in.kinds[i] = foreignInputTimestamp
		case "timestamptz", "timestamp with time zone":
			in.kinds[i] = foreignInputTimestamptz
		case "uuid":
			in.kinds[i] = foreignInputUUID
		}
	}
	return in
}

// Value converts the value of column i; nil is NULL, which a domain can reject.
func (in *ForeignInput) Value(i int, text []byte) (d Datum, err error) {
	err = in.Read(&d, i, text)
	return d, err
}

// Read is Value into *d.
func (in *ForeignInput) Read(d *Datum, i int, text []byte) (err error) {
	switch {
	case text == nil:
		*d = NullDatum
		if in.cols[i].DeclaredTypeName != "" {
			err = in.domain(i, NullDatum)
		}
	case !in.serverText(d, i, text):
		*d, err = in.store(i, NewStringDatum(string(text)))
	}
	return err
}

// serverText converts text in the spelling that a server's output function gives
// to a value of the usual size, as store does. Everything else it leaves to store.
func (in *ForeignInput) serverText(d *Datum, i int, text []byte) (ok bool) {
	switch in.kinds[i] {
	case foreignInputText:
		*d = NewStringDatum(string(text))
		return true
	case foreignInputVarchar:
		args := in.cols[i].Type.Args
		if len(args) == 0 || int64(len(text)) <= args[0] || int64(utf8.RuneCount(text)) <= args[0] {
			*d = NewStringDatum(string(text))
			return true
		}
	case foreignInputBpchar:
		if int64(utf8.RuneCount(text)) == in.cols[i].Type.Args[0] {
			*d = NewStringDatum(string(text))
			return true
		}
	case foreignInputBool:
		if len(text) == 1 && (text[0] == 't' || text[0] == 'f') {
			*d = NewBoolDatum(text[0] == 't')
			return true
		}
	case foreignInputInt2, foreignInputInt4, foreignInputInt8:
		v, scale, ok := serverNumber(text)
		if !ok || scale != 0 || text[len(text)-1] == '.' {
			return false
		}
		*d = NewIntDatum(v)
		return in.kinds[i] == foreignInputInt8 || v == int64(int32(v)) && (in.kinds[i] == foreignInputInt4 || v == int64(int16(v)))
	case foreignInputNumeric:
		v, scale, ok := serverNumber(text)
		if ok && len(in.cols[i].Type.Args) > 0 {
			prec, want, _ := numericColumnTypmod(in.cols[i].Type)
			ok = int(scale) == want && (prec >= len(int64Powers) || max(v, -v) < int64Powers[prec])
		}
		*d = NewNumericInt64Datum(v, scale)
		return ok
	case foreignInputFloat4:
		*d, ok = floatServerText(text, 32)
		return ok
	case foreignInputFloat8:
		*d, ok = floatServerText(text, 64)
		return ok
	case foreignInputDate:
		if len(text) == 10 {
			if days, ok := isoDays(text); ok {
				*d, ok = newDateDatumFromPGDays(days)
				return ok
			}
		}
	case foreignInputTimestamp:
		if micros, ok := isoMicros(text); ok {
			*d = Datum{Kind: KindTime, Int: micros}
			return true
		}
	case foreignInputTimestamptz:
		// The connection has the time zone GMT.
		if utc, found := bytes.CutSuffix(text, []byte("+00")); found {
			if micros, ok := isoMicros(utc); ok {
				*d = Datum{Kind: KindTime, Int: micros, TimeSub: TimeSubTimestampTZ}
				return true
			}
		}
	case foreignInputUUID:
		if len(text) != 36 {
			return false
		}
		for j, c := range text {
			dash := j == 8 || j == 13 || j == 18 || j == 23
			if dash != (c == '-') || !dash && !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
		*d = NewStringDatum(string(text))
		return true
	}
	return false
}

// serverNumber reads an integer or a numeric of at most 18 digits, without an
// exponent, as its digits and its scale.
func serverNumber(text []byte) (v int64, scale int16, ok bool) {
	neg := len(text) > 0 && text[0] == '-'
	if neg {
		text = text[1:]
	}
	if len(text) == 0 || len(text) > 40 { // longer ones are rare, and zeros in front are not counted
		return 0, 0, false
	}
	dot, digits := -1, 0
	for i, c := range text {
		if '0' <= c && c <= '9' {
			if v = v*10 + int64(c-'0'); v != 0 {
				digits++
			}
			if digits > 18 {
				return 0, 0, false
			}
		} else if c == '.' && dot < 0 && len(text) > 1 {
			dot = i
		} else {
			return 0, 0, false
		}
	}
	if dot >= 0 {
		scale = int16(len(text) - dot - 1)
	}
	if neg {
		v = -v
	}
	return v, scale, true
}

var int64Powers = [...]int64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18}

func floatServerText(text []byte, bits int) (Datum, bool) {
	for _, c := range text {
		if (c < '0' || c > '9') && c != '.' && c != '-' && c != '+' && c != 'e' {
			return Datum{}, false
		}
	}
	f, err := strconv.ParseFloat(string(text), bits)
	if err != nil || f == 0 && bytes.ContainsAny(text, "123456789") { // out of range
		return Datum{}, false
	}
	return floatTextDatum(PGFloatOut(f, bits)), true
}

// twoDigits is the number in text[at:at+2], or a number too large for its place.
func twoDigits(text []byte, at int) int {
	a, b := text[at]-'0', text[at+1]-'0'
	if a > 9 || b > 9 {
		return 1000
	}
	return int(a)*10 + int(b)
}

// isoDays reads YYYY-MM-DD at the start of text as days since 2000-01-01.
func isoDays(text []byte) (int32, bool) {
	if len(text) < 10 || text[4] != '-' || text[7] != '-' {
		return 0, false
	}
	century, year, month, day := twoDigits(text, 0), twoDigits(text, 2), twoDigits(text, 5), twoDigits(text, 8)
	if century > 99 || year > 99 || century+year == 0 || month < 1 || month > 12 || day < 1 || day > 31 {
		return 0, false
	}
	year += century * 100
	days := date2j(year, month, day)
	if day > 28 {
		next := date2j(year+month/12, month%12+1, 1)
		if days >= next {
			return 0, false
		}
	}
	return int32(days) + pgDateMinDay, true
}

// isoMicros reads YYYY-MM-DD HH:MM:SS[.ffffff] as microseconds since 2000-01-01.
func isoMicros(text []byte) (int64, bool) {
	days, ok := isoDays(text)
	if !ok || len(text) < 19 || len(text) == 20 || len(text) > 26 || text[10] != ' ' || text[13] != ':' || text[16] != ':' {
		return 0, false
	}
	h, m, s := twoDigits(text, 11), twoDigits(text, 14), twoDigits(text, 17)
	if h > 23 || m > 59 || s > 59 {
		return 0, false
	}
	micros := int64(0)
	if len(text) > 19 {
		if text[19] != '.' {
			return 0, false
		}
		for j := 20; j < 26; j++ {
			micros *= 10
			if j < len(text) {
				if text[j] < '0' || text[j] > '9' {
					return 0, false
				}
				micros += int64(text[j] - '0')
			}
		}
	}
	return (int64(days)*86400+int64(h*3600+m*60+s))*1e6 + micros, true
}

// isoDateTime reads a date or a timestamp without time zone in the form that all
// settings of DateStyle and TimeZone read alike.
func isoDateTime(typ string, text []byte) (Datum, bool) {
	switch {
	case typ == "timestamp":
		if micros, ok := isoMicros(text); ok {
			return Datum{Kind: KindTime, Int: micros}, true
		}
	case typ == "date" && len(text) == 10:
		if days, ok := isoDays(text); ok {
			return newDateDatumFromPGDays(days)
		}
	}
	return Datum{}, false
}

// Datum converts a value that is to be assigned to column i, as Value does with
// text. It needs an input made by newForeignRowInput.
func (in *ForeignInput) Datum(i int, d Datum) (Datum, error) {
	if d.IsNull() {
		return in.Value(i, nil)
	}
	switch in.kinds[i] {
	case foreignInputText:
		if d.Kind == KindString {
			return d, nil
		}
	case foreignInputBool:
		if d.Kind == KindBool {
			return d, nil
		}
	case foreignInputInt8:
		if d.Kind == KindInt {
			return d, nil
		}
	case foreignInputInt4:
		if d.Kind == KindInt && d.Int == int64(int32(d.Int)) {
			return d, nil
		}
	case foreignInputInt2:
		if d.Kind == KindInt && d.Int == int64(int16(d.Int)) {
			return d, nil
		}
	case foreignInputNumeric:
		if d.Kind == KindNumeric && d.Flags == 0 && len(in.cols[i].Type.Args) == 0 {
			return d, nil
		}
	case foreignInputVarchar:
		if args := in.cols[i].Type.Args; d.Kind == KindString && (len(args) == 0 || int64(utf8.RuneCountInString(d.StringValue())) <= args[0]) {
			return d, nil
		}
	case foreignInputBpchar:
		if d.Kind == KindString && int64(utf8.RuneCountInString(d.StringValue())) <= in.cols[i].Type.Args[0] {
			return NewStringDatum(catalog.PadBpchar(in.cols[i].Type, d.StringValue())), nil
		}
	case foreignInputTimestamp:
		if d.Kind == KindTime && d.TimeSub == 0 {
			return d, nil
		}
	case foreignInputTimestamptz:
		if d.Kind == KindTime && d.TimeSub == TimeSubTimestampTZ && d.Int != math.MaxInt64 && d.Int != math.MinInt64 {
			return d, nil
		}
	case foreignInputDate:
		if d.IsDate() {
			return d, nil
		}
	}
	return in.store(i, d)
}

// newForeignRowInput is NewForeignInput for values of the session, whose dates
// are in the session's style.
func newForeignRowInput(ctx *Context, cols []catalog.Column) *ForeignInput {
	in := NewForeignInput(ctx, cols)
	in.ctx = ctx
	return in
}

func (in *ForeignInput) store(i int, d Datum) (Datum, error) {
	col := &in.cols[i]
	if text := d.StringValue(); d.Kind == KindString && col.Type.IsArray && (!strings.HasPrefix(text, "{") || strings.HasPrefix(text, "{{")) {
		// The tuple format has no place for more dimensions or other bounds. What has no
		// brace at all is an error of array_in.
		return evalCast(d, col.Type.Name+"[]", 0, in.ctx)
	}
	cols, row := in.cols[i:i+1], Row{d}
	if err := coerceRowForConstraintChecks(cols, row, func(int) bool { return true }, in.ctx, 0); err != nil {
		return NullDatum, err
	}
	// What a tuple stores and gives back is what the rest of the executor
	// expects: padded, canonical.
	data, err := EncodeRowPGCtx(cols, row, in.ctx, 0)
	if err != nil {
		return NullDatum, err
	}
	out := Row{NullDatum}
	var info []colTypeInfo
	if in.info != nil {
		info = in.info[i : i+1]
	}
	if _, err := decodeRowRangeInfo(out, cols, info, data, nil, 1, nil, in.style, 0, 1, 0); err != nil {
		return NullDatum, err
	}
	if col.DeclaredTypeName != "" {
		if err := in.domain(i, out[0]); err != nil {
			return NullDatum, err
		}
	}
	return out[0], nil
}

func (in *ForeignInput) domain(i int, d Datum) error {
	im, ok := underlyingInMemory(in.ctx.Catalog)
	if !ok {
		return nil
	}
	ctx := *in.ctx
	ctx.Catalog = im
	return checkDomainConstraintsForRow(&ctx, in.cols[i:i+1], Row{d})
}

// ForeignOutput is the output function of a type under the settings
// postgres_fdw sends values with (set_transmission_modes): DateStyle ISO,
// IntervalStyle postgres, extra_float_digits 3 and a search_path of pg_catalog.
func ForeignOutput(ctx *Context, typ catalog.Type, d Datum) (string, error) {
	if d.IsNull() {
		return "", errors.New("NULL has no text")
	}
	if d.Kind == KindString && (typ.IsArray || foreignOutputNested(ctx, typ)) {
		// It can be a parameter in the client's spelling.
		name := typ.Name
		if typ.IsArray {
			name += "[]"
		}
		if v, err := evalCast(d, name, 0, ctx); err == nil {
			d = v
		}
	}
	d, err := inputOfText(ctx, typ, d) // a parameter the client sent
	if err != nil {
		return "", err
	}
	style := storedOutputStyle
	style.Zone = timeZoneFromCtx(ctx)
	return outputTextStyled(ctx, typ, d, &style), nil
}

// foreignOutputNested reports the types that hold values of other types.
func foreignOutputNested(ctx *Context, typ catalog.Type) bool {
	if rangeColumnType(ctx, typ.Name) {
		return true
	}
	_, ok := compositeCastTarget(ctx, columnTypeName(ctx, typ))
	return ok
}

// WithErrorContext adds a line to an error's CONTEXT, outside of those it has.
func WithErrorContext(err error, line string) error {
	var ee *ExecError
	if !errors.As(err, &ee) {
		ee = &ExecError{Code: "XX000", Message: err.Error()}
	}
	out := *ee
	if out.Context != "" {
		out.Context += "\n"
	}
	out.Context += line
	return &out
}

// ParseTID is tidin.
func ParseTID(text string) (storage.ItemPointer, error) {
	block, off, ok := parseTidInput(text)
	if !ok {
		return storage.ItemPointer{}, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type %s: \"%s\"", "tid", text)}
	}
	return storage.ItemPointer{Block: storage.BlockNumber(block), Offset: off}, nil
}

// ExtensionOfObject is getExtensionOfObject: the extension that an object
// belongs to according to pg_depend, or 0.
func ExtensionOfObject(ctx *Context, classID, objectID uint32) uint32 {
	if ctx.Pool == nil {
		return 0
	}
	rel := pgDependRel(ctx)
	nBlocks, err := ctx.Pool.NBlocks(rel)
	if err != nil {
		return 0
	}
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		pinned, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			return 0
		}
		pinned.RLock()
		page := pinned.Page()
		ext := uint32(0)
		count, _ := storage.PageLinePointerCount(page)
		for line := uint16(1); line <= uint16(count) && ext == 0; line++ {
			ht, err := storage.PageGetHeapTuple(page, line)
			if err != nil || len(ht.Data) < 25 || !catalogTupleLive(ctx, ht.Header) {
				continue
			}
			field := func(off int) uint32 { return binary.LittleEndian.Uint32(ht.Data[off:]) }
			if field(0) == classID && field(4) == objectID && field(8) == 0 && field(12) == pgExtensionRelOID && ht.Data[24] == 'e' {
				ext = field(16)
			}
		}
		pinned.RUnlock()
		ctx.Pool.Unpin(pinned)
		if ext != 0 {
			return ext
		}
	}
	return 0
}
