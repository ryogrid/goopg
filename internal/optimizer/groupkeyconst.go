package optimizer

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// M0146-0005ak — GROUP BY keys made redundant by a WHERE constant.
//
// Since PostgreSQL 16, standard_qp_callback builds the group pathkeys with
// make_pathkeys_for_sortclauses_extended(..., remove_redundant = true) and
// keeps in root->processed_groupClause only the GROUP BY items whose pathkey
// survived: an item whose equivalence class contains a constant sorts and
// groups nothing, so it is dropped (planner.c standard_qp_callback,
// pathkeys.c pathkey_is_redundant). `GROUP BY d_year, i_category ...
// WHERE d_year = 1998` groups on i_category alone — TPC-DS Q42/Q52, whose
// `Group Key:` lines omit `dt.d_year`. The column stays in the output: every
// row of a group carries the same constant, which is exactly goopg's
// functionally-determined passthrough (remove_useless_groupby_columns uses
// the same mechanism).
//
// Scope, fail-closed:
//
//   - the equivalence is a top-level conjunct `col = const` (either
//     order) over a bare column, or the key is a constant itself;
//   - every key may go (M0146-0102). PG then runs a KEYLESS sorted
//     aggregate — `GroupAggregate` / `Group` with no Group Key and no Sort —
//     that still returns no row on empty input, because the query is
//     grouped (parse->groupClause is set) even though processed_groupClause
//     is empty. The caller marks such a node Aggregate.GroupedNoKeys, which
//     keeps the executor from emitting the ungrouped aggregate's empty-input
//     row;
//   - grouping sets and GROUPING() calls never prune (the caller's gate).

// columnClasses are the equivalence classes of the columns of a query's
// relations, as far as they decide which keys are redundant. A column is the
// index it has in the context that the classes were made with.
type columnClasses struct {
	parent   map[int]int
	constant map[int]bool // by class
	// exprs are the other expressions that a condition makes equal to a constant.
	exprs []Expr
}

func (c *columnClasses) find(x int) int {
	for {
		p, ok := c.parent[x]
		if !ok || p == x {
			return x
		}
		x = p
	}
}

// isConstant says that the class of column i has a constant.
func (c *columnClasses) isConstant(i int) bool { return c != nil && c.constant[c.find(i)] }

// newColumnClasses reads the top-level conjuncts `column = constant` and
// `column = column` of WHERE and of the conditions of inner joins.
//
// Two columns are only put together when no FROM item joins with LEFT, RIGHT or
// FULL (an outer join's ON clause merges no EC in PG 16+, and a WHERE equality
// over a nullable side would need outer-join reduction first), and when they
// have the same type or keyFamily. A constant with a subquery is not found.
func newColumnClasses(s *parser.SelectStmt, ctx *resolveContext) *columnClasses {
	if s == nil || ctx == nil {
		return nil
	}
	c := &columnClasses{parent: map[int]int{}, constant: map[int]bool{}}
	resolve := func(e parser.Expr) Expr {
		r, err := resolveExpr(e, ctx)
		if err != nil {
			return nil
		}
		return r
	}
	mergeCols := !fromHasOuterJoin(s)
	var constants []int
	pin := func(member, value parser.Expr) {
		if !parserPseudoConstant(value) || !parserPseudoConstant(member) {
			return
		}
		e := resolve(member)
		if e == nil || targetIsVolatile(e, ctx.cat) {
			return
		}
		v := resolve(value)
		if v == nil || !isConstantKey(v, ctx.cat) {
			return
		}
		switch value.(type) {
		case *parser.StringConst, *parser.ParamRef: // has the type of the column
		default:
			if castsColumn(exprType(e), exprType(v)) {
				return
			}
		}
		if col, ok := e.(*ColumnRef); ok {
			constants = append(constants, col.Index)
		} else if !isConstantKey(e, ctx.cat) {
			c.exprs = append(c.exprs, e)
		}
	}
	consider := func(conj []parser.Expr) {
		for _, e := range conj {
			b, ok := e.(*parser.BinaryOp)
			if !ok || b.Op != parser.OpEq {
				continue
			}
			var l, r *ColumnRef
			if pc, ok := b.Left.(*parser.ColumnRef); ok {
				l, _ = resolve(pc).(*ColumnRef)
			}
			if pc, ok := b.Right.(*parser.ColumnRef); ok {
				r, _ = resolve(pc).(*ColumnRef)
			}
			if l != nil && r != nil {
				if mergeCols && comparedAsIs(l.Type, r.Type) {
					if a, z := c.find(l.Index), c.find(r.Index); a != z {
						c.parent[a] = z
					}
				}
				continue
			}
			pin(b.Left, b.Right)
			pin(b.Right, b.Left)
		}
	}
	if s.Where != nil {
		consider(splitParserAnd(s.Where))
	}
	if mergeCols {
		for _, fe := range s.FromExprs {
			for _, j := range fe.Joins {
				if j.Type == parser.JoinInner && j.On != nil {
					consider(splitParserAnd(j.On))
				}
			}
		}
	}
	constants = append(constants, ctx.equal.constants...)
	for _, pair := range ctx.equal.pairs {
		if a, z := c.find(pair[0]), c.find(pair[1]); a != z {
			c.parent[a] = z
		}
	}
	for _, i := range constants {
		c.constant[c.find(i)] = true
	}
	return c
}

// writtenCollation reports a COLLATE in e: the equality can then have another
// collation than the sort order of the column.
func writtenCollation(e Expr) bool {
	found := false
	walkExprTree(e, func(x Expr) {
		if _, ok := x.(*CollateExpr); ok {
			found = true
		}
	})
	return found
}

// columnEqualities are columns that conditions of a tree of joins make equal to a
// constant or to each other on every row, by their places in its output.
type columnEqualities struct {
	constants []int
	pairs     [][2]int
}

// equalitiesOf reads them from the FROM clause n. As for newColumnClasses, an outer
// join leaves no pairs.
func equalitiesOf(n Node, cat catalog.Catalog) columnEqualities {
	var out columnEqualities
	outer := false
	consider := func(pred Expr, base int) {
		if pred == nil {
			return
		}
		for _, q := range splitAnd(pred) {
			b, ok := q.(*BinaryOp)
			if !ok || b.Op != parser.OpEq || castColumn(b.Left, b.Right) || writtenCollation(b) {
				continue
			}
			l, lok := b.Left.(*ColumnRef)
			r, rok := b.Right.(*ColumnRef)
			switch {
			case lok && rok:
				if comparedAsIs(l.Type, r.Type) {
					out.pairs = append(out.pairs, [2]int{base + l.Index, base + r.Index})
				}
			case lok && isConstantKey(b.Right, cat):
				out.constants = append(out.constants, base+l.Index)
			case rok && isConstantKey(b.Left, cat):
				out.constants = append(out.constants, base+r.Index)
			}
		}
	}
	var walk func(n Node, base int)
	walk = func(n Node, base int) {
		switch x := n.(type) {
		case *Filter:
			consider(x.Predicate, base)
			walk(x.Child, base)
		case *Join:
			switch x.Type {
			case JoinTypeInner, JoinTypeCross:
				consider(x.Predicate, base)
				walk(x.Left, base)
				walk(x.Right, base+len(x.Left.Output()))
			case JoinTypeSemi:
				walk(x.Left, base)
			case JoinTypeLeft, JoinTypeAnti:
				outer = true
				walk(x.Left, base)
			case JoinTypeRight:
				outer = true
				walk(x.Right, base+len(x.Left.Output()))
			default:
				outer = true
			}
		}
	}
	walk(n, 0)
	if outer {
		out.pairs = nil
	}
	return out
}

// comparedAsIs says that l and r are compared without a cast.
func comparedAsIs(l, r catalog.Type) bool {
	f := keyFamily(l)
	return l.Name == r.Name && l.IsArray == r.IsArray || f != "" && f == keyFamily(r)
}

// keyFamily is a btree operator family that compares t without a cast, or "".
func keyFamily(t catalog.Type) string {
	if t.IsArray {
		return ""
	}
	switch name := strings.ToLower(t.Name); name {
	case "int2", "int4", "int8", "smallint", "integer", "int", "bigint":
		return "integer"
	case "numeric", "decimal":
		return "numeric"
	case "float4", "float8", "real", "double precision":
		return "float"
	case "text", "varchar", "character varying":
		return "text"
	case "bpchar", "char", "character":
		return "bpchar"
	}
	return ""
}

// castsColumn reports whether `column = value` compares a cast of the column,
// so that the column itself is in no equivalence class.
func castsColumn(column, value catalog.Type) bool {
	v := keyFamily(value)
	switch keyFamily(column) {
	case "integer":
		return v == "numeric" || v == "float"
	case "numeric":
		return v == "float"
	case "bpchar":
		return v == "text"
	}
	return false
}

func isUncorrelatedIn(e Expr) bool {
	in, ok := e.(*InExpr)
	return ok && sublinkIsUncorrelated(in.Plan, in.Args, in.ParParam)
}

// constantKey reports whether e, over the relations that c is for, is a
// constant or equal to one.
func (c *columnClasses) constantKey(e Expr, cat catalog.Catalog) bool {
	if col, ok := e.(*ColumnRef); ok {
		return c.isConstant(col.Index)
	}
	if c != nil && slices.ContainsFunc(c.exprs, func(x Expr) bool { return exprEqual(x, e) }) {
		return true
	}
	return isConstantKey(e, cat)
}

// rowReaders are the expressions that read a row without an operand that does.
var rowReaders = map[reflect.Type]bool{
	reflect.TypeFor[*ColumnRef]():        true,
	reflect.TypeFor[*CTIDExpr]():         true,
	reflect.TypeFor[*TableOidExpr]():     true,
	reflect.TypeFor[*CaseTestExpr]():     true,
	reflect.TypeFor[*ReturningExpr]():    true,
	reflect.TypeFor[*MergeActionExpr]():  true,
	reflect.TypeFor[*MergeWholeRowRef](): true,
}

// isConstantKey reports whether e has one value for all rows of its query level:
// em_is_const (add_eq_member) of a member that is not volatile.
func isConstantKey(e Expr, cat catalog.Catalog) bool {
	ok := true
	walked := walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
		ok = ok && !rowReaders[reflect.TypeOf(x)] && (len(ExprSubplans(x)) == 0 || SublinkIsInitPlan(x) || isUncorrelatedIn(x))
		return ok
	}})
	return walked && ok && !targetIsVolatile(e, cat) && !holdsSet(e, cat)
}

// redundantConstGroupKeys returns keep[i] == false for each group expression
// whose pathkey is redundant, plus the input-schema indices of those that are
// columns; (nil, nil) when nothing can be dropped. pathkey_is_redundant
// (pathkeys.c) has two arms, both ported:
//
//   - the key's equivalence class holds a constant (M0146-0005ak) — the key is
//     one itself, or a column that a condition makes equal to one, also through
//     another column (`a = b AND b = 5` pins both). An expression over columns
//     that is pinned stays a key, since the groups do not carry it otherwise;
//   - the key's equivalence class is ALREADY in the pathkey list (M0148-0001d):
//     a later GROUP BY column equated to an earlier one by a top-level WHERE or
//     inner-join ON `col = col` conjunct groups nothing new. aggregates.sql's
//     `t1 join t2 on t1.a = t2.x and t1.b = t2.y group by t1.a, t1.b, …, t2.x,
//     t2.y` keeps `Group Key: t1.a, t1.b` (aggregates.out:1211-1236).
//
// shown[i] says that the select list has key i. A constant with a subquery is
// only dropped then, since the subquery must stay in the plan.
func redundantConstGroupKeys(groupExprs []Expr, classes *columnClasses, shown []bool, cat catalog.Catalog) ([]bool, map[int]bool) {
	// seen maps a class to the input column that represents it among
	// the kept keys. A repeat of that SAME column (`GROUP BY a, a`) is not
	// pruned: it is still a group key, so it must not turn into a
	// passthrough — the slot it shares stays as before.
	seen := map[int]int{}
	keep := make([]bool, len(groupExprs))
	pruned := map[int]bool{}
	for i, g := range groupExprs {
		keep[i] = true
		cr, ok := g.(*ColumnRef)
		if !ok {
			if isConstantKey(g, cat) {
				hasPlan := false
				walkExprTree(g, func(x Expr) { hasPlan = hasPlan || len(ExprSubplans(x)) > 0 })
				keep[i] = hasPlan && !shown[i]
			}
			continue
		}
		if classes == nil {
			continue
		}
		if classes.isConstant(cr.Index) {
			keep[i], pruned[cr.Index] = false, true
			continue
		}
		class := classes.find(cr.Index)
		if rep, again := seen[class]; again {
			if rep != cr.Index {
				keep[i], pruned[cr.Index] = false, true
			}
			continue
		}
		seen[class] = cr.Index
	}
	if !slices.Contains(keep, false) {
		return nil, nil
	}
	return keep, pruned
}

// fromHasOuterJoin reports whether any FROM item joins with LEFT, RIGHT or
// FULL — the case newColumnClasses puts no two columns together for.
func fromHasOuterJoin(s *parser.SelectStmt) bool {
	for _, fe := range s.FromExprs {
		for _, j := range fe.Joins {
			switch j.Type {
			case parser.JoinLeft, parser.JoinRight, parser.JoinFull:
				return true
			}
			if inner, ok := j.Right.GroupedJoin(); ok && fromHasOuterJoin(&parser.SelectStmt{FromExprs: []parser.FromExpr{inner}}) {
				return true
			}
		}
	}
	return false
}

// parserPseudoConstant is a cheap test of what isConstantKey can accept: no
// column of this level is found here only when e is resolved. A subquery is
// refused, since resolving it again would plan it again.
func parserPseudoConstant(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.IntegerConst, *parser.StringConst, *parser.NumericConst,
		*parser.TypedStringLit, *parser.BooleanConst, *parser.ParamRef, *parser.ColumnRef:
		return true
	case *parser.CastExpr:
		return parserPseudoConstant(x.Operand)
	case *parser.UnaryOp:
		return parserPseudoConstant(x.Operand)
	case *parser.BinaryOp:
		return parserPseudoConstant(x.Left) && parserPseudoConstant(x.Right)
	case *parser.FuncCall:
		if x.Star || x.Over != nil || x.Filter != nil || len(x.OrderBy)+len(x.WithinGroup) > 0 {
			return false
		}
		for _, a := range x.Args {
			if !parserPseudoConstant(a) {
				return false
			}
		}
		return true
	}
	return false
}

// castColumn is castsColumn for the sides of a comparison, in any order.
func castColumn(l, r Expr) bool {
	l, r = BelowComparedCast(l), BelowComparedCast(r)
	if _, ok := l.(*ColumnRef); !ok {
		l, r = r, l
	}
	_, ok := l.(*ColumnRef)
	return ok && castsColumn(exprType(l), exprType(r))
}

// isLevelConstant says that e is made of constants, parameters and columns of outer
// queries by operators and casts.
func isLevelConstant(e Expr) bool {
	ok := true
	walked := walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(x Expr) bool {
		_, binary := x.(*BinaryOp)
		_, unary := x.(*UnaryOp)
		_, cast := x.(*CastExpr)
		_, param := x.(*ParamRef)
		_, outer := x.(*OuterColumnRef)
		ok = ok && (binary || unary || cast || param || outer || isConstExpr(x))
		return ok
	}})
	return walked && ok
}

// itemPinned reports whether a condition pins an item of ORDER BY or PARTITION BY
// to a constant. PG drops such items from sort_pathkeys
// (pathkey_is_redundant: the equivalence class holds a constant), so a
// Sort orders only by the rest — TPC-DS Q42's `Sort Key:` omits
// `dt.d_year` — and none is needed when nothing remains. ctx is the context
// that classes was made with.
func itemPinned(item parser.Expr, s *parser.SelectStmt, classes *columnClasses, ctx *resolveContext) bool {
	// Grouping sets null out a set's non-member columns ABOVE the WHERE
	// (PG marks those Vars nullable, so the constant's equivalence class
	// does not reach the sort): `WHERE x = 1 GROUP BY GROUPING SETS (x, y)
	// ORDER BY x, y` still sorts the (NULL, y) rows by x. A set
	// operation's ORDER BY sorts the combined result, not this arm's rows.
	if classes == nil || len(classes.constant)+len(classes.exprs) == 0 || !parserPseudoConstant(item) || s.GroupingSets != nil || s.SetOp != nil || s.SetOpOperand != nil {
		return false
	}
	r, err := resolveExpr(item, ctx)
	return err == nil && classes.constantKey(r, ctx.cat)
}

// itemClass has the number of the columns that equal the column item of ORDER BY in
// every row of the relations of ctx.
func itemClass(item parser.Expr, s *parser.SelectStmt, classes *columnClasses, ctx *resolveContext) (int, bool) {
	if classes == nil || !parserPseudoConstant(item) || s.GroupingSets != nil || s.SetOp != nil || s.SetOpOperand != nil {
		return 0, false
	}
	r, err := resolveExpr(item, ctx)
	col, ok := r.(*ColumnRef)
	if err != nil || !ok {
		return 0, false
	}
	return classes.find(col.Index), true
}

// constantTargets says which entries of the select list of s are redundant as
// distinct keys: constants, and columns that a condition pins to one. If they all
// are, PG's distinct_pathkeys is empty and
// create_final_distinct_paths plans the DISTINCT as a LIMIT 1 over its input
// — every input row has the same distinct key, so the first one is the answer
// (`SELECT DISTINCT four, 1 FROM tenk1 WHERE four = 0` → `Limit -> Seq Scan`;
// M0146-0113). With above, targets are over the groups or window functions of s
// and not over its relations, which ctx is for.
func constantTargets(s *parser.SelectStmt, targets []Expr, classes *columnClasses, ctx *resolveContext, above bool) []bool {
	if s.SetOp != nil || s.SetOpOperand != nil {
		return nil
	}
	out := make([]bool, len(targets))
	for i, t := range targets {
		_, isCol := t.(*ColumnRef)
		switch {
		case !isCol || !above:
			out[i] = classes.constantKey(t, ctx.cat)
		case len(s.Targets) == len(targets): // no star
			out[i] = itemPinned(s.Targets[i].Expr, s, classes, ctx)
		}
	}
	return out
}

// deepenOuterRefs returns e with every outer reference one query level
// further out (M0146-0114): the min/max rewrite moves a WHERE into a new
// sublink nested inside this level, so a reference to the enclosing level
// must now skip this one. It declines (false) when e holds a sublink, whose
// inner plan the shift does not reach.
func deepenOuterRefs(e Expr) (Expr, bool) {
	hasSublink := false
	walkExprTree(e, func(x Expr) {
		if len(ExprSubplans(x)) > 0 {
			hasSublink = true
		}
	})
	if hasSublink {
		return nil, false
	}
	return raiseOuterRefs(e)
}
