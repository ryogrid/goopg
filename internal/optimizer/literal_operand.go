package optimizer

import (
	"fmt"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/partition"
)

// InputLiteral runs the input function of a type for a literal and gives the text
// of its output function. The error is a *PlanError; ok is false for a type whose
// literals the executor cannot read. The executor registers it.
var InputLiteral func(env partition.Env, typ catalog.Type, text string, pos int) (out string, ok bool, err error)

// LiteralWatcher is told of the literals that get a type; it must be a pointer.
type LiteralWatcher interface {
	TypedLiteral(pos int, typ, text string)
}

// literalTyper gives the untyped literals of a statement their types, as
// coerce_type (parse_coerce.c) does during parse analysis: a value that the type
// does not accept is an error there, whether or not a row is ever compared.
type literalTyper struct {
	cat catalog.Catalog
	argTyper
}

func newLiteralTyper(cat catalog.Catalog) literalTyper {
	return literalTyper{cat, argTyper{parsefunc.NewCatalog(cat)}}
}

// openLiteral is e if it is a quoted literal without a type.
func openLiteral(e Expr) *StringConst {
	if s, ok := e.(*StringConst); ok && !s.BitString && (s.Type.Name == "" || s.Type.Name == UnknownTypeName) {
		return s
	}
	return nil
}

// operandType is the type of e, 0 if it is not known.
func (t literalTyper) operandType(e Expr) (oid uint32) {
	if x, ok := e.(*IntegerConst); ok { // make_const
		if x.Value >= math.MinInt32 && x.Value <= math.MaxInt32 {
			return parsefunc.Int4OID
		}
		return parsefunc.Int8OID
	}
	if _, ok := e.(*NullConst); ok {
		return 0
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			oid = 0
		}
	}()
	return t.typeOf(e)
}

// coerceLiterals types the literal among the operands of an operator with the type
// the operator takes there (oper() and make_op).
func coerceLiterals(cat catalog.Catalog, pos int, op string, l, r *Expr) error {
	if cat == nil || op == "" {
		return nil
	}
	if lr := rowElements(*l); lr != nil {
		if rr := rowElements(*r); len(lr) == len(rr) { // make_row_comparison_op
			for i := range lr {
				if err := coerceLiterals(cat, pos, op, &lr[i], &rr[i]); err != nil {
					return err
				}
			}
			for _, e := range []Expr{*l, *r} {
				if x, ok := e.(*RowExpr); ok {
					for i := range x.Elems {
						x.Types[i] = exprType(x.Elems[i])
					}
				}
			}
		}
		return nil
	}
	if err := checkComparisonExists(cat, pos, op, *l, *r); err != nil {
		return err
	}
	lit, other := l, *r
	left := openLiteral(*l) != nil
	if left == (openLiteral(*r) != nil) {
		if left {
			return nil
		}
		if op == "||" {
			newLiteralTyper(cat).byteaWithText(l, r)
			return nil
		}
		return checkOperandTypes(cat, pos, op, *l, *r)
	}
	if !left {
		lit, other = r, *l
	}
	t := newLiteralTyper(cat)
	if op == "||" || op == "~~" || op == "!~~" { // the others read their literal themselves
		if t.isBytea(other) {
			return t.coerce(lit, parsefunc.ByteaOID)
		}
		return nil
	}
	typ := t.literalType(op, t.operandType(other), left)
	return t.coerce(lit, typ)
}

// coerceDistinct is coerceLiterals for IS DISTINCT FROM, which is a null test and no
// comparison if one side is NULL.
func coerceDistinct(cat catalog.Catalog, pos int, l, r *Expr) error {
	if err := checkCollations(cat, *l, *r); err != nil {
		return err
	}
	for _, e := range []Expr{*l, *r} {
		if _, null := e.(*NullConst); null {
			return nil
		}
	}
	return coerceLiterals(cat, pos, "=", l, r)
}

// isBytea says that e has the type bytea or a domain over it.
func (t literalTyper) isBytea(e Expr) bool {
	return t.c.GetBaseType(t.operandType(e)) == parsefunc.ByteaOID
}

// byteaWithText casts the bytea in bytea || text to text (textanycat, anytextcat).
func (t literalTyper) byteaWithText(l, r *Expr) {
	text := func(e Expr) bool {
		info := t.c.Type(t.c.GetBaseType(t.operandType(e)))
		return info != nil && info.Category == 'S'
	}
	switch {
	case t.isBytea(*l) && text(*r):
	case t.isBytea(*r) && text(*l):
		l = r
	default:
		return
	}
	*l = &CastExpr{pos: (*l).Pos(), Operand: *l, TargetType: "text", SourceType: "bytea"}
}

// literalType is the type of the literal opposite an operand of type other, 0 if
// the literal stays as it is.
func (t literalTyper) literalType(op string, other uint32, left bool) (typ uint32) {
	if other == 0 || other == parsefunc.UnknownOID {
		return 0
	}
	base := t.c.GetBaseType(other)
	info := t.c.Type(base)
	if info == nil || info.Category == 'S' || info.TypType == 'p' && base != parsefunc.RecordOID {
		return 0
	}
	numeric := info.Category == 'N' && !strings.HasPrefix(info.Name, "reg") && info.Name != "money"
	switch op {
	case "=", "<>", "<", "<=", ">", ">=":
		if numeric { // binary_oper_exact
			return base
		}
	case "+", "-", "*", "/", "%", "^", "&", "|", "#", "<<", ">>":
		if !numeric {
			return 0 // see timeArithCall, dateTimeLiteralCall, moneyArithCall and hasProcOperators
		}
	default:
		return 0
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			typ = 0
		}
	}()
	in := []uint32{base, parsefunc.UnknownOID}
	if left {
		in[0], in[1] = in[1], in[0]
	}
	o := t.c.OperatorOf(op, in[0], in[1])
	if o == nil {
		return 0
	}
	if typ = o.Right; left {
		typ = o.Left
	}
	if parsefunc.IsPolymorphic(typ) {
		return base
	}
	return typ
}

// coerce makes the literal *e a constant of the type.
func (t literalTyper) coerce(e *Expr, typ uint32) error {
	lit := openLiteral(*e)
	if lit == nil || typ == 0 {
		return nil
	}
	if typ == parsefunc.RecordOID { // record_in
		return &PlanError{Pos: lit.pos, Code: "0A000", Message: "input of anonymous composite types is not implemented"}
	}
	info := t.c.Type(t.c.GetBaseType(typ))
	if info == nil || info.Category == 'S' {
		return nil
	}
	name := t.c.GoopgTypeName(info.OID)
	if castTargetTakesStringLiteral(name) && namesCurrentTime(lit.Value) {
		*e = &TypedStringLit{pos: lit.pos, Type: name, Value: lit.Value}
		return nil
	}
	text, ok, err := t.input(catalog.Type{Name: name}, lit)
	if err != nil || !ok {
		return err
	}
	switch name {
	case "int2":
		return nil // the comparison casts it; an IntegerConst is never an int2
	case "int4", "int8":
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			*e = &IntegerConst{pos: lit.pos, Value: n, Wide: name == "int8"}
			return nil
		}
	case "numeric":
		if strings.Trim(text, "-0123456789.") == "" {
			*e = &NumericConst{pos: lit.pos, Value: text}
			return nil
		}
	case "bool":
		*e = &BooleanConst{pos: lit.pos, Value: text == "t"}
		return nil
	}
	if castTargetTakesStringLiteral(name) {
		*e = &TypedStringLit{pos: lit.pos, Type: name, Value: lit.Value}
		return nil
	}
	c := *lit
	if name != "interval" { // PlannerSettings has no IntervalStyle
		c.Value = text
	}
	*e = &CastExpr{pos: lit.pos, Operand: &c, TargetType: name, SourceType: UnknownTypeName}
	return nil
}

// check reads the literal e, which is cast to typ later.
func (t literalTyper) check(e Expr, typ catalog.Type) error {
	lit := openLiteral(e)
	name := setOpTypeName(typ)
	if lit == nil || t.cat == nil || castTargetTakesStringLiteral(name) {
		return nil
	}
	if info := t.c.Type(t.c.TypeOID(typ)); info == nil || info.Category == 'S' || info.TypType == 'p' {
		return nil
	}
	_, _, err := t.input(catalog.Type{Name: name}, lit)
	return err
}

// input reads the literal as a value of the type.
func (t literalTyper) input(typ catalog.Type, lit *StringConst) (string, bool, error) {
	im := catalog.BaseInMemory(t.cat)
	if im == nil || InputLiteral == nil || PruneEnv == nil {
		return "", false, nil
	}
	settings := DefaultPlannerSettings()
	if st := planStateOf(t.cat); st != nil && st.settings.DateStyle != "" {
		settings = st.settings
		if settings.Literals != nil {
			settings.Literals.TypedLiteral(lit.pos, setOpTypeName(typ), lit.Value)
		}
	}
	text, ok, err := InputLiteral(PruneEnv(im, settings), typ, lit.Value, lit.pos)
	if pe, isPlan := err.(*PlanError); isPlan {
		pe.literal = true
	}
	return text, ok, err
}

// coerceListLiterals is coerceLiterals for x IN (...) and x op ANY|ALL (array)
// (transformAExprIn and make_scalar_array_op).
func coerceListLiterals(cat catalog.Catalog, in *InExpr) error {
	if cat == nil || in.Plan != nil || len(in.List) == 0 {
		return nil
	}
	t := newLiteralTyper(cat)
	op := parser.OpEq.String()
	if in.AnyOp != 0 {
		op = in.AnyOp.String()
	} else if in.Negated || in.NotEqualAny {
		op = parser.OpNe.String()
	}
	if in.Quantified && !in.SplicedArray {
		lit := openLiteral(in.List[0])
		if lit == nil || len(in.List) != 1 || openLiteral(in.Operand) != nil {
			return nil
		}
		elem := t.c.Type(t.literalType(op, t.operandType(in.Operand), false))
		if elem == nil || elem.Array == 0 || elem.Subscript == 'a' {
			return nil
		}
		name := t.c.GoopgTypeName(elem.OID)
		text, ok, err := t.input(catalog.Type{Name: name, IsArray: true}, lit)
		if err == nil && ok && !castTargetTakesStringLiteral(elem.Name) {
			c := *lit
			c.Value = text
			in.List[0] = &c
		}
		if err == nil && elem.TypType == 'e' {
			in.List[0] = &CastExpr{pos: lit.pos, Operand: in.List[0], TargetType: name + "[]", SourceType: UnknownTypeName, Explicit: true}
		}
		return err
	}
	// The constants are one array of their common type.
	var constants []Expr
	if !in.SplicedArray {
		constants = append(constants, in.Operand)
	}
	row := rowElements(in.Operand) != nil
	for _, e := range in.List {
		if !exprContainsColumnRef(e) || in.SplicedArray {
			constants = append(constants, e)
		}
	}
	common := t.commonType(constants)
	if info := t.c.Type(t.c.GetBaseType(common)); info == nil || info.Array == 0 || info.Subscript == 'a' {
		common = 0
	}
	if in.SplicedArray {
		if common == 0 {
			for _, e := range in.List {
				if openLiteral(e) == nil {
					return nil
				}
			}
			// An ARRAY of literals only is a text[].
			return checkOperandTypes(cat, in.pos, op, in.Operand, &StringConst{pos: in.List[0].Pos(), Type: catalog.Type{Name: "text"}})
		}
		for i := range in.List {
			if err := t.coerce(&in.List[i], common); err != nil {
				return err
			}
		}
		return coerceLiterals(cat, in.pos, op, &in.Operand, &in.List[0])
	}
	for i, e := range in.List {
		if row || common == 0 || exprContainsColumnRef(e) {
			if err := coerceLiterals(cat, in.pos, op, &in.Operand, &in.List[i]); err != nil {
				return err
			}
			continue
		}
		if err := t.coerce(&in.List[i], common); err != nil {
			return err
		}
	}
	if common != 0 {
		if err := t.coerce(&in.Operand, t.literalType(op, common, true)); err != nil {
			return err
		}
	}
	if row {
		return nil
	}
	return checkComparisonExists(cat, in.pos, op, in.Operand, in.List[0])
}

// commonType is select_common_type, 0 if there is none or only literals.
func (t literalTyper) commonType(es []Expr) (oid uint32) {
	var types []uint32
	for _, e := range es {
		if _, null := e.(*NullConst); null || openLiteral(e) != nil {
			continue
		}
		typ := t.operandType(e)
		if typ == 0 {
			return 0
		}
		types = append(types, typ)
	}
	if len(types) == 0 {
		return 0
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			oid = 0
		}
	}()
	return t.c.SelectCommonType(types)
}

// checkCoercedLiterals reads the literals that coerceCommonTypeArgs has cast.
func checkCoercedLiterals(cat catalog.Catalog, args []Expr) error {
	if cat == nil {
		return nil
	}
	for i, e := range args {
		c, ok := e.(*CastExpr)
		if !ok || c.Explicit || c.SourceType != UnknownTypeName {
			continue
		}
		t := newLiteralTyper(cat)
		in := c.Operand
		if err := t.coerce(&in, t.named(catalog.Type{Name: c.TargetType})); err != nil {
			return err
		}
		if in != c.Operand {
			args[i] = in
		}
	}
	return nil
}

func operatorName(op parser.OpCode) string { return parsefunc.BinaryOpNames[op] }

// coerceCaseLiterals types the literals among the results of a CASE and in the
// comparisons of CASE x WHEN.
func coerceCaseLiterals(cat catalog.Catalog, c *CaseExpr) error {
	results := make([]Expr, 0, len(c.Whens)+1)
	for i := range c.Whens {
		results = append(results, c.Whens[i].Then)
	}
	if c.Else != nil {
		results = append(results, c.Else)
	}
	if err := coerceCommonLiterals(cat, results); err != nil {
		return err
	}
	for i := range c.Whens {
		c.Whens[i].Then = results[i]
	}
	if c.Else != nil {
		c.Else = results[len(c.Whens)]
	}
	if c.Operand == nil || openLiteral(c.Operand) != nil {
		return nil // CASE 'x' compares texts
	}
	for i := range c.Whens {
		if err := coerceLiterals(cat, c.Whens[i].When.Pos(), "=", &c.Operand, &c.Whens[i].When); err != nil {
			return err
		}
	}
	if cat == nil {
		return nil
	}
	// numeric = integer casts the integer.
	t := newLiteralTyper(cat)
	if t.operandType(c.Operand) != parsefunc.NumericOID {
		return nil
	}
	for i := range c.Whens {
		when := &c.Whens[i].When
		switch have := t.operandType(*when); have {
		case parsefunc.Int2OID, parsefunc.Int4OID, parsefunc.Int8OID:
			if n, ok := (*when).(*IntegerConst); ok {
				*when = &NumericConst{pos: n.pos, Value: strconv.FormatInt(n.Value, 10)}
				continue
			}
			cast, err := coerceCast(cat, &CastExpr{pos: (*when).Pos(), Operand: *when, TargetType: "numeric", SourceType: t.c.GoopgTypeName(have)}, parsefunc.CoerceImplicit)
			if err != nil {
				return err
			}
			*when = cast
		}
	}
	return nil
}

// coerceCaseResults casts the results of a CASE to their common type.
func coerceCaseResults(cat catalog.Catalog, c *CaseExpr) error {
	branches := make([]Expr, 0, len(c.Whens)+1)
	for _, w := range c.Whens {
		branches = append(branches, w.Then)
	}
	if err := checkCollations(cat, append(branches, c.Else)...); err != nil {
		return err
	}
	results := []*Expr{}
	if c.Else != nil {
		results = append(results, &c.Else) // comes first in transformCaseExpr
	}
	for i := range c.Whens {
		results = append(results, &c.Whens[i].Then)
	}
	if cat == nil || c.PlaceHolder {
		return nil
	}
	t := newLiteralTyper(cat)
	es := make([]Expr, len(results))
	for i, r := range results {
		es[i] = *r
	}
	typ := t.commonType(es)
	if typ == 0 && !slices.ContainsFunc(es, func(e Expr) bool { return openLiteral(e) == nil && !t.knows(e) }) {
		if _, _, _, err := selectCommonType("CASE", es); err != nil {
			return err
		}
	}
	if typ == 0 || t.c.GetBaseType(typ) != typ {
		return nil
	}
	name := t.c.GoopgTypeName(typ)
	for _, r := range results {
		if _, null := (*r).(*NullConst); null {
			continue
		}
		if err := t.coerce(r, typ); err != nil {
			return err
		}
		from := UnknownTypeName
		if openLiteral(*r) == nil {
			have := t.operandType(*r)
			if have == typ {
				continue
			}
			if !t.c.CanCoerceType([]uint32{have}, []uint32{typ}, parsefunc.CoerceImplicit) {
				context := "CASE/WHEN"
				if r == &c.Else {
					context = "CASE/ELSE"
				}
				return &PlanError{Pos: exprStartPos(*r), Code: "42846", Message: fmt.Sprintf("%s could not convert type %s to %s",
					context, t.c.FormatTypeBE(have), t.c.FormatTypeBE(typ))}
			}
			from = t.c.GoopgTypeName(have)
		} else if typ == parsefunc.TextOID {
			continue // what goopg takes a string for
		}
		if n, ok := (*r).(*IntegerConst); ok && name == "numeric" {
			*r = &NumericConst{pos: n.pos, Value: strconv.FormatInt(n.Value, 10)}
			continue
		}
		cast, err := coerceCast(cat, &CastExpr{pos: (*r).Pos(), Operand: *r, TargetType: name, SourceType: from}, parsefunc.CoerceImplicit)
		if err != nil {
			return err
		}
		*r = cast
	}
	return nil
}

// coerceCommonArgs is coerceCommonTypeArgs with the values of the literals read.
func coerceCommonArgs(cat catalog.Catalog, fc *FuncCall) error {
	if fc.Name == "array_construct" {
		if err := checkCollations(cat, fc.Args...); err != nil {
			return err
		}
	}
	if strings.EqualFold(fc.Name, "nullif") && len(fc.Args) == 2 {
		if err := coerceLiterals(cat, fc.pos, "=", &fc.Args[0], &fc.Args[1]); err != nil {
			return err
		}
	}
	common := false
	switch strings.ToLower(fc.Name) {
	case "position", "strpos", "overlay", "btrim", "ltrim", "rtrim":
		if t := newLiteralTyper(cat); cat != nil && len(fc.Args) > 1 && (t.isBytea(fc.Args[0]) || t.isBytea(fc.Args[1])) {
			return coerceCommonLiterals(cat, fc.Args[:2])
		}
	case "coalesce", "greatest", "least", "array_construct":
		common = true
		if err := coerceCommonLiterals(cat, fc.Args); err != nil {
			return err
		}
	}
	if err := coerceCommonTypeArgs(fc); err != nil || !common {
		return err
	}
	return checkCoercedLiterals(cat, fc.Args)
}

// coerceCommonLiterals gives the untyped literals among es the common type of the
// others, whichever type that is.
func coerceCommonLiterals(cat catalog.Catalog, es []Expr) error {
	if cat == nil || !slices.ContainsFunc(es, func(e Expr) bool { return openLiteral(e) != nil }) {
		return nil
	}
	t := newLiteralTyper(cat)
	common := t.commonType(es)
	for i := range es {
		if err := t.coerce(&es[i], common); err != nil {
			return err
		}
	}
	return nil
}

// typedLiteralText is the literal below the cast that literalTyper.coerce has made,
// in the form of the statistics.
func typedLiteralText(e Expr) *StringConst {
	c, ok := e.(*CastExpr)
	if !ok || c.Explicit || c.SourceType != UnknownTypeName {
		return nil
	}
	s, _ := c.Operand.(*StringConst)
	return s
}

// rowElements are the elements of a row constructor.
func rowElements(e Expr) []Expr {
	if x, ok := RowConstructor(e); ok {
		return x.Elems
	}
	if x, ok := e.(*FuncCall); ok && x.Name == "row" && x.Operator == "" && x.RoutineOID == 0 {
		return x.Args
	}
	return nil
}

// checkComparisonExists looks up the comparison of a type that has not every one.
func checkComparisonExists(cat catalog.Catalog, pos int, op string, l, r Expr) error {
	switch op {
	case "=", "<>", "<", "<=", ">", ">=":
	default:
		return nil
	}
	if !hasNoComparison(op, exprType(l)) && !hasNoComparison(op, exprType(r)) {
		return nil
	}
	return arrayOperatorError(cat, pos, parser.OperatorName{Name: op}, l, r)
}

// hasNoComparison says that no built-in operator op takes the type.
func hasNoComparison(op string, t catalog.Type) bool {
	if t.IsArray {
		return false
	}
	switch t.Name {
	case "json", "xml", "jsonpath", "polygon", "refcursor", "txid_snapshot":
		return true
	case "point":
		return op != "<>"
	case "aclitem", "cid", "line":
		return op != "="
	case "xid":
		return op != "=" && op != "<>"
	case "box", "path":
		return op == "<>"
	}
	return false
}

// checkOperandTypes looks up the comparison of two different types, unless both are
// numbers: the analyzer does that only for the columns of tables in WHERE.
func checkOperandTypes(cat catalog.Catalog, pos int, op string, l, r Expr) error {
	switch op {
	case "=", "<>", "<", "<=", ">", ">=":
	default:
		return nil
	}
	t := newLiteralTyper(cat)
	if !t.knows(l) || !t.knows(r) {
		return nil
	}
	lt, rt := t.c.GetBaseType(t.operandType(l)), t.c.GetBaseType(t.operandType(r))
	if lt == rt || isNumber(lt) && isNumber(rt) {
		return nil
	}
	for _, oid := range []uint32{lt, rt} {
		if info := t.c.Type(oid); info == nil || !strings.ContainsRune("NBDTEUISVZ", rune(info.Category)) {
			return nil
		}
	}
	return arrayOperatorError(cat, pos, parser.OperatorName{Name: op}, l, r)
}

// knows says that the type of e, which is not a literal, is not a guess.
func (t literalTyper) knows(e Expr) (known bool) {
	if isTextValue(e) || isConditionLeaf(e) {
		return true
	}
	_, outer := e.(*OuterColumnRef)
	_, boolean := e.(*BooleanConst)
	_, typed := e.(*TypedStringLit)
	_, cast := e.(*CastExpr)
	x, call := e.(*FuncCall)
	op, binary := e.(*BinaryOp)
	if minus, ok := e.(*UnaryOp); ok {
		return t.knows(minus.Operand)
	}
	if binary && (!t.knows(op.Left) || !t.knows(op.Right)) {
		return false
	}
	if call || binary {
		defer func() {
			if p := recover(); p != nil {
				if _, ok := p.(parsefunc.Unresolved); !ok {
					panic(p)
				}
			}
		}()
		return binary && t.expr(op) != 0 || call && t.call(x) != 0
	}
	if x, ok := e.(*SubqueryExpr); ok {
		p, ok := x.Plan.(*Project)
		return ok && len(p.Targets) == 1 && openLiteral(p.Targets[0]) == nil && t.knows(p.Targets[0])
	}
	return outer || boolean || typed || cast
}

func isNumber(oid uint32) bool {
	switch oid {
	case parsefunc.Int2OID, parsefunc.Int4OID, parsefunc.Int8OID, parsefunc.Float4OID, parsefunc.Float8OID, parsefunc.NumericOID:
		return true
	}
	return false
}

// isTextValue says that e is a text and not a literal.
func isTextValue(e Expr) bool {
	text := func(t catalog.Type) bool {
		return !t.IsArray && (t.Name == "text" || t.Name == "varchar")
	}
	if x, ok := e.(*CastExpr); ok {
		return x.Explicit && text(catalog.Type{Name: x.TargetType})
	}
	if x, ok := e.(*ParamRef); ok {
		return text(x.Type)
	}
	if x, ok := e.(*StringConst); ok {
		return !x.BitString && text(x.Type)
	}
	if x, ok := e.(*SubqueryExpr); ok {
		// The type of an output column can be a guess, that of these is not.
		p, ok := x.Plan.(*Project)
		return ok && len(p.Targets) == 1 && (openLiteral(p.Targets[0]) != nil || isTextValue(p.Targets[0]))
	}
	return false
}

// raisesError says that a condition which is about to be removed raises an error in parse
// analysis or when its constants are folded, both of which come before the removal
// (preprocess_expression). all says that the analysis has not seen the types of all
// columns, so that any error counts, not only that of a literal.
func raisesError(on parser.Expr, tables map[string]*catalog.Table, cat catalog.Catalog, all bool) bool {
	tbls, aliases := namedTables(tables)
	x, err := ResolveExprOver(on, cat, "JOIN/ON", tbls, aliases)
	if err != nil {
		return all || IsLiteralError(err)
	}
	if _, err := foldValue(x, cat); err != nil {
		return true
	}
	return all && CheckExprOver(on, cat, tbls, aliases) != nil
}

func namedTables(tables map[string]*catalog.Table) (tbls []*catalog.Table, aliases []string) {
	for alias, t := range tables {
		if alias == mergedColumnsKey || t == nil {
			continue
		}
		tbls, aliases = append(tbls, t), append(aliases, alias)
	}
	return tbls, aliases
}

// IsLiteralError says that a literal is not valid for its type: parse analysis
// raises this error, so also statements raise it that only store a query.
func IsLiteralError(err error) bool {
	var pe *PlanError
	return errors.As(err, &pe) && pe.literal
}
