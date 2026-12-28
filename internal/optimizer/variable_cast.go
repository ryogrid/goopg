package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// VariableCast is the cast of get_cast_hashentry between two built-in types: the
// expression that converts a value of type from, a CaseTestExpr in it, for a variable of
// type to. It is nil if there is nothing to convert. viaIO is true if no cast exists: then
// the output function and the input function convert the value. ok is false for other types.
func VariableCast(cat catalog.Catalog, from, to catalog.Type) (e Expr, viaIO, ok bool, err error) {
	for _, t := range []catalog.Type{from, to} {
		if t.Name == "" || t.Name == "record" || t.Name == UnknownTypeName || !parsefunc.IsBuiltinType(parsefunc.BuiltinTypeName(strings.TrimSuffix(t.Name, "[]"))) {
			return nil, false, false, nil
		}
	}
	a := newAssigner(cat, &catalog.Table{})
	src, dst := a.c.TypeOID(from), a.c.TypeOID(to)
	if src == 0 || dst == 0 {
		return nil, false, false, nil
	}
	if src != dst && !a.c.CanCoerceType([]uint32{src}, []uint32{dst}, parsefunc.CoerceAssignment) {
		return nil, true, true, nil
	}
	value := &CaseTestExpr{Type: from}
	e, err = a.assignTo(&catalog.Column{Type: to}, value, src, true)
	if err != nil || a.gaveUp {
		return nil, false, false, err
	}
	if e == Expr(value) {
		e = nil
	}
	return e, false, true, nil
}
