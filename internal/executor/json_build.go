package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// jsonCategory is JsonTypeCategory (jsonfuncs.h).
type jsonCategory int

const (
	jsonOther jsonCategory = iota
	jsonBool
	jsonNumeric
	jsonDatetime
	jsonJSON
	jsonArray
	jsonComposite
	jsonCast
)

// jsonType is what json_categorize_type finds out about a type.
type jsonType struct {
	cat    jsonCategory
	typ    catalog.Type
	elem   *jsonType        // of an array
	fields []catalog.Column // of a composite type
	cast   *catalog.Routine // the user's cast to json
}

func jsonTypeOf(ctx *Context, typ catalog.Type) (jsonType, error) {
	t := jsonType{typ: typ}
	if typ.IsArray || strings.HasSuffix(typ.Name, "[]") {
		elem, err := jsonTypeOf(ctx, elemType(typ))
		t.cat, t.elem = jsonArray, &elem
		return t, err
	}
	switch typ.Name {
	case "bool", "boolean":
		t.cat = jsonBool
	case "int2", "int4", "int8", "int", "integer", "smallint", "bigint", "numeric", "decimal",
		"float4", "float8", "real", "float", "double", "double precision":
		t.cat = jsonNumeric
	case "date", "timestamp", "timestamptz", "timestamp without time zone", "timestamp with time zone":
		t.cat = jsonDatetime
	case "json", "jsonb":
		t.cat = jsonJSON
	case "record":
		if r := typ.Record; r != nil {
			t.cat = jsonComposite
			for i, name := range r.Names {
				t.fields = append(t.fields, catalog.Column{Name: name, Type: r.Types[i]})
			}
			return t, nil
		}
		return t, &ExecError{Code: "0A000", Message: "cannot make JSON of a record whose fields are not known here",
			Hint: "Use a named composite type, or make the JSON value where the row is made."}
	case "", "unknown", "text", "varchar", "bpchar", "char", "name":
	default:
		c, err := domainOfType(ctx, typ.Name)
		if err != nil {
			return t, err
		}
		if c != nil {
			return jsonTypeOf(ctx, c.base)
		}
		var ok bool
		if t.fields, ok = compositeCastTarget(ctx, columnTypeName(ctx, typ)); !ok && catalog.TypeNameToOID(typ.Name) == catalog.OIDText {
			t.fields, ok = catalog.CompositeColumns(ctx.Catalog, typ)
		}
		if ok {
			t.cat = jsonComposite
			break
		}
		if im, ok := underlyingInMemory(ctx.Catalog); ok {
			if cs := im.CastByTypes(typ.Name, "json"); cs != nil && cs.FuncOID != 0 {
				if t.cast = im.Routines().LookupByOID(cs.FuncOID); t.cast != nil {
					t.cat = jsonCast
				}
			}
		}
	}
	return t, nil
}

// scalar returns the text of a value that is a JSON string or, if bare is set, a
// JSON number or boolean.
func (t *jsonType) scalar(ctx *Context, d Datum) (text string, bare bool, err error) {
	switch t.cat {
	case jsonBool:
		if d.Kind != KindBool {
			if d, err = evalCast(d, "bool", 0, ctx); err != nil {
				return "", false, err
			}
		}
		if d.BoolValue() {
			return "true", true, nil
		}
		return "false", true, nil
	case jsonNumeric:
		text = OutputText(ctx, t.typ, d)
		digits := strings.TrimPrefix(text, "-")
		return text, digits != "" && digits[0] >= '0' && digits[0] <= '9', nil // not NaN or Infinity
	case jsonDatetime:
		if d, err = inputOfText(ctx, t.typ, d); err != nil {
			return "", false, err
		}
		st := outputStyleFor(ctx, needZone)
		return xsdDatetime(outputTextStyled(ctx, t.typ, d, &st)), false, nil
	case jsonOther:
		// A literal or an expression whose type the planner does not know.
		if t.typ.Name == "" || t.typ.Name == "unknown" {
			switch d.Kind {
			case KindInt, KindNumeric, KindBool:
				k := jsonType{cat: jsonNumeric}
				if d.Kind == KindBool {
					k.cat = jsonBool
				}
				return k.scalar(ctx, d)
			}
		}
	}
	return OutputText(ctx, t.typ, d), false, nil
}

// objectKey is scalar for the key of an object.
func (t *jsonType) objectKey(ctx *Context, d Datum) (string, error) {
	switch t.cat {
	case jsonArray, jsonComposite, jsonJSON, jsonCast:
		return "", &ExecError{Code: "22023", Message: "key value must be scalar, not array, composite, or json"}
	}
	key, _, err := t.scalar(ctx, d)
	return key, err
}

// xsdDatetime turns the ISO text of a date or timestamp into that of
// USE_XSD_DATES (JsonEncodeDateTime).
func xsdDatetime(s string) string {
	if len(s) < 11 {
		return s
	}
	i := strings.IndexByte(s, ' ')
	if i < 0 || strings.HasPrefix(s[i:], " BC") {
		return s
	}
	head, clock, era := s[:i], s[i+1:], ""
	if c, ok := strings.CutSuffix(clock, " BC"); ok {
		clock, era = c, " BC"
	}
	if z := strings.LastIndexAny(clock, "+-"); z >= 0 && len(clock)-z == 3 {
		clock += ":00"
	}
	return head + "T" + clock + era
}

// append is datum_to_json_internal. lines puts each element or field on a line of
// its own.
func (t *jsonType) append(ctx *Context, b *strings.Builder, d Datum, lines bool) error {
	if d.IsNull() {
		b.WriteString("null")
		return nil
	}
	sep := ","
	if lines {
		sep = ",\n "
	}
	switch t.cat {
	case jsonJSON:
		b.WriteString(OutputText(ctx, t.typ, d))
		return nil
	case jsonCast:
		out, err := executeStoredRoutine(t.cast, []Datum{d}, ctx, 0)
		if err != nil {
			return err
		}
		if out.IsNull() {
			return &ExecError{Code: "XX000", Message: fmt.Sprintf("function %d returned NULL", t.cast.OID)}
		}
		b.WriteString(OutputText(ctx, catalog.Type{Name: "json"}, out))
		return nil
	case jsonArray:
		arr, ok := parseMDArrayText(fieldText(ctx, t.typ, d), array.ElemDelim(t.elem.typ.Name))
		if !ok {
			return &ExecError{Code: "22P02", Message: fmt.Sprintf("malformed array literal: \"%s\"", d.StringValue())}
		}
		if len(arr.elems) == 0 {
			b.WriteString("[]")
			return nil
		}
		next := 0
		return t.appendDim(ctx, b, &arr, 0, &next, sep)
	case jsonComposite:
		vals, nulls, err := parseRecordText(d.StringValue())
		if err != nil || len(vals) != len(t.fields) {
			return &ExecError{Code: "22P02", Message: fmt.Sprintf("malformed record literal: \"%s\"", d.StringValue())}
		}
		b.WriteByte('{')
		for i, f := range t.fields {
			if i > 0 {
				b.WriteString(sep)
			}
			appendJSONBEscaped(b, f.Name)
			b.WriteByte(':')
			if nulls[i] {
				b.WriteString("null")
				continue
			}
			ft, err := jsonTypeOf(ctx, f.Type)
			if err != nil {
				return err
			}
			if err := ft.appendText(ctx, b, vals[i]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	}
	text, bare, err := t.scalar(ctx, d)
	if err != nil {
		return err
	}
	if bare {
		b.WriteString(text)
	} else {
		appendJSONBEscaped(b, text)
	}
	return nil
}

// appendText is append for the text of an element or field.
func (t *jsonType) appendText(ctx *Context, b *strings.Builder, text string) error {
	d, err := t.valueOfText(ctx, text)
	if err != nil {
		return err
	}
	return t.append(ctx, b, d, false)
}

func (t *jsonType) valueOfText(ctx *Context, text string) (Datum, error) {
	switch t.cat {
	case jsonOther, jsonDatetime:
		if hasInputValue(t.typ.Name) {
			return typedFieldInput(ctx, t.typ, text, 0)
		}
	}
	return NewStringDatum(text), nil
}

// appendDim is array_dim_to_json.
func (t *jsonType) appendDim(ctx *Context, b *strings.Builder, arr *mdArray, dim int, next *int, sep string) error {
	b.WriteByte('[')
	for i := range arr.dims[dim] {
		if i > 0 {
			b.WriteString(sep)
		}
		if dim+1 < len(arr.dims) {
			if err := t.appendDim(ctx, b, arr, dim+1, next, ","); err != nil {
				return err
			}
			continue
		}
		e := arr.elems[*next]
		*next++
		if !e.Quoted && strings.EqualFold(e.Text, "NULL") {
			b.WriteString("null")
		} else if err := t.elem.appendText(ctx, b, e.Text); err != nil {
			return err
		}
	}
	b.WriteByte(']')
	return nil
}

func jsonExprType(e optimizer.Expr) catalog.Type {
	if t, ok := optimizer.ExprResultType(e); ok {
		return t
	}
	return optimizer.ExprType(e)
}

// jsonRowCall returns e as the call that the planner makes of a row.
func jsonRowCall(e optimizer.Expr) *optimizer.FuncCall {
	if c, ok := e.(*optimizer.FuncCall); ok && c.Name == optimizer.JSONRowFuncName {
		return c
	}
	return nil
}

// evalJSONRow is composite_to_json for optimizer.JSONRowFuncName. When the row
// is NULL is decided as in evalRowExpr.
func evalJSONRow(x *optimizer.FuncCall, slot SlotView, ctx *Context, lines bool) (Datum, error) {
	notNull := x.Args[0].(*optimizer.IntegerConst).Value
	fields := x.Args[1:]
	vals := make([]Datum, len(fields)/2)
	missing := notNull >= 0 && len(vals) > 0
	for i := range vals {
		d, err := evalExprSlot(fields[2*i+1], slot, ctx)
		if err != nil {
			return Datum{}, err
		}
		vals[i] = d
		if int64(i+1) == notNull && d.IsNull() {
			return NullDatum, nil
		}
		missing = missing && d.IsNullExtended()
	}
	if missing {
		return NullDatum, nil
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, d := range vals {
		if i > 0 {
			b.WriteByte(',')
			if lines {
				b.WriteString("\n ")
			}
		}
		appendJSONBEscaped(&b, fields[2*i].(*optimizer.StringConst).Value)
		b.WriteByte(':')
		if d.IsNull() {
			b.WriteString("null")
			continue
		}
		t, err := jsonTypeOf(ctx, jsonExprType(fields[2*i+1]))
		if err == nil {
			err = t.append(ctx, &b, d, false)
		}
		if err != nil {
			return Datum{}, err
		}
	}
	b.WriteByte('}')
	return NewStringDatum(b.String()), nil
}

// evalToJSON is to_json, to_jsonb, row_to_json and array_to_json.
func evalToJSON(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	optional := name == "row_to_json" || name == "array_to_json"
	noFunction := func() (Datum, error) {
		types := make([]string, len(x.Args))
		for i, a := range x.Args {
			types[i] = pgFormatTypeName(jsonExprType(a).Name)
		}
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(), Message: fmt.Sprintf("function %s(%s) does not exist", name, strings.Join(types, ", ")),
			Hint: "No function matches the given name and argument types. You might need to add explicit type casts."}
	}
	if len(x.Args) != 1 && !(optional && len(x.Args) == 2) {
		return noFunction()
	}
	lines := false
	if len(x.Args) == 2 {
		p, err := evalExprSlot(x.Args[1], slot, ctx)
		if err == nil && !p.IsNull() && p.Kind != KindBool {
			p, err = evalCast(p, "bool", x.Pos(), ctx)
		}
		if err != nil {
			return Datum{}, err
		}
		if p.IsNull() {
			return NullDatum, nil
		}
		lines = p.BoolValue()
	}
	row := jsonRowCall(x.Args[0])
	if row != nil && name == "row_to_json" {
		return evalJSONRow(row, slot, ctx, lines)
	}
	t, err := jsonTypeOf(ctx, jsonExprType(x.Args[0]))
	if err != nil {
		// The four are strict: a NULL argument (NULL::record) is NULL
		// before its fields are needed. M0150-0059.
		d, derr := evalExprSlot(x.Args[0], slot, ctx)
		if derr != nil {
			return Datum{}, derr
		}
		if d.IsNull() {
			return NullDatum, nil
		}
		return Datum{}, err
	}
	if name == "row_to_json" && t.cat != jsonComposite || name == "array_to_json" && t.cat != jsonArray {
		return noFunction()
	}
	d, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil || d.IsNull() {
		return NullDatum, err
	}
	var b strings.Builder
	if err := t.append(ctx, &b, d, lines); err != nil {
		return Datum{}, err
	}
	if name == "to_jsonb" {
		s, err := canonicalizeJSONB(ctx, b.String())
		if err != nil {
			return Datum{}, err
		}
		return NewStringDatum(s), nil
	}
	return NewStringDatum(b.String()), nil
}

// evalJSONBuild is json_build_array, json_build_object and those of jsonb.
func evalJSONBuild(name string, x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	var types []jsonType
	var vals []Datum
	if x.Variadic {
		t, err := jsonTypeOf(ctx, jsonExprType(x.Args[0]))
		if err != nil {
			return Datum{}, err
		}
		if t.cat != jsonArray {
			return Datum{}, &ExecError{Code: "42804", Pos: x.Args[0].Pos(), Message: "VARIADIC argument must be an array"}
		}
		d, err := evalExprSlot(x.Args[0], slot, ctx)
		if err != nil || d.IsNull() {
			return NullDatum, err
		}
		arr, ok := parseMDArrayText(fieldText(ctx, t.typ, d), array.ElemDelim(t.elem.typ.Name))
		if !ok {
			return Datum{}, &ExecError{Code: "22P02", Message: fmt.Sprintf("malformed array literal: \"%s\"", d.StringValue())}
		}
		for _, e := range arr.elems {
			v := NullDatum
			if e.Quoted || !strings.EqualFold(e.Text, "null") {
				if v, err = t.elem.valueOfText(ctx, e.Text); err != nil {
					return Datum{}, err
				}
			}
			types, vals = append(types, *t.elem), append(vals, v)
		}
	} else {
		for _, a := range x.Args {
			v, err := evalExprSlot(a, slot, ctx)
			if err != nil {
				return Datum{}, err
			}
			var t jsonType
			if row := jsonRowCall(a); row != nil {
				t.cat = jsonJSON
				t.typ = catalog.Type{Name: "json"}
			} else if t, err = jsonTypeOf(ctx, jsonExprType(a)); err != nil && !v.IsNull() {
				return Datum{}, err
			}
			types, vals = append(types, t), append(vals, v)
		}
	}
	jsonb, object := strings.HasPrefix(name, "jsonb"), strings.HasSuffix(name, "object")
	if object && len(vals)%2 != 0 {
		return Datum{}, &ExecError{Code: "22023", Message: "argument list must have even number of elements",
			Hint: fmt.Sprintf("The arguments of %s() must consist of alternating keys and values.", name)}
	}
	open, end := byte('['), byte(']')
	if object {
		open, end = '{', '}'
	}
	var b strings.Builder
	b.WriteByte(open)
	for i := range vals {
		if object && i%2 == 0 {
			if i > 0 {
				b.WriteString(", ")
			}
			if vals[i].IsNull() {
				if jsonb {
					return Datum{}, &ExecError{Code: "22023", Message: fmt.Sprintf("argument %d: key must not be null", i+1)}
				}
				return Datum{}, &ExecError{Code: "22004", Message: "null value not allowed for object key"}
			}
			key, err := types[i].objectKey(ctx, vals[i])
			if err != nil {
				return Datum{}, err
			}
			appendJSONBEscaped(&b, key)
			b.WriteString(" : ")
			continue
		}
		if !object && i > 0 {
			b.WriteString(", ")
		}
		if err := types[i].append(ctx, &b, vals[i], false); err != nil {
			return Datum{}, err
		}
	}
	b.WriteByte(end)
	if !jsonb {
		return NewStringDatum(b.String()), nil
	}
	s, err := canonicalizeJSONB(ctx, b.String())
	if err != nil {
		return Datum{}, err
	}
	return NewStringDatum(s), nil
}

// jsonAggState is JsonAggState and JsonbAggState: the text so far or, if the
// input has to be sorted or is an object of type jsonb, its parts.
type jsonAggState struct {
	ready      bool
	key, value jsonType
	structured bool // the values are arrays or rows
	text       strings.Builder
	n          int
	parts      []jsonAggPart
	keys       [][]Datum // to sort parts by
	seen       map[string]bool
}

type jsonAggPart struct {
	key, value string
	brk        bool // a line break before it, unless it is the first
}

// add is the transition function. added is false for a value that is left out.
func (s *jsonAggState) add(ctx *Context, call *optimizer.AggregateCall, first, second Datum) (added bool, err error) {
	agg, _ := optimizer.JSONAggregate(strings.ToLower(call.Name))
	valueExpr, value := call.Arg, first
	if agg.Object {
		valueExpr, value = call.Arg2, second
	}
	if !s.ready {
		if s.value, err = jsonTypeOf(ctx, jsonExprType(valueExpr)); err != nil && !value.IsNull() {
			return false, err
		}
		s.ready = err == nil
		s.structured = s.value.cat == jsonArray || s.value.cat == jsonComposite || jsonRowCall(valueExpr) != nil
		if agg.Object {
			if s.key, err = jsonTypeOf(ctx, jsonExprType(call.Arg)); err != nil {
				return false, err
			}
			if jsonRowCall(call.Arg) != nil {
				s.key.cat = jsonComposite
			}
		}
		if agg.Unique {
			s.seen = map[string]bool{}
		}
	}
	var p jsonAggPart
	skip := agg.Strict && value.IsNull()
	if agg.Object {
		if first.IsNull() {
			if agg.JSONB {
				return false, &ExecError{Code: "22023", Message: "field name must not be null"}
			}
			return false, &ExecError{Code: "22004", Message: "null value not allowed for object key"}
		}
		if skip && !agg.Unique {
			return false, nil
		}
		key, err := s.key.objectKey(ctx, first)
		if err != nil {
			return false, err
		}
		p.key = strings.Clone(key)
		if agg.Unique {
			if s.seen[p.key] {
				msg := "duplicate JSON object key value"
				if !agg.JSONB {
					var b strings.Builder
					appendJSONBEscaped(&b, p.key)
					msg += ": " + b.String()
				}
				return false, &ExecError{Code: "22030", Message: msg}
			}
			s.seen[p.key] = true
		}
	}
	if skip {
		return false, nil
	}
	var b strings.Builder
	if err := s.value.append(ctx, &b, value, false); err != nil {
		return false, err
	}
	p.value = b.String()
	if agg.JSONB {
		if p.value, err = canonicalizeJSONB(ctx, p.value); err != nil {
			return false, err
		}
	}
	p.brk = !agg.JSONB && !agg.Object && s.structured && !value.IsNull()
	if sortsAggInput(call) || agg.JSONB && agg.Object {
		s.parts = append(s.parts, p)
	} else {
		s.write(&s.text, p, s.n == 0, agg.JSONB, agg.Object)
		s.n++
	}
	return true, nil
}

func (s *jsonAggState) write(b *strings.Builder, p jsonAggPart, first, jsonb, object bool) {
	if !first {
		b.WriteString(", ")
		if p.brk {
			b.WriteString("\n ")
		}
	}
	if object {
		appendJSONBEscaped(b, p.key)
		if jsonb {
			b.WriteString(": ")
		} else {
			b.WriteString(" : ")
		}
	}
	b.WriteString(p.value)
}

// finish is the final function. The state stays usable, for a window whose frame
// grows.
func (s *jsonAggState) finish(jsonb, object bool, call *optimizer.AggregateCall, compare sortCompare) Datum {
	parts := s.parts
	if sortsAggInput(call) {
		parts = make([]jsonAggPart, len(s.parts))
		for i, from := range aggOrderBySortedIdx(s.keys, aggInputSort(call), compare) {
			parts[i] = s.parts[from]
		}
	}
	if jsonb && object { // uniqueifyJsonbObject: the last value of a key
		last := map[string]int{}
		for i, p := range parts {
			last[p.key] = i
		}
		kept := make([]jsonAggPart, 0, len(last))
		for i, p := range parts {
			if last[p.key] == i {
				kept = append(kept, p)
			}
		}
		slices.SortFunc(kept, func(a, b jsonAggPart) int { return lengthCompareJSONBKey(a.key, b.key) })
		parts = kept
	}
	open, end := "[", "]"
	if object && jsonb {
		open, end = "{", "}"
	} else if object {
		open, end = "{ ", " }"
	}
	var b strings.Builder
	b.WriteString(open)
	b.WriteString(s.text.String())
	for i, p := range parts {
		s.write(&b, p, i == 0, jsonb, object)
	}
	b.WriteString(end)
	return NewStringDatum(b.String())
}
