package executor

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// `||` by static operand type (M0146-0074).
//
// Arrays, jsonb and text all travel through the executor as string Datums,
// so evalConcat used to decide from the values alone: any operand that
// looked like `{…}` was treated as an array. `'a' || '{9}'::text` therefore
// returned `{a,9}`, and two jsonb objects were merged as array elements.
// PG resolves `||` from the operand types at parse time:
//   - text-like operands use textcat, anytextcat or textanycat (varlena.c),
//     a plain byte concatenation;
//   - array operands use array_cat, array_append or array_prepend;
//   - jsonb operands use jsonb_concat (jsonfuncs.c).
// concatModeOf makes the same choice from the expressions' static types. An
// operand whose type cannot be resolved, or is an array or polymorphic type,
// keeps the shape-based path. goopg's array handling is that path, and a
// mis-typed array expression must not lose it.

type concatMode uint8

const (
	// concatGuess: static types unknown or array-typed; decide by shape.
	concatGuess concatMode = iota
	// concatText: textcat / anytextcat / textanycat / byteacat.
	concatText
	// concatJSONB: jsonb_concat.
	concatJSONB
	// concatArrayCat / concatArrayAppend / concatArrayPrepend: array_cat,
	// array_append, array_prepend (array_userfuncs.c). None is strict: a
	// NULL array operand acts as an empty array and a NULL element is
	// appended as a NULL element (M0146-0125).
	concatArrayCat
	concatArrayAppend
	concatArrayPrepend
	// concatTSVector: tsvector_concat.
	concatTSVector
)

func (m concatMode) isArray() bool {
	return m == concatArrayCat || m == concatArrayAppend || m == concatArrayPrepend
}

// concatModeOf is the `||` operator PG resolves for operands l and r. An
// untyped string literal next to jsonb resolves to jsonb, as an unknown
// literal adopts the other operand's type; jsonb next to a typed character
// string is text concatenation.
func concatModeOf(x *optimizer.BinaryOp) concatMode {
	switch x.Concat {
	case optimizer.ConcatText, optimizer.ConcatTextAny, optimizer.ConcatAnyText, optimizer.ConcatBytea:
		return concatText
	case optimizer.ConcatJSONB:
		return concatJSONB
	case optimizer.ConcatTSVector:
		return concatTSVector
	case optimizer.ConcatArrays:
		return concatArrayCat
	case optimizer.ConcatAppend:
		return concatArrayAppend
	case optimizer.ConcatPrepend:
		return concatArrayPrepend
	}
	l, r := x.Left, x.Right
	lt, lok := optimizer.ExprResultType(l)
	rt, rok := optimizer.ExprResultType(r)
	if _, row := rowCtorElems(l); row && !lok {
		lt, lok = catalog.Type{Name: "record"}, true
	}
	if _, row := rowCtorElems(r); row && !rok {
		rt, rok = catalog.Type{Name: "record"}, true
	}
	// Array operands (M0146-0125). An untyped NULL or string literal beside
	// an array adopts the array type, so it is array_cat (a literal that is
	// not an array is then malformed array input); a typed non-array operand
	// is the element of array_append / array_prepend. A polymorphic or
	// unresolved operand keeps the shape-based path.
	la, ra := lok && isConcreteArrayType(lt), rok && isConcreteArrayType(rt)
	switch {
	case la && (ra || isBareNullExpr(r) || isBareStringLit(r)):
		return concatArrayCat
	case ra && (isBareNullExpr(l) || isBareStringLit(l)):
		return concatArrayCat
	case la && rok && !isArrayOrPolymorphicType(rt):
		return concatArrayAppend
	case ra && lok && !isArrayOrPolymorphicType(lt):
		return concatArrayPrepend
	}
	lj, rj := lok && isJSONBType(lt), rok && isJSONBType(rt)
	if (lj && (rj || isBareStringLit(r))) || (rj && isBareStringLit(l)) {
		return concatJSONB
	}
	lv, rv := lok && lt.Name == "tsvector", rok && rt.Name == "tsvector"
	if lv && (rv || isBareStringLit(r)) || rv && isBareStringLit(l) {
		return concatTSVector
	}
	if !lok || !rok || isArrayOrPolymorphicType(lt) || isArrayOrPolymorphicType(rt) {
		return concatGuess
	}
	// jsonb beside a character string is textanycat / anytextcat.
	if (lj && !isCharacterStringType(rt)) || (rj && !isCharacterStringType(lt)) {
		return concatGuess
	}
	return concatText
}

// concatNeedsTypes reports a `||` with an operand whose text depends on its type,
// which evalConcat does not know.
func concatNeedsTypes(ctx *Context, x *optimizer.BinaryOp) bool {
	needs := func(e optimizer.Expr) bool {
		t, ok := optimizer.ExprResultType(e)
		if !ok || t.IsArray {
			return false
		}
		return castNeedsType(ctx, t)
	}
	switch concatModeOf(x) {
	case concatText, concatGuess:
		return needs(x.Left) || needs(x.Right)
	case concatArrayAppend:
		return needs(x.Right)
	case concatArrayPrepend:
		return needs(x.Left)
	}
	return false
}

// concatOp is what the types of the operands of a `||` decide.
type concatOp struct {
	mode                    concatMode
	left, right             catalog.Type
	leftKnown, rightKnown   bool
	leftAsText, rightAsText bool // in a concatText, the other one is a character string
}

func newConcatOp(x *optimizer.BinaryOp) *concatOp {
	op := &concatOp{mode: concatModeOf(x)}
	op.left, op.leftKnown = optimizer.ExprResultType(x.Left)
	op.right, op.rightKnown = optimizer.ExprResultType(x.Right)
	if op.leftKnown && op.rightKnown {
		ls, rs := isCharacterStringType(op.left), isCharacterStringType(op.right)
		op.leftAsText, op.rightAsText = rs && !ls, ls && !rs
	}
	switch x.Concat { // the domain over a text, too, is only known there
	case optimizer.ConcatAnyText:
		op.leftAsText, op.rightAsText = true, false
	case optimizer.ConcatTextAny:
		op.leftAsText, op.rightAsText = false, true
	}
	return op
}

// concatOpOf is newConcatOp, found once and not for each row.
func (ctx *Context) concatOpOf(x *optimizer.BinaryOp) *concatOp {
	if ctx == nil {
		return newConcatOp(x)
	}
	op := ctx.concatOps[x]
	if op == nil {
		op = newConcatOp(x)
		if len(ctx.concatOps) >= 256 {
			return op // expressions made anew at each evaluation
		}
		if ctx.concatOps == nil {
			ctx.concatOps = make(map[*optimizer.BinaryOp]*concatOp)
		}
		ctx.concatOps[x] = op
	}
	return op
}

// operands replaces such operands: anytextcat and textanycat are
// `$1::text || $2`, and an array holds the text of its elements.
func (op *concatOp) operands(ctx *Context, x *optimizer.BinaryOp, left, right Datum) (Datum, Datum) {
	switch op.mode {
	case concatText:
		if op.leftAsText && !left.IsNull() && left.Kind != KindBytes {
			left = NewStringDatum(castText(ctx, op.left, left))
		}
		if op.rightAsText && !right.IsNull() && right.Kind != KindBytes {
			right = NewStringDatum(castText(ctx, op.right, right))
		}
	case concatArrayAppend:
		right = concatElement(ctx, x.Left, x.Right, right)
	case concatArrayPrepend:
		left = concatElement(ctx, x.Right, x.Left, left)
	case concatGuess:
		text := func(t catalog.Type, ok bool, d Datum) Datum {
			if !ok || t.IsArray || d.IsNull() || d.Kind == KindBytes {
				return d
			}
			if s, ok := typedCastText(ctx, t, d); ok {
				return NewStringDatum(s)
			}
			return d
		}
		if left.Kind == KindString || right.Kind == KindString {
			return text(op.left, op.leftKnown, left), text(op.right, op.rightKnown, right)
		}
	}
	return left, right
}

// concatOfUserType tells whether an operand could be of a domain or a row type,
// which cannot be looked up without a Context.
func concatOfUserType(x *optimizer.BinaryOp) bool {
	for _, e := range []optimizer.Expr{x.Left, x.Right} {
		if t, ok := optimizer.ExprResultType(e); ok && !t.IsArray && outputFuncFor(nil, t).kind == outputByDatum {
			return true
		}
	}
	return false
}

// concatOperandNodes is concatOp.operands for compiled operands of a concatText.
func (s *exprTreeSlab) concatOperandNodes(ctx *Context, x *optimizer.BinaryOp, left, right int32) (int32, int32) {
	if concatModeOf(x) != concatText {
		return left, right
	}
	lt, _ := optimizer.ExprResultType(x.Left)
	rt, _ := optimizer.ExprResultType(x.Right)
	asText := func(child int32, t catalog.Type) int32 {
		if child == noExpr || !castNeedsType(ctx, t) {
			return child
		}
		child = s.textOutputNode(child, newTextOutput(ctx, t))
		(*s)[child].payload[0] = 1 // evalConcat has its own rule for bytea
		return child
	}
	switch ls, rs := isCharacterStringType(lt), isCharacterStringType(rt); {
	case rs && !ls:
		left = asText(left, lt)
	case ls && !rs:
		right = asText(right, rt)
	}
	return left, right
}

// concatElement is a value as evalArrayConcat adds it to an array.
func concatElement(ctx *Context, arr, e optimizer.Expr, d Datum) Datum {
	if d.IsNull() {
		return d
	}
	t := optimizer.ExprType(e)
	if a := elemType(optimizer.ExprType(arr)); isFloatSourceType(a.Name) {
		t = a // the element can be a literal of another number type
	}
	return NewStringDatum(fieldText(ctx, t, d))
}

func isJSONBType(t catalog.Type) bool {
	return !t.IsArray && strings.EqualFold(t.Name, "jsonb")
}

// isArrayOrPolymorphicType reports an array type in any spelling a resolved
// type can carry (IsArray, `text[]` from a cast, `_text`), or a polymorphic
// pseudo-type whose concrete type is decided per call.
func isArrayOrPolymorphicType(t catalog.Type) bool {
	name := t.Name
	if t.IsArray || strings.HasSuffix(name, "]") || strings.HasPrefix(name, "_") {
		return true
	}
	return strings.HasPrefix(name, "any")
}

// jsonbConcat is jsonb_concat (jsonfuncs.c, IteratorConcat):
//   - two objects merge, and the right operand's value wins for a shared key;
//   - otherwise the result is an array of the left operand's elements
//     followed by the right operand's. A non-array operand (an object or a
//     scalar) counts as one element.
//
// Both operands go through jsonb input, so a malformed literal is reported
// as for any jsonb cast.
func jsonbConcat(l, r string) (Datum, error) {
	lv, err := parseJSONBText(l)
	if err != nil {
		return Datum{}, err
	}
	rv, err := parseJSONBText(r)
	if err != nil {
		return Datum{}, err
	}
	var out jsonbValue
	if lv.kind == jsonbObject && rv.kind == jsonbObject {
		out = jsonbValue{kind: jsonbObject, obj: append(append([]jsonbMember(nil), lv.obj...), rv.obj...)}
	} else {
		elems := func(v jsonbValue) []jsonbValue {
			if v.kind == jsonbArray {
				return v.arr
			}
			return []jsonbValue{v}
		}
		out = jsonbValue{kind: jsonbArray, arr: append(append([]jsonbValue(nil), elems(lv)...), elems(rv)...)}
	}
	var b strings.Builder
	if err := appendJSONBCanonical(&b, out); err != nil {
		return Datum{}, invalidJSONBError()
	}
	return NewStringDatum(b.String()), nil
}

// parseJSONBText parses s as exactly one jsonb value.
func parseJSONBText(s string) (jsonbValue, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	v, err := parseJSONBValue(nil, dec, 0)
	if err != nil {
		if ee, ok := err.(*ExecError); ok {
			return jsonbValue{}, ee
		}
		return jsonbValue{}, invalidJSONBError()
	}
	if _, err := dec.Token(); err != io.EOF {
		return jsonbValue{}, invalidJSONBError()
	}
	return v, nil
}

// isConcreteArrayType is an array type that is not a polymorphic
// pseudo-type (anyarray, anycompatiblearray).
func isConcreteArrayType(t catalog.Type) bool {
	return isArrayOrPolymorphicType(t) && !strings.HasPrefix(t.Name, "any")
}

// isBareNullExpr is an untyped NULL literal.
func isBareNullExpr(e optimizer.Expr) bool {
	n, ok := e.(*optimizer.NullConst)
	return ok && (n.Type.Name == "" || n.Type.Name == optimizer.UnknownTypeName)
}

// isArrayText reports a value in array-literal form.
func isArrayText(s string) bool {
	return len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}'
}

// arrayElementText renders one element for array_out: NULL as the bare token
// NULL, and a value quoted when it is empty, spells NULL, or contains a quote,
// backslash, brace, comma or whitespace.
func arrayElementText(d Datum, ctx *Context) string {
	if d.IsNull() {
		return "NULL"
	}
	s := formatDatumDateStyle(d, ctx)
	needsQuote := s == "" || strings.EqualFold(s, "NULL")
	for _, c := range s {
		if c == '"' || c == '\\' || c == '{' || c == '}' || c == ',' || c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		if c == '"' || c == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	b.WriteByte('"')
	return b.String()
}

// evalArrayConcat is array_cat / array_append / array_prepend over the
// text form goopg carries arrays in. array_cat returns NULL only when both
// operands are NULL, and otherwise treats a NULL or empty operand as absent.
// Equal dimension counts concatenate along the first dimension; arrays one
// dimension apart concatenate the smaller as one element of the larger.
func evalArrayConcat(left, right Datum, mode concatMode, ctx *Context) (Datum, error) {
	switch mode {
	case concatArrayAppend, concatArrayPrepend:
		arr, elem := left, right
		if mode == concatArrayPrepend {
			arr, elem = right, left
		}
		inner := ""
		if !arr.IsNull() {
			s := formatDatumDateStyle(arr, ctx)
			if arrayTextIsMultiDim(s) {
				return arrayWithElement(s, elem, mode == concatArrayPrepend, ctx)
			}
			if isArrayText(s) {
				inner = s[1 : len(s)-1]
			}
		}
		e := arrayElementText(elem, ctx)
		switch {
		case inner == "":
			return NewStringDatum("{" + e + "}"), nil
		case mode == concatArrayAppend:
			return NewStringDatum("{" + inner + "," + e + "}"), nil
		default:
			return NewStringDatum("{" + e + "," + inner + "}"), nil
		}
	}
	if left.IsNull() && right.IsNull() {
		return NullDatum, nil
	}
	if left.IsNull() {
		return right, nil
	}
	if right.IsNull() {
		return left, nil
	}
	ls, rs := formatDatumDateStyle(left, ctx), formatDatumDateStyle(right, ctx)
	if arrayTextIsMultiDim(ls) || arrayTextIsMultiDim(rs) {
		return concatArrayTexts(ls, rs)
	}
	for _, v := range []string{ls, rs} {
		if !isArrayText(v) {
			// array_in on an untyped literal that is not an array.
			return Datum{}, &ExecError{Code: "22P02", Message: fmt.Sprintf("malformed array literal: \"%s\"", v),
				Detail: `Array value must start with "{" or dimension information.`}
		}
	}
	switch {
	case ls == "{}":
		return right, nil
	case rs == "{}":
		return left, nil
	}
	return NewStringDatum("{" + ls[1:len(ls)-1] + "," + rs[1:len(rs)-1] + "}"), nil
}

// concatArrayTexts is array_cat for arrays that can have several dimensions or other
// lower bounds.
func concatArrayTexts(ls, rs string) (Datum, error) {
	l, perr := array.Parse(ls, ',')
	if perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	r, perr := array.Parse(rs, ',')
	if perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	out, perr := array.Concat(l, r)
	if perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	return NewStringDatum(out.Text(',')), nil
}

// arrayWithElement is array_append, or array_prepend, for such an array.
func arrayWithElement(text string, elem Datum, before bool, ctx *Context) (Datum, error) {
	v, perr := array.Parse(text, ',')
	if perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	e := array.Elem{Null: elem.IsNull()}
	if !e.Null {
		e.Text = formatDatumDateStyle(elem, ctx)
	}
	if v, perr = v.Add(e, before); perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	return NewStringDatum(v.Text(',')), nil
}
