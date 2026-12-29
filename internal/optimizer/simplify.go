package optimizer

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// EvalConst computes an expression without variables whose functions are immutable.
// It returns a literal of type typ, or nil if the value cannot be written as one that
// every session reads the same way. user says that e calls a function of a user. The
// executor registers it.
var EvalConst func(cat catalog.Catalog, e Expr, typ catalog.Type, user bool) (Expr, error)

const moneyOID = 790

// folder is eval_const_expressions_context. Without a catalog it knows the built-in
// objects only.
type folder struct {
	cat catalog.Catalog
	c   *parsefunc.Catalog
	// literals: fold only raises the errors of the literals (analysisOnly).
	literals bool
}

// newFolder simplifies as far as the plan being made with cat needs it.
func newFolder(cat catalog.Catalog) *folder {
	st := planStateOf(cat)
	return &folder{cat: cat, literals: st != nil && st.analysisOnly}
}

func (f *folder) typer() argTyper {
	if f.c == nil {
		f.c = parsefunc.NewCatalog(f.cat)
	}
	return argTyper{f.c}
}

// isConstForm reports whether e stands for a Const, and whether it is NULL. goopg keeps
// some constants as a cast of a literal: those of a type without a literal node, and
// those with a length.
func isConstForm(e Expr) (isNull, ok bool) {
	switch x := e.(type) {
	case *IntegerConst, *NumericConst, *BooleanConst, *IntervalLit:
		return false, true
	case *StringConst:
		return false, true
	case *TypedStringLit:
		return false, !castTargetTakesStringLiteral(x.Type) || !namesCurrentTime(x.Value)
	case *NullConst:
		return true, true
	case *CastExpr:
		if x.Assigned != nil {
			return false, false
		}
		if s, literal := x.Operand.(*StringConst); literal && castTargetTakesStringLiteral(x.TargetType) && namesCurrentTime(s.Value) {
			return false, false
		}
		if _, null := x.Operand.(*NullConst); null && !strings.HasSuffix(x.TargetType, "[]") && parsefunc.BuiltinTypeName(x.TargetType) == "" {
			return false, false // it may be a domain that is NOT NULL
		}
		switch x.Operand.(type) {
		case *StringConst, *NullConst, *IntegerConst, *NumericConst:
			return isConstForm(x.Operand)
		}
		if x.Compared { // the operator takes the operand as it is
			if isNull, ok := isConstForm(x.Operand); ok && isNull {
				return true, true
			}
		}
	}
	return false, false
}

// simplify is evaluate_function for a cast, an operator or a call whose operands are
// simplified already. It returns nil if e has to stay.
func (f *folder) simplify(e Expr) (out Expr) {
	if EvalConst == nil {
		return nil
	}
	if c, ok := e.(*CastExpr); ok && f.readRegLiteral(c) {
		return nil // it depends on the catalogs
	}
	args := foldOperands(e)
	allConst, anyNull := true, false
	for _, a := range args {
		isNull, ok := isConstForm(a)
		allConst, anyNull = allConst && ok, anyNull || ok && isNull
	}
	inRange := !allConst && !anyNull && len(args) == 2 && elementInRange(e)
	if !allConst && !anyNull && !inRange || len(args) == 0 && !isPlainCall(e) {
		return nil
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			out = nil
		}
	}()
	t := f.typer()
	if inRange {
		return f.simplifyElementInRange(t, e, args)
	}
	e = f.inlineConcat(t, e, allConst)
	// A number beyond int4 keeps its cast: that makes restrictionKeyUsable refuse it as
	// the key of an int4 index, which cannot hold it.
	ic, isInt := args0(args).(*IntegerConst)
	if c, ok := e.(*CastExpr); ok && allConst && c.Typmod == 0 && c.Assigned == nil && !(isInt && !ic.Wide && IntegerConstIsInt8(ic)) {
		if target := f.c.TypeOID(catalog.Type{Name: c.TargetType}); target != 0 && target == t.typeOf(c.Operand) {
			return c.Operand // coerce_type has nothing to do
		}
	}
	p, result := f.procOf(t, e, args)
	if p == nil || result == 0 || result == parsefunc.RecordOID || parsefunc.IsPolymorphic(result) {
		return nil
	}
	typ := catalog.Type{Name: f.c.GoopgTypeName(result)}
	if anyNull && p.strict {
		return NewTypedConst(exprStartPos(e), typ.Name, "", true)
	}
	if !allConst || p.volatile != 'i' || strings.HasPrefix(typ.Name, "reg") || result == moneyOID {
		return nil // regclass depends on the catalogs, money on lc_monetary
	}
	if p.user {
		st := planStateOf(f.cat)
		if st == nil || st.schemaOnly {
			return nil
		}
		st.unshared = true
		if fdwSessionOf(f.cat) == nil {
			return nil
		}
	}
	v, err := EvalConst(f.cat, e, typ, p.user)
	if err != nil {
		panic(foldEvalPanic{err})
	}
	return v
}

// CheckRegLiteral reads the literal of a reg* type for its errors.
var CheckRegLiteral func(session FdwSession, typ, text string) *PlanError

// readRegLiteral tells whether x is the literal of a reg* type, and raises the error of
// its input function. The body of a view was read when the view was created.
func (f *folder) readRegLiteral(x *CastExpr) bool {
	s, ok := x.Operand.(*StringConst)
	if !ok || !s.IsUntyped() || !strings.HasPrefix(x.TargetType, "reg") {
		return false
	}
	session := fdwSessionOf(f.cat)
	if st := planStateOf(f.cat); session == nil || CheckRegLiteral == nil || st != nil && st.inView {
		return true
	}
	if err := CheckRegLiteral(session, x.TargetType, s.Value); err != nil {
		err.Pos = s.pos
		panic(foldEvalPanic{err})
	}
	return true
}

// constantRow makes ROW(...) of constants one constant if it is of a named type. An
// anonymous row stays: operators compare its elements one by one.
func (f *folder) constantRow(x *CastExpr) Expr {
	row, ok := x.Operand.(*RowExpr)
	if !ok || EvalConst == nil || f.cat == nil || x.Typmod != 0 || x.Elem != nil || !row.Constructor {
		return nil
	}
	if !constantFields(row) {
		return nil
	}
	c := f.typer().c
	oid := c.TypeOID(catalog.Type{Name: x.TargetType})
	if info := c.Type(oid); oid == 0 || info == nil || info.TypType != 'c' {
		return nil
	}
	if v, err := EvalConst(f.cat, x, catalog.Type{Name: x.TargetType}, false); err == nil {
		return v
	}
	return nil
}

func constantFields(row *RowExpr) bool {
	for _, e := range row.Elems {
		if c, ok := e.(*CastExpr); ok && c.Elem == nil {
			if r, ok := c.Operand.(*RowExpr); ok && r.Constructor && constantFields(r) {
				continue
			}
			if c.Typmod != 0 || c.Assigned != nil {
				e = c.Operand
			}
		}
		if _, ok := isConstForm(e); !ok {
			return false
		}
	}
	return true
}

// readLiterals raises the errors of the literals in e, which parse analysis finds. A
// plan that is made for its row type has no planner that would simplify more, and a
// view needs its literals as they are.
func (f *folder) readLiterals(e Expr) {
	walkExprTree(e, func(e Expr) {
		if c, ok := e.(*CastExpr); ok {
			if s, ok := c.Operand.(*StringConst); ok && s.IsUntyped() {
				f.simplify(c)
			}
		}
	})
}

// inlineConcat is inline_function for text || anything, whose body casts the other
// operand to text.
func (f *folder) inlineConcat(t argTyper, e Expr, allConst bool) Expr {
	x, ok := e.(*BinaryOp)
	if !ok || x.Op != parser.OpConcat || !allConst {
		return e
	}
	c := *x
	switch t.c.OperatorOf("||", t.typeOf(x.Left), t.typeOf(x.Right)).Code {
	case 2003: // textanycat
		c.Right = f.fold(&CastExpr{pos: x.pos, Operand: x.Right, TargetType: "text", SourceType: exprType(x.Right).Name})
	case 2004: // anytextcat
		c.Left = f.fold(&CastExpr{pos: x.pos, Operand: x.Left, TargetType: "text", SourceType: exprType(x.Left).Name})
	default:
		return e
	}
	for _, a := range []Expr{c.Left, c.Right} {
		if _, ok := isConstForm(a); !ok {
			return e
		}
	}
	return &c
}

func args0(args []Expr) Expr {
	if len(args) == 0 {
		return nil
	}
	return args[0]
}

func isPlainCall(e Expr) bool {
	fc, ok := e.(*FuncCall)
	return ok && !fc.Star
}

func foldOperands(e Expr) []Expr {
	switch x := e.(type) {
	case *CastExpr:
		return []Expr{x.Operand}
	case *UnaryOp:
		return []Expr{x.Operand}
	case *BinaryOp:
		return []Expr{x.Left, x.Right}
	case *FuncCall:
		return x.Args
	case *ExtractExpr:
		return []Expr{x.Source}
	case *IsDistinctFromExpr:
		return []Expr{x.Left, x.Right}
	case *InExpr:
		return append([]Expr{x.Operand}, x.List...)
	}
	return nil
}

type foldProc struct {
	volatile     byte
	strict, user bool
}

func procForFold(p *parsefunc.ProcInfo) *foldProc {
	if p == nil || p.RetSet || p.Kind != 'f' {
		return nil
	}
	return &foldProc{p.Volatile, p.Strict, p.OID >= parsefunc.FirstGenbkiObjectID}
}

// procOf finds the function behind e and the type of its result.
func (f *folder) procOf(t argTyper, e Expr, args []Expr) (*foldProc, uint32) {
	operator := func(name string, l, r Expr) (*foldProc, uint32) {
		left := uint32(0)
		if l != nil {
			left = t.typeOf(l)
		}
		right := t.typeOf(r)
		o := t.c.OperatorOf(name, left, right)
		return procForFold(t.c.Proc(o.Code)), t.operator(name, left, right)
	}
	switch x := e.(type) {
	case *CastExpr:
		return f.castProc(t, x)
	case *UnaryOp:
		if name := map[parser.OpCode]string{parser.OpUnaryNeg: "-", parser.OpUnaryPos: "+", parser.OpBitNot: "~"}[x.Op]; name != "" {
			return operator(name, nil, x.Operand)
		}
	case *BinaryOp:
		if name := parsefunc.BinaryOpNames[x.Op]; name != "" {
			return operator(name, x.Left, x.Right)
		}
	case *ExtractExpr:
		types := []uint32{parsefunc.TextOID, t.typeOf(x.Source)}
		if cd, p := t.c.FuncCandidate("pg_catalog", "extract", types, false); cd != nil && cd.Args[1] == types[1] {
			return procForFold(p), parsefunc.NumericOID
		}
	case *IsDistinctFromExpr:
		return f.comparison(t, parser.OpEq, x.Left, x.Right), parsefunc.BoolOID
	case *InExpr:
		if x.Plan != nil || x.Subquery != nil || len(x.List) == 0 {
			return nil, 0
		}
		op := x.AnyOp
		if op == 0 {
			op = parser.OpEq
		}
		if x.Quantified && !x.SplicedArray {
			arr := t.typeOf(x.List[0])
			if elem := t.c.GetElementType(arr); elem != 0 && t.typeOf(x.Operand) == elem {
				switch elem {
				case parsefunc.Int4OID, parsefunc.Int8OID, parsefunc.TextOID, parsefunc.NumericOID:
					return &foldProc{volatile: 'i'}, parsefunc.BoolOID
				}
			}
			return nil, 0
		}
		for _, item := range x.List {
			if p := f.comparison(t, op, x.Operand, item); p == nil || p.volatile != 'i' {
				return nil, 0
			}
		}
		return &foldProc{volatile: 'i'}, parsefunc.BoolOID
	case *FuncCall:
		if x.Star || x.Variadic || x.Distinct || x.Name == FieldSelectFuncName {
			return nil, 0
		}
		if x.Op != nil {
			if x.Op.OID >= catalog.FirstUserOID || x.Op.Quantifier != "" {
				return nil, 0
			}
			p := t.c.Proc(x.Op.Proc)
			result := p.RetType
			if parsefunc.IsPolymorphic(result) { // anyrange * anyrange
				types := make([]uint32, len(args))
				for i, a := range t.args(args) {
					types[i] = a.Type
				}
				result = t.c.EnforceGenericTypeConsistency(types, p.ArgTypes, result)
			}
			return procForFold(p), result
		}
		if x.RoutineOID != 0 {
			return procForFold(t.c.Proc(x.RoutineOID)), x.ResultOID
		}
		if x.Operator != "" {
			name := parsefunc.BinaryOpNames[parser.ParseBinaryOp(x.Operator)]
			if len(args) == 2 && name != "" {
				return operator(name, args[0], args[1])
			}
			return nil, 0
		}
		name := strings.TrimPrefix(x.Name, "pg_catalog.")
		if x.SQLName != "" {
			name = x.SQLName
		}
		switch name {
		case "array_construct", "array_subscript", "array_slice", HstoreFetchFunc, JSONBFetchFunc:
			if len(args) == 0 {
				return nil, 0
			}
			return &foldProc{volatile: 'i'}, t.call(x)
		case "least", "greatest", "nullif":
			// A conversion between the arguments would be the executor's own.
			for _, a := range args {
				if at := t.typeOf(a); at != parsefunc.UnknownOID && at != t.typeOf(x) {
					return nil, 0
				}
			}
			return f.comparison(t, parser.OpEq, args[0], args[len(args)-1]), t.call(x)
		}
		if unlistedFuncNames[name] || strings.Contains(name, ".") {
			return nil, 0
		}
		types := make([]uint32, len(args))
		for i, a := range t.args(args) {
			types[i] = a.Type
		}
		if len(args) == 1 && !t.c.ExactFunction("pg_catalog", name, types) && t.c.CastInDisguise(name, parsefunc.Arg{Type: types[0]}) != nil {
			return nil, 0
		}
		cd, p := t.c.FuncCandidate("pg_catalog", name, types, false)
		if cd == nil || p.Variadic != 0 {
			return nil, 0
		}
		return procForFold(p), t.c.EnforceGenericTypeConsistency(types, cd.Args[:len(types)], p.RetType)
	}
	return nil, 0
}

// comparison is the function of the operator of a construct that calls it itself, and so
// is not strict.
func (f *folder) comparison(t argTyper, op parser.OpCode, l, r Expr) *foldProc {
	p := procForFold(t.c.Proc(t.c.OperatorOf(parsefunc.BinaryOpNames[op], t.typeOf(l), t.typeOf(r)).Code))
	if p != nil {
		p.strict = false
	}
	return p
}

// castProc is what coerce_type and coerce_type_typmod make of a cast of x's operand.
func (f *folder) castProc(t argTyper, x *CastExpr) (*foldProc, uint32) {
	if x.Assigned != nil || x.Typmod != 0 || x.Elem != nil || x.Compared {
		return nil, 0 // the literals have no length, and an operator of two types casts none
	}
	c := t.c
	target := c.TypeOID(catalog.Type{Name: x.TargetType})
	if target == 0 {
		return nil, 0
	}
	if s, ok := x.Operand.(*StringConst); ok && s.IsUntyped() && !s.BitString {
		// Parse analysis calls the input function whatever its volatility.
		if info := c.Type(target); castTargetTakesStringLiteral(x.TargetType) || info == nil || info.TypType == 'd' || info.TypType == 'p' ||
			target >= parsefunc.FirstGenbkiObjectID && info.TypType != 'e' {
			return nil, 0
		}
		return &foldProc{volatile: 'i', strict: true}, target
	}
	if target >= parsefunc.FirstGenbkiObjectID {
		return nil, 0
	}
	from := t.typeOf(x.Operand)
	if from == target {
		return nil, 0
	}
	switch path, fn := c.FindCoercionPathway(target, from, parsefunc.CoerceExplicit); path {
	case parsefunc.PathFunc:
		return procForFold(c.Proc(fn)), target
	case parsefunc.PathRelabel:
		return &foldProc{volatile: 'i', strict: true}, target
	case parsefunc.PathViaIO:
		if !parsefunc.ImmutableIO(from) || !parsefunc.ImmutableIO(target) {
			return &foldProc{volatile: 's', strict: true}, target
		}
		return &foldProc{volatile: 'i', strict: true}, target
	}
	return nil, 0
}

// NewTypedConst makes the node that goopg has for a constant of a built-in type.
func NewTypedConst(pos int, typ, text string, isNull bool) Expr {
	if isNull {
		return &CastExpr{pos: pos, Operand: &NullConst{pos: pos, Type: unknownType()}, TargetType: typ, Explicit: true}
	}
	switch typ {
	case "int2":
		if n, err := strconv.ParseInt(text, 10, 16); err == nil {
			return &CastExpr{pos: pos, Operand: &IntegerConst{pos: pos, Value: n}, TargetType: typ, Explicit: true}
		}
	case "int4", "int8":
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return &IntegerConst{pos: pos, Value: n, Wide: typ == "int8"}
		}
	case "numeric":
		if strings.Trim(text, "0123456789.-") == "" {
			return &NumericConst{pos: pos, Value: text}
		}
	case "bool":
		return &BooleanConst{pos: pos, Value: text == "t" || text == "true"}
	case "float4", "float8", "text", "varchar", "bpchar", "name", "oid", "date", "time", "timetz", "timestamp", "timestamptz", "json", "jsonb":
		return &TypedStringLit{pos: pos, Type: typ, Value: text}
	}
	return &CastExpr{pos: pos, Operand: &StringConst{pos: pos, Value: text, Type: unknownType()}, TargetType: typ, SourceType: UnknownTypeName, Explicit: true}
}

// LiteralSetting is the value that a setting has for the literals of the statement cat
// is planning. A prepared statement keeps those of its PREPARE.
func LiteralSetting(cat catalog.Catalog, name string) string {
	st := planStateOf(cat)
	if st == nil {
		return ""
	}
	switch name {
	case "timezone":
		return st.settings.TimeZone
	case "datestyle":
		return st.settings.DateStyle
	case "timezone_abbreviations":
		return st.settings.TimezoneAbbreviations
	case "intervalstyle":
		return st.settings.IntervalStyle
	}
	return ""
}

// SessionCatalog returns the catalog with the session's search path that cat is made of,
// or nil.
func SessionCatalog(cat catalog.Catalog) catalog.Catalog {
	if sp := searchPathOf(cat); sp != nil {
		return sp
	}
	return nil
}

// FdwSessionOf returns the session that a statement is planned for, or nil.
func FdwSessionOf(cat catalog.Catalog) FdwSession { return fdwSessionOf(cat) }
