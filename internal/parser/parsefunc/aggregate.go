package parsefunc

import (
	"errors"

	"github.com/goopg/goopg/internal/parser"
)

// AggregateFunction is lookup_agg_function: the function a CREATE AGGREGATE names,
// which gets arguments of the given types. The result type, in Result, may be
// polymorphic. variadicAny says that the aggregate ends in VARIADIC "any".
func (c *Catalog) AggregateFunction(f FuncName, types []uint32, variadicAny bool) (*Function, error) {
	args := make([]Arg, len(types))
	for i, t := range types {
		args[i].Type = t
	}
	f.Variadic = true // the array of a variadic aggregate stays one
	bad := func(code, format string) error {
		return &Error{Code: code, Message: "function " + c.signature(f, types) + format}
	}
	fn, err := c.ResolveFunction(f, args)
	var e *Error
	switch {
	case errors.As(err, &e) && e.Code == "3F000":
		return nil, err
	case e != nil, err == nil && (fn.ProcInfo == nil || fn.Kind != 'f'):
		return nil, bad("42883", " does not exist")
	case err != nil:
		return nil, err
	case fn.RetSet:
		return nil, bad("42804", " returns a set")
	case variadicAny && fn.Variadic != AnyOID:
		return nil, bad("42804", " must accept VARIADIC ANY to be used in this aggregate")
	}
	ret, e := c.enforceGenericTypeConsistency(types, fn.Declared, fn.Result, true)
	if e != nil {
		return nil, e
	}
	fn.Result = ret
	for i, t := range types {
		if !c.IsBinaryCoercible(t, fn.Declared[i]) {
			return nil, &Error{Code: "42804", Message: "function " + c.signature(f, fn.Declared) + " requires run-time type coercion"}
		}
	}
	return fn, nil
}

// ExactOperator is LookupOperName for a binary operator.
func (c *Catalog) ExactOperator(op parser.OperatorName, left, right uint32) (*OperInfo, error) {
	input := []uint32{left, right}
	oid, _ := c.selectOperator(op, input)
	if o := c.Oper(oid); o != nil && o.Left == left && o.Right == right {
		return o, nil
	}
	err := c.operatorError(op, input, false)
	err.(*Error).Hint = ""
	return nil, err
}

// PolymorphicDetail is check_valid_polymorphic_signature: why ret cannot be told
// from arguments of the given types, or "".
func (c *Catalog) PolymorphicDetail(ret uint32, args []uint32) string {
	from := func(ok func(uint32) bool, list string) string {
		for _, a := range args {
			if ok(a) {
				return ""
			}
		}
		return "A result of type " + c.FormatTypeBE(ret) + " requires at least one input of type " + list + "."
	}
	oneOf := func(want ...uint32) func(uint32) bool {
		return func(t uint32) bool { return t == want[0] || t == want[1] }
	}
	switch {
	case ret == AnyRangeOID || ret == AnyMultirangeOID:
		return from(oneOf(AnyRangeOID, AnyMultirangeOID), "anyrange or anymultirange")
	case ret == AnyCompatibleRangeOID || ret == AnyCompatibleMultirangeOID:
		return from(oneOf(AnyCompatibleRangeOID, AnyCompatibleMultirangeOID), "anycompatiblerange or anycompatiblemultirange")
	case isPolymorphicFamily1(ret):
		return from(isPolymorphicFamily1, "anyelement, anyarray, anynonarray, anyenum, anyrange, or anymultirange")
	case isPolymorphicFamily2(ret):
		return from(isPolymorphicFamily2, "anycompatible, anycompatiblearray, anycompatiblenonarray, anycompatiblerange, or anycompatiblemultirange")
	}
	return ""
}
