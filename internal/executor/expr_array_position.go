package executor

import (
	"math/big"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// arrayPositionInput is a 1-D array argument for array_position /
// array_positions: its elements and its lower bound.
type arrayPositionInput struct {
	elems []textArrayElem
	lower int64
}

// parseArrayPositionInput reads an array value in goopg's text form. An
// explicit "[lb:ub]=" prefix sets the lower bound; a second dimension in the
// prefix, or a nested '{', makes it multidimensional, which
// array_position_common refuses (0A000).
func parseArrayPositionInput(s string) (arrayPositionInput, error) {
	in := arrayPositionInput{lower: 1}
	s = strings.TrimSpace(s)
	v, perr := array.Parse(s, ',')
	if perr != nil {
		return in, arrayInputError(perr, 0)
	}
	if len(v.Dims) > 1 {
		return in, errMultiDimSearch()
	}
	if len(v.Dims) == 1 {
		in.lower = int64(v.Lower[0])
	}
	for _, e := range v.Elems {
		in.elems = append(in.elems, textArrayElem{Text: e.Text, Quoted: !e.Null})
	}
	return in, nil
}

func errMultiDimSearch() error {
	return &ExecError{Code: "0A000", Message: "searching for elements in multidimensional arrays is not supported"}
}

// arrayElemMatches is array_position_common's comparison: the type's
// equality, with NULL matching NULL (IS NOT DISTINCT FROM). goopg's arrays
// are text, so numeric elements are compared by value (1.0 = 1) and others
// by their text.
func arrayElemMatches(equal elemEqual, e textArrayElem, target Datum, text string) (bool, error) {
	if e.isNull() || target.IsNull() {
		return e.isNull() && target.IsNull(), nil
	}
	switch target.Kind {
	case KindInt, KindNumeric:
		a, ok1 := new(big.Rat).SetString(strings.TrimSpace(e.Text))
		b, ok2 := new(big.Rat).SetString(strings.TrimSpace(target.Format()))
		if ok1 && ok2 {
			return a.Cmp(b) == 0, nil
		}
	}
	return equal(e.Text, text)
}

// elemEqual compares the texts of two array elements by the = of their type.
type elemEqual func(a, b string) (bool, error)

func elemEquality(ctx *Context, elem catalog.Type) elemEqual {
	if optimizer.TypeLacksEquality(elem) {
		return func(a, b string) (bool, error) {
			return false, &ExecError{Code: "42883", Message: "could not identify an equality operator for type " + optimizer.TypeofName(elem)}
		}
	}
	if ctx == nil || elemTextIsCanonical(elem.Name) {
		return func(a, b string) (bool, error) { return a == b, nil }
	}
	col := &recordColumn{typ: elem, sub: recordColumnsOfType(ctx, parsefunc.NewCatalog(ctxPlanCatalogBase(ctx)), elem, 0)}
	return func(a, b string) (bool, error) {
		if a == b {
			return true, nil
		}
		cmp, err := compareRecordField(ctx, col, col, a, b, true)
		return cmp == 0 && err == nil, err
	}
}

// elemTextIsCanonical says that equal values of the type have the same text.
func elemTextIsCanonical(name string) bool {
	switch name {
	case "", optimizer.UnknownTypeName, "int2", "smallint", "int4", "int", "integer", "int8", "bigint", "text", "varchar", "character varying",
		"name", "bool", "boolean", "uuid", "oid", "date":
		return true
	}
	return false
}

// elemSearch has the equality of the elements of the first argument of x, and the text of
// the second one, target.
func elemSearch(ctx *Context, x *optimizer.FuncCall, target Datum) (elemEqual, string) {
	text := ""
	if !target.IsNull() {
		text = fieldText(ctx, optimizer.ExprType(x.Args[1]), target)
	}
	return elemEquality(ctx, elemType(optimizer.ExprType(x.Args[0]))), text
}

// evalTypedArraySetOp is arraycontains, arraycontained or arrayoverlap.
func evalTypedArraySetOp(ctx *Context, x *optimizer.BinaryOp, left, right Datum) (Datum, error) {
	if left.IsNull() || right.IsNull() {
		return NullDatum, nil
	}
	elem := arraySetOpElem(x)
	equal, delim := elemEquality(ctx, elem), array.ElemDelim(elem.Name)
	l, err := arrayValueOf(left.StringValue(), delim)
	if err != nil {
		return NullDatum, err
	}
	r, err := arrayValueOf(right.StringValue(), delim)
	if err != nil {
		return NullDatum, err
	}
	if x.Op == parser.OpContains {
		l, r = r, l
	}
	overlap := x.Op == parser.OpOverlap
	for _, e := range l.Elems {
		found := false
		for _, o := range r.Elems {
			if e.Null || o.Null {
				continue
			}
			if found, err = equal(e.Text, o.Text); err != nil {
				return NullDatum, err
			}
			if found {
				break
			}
		}
		if found == overlap {
			return NewBoolDatum(overlap), nil
		}
	}
	return NewBoolDatum(!overlap), nil
}

// comparesArrayElems reports an array operator whose elements need the = of their type.
func comparesArrayElems(x *optimizer.BinaryOp) bool {
	switch x.Op {
	case parser.OpContains, parser.OpContainedBy, parser.OpOverlap:
		return !elemTextIsCanonical(arraySetOpElem(x).Name)
	}
	return false
}

// arraySetOpElem is the element type of the operands, with no name if they are no arrays.
func arraySetOpElem(x *optimizer.BinaryOp) catalog.Type {
	for _, e := range []optimizer.Expr{x.Left, x.Right} {
		if t := optimizer.ExprType(e); t.IsArray || strings.HasSuffix(t.Name, "[]") {
			return elemType(t)
		}
	}
	return catalog.Type{}
}

// evalArrayPosition is arrayfuncs.c array_position / array_position_start:
// the subscript of the first element equal to the second argument, searching
// from the optional start subscript; NULL when the array is NULL, empty, or
// has no match. M0095-0004i3.
func evalArrayPosition(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 2 && len(x.Args) != 3 {
		return Datum{}, &ExecError{Code: "42883", Message: "function array_position does not exist"}
	}
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return Datum{}, err
		}
		args[i] = d
	}
	if args[0].IsNull() {
		return NullDatum, nil
	}
	in, err := parseArrayPositionInput(args[0].StringValue())
	if err != nil {
		return Datum{}, err
	}
	start := in.lower
	if len(args) == 3 {
		if args[2].IsNull() {
			return Datum{}, &ExecError{Code: "22004", Message: "initial position must not be null"}
		}
		start, _ = datumInt64(args[2])
	}
	equal, text := elemSearch(ctx, x, args[1])
	for i, e := range in.elems {
		pos := in.lower + int64(i)
		if pos < start {
			continue
		}
		if found, err := arrayElemMatches(equal, e, args[1], text); err != nil {
			return NullDatum, err
		} else if found {
			return NewIntDatum(pos), nil
		}
	}
	return NullDatum, nil
}

// evalArrayPositions is arrayfuncs.c array_positions: an int4[] of every
// matching subscript, '{}' when none match, NULL for a NULL array.
func evalArrayPositions(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 2 {
		return Datum{}, &ExecError{Code: "42883", Message: "function array_positions does not exist"}
	}
	arrD, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	target, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if arrD.IsNull() {
		return NullDatum, nil
	}
	in, err := parseArrayPositionInput(arrD.StringValue())
	if err != nil {
		return Datum{}, err
	}
	out := []string{}
	equal, text := elemSearch(ctx, x, target)
	for i, e := range in.elems {
		if found, err := arrayElemMatches(equal, e, target, text); err != nil {
			return NullDatum, err
		} else if found {
			out = append(out, strconv.FormatInt(in.lower+int64(i), 10))
		}
	}
	return NewStringDatum("{" + strings.Join(out, ",") + "}"), nil
}
