package optimizer

import (
	"cmp"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// statTypeName is the type by which the values in the statistics of a column are
// compared: "int4[]" for an array, whose Type.Name is that of the elements.
func statTypeName(t catalog.Type) string {
	if t.IsArray && !strings.HasSuffix(t.Name, "[]") {
		return t.Name + "[]"
	}
	return t.Name
}

// arrayCastLiteral reads a string literal cast to an array type, which is a
// Const in PostgreSQL.
func arrayCastLiteral(e Expr) (*StringConst, bool) {
	c, ok := e.(*CastExpr)
	if !ok || !strings.HasSuffix(c.TargetType, "[]") {
		return nil, false
	}
	s, ok := c.Operand.(*StringConst)
	return s, ok
}

// arrayStatCmp is array_cmp for two values in text form: the elements decide, then
// their number, the number of dimensions and the dimensions.
func arrayStatCmp(a, b, typeName string) int {
	elem := strings.TrimSuffix(typeName, "[]")
	delim := array.ElemDelim(elem)
	x, errX := array.Parse(a, delim)
	y, errY := array.Parse(b, delim)
	if errX != nil || errY != nil {
		return strings.Compare(a, b)
	}
	for i := range min(len(x.Elems), len(y.Elems)) {
		p, q := x.Elems[i], y.Elems[i]
		switch {
		case p.Null && q.Null:
			continue
		case p.Null: // NULL is above every value
			return 1
		case q.Null:
			return -1
		}
		if c := histCmp(p.Text, q.Text, elem); c != 0 {
			return c
		}
	}
	if c := cmp.Or(cmp.Compare(len(x.Elems), len(y.Elems)), cmp.Compare(len(x.Dims), len(y.Dims))); c != 0 {
		return c
	}
	for i := range x.Dims {
		if c := cmp.Compare(x.Dims[i], y.Dims[i]); c != 0 {
			return c
		}
	}
	for i := range x.Lower {
		if c := cmp.Compare(x.Lower[i], y.Lower[i]); c != 0 {
			return c
		}
	}
	return 0
}
