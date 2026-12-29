package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The executor compares and calculates with the values alone. Where these do
// not say what the types do, the operand gets the cast that the operator of
// PostgreSQL makes inside (float48eq, timestamp_cmp_timestamptz_internal) or
// that oper() adds: a float4 is widened, a timestamp or date becomes the
// instant it is in the session's zone.

// mixedOperandType is the type in which values of the types l and r are
// compared, "" if they can be compared as they are.
func mixedOperandType(l, r string) string {
	if l == r {
		return ""
	}
	number := func(n string) bool {
		switch n {
		case "int2", "int4", "int8", "numeric", "float4", "float8":
			return true
		}
		return false
	}
	switch {
	case l == "timestamptz" && (r == "timestamp" || r == "date"), r == "timestamptz" && (l == "timestamp" || l == "date"):
		return "timestamptz"
	case l == "time" && r == "timetz", l == "timetz" && r == "time": // no operator takes both
		return "timetz"
	case (l == "float4" || r == "float4") && number(l) && number(r):
		return "float8"
	case l == "float8" && number(r), r == "float8" && number(l):
		return "float8"
	case l == "bpchar" && r == "varchar", l == "varchar" && r == "bpchar":
		return "bpchar" // varchar has no operators, and those of bpchar match one operand
	}
	return ""
}

// BelowComparedCast is e without the cast that asOperandType has added. What
// matches a clause with a column, or a key, must look below that cast: in
// PostgreSQL there is none, the operator takes both types.
func BelowComparedCast(e Expr) Expr {
	if c, ok := e.(*CastExpr); ok && c.Compared {
		return c.Operand
	}
	return e
}

// IsOperandCast tells whether asOperandType, or oper() for the preferred type
// of numbers, has added the cast.
func (c *CastExpr) IsOperandCast() bool {
	return c.Compared || !c.Explicit && c.Assigned == nil && c.TargetType == "float8"
}

// orderedAs is e without the cast that asOperandType has added if a sort by one is
// a sort by the other. That is not so for a timestamp, where a zone turns its
// clock back.
func orderedAs(e Expr) Expr {
	if c, ok := e.(*CastExpr); ok && c.Compared && (c.SourceType == "float4" || c.SourceType == "date") {
		return c.Operand
	}
	return e
}

// scalarTypeName is the canonical name of e's type, "" for arrays and what
// takes its type from the other operand.
func scalarTypeName(e Expr) string {
	if isUnknownTypedArg(e) {
		return ""
	}
	t := exprType(e)
	if t.IsArray || strings.HasSuffix(t.Name, "[]") {
		return ""
	}
	if t.Name == "char" && len(t.Args) == 0 {
		return `"char"`
	}
	return commonTypeCanonical(t.Name)
}

// arrayNameOf names the type of an array of t without its length: char is the type
// "char" then.
func arrayNameOf(t catalog.Type) string {
	if t.Name == "char" && len(t.Args) > 0 {
		return "bpchar[]"
	}
	return t.Name + "[]"
}

func arrayElementTypeName(e Expr) string {
	t := exprType(e)
	if isUnknownTypedArg(e) || !t.IsArray && !strings.HasSuffix(t.Name, "[]") {
		return ""
	}
	return commonTypeCanonical(strings.TrimSuffix(t.Name, "[]"))
}

// asOperandType casts e, unless its value is the same in the type to.
func asOperandType(e Expr, from, to string) Expr {
	if from == "" || from == to {
		return e
	}
	if from == "varchar" && to == "bpchar" {
		// Without its type a literal takes that of the other operand.
		if lit, ok := e.(*TypedStringLit); ok {
			return &StringConst{pos: lit.pos, Value: lit.Value}
		}
		if c, ok := e.(*CastExpr); ok && c.Typmod == 0 {
			if lit, ok := c.Operand.(*StringConst); ok && lit.IsUntyped() {
				return lit
			}
		}
	}
	if c, ok := e.(*IntegerConst); ok && c.Value > -1e15 && c.Value < 1e15 {
		return e
	}
	if c, ok := e.(*NumericConst); ok && len(c.Value) <= 15 {
		return e
	}
	// An integer or numeric is cast by oper(): no operator takes it with a float8.
	return &CastExpr{pos: e.Pos(), Operand: e, TargetType: to, SourceType: from,
		Compared: to != "float8" && to != "bpchar" && to != "varchar" && to != "timetz" || from == "float4"}
}

// coerceMixedOperands casts the operands of a comparison, or of a calculation
// with floating-point numbers, where mixedOperandType asks for it.
func coerceMixedOperands(l, r Expr) (Expr, Expr) {
	lt, rt := scalarTypeName(l), scalarTypeName(r)
	to := mixedOperandType(lt, rt)
	if to == "" {
		return l, r
	}
	return asOperandType(l, lt, to), asOperandType(r, rt, to)
}

// NewComparison is the resolved `l op r`.
func NewComparison(op parser.OpCode, l, r Expr) Expr {
	l, r = coerceMixedOperands(l, r)
	return &BinaryOp{pos: l.Pos(), Op: op, Left: l, Right: r}
}

// CoerceInList gives a resolved x IN (...) or x op ANY (...) its casts.
func CoerceInList(in *InExpr) Expr { return coerceInList(in) }

// coerceArithmeticOperands is coerceMixedOperands for op if it is arithmetic.
func coerceArithmeticOperands(op parser.OpCode, l, r Expr) (Expr, Expr) {
	if to := subtractedAs(op, scalarTypeName(l), scalarTypeName(r)); to != "" {
		as := func(e Expr) Expr {
			if from := scalarTypeName(e); from != to {
				return &CastExpr{pos: e.Pos(), Operand: e, TargetType: to, SourceType: from, Subtracted: true}
			}
			return e
		}
		return as(l), as(r)
	}
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv:
		if lt, rt := scalarTypeName(l), scalarTypeName(r); mixedOperandType(lt, rt) == "float8" {
			return asOperandType(l, lt, "float8"), asOperandType(r, rt, "float8")
		}
	}
	return l, r
}

// FloatOperands returns the operands of a calculation of a floating-point number and
// another type of number with the casts of coerceArithmeticOperands. ok is false for others.
func FloatOperands(op parser.OpCode, l, r Expr) (_, _ Expr, ok bool) {
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv:
		if mixedOperandType(scalarTypeName(l), scalarTypeName(r)) == "float8" {
			l, r = coerceArithmeticOperands(op, l, r)
			return l, r, true
		}
	}
	return l, r, false
}

// subtractedAs is the type of timestamp_mi or timestamptz_mi for operands of two of
// the types date, timestamp and timestamptz: no operator takes them as they are.
func subtractedAs(op parser.OpCode, lt, rt string) string {
	isTime := func(t string) bool { return t == "date" || t == "timestamp" || t == "timestamptz" }
	switch {
	case op != parser.OpSub || lt == rt || !isTime(lt) || !isTime(rt):
		return ""
	case lt == "timestamptz" || rt == "timestamptz":
		return "timestamptz"
	}
	return "timestamp"
}

// coerceInList does it for x IN (...) and x op ANY|ALL (array). An item with a
// column is compared by itself (transformAExprIn), so the result can be an OR
// of comparisons.
func coerceInList(in *InExpr) Expr {
	if in.Plan != nil || len(in.List) == 0 {
		return in
	}
	from := scalarTypeName(in.Operand)
	if in.Quantified && !in.SplicedArray {
		if len(in.List) != 1 {
			return in
		}
		elem := arrayElementTypeName(in.List[0])
		if to := mixedOperandType(from, elem); to != "" {
			in.Operand = asOperandType(in.Operand, from, to)
			if elem != to {
				in.List[0] = &CastExpr{pos: in.List[0].Pos(), Operand: in.List[0], TargetType: to + "[]", SourceType: elem + "[]"}
			}
		}
		return in
	}
	if in.SplicedArray {
		elem, types, ok, err := selectCommonType("ARRAY", in.List)
		if err != nil || !ok {
			return in
		}
		to := mixedOperandType(from, elem)
		for i, e := range in.List {
			if mixedOperandType(types[i], elem) != "" {
				e = asOperandType(e, types[i], elem)
			}
			if lit, ok := e.(*StringConst); ok && from == "bpchar" && lit.IsUntyped() { // literals alone are a text[]
				e = &CastExpr{pos: lit.pos, Operand: lit, TargetType: "text"}
			}
			if to != "" && types[i] != "" {
				e = asOperandType(e, elem, to)
				if lit, ok := e.(*StringConst); ok && to == "bpchar" { // not one of a text[]
					e = &TypedStringLit{pos: lit.pos, Type: to, Value: lit.Value}
				}
			}
			in.List[i] = e
		}
		if to != "" {
			in.Operand = asOperandType(in.Operand, from, to)
		}
		return in
	}
	var constants, columns []Expr
	mixed := false
	for _, e := range in.List {
		if exprContainsColumnRef(e) {
			columns = append(columns, e)
			mixed = mixed || mixedOperandType(from, scalarTypeName(e)) != ""
		} else {
			constants = append(constants, e)
		}
	}
	common, types, ok, err := selectCommonType("IN", append([]Expr{in.Operand}, constants...))
	if err != nil || !ok {
		return in
	}
	op := in.Operand
	if mixedOperandType(from, common) != "" {
		if len(columns) == 0 {
			in.Operand = asOperandType(op, from, common)
		} else {
			mixed = true
		}
	}
	if !mixed {
		if len(columns) == 0 && common != "float4" { // numeric constants keep the digits that a float4 prints
			for i, e := range constants {
				if mixedOperandType(types[i+1], common) != "" {
					in.List[i] = asOperandType(e, types[i+1], common)
				}
			}
		}
		return in
	}
	compare, combine := parser.OpEq, parser.OpOr
	single := len(constants) < 2
	if in.Negated {
		compare, combine = parser.OpNe, parser.OpAnd
	}
	var out Expr
	if single {
		columns = in.List
	} else {
		rest := *in
		rest.List = constants
		out = coerceInList(&rest)
	}
	for _, e := range columns {
		l, r := coerceComparisonOperands(op, e)
		var c Expr = &BinaryOp{pos: in.pos, Op: compare, Left: l, Right: r}
		if out != nil {
			c = &BinaryOp{pos: in.pos, Op: combine, Left: out, Right: c}
		}
		out = c
	}
	return out
}

// coerceCaseOperands does it for the values of CASE x WHEN.
func coerceCaseOperands(c *CaseExpr) {
	if c.Operand == nil {
		return
	}
	from, to := scalarTypeName(c.Operand), ""
	for _, w := range c.Whens {
		if t := mixedOperandType(from, scalarTypeName(w.When)); t != "" {
			to = t
		}
	}
	if to == "" {
		return
	}
	c.Operand = asOperandType(c.Operand, from, to)
	for i, w := range c.Whens {
		c.Whens[i].When = asOperandType(w.When, scalarTypeName(w.When), to)
	}
}

// coerceAnySublink does it for x IN (SELECT ...) and x op ANY|ALL (SELECT ...).
// It returns the left side and the subquery.
func coerceAnySublink(op Expr, inner Node) (Expr, Node) {
	left := []Expr{op}
	row, isRow := op.(*RowExpr)
	if isRow {
		left = append([]Expr(nil), row.Elems...)
	}
	cols := inner.Output()
	var targets []Expr
	n := 0
	for i, c := range cols {
		if c.Resjunk || n >= len(left) {
			continue
		}
		lt, rt := scalarTypeName(left[n]), ""
		if !c.Type.IsArray {
			rt = commonTypeCanonical(c.Type.Name)
		}
		if to := mixedOperandType(lt, rt); to != "" {
			left[n] = asOperandType(left[n], lt, to)
			if rt != to {
				if targets == nil {
					targets = identityResultTargets(cols)
				}
				targets[i] = asOperandType(targets[i], rt, to)
			}
		}
		n++
	}
	if isRow {
		coerced := &RowExpr{pos: row.pos, Elems: left}
		for _, e := range left {
			coerced.Types = append(coerced.Types, exprType(e))
		}
		op = coerced
	} else {
		op = left[0]
	}
	if targets == nil {
		return op, inner
	}
	schema := append(Schema(nil), cols...)
	for i := range schema {
		schema[i].Type = exprType(targets[i])
	}
	return op, &Project{pos: inner.Pos(), Child: inner, Targets: targets, schema: schema}
}

// MixedOperandType is the type to which a comparison of l and r casts them,
// with their own types, or "".
func MixedOperandType(l, r Expr) (to, lt, rt string) {
	lt, rt = scalarTypeName(l), scalarTypeName(r)
	return mixedOperandType(lt, rt), lt, rt
}

// OperandsNeedCasts tells whether op compares or calculates with values of two
// types that the planner casts.
func OperandsNeedCasts(op parser.OpCode, l, r Expr) bool {
	if isDateTimeComparison(op) {
		lt, rt := scalarTypeName(l), scalarTypeName(r)
		isText := func(t string) bool { return t == "text" || t == "varchar" || t == "bpchar" || t == "name" || t == "char" }
		if openLiteral(l) != nil && rt != "" && !isText(rt) || openLiteral(r) != nil && lt != "" && !isText(lt) ||
			lt != "" && rt != "" && isText(lt) != isText(rt) {
			return true
		}
	}
	to := mixedOperandType(scalarTypeName(l), scalarTypeName(r))
	return to != "" && (isDateTimeComparison(op) || to == "float8")
}

// NewArithmetic is a built-in operator, with the type that the executor checks for overflow.
func NewArithmetic(op parser.OpCode, l, r Expr) *BinaryOp {
	node := &BinaryOp{Op: op, Left: l, Right: r}
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod,
		parser.OpBitAnd, parser.OpBitOr, parser.OpBitXor, parser.OpBitShiftLeft, parser.OpBitShiftRight:
		node.ResultType = exprType(node).Name
	}
	return node
}
