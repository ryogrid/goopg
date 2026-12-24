package executor

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The functions about the shape of an array (arrayfuncs.c, array_userfuncs.c).

// startsLikeArray reports whether text can be that of an array: it starts with a brace or
// with bounds.
func startsLikeArray(text string) bool {
	return text != "" && (text[0] == '{' || text[0] == '[' && arrayTextIsMultiDim(text))
}

// arrayValueOf reads the text of an array. oidvector and int2vector have another one, and
// their subscripts start with 0.
func arrayValueOf(text string, delim byte) (array.Value, error) {
	if t := strings.TrimSpace(text); t == "" || t[0] != '{' && t[0] != '[' {
		var v array.Value
		for _, f := range strings.Fields(t) {
			v.Elems = append(v.Elems, array.Elem{Text: f})
		}
		if n := len(v.Elems); n > 0 {
			v.Dims, v.Lower = []int{n}, []int{0}
		}
		return v, nil
	}
	v, perr := array.Parse(text, delim)
	if perr != nil {
		return v, arrayInputError(perr, 0)
	}
	return v, nil
}

// arrayDimension returns the lower bound and the length of the dimension dim, 0 if the
// array has no such one.
func arrayDimension(text string, dim int64) (lower, n int64, err error) {
	v, err := arrayValueOf(text, ',')
	if err != nil || dim < 1 || dim > int64(len(v.Dims)) {
		return 1, 0, err
	}
	return int64(v.Lower[dim-1]), int64(v.Dims[dim-1]), nil
}

// evalArrayShapeFunction evaluates array_upper, array_lower, array_length, array_dims,
// array_ndims, cardinality, array_fill and array_slice.
func evalArrayShapeFunction(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) == 0 {
		return NullDatum, nil
	}
	if x.Name == "array_fill" {
		return evalArrayFill(x, slot, ctx)
	}
	arr, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil || arr.IsNull() {
		return NullDatum, err
	}
	typ := optimizer.ExprType(x.Args[0])
	if x.Name == "array_slice" {
		if err := checkSliceable(typ.Name); err != nil {
			return NullDatum, err
		}
	}
	elem := elemType(typ)
	v, err := arrayValueOf(arr.StringValue(), array.ElemDelim(elem.Name))
	if err != nil {
		return NullDatum, err
	}
	switch x.Name {
	case "array_slice":
		lower, upper, null, err := sliceBounds(x.Args[1:], slot, ctx)
		if err != nil || null {
			return NullDatum, err
		}
		return NewStringDatum(v.Slice(lower, upper).Text(array.ElemDelim(elem.Name))), nil
	case "cardinality":
		return NewIntDatum(int64(len(v.Elems))), nil
	case "array_dims":
		if len(v.Dims) == 0 {
			return NullDatum, nil
		}
		return NewStringDatum(v.DimText()), nil
	case "array_ndims":
		if len(v.Dims) == 0 {
			return NullDatum, nil
		}
		return NewIntDatum(int64(len(v.Dims))), nil
	}
	if len(x.Args) != 2 {
		return NullDatum, nil
	}
	dim, null, err := arraySubscript(x.Args[1], slot, ctx)
	if err != nil || null || dim < 1 || dim > len(v.Dims) {
		return NullDatum, err
	}
	n, lower := v.Dims[dim-1], v.Lower[dim-1]
	switch x.Name {
	case "array_lower":
		return NewIntDatum(int64(lower)), nil
	case "array_upper":
		return NewIntDatum(int64(lower + n - 1)), nil
	}
	return NewIntDatum(int64(n)), nil // array_length
}

// arraySubscript evaluates a subscript.
func arraySubscript(e optimizer.Expr, slot SlotView, ctx *Context) (n int, null bool, err error) {
	d, err := evalExprSlot(e, slot, ctx)
	if err != nil || d.IsNull() {
		return 0, true, err
	}
	if d.Kind != KindInt {
		src := optimizer.ExprType(e).Name
		if d, err = evalCastTyped(d, "int4", src, e.Pos(), ctx); err != nil {
			return 0, false, err
		}
	}
	return int(d.Int), false, nil
}

// sliceBounds evaluates the pairs of bounds of a slice; a bound that was left out is an
// untyped NULL. null says that another one is NULL.
func sliceBounds(args []optimizer.Expr, slot SlotView, ctx *Context) (lower, upper []*int, null bool, err error) {
	for i, a := range args {
		var bound *int
		if c, ok := a.(*optimizer.NullConst); !ok || c.Type.Name != "" {
			n, isNull, err := arraySubscript(a, slot, ctx)
			if err != nil {
				return nil, nil, false, err
			}
			null = null || isNull
			bound = &n
		}
		if i%2 == 0 {
			lower = append(lower, bound)
		} else {
			upper = append(upper, bound)
		}
	}
	return lower, upper, null, nil
}

func evalArrayFill(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) < 2 {
		return NullDatum, nil
	}
	val, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	var bounds [2][]int
	for i, a := range x.Args[1:] {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		if d.IsNull() {
			return NullDatum, &ExecError{Code: "22004", Message: "dimension array or low bound array cannot be null"}
		}
		v, err := arrayValueOf(d.StringValue(), ',')
		if err != nil {
			return NullDatum, err
		}
		if len(v.Dims) > 1 {
			return NullDatum, &ExecError{Code: "2202E", Message: "wrong number of array subscripts", Detail: "Dimension array must be one dimensional."}
		}
		for _, e := range v.Elems {
			if e.Null {
				return NullDatum, &ExecError{Code: "22004", Message: "dimension values cannot be null"}
			}
			n, err := strconv.ParseInt(strings.TrimSpace(e.Text), 10, 32)
			if err != nil {
				return NullDatum, &ExecError{Code: "22P02", Message: "invalid input syntax for type integer: \"" + e.Text + "\""}
			}
			bounds[i] = append(bounds[i], int(n))
		}
	}
	dims, lower := bounds[0], bounds[1]
	if len(x.Args) == 2 {
		for range dims {
			lower = append(lower, 1)
		}
	} else if len(dims) != len(lower) {
		return NullDatum, &ExecError{Code: "2202E", Message: "wrong number of array subscripts", Detail: "Low bound array has different size than dimensions array."}
	}
	elem := optimizer.ExprType(x.Args[0])
	e := array.Elem{Null: val.IsNull()}
	if !e.Null {
		e.Text = fieldText(ctx, elem, val)
	}
	v, perr := array.Fill(e, dims, lower)
	if perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	return NewStringDatum(v.Text(array.ElemDelim(elem.Name))), nil
}

// checkSliceable refuses the types that have subscripts but no slices.
func checkSliceable(typ string) error {
	switch strings.ToLower(typ) {
	case "jsonb":
		return &ExecError{Code: "0A000", Message: "jsonb subscript does not support slices"}
	case "name", "point", "box", "lseg", "line":
		return &ExecError{Code: "0A000", Message: "slices of fixed-length arrays not implemented"}
	}
	return nil
}

// evalArrayConstruct evaluates ARRAY[...].
func evalArrayConstruct(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	elem := elemType(optimizer.ExprType(x))
	delim := array.ElemDelim(elem.Name)
	vals := make([]Datum, len(x.Args))
	nested := false
	for i, arg := range x.Args {
		v, err := evalExprSlot(arg, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		vals[i] = v
		if v.Kind == KindString || v.IsNull() {
			nested = nested || arrayConstructElemIsArray(arg, v)
		}
	}
	if nested {
		subs := make([]array.Value, len(vals))
		for i, v := range vals {
			if v.IsNull() {
				continue
			}
			var perr *array.InputError
			if subs[i], perr = array.Parse(OutputText(ctx, optimizer.ExprType(x.Args[i]), v), delim); perr != nil {
				return NullDatum, arrayInputError(perr, x.Args[i].Pos())
			}
		}
		out, perr := array.Nest(subs)
		if perr != nil {
			return NullDatum, arrayInputError(perr, 0)
		}
		return NewStringDatum(out.Text(delim)), nil
	}
	var sb strings.Builder
	sb.WriteByte('{')
	for i, v := range vals {
		if i > 0 {
			sb.WriteByte(delim)
		}
		if v.IsNull() {
			sb.WriteString("NULL")
			continue
		}
		if name, ok := datetimeElemName(elem.Name); ok {
			// An untyped element and one of another date or time type take
			// the type of the array.
			arg := x.Args[i]
			if src := optimizer.ExprType(arg).Name; !strings.EqualFold(src, name) {
				var err error
				if v, err = evalCastTyped(v, name, src, arg.Pos(), ctx); err != nil {
					return NullDatum, err
				}
			}
		}
		sb.WriteString(quoteArrayTextElem(fieldText(ctx, elem, v)))
	}
	sb.WriteByte('}')
	return NewStringDatum(sb.String()), nil
}

// evalArrayReplace is array_replace_internal: array_remove(array, search) and
// array_replace(array, search, replace).
func evalArrayReplace(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	remove := x.Name == "array_remove"
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		var err error
		if args[i], err = evalExprSlot(a, slot, ctx); err != nil {
			return NullDatum, err
		}
	}
	if len(args) < 2 || !remove && len(args) < 3 || args[0].IsNull() {
		return NullDatum, nil
	}
	delim := array.ElemDelim(elemType(optimizer.ExprType(x.Args[0])).Name)
	v, err := arrayValueOf(args[0].StringValue(), delim)
	if err != nil {
		return NullDatum, err
	}
	if remove && len(v.Dims) > 1 {
		return NullDatum, &ExecError{Code: "0A000", Message: "removing elements from multidimensional arrays is not supported"}
	}
	target := args[1]
	if target.Kind != KindInt && target.Kind != KindNumeric && !target.IsNull() {
		target = NewStringDatum(fieldText(ctx, optimizer.ExprType(x.Args[1]), target))
	}
	var by array.Elem
	if !remove {
		if by.Null = args[2].IsNull(); !by.Null {
			by.Text = fieldText(ctx, optimizer.ExprType(x.Args[2]), args[2])
		}
	}
	elems := make([]array.Elem, 0, len(v.Elems))
	for _, e := range v.Elems {
		if arrayElemMatches(textArrayElem{Text: e.Text, Quoted: !e.Null}, target) {
			if remove {
				continue
			}
			e = by
		}
		elems = append(elems, e)
	}
	if remove && len(elems) != len(v.Elems) {
		if len(elems) == 0 {
			return NewStringDatum("{}"), nil
		}
		v.Dims = []int{len(elems)}
	}
	v.Elems = elems
	return NewStringDatum(v.Text(delim)), nil
}

// convertsElements reports whether a cast between arrays of two built-in types is more
// than reading the text of each element again.
func convertsElements(from, to string) bool {
	if strings.EqualFold(from, to) || isRegIdentifierTypeName(from) || isRegIdentifierTypeName(to) {
		return false
	}
	return builtinScalarName(from) && builtinScalarName(to)
}

func builtinScalarName(name string) bool {
	return strings.EqualFold(name, "text") || catalog.TypeNameToOID(name) != catalog.OIDText
}

// castArrayElems converts each element of an array by the built-in cast.
func castArrayElems(ctx *Context, text string, from catalog.Type, to string) (Datum, error) {
	v, perr := array.Parse(text, array.ElemDelim(from.Name))
	if perr != nil {
		return NullDatum, arrayInputError(perr, 0)
	}
	typ := catalog.Type{Name: to}
	for i := range v.Elems {
		e := &v.Elems[i]
		if e.Null {
			continue
		}
		d, err := typedFieldInput(ctx, from, e.Text, 0)
		if err != nil {
			return NullDatum, err
		}
		if d, err = evalCastTyped(d, to, from.Name, 0, ctx); err != nil {
			return NullDatum, err
		}
		if e.Null = d.IsNull(); !e.Null {
			e.Text = fieldText(ctx, typ, d)
		}
	}
	return NewStringDatum(v.Text(array.ElemDelim(to))), nil
}
