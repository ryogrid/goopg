package optimizer

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// mergeJoin is what transform_MERGE_to_join (prepjointree.c) makes of a MERGE: the
// target joined with the source, which gives each row that an action can be for. Its
// WHEN clauses and RETURNING are evaluated above it.
type mergeJoin struct {
	stmt    *parser.MergeStmt
	kind    parser.JoinType
	resolve func(*resolveContext) ([]*MergeWhenClause, error)
	marks   []parser.Expr // Merge.SourceMarks

	node *Merge
}

// mergeJoinType tells which rows without a partner have an action.
func mergeJoinType(clauses []*parser.MergeWhenClause) parser.JoinType {
	var byTarget, bySource bool
	for _, c := range clauses {
		if c.Action != parser.MergeActionDoNothing && !c.Matched {
			byTarget, bySource = byTarget || !c.BySource, bySource || c.BySource
		}
	}
	switch {
	case byTarget && bySource:
		return parser.JoinFull
	case bySource:
		return parser.JoinLeft
	case byTarget:
		return parser.JoinRight
	}
	return parser.JoinInner
}

// planMergeJoin plans m, a MERGE into a table or a view of one, as a query for the joined rows.
func planMergeJoin(m *Merge, s *parser.MergeStmt, d dmlTarget, resolve func(*resolveContext) ([]*MergeWhenClause, error), cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) error {
	j := &mergeJoin{stmt: s, kind: mergeJoinType(s.Clauses), resolve: resolve, node: m}
	if j.kind == parser.JoinLeft || j.kind == parser.JoinFull {
		j.marks = sourceMarks(s, d.tbl)
	}
	tree, child, ch, err := planTreeChange(foreignMerge, foreignChangeInput{pos: s.Pos(), target: s.Target, from: []parser.RangeVar{s.Source}, merge: j,
		returning: s.Returning, options: s.ReturningOptions, dmlTarget: d}, cat, ps, scope)
	if err != nil {
		return err
	}
	m.Tree, m.Source = tree, child
	m.Returning, m.ReturningSchema, m.OldNewAt = ch.outExprs, ch.outSchema, ch.target.OldNewAt
	return nil
}

// sourceMarks are columns of which one is not NULL in each row of the source that has a
// partner. PostgreSQL tests the whole row; a column that ON compares by = does too.
func sourceMarks(s *parser.MergeStmt, target *catalog.Table) []parser.Expr {
	name := func(rv parser.RangeVar) string {
		if rv.Alias != "" {
			return rv.Alias
		}
		return rv.Name
	}
	var names []string
	if s.Source.GroupedJoinUnaliased {
		for _, rv := range s.Source.Subquery.From {
			names = append(names, name(rv))
		}
	} else {
		names = []string{name(s.Source)}
	}
	for _, c := range splitParserConjuncts(s.On, nil) {
		eq, ok := c.(*parser.BinaryOp)
		if !ok || eq.Op != parser.OpEq {
			continue
		}
		for _, side := range []parser.Expr{eq.Left, eq.Right} {
			if cr, ok := side.(*parser.ColumnRef); ok && cr.Schema == "" && slices.Contains(names, cr.Table) && cr.Table != name(s.Target) {
				return []parser.Expr{cr}
			}
		}
	}
	var out []parser.Expr
	for _, n := range names {
		out = append(out, parser.NewColumnRef(s.Source.Pos(), []string{n}))
	}
	return out
}

// checkMergeClauses has checks of transformMergeStmt.
func checkMergeClauses(s *parser.MergeStmt) error {
	var last [3]bool // whether a clause without condition was there
	for _, c := range s.Clauses {
		kind := 0
		switch {
		case c.BySource:
			kind = 1
		case !c.Matched:
			kind = 2
		}
		if last[kind] {
			return &PlanError{Pos: -1, Code: "42601", Message: "unreachable WHEN clause specified after unconditional WHEN clause", analysis: true}
		}
		last[kind] = c.Condition == nil
	}
	target, source := s.Target.Alias, s.Source.Alias
	if target == "" {
		target = s.Target.Name
	}
	if source == "" {
		source = s.Source.Name
	}
	if target == source && !s.Source.GroupedJoinUnaliased {
		return &PlanError{Pos: -1, Code: "42712", Message: fmt.Sprintf("name \"%s\" specified more than once", target),
			Detail: "The name is used both as MERGE target table and data source.", analysis: true}
	}
	return nil
}

// join makes s, which has the target and the source in FROM, the join of the two.
func (j *mergeJoin) join(s *parser.SelectStmt) {
	source := s.From[1]
	if source.Subquery != nil && !source.GroupedJoinUnaliased {
		source.Lateral = false // it does not see the target
	}
	s.FromExprs = []parser.FromExpr{{Base: s.From[0], Joins: []parser.JoinExpr{{Type: j.kind, Right: source, On: j.stmt.On}}}}
}

// mergeView is called for the first relation of a FROM item. If it is the target of a
// MERGE into a view, ON has the view's names, and the join gets the view's rows.
func mergeView(n Node, b *rangeBinding, rv *parser.RangeVar, cat catalog.Catalog) Node {
	st := planStateOf(cat)
	if st == nil || st.change == nil || st.change.merge == nil || st.change.proxy == nil || b.table == nil || !st.change.names(rv, b.table) {
		return n
	}
	st.change.bindView(b)
	if q := st.change.viewQual; q != nil {
		return &Filter{pos: q.Pos(), Child: n, Predicate: q, LeafLocal: true, onQual: true}
	}
	return n
}

// reads is what the clauses read, for the search of the columns that are needed.
func (j *mergeJoin) reads() (out []parser.ResTarget) {
	add := func(e parser.Expr) {
		if _, def := e.(*parser.DefaultMarker); e != nil && !def {
			out = append(out, parser.ResTarget{Expr: e})
		}
	}
	for _, c := range j.stmt.Clauses {
		add(c.Condition)
		for _, a := range c.UpdateAssigns {
			add(a.Expr)
		}
		for _, v := range c.InsertValues {
			add(v)
		}
	}
	add(j.stmt.On) // of a row that has changed
	for _, m := range j.marks {
		add(m)
	}
	return out
}

// targets is foreignChange.targets: the subplan returns the columns of the source that
// the clauses, ON and RETURNING read, and the marks.
func (j *mergeJoin) targets(ch *foreignChange, ctx *resolveContext, cat catalog.Catalog) ([]Expr, Schema, error) {
	t, m := ch.target, j.node
	n := len(t.Table.Columns)
	// The row of the target is read again from its table.
	defer func(b rangeBinding) { ctx.bindings[0] = b }(ctx.bindings[0])
	ctx.bindings[0].singleLeafOID, ctx.bindings[0].ctidColIdx = 0, 0
	if t.tree.Expanded && ctx.bindings[0].tableOidColIdx > 0 {
		t.tree.TableoidColumn = ctx.bindings[0].tableOidColIdx
	} else {
		ctx.bindings[0].tableOidColIdx = 0
	}

	var err error
	if m.Clauses, err = j.resolve(ctx); err != nil {
		return nil, nil, err
	}
	if m.On, err = resolveExpr(j.stmt.On, ctx); err != nil {
		return nil, nil, err
	}
	if err = coerceToBoolean(cat, &m.On, "JOIN/ON"); err != nil {
		return nil, nil, err
	}
	if len(ch.returning) > 0 {
		out := *ctx
		out.allowMergeAction, out.targetLast = true, true
		if ch.outExprs, ch.outSchema, t.OldNewAt, err = resolveReturningOf(ch.returning, ch.options, &out, ctx.bindings[0]); err != nil {
			return nil, nil, err
		}
	}
	read := make([]bool, len(ctx.schema))
	used := append(slices.Clone(ch.outExprs), m.On)
	for _, c := range m.Clauses {
		used = append(append(append(used, c.Condition), c.UpdateSet...), c.InsertExprs...)
	}
	AddColumns(slices.DeleteFunc(used, func(e Expr) bool { return e == nil }), read)
	var exprs []Expr
	var schema Schema
	for i := n; i < len(read); i++ {
		if read[i] && i != t.tree.TableoidColumn {
			c := ctx.schema[i]
			t.Extras = append(t.Extras, i)
			exprs = append(exprs, &ColumnRef{pos: ch.stmt.Pos(), Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
			schema = append(schema, c)
		}
	}
	for _, mark := range j.marks {
		e, err := resolveExpr(mark, ctx)
		if err != nil {
			return nil, nil, err
		}
		at := slices.IndexFunc(exprs, func(x Expr) bool { return exprEqual(x, e) })
		if at < 0 {
			at = len(exprs)
			exprs = append(exprs, e)
			schema = append(schema, SchemaColumn{Name: "source", Type: ExprType(e)})
		}
		m.SourceMarks = append(m.SourceMarks, at)
	}
	t.setReturned(ch.outExprs, nil)
	t.tree.Width = len(ctx.schema)
	t.setTreeReturned(ch)
	t.setReturnedOrder(ch.outExprs)
	return exprs, schema, nil
}

// mergeSide is ctx for a WHEN clause that sees only the target, or only the source.
func (ctx *resolveContext) mergeSide(target bool) *resolveContext {
	out := *ctx
	out.bindings = slices.Clone(ctx.bindings)
	hide := func(b *rangeBinding) {
		b.qualifiedOnly, b.notReferenceable = true, true
		if b.alias == "" {
			b.alias = b.table.Name
		}
	}
	if !target {
		hide(&out.bindings[0])
		return &out
	}
	for i := range out.bindings[1:] {
		hide(&out.bindings[i+1])
	}
	for _, r := range out.pulledDerived { // for the error
		b := rangeBinding{alias: r.alias, table: &catalog.Table{Name: r.alias}}
		for _, name := range r.names {
			b.table.Columns = append(b.table.Columns, catalog.Column{Name: name})
		}
		hide(&b)
		out.bindings = append(out.bindings, b)
	}
	out.pulledDerived = nil
	return &out
}

// mergeLocks says that lock is that of planForeignChange for the target of a MERGE.
func mergeLocks(cat catalog.Catalog, lock lockScope) bool {
	st := planStateOf(cat)
	return st != nil && st.change != nil && st.change.merge != nil && len(lock.clauses) == 1 && lock.clauses[0] == st.change.stmt.Locking[0]
}
