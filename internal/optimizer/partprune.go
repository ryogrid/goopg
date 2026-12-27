package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// Partition pruning (partprune.c): clauses are matched to the partition key here
// and become steps, which package partition evaluates against the bounds.

// PruneEnv gives the environment in which the planner evaluates constants for
// pruning. The executor sets it, as the next two.
var PruneEnv func(im *catalog.InMemory, settings PlannerSettings) partition.Env

// EvalPruneArg evaluates an expression without columns, of type from ("unknown"
// for one that takes the type of the key), as what column i of a key is compared
// with after a cast to type to.
var EvalPruneArg func(env partition.Env, key *partition.Key, i int, e Expr, from, to string) (partition.Arg, error)

// PruneArrayElements takes a constant array of elements of type elem apart. The
// result is nil if the array is NULL; an element that is NULL is a NullConst.
var PruneArrayElements func(env partition.Env, e Expr, elem string) ([]Expr, error)

// pruneTarget is PartClauseTarget.
type pruneTarget int8

const (
	pruneInPlanner pruneTarget = iota // constants only
	pruneInitially                    // also parameters of the statement and stable functions
	pruneInExec                       // also values that change while the plan runs
)

// pruneGen is GeneratePruningStepsContext, for one partitioned table.
type pruneGen struct {
	im     *catalog.InMemory
	env    partition.Env
	tbl    *catalog.Table
	key    *partition.Key
	keys   []Expr // nil for a column
	target pruneTarget

	list                               partition.StepList
	contradictory                      bool
	mutableOp, mutableArg, hasExecArgs bool
}

func newPruneGen(im *catalog.InMemory, cat catalog.Catalog, env partition.Env, desc *partition.Desc, target pruneTarget) *pruneGen {
	g := &pruneGen{im: im, env: env, tbl: desc.Parent, key: desc.Key, target: target}
	g.list.Key = desc.Key
	g.keys = make([]Expr, len(desc.Key.Cols))
	for i, c := range desc.Key.Cols {
		if c.Expr != nil {
			if e, err := ResolveExprOver(c.Expr, im, "", []*catalog.Table{desc.Parent}, []string{""}); err == nil {
				g.keys[i] = FoldConstants(e)
				if e, err := foldValue(e, cat); err == nil { // as the clauses are
					g.keys[i] = e
				}
			}
		}
	}
	return g
}

// steps is gen_partprune_steps_internal: the steps for clauses that all hold.
// The last of them stands for all.
func (g *pruneGen) steps(clauses []Expr) []int {
	n := len(g.key.Cols)
	byKey := make([][]partition.Clause, n)
	var nullKeys, notNullKeys uint32
	var out []int
	for _, c := range clauses {
		if constantFalseConjunct(c) {
			g.contradictory = true
			return nil
		}
		if b, ok := c.(*BinaryOp); ok && b.Op == parser.OpOr {
			ids, all := []int(nil), true
			for _, arm := range splitDisjuncts(c, nil) {
				steps := g.steps([]Expr{arm})
				if g.contradictory {
					g.contradictory = false
					continue
				}
				all = false
				if len(steps) == 0 {
					// Nothing is known of this arm.
					ids = append(ids, g.list.AddCombine(partition.Union, nil))
				} else {
					ids = append(ids, steps[len(steps)-1])
				}
			}
			if all {
				g.contradictory = true
				return nil
			}
			out = append(out, g.list.AddCombine(partition.Union, ids))
			continue
		}
		if b, ok := c.(*BinaryOp); ok && b.Op == parser.OpAnd {
			steps := g.steps(splitAnd(c))
			if g.contradictory {
				return nil
			}
			if len(steps) > 0 {
				out = append(out, steps[len(steps)-1])
			}
			continue
		}
		if u, ok := c.(*UnaryOp); ok && u.Op == parser.OpNot {
			// PostgreSQL's planner has moved NOT inwards before.
			if neg := negatedClause(u.Operand); neg != nil {
				steps := g.steps([]Expr{neg})
				if g.contradictory {
					return nil
				}
				if len(steps) > 0 {
					out = append(out, steps[len(steps)-1])
				}
				continue
			}
		}
	keys:
		for i := range n {
			m := g.matchClause(c, i)
			bit := uint32(1) << i
			switch m.kind {
			case pruneNoMatch:
				continue
			case pruneMatch:
				if nullKeys&bit != 0 {
					g.contradictory = true
					return nil
				}
				byKey[i] = append(byKey[i], m.clause)
			case pruneNull:
				if notNullKeys&bit != 0 || len(byKey[i]) > 0 {
					g.contradictory = true
					return nil
				}
				nullKeys |= bit
			case pruneNotNull:
				if nullKeys&bit != 0 {
					g.contradictory = true
					return nil
				}
				notNullKeys |= bit
			case pruneSteps:
				out = append(out, m.steps...)
			case pruneContradiction:
				g.contradictory = true
				return nil
			}
			break keys
		}
	}
	out = append(out, g.list.AddClauses(byKey, nullKeys, notNullKeys)...)
	if len(out) > 1 {
		out = append(out, g.list.AddCombine(partition.Intersect, slices.Clone(out)))
	}
	return out
}

// negatedClause is negate_clause for the clauses that pruning can use, nil for
// another.
func negatedClause(e Expr) Expr {
	switch x := e.(type) {
	case *UnaryOp:
		if x.Op == parser.OpNot {
			return x.Operand
		}
	case *BooleanConst:
		return &BooleanConst{pos: x.pos, Value: !x.Value}
	case *IsNullExpr:
		if plainNullTest(x) {
			return &IsNullExpr{pos: x.pos, Operand: x.Operand, Negated: !x.Negated}
		}
	case *IsBoolExpr:
		c := *x
		c.Negated = !x.Negated
		return &c
	case *InExpr:
		c := *x
		switch {
		case x.Plan != nil:
			return nil
		case x.AnyOp != 0:
			if c.AnyOp = negatedComparison(x.AnyOp); c.AnyOp == 0 {
				return nil
			}
			c.AllOp = !x.AllOp
		case x.NotEqualAny:
			c.NotEqualAny, c.AnyOp, c.AllOp = false, parser.OpEq, true
		default:
			c.Negated = !x.Negated
		}
		return &c
	case *BinaryOp:
		switch x.Op {
		case parser.OpAnd, parser.OpOr:
			op := parser.OpAnd
			if x.Op == op {
				op = parser.OpOr
			}
			not := func(e Expr) Expr { return &UnaryOp{pos: x.pos, Op: parser.OpNot, Operand: e} }
			return &BinaryOp{pos: x.pos, Op: op, Left: not(x.Left), Right: not(x.Right)}
		}
		if op := negatedComparison(x.Op); op != 0 {
			return &BinaryOp{pos: x.pos, Op: op, Left: x.Left, Right: x.Right}
		}
	}
	return nil
}

func negatedComparison(op parser.OpCode) parser.OpCode {
	switch op {
	case parser.OpEq:
		return parser.OpNe
	case parser.OpNe:
		return parser.OpEq
	case parser.OpLt:
		return parser.OpGe
	case parser.OpLe:
		return parser.OpGt
	case parser.OpGt:
		return parser.OpLe
	case parser.OpGe:
		return parser.OpLt
	}
	return 0
}

// pruneMatchKind is PartClauseMatchStatus.
type pruneMatchKind int8

const (
	pruneNoMatch       pruneMatchKind = iota // not this column of the key
	pruneMatch                               // a comparison
	pruneNull                                // IS NULL
	pruneNotNull                             // IS NOT NULL
	pruneSteps                               // steps of its own
	pruneContradiction                       // never true
	pruneUnsupported                         // of no use for any column
)

type pruneMatchResult struct {
	kind   pruneMatchKind
	clause partition.Clause
	steps  []int
}

// nested is the result for a clause that clauses stand for.
func (g *pruneGen) nested(clauses ...Expr) pruneMatchResult {
	steps := g.steps(clauses)
	switch {
	case g.contradictory:
		return pruneMatchResult{kind: pruneContradiction}
	case len(steps) == 0:
		return pruneMatchResult{kind: pruneUnsupported}
	}
	return pruneMatchResult{kind: pruneSteps, steps: steps[len(steps)-1:]}
}

// matchClause is match_clause_to_partition_key.
func (g *pruneGen) matchClause(c Expr, i int) pruneMatchResult {
	no := pruneMatchResult{kind: pruneNoMatch}
	unsupported := pruneMatchResult{kind: pruneUnsupported}
	switch x := c.(type) {
	case *BinaryOp:
		op, ok := pruneComparison[x.Op]
		if !ok {
			break
		}
		return g.matchComparison(x.Left, x.Right, op, x.Op == parser.OpNe, 0, i)
	case *FuncCall:
		// An operator of the user's own, if it is one of the operator class.
		if x.Op == nil || x.Op.Quantifier != "" || len(x.Args) != 2 {
			break
		}
		return g.matchComparison(x.Args[0], x.Args[1], partition.NoCmp, false, x.Op.OID, i)
	case *IsNullExpr:
		arg, _ := g.stripRelabel(x.Operand)
		switch {
		case !g.isKey(arg, i):
			return no
		case x.Negated:
			return pruneMatchResult{kind: pruneNotNull}
		}
		return pruneMatchResult{kind: pruneNull}
	case *InExpr:
		return g.matchArray(x, i)
	}

	// match_boolean_partition_clause.
	if t := g.key.Cols[i].Type; t.IsArray || commonTypeCanonical(t.Name) != "bool" || g.userOpclass(i) != nil {
		return unsupported
	}
	value := func(v bool) pruneMatchResult {
		return pruneMatchResult{kind: pruneMatch, clause: partition.Clause{Key: i, Op: partition.CmpEq, Arg: g.boolArg(i, v)}}
	}
	if x, ok := c.(*IsBoolExpr); ok {
		if !g.isKey(x.Operand, i) {
			return no
		}
		switch {
		case !x.TestTrue && !x.TestFalse && x.Negated:
			return pruneMatchResult{kind: pruneNotNull}
		case !x.TestTrue && !x.TestFalse:
			return pruneMatchResult{kind: pruneNull}
		case x.Negated:
			is := *x
			is.Negated, is.TestTrue, is.TestFalse = false, !x.TestTrue, !x.TestFalse
			return g.nested(&BinaryOp{pos: x.pos, Op: parser.OpOr, Left: &is, Right: &IsNullExpr{pos: x.pos, Operand: x.Operand}})
		}
		return value(x.TestTrue)
	}
	not := false
	if u, ok := c.(*UnaryOp); ok && u.Op == parser.OpNot {
		c, not = u.Operand, true
	}
	if g.isKey(c, i) {
		return value(!not)
	}
	if k, ok := g.keys[i].(*UnaryOp); ok && k.Op == parser.OpNot && exprEqual(c, k.Operand) {
		return value(not)
	}
	return no
}

var pruneComparison = map[parser.OpCode]partition.Cmp{
	parser.OpLt: partition.CmpLT, parser.OpLe: partition.CmpLE, parser.OpEq: partition.CmpEq,
	parser.OpGe: partition.CmpGE, parser.OpGt: partition.CmpGT, parser.OpNe: partition.CmpEq,
}

func commuted(op partition.Cmp) partition.Cmp {
	if op == partition.NoCmp {
		return op
	}
	return partition.CmpLT + partition.CmpGT - op
}

func (g *pruneGen) boolArg(i int, v bool) partition.Arg {
	a, _ := EvalPruneArg(g.env, g.key, i, &BooleanConst{Value: v}, "bool", "bool")
	return a
}

// isKey reports whether e is column i of the key.
func (g *pruneGen) isKey(e Expr, i int) bool {
	e = BelowComparedCast(e)
	if at := g.key.Cols[i].AttNum; at >= 0 {
		c, ok := e.(*ColumnRef)
		return ok && c.Index == at
	}
	return g.keys[i] != nil && exprEqual(e, g.keys[i])
}

// stripRelabel removes a RelabelType, which COLLATE is too, and returns the
// collation if one was named.
func (g *pruneGen) stripRelabel(e Expr) (Expr, string) {
	collation := ""
	for {
		switch x := e.(type) {
		case *CollateExpr:
			if collation == "" {
				collation = x.CollationName
			}
			e = x.Operand
			continue
		case *CastExpr:
			if x.Compared { // the operator takes both types
				e = x.Operand
				continue
			}
			if t, ok := ExprResultType(x.Operand); ok && !t.IsArray && x.Typmod == 0 &&
				isTextOrVarchar(t.Name) && isTextOrVarchar(x.TargetType) {
				e = x.Operand
				continue
			}
		}
		return e, collation
	}
}

func isTextOrVarchar(name string) bool {
	n := commonTypeCanonical(name)
	return n == "text" || n == "varchar"
}

// collationFits is PartCollMatchesExprColl for a clause on column i of the key
// that names a collation, or none.
func (g *pruneGen) collationFits(i int, named string) bool {
	c := g.key.Cols[i]
	if c.Type.IsArray || !isTextLikeType(c.Type.Name) {
		return true
	}
	if named == "" && c.AttNum >= 0 {
		named = g.tbl.Columns[c.AttNum].Collation
	}
	return sameCollation(c.Collation, named)
}

func isTextLikeType(name string) bool {
	switch commonTypeCanonical(name) {
	case "text", "varchar", "bpchar":
		return true
	}
	return false
}

func sameCollation(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimPrefix(strings.ReplaceAll(s, `"`, ""), "pg_catalog.")
		if s == "default" {
			return ""
		}
		return s
	}
	return norm(a) == norm(b)
}

// userOpclass is the user's operator class of column i of the key, if any.
func (g *pruneGen) userOpclass(i int) *catalog.UserOperatorClass {
	name := sliceAt(g.tbl.PartitionKeyOpClasses, i)
	if name == "" {
		return nil
	}
	name = name[strings.LastIndexByte(name, '.')+1:]
	method := uint32(403)
	if g.key.Strategy == partition.Hash {
		method = 405
	}
	for _, c := range g.im.ListUserOperatorClasses() {
		if c.Method == method && c.Name == name {
			return c
		}
	}
	return nil
}

// strategyOf is get_op_opfamily_properties: what the operator is in the family of
// column i, and false if it is not in it. op is a built-in operator for operands
// of the types of the column and right, or oid one of the user's.
func (g *pruneGen) strategyOf(i int, op partition.Cmp, oid uint32, right string) (partition.Cmp, bool) {
	class := g.userOpclass(i)
	if class == nil {
		if oid != 0 {
			return 0, false
		}
		pattern := strings.HasSuffix(sliceAt(g.tbl.PartitionKeyOpClasses, i), "_pattern_ops")
		return op, op == partition.CmpEq || g.key.Strategy != partition.Hash && !pattern
	}
	if oid == 0 {
		symbol := map[partition.Cmp]string{partition.CmpLT: "<", partition.CmpLE: "<=", partition.CmpEq: "=", partition.CmpGE: ">=", partition.CmpGT: ">"}[op]
		l, known := catalog.BuiltinTypeOID(g.key.Cols[i].Type.Name)
		r, same := catalog.BuiltinTypeOID(right)
		if !known || !same {
			return 0, false
		}
		for _, o := range catalog.BuiltinOperatorsByName(symbol) {
			if o.LeftType == l && o.RightType == r {
				oid = o.OID
			}
		}
		if oid == 0 {
			return 0, false
		}
	}
	for _, m := range g.im.ListAmOpMembers() {
		if m.OperOID == oid && m.FamilyOID == class.FamilyOID && m.SortFamilyOID == 0 && m.LeftType == m.RightType {
			if g.key.Strategy == partition.Hash {
				return partition.CmpEq, true
			}
			return partition.Cmp(m.Strategy), m.Strategy <= uint32(partition.CmpGT)
		}
	}
	return 0, false
}

// matchComparison is match_clause_to_partition_key for `left op right`. ne says
// that the operator is <>, of which op is the negator.
func (g *pruneGen) matchComparison(left, right Expr, op partition.Cmp, ne bool, oid uint32, i int) pruneMatchResult {
	no, unsupported := pruneMatchResult{kind: pruneNoMatch}, pruneMatchResult{kind: pruneUnsupported}
	l, lcoll := g.stripRelabel(left)
	r, rcoll := g.stripRelabel(right)
	arg := right
	if !g.isKey(l, i) {
		if !g.isKey(r, i) {
			return no
		}
		if oid != 0 {
			return unsupported
		}
		arg, op = left, commuted(op)
	}
	arg = BelowComparedCast(arg)
	if lcoll == "" {
		lcoll = rcoll
	}
	if !g.collationFits(i, lcoll) {
		return no
	}
	from, to, mutable, ok := pruneArgType(g.key, i, arg)
	if !ok {
		return no
	}
	op, ok = g.strategyOf(i, op, oid, to)
	switch {
	case !ok || ne:
		if g.key.Strategy != partition.List {
			return unsupported
		}
		if !ok || op != partition.CmpEq {
			return no
		}
	}
	class := pruneArgClass(arg, g.im)
	if s, ok := arg.(*StringConst); ok && immutableInput(to, s.Value) {
		class = argImmutable
	}
	switch {
	case class == argUnusable || class != argImmutable && g.target == pruneInPlanner:
		return unsupported
	case class == argExec:
		g.hasExecArgs = true
		if g.target != pruneInExec {
			return unsupported
		}
	case class == argStable:
		g.mutableArg = true
	}
	if mutable {
		g.mutableOp = true
		if g.target == pruneInPlanner {
			return unsupported
		}
	}
	m := pruneMatchResult{kind: pruneMatch, clause: partition.Clause{Key: i, Op: op, Ne: ne}}
	if class != argImmutable || mutable {
		m.clause.Arg.Expr = &PruneArg{Expr: arg, From: from, To: to}
		return m
	}
	a, err := EvalPruneArg(g.env, g.key, i, arg, from, to)
	switch {
	case err != nil:
		// The error is raised where the clause is evaluated.
		return unsupported
	case a.Value.Kind == partition.Null:
		return pruneMatchResult{kind: pruneContradiction}
	}
	m.clause.Arg = a
	return m
}

// PruneArg is a value for pruning that is known when the plan runs.
type PruneArg struct {
	Expr     Expr
	From, To string
}

// matchArray is match_clause_to_partition_key for a ScalarArrayOpExpr: the
// comparisons with the elements, joined by OR or AND.
func (g *pruneGen) matchArray(x *InExpr, i int) pruneMatchResult {
	unsupported := pruneMatchResult{kind: pruneUnsupported}
	if x.Plan != nil {
		return unsupported
	}
	if l, _ := g.stripRelabel(x.Operand); !g.isKey(l, i) {
		return pruneMatchResult{kind: pruneNoMatch}
	}
	op, any := parser.OpEq, true
	switch {
	case x.AnyOp != 0:
		op, any = x.AnyOp, !x.AllOp
	case x.NotEqualAny:
		op = parser.OpNe
	case x.Negated:
		op, any = parser.OpNe, false
	}
	if op == parser.OpNe && g.key.Strategy != partition.List {
		return unsupported
	}
	elems := x.List
	if x.Quantified && !x.SplicedArray {
		if len(elems) != 1 {
			return unsupported
		}
		if null, _ := constantNullness(elems[0]); null {
			return pruneMatchResult{kind: pruneContradiction}
		}
		if class := pruneArgClass(elems[0], g.im); class != argImmutable {
			return unsupported
		}
		elem, ok := arrayElementType(elems[0], g.key.Cols[i].Type)
		if !ok {
			return unsupported
		}
		var err error
		if elems, err = PruneArrayElements(g.env, elems[0], elem); err != nil {
			return unsupported
		}
		if elems == nil {
			return pruneMatchResult{kind: pruneContradiction}
		}
	}
	var clause Expr
	for _, e := range elems {
		if isNull, isConst := constantNullness(e); isConst && isNull {
			if any {
				continue
			}
			return pruneMatchResult{kind: pruneContradiction}
		}
		if _, _, _, ok := pruneArgType(g.key, i, e); !ok {
			// The list has another type than the key.
			return pruneMatchResult{kind: pruneNoMatch}
		}
		if t := commonTypeCanonical(g.key.Cols[i].Type.Name); t == "float4" && BelowComparedCast(x.Operand) == x.Operand {
			// The numbers of the list have been converted to float4.
			if from := scalarTypeName(e); from != "" && from != t {
				e = &CastExpr{pos: e.Pos(), Operand: e, TargetType: t, SourceType: from}
			}
		}
		var c Expr = &BinaryOp{pos: x.pos, Op: op, Left: x.Operand, Right: e}
		switch {
		case clause == nil:
			clause = c
		case any:
			clause = &BinaryOp{pos: x.pos, Op: parser.OpOr, Left: clause, Right: c}
		default:
			clause = &BinaryOp{pos: x.pos, Op: parser.OpAnd, Left: clause, Right: c}
		}
	}
	if clause == nil {
		return unsupported
	}
	return g.nested(splitAnd(clause)...)
}

// arrayElementType is the element type of a constant array compared with key.
func arrayElementType(e Expr, key catalog.Type) (string, bool) {
	if s, ok := e.(*StringConst); ok && s.IsUntyped() {
		return key.Name, !key.IsArray
	}
	t, ok := ExprResultType(e)
	if !ok {
		return "", false
	}
	if t.IsArray {
		return t.Name, true
	}
	return strings.CutSuffix(t.Name, "[]")
}

// pruneArgType says for which types of e a comparison with column i of the key is
// an operator of its operator family: from is the type of e and to the one it is
// compared as. PostgreSQL casts the key instead if there is no such operator, and
// the clause then does not match. mutable: the operator depends on the time zone.
func pruneArgType(k *partition.Key, i int, e Expr) (from, to string, mutable, ok bool) {
	key := k.Cols[i].Type
	name := key.Name
	if !(strings.EqualFold(name, "char") && len(key.Args) == 0) {
		name = commonTypeCanonical(name)
	}
	switch x := e.(type) {
	case *StringConst:
		if x.IsUntyped() && !x.BitString {
			return UnknownTypeName, name, false, true
		}
	case *ParamRef:
		if x.Type.Name == "" || x.Type.Name == UnknownTypeName {
			return UnknownTypeName, name, false, true
		}
	case *NullConst:
		return UnknownTypeName, name, false, true
	}
	t, known := ExprResultType(e)
	if !known {
		switch x := e.(type) {
		case *ParamRef:
			t = x.Type
		case *ExecParamRef:
			t = x.Type
		}
		if t.Name == "" {
			return "", "", false, false
		}
	}
	if key.IsArray || t.IsArray || strings.HasSuffix(t.Name, "[]") {
		elem, isArray := t.Name, t.IsArray
		if !isArray {
			elem, isArray = strings.CutSuffix(t.Name, "[]")
		}
		return name, name, false, key.IsArray && isArray && commonTypeCanonical(elem) == name
	}
	from = commonTypeCanonical(t.Name)
	if from == name || t.Name == name {
		return name, name, false, true
	}
	hash := k.Strategy == partition.Hash
	switch name {
	case "int2", "int4", "int8":
		return from, from, false, from == "int2" || from == "int4" || from == "int8"
	case "oid", "numeric":
		return from, name, false, from == "int2" || from == "int4" || from == "int8"
	case "float4", "float8":
		return from, "float8", false, isPlainNumber(from)
	case "text", "varchar":
		return from, "text", false, from == "text" || from == "varchar" || from == "bpchar"
	case "date":
		return from, from, from == "timestamptz", !hash && (from == "timestamp" || from == "timestamptz")
	case "timestamp":
		return from, from, from == "timestamptz", !hash && (from == "date" || from == "timestamptz")
	case "timestamptz":
		return from, from, true, !hash && (from == "date" || from == "timestamp")
	}
	return "", "", false, false
}

func isPlainNumber(name string) bool {
	switch name {
	case "int2", "int4", "int8", "numeric", "float4", "float8":
		return true
	}
	return false
}

// pruneArgKind says when the value of an expression is known.
type pruneArgKind int8

const (
	argImmutable pruneArgKind = iota // when the statement is planned
	argStable                        // when its execution starts
	argExec                          // while the plan runs
	argUnusable                      // it has columns of the row, or changes from row to row
)

// pruneArgClass classifies an expression. When in doubt it says argStable: the
// value is then computed like any other.
func pruneArgClass(e Expr, cat catalog.Catalog) pruneArgKind {
	return exprClass(e, cat, false)
}

// exprClass is pruneArgClass, for a condition on a row with columns: these then
// count as constants.
func exprClass(e Expr, cat catalog.Catalog, columns bool) pruneArgKind {
	class := argImmutable
	atLeast := func(k pruneArgKind) { class = max(class, k) }
	done := walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		switch x := n.(type) {
		case *IntegerConst, *NumericConst, *BooleanConst, *NullConst, *IntervalLit, *CollateExpr, *UnaryOp, *RowExpr:
		case *StringConst:
			if namesCurrentTime(x.Value) {
				atLeast(argStable)
			}
		case *TypedStringLit:
			if !immutableInput(x.Type, x.Value) {
				atLeast(argStable)
			}
		case *BinaryOp:
			l, ok1 := ExprResultType(x.Left)
			r, ok2 := ExprResultType(x.Right)
			if columns && (x.Op == parser.OpAnd || x.Op == parser.OpOr || ok1 && ok2 && immutableComparison(x, l, r)) {
				break
			}
			if !ok1 || !ok2 || !(isPureTypeName(l.Name) && isPureTypeName(r.Name)) || l.IsArray || r.IsArray {
				atLeast(argStable)
			}
		case *CastExpr:
			if s, ok := x.Operand.(*StringConst); ok && s.IsUntyped() && immutableInput(x.TargetType, s.Value) {
				return false
			}
			if t, ok := ExprResultType(x.Operand); !ok || t.IsArray || !isPureTypeName(t.Name) || !isPureTypeName(x.TargetType) ||
				(commonTypeCategoryIs(t.Name, 'D') != commonTypeCategoryIs(x.TargetType, 'D')) {
				atLeast(argStable)
			}
		case *FuncCall:
			switch {
			case strings.Contains(x.Name, ".") || exprListHasVolatileBuiltin([]Expr{x}, cat) || x.Op != nil && x.Op.Volatile == 'v':
				atLeast(argUnusable)
			case !immutableBuiltin(x):
				atLeast(argStable)
			}
		case *ExecParamRef, *OuterColumnRef:
			atLeast(argExec)
		case *SubqueryExpr:
			if !x.IsNonCorrelated && len(x.ParParam) == 0 {
				atLeast(argUnusable)
			}
			atLeast(argExec)
		case *ParamRef:
			atLeast(argStable)
		case *ColumnRef:
			if !columns {
				atLeast(argUnusable)
			}
		case *IsNullExpr, *IsBoolExpr, *CaseExpr, *IsDistinctFromExpr:
			if !columns {
				atLeast(argStable)
			}
		case *CTIDExpr, *TableOidExpr, *MergeActionExpr, *MergeWholeRowRef, *ExistsExpr, *ArraySubqueryExpr, *MultiAssignSubqElem:
			atLeast(argUnusable)
		case *InExpr:
			if !columns || x.Plan != nil {
				atLeast(argUnusable)
				break
			}
			t, ok := ExprResultType(x.Operand)
			for _, item := range x.List {
				i, known := ExprResultType(item)
				if !ok || !(known || operandType(item) == UnknownTypeName) || known && (!isPureTypeName(i.Name) || !isPureTypeName(t.Name)) && commonTypeCanonical(i.Name) != commonTypeCanonical(t.Name) {
					atLeast(argStable)
				}
			}
		default:
			atLeast(argStable)
		}
		return class != argUnusable
	}})
	if !done {
		return argUnusable
	}
	return class
}

// immutableComparison: a comparison of one type depends on nothing else.
func immutableComparison(x *BinaryOp, l, r catalog.Type) bool {
	return btreeStrategy[x.Op] != 0 && !l.IsArray && !r.IsArray && commonTypeCanonical(l.Name) == commonTypeCanonical(r.Name)
}

// immutableInput reports whether the literal of a type is a constant. Names of
// objects can get another meaning, and 'today' does.
func immutableInput(typ, value string) bool {
	switch t := commonTypeCanonical(typ); t {
	case "date", "timestamp", "timestamptz", "time", "timetz":
		return !namesCurrentTime(value)
	default:
		return !strings.HasPrefix(t, "reg")
	}
}

// isPureTypeName: operators and casts among these types depend on no setting,
// except between strings and dates.
func isPureTypeName(name string) bool {
	switch commonTypeCanonical(name) {
	case "int2", "int4", "int8", "numeric", "float4", "float8", "bool", "text", "varchar", "bpchar", "name", "oid", "uuid", "date", "timestamp", "interval":
		return true
	}
	return false
}

func commonTypeCategoryIs(name string, category byte) bool {
	switch commonTypeCanonical(name) {
	case "date", "timestamp", "interval":
		return category == 'D'
	}
	return false
}

func immutableBuiltin(x *FuncCall) bool {
	if x.Op != nil || x.Star || x.Variadic || x.ReturnType != "" || strings.Contains(x.Name, ".") {
		return false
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
	return ok && catalog.ProcIsFoldable(id)
}
