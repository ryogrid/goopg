package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// castArrayConstructor is transformTypeCast for ARRAY[...]::type[]: the elements are
// cast to the element type each, not brought to a common type before. It returns nil
// for another cast.
func castArrayConstructor(cat catalog.Catalog, x *parser.CastExpr, resolve func(parser.Expr) (Expr, error)) (Expr, error) {
	a, ok := x.Operand.(*parser.ArrayConstructorExpr)
	if !ok || len(a.Elements) == 0 || cat == nil {
		return nil, nil
	}
	typeName := castTypeName(cat, x.Type)
	c := parsefunc.NewCatalog(cat)
	target := c.TypeOID(catalog.Type{Name: typeName})
	arrayName, domain := typeName, false
	if !strings.HasSuffix(typeName, "[]") {
		var base uint32
		if base, domain = c.IsDomain(target); !domain || c.GetElementType(base) == 0 {
			return nil, nil
		}
		arrayName = c.GoopgTypeName(base)
	}
	elem, isArray := strings.CutSuffix(arrayName, "[]")
	if !isArray {
		return nil, nil // int2vector and the like
	}
	typmod := encodeTypmod(typeName, x.Typmods)
	out, err := arrayOfType(cat, a, elemWithTypmod(strings.TrimRight(elem, "[]"), typmod), typmod, resolve)
	if err != nil || !domain {
		return out, err
	}
	return resolveCast(cat, x.Pos(), out, typeName, 0)
}

// arrayOfType is transformArrayExpr with the element type of a cast.
func arrayOfType(cat catalog.Catalog, a *parser.ArrayConstructorExpr, elem string, typmod int64, resolve func(parser.Expr) (Expr, error)) (Expr, error) {
	args := make([]Expr, len(a.Elements))
	done := make([]bool, len(args))
	target := elem
	for i, e := range a.Elements {
		var err error
		if sub, ok := e.(*parser.ArrayConstructorExpr); ok {
			args[i], err = arrayOfType(cat, sub, elem, typmod, resolve)
			done[i], target = true, elem+"[]"
		} else if args[i], err = resolve(e); err == nil {
			if t := exprType(args[i]); t.IsArray || strings.HasSuffix(t.Name, "[]") {
				target = elem + "[]"
			}
		}
		if err != nil {
			return nil, err
		}
	}
	c := parsefunc.NewCatalog(cat)
	oid := c.TypeOID(catalog.Type{Name: target})
	for i, e := range args {
		if done[i] || typmod == 0 && oid != 0 && certainType(c, e) == oid {
			continue
		}
		if lit, ok := e.(*StringConst); ok && typmod == 0 && castTargetTakesStringLiteral(target) {
			args[i] = &TypedStringLit{pos: lit.Pos(), Type: target, Value: lit.Value}
			continue
		}
		var err error
		if args[i], err = resolveCast(cat, exprLocationPos(a.Elements[i]), e, target, typmod); err != nil {
			return nil, err
		}
		if t := paramTyper(cat); t != nil {
			deduceNode(t, args[i])
		}
	}
	return &FuncCall{pos: a.Pos(), Name: "array_construct", Args: args}, nil
}

// elemWithTypmod tells char(n) from "char", which has no length.
func elemWithTypmod(elem string, typmod int64) string {
	if typmod != 0 && (elem == "char" || elem == "character") {
		return "bpchar"
	}
	return elem
}

// castArrayTypmod is coerce_to_target_type for an array whose elements have a length or
// a precision: the array is converted first, and then its elements get theirs.
func castArrayTypmod(cat catalog.Catalog, pos int, operand Expr, elem string, typmod int64) (Expr, error) {
	base := elemWithTypmod(elem, typmod)
	in, err := resolveCast(cat, pos, operand, base+"[]", 0)
	if err != nil {
		return nil, err
	}
	if t := paramTyper(cat); t != nil {
		deduceNode(t, in)
	}
	if x, ok := in.(*CastExpr); ok {
		x.Explicit = false // hideInputCoercion
	}
	conv := &CastExpr{pos: pos, Operand: &CaseTestExpr{Type: catalog.Type{Name: base}}, TargetType: base, SourceType: base, Typmod: typmod, Explicit: true}
	return &CastExpr{pos: pos, Operand: in, TargetType: base + "[]", SourceType: base + "[]", Typmod: typmod, Explicit: true, Elem: conv}, nil
}

// IsArrayLength reports whether x only applies a length or a precision to the elements
// of an array (castArrayTypmod).
func (x *CastExpr) IsArrayLength() bool {
	return x.Elem != nil && x.Typmod != 0 && x.SourceType == x.TargetType
}

// spliceCastArray puts the elements of `op ANY (ARRAY[...]::type[])` into the list, as
// the parser does without a cast: each of them can be the key of an index.
func spliceCastArray(x *parser.InExpr, in *InExpr) *InExpr {
	if !x.Quantified || x.SplicedArray || len(x.List) != 1 || len(in.List) != 1 {
		return in
	}
	cast, ok := x.List[0].(*parser.CastExpr)
	if !ok {
		return in
	}
	if _, ok = cast.Operand.(*parser.ArrayConstructorExpr); !ok {
		return in
	}
	array, ok := in.List[0].(*FuncCall)
	if !ok || array.Name != "array_construct" || len(array.Args) == 0 {
		return in // the array of a domain
	}
	for _, e := range array.Args {
		if t := exprType(e); t.IsArray || strings.HasSuffix(t.Name, "[]") {
			return in
		}
	}
	in.List, in.SplicedArray = array.Args, true
	return in
}

// certainType is the type of e, or 0 if it is a guess.
func certainType(c *parsefunc.Catalog, e Expr) (oid uint32) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			oid = 0
		}
	}()
	t := argTyper{c}
	if !isTypeKnown(t, e) {
		return 0
	}
	return t.typeOf(e)
}
