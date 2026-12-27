package optimizer

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// QuantifiedName is the operator that x applies to its items. NOT IN over a
// subquery is the negation of = ANY; over a list it is <> with every item.
func QuantifiedName(x *parser.InExpr) string {
	switch {
	case x.AnyOp != parser.OpUnknown:
		return parsefunc.BinaryOpNames[x.AnyOp]
	case x.NotEqualAny || x.Negated && x.Subquery == nil:
		return "<>"
	}
	return "="
}

// userOperatorIn is transformAExprIn and make_scalar_array_op for `l IN (list)`
// and `l op ANY|ALL (array)` where a user made the operator. ok is false if
// built-in operators do every comparison. l and list are the resolved operand and
// items of x, before any conversion; resolve resolves an expression in their place.
func userOperatorIn(cat catalog.Catalog, x *parser.InExpr, l Expr, list []Expr, resolve func(parser.Expr) (Expr, error)) (e Expr, ok bool, err error) {
	name := QuantifiedName(x)
	if cat == nil || x.Subquery != nil || name == "" || !calledForItems(x) && (x.PgCatalog || !catalog.UserOperatorNamed(cat, name)) {
		return nil, false, nil
	}
	if x.Quantified || x.AllOp {
		switch {
		case x.SplicedArray:
			return userOperatorArray(cat, x, name, l, &FuncCall{pos: x.Pos(), Name: "array_construct", Args: list})
		case len(list) == 1:
			return userOperatorArray(cat, x, name, l, list[0])
		}
		return nil, false, nil
	}

	// The items without columns are one array, if they have a common type. Every
	// other item is compared by an operator of its own.
	var constants, singles []int
	for i, item := range list {
		if exprContainsColumnRef(item) {
			singles = append(singles, i)
		} else {
			constants = append(constants, i)
		}
	}
	var array Expr
	if len(constants) > 1 {
		if array, err = commonArray(cat, x.Pos(), l, list, constants); err != nil {
			return nil, false, err
		}
	}
	var out Expr
	found := false
	if array == nil {
		constants, singles = nil, make([]int, len(list))
		for i := range list {
			singles[i] = i
		}
	} else if out, found, err = userOperatorArray(cat, x, name, l, array); err != nil {
		return nil, false, err
	}
	for _, i := range singles {
		if !found {
			r, _ := ResolveOperator(cat, x.Pos(), parser.OperatorName{Name: name}, []Expr{l, list[i]})
			found = r != nil && !r.Builtin
		}
	}
	if !found {
		return nil, false, nil
	}

	if array != nil && out == nil { // compared by a built-in operator
		rest := *x
		rest.List = nil
		for _, i := range constants {
			rest.List = append(rest.List, x.List[i])
		}
		if out, err = resolve(&rest); err != nil {
			return nil, false, err
		}
	}
	op, combine := parser.OpEq, parser.OpOr
	if x.Negated {
		op, combine = parser.OpNe, parser.OpAnd
	}
	for _, i := range singles {
		test, err := resolve(parser.NewBinaryOp(x.Pos(), op, x.Operand, x.List[i]))
		if err != nil {
			return nil, false, err
		}
		if out != nil {
			test = &BinaryOp{pos: x.Pos(), Op: combine, Left: out, Right: test}
		}
		out = test
	}
	return out, true, nil
}

// calledForItems tells `op ANY|ALL` with an operator that may run as a call of its
// built-in function, as those of ranges and jsonb do. ResolveOperator decides.
func calledForItems(x *parser.InExpr) bool {
	switch x.AnyOp {
	case parser.OpUnknown, parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return false
	}
	return x.Quantified || x.AllOp || x.Subquery != nil
}

// commonArray converts the chosen items to the type they have in common with l and
// makes an array of them. It is nil if there is no such type, or no array of it.
func commonArray(cat catalog.Catalog, pos int, l Expr, list []Expr, chosen []int) (Expr, error) {
	c := parsefunc.NewCatalog(cat)
	types := []uint32{typeOrZero(c, l)}
	for _, i := range chosen {
		types = append(types, typeOrZero(c, list[i]))
	}
	for _, t := range types {
		if t == 0 {
			return nil, nil
		}
	}
	common := c.SelectCommonType(types)
	if common == 0 || common == parsefunc.RecordOID || !c.VerifyCommonType(common, types) {
		return nil, nil
	}
	if t := c.Type(common); t == nil || t.Array == 0 {
		return nil, nil
	}
	items := make([]Expr, len(chosen))
	for n, i := range chosen {
		var err error
		if items[n], err = castTo(cat, c, list[i], common, parsefunc.CoerceImplicit); err != nil {
			return nil, err
		}
	}
	return &FuncCall{pos: pos, Name: "array_construct", Args: items}, nil
}

// userOperatorArray is make_scalar_array_op if a user made the operator.
func userOperatorArray(cat catalog.Catalog, x *parser.InExpr, name string, l, array Expr) (Expr, bool, error) {
	quantifier := "ANY"
	if x.AllOp || x.Negated && x.Subquery == nil {
		quantifier = "ALL"
	}
	args := []Expr{l, array}
	r, err := ResolveOperator(cat, x.Pos(), parser.OperatorName{Name: name, Quantifier: quantifier}, args)
	if r == nil || r.Builtin {
		return nil, false, nil // the callers report the errors of the built-in ones
	}
	if err != nil {
		return nil, false, err
	}
	if x.Quantified || x.AllOp { // IN has no name that could be stored
		noteUserOperator(cat, x.Pos(), r.Call.OID)
	}
	e, err := operatorFuncCall(cat, x.Pos(), r, args)
	if err != nil {
		return nil, false, err
	}
	return e, true, nil
}

// userOperatorSublink is `l op ANY|ALL (SELECT ...)` with an operator that a user
// made: the rows of the subquery are read as an array. ok is false if the operator is
// a built-in one, or if rows are compared.
func userOperatorSublink(cat catalog.Catalog, x *parser.InExpr, l Expr, inner Node) (Expr, bool, error) {
	name := QuantifiedName(x)
	columns := visibleColumns(inner)
	if _, row := x.Operand.(*parser.RowExpr); cat == nil || row || len(columns) != 1 || name == "" || !calledForItems(x) && !catalog.UserOperatorNamed(cat, name) {
		return nil, false, nil
	}
	column := &OuterColumnRef{Level: 1, Name: columns[0].Name, Type: columns[0].Type}
	r, err := ResolveOperator(cat, x.Pos(), parser.OperatorName{Name: name}, []Expr{l, column})
	if r == nil || r.Builtin {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if hasArrayType(column) {
		return nil, false, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "a user-defined operator over the arrays of a subquery in IN, ANY or ALL is not supported"}
	}
	e, ok, err := userOperatorArray(cat, x, name, l, &ArraySubqueryExpr{pos: x.Pos(), Plan: inner, IsNonCorrelated: !planHasOuterRef(inner)})
	if ok && x.Negated {
		e = &UnaryOp{pos: x.Pos(), Op: parser.OpNot, Operand: e}
	}
	return e, ok, err
}

// userEquality is `l = r` if a user made that operator for the two types, else nil.
func userEquality(cat catalog.Catalog, pos int, l, r Expr) (Expr, error) {
	if !catalog.UserOperatorNamed(cat, "=") {
		return nil, nil
	}
	args := []Expr{l, r}
	res, err := ResolveOperator(cat, pos, parser.OperatorName{Name: "="}, args)
	if res == nil || res.Builtin {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	call, err := operatorFuncCall(cat, pos, res, args)
	if err != nil {
		return nil, err
	}
	return inlineOperator(cat, operands{}, call)
}

// repeatable refuses an operand that would be evaluated several times.
func repeatable(cat catalog.Catalog, pos int, what string, operands ...Expr) error {
	if exprListHasVolatileBuiltin(operands, cat) {
		return &PlanError{Pos: pos, Code: "0A000", Message: what + " with a volatile operand and a user-defined operator is not supported"}
	}
	return nil
}

// userNullIf is NULLIF with a user's operator, or nil.
func userNullIf(cat catalog.Catalog, x *FuncCall) (Expr, error) {
	if len(x.Args) != 2 {
		return nil, nil
	}
	eq, err := userEquality(cat, x.pos, x.Args[0], x.Args[1])
	if eq == nil || err != nil {
		return nil, err
	}
	if err := repeatable(cat, x.pos, "NULLIF", x.Args[0]); err != nil {
		return nil, err
	}
	return &CaseExpr{pos: x.pos, Whens: []CaseWhen{{When: eq, Then: &NullConst{pos: x.pos}}}, Else: x.Args[0]}, nil
}

// userDistinct is ExecEvalDistinct with a user's operator, or nil: the operator is
// only called for two values that are not NULL.
func userDistinct(cat catalog.Catalog, x *IsDistinctFromExpr) (Expr, error) {
	eq, err := userEquality(cat, x.pos, x.Left, x.Right)
	if eq == nil || err != nil {
		return nil, err
	}
	if err := repeatable(cat, x.pos, "IS DISTINCT FROM", x.Left, x.Right); err != nil {
		return nil, err
	}
	// IS NULL is also true for a row of NULLs.
	isNull := func(e Expr, not bool) Expr {
		return &IsDistinctFromExpr{pos: x.pos, Left: e, Right: &NullConst{pos: x.pos}, Negated: !not}
	}
	// NOT around either form, as a CASE would name the output column.
	test := eq
	if x.Negated {
		test = &UnaryOp{pos: x.pos, Op: parser.OpNot, Operand: eq}
	}
	inverse := &CaseExpr{pos: x.pos, Whens: []CaseWhen{
		{When: isNull(x.Left, false), Then: isNull(x.Right, x.Negated)},
		{When: isNull(x.Right, false), Then: &BooleanConst{pos: x.pos, Value: x.Negated}},
	}, Else: test}
	return &UnaryOp{pos: x.pos, Op: parser.OpNot, Operand: inverse}, nil
}

// userCase is `CASE x WHEN y` where a user made an operator that compares x with one of
// the values, or nil. Each WHEN has an operator of its own.
func userCase(cat catalog.Catalog, x *CaseExpr) (*CaseExpr, error) {
	if x.Operand == nil {
		return nil, nil
	}
	tests := make([]Expr, len(x.Whens))
	found := false
	for i, w := range x.Whens {
		var err error
		if tests[i], err = userEquality(cat, w.When.Pos(), x.Operand, w.When); err != nil {
			return nil, err
		}
		found = found || tests[i] != nil
	}
	if !found {
		return nil, nil
	}
	if err := repeatable(cat, x.pos, "CASE", x.Operand); err != nil {
		return nil, err
	}
	c := *x
	c.Operand, c.Whens = nil, append([]CaseWhen(nil), x.Whens...)
	for i, test := range tests {
		if test == nil {
			l, r := x.Operand, c.Whens[i].When
			if err := coerceLiterals(cat, r.Pos(), "=", &l, &r); err != nil {
				return nil, err
			}
			l, r = coerceComparisonOperands(l, r)
			var err error
			if test, err = castOperator(cat, r.Pos(), parser.OpEq, []Expr{l, r}, &BinaryOp{pos: r.Pos(), Op: parser.OpEq, Left: l, Right: r}); err != nil {
				return nil, err
			}
		}
		c.Whens[i].When = test
	}
	return &c, nil
}
