package executor

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The functions that the planner makes of an assignment to a part of a value (assigner.path).
// Their arguments are the old value, the expression for the part, in which a CaseTestExpr is
// the old part, and where the part is.

// evalArrayAssign is ExecEvalSubscriptingRefAssign for an array.
func evalArrayAssign(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	base, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	point := strings.EqualFold(x.ReturnType, "point")
	delim := array.ElemDelim(strings.TrimSuffix(x.ReturnType, "[]"))
	if point {
		delim = ','
	}
	var v array.Value
	if !base.IsNull() {
		text := OutputText(ctx, optimizer.ExprType(x.Args[0]), base)
		if point {
			v = array.Value{Dims: []int{2}, Lower: []int{0}}
			for _, c := range strings.SplitN(strings.Trim(text, "()"), ",", 2) {
				v.Elems = append(v.Elems, array.Elem{Text: c})
			}
		} else if v, err = arrayValueOf(text, delim); err != nil {
			return NullDatum, err
		}
	}
	slice := x.Name == "array_assign_slice"
	var lower, upper []*int
	var at []int
	null := false
	if slice {
		lower, upper, null, err = sliceBounds(x.Args[2:], slot, ctx)
	} else {
		for _, a := range x.Args[2:] {
			n, isNull, serr := arraySubscript(a, slot, ctx)
			if serr != nil {
				return NullDatum, serr
			}
			at, null = append(at, n), null || isNull
		}
	}
	if err != nil {
		return NullDatum, err
	}
	if null {
		return NullDatum, &ExecError{Code: "22004", Message: "array subscript in assignment must not be null"}
	}
	old := NullDatum
	if readsCaseTest(x.Args[1]) && !base.IsNull() {
		if slice {
			old = NewStringDatum(v.Slice(lower, upper).Text(delim))
		} else if e, ok := v.Element(at); ok && !e.Null {
			old = NewStringDatum(e.Text)
		}
	}
	val, err := evalPart(ctx, x.Args[1], slot, old)
	if err != nil {
		return NullDatum, err
	}
	typ := optimizer.ExprType(x.Args[1])
	var perr *array.InputError
	switch {
	case (slice || point) && val.IsNull(), point && base.IsNull():
		return base, nil
	case slice:
		from, err := arrayValueOf(OutputText(ctx, typ, val), delim)
		if err != nil {
			return NullDatum, err
		}
		v, perr = v.SetSlice(lower, upper, from)
	default:
		e := array.Elem{Null: val.IsNull()}
		if !e.Null {
			e.Text = fieldText(ctx, typ, val)
		}
		if point && (len(at) != 1 || at[0] < 0 || at[0] > 1) {
			return NullDatum, &ExecError{Code: "2202E", Message: "array subscript out of range"}
		}
		v, perr = v.SetElement(at, e)
	}
	if perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	if point {
		return NewStringDatum("(" + v.Elems[0].Text + "," + v.Elems[1].Text + ")"), nil
	}
	return NewStringDatum(v.Text(delim)), nil
}

// evalFieldStore is ExecEvalFieldStoreDeForm and ExecEvalFieldStoreForm for one field.
func evalFieldStore(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	base, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	field, n := int(x.Args[2].(*optimizer.IntegerConst).Value), int(x.Args[3].(*optimizer.IntegerConst).Value)
	vals, nulls := make([]string, n), slices.Repeat([]bool{true}, n)
	if !base.IsNull() {
		if vals, nulls, err = recordFields(OutputText(ctx, optimizer.ExprType(x.Args[0]), base), n); err != nil {
			return NullDatum, err
		}
	}
	old := NullDatum
	if !nulls[field] {
		old = NewStringDatum(vals[field])
	}
	val, err := evalPart(ctx, x.Args[1], slot, old)
	if err != nil {
		return NullDatum, err
	}
	if nulls[field] = val.IsNull(); !val.IsNull() {
		vals[field] = recordFieldText(ctx, optimizer.ExprType(x.Args[1]), val)
	}
	for i := range vals {
		if nulls[i] {
			vals[i] = ""
		} else {
			vals[i] = recordFieldQuote(vals[i])
		}
	}
	return NewStringDatum("(" + strings.Join(vals, ",") + ")"), nil
}

// evalPart evaluates e with old as the value of its CaseTestExpr.
func evalPart(ctx *Context, e optimizer.Expr, slot SlotView, old Datum) (Datum, error) {
	defer func(was Datum) { ctx.caseTest = was }(ctx.caseTest)
	ctx.caseTest = old
	return evalExprSlot(e, slot, ctx)
}

// readsCaseTest tells whether e, the value for a part, is an assignment to a part of it.
func readsCaseTest(e optimizer.Expr) bool {
	for {
		c, ok := e.(*optimizer.CastExpr)
		if !ok {
			break
		}
		e = c.Operand
	}
	f, ok := e.(*optimizer.FuncCall)
	if !ok || len(f.Args) == 0 {
		return false
	}
	_, ok = f.Args[0].(*optimizer.CaseTestExpr)
	return ok
}
