package executor

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"

	"github.com/goopg/goopg/internal/optimizer"
)

var functionProcs = map[uint32]builtinProc{
	3202: {fn: func(args []Datum) (Datum, error) { return textsAsJSON(args, false) }}, // json_object
	3203: {fn: func(args []Datum) (Datum, error) { return textsAsJSON(args, false) }},
	3263: {fn: func(args []Datum) (Datum, error) { return textsAsJSON(args, true) }}, // jsonb_object
	3264: {fn: func(args []Datum) (Datum, error) { return textsAsJSON(args, true) }},
	5054: {fn: jsonbSetLax, lax: true},
	3306: {fn: func(args []Datum) (Datum, error) { // jsonb_pretty
		v, err := parseJSONBText(args[0].StringValue())
		if err != nil {
			return NullDatum, err
		}
		var b strings.Builder
		err = appendJSONBPretty(&b, v, 0)
		return NewStringDatum(b.String()), err
	}},
	6412: {typed: func(_ *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) { // casefold
		fold, err := foldOf(x.Collation)
		if err != nil {
			return NullDatum, err
		}
		return NewStringDatum(fold(args[0].StringValue())), nil
	}},
}

func registerFunctionProcs() {
	// The functions behind min and max, for the aggregates of users.
	for _, oid := range []uint32{5097, 209, 223, 458, 6393, 515, 768, 770, 898, 1063, 1138, 1196, 1198, 1236, 2795, 1377, 1379, 3562, 1767, 1965, 2036, 4187} {
		functionProcs[oid] = builtinProc{typed: greaterOf(1)}
	}
	for _, oid := range []uint32{5098, 211, 224, 459, 6394, 516, 769, 771, 899, 1064, 1139, 1195, 1197, 1237, 2796, 1378, 1380, 3563, 1766, 1966, 2035, 4188} {
		functionProcs[oid] = builtinProc{typed: greaterOf(-1)}
	}
	// The send functions of the types that have a value in SQL.
	for _, oid := range []uint32{5083, 2401, 2403, 2405, 2407, 2409, 2411, 2413, 2415, 2419, 2421, 2423, 2425, 2427, 2429, 2431, 2433, 2435, 2437, 2439, 2441, 2443,
		2445, 2447, 2449, 2451, 2453, 4197, 2455, 4095, 4088, 2457, 2459, 2461, 2469, 2471, 2473, 2475, 2477, 2479, 2481, 2483, 2485, 2487, 2489, 2491, 2493, 2495, 2497, 2499,
		3447, 324, 2962, 3239, 3533, 3638, 3640, 3739, 3774, 3803, 2942, 5058, 3837, 4234} {
		functionProcs[oid] = builtinProc{typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
			b, err := sendValue(ctx, optimizer.ExprType(x.Args[0]), args[0])
			return NewBytesDatum(b), err
		}}
	}
}

// greaterOf gives the greater argument, or with sign -1 the less one. Of two equal ones
// it is the second, but the first of char(n) and tid.
func greaterOf(sign int) func(*Context, *optimizer.FuncCall, []Datum) (Datum, error) {
	return func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
		a, b := args[0], args[1]
		name := strings.TrimPrefix(x.Name, "pg_catalog.")
		pad := strings.HasPrefix(name, "bpchar")
		if pad {
			a, b = trimStringDatum(a), trimStringDatum(b)
		}
		c, err := compareValues(ctx, a, b, x.Pos(), x.Args[0])
		if c*sign > 0 || c == 0 && (pad || strings.HasPrefix(name, "tid")) {
			return args[0], err
		}
		return args[1], err
	}
}

// textsAsJSON makes an object of an array of keys and values, or of an array of keys and
// one of values.
func textsAsJSON(args []Datum, jsonb bool) (Datum, error) {
	refuse := func(code, msg string) (Datum, error) { return NullDatum, &ExecError{Code: code, Message: msg} }
	first, err := arrayValueOf(args[0].StringValue(), ',')
	if err != nil {
		return NullDatum, err
	}
	keys, values := first.Elems, first.Elems[:0:0]
	if len(args) == 1 {
		switch dims := first.Dims; {
		case len(dims) == 1 && dims[0]%2 != 0:
			return refuse("2202E", "array must have even number of elements")
		case len(dims) == 2 && dims[1] != 2:
			return refuse("2202E", "array must have two columns")
		case len(dims) > 2:
			return refuse("2202E", "wrong number of array subscripts")
		}
		keys = keys[:0:0]
		for pair := range slices.Chunk(first.Elems, 2) {
			keys, values = append(keys, pair[0]), append(values, pair[1])
		}
	} else {
		second, err := arrayValueOf(args[1].StringValue(), ',')
		if err != nil {
			return NullDatum, err
		}
		if len(first.Dims) > 1 || len(first.Dims) != len(second.Dims) {
			return refuse("2202E", "wrong number of array subscripts")
		}
		if values = second.Elems; len(keys) != len(values) {
			return refuse("2202E", "mismatched array dimensions")
		}
	}
	var b strings.Builder
	v := jsonbValue{kind: jsonbObject}
	for i, k := range keys {
		if k.Null {
			return refuse("22004", "null value not allowed for object key")
		}
		val := jsonbValue{kind: jsonbString, str: values[i].Text}
		if values[i].Null {
			val = jsonbValue{kind: jsonbNull}
		}
		if v.obj = append(v.obj, jsonbMember{k.Text, val}); jsonb {
			continue
		}
		if i > 0 {
			b.WriteString(", ")
		}
		appendJSONBEscaped(&b, k.Text)
		b.WriteString(" : ")
		if err := appendJSONBCanonical(&b, val); err != nil {
			return NullDatum, err
		}
	}
	if jsonb {
		return jsonbResult(v)
	}
	return NewStringDatum("{" + b.String() + "}"), nil
}

func jsonbSetLax(args []Datum) (Datum, error) {
	const treatments = `null_value_treatment must be "delete_key", "return_target", "use_json_null", or "raise_exception"`
	switch {
	case args[0].IsNull() || args[1].IsNull() || args[3].IsNull():
		return NullDatum, nil
	case args[4].IsNull():
		return NullDatum, &ExecError{Code: "22023", Message: treatments}
	case !args[2].IsNull():
		return jsonbSet(args[:4])
	}
	switch args[4].StringValue() {
	case "raise_exception":
		return NullDatum, &ExecError{Code: "22004", Message: "JSON value must not be null",
			Detail: `Exception was raised because null_value_treatment is "raise_exception".`,
			Hint:   "To avoid, either change the null_value_treatment argument or ensure that an SQL NULL is not passed."}
	case "use_json_null":
		return jsonbSet([]Datum{args[0], args[1], NewStringDatum("null"), args[3]})
	case "delete_key":
		return jsonbDeletePath(args[:2])
	case "return_target":
		return args[0], nil
	}
	return NullDatum, &ExecError{Code: "22023", Message: treatments}
}

// appendJSONBPretty is JsonbToCStringIndent.
func appendJSONBPretty(b *strings.Builder, v jsonbValue, level int) error {
	line := func(level int) { b.WriteString("\n" + strings.Repeat("    ", level)) }
	switch v.kind {
	case jsonbArray:
		b.WriteByte('[')
		for i, e := range v.arr {
			if i > 0 {
				b.WriteByte(',')
			}
			line(level + 1)
			if err := appendJSONBPretty(b, e, level+1); err != nil {
				return err
			}
		}
		line(level)
		b.WriteByte(']')
		return nil
	case jsonbObject:
		b.WriteByte('{')
		for i, m := range canonicalJSONBObjectPairs(v.obj) {
			if i > 0 {
				b.WriteByte(',')
			}
			line(level + 1)
			appendJSONBEscaped(b, m.key)
			b.WriteString(": ")
			if err := appendJSONBPretty(b, m.val, level+1); err != nil {
				return err
			}
		}
		line(level)
		b.WriteByte('}')
		return nil
	}
	return appendJSONBCanonical(b, v)
}

// foldOf is the mapping of str_casefold.
func foldOf(collation string) (func(string) string, error) {
	full := cases.Fold()
	switch collation {
	case "pg_unicode_fast", "unicode":
		return full.String, nil
	case "pg_c_utf8": // the foldings to one character
		return func(s string) string {
			return strings.Map(func(r rune) rune {
				to := full.String(string(r))
				if c, n := utf8.DecodeRuneInString(to); n == len(to) || r == 'İ' {
					if r == 'İ' {
						return r
					}
					return c
				}
				return unicode.ToLower(r)
			}, s)
		}, nil
	}
	return lowerOf(collation, "lower() function")
}
