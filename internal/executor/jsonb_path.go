package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/optimizer"
)

// jsonbPathOp is what setPath does with the element at the path (JB_PATH_*).
type jsonbPathOp int

const (
	jsonbReplace jsonbPathOp = 1 << iota
	jsonbCreate
	jsonbInsertBefore
	jsonbInsertAfter
	jsonbFillGaps // of a subscript: make the containers and elements that are missing

	jsonbCreateOrInsert = jsonbCreate | jsonbInsertBefore | jsonbInsertAfter
)

func jsonbSet(args []Datum) (Datum, error) {
	op := jsonbReplace
	if args[3].BoolValue() {
		op = jsonbCreate
	}
	return jsonbSetPath(args, op)
}

func jsonbInsert(args []Datum) (Datum, error) {
	op := jsonbInsertBefore
	if args[3].BoolValue() {
		op = jsonbInsertAfter
	}
	return jsonbSetPath(args, op)
}

func jsonbSetPath(args []Datum, op jsonbPathOp) (Datum, error) {
	val, err := parseJSONBText(args[2].StringValue())
	if err != nil {
		return NullDatum, err
	}
	path, nulls, err := oneDimTextArray(args[1])
	if err != nil {
		return NullDatum, err
	}
	v, err := parseJSONBText(args[0].StringValue())
	if err != nil {
		return NullDatum, err
	}
	if v.kind != jsonbArray && v.kind != jsonbObject {
		return NullDatum, &ExecError{Code: "22023", Message: "cannot set path in scalar"}
	}
	if len(path) == 0 || op == jsonbReplace && len(v.arr)+len(v.obj) == 0 {
		return args[0], nil
	}
	if err := setPath(&v, path, nulls, 0, val, op); err != nil {
		return NullDatum, err
	}
	return jsonbResult(v)
}

func pathIndex(elem string) (int, bool) {
	i, used, overflow := strtol(elem)
	return int(i), used != 0 && used == len(elem) && !overflow && i == int64(int32(i))
}

// setPath is setPath of jsonfuncs.c, without the deletion.
func setPath(v *jsonbValue, path []string, nulls []bool, level int, val jsonbValue, op jsonbPathOp) error {
	if nulls != nil && nulls[level] {
		return &ExecError{Code: "22004", Message: "path element at position " + itoa(level+1) + " is null"}
	}
	last := level == len(path)-1
	switch v.kind {
	case jsonbObject:
		key := path[level]
		i := slices.IndexFunc(v.obj, func(m jsonbMember) bool { return m.key == key })
		switch {
		case i >= 0 && !last:
			return setPath(&v.obj[i].val, path, nulls, level+1, val, op)
		case i >= 0:
			if op&(jsonbInsertBefore|jsonbInsertAfter) != 0 {
				return &ExecError{Code: "22023", Message: "cannot replace existing key",
					Hint: "Try using the function jsonb_set to replace key value."}
			}
			v.obj[i].val = val
		case last && op&jsonbCreateOrInsert != 0:
			v.obj = append(v.obj, jsonbMember{key: key, val: val})
		case !last && op&jsonbFillGaps != 0:
			v.obj = append(v.obj, jsonbMember{key: key, val: newPath(path[level+1:], val)})
		}
	case jsonbArray:
		i, ok := pathIndex(path[level])
		if !ok {
			return &ExecError{Code: "22P02", Message: "path element at position " + itoa(level+1) + ` is not an integer: "` + path[level] + `"`}
		}
		n, first := len(v.arr), false
		switch {
		case i < -n && op&jsonbFillGaps != 0:
			return &ExecError{Code: "22023", Message: "path element at position " + itoa(level+1) + " is out of range: " + itoa(i)}
		case i < -n:
			first = true
		case i < 0:
			i += n
		}
		switch {
		case !first && i < n && !last:
			return setPath(&v.arr[i], path, nulls, level+1, val, op)
		case !first && i < n && op&jsonbInsertBefore != 0:
			v.arr = slices.Insert(v.arr, i, val)
		case !first && i < n && op&jsonbInsertAfter != 0:
			v.arr = slices.Insert(v.arr, i+1, val)
		case !first && i < n:
			v.arr[i] = val
		case last && op&jsonbCreateOrInsert != 0 && first:
			v.arr = slices.Insert(v.arr, 0, val)
		case last && op&jsonbCreateOrInsert != 0:
			if op&jsonbFillGaps != 0 {
				v.arr = appendNulls(v.arr, i-n)
			}
			v.arr = append(v.arr, val)
		case !last && op&jsonbFillGaps != 0:
			v.arr = append(appendNulls(v.arr, i-n), newPath(path[level+1:], val))
		}
	default:
		if op&jsonbFillGaps != 0 {
			return &ExecError{Code: "22023", Message: "cannot replace existing key",
				Detail: "The path assumes key is a composite object, but it is a scalar value."}
		}
	}
	return nil
}

func appendNulls(a []jsonbValue, n int) []jsonbValue {
	for ; n > 0; n-- {
		a = append(a, jsonbValue{kind: jsonbNull})
	}
	return a
}

// newPath makes the containers for val at path (push_path).
func newPath(path []string, val jsonbValue) jsonbValue {
	for _, elem := range slices.Backward(path) {
		if i, ok := pathIndex(elem); ok {
			val = jsonbValue{kind: jsonbArray, arr: append(appendNulls(nil, i), val)}
		} else {
			val = jsonbValue{kind: jsonbObject, obj: []jsonbMember{{key: elem, val: val}}}
		}
	}
	return val
}

// evalJSONBAssign is jsonb_subscript_assign.
func evalJSONBAssign(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	base, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	v := jsonbValue{kind: jsonbObject}
	var path []string
	for i, a := range x.Args[2:] {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return NullDatum, err
		}
		if d.IsNull() {
			return NullDatum, &ExecError{Code: "22004", Message: "jsonb subscript in assignment must not be null"}
		}
		if i == 0 && d.Kind == KindInt {
			v.kind = jsonbArray
		}
		path = append(path, d.Format())
	}
	d, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil {
		return NullDatum, err
	}
	val := jsonbValue{kind: jsonbNull}
	if !d.IsNull() {
		if val, err = parseJSONBText(d.StringValue()); err != nil {
			return NullDatum, err
		}
	}
	if !base.IsNull() {
		if v, err = parseJSONBText(base.StringValue()); err != nil {
			return NullDatum, err
		}
	}
	if err := setPath(&v, path, nil, 0, val, jsonbCreate|jsonbFillGaps); err != nil {
		return NullDatum, err
	}
	return jsonbResult(v)
}
