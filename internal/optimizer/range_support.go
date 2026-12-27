package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// The support functions of range @> element and element <@ range (rangetypes.c).
const (
	procRangeLower            = 3848
	procRangeUpper            = 3849
	procRangeIsEmpty          = 3850
	procRangeLowerInc         = 3851
	procRangeUpperInc         = 3852
	procRangeLowerInf         = 3853
	procRangeUpperInf         = 3854
	procRangeContainsElem     = 3858
	procElemContainedByRange  = 3860
	maxOpsOfTwiceUsedElement  = 10 // find_simplified_clause calls more "expensive"
	firstUnpinnedRangeTypeOID = parsefunc.FirstGenbkiObjectID
)

// containment is the operator @> or <@ of e.
func containment(e Expr) parser.OpCode {
	if x, ok := e.(*BinaryOp); ok {
		return x.Op
	}
	if x, ok := e.(*FuncCall); ok && x.Op != nil && x.Op.OID < catalog.FirstUserOID && x.Op.Quantifier == "" {
		switch x.Op.Proc {
		case procRangeContainsElem:
			return parser.OpContains
		case procElemContainedByRange:
			return parser.OpContainedBy
		}
	}
	return 0
}

// elementInRange tells, before any catalog is read, whether e may be a test of an
// element against a constant range.
func elementInRange(e Expr) bool {
	op, args := containment(e), foldOperands(e)
	if op != parser.OpContains && op != parser.OpContainedBy || len(args) != 2 {
		return false
	}
	rng := args[0]
	if op == parser.OpContainedBy {
		rng = args[1]
	}
	isNull, ok := isConstForm(rng)
	return ok && !isNull
}

// simplifyElementInRange is find_simplified_clause: an element in a constant range is
// compared with its bounds. An empty range gives false and one without bounds true, also
// for an element that is NULL.
func (f *folder) simplifyElementInRange(t argTyper, e Expr, args []Expr) Expr {
	rng, elem := args[0], args[1]
	name, proc := "@>", uint32(procRangeContainsElem)
	if containment(e) == parser.OpContainedBy {
		rng, elem = elem, rng
		name, proc = "<@", procElemContainedByRange
	}
	if t.c.OperatorOf(name, t.typeOf(args[0]), t.typeOf(args[1])).Code != proc {
		return nil
	}
	failed := false
	get := func(proc uint32, typ string) Expr {
		v, err := EvalConst(f.cat, &FuncCall{pos: e.Pos(), Args: []Expr{rng}, Math: &MathFunction{Proc: proc, Result: typ}}, catalog.Type{Name: typ}, false)
		if err != nil {
			panic(foldEvalPanic{err})
		}
		failed = failed || v == nil
		return v
	}
	is := func(proc uint32) bool {
		b, ok := get(proc, "bool").(*BooleanConst)
		return ok && b.Value
	}
	empty, noLower, noUpper := is(procRangeIsEmpty), is(procRangeLowerInf), is(procRangeUpperInf)
	if failed {
		return nil
	}
	if empty {
		return &BooleanConst{pos: e.Pos()}
	}
	if noLower && noUpper {
		return &BooleanConst{pos: e.Pos(), Value: true}
	}
	if t.typeOf(rng) >= firstUnpinnedRangeTypeOID {
		return nil // its operator class and collation can be others
	}
	if !noLower && !noUpper {
		if exprListHasVolatileBuiltin([]Expr{elem}, f.cat) || exprHasSublinkPlan(elem) {
			return nil
		}
		if startup, perTuple := qualEvalOps(elem); startup+perTuple > maxOpsOfTwiceUsedElement {
			return nil
		}
	}
	typ := t.c.GoopgTypeName(t.typeOf(elem))
	bound := func(value, inclusive uint32, orEqual, without parser.OpCode) Expr {
		op := without
		if is(inclusive) {
			op = orEqual
		}
		return &BinaryOp{pos: e.Pos(), Op: op, Left: elem, Right: get(value, typ), ResultType: "bool"}
	}
	var out Expr
	if !noLower {
		out = bound(procRangeLower, procRangeLowerInc, parser.OpGe, parser.OpGt)
	}
	if !noUpper {
		upper := bound(procRangeUpper, procRangeUpperInc, parser.OpLe, parser.OpLt)
		if out == nil {
			out = upper
		} else {
			out = &BinaryOp{pos: e.Pos(), Op: parser.OpAnd, Left: out, Right: upper, ResultType: "bool"}
		}
	}
	if failed {
		return nil // the bound has no literal that is the same under all settings
	}
	return out
}
