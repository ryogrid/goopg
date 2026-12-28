package optimizer

import (
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The rest of what set_subquery_pathlist does with baserestrictinfo. After
// pushWhereQualsIntoUnionAllItems this pass takes the conditions on columns of
// subqueries that have GROUP BY, DISTINCT, window functions or set operations, on
// views, and constants that come from an equality with a column of a table:
// `x.k = t.k AND t.k = 1` restricts x too. It also takes those on a simple subquery
// that PostgreSQL pulls up and goopg does not, such as one of JOIN USING or of an
// outer join.
//
// A condition on one subquery moves into it. A constant is copied, as other
// relations and the grouping of this query need it as well: the condition stays,
// and subqueryChecks tells the join search that the subquery has checked it.
//
// A condition on an aggregate goes into HAVING.

// qualItem is one relation of the FROM clause.
type qualItem struct {
	rv         parser.RangeVar
	alias      string
	chain, pos int      // FromExprs[chain], 0 is Base
	names      []string // of its columns; nil if they are not known
	hidden     []string // columns that USING has merged with those of an earlier item
	nullable   bool
	table      *catalog.Table
	body       *parser.SelectStmt
	arms       []*qualArm
	view       *catalog.Table
	cte        *plannedCTE
	pushed     []pushedQual
}

// qualArm is one SELECT of a subquery's body.
type qualArm struct {
	stmt    *parser.SelectStmt
	targets []parser.ResTarget
	cat     catalog.Catalog
	windows []*parser.WindowDef
	oneRow  bool // aggregates without GROUP BY: a row that WHERE removes still counts
}

type pushedQual struct {
	cond   parser.Expr // over the columns of the item
	column int
	value  parser.Expr // of a copied `column = value`
	pos    int
}

// itemColumn is a column of a FROM item.
type itemColumn struct{ item, column int }

// subqueryCheck says that a column of a subquery is always equal to value.
type subqueryCheck struct {
	column int
	value  Expr
}

func pushWhereQualsIntoSubqueries(s *parser.SelectStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) *parser.SelectStmt {
	if s == nil || s.Where == nil && !hasJoinQuals(s) || !slices.ContainsFunc(s.From, func(rv parser.RangeVar) bool { return mayHaveBody(rv, cat) }) {
		return s
	}
	from := make([]parser.FromExpr, len(s.FromExprs))
	for i, f := range s.FromExprs {
		from[i], _ = reduceOuterJoins(f, s.Where, cat)
	}
	items, ok := qualItemsOf(s, from, cat)
	if !ok || !slices.ContainsFunc(items, func(x *qualItem) bool { return x.body != nil }) {
		return s
	}
	type equality struct {
		a, b     itemColumn
		nullable int // the item whose rows the outer join of the equality makes NULL, or -1
	}
	var eqs []equality
	equate := func(l, r itemColumn, t parser.JoinType, right int) {
		if right >= 0 && t != parser.JoinInner && t != parser.JoinCross && (l.item == right) == (r.item == right) {
			return // not an outer join clause: it says nothing about rows without a match
		}
		e := equality{l, r, -1}
		switch t {
		case parser.JoinInner, parser.JoinCross:
		case parser.JoinLeft, parser.JoinAnti:
			e.nullable = right
		case parser.JoinRight:
			if e.nullable = l.item; l.item == right {
				e.nullable = r.item
			}
		default:
			return
		}
		eqs = append(eqs, e)
	}
	note := func(c parser.Expr, t parser.JoinType, right int) {
		if a, b, ok := columnEquality(c); ok {
			l, okL := resolveQualColumn(a, items)
			r, okR := resolveQualColumn(b, items)
			if okL && okR && !ownEquality(cat, items[l.item].typeOf(l.column, cat), items[r.item].typeOf(r.column, cat)) {
				equate(l, r, t, right)
			}
		}
	}
	where := splitParserConjuncts(s.Where, nil)
	for _, c := range where {
		note(c, parser.JoinInner, -1)
	}
	// The conditions of inner joins restrict like those of WHERE, and those of a
	// left join its right side.
	type condition struct {
		expr  parser.Expr
		right int // of the left join, or -1
	}
	var conds []condition
	for _, c := range where {
		conds = append(conds, condition{c, -1})
	}
	at := 0
	for _, f := range from {
		first := at
		at++
		for _, j := range f.Joins {
			for _, c := range splitParserConjuncts(j.On, nil) {
				note(c, j.Type, at)
				if j.Type == parser.JoinInner && !items[at].nullable {
					conds = append(conds, condition{c, -1})
				} else if j.Type == parser.JoinLeft || j.Type == parser.JoinAnti {
					conds = append(conds, condition{c, at})
				}
			}
			for _, name := range j.Using {
				right := slices.Index(items[at].names, name)
				left, ok := resolveQualColumn(parser.NewColumnRef(0, []string{name}), items[first:at])
				if ok && right >= 0 && !ownEquality(cat, items[first+left.item].typeOf(left.column, cat), items[at].typeOf(right, cat)) {
					left.item += first
					equate(left, itemColumn{at, right}, j.Type, at)
				}
			}
			at++
		}
	}

	st := planStateOf(cat)
	moved := map[parser.Expr]bool{}
	withValues := map[parser.Expr]parser.Expr{} // what stays has the same parameters
	for _, c := range conds {
		cond, values := withoutValueSublinks(c.expr, st)
		col, value, isValue := columnIsValue(cond)
		var start itemColumn
		if isValue && c.right < 0 {
			var ok bool
			if start, ok = resolveQualColumn(col, items); !ok || items[start.item].nullable {
				continue
			}
			isValue = !ownEqualityTo(cat, items[start.item].typeOf(start.column, cat), value)
		}
		if isValue && c.right < 0 {
			members := []itemColumn{start}
			for i := 0; i < len(members); i++ {
				for _, e := range eqs {
					other := e.b
					if e.b == members[i] {
						other = e.a
					} else if e.a != members[i] {
						continue
					}
					// reconsider_outer_join_clauses: the constant goes from the
					// preserved side to the other one, and no further.
					if items[members[i].item].nullable || items[other.item].nullable && e.nullable != other.item ||
						e.nullable >= 0 && e.nullable != other.item || slices.Contains(members, other) {
						continue
					}
					members = append(members, other)
				}
			}
			sig := items[start.item].typeOf(start.column, cat)
			for _, m := range members {
				if _, whole := value.(*parser.IntegerConst); m != start && !whole && (sig == "" || items[m.item].typeOf(m.column, cat) != sig) {
					continue
				}
				x := items[m.item]
				if x.body == nil || slices.ContainsFunc(x.pushed, func(q pushedQual) bool { return q.value != nil && q.column == m.column }) {
					continue
				}
				if len(values) > 0 {
					if !x.accepts([]int{m.column}) {
						continue
					}
					if !st.planValues(values, cat, ps, scope) {
						break
					}
					withValues[c.expr], values = cond, nil
				}
				eq := parser.NewBinaryOp(c.expr.Pos(), parser.OpEq, parser.NewColumnRef(col.Pos(), []string{x.names[m.column]}), value)
				if len(members) == 1 {
					eq = cond.(*parser.BinaryOp) // generate_base_implied_equalities_const
				}
				x.push(pushedQual{cond: eq, column: m.column, value: value, pos: c.expr.Pos()}, []int{m.column})
			}
			continue
		}
		var refs []*parser.ColumnRef
		ok := true
		collectPushableRefs(reflect.ValueOf(cond), 0, &refs, &ok, cat)
		if !ok || len(refs) == 0 {
			continue
		}
		target, columns := -1, []int(nil)
		var outer []string
		for _, r := range refs {
			if ofOuterQuery(r, items) {
				outer = append(outer, r.Table)
				continue
			}
			m, found := resolveQualColumn(r, items)
			if !found || target >= 0 && m.item != target {
				target = -1
				break
			}
			target, columns = m.item, append(columns, m.column)
		}
		if target >= 0 && (c.right == target || c.right < 0 && !items[target].nullable) {
			moved[c.expr] = !items[target].hides(outer) && items[target].accepts(columns) &&
				st.planValues(values, cat, ps, scope) && items[target].push(pushedQual{cond: cond, column: -1}, columns)
		}
	}

	stay := func(conds []parser.Expr) parser.Expr {
		var out []parser.Expr
		for _, c := range conds {
			if with := withValues[c]; with != nil {
				c = with
			} else if moved[c] {
				continue
			}
			out = append(out, c)
		}
		return andParserConjuncts(out)
	}
	out := *s
	out.FromExprs = cloneFromJoins(s.FromExprs)
	for i, f := range from {
		for k, j := range f.Joins {
			// What has moved cannot make an outer join an inner one any more. The
			// IS NULL that makes a LEFT join an ANTI join has not moved.
			t := j.Type
			if t == parser.JoinAnti {
				t = parser.JoinLeft // it can have been a FULL join
			}
			if to := &out.FromExprs[i].Joins[k]; t != to.Type {
				to.Reduce(t)
			}
			if on := splitParserConjuncts(f.Joins[k].On, nil); slices.ContainsFunc(on, func(c parser.Expr) bool { return moved[c] || withValues[c] != nil }) {
				to, pos := &out.FromExprs[i].Joins[k], on[0].Pos()
				to.On = stay(on)
				if to.On == nil {
					to.On = parser.NewBooleanConst(pos, true)
				}
			}
		}
	}
	changed := false
	for _, x := range items {
		if len(x.pushed) == 0 {
			continue
		}
		rv, ok := x.withQuals(st, scope)
		if !ok {
			return s
		}
		changed = true
		if x.pos == 0 {
			out.FromExprs[x.chain].Base = rv
		} else {
			out.FromExprs[x.chain].Joins[x.pos-1].Right = rv
		}
	}
	if !changed {
		return s
	}
	for _, x := range items {
		if len(x.pushed) > 0 && x.cte != nil {
			takeBackPulledBodyRefs(x.cte)
		}
	}
	out.From = nil
	for _, f := range out.FromExprs {
		out.From = append(out.From, f.Base)
		for _, j := range f.Joins {
			out.From = append(out.From, j.Right)
		}
	}
	out.Where = stay(where)
	return &out
}

// mayHaveBody keeps the statements that read tables only out of the pass.
func mayHaveBody(rv parser.RangeVar, cat catalog.Catalog) bool {
	if rv.Subquery != nil || rv.Name == "" || cat == nil {
		return rv.Subquery != nil
	}
	if rv.Schema == "" && plannedCTEsOf(cat)[rv.Name] != nil {
		return true
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	return ok && tbl != nil && tbl.View != nil
}

func hasJoinQuals(s *parser.SelectStmt) bool {
	return slices.ContainsFunc(s.FromExprs, func(f parser.FromExpr) bool {
		return slices.ContainsFunc(f.Joins, func(j parser.JoinExpr) bool { return j.On != nil })
	})
}

// columnIsValue splits `column = value` with a constant or a parameter.
func columnIsValue(c parser.Expr) (*parser.ColumnRef, parser.Expr, bool) {
	b, ok := c.(*parser.BinaryOp)
	if !ok || b.Op != parser.OpEq {
		return nil, nil, false
	}
	isValue := func(e parser.Expr) bool {
		_, param := e.(*parser.ParamRef)
		return param || pushQualConst(e)
	}
	if col, ok := b.Left.(*parser.ColumnRef); ok && isValue(b.Right) {
		return col, b.Right, true
	}
	if col, ok := b.Right.(*parser.ColumnRef); ok && isValue(b.Left) {
		return col, b.Left, true
	}
	return nil, nil, false
}

// qualItemsOf lists the relations of the FROM clause of s.
func qualItemsOf(s *parser.SelectStmt, from []parser.FromExpr, cat catalog.Catalog) ([]*qualItem, bool) {
	var items []*qualItem
	// A LATERAL subquery that stays keeps the others from being pulled up.
	_, cands, _ := expandDerivedPullups(s, derivedPullupOn, cat)
	pullsUp, pullsUpChain := len(cands) > 0, admitsChainPullup(s, cat)
	for ci, f := range from {
		first := len(items)
		pulled := pullsUp
		if pulled && len(f.Joins) > 0 {
			_, _, pulled = splitInnerJoinChainForPullup(s.FromExprs[ci], cat)
		}
		var inChain []int
		if !pulled && pullsUpChain {
			_, _, inChain = pullUpChain(f, s, nil, nil, nil, cat, 0)
		}
		items = append(items, newQualItem(f.Base, ci, 0, pulled || slices.Contains(inChain, 0), cat))
		for k, j := range f.Joins {
			x := newQualItem(j.Right, ci, k+1, pulled || slices.Contains(inChain, k+1), cat)
			switch j.Type {
			case parser.JoinInner, parser.JoinCross:
			case parser.JoinLeft, parser.JoinAnti:
				x.nullable = true
			case parser.JoinRight, parser.JoinFull:
				x.nullable = j.Type == parser.JoinFull
				for _, y := range items[first:] {
					y.nullable = true
				}
			default:
				return nil, false
			}
			if j.Natural {
				return nil, false
			}
			for _, name := range j.Using {
				if j.Type == parser.JoinRight || j.Type == parser.JoinFull {
					return nil, false // the merged column is not that of the left item
				}
				x.hidden = append(x.hidden, name)
			}
			items = append(items, x)
		}
	}
	return items, len(items) == len(s.From)
}

// newQualItem describes rv. pulled says that it is pulled up if it is simple.
func newQualItem(rv parser.RangeVar, chain, pos int, pulled bool, cat catalog.Catalog) *qualItem {
	x := &qualItem{rv: rv, alias: rv.Alias, chain: chain, pos: pos}
	if x.alias == "" {
		x.alias = rv.Name
	}
	bodyCat := cat
	switch {
	case rv.GroupedJoinUnaliased || rv.InParentheses() || rv.TableFunc != nil || rv.TableSample != nil:
		return x
	case rv.Subquery != nil:
		x.body = rv.Subquery
	case rv.Name == "" || cat == nil:
		return x
	default:
		if e := plannedCTEsOf(cat)[rv.Name]; rv.Schema == "" && e != nil {
			for _, c := range e.schema {
				x.names = append(x.names, c.Name)
			}
			once := e.astRefs == 1 && e.inlineEligible &&
				e.materialized != "materialized" && !e.volatile && !e.isDML
			if (once || e.inlinesEachReference()) && e.query != nil &&
				len(rv.Columns) == 0 && cteBodyNamesResolveAsDeclared(e, cat) {
				x.body, x.cte = e.query, e
			}
			break
		}
		tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
		if !ok || tbl == nil {
			return x
		}
		x.table = aliasedTable(rv, tbl)
		if alias, view := viewOfTarget(cat, &rv, tbl); view != nil {
			x.alias, x.table = alias, view
		}
		for _, c := range x.table.Columns {
			name := c.Name
			if c.Dropped {
				name = ""
			}
			x.names = append(x.names, name)
		}
		if tbl.View != nil && !tbl.IsMatView && tbl.UnreadableRule == "" && !tbl.SecurityBarrier &&
			!planStateOf(cat).schemaOnlyPlan() {
			x.body, x.view = tbl.View, tbl
			bodyCat = ViewCatalog(cat, tbl)
		}
	}
	if x.body == nil {
		return x
	}
	if !x.collectArms(x.body, bodyCat) || pulled && len(x.arms) == 1 && x.arms[0].simple() {
		x.body, x.arms = nil, nil
	}
	if rv.Subquery == nil {
		if x.body != nil && len(x.names) != len(x.arms[0].targets) {
			x.body, x.arms = nil, nil
		}
		return x
	}
	if x.arms == nil {
		if names, ok := targetNamesInOrder(rv.Subquery); ok {
			x.names = names
		}
	} else if names, ok := namesOfTargets(x.arms[0].targets); ok {
		x.names = names
	} else {
		x.body, x.arms = nil, nil
	}
	for i, name := range rv.Columns {
		if i < len(x.names) {
			x.names[i] = name
		}
	}
	return x
}

func targetNamesInOrder(s *parser.SelectStmt) ([]string, bool) {
	if len(s.ValuesRows) > 0 || s.SetOpOperand != nil {
		return nil, false
	}
	return namesOfTargets(s.Targets)
}

func namesOfTargets(targets []parser.ResTarget) ([]string, bool) {
	var names []string
	for _, t := range targets {
		name, ok := targetOutputName(t)
		if !ok {
			return nil, false
		}
		names = append(names, name)
	}
	return names, len(names) > 0
}

// collectArms lists the SELECTs of a body that conditions can go into
// (subquery_is_pushdown_safe).
func (x *qualItem) collectArms(s *parser.SelectStmt, cat catalog.Catalog) bool {
	if s == nil || s.Limit != nil || s.Offset != nil || s.WithTies || len(s.Locking) > 0 || len(s.ValuesRows) > 0 {
		return false
	}
	if s.SetOpOperand != nil {
		if !x.collectArms(s.SetOpOperand, cat) {
			return false
		}
	} else {
		targets, ok := expandMemberStarTargets(s, cat)
		if !ok || s.GroupingSets != nil || len(targets) == 0 || len(x.arms) > 0 && len(targets) != len(x.arms[0].targets) {
			return false
		}
		a := &qualArm{stmt: s, targets: targets, cat: cat}
		a.oneRow = len(s.GroupBy) == 0 && mayNeedAggregateStage(s, cat)
		if a.oneRow && s.Having == nil && !selectHasOwnAgg(s, cat) {
			return false // its aggregates belong to an outer query: HAVING would make one row of it
		}
		if s.With != nil && len(x.arms) == 0 && s.SetOp != nil {
			return false // its names are visible in the other arms
		}
		parserExprHasNode(reflect.ValueOf([]any{targets, s.OrderBy}), 0, func(n any) bool {
			if fc, ok := n.(*parser.FuncCall); ok && fc.Over != nil {
				a.windows = append(a.windows, fc.Over)
			}
			return false
		})
		for _, w := range s.WindowClause {
			a.windows = append(a.windows, w.Def)
		}
		x.arms = append(x.arms, a)
	}
	if s.SetOp == nil {
		return true
	}
	return (s.SetOp.Type == parser.SetOpUnion || s.SetOp.Type == parser.SetOpIntersect) && x.collectArms(s.SetOp.Right, cat)
}

func (a *qualArm) simple() bool {
	return len(a.stmt.GroupBy) == 0 && !a.stmt.Distinct && len(a.stmt.DistinctOn) == 0 && len(a.windows) == 0
}

// column is the column of the arm's tables that output column i shows, if a
// condition on it may be checked before the arm groups its rows
// (check_output_expressions).
func (a *qualArm) column(i int) (*parser.ColumnRef, bool) {
	col, ok := a.targets[i].Expr.(*parser.ColumnRef)
	if !ok || col.Column == "" || col.Column == "*" {
		return nil, false
	}
	oneTable := len(a.stmt.From) == 1
	in := func(list []parser.Expr, ordinals bool) bool {
		return slices.ContainsFunc(list, func(e parser.Expr) bool {
			switch g := e.(type) {
			case *parser.ColumnRef:
				return g.Column == col.Column && g.Schema == col.Schema &&
					(g.Table == col.Table || oneTable && (g.Table == "" || col.Table == ""))
			case *parser.IntegerConst:
				return ordinals && int(g.Value) == i+1
			}
			return false
		})
	}
	if len(a.stmt.GroupBy) > 0 && !in(a.stmt.GroupBy, true) || len(a.stmt.DistinctOn) > 0 && !in(a.stmt.DistinctOn, true) {
		return nil, false
	}
	for _, w := range a.windows {
		for depth := 0; w.RefName != "" && len(w.PartitionBy) == 0; depth++ {
			at := slices.IndexFunc(a.stmt.WindowClause, func(n parser.NamedWindowDef) bool { return n.Name == w.RefName })
			if at < 0 || depth > len(a.stmt.WindowClause) {
				return nil, false
			}
			w = a.stmt.WindowClause[at].Def
		}
		if !in(w.PartitionBy, false) {
			return nil, false
		}
	}
	return col, true
}

// output is what output column i shows, if a condition on it can move into the
// arm. aggregate says that it has to go into HAVING.
func (a *qualArm) output(i int) (e parser.Expr, aggregate, ok bool) {
	if col, ok := a.column(i); ok {
		return col, a.oneRow, true
	}
	if len(a.windows) > 0 || len(a.stmt.DistinctOn) > 0 {
		return nil, false, false
	}
	e, aggregate = a.targets[i].Expr, a.oneRow
	reads := false
	bad := parserExprHasNode(reflect.ValueOf(e), 0, func(n any) bool {
		switch x := n.(type) {
		case *parser.SelectStmt:
			return true
		case *parser.ColumnRef:
			reads = true
			return x.Column == "" || x.Column == "*"
		case *parser.FuncCall:
			if isAggregateFunc(x) {
				aggregate = true
				return false
			}
			return !pullupSafeTargetCall(x, a.cat)
		}
		return false
	})
	if bad || !aggregate && !reads {
		return nil, false, false
	}
	return e, aggregate, true
}

func (a *qualArm) typeOf(i int) string {
	ctes := plannedCTEsOf(a.cat)
	for _, rv := range a.stmt.From {
		if rv.Schema == "" && rv.Subquery == nil && (ctes[rv.Name] != nil || a.stmt.With != nil) {
			return ""
		}
	}
	return memberTargetTypeSig(a.stmt, a.targets[i].Expr, a.cat)
}

// typeOf names the type of a column, or is "" if that is not known here.
func (x *qualItem) typeOf(i int, cat catalog.Catalog) string {
	switch {
	case x.arms != nil:
		return x.arms[0].typeOf(i)
	case x.table != nil && !x.table.Columns[i].Type.IsArray:
		return normalizePushTypeName(x.table.Columns[i].Type.Name)
	}
	return ""
}

// push notes a condition that reads columns, if all arms can take it.
func (x *qualItem) push(q pushedQual, columns []int) bool {
	if !x.accepts(columns) {
		return false
	}
	x.pushed = append(x.pushed, q)
	return true
}

// accepts says that all arms can take a condition that reads columns.
func (x *qualItem) accepts(columns []int) bool {
	if x.body == nil {
		return false
	}
	for _, i := range columns {
		sig := ""
		for k, a := range x.arms {
			if _, _, ok := a.output(i); !ok {
				return false
			}
			if len(x.arms) == 1 {
				break
			}
			// compare_tlist_datatypes.
			if t := a.typeOf(i); t == "" || k > 0 && t != sig {
				return false
			} else {
				sig = t
			}
		}
	}
	return true
}

// withQuals is x with the pushed conditions in the WHERE of each arm.
func (x *qualItem) withQuals(st *planState, scope *rtableScope) (parser.RangeVar, bool) {
	// Clauses of equivalence classes come after the others in baserestrictinfo.
	slices.SortStableFunc(x.pushed, func(a, b pushedQual) int {
		switch {
		case a.value == nil && b.value != nil:
			return -1
		case a.value != nil && b.value == nil:
			return 1
		}
		return 0
	})
	appendrel := subqueryChainIsSimpleUnionAll(x.body)
	levels := 1
	if len(x.arms) > 1 && !appendrel {
		levels = 2 // an arm of a set operation is below the level of that
	}
	conditions := make([]parser.Expr, len(x.pushed))
	for i, q := range x.pushed {
		conditions[i] = st.movedInward(q.cond, levels)
	}
	ok := true
	next := 0
	var rewrite func(s *parser.SelectStmt) *parser.SelectStmt
	rewrite = func(s *parser.SelectStmt) *parser.SelectStmt {
		out := *s
		if s.SetOpOperand != nil {
			out.SetOpOperand = rewrite(s.SetOpOperand)
		} else {
			a := x.arms[next]
			next++
			conds, having := splitParserConjuncts(s.Where, nil), splitParserConjuncts(s.Having, nil)
			for _, cond := range conditions {
				late := false
				c, done := substituteParserColumns(cond, func(r *parser.ColumnRef) (parser.Expr, bool) {
					if r.Table != "" && r.Table != x.alias {
						return r, true // of an outer query
					}
					at := slices.Index(x.names, r.Column)
					if at < 0 {
						return nil, false
					}
					e, aggregate, ok := a.output(at)
					late = late || aggregate
					return e, ok
				})
				ok = ok && done
				if late {
					having = append(having, c)
				} else {
					conds = append(conds, c)
				}
			}
			out.Having = andParserConjuncts(having)
			out.Where = andParserConjuncts(conds)
			if appendrel {
				scope.recordAppendMemberOrigWhere(&out, s.Where)
			}
		}
		if s.SetOp != nil {
			link := *s.SetOp
			link.Right = rewrite(s.SetOp.Right)
			out.SetOp = &link
		}
		return &out
	}
	body := rewrite(x.body)
	if !ok {
		return parser.RangeVar{}, false
	}
	for _, q := range x.pushed {
		if q.value != nil {
			if st.subqueryChecks == nil {
				st.subqueryChecks = map[*parser.SelectStmt][]pushedQual{}
			}
			st.subqueryChecks[body] = append(st.subqueryChecks[body], q)
		}
	}
	rv := x.rv
	switch {
	case x.cte != nil:
		return parser.RangeVar{Alias: x.alias, Subquery: body, Columns: x.cte.aliasColumns}, true
	case x.view != nil:
		rv.ViewBody = body
	default:
		rv.Subquery = body
	}
	return rv, true
}

// ofOuterQuery says that r names a relation that items does not have.
func ofOuterQuery(r *parser.ColumnRef, items []*qualItem) bool {
	return r.Table != "" && r.Schema == "" && !slices.ContainsFunc(items, func(x *qualItem) bool {
		return x.alias == "" || x.alias == r.Table || x.rv.InParentheses()
	})
}

// hides says that a name of an outer query means something else in the body of x.
func (x *qualItem) hides(outer []string) bool {
	return len(outer) > 0 && slices.ContainsFunc(x.arms, func(a *qualArm) bool {
		return x.view != nil || x.cte != nil || slices.ContainsFunc(groupedFromItems(a.stmt.From), func(rv parser.RangeVar) bool {
			return rv.InParentheses() || slices.Contains(outer, rv.Alias) || rv.Alias == "" && slices.Contains(outer, rv.Name)
		})
	})
}

// resolveQualColumn finds the relation and the column that r names.
func resolveQualColumn(r *parser.ColumnRef, items []*qualItem) (itemColumn, bool) {
	found := itemColumn{-1, -1}
	if r.Schema != "" || r.Column == "" || r.Column == "*" {
		return found, false
	}
	name := r.Column
	for i, x := range items {
		if r.Table != "" && x.alias != r.Table || r.Table == "" && slices.Contains(x.hidden, name) {
			continue
		}
		if x.names == nil {
			return found, false
		}
		at := slices.Index(x.names, name)
		if at < 0 && r.Table == "" {
			continue
		}
		if at < 0 || found.item >= 0 || slices.Contains(x.names[at+1:], name) {
			return found, false
		}
		found = itemColumn{i, at}
	}
	return found, found.item >= 0
}

// checksOf resolves the conditions that rv.Subquery has got as copies, over the
// output of the subquery.
func checksOf(rv parser.RangeVar, b rangeBinding, node Node, cat catalog.Catalog, ps PlannerSettings) (out []subqueryCheck) {
	st := planStateOf(cat)
	if st == nil || b.table == nil {
		return nil
	}
	for _, q := range st.subqueryChecks[rv.Subquery] {
		if q.column >= len(b.table.Columns) || q.column >= len(node.Output()) {
			continue
		}
		at := b
		at.offset = 0
		ctx := newResolveContext([]rangeBinding{at}, node.Output(), ps)
		ctx.cat = cat
		e, err := resolveExpr(parser.NewBinaryOp(q.pos, parser.OpEq, parser.NewColumnRef(q.pos, []string{b.table.Columns[q.column].Name}), q.value), ctx)
		if c, ok := e.(*BinaryOp); err == nil && ok {
			if col, ok := c.Left.(*ColumnRef); ok && col.Index == q.column {
				out = append(out, subqueryCheck{q.column, c.Right})
			}
		}
	}
	return out
}

// withoutSubqueryChecks leaves out what the subquery of b has checked.
func withoutSubqueryChecks(conds []Expr, b rangeBinding) []Expr {
	if len(b.checked) == 0 {
		return conds
	}
	return slices.DeleteFunc(conds, func(c Expr) bool {
		op, ok := c.(*BinaryOp)
		if !ok || op.Op != parser.OpEq {
			return false
		}
		col, value := op.Left, op.Right
		if _, ok := col.(*ColumnRef); !ok {
			col, value = value, col
		}
		r, ok := col.(*ColumnRef)
		return ok && slices.ContainsFunc(b.checked, func(q subqueryCheck) bool {
			return r.Index == b.offset+q.column && exprEqual(q.value, value)
		})
	})
}
