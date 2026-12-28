package executor

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// saopArrayElems is the element list of a ScalarArrayOp probe on col. For
// `col = ANY ($1)` it takes the value of the array apart, as
// _bt_preprocess_array_keys does; a NULL array has no elements to match.
func (ctx *Context) saopArrayElems(col catalog.Column, keys []optimizer.Expr, outerSlot SlotView) ([]optimizer.Expr, error) {
	if col.Type.IsArray || !optimizer.SAOPArrayKey(keys) {
		return keys, nil
	}
	key := keys[0]
	if p, isParam := key.(*optimizer.ParamRef); isParam {
		// The parameter may have come without a type.
		key = &optimizer.CastExpr{Operand: p, TargetType: valueTypeName(catalog.Type{Name: p.Type.Name, Args: p.Type.Args, IsArray: true})}
	}
	v, err := evalExprSlot(key, outerSlot, ctx)
	if err != nil || v.IsNull() {
		return nil, err
	}
	arr, ok := parseMDArrayText(v.StringValue(), ',')
	if !ok {
		return nil, &ExecError{Code: "22P02", Pos: key.Pos(), Message: fmt.Sprintf("malformed array literal: \"%s\"", v.StringValue())}
	}
	typ := catalog.TypeNameToOID(col.Type.Name)
	out := make([]optimizer.Expr, 0, len(arr.elems))
	for _, el := range arr.elems {
		if !el.Quoted && strings.EqualFold(el.Text, "NULL") {
			continue // matches nothing
		}
		switch typ {
		case catalog.OIDInt2, catalog.OIDInt4, catalog.OIDInt8:
			n, err := strconv.ParseInt(el.Text, 10, 64)
			if err != nil {
				return nil, &ExecError{Code: "22P02", Pos: key.Pos(), Message: fmt.Sprintf("invalid input syntax for type %s: \"%s\"", col.Type.Name, el.Text)}
			}
			out = append(out, &optimizer.IntegerConst{Value: n})
		case catalog.OIDText, catalog.OIDVarChar:
			out = append(out, &optimizer.StringConst{Value: el.Text})
		default:
			out = append(out, &optimizer.CastExpr{Operand: &optimizer.StringConst{Value: el.Text}, TargetType: col.Type.Name})
		}
	}
	return out, nil
}
