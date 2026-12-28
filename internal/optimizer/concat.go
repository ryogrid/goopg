package optimizer

import (
	"errors"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// ConcatFunction is the function behind a `||`. The values cannot tell it: jsonb, json,
// arrays, ranges and text searches are all held as texts.
type ConcatFunction uint8

const (
	ConcatUnresolved ConcatFunction = iota // an operand has a type that nobody knows
	ConcatText                             // textcat
	ConcatTextAny                          // textanycat
	ConcatAnyText                          // anytextcat
	ConcatBytea                            // byteacat
	ConcatJSONB                            // jsonb_concat
	ConcatArrays                           // array_cat
	ConcatAppend                           // array_append
	ConcatPrepend                          // array_prepend
	ConcatTSVector                         // tsvector_concat
)

// concatFunctions has the pg_proc OIDs. bitcat and those of the text search are calls.
var concatFunctions = map[uint32]ConcatFunction{
	1258: ConcatText, 2003: ConcatTextAny, 2004: ConcatAnyText, 2011: ConcatBytea,
	3301: ConcatJSONB, 383: ConcatArrays, 378: ConcatAppend, 379: ConcatPrepend,
	3625: ConcatTSVector,
}

// concatByName has those that are called as an operator (operatorOf).
var concatByName = map[string]ConcatFunction{
	"textcat": ConcatText, "byteacat": ConcatBytea, "jsonb_concat": ConcatJSONB, "tsvector_concat": ConcatTSVector,
}

const bitcatProc = 1679

// ResolveConcat is resolveConcat for an expression of PL/pgSQL.
func ResolveConcat(cat catalog.Catalog, pos int, l, r Expr) (Expr, error) {
	if plainText(l) && plainText(r) {
		return &BinaryOp{pos: pos, Op: parser.OpConcat, Left: l, Right: r, ResultType: "text", Concat: ConcatText}, nil
	}
	return resolveConcat(cat, pos, markUntyped(l), markUntyped(r))
}

// markUntyped marks a literal that has no type; there the type is empty.
func markUntyped(e Expr) Expr {
	if s := openLiteral(e); s != nil {
		c := *s
		c.Type.Name = UnknownTypeName
		return &c
	}
	if n, ok := e.(*NullConst); ok && n.Type.Name == "" {
		return &NullConst{pos: n.pos, Type: catalog.Type{Name: UnknownTypeName}}
	}
	return e
}

// plainText reports an operand that is a text or a literal beyond doubt.
func plainText(e Expr) bool {
	if c, ok := e.(*ColumnRef); ok {
		return !c.Type.IsArray && (c.Type.Name == "text" || c.Type.Name == "varchar") && c.DomainTypeOID == 0
	}
	if b, ok := e.(*BinaryOp); ok {
		return b.Concat == ConcatText || b.Concat == ConcatTextAny || b.Concat == ConcatAnyText
	}
	return openLiteral(e) != nil
}

// resolveConcat makes the node of `l || r` with the operator that parse_oper.c selects
// for the types of the operands, and nil if a type is not known.
func resolveConcat(cat catalog.Catalog, pos int, l, r Expr) (e Expr, err error) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			e, err = nil, nil
		}
	}()
	t := newLiteralTyper(cat)
	args := t.args([]Expr{l, r})
	for i, a := range []Expr{l, r} {
		if args[i].Type == parsefunc.UnknownOID && !isUntypedLiteral(a) {
			return nil, nil // a parameter without a type yet
		}
	}
	o, err := t.c.ResolveOperator(parser.OperatorName{Name: "||"}, args)
	if err != nil {
		var pe *parsefunc.Error
		if errors.As(err, &pe) && pe.Code == "0A000" {
			return nil, nil
		}
		return nil, analysisError(pos, err)
	}
	if !o.Builtin { // the text search
		res, err := ResolveOperator(cat, pos, parser.OperatorName{Name: "||"}, []Expr{l, r})
		if err != nil {
			return nil, err
		}
		return operatorFuncCall(cat, pos, res, []Expr{l, r})
	}
	f := concatFunctions[o.Code]
	if f == ConcatUnresolved && o.Code != bitcatProc {
		return nil, nil
	}
	in := [2]Expr{t.withType(overBaseType(cat, l), args[0].Type), t.withType(overBaseType(cat, r), args[1].Type)}
	for i, declared := range [2]uint32{o.Left, o.Right} {
		if parsefunc.IsPolymorphic(declared) || declared == parsefunc.TextOID {
			continue
		}
		if err := t.coerce(&in[i], declared); err != nil {
			return nil, err
		}
		if n, ok := in[i].(*NullConst); ok && isUntypedLiteral(n) {
			in[i] = &NullConst{pos: n.pos, Type: catalog.Type{Name: t.c.GoopgTypeName(declared)}}
		}
	}
	if f == ConcatUnresolved {
		return &FuncCall{pos: pos, Name: "bitcat", Args: in[:], ReturnType: "varbit", Operator: "||"}, nil
	}
	// The executor converts a value to the text of its type.
	for i, any := range [2]bool{f == ConcatAnyText, f == ConcatTextAny} {
		if _, ok := ExprResultType(in[i]); any && !ok {
			in[i] = &CastExpr{pos: in[i].Pos(), Operand: in[i], TargetType: "text", SourceType: t.c.GoopgTypeName(args[i].Type)}
		}
	}
	array := ""
	if f == ConcatArrays || f == ConcatAppend || f == ConcatPrepend {
		types := []uint32{t.c.GetBaseType(args[0].Type), t.c.GetBaseType(args[1].Type)}
		result := t.c.EnforceGenericTypeConsistency(types, []uint32{o.Left, o.Right}, o.Result)
		if elem := t.c.GetElementType(result); elem == parsefunc.TextOID || elem == catalog.OIDVarChar {
			for i, typ := range types { // a text has no padding
				if name := map[bool]string{typ == parsefunc.BpcharOID: "text", t.c.GetElementType(typ) == parsefunc.BpcharOID: "text[]"}[true]; name != "" {
					in[i] = &CastExpr{pos: in[i].Pos(), Operand: in[i], TargetType: name, SourceType: exprType(in[i]).Name}
				}
			}
		}
		array = t.c.GoopgTypeName(result)
	}
	in[0], in[1] = coerceConcatOperands(in[0], in[1])
	b := &BinaryOp{pos: pos, Op: parser.OpConcat, Left: in[0], Right: in[1], Concat: f}
	switch f {
	case ConcatText, ConcatTextAny, ConcatAnyText:
		b.ResultType = "text"
	case ConcatBytea:
		b.ResultType = "bytea"
	case ConcatJSONB:
		b.ResultType = "jsonb"
	case ConcatTSVector:
		b.ResultType = "tsvector"
	default:
		if have := t.named(exprType(b)); have != t.c.TypeOID(catalog.Type{Name: array}) {
			b.ResultType = array
		}
	}
	return b, nil
}

// withType notes the type of a call of a built-in function that exprType does not know
// or takes for a text.
func (t literalTyper) withType(e Expr, oid uint32) Expr {
	fc, ok := e.(*FuncCall)
	if !ok || fc.ReturnType != "" || fc.ResultType != "" || fc.Math != nil || t.c.GetBaseType(oid) != oid {
		return e
	}
	if fc.Variadic && t.expr(fc) == 0 {
		return e
	}
	have, ok := ExprResultType(fc)
	if ok && t.named(have) == oid && t.named(exprType(fc)) == oid {
		return e
	}
	c := *fc
	if c.ResultType = t.c.GoopgTypeName(oid); c.ResultType == "" {
		return e
	}
	return &c
}

// concatType is the type that resolveConcat has noted.
func (x *BinaryOp) concatType() (catalog.Type, bool) {
	if x.Concat == ConcatUnresolved || x.ResultType == "" {
		return catalog.Type{}, false
	}
	return typeOfName(x.ResultType), true
}

func typeOfName(name string) catalog.Type {
	name, array := strings.CutSuffix(name, "[]")
	return catalog.Type{Name: name, IsArray: array}
}
