package executor

import (
	"encoding/binary"
	"fmt"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
)

// The btree key of jsonb (jsonb_ops): bytes that sort as jsonbCompare does,
// which is compareJsonbContainers. Like interval's, the key is not turned back
// into the value: 1.0 and 1.00 are equal and have one key.

// jsonbKeyRank is enum jbvType, plus one.
var jsonbKeyRank = map[jsonbKind]byte{jsonbNull: 1, jsonbString: 2, jsonbNumber: 3, jsonbBool: 4, jsonbArray: 5, jsonbObject: 6}

func encodeJSONBBTreeKey(v Datum, col *catalog.Column, pos int) ([]byte, *ExecError) {
	if v.Kind != KindString {
		return nil, &ExecError{Code: "42804", Pos: pos, Message: fmt.Sprintf("column %q is not jsonb at runtime", col.Name)}
	}
	j, err := parseJSONBText(v.StringValue())
	if err != nil {
		return nil, keyExecError(err, pos)
	}
	if j.kind == jsonbArray || j.kind == jsonbObject {
		return appendJSONBBTreeKey(nil, j, true)
	}
	// A scalar at the top is an array of one element, which sorts before a real
	// array of that length.
	return appendJSONBBTreeKey([]byte{jsonbKeyRank[jsonbArray], 0, 0, 0, 1, 0}, j, false)
}

func appendJSONBBTreeKey(b []byte, j jsonbValue, top bool) (_ []byte, encErr *ExecError) {
	b = append(b, jsonbKeyRank[j.kind])
	switch j.kind {
	case jsonbString:
		return append(b, nbtree.EncodeVarchar([]byte(j.str))...), nil
	case jsonbNumber:
		n := tryParseStringAs(KindNumeric, j.num)
		if n.Kind != KindNumeric {
			return nil, &ExecError{Code: "22P02", Pos: -1, Message: fmt.Sprintf("invalid input syntax for type numeric: \"%s\"", j.num)}
		}
		return append(b, nbtree.EncodeNumericKey(numericMant(n), n.Scale)...), nil
	case jsonbBool:
		if j.b {
			return append(b, 1), nil
		}
		return append(b, 0), nil
	case jsonbArray:
		b = binary.BigEndian.AppendUint32(b, uint32(len(j.arr)))
		if top {
			b = append(b, 1)
		}
		for _, e := range j.arr {
			if b, encErr = appendJSONBBTreeKey(b, e, false); encErr != nil {
				return nil, encErr
			}
		}
	case jsonbObject:
		pairs := canonicalJSONBObjectPairs(j.obj)
		b = binary.BigEndian.AppendUint32(b, uint32(len(pairs)))
		for _, p := range pairs {
			b = append(b, nbtree.EncodeVarchar([]byte(p.key))...)
			if b, encErr = appendJSONBBTreeKey(b, p.val, false); encErr != nil {
				return nil, encErr
			}
		}
	}
	return b, nil
}
