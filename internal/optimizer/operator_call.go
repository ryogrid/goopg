package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/tsearch"
)

// OperatorCall is an operator expression resolved through pg_operator, as an
// OpExpr or ScalarArrayOpExpr names its operator and function. The FuncCall
// that carries it has the function's name and the operands as arguments.
type OperatorCall struct {
	OID    uint32
	Schema string
	Name   string
	// Quantifier is "ANY" or "ALL" for `x op ANY (array)`; Elem is then the
	// type the array's elements are passed as.
	Quantifier string
	Elem       string
	// Proc is the function. ProcSchema is empty for a built-in one, and
	// Code is then the built-in operator that is the same function, if there is
	// one with an OpCode.
	Proc       uint32
	ProcSchema string
	ProcName   string
	Code       parser.OpCode
	Strict     bool
	Volatile   byte
	Cost       float64
	// Restrict is the built-in operator whose estimator oprrest names, of
	// OpUnknown for none.
	Restrict parser.OpCode
	// Selectivity is what the restriction estimator returns without statistics, 0 for one
	// that is not known.
	Selectivity float64
	// Merges and Hashes say that it is mergejoinable and hashjoinable.
	Merges, Hashes bool
	// Equality has the operand types of the built-in "=" with the same function.
	Equality [2]string
	// Coerced marks the operands that got an implicit cast.
	Coerced [2]bool
	// Types are those of a polymorphic function in this call.
	Types *RoutineTypes
}

// OperatorResolution is the answer of ResolveOperator.
type OperatorResolution struct {
	Call *OperatorCall
	// Builtin is set for an operator of pg_catalog; the rest is then unset.
	// Next to an error it says that no user-defined operator is involved.
	Builtin bool
	// Coerce names the type each operand has to be cast to, "" for none.
	Coerce [2]string
	// Result is the operator's result type.
	Result string
	// Display is the operator as ruleutils.c prints it (generate_operator_name).
	Display string
	// BuiltinOperator is the symbol of the built-in operator with the same
	// function.
	BuiltinOperator string
}

// estimators maps pg_proc's restriction estimators to a built-in operator that
// is estimated by them.
var estimators = map[uint32]parser.OpCode{
	101: parser.OpEq, 102: parser.OpNe, 103: parser.OpLt, 104: parser.OpGt, 336: parser.OpLe, 337: parser.OpGe,
}

// defaultSelectivity is for the estimators that goopg does not have: those of geo_selfuncs.c,
// network_selfuncs.c, rangetypes_selfuncs.c and matchingsel.
func defaultSelectivity(o *parsefunc.OperInfo) float64 {
	switch o.Restrict {
	case 139: // areasel
		return 0.005
	case 1300: // positionsel
		return 0.1
	case 1302: // contsel
		return 0.001
	case 3560: // networksel
		if o.Name == "&&" {
			return 0.01
		}
		return 0.005
	case 5040: // matchingsel
		return 0.01
	case 3169, 4243: // rangesel, multirangesel
		switch o.Name {
		case "&&":
			return 0.01
		case "@>", "<@":
			return 0.005
		}
		return defaultGenericSelectivity
	}
	return 0
}

// analysisError gives an error of package parsefunc its position.
func analysisError(pos int, err error) error {
	if e, ok := err.(*parsefunc.Error); ok {
		return &PlanError{Pos: pos, Code: e.Code, Message: e.Message, Detail: e.Detail, Hint: e.Hint}
	}
	return err
}

// ResolveOperator selects an operator for the operands as parse_oper.c does; the
// error is a *PlanError.
func ResolveOperator(cat catalog.Catalog, pos int, op parser.OperatorName, args []Expr) (res *OperatorResolution, err error) {
	c := parsefunc.NewCatalog(cat)
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(parsefunc.Unresolved)
			if !ok {
				panic(p)
			}
			res, err = &OperatorResolution{Builtin: true}, &PlanError{Pos: pos, Code: "0A000", Message: "cannot resolve operator " + op.String() + ": " + u.Reason}
		}
	}()
	given := argTyper{c}.args(args)
	o, err := c.ResolveOperator(op, given)
	if err != nil || o.Builtin {
		return &OperatorResolution{Builtin: o.Builtin}, analysisError(pos, err)
	}
	p := o.Proc
	call := &OperatorCall{OID: o.OID, Schema: o.Schema, Name: o.Name, Quantifier: op.Quantifier,
		Proc: p.OID, ProcSchema: p.Schema, ProcName: p.Name, Strict: p.Strict, Volatile: p.Volatile, Cost: p.Cost, Restrict: estimators[o.Restrict], Selectivity: defaultSelectivity(o.OperInfo)}
	if op.Quantifier == "" && len(args) == 2 {
		call.Merges, call.Hashes = joinableOperator(cat, o.OID)
		if left, right := builtinEquality(cat, p.OID); left != 0 {
			call.Equality = [2]string{c.GoopgTypeName(left), c.GoopgTypeName(right)}
		}
	}
	if o.Elem != 0 {
		call.Elem = c.GoopgTypeName(o.Elem)
	}
	actual := make([]uint32, len(given))
	for i, g := range given {
		actual[i] = g.Type
	}
	if op.Quantifier != "" {
		actual[1] = o.Elem
	}
	call.Types = ActualTypes(c, p.OID, actual)
	res = &OperatorResolution{Call: call, Result: c.GoopgTypeName(o.RetType), Display: o.Display, BuiltinOperator: o.BuiltinName}
	for i, t := range o.Coerce {
		if t != 0 {
			res.Coerce[i] = c.GoopgTypeName(t)
		}
	}
	return res, nil
}

// joinableOperator is op_mergejoinable with get_mergejoin_opfamilies, and
// op_hashjoinable: a btree family has to have the operator as its "=".
func joinableOperator(cat catalog.Catalog, oid uint32) (merges, hashes bool) {
	im := catalog.BaseInMemory(cat)
	if im == nil {
		return false, false
	}
	op := im.LookupUserOperatorByOID(oid)
	if op == nil {
		return false, false
	}
	merges = op.CanMerge && slices.ContainsFunc(im.ListAmOpMembers(), func(m *catalog.AmOpMember) bool {
		return m.OperOID == oid && m.Method == btreeAccessMethod && m.Strategy == 3
	})
	return merges, op.CanHash
}

// builtinEquality finds the built-in "=" of a function, which may be an alias made
// with LANGUAGE internal, and returns its operand types.
func builtinEquality(cat catalog.Catalog, proc uint32) (left, right uint32) {
	oids := []uint32{proc}
	if im := catalog.BaseInMemory(cat); im != nil && proc >= catalog.FirstUserOID {
		r := im.Routines().LookupByOID(proc)
		if r == nil || r.Language != "internal" {
			return 0, 0
		}
		oids = catalog.BuiltinProcOIDsByName(r.Body)
	}
	for _, e := range catalog.BuiltinOperatorsByName("=") {
		if slices.Contains(oids, e.Code) {
			return e.LeftType, e.RightType
		}
	}
	return 0, 0
}

// joinableEqualities makes a merge or hash clause of a user-defined operator
// that is joinable and whose function is that of the built-in "=". goopg cannot
// sort or hash with other support functions, and EXPLAIN prints a key as "=".
func joinableEqualities(list []Expr, spans []leafSpan) []Expr {
	for i, e := range list {
		x, ok := e.(*FuncCall)
		if !ok || !joinableCall(x) || x.Op.Equality[0] == "" || x.Operator != "=" {
			continue
		}
		l, okL := relidsOfExpr(x.Args[0], spans)
		r, okR := relidsOfExpr(x.Args[1], spans)
		if okL && okR && l != 0 && r != 0 && !relsOverlap(l, r) {
			// The function takes the operands as they are stored.
			relabel := func(e Expr, typ string) Expr {
				if from := exprType(e).Name; from != typ {
					return &CastExpr{pos: e.Pos(), Operand: e, TargetType: typ, SourceType: from}
				}
				return e
			}
			list[i] = &BinaryOp{pos: x.pos, Op: parser.OpEq,
				Left: relabel(x.Args[0], x.Op.Equality[0]), Right: relabel(x.Args[1], x.Op.Equality[1]),
				NoMerge: !x.Op.Merges, NoHash: !x.Op.Hashes}
		}
	}
	return list
}

// joinableCall is check_mergejoinable or check_hashjoinable for the call of a
// user-defined operator.
func joinableCall(x *FuncCall) bool {
	return x.Op != nil && (x.Op.Merges || x.Op.Hashes) && x.Op.Volatile != 'v' && len(x.Args) == 2
}

// resolveNamedOperator is make_op for an operator without an OpCode.
func resolveNamedOperator(cat catalog.Catalog, in operands, pos int, op parser.OperatorName, args []Expr) (Expr, error) {
	unsupported := &PlanError{Pos: pos, Code: "0A000", Message: fmt.Sprintf("unsupported operator %q", op.Name)}
	if cat == nil { // see ResolveIndexPredicate
		return nil, unsupported
	}
	r, err := ResolveOperator(cat, pos, op, args)
	if err != nil {
		return nil, err
	}
	if r.Builtin {
		// The operators for a byte by byte comparison of records (rowtypes.c).
		if name := map[string]string{"*=": "record_image_eq", "*<>": "record_image_ne"}[op.Name]; name != "" {
			return &FuncCall{pos: pos, Name: name, Args: args, ReturnType: "bool"}, nil
		}
		return nil, unsupported
	}
	if !catalog.IsStoredName(op.Schema) {
		noteUserOperator(cat, pos, r.Call.OID)
	}
	call, err := operatorFuncCall(cat, pos, r, args)
	if err != nil {
		return nil, err
	}
	return inlineOperator(cat, in, call)
}

// inlineOperator is inlineResolved for the function of a user's operator.
func inlineOperator(cat catalog.Catalog, in operands, e Expr) (Expr, error) {
	fc, ok := e.(*FuncCall)
	if !ok || fc.Op == nil || fc.Op.ProcSchema == "" {
		return e, nil
	}
	if rs := cat.Routines(); rs != nil {
		noteRoutine(cat, rs.LookupByOID(fc.Op.Proc))
	}
	var err error
	if fc.Collation, err = in.collation(); err != nil {
		return nil, err
	}
	return inlineResolved(cat, fc)
}

// resolveOverloadedOperator looks for a user-defined operator with the symbol
// of a built-in one. ok is false when the built-in operators decide.
func resolveOverloadedOperator(cat catalog.Catalog, in operands, pos int, code parser.OpCode, args ...Expr) (e Expr, ok bool, err error) {
	return resolveOperatorIn(cat, in, "", pos, code, args...)
}

// resolveBinaryOp is resolveOverloadedOperator for the operator of x, which can be
// OPERATOR(pg_catalog.op).
func resolveBinaryOp(cat catalog.Catalog, ctx *resolveContext, x *parser.BinaryOp, l, r Expr) (e Expr, ok bool, err error) {
	schema := ""
	if x.PgCatalog {
		schema = "pg_catalog"
	}
	return resolveOperatorIn(cat, operands{ctx, []parser.Expr{x.Left, x.Right}}, schema, x.Pos(), x.Op, l, r)
}

func resolveOperatorIn(cat catalog.Catalog, in operands, schema string, pos int, code parser.OpCode, args ...Expr) (e Expr, ok bool, err error) {
	if code == parser.OpAnd || code == parser.OpOr || code == parser.OpNot {
		cast := false
		for i, a := range args {
			if err := coerceOperandToBoolean(cat, &args[i], code.String()); err != nil {
				return nil, false, err
			}
			cast = cast || args[i] != a
		}
		if !cast {
			return nil, false, nil
		}
		if len(args) == 1 {
			return &UnaryOp{pos: pos, Op: code, Operand: args[0]}, true, nil
		}
		return &BinaryOp{pos: pos, Op: code, Left: args[0], Right: args[1]}, true, nil
	}
	if cat == nil {
		return nil, false, nil
	}
	for i, a := range args {
		if b := overBaseType(cat, a); b != a && isRangeType(cat, exprType(b)) {
			args[i] = b
		}
	}
	if slices.ContainsFunc(args, IsTextSearchValue) || slices.ContainsFunc(args, func(e Expr) bool { return hasProcOperators(cat, e, code) }) || mixedRanges(cat, args) || containsUnknown(code, args) {
		if r, err := ResolveOperator(cat, pos, parser.OperatorName{Schema: schema, Name: code.String()}, args); err != nil || !r.Builtin {
			if err != nil {
				return nil, false, err
			}
			e, err := operatorFuncCall(cat, pos, r, args)
			return e, err == nil, err
		}
	}
	if e, err := castBuiltinOperator(cat, pos, code, args); e != nil || err != nil {
		return e, err == nil, err
	}
	name := code.String()
	if !catalog.UserOperatorNamed(cat, name) {
		return nil, false, nil
	}
	r, err := ResolveOperator(cat, pos, parser.OperatorName{Schema: schema, Name: name}, args)
	// goopg's built-in operators take more operands than PostgreSQL's and raise
	// their own errors: both stay the same when some user operator exists.
	if r != nil && r.Builtin {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	noteUserOperator(cat, pos, r.Call.OID)
	if e, err = operatorFuncCall(cat, pos, r, args); err != nil {
		return nil, false, err
	}
	e, err = inlineOperator(cat, in, e)
	return e, err == nil, err
}

// HasProcOperators is hasProcOperators for an expression of PL/pgSQL.
func HasProcOperators(cat catalog.Catalog, e Expr, code parser.OpCode) bool {
	return hasProcOperators(cat, e, code)
}

// hasProcOperators: the operators of the type, or some of them, are calls of functions
// (parsefunc.Implemented).
func hasProcOperators(cat catalog.Catalog, e Expr, code parser.OpCode) bool {
	t := exprType(e)
	if isRangeType(cat, t) {
		switch code { // which joins and indexes know
		case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
			return false
		}
		return true
	}
	switch t.Name {
	case "pg_lsn":
		return !t.IsArray && (code == parser.OpAdd || code == parser.OpSub)
	case "inet", "cidr", "point", "box", "path", "circle", "lseg", "line", "polygon":
		return !t.IsArray
	case "jsonb":
		return !t.IsArray && code == parser.OpSub
	}
	return false
}

// overBaseType is an operand of a built-in operator: a domain's operators are
// those of its base type (oper() through getBaseType).
func overBaseType(cat catalog.Catalog, e Expr) Expr {
	name := exprType(e).Name
	if cat == nil || name == "" || name == "text" || name == "unknown" || name == "record" || catalog.TypeNameToOID(name) != catalog.OIDText {
		return e
	}
	c := parsefunc.NewCatalog(cat)
	if base, ok := c.IsDomain(argTyper{c}.named(exprType(e))); ok {
		return &CastExpr{pos: e.Pos(), Operand: e, TargetType: c.GoopgTypeName(base), SourceType: name}
	}
	return e
}

// checkArrayOperator refuses a literal compared with a record, and looks up the
// operator if an operand is an array: the analyzer leaves both to the planner.
func checkArrayOperator(cat catalog.Catalog, pos int, op parser.OpCode, l, r Expr) error {
	if err := checkRecordOperand(cat, op, l, r); err != nil {
		return err
	}
	// The analyzer does not know the types of the parameters.
	if !hasArrayType(l) && !hasArrayType(r) && !isTypedParam(l) && !isTypedParam(r) && !NoArithmetic(cat, op, l, r) {
		return nil
	}
	name, ok := parsefunc.BinaryOpNames[op] // LIKE is ~~
	if !ok {
		return nil
	}
	return arrayOperatorError(cat, pos, parser.OperatorName{Name: name}, l, r)
}

func hasArrayType(e Expr) bool {
	_, sublink := e.(*ArraySubqueryExpr)
	t := exprType(e)
	return sublink || t.IsArray || strings.HasSuffix(t.Name, "[]")
}

// checkArrayList is checkArrayOperator for an array compared with the members of a
// list or by ANY and ALL.
func checkArrayList(cat catalog.Catalog, x *parser.InExpr, l Expr, list []Expr) error {
	if !hasArrayType(l) && !x.Quantified && !x.AllOp {
		if comparesAsCommonType(cat, x, l, list) {
			return nil
		}
	} else if !hasArrayType(l) && !(x.Quantified && hasCertainType(l) && !slices.ContainsFunc(list, func(e Expr) bool { return !hasCertainType(e) })) {
		return nil
	}
	op := parser.OperatorName{Name: "="}
	switch {
	case x.AnyOp != 0:
		if op.Name = parsefunc.BinaryOpNames[x.AnyOp]; op.Name == "" {
			return nil
		}
	case x.Negated || x.NotEqualAny:
		op.Name = "<>"
	}
	if x.PgCatalog {
		op.Schema = "pg_catalog"
	}
	if x.Quantified {
		op.Quantifier = "ANY"
		if x.AllOp {
			op.Quantifier = "ALL"
		}
		if x.SplicedArray {
			list = []Expr{&FuncCall{pos: x.Pos(), Name: "array_construct", Args: list}}
		}
	}
	for _, e := range list {
		if err := arrayOperatorError(cat, x.Pos(), op, l, e); err != nil {
			return err
		}
	}
	return nil
}

// comparesAsCommonType reports that `l IN (list)` needs no look for an operator of each
// item (transformAExprIn), or that the types are not known.
func comparesAsCommonType(cat catalog.Catalog, x *parser.InExpr, l Expr, list []Expr) bool {
	if _, row := l.(*RowExpr); row || cat == nil || x.AnyOp != 0 || isUntypedLiteral(l) || allModelled(append([]Expr{l}, list...)) {
		return true
	}
	c := parsefunc.NewCatalog(cat)
	common := []uint32{typeOrZero(c, l)}
	if common[0] == 0 || common[0] == parsefunc.RecordOID {
		return true
	}
	constants := 0
	for _, e := range list {
		t := typeOrZero(c, e)
		if t == 0 || t == parsefunc.RecordOID {
			return true
		}
		if !exprContainsColumnRef(e) {
			common = append(common, t)
			constants++
		}
	}
	if constants < len(list) || constants < 2 {
		return false
	}
	t := c.SelectCommonType(common)
	return t != 0 && c.VerifyCommonType(t, common)
}

// allModelled reports that selectCommonType knows the types of the expressions, or that
// they are all the same.
func allModelled(es []Expr) bool {
	var first catalog.Type
	same, modelled := true, true
	for _, e := range es {
		if e == nil || isUnknownTypedArg(e) || isOpenParam(e) {
			continue
		}
		t := exprType(e)
		if first.Name == "" {
			first = t
		}
		same = same && t.Name == first.Name && t.IsArray == first.IsArray
		if modelled {
			_, _, ok := commonTypeCategory(commonTypeCanonical(t.Name))
			modelled = ok && !t.IsArray
		}
		if !same && !modelled {
			return false
		}
	}
	return true
}

// isOpenParam reports a parameter whose type its use will tell (deduceNode).
func isOpenParam(e Expr) bool {
	p, ok := e.(*ParamRef)
	return ok && (p.Type.Name == "" || p.Type.Name == UnknownTypeName)
}

// hasCertainType is isConditionLeaf, or a cast or a string.
func hasCertainType(e Expr) bool {
	_, cast := e.(*CastExpr)
	_, literal := e.(*StringConst)
	return cast || literal || isConditionLeaf(e)
}

// arrayOperatorError reports an operator that does not exist, unless a type is not
// known for certain or an operator of a user may be meant.
func arrayOperatorError(cat catalog.Catalog, pos int, op parser.OperatorName, l, r Expr) error {
	if cat == nil {
		return nil
	}
	res, err := ResolveOperator(cat, pos, op, []Expr{l, r})
	if e, ok := err.(*PlanError); ok && e.Code != "0A000" && res != nil && res.Builtin {
		return err
	}
	return nil
}

// OtherCategories says that op compares values of two built-in types without a common
// type, such as a date and a number.
func OtherCategories(op parser.OpCode, l, r Expr) bool {
	switch op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		return false
	}
	lt, rt := exprType(l), exprType(r)
	if lt.Name == rt.Name || isUntypedLiteral(l) || isUntypedLiteral(r) {
		return false
	}
	c := builtinTypes()
	lo, ro := c.TypeOID(lt), c.TypeOID(rt)
	if lo == 0 || ro == 0 || lo == parsefunc.UnknownOID || ro == parsefunc.UnknownOID {
		return false
	}
	lc, _ := c.Category(lo)
	rc, _ := c.Category(ro)
	return lc != rc
}

// NoArithmetic says that an operator of arithmetic, or one of patterns, has
// operands for which it may not exist.
func NoArithmetic(cat catalog.Catalog, op parser.OpCode, l, r Expr) bool {
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
		return hasNoArithmetic(cat, l) || hasNoArithmetic(cat, r) || isUntypedLiteral(l) && isUntypedLiteral(r)
	case parser.OpRegexMatch, parser.OpRegexIMatch, parser.OpRegexNoMatch, parser.OpRegexINoMatch,
		parser.OpLike, parser.OpNotLike, parser.OpILike, parser.OpNotILike:
		return isNoText(l) || isNoText(r)
	}
	return false
}

// hasNoArithmetic: + - * / % take an operand of this type only through a cast.
func hasNoArithmetic(cat catalog.Catalog, e Expr) bool {
	if isUntypedLiteral(e) {
		return false
	}
	switch t := exprType(e); t.Name {
	case "text", "varchar", "bpchar", "char", "name", "bool", "boolean", "bytea", "uuid", "json", "jsonb", "record":
		return !t.IsArray
	default:
		return catalog.TypeNameToOID(t.Name) == catalog.OIDText && parsefunc.NewCatalog(cat).IsEnumOrRow(t)
	}
}

func isNoText(e Expr) bool {
	if isUntypedLiteral(e) {
		return false
	}
	switch exprType(e).Name {
	case "", UnknownTypeName, "text", "varchar", "bpchar", "name":
		return false
	}
	return true
}

// unaryOperand is the operand of the built-in prefix operator, coerced if it is a
// literal without a type.
func unaryOperand(cat catalog.Catalog, pos int, op parser.OpCode, operand Expr) (Expr, error) {
	name := map[parser.OpCode]string{parser.OpUnaryNeg: "-", parser.OpUnaryPos: "+", parser.OpBitNot: "~"}[op]
	literal := isUntypedLiteral(operand)
	if cat == nil || name == "" || !literal && !hasNoArithmetic(cat, operand) {
		return operand, nil
	}
	res, err := ResolveOperator(cat, pos, parser.OperatorName{Name: name}, []Expr{operand})
	if e, ok := err.(*PlanError); ok && e.Code != "0A000" && res.Builtin {
		return nil, err
	}
	if literal && op != parser.OpBitNot {
		err := newLiteralTyper(cat).coerce(&operand, parsefunc.Float8OID) // the preferred type
		return operand, err
	}
	return operand, nil
}

func isArrayType(t catalog.Type) bool { return t.IsArray || strings.HasSuffix(t.Name, "[]") }

// isTypedParam says that e is a parameter whose type is known. That of a polymorphic
// argument is known only to the call of the function.
func isTypedParam(e Expr) bool {
	p, ok := e.(*ParamRef)
	return ok && p.Type.Name != "" && !strings.EqualFold(p.Type.Name, UnknownTypeName) &&
		!parsefunc.IsPolymorphic(builtinTypes().TypeOID(p.Type))
}

func noteUserOperator(cat catalog.Catalog, pos int, oid uint32) {
	for cat != nil && oid >= catalog.FirstUserOID {
		if x, ok := cat.(*catalog.SearchPathCatalog); ok && x.OnUserOperator != nil {
			x.OnUserOperator(pos, oid)
			return
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return
		}
		cat = u.Unwrap()
	}
}

// isConditionLeaf says that e has a type that is known for certain.
func isConditionLeaf(e Expr) bool {
	_, column := e.(*ColumnRef)
	_, integer := e.(*IntegerConst)
	_, numeric := e.(*NumericConst)
	return column || integer || numeric
}

// coerceToBoolean is coerce_to_boolean (parse_coerce.c) for the condition of a
// clause: a string literal becomes a boolean.
func coerceToBoolean(cat catalog.Catalog, e *Expr, construct string) error {
	if c := userCasts(cat); c != nil {
		if _, _, user := c.UserCastPathway(parsefunc.BoolOID, typeOrZero(c, *e), parsefunc.CoerceAssignment); user {
			out, err := castTo(cat, c, *e, parsefunc.BoolOID, parsefunc.CoerceAssignment)
			if err == nil {
				*e = out
			}
			return err
		}
	}
	if s, ok := (*e).(*StringConst); ok && !s.BitString && (s.Type.Name == "" || s.Type.Name == UnknownTypeName) {
		*e = &CastExpr{pos: s.Pos(), Operand: s, TargetType: "bool", SourceType: "unknown"}
		return nil
	}
	return requireBoolean(*e, construct)
}

// coerceOperandToBoolean is coerceToBoolean for AND, OR and NOT.
func coerceOperandToBoolean(cat catalog.Catalog, e *Expr, construct string) error {
	if userCasts(cat) == nil {
		return requireBoolean(*e, construct)
	}
	if isUntypedLiteral(*e) {
		return nil
	}
	return coerceToBoolean(cat, e, construct)
}

// requireBoolean is coerce_to_boolean for operators the analyzer cannot type:
// those made by CREATE OPERATOR, and built-in ones with such a namesake.
func requireBoolean(e Expr, construct string) error {
	if x, ok := e.(*FuncCall); ok {
		if x.Op == nil {
			return nil
		}
	} else if x, ok := e.(*BinaryOp); ok {
		// Of the others exprType does not always know that the result is boolean
		// (inet << inet).
		switch x.Op {
		case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
		default:
			return nil
		}
	} else if isConditionLeaf(e) {
	} else if x, ok := e.(*UnaryOp); !ok || x.Op != parser.OpUnaryNeg && x.Op != parser.OpUnaryPos {
		return nil
	}
	t := exprType(e)
	if t.Name == "" || t.Name == UnknownTypeName || t.Name == "bool" || t.Name == "boolean" {
		return nil
	}
	return &PlanError{Pos: leftmostPos(e), Code: "42804",
		Message: fmt.Sprintf("argument of %s must be type boolean, not type %s", construct, catalog.ArgTypeDisplayAlias(t.Name))}
}

// leftmostPos is exprLocation of an operator expression.
func leftmostPos(e Expr) int {
	left := e
	if x, ok := e.(*BinaryOp); ok {
		left = x.Left
	} else if x, ok := e.(*FuncCall); ok && x.Op != nil && len(x.Args) == 2 {
		left = x.Args[0]
	} else {
		return e.Pos()
	}
	if p := leftmostPos(left); p > 0 && p < e.Pos() {
		return p
	}
	return e.Pos()
}

func operatorFuncCall(cat catalog.Catalog, pos int, r *OperatorResolution, args []Expr) (Expr, error) {
	call := *r.Call
	in := make([]Expr, len(args))
	for i, a := range args {
		in[i] = a
		if r.Coerce[i] != "" {
			var err error
			if in[i], err = coerceCast(cat, &CastExpr{pos: a.Pos(), Operand: a, TargetType: r.Coerce[i], SourceType: exprType(a).Name}, parsefunc.CoerceImplicit); err != nil {
				return nil, err
			}
			call.Coerced[i] = true
		}
	}
	fc := &FuncCall{pos: pos, Name: call.ProcName, Args: in, ReturnType: r.Result, Operator: r.Display, Op: &call}
	if call.ProcSchema != "" {
		fc.Name = call.ProcSchema + "." + call.ProcName
		return fc, nil
	}
	// A built-in function runs as the operator it belongs to.
	if call.OID < catalog.FirstUserOID {
		return fc, nil // parsefunc.TextSearchOperator
	}
	if len(in) == 1 {
		switch r.BuiltinOperator {
		case "-":
			call.Code = parser.OpUnaryNeg
		case "+":
			call.Code = parser.OpUnaryPos
		case "~":
			call.Code = parser.OpBitNot
			if isBitStringType(exprType(in[0])) {
				call.Code, fc.Name = parser.OpUnknown, "bitnot"
			}
		}
		return fc, nil
	}
	code := parser.ParseBinaryOp(r.BuiltinOperator)
	if code == parser.OpUnknown {
		return fc, nil
	}
	right := in[1]
	if call.Quantifier != "" {
		right = &CastExpr{Operand: right, TargetType: call.Elem}
	}
	impl := builtinOperatorImpl(cat, pos, code, in[0], right)
	if _, ok := impl.(*BinaryOp); ok {
		call.Code = code
	} else if f, ok := impl.(*FuncCall); ok {
		fc.Name = f.Name
	}
	return fc, nil
}

// BuiltinFunctionCall calls a built-in function with the columns of a row, for a
// statement that knows only the function. Like in operatorFuncCall, one that
// belongs to an operator runs as the operator.
func BuiltinFunctionCall(c *parsefunc.Catalog, p *parsefunc.ProcInfo, args []catalog.Type) Expr {
	in := make([]Expr, len(args))
	for i, t := range args {
		in[i] = &ColumnRef{Index: i, Type: t}
	}
	fc := &FuncCall{Name: p.Name, Args: in, ReturnType: c.GoopgTypeName(p.RetType)}
	if parsefunc.Implemented(p.OID) {
		fc.Math = &MathFunction{Name: p.Name, Proc: p.OID, Result: fc.ReturnType}
		return fc
	}
	if len(in) != 2 {
		return fc
	}
	switch {
	case strings.HasSuffix(p.Name, "larger"):
		fc.Name = "greatest"
	case strings.HasSuffix(p.Name, "smaller"):
		fc.Name = "least"
	default:
		code := parser.ParseBinaryOp(c.OperatorOfFunction(p.OID))
		if code == parser.OpUnknown {
			break
		}
		impl := builtinOperatorImpl(c.Source(), 0, code, in[0], in[1])
		if _, ok := impl.(*BinaryOp); ok {
			fc.Op = &OperatorCall{Code: code}
			return fc.BinaryForm(in[0], in[1])
		} else if impl != nil {
			return impl
		}
	}
	return fc
}

// builtinOperatorImpl is what the resolver makes of `l op r`, or nil when that
// is not a call with the same operands.
func builtinOperatorImpl(cat catalog.Catalog, pos int, code parser.OpCode, l, r Expr) Expr {
	e := operatorImpl(cat, pos, code, l, r)
	if fc, ok := e.(*FuncCall); ok && !(len(fc.Args) == 2 && fc.Args[0] == l && fc.Args[1] == r) {
		return nil
	}
	return e
}

func operatorImpl(cat catalog.Catalog, pos int, code parser.OpCode, l, r Expr) Expr {
	if fc, ok := bitStringOpCall(pos, code, l, r); ok {
		return fc
	}
	if fc, ok := moneyArithCall(pos, code, l, r); ok {
		return fc
	}
	if e, ok, err := timeArithCall(pos, code, l, r); ok || err != nil {
		return e
	}
	return &BinaryOp{pos: pos, Op: code, Left: l, Right: r}
}

// BinaryForm is the built-in operator a call with a Code runs as.
func (x *FuncCall) BinaryForm(l, r Expr) *BinaryOp {
	b := &BinaryOp{pos: x.pos, Op: x.Op.Code, Left: l, Right: r}
	switch b.Op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod,
		parser.OpBitAnd, parser.OpBitOr, parser.OpBitXor, parser.OpBitShiftLeft, parser.OpBitShiftRight:
		b.ResultType = x.ReturnType
	case parser.OpConcat:
		if x.Math != nil {
			if b.Concat = concatByName[x.Math.Name]; b.Concat != ConcatUnresolved {
				b.ResultType = x.ReturnType
			}
		}
	}
	return b
}

// CastForm is the expression that a call with Math.CastFrom runs as.
func (x *FuncCall) CastForm() *CastExpr {
	return &CastExpr{Operand: x.Args[0], TargetType: x.Math.Result, SourceType: x.Math.CastFrom, Explicit: true}
}

// OperatorForm is the expression that a call with Math.Operator runs as.
func (x *FuncCall) OperatorForm() Expr {
	f := *x
	f.ReturnType, f.Op = x.Math.Result, &OperatorCall{Code: x.Math.Operator}
	if len(x.Args) == 1 {
		return f.UnaryForm()
	}
	if impl := operatorImpl(nil, x.pos, x.Math.Operator, x.Args[0], x.Args[1]); impl != nil {
		if _, ok := impl.(*BinaryOp); !ok {
			return impl
		}
	}
	return f.BinaryForm(x.Args[0], x.Args[1])
}

// UnaryForm is BinaryForm for a prefix operator.
func (x *FuncCall) UnaryForm() *UnaryOp {
	return &UnaryOp{pos: x.pos, Op: x.Op.Code, Operand: x.Args[0]}
}

// operatorSelectivity is restriction_selectivity: the operator's estimator, or
// 0.5 without one.
func operatorSelectivity(x *FuncCall, child Node) (float64, bool) {
	if x.Op == nil || x.Op.Quantifier != "" || x.ReturnType != "bool" {
		return 0, false
	}
	if s, ok := textMatchSelectivity(x); ok && x.Op.ProcSchema == "" {
		return s, true
	}
	if x.Op.Selectivity != 0 {
		return x.Op.Selectivity, true
	}
	if x.Op.Restrict == parser.OpUnknown || len(x.Args) != 2 {
		return 0.5, true
	}
	return clauseSelectivity(&BinaryOp{pos: x.pos, Op: x.Op.Restrict, Left: x.Args[0], Right: x.Args[1]}, child), true
}

// IsTextSearchValue reports a tsvector or tsquery.
func IsTextSearchValue(e Expr) bool {
	t := exprType(e)
	return !t.IsArray && (t.Name == "tsquery" || t.Name == "tsvector")
}

// textMatchSelectivity is tsmatchsel for a column without most common elements, and
// contsel for the forms of @@ that take a text.
func textMatchSelectivity(x *FuncCall) (float64, bool) {
	switch x.Op.ProcName {
	case "ts_match_tq", "ts_match_tt", "tsq_mcontains", "tsq_mcontained":
		return 0.001, true
	case "ts_match_vq", "ts_match_qv":
	default:
		return 0, false
	}
	for i, a := range x.Args {
		c, ok := a.(*CastExpr)
		if !ok || c.TargetType != "tsquery" {
			continue
		}
		if _, isConst := x.Args[1-i].(*CastExpr); isConst {
			continue
		}
		if s, ok := c.Operand.(*StringConst); ok {
			if q, err := tsearch.ParseQuery(s.Value, nil); err == nil {
				return q.Selectivity(), true
			}
		}
	}
	return tsearch.DefaultMatchSelectivity, true
}

// userOperatorVolatile reports whether an operator expression that is not
// resolved yet may call a volatile function: some operator of that name does.
func userOperatorVolatile(fc *parser.FuncCall, cat catalog.Catalog) bool {
	im := catalog.BaseInMemory(cat)
	if im == nil {
		return true
	}
	for _, op := range im.ListUserOperators() {
		if op.Name != fc.Operator.Name {
			continue
		}
		if r := im.Routines().LookupByOID(op.FuncOID); r != nil && (r.ReturnsSet || r.Volatile == "v" || r.Volatile == "") {
			return true
		}
	}
	return false
}
