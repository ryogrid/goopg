package optimizer

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// M0146-0028 — pull simple FROM-clause subqueries into the parent join search
// (slice 1). Design: docs/design/0100-0149/m0146-0028-from-subquery-pullup.md.
//
// PG's `pull_up_subqueries` → `pull_up_simple_subquery` (prepjointree.c)
// replaces an `is_simple_subquery` RTE_SUBQUERY by the subquery's own FROM
// items and quals, and rewrites every reference to the subquery's outputs
// through `pullup_replace_vars`. The parent's join search then sees the
// body's relations as its own: TPC-DS Q59 joins subquery x's `wss ⋈ store`
// to the whole of subquery y and adds x's `date_dim` last, an order goopg
// could not reach while each subquery was planned as a separate problem.
//
// Slice 1 covered the shape whose `pullup_replace_vars` is a pure renaming;
// slice 2 (M0146-0028b) admits expression targets and the lone FROM item;
// slice 3 (M0146-0028c) admits INNER / CROSS joins inside the body and
// slice 4 (M0146-0028d) outer joins inside it:
//
//   - the parent FROM is a comma list, none of its items LATERAL or a table
//     function;
//   - the derived item is a non-LATERAL `(SELECT …) alias` with no column
//     alias list and no JOIN attached to it;
//   - its body is a bare SELECT (no WITH, set operation, grouping, HAVING,
//     DISTINCT, ORDER BY, LIMIT/OFFSET, window clause, VALUES or locking)
//     over a comma list of plain relation names (tables or CTE references),
//     each optionally joined to more of them (INNER, CROSS, LEFT, RIGHT,
//     FULL; no USING/NATURAL);
//   - every body target is an expression with no function call and no
//     sublink — which excludes, without a catalog lookup, everything PG's
//     is_simple_subquery refuses in a target list (aggregates, window
//     functions, set-returning and volatile functions) — output names
//     unique. With the parent a plain comma list no outer join can null the
//     derived item's outputs, so `pullup_replace_vars` needs no
//     PlaceHolderVar: an output expression is substituted as is;
//   - the body WHERE is made only of expression kinds collectExprColumnNames
//     enumerates (no sublinks).
//
// Mechanism. The body's FROM items replace the derived item in the list the
// FROM walk plans, so they become ordinary leaves of the parent's search.
// Their bindings are `pulledHidden`: invisible to parent-level name
// resolution, as PG's pulled-up RTEs are unreachable by name from the
// parent. The derived alias survives as a `pulledDerivedRel` on the resolve
// context, which maps each output name to the body column it renames; the
// body WHERE is resolved against the body's own bindings and ANDed into the
// parent's WHERE. Anything that fails to resolve abandons the pull-up and the
// FROM clause is planned as before.

// pulledDerivedRel is a pulled-up derived table as parent-level name
// resolution sees it: the alias, and per output column the resolved body
// column it stands for (parent coordinates).
type pulledDerivedRel struct {
	alias string
	// view is the view that the item referred to, if any: it gives the rows
	// their type. schema can qualify the name if the item had no alias.
	view   *catalog.Table
	schema string
	names []string
	// cols is each output's resolved body expression, parent coordinates.
	// A reference receives its own deep copy (pulledDerivedRef).
	cols []Expr
	// firstBinding is the index of the body's first leaf binding in the
	// parent's bindings: `SELECT *` emits the derived columns there, in
	// FROM order.
	firstBinding int
	body         *parser.SelectStmt
	// inner are the pulled-up tables of body's own FROM list. Their names are
	// not visible to the parent; their columns are its leaves' all the same.
	inner []*pulledDerivedRel
	// scope is what names in body refer to; left, for a LATERAL one, the items
	// before it.
	scope, left *resolveContext
}

// derivedPullupCandidate records one derived item chosen for pull-up while
// the FROM list is being expanded.
type derivedPullupCandidate struct {
	alias string
	// columns is the item's column-alias list (`AS x(c1, c2)`), naming the
	// first len(columns) outputs; nil when absent (M0146-0028g).
	columns []string
	// lateral marks a LATERAL item of the statement's own FROM list
	// (M0146-0028h): its body resolves with the items to its left as the
	// enclosing scope, and those references become plain columns.
	lateral bool
	body    *parser.SelectStmt
	itemLo  int // first expanded item of the body
	itemHi  int // one past the last
	bindLo  int
	bindHi  int
	// cte is set when the item was a reference to an inlinable CTE,
	// presented as its body (M0146-0007e, ctepullup.go).
	cte *plannedCTE
	// view is set when the item was a reference to a view, presented as its
	// body (viewAsDerivedItem), and viewSchema if it had no alias.
	view       *catalog.Table
	viewSchema string
	// parent is the pulled body whose FROM list held this item (nil for an
	// item of the statement's own FROM list), and depth its nesting level.
	// pull_up_simple_subquery flattens the subquery's own simple subqueries
	// before splicing it, so a pulled body's FROM items are expanded in
	// turn (M0146-0007i): its items' ranges nest inside the parent's.
	parent *derivedPullupCandidate
	depth  int
	// inChain marks an operand of a join chain (derivedpullup_chain.go): it has no
	// items of its own. placed says that its WHERE clause is in the chain, and
	// leaves are the names of its relations there.
	inChain, placed bool
	// holders tells about the outputs of one in a chain.
	holders []outputHolder
	leaves  []string
	// antiForced are the columns of which reduceOuterJoins has used the IS NULL of
	// the body's WHERE clause.
	antiForced map[string]bool
	usedTests  map[parser.Expr]bool // of the statement (resolveContext)
}

// where is the WHERE clause of the body without these conditions.
func (c *derivedPullupCandidate) where(cat catalog.Catalog) parser.Expr {
	return stripForcingNullQuals(withoutConjuncts(c.body.Where, c.usedTests), c.antiForced, buildTableMap(c.body.FromExprs, cat), cat)
}

// lateralItem is the LATERAL item of the statement that c is or stands in, if any:
// its body can read the items to the left of that one.
func (c *derivedPullupCandidate) lateralItem() *derivedPullupCandidate {
	for ; c != nil; c = c.parent {
		if c.lateral {
			return c
		}
	}
	return nil
}

// readsOutside returns the test for a qualified column of a relation that is not in item.
func readsOutside(item parser.FromExpr) func(any) bool {
	own := map[string]bool{}
	add := func(rv parser.RangeVar) {
		if own[rv.Alias] = true; rv.Alias == "" {
			own[rv.Name] = true
		}
	}
	add(item.Base)
	for _, j := range item.Joins {
		add(j.Right)
	}
	return func(x any) bool {
		cr, ok := x.(*parser.ColumnRef)
		return ok && cr.Table != "" && !own[cr.Table]
	}
}

// lateralUnderOuterJoin says that a join clause in the FROM list of a LATERAL subquery,
// of an outer join or below one, reads a relation outside of it. PostgreSQL does not
// pull such a subquery up (jointree_contains_lateral_outer_refs).
func lateralUnderOuterJoin(body *parser.SelectStmt) bool {
	for _, item := range body.FromExprs {
		outside, outer := readsOutside(item), false
		for i := len(item.Joins) - 1; i >= 0; i-- {
			j := item.Joins[i]
			outer = outer || j.Type != parser.JoinInner && j.Type != parser.JoinCross
			if outer && j.On != nil && parserExprHasNode(reflect.ValueOf(j.On), 0, outside) {
				return true
			}
		}
	}
	return false
}

// takeLateralJoinQuals moves the join clauses of item that read a relation outside of it
// into the WHERE clause of c's body, if all of its joins are inner ones. An item of the
// FROM list is planned by itself, and only the WHERE clause sees the LATERAL references.
func (c *derivedPullupCandidate) takeLateralJoinQuals(item parser.FromExpr) parser.FromExpr {
	if slices.ContainsFunc(item.Joins, func(j parser.JoinExpr) bool {
		return j.Type != parser.JoinInner && j.Type != parser.JoinCross || j.Natural || len(j.Using) > 0
	}) {
		return item
	}
	outside := readsOutside(item)
	var quals []parser.Expr
	joins := slices.Clone(item.Joins)
	for i := range joins {
		var keep []parser.Expr
		for _, q := range splitParserConjuncts(joins[i].On, nil) {
			v := reflect.ValueOf(q)
			if parserExprHasNode(v, 0, parserNodeIsUnqualifiedColumn) || !parserExprHasNode(v, 0, outside) {
				keep = append(keep, q)
			} else {
				quals = append(quals, q)
			}
		}
		if on := joins[i].On; len(quals) > 0 && on != nil {
			if joins[i].On = andParserConjuncts(keep); keep == nil {
				joins[i].On = parser.NewBooleanConst(on.Pos(), true)
			}
		}
	}
	if len(quals) == 0 {
		return item
	}
	body := *c.body
	body.Where = andParserConjuncts(append(quals, splitParserConjuncts(body.Where, nil)...))
	c.body, item.Joins = &body, joins
	return item
}

// inView says whether c is a view, or stands in the body of one.
func (c *derivedPullupCandidate) inView() bool {
	for ; c != nil; c = c.parent {
		if c.view != nil {
			return true
		}
	}
	return false
}

// catalog is cat for the relations that the body of c names (ViewCatalog).
func (c *derivedPullupCandidate) catalog(cat catalog.Catalog) catalog.Catalog {
	for ; c != nil; c = c.parent {
		if c.view != nil {
			cat = ViewCatalog(cat, c.view)
		}
	}
	return cat
}

// derivedPullupDisabled is the per-call fallback switch: planFromClause
// re-plans with it set when a pull-up attempt fails to resolve.
type derivedPullupMode int

const (
	derivedPullupOn derivedPullupMode = iota
	derivedPullupOff
)

// parentFromAdmitsDerivedPullup is slice 1's parent-side gate.
func parentFromAdmitsDerivedPullup(s *parser.SelectStmt) bool {
	if s == nil || len(s.FromExprs) == 0 {
		return false
	}
	// PG pulls up under grouping sets too, but wraps every substituted
	// output in a PlaceHolderVar (pull_up_simple_subquery:
	// `if (parse->groupingSets) rvcontext.wrap_option = REPLACE_WRAP_ALL`),
	// so that two outputs renaming one column stay two grouping columns.
	// goopg has no PlaceHolderVar; substituting bare columns there merges
	// them (regress groupingsets: `select four as x, four as y … grouping
	// sets (x, y)`).
	if s.GroupingSets != nil {
		return false
	}
	for _, it := range s.FromExprs {
		// M0146-0028h: a join-free LATERAL subquery item may itself be
		// pulled up; expandDerivedPullups declines the whole statement
		// when one is not.
		if it.Base.TableFunc != nil || (it.Base.Lateral && (it.Base.Subquery == nil || len(it.Joins) > 0)) {
			return false
		}
		for _, j := range it.Joins {
			// Only pullUpChain takes a LATERAL one. If it does not, a name of another
			// pulled-up subquery in it cannot be resolved, and planFromClause tries
			// again without them.
			if j.Right.TableFunc != nil || j.Right.Lateral && j.Right.Subquery == nil {
				return false
			}
		}
	}
	return true
}

// simpleDerivedPullupBody is the `is_simple_subquery` gate for one FROM item:
// it returns the body when the item may be pulled up.
func simpleDerivedPullupBody(it parser.FromExpr, cat catalog.Catalog) (*parser.SelectStmt, bool) {
	rv := it.Base
	sub := rv.Subquery
	if sub == nil || len(it.Joins) > 0 || rv.Lateral || rv.Alias == "" ||
		rv.TableFunc != nil || rv.TableSample != nil {
		return nil, false
	}
	if sub.With != nil || sub.SetOp != nil || sub.SetOpOperand != nil ||
		len(sub.GroupBy) > 0 || sub.GroupingSets != nil || sub.Having != nil ||
		sub.Distinct || len(sub.DistinctOn) > 0 || len(sub.OrderBy) > 0 ||
		sub.Limit != nil || sub.Offset != nil || sub.WithTies ||
		len(sub.WindowClause) > 0 || len(sub.ValuesRows) > 0 || len(sub.Locking) > 0 ||
		len(sub.FromExprs) == 0 || len(sub.Targets) == 0 {
		return nil, false
	}
	// The operand of a join may be a simple subquery too (pullUpChain).
	operand := func(rv parser.RangeVar) bool {
		_, ok := simpleDerivedPullupBody(parser.FromExpr{Base: rv}, cat)
		return ok || pullupPlainRelation(rv) || pullupSubqueryLeaf(rv)
	}
	for _, f := range sub.FromExprs {
		// M0146-0007i: a join-free derived item that is itself simple is
		// flattened with the body (pull_up_simple_subquery recursing through
		// pull_up_subqueries first).
		if f.Base.Subquery != nil && len(f.Joins) == 0 {
			if _, ok := simpleDerivedPullupBody(f, cat); ok {
				continue
			}
			// M0146-0065: a simple UNION ALL item is flattened into an
			// appendrel by that same recursion (pull_up_simple_union_all),
			// so it does not make the body unsimple. It stays a derived
			// leaf of the parent, planned as the appendrel it is, and
			// so does any other subquery.
			if pullupSubqueryLeaf(f.Base) {
				continue
			}
		}
		if !pullupPlainRelation(f.Base) && (len(f.Joins) == 0 || !operand(f.Base)) {
			return nil, false
		}
		// M0146-0028c/d: joins inside the body. PG pulls every join tree up
		// with the body — only an outer join AROUND the subquery needs
		// PlaceHolderVars. An inner join's ON clause is a WHERE qual in all
		// but name; an outer join (slice d) is demoted and reduced against
		// the BODY's WHERE (planFromClauseItems), exactly the quals that
		// stood above it before the pull-up. USING and NATURAL merge
		// columns through per-join resolve contexts the body re-resolution
		// does not rebuild.
		for _, j := range f.Joins {
			switch j.Type {
			case parser.JoinInner, parser.JoinCross, parser.JoinLeft, parser.JoinRight, parser.JoinFull:
			default:
				return nil, false
			}
			right := j.Right
			if j.Type != parser.JoinRight && j.Type != parser.JoinFull && right.Subquery != nil {
				right.Lateral = false
			}
			if j.Natural || len(j.Using) > 0 || !operand(right) {
				return nil, false
			}
			if j.On != nil && (!collectExprColumnNames(j.On, map[string]bool{}) ||
				parserExprHasNode(reflect.ValueOf(j.On), 0, parserNodeIsSelect)) {
				return nil, false
			}
		}
	}
	// M0146-0119: `*` and `alias.*` stand for the columns parse analysis
	// expands them to (transformTargetList / ExpandColumnRefStar), so the
	// body PG pulls up has no star left in it.
	if expanded, ok := expandPullupBodyStars(sub, cat); !ok {
		return nil, false
	} else if expanded != nil {
		cp := *sub
		cp.Targets = expanded
		sub = &cp
	}
	// M0146-0028g: a column-alias list renames the first outputs
	// (resolvePulledDerived). More aliases than outputs is the parse-analysis
	// error PG raises; the unpulled path reports it.
	if len(rv.Columns) > len(sub.Targets) {
		return nil, false
	}
	for _, t := range sub.Targets {
		if t.Expr == nil {
			return nil, false
		}
		if _, star := t.Expr.(*parser.StarExpr); star {
			return nil, false
		}
		if cr, ok := t.Expr.(*parser.ColumnRef); ok && (cr.Column == "" || cr.Column == "*") {
			return nil, false
		}
		if !collectExprColumnNames(t.Expr, map[string]bool{}) ||
			parserExprHasNode(reflect.ValueOf(t.Expr), 0, func(x any) bool {
				if fc, ok := x.(*parser.FuncCall); ok {
					return !pullupSafeTargetCall(fc, cat)
				}
				return parserNodeIsSelect(x)
			}) {
			return nil, false
		}
	}
	// M0146-0028f: a sublink in the body WHERE no longer declines.
	// pull_up_simple_subquery runs pull_up_sublinks on the subquery before
	// splicing it (prepjointree.c), so its sublinks reach the parent as
	// ordinary quals; here the body WHERE is resolved in the body's context
	// (its correlated references bind to the pulled leaves) and ANDed into
	// the parent's WHERE, where the statement's own sublink processing
	// applies to it. Targets and ON clauses keep the decline. The body WHERE
	// need not be name-enumerable: the only name-based consumer of it,
	// addPulledBodyColumnNames, turns the needed-column set unknown (no
	// index-only pruning) when collectStmtColumnNames cannot enumerate it.
	return sub, true
}

// expandPullupBodyStars replaces each `*` / `alias.*` target of a pulled
// body with qualified column references to the FROM items it stands for, in
// FROM order: a table's live columns from the catalog, a derived item's (or
// an inlinable CTE reference's) output names. It returns nil, true when the
// body has no star, and false — the body stays unpulled — when an item's
// columns cannot be named without resolving it: an unaliased or unpullable
// derived item, an output that is neither aliased nor a plain column, a
// NATURAL / USING join (they merge columns), or an unknown relation.
func expandPullupBodyStars(sub *parser.SelectStmt, cat catalog.Catalog) ([]parser.ResTarget, bool) {
	hasStar := false
	for _, t := range sub.Targets {
		if isPullupStarTarget(t.Expr) {
			hasStar = true
		}
	}
	if !hasStar {
		return nil, true
	}
	if cat == nil {
		return nil, false
	}
	type fromItem struct {
		qual string
		cols []string
	}
	var items []fromItem
	add := func(rv parser.RangeVar) bool {
		item := parser.FromExpr{Base: rv}
		if conv, _, ok := cteAsDerivedItem(item, cat); ok {
			item = conv
		} else if e := plannedCTEsOf(cat)[rv.Name]; rv.Subquery == nil && rv.Schema == "" && e != nil {
			// A CTE that is not inlined here — a shared or MATERIALIZED one,
			// or the worktable of an enclosing recursive CTE — reads as a
			// CTE scan, whose `*` expands to the CTE's planned columns
			// (alias-renamed, plannedCTE.table). M0146-0145: regress
			// subselect's `with z as not materialized (select * from x)`
			// inside a recursive term is pulled up onto the WorkTable Scan,
			// as PG's inline_cte + pull_up_simple_subquery do.
			if e.table == nil || len(rv.Columns) > 0 {
				return false
			}
			qual := rv.Alias
			if qual == "" {
				qual = rv.Name
			}
			cols := make([]string, 0, len(e.table.Columns))
			for _, c := range e.table.Columns {
				cols = append(cols, c.Name)
			}
			items = append(items, fromItem{qual: qual, cols: cols})
			return true
		}
		b := item.Base
		qual := b.Alias
		if b.Subquery != nil {
			body, ok := simpleDerivedPullupBody(item, cat)
			if qual == "" {
				return false
			}
			if !ok {
				// Its arms give the names.
				cols, known := pullupLeafColumns(b, cat)
				items = append(items, fromItem{qual: qual, cols: cols})
				return known
			}
			var cols []string
			for i, t := range body.Targets {
				switch {
				case i < len(b.Columns):
					cols = append(cols, b.Columns[i])
				case t.Alias != "":
					cols = append(cols, t.Alias)
				default:
					cr, ok := t.Expr.(*parser.ColumnRef)
					if !ok || cr.Column == "" || cr.Column == "*" {
						return false
					}
					cols = append(cols, cr.Column)
				}
			}
			items = append(items, fromItem{qual: qual, cols: cols})
			return true
		}
		if !pullupPlainRelation(b) {
			return false
		}
		tbl, ok := cat.LookupTable(parser.ObjectName{Schema: b.Schema, Name: b.Name})
		if !ok || tbl == nil {
			return false
		}
		if qual == "" {
			qual = b.Name
		}
		var cols []string
		for _, c := range tbl.Columns {
			if !c.Dropped {
				cols = append(cols, c.Name)
			}
		}
		items = append(items, fromItem{qual: qual, cols: cols})
		return true
	}
	for _, f := range sub.FromExprs {
		if !add(f.Base) {
			return nil, false
		}
		for _, j := range f.Joins {
			if j.Natural || len(j.Using) > 0 || !add(j.Right) {
				return nil, false
			}
		}
	}
	var out []parser.ResTarget
	for _, t := range sub.Targets {
		if !isPullupStarTarget(t.Expr) {
			out = append(out, t)
			continue
		}
		want := pullupStarQualifier(t.Expr)
		matched := false
		for _, it := range items {
			if want != "" && it.qual != want {
				continue
			}
			matched = true
			for _, c := range it.cols {
				out = append(out, parser.ResTarget{Expr: &parser.ColumnRef{Table: it.qual, Column: c}})
			}
		}
		if !matched {
			return nil, false
		}
	}
	return out, true
}

// isPullupStarTarget reports whether a target is `*` or `alias.*` (a schema-
// qualified star is not expanded here).
func isPullupStarTarget(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.StarExpr:
		return x.Schema == ""
	case *parser.ColumnRef:
		return x.Column == "*" && x.Schema == ""
	}
	return false
}

// pullupStarQualifier is the alias a star target is restricted to, "" for a
// bare `*`.
func pullupStarQualifier(e parser.Expr) string {
	switch x := e.(type) {
	case *parser.StarExpr:
		return x.Table
	case *parser.ColumnRef:
		return x.Table
	}
	return ""
}

// pulledCandidateOwning returns the innermost candidate whose expanded body
// items include item index i, or nil.
func pulledCandidateOwning(cands []*derivedPullupCandidate, i int) *derivedPullupCandidate {
	var owner *derivedPullupCandidate
	for _, c := range cands {
		if i >= c.itemLo && i < c.itemHi && (owner == nil || c.depth > owner.depth) {
			owner = c
		}
	}
	return owner
}

// lockIn is what l, the lock scope of the statement, becomes for the relations of
// the pulled body: the clauses can name only the item of the statement, and the
// relations that they do not lock have row marks. The rows of a WITH query are
// not locked.
func (c *derivedPullupCandidate) lockIn(l lockScope) lockScope {
	cte := c.cte != nil
	for ; c.parent != nil; c = c.parent {
		cte = cte || c.parent.cte != nil
	}
	in := inheritedLock{}
	if !cte {
		in = l.passTo(c.alias)
	}
	in.filtered = l.filtered || l.inherited.filtered
	return lockScope{inherited: in, marks: l.marks || len(l.clauses) > 0 || l.inherited.strength != 0}
}

// pulledCandidateOwningBinding is pulledCandidateOwning over binding indices.
func pulledCandidateOwningBinding(cands []*derivedPullupCandidate, bi int) *derivedPullupCandidate {
	var owner *derivedPullupCandidate
	for _, c := range cands {
		if bi >= c.bindLo && bi < c.bindHi && (owner == nil || c.depth > owner.depth) {
			owner = c
		}
	}
	return owner
}

// maxDerivedPullupDepth bounds the nested expansion; deeper bodies stay
// ordinary derived leaves.
const maxDerivedPullupDepth = 8

// pullupPlainRelation reports whether a body FROM item is a plain relation
// name (a table or a CTE reference) — the only leaf kind the pull-up splices.
func pullupPlainRelation(b parser.RangeVar) bool {
	return b.Subquery == nil && b.TableFunc == nil && b.TableSample == nil && !b.Lateral &&
		len(b.Columns) == 0 && !b.GroupedJoinUnaliased && b.Name != ""
}

// pullupUnionAllLeaf reports whether a body FROM item is a non-LATERAL
// `(A UNION ALL B …)` subquery that is_simple_union_all admits — the item
// the derived-FROM path plans as an appendrel (planFromSubquery's
// appendrelSubquery mark), and so a leaf the pull-up may splice as is.
func pullupUnionAllLeaf(b parser.RangeVar) bool {
	return b.Subquery != nil && b.TableFunc == nil && b.TableSample == nil && !b.Lateral &&
		len(b.Columns) == 0 && !b.GroupedJoinUnaliased && subqueryChainIsSimpleUnionAll(b.Subquery)
}

// pullupSubqueryLeaf reports whether a body's FROM item is a subquery that may stay
// one: a leaf of the join search that has the body. Upstream does not look at such
// items at all (is_simple_subquery). A LATERAL one reads the body's other items.
func pullupSubqueryLeaf(b parser.RangeVar) bool {
	return pullupUnionAllLeaf(b) || b.Subquery != nil && b.Subquery.With == nil && len(b.Subquery.Locking) == 0 &&
		len(b.Subquery.ValuesRows) == 0 && b.TableFunc == nil && b.TableSample == nil && !b.Lateral &&
		len(b.Columns) == 0 && !b.GroupedJoinUnaliased && b.Alias != ""
}

// pullupLeafColumns are the names of the columns of such an item.
func pullupLeafColumns(b parser.RangeVar, cat catalog.Catalog) ([]string, bool) {
	if !pullupSubqueryLeaf(b) {
		return nil, false
	}
	first := b.Subquery
	for first.SetOpOperand != nil {
		first = first.SetOpOperand
	}
	targets, ok := expandMemberStarTargets(first, cat)
	if !ok {
		return nil, false
	}
	names, ok := namesOfTargets(targets)
	seen := map[string]bool{}
	for _, name := range names {
		if ok = ok && name != "" && !seen[name]; !ok {
			return nil, false
		}
		seen[name] = true
	}
	return names, ok
}

// pullupSafeTargetCall is is_simple_subquery's target-list test for one
// function call (M0146-0028f): PG refuses a subquery whose targets carry an
// aggregate (hasAggs), a window function (hasWindowFuncs), a set-returning
// function (hasTargetSRFs) or a volatile function
// (contain_volatile_functions, prepjointree.c:1926). The call must also be
// known: a PG built-in (pg_proc.dat, catalog.IsBuiltinProcName) or a
// registered routine. Flags come from the generated built-in sets
// (catalog.BuiltinProcReturnsSet / BuiltinProcIsVolatile) and, for routines,
// from the catalog (ReturnsSet; Volatile "v" or unmarked). Any doubt declines.
func pullupSafeTargetCall(fc *parser.FuncCall, cat catalog.Catalog) bool {
	if fc == nil || fc.Over != nil || len(fc.WithinGroup) > 0 || fc.Filter != nil ||
		fc.Star || fc.Distinct || len(fc.OrderBy) > 0 {
		return false
	}
	if fc.Operator != nil {
		return !userOperatorVolatile(fc, cat)
	}
	if isAggregateFuncName(fc) || isUserAggregateFunc(fc, cat) {
		return false
	}
	name := strings.ToLower(fc.Name.Name)
	switch name {
	case "coalesce", "nullif", "greatest", "least":
		return fc.Name.Schema == "" // an expression, no function
	}
	known := catalog.IsBuiltinProcName(name)
	if catalog.BuiltinProcReturnsSet(name) || catalog.FuncNameIsVolatile(name) {
		return false
	}
	if cat != nil {
		if rs := cat.Routines(); rs != nil {
			for _, r := range rs.LookupByName(parser.ObjectName{Name: name}) {
				known = true
				if r.ReturnsSet || r.Volatile == "v" || r.Volatile == "" {
					return false
				}
			}
		}
	}
	return known
}

func parserNodeIsSelect(x any) bool {
	_, ok := x.(*parser.SelectStmt)
	return ok
}

// parserExprHasNode reports whether a pointer node matching `want` is
// reachable from v through exported fields — a nested SELECT (any sublink
// form) or a function call. Fails closed past the depth bound. Sublink-bearing
// bodies stay ordinary derived leaves: PG pulls them up and lets
// pull_up_sublinks see them in the parent, which this pull-up does not rebase.
func parserExprHasNode(v reflect.Value, depth int, want func(any) bool) bool {
	if depth > 64 {
		return true
	}
	if !v.IsValid() {
		return false
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if v.IsNil() {
			return false
		}
		if v.Kind() == reflect.Ptr && v.CanInterface() && want(v.Interface()) {
			return true
		}
		return parserExprHasNode(v.Elem(), depth+1, want)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); f.CanInterface() && parserExprHasNode(f, depth+1, want) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if parserExprHasNode(v.Index(i), depth+1, want) {
				return true
			}
		}
	}
	return false
}

// expandDerivedPullups returns the FROM list the walk should plan — each
// admitted derived item replaced by its body's FROM items — and the
// candidates in expanded-item coordinates. With nothing admitted it returns
// the input list and nil.
func expandDerivedPullups(s *parser.SelectStmt, mode derivedPullupMode, cat catalog.Catalog) ([]parser.FromExpr, []*derivedPullupCandidate, []parser.Expr) {
	if mode == derivedPullupOff || !parentFromAdmitsDerivedPullup(s) {
		return s.FromExprs, nil, nil
	}
	// M0146-0028e: an all-INNER join chain carrying a pullable derived
	// operand is split into comma items first; its ON clauses become
	// parent-level quals (splitInnerJoinChainForPullup).
	var onQuals []parser.Expr
	var flat []parser.FromExpr
	for _, it := range s.FromExprs {
		if pieces, ons, ok := splitInnerJoinChainForPullup(it, cat); ok {
			flat = append(flat, pieces...)
			onQuals = append(onQuals, ons...)
			continue
		}
		flat = append(flat, it)
	}
	var out []parser.FromExpr
	var cands []*derivedPullupCandidate
	declineAll := false
	// M0146-0007i: a pulled body's own join-free items are expanded the same
	// way, so a simple subquery or inlinable CTE inside it is flattened too.
	var expand func(items []parser.FromExpr, parent *derivedPullupCandidate, depth int)
	expand = func(items []parser.FromExpr, parent *derivedPullupCandidate, depth int) {
		cat := cat
		if parent != nil {
			cat = parent.catalog(cat)
		}
		for _, it := range items {
			src := it
			var cteEntry *plannedCTE
			if conv, e, ok := cteAsDerivedItem(it, cat); ok {
				src, cteEntry = conv, e
			}
			var view *catalog.Table
			if conv, v, ok := viewAsDerivedItem(it, cat); ok {
				src, view = conv, v
			}
			lateral := depth == 0 && src.Base.Lateral && cteEntry == nil
			probe := src
			if lateral {
				probe.Base.Lateral = false
			}
			body, ok := simpleDerivedPullupBody(probe, cat)
			if ok && (lateral || parent.lateralItem() != nil) && body.Where != nil &&
				parserExprHasNode(reflect.ValueOf(body.Where), 0, parserNodeIsSelect) {
				// A sublink in a LATERAL body would need its own outer
				// references re-levelled inside its plan; not carried.
				ok = false
			}
			if ok && (lateral || parent.lateralItem() != nil) && lateralUnderOuterJoin(body) {
				ok = false
			}
			if !ok || depth > maxDerivedPullupDepth {
				if lateral {
					// An unpulled LATERAL item resolves its references
					// through the plain FROM bindings, which cannot name a
					// pulled-up alias: keep the statement unpulled.
					declineAll = true
					return
				}
				out = append(out, it)
				continue
			}
			c := &derivedPullupCandidate{alias: src.Base.Alias, columns: src.Base.Columns, lateral: lateral, body: body,
				itemLo: len(out), cte: cteEntry, view: view, parent: parent, depth: depth}
			if view != nil && it.Base.Alias == "" {
				if c.viewSchema = view.Schema; c.viewSchema == "" {
					c.viewSchema = "public"
				}
			}
			cands = append(cands, c)
			expand(body.FromExprs, c, depth+1)
			c.itemHi = len(out)
		}
	}
	expand(flat, nil, 0)
	if len(cands) == 0 || declineAll {
		return s.FromExprs, nil, nil
	}
	return out, cands, onQuals
}

// splitInnerJoinChainForPullup is M0146-0028e: PG pulls a simple subquery up
// wherever it sits in the jointree, including as an operand of an explicit
// INNER JOIN, and an inner join's ON clause is a WHERE qual in all but name
// (deconstruct_jointree distributes both alike). goopg's pull-up splices FROM
// items, so an item `a JOIN (SELECT …) s ON c1 JOIN b ON c2` whose chain is
// INNER/CROSS only is split into the comma items a, s, b with c1, c2 moved to
// the statement's quals — only when at least one operand is a pullable
// derived table, so every other chain keeps its written form.
//
// Declined: any outer, USING or NATURAL link (the chain is not a pure inner
// product then); an ON clause with a sublink; and an ON clause with an
// UNQUALIFIED column reference, because an ON clause sees only its join's
// inputs while a WHERE qual sees every FROM item — moving `x = 1` could turn
// a unique name ambiguous or bind it to a later item.
func splitInnerJoinChainForPullup(it parser.FromExpr, cat catalog.Catalog) ([]parser.FromExpr, []parser.Expr, bool) {
	if len(it.Joins) == 0 {
		return nil, nil, false
	}
	operands := []parser.RangeVar{it.Base}
	var ons []parser.Expr
	for _, j := range it.Joins {
		if (j.Type != parser.JoinInner && j.Type != parser.JoinCross) || j.Natural || len(j.Using) > 0 {
			return nil, nil, false
		}
		if j.On != nil {
			if !collectExprColumnNames(j.On, map[string]bool{}) ||
				parserExprHasNode(reflect.ValueOf(j.On), 0, parserNodeIsSelect) ||
				parserExprHasNode(reflect.ValueOf(j.On), 0, parserNodeIsUnqualifiedColumn) {
				return nil, nil, false
			}
			ons = append(ons, j.On)
		}
		operands = append(operands, j.Right)
	}
	anyDerived := false
	for _, rv := range operands {
		if rv.Lateral || rv.TableFunc != nil || rv.GroupedJoinUnaliased {
			return nil, nil, false
		}
		item := parser.FromExpr{Base: rv}
		// M0146-0007f: a reference to an inlinable CTE is the derived table
		// inline_cte makes of it (cteAsDerivedItem); the pieces loop below
		// converts it the same way.
		if conv, _, ok := cteAsDerivedItem(item, cat); ok {
			item = conv
		} else if conv, _, ok := viewAsDerivedItem(item, cat); ok {
			item = conv
		}
		if _, ok := simpleDerivedPullupBody(item, cat); ok {
			anyDerived = true
		}
	}
	if !anyDerived {
		return nil, nil, false
	}
	pieces := make([]parser.FromExpr, 0, len(operands))
	for _, rv := range operands {
		rv.BelowJoin = true
		pieces = append(pieces, parser.FromExpr{Base: rv})
	}
	return pieces, ons, true
}

func parserNodeIsUnqualifiedColumn(x any) bool {
	cr, ok := x.(*parser.ColumnRef)
	return ok && cr.Table == "" && cr.Schema == ""
}

// resolvePulledDerived builds, for every candidate, the parent-level view
// (pulledDerivedRel) and the body's resolved WHERE conjuncts. The body is
// resolved against its own leaf bindings only — the parent's other FROM items
// are invisible to a non-LATERAL subquery — with the enclosing query levels as
// its parent chain, at the parent's level (pull-up flattens one level away).
// Output names are targetMeta's — the names the body's own projection would
// give its columns when planned as a separate scope. Any resolution failure,
// or a duplicate output name, returns ok=false and the caller re-plans
// without pull-up.
func resolvePulledDerived(cands []*derivedPullupCandidate, bindings []rangeBinding, schema Schema, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) ([]*pulledDerivedRel, []Expr, map[Expr]*resolveContext, bool) {
	var rels []*pulledDerivedRel
	var quals []Expr
	var qualCtx map[Expr]*resolveContext
	// M0146-0007i: innermost bodies first. A body sees its own leaves and,
	// through their aliases, its direct children's outputs (already resolved
	// in the same parent coordinates); a grandchild's leaves stay hidden.
	// Only the statement's own items' rels are returned for parent-level
	// name resolution; every level's WHERE joins the scope's quals.
	order := make([]*derivedPullupCandidate, len(cands))
	copy(order, cands)
	// A LATERAL one also sees the items of the statement to its left.
	item := func(c *derivedPullupCandidate) int {
		for c.parent != nil {
			c = c.parent
		}
		return slices.Index(cands, c)
	}
	slices.SortStableFunc(order, func(a, b *derivedPullupCandidate) int {
		return cmp.Or(cmp.Compare(item(a), item(b)), cmp.Compare(b.depth, a.depth))
	})
	relOf := make(map[*derivedPullupCandidate]*pulledDerivedRel, len(cands))
	qualOf := make(map[*derivedPullupCandidate]Expr, len(cands))
	st, uses := planStateOf(cat), (*Uses)(nil)
	if st != nil {
		uses = st.uses
		defer func() { st.uses = uses }()
	}
	for _, c := range order {
		if c.bindLo < 0 {
			return nil, nil, nil, false
		}
		if st != nil {
			// What the body of a view calls is a use of the view.
			if st.uses = uses; c.inView() {
				st.uses = nil
			}
		}
		bodyBindings := make([]rangeBinding, 0, c.bindHi-c.bindLo)
		for bi := c.bindLo; bi < c.bindHi; bi++ {
			b := bindings[bi]
			if pulledCandidateOwningBinding(cands, bi) == c {
				b.pulledHidden = false
			}
			scope.writtenAlias(&b)
			bodyBindings = append(bodyBindings, b)
		}
		bodyCtx := newResolveContext(bodyBindings, schema, ps)
		bodyCtx.cat = c.catalog(cat)
		bodyCtx.rtScope = scope
		// The body of a view was parsed alone.
		if !c.inView() {
			bodyCtx.parent = planParentOf(cat)
		}
		item := c.lateralItem()
		if c.inView() && !c.lateral {
			item = nil
		}
		if item != nil {
			// The items to the left are the LATERAL body's enclosing scope,
			// searched after its own (PG's namespace order); they share the
			// parent's coordinates, so a reference resolved there is
			// rewritten to a plain column below (pullup_replace_vars
			// lowering varlevelsup).
			left := make([]rangeBinding, item.bindLo)
			copy(left, bindings[:item.bindLo])
			leftCtx := newResolveContext(left, schema, ps)
			leftCtx.cat, leftCtx.rtScope, leftCtx.parent = cat, scope, planParentOf(cat)
			for _, prev := range cands {
				if prev.parent == nil && prev.bindHi <= item.bindLo && relOf[prev] != nil {
					leftCtx.pulledDerived = append(leftCtx.pulledDerived, relOf[prev])
				}
			}
			bodyCtx.parent = leftCtx
		}
		lower := func(e Expr) (Expr, bool) {
			if item == nil {
				return e, true
			}
			return lowerLateralRefs(e)
		}
		for _, child := range cands {
			if child.parent == c {
				bodyCtx.pulledDerived = append(bodyCtx.pulledDerived, relOf[child])
			}
		}
		rel := &pulledDerivedRel{alias: c.alias, view: c.view, schema: c.viewSchema, firstBinding: c.bindLo, body: c.body, inner: bodyCtx.pulledDerived, scope: bodyCtx}
		if item != nil {
			rel.left = bodyCtx.parent
		}
		seen := map[string]bool{}
		for ti, t := range c.body.Targets {
			e, err := resolveExpr(t.Expr, bodyCtx)
			if err == nil && untypedLiteral(e) {
				e, err = resolveExpr(asText(t.Expr), bodyCtx)
			}
			if err != nil {
				return nil, nil, nil, false
			}
			if e, err = foldQualConstants(e, cat); err != nil {
				return nil, nil, nil, false
			}
			lowered, lok := lower(e)
			if !lok {
				return nil, nil, nil, false
			}
			if e = lowered; c.holders != nil && c.holders[ti].marker.table != "" && c.holders[ti].read {
				m := c.holders[ti].marker
				b := slices.IndexFunc(bindings, func(b rangeBinding) bool { return b.alias == m.table })
				if b < 0 {
					return nil, nil, nil, false
				}
				row := resolveTableoidForBinding(bindings[b], 0, e.Pos())
				if at := slices.IndexFunc(bindings[b].table.Columns, func(c catalog.Column) bool { return c.Name == m.column && !c.Dropped }); at >= 0 {
					row = &ColumnRef{pos: e.Pos(), Index: bindings[b].offset + at, Name: m.column, Type: bindings[b].table.Columns[at].Type, SourceTableIdx: bindings[b].sourceIdx}
				}
				e = &CaseExpr{pos: e.Pos(), PlaceHolder: true, Whens: []CaseWhen{{
					When: &IsNullExpr{pos: e.Pos(), Operand: row, Negated: true}, Then: e}}}
			}
			name, _ := targetMeta(e, t)
			if ti < len(c.columns) {
				// The alias list renames the output, as the RTE's eref
				// colnames do (addRangeTableEntryForSubquery).
				name = c.columns[ti]
			}
			key := name
			if seen[key] {
				return nil, nil, nil, false
			}
			seen[key] = true
			rel.names = append(rel.names, name)
			rel.cols = append(rel.cols, e)
		}
		if where := c.where(cat); where != nil && !c.placed {
			q, err := resolveExpr(reduceInBodies(canonicalizeQual(where), cat), bodyCtx)
			if err != nil {
				return nil, nil, nil, false
			}
			// The same constant folding the parent's own WHERE gets
			// (planSelect): a range bound written `1195 + 11` must reach
			// the estimator as a constant.
			if q, err = expandVirtualBody(q, c.body, bodyCtx.bindings, cat); err != nil {
				return nil, nil, nil, false
			}
			if q, err = foldWhere(q, cat); err != nil {
				return nil, nil, nil, false
			}
			lowered, lok := lower(q)
			if !lok {
				return nil, nil, nil, false
			}
			q = lowered
			qualOf[c] = q
			// M0146-0028f: remember the body context per conjunct for the
			// jointree sublink pull-up (resolveContext.pulledQualCtx).
			if qualCtx == nil {
				qualCtx = map[Expr]*resolveContext{}
			}
			for _, conj := range splitAnd(q) {
				qualCtx[conj] = bodyCtx
			}
		}
		relOf[c] = rel
	}
	for _, c := range cands {
		if c.parent == nil {
			rels = append(rels, relOf[c])
		}
	}
	// M0146-0116: the quals come back in deconstruct_jointree's order
	// (initsplan.c deconstruct_recurse): a FromExpr's items are processed
	// left to right before its own quals, so a pulled body's WHERE follows
	// its children's and precedes its right-hand siblings'. The order is
	// the equivalence classes' member order, which picks the members a
	// join clause equates (generate_join_implied_equalities_normal).
	var emit func(parent *derivedPullupCandidate)
	emit = func(parent *derivedPullupCandidate) {
		var kids []*derivedPullupCandidate
		for _, c := range cands {
			if c.parent == parent {
				kids = append(kids, c)
			}
		}
		sort.SliceStable(kids, func(i, j int) bool { return kids[i].bindLo < kids[j].bindLo })
		for _, c := range kids {
			emit(c)
			if q := qualOf[c]; q != nil {
				quals = append(quals, q)
			}
		}
	}
	emit(nil)
	return rels, quals, qualCtx, true
}

// resolvePulledDerivedColumn is resolveColumnRefAt's arm for pulled-up
// derived tables. It reports every match — the caller folds them into its
// own ambiguity accounting — for a qualified reference (`y.col`, which can
// match only the alias) or an unqualified one.
func resolvePulledDerivedColumn(x *parser.ColumnRef, ctx *resolveContext, level int) []Expr {
	var out []Expr
	for _, r := range ctx.pulledDerived {
		if x.Table != "" && !r.named(x.Table, x.Schema) {
			continue
		}
		for i, n := range r.names {
			if n == x.Column {
				out = append(out, pulledDerivedRef(r.cols[i], x.Pos(), level))
			}
		}
	}
	return out
}

// pulledOutputName is the name of the output of a pulled-up subquery of this level
// that x refers to.
func pulledOutputName(x *parser.ColumnRef, ctx *resolveContext) (string, bool) {
	for _, r := range ctx.pulledDerived {
		if (x.Table == "" || r.named(x.Table, x.Schema)) && slices.Contains(r.names, x.Column) {
			return r.alias + "." + x.Column, true
		}
	}
	return "", false
}

func (r *pulledDerivedRel) named(table, schema string) bool {
	return table == r.alias && (schema == "" || schema == r.schema)
}

// pulledDerivedAliasMatches reports whether a qualifier names a pulled-up
// derived table at this level.
func pulledDerivedAliasMatches(ctx *resolveContext, table, schema string) *pulledDerivedRel {
	for _, r := range ctx.pulledDerived {
		if r.named(table, schema) {
			return r
		}
	}
	return nil
}

// pulledDerivedRef is the parent-level reference to one derived output — the
// body expression it stands for (`pullup_replace_vars`), as a fresh copy, at
// the requested query level: a reference from a sublink `level` scopes below
// reads every body column as an OuterColumnRef of that level. A bare column
// keeps the body column's own name and source identity, because the plan's
// schema at that slot is the body column's; the output name the user wrote is
// restored by targetMeta from the written reference.
func pulledDerivedRef(e Expr, pos, level int) Expr {
	if cr, ok := e.(*ColumnRef); ok {
		if level == 0 {
			c := *cr
			c.pos = pos
			return &c
		}
		return &OuterColumnRef{pos: pos, Level: level, Index: cr.Index, Name: cr.Name, Type: cr.Type, SourceTableIdx: cr.SourceTableIdx, DomainTypeOID: cr.DomainTypeOID, DomainElemOID: cr.DomainElemOID}
	}
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(x Expr) Expr {
		if cr, isCol := x.(*ColumnRef); isCol && level > 0 {
			return &OuterColumnRef{pos: cr.pos, Level: level, Index: cr.Index, Name: cr.Name, Type: cr.Type, SourceTableIdx: cr.SourceTableIdx, DomainTypeOID: cr.DomainTypeOID, DomainElemOID: cr.DomainElemOID}
		}
		if o, isOuter := x.(*OuterColumnRef); isOuter && level > 0 {
			// IncrementVarSublevelsUp: the body is itself in a sublink or LATERAL.
			c := *o
			c.Level += level
			return &c
		}
		return x
	}})
	if !ok {
		// resolvePulledDerived only admits call-free, sublink-free
		// expressions, which the exhaustive walker always enumerates.
		panic("pulledDerivedRef: derived output expression is not cloneable")
	}
	return out
}

// pulledDerivedSchemaColumn is the schema entry `SELECT *` gives an output.
func pulledDerivedSchemaColumn(name string, e Expr) SchemaColumn {
	sc := SchemaColumn{Name: name, Type: exprType(e)}
	if cr, ok := e.(*ColumnRef); ok {
		sc.SourceTableIdx = cr.SourceTableIdx
		sc.Domain = catalog.DomainOIDs{Type: cr.DomainTypeOID, Elem: cr.DomainElemOID}
	}
	return sc
}

// pulledDerivedWholeRow is the whole-row reference to a pulled-up derived
// table (`SELECT y FROM (…) y, …`): a row of its outputs.
func pulledDerivedWholeRow(r *pulledDerivedRel, pos, level int) Expr {
	elems := make([]Expr, len(r.cols))
	types := make([]catalog.Type, len(r.cols))
	for i, e := range r.cols {
		elems[i] = pulledDerivedRef(e, pos, level)
		types[i] = exprType(e)
	}
	// No outer join is above a pulled-up table, so its row is never NULL, though
	// an outer join inside it can make every field NULL.
	row := &RowExpr{pos: pos, Elems: elems, Types: types, NotNullElem: -1, FieldNames: r.names, Pulled: true}
	if r.view != nil {
		row.RowTypeOID, row.RowTypeName = r.view.RowTypeOID, r.view.Name
		row.FieldNames = nil // aliases do not rename the fields of a type
		for _, c := range r.view.Columns {
			row.FieldNames = append(row.FieldNames, c.Name)
		}
	}
	return row
}

// pulledDerivedTable is the derived table as a catalog-shaped relation, for
// consumers that take relation column lists (the analyzer's outer scope).
func pulledDerivedTable(r *pulledDerivedRel) *catalog.Table {
	cols := make([]catalog.Column, len(r.names))
	for i, n := range r.names {
		cols[i] = catalog.Column{Name: n, Type: exprType(r.cols[i])}
	}
	t := &catalog.Table{Schema: r.schema, Name: r.alias, Columns: cols}
	if r.view != nil {
		t.RowTypeOID = r.view.RowTypeOID
	}
	return t
}

// addPulledBodyColumnNames widens the name-based needed/output column sets
// (pathindexonlyneed.go) with each pulled body's names: after the pull-up the
// body's relations are the parent's leaves, and their index-only paths must
// cover what the body reads. Over-stating is the safe direction there.
func addPulledBodyColumnNames(ctx *resolveContext) {
	if ctx.neededColsKnown {
		ctx.rtScope.addMarkerNames(ctx.neededCols)
	}
	// The expressions with a placeholder are computed by the scans, read or not.
	unread := !ctx.rtScope.hasPlaceHolders()
	// A LATERAL body reads outputs of those before it: they come later here.
	for _, r := range slices.Backward(ctx.pulledDerived) {
		if ctx.neededColsKnown && !collectPulledColumnNames(r, ctx.neededCols, unread) {
			ctx.neededColsKnown = false
		}
		if ctx.outputColsKnown {
			addPulledOutputNames(r, ctx.outputCols)
			if !collectPulledSublinkNames(r, ctx.outputCols) {
				ctx.outputColsKnown = false
			}
		}
	}
}

// withoutPulledStars is s without `t.*` for a pulled-up subquery t: what that reads
// is added with the names of its body.
func withoutPulledStars(s *parser.SelectStmt, pulled []*pulledDerivedRel) *parser.SelectStmt {
	cp := *s
	cp.Targets = slices.DeleteFunc(slices.Clone(s.Targets), func(t parser.ResTarget) bool {
		star, ok := t.Expr.(*parser.StarExpr)
		return ok && star.Schema == "" && star.Table != "" &&
			slices.ContainsFunc(pulled, func(r *pulledDerivedRel) bool { return r.alias == star.Table })
	})
	return &cp
}

// withoutPulledLateral is s with its pulled-up LATERAL subqueries like others: what they
// read is added with the names of their bodies.
func withoutPulledLateral(s *parser.SelectStmt, pulled []*pulledDerivedRel) *parser.SelectStmt {
	isPulled := func(rv *parser.RangeVar) bool {
		return rv.Lateral && rv.Subquery != nil && slices.ContainsFunc(pulled, func(r *pulledDerivedRel) bool { return r.alias == rv.Alias })
	}
	if !slices.ContainsFunc(s.From, func(rv parser.RangeVar) bool { return isPulled(&rv) }) {
		return s
	}
	cp := *s
	cp.From, cp.FromExprs = slices.Clone(s.From), slices.Clone(s.FromExprs)
	for i := range cp.From {
		cp.From[i].Lateral = cp.From[i].Lateral && !isPulled(&cp.From[i])
	}
	for i := range cp.FromExprs {
		b := &cp.FromExprs[i].Base
		b.Lateral = b.Lateral && !isPulled(b)
	}
	return &cp
}

// addPulledOutputNames adds the names of the columns that r's outputs read.
func addPulledOutputNames(r *pulledDerivedRel, dst map[string]bool) {
	for _, e := range r.cols {
		walkExprTree(e, func(x Expr) {
			if cr, ok := x.(*ColumnRef); ok {
				dst[cr.Name] = true
				dst[neededUnqualKey(cr.Name)] = true
			}
		})
	}
}

// collectPulledSublinkNames adds the names in the sublinks of r's body and of the
// bodies pulled up into it, which are read above the joins like those of the
// statement (outputColumnNames).
func collectPulledSublinkNames(r *pulledDerivedRel, dst map[string]bool) bool {
	if r.body == nil {
		return true
	}
	names := map[string]bool{}
	if !collectSublinkOuterNames(r.body.Where, names) {
		return false
	}
	for _, t := range r.body.Targets {
		if !collectSublinkOuterNames(t.Expr, names) {
			return false
		}
	}
	for _, it := range r.body.FromExprs {
		for _, jn := range it.Joins {
			if !collectSublinkOuterNames(jn.On, names) {
				return false
			}
		}
	}
	maps.Copy(dst, names)
	for _, in := range r.inner {
		if len(names) > 0 {
			addPulledOutputNames(in, dst)
		}
		if !collectPulledSublinkNames(in, dst) {
			return false
		}
	}
	return true
}

// collectPulledColumnNames collects the names of r's body and of the bodies
// pulled up into it: an output that renames a column of an inner body
// (`SELECT b AS k`) is read by the name k only. If dst has all that is read of r, and
// dropUnread, its other outputs do not count.
func collectPulledColumnNames(r *pulledDerivedRel, dst map[string]bool, dropUnread bool) bool {
	body := r.body
	if dropUnread && !dst[neededUnqualKey(r.alias)] && len(body.Targets) == len(r.names) &&
		!slices.ContainsFunc(body.Targets, func(t parser.ResTarget) bool { _, star := t.Expr.(*parser.StarExpr); return star }) {
		read := *body
		read.Targets = nil
		for i, t := range body.Targets {
			if neededColumnNamedFor(dst, r.alias, r.names[i]) {
				read.Targets = append(read.Targets, t)
			}
		}
		body = &read
	}
	own := map[string]bool{}
	if !collectStmtColumnNames(body, own) {
		return false
	}
	// A name without a table is of the body's own relations, unless a sublink has it.
	var refs []string
	plain := true
	if r.left == nil && !parserExprHasNode(reflect.ValueOf(r.body).Elem(), 1, parserNodeIsSelect) {
		for _, item := range r.body.FromExprs {
			rels := []parser.RangeVar{item.Base}
			for _, j := range item.Joins {
				rels = append(rels, j.Right)
			}
			for _, rv := range rels {
				ref := rv.Alias
				if ref == "" {
					ref = rv.Name
				}
				if refs = append(refs, ref); ref == "" || rv.InParentheses() {
					plain = false
				}
			}
		}
	}
	for name := range own {
		col, unqualified := strings.CutPrefix(name, neededUnqualKey(""))
		if !unqualified || !plain || len(refs) == 0 {
			dst[name] = true
			continue
		}
		for _, ref := range refs {
			dst[neededQualKey(ref, col)] = true
		}
	}
	for _, in := range slices.Backward(r.inner) {
		if !collectPulledColumnNames(in, dst, dropUnread) {
			return false
		}
	}
	return true
}

// ordinalThroughStarTargets resolves a 1-based ORDER BY position that lands
// inside a star target: it walks the target list, expanding each star against
// ctx, and returns the expanded expression at that output position. ok=false
// when the position is not inside a star (the caller's substitution already
// handles plain targets) or an expansion fails.
func ordinalThroughStarTargets(pos int, targets []parser.ResTarget, ctx *resolveContext) (Expr, bool) {
	if pos < 1 {
		return nil, false
	}
	n := 0
	for _, t := range targets {
		star, isStar := t.Expr.(*parser.StarExpr)
		if !isStar {
			n++
			if n == pos {
				return nil, false
			}
			continue
		}
		exprs, _, err := expandStarTarget(star, ctx)
		if err != nil {
			return nil, false
		}
		if pos <= n+len(exprs) {
			return exprs[pos-n-1], true
		}
		n += len(exprs)
	}
	return nil, false
}

// lowerLateralRefs is pullup_replace_vars' varlevelsup adjustment for a
// pulled-up LATERAL body (M0146-0028h): the body was resolved one scope below
// its left-hand FROM items, so a level-1 outer reference names one of them —
// in the parent's own coordinates — and becomes a plain column, and a deeper
// one moves one level up. A sublink inside would carry its own levels; the
// caller has declined those bodies, and one found here declines too.
func lowerLateralRefs(e Expr) (Expr, bool) {
	good := true
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		if len(ExprSubplans(n)) > 0 {
			good = false
			return n
		}
		o, isOuter := n.(*OuterColumnRef)
		if !isOuter {
			return n
		}
		if o.Level == 1 {
			return &ColumnRef{pos: o.pos, Index: o.Index, Name: o.Name, Type: o.Type, SourceTableIdx: o.SourceTableIdx, DomainTypeOID: o.DomainTypeOID, DomainElemOID: o.DomainElemOID}
		}
		c := *o
		c.Level--
		return &c
	}})
	if !ok || !good {
		return nil, false
	}
	return out, true
}
