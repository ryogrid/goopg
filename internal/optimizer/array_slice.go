package optimizer

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// SliceSteps splits a chain of subscripts such as a[1:2][3] into its base and its steps.
// ok is false if none of them is a slice. In a slice, a step with one subscript means the
// elements from 1 to it (transformContainerSubscripts).
func SliceSteps(x *parser.ArraySubscriptExpr) (base parser.Expr, steps []*parser.ArraySubscriptExpr, ok bool) {
	for cur := x; ; {
		steps = append([]*parser.ArraySubscriptExpr{cur}, steps...)
		ok = ok || cur.IsSlice
		inner, more := cur.Base.(*parser.ArraySubscriptExpr)
		if !more || cur.BaseParenthesized {
			base = cur.Base
			break
		}
		cur = inner
	}
	if !ok {
		return x, nil, false
	}
	return base, fullSlices(steps), true
}

func fullSlices(steps []*parser.ArraySubscriptExpr) []*parser.ArraySubscriptExpr {
	for i, st := range steps {
		if !st.IsSlice {
			c := *st
			c.Upper = st.Index
			c.Index = parser.NewIntegerConst(st.Pos(), 1)
			steps[i] = &c
		}
	}
	return steps
}

// typedNull gives an untyped NULL the type name.
func typedNull(e Expr, name string) Expr {
	if n, ok := e.(*NullConst); ok && n.Type.Name == "" {
		c := *n
		c.Type.Name = name
		return &c
	}
	return e
}

// SubscriptChain splits a chain of subscripts without a slice, such as a[1][2], into its
// base and the subscripts: they are one SubscriptingRef, which is NULL when their number
// is not that of the dimensions of the array.
func SubscriptChain(x *parser.ArraySubscriptExpr) (base parser.Expr, indexes []parser.Expr) {
	indexes = []parser.Expr{x.Index}
	for !x.BaseParenthesized {
		inner, ok := x.Base.(*parser.ArraySubscriptExpr)
		if !ok || inner.IsSlice {
			break
		}
		x = inner
		indexes = append([]parser.Expr{x.Index}, indexes...)
	}
	return x.Base, indexes
}

const maxDim = 6 // MAXDIM

// checkSubscripts refuses n subscripts of base as transformContainerSubscripts and
// array_subscript_transform do. A type that is not known passes.
func checkSubscripts(cat catalog.Catalog, base Expr, at parser.Expr, n int) error {
	for {
		cast, ok := at.(*parser.CastExpr)
		if !ok {
			break
		}
		at = cast.Operand // the position of a cast is that of its operand, if that is first
	}
	c := parsefunc.NewCatalog(cat)
	oid := typeOrZero(c, base)
	if oid == 0 || oid == parsefunc.UnknownOID || parsefunc.IsPolymorphic(oid) {
		return nil
	}
	t := c.Type(c.GetBaseType(oid))
	if t == nil {
		return nil
	}
	if t.Subscript == 0 || t.Subscript == '-' {
		return &PlanError{Pos: at.Pos(), Code: "42804",
			Message: fmt.Sprintf("cannot subscript type %s because it does not support subscripting", c.FormatTypeBE(t.OID))}
	}
	switch {
	case t.Subscript != 'r':
	case t.Name == "name", t.Name == "point", t.Name == "box", t.Name == "lseg", t.Name == "int2vector", t.Name == "oidvector":
	default:
		return &PlanError{Pos: at.Pos(), Code: "0A000", Message: fmt.Sprintf("subscripts of type %s are not supported", c.FormatTypeBE(t.OID))}
	}
	if t.Subscript == 'a' && n > maxDim {
		return &PlanError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", n, maxDim)}
	}
	return nil
}

// subscriptExpr plans a chain of subscripts; resolve plans the expressions in it.
func subscriptExpr(x *parser.ArraySubscriptExpr, cat catalog.Catalog, resolve func(parser.Expr) (Expr, error)) (Expr, error) {
	if baseExpr, steps, ok := SliceSteps(x); ok {
		base, err := resolve(baseExpr)
		if err != nil {
			return nil, err
		}
		c := parsefunc.NewCatalog(cat)
		if c.GetBaseType(typeOrZero(c, base)) == parsefunc.JSONBOID {
			at := steps[0].Upper
			if at == nil {
				at = steps[0].Index
			}
			if at == nil {
				at = baseExpr
			}
			return nil, &PlanError{Pos: at.Pos(), Code: "42804", Message: "jsonb subscript does not support slices"}
		}
		if t := c.Type(c.GetBaseType(typeOrZero(c, base))); t != nil && t.Subscript == 'h' {
			return nil, errHstoreOneSubscript()
		}
		if err := checkSubscripts(cat, base, baseExpr, len(steps)); err != nil {
			return nil, err
		}
		args := []Expr{base}
		for _, st := range steps {
			for _, b := range []parser.Expr{st.Index, st.Upper} {
				var bound Expr = &NullConst{pos: x.Pos()} // left out
				if b != nil {
					if bound, err = resolve(b); err != nil {
						return nil, err
					}
					bound = typedNull(bound, "int4")
				}
				args = append(args, bound)
			}
		}
		t := typeNameWithArray(exprType(base))
		switch t { // transformContainerType
		case "int2vector":
			t = "int2[]"
		case "oidvector":
			t = "oid[]"
		}
		return &FuncCall{pos: x.Pos(), Name: "array_slice", Args: args, ReturnType: t}, nil
	}
	// expr[index] — array element access. Convert to array_subscript(base, index)
	// so the executor can handle it without a new plan node type. M0097-0003.
	baseExpr, idxExprs := SubscriptChain(x)
	base, err := resolve(baseExpr)
	if err != nil {
		return nil, err
	}
	c := parsefunc.NewCatalog(cat)
	container := c.Type(c.GetBaseType(typeOrZero(c, base)))
	if container != nil && container.OID == parsefunc.JSONBOID {
		return jsonbSubscript(x, c, base, idxExprs, resolve)
	}
	if container != nil && container.Subscript == 'h' {
		if len(idxExprs) != 1 {
			return nil, errHstoreOneSubscript()
		}
		idx, err := resolve(idxExprs[0])
		if err == nil {
			idx, err = hstoreSubscript(c, idx, cat)
		}
		if err != nil {
			return nil, err
		}
		return &FuncCall{pos: x.Pos(), Name: HstoreFetchFunc, Args: []Expr{base, idx}, ReturnType: "text"}, nil
	}
	if err := checkSubscripts(cat, base, baseExpr, len(idxExprs)); err != nil {
		return nil, err
	}
	args := []Expr{base}
	for _, ie := range idxExprs {
		idx, err := resolve(ie)
		if err != nil {
			return nil, err
		}
		args = append(args, idx)
	}
	sub := &FuncCall{pos: x.Pos(), Name: "array_subscript", Args: args}
	// Stamp the element type the exprType arm already computes. The executor
	// cannot call exprType (planner-internal) and was inferring the element's
	// Datum kind from the element TEXT alone, so every element whose kind is
	// neither int nor text came back KindString and compared lexicographically
	// — `c[1] = c[2]` over ARRAY['1 mon','30 days']::interval[] answered f
	// where PG answers t. ReturnType is exprType's own override arm, so
	// stamping the value it would have returned leaves inference unchanged.
	// M0119-0006.
	if et := exprType(sub); et.Name != "" {
		sub.ReturnType = et.Name
		if (et.Name == "char" || et.Name == "character") && len(et.Args) > 0 {
			sub.ReturnType = "bpchar"
		}
	}
	if container != nil && container.Subscript == 'a' && container.OID != typeOrZero(c, base) { // a domain
		sub.ReturnType = c.GoopgTypeName(container.Elem)
	}
	return sub, nil
}

// jsonbSubscriptType is the type that a subscript of jsonb of type t is coerced to.
func jsonbSubscriptType(c *parsefunc.Catalog, t uint32, pos int) (string, error) {
	if t == 0 || t == parsefunc.UnknownOID {
		return "text", nil
	}
	toInt := c.CanCoerceType([]uint32{t}, []uint32{parsefunc.Int4OID}, parsefunc.CoerceImplicit)
	toText := c.CanCoerceType([]uint32{t}, []uint32{parsefunc.TextOID}, parsefunc.CoerceImplicit)
	if toInt == toText {
		hint := "jsonb subscript must be coercible to either integer or text."
		if toInt {
			hint = "jsonb subscript must be coercible to only one type, integer or text."
		}
		return "", &PlanError{Pos: pos, Code: "42804", Message: fmt.Sprintf("subscript type %s is not supported", c.FormatTypeBE(t)), Hint: hint}
	}
	if toInt {
		return "int4", nil
	}
	return "text", nil
}

// JSONBSubscriptType is jsonbSubscriptType.
func JSONBSubscriptType(c *parsefunc.Catalog, t uint32) (string, error) {
	return jsonbSubscriptType(c, t, 0)
}

// The subscripts of hstore (hstore_subs.c).
const (
	HstoreFetchFunc  = "hstore_subscript"
	HstoreAssignFunc = "hstore_assign_subscript"
)

func errHstoreOneSubscript() error {
	return &PlanError{Code: "0A000", Message: "hstore allows only one subscript"}
}

// hstoreSubscript coerces a subscript of hstore.
func hstoreSubscript(c *parsefunc.Catalog, e Expr, cat catalog.Catalog) (Expr, error) {
	t := typeOrZero(c, e)
	if t == parsefunc.TextOID {
		return e, nil
	}
	if t != 0 && t != parsefunc.UnknownOID && !c.CanCoerceType([]uint32{t}, []uint32{parsefunc.TextOID}, parsefunc.CoerceAssignment) {
		return nil, &PlanError{Pos: exprStartPos(e), Code: "42804", Message: "hstore subscript must have type text"}
	}
	return (&assigner{cat: cat, tbl: &catalog.Table{}, c: c}).assignTo(&catalog.Column{Type: catalog.Type{Name: "text"}}, e, 0, true)
}

// JSONBFetchFunc is jsonb_subscript_fetch: the element at a path of integers and texts.
const JSONBFetchFunc = "jsonb_subscript"

// jsonbSubscript is jsonb_subscript_transform.
func jsonbSubscript(x *parser.ArraySubscriptExpr, c *parsefunc.Catalog, base Expr, indexes []parser.Expr, resolve func(parser.Expr) (Expr, error)) (Expr, error) {
	idx := make([]Expr, len(indexes))
	for i, ie := range indexes {
		var err error
		if idx[i], err = resolve(ie); err != nil {
			return nil, err
		}
	}
	return newJSONBSubscript(c, x.Pos(), base, idx)
}

// NewJSONBSubscript is the element of base, a jsonb value, at idx.
func NewJSONBSubscript(cat catalog.Catalog, pos int, base Expr, idx []Expr) (Expr, error) {
	return newJSONBSubscript(parsefunc.NewCatalog(cat), pos, base, idx)
}

func newJSONBSubscript(c *parsefunc.Catalog, pos int, base Expr, indexes []Expr) (Expr, error) {
	args := []Expr{base}
	for _, idx := range indexes {
		t := typeOrZero(c, idx)
		to, err := jsonbSubscriptType(c, t, exprStartPos(idx))
		if err != nil {
			return nil, err
		}
		if _, literal := idx.(*StringConst); to == "text" && t != parsefunc.TextOID && !literal {
			idx = &CastExpr{pos: exprStartPos(idx), Operand: idx, TargetType: "text", SourceType: exprType(idx).Name}
		}
		args = append(args, idx)
	}
	return &FuncCall{pos: pos, Name: JSONBFetchFunc, Args: args, ReturnType: "jsonb"}, nil
}
