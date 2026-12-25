package executor

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The array functions that depend on the dimensions of an array
// (arrayfuncs.c, array_userfuncs.c), over its text.

func wrongSubscriptCount() *ExecError {
	return &ExecError{Code: "2202E", Message: "wrong number of array subscripts"}
}

// setElement is array_set_element for one subscript. It changes a.
func (a *mdArray) setElement(i int64, e textArrayElem) error {
	if i > math.MaxInt32 || i < math.MinInt32 {
		return &ExecError{Code: "22003", Message: "integer out of range"}
	}
	switch len(a.dims) {
	case 0:
		*a = mdArray{dims: []int{1}, lbounds: []int{int(i)}, elems: []textArrayElem{e}}
		if err := checkArrayBounds(a.dims, a.lbounds); err != nil {
			return err
		}
		return nil
	case 1:
	default:
		return wrongSubscriptCount()
	}
	at := int(i) - a.lbounds[0]
	before, after := max(0, -at), max(0, at-a.dims[0]+1)
	size := []int{a.dims[0] + before + after}
	if err := checkArrayBounds(size, []int{min(a.lbounds[0], int(i))}); err != nil {
		return err
	}
	null := textArrayElem{Text: "NULL"}
	elems := make([]textArrayElem, 0, size[0])
	for range before {
		elems = append(elems, null)
	}
	elems = append(elems, a.elems...)
	for range after {
		elems = append(elems, null)
	}
	elems[at+before] = e
	*a = mdArray{dims: size, lbounds: []int{a.lbounds[0] - before}, elems: elems}
	return nil
}

// newArrayElem is the element that holds a text, or NULL.
func newArrayElem(text string, null bool) textArrayElem {
	if null {
		return textArrayElem{Text: "NULL"}
	}
	return textArrayElem{Text: text, Quoted: true}
}

// concatArrays is array_cat.
func concatArrays(a, b mdArray) (mdArray, error) {
	na, nb := len(a.dims), len(b.dims)
	switch {
	case nb == 0:
		return a, nil
	case na == 0:
		return b, nil
	}
	incompatible := func(detail string) (mdArray, error) {
		return mdArray{}, &ExecError{Code: "2202E", Message: "cannot concatenate incompatible arrays", Detail: detail}
	}
	outer, inner := a, b
	detail := "Arrays with differing dimensions are not compatible for concatenation."
	var added int
	switch na {
	case nb:
		inner = mdArray{dims: b.dims[1:], lbounds: b.lbounds[1:]}
		added = b.dims[0]
		detail = "Arrays with differing element dimensions are not compatible for concatenation."
	case nb + 1:
		added = 1
	case nb - 1:
		outer, inner, added = b, a, 1
	default:
		return incompatible(fmt.Sprintf("Arrays of %d and %d dimensions are not compatible for concatenation.", na, nb))
	}
	for k := range inner.dims {
		if inner.dims[k] != outer.dims[k+1] || inner.lbounds[k] != outer.lbounds[k+1] {
			return incompatible(detail)
		}
	}
	out := mdArray{dims: append([]int(nil), outer.dims...), lbounds: outer.lbounds}
	out.dims[0] += added
	if err := checkArrayBounds(out.dims, out.lbounds); err != nil {
		return mdArray{}, err
	}
	out.elems = append(append(make([]textArrayElem, 0, len(a.elems)+len(b.elems)), a.elems...), b.elems...)
	return out, nil
}

// addArrayElement is array_append and array_prepend.
func addArrayElement(a mdArray, e textArrayElem, front bool) (mdArray, error) {
	switch len(a.dims) {
	case 0:
		return mdArray{dims: []int{1}, lbounds: []int{1}, elems: []textArrayElem{e}}, nil
	case 1:
	default:
		return mdArray{}, &ExecError{Code: "22000", Message: "argument must be empty or one-dimensional array"}
	}
	one := mdArray{dims: []int{1}, lbounds: a.lbounds, elems: []textArrayElem{e}}
	if front {
		return concatArrays(one, a) // the lower bound stays, not the subscripts
	}
	return concatArrays(a, one)
}

// arrayOfArrays is ARRAY[...] over arrays (ExecEvalArrayExpr). A NULL is an empty one.
func arrayOfArrays(subs []mdArray) (mdArray, error) {
	var out mdArray
	for i, s := range subs {
		if i == 0 && len(s.dims) >= array.MaxDim {
			return mdArray{}, &ExecError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", len(s.dims)+1, array.MaxDim)}
		}
		same := len(s.dims) == len(subs[0].dims)
		for k := 0; same && k < len(s.dims); k++ {
			same = s.dims[k] == subs[0].dims[k] && s.lbounds[k] == subs[0].lbounds[k]
		}
		if !same {
			return mdArray{}, &ExecError{Code: "2202E", Message: "multidimensional arrays must have array expressions with matching dimensions"}
		}
		out.elems = append(out.elems, s.elems...)
	}
	if len(subs) == 0 || len(subs[0].dims) == 0 {
		return mdArray{}, nil
	}
	out.dims = append([]int{len(subs)}, subs[0].dims...)
	out.lbounds = append([]int{1}, subs[0].lbounds...)
	return out, nil
}

// arrayArgument is the array an argument holds. A vector (int2vector, oidvector) is
// an array whose first subscript is 0.
func arrayArgument(e optimizer.Expr, d Datum) (mdArray, error) {
	text := d.StringValue()
	if t := strings.TrimLeft(text, " \t\r\n\v\f"); !strings.HasPrefix(t, "{") && !strings.HasPrefix(t, "[") {
		switch strings.ToLower(optimizer.ExprType(e).Name) {
		case "int2vector", "oidvector":
			var a mdArray
			for _, f := range strings.Fields(text) {
				a.elems = append(a.elems, textArrayElem{Text: f})
			}
			if n := len(a.elems); n > 0 {
				a.dims, a.lbounds = []int{n}, []int{0}
			}
			return a, nil
		}
	}
	return readArray(text, array.ElemDelim(elemType(optimizer.ExprType(e)).Name))
}

// evalArrayShape is array_dims, array_ndims, array_lower, array_upper, array_length
// and cardinality.
func evalArrayShape(x *optimizer.FuncCall, name string, slot SlotView, ctx *Context) (Datum, error) {
	arr, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	dim := NewIntDatum(1)
	if len(x.Args) > 1 {
		if dim, err = evalExprSlot(x.Args[1], slot, ctx); err != nil {
			return NullDatum, err
		}
		if dim.Kind == KindString {
			dim = tryParseStringAs(KindInt, dim.StringValue())
		}
	}
	if arr.IsNull() || dim.IsNull() {
		return NullDatum, nil
	}
	a, err := arrayArgument(x.Args[0], arr)
	if err != nil {
		return NullDatum, err
	}
	switch {
	case name == "cardinality":
		return NewIntDatum(int64(len(a.elems))), nil
	case len(a.dims) == 0 || dim.Int < 1 || dim.Int > int64(len(a.dims)):
		return NullDatum, nil
	}
	k := dim.Int - 1
	switch name {
	case "array_ndims":
		return NewIntDatum(int64(len(a.dims))), nil
	case "array_lower":
		return NewIntDatum(int64(a.lbounds[k])), nil
	case "array_upper":
		return NewIntDatum(int64(a.lbounds[k] + a.dims[k] - 1)), nil
	case "array_length":
		return NewIntDatum(int64(a.dims[k])), nil
	}
	var b strings.Builder
	for k, d := range a.dims {
		fmt.Fprintf(&b, "[%d:%d]", a.lbounds[k], a.lbounds[k]+d-1)
	}
	return NewStringDatum(b.String()), nil
}

// evalArraySlice is a[lower:upper][...]: the arguments are the array and two bounds
// for each dimension, where the constant NULL is a bound that was left out.
func evalArraySlice(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	arr, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	null := arr.IsNull()
	bounds := make([]*int64, len(x.Args)-1)
	for i, arg := range x.Args[1:] {
		if _, omitted := arg.(*optimizer.NullConst); omitted {
			continue
		}
		d, err := evalExprSlot(arg, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		if d.IsNull() {
			null = true
			continue
		}
		n := d.Int
		bounds[i] = &n
	}
	if null {
		return NullDatum, nil
	}
	a, err := arrayArgument(x.Args[0], arr)
	if err != nil {
		return NullDatum, nil // a type of fixed length
	}
	var lower, upper []*int64
	for i := 0; i+1 < len(bounds); i += 2 {
		lower, upper = append(lower, bounds[i]), append(upper, bounds[i+1])
	}
	return NewStringDatum(a.slice(lower, upper).text(array.ElemDelim(elemType(optimizer.ExprType(x.Args[0])).Name))), nil
}

// evalArrayFill is array_fill.
func evalArrayFill(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	args := make([]Datum, len(x.Args))
	for i, e := range x.Args {
		var err error
		if args[i], err = evalExprSlot(e, slot, ctx); err != nil {
			return NullDatum, err
		}
		if i > 0 && args[i].IsNull() {
			return NullDatum, &ExecError{Code: "22004", Message: "dimension array or low bound array cannot be null"}
		}
	}
	ints := func(i int) ([]int, error) {
		a, err := arrayArgument(x.Args[i], args[i])
		if err != nil {
			return nil, err
		}
		if len(a.dims) > 1 {
			e := wrongSubscriptCount()
			e.Detail = "Dimension array must be one dimensional."
			return nil, e
		}
		out := make([]int, len(a.elems))
		for k, e := range a.elems {
			if e.isNull() {
				return nil, &ExecError{Code: "22004", Message: "dimension values cannot be null"}
			}
			n, err := strconv.ParseInt(e.Text, 10, 32)
			if err != nil {
				return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type integer: %q", e.Text)}
			}
			out[k] = int(n)
		}
		return out, nil
	}
	dims, err := ints(1)
	if err != nil {
		return NullDatum, err
	}
	if len(dims) > array.MaxDim {
		return NullDatum, &ExecError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", len(dims), array.MaxDim)}
	}
	lbounds := make([]int, len(dims))
	for k := range lbounds {
		lbounds[k] = 1
	}
	if len(args) > 2 {
		if lbounds, err = ints(2); err != nil {
			return NullDatum, err
		}
		if len(lbounds) != len(dims) {
			e := wrongSubscriptCount()
			e.Detail = "Low bound array has different size than dimensions array."
			return NullDatum, e
		}
	}
	if err := checkArrayBounds(dims, lbounds); err != nil {
		return NullDatum, err
	}
	n := 1
	for _, d := range dims {
		n *= d
	}
	if len(dims) == 0 || n == 0 {
		return NewStringDatum("{}"), nil
	}
	typ := optimizer.ExprType(x.Args[0])
	e := newArrayElem("", args[0].IsNull())
	if !args[0].IsNull() {
		e.Text = fieldText(ctx, typ, args[0])
	}
	a := mdArray{dims: dims, lbounds: lbounds, elems: make([]textArrayElem, n)}
	for i := range a.elems {
		a.elems[i] = e
	}
	return NewStringDatum(a.text(array.ElemDelim(typ.Name))), nil
}
