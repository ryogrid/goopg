package executor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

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
	enums []*catalog.EnumType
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
)

// NewForeignInput prepares the conversion for the columns of a table.
func NewForeignInput(ctx *Context, cols []catalog.Column) *ForeignInput {
	style := arrayOutputStyle(ctx)
	// The text is in ISO style, whatever the session uses.
	iso := *ctx
	iso.GetSetting = func(name string) (string, bool) {
		if strings.EqualFold(name, "datestyle") {
			return "ISO, MDY", true
		}
		return ctx.FdwSetting(name)
	}
	// The type of an aggregate can have the brackets in its name.
	for i, c := range cols {
		if elem, ok := strings.CutSuffix(c.Type.Name, "[]"); ok {
			cols = slices.Clone(cols)
			cols[i].Type.Name, cols[i].Type.IsArray = elem, true
		}
	}
	enums, _ := resolveEnumColumns(ctx.Catalog, cols)
	in := &ForeignInput{ctx: &iso, enums: enums, cols: cols, kinds: make([]foreignInputKind, len(cols)), style: style}
	for i, c := range cols {
		if c.Type.IsArray || c.DeclaredTypeName != "" || len(c.Type.Args) > 0 {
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
		}
	}
	return in
}

// Value converts the value of column i; nil is NULL, which a domain can reject.
func (in *ForeignInput) Value(i int, text []byte) (Datum, error) {
	col := &in.cols[i]
	if text == nil {
		if col.DeclaredTypeName == "" {
			return NullDatum, nil
		}
		return NullDatum, in.domain(i, NullDatum)
	}
	bits := 0
	switch in.kinds[i] {
	case foreignInputText:
		return NewStringDatum(string(text)), nil
	case foreignInputBool:
		if len(text) == 1 && (text[0] == 't' || text[0] == 'f') {
			return NewBoolDatum(text[0] == 't'), nil
		}
	case foreignInputInt2:
		bits = 16
	case foreignInputInt4:
		bits = 32
	case foreignInputInt8:
		bits = 64
	}
	if bits != 0 {
		if v, err := strconv.ParseInt(string(text), 10, bits); err == nil {
			return NewIntDatum(v), nil
		}
	}

	return in.store(i, NewStringDatum(string(text)))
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
	if text := d.StringValue(); d.Kind == KindString && col.Type.IsArray && (strings.HasPrefix(text, "[") || strings.HasPrefix(text, "{{")) {
		// The tuple format has no place for more dimensions or other bounds.
		return evalCast(d, col.Type.Name+"[]", 0, in.ctx)
	}
	cols, row := in.cols[i:i+1], Row{d}
	if err := coerceRowForConstraintChecks(cols, row, func(int) bool { return true }, in.ctx, 0); err != nil {
		return NullDatum, err
	}
	// What a tuple stores and gives back is what the rest of the executor
	// expects: padded, canonical, arrays in the style of the session.
	data, err := EncodeRowPGCtx(cols, row, in.ctx, 0)
	if err != nil {
		return NullDatum, err
	}
	out := Row{NullDatum}
	if _, err := DecodeRowRangeIntoMctxPGTupleStyled(out, cols, data, nil, 1, nil, in.style, 0, 1, 0); err != nil {
		return NullDatum, err
	}
	if in.enums != nil {
		applyEnumColumns(out, in.enums[i:i+1])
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
	cat, zone := ctx.Catalog, timeZoneFromCtx(ctx)
	if d.Kind == KindString && (typ.IsArray || foreignOutputNested(ctx, typ)) {
		// The text was made under the session's settings; make it again.
		cols := []catalog.Column{{Name: "v", Type: typ}}
		if data, err := EncodeRowPGCtx(cols, Row{d}, ctx, 0); err == nil {
			st := arrayOutputStyle(ctx)
			st.Style, st.Order, st.ByteaMode = "ISO", "MDY", "hex"
			out := Row{NullDatum}
			if _, err := DecodeRowRangeIntoMctxPGTupleStyled(out, cols, data, nil, 1, nil, st, 0, 1, 0); err == nil {
				d = out[0]
			}
		}
	}
	s, err := datumToCopyText(typ, d, "ISO", "MDY", zone, "hex", cat, true)
	if err != nil && d.Kind == KindString {
		// A parameter the client sent as text.
		if d, err = evalCast(d, typ.Name, 0, ctx); err != nil {
			return "", err
		}
		s, err = datumToCopyText(typ, d, "ISO", "MDY", zone, "hex", cat, true)
	}
	if err != nil {
		return "", &ExecError{Code: "XX000", Message: fmt.Sprintf("could not convert a value of type %s to text: %v", typ.Name, err)}
	}
	return s, nil
}

// foreignOutputNested reports the types that hold values of other types.
func foreignOutputNested(ctx *Context, typ catalog.Type) bool {
	if rangeColumnType(ctx, typ.Name) {
		return true
	}
	_, ok := compositeCastTarget(ctx, typ.Name)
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
