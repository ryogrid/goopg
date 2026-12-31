package executor

import (
	"encoding/binary"
	"math/big"
	"strconv"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/partition"
	"github.com/goopg/goopg/internal/tsearch"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// An array, jsonb, range or composite value is a text in a Datum, and two texts
// can be the same value: {1.0,2} and {1,2.00}, or {"a":1.0} and {"a":1}. An inet
// is a text that sorts in another way, and so is an enum label. The key
// image of such a value is a bytea with the order and the equality of the type's
// default operator class: array_cmp, compareJsonbContainers, range_cmp,
// record_cmp, network_cmp, enum_cmp. Row keys, sort keys and comparisons use it in place of the value.

// keyEncoder appends the image of a value that is not NULL. What it appends says
// where it ends.
type keyEncoder func(ctx *Context, buf []byte, d Datum) ([]byte, error)

// textIsKey reports the types known to have no image, before any lookup.
func textIsKey(t *catalog.Type) bool {
	if t.IsArray {
		return false
	}
	if t.Name == "text" {
		return true
	}
	switch t.Name {
	case "", "varchar", "character varying", "bpchar", "char", "character", "name", "unknown",
		"numeric", "decimal", "float8", "double precision", "float4", "real", "bool", "boolean",
		"int2", "int4", "int8", "smallint", "int", "integer", "bigint", "smallserial", "serial", "bigserial", "oid", "date", "timestamp", "timestamptz",
		"time", "timetz", "interval", "bytea", "uuid", "bit", "varbit", "json", "record":
		return true
	}
	return false
}

// keyImage is the image of d, or d itself if its type compares as the Datum does.
func keyImage(ctx *Context, t catalog.Type, d Datum) Datum {
	if d.Kind != KindString && d.Kind != KindEnum || ctx == nil || textIsKey(&t) {
		return d
	}
	enc := ctx.keyEncoderOf(t)
	if enc == nil {
		return d
	}
	b, err := enc(ctx, nil, d)
	if err != nil {
		return d // not a value of the type: as its text
	}
	return NewBytesDatum(b)
}

// isTextColumn tells the most frequent expression without an image at once.
func isTextColumn(e optimizer.Expr) bool {
	c, ok := e.(*optimizer.ColumnRef)
	return ok && !c.Type.IsArray && (c.Type.Name == "text" || c.Type.Name == "varchar" || c.Type.Name == "bpchar")
}

// pairImages are the images of a value of l and one of r that are compared, or the
// two values. The type is that of either side: a literal, or a parameter of the
// executor, has none.
func pairImages(ctx *Context, l, r optimizer.Expr, a, b Datum) (Datum, Datum) {
	if !needImages(a, b) {
		return a, b
	}
	t, ok := pairImageType(l, r)
	if !ok {
		return a, b
	}
	x, y := keyImage(ctx, t, a), keyImage(ctx, t, b)
	if x.Kind != y.Kind {
		return a, b
	}
	return x, y
}

// needImages says that a and b are texts, or an enum value and a label. Two enum
// values compare as they are.
func needImages(a, b Datum) bool {
	return a.Kind == KindString && (b.Kind == KindString || b.Kind == KindEnum) || a.Kind == KindEnum && b.Kind == KindString
}

func pairImageType(l, r optimizer.Expr) (catalog.Type, bool) {
	if t, ok := keyImageType(l, r); ok {
		return t, true
	}
	return keyImageType(r, l)
}

// keyImageType is the type whose image a value of e needs that is compared with
// one of other (or nil); ok is false if it is known to need none. An untyped
// literal or a parameter of the executor has the type of the other side.
func keyImageType(e, other optimizer.Expr) (catalog.Type, bool) {
	if c, ok := e.(*optimizer.ColumnRef); ok && c.Type.Name != "" { // asked for each row
		if textIsKey(&c.Type) {
			return catalog.Type{}, false
		}
		return c.Type, true
	}
	if e == nil {
		return catalog.Type{}, false
	}
	t, ok := optimizer.ExprResultType(e)
	if other != nil && (!ok || isUnknownOperand(e)) {
		t, ok = optimizer.ExprResultType(other)
	}
	return t, ok && !textIsKey(&t)
}

// comparesByImage reports a comparison whose operands need images. Without a
// catalog it is also true for a type that it does not know.
func comparesByImage(ctx *Context, l, r optimizer.Expr) bool {
	t, ok := pairImageType(l, r)
	if !ok {
		return false
	}
	return ctx == nil || ctx.Catalog == nil || ctx.keyEncoderOf(t) != nil
}

type inImage struct {
	typ catalog.Type
	ok  bool
}

// inOperandImageType is inImageType, found once and not for each row. The records of a
// list have no image: recordInList compares them.
func inOperandImageType(ctx *Context, x *optimizer.InExpr) (catalog.Type, bool) {
	if ctx == nil {
		return inImageType(x)
	}
	t, known := ctx.inImageTypes[x]
	if !known {
		if x.Plan != nil || !mayBeRecord(ctx, x.Operand) {
			t.typ, t.ok = inImageType(x)
		}
		if ctx.inImageTypes == nil {
			ctx.inImageTypes = make(map[*optimizer.InExpr]inImage)
		}
		ctx.inImageTypes[x] = t
	}
	return t.typ, t.ok
}

// inImageType is the type whose images x compares.
func inImageType(x *optimizer.InExpr) (catalog.Type, bool) {
	if x.AnyOp != 0 && !isComparisonOpCode(x.AnyOp) {
		return catalog.Type{}, false
	}
	if _, isRow := x.Operand.(*optimizer.RowExpr); isRow {
		return catalog.Type{}, false
	}
	if !isUnknownOperand(x.Operand) {
		return keyImageType(x.Operand, nil)
	}
	if x.Plan != nil {
		if out := x.Plan.Output(); len(out) > 0 {
			return out[0].Type, !textIsKey(&out[0].Type)
		}
	}
	for _, e := range x.List {
		if !isUnknownOperand(e) {
			return keyImageType(e, nil)
		}
	}
	return catalog.Type{}, false
}

// keyImages are the images of a list.
func keyImages(ctx *Context, t catalog.Type, values []Datum) []Datum {
	out := make([]Datum, len(values))
	for i, v := range values {
		out[i] = keyImage(ctx, t, v)
	}
	return out
}

// firstTypedExpr is the first of exprs that is no untyped literal.
func firstTypedExpr(exprs []optimizer.Expr) optimizer.Expr {
	for _, e := range exprs {
		if !isUnknownOperand(e) {
			return e
		}
	}
	return exprAt(exprs, 0)
}

func exprAt(exprs []optimizer.Expr, i int) optimizer.Expr {
	if i < len(exprs) {
		return exprs[i]
	}
	return nil
}

// keyForm says how a column of a row key differs from its value.
type keyForm struct {
	trim bool          // char(n), without its padding
	typ  *catalog.Type // a type with a key image
}

// keyForms are those of the columns of a key; nil if all are as their values.
type keyForms []keyForm

func (f keyForms) of(ctx *Context, i int, d Datum) Datum {
	if i >= len(f) {
		return d
	}
	return f[i].of(ctx, d)
}

func (f keyForm) of(ctx *Context, d Datum) Datum {
	switch {
	case f.trim:
		return trimStringDatum(d)
	case f.typ != nil:
		return keyImage(ctx, *f.typ, d)
	}
	return d
}

// schemaKeyForms are the forms of the columns of s.
func schemaKeyForms(s optimizer.Schema) keyForms {
	var forms keyForms
	for i, c := range s {
		f := typeKeyForm(c.Type)
		if f == (keyForm{}) {
			continue
		}
		if forms == nil {
			forms = make(keyForms, len(s))
		}
		forms[i] = f
	}
	return forms
}

func typeKeyForm(t catalog.Type) keyForm {
	switch {
	case bpcharCatalogType(t):
		return keyForm{trim: true}
	case !textIsKey(&t):
		typ := t // only this one goes to the heap
		return keyForm{typ: &typ}
	}
	return keyForm{}
}

// exprKeyForm is the form of a value of e that is compared with one of other (or
// nil).
func exprKeyForm(e, other optimizer.Expr) keyForm {
	if e == nil {
		return keyForm{}
	}
	if declaredBpcharTypmod(e) > 0 || other != nil && isUnknownOperand(e) && declaredBpcharTypmod(other) > 0 {
		return keyForm{trim: true}
	}
	if t, ok := keyImageType(e, other); ok {
		typ := t // only this one goes to the heap
		return keyForm{typ: &typ}
	}
	return keyForm{}
}

// exprsKeyForms are the forms of a list of keys.
func exprsKeyForms(exprs []optimizer.Expr) keyForms {
	var forms keyForms
	for i, e := range exprs {
		f := exprKeyForm(e, nil)
		if f == (keyForm{}) {
			continue
		}
		if forms == nil {
			forms = make(keyForms, len(exprs))
		}
		forms[i] = f
	}
	return forms
}

type keyEncoderName struct {
	name   string
	array  bool
	member bool // of a container: memberKeyEncoder
}

// keyEncoderCache keeps the encoders that a statement has looked up. Its workers
// share it.
type keyEncoderCache struct{ m sync.Map }

func (ctx *Context) keyEncoderOf(t catalog.Type) keyEncoder {
	if ctx.keyEncoders == nil {
		ctx.keyEncoders = &keyEncoderCache{}
	}
	name := keyEncoderName{name: t.Name, array: t.IsArray}
	if v, ok := ctx.keyEncoders.m.Load(name); ok {
		return v.(keyEncoder)
	}
	enc := newKeyEncoder(ctx, t)
	ctx.keyEncoders.m.Store(name, enc)
	return enc
}

// memberKeyEncoderOf is memberKeyEncoder, found once in a statement.
func (ctx *Context) memberKeyEncoderOf(t catalog.Type) keyEncoder {
	if ctx.keyEncoders == nil {
		ctx.keyEncoders = &keyEncoderCache{}
	}
	name := keyEncoderName{name: t.Name, member: true}
	if v, ok := ctx.keyEncoders.m.Load(name); ok {
		return v.(keyEncoder)
	}
	enc := memberKeyEncoder(ctx, t)
	ctx.keyEncoders.m.Store(name, enc)
	return enc
}

// newKeyEncoder is nil for a type whose Datum is compared as it is.
func newKeyEncoder(ctx *Context, t catalog.Type) keyEncoder {
	if t.IsArray {
		return arrayKeyEncoder(ctx, catalog.Type{Name: t.Name})
	}
	name := t.Name
	if elem, ok := strings.CutSuffix(name, "[]"); ok { // the type of a cast
		return arrayKeyEncoder(ctx, catalog.Type{Name: strings.TrimRight(elem, "[] ")})
	}
	switch name {
	case "jsonb":
		return jsonbKeyEncoder
	case "inet", "cidr":
		col := &catalog.Column{Name: name, Type: t}
		return func(_ *Context, buf []byte, d Datum) ([]byte, error) {
			k, err := encodeInetBTreeKey(d, col, -1)
			if err != nil {
				return nil, err
			}
			return append(buf, k...), nil
		}
	case "oidvector":
		return oidVectorKey
	case "tsvector":
		return func(_ *Context, buf []byte, d Datum) ([]byte, error) {
			v, err := tsearch.ParseVector(d.StringValue())
			return v.AppendKey(buf), err
		}
	case "tsquery":
		return func(_ *Context, buf []byte, d Datum) ([]byte, error) {
			q, err := tsearch.ParseQuery(d.StringValue(), nil)
			return q.AppendKey(buf), err
		}
	case "int2vector":
		return nil
	}
	if info, ok := lookupRangeTypeForIO(name, ctx); ok {
		enc := rangeKeyEncoder(ctx, info)
		return func(ctx *Context, buf []byte, d Datum) ([]byte, error) {
			r, err := info.deserialize(name, d, 0, ctx)
			if err != nil {
				return nil, err
			}
			return enc(ctx, buf, r)
		}
	}
	if r, ok := multirangeElement(ctx, name); ok {
		if info, ok := lookupRangeTypeForIO(r, ctx); ok {
			return multirangeKeyEncoder(&rangeCalc{name: r, info: info}, rangeKeyEncoder(ctx, info))
		}
	}
	if ctx.Catalog == nil {
		return nil
	}
	if fields, ok := compositeKeyFields(ctx, t); ok {
		if !recordHasOrder(ctx, fields, 0) {
			return nil // recordComparer reports the column that has none
		}
		return recordKeyEncoder(ctx, fields)
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if et, ok := im.LookupEnum(t.Name); ok {
			return enumKeyEncoder(im, et)
		}
		if base, ok := im.DomainBaseType(t.Name, ctx.CurrentDatabaseOid); ok && (base.IsArray || base.Name != t.Name) {
			return newKeyEncoder(ctx, base)
		}
	}
	return nil
}

// oidVectorKey is the order of btoidvectorcmp: a shorter vector is less.
func oidVectorKey(_ *Context, buf []byte, d Datum) ([]byte, error) {
	oids, err := oidVectorOfText(d.StringValue())
	if err != nil {
		return nil, err
	}
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(oids)))
	for _, o := range oids {
		buf = binary.BigEndian.AppendUint32(buf, o)
	}
	return buf, nil
}

func oidVectorOfText(s string) ([]uint32, error) {
	fields := strings.Fields(s)
	oids := make([]uint32, len(fields))
	for i, f := range fields {
		o, err := strconv.ParseUint(f, 10, 32)
		if err != nil {
			return nil, err
		}
		oids[i] = uint32(o)
	}
	return oids, nil
}

// enumKeyEncoder is the order of enum_cmp.
func enumKeyEncoder(im *catalog.InMemory, et *catalog.EnumType) keyEncoder {
	order := make(map[string]float64, len(et.Values))
	for _, v := range et.Values {
		order[v.Label] = v.SortOrder
	}
	return func(_ *Context, buf []byte, d Datum) ([]byte, error) {
		if d.Kind == KindEnum {
			return append(buf, nbtree.EncodeFloat8(d.EnumSortOrder())...), nil
		}
		o, ok := order[d.StringValue()]
		if !ok {
			v := labelOfValue(im, et, d.StringValue())
			if v == nil {
				return nil, &ExecError{Code: "22P02", Message: "invalid input value for enum " + et.Name + ": \"" + d.StringValue() + "\""}
			}
			o = v.SortOrder
		}
		return append(buf, nbtree.EncodeFloat8(o)...), nil
	}
}

// memberKeyEncoder encodes the members of a container, whose values are the
// texts that the input function of the type reads.
func memberKeyEncoder(ctx *Context, t catalog.Type) keyEncoder {
	if enc := newKeyEncoder(ctx, t); enc != nil {
		return enc
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if ok {
		if base, ok := im.DomainBaseType(t.Name, ctx.CurrentDatabaseOid); ok {
			t = base
		}
	}
	if ok || parsefunc.IsBuiltinType(t.Name) {
		if key := partitionKeyEncoder(im, partition.KeyCol{Name: t.Name, Type: t}); key != nil {
			return func(ctx *Context, buf []byte, d Datum) ([]byte, error) {
				d, err := inputOfText(ctx, t, d)
				if err != nil {
					return nil, err
				}
				b, err := key(ctx, d)
				if err != nil {
					return nil, err
				}
				return append(buf, nbtree.EncodeVarchar(b)...), nil
			}
		}
	}
	return func(ctx *Context, buf []byte, d Datum) ([]byte, error) {
		d, err := inputOfText(ctx, t, d)
		if err != nil {
			return nil, err
		}
		return append(buf, nbtree.EncodeVarchar(appendDatumKey(nil, d))...), nil
	}
}

// arrayKeyEncoder is the order of array_cmp: the elements, their number, the
// number of dimensions, and the dimensions.
func arrayKeyEncoder(ctx *Context, elem catalog.Type) keyEncoder {
	enc, delim := memberKeyEncoder(ctx, elem), array.ElemDelim(elem.Name)
	return func(ctx *Context, buf []byte, d Datum) ([]byte, error) {
		a, ok := parseMDArrayText(d.StringValue(), delim)
		if !ok {
			return nil, &ExecError{Code: "22P02", Message: "malformed array literal: \"" + d.StringValue() + "\""}
		}
		var err error
		for _, e := range a.elems {
			if !e.Quoted && strings.EqualFold(e.Text, "null") {
				buf = append(buf, arrayKeyElemNull)
				continue
			}
			if buf, err = enc(ctx, append(buf, arrayKeyElemPresent), NewStringDatum(e.Text)); err != nil {
				return nil, err
			}
		}
		buf = append(buf, arrayKeyEnd, byte(len(a.dims)))
		for i := range a.dims {
			buf = append(buf, nbtree.EncodeInt4(int32(a.dims[i]))...)
		}
		for i := range a.dims {
			buf = append(buf, nbtree.EncodeInt4(int32(a.lbounds[i]))...)
		}
		return buf, nil
	}
}

// recordHasOrder says that each column has a default btree operator class.
func recordHasOrder(ctx *Context, fields []catalog.Column, depth int) bool {
	for _, f := range fields {
		if !comparableType(f.Type, false) || depth > 20 {
			return false
		}
		if sub, ok := compositeKeyFields(ctx, f.Type); ok && !recordHasOrder(ctx, sub, depth+1) {
			return false
		}
	}
	return true
}

// recordKeyEncoder is the order of record_cmp.
func recordKeyEncoder(ctx *Context, fields []catalog.Column) keyEncoder {
	encs := make([]keyEncoder, len(fields))
	for i, f := range fields {
		encs[i] = memberKeyEncoder(ctx, f.Type)
	}
	return func(ctx *Context, buf []byte, d Datum) ([]byte, error) {
		if v := rowValueOf(&d); v != nil && len(v.desc.visible) == len(encs) {
			err := v.fields(func(i int, d Datum) (err error) {
				if d.IsNull() {
					buf = append(buf, recordKeyFieldNull)
					return nil
				}
				buf, err = encs[i](ctx, append(buf, recordKeyFieldPresent), d)
				return err
			})
			return append(buf, recordKeyEnd), err
		}
		vals, nulls, err := parseRecordText(d.StringValue())
		if err != nil {
			return nil, err
		}
		for i, enc := range encs {
			// ALTER TYPE ADD ATTRIBUTE leaves values that end earlier.
			if i >= len(vals) || nulls[i] {
				buf = append(buf, recordKeyFieldNull)
				continue
			}
			if buf, err = enc(ctx, append(buf, recordKeyFieldPresent), NewStringDatum(vals[i])); err != nil {
				return nil, err
			}
		}
		return append(buf, recordKeyEnd), nil
	}
}

type rangeEncoder func(ctx *Context, buf []byte, r rangeValue) ([]byte, error)

// rangeKeyEncoder is the order of range_cmp.
func rangeKeyEncoder(ctx *Context, info builtinRangeType) rangeEncoder {
	enc := memberKeyEncoder(ctx, catalog.Type{Name: info.subtype})
	// An infinite bound is below or above all; an exclusive lower bound is after
	// its value, an exclusive upper one before it.
	bound := func(ctx *Context, buf []byte, b rangeBound) ([]byte, error) {
		if b.infinite {
			if b.lower {
				return append(buf, 0), nil
			}
			return append(buf, 2), nil
		}
		buf, err := enc(ctx, append(buf, 1), b.val)
		switch {
		case b.inclusive:
			return append(buf, 1), err
		case b.lower:
			return append(buf, 2), err
		}
		return append(buf, 0), err
	}
	return func(ctx *Context, buf []byte, r rangeValue) (_ []byte, err error) {
		if r.empty {
			return append(buf, 0), nil
		}
		if buf, err = bound(ctx, append(buf, 1), r.lower); err != nil {
			return nil, err
		}
		return bound(ctx, buf, r.upper)
	}
}

// multirangeElement is the range type of a multirange type.
func multirangeElement(ctx *Context, name string) (string, bool) {
	r := strings.TrimPrefix(name, "pg_catalog.")
	if i := strings.Index(r, "multirange"); i >= 0 {
		r = r[:i] + r[i+len("multi"):]
		if _, ok := builtinRangeTypes[r]; ok {
			return r, true
		}
	}
	if ctx == nil { // while the operators are built
		return "", false
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if rt, ok := im.LookupRangeTypeByMultirangeName(name, ctx.CurrentDatabaseOid); ok {
			return im.TypeReference(rt.NamespaceOID, rt.Name), true
		}
	}
	return "", false
}

// multirangeKeyEncoder is the order of multirange_cmp.
func multirangeKeyEncoder(calc *rangeCalc, enc rangeEncoder) keyEncoder {
	return func(ctx *Context, buf []byte, d Datum) ([]byte, error) {
		c := *calc
		c.ctx = ctx
		values, err := c.spansOf(d)
		if err != nil {
			return nil, err
		}
		for _, r := range values {
			if buf, err = enc(ctx, append(buf, arrayKeyElemPresent), r); err != nil {
				return nil, err
			}
		}
		return append(buf, arrayKeyEnd), nil
	}
}

// jsonbKeyEncoder is the order of jsonbCompare.
func jsonbKeyEncoder(_ *Context, buf []byte, d Datum) ([]byte, error) {
	v, err := parseJSONBText(d.StringValue())
	if err != nil {
		return nil, err
	}
	if v.kind < jsonbArray {
		// Stored as an array of one element, before a real one of that length.
		buf = append(buf, 4, 0, 0, 0, 1, 0)
	} else if v.kind == jsonbArray {
		buf = append(buf, 4)
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(v.arr)))
		buf = append(buf, 1)
		for _, e := range v.arr {
			buf = appendJSONBKey(buf, e)
		}
		return buf, nil
	}
	return appendJSONBKey(buf, v), nil
}

// appendJSONBKey begins with the place of the type in enum jbvType.
func appendJSONBKey(buf []byte, v jsonbValue) []byte {
	switch v.kind {
	case jsonbNull:
		return append(buf, 0)
	case jsonbString:
		return append(append(buf, 1), nbtree.EncodeVarchar([]byte(v.str))...)
	case jsonbNumber:
		return appendJSONNumberKey(append(buf, 2), v.num)
	case jsonbBool:
		if v.b {
			return append(buf, 3, 1)
		}
		return append(buf, 3, 0)
	case jsonbArray:
		buf = binary.BigEndian.AppendUint32(append(buf, 4), uint32(len(v.arr)))
		for _, e := range v.arr {
			buf = appendJSONBKey(buf, e)
		}
		return buf
	}
	pairs := canonicalJSONBObjectPairs(v.obj)
	buf = binary.BigEndian.AppendUint32(append(buf, 5), uint32(len(pairs)))
	for _, p := range pairs {
		buf = append(buf, nbtree.EncodeVarchar([]byte(p.key))...)
		buf = appendJSONBKey(buf, p.val)
	}
	return buf
}

func appendJSONNumberKey(buf []byte, num string) []byte {
	digits, exp, _ := strings.Cut(strings.ToLower(num), "e")
	whole, frac, _ := strings.Cut(digits, ".")
	m, ok := new(big.Int).SetString(whole+frac, 10)
	e := new(big.Int)
	if exp != "" && ok {
		_, ok = e.SetString(strings.TrimPrefix(exp, "+"), 10)
	}
	scale := int64(len(frac)) - e.Int64()
	if !ok || scale != int64(int16(scale)) {
		return append(buf, nbtree.EncodeVarchar([]byte(num))...)
	}
	return append(buf, nbtree.EncodeVarchar(nbtree.EncodeNumericKey(m, int16(scale)))...)
}
