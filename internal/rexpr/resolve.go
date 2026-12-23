package rexpr

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// Rel says which input columns belong to a range-table entry.
type Rel struct {
	RTIndex int
	Table   *catalog.Table
	// Offset is the binding coordinate of the relation's first column.
	Offset int
	// Columns lists, per coordinate from Offset, the index into Table.Columns;
	// nil means all of the table's columns in order.
	Columns []int
	// Ctid says that the coordinate after the columns is the row's ctid.
	Ctid bool
	// Tableoid says that the last coordinate is the table's OID.
	Tableoid bool
}

// ParamValue is the value a custom plan binds a parameter to, as input text of
// the parameter's type.
type ParamValue struct {
	Text   string
	IsNull bool
}

// Scope is what expressions are resolved against.
type Scope struct {
	Catalog *Catalog
	Rels    []Rel
	// Settings reads the session's parameters and Now is its transaction
	// timestamp. Without Settings, constants that depend on the time zone stay
	// unresolved.
	Settings func(name string) (string, bool)
	Now      time.Time
	// Bound supplies the values of a custom plan's parameters; nil, or a false
	// second result, keeps the parameter ($1::type).
	Bound func(id int) (ParamValue, bool)
	// Outer supplies type, typmod and collation of a value set by an enclosing
	// query level. Without it a collatable outer value stays unresolved.
	Outer func(e optimizer.Expr) (Base, bool)
	// ParamTypes collects the types deduced for undeclared parameters, so that
	// all expressions of a query agree. May be nil.
	ParamTypes map[int]uint32
	// JoinScope says that a column of none of Rels is one of another relation
	// in the same query, whose value is as good as a parameter.
	JoinScope bool
	// Computed, if set, are the columns that expressions above a grouping read,
	// in the place of those of Rels.
	Computed []Node

	// typeOnly asks for a type, which user casts do not decide.
	typeOnly bool
}

type resolver struct {
	c          *Catalog
	s          *Scope
	paramTypes map[int]uint32
}

type unresolved struct{ reason string }

func fail(reason string) { panic(unresolved{reason}) }

func (s *Scope) run(f func(r *resolver) Node) (n Node, reason string) {
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(unresolved)
			if !ok {
				panic(p)
			}
			n, reason = nil, u.reason
		}
	}()
	if s.Catalog.castsUnknown && !s.typeOnly {
		fail("a user cast names an unknown type")
	}
	r := &resolver{c: s.Catalog, s: s, paramTypes: s.ParamTypes}
	if r.paramTypes == nil {
		r.paramTypes = map[int]uint32{}
	}
	n = f(r)
	r.c.assignCollations(n)
	return r.simplify(n), ""
}

// Resolve analyses and simplifies an expression. When it cannot say with
// certainty what the expression means it returns nil and the reason.
func (s *Scope) Resolve(e optimizer.Expr) (Node, string) {
	return s.run(func(r *resolver) Node {
		n := r.expr(e)
		if n.Type() == unknownOID {
			n = r.coerceType(n, textOID, -1, coerceImplicit, ImplicitCast) // resolveTargetListUnknowns
		}
		return n
	})
}

// ResolveAssigned is Resolve for a value that is assigned to column i of tbl
// (transformAssignedExpr).
func (s *Scope) ResolveAssigned(e optimizer.Expr, tbl *catalog.Table, i int) (Node, string) {
	return s.run(func(r *resolver) Node {
		col := r.c.ColumnVar(0, tbl, i, nil)
		n := r.coerceToTargetType(r.expr(e), col.Type(), col.Typmod(), coerceAssignment, ImplicitCast)
		if n == nil {
			fail("no assignment cast")
		}
		return n
	})
}

// ResolveLimit is Resolve for the count of LIMIT or OFFSET.
func (s *Scope) ResolveLimit(e optimizer.Expr) (Node, string) {
	return s.run(func(r *resolver) Node {
		return r.coerceType(r.expr(e), int8OID, -1, coerceAssignment, ImplicitCast)
	})
}

// TypeOID is the OID of a type of goopg, or 0.
func (s *Scope) TypeOID(t catalog.Type) uint32 { return s.Catalog.typeByGoopgName(t) }

// ResolveQual is Resolve for a WHERE or JOIN condition, followed by
// canonicalize_qual and make_ands_implicit: it returns the conditions to be
// met together, none if e is always true. A reason means failure.
func (s *Scope) ResolveQual(e optimizer.Expr) ([]Node, string) {
	n, reason := s.run(func(r *resolver) Node { return r.coerceToBoolean(r.expr(e)) })
	if n == nil {
		return nil, reason
	}
	n = findDuplicateOrs(n)
	if b, ok := n.(*BoolExpr); ok && b.Op == AndExpr {
		return b.Args, ""
	}
	if c, ok := n.(*Const); ok && !c.IsNull && c.Value == "t" {
		return nil, ""
	}
	return []Node{n}, ""
}

// ResolveAggregate is Resolve for an aggregate call.
func (s *Scope) ResolveAggregate(a optimizer.AggregateCall) (*Aggref, string) {
	n, reason := s.run(func(r *resolver) Node { return r.aggregate(a) })
	if n == nil {
		return nil, reason
	}
	return n.(*Aggref), ""
}

func untypedLiteral(e optimizer.Expr) bool {
	c, ok := e.(*optimizer.StringConst)
	return ok && c.Type.Name == optimizer.UnknownTypeName && !c.BitString
}

// rawNull is exprIsNullConstant: a NULL without a cast.
func rawNull(e optimizer.Expr) bool {
	c, ok := e.(*optimizer.NullConst)
	return ok && c.Type.Name == optimizer.UnknownTypeName
}

func (r *resolver) typeOf(t catalog.Type) uint32 {
	oid := r.c.typeByGoopgName(t)
	if oid == 0 {
		fail("type " + t.Name)
	}
	return oid
}

func (r *resolver) constOf(typ uint32, text string) *Const {
	t := r.c.Type(typ)
	if t == nil || t.TypType == 'd' {
		fail("constant type")
	}
	return &Const{Base: Base{TypeOID: typ, TypeMod: -1, Collation: t.Collation}, Value: r.input(typ, -1, text)}
}

// expr is transformExprRecurse.
func (r *resolver) expr(e optimizer.Expr) Node {
	switch x := e.(type) {
	case *optimizer.IntegerConst:
		typ := uint32(int4OID)
		if optimizer.IntegerConstIsInt8(x) {
			typ = int8OID
		}
		return &Const{Base: Base{TypeOID: typ, TypeMod: -1}, Value: fmt.Sprint(x.Value)}
	case *optimizer.NumericConst:
		return r.constOf(numericOID, x.Value)
	case *optimizer.BooleanConst:
		return boolConst(x.Value)
	case *optimizer.StringConst:
		switch {
		case x.BitString:
			return r.constOf(bitOID, x.Value)
		case x.Type.Name == "":
			fail("literal without a type")
		case x.Type.Name == optimizer.UnknownTypeName:
			return &Const{Base: Base{TypeOID: unknownOID, TypeMod: -2}, Value: x.Value}
		}
		return r.constOf(r.typeOf(x.Type), x.Value)
	case *optimizer.TypedStringLit:
		return r.constOf(r.typeOf(catalog.Type{Name: x.Type}), x.Value)
	case *optimizer.NullConst:
		switch x.Type.Name {
		case "":
			fail("NULL without a type")
		case optimizer.UnknownTypeName:
			return &Const{Base: Base{TypeOID: unknownOID, TypeMod: -1}, IsNull: true}
		}
		typ := r.typeOf(x.Type)
		return nullConst(typ, -1, r.c.typCollation(typ))
	case *optimizer.IntervalLit:
		return r.interval(x)
	case *optimizer.ColumnRef:
		return r.column(x)
	case *optimizer.CTIDExpr:
		if len(r.s.Rels) != 1 {
			fail("ctid of an unknown relation")
		}
		return &Var{Base: Base{TypeOID: tidOID, TypeMod: -1}, RTIndex: r.s.Rels[0].RTIndex, AttNo: -1, Source: x}
	case *optimizer.ParamRef:
		return r.param(x)
	case *optimizer.ExecParamRef:
		return r.outer(x, x.ID, x.Type)
	case *optimizer.OuterColumnRef:
		return r.outer(x, x.Level<<16|x.Index, x.Type)
	case *optimizer.SubqueryExpr:
		// An InitPlan's parameter. Its value is not named by a coordinate, so
		// the node identifies it.
		if x.IsNonCorrelated && !x.RowCompare && x.Plan != nil && len(x.Plan.Output()) == 1 {
			return r.outer(x, int(reflect.ValueOf(x).Pointer()), x.Plan.Output()[0].Type)
		}
	case *optimizer.CollateExpr:
		arg := r.expr(x.Operand)
		if arg.Type() != unknownOID && r.c.typCollation(arg.Type()) == 0 {
			fail("COLLATE on a type without collations")
		}
		coll := r.c.collByGoopgName(x.CollationName)
		if coll == 0 {
			fail("collation " + x.CollationName)
		}
		return &CollateExpr{Base: Base{TypeOID: arg.Type(), TypeMod: arg.Typmod(), Collation: coll}, Arg: arg}
	case *optimizer.CastExpr:
		return r.cast(x)
	case *optimizer.BinaryOp:
		return r.binary(x)
	case *optimizer.UnaryOp:
		switch x.Op {
		case parser.OpNot:
			return notExpr(r.coerceToBoolean(r.expr(x.Operand)))
		case parser.OpUnaryNeg:
			return r.prefixOp("-", r.expr(x.Operand))
		case parser.OpUnaryPos:
			return r.prefixOp("+", r.expr(x.Operand))
		case parser.OpBitNot:
			return r.prefixOp("~", r.expr(x.Operand))
		}
	case *optimizer.IsNullExpr:
		return r.nullTest(x.Operand, !x.Negated)
	case *optimizer.IsBoolExpr:
		kind := "BooleanTest"
		return &Other{Base: Base{TypeOID: boolOID, TypeMod: -1}, Kind: kind, Args: []Node{r.coerceToBoolean(r.expr(x.Operand))}}
	case *optimizer.IsDistinctFromExpr:
		if rawNull(x.Right) {
			return r.nullTest(x.Left, x.Negated)
		}
		if rawNull(x.Left) {
			return r.nullTest(x.Right, x.Negated)
		}
		op := r.op("=", r.expr(x.Left), r.expr(x.Right))
		if op.TypeOID != boolOID {
			fail("IS DISTINCT FROM without a boolean =")
		}
		var n Node = &DistinctExpr{*op}
		if x.Negated {
			n = notExpr(n)
		}
		return n
	case *optimizer.InExpr:
		return r.in(x)
	case *optimizer.CaseExpr:
		return r.caseExpr(x)
	case *optimizer.ExtractExpr:
		field := &Const{Base: Base{TypeOID: unknownOID, TypeMod: -2}, Value: x.Field}
		return r.funcCall("pg_catalog", "extract", []Node{field, r.expr(x.Source)}, SQLSyntax)
	case *optimizer.FuncCall:
		return r.call(x)
	}
	fail(fmt.Sprintf("expression %T", e))
	return nil
}

func notExpr(n Node) Node {
	return &BoolExpr{Base: Base{TypeOID: boolOID, TypeMod: -1}, Op: NotExpr, Args: []Node{n}}
}

func boolExpr(op BoolOp, args ...Node) Node {
	return &BoolExpr{Base: Base{TypeOID: boolOID, TypeMod: -1}, Op: op, Args: args}
}

func (r *resolver) nullTest(e optimizer.Expr, isNull bool) Node {
	arg := r.expr(e)
	row := arg.Type() == recordOID || r.c.isComplex(arg.Type())
	return &NullTest{Base: Base{TypeOID: boolOID, TypeMod: -1}, Arg: arg, IsNull: isNull, IsRow: row}
}

// column finds the attribute by binding coordinate; the reference's name may be
// an alias.
func (r *resolver) column(x *optimizer.ColumnRef) Node {
	if r.s.Computed != nil {
		if x.Index < 0 || x.Index >= len(r.s.Computed) {
			fail("column of an unknown relation")
		}
		return r.s.Computed[x.Index]
	}
	for _, rel := range r.s.Rels {
		n := len(rel.Columns)
		if rel.Columns == nil {
			n = len(rel.Table.Columns)
		}
		i := x.Index - rel.Offset
		if rel.Ctid && i == n {
			return &Var{Base: Base{TypeOID: tidOID, TypeMod: -1}, RTIndex: rel.RTIndex, AttNo: -1, Source: x}
		}
		if rel.Tableoid && (i == n && !rel.Ctid || i == n+1 && rel.Ctid) {
			return &Var{Base: Base{TypeOID: oidOID, TypeMod: -1}, RTIndex: rel.RTIndex, AttNo: -6, Source: x}
		}
		if i < 0 || i >= n {
			continue
		}
		if rel.Columns != nil {
			i = rel.Columns[i]
		}
		if i < 0 || i >= len(rel.Table.Columns) {
			break
		}
		col := rel.Table.Columns[i]
		// A reference of another type is not to this column: the caller's
		// coordinates are wrong.
		if col.Dropped || x.Type.Name != "" && (!strings.EqualFold(x.Type.Name, col.Type.Name) || x.Type.IsArray != col.Type.IsArray) {
			fail("column reference does not match the relation")
		}
		if col.GeneratedVirtual && col.GeneratedExpr != "" {
			return r.virtual(rel, i)
		}
		return r.c.ColumnVar(rel.RTIndex, rel.Table, i, x)
	}
	if r.s.JoinScope {
		return r.outer(x, 1<<32|x.Index, x.Type)
	}
	fail("column of an unknown relation")
	return nil
}

// virtual is the expression of a virtual generated column, which the server's
// column need not have.
func (r *resolver) virtual(rel Rel, i int) Node {
	e, err := optimizer.VirtualColumnExpr(r.c.cat, rel.Table, i)
	if err != nil {
		fail("expression of column " + rel.Table.Columns[i].Name)
	}
	scope := *r.s
	scope.Rels = []Rel{{RTIndex: rel.RTIndex, Table: rel.Table}}
	inner := *r
	inner.s = &scope
	col := r.c.ColumnVar(rel.RTIndex, rel.Table, i, nil)
	n := inner.coerceToTargetType(inner.expr(e), col.Type(), col.Typmod(), coerceAssignment, ImplicitCast)
	if n == nil {
		fail("no assignment cast")
	}
	return n
}

// ColumnVar makes the Var for Table.Columns[i], or fails to resolve.
func (c *Catalog) ColumnVar(rtindex int, tbl *catalog.Table, i int, source optimizer.Expr) Node {
	col := tbl.Columns[i]
	typ, typmod, coll, ok := executor.ColumnTypeIdentity(c.cat, tbl, col)
	if !ok || c.Type(typ) == nil {
		fail("type of column " + col.Name)
	}
	return &Var{Base: Base{TypeOID: typ, TypeMod: typmod, Collation: coll}, RTIndex: rtindex, AttNo: col.Ordinal + 1, Source: source}
}

func (r *resolver) param(x *optimizer.ParamRef) Node {
	p := &Param{Base: Base{TypeOID: unknownOID, TypeMod: -1}, Kind: ParamExtern, ID: x.Number, Source: x}
	switch x.Type.Name {
	case "":
		fail("parameter without a type")
	case optimizer.UnknownTypeName:
		if p.TypeOID = r.paramTypes[x.Number]; p.TypeOID == 0 {
			p.TypeOID = unknownOID
		}
	default:
		p.TypeOID = r.typeOf(x.Type)
	}
	p.Collation = r.c.typCollation(p.TypeOID)
	return p
}

func (r *resolver) outer(e optimizer.Expr, id int, t catalog.Type) Node {
	b, ok := Base{}, false
	if r.s.Outer != nil {
		b, ok = r.s.Outer(e)
	}
	if !ok {
		b = Base{TypeOID: r.typeOf(t), TypeMod: -1}
		if b.Collation = r.c.typCollation(b.TypeOID); b.Collation != 0 {
			b.Collation = r.outerCollation(e, b.Collation)
		}
		if len(t.Args) > 0 {
			b.TypeMod = r.c.columnTypmod(b.TypeOID, t.Args)
		}
	}
	return &Param{Base: b, Kind: ParamExec, ID: id, Source: e}
}

// outerCollation is the collation of a column of another query level.
func (r *resolver) outerCollation(e optimizer.Expr, typeDefault uint32) uint32 {
	x, ok := e.(*optimizer.OuterColumnRef)
	if !ok || x.Column == nil || x.Column.DeclaredTypeName != "" {
		fail("collation of an outer value")
	}
	if x.Column.Collation == "" {
		return typeDefault
	}
	coll := r.c.collByGoopgName(x.Column.Collation)
	if coll == 0 {
		fail("collation " + x.Column.Collation)
	}
	return coll
}

// columnTypmod is atttypmod for a goopg type's arguments.
func (c *Catalog) columnTypmod(oid uint32, args []int64) int32 {
	if len(args) == 0 {
		return -1
	}
	if e := c.getElementType(oid); e != 0 {
		oid = e
	}
	return executor.AttTypmodForOID(oid, args)
}

func (r *resolver) interval(x *optimizer.IntervalLit) Node {
	if x.Qualified || x.HasPrec {
		fail("interval literal with fields or precision")
	}
	text := ""
	if x.PreComputed {
		text = intervalText(x.PreMonths, x.PreDays, x.PreMicros)
	} else {
		text = r.checked(intervalOID, r.eval(literalSQL(x.Value+" "+x.Unit)+"::interval", intervalOID))
	}
	return &Const{Base: Base{TypeOID: intervalOID, TypeMod: -1}, Value: text}
}

// intervalText is EncodeInterval for IntervalStyle postgres.
func intervalText(months, days int32, micros int64) string {
	var b strings.Builder
	before := false // the previous part was negative: a positive one needs a sign
	part := func(v int32, unit string) {
		if v == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		if before && v > 0 {
			b.WriteByte('+')
		}
		fmt.Fprintf(&b, "%d %s", v, unit)
		if v != 1 {
			b.WriteByte('s')
		}
		before = v < 0
	}
	part(months/12, "year")
	part(months%12, "mon")
	part(days, "day")
	if b.Len() > 0 && micros == 0 {
		return b.String()
	}
	if b.Len() > 0 {
		b.WriteByte(' ')
	}
	u := uint64(micros)
	if micros < 0 {
		u = -u
		b.WriteByte('-')
	} else if before {
		b.WriteByte('+')
	}
	sec := u / 1000000
	fmt.Fprintf(&b, "%02d:%02d:%02d", sec/3600, sec/60%60, sec%60)
	if f := u % 1000000; f != 0 {
		b.WriteString(strings.TrimRight(fmt.Sprintf(".%06d", f), "0"))
	}
	return b.String()
}

// castTypmod converts CastExpr.Typmod, which keeps the written modifier, to
// PostgreSQL's.
func castTypmod(typ uint32, m int64) int32 {
	switch typ {
	case timeOID, timetzOID, timestampOID, timestamptzOID:
		switch {
		case m == 0:
			return -1
		case m == -1: // written as (0)
			return 0
		}
		return int32(m)
	}
	if m == 0 {
		return -1
	}
	switch typ {
	case numericOID, varcharOID, bpcharOID:
		return int32(m) + 4
	case bitOID, varbitOID:
		return int32(m)
	}
	fail("type modifier of a cast")
	return -1
}

func (r *resolver) cast(x *optimizer.CastExpr) Node {
	name := x.TargetType
	isArray := strings.HasSuffix(name, "[]")
	elemName := strings.TrimSuffix(name, "[]")
	// Without a length, "char" is the one-byte type: char alone means char(1).
	if elemName == "char" && x.Typmod != 0 {
		elemName = "bpchar"
	}
	typ := r.typeOf(catalog.Type{Name: elemName, IsArray: isArray})
	modType := typ
	if e := r.c.getElementType(typ); e != 0 {
		modType = e
	}
	typmod := castTypmod(modType, x.Typmod)
	if !x.Explicit {
		// The planner's own alignment of operands. An untyped literal takes its
		// type from the operator, and name has cross-type operators.
		if untypedLiteral(x.Operand) || typ == nameOID {
			return r.expr(x.Operand)
		}
		n := r.coerceToTargetType(r.expr(x.Operand), typ, typmod, coerceImplicit, ImplicitCast)
		if n == nil {
			fail("implicit cast to " + name)
		}
		return n
	}
	var arg Node
	baseMod := typmod
	base := r.c.getBaseTypeAndTypmod(typ, &baseMod)
	if f, ok := x.Operand.(*optimizer.FuncCall); ok && f.Name == "array_construct" && r.c.isArray(base) {
		arg = r.arrayExpr(f.Args, base, r.c.getElementType(base), baseMod)
	} else {
		arg = r.expr(x.Operand)
	}
	n := r.coerceToTargetType(arg, typ, typmod, coerceExplicit, ExplicitCast)
	if n == nil {
		fail("cast to " + name)
	}
	return n
}

var binaryOpNames = map[parser.OpCode]string{
	parser.OpAdd: "+", parser.OpSub: "-", parser.OpMul: "*", parser.OpDiv: "/", parser.OpMod: "%", parser.OpPow: "^",
	parser.OpConcat: "||", parser.OpEq: "=", parser.OpLt: "<", parser.OpGt: ">", parser.OpLe: "<=", parser.OpGe: ">=", parser.OpNe: "<>",
	parser.OpLike: "~~", parser.OpNotLike: "!~~", parser.OpILike: "~~*", parser.OpNotILike: "!~~*",
	parser.OpRegexMatch: "~", parser.OpRegexIMatch: "~*", parser.OpRegexNoMatch: "!~", parser.OpRegexINoMatch: "!~*",
	parser.OpBitAnd: "&", parser.OpBitOr: "|", parser.OpBitXor: "#", parser.OpBitShiftLeft: "<<", parser.OpBitShiftRight: ">>",
	parser.OpContainedBy: "<@", parser.OpContains: "@>", parser.OpOverlap: "&&",
	parser.OpJSONGet: "->", parser.OpJSONGetText: "->>", parser.OpJSONPathGet: "#>", parser.OpJSONPathGetText: "#>>",
	parser.OpOverLeft: "&<", parser.OpOverRight: "&>", parser.OpAdjacent: "-|-",
}

func (r *resolver) binary(x *optimizer.BinaryOp) Node {
	switch x.Op {
	case parser.OpAnd, parser.OpOr:
		op := AndExpr
		if x.Op == parser.OpOr {
			op = OrExpr
		}
		return boolExpr(op, r.coerceToBoolean(r.expr(x.Left)), r.coerceToBoolean(r.expr(x.Right)))
	}
	name, ok := binaryOpNames[x.Op]
	if !ok {
		fail("operator " + x.Op.String())
	}
	left := r.expr(x.Left)
	var right Node
	if esc, ok := x.Right.(*optimizer.LikeEscapePattern); ok {
		right = r.funcCall("pg_catalog", "like_escape", []Node{r.expr(esc.Pattern), r.expr(esc.Escape)}, ExplicitCall)
	} else {
		right = r.expr(x.Right)
	}
	return r.op(name, left, right)
}

// op is make_op for a binary operator.
func (r *resolver) op(name string, left, right Node) *OpExpr {
	o := r.c.oper(name, left.Type(), right.Type())
	return r.opExpr(o, []uint32{o.Left, o.Right}, left, right)
}

func (r *resolver) prefixOp(name string, arg Node) Node {
	o := r.c.leftOper(name, arg.Type())
	return r.opExpr(o, []uint32{o.Right}, arg)
}

func (r *resolver) opExpr(o *OperInfo, declared []uint32, args ...Node) *OpExpr {
	p := r.c.Proc(o.Code)
	if p == nil || p.RetSet {
		fail("function of operator " + o.Name)
	}
	ret := r.functionArguments(args, declared, o.Result)
	return &OpExpr{Base: Base{TypeOID: ret, TypeMod: -1}, Op: o.OID, Func: o.Code, Args: args}
}

// functionArguments is enforce_generic_type_consistency and make_fn_arguments:
// it coerces args in place and returns the result type.
func (r *resolver) functionArguments(args []Node, declared []uint32, ret uint32) uint32 {
	actual := make([]uint32, len(args))
	for i, a := range args {
		actual[i] = a.Type()
	}
	ret = r.c.enforceGenericTypeConsistency(actual, declared, ret)
	for i, a := range args {
		if actual[i] != declared[i] {
			args[i] = r.coerceType(a, declared[i], -1, coerceImplicit, ImplicitCast)
		}
	}
	return ret
}

// scalarArrayOp is make_scalar_array_op.
func (r *resolver) scalarArrayOp(name string, useOr bool, left, right Node) Node {
	arrayType := right.Type()
	elem := uint32(unknownOID)
	if arrayType != unknownOID {
		if elem = r.c.getBaseElementType(arrayType); elem == 0 {
			fail("ANY/ALL without an array")
		}
	}
	return r.scalarArrayOpExpr(r.c.oper(name, left.Type(), elem), useOr, left, right)
}

func (r *resolver) scalarArrayOpExpr(o *OperInfo, useOr bool, left, right Node) Node {
	arrayType, elem := right.Type(), uint32(unknownOID)
	if arrayType != unknownOID {
		elem = r.c.getBaseElementType(arrayType)
	}
	declared := []uint32{o.Left, o.Right}
	ret := r.c.enforceGenericTypeConsistency([]uint32{left.Type(), elem}, declared, o.Result)
	p := r.c.Proc(o.Code)
	if ret != boolOID || p == nil || p.RetSet {
		fail("ANY/ALL operator")
	}
	if isPolymorphic(declared[1]) {
		declared[1] = arrayType
	} else {
		t := r.c.Type(declared[1])
		if t == nil || t.Array == 0 {
			fail("ANY/ALL array type")
		}
		declared[1] = t.Array
	}
	args := []Node{left, right}
	for i, a := range args {
		if a.Type() != declared[i] {
			args[i] = r.coerceType(a, declared[i], -1, coerceImplicit, ImplicitCast)
		}
	}
	return &ScalarArrayOpExpr{Base: Base{TypeOID: boolOID, TypeMod: -1}, Op: o.OID, Func: o.Code, UseOr: useOr, Args: args}
}

func (r *resolver) in(x *optimizer.InExpr) Node {
	if x.Plan != nil || x.Subquery != nil || len(x.List) == 0 {
		fail("sub-select")
	}
	name, useOr := "=", true
	switch {
	case x.AnyOp != 0:
		var ok bool
		if name, ok = binaryOpNames[x.AnyOp]; !ok {
			fail("ANY/ALL operator")
		}
		useOr = !x.AllOp
	case x.NotEqualAny:
		name = "<>"
	case x.Quantified:
	case x.Negated:
		name, useOr = "<>", false
	}
	quantified := x.Quantified || x.AnyOp != 0 || x.NotEqualAny
	left := r.expr(x.Operand)
	if quantified {
		var right Node
		switch {
		case x.SplicedArray && len(x.SplicedCasts) == 0:
			right = r.arrayExpr(x.List, 0, 0, -1)
		case x.SplicedArray:
			right = r.splicedCast(x)
		case len(x.List) == 1:
			right = r.expr(x.List[0])
		default:
			fail("ANY/ALL list")
		}
		n := r.scalarArrayOp(name, useOr, left, right)
		if x.Negated {
			n = notExpr(n)
		}
		return n
	}
	// transformAExprIn. A one-element IN never reaches here: the parser writes
	// it as a comparison.
	if len(x.List) == 1 {
		fail("one-element list")
	}
	var vars, nonvars, all []Node
	for _, item := range x.List {
		n := r.expr(item)
		all = append(all, n)
		if containsVar(n) {
			vars = append(vars, n)
		} else {
			nonvars = append(nonvars, n)
		}
	}
	var result Node
	if len(nonvars) > 1 {
		types := []uint32{left.Type()}
		for _, n := range nonvars {
			types = append(types, n.Type())
		}
		scalar := r.c.selectCommonType(types)
		if scalar != 0 && !r.c.verifyCommonType(scalar, types) {
			scalar = 0
		}
		array := uint32(0)
		if t := r.c.Type(scalar); t != nil && scalar != recordOID {
			array = t.Array
		}
		if array != 0 {
			for i, n := range nonvars {
				nonvars[i] = r.coerceToCommonType(n, scalar)
			}
			result = r.scalarArrayOp(name, useOr, left, &ArrayExpr{Base: Base{TypeOID: array, TypeMod: commonTypmod(scalar, nonvars)}, Elem: scalar, Elems: nonvars})
			all = vars
		}
	}
	for _, n := range all {
		l := left
		if result != nil || len(all) > 1 {
			l = r.expr(x.Operand) // copyObject: coercions and collations are per use
		}
		var cmp Node = r.coerceToBoolean(r.op(name, l, n))
		switch {
		case result == nil:
			result = cmp
		case useOr:
			result = boolExpr(OrExpr, result, cmp)
		default:
			result = boolExpr(AndExpr, result, cmp)
		}
	}
	return result
}

func containsVar(n Node) bool {
	found := false
	Walk(n, func(c Node) bool {
		if _, ok := c.(*Var); ok {
			found = true
		}
		return !found
	})
	return found
}

// splicedCast rebuilds ARRAY[...]::type under ANY, whose cast the parser took
// off when it spliced the elements into the list.
func (r *resolver) splicedCast(x *optimizer.InExpr) Node {
	if len(x.SplicedCasts) != 1 || strings.Contains(x.SplicedCasts[0], "(") {
		fail("ANY over a cast array")
	}
	name := x.SplicedCasts[0]
	typ := r.typeOf(catalog.Type{Name: strings.TrimSuffix(name, "[]"), IsArray: strings.HasSuffix(name, "[]")})
	elem := r.c.getElementType(typ)
	if elem == 0 {
		fail("ANY over a cast array")
	}
	return r.arrayExpr(x.List, typ, elem, -1)
}

// arrayExpr is transformArrayExpr; array is 0 without a target type.
func (r *resolver) arrayExpr(items []optimizer.Expr, array, elem uint32, typmod int32) Node {
	var elems []Node
	multi := false
	for _, it := range items {
		if f, ok := it.(*optimizer.FuncCall); ok && f.Name == "array_construct" {
			elems = append(elems, r.arrayExpr(f.Args, array, elem, typmod))
			multi = true
			continue
		}
		n := r.expr(it)
		if t := n.Type(); t != int2vectorOID && t != oidvectorOID && r.c.isArray(t) {
			multi = true
		}
		elems = append(elems, n)
	}
	target, hard := elem, true
	if array != 0 {
		if multi {
			target = array
		}
	} else {
		if len(elems) == 0 {
			fail("empty array without a type")
		}
		types := make([]uint32, len(elems))
		for i, n := range elems {
			types[i] = n.Type()
		}
		if target = r.c.selectCommonType(types); target == 0 {
			fail("array elements without a common type")
		}
		hard = false
		if multi {
			array, elem = target, r.c.getElementType(target)
		} else if t := r.c.Type(target); t != nil {
			array, elem = t.Array, target
		}
		if array == 0 || elem == 0 {
			fail("no array type")
		}
	}
	for i, n := range elems {
		if !hard {
			elems[i] = r.coerceToCommonType(n, target)
		} else if elems[i] = r.coerceToTargetType(n, target, typmod, coerceExplicit, ExplicitCast); elems[i] == nil {
			fail("array element cast")
		}
	}
	a := &ArrayExpr{Base: Base{TypeOID: array, TypeMod: -1}, Elem: elem, MultiDims: multi, Elems: elems}
	a.TypeMod = commonTypmod(target, elems)
	return a
}

// commonTypmod is exprTypmod's rule for CASE and ARRAY: the typmod all inputs
// of the result type share.
func commonTypmod(typ uint32, ns []Node) int32 {
	if len(ns) == 0 {
		return -1
	}
	m := ns[0].Typmod()
	for _, n := range ns {
		if n.Type() != typ || n.Typmod() != m {
			return -1
		}
	}
	return m
}

func (r *resolver) caseExpr(x *optimizer.CaseExpr) Node {
	c := &CaseExpr{}
	if x.Operand != nil {
		arg := r.expr(x.Operand)
		if arg.Type() == unknownOID {
			arg = r.coerceToCommonType(arg, textOID)
		}
		r.c.assignCollations(arg)
		c.Arg = arg
	}
	var results []Node
	for _, w := range x.Whens {
		cond := r.expr(w.When)
		if c.Arg != nil {
			test := &CaseTestExpr{Base{TypeOID: c.Arg.Type(), TypeMod: c.Arg.Typmod(), Collation: c.Arg.Coll()}}
			cond = r.op("=", test, cond)
		}
		c.Whens = append(c.Whens, CaseWhen{Cond: r.coerceToBoolean(cond), Result: r.expr(w.Then)})
		results = append(results, c.Whens[len(c.Whens)-1].Result)
	}
	c.Default = &Const{Base: Base{TypeOID: unknownOID, TypeMod: -1}, IsNull: true}
	if x.Else != nil {
		c.Default = r.expr(x.Else)
	}
	types := []uint32{c.Default.Type()}
	for _, n := range results {
		types = append(types, n.Type())
	}
	typ := r.c.selectCommonType(types)
	if typ == 0 {
		fail("CASE results without a common type")
	}
	c.TypeOID = typ
	c.Default = r.coerceToCommonType(c.Default, typ)
	results = results[:0]
	for i := range c.Whens {
		c.Whens[i].Result = r.coerceToCommonType(c.Whens[i].Result, typ)
		results = append(results, c.Whens[i].Result)
	}
	c.TypeMod = commonTypmod(typ, append([]Node{c.Default}, results...))
	return c
}

func (r *resolver) exprs(es []optimizer.Expr) []Node {
	out := make([]Node, len(es))
	for i, e := range es {
		out[i] = r.expr(e)
	}
	return out
}

func (r *resolver) call(x *optimizer.FuncCall) Node {
	if x.Star || x.Distinct || x.Variadic {
		fail("function call form")
	}
	if x.Op != nil {
		return r.operatorCall(x)
	}
	if x.Operator != "" {
		// The planner replaced an operator by the function behind it.
		op := parser.ParseBinaryOp(x.Operator)
		name := binaryOpNames[op]
		if x.Operator == "~" && len(x.Args) == 1 {
			return r.prefixOp("~", r.expr(x.Args[0]))
		}
		if name == "" || len(x.Args) != 2 {
			fail("operator " + x.Operator)
		}
		return r.op(name, r.expr(x.Args[0]), r.expr(x.Args[1]))
	}
	name := x.Name
	if x.SQLName != "" {
		name = x.SQLName
	}
	if strings.Contains(name, optimizer.RangeOpTypeSep) {
		fail("function " + name)
	}
	switch name {
	case "array_construct":
		return r.arrayExpr(x.Args, 0, 0, -1)
	case "array_subscript", "array_slice":
		return r.subscript(x)
	case "coalesce", "greatest", "least":
		args := r.exprs(x.Args)
		types := make([]uint32, len(args))
		for i, n := range args {
			types[i] = n.Type()
		}
		typ := r.c.selectCommonType(types)
		if typ == 0 {
			fail("arguments without a common type")
		}
		for i, n := range args {
			args[i] = r.coerceToCommonType(n, typ)
		}
		kind := "MinMaxExpr"
		if name == "coalesce" {
			kind = "CoalesceExpr"
		}
		return &Other{Base: Base{TypeOID: typ, TypeMod: commonTypmod(typ, args)}, Kind: kind, Args: args}
	case "nullif":
		if len(x.Args) != 2 {
			break
		}
		op := r.op("=", r.expr(x.Args[0]), r.expr(x.Args[1]))
		return &Other{Base: Base{TypeOID: op.Args[0].Type(), TypeMod: op.Args[0].Typmod()}, Kind: "NullIfExpr", Args: op.Args}
	case "current_date", "current_time", "current_timestamp", "localtime", "localtimestamp",
		"current_user", "session_user", "current_role", "user", "current_catalog", "current_schema", "system_user", "row", "grouping":
		// SQLValueFunction, RowExpr, GroupingFunc. current_schema() is a
		// function, but goopg does not keep the difference.
		fail(name)
	}
	schema := ""
	if i := strings.IndexByte(name, '.'); i >= 0 {
		schema, name = name[:i], name[i+1:]
	}
	return r.funcCall(schema, name, r.exprs(x.Args), ExplicitCall)
}

func (r *resolver) subscript(x *optimizer.FuncCall) Node {
	base := r.expr(x.Args[0])
	container := base.Type()
	elem := r.c.getElementType(container)
	if elem == 0 {
		fail("subscript of a non-array")
	}
	index := func(e optimizer.Expr) Node {
		n := r.coerceToTargetType(r.expr(e), int4OID, -1, coerceAssignment, ImplicitCast)
		if n == nil {
			fail("array subscript")
		}
		return n
	}
	ref := &SubscriptingRef{Base: Base{TypeOID: elem, TypeMod: base.Typmod()}, Container: container, Elem: elem, Expr: base}
	if x.Name == "array_subscript" {
		for _, e := range x.Args[1:] {
			ref.Upper = append(ref.Upper, index(e))
		}
		return ref
	}
	if inner, ok := x.Args[0].(*optimizer.FuncCall); ok && (inner.Name == "array_slice" || inner.Name == "array_subscript") {
		fail("nested array slice")
	}
	bound := func(e optimizer.Expr) Node {
		if c, ok := e.(*optimizer.NullConst); ok && c.Type.Name == "" {
			return nil // omitted
		}
		return index(e)
	}
	ref.TypeOID = container
	ref.Lower = []Node{bound(x.Args[1])}
	ref.Upper = []Node{bound(x.Args[2])}
	return ref
}

// funcCandidate is func_get_detail for a function that is not a cast in
// disguise; nil when none fits.
func (r *resolver) funcCandidate(schema, name string, types []uint32) (*candidate, *ProcInfo) {
	cands := r.c.functions(schema, name, len(types), true)
	var best *candidate
	for i := range cands {
		if exactArgs(cands[i].args[:len(types)], types) {
			best = &cands[i]
			break
		}
	}
	if best == nil {
		var match []candidate
		for _, cd := range cands {
			if r.c.canCoerceType(types, cd.args[:len(types)], coerceImplicit) {
				match = append(match, cd)
			}
		}
		if len(match) > 1 {
			if match = r.c.funcSelectCandidate(types, match); match == nil {
				fail("function " + name + " is not unique")
			}
		}
		if len(match) == 0 {
			return nil, nil
		}
		best = &match[0]
	}
	p := r.c.Proc(best.oid)
	if best.oid == 0 || p == nil || best.ndefault > 0 {
		fail("function " + name)
	}
	return best, p
}

func exactArgs(a, b []uint32) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// funcCall is ParseFuncOrColumn for a plain function.
func (r *resolver) funcCall(schema, name string, args []Node, form CoercionForm) Node {
	types := make([]uint32, len(args))
	exact := false
	for i, a := range args {
		types[i] = a.Type()
	}
	for _, cd := range r.c.functions(schema, name, len(types), true) {
		exact = exact || exactArgs(cd.args[:len(types)], types)
	}
	if !exact && len(args) == 1 && (schema == "" || schema == "pg_catalog") {
		if n := r.castInDisguise(name, args[0]); n != nil {
			return n
		}
	}
	cd, p := r.funcCandidate(schema, name, types)
	if cd == nil || p.Kind != 'f' {
		fail("function " + name)
	}
	ret := r.functionArguments(args, cd.args[:len(args)], p.RetType)
	if p.RetSet { // after the arguments: they have given a parameter its type
		fail("function " + name)
	}
	args, variadic := r.collectVariadic(args, cd, p)
	return &FuncExpr{Base: Base{TypeOID: ret, TypeMod: -1}, Func: p.OID, Variadic: variadic, Format: form, Args: args}
}

func (r *resolver) collectVariadic(args []Node, cd *candidate, p *ProcInfo) ([]Node, bool) {
	if cd.nvargs == 0 || p.Variadic == anyOID {
		return args, false
	}
	fixed := len(args) - cd.nvargs
	elems := append([]Node(nil), args[fixed:]...)
	t := r.c.Type(elems[0].Type())
	if t == nil || t.Array == 0 {
		fail("VARIADIC array type")
	}
	array := &ArrayExpr{Base: Base{TypeOID: t.Array, TypeMod: commonTypmod(t.OID, elems)}, Elem: t.OID, Elems: elems}
	return append(append([]Node(nil), args[:fixed]...), array), true
}

// castInDisguise handles a type name used as a function (FUNCDETAIL_COERCION).
func (r *resolver) castInDisguise(name string, arg Node) Node {
	t := r.c.typeByName[name]
	if t == nil || t.TypType != 'b' && t.TypType != 'r' {
		return nil
	}
	if _, isConst := arg.(*Const); !isConst || arg.Type() != unknownOID {
		switch path, _ := r.c.findCoercionPathway(t.OID, arg.Type(), coerceExplicit); path {
		case pathRelabel:
		case pathViaIO:
			if (arg.Type() == recordOID || r.c.isComplex(arg.Type())) && t.Category == 'S' {
				return nil
			}
		default:
			return nil
		}
	}
	return r.coerceType(arg, t.OID, -1, coerceExplicit, ExplicitCall)
}

// aggregate is ParseFuncOrColumn and transformAggregateCall for an aggregate.
func (r *resolver) aggregate(x optimizer.AggregateCall) Node {
	var args []Node
	for _, e := range append([]optimizer.Expr{x.Arg, x.Arg2}, x.ExtraArgs...) {
		if e != nil {
			args = append(args, r.expr(e))
		}
	}
	if x.Star {
		args = nil
	}
	direct := len(args)
	order := x.OrderBy
	if x.WithinGroup {
		if direct > 1 || len(x.OrderBy) > 0 || x.Distinct {
			fail("ordered-set aggregate form")
		}
		order = x.WithinGroupOrderBy
		for _, k := range order {
			args = append(args, r.expr(k.Expr))
		}
	}
	types := make([]uint32, len(args))
	for i, a := range args {
		types[i] = a.Type()
	}
	schema, name := "", x.Name
	if i := strings.IndexByte(name, '.'); i >= 0 {
		schema, name = name[:i], name[i+1:]
	}
	cd, p := r.funcCandidate(schema, name, types)
	if cd == nil || p.Kind != 'a' {
		fail("aggregate " + name)
	}
	info, builtin := r.c.aggs[p.OID]
	if !builtin {
		info = aggInfo{kind: 'n'}
	}
	if info.kind == 'h' || (info.kind == 'o') != x.WithinGroup || x.WithinGroup && info.direct != direct {
		fail("aggregate " + name)
	}
	a := &Aggref{Func: p.OID, Kind: info.kind, Star: x.Star}
	a.TypeOID, a.TypeMod = r.functionArguments(args, cd.args[:len(args)], p.RetType), -1
	args, a.Variadic = r.collectVariadic(args, cd, p)

	if x.WithinGroup {
		a.DirectArgs, args = args[:direct], args[direct:]
	}
	for _, n := range args {
		a.Args = append(a.Args, TargetEntry{Expr: n})
	}
	for i, k := range order {
		at := i
		if !x.WithinGroup {
			at = r.sortTarget(a, k.Expr)
		}
		a.Order = r.addSort(a, a.Order, at, k)
	}
	if x.Distinct {
		// transformDistinctClause: ORDER BY's entries first, then the rest.
		for _, s := range a.Order {
			for _, t := range a.Args {
				if t.Ref == s.Ref && t.Junk {
					fail("DISTINCT with an ORDER BY expression outside the arguments")
				}
			}
			a.Distinct = append(a.Distinct, s)
		}
		for i := range a.Args {
			a.Distinct = r.addSort(a, a.Distinct, i, optimizer.SortKey{})
		}
	}
	if x.Filter != nil {
		a.Filter = r.coerceToBoolean(r.expr(x.Filter))
	}
	return a
}

// sortTarget is findTargetlistEntrySQL99.
func (r *resolver) sortTarget(a *Aggref, e optimizer.Expr) int {
	n := r.expr(e)
	for i, t := range a.Args {
		if Equal(n, StripImplicitCoercions(t.Expr)) {
			return i
		}
	}
	if n.Type() == unknownOID {
		n = r.coerceType(n, textOID, -1, coerceImplicit, ImplicitCast)
	}
	a.Args = append(a.Args, TargetEntry{Expr: n, Junk: true})
	return len(a.Args) - 1
}

// addSort is addTargetToSortList: a target already in the list is not added
// twice.
func (r *resolver) addSort(a *Aggref, list []SortGroupClause, at int, k optimizer.SortKey) []SortGroupClause {
	t := &a.Args[at]
	if t.Expr.Type() == unknownOID {
		t.Expr = r.coerceType(t.Expr, textOID, -1, coerceImplicit, ImplicitCast)
	}
	lt, eq, gt, ok := r.c.SortOperators(t.Expr.Type())
	if !ok || lt == 0 || eq == 0 || gt == 0 {
		fail("no sort operator")
	}
	op := lt
	if k.Desc {
		op = gt
	}
	if t.Ref != 0 {
		for _, s := range list {
			if s.Ref == t.Ref {
				return list
			}
		}
	} else {
		for _, o := range a.Args {
			t.Ref = max(t.Ref, o.Ref)
		}
		t.Ref++
	}
	return append(list, SortGroupClause{Ref: t.Ref, EqOp: eq, SortOp: op, NullsFirst: k.NullsFirst})
}

// StripImplicitCoercions is nodeFuncs.c's.
func StripImplicitCoercions(n Node) Node {
	switch x := n.(type) {
	case *FuncExpr:
		if x.Format == ImplicitCast {
			return StripImplicitCoercions(x.Args[0])
		}
	case *RelabelType:
		if x.Format == ImplicitCast {
			return StripImplicitCoercions(x.Arg)
		}
	case *CoerceViaIO:
		if x.Format == ImplicitCast {
			return StripImplicitCoercions(x.Arg)
		}
	}
	return n
}
