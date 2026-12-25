package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// RangeOperandType is the range type of an operand of a range operator, or "".
func RangeOperandType(cat catalog.Catalog, e Expr) string {
	t := exprType(e)
	if t.IsArray {
		return ""
	}
	name, _ := rangeAndSubtype(cat, t.Name)
	return name
}

// rangeAndSubtype is a range type and its subtype, "" for another type.
func rangeAndSubtype(cat catalog.Catalog, name string) (rng, subtype string) {
	if n := commonTypeCanonical(name); builtinRangeSubtypes[n] != "" {
		return n, builtinRangeSubtypes[n]
	}
	if cat != nil && catalog.TypeNameToOID(name) == catalog.OIDText && name != "text" {
		if rt, ok := cat.LookupRangeType(name); ok {
			return name, rt.SubtypeName
		}
	}
	return "", ""
}

// rangeOpCall resolves an operator with a range operand to its pg_operator
// function (rangetypes.c), by static type as oper() does. An untyped literal
// beside a range takes the range's type, which is how PG resolves
// `r && '[1,5)'`.
func rangeOpCall(cat catalog.Catalog, pos int, op parser.OpCode, l, r Expr) (Expr, bool, error) {
	if err := checkRangeOperator(cat, pos, op, l, r); err != nil {
		return nil, false, err
	}
	e, ok := rangeOperatorCall(cat, pos, op, l, r)
	return e, ok, nil
}

// checkRangeOperator refuses operands of different types: the functions of ranges are
// polymorphic, and so nothing is converted.
func checkRangeOperator(cat catalog.Catalog, pos int, op parser.OpCode, l, r Expr) error {
	if cat == nil {
		return nil
	}
	for _, e := range []*Expr{&l, &r} { // what overBaseType did
		if c, ok := (*e).(*CastExpr); ok && !c.Explicit && c.SourceType != "" {
			if _, ok := cat.LookupDomain(c.SourceType); ok {
				*e = c.Operand
			}
		}
	}
	for i, e := range []Expr{l, r} {
		rng, subtype := rangeAndSubtype(cat, exprType(e).Name)
		if rng == "" || exprType(e).IsArray {
			continue
		}
		other := []Expr{r, l}[i]
		if d, ok := cat.LookupDomain(subtype); ok {
			// A column of a subquery has lost the domain that it is of.
			if c, ok := other.(*ColumnRef); ok && c.DomainTypeOID == 0 && c.Type.Name == d.Base.Name {
				return nil
			}
		}
		_, err := ResolveOperator(cat, pos, parser.OperatorName{Name: op.String()}, []Expr{l, r})
		if pe, ok := err.(*PlanError); ok && pe.Code == "0A000" {
			return nil // a type of goopg's that says nothing
		}
		return err
	}
	return nil
}

func rangeOperatorCall(cat catalog.Catalog, pos int, op parser.OpCode, l, r Expr) (Expr, bool) {
	lt, rt := RangeOperandType(cat, l), RangeOperandType(cat, r)
	if lt == "" && rt == "" {
		return nil, false
	}
	literal := func(e Expr, typ string) Expr {
		if sc, ok := e.(*StringConst); ok {
			// Explicit: parse analysis turns it into a Const of the range type,
			// which EXPLAIN prints with its type label.
			return &CastExpr{pos: sc.Pos(), Operand: sc, TargetType: typ, SourceType: "unknown", Explicit: true}
		}
		return e
	}
	_, lUntyped := l.(*StringConst)
	_, rUntyped := r.(*StringConst)
	if lt != "" && rUntyped {
		r, rt = literal(r, lt), lt
	} else if rt != "" && lUntyped {
		l, lt = literal(l, rt), rt
	}
	both := lt != "" && rt != ""
	fn, ret := "", "bool"
	switch op {
	case parser.OpContains:
		if lt == "" {
			return nil, false
		}
		fn = "range_contains_elem"
		if both {
			fn = "range_contains"
		}
	case parser.OpContainedBy:
		if rt == "" {
			return nil, false
		}
		fn = "elem_contained_by_range"
		if both {
			fn = "range_contained_by"
		}
	case parser.OpOverlap, parser.OpBitShiftLeft, parser.OpBitShiftRight, parser.OpOverLeft,
		parser.OpOverRight, parser.OpAdjacent, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		// = and <> stay ordinary operators: the canonical text already
		// compares equal for the discrete types, and joins key on them.
		if !both {
			return nil, false
		}
		fn = map[parser.OpCode]string{
			parser.OpOverlap: "range_overlaps", parser.OpBitShiftLeft: "range_before",
			parser.OpBitShiftRight: "range_after", parser.OpOverLeft: "range_overleft",
			parser.OpOverRight: "range_overright", parser.OpAdjacent: "range_adjacent",
			parser.OpLt: "range_lt",
			parser.OpLe: "range_le", parser.OpGt: "range_gt", parser.OpGe: "range_ge",
		}[op]
	case parser.OpAdd, parser.OpMul, parser.OpSub:
		if !both {
			return nil, false
		}
		fn = map[parser.OpCode]string{parser.OpAdd: "range_union", parser.OpMul: "range_intersect",
			parser.OpSub: "range_minus"}[op]
		ret = lt
	default:
		return nil, false
	}
	// The range type rides in the name: constant folding can turn a range
	// operand into an untyped string, and the executor needs the subtype.
	typ := lt
	if typ == "" {
		typ = rt
	}
	return &FuncCall{pos: pos, Name: fn + RangeOpTypeSep + typ, Args: []Expr{l, r}, ReturnType: ret, Operator: op.String()}, true
}

// builtinRangeSubtypes are the range types of pg_range.dat.
var builtinRangeSubtypes = map[string]string{
	"int4range": "int4", "int8range": "int8", "numrange": "numeric",
	"daterange": "date", "tsrange": "timestamp", "tstzrange": "timestamptz",
}

// rangeFunctionCall resolves the functions of ranges that goopg evaluates by the type
// of the range: lower and upper are range_lower and range_upper, whose result has the
// subtype.
func rangeFunctionCall(fc *FuncCall, cat catalog.Catalog) {
	name := strings.ToLower(strings.TrimPrefix(fc.Name, "pg_catalog."))
	want := 1
	switch name {
	case "lower", "upper", "isempty", "lower_inc", "upper_inc", "lower_inf", "upper_inf":
	case "range_merge":
		want = 2
	default:
		return
	}
	if len(fc.Args) != want {
		return
	}
	rng, subtype, literal := "", "", -1
	for i, a := range fc.Args {
		if sc, ok := a.(*StringConst); ok && sc.IsUntyped() {
			literal = i
			continue
		}
		t := exprType(a)
		if t.IsArray {
			return
		}
		r, s := rangeAndSubtype(cat, t.Name)
		if s == "" || rng != "" && r != rng {
			return
		}
		rng, subtype = r, s
	}
	if rng == "" {
		return
	}
	if literal >= 0 {
		fc.Args[literal] = &CastExpr{pos: fc.Args[literal].Pos(), Operand: fc.Args[literal], TargetType: rng, SourceType: "unknown", Explicit: true}
	}
	fc.SQLName, fc.ReturnType = name, "bool"
	switch name {
	case "lower", "upper":
		name, fc.ReturnType = "range_"+name, subtype
	case "range_merge":
		fc.ReturnType = rng
	}
	fc.Name = name + RangeOpTypeSep + rng
}

// RangeOpTypeSep separates a range operator function's name from the range
// type it was resolved for ("range_overlaps|int4range").
const RangeOpTypeSep = "|"
