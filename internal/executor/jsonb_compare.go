package executor

import (
	"cmp"
	"math/big"
	"strings"
)

// jsonbCompare is jsonb_cmp (compareJsonbContainers, jsonb_util.c) on the text
// form of two values.
func jsonbCompare(a, b string) (int, error) {
	x, err := parseJSONBText(a)
	if err != nil {
		return 0, err
	}
	y, err := parseJSONBText(b)
	if err != nil {
		return 0, err
	}
	// A scalar at the top is stored as an array of one element. It sorts before
	// a real array of the same length.
	xs, ys := x.kind < jsonbArray, y.kind < jsonbArray
	switch {
	case xs && y.kind == jsonbArray:
		return cmp.Or(cmp.Compare(1, len(y.arr)), -1), nil
	case x.kind == jsonbArray && ys:
		return cmp.Or(cmp.Compare(len(x.arr), 1), 1), nil
	}
	return jsonbCompareValues(x, y), nil
}

func jsonbCompareValues(a, b jsonbValue) int {
	// enum jbvType
	rank := map[jsonbKind]int{jsonbNull: 0, jsonbString: 1, jsonbNumber: 2, jsonbBool: 3, jsonbArray: 4, jsonbObject: 5}
	if a.kind != b.kind {
		return cmp.Compare(rank[a.kind], rank[b.kind])
	}
	switch a.kind {
	case jsonbString:
		return strings.Compare(a.str, b.str)
	case jsonbNumber:
		x, ok1 := new(big.Rat).SetString(a.num)
		y, ok2 := new(big.Rat).SetString(b.num)
		if !ok1 || !ok2 {
			return strings.Compare(a.num, b.num)
		}
		return x.Cmp(y)
	case jsonbBool:
		switch {
		case a.b == b.b:
			return 0
		case a.b:
			return 1
		}
		return -1
	case jsonbArray:
		if c := cmp.Compare(len(a.arr), len(b.arr)); c != 0 {
			return c
		}
		for i := range a.arr {
			if c := jsonbCompareValues(a.arr[i], b.arr[i]); c != 0 {
				return c
			}
		}
	case jsonbObject:
		x, y := canonicalJSONBObjectPairs(a.obj), canonicalJSONBObjectPairs(b.obj)
		if c := cmp.Compare(len(x), len(y)); c != 0 {
			return c
		}
		for i := range x {
			if c := cmp.Or(strings.Compare(x[i].key, y[i].key), jsonbCompareValues(x[i].val, y[i].val)); c != 0 {
				return c
			}
		}
	}
	return 0
}
