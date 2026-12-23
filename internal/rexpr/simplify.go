package rexpr

// Simplification, after clauses.c (eval_const_expressions) and prepqual.c. It
// works on its own copy of the nodes it changes.

import (
	_ "embed" // foldable.tsv
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// simplifier carries the state of eval_const_expressions_context.
type simplifier struct {
	*resolver
	caseVal *Const // constant CASE argument
}

func (r *resolver) simplify(n Node) Node {
	return (&simplifier{resolver: r}).mutate(n)
}

func (s *simplifier) list(ns []Node) []Node {
	if ns == nil {
		return nil
	}
	out := make([]Node, len(ns))
	for i, n := range ns {
		if n != nil {
			out[i] = s.mutate(n)
		}
	}
	return out
}

func allConst(ns []Node) bool {
	for _, n := range ns {
		if _, ok := n.(*Const); !ok {
			return false
		}
	}
	return true
}

func (s *simplifier) mutate(n Node) Node {
	switch x := n.(type) {
	case *Param:
		if x.Kind != ParamExtern || s.s.Bound == nil {
			return x
		}
		v, ok := s.s.Bound(x.ID)
		if !ok {
			return x
		}
		if x.TypeOID == parsefunc.UnknownOID {
			parsefunc.Fail("parameter of unknown type")
		}
		if v.IsNull {
			return nullConst(x.TypeOID, x.TypeMod, x.Collation)
		}
		return &Const{Base: x.Base, Value: s.input(x.TypeOID, -1, v.Text)}
	case *FuncExpr:
		c := *x
		c.Args = s.list(x.Args)
		return s.function(&c)
	case *OpExpr:
		c := *x
		c.Args = s.list(x.Args)
		if v := s.evalFunction(foldKey{'O', c.Op}, c.Func, c.Base, c.InColl, c.Args, func() string { return s.opSQL(c.Op, c.Args) }); v != nil {
			return v
		}
		if c.Op == booleanEqualOperator || c.Op == booleanNotEqualOperator {
			if v := s.booleanEquality(c.Op, c.Args); v != nil {
				return v
			}
		}
		return s.inlineOp(&c)
	case *DistinctExpr:
		c := *x
		c.Args = s.list(x.Args)
		if !allConst(c.Args) {
			return &c
		}
		a, b := c.Args[0].(*Const), c.Args[1].(*Const)
		if a.IsNull || b.IsNull {
			return boolConst(a.IsNull != b.IsNull)
		}
		if v := s.evalFunction(foldKey{'O', c.Op}, c.Func, c.Base, c.InColl, c.Args, func() string { return s.opSQL(c.Op, c.Args) }); v != nil {
			return boolConst(v.Value != "t")
		}
		return &c
	case *ScalarArrayOpExpr:
		c := *x
		c.Args = s.list(x.Args)
		if allConst(c.Args) {
			parsefunc.Fail("constant ANY/ALL")
		}
		return &c
	case *BoolExpr:
		if x.Op == NotExpr {
			return s.negate(s.mutate(x.Args[0]))
		}
		return s.andOr(x)
	case *RelabelType:
		return applyRelabelType(s.mutate(x.Arg), x.TypeOID, x.TypeMod, x.Collation, x.Format)
	case *CollateExpr:
		arg := s.mutate(x.Arg)
		return applyRelabelType(arg, arg.Type(), arg.Typmod(), x.Collation, ImplicitCast)
	case *CoerceViaIO:
		c := *x
		c.Arg = s.mutate(x.Arg)
		if k, ok := c.Arg.(*Const); ok {
			if k.IsNull {
				return nullConst(c.TypeOID, -1, c.Collation)
			}
			if immutableIO[k.TypeOID] && immutableIO[c.TypeOID] {
				return &Const{Base: c.Base, Value: s.input(c.TypeOID, -1, k.Value)}
			}
		}
		return &c
	case *NullTest:
		c := *x
		c.Arg = s.mutate(x.Arg)
		if k, ok := c.Arg.(*Const); ok && !c.IsRow {
			return boolConst(k.IsNull == c.IsNull)
		}
		return &c
	case *CaseExpr:
		return s.caseExpr(x)
	case *CaseTestExpr:
		if s.caseVal != nil {
			return s.caseVal
		}
		return x
	case *ArrayExpr:
		c := *x
		c.Elems = s.list(x.Elems)
		if !allConst(c.Elems) {
			return &c
		}
		if c.MultiDims {
			parsefunc.Fail("constant multidimensional array")
		}
		return &Const{Base: c.Base, Value: arrayOut(c.Elems)}
	case *SubscriptingRef:
		c := *x
		c.Upper, c.Lower, c.Expr = s.list(x.Upper), s.list(x.Lower), s.mutate(x.Expr)
		if _, ok := c.Expr.(*Const); ok {
			parsefunc.Fail("subscript of a constant")
		}
		return &c
	case *Other:
		if x.Kind != "ArrayCoerceExpr" {
			return x
		}
		c := *x
		c.Args = s.list(x.Args)
		if k, ok := c.Args[0].(*Const); ok && x.TypeMod == -1 {
			if v := s.coerceConstArray(k, c.Base); v != nil {
				return v
			}
		}
		return &c
	case *Aggref:
		c := *x
		c.DirectArgs = s.list(x.DirectArgs)
		c.Args = append([]TargetEntry(nil), x.Args...)
		for i := range c.Args {
			c.Args[i].Expr = s.mutate(c.Args[i].Expr)
		}
		if x.Filter != nil {
			c.Filter = s.mutate(x.Filter)
		}
		return &c
	}
	// The remaining nodes are leaves, or do not ship whatever is below them.
	return n
}

// coerceConstArray converts the elements of a constant array one by one; nil
// when one stays an expression.
func (s *simplifier) coerceConstArray(k *Const, result Base) *Const {
	if k.IsNull {
		return nullConst(result.TypeOID, result.TypeMod, result.Collation)
	}
	from, to := s.c.GetElementType(k.TypeOID), s.c.GetElementType(result.TypeOID)
	if from == 0 || to == 0 {
		return nil
	}
	items := parseArray(from, k.Value)
	for i, it := range items {
		if it.(*Const).Collation = s.c.TypCollation(from); it.(*Const).IsNull {
			continue
		}
		n := s.coerceToTargetType(it, to, -1, parsefunc.CoerceExplicit, ExplicitCast)
		if n == nil {
			return nil
		}
		s.c.assignCollations(n)
		v, ok := s.mutate(n).(*Const)
		if !ok {
			return nil
		}
		items[i] = v
	}
	return &Const{Base: result, Value: arrayOut(items)}
}

// immutableIO lists the types whose input and output functions are both
// immutable and that input accepts.
var immutableIO = map[uint32]bool{
	parsefunc.BoolOID: true, parsefunc.ByteaOID: true, parsefunc.CharOID: true, parsefunc.NameOID: true, parsefunc.Int8OID: true, parsefunc.Int2OID: true, parsefunc.Int4OID: true, parsefunc.TextOID: true,
	parsefunc.OIDOID: true, parsefunc.JSONOID: true, parsefunc.Float4OID: true, parsefunc.Float8OID: true, parsefunc.BpcharOID: true, parsefunc.VarcharOID: true, parsefunc.BitOID: true,
	parsefunc.VarbitOID: true, parsefunc.NumericOID: true, 829: true, 2950: true, parsefunc.JSONBOID: true,
}

// foldable holds the immutable functions, casts and operators whose results in
// goopg were compared with PostgreSQL's: a constant that goopg computes is sent
// to the other server, and one that merely looks right would change the query.
// consteval_test.go writes the file.
//
//go:embed foldable.tsv
var foldableTSV string

type foldKey struct {
	kind byte // as in testdata/consteval.sql
	oid  uint32
}

var foldable = func() map[foldKey]bool {
	m := map[foldKey]bool{}
	for _, l := range strings.Split(foldableTSV, "\n") {
		if f := strings.Split(l, "\t"); len(f) == 3 {
			oid, _ := strconv.ParseUint(f[1], 10, 32)
			m[foldKey{f[0][0], uint32(oid)}] = true
		}
	}
	return m
}()

var allFoldable bool // set while the file is made

// evalFunction is evaluate_function: nil when the call must stay.
func (s *simplifier) evalFunction(key foldKey, fn uint32, result Base, inColl uint32, args []Node, sql func() string) *Const {
	p := s.c.Proc(fn)
	if p == nil {
		parsefunc.Fail("unknown function")
	}
	if p.RetSet || p.RetType == parsefunc.RecordOID {
		return nil
	}
	if p.Strict {
		for _, a := range args {
			if isNullConst(a) {
				return nullConst(result.TypeOID, result.TypeMod, result.Collation)
			}
		}
	}
	if !allConst(args) || p.Volatile != 'i' {
		return nil
	}
	for _, a := range args {
		if isNullConst(a) {
			parsefunc.Fail("constant call with NULL")
		}
	}
	if fn >= parsefunc.FirstGenbkiObjectID {
		parsefunc.Fail("constant call of a user function")
	}
	if !allFoldable && !foldable[key] {
		parsefunc.Fail("constant call of a function whose result is not verified")
	}
	if inColl != 0 && inColl != parsefunc.DefaultCollationOID {
		parsefunc.Fail("constant expression with a collation")
	}
	return &Const{Base: result, Value: s.output(result.TypeOID, s.eval(sql(), result.TypeOID))}
}

func (s *simplifier) opSQL(op uint32, args []Node) string {
	o := s.c.Oper(op)
	if o == nil || o.Schema != "" {
		parsefunc.Fail("constant expression with a user operator")
	}
	if len(args) == 1 {
		return "(" + o.Name + " " + s.constSQL(args[0].(*Const)) + ")"
	}
	name := o.Name
	switch name { // the spellings goopg's grammar knows best
	case "~~":
		name = "LIKE"
	case "!~~":
		name = "NOT LIKE"
	case "~~*":
		name = "ILIKE"
	case "!~~*":
		name = "NOT ILIKE"
	}
	return "(" + s.constSQL(args[0].(*Const)) + " " + name + " " + s.constSQL(args[1].(*Const)) + ")"
}

// function is simplify_function for a FuncExpr whose arguments are done.
func (s *simplifier) function(f *FuncExpr) Node {
	if v := s.nativeCall(f); v != nil {
		return v
	}
	if v := s.evalFunction(callKind(f), f.Func, f.Base, f.InColl, f.Args, func() string { return s.callSQL(f) }); v != nil {
		return v
	}
	if n := dropLengthCoercion(f); n != nil {
		return n
	}
	return s.inline(f)
}

// nativeCall computes the calls on constants that goopg's evaluator cannot be
// asked for in a spelling with a certain meaning.
func (s *simplifier) nativeCall(f *FuncExpr) *Const {
	if !allConst(f.Args) {
		return nil
	}
	for _, a := range f.Args {
		if isNullConst(a) {
			return nil
		}
	}
	arg := func(i int) string { return f.Args[i].(*Const).Value }
	typmod := func() int {
		n := int(f.TypeMod)
		if len(f.Args) < 2 || arg(1) != intConst(f.TypeMod).Value {
			parsefunc.Fail("length coercion")
		}
		return n - 4
	}
	v := ""
	switch f.Func {
	case 401: // text(bpchar)
		v = strings.TrimRight(arg(0), " ")
	case 668, 669: // bpchar(bpchar, int4, bool), varchar(varchar, int4, bool)
		v = arg(0)
		limit, n := typmod(), utf8.RuneCountInString(v)
		if limit < 0 {
			break
		}
		if n > limit {
			cut := string([]rune(v)[:limit])
			if arg(2) != "t" && strings.Trim(v[len(cut):], " ") != "" {
				parsefunc.Fail("value too long")
			}
			v = cut
		} else if f.Func == 668 {
			v += strings.Repeat(" ", limit-n)
		}
	case 235, 316, 482, 1746, 311: // int2, int4, int8, numeric, float4 to float8
		v = floatInput(arg(0), false)
		if f.Func == 311 && v != "NaN" && !strings.HasSuffix(v, "Infinity") { // the text rounds to the float4, which has to be widened exactly
			x, _ := strconv.ParseFloat(v, 32)
			v = catalog.PGFloatOut(x, 64)
		}
	case 236, 318, 652, 1745, 312: // the same and float8 to float4
		v = floatInput(arg(0), true)
	case 1637: // like_escape(text, text)
		v = likeEscape(arg(0), arg(1))
	default:
		return nil
	}
	return &Const{Base: f.Base, Value: v}
}

// likeEscape is do_like_escape: the pattern with backslash as its escape.
func likeEscape(pattern, escape string) string {
	if utf8.RuneCountInString(escape) > 1 {
		parsefunc.Fail("escape string")
	}
	if escape == `\` {
		return pattern
	}
	var b strings.Builder
	after := false
	for _, ch := range pattern {
		switch {
		case escape != "" && string(ch) == escape && !after:
			b.WriteByte('\\')
			after = true
			continue
		case ch == '\\':
			b.WriteByte('\\')
			if !after {
				b.WriteByte('\\')
			}
		default:
			b.WriteRune(ch)
		}
		after = false
	}
	return b.String()
}

func callKind(f *FuncExpr) foldKey {
	switch {
	case f.TypeMod >= 0:
		return foldKey{'T', f.Func}
	case f.Format == ExplicitCast || f.Format == ImplicitCast:
		return foldKey{'C', f.Func}
	}
	return foldKey{'F', f.Func}
}

func (s *simplifier) callSQL(f *FuncExpr) string {
	p := s.c.Proc(f.Func)
	arg := func(i int) string { return s.constSQL(f.Args[i].(*Const)) }
	if callKind(f).kind != 'F' {
		t := s.c.Type(f.TypeOID)
		if t.Schema != "" || t.Subscript == 'a' {
			parsefunc.Fail("constant cast")
		}
		return "(" + arg(0) + "::" + s.c.FormatType(f.TypeOID, f.TypeMod) + ")"
	}
	if f.Variadic || p.Variadic != 0 {
		parsefunc.Fail("constant variadic call")
	}
	if p.Name == "extract" || p.Name == "date_part" {
		return "extract(" + sqlkeywords.QuoteIdentifier(f.Args[0].(*Const).Value) + " from " + arg(1) + ")" + map[bool]string{true: "::float8"}[p.Name == "date_part"]
	}
	args := make([]string, len(f.Args))
	for i := range f.Args {
		args[i] = arg(i)
	}
	return p.Name + "(" + strings.Join(args, ", ") + ")"
}

// dropLengthCoercion is the planner support function of the length coercions
// (varchar_support, numeric_support, varbit_support, TemporalSimplify): one
// that cannot change the value becomes a relabeling. interval_support is left
// out; the function then ships as written.
func dropLengthCoercion(f *FuncExpr) Node {
	if len(f.Args) < 2 {
		return nil
	}
	m, ok := f.Args[1].(*Const)
	if !ok || m.IsNull {
		return nil
	}
	src := f.Args[0]
	n64, err := strconv.ParseInt(m.Value, 10, 32)
	if err != nil {
		return nil
	}
	oldMod, newMod := src.Typmod(), int32(n64)
	noop := false
	switch f.Func {
	case 669: // varchar
		noop = newMod < 0 || oldMod >= 0 && oldMod <= newMod
	case 1703: // numeric
		scale := func(m int32) int32 { return (m - 4) & 0x7ff }
		precision := func(m int32) int32 { return (m - 4) >> 16 & 0xffff }
		noop = newMod < 4 || oldMod >= 4 && scale(oldMod) == scale(newMod) && precision(newMod) >= precision(oldMod)
	case 1687: // varbit
		noop = newMod <= 0 || oldMod > 0 && oldMod <= newMod
	case 1961, 1967, 1968, 1969: // timestamp, timestamptz, time, timetz
		noop = newMod < 0 || newMod == 6 || oldMod >= 0 && newMod >= oldMod
	}
	if !noop {
		return nil
	}
	return applyRelabelType(src, src.Type(), newMod, src.Coll(), ExplicitCast)
}

// inline is inline_function for the SQL-language built-ins whose body is one
// other call. Any other SQL function fails: PostgreSQL ships its body, not a
// call.
func (s *simplifier) inline(f *FuncExpr) Node {
	p := s.c.Proc(f.Func)
	if !p.SQL {
		return f
	}
	call := func(fn uint32, args ...Node) Node {
		c := *f
		c.Func, c.Args, c.Format = fn, args, ExplicitCall
		return &c
	}
	space := &Const{Base: Base{TypeOID: parsefunc.TextOID, TypeMod: -1, Collation: parsefunc.DefaultCollationOID}, Value: " "}
	switch f.Func {
	case 879: // lpad(text, int4)
		return call(873, f.Args[0], f.Args[1], space)
	case 880: // rpad(text, int4)
		return call(874, f.Args[0], f.Args[1], space)
	case 1708: // round(numeric)
		return call(1707, f.Args[0], intConst(0))
	case 1710: // trunc(numeric)
		return call(1709, f.Args[0], intConst(0))
	case 1741, 1481: // log(numeric), log10(numeric)
		return call(1736, &Const{Base: Base{TypeOID: parsefunc.NumericOID, TypeMod: -1}, Value: "10"}, f.Args[0])
	case 1384: // date_part(text, date)
		ts := &FuncExpr{Base: Base{TypeOID: parsefunc.TimestampOID, TypeMod: -1}, Func: 2024, Args: f.Args[1:], Format: ExplicitCast}
		return call(2021, f.Args[0], s.function(ts))
	case 2074: // substring(text, text, text)
		escaped := &FuncExpr{Base: Base{TypeOID: parsefunc.TextOID, TypeMod: -1, Collation: f.Collation}, Func: 1986, InColl: f.InColl, Args: f.Args[1:]}
		return call(2073, f.Args[0], s.function(escaped))
	case 1812: // bit_length(bit)
		return call(1681, f.Args[0])
	case 1810, 1811: // bit_length(bytea), bit_length(text): octet_length($1) * 8
		octets := call(1374, f.Args[0])
		if f.Func == 1810 {
			octets = call(720, f.Args[0])
		}
		return &OpExpr{Base: Base{TypeOID: parsefunc.Int4OID, TypeMod: -1}, Op: 514, Func: 141, Args: []Node{octets, intConst(8)}}
	}
	parsefunc.Fail("SQL function " + p.Name)
	return nil
}

// inlineOp is inline_function for an operator: the SQL-language ones are
// commuted forms of another operator ($2 + $1), and text || anything, which
// casts the other side to text.
func (s *simplifier) inlineOp(o *OpExpr) Node {
	p := s.c.Proc(o.Func)
	if !p.SQL {
		return o
	}
	switch o.Func {
	case 2003, 2004: // textanycat, anytextcat
		i := 2004 - o.Func // the argument that is not text
		n := s.coerceToTargetType(o.Args[i], parsefunc.TextOID, -1, parsefunc.CoerceExplicit, ExplicitCast)
		if n == nil {
			break
		}
		s.c.assignCollations(n)
		o.Args[i] = s.mutate(n)
		o.Op, o.Func = 654, 1258 // textcat
		return o
	case 1296, 1298, 1848, 2546, 2547, 2548, 2549, 2550, 2631, 5023:
		if com := s.c.Oper(s.c.Oper(o.Op).Commutator); com != nil {
			o.Op, o.Func, o.Args = com.OID, com.Code, []Node{o.Args[1], o.Args[0]}
			return o
		}
	}
	parsefunc.Fail("SQL function " + p.Name)
	return nil
}

const (
	booleanEqualOperator    = 91
	booleanNotEqualOperator = 85
)

// booleanEquality is simplify_boolean_equality.
func (s *simplifier) booleanEquality(op uint32, args []Node) Node {
	for i, a := range args {
		k, ok := a.(*Const)
		if !ok {
			continue
		}
		other := args[1-i]
		if (k.Value == "t") == (op == booleanEqualOperator) {
			return other
		}
		return s.negate(other)
	}
	return nil
}

// negate is negate_clause.
func (s *simplifier) negate(n Node) Node {
	switch x := n.(type) {
	case *Const:
		if x.IsNull {
			return nullConst(parsefunc.BoolOID, -1, 0)
		}
		return boolConst(x.Value != "t")
	case *OpExpr:
		if o := s.c.Oper(x.Op); o.Negator != 0 {
			neg := s.c.Oper(o.Negator)
			if neg == nil {
				parsefunc.Fail("negator of " + o.Name)
			}
			c := *x
			c.Op, c.Func = neg.OID, neg.Code
			return &c
		}
	case *ScalarArrayOpExpr:
		if o := s.c.Oper(x.Op); o.Negator != 0 {
			neg := s.c.Oper(o.Negator)
			if neg == nil {
				parsefunc.Fail("negator of " + o.Name)
			}
			c := *x
			c.Op, c.Func, c.UseOr = neg.OID, neg.Code, !x.UseOr
			return &c
		}
	case *BoolExpr:
		if x.Op == NotExpr {
			return x.Args[0]
		}
		args := make([]Node, len(x.Args))
		for i, a := range x.Args {
			args[i] = s.negate(a)
		}
		if x.Op == AndExpr {
			return boolExpr(OrExpr, args...)
		}
		return boolExpr(AndExpr, args...)
	case *NullTest:
		if !x.IsRow {
			c := *x
			c.IsNull = !x.IsNull
			return &c
		}
	}
	return notExpr(n)
}

// andOr is the AND_EXPR and OR_EXPR arms with simplify_and_arguments and
// simplify_or_arguments.
func (s *simplifier) andOr(x *BoolExpr) Node {
	var args []Node
	haveNull := false
	todo := append([]Node(nil), x.Args...)
	for len(todo) > 0 {
		arg := todo[0]
		todo = todo[1:]
		if b, ok := arg.(*BoolExpr); ok && b.Op == x.Op {
			todo = append(append([]Node(nil), b.Args...), todo...)
			continue
		}
		arg = s.mutate(arg)
		if b, ok := arg.(*BoolExpr); ok && b.Op == x.Op {
			todo = append(append([]Node(nil), b.Args...), todo...)
			continue
		}
		if k, ok := arg.(*Const); ok {
			if k.IsNull {
				haveNull = true
			} else if (k.Value == "t") == (x.Op == OrExpr) {
				return k
			}
			continue
		}
		args = append(args, arg)
	}
	if haveNull {
		args = append(args, nullConst(parsefunc.BoolOID, -1, 0))
	}
	switch len(args) {
	case 0:
		return boolConst(x.Op == AndExpr)
	case 1:
		return args[0]
	}
	return boolExpr(x.Op, args...)
}

func (s *simplifier) caseExpr(x *CaseExpr) Node {
	c := *x
	c.Whens = nil
	saved := s.caseVal
	defer func() { s.caseVal = saved }()
	var caseVal *Const
	if x.Arg != nil {
		c.Arg = s.mutate(x.Arg)
		if k, ok := c.Arg.(*Const); ok {
			caseVal, c.Arg = k, nil
		}
	}
	s.caseVal = caseVal
	var def Node
	for _, w := range x.Whens {
		cond := s.mutate(w.Cond)
		always := false
		if k, ok := cond.(*Const); ok {
			if k.IsNull || k.Value != "t" {
				continue
			}
			always = true
		}
		res := s.mutate(w.Result)
		if always {
			def = res
			break
		}
		c.Whens = append(c.Whens, CaseWhen{Cond: cond, Result: res})
	}
	if def == nil {
		def = s.mutate(x.Default)
	}
	if len(c.Whens) == 0 {
		return def
	}
	c.Default = def
	return &c
}

// findDuplicateOrs is prepqual.c's: (A AND B) OR (A AND C) becomes
// A AND (B OR C).
func findDuplicateOrs(n Node) Node {
	b, ok := n.(*BoolExpr)
	if !ok || b.Op == NotExpr {
		return n
	}
	var args []Node
	for _, a := range b.Args {
		a = findDuplicateOrs(a)
		if k, ok := a.(*Const); ok { // NULL counts as false in a condition
			isTrue := !k.IsNull && k.Value == "t"
			if isTrue == (b.Op == OrExpr) {
				return boolConst(isTrue)
			}
			continue
		}
		args = append(args, a)
	}
	args = pullUp(b.Op, args)
	if b.Op == OrExpr {
		return processDuplicateOrs(args)
	}
	switch len(args) {
	case 0:
		return boolConst(true)
	case 1:
		return args[0]
	}
	return boolExpr(AndExpr, args...)
}

func pullUp(op BoolOp, args []Node) []Node {
	var out []Node
	for _, a := range args {
		if b, ok := a.(*BoolExpr); ok && b.Op == op {
			out = append(out, pullUp(op, b.Args)...)
		} else {
			out = append(out, a)
		}
	}
	return out
}

func member(list []Node, n Node) bool {
	for _, m := range list {
		if Equal(m, n) {
			return true
		}
	}
	return false
}

func conjuncts(n Node) []Node {
	if b, ok := n.(*BoolExpr); ok && b.Op == AndExpr {
		return b.Args
	}
	return []Node{n}
}

func processDuplicateOrs(ors []Node) Node {
	switch len(ors) {
	case 0:
		return boolConst(false)
	case 1:
		return ors[0]
	}
	reference := conjuncts(ors[0])
	for _, o := range ors[1:] {
		if c := conjuncts(o); len(c) < len(reference) {
			reference = c
		}
	}
	var winners []Node
	for _, ref := range reference {
		win := !member(winners, ref)
		for _, o := range ors {
			win = win && member(conjuncts(o), ref)
		}
		if win {
			winners = append(winners, ref)
		}
	}
	if len(winners) == 0 {
		return boolExpr(OrExpr, ors...)
	}
	var rest []Node
	for _, o := range ors {
		var left []Node
		for _, a := range conjuncts(o) {
			if !member(winners, a) {
				left = append(left, a)
			}
		}
		if len(left) == 0 {
			rest = nil
			break
		}
		if len(left) == 1 {
			rest = append(rest, left[0])
		} else {
			rest = append(rest, boolExpr(AndExpr, left...))
		}
	}
	switch len(rest) {
	case 0:
	case 1:
		winners = append(winners, rest[0])
	default:
		winners = append(winners, boolExpr(OrExpr, pullUp(OrExpr, rest)...))
	}
	if len(winners) == 1 {
		return winners[0]
	}
	return boolExpr(AndExpr, pullUp(AndExpr, winners)...)
}
