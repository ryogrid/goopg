package optimizer

import (
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Subqueries and views that are operands of a join chain with outer joins
// (pull_up_simple_subquery below an outer join). The joins of the body take the
// place of the operand, after reduce_outer_joins has run over the item as written.
//
// Only bodies whose outputs are plain columns are taken: such a column is NULL
// where its relation is, so that no PlaceHolderVar is needed. For the same reason
// the row of a subquery on a nullable side is not taken.
//
// PostgreSQL keeps the WHERE clause of the body in a FromExpr below the join. Here
// it becomes a part of the condition of the lowest join above it for which that
// means the same (operandAt), or of the scan below a FULL JOIN.

// chainLeaf is a relation of a pulled body. In the chain it has a name that no
// other relation has, because the conditions of the chain are resolved with all its
// relations in view.
type chainLeaf struct {
	rv   parser.RangeVar // as written
	cat  catalog.Catalog // for the names in rv
	view *catalog.Table  // the innermost view it is in
	// quals are the conditions that are checked by its scan.
	quals []parser.Expr
}

func (s *rtableScope) chainLeaf(rv parser.RangeVar) *chainLeaf {
	if s == nil || rv.Alias == "" {
		return nil
	}
	return s.chain[rv.Alias]
}

// planFromLeaf is planScanRangeVar for an operand of a chain.
func planFromLeaf(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, rangeBinding, error) {
	leaf := scope.chainLeaf(rv)
	if leaf == nil {
		return planScanRangeVar(rv, cat, sourceIdx, lateralCtx, ps, scope)
	}
	if leaf.view != nil {
		defer setViewOwner(cat, leaf.view)()
	}
	n, b, err := planScanRangeVar(leaf.rv, leaf.cat, sourceIdx, nil, ps, scope)
	if err != nil {
		return nil, b, err
	}
	if leaf.view != nil && !(leaf.view.SecurityInvokerSet && leaf.view.SecurityInvoker) {
		tagViewOwnerScans(n, leaf.view.Owner)
	}
	b.alias = rv.Alias
	if len(leaf.quals) > 0 {
		ctx := newResolveContext([]rangeBinding{b}, n.Output(), ps)
		ctx.cat, ctx.rtScope = leaf.cat, scope
		q, err := resolveExpr(andParserConjuncts(leaf.quals), ctx)
		if err == nil {
			err = coerceToBoolean(leaf.cat, &q, "WHERE")
		}
		if err == nil {
			q, err = expandVirtual(q, ctx.bindings, func(*rangeBinding) bool { return true }, leaf.cat)
		}
		if err == nil {
			q, err = foldQualConstants(q, leaf.cat)
		}
		if err != nil {
			return nil, b, err
		}
		n = &Filter{pos: rv.Pos(), Child: n, Predicate: q, LeafLocal: true, onQual: true}
	}
	return n, b, nil
}

// innermostView is the innermost view that has c, if any.
func (c *derivedPullupCandidate) innermostView() *catalog.Table {
	for ; c != nil; c = c.parent {
		if c.view != nil {
			return c.view
		}
	}
	return nil
}

// chainRel is a relation that the conditions of a chain can name.
type chainRel struct {
	alias string
	names []string // nil if not known
	// cols are the columns of a pulled subquery in the relations of its body.
	cols []*parser.ColumnRef
	// inner marks a relation of a pulled body.
	inner bool
}

// chainPullup pulls up the operands of the join chain of one FROM item.
type chainPullup struct {
	// query is the query that has the FROM item.
	query  *parser.SelectStmt
	leaves map[string]*chainLeaf
	cands  []*derivedPullupCandidate
	// added are the conditions of bodies, by the join that gets them.
	added []chainQual
	next  int
	// usedTests are the conditions above that the second reduceOuterJoins has used up.
	usedTests []parser.Expr
}

type chainQual struct {
	join *parser.JoinExpr
	cond parser.Expr
}

// whereTo is where the WHERE clause of an operand goes.
type whereTo struct {
	join     *parser.JoinExpr // nil for the WHERE clause of the query
	nullable bool             // an outer join can replace the operand by NULLs
	none     bool             // there is no place
	full     bool             // it is on a side of a FULL JOIN
}

// operandAt tells for the operand pos of a chain where its WHERE clause goes; above
// is the same for the whole chain. An inner join takes it, and so does the lowest
// join that can replace the operand by NULLs, since a row that does not fulfil the
// condition is then without a partner.
func operandAt(joins []*parser.JoinExpr, pos int, above whereTo) whereTo {
	out := above
	found := false
	for i := max(pos-1, 0); i < len(joins); i++ {
		j, right := joins[i], pos == i+1
		var nulls, kept bool
		switch j.Type {
		case parser.JoinInner, parser.JoinCross:
			kept = true
		case parser.JoinLeft, parser.JoinAnti:
			nulls = right
		case parser.JoinRight:
			nulls = !right
		case parser.JoinFull:
			nulls = true
		}
		if (kept || nulls) && !found {
			out.join, out.none, found = j, j.Type == parser.JoinFull, true
		}
		out.nullable = out.nullable || nulls
		out.full = out.full || j.Type == parser.JoinFull
	}
	return out
}

// pullUpChain replaces the operands of item, a FROM item of query, that can be
// pulled up. where is the condition above the item, owner the pulled body that has
// it, if any, and cat is for its names. It returns the positions of the operands too.
func pullUpChain(item parser.FromExpr, query *parser.SelectStmt, where parser.Expr, owner *derivedPullupCandidate, cat catalog.Catalog, next int) (parser.FromExpr, *chainPullup, []int) {
	if len(item.Joins) == 0 {
		return item, nil, nil
	}
	p := &chainPullup{query: query, leaves: map[string]*chainLeaf{}, next: next}
	out, rels, pulled, ok := p.chain(item, owner, cat, whereTo{}, false)
	if !ok || len(p.cands) == 0 {
		return item, nil, nil
	}
	// The conditions above reduce the outer joins of the bodies too.
	above := conditionsOn(splitParserConjuncts(where, nil), rels)
	out, anti := reduceOuterJoins(out, above.where(), cat)
	p.usedTests = above.usedTests(anti, cat)
	return out, p, pulled
}

// aboveCondition is a condition above a join as written, and with the names that the
// relations have in the join.
type aboveCondition struct{ written, in parser.Expr }

type aboveConditions []aboveCondition

func conditionsOn(written []parser.Expr, rels []chainRel) (out aboveConditions) {
	for _, c := range written {
		if in, ok := chainCondition(c, rels, nil); ok {
			out = append(out, aboveCondition{c, in})
		}
	}
	return out
}

func (cs aboveConditions) where() parser.Expr {
	in := make([]parser.Expr, len(cs))
	for i, c := range cs {
		in[i] = c.in
	}
	return andParserConjuncts(in)
}

// usedTests are the IS NULL tests of the columns in anti (reduceOuterJoins).
func (cs aboveConditions) usedTests(anti map[string]bool, cat catalog.Catalog) (out []parser.Expr) {
	for _, c := range cs {
		for key := range collectForcedNullColumnKeys(c.in, nil, cat) {
			if anti[key] {
				out = append(out, c.written)
			}
		}
	}
	return out
}

// conditionsAbove are the conditions on the body c in the WHERE clauses of the
// queries above it. s is the statement.
func (c *derivedPullupCandidate) conditionsAbove(s *parser.SelectStmt) aboveConditions {
	rel := chainRel{alias: c.alias, cols: []*parser.ColumnRef{}}
	for i, t := range c.body.Targets {
		name, ok := targetOutputName(t)
		if i < len(c.columns) {
			name, ok = c.columns[i], true
		}
		if !ok {
			return nil
		}
		cr, isColumn := t.Expr.(*parser.ColumnRef)
		if !isColumn {
			name, cr = "", &parser.ColumnRef{}
		}
		rel.names, rel.cols = append(rel.names, name), append(rel.cols, cr)
	}
	rels := []chainRel{rel}
	if c.parent == nil {
		return conditionsOn(splitParserConjuncts(s.Where, nil), rels)
	}
	out := conditionsOn(splitParserConjuncts(c.parent.body.Where, nil), rels)
	for _, up := range c.parent.conditionsAbove(s) {
		if in, ok := chainCondition(up.in, rels, nil); ok {
			out = append(out, aboveCondition{up.written, in})
		}
	}
	return out
}

// chain does the work for the chain item. With inner the chain is that of a pulled
// body. It returns the relations that can be named above.
func (p *chainPullup) chain(item parser.FromExpr, owner *derivedPullupCandidate, cat catalog.Catalog, above whereTo, inner bool) (parser.FromExpr, []chainRel, []int, bool) {
	fail := func() (parser.FromExpr, []chainRel, []int, bool) { return item, nil, nil, false }
	joins := make([]*parser.JoinExpr, len(item.Joins))
	for i, j := range item.Joins {
		if j.Natural || len(j.Using) > 0 || j.UsingAlias != "" {
			return fail() // the merged columns
		}
		joins[i] = &j
	}
	var base parser.FromExpr
	var rels []chainRel
	var pulled []int
	upTo := make([]int, len(joins)) // the relations that the join sees
	for pos := range len(joins) + 1 {
		rv := item.Base
		if pos > 0 {
			rv = joins[pos-1].Right
		}
		at := operandAt(joins, pos, above)
		sub, own, ok := p.operand(rv, owner, cat, at, inner)
		if !ok {
			return fail()
		}
		if len(own) == 1 && own[0].cols != nil {
			pulled = append(pulled, pos)
		}
		rels = append(rels, own...)
		if pos == 0 {
			base = sub
			continue
		}
		upTo[pos-1] = len(rels)
		joins[pos-1].Right = sub.Base
		if len(sub.Joins) > 0 {
			joins[pos-1].Right = groupedJoinOf(sub)
		}
	}
	for i, j := range joins {
		if j.On == nil {
			continue
		}
		on, ok := chainCondition(j.On, rels[:upTo[i]], cat)
		if !ok {
			return fail()
		}
		j.On = on
	}
	out := parser.FromExpr{Base: base.Base, Joins: slices.Clone(base.Joins)}
	for _, j := range joins {
		for _, q := range p.added {
			if q.join != j {
				continue
			}
			if j.On == nil {
				j.Type, j.On = parser.JoinInner, q.cond
			} else {
				j.On = parser.NewBinaryOp(q.cond.Pos(), parser.OpAnd, q.cond, j.On)
			}
		}
		out.Joins = append(out.Joins, *j)
	}
	return out, rels, pulled, true
}

// relationsWritten counts the relations in the FROM list of s, in its subqueries and
// in the sublinks of their WHERE clauses.
func relationsWritten(s *parser.SelectStmt) int {
	n := 0
	item := func(rv parser.RangeVar) {
		if rv.Subquery != nil {
			n += relationsWritten(rv.Subquery)
		} else {
			n++
		}
	}
	for _, f := range s.FromExprs {
		item(f.Base)
		for _, j := range f.Joins {
			item(j.Right)
		}
	}
	for _, c := range splitParserConjuncts(s.Where, nil) {
		if not, ok := c.(*parser.UnaryOp); ok {
			c = not.Operand
		}
		switch c := c.(type) {
		case *parser.ExistsExpr:
			n += relationsWritten(c.Subquery)
		case *parser.InExpr:
			if c.Subquery != nil {
				n += relationsWritten(c.Subquery)
			}
		}
	}
	return n
}

func groupedJoinOf(item parser.FromExpr) parser.RangeVar {
	s := &parser.SelectStmt{FromExprs: []parser.FromExpr{item}, From: []parser.RangeVar{item.Base}}
	for _, j := range item.Joins {
		s.From = append(s.From, j.Right)
	}
	return parser.RangeVar{Subquery: s, GroupedJoinUnaliased: true}
}

// operand returns what takes the place of the operand rv, and its relations.
func (p *chainPullup) operand(rv parser.RangeVar, owner *derivedPullupCandidate, cat catalog.Catalog, at whereTo, inner bool) (parser.FromExpr, []chainRel, bool) {
	if group, ok := rv.GroupedJoin(); ok {
		out, rels, _, ok := p.chain(group, owner, cat, at, inner)
		if !ok {
			return parser.FromExpr{}, nil, false
		}
		return parser.FromExpr{Base: groupedJoinOf(out)}, rels, true
	}
	cands, added, next := len(p.cands), len(p.added), p.next
	if out, rel, ok := p.subquery(rv, owner, cat, at, inner); ok {
		return out, []chainRel{rel}, true
	}
	p.cands, p.added, p.next = p.cands[:cands], p.added[:added], next
	rel := chainRel{alias: rv.Alias, names: newQualItem(rv, 0, 0, false, cat).names, inner: inner}
	if rel.alias == "" {
		rel.alias = rv.Name
	}
	if inner {
		name := p.newName(rel.alias)
		p.leaves[name] = &chainLeaf{rv: rv, cat: cat, view: owner.innermostView()}
		for _, c := range rel.names {
			rel.cols = append(rel.cols, &parser.ColumnRef{Table: name, Column: c})
		}
		owner.leaves = append(owner.leaves, name)
		rv = parser.RangeVar{Schema: rv.Schema, Name: rv.Name, Alias: name, Subquery: rv.Subquery, Only: rv.Only}
	}
	return parser.FromExpr{Base: rv}, []chainRel{rel}, true
}

// newName makes a name that nobody can write.
func (p *chainPullup) newName(alias string) string {
	p.next++
	return fmt.Sprintf("\x01%d %s", p.next, alias)
}

// subquery pulls up the operand rv if it is a simple subquery or view.
func (p *chainPullup) subquery(rv parser.RangeVar, owner *derivedPullupCandidate, cat catalog.Catalog, at whereTo, inner bool) (parser.FromExpr, chainRel, bool) {
	fail := func() (parser.FromExpr, chainRel, bool) { return parser.FromExpr{}, chainRel{}, false }
	written := parser.FromExpr{Base: rv}
	src := written
	c := &derivedPullupCandidate{parent: owner, itemLo: -1, itemHi: -1, inChain: true}
	if owner != nil {
		c.depth = owner.depth + 1
	}
	if c.depth > maxDerivedPullupDepth {
		return fail()
	}
	if conv, e, ok := cteAsDerivedItem(written, cat); ok {
		src, c.cte = conv, e
	} else if conv, v, ok := viewAsDerivedItem(written, cat); ok {
		src, c.view = conv, v
		if rv.Alias == "" {
			if c.viewSchema = v.Schema; c.viewSchema == "" {
				c.viewSchema = "public"
			}
		}
	}
	body, ok := simpleDerivedPullupBody(src, cat)
	if !ok || at.none && at.join == nil {
		return fail()
	}
	c.alias, c.columns, c.body = src.Base.Alias, src.Base.Columns, body
	query := p.query
	if owner != nil {
		query = owner.body
	}
	if at.nullable && !inner && namesRowOf(query, c.alias) {
		return fail()
	}
	if parserExprHasNode(reflect.ValueOf(body.Where), 0, parserNodeIsSelect) &&
		(at.full || relationsWritten(p.query) > defaultCollapseLimits().joinCollapseLimit) {
		// The join list of the statement has parts then, and a sublink can only go
		// to the last one (pullUpSublinksIntoJointree).
		return fail()
	}
	if c.view != nil {
		cat = ViewCatalog(cat, c.view)
	}
	from := oneChain(c, cat)
	p.cands = append(p.cands, c)
	out, rels, _, ok := p.chain(from, c, cat, at, true)
	if !ok {
		return fail()
	}
	rel := chainRel{alias: c.alias, inner: inner, cols: []*parser.ColumnRef{}}
	for i, t := range body.Targets {
		cr, isCol := t.Expr.(*parser.ColumnRef)
		if !isCol {
			return fail()
		}
		col, ok := chainColumn(cr, rels)
		if !ok {
			return fail()
		}
		name, ok := targetOutputName(t)
		if i < len(c.columns) {
			name, ok = c.columns[i], true
		}
		if !ok {
			return fail()
		}
		rel.names, rel.cols = append(rel.names, name), append(rel.cols, col)
	}
	if owner != nil && inner {
		owner.leaves = append(owner.leaves, c.leaves...)
	}
	if where := c.where(cat); where == nil {
		c.placed = true
	} else {
		cond, ok := chainCondition(canonicalizeQual(where), rels, cat)
		if !ok {
			return fail()
		}
		if last := len(out.Joins) - 1; last >= 0 && (out.Joins[last].Type == parser.JoinInner || out.Joins[last].Type == parser.JoinCross) {
			j := &out.Joins[last]
			if j.Type = parser.JoinInner; j.On != nil {
				cond = parser.NewBinaryOp(cond.Pos(), parser.OpAnd, j.On, cond)
			}
			j.On, c.placed = cond, true
		} else if at.none {
			// PostgreSQL has it below the FULL JOIN.
			leaf := p.leaves[out.Base.Alias]
			if leaf == nil || last >= 0 {
				return fail()
			}
			leaf.quals, c.placed = append(leaf.quals, cond), true
		} else if at.join != nil {
			p.added, c.placed = append(p.added, chainQual{at.join, cond}), true
		}
	}
	return out, rel, true
}

// oneChain makes one chain of the FROM list of c's body, whose outer joins are
// reduced by its own conditions.
func oneChain(c *derivedPullupCandidate, cat catalog.Catalog) parser.FromExpr {
	var out parser.FromExpr
	for i, it := range c.body.FromExprs {
		it, anti := reduceOuterJoins(it, c.body.Where, cat)
		c.antiForced = mergeSets(c.antiForced, anti)
		if i == 0 {
			out = parser.FromExpr{Base: it.Base, Joins: slices.Clone(it.Joins)}
			continue
		}
		right := it.Base
		if len(it.Joins) > 0 {
			right = groupedJoinOf(it)
		}
		out.Joins = append(out.Joins, parser.JoinExpr{Type: parser.JoinCross, Right: right})
	}
	return out
}

// chainCondition is e with the names that the relations have in the chain. Without a
// cat it takes no sublinks.
func chainCondition(e parser.Expr, rels []chainRel, cat catalog.Catalog) (parser.Expr, bool) {
	own, ok := ownColumnRefs(e, cat)
	if !ok {
		return nil, false
	}
	done := map[*parser.ColumnRef]bool{}
	out, ok := substituteParserColumns(e, func(cr *parser.ColumnRef) (parser.Expr, bool) {
		if own != nil && !own[cr] {
			return cr, true
		}
		done[cr] = true
		return chainColumn(cr, rels)
	})
	return out, ok && (own == nil || len(done) == len(own))
}

// ownColumnRefs are the references of e, which has sublinks, to columns of its own
// query. nil means all, and false that they are not known.
func ownColumnRefs(e parser.Expr, cat catalog.Catalog) (map[*parser.ColumnRef]bool, bool) {
	if !parserExprHasNode(reflect.ValueOf(e), 0, parserNodeIsSelect) {
		return nil, true
	}
	if cat == nil {
		return nil, false
	}
	own, known := map[*parser.ColumnRef]bool{}, true
	w := &aggWalker{cat: cat}
	w.column = func(cr *parser.ColumnRef) {
		if w.level(cr) == len(w.scopes) {
			own[cr] = true
		}
		known = known && !slices.ContainsFunc(w.scopes, func(s *aggScope) bool { return s.unknown })
	}
	w.bareStar = func() { known = known && len(w.scopes) > 0 }
	return own, w.walk(reflect.ValueOf(e)) == nil && known
}

// chainColumn finds the one relation of rels that has the column cr.
func chainColumn(cr *parser.ColumnRef, rels []chainRel) (*parser.ColumnRef, bool) {
	var found *parser.ColumnRef
	for _, r := range rels {
		if cr.Schema != "" {
			return nil, false
		}
		if cr.Table != "" && cr.Table != r.alias {
			continue
		}
		if r.names == nil {
			return nil, false
		}
		at := slices.Index(r.names, cr.Column)
		if at < 0 {
			if cr.Table != "" && r.cols == nil && !r.inner && found == nil {
				found = cr // a system column
			}
			continue
		}
		if found != nil || slices.Contains(r.names[at+1:], cr.Column) {
			return nil, false
		}
		if r.cols == nil {
			found = parser.NewColumnRef(cr.Pos(), []string{r.alias, cr.Column})
		} else {
			found = parser.NewColumnRef(cr.Pos(), []string{r.cols[at].Table, r.cols[at].Column})
		}
	}
	return found, found != nil && found.Column != "" && found.Column != "*"
}

// namesRowOf reports whether s may use the row of the relation alias as a value.
func namesRowOf(s *parser.SelectStmt, alias string) bool {
	cp := *s
	cp.Targets = slices.DeleteFunc(slices.Clone(s.Targets), func(t parser.ResTarget) bool {
		_, star := t.Expr.(*parser.StarExpr)
		return star
	})
	return parserExprHasNode(reflect.ValueOf(&cp), 0, func(x any) bool {
		switch x := x.(type) {
		case *parser.ColumnRef:
			return x.Table == "" && x.Column == alias || x.Table == alias && x.Column == "*"
		case *parser.StarExpr:
			return x.Table == alias
		}
		return false
	})
}

// admitsChainPullup is what the statement itself must fulfil.
func admitsChainPullup(s *parser.SelectStmt, cat catalog.Catalog) bool {
	st := planStateOf(cat)
	return st != nil && st.lock.inherited.strength == 0 && !st.lock.marks && len(st.lock.clauses) == 0 &&
		len(s.Locking) == 0 && changeOf(cat, s) == nil && parentFromAdmitsDerivedPullup(s)
}

// bindChain hides the relations of the pulled bodies among bindings, those of the
// FROM item, and notes for each body where they are. The first binding is number
// first of the statement.
func (p *chainPullup) bindChain(bindings []rangeBinding, first int) {
	at := map[string]int{}
	for i := range bindings {
		if _, ok := p.leaves[bindings[i].alias]; ok {
			at[bindings[i].alias] = first + i
			bindings[i].pulledHidden = true
		}
	}
	for _, c := range p.cands {
		c.bindLo, c.bindHi = -1, -1
		for _, name := range c.leaves {
			i, ok := at[name]
			if !ok {
				continue
			}
			if c.bindLo < 0 || i < c.bindLo {
				c.bindLo = i
			}
			c.bindHi = max(c.bindHi, i+1)
		}
	}
}

// writtenAlias gives a relation in a chain its own name again.
func (s *rtableScope) writtenAlias(b *rangeBinding) {
	if s == nil {
		return
	}
	if leaf := s.chain[b.alias]; leaf != nil {
		b.alias, b.chainName = leaf.rv.Alias, b.alias
	}
}

// addChain makes the relations of p known to the planning of its chain.
func (s *rtableScope) addChain(p *chainPullup) {
	if s.chain == nil {
		s.chain = map[string]*chainLeaf{}
	}
	maps.Copy(s.chain, p.leaves)
	s.chainNames = p.next
}

// mayPullUpChain reports whether one of items, what the FROM list of s is planned
// as, has an operand that pullUpChain can take.
func mayPullUpChain(s *parser.SelectStmt, items []parser.FromExpr, scope *rtableScope, cat catalog.Catalog) bool {
	return scope != nil && slices.ContainsFunc(items, func(it parser.FromExpr) bool { return len(it.Joins) > 0 }) &&
		admitsChainPullup(s, cat)
}
