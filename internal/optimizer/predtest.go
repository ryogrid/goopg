package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// A port of predtest.c: does the truth of a clause imply a predicate, or refute
// it? Both are given as AND trees over the same columns, prepared by
// prover.prepare. Implication and refutation come in two forms:
//
//	strong implication  clause true       =>  predicate true
//	weak implication    clause not false  =>  predicate not false
//	strong refutation   clause true       =>  predicate false
//	weak refutation     clause true       =>  predicate false or NULL
//
// "False" means only that there is no proof.

// EvalConstBool evaluates a condition without columns. ok is false if its value
// is NULL or an error.
var EvalConstBool func(env partition.Env, e Expr) (value, ok bool)

// maxSaopArraySize is MAX_SAOP_ARRAY_SIZE: longer arrays are not taken apart.
const maxSaopArraySize = 100

type prover struct {
	cat catalog.Catalog
	im  *catalog.InMemory
	env partition.Env
	// collated says whether the order of a column's values is not that of the
	// database's collation.
	collated func(*ColumnRef) bool
}

func newProver(cat catalog.Catalog, collated func(*ColumnRef) bool) *prover {
	im := inMemoryCat(cat)
	if im == nil || EvalConstBool == nil || PruneEnv == nil {
		return nil
	}
	return &prover{cat: cat, im: im, collated: collated}
}

// atomImplies is predicate_implied_by_simple_clause for operands of every kind. It
// does not know the collations of columns, so it proves nothing from the order of
// strings.
func atomImplies(clause, predicate Expr) bool {
	return EvalConstBool != nil && PruneEnv != nil && (&prover{}).impliesAtom(clause, predicate, false)
}

func (p *prover) evalConst(e Expr) (value, ok bool) {
	if p.env == nil {
		settings := DefaultPlannerSettings()
		if st := planStateOf(p.cat); st != nil {
			settings = st.settings
		}
		p.env = PruneEnv(p.im, settings)
	}
	return EvalConstBool(p.env, e)
}

// prepare does what eval_const_expressions has done to the clauses that
// predtest.c sees: comparisons with true and false are gone, and NOT is pushed
// down.
func (p *prover) prepare(e Expr) Expr {
	switch x := e.(type) {
	case *BinaryOp:
		switch x.Op {
		case parser.OpAnd, parser.OpOr:
			l, r := p.prepare(x.Left), p.prepare(x.Right)
			if l == x.Left && r == x.Right {
				return e
			}
			return &BinaryOp{pos: x.pos, Op: x.Op, Left: l, Right: r}
		case parser.OpEq, parser.OpNe:
			side, other := x.Left, x.Right
			c, ok := other.(*BooleanConst)
			if !ok {
				side, other = other, side
				c, ok = other.(*BooleanConst)
			}
			if ok && isBoolExpr(side) {
				if side = p.prepare(side); c.Value == (x.Op == parser.OpEq) {
					return side
				}
				return negated(side)
			}
		}
	case *UnaryOp:
		if x.Op == parser.OpNot {
			return negated(p.prepare(x.Operand))
		}
	}
	return e
}

func isBoolExpr(e Expr) bool {
	t, ok := ExprResultType(e)
	return ok && !t.IsArray && commonTypeCanonical(t.Name) == "bool"
}

// negated is negate_clause (prepqual.c).
func negated(e Expr) Expr {
	switch x := e.(type) {
	case *BooleanConst:
		return &BooleanConst{pos: x.pos, Value: !x.Value}
	case *NullConst:
		return x
	case *BinaryOp:
		if op, ok := negatorOf(x.Op); ok && hasNegators(x) {
			cp := *x
			cp.Op, cp.NoMerge, cp.NoHash = op, false, false
			return &cp
		}
		switch x.Op {
		case parser.OpAnd:
			return &BinaryOp{pos: x.pos, Op: parser.OpOr, Left: negated(x.Left), Right: negated(x.Right)}
		case parser.OpOr:
			return &BinaryOp{pos: x.pos, Op: parser.OpAnd, Left: negated(x.Left), Right: negated(x.Right)}
		}
	case *UnaryOp:
		if x.Op == parser.OpNot {
			return x.Operand
		}
	case *IsNullExpr:
		if plainNullTest(x) {
			return &IsNullExpr{pos: x.pos, Operand: x.Operand, Negated: !x.Negated}
		}
	case *IsBoolExpr:
		cp := *x
		cp.Negated = !x.Negated
		return &cp
	case *InExpr:
		if x.Plan == nil && !x.Quantified && x.AnyOp == 0 && !x.NotEqualAny {
			cp := *x
			cp.Negated = !x.Negated
			return &cp
		}
	}
	return &UnaryOp{pos: e.Pos(), Op: parser.OpNot, Operand: e}
}

// negatorOf is get_negator.
func negatorOf(op parser.OpCode) (parser.OpCode, bool) {
	for _, pair := range [][2]parser.OpCode{
		{parser.OpEq, parser.OpNe}, {parser.OpLt, parser.OpGe}, {parser.OpLe, parser.OpGt},
		{parser.OpLike, parser.OpNotLike}, {parser.OpILike, parser.OpNotILike},
		{parser.OpRegexMatch, parser.OpRegexNoMatch}, {parser.OpRegexIMatch, parser.OpRegexINoMatch},
	} {
		switch op {
		case pair[0]:
			return pair[1], true
		case pair[1]:
			return pair[0], true
		}
	}
	return 0, false
}

// hasNegators is false for the types whose comparisons have no oprnegate in
// pg_operator, and for a comparison of rows, which is a RowCompareExpr.
func hasNegators(x *BinaryOp) bool {
	for _, side := range []Expr{x.Left, x.Right} {
		if _, isRow := RowConstructor(side); isRow {
			return false
		}
		if t, ok := ExprResultType(side); ok && !t.IsArray {
			switch t.Name {
			case "box", "path", "line", "cid", "aclitem":
				return false
			}
		}
	}
	return true
}

// plainNullTest is !argisrow: a row IS NULL if all its columns are.
func plainNullTest(x *IsNullExpr) bool {
	if isBoolExpr(x.Operand) {
		return true
	}
	t, ok := ExprResultType(x.Operand)
	if !ok || t.IsArray || t.Class != 0 {
		return ok && (t.IsArray || t.Class != catalog.ClassComposite)
	}
	name := commonTypeCanonical(t.Name)
	oid := catalog.TypeNameToOID(name)
	return oid != 0 && (oid != catalog.OIDText || name == "text") && name != "record" // text stands for unknown names
}

// classify is predicate_classify, with the items at once.
func (p *prover) classify(e Expr) (predClass, []Expr) {
	switch x := e.(type) {
	case *BinaryOp:
		switch x.Op {
		case parser.OpAnd:
			return predAnd, splitAnd(e)
		case parser.OpOr:
			return predOr, splitDisjuncts(e, nil)
		}
	case *InExpr:
		return p.classifyArray(x)
	}
	return predAtom, nil
}

// arrayTest says what `x op ANY|ALL (array)` compares.
func arrayTest(x *InExpr) (op parser.OpCode, any bool) {
	switch {
	case x.AnyOp != 0:
		return x.AnyOp, !x.AllOp
	case x.NotEqualAny:
		return parser.OpNe, true
	case x.Negated:
		return parser.OpNe, false
	}
	return parser.OpEq, true
}

func (p *prover) classifyArray(x *InExpr) (predClass, []Expr) {
	elems, ok := p.arrayElements(x)
	if !ok || len(elems) > maxSaopArraySize {
		return predAtom, nil
	}
	op, any := arrayTest(x)
	items := make([]Expr, len(elems))
	for i, e := range elems {
		items[i] = &BinaryOp{pos: x.pos, Op: op, Left: x.Operand, Right: e}
	}
	if any {
		return predOr, items
	}
	return predAnd, items
}

// arrayElements returns what x.Operand is compared with, one by one. ok is false
// if that is not known, or the array is NULL.
func (p *prover) arrayElements(x *InExpr) (elems []Expr, ok bool) {
	if x.Plan != nil {
		return nil, false
	}
	t, known := ExprResultType(x.Operand)
	if !known || t.IsArray {
		return nil, false
	}
	if x.Quantified && !x.SplicedArray {
		if len(x.List) != 1 || pruneArgClass(x.List[0], p.im) != argImmutable {
			return nil, false
		}
		if null, _ := constantNullness(x.List[0]); null {
			return nil, false
		}
		elem, ok := arrayElementType(x.List[0], t)
		if !ok {
			return nil, false
		}
		if p.env == nil {
			p.evalConst(&BooleanConst{})
		}
		elems, err := PruneArrayElements(p.env, x.List[0], elem)
		return elems, err == nil && elems != nil
	}
	if commonTypeCanonical(t.Name) == "bpchar" {
		// Beside a text, or in ARRAY[], the literals are of type text.
		for _, e := range x.List {
			if s, ok := e.(*StringConst); x.Quantified || !ok || !s.IsUntyped() {
				return nil, false
			}
		}
	}
	return x.List, true
}

// implies is predicate_implied_by for two non-empty lists.
func (p *prover) implies(clause, predicate Expr, weak bool) bool {
	class, items := p.classify(clause)
	pclass, pitems := p.classify(predicate)
	switch {
	case class == predOr && pclass == predOr:
		for _, c := range items {
			if !p.impliesAny(c, pitems, weak) {
				return false
			}
		}
		return true
	case class == predOr:
		for _, c := range items {
			if !p.implies(c, predicate, weak) {
				return false
			}
		}
		return true
	case pclass == predAnd:
		for _, x := range pitems {
			if !p.implies(clause, x, weak) {
				return false
			}
		}
		return true
	case pclass == predOr:
		if p.impliesAny(clause, pitems, weak) {
			return true
		}
	}
	if class == predAnd {
		for _, c := range items {
			if p.implies(c, predicate, weak) {
				return true
			}
		}
		return false
	}
	return pclass == predAtom && p.impliesAtom(clause, predicate, weak)
}

func (p *prover) impliesAny(clause Expr, predicates []Expr, weak bool) bool {
	for _, x := range predicates {
		if p.implies(clause, x, weak) {
			return true
		}
	}
	return false
}

// refutes is predicate_refuted_by for two non-empty lists.
func (p *prover) refutes(clause, predicate Expr, weak bool) bool {
	class, items := p.classify(clause)
	pclass, pitems := p.classify(predicate)
	any := func(clauses []Expr) bool {
		for _, c := range clauses {
			if p.refutes(c, predicate, weak) {
				return true
			}
		}
		return false
	}
	each := func(clauses []Expr) bool {
		for _, c := range clauses {
			if !p.refutes(c, predicate, weak) {
				return false
			}
		}
		return true
	}
	if class == predAtom {
		if arg := notArg(clause, true); arg != nil && p.implies(predicate, arg, !weak) {
			return true
		}
	}
	switch pclass {
	case predOr:
		for _, x := range pitems {
			if !p.refutes(clause, x, weak) {
				return false
			}
		}
		return true
	case predAnd:
		if class == predOr {
			return each(items)
		}
		for _, x := range pitems {
			if p.refutes(clause, x, weak) {
				return true
			}
		}
		return class == predAnd && any(items)
	}
	if arg := notArg(predicate, false); arg != nil && p.implies(clause, arg, false) {
		return true
	}
	switch class {
	case predAnd:
		return any(items)
	case predOr:
		return each(items)
	}
	return p.refutesAtom(clause, predicate, weak)
}

// notArg is extract_not_arg, and with strong extract_strong_not_arg: x if e says
// that x is not true, or that it is false.
func notArg(e Expr, strong bool) Expr {
	switch x := e.(type) {
	case *UnaryOp:
		if x.Op == parser.OpNot {
			return x.Operand
		}
	case *IsBoolExpr:
		isFalse := x.TestFalse && !x.Negated
		notTrue := x.TestTrue && x.Negated
		unknown := !x.TestTrue && !x.TestFalse && !x.Negated
		if isFalse || !strong && (notTrue || unknown) {
			return x.Operand
		}
	}
	return nil
}

// impliesAtom is predicate_implied_by_simple_clause.
func (p *prover) impliesAtom(clause, predicate Expr, weak bool) bool {
	if exprEqual(predicate, clause) {
		return true
	}
	if n, ok := predicate.(*IsNullExpr); ok && n.Negated && !weak && plainNullTest(n) && p.strictFor(clause, n.Operand, true) {
		return true
	}
	return p.compare(clause, predicate, false, weak)
}

// refutesAtom is predicate_refuted_by_simple_clause.
func (p *prover) refutesAtom(clause, predicate Expr, weak bool) bool {
	if predicate == clause {
		return false
	}
	cn, clauseTests := clause.(*IsNullExpr)
	pn, predTests := predicate.(*IsNullExpr)
	if clauseTests && !plainNullTest(cn) || predTests && !plainNullTest(pn) {
		return false
	}
	if clauseTests && !cn.Negated {
		return predTests && pn.Negated && exprEqual(pn.Operand, cn.Operand) || weak && p.strictFor(predicate, cn.Operand, true)
	}
	if predTests {
		return !pn.Negated && (clauseTests && exprEqual(cn.Operand, pn.Operand) || p.strictFor(clause, pn.Operand, true))
	}
	return p.compare(clause, predicate, true, weak)
}

// strictFor is clause_is_strict_for: is clause NULL, or with allowFalse at least
// not true, if sub is NULL?
func (p *prover) strictFor(clause, sub Expr, allowFalse bool) bool {
	clause, sub = withoutRelabel(clause), withoutRelabel(sub)
	if exprEqual(clause, sub) {
		return true
	}
	any := func(args ...Expr) bool {
		for _, a := range args {
			if p.strictFor(a, sub, false) {
				return true
			}
		}
		return false
	}
	switch x := clause.(type) {
	case *BinaryOp:
		return strictOperator(x.Op) && any(x.Left, x.Right)
	case *UnaryOp:
		return x.Op != parser.OpNot && any(x.Operand)
	case *CastExpr:
		if null, _ := constantNullness(x); null {
			return true
		}
		return any(x.Operand)
	case *CollateExpr:
		return any(x.Operand)
	case *FuncCall:
		return p.strictFunction(x) && any(x.Args...)
	case *InExpr:
		if x.Plan != nil {
			return false
		}
		op, isAny := arrayTest(x)
		if strictOperator(op) && any(x.Operand) {
			if allowFalse && isAny {
				return true
			}
			// For ALL, only if the array cannot be empty.
			if !x.Quantified || x.SplicedArray {
				return len(x.List) > 0
			}
			if elems, ok := p.arrayElements(x); ok && len(elems) > 0 {
				return true
			}
		}
		return x.Quantified && !x.SplicedArray && len(x.List) == 1 && any(x.List[0])
	}
	return isNullConstExpr(clause)
}

func strictOperator(op parser.OpCode) bool {
	if _, ok := negatorOf(op); ok {
		return true
	}
	switch op {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
		return true
	}
	return false
}

func (p *prover) strictFunction(x *FuncCall) bool {
	if x.Op != nil || x.Star || x.Variadic {
		return false
	}
	if x.RoutineOID != 0 {
		r := x.Routine(p.cat)
		return r != nil && r.Strict
	}
	oids := make([]uint32, len(x.Args))
	for i, a := range x.Args {
		t, ok := ExprResultType(a)
		if !ok {
			return false
		}
		if oids[i], ok = exactTypeOID(t); !ok {
			return false
		}
	}
	id, ok := catalog.LookupProcForNode(strings.ToLower(x.Name), oids)
	return ok && catalog.IsStrictProc(id)
}

// withoutRelabel removes the casts that PostgreSQL makes RelabelTypes of.
func withoutRelabel(e Expr) Expr {
	for {
		x, ok := e.(*CastExpr)
		if !ok || x.Typmod != 0 || !isTextOrVarchar(x.TargetType) {
			return e
		}
		if t, ok := ExprResultType(x.Operand); !ok || t.IsArray || !isTextOrVarchar(t.Name) {
			return e
		}
		e = x.Operand
	}
}

// The strategies of a btree operator family, and <>.
var btreeStrategy = map[parser.OpCode]int{parser.OpLt: 1, parser.OpLe: 2, parser.OpEq: 3, parser.OpGe: 4, parser.OpGt: 5, parser.OpNe: 6}

const (
	none = parser.OpUnknown
	rcLT = parser.OpLt
	rcLE = parser.OpLe
	rcEQ = parser.OpEq
	rcGE = parser.OpGe
	rcGT = parser.OpGt
	rcNE = parser.OpNe
)

// RC_implies_table, RC_refutes_table, RC_implic_table and RC_refute_table, by the
// clause's operator and then the predicate's: < <= = >= > <>.
var (
	rcImplies = [6][6]bool{
		{true, true, false, false, false, true},
		{false, true, false, false, false, false},
		{false, true, true, true, false, false},
		{false, false, false, true, false, false},
		{false, false, false, true, true, true},
		{false, false, false, false, false, true},
	}
	rcRefutes = [6][6]bool{
		{false, false, true, true, true, false},
		{false, false, false, false, true, false},
		{true, false, false, false, true, true},
		{true, false, false, false, false, false},
		{true, true, true, false, false, false},
		{false, false, true, false, false, false},
	}
	rcImplic = [6][6]parser.OpCode{
		{rcGE, rcGE, none, none, none, rcGE},
		{rcGT, rcGE, none, none, none, rcGT},
		{rcGT, rcGE, rcEQ, rcLE, rcLT, rcNE},
		{none, none, none, rcLE, rcLT, rcLT},
		{none, none, none, rcLE, rcLE, rcLE},
		{none, none, none, none, none, rcEQ},
	}
	rcRefute = [6][6]parser.OpCode{
		{none, none, rcGE, rcGE, rcGE, none},
		{none, none, rcGT, rcGT, rcGE, none},
		{rcLE, rcLT, rcNE, rcGT, rcGE, rcEQ},
		{rcLE, rcLT, rcLT, none, none, none},
		{rcLE, rcLE, rcLE, none, none, none},
		{none, none, rcEQ, none, none, none},
	}
)

// comparison is `left op right` as PostgreSQL resolves the operator.
type comparison struct {
	op          parser.OpCode
	left, right Expr
	// Two operands with the same key are equal().
	leftKey, rightKey string
	// as is the type that values of both are compared in; own that of an
	// operand whose literals have no type.
	as, own string
}

func (c *comparison) commute() {
	c.op = flipRangeOp(c.op)
	c.left, c.right, c.leftKey, c.rightKey = c.right, c.left, c.rightKey, c.leftKey
}

// comparison takes e apart. ok is false if e is not a comparison by an immutable
// operator of a btree family that goopg evaluates.
func (p *prover) comparison(e Expr) (c comparison, ok bool) {
	b, isOp := e.(*BinaryOp)
	if !isOp || btreeStrategy[b.Op] == 0 {
		return c, false
	}
	l, r := operandType(b.Left), operandType(b.Right)
	switch {
	case l == "" || r == "" || l == UnknownTypeName && r == UnknownTypeName:
		return c, false
	case l == UnknownTypeName:
		l = r
	case r == UnknownTypeName:
		r = l
	}
	as, castL, castR := compareAs(l, r)
	if as == "" {
		return c, false
	}
	c = comparison{op: b.Op, left: b.Left, right: b.Right, as: as, own: l}
	if operandType(b.Left) == UnknownTypeName {
		c.own = r
	}
	if c.leftKey, ok = operandKey(b.Left, castL, as); !ok {
		return c, false
	}
	c.rightKey, ok = operandKey(b.Right, castR, as)
	return c, ok
}

func operandKey(e Expr, cast bool, as string) (string, bool) {
	k, ok := exprIdentityKey(withoutRelabel(e), scopeVeto)
	if cast {
		k += "::" + as
	}
	return k, ok
}

// operandType is the type of an operand, "" if it is not known or an array.
func operandType(e Expr) string {
	if s, ok := e.(*StringConst); ok && s.IsUntyped() && !s.BitString || isNullConstExpr(e) {
		return UnknownTypeName
	}
	t, ok := ExprResultType(e)
	if !ok || t.IsArray || strings.HasSuffix(t.Name, "[]") || strings.EqualFold(t.Name, "char") && len(t.Args) == 0 {
		return ""
	}
	return commonTypeCanonical(t.Name)
}

// compareAs returns the type in which goopg compares values of types l and r with
// the result of PostgreSQL's operator, and which of the operands PostgreSQL casts
// for want of an operator. as is "" if the operator is not known or not immutable.
func compareAs(l, r string) (as string, castL, castR bool) {
	kind := func(t string) (string, int) {
		switch t {
		case "int2", "int4", "int8":
			return "int8", 1
		case "numeric":
			return "numeric", 2
		case "float4", "float8":
			return "float8", 3
		case "text", "varchar":
			return "text", 5
		case "bpchar":
			return "bpchar", 4
		case "date", "timestamp":
			return "timestamp", 6
		case "bool", "timestamptz", "time", "timetz", "interval", "uuid", "bytea", "oid", "name":
			return t, 7
		}
		return "", 0
	}
	a, ra := kind(l)
	b, rb := kind(r)
	switch {
	case ra == 0 || rb == 0:
	case a == b:
		return a, false, false
	case ra <= 3 && rb <= 3 || min(ra, rb) == 4 && max(ra, rb) == 5:
		if ra < rb {
			return b, true, false
		}
		return a, false, true
	}
	return "", false, false
}

// constant returns e as a value of type as, own being the type of an untyped
// literal.
func (p *prover) constant(e Expr, own, as string) (Expr, bool) {
	if s, ok := e.(*StringConst); ok && s.IsUntyped() {
		if !immutableInput(own, s.Value) {
			return nil, false
		}
		e = &CastExpr{Operand: e, TargetType: own, SourceType: UnknownTypeName}
	} else if pruneArgClass(e, p.im) != argImmutable {
		return nil, false
	}
	if t := operandType(e); t != as {
		e = &CastExpr{Operand: e, TargetType: as, SourceType: t}
	}
	return e, true
}

// ordered reports whether the order of the constants tells that of c's values.
func (p *prover) ordered(c *comparison) bool {
	if c.as != "text" && c.as != "bpchar" {
		return true
	}
	plain := true
	for _, e := range []Expr{c.left, c.right} {
		walkExprTree(e, func(x Expr) {
			switch x := x.(type) {
			case *CollateExpr, *FuncCall:
				plain = false
			case *ColumnRef:
				plain = plain && p.collated != nil && !p.collated(x)
			}
		})
	}
	return plain
}

// compare is operator_predicate_proof: a proof from what is known of the
// operators of clause and predicate.
func (p *prover) compare(clause, predicate Expr, refute, weak bool) bool {
	c, ok := p.comparison(clause)
	if !ok {
		return !ok && sameOperands(clause, predicate, refute)
	}
	q, ok := p.comparison(predicate)
	if !ok || collationOfComparison(&c) != collationOfComparison(&q) {
		return false
	}
	sameLeft := q.leftKey == c.leftKey
	switch {
	case sameLeft || q.rightKey == c.rightKey:
		if !sameLeft {
			q.commute()
			c.commute()
		}
	case q.leftKey == c.rightKey:
		c.commute()
	case q.rightKey == c.leftKey:
		q.commute()
	default:
		return false
	}
	if q.as != c.as {
		return false
	}
	cs, qs := btreeStrategy[c.op]-1, btreeStrategy[q.op]-1
	if q.rightKey == c.rightKey {
		if refute {
			return rcRefutes[cs][qs]
		}
		return rcImplies[cs][qs]
	}
	clauseNull, clauseConst := constantNullness(c.right)
	predNull, predConst := constantNullness(q.right)
	if clauseConst && clauseNull {
		if weak && !refute {
			return predConst && predNull
		}
		return predConst || p.isConstant(&q)
	}
	if predConst && predNull {
		return weak && p.isConstant(&c)
	}
	cv, ok1 := p.constant(c.right, c.own, c.as)
	qv, ok2 := p.constant(q.right, q.own, q.as)
	if !ok1 || !ok2 {
		return false
	}
	test := rcImplic[cs][qs]
	if refute {
		test = rcRefute[cs][qs]
	}
	if test == none || test != rcEQ && test != rcNE && !(p.ordered(&c) && p.ordered(&q)) {
		return false
	}
	value, ok := p.evalConst(&BinaryOp{Op: test, Left: qv, Right: cv})
	return ok && value
}

func (p *prover) isConstant(c *comparison) bool {
	_, ok := p.constant(c.right, c.own, c.as)
	return ok
}

// collationOfComparison is the collation that the comparison names.
func collationOfComparison(c *comparison) string {
	for _, e := range []Expr{c.left, c.right} {
		if x, ok := e.(*CollateExpr); ok {
			return x.CollationName
		}
	}
	return ""
}

// sameOperands is operator_same_subexprs_proof for operators without a family:
// one refutes its negator.
func sameOperands(clause, predicate Expr, refute bool) bool {
	c, ok1 := clause.(*BinaryOp)
	q, ok2 := predicate.(*BinaryOp)
	if !ok1 || !ok2 || !refute {
		return false
	}
	op, ok := negatorOf(q.Op)
	return ok && op == c.Op && exprEqual(c.Left, q.Left) && exprEqual(c.Right, q.Right)
}
