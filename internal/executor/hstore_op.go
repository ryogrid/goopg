package executor

// The functions of contrib/hstore/hstore_op.c and hstore_io.c on goopg's form of an
// hstore, its text (hstore.go).

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// hstoreCompareKeys is the order of the pairs: the length first.
func hstoreCompareKeys(a, b string) int {
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

func hstoreFind(pairs []hstorePair, key string) (hstorePair, bool) {
	i, ok := slices.BinarySearchFunc(pairs, key, func(p hstorePair, key string) int { return hstoreCompareKeys(p.key, key) })
	if !ok {
		return hstorePair{}, false
	}
	return pairs[i], true
}

// sameValue tells whether two pairs have one value.
func (p hstorePair) sameValue(q hstorePair) bool {
	return p.isNull == q.isNull && (p.isNull || p.val == q.val)
}

func (p hstorePair) value() Datum {
	if p.isNull {
		return NullDatum
	}
	return NewStringDatum(p.val)
}

// hstoreFilter is hs without the pairs that drop chooses.
func hstoreFilter(hs []hstorePair, drop func(hstorePair) bool) Datum {
	return hstoreDatum(slices.DeleteFunc(hs, drop))
}

// hstoreDatum is the value of sorted pairs.
func hstoreDatum(pairs []hstorePair) Datum { return NewStringDatum(hstoreText(pairs)) }

func hstoreContains(val, tmpl []hstorePair) bool {
	return !slices.ContainsFunc(tmpl, func(t hstorePair) bool {
		v, ok := hstoreFind(val, t.key)
		return !ok || !v.sameValue(t)
	})
}

// hstoreBinary is the varlena value of PostgreSQL without its length: the count with the
// flag of the version, the end positions of the keys and values, and the strings.
func hstoreBinary(pairs []hstorePair) []byte {
	const isFirst, isNull = 0x80000000, 0x40000000
	le := binary.LittleEndian
	out := le.AppendUint32(nil, uint32(len(pairs))|0x80000000)
	end := uint32(0)
	var flags uint32 = isFirst
	for _, p := range pairs {
		end += uint32(len(p.key))
		out = le.AppendUint32(out, end|flags)
		flags = 0
		if p.isNull {
			out = le.AppendUint32(out, end|isNull)
			continue
		}
		end += uint32(len(p.val))
		out = le.AppendUint32(out, end)
	}
	for _, p := range pairs {
		out = append(append(out, p.key...), p.val...)
	}
	return out
}

// hstoreCompare is hstore_cmp: the strings of all pairs as one, then the positions.
func hstoreCompare(a, b []hstorePair) int {
	if len(a) == 0 || len(b) == 0 {
		return cmp.Compare(len(a), len(b))
	}
	join := func(pairs []hstorePair) string {
		var s strings.Builder
		for _, p := range pairs {
			s.WriteString(p.key)
			s.WriteString(p.val)
		}
		return s.String()
	}
	x, y := join(a), join(b)
	n := min(len(x), len(y))
	if c := cmp.Or(strings.Compare(x[:n], y[:n]), cmp.Compare(len(x), len(y)), cmp.Compare(len(a), len(b))); c != 0 {
		return c
	}
	endA, endB := 0, 0
	for i := range a {
		endA, endB = endA+len(a[i].key), endB+len(b[i].key)
		if c := cmp.Compare(endA, endB); c != 0 {
			return c
		}
		endA, endB = endA+len(a[i].val), endB+len(b[i].val)
		if c := cmp.Compare(endA, endB); c != 0 {
			return c
		}
		if a[i].isNull != b[i].isNull {
			if a[i].isNull {
				return 1
			}
			return -1
		}
	}
	return 0
}

func hstoreArg(d Datum) ([]hstorePair, error) {
	pairs, err := parseHstore(d.StringValue(), 0)
	return hstoreUniquePairs(pairs), err
}

func hstoreArrayArg(d Datum) (array.Value, error) {
	v, err := array.Parse(d.StringValue(), ',')
	if err != nil {
		return v, arrayInputError(err, 0)
	}
	return v, nil
}

// hstoreKeys is hstoreArrayToPairs: the keys of an array without the NULLs.
func hstoreKeys(d Datum) ([]hstorePair, error) {
	v, err := hstoreArrayArg(d)
	var keys []hstorePair
	for _, e := range v.Elems {
		if !e.Null {
			keys = append(keys, hstorePair{key: e.Text, isNull: true})
		}
	}
	return hstoreUniquePairs(keys), err
}

func (p hstorePair) elem() array.Elem { return array.Elem{Text: p.val, Null: p.isNull} }

// textArrayDatum is the array of elems, in rows of two for a matrix.
func textArrayDatum(elems []array.Elem, matrix bool) Datum {
	v := array.Value{Elems: elems}
	switch {
	case len(elems) == 0:
	case matrix:
		v.Dims, v.Lower = []int{len(elems) / 2, 2}, []int{1, 1}
	default:
		v.Dims, v.Lower = []int{len(elems)}, []int{1}
	}
	return NewStringDatum(v.Text(','))
}

func subscriptCountError(message string) error { return &ExecError{Code: "2202E", Message: message} }

// hstoreOfElems makes the pairs of keys and values; vals nil means NULL for all.
func hstoreOfElems(keys, vals []array.Elem) (Datum, error) {
	pairs := make([]hstorePair, len(keys))
	for i, k := range keys {
		if k.Null {
			return NullDatum, &ExecError{Code: "22004", Message: "null value not allowed for hstore key"}
		}
		pairs[i] = hstorePair{key: k.Text, isNull: true}
		if vals != nil {
			pairs[i].val, pairs[i].isNull = vals[i].Text, vals[i].Null
		}
	}
	return hstoreDatum(hstoreUniquePairs(pairs)), nil
}

// hstoreFromArrays is hstore(text[], text[]).
func hstoreFromArrays(_ *Context, args []Datum) (Datum, error) {
	if args[0].IsNull() {
		return NullDatum, nil
	}
	keys, err := hstoreArrayArg(args[0])
	if err != nil {
		return NullDatum, err
	}
	if len(keys.Dims) > 1 {
		return NullDatum, subscriptCountError("wrong number of array subscripts")
	}
	if args[1].IsNull() {
		return hstoreOfElems(keys.Elems, nil)
	}
	vals, err := hstoreArrayArg(args[1])
	if err != nil {
		return NullDatum, err
	}
	if len(vals.Dims) > 1 {
		return NullDatum, subscriptCountError("wrong number of array subscripts")
	}
	if !slices.Equal(keys.Dims, vals.Dims) || !slices.Equal(keys.Lower, vals.Lower) {
		return NullDatum, subscriptCountError("arrays must have same bounds")
	}
	return hstoreOfElems(keys.Elems, vals.Elems)
}

// hstoreFromArray is hstore(text[]).
func hstoreFromArray(_ *Context, args []Datum) (Datum, error) {
	v, err := hstoreArrayArg(args[0])
	switch {
	case err != nil:
		return NullDatum, err
	case len(v.Dims) == 1 && v.Dims[0]%2 != 0:
		return NullDatum, subscriptCountError("array must have even number of elements")
	case len(v.Dims) == 2 && v.Dims[1] != 2:
		return NullDatum, subscriptCountError("array must have two columns")
	case len(v.Dims) > 2:
		return NullDatum, subscriptCountError("wrong number of array subscripts")
	}
	var keys, vals []array.Elem
	for i := 0; i < len(v.Elems); i += 2 {
		keys, vals = append(keys, v.Elems[i]), append(vals, v.Elems[i+1])
	}
	return hstoreOfElems(keys, vals)
}

// rowArgType is what get_fn_expr_argtype and the row itself tell about an argument.
type rowArgType struct {
	typ    catalog.Type
	fields []catalog.Column
	isRow  bool
}

// rowArg finds the type of the first argument of the call that is about to be made.
func (ctx *Context) rowArg() (t rowArgType, err error) {
	if len(ctx.callArgs) == 0 {
		return t, nil
	}
	arg := ctx.callArgs[0]
	t.typ = jsonExprType(arg)
	if row, ok := arg.(*optimizer.RowExpr); ok {
		t.isRow = true
		var declared []catalog.Column
		if row.RowTypeOID != 0 {
			if j, err := jsonTypeOf(ctx, t.typ); err != nil {
				return t, err
			} else if len(j.fields) == len(row.Elems) {
				declared = j.fields // these know their domains
			}
		}
		for i, e := range row.Elems {
			c := catalog.Column{Name: fmt.Sprintf("f%d", i+1), Type: jsonExprType(e)}
			if i < len(row.FieldNames) {
				c.Name = row.FieldNames[i]
			}
			if declared != nil {
				c.DeclaredTypeName = declared[i].DeclaredTypeName
			}
			t.fields = append(t.fields, c)
		}
		return t, nil
	}
	j, err := jsonTypeOf(ctx, t.typ)
	if err != nil {
		return t, err
	}
	t.fields, t.isRow = j.fields, j.cat == jsonComposite
	return t, nil
}

// hstoreFromRecord is hstore_from_record.
func hstoreFromRecord(ctx *Context, args []Datum) (Datum, error) {
	row, err := ctx.rowArg()
	if err != nil {
		return NullDatum, err
	}
	if !row.isRow {
		return NullDatum, &ExecError{Code: "42809", Message: "type " + formatTypeWithTypmod(ctx, functionCatalog(ctx).TypeOID(row.typ), -1) + " is not composite"}
	}
	vals, nulls := make([]string, len(row.fields)), make([]bool, len(row.fields))
	if args[0].IsNull() {
		for i := range nulls {
			nulls[i] = true
		}
	} else if vals, nulls, err = parseRecordText(args[0].StringValue()); err != nil {
		return NullDatum, err
	}
	pairs := make([]hstorePair, 0, len(row.fields))
	for i, f := range row.fields {
		if i >= len(vals) { // "()" of a record with one column
			vals, nulls = append(vals, ""), append(nulls, true)
		}
		pairs = append(pairs, hstorePair{key: f.Name, val: vals[i], isNull: nulls[i]})
	}
	return hstoreDatum(hstoreUniquePairs(pairs)), nil
}

// hstorePopulateRecord is hstore_populate_record.
func hstorePopulateRecord(ctx *Context, args []Datum) (Datum, error) {
	row, err := ctx.rowArg()
	if err != nil {
		return NullDatum, err
	}
	if !row.isRow {
		return NullDatum, &ExecError{Code: "42804", Message: "first argument must be a rowtype"}
	}
	if args[1].IsNull() {
		return args[0], nil
	}
	hs, err := hstoreArg(args[1])
	if err != nil || len(hs) == 0 && !args[0].IsNull() {
		return args[0], err
	}
	parts := make([]string, len(row.fields))
	if !args[0].IsNull() {
		vals, nulls, err := parseRecordText(args[0].StringValue())
		if err != nil {
			return NullDatum, err
		}
		for i := range min(len(parts), len(vals)) {
			if !nulls[i] {
				parts[i] = recordFieldQuote(vals[i])
			}
		}
	}
	for i, f := range row.fields {
		p, ok := hstoreFind(hs, f.Name)
		if !ok && !args[0].IsNull() {
			continue
		}
		if !ok || p.isNull {
			parts[i] = ""
			if err := checkNullOf(ctx, columnDeclaredType(ctx, f)); err != nil {
				return NullDatum, err
			}
			continue
		}
		d, err := typedFieldInput(ctx, columnDeclaredType(ctx, f), p.val, 0)
		if err == nil {
			d, err = applyColumnLength(ctx, f.Name, f.Type, d)
		}
		if err != nil {
			return NullDatum, err
		}
		if parts[i] = ""; !d.IsNull() {
			parts[i] = recordFieldQuote(fieldText(ctx, f.Type, d))
		}
	}
	out := NewStringDatum("(" + strings.Join(parts, ",") + ")")
	if c, err := domainOfType(ctx, row.typ.Name); err != nil {
		return NullDatum, err
	} else if c != nil {
		return out, c.check(ctx, out)
	}
	return out, nil
}

// hstoreJSON is hstore_to_json; loose writes what looks like a boolean or a number as one.
func hstoreJSON(pairs []hstorePair, loose bool) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			b.WriteString(", ")
		}
		appendJSONBEscaped(&b, p.key)
		b.WriteString(": ")
		switch {
		case p.isNull:
			b.WriteString("null")
		case loose && p.val == "t":
			b.WriteString("true")
		case loose && p.val == "f":
			b.WriteString("false")
		case loose && isJSONNumber(p.val):
			b.WriteString(p.val)
		default:
			appendJSONBEscaped(&b, p.val)
		}
	}
	b.WriteByte('}')
	return b.String()
}

// isJSONNumber is IsValidJsonNumber.
func isJSONNumber(s string) bool {
	digits := strings.TrimPrefix(s, "-")
	if digits == "" || digits[0] < '0' || digits[0] > '9' {
		return false
	}
	l := jsonLexer{in: s}
	return l.lexNumber(len(s)-len(digits)) == 0 && l.tokTerm == len(s)
}

func init() {
	reg := func(symbol string, f func(ctx *Context, args []Datum) (Datum, error)) {
		RegisterCFunction("hstore", symbol, CFunction{Scalar: f})
	}
	// of registers a function of an hstore and, if there is one, a second argument.
	of := func(symbol string, f func(hs []hstorePair, arg Datum) (Datum, error)) {
		reg(symbol, func(_ *Context, args []Datum) (Datum, error) {
			hs, err := hstoreArg(args[0])
			if err != nil {
				return NullDatum, err
			}
			arg := NullDatum
			if len(args) > 1 {
				arg = args[1]
			}
			return f(hs, arg)
		})
	}
	ofKey := func(symbol string, f func(hs []hstorePair, key string) Datum) {
		of(symbol, func(hs []hstorePair, arg Datum) (Datum, error) { return f(hs, arg.StringValue()), nil })
	}
	ofKeys := func(symbol string, f func(hs, keys []hstorePair) Datum) {
		of(symbol, func(hs []hstorePair, arg Datum) (Datum, error) {
			keys, err := hstoreKeys(arg)
			if err != nil {
				return NullDatum, err
			}
			return f(hs, keys), nil
		})
	}
	ofTwo := func(symbol string, f func(a, b []hstorePair) Datum) {
		of(symbol, func(a []hstorePair, arg Datum) (Datum, error) {
			b, err := hstoreArg(arg)
			if err != nil {
				return NullDatum, err
			}
			return f(a, b), nil
		})
	}
	of("hstore_version_diag", func([]hstorePair, Datum) (Datum, error) { return NewIntDatum(2), nil })
	ofKey("hstore_fetchval", func(hs []hstorePair, key string) Datum {
		if p, ok := hstoreFind(hs, key); ok {
			return p.value()
		}
		return NullDatum
	})
	ofKey("hstore_exists", func(hs []hstorePair, key string) Datum {
		_, ok := hstoreFind(hs, key)
		return NewBoolDatum(ok)
	})
	ofKey("hstore_defined", func(hs []hstorePair, key string) Datum {
		p, ok := hstoreFind(hs, key)
		return NewBoolDatum(ok && !p.isNull)
	})
	ofKey("hstore_delete", func(hs []hstorePair, key string) Datum {
		return hstoreFilter(hs, func(p hstorePair) bool { return p.key == key })
	})
	in := func(hs []hstorePair) func(hstorePair) bool {
		return func(p hstorePair) bool {
			_, ok := hstoreFind(hs, p.key)
			return ok
		}
	}
	notIn := func(hs []hstorePair) func(hstorePair) bool {
		has := in(hs)
		return func(p hstorePair) bool { return !has(p) }
	}
	ofKeys("hstore_exists_any", func(hs, keys []hstorePair) Datum { return NewBoolDatum(slices.ContainsFunc(keys, in(hs))) })
	ofKeys("hstore_exists_all", func(hs, keys []hstorePair) Datum { return NewBoolDatum(!slices.ContainsFunc(keys, notIn(hs))) })
	ofKeys("hstore_delete_array", func(hs, keys []hstorePair) Datum { return hstoreFilter(hs, in(keys)) })
	ofKeys("hstore_slice_to_hstore", func(hs, keys []hstorePair) Datum { return hstoreFilter(hs, notIn(keys)) })
	of("hstore_slice_to_array", func(hs []hstorePair, arg Datum) (Datum, error) {
		v, err := hstoreArrayArg(arg)
		for i, e := range v.Elems {
			p, ok := hstoreFind(hs, e.Text)
			if !ok || e.Null {
				p = hstorePair{isNull: true}
			}
			v.Elems[i] = p.elem()
		}
		return NewStringDatum(v.Text(',')), err
	})
	ofTwo("hstore_delete_hstore", func(a, b []hstorePair) Datum {
		return hstoreFilter(a, func(p hstorePair) bool {
			q, ok := hstoreFind(b, p.key)
			return ok && p.sameValue(q)
		})
	})
	ofTwo("hstore_concat", func(a, b []hstorePair) Datum { return hstoreDatum(hstoreUniquePairs(slices.Concat(b, a))) })
	ofTwo("hstore_contains", func(a, b []hstorePair) Datum { return NewBoolDatum(hstoreContains(a, b)) })
	ofTwo("hstore_contained", func(a, b []hstorePair) Datum { return NewBoolDatum(hstoreContains(b, a)) })
	ofTwo("hstore_cmp", func(a, b []hstorePair) Datum { return NewIntDatum(int64(hstoreCompare(a, b))) })
	for name, is := range map[string]func(c int) bool{
		"eq": func(c int) bool { return c == 0 }, "ne": func(c int) bool { return c != 0 },
		"lt": func(c int) bool { return c < 0 }, "le": func(c int) bool { return c <= 0 },
		"gt": func(c int) bool { return c > 0 }, "ge": func(c int) bool { return c >= 0 },
	} {
		ofTwo("hstore_"+name, func(a, b []hstorePair) Datum { return NewBoolDatum(is(hstoreCompare(a, b))) })
	}
	of("hstore_hash", func(hs []hstorePair, _ Datum) (Datum, error) {
		return NewIntDatum(int64(int32(hashBytesExtended(hstoreBinary(hs), 0)))), nil
	})
	of("hstore_hash_extended", func(hs []hstorePair, seed Datum) (Datum, error) {
		return NewIntDatum(int64(hashBytesExtended(hstoreBinary(hs), uint64(seed.Int)))), nil
	})
	reg("hstore_from_text", func(_ *Context, args []Datum) (Datum, error) {
		if args[0].IsNull() {
			return NullDatum, nil
		}
		p := hstorePair{key: args[0].StringValue(), isNull: args[1].IsNull()}
		if !p.isNull {
			p.val = args[1].StringValue()
		}
		return hstoreDatum([]hstorePair{p}), nil
	})
	reg("hstore_from_arrays", hstoreFromArrays)
	reg("hstore_from_array", hstoreFromArray)
	reg("hstore_from_record", hstoreFromRecord)
	reg("hstore_populate_record", hstorePopulateRecord)

	elems := func(hs []hstorePair, keys, vals bool) (out []array.Elem) {
		for _, p := range hs {
			if keys {
				out = append(out, array.Elem{Text: p.key})
			}
			if vals {
				out = append(out, p.elem())
			}
		}
		return out
	}
	of("hstore_akeys", func(hs []hstorePair, _ Datum) (Datum, error) { return textArrayDatum(elems(hs, true, false), false), nil })
	of("hstore_avals", func(hs []hstorePair, _ Datum) (Datum, error) { return textArrayDatum(elems(hs, false, true), false), nil })
	of("hstore_to_array", func(hs []hstorePair, _ Datum) (Datum, error) { return textArrayDatum(elems(hs, true, true), false), nil })
	of("hstore_to_matrix", func(hs []hstorePair, _ Datum) (Datum, error) { return textArrayDatum(elems(hs, true, true), true), nil })
	for symbol, row := range map[string]func(p hstorePair) Row{
		"hstore_skeys": func(p hstorePair) Row { return Row{NewStringDatum(p.key)} },
		"hstore_svals": func(p hstorePair) Row { return Row{p.value()} },
		"hstore_each":  func(p hstorePair) Row { return Row{NewStringDatum(p.key), p.value()} },
	} {
		RegisterCFunction("hstore", symbol, CFunction{SRF: func(_ *Context, args []Datum) (rows []Row, err error) {
			hs, err := hstoreArg(args[0])
			for _, p := range hs {
				rows = append(rows, row(p))
			}
			return rows, err
		}})
	}
	for _, loose := range []bool{false, true} {
		suffix := ""
		if loose {
			suffix = "_loose"
		}
		of("hstore_to_json"+suffix, func(hs []hstorePair, _ Datum) (Datum, error) { return NewStringDatum(hstoreJSON(hs, loose)), nil })
		of("hstore_to_jsonb"+suffix, func(hs []hstorePair, _ Datum) (Datum, error) {
			s, err := canonicalizeJSONB(nil, hstoreJSON(hs, loose))
			return NewStringDatum(s), err
		})
	}
	for _, name := range []string{"ghstore_in", "ghstore_out"} {
		verb := map[string]string{"ghstore_in": "accept", "ghstore_out": "display"}[name]
		reg(name, func(*Context, []Datum) (Datum, error) {
			return NullDatum, &ExecError{Code: "0A000", Message: "cannot " + verb + " a value of type ghstore"}
		})
	}
}

// evalHstoreFetch is hstore_subscript_fetch.
func evalHstoreFetch(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	base, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil || base.IsNull() {
		return NullDatum, err
	}
	key, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil || key.IsNull() {
		return NullDatum, err
	}
	hs, err := hstoreArg(base)
	if err != nil {
		return NullDatum, err
	}
	if p, ok := hstoreFind(hs, key.StringValue()); ok {
		return p.value(), nil
	}
	return NullDatum, nil
}

// evalHstoreAssign is hstore_subscript_assign. Its arguments are those of evalArrayAssign.
func evalHstoreAssign(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	base, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	key, err := evalExprSlot(x.Args[2], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	val, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	if key.IsNull() {
		return NullDatum, &ExecError{Code: "22004", Message: "hstore subscript in assignment must not be null"}
	}
	pair := []hstorePair{{key: key.StringValue(), isNull: val.IsNull()}}
	if !val.IsNull() {
		pair[0].val = val.StringValue()
	}
	if !base.IsNull() {
		hs, err := hstoreArg(base)
		if err != nil {
			return NullDatum, err
		}
		pair = hstoreUniquePairs(append(pair, hs...))
	}
	return hstoreDatum(pair), nil
}

// HstoreInput is hstore_in followed by hstore_out.
func HstoreInput(text string) (string, error) { return hstoreIn(text, 0) }
