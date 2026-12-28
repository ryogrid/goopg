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
	column := &OuterColumnRef{Level: 1, Name: columns[0].Name, Type: columns[0].Type,
		DomainTypeOID: columns[0].Domain.Type, DomainElemOID: columns[0].Domain.Elem}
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

// caseOperand is the CaseTestExpr that stands for e, the operand of a CASE, NULLIF or
// IS DISTINCT FROM, or nil if the type of e is not known.
func caseOperand(cat catalog.Catalog, e Expr, second bool) Expr {
	oid := typeOrZero(parsefunc.NewCatalog(cat), e)
	if oid == 0 || oid == parsefunc.UnknownOID {
		return nil
	}
	return &CaseTestExpr{Type: exprType(e), TypeOID: oid, Second: second}
}

// comparedOperands are the CaseTestExpr l and r for the operands of NULLIF or IS DISTINCT
// FROM and the comparison of them by a user's operator. eq is nil if there is none.
func comparedOperands(cat catalog.Catalog, pos int, left, right *Expr) (l, r, eq Expr, err error) {
	if !catalog.UserOperatorNamed(cat, "=") {
		return nil, nil, nil, nil
	}
	a, b := *left, *right
	if openLiteral(a) != nil || openLiteral(b) != nil {
		res, err := ResolveOperator(cat, pos, parser.OperatorName{Name: "="}, []Expr{a, b})
		if res == nil || res.Builtin {
			return nil, nil, nil, nil
		}
		if err != nil {
			return nil, nil, nil, err
		}
		call, err := operatorFuncCall(cat, pos, res, []Expr{a, b})
		if err != nil {
			return nil, nil, nil, err
		}
		in := call.(*FuncCall).Args // the literals have a type there
		if openLiteral(a) != nil {
			a = in[0]
		}
		if openLiteral(b) != nil {
			b = in[1]
		}
	}
	if l, r = caseOperand(cat, a, false), caseOperand(cat, b, true); l == nil || r == nil {
		return nil, nil, nil, nil
	}
	if eq, err = userEquality(cat, pos, l, r); eq != nil {
		*left, *right = a, b
	}
	return l, r, eq, err
}

// caseOf is the CASE that evaluates operand once for test and the results, which read it
// as value.
func caseOf(pos int, operand, value, test, then, els Expr) *CaseExpr {
	return &CaseExpr{pos: pos, Operand: operand, Tests: true, Second: value.(*CaseTestExpr).Second,
		Whens: []CaseWhen{{When: test, Then: then}}, Else: els}
}

// readsCaseOperand is contain_context_dependent_node: whether e has a CaseTestExpr that
// belongs to a CASE or a cast around e.
func readsCaseOperand(e Expr) bool {
	found := false
	var visit func(Expr) bool
	visit = func(e Expr) bool {
		if _, ok := e.(*CaseTestExpr); ok {
			found = true
		}
		// The others below these two belong to them.
		if c, ok := e.(*CaseExpr); ok && c.Tests && !c.Second {
			walkExprRefs(c.Operand, scopeIgnore, exprVisitor{Visit: visit})
			return false
		}
		if c, ok := e.(*CastExpr); ok && c.Elem != nil {
			walkExprRefs(c.Operand, scopeIgnore, exprVisitor{Visit: visit})
			return false
		}
		return !found
	}
	walkExprRefs(e, scopeIgnore, exprVisitor{Visit: visit})
	return found
}

// reduceTestedCase is reduceCase for a CASE with Tests.
func (f *folder) reduceTestedCase(x *CaseExpr) Expr {
	c := *x
	c.Operand, c.Whens = f.fold(x.Operand), nil
	last, reached := x.Else, false
	for _, w := range x.Whens {
		cond := f.fold(w.When)
		if isNull, _ := constantNullness(cond); isNull {
			continue
		}
		if b, ok := cond.(*BooleanConst); ok {
			if !b.Value {
				continue
			}
			last, reached = w.Then, true
			break
		}
		c.Whens = append(c.Whens, CaseWhen{When: cond, Then: f.fold(w.Then)})
	}
	if c.Else = f.fold(last); c.Else == nil {
		c.Else = &NullConst{pos: x.pos, Type: foldedNullType(x)}
	}
	if len(c.Whens) > 0 {
		if x.Else == nil && !reached {
			c.Else = nil
		}
		return &c
	}
	if t, ok := c.Else.(*CaseTestExpr); ok && t.Second == x.Second {
		return c.Operand
	}
	if !readsCaseOperand(c.Else) {
		return c.Else
	}
	c.Whens = []CaseWhen{{When: &BooleanConst{pos: x.pos}, Then: &NullConst{pos: x.pos}}}
	return &c
}

// isNullTest is e IS [NOT] NULL, but a row of NULLs is not NULL for it.
func isNullTest(pos int, e Expr, not bool) Expr {
	return &IsDistinctFromExpr{pos: pos, Left: e, Right: &NullConst{pos: pos}, Negated: !not}
}

// userNullIf is NULLIF with a user's operator, or nil. Like in ExecInterpExpr, both
// arguments are evaluated once, and the operator is only called for two values that are
// not NULL.
func userNullIf(cat catalog.Catalog, x *FuncCall) (Expr, error) {
	if len(x.Args) != 2 {
		return nil, nil
	}
	left, right := x.Args[0], x.Args[1]
	l, r, eq, err := comparedOperands(cat, x.pos, &left, &right)
	if err != nil {
		return nil, err
	}
	if isNullConstExpr(left) || isNullConstExpr(right) {
		if eq == nil {
			if eq, err = userEquality(cat, x.pos, left, right); eq == nil || err != nil {
				return nil, err
			}
		}
		// the built-in form does not compare either
		return x.withArgs([]Expr{left, &NullConst{pos: right.Pos(), Type: exprType(left)}}), nil
	}
	if eq == nil {
		return nil, nil
	}
	both := &BinaryOp{pos: x.pos, Op: parser.OpAnd, Left: isNullTest(x.pos, l, true), Right: isNullTest(x.pos, r, true)}
	equal := caseOf(x.pos, right, r, both, eq, &BooleanConst{pos: x.pos})
	return caseOf(x.pos, left, l, equal, &NullConst{pos: x.pos}, l), nil
}

// UserNullIf has the arguments of a NULLIF with a user's operator.
func UserNullIf(x *CaseExpr) (l, r Expr, ok bool) {
	if !x.Tests || len(x.Whens) != 1 {
		return nil, nil, false
	}
	_, null := x.Whens[0].Then.(*NullConst)
	_, value := x.Else.(*CaseTestExpr)
	equal, ok := x.Whens[0].When.(*CaseExpr)
	if !ok || !equal.Second || !null || !value {
		return nil, nil, false
	}
	return x.Operand, equal.Operand, true
}

// TestedValue is y in the condition of a CASE x WHEN y with Tests, or nil if a function was
// inlined there.
func TestedValue(test Expr) Expr {
	var l, r Expr
	if t, ok := test.(*BinaryOp); ok {
		l, r = t.Left, t.Right
	} else if t, ok := test.(*FuncCall); ok && t.Op != nil && len(t.Args) == 2 {
		l, r = t.Args[0], t.Args[1]
	}
	for {
		c, ok := l.(*CastExpr)
		if !ok || c.Elem != nil {
			break
		}
		l = c.Operand
	}
	if _, ok := l.(*CaseTestExpr); !ok {
		return nil
	}
	return r
}

// userDistinct is ExecEvalDistinct with a user's operator, or nil: the operator is
// only called for two values that are not NULL.
func userDistinct(cat catalog.Catalog, x *IsDistinctFromExpr) (Expr, error) {
	if isNullConstExpr(x.Left) || isNullConstExpr(x.Right) {
		return nil, nil // a null test (transformAExprDistinct)
	}
	left, right := x.Left, x.Right
	l, r, eq, err := comparedOperands(cat, x.pos, &left, &right)
	if eq == nil || err != nil {
		return nil, err
	}
	test := eq
	if x.Negated {
		test = &UnaryOp{pos: x.pos, Op: parser.OpNot, Operand: eq}
	}
	// Each operand is evaluated once: right in the first result or in the inner CASE. NOT
	// is around either form, as a CASE would name the output column.
	inner := caseOf(x.pos, right, r, isNullTest(x.pos, r, false), &BooleanConst{pos: x.pos, Value: x.Negated}, test)
	inverse := caseOf(x.pos, left, l, isNullTest(x.pos, l, false), isNullTest(x.pos, right, x.Negated), inner)
	return &UnaryOp{pos: x.pos, Op: parser.OpNot, Operand: inverse}, nil
}

// UserDistinct has the operands of `l IS [NOT] DISTINCT FROM r` with a user's operator.
func UserDistinct(e Expr) (l, r Expr, negated, ok bool) {
	not, ok := e.(*UnaryOp)
	if !ok || not.Op != parser.OpNot {
		return nil, nil, false, false
	}
	c, ok := not.Operand.(*CaseExpr)
	if !ok || !c.Tests || c.Second || len(c.Whens) != 1 {
		return nil, nil, false, false
	}
	inner, ok := c.Else.(*CaseExpr)
	if !ok || !inner.Second || len(inner.Whens) != 1 {
		return nil, nil, false, false
	}
	value, ok := inner.Whens[0].Then.(*BooleanConst)
	if !ok {
		return nil, nil, false, false
	}
	return c.Operand, inner.Operand, value.Value, true
}

// userCase is `CASE x WHEN y` where a user made an operator that compares x with one of
// the values, or nil. Each WHEN has an operator of its own.
func userCase(cat catalog.Catalog, x *CaseExpr) (*CaseExpr, error) {
	if x.Operand == nil || x.Tests || !catalog.UserOperatorNamed(cat, "=") {
		return nil, nil
	}
	if openLiteral(x.Operand) != nil || isNullConstExpr(x.Operand) && exprType(x.Operand).Name == UnknownTypeName {
		// transformCaseExpr coerces a literal without a type to text.
		y := *x
		y.Operand = &CastExpr{pos: x.Operand.Pos(), Operand: x.Operand, TargetType: "text"}
		x = &y
	}
	c := *x
	value := caseOperand(cat, x.Operand, false)
	if _, constant := isConstForm(x.Operand); constant || value == nil {
		c.Operand, value = nil, x.Operand // it can stand in each WHEN
	}
	c.Tests = c.Operand != nil
	tests := make([]Expr, len(x.Whens))
	found := false
	for i, w := range x.Whens {
		var err error
		if tests[i], err = userEquality(cat, w.When.Pos(), value, w.When); err != nil {
			return nil, err
		}
		found = found || tests[i] != nil
	}
	if !found {
		return nil, nil
	}
	c.Whens = append([]CaseWhen(nil), x.Whens...)
	for i, test := range tests {
		if test == nil {
			l, r := value, c.Whens[i].When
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
