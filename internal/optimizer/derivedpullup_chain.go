package optimizer

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Subqueries and views that are operands of a join chain with outer joins
// (pull_up_simple_subquery below an outer join). The joins of the body take the
// place of the operand, after reduce_outer_joins has run over the item as written.
//
// An output that is not NULL by itself in a row that an outer join has filled with
// NULLs, such as a constant, is a PlaceHolder above that join (placeHolder). The row of
// a subquery on a nullable side is not taken.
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
	body *derivedPullupCandidate
	// quals are the conditions that are checked by its scan.
	quals []parser.Expr
	// marks says that its tableoid is needed to see whether there is a row.
	marks bool
	// plain is its table if a column can be better than tableoid as a marker.
	plain *catalog.Table
}

// rowMarker is a column that is not NULL in each row of a relation: a column of the
// table that is NOT NULL or that the nulling join compares, or tableoid.
type rowMarker struct{ table, column string }

const tableoidColumn = "tableoid"

// markerOf is the marker of the relation name of a chain, the one that body reads as
// item. A scan that returns tableoid has no paths of its indexes, so a column is
// better. A foreign table or a child of a table can have NULL in one that is NOT NULL.
func markerOf(name string, item *qualItem, body *parser.SelectStmt, cat catalog.Catalog) rowMarker {
	out, tbl := rowMarker{name, tableoidColumn}, item.table
	if !plainForMarker(item, cat) {
		return out
	}
	for _, c := range tbl.Columns {
		if !c.NotNull || c.Dropped || c.GeneratedVirtual || slices.ContainsFunc(tbl.NotNullConstraints, func(n catalog.NamedNotNullConstraint) bool {
			return n.ColName == c.Name && n.NotValid
		}) {
			continue
		}
		if parserExprHasNode(reflect.ValueOf(body), 0, func(x any) bool {
			r, ok := x.(*parser.ColumnRef)
			return ok && r.Column == c.Name && (r.Table == "" || r.Table == item.alias)
		}) {
			out.column = c.Name
			return out // it is read anyway
		}
		if out.column == tableoidColumn {
			out.column = c.Name
		}
	}
	return out
}

func plainForMarker(item *qualItem, cat catalog.Catalog) bool {
	tbl := item.table
	return tbl.ForeignServerName == "" && len(tbl.PartitionKey) == 0 && len(item.rv.Columns) == 0 && !hasInheritanceChildren(cat, tbl)
}

// markedBy replaces tableoid as a marker of rel by a column that on, the condition of
// the LEFT or RIGHT JOIN that can replace rel by NULLs, compares by a strict operator:
// the column is not NULL in a row that has a partner.
func (p *chainPullup) markedBy(rel *chainRel, on parser.Expr, cat catalog.Catalog) {
	for i, m := range rel.markers {
		tbl := p.leaves[m.table].plain
		if tbl == nil || m.column != tableoidColumn {
			continue
		}
		strict := collectNonNullableColumnKeys(on, map[string]*catalog.Table{m.table: tbl}, cat)
		for _, c := range tbl.Columns {
			// IS NOT NULL of a row looks at its columns.
			if t := c.Type; strict[makeColKey(m.table, c.Name)] && !c.Dropped && !c.GeneratedVirtual && !t.IsArray && (isMachineIntTypeName(t.Name) || isHashSafeTypeName(t.Name)) {
				rel.markers = slices.Clone(rel.markers)
				rel.markers[i].column = c.Name
				break
			}
		}
	}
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
	st := mustPlanState(cat)
	lock := st.lock
	st.lock = leaf.body.lockIn(lock)
	scope.marks = leaf.marks
	n, b, err := planScanRangeVar(leaf.rv, leaf.cat, sourceIdx, nil, ps, scope)
	scope.marks = false
	b.pulledLock = st.lock.inherited
	st.lock = lock
	if fs, ok := n.(*ForeignScan); ok && leaf.marks {
		fs.marker = fs.TableoidColumn && !scope.tableoidWants(leaf.rv.Alias, leaf.rv.Name)
	}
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
			q, err = foldWhere(q, leaf.cat)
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
	// cols are the outputs of a pulled subquery over the relations of its body; nil
	// for one that the query does not read and that would need a PlaceHolderVar.
	cols []parser.Expr
	// holds has the outputs that are not NULL where the relations are.
	holds []bool
	// markers are the tables of the body that have a row wherever the body has one.
	markers []rowMarker
	// cand is the pulled subquery.
	cand *derivedPullupCandidate
	// full says that it is for the condition of a FULL JOIN (forFullJoin).
	full bool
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
	held     bool             // an outer join inside the LATERAL subquery above needs it
}

// outerNames are what a LATERAL subquery can name besides its own relations: the
// operands on the left of join.
type outerNames struct {
	rels []chainRel
	join *parser.JoinExpr
	held bool // a condition in the subquery cannot go above join
	// outside says that these are the items of the statement on the left of the LATERAL
	// one that the chain is in: no join of the chain has their columns.
	outside bool
}

// leftOf are the names that the item of the statement can refer to, a LATERAL one,
// whose relations follow bindings.
func leftOf(bindings []rangeBinding, cands []*derivedPullupCandidate) []outerNames {
	left := outerNames{outside: true}
	for _, b := range bindings {
		if b.pulledHidden || b.table == nil {
			continue
		}
		rel := chainRel{alias: b.alias, names: []string{}}
		if rel.alias == "" {
			rel.alias = b.table.Name
		}
		for _, c := range b.table.Columns {
			if !c.Dropped {
				rel.names = append(rel.names, c.Name)
			}
		}
		left.rels = append(left.rels, rel)
	}
	for _, c := range cands {
		if c.parent != nil || c.bindHi <= 0 || c.bindHi > len(bindings) {
			continue
		}
		rel := chainRel{alias: c.alias}
		for i, t := range c.body.Targets {
			name, ok := targetOutputName(t)
			if i < len(c.columns) {
				name, ok = c.columns[i], true
			}
			if !ok {
				rel.names = nil // not known
				break
			}
			rel.names = append(rel.names, name)
		}
		left.rels = append(left.rels, rel)
	}
	return []outerNames{left}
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
		out.nullable, out.held = out.nullable || nulls, out.held || nulls
		out.full = out.full || j.Type == parser.JoinFull
	}
	return out
}

// pullUpChain replaces the operands of item, a FROM item of query, that can be
// pulled up. where is the condition above the item, owner the pulled body that has
// it, if any, and cat is for its names. It returns the positions of the operands too.
func pullUpChain(item parser.FromExpr, query *parser.SelectStmt, where parser.Expr, owner *derivedPullupCandidate, up []outerNames, cat catalog.Catalog, next int) (parser.FromExpr, *chainPullup, []int) {
	if len(item.Joins) == 0 {
		return item, nil, nil
	}
	p := &chainPullup{query: query, leaves: map[string]*chainLeaf{}, next: next}
	out, rels, pulled, ok := p.chain(item, owner, cat, whereTo{}, false, up)
	if !ok || len(p.cands) == 0 {
		return item, nil, nil
	}
	// The conditions above reduce the outer joins of the bodies too.
	above := conditionsOn(splitParserConjuncts(where, nil), rels)
	out, anti := reduceOuterJoins(out, above.where(), cat)
	p.usedTests = above.usedTests(anti, cat)
	for _, c := range p.cands {
		for _, h := range c.holders {
			for _, m := range h.used() {
				p.leaves[m.table].marks = p.leaves[m.table].marks || m.column == tableoidColumn
			}
		}
	}
	return out, p, pulled
}

// aboveCondition is a condition above a join as written, and with the names that the
// relations have in the join.
type aboveCondition struct{ written, in parser.Expr }

type aboveConditions []aboveCondition

// conditionsOn are those of written that can be said with the names that rels have in
// the join. A column of another relation gets a name that is not in the join.
func conditionsOn(written []parser.Expr, rels []chainRel) (out aboveConditions) {
	for _, c := range written {
		test := c
		if in, ok := c.(*parser.InExpr); ok && equalsBody(in) {
			// It is true only where its left side is not NULL.
			test = parser.NewIsNullExpr(in.Pos(), in.Operand, true)
		}
		if parserExprHasNode(reflect.ValueOf(test), 0, parserNodeIsSelect) {
			continue
		}
		if in, ok := substituteParserColumns(test, func(cr *parser.ColumnRef) (parser.Expr, bool) {
			if cr.Schema != "" || names(cr, rels) {
				return chainColumn(cr, rels)
			}
			return parser.NewColumnRef(cr.Pos(), []string{"\x00" + cr.Table, cr.Column}), true
		}); ok {
			out = append(out, aboveCondition{c, in})
		}
	}
	return out
}

// equalsBody reports `x IN (SELECT ...)`, which compares by =.
func equalsBody(in *parser.InExpr) bool {
	return in.Subquery != nil && !in.Negated && !in.NotEqualAny && !in.AllOp && (in.AnyOp == parser.OpUnknown || in.AnyOp == parser.OpEq)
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
// queries above it. s is the statement, and onQuals are the conditions of its inner
// joins.
func (c *derivedPullupCandidate) conditionsAbove(s *parser.SelectStmt, onQuals []parser.Expr) aboveConditions {
	rel, ok := bodyRel(c.alias, c.columns, c.body)
	if !ok {
		return nil
	}
	rels := []chainRel{rel}
	if c.parent == nil {
		written := splitParserConjuncts(s.Where, nil)
		for _, on := range onQuals {
			for _, q := range splitParserConjuncts(on, nil) {
				// An anti join uses up an IS NULL test, which would have to be removed.
				if len(collectForcedNullColumnKeys(q, nil, nil)) == 0 {
					written = append(slices.Clip(written), q)
				}
			}
		}
		return conditionsOn(written, rels)
	}
	out := conditionsOn(splitParserConjuncts(c.parent.body.Where, nil), rels)
	for _, up := range c.parent.conditionsAbove(s, onQuals) {
		for _, in := range conditionsOn([]parser.Expr{up.in}, rels) {
			out = append(out, aboveCondition{up.written, in.in})
		}
	}
	return out
}

// bodyRel is the subquery body with the name alias, for conditions on its outputs.
func bodyRel(alias string, columns []string, body *parser.SelectStmt) (chainRel, bool) {
	rel := chainRel{alias: alias, cols: []parser.Expr{}}
	for i, t := range body.Targets {
		name, ok := targetOutputName(t)
		if i < len(columns) {
			name, ok = columns[i], true
		}
		if !ok {
			return rel, false
		}
		rel.names, rel.cols = append(rel.names, name), append(rel.cols, t.Expr)
	}
	return rel, true
}

// chain does the work for the chain item. With inner the chain is that of a pulled
// body, and up is what can be named in it besides its relations. It returns the
// relations that can be named above.
func (p *chainPullup) chain(item parser.FromExpr, owner *derivedPullupCandidate, cat catalog.Catalog, above whereTo, inner bool, up []outerNames) (parser.FromExpr, []chainRel, []int, bool) {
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
	nullsAt := []int{}              // the lowest join that can replace the relation by NULLs
	for pos := range len(joins) + 1 {
		rv := item.Base
		if pos > 0 {
			rv = joins[pos-1].Right
		}
		at := operandAt(joins, pos, above)
		scopes := up
		if rv.Lateral {
			if rv.Subquery == nil || joins[pos-1].Type == parser.JoinRight || joins[pos-1].Type == parser.JoinFull {
				return fail()
			}
			left := outerNames{join: joins[pos-1], held: at.held || joins[pos-1].Type == parser.JoinLeft}
			for r, rel := range rels {
				if nullsAt[r] < pos-1 {
					rel.cols, rel.holds = slices.Clone(rel.cols), slices.Clone(rel.holds)
					p.nullable(&rel)
				}
				left.rels = append(left.rels, rel)
			}
			scopes, at.held = append([]outerNames{left}, up...), false
		}
		sub, own, ok := p.operand(rv, owner, cat, at, inner, scopes)
		if !ok {
			return fail()
		}
		if len(own) == 1 && own[0].cols != nil {
			pulled = append(pulled, pos)
		}
		rels = append(rels, own...)
		for range own {
			nullsAt = append(nullsAt, nullingJoin(joins, pos))
		}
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
		// The condition of the nulling join itself reads the values as they are.
		for r := range rels[:upTo[i]] {
			if nullsAt[r] < i {
				p.nullable(&rels[r])
				nullsAt[r] = len(joins)
			}
		}
		if j.On == nil {
			continue
		}
		seen := rels[:upTo[i]]
		if j.Type == parser.JoinFull {
			seen = forFullJoin(seen)
		}
		on, ok := chainCondition(j.On, seen, cat)
		if !ok && len(up) > 0 && (j.Type == parser.JoinInner || j.Type == parser.JoinCross) {
			on, ok = p.placeLateral(splitParserConjuncts(j.On, nil), seen, up, cat, operandAt(joins, i+1, above))
		}
		if !ok {
			return fail()
		}
		if j.On = on; on == nil {
			j.Type = parser.JoinCross
		}
		if j.Type == parser.JoinLeft || j.Type == parser.JoinRight {
			for r := range seen {
				if nullsAt[r] == i {
					p.markedBy(&rels[r], on, cat)
				}
			}
		}
	}
	for r := range rels {
		if nullsAt[r] < len(joins) {
			p.nullable(&rels[r])
		}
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

// nullingJoin is the lowest of joins that can replace the operand pos by NULLs, or
// their number.
func nullingJoin(joins []*parser.JoinExpr, pos int) int {
	for i := max(pos-1, 0); i < len(joins); i++ {
		if operandAt(joins[i:i+1], min(max(pos-i, 0), 1), whereTo{}).nullable {
			return i
		}
	}
	return len(joins)
}

// nullable makes the outputs of rel those above an outer join that can replace it by
// NULLs.
func (p *chainPullup) nullable(rel *chainRel) {
	for i, holds := range rel.holds {
		if !holds || rel.cols[i] == nil {
			continue
		}
		if rel.holds[i] = false; !rel.cand.holders[i].named {
			rel.cols[i] = nil
			continue
		}
		h := &rel.cand.holders[i]
		h.from, h.marker = tablesIn(rel.cols[i]), rel.marker(i)
		if rel.cand.lateral {
			h.from = slices.DeleteFunc(h.from, func(name string) bool { return !slices.Contains(rel.cand.leaves, name) })
		}
		if len(h.from) == 0 {
			h.from = rel.cand.leaves
		}
		rel.cols[i] = placeHolder(rel.cols[i], h.marker)
	}
	rel.markers = nil
}

// marker is the table whose row tells that there is a row for output i, one that the
// output reads if possible.
func (r *chainRel) marker(i int) rowMarker {
	from := tablesIn(r.cols[i])
	return r.markers[max(0, slices.IndexFunc(r.markers, func(m rowMarker) bool { return slices.Contains(from, m.table) }))]
}

// outputHolder tells about an output of a pulled subquery that is a PlaceHolder above
// an outer join.
type outputHolder struct {
	marker rowMarker // tells whether there is a row, without a table if it is none
	from   []string  // the relations that it is computed from, ph_eval_at
	named  bool      // in the query
	read   bool      // there above the join
	full   rowMarker // marker for the condition of a FULL JOIN that reads it
}

// used are the markers that the query reads.
func (h outputHolder) used() (out []rowMarker) {
	if h.marker.table != "" && h.read {
		out = append(out, h.marker)
	}
	if h.full.table != "" {
		out = append(out, h.full)
	}
	return out
}

// placeHolder is the output e of a subquery above an outer join that can replace it
// by NULL, a PlaceHolderVar. marker is of a table that has a row if the subquery has one.
func placeHolder(e parser.Expr, marker rowMarker) parser.Expr {
	c := parser.NewCaseExpr(e.Pos(), nil, []parser.CaseWhen{{
		When: parser.NewIsNullExpr(e.Pos(), parser.NewColumnRef(e.Pos(), []string{marker.table, marker.column}), true),
		Then: e,
	}}, nil)
	c.PlaceHolder = true
	return c
}

// forFullJoin is rels for the condition of a FULL JOIN. That has to compare the two
// sides, so an output that reads no column is made one of its subquery there. With
// REPLACE_WRAP_VARFREE PostgreSQL does the same with all that are not strict.
func forFullJoin(rels []chainRel) []chainRel {
	out := slices.Clone(rels)
	for r := range out {
		cols := slices.Clone(out[r].cols)
		for i, holds := range out[r].holds {
			if holds && cols[i] != nil && out[r].markers != nil {
				cols[i] = placeHolder(cols[i], out[r].marker(i))
			}
		}
		out[r].cols, out[r].full = cols, true
	}
	return out
}

func (r *chainRel) holder(at int) *outputHolder {
	if r.cand == nil {
		return nil
	}
	return &r.cand.holders[at]
}

// tablesIn are the relations whose columns e reads, without the markers.
func tablesIn(e parser.Expr) (out []string) {
	var marker parser.Expr
	parserExprHasNode(reflect.ValueOf(e), 0, func(x any) bool {
		switch c := x.(type) {
		case *parser.CaseExpr:
			if c.PlaceHolder {
				marker = c.Whens[0].When.(*parser.IsNullExpr).Operand
			}
		case *parser.ColumnRef:
			if parser.Expr(c) != marker && !slices.Contains(out, c.Table) {
				out = append(out, c.Table)
			}
		}
		return false
	})
	return out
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
func (p *chainPullup) operand(rv parser.RangeVar, owner *derivedPullupCandidate, cat catalog.Catalog, at whereTo, inner bool, up []outerNames) (parser.FromExpr, []chainRel, bool) {
	if group, ok := rv.GroupedJoin(); ok {
		out, rels, _, ok := p.chain(group, owner, cat, at, inner, up)
		if !ok {
			return parser.FromExpr{}, nil, false
		}
		return parser.FromExpr{Base: groupedJoinOf(out)}, rels, true
	}
	cands, added, next := len(p.cands), len(p.added), p.next
	if out, rel, ok := p.subquery(rv, owner, cat, at, inner, up); ok {
		return out, []chainRel{rel}, true
	} else if len(up) > 0 && !up[0].outside && rv.Subquery != nil && !readsNothingOutside(rv.Subquery, cat) {
		return parser.FromExpr{}, nil, false // the names in it would be wrong
	}
	p.cands, p.added, p.next = p.cands[:cands], p.added[:added], next
	item := newQualItem(rv, 0, 0, false, cat)
	rel := chainRel{alias: rv.Alias, names: item.names, inner: inner}
	if rel.alias == "" {
		rel.alias = rv.Name
	}
	if inner {
		name := p.newName(rel.alias)
		p.leaves[name] = &chainLeaf{rv: rv, cat: cat, view: owner.innermostView(), body: owner}
		for _, c := range rel.names {
			rel.cols = append(rel.cols, &parser.ColumnRef{Table: name, Column: c})
		}
		if item.table != nil && item.table.View == nil && !item.table.Virtual {
			rel.markers = []rowMarker{markerOf(name, item, owner.body, cat)}
			if plainForMarker(item, cat) {
				p.leaves[name].plain = item.table
			}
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
func (p *chainPullup) subquery(rv parser.RangeVar, owner *derivedPullupCandidate, cat catalog.Catalog, at whereTo, inner bool, up []outerNames) (parser.FromExpr, chainRel, bool) {
	fail := func() (parser.FromExpr, chainRel, bool) { return parser.FromExpr{}, chainRel{}, false }
	rv.Lateral = false // up has what it can name
	written := parser.FromExpr{Base: rv}
	src := written
	c := &derivedPullupCandidate{parent: owner, itemLo: -1, itemHi: -1, inChain: true, lateral: len(up) > 0}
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
	if c.cte != nil || c.view != nil {
		up, c.lateral = nil, false // parsed alone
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
		(at.full || relationsWritten(p.query) > collapseLimitsOf(mustPlanState(cat).settings).joinCollapseLimit) {
		// The join list of the statement has parts then, and a sublink can only go
		// to the last one (pullUpSublinksIntoJointree).
		return fail()
	}
	if c.view != nil {
		cat = ViewCatalog(cat, c.view)
	}
	from := oneChain(c, cat)
	p.cands = append(p.cands, c)
	out, rels, _, ok := p.chain(from, c, cat, at, true, up)
	if !ok {
		return fail()
	}
	rel := chainRel{alias: c.alias, inner: inner, cols: []parser.Expr{}, cand: c}
	for _, r := range rels {
		rel.markers = append(rel.markers, r.markers...)
	}
	tables := buildTableMap(body.FromExprs, cat)
	for i, t := range body.Targets {
		out, ok := asTypedOutput(t.Expr)
		if !ok {
			return fail()
		}
		col, depth, ok := lateralCondition(out, rels, nil, up)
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
		holds := !onlyStrict(t.Expr, tables, cat) || !readsNullable(t.Expr, rels, up)
		h := outputHolder{named: at.nullable && holds && readsOutput(query, body, c.alias, name, true)}
		if h.named && (rel.markers == nil || depth > 0 && up[depth-1].outside) {
			return fail()
		}
		h.read = h.named && readsOutput(query, body, c.alias, name, false)
		rel.names, rel.cols, rel.holds = append(rel.names, name), append(rel.cols, col), append(rel.holds, holds)
		c.holders = append(c.holders, h)
	}
	if owner != nil && inner {
		owner.leaves = append(owner.leaves, c.leaves...)
	}
	if where := c.where(cat); where == nil {
		c.placed = true
	} else {
		cond, ok := chainCondition(canonicalizeQual(where), rels, cat)
		if !ok && len(up) == 1 && up[0].outside && !at.nullable && !at.none && !at.held && !parserExprHasNode(reflect.ValueOf(where), 0, parserNodeIsSelect) {
			// It goes to the WHERE clause of the statement, which has all relations.
			_, _, ok := lateralCondition(canonicalizeQual(where), rels, cat, up)
			return out, rel, ok
		}
		if !ok && len(up) > 0 {
			cond, ok = p.placeLateral(splitParserConjuncts(canonicalizeQual(where), nil), rels, up, cat, at)
		}
		if !ok {
			return fail()
		}
		if last := len(out.Joins) - 1; cond == nil {
			c.placed = true
		} else if last >= 0 && (out.Joins[last].Type == parser.JoinInner || out.Joins[last].Type == parser.JoinCross) {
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
	out, _, ok := lateralCondition(e, rels, cat, nil)
	return out, ok
}

// lateralCondition is chainCondition for one that can read what is in up. It returns
// how many of those are up to the outermost that it reads.
func lateralCondition(e parser.Expr, rels []chainRel, cat catalog.Catalog, up []outerNames) (_ parser.Expr, depth int, _ bool) {
	own, ok := ownColumnRefs(e, cat)
	if !ok {
		return nil, 0, false
	}
	done := map[*parser.ColumnRef]bool{}
	out, ok := substituteParserColumns(e, func(cr *parser.ColumnRef) (parser.Expr, bool) {
		if own != nil && !own[cr] {
			return cr, true
		}
		done[cr] = true
		if !names(cr, rels) {
			for i, s := range up {
				if names(cr, s.rels) {
					depth = max(depth, i+1)
					return chainColumn(cr, s.rels)
				}
			}
		}
		return chainColumn(cr, rels)
	})
	return out, depth, ok && (own == nil || len(done) == len(own))
}

// names reports whether cr is a column of one of rels, or could be.
func names(cr *parser.ColumnRef, rels []chainRel) bool {
	return slices.ContainsFunc(rels, func(r chainRel) bool {
		if cr.Table != "" {
			return cr.Table == r.alias
		}
		return r.names == nil || slices.Contains(r.names, cr.Column)
	})
}

// placeLateral puts those of conds, conditions at the place at of a LATERAL subquery,
// that read a relation outside it on the join with that (postponed_oj_qual_list). It
// returns the others, nil if there are none.
func (p *chainPullup) placeLateral(conds []parser.Expr, rels []chainRel, up []outerNames, cat catalog.Catalog, at whereTo) (parser.Expr, bool) {
	var own []parser.Expr
	for _, c := range conds {
		c, depth, ok := lateralCondition(c, rels, cat, up)
		if !ok {
			return nil, false
		}
		if depth == 0 {
			own = append(own, c)
			continue
		}
		if at.held || up[depth-1].outside || slices.ContainsFunc(up[:depth-1], func(s outerNames) bool { return s.held }) {
			return nil, false
		}
		p.added = append(p.added, chainQual{up[depth-1].join, c})
	}
	return andParserConjuncts(own), true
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

// readsNothingOutside reports whether sub is known to have no column of another query.
func readsNothingOutside(sub *parser.SelectStmt, cat catalog.Catalog) bool {
	own, ok := ownColumnRefs(&parser.ExistsExpr{Subquery: sub}, cat)
	return ok && len(own) == 0
}

// chainColumn finds the one relation of rels that has the column cr.
func chainColumn(cr *parser.ColumnRef, rels []chainRel) (parser.Expr, bool) {
	var found parser.Expr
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
			switch out := r.cols[at].(type) {
			case nil:
				return nil, false
			case *parser.ColumnRef:
				found = parser.NewColumnRef(cr.Pos(), []string{out.Table, out.Column})
			default:
				if h := r.holder(at); h != nil && h.marker.table != "" {
					h.read = true
				} else if c, ok := out.(*parser.CaseExpr); h != nil && r.full && r.holds[at] && ok && c.PlaceHolder {
					h.full = r.marker(at)
				}
				own, ok := substituteParserColumns(out, func(c *parser.ColumnRef) (parser.Expr, bool) { return c, true })
				if !ok {
					return nil, false
				}
				found = own
			}
		}
	}
	if c, ok := found.(*parser.ColumnRef); ok && (c.Column == "" || c.Column == "*") {
		return nil, false
	}
	return found, found != nil
}

// asTypedOutput is the output e of a subquery as an expression that means the same
// elsewhere: a literal is text there (resolveTargetListUnknowns).
func asTypedOutput(e parser.Expr) (parser.Expr, bool) {
	switch x := e.(type) {
	case *parser.ParamRef:
		return nil, false
	case *parser.StringConst:
		if x.BitString {
			return e, true
		}
	case *parser.NullConst:
	default:
		return e, true
	}
	return asText(e), true
}

func asText(e parser.Expr) parser.Expr {
	return parser.NewCastExpr(e.Pos(), e, parser.ObjectName{Schema: "pg_catalog", Name: "text"}, nil)
}

// onlyStrict is !contain_nonstrict_functions: e is NULL if one of its columns is.
func onlyStrict(e parser.Expr, tables map[string]*catalog.Table, cat catalog.Catalog) bool {
	all := func(list ...parser.Expr) bool {
		return !slices.ContainsFunc(list, func(e parser.Expr) bool { return !onlyStrict(e, tables, cat) })
	}
	switch x := e.(type) {
	case *parser.ColumnRef, *parser.IntegerConst, *parser.NumericConst, *parser.StringConst, *parser.NullConst, *parser.BooleanConst:
		return true
	case *parser.BinaryOp:
		return isStrictOp(x.Op, x.Left, x.Right, tables, cat) && all(x.Left, x.Right)
	case *parser.UnaryOp:
		name := map[parser.OpCode]string{parser.OpUnaryNeg: "-", parser.OpUnaryPos: "+", parser.OpBitNot: "~"}[x.Op]
		return !catalog.NonStrictUserOperatorNamed(cat, name) && all(x.Operand)
	case *parser.CollateExpr:
		return all(x.Operand)
	case *parser.CastExpr:
		// A domain can refuse NULL, and the function of a user's cast can be not strict.
		if cat == nil || catalog.TypeNameToOID(x.Type.Name) == 0 {
			return false
		}
		_, isDomain := cat.LookupDomain(x.Type.Name)
		return !isDomain && all(x.Operand)
	case *parser.FuncCall:
		return !strings.Contains(x.Name.Name, "_extract_path") && strictFunction(x, cat) && all(x.Args...)
	}
	return false
}

// readsNullable reports whether e reads a column of rels that is NULL where the
// relations are. Those of up are not NULL there.
func readsNullable(e parser.Expr, rels []chainRel, up []outerNames) bool {
	return parserExprHasNode(reflect.ValueOf(e), 0, func(x any) bool {
		c, ok := x.(*parser.ColumnRef)
		if !ok {
			return false
		}
		for _, r := range rels {
			if at := slices.Index(r.names, c.Column); at >= 0 && (c.Table == "" || c.Table == r.alias) {
				return r.holds == nil || !r.holds[at]
			}
		}
		// Else it is a system column.
		return names(c, rels) || !slices.ContainsFunc(up, func(s outerNames) bool { return names(c, s.rels) })
	})
}

// readsOutput reports whether the query s, apart from body, a subquery in its FROM
// list with the given alias, may read the output name of that. With on the ON clauses
// count too.
func readsOutput(s, body *parser.SelectStmt, alias, name string, on bool) bool {
	reads := func(x any) bool {
		return parserExprHasNode(reflect.ValueOf(x), 0, func(x any) bool {
			switch x := x.(type) {
			case *parser.ColumnRef:
				return (x.Table == "" || x.Table == alias) && (x.Column == name || x.Column == "*" || x.Column == alias)
			case *parser.StarExpr:
				return x.Table == "" || x.Table == alias
			}
			return false
		})
	}
	item := func(rv parser.RangeVar) bool { return rv.Subquery != nil && rv.Subquery != body && reads(rv.Subquery) }
	cp := *s
	cp.From, cp.FromExprs = nil, nil
	return reads(&cp) || slices.ContainsFunc(s.FromExprs, func(f parser.FromExpr) bool {
		return item(f.Base) || slices.ContainsFunc(f.Joins, func(j parser.JoinExpr) bool {
			return item(j.Right) || on && j.On != nil && reads(j.On) || j.Natural || slices.Contains(j.Using, name)
		})
	})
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
	return planStateOf(cat) != nil && changeOf(cat, s) == nil && parentFromAdmitsDerivedPullup(s)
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
	for _, c := range p.cands {
		for _, h := range c.holders {
			if used := h.used(); len(used) > 0 {
				s.holders, s.markers = append(s.holders, h.from), append(s.markers, used...)
			}
		}
	}
	s.chainNames = p.next
}

func (s *rtableScope) hasPlaceHolders() bool { return s != nil && len(s.holders) > 0 }

// addMarkerNames adds the columns that the PlaceHolders are made with to those that
// the query reads.
func (s *rtableScope) addMarkerNames(needed map[string]bool) {
	if s == nil {
		return
	}
	for _, m := range s.markers {
		needed[m.column] = true
		if leaf := s.chain[m.table]; leaf != nil {
			ref := leaf.rv.Alias
			if ref == "" {
				ref = leaf.rv.Name
			}
			needed[neededQualKey(ref, m.column)] = true
		}
	}
}

// holderCols has a column of each relation that a PlaceHolder is computed from, for
// those of the query that has bindings.
func (s *rtableScope) holderCols(bindings []rangeBinding) (out [][]int) {
	if s == nil {
		return nil
	}
holder:
	for _, from := range s.holders {
		var cols []int
		for _, name := range from {
			at := slices.IndexFunc(bindings, func(b rangeBinding) bool { return b.chainName == name })
			if at < 0 {
				continue holder
			}
			cols = append(cols, bindings[at].offset)
		}
		out = append(out, cols)
	}
	return out
}

// relsAt are the relations that have the columns cols, or none if one has no relation.
func relsAt(cols []int, spans []leafSpan) RelSet {
	var out RelSet
	for _, c := range cols {
		at := slices.IndexFunc(spans, func(sp leafSpan) bool { return c >= sp.lo && c < sp.hi })
		if at < 0 || at >= maxSearchRels {
			return 0
		}
		out |= RelSet(1) << uint(at)
	}
	return out
}

// mayPullUpChain reports whether one of items, what the FROM list of s is planned
// as, has an operand that pullUpChain can take.
func mayPullUpChain(s *parser.SelectStmt, items []parser.FromExpr, scope *rtableScope, cat catalog.Catalog) bool {
	return scope != nil && slices.ContainsFunc(items, func(it parser.FromExpr) bool { return len(it.Joins) > 0 }) &&
		admitsChainPullup(s, cat)
}
