package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// arraySetOp is array_contain_compare for @> and <@, and arrayoverlap for &&: the
// elements are compared by the = of their type, and NULL is equal to nothing.
func arraySetOp(ctx *Context, x *optimizer.BinaryOp, left, right Datum) (Datum, error) {
	if left.IsNull() || right.IsNull() {
		return NullDatum, nil
	}
	elem := arraySetOpElem(x)
	if optimizer.TypeLacksEquality(elem) {
		return NullDatum, &ExecError{Code: "42883", Message: "could not identify an equality operator for type " + optimizer.TypeofName(elem)}
	}
	var keys [2][][]byte
	for i, d := range []Datum{left, right} {
		v, err := arrayValueOf(d.StringValue(), array.ElemDelim(elem.Name))
		if err != nil {
			return NullDatum, err
		}
		if keys[i], err = arrayKeys(ctx, elem, v.Elems); err != nil {
			return NullDatum, err
		}
	}
	tested, in := keys[0], keys[1]
	if x.Op == parser.OpContains {
		tested, in = in, tested
	}
	members := make(map[string]bool, len(in))
	for _, k := range in {
		if k != nil {
			members[string(k)] = true
		}
	}
	overlap := x.Op == parser.OpOverlap
	for _, k := range tested {
		if (k != nil && members[string(k)]) == overlap {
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

// elemTextIsCanonical says that equal values of the type have the same text.
func elemTextIsCanonical(name string) bool {
	switch name {
	case "", optimizer.UnknownTypeName, "int2", "smallint", "int4", "int", "integer", "int8", "bigint", "text", "varchar", "character varying",
		"name", "bool", "boolean", "uuid", "oid":
		return true
	}
	return false
}
