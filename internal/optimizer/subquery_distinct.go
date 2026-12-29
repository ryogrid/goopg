package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// distinctSubquery is a subquery or view in FROM for the question whether its rows
// differ in some columns (rel_is_distinct_for). table has its columns by the names that
// the query around it uses, but without their types before resolveTypes.
type distinctSubquery struct {
	body  *parser.SelectStmt
	cat   catalog.Catalog
	table *catalog.Table
	typed bool
}

// distinctSubqueryOf is nil if rv is something else or its columns cannot be told. A
// reference to a WITH query is not taken apart.
func distinctSubqueryOf(rv parser.RangeVar, cat catalog.Catalog) *distinctSubquery {
	if rv.GroupedJoinUnaliased || rv.InParentheses() || rv.TableFunc != nil || rv.TableSample != nil || rv.Lateral {
		return nil
	}
	x := &distinctSubquery{body: rv.Subquery, cat: cat}
	if x.body == nil {
		if rv.Name == "" || rv.Schema == "" && plannedCTEsOf(cat)[rv.Name] != nil {
			return nil
		}
		tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
		if !ok || tbl == nil || tbl.View == nil || tbl.IsMatView || tbl.UnreadableRule != "" || planStateOf(cat).schemaOnlyPlan() {
			return nil
		}
		x.body, x.cat, x.table = tbl.View, ViewCatalog(cat, tbl), aliasedTable(rv, tbl)
		return x
	}
	arms, ok := x.arms(x.body)
	if !ok {
		return nil
	}
	names, ok := namesOfTargets(arms[0].targets)
	if !ok || len(rv.Columns) > len(names) {
		return nil
	}
	copy(names, rv.Columns)
	x.table = &catalog.Table{Name: rv.Alias}
	for _, name := range names {
		x.table.Columns = append(x.table.Columns, catalog.Column{Name: name})
	}
	return x
}

// resolveTypes learns the types of the columns, and that parse analysis has no error that
// would be lost with the subquery. PostgreSQL removes the join before it plans the
// subquery: a constant that cannot be computed is no error. It fails for a subquery that
// reads a WITH query.
func (x *distinctSubquery) resolveTypes() bool {
	if x.typed {
		return true
	}
	if namesCTE(planStateOf(x.cat), x.body) {
		return false
	}
	cat := WithoutWrappers(x.cat)
	plan, err := planSelectWithSettings(x.body, cat, DefaultPlannerSettings(), newRtableScope())
	if err != nil || len(plan.Output()) != len(x.table.Columns) || foldPlanConstants(plan, cat) != nil {
		return false
	}
	t := *x.table
	t.Columns = slices.Clone(t.Columns)
	for i, c := range plan.Output() {
		t.Columns[i].Type = c.Type
	}
	x.table, x.typed = &t, true
	return true
}

// arms are the SELECTs of s with their select lists.
func (x *distinctSubquery) arms(s *parser.SelectStmt) ([]*qualArm, bool) {
	var out []*qualArm
	for ; s != nil; s = s.SetOp.Right {
		if s.SetOpOperand != nil {
			inner, ok := x.arms(s.SetOpOperand)
			if !ok {
				return nil, false
			}
			out = append(out, inner...)
		} else {
			targets, ok := expandMemberStarTargets(s, x.cat)
			if !ok || len(targets) == 0 || len(s.ValuesRows) > 0 {
				return nil, false
			}
			out = append(out, &qualArm{stmt: s, targets: targets, cat: x.cat})
		}
		if s.SetOp == nil {
			break
		}
	}
	return out, len(out) > 0 && !slices.ContainsFunc(out, func(a *qualArm) bool { return len(a.targets) != len(out[0].targets) })
}

// distinctFor is query_is_distinct_for: no two rows are equal in the columns of has.
func (x *distinctSubquery) distinctFor(has func(column int) bool) bool {
	s := x.body
	for s.SetOp == nil && s.SetOpOperand != nil {
		s = s.SetOpOperand
	}
	arms, ok := x.arms(s)
	if !ok {
		return false
	}
	all := true
	for i := range arms[0].targets {
		all = all && has(i)
	}
	if s.SetOp != nil {
		// Upstream looks at the topmost operation; here none may have ALL.
		for ; s.SetOp != nil; s = s.SetOp.Right {
			if s.SetOp.All {
				return false
			}
		}
		return all
	}
	a := arms[0]
	covered := func(keys []parser.Expr, outputFirst bool) bool {
		return !slices.ContainsFunc(keys, func(k parser.Expr) bool {
			at := a.columnOfKey(k, outputFirst)
			return at < 0 || !has(at)
		})
	}
	if s.Distinct && all || len(s.DistinctOn) > 0 && covered(s.DistinctOn, true) {
		return true
	}
	// Rows that a function in the select list or ORDER BY multiplies after the grouping.
	if slices.ContainsFunc(a.targets, func(t parser.ResTarget) bool { return returnsSet(t.Expr, x.cat) }) ||
		slices.ContainsFunc(s.OrderBy, func(o parser.SortBy) bool { return returnsSet(o.Expr, x.cat) }) {
		return false
	}
	switch {
	case s.GroupingSets != nil:
		// GROUP BY (), but not GROUPING SETS (()).
		sets := s.GroupingSets.Items
		return len(s.GroupBy) == 0 && len(sets) == 1 && sets[0].Kind == parser.GroupingSetSimple
	case len(s.GroupBy) > 0:
		return covered(s.GroupBy, false)
	}
	return s.Having != nil || selectHasOwnAgg(s, x.cat)
}

// columnOfKey is the output column that the key of GROUP BY or DISTINCT ON stands for,
// -1 if there is none (findTargetlistEntrySQL92). outputFirst says that a name means
// an output column before one of the tables.
func (a *qualArm) columnOfKey(key parser.Expr, outputFirst bool) int {
	if n, ok := key.(*parser.IntegerConst); ok {
		if n.Value < 1 || n.Value > int64(len(a.targets)) {
			return -1
		}
		return int(n.Value) - 1
	}
	col, isCol := key.(*parser.ColumnRef)
	named := func() int {
		if !isCol || col.Table != "" {
			return -1
		}
		return slices.IndexFunc(a.targets, func(t parser.ResTarget) bool {
			name, ok := targetOutputName(t)
			return ok && name == col.Column
		})
	}
	if at := named(); outputFirst && at >= 0 {
		return at
	}
	at := slices.IndexFunc(a.targets, func(t parser.ResTarget) bool {
		if c, ok := t.Expr.(*parser.ColumnRef); ok && isCol && len(a.stmt.From) == 1 && (c.Table == "" || col.Table == "") {
			return c.Column == col.Column
		}
		return parserExprsSame(t.Expr, key)
	})
	if at >= 0 || !isCol || a.mayBeInput(col.Column) {
		return at
	}
	return named()
}

// mayBeInput says that a relation in FROM has a column called name, or may have it.
func (a *qualArm) mayBeInput(name string) bool {
	if systemColumn(name) {
		return true
	}
	return slices.ContainsFunc(a.stmt.From, func(rv parser.RangeVar) bool {
		if sub := distinctSubqueryOf(rv, a.cat); sub != nil {
			_, has := a.cat.LookupColumn(sub.table, name)
			return has
		}
		if rv.Subquery != nil || rv.TableFunc != nil || rv.Schema == "" && plannedCTEsOf(a.cat)[rv.Name] != nil || a.stmt.With != nil {
			return true
		}
		tbl, ok := a.cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
		if !ok || tbl == nil {
			return true
		}
		_, has := a.cat.LookupColumn(aliasedTable(rv, tbl), name)
		return has
	})
}

// comparesAs says that `column = value`, for a column and a value of these types, does
// not convert the column and calls equal what the grouping of the column does
// (equality_ops_are_compatible).
func comparesAs(column, value catalog.Type) bool {
	if column.IsArray || value.IsArray {
		return false
	}
	c, v := normalizePushTypeName(column.Name), normalizePushTypeName(value.Name)
	for _, family := range [][]string{{"int2", "int4", "int8"}, {"float4", "float8"}, {"text", "varchar"}, {"date", "timestamp", "timestamptz"}} {
		if slices.Contains(family, c) && slices.Contains(family, v) {
			return true
		}
	}
	switch v {
	case "int2", "int4", "int8":
		return c == "numeric" || c == "float8"
	case "numeric":
		return c == "numeric" || c == "float8"
	}
	return c == v
}
