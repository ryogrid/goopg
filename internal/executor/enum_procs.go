package executor

import (
	"cmp"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// The functions of enum.c.
var enumProcs = map[uint32]builtinProc{
	3508: enumTest(func(c int) bool { return c == 0 }), // enum_eq
	3509: enumTest(func(c int) bool { return c != 0 }),
	3510: enumTest(func(c int) bool { return c < 0 }),
	3511: enumTest(func(c int) bool { return c > 0 }),
	3512: enumTest(func(c int) bool { return c <= 0 }),
	3513: enumTest(func(c int) bool { return c >= 0 }),
	3514: enumPair(func(_, _ Datum, c int) Datum { return NewIntDatum(int64(c)) }), // enum_cmp
	3524: enumPair(func(a, b Datum, c int) Datum { // enum_smaller
		if c < 0 {
			return a
		}
		return b
	}),
	3525: enumPair(func(a, b Datum, c int) Datum { // enum_larger
		if c > 0 {
			return a
		}
		return b
	}),
	3515: {typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) { // hashenum
		h, err := enumHash(ctx, x, args[0], 0)
		return NewIntDatum(int64(int32(h))), err
	}},
	3414: {typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
		h, err := enumHash(ctx, x, args[0], uint64(args[1].Int))
		return NewIntDatum(int64(h)), err
	}},
	3528: {lax: true, typed: func(ctx *Context, x *optimizer.FuncCall, _ []Datum) (Datum, error) { // enum_first
		return enumEndpoint(ctx, x, func(n int) int { return 0 })
	}},
	3529: {lax: true, typed: func(ctx *Context, x *optimizer.FuncCall, _ []Datum) (Datum, error) {
		return enumEndpoint(ctx, x, func(n int) int { return n - 1 })
	}},
	3530: {lax: true, typed: enumRange}, // enum_range_bounds
	3531: {lax: true, typed: func(ctx *Context, x *optimizer.FuncCall, _ []Datum) (Datum, error) { // enum_range_all
		return enumRange(ctx, x, []Datum{NullDatum, NullDatum})
	}},
}

// argEnum is the enum type of the arguments of x.
func argEnum(ctx *Context, x *optimizer.FuncCall) (*catalog.EnumType, error) {
	for _, a := range x.Args {
		if t, ok := optimizer.ExprResultType(a); ok {
			name, err := domainInputType(ctx, t.Name)
			if err != nil {
				return nil, err
			}
			if et, ok := enumInputType(ctx, name); ok {
				return et, nil
			}
		}
	}
	return nil, &ExecError{Code: "0A000", Pos: x.Pos(), Message: "could not determine actual enum type"}
}

func enumPair(f func(a, b Datum, c int) Datum) builtinProc {
	return builtinProc{typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
		for i, d := range args {
			if d.Kind == KindEnum {
				continue
			}
			et, err := argEnum(ctx, x)
			if err != nil {
				return NullDatum, err
			}
			label := d.StringValue()
			order, err := enumIn(ctx, et, label, x.Pos())
			if err != nil {
				return NullDatum, err
			}
			args[i] = NewEnumDatum(order, label)
		}
		return f(args[0], args[1], cmp.Compare(args[0].EnumSortOrder(), args[1].EnumSortOrder())), nil
	}}
}

func enumTest(f func(c int) bool) builtinProc {
	return enumPair(func(_, _ Datum, c int) Datum { return NewBoolDatum(f(c)) })
}

func enumHash(ctx *Context, x *optimizer.FuncCall, d Datum, seed uint64) (uint64, error) {
	et, err := argEnum(ctx, x)
	if err != nil {
		return 0, err
	}
	for _, v := range et.Values {
		if v.Label == d.StringValue() {
			return hashUint32Extended(v.OID, seed), nil
		}
	}
	return 0, &ExecError{Code: "XX000", Message: fmt.Sprintf("enum %s has no value %s", et.Name, d.StringValue())}
}

func enumEndpoint(ctx *Context, x *optimizer.FuncCall, at func(n int) int) (Datum, error) {
	et, err := argEnum(ctx, x)
	if err != nil {
		return NullDatum, err
	}
	if len(et.Values) == 0 {
		return NullDatum, &ExecError{Code: "55000", Message: fmt.Sprintf("enum %s contains no values", enumDisplayName(ctx, et))}
	}
	v := et.Values[at(len(et.Values))]
	return NewEnumDatum(v.SortOrder, v.Label), checkSafeEnumUse(ctx, et, v, 0)
}

func enumRange(ctx *Context, x *optimizer.FuncCall, bounds []Datum) (Datum, error) {
	et, err := argEnum(ctx, x)
	if err != nil {
		return NullDatum, err
	}
	labels := []string{}
	found := bounds[0].IsNull()
	for _, v := range et.Values {
		if found = found || v.Label == bounds[0].StringValue(); found {
			if err := checkSafeEnumUse(ctx, et, v, 0); err != nil {
				return NullDatum, err
			}
			labels = append(labels, v.Label)
		}
		if !bounds[1].IsNull() && v.Label == bounds[1].StringValue() {
			break
		}
	}
	return NewStringDatum(formatTextArray(labels)), nil
}
