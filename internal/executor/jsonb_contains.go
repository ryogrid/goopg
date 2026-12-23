package executor

import (
	"encoding/json"
	"math/big"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// isJSONBContains reports whether x is jsonb @> jsonb or jsonb <@ jsonb. The text
// of a jsonb object reads as an array too, so the values do not tell.
func isJSONBContains(x *optimizer.BinaryOp) bool {
	return (x.Op == parser.OpContains || x.Op == parser.OpContainedBy) &&
		(strings.EqualFold(optimizer.ExprType(x.Left).Name, "jsonb") || strings.EqualFold(optimizer.ExprType(x.Right).Name, "jsonb"))
}

// evalJSONBContains is jsonb_contains(l, r) (jsonb_op.c).
func evalJSONBContains(l, r Datum) (Datum, error) {
	if l.IsNull() || r.IsNull() {
		return NullDatum, nil
	}
	var v [2]jsonbValue
	for i, d := range [2]Datum{l, r} {
		s, _ := datumAsString(d)
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var err error
		if v[i], err = parseJSONBValue(dec); err != nil {
			return Datum{}, jsonInputError(s, true)
		}
	}
	// A scalar is an array of one to JsonbDeepContains, and an array contains a
	// scalar that is one of its elements; a scalar never contains an array.
	a, b := v[0], v[1]
	isScalar := func(v jsonbValue) bool { return v.kind != jsonbArray && v.kind != jsonbObject }
	if isScalar(b) {
		if a.kind == jsonbObject {
			return NewBoolDatum(false), nil
		}
		if isScalar(a) {
			a = jsonbValue{kind: jsonbArray, arr: []jsonbValue{a}}
		}
		b = jsonbValue{kind: jsonbArray, arr: []jsonbValue{b}}
	}
	return NewBoolDatum(jsonbDeepContains(a, b)), nil
}

// jsonbDeepContains is JsonbDeepContains for two containers and
// equalsJsonbScalarValue for two scalars.
func jsonbDeepContains(a, b jsonbValue) bool {
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case jsonbObject:
		have := canonicalJSONBObjectPairs(a.obj)
		for _, want := range canonicalJSONBObjectPairs(b.obj) {
			found := false
			for _, m := range have {
				if m.key == want.key {
					found = jsonbDeepContains(m.val, want.val)
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	case jsonbArray:
		for _, want := range b.arr {
			found := false
			for _, e := range a.arr {
				if found = jsonbDeepContains(e, want); found {
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	case jsonbString:
		return a.str == b.str
	case jsonbBool:
		return a.b == b.b
	case jsonbNumber:
		x, ok1 := new(big.Rat).SetString(a.num)
		y, ok2 := new(big.Rat).SetString(b.num)
		return ok1 && ok2 && x.Cmp(y) == 0
	}
	return true
}
