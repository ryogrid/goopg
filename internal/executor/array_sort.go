package executor

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The functions of array_userfuncs.c and arrayfuncs.c that order or select the
// items of an array: its elements, or its subarrays if it has more dimensions.

var arrayProcs = map[uint32]builtinProc{
	6172: {typed: trimArray},
	6215: {typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) { // array_shuffle
		return changeItems(x, args[0], func(v array.Value) array.Value {
			if n := v.Dims[0]; n > 1 {
				return v.Items(rand.Perm(n), v.Lower[0])
			}
			return v
		})
	}},
	6216: {typed: sampleArray},
	6381: {typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) { // array_reverse
		return changeItems(x, args[0], func(v array.Value) array.Value {
			order := make([]int, v.Dims[0])
			for i := range order {
				order[i] = len(order) - 1 - i
			}
			return v.Items(order, v.Lower[0])
		})
	}},
	6388: {typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) { // array_sort
		return sortArray(ctx, x, args[0], false, false)
	}},
	6389: {typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
		return sortArray(ctx, x, args[0], args[1].BoolValue(), args[1].BoolValue())
	}},
	6390: {typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
		return sortArray(ctx, x, args[0], args[1].BoolValue(), args[2].BoolValue())
	}},
	3218: {typed: widthBucketArray},

	3277: {eval: evalArrayPosition},
	3278: {eval: evalArrayPosition}, // array_position_start
	3279: {eval: evalArrayPositions},
	3167: {eval: evalArrayReplace}, // array_remove
	3168: {eval: evalArrayReplace},
}

// arrayArgument reads an array argument.
func arrayArgument(e optimizer.Expr, d Datum) (v array.Value, elem catalog.Type, err error) {
	elem = elemType(optimizer.ExprType(e))
	v, err = arrayValueOf(d.StringValue(), array.ElemDelim(elem.Name))
	return v, elem, err
}

// changeItems is the array made by f of one that is not empty.
func changeItems(x *optimizer.FuncCall, d Datum, f func(array.Value) array.Value) (Datum, error) {
	v, elem, err := arrayArgument(x.Args[0], d)
	if err != nil || len(v.Dims) == 0 {
		return d, err
	}
	return NewStringDatum(f(v).Text(array.ElemDelim(elem.Name))), nil
}

func trimArray(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
	v, elem, err := arrayArgument(x.Args[0], args[0])
	if err != nil {
		return NullDatum, err
	}
	length := 0
	if len(v.Dims) > 0 {
		length = v.Dims[0]
	}
	if n := args[1].Int; n < 0 || n > int64(length) {
		return NullDatum, &ExecError{Code: "2202E", Message: "number of elements to trim must be between 0 and " + strconv.Itoa(length)}
	}
	if length > 0 {
		last := v.Lower[0] + length - int(args[1].Int) - 1
		v = v.Slice([]*int{nil}, []*int{&last})
	}
	return NewStringDatum(v.Text(array.ElemDelim(elem.Name))), nil
}

func sampleArray(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
	v, elem, err := arrayArgument(x.Args[0], args[0])
	if err != nil {
		return NullDatum, err
	}
	length := 0
	if len(v.Dims) > 0 {
		length = v.Dims[0]
	}
	n := args[1].Int
	if n < 0 || n > int64(length) {
		return NullDatum, &ExecError{Code: "22023", Message: "sample size must be between 0 and " + strconv.Itoa(length)}
	}
	if n == 0 {
		return NewStringDatum("{}"), nil
	}
	return NewStringDatum(v.Items(rand.Perm(length)[:n], 1).Text(array.ElemDelim(elem.Name))), nil
}

// arrayKeys are the images of the elements of an array, whose bytes have the order of
// the default btree operator class of the type; nil for a NULL.
func arrayKeys(ctx *Context, elem catalog.Type, elems []array.Elem) ([][]byte, error) {
	enc := ctx.memberKeyEncoderOf(elem)
	keys := make([][]byte, len(elems))
	for i, e := range elems {
		if e.Null {
			continue
		}
		var err error
		if keys[i], err = enc(ctx, []byte{}, NewStringDatum(e.Text)); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

func noComparison(code string, elem catalog.Type) error {
	return &ExecError{Code: code, Message: "could not identify a comparison function for type " + optimizer.TypeofName(elem)}
}

// sortArray is array_sort_internal.
func sortArray(ctx *Context, x *optimizer.FuncCall, d Datum, descending, nullsFirst bool) (Datum, error) {
	v, elem, err := arrayArgument(x.Args[0], d)
	if err != nil || len(v.Dims) == 0 || v.Dims[0] < 2 {
		return d, err
	}
	if optimizer.TypeLacksOrdering(elem) {
		if len(v.Dims) > 1 { // array_cmp says it
			return NullDatum, noComparison("42883", elem)
		}
		return NullDatum, noComparison("0A000", elem)
	}
	keys, err := arrayKeys(ctx, elem, v.Elems)
	if err != nil {
		return NullDatum, err
	}
	size := len(v.Elems) / v.Dims[0]
	sign := 1
	if descending {
		sign = -1
	}
	order := make([]int, v.Dims[0])
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int {
		a, b := keys[i*size:(i+1)*size], keys[j*size:(j+1)*size]
		if len(v.Dims) == 1 {
			switch an, bn := a[0] == nil, b[0] == nil; {
			case an && bn:
				return 0
			case an != bn:
				if an == nullsFirst {
					return -1
				}
				return 1
			}
		}
		for n := range a { // array_cmp: a NULL is greater than any other element
			c := 0
			switch an, bn := a[n] == nil, b[n] == nil; {
			case an && bn:
			case an:
				c = 1
			case bn:
				c = -1
			default:
				c = bytes.Compare(a[n], b[n])
			}
			if c != 0 {
				return c * sign
			}
		}
		return 0
	})
	return NewStringDatum(v.Items(order, v.Lower[0]).Text(array.ElemDelim(elem.Name))), nil
}

// widthBucketArray is width_bucket_array: the number of thresholds, which are in
// ascending order, that are not greater than the operand.
func widthBucketArray(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
	v, elem, err := arrayArgument(x.Args[1], args[1])
	if err != nil {
		return NullDatum, err
	}
	if len(v.Dims) > 1 {
		return NullDatum, &ExecError{Code: "2202E", Message: "thresholds must be one-dimensional array"}
	}
	if slices.ContainsFunc(v.Elems, func(e array.Elem) bool { return e.Null }) {
		return NullDatum, &ExecError{Code: "22004", Message: "thresholds array must not contain NULLs"}
	}
	if optimizer.TypeLacksOrdering(elem) {
		return NullDatum, noComparison("42883", elem)
	}
	keys, err := arrayKeys(ctx, elem, v.Elems)
	if err != nil {
		return NullDatum, err
	}
	operand, err := arrayKeys(ctx, elem, []array.Elem{{Text: fieldText(ctx, elem, args[0])}})
	if err != nil {
		return NullDatum, err
	}
	left, right := 0, len(keys)
	for left < right {
		if mid := (left + right) / 2; bytes.Compare(operand[0], keys[mid]) < 0 {
			right = mid
		} else {
			left = mid + 1
		}
	}
	return NewIntDatum(int64(left)), nil
}
