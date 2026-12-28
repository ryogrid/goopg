package optimizer

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// The query level of an aggregate or GROUPING call (parse_agg.c). It is the
// level of the lowest column or aggregate in its arguments, 0 without any. A
// call of an outer level is computed there, and the subquery reads its value
// like a column of that level.
//
//   - checkAggLevels reports the calls that their level does not allow, once for
//     the whole statement;
//   - ownAggCalls collects the calls of a level, also from the subqueries below;
//   - resolveOuterAgg makes a call of an outer level a reference to its value.

// aggScope is a query level in the syntax tree, whose FROM is not planned.
type aggScope struct {
	stmt *parser.SelectStmt
	// hidden: the walk is in a FROM item that cannot see its siblings.
	hidden bool
	// clause is the part of the statement the walk is in, if aggregates are not
	// allowed there. It completes "aggregate functions are not allowed in".
	clause string
	// having: the walk is in HAVING, where only set-returning functions are not
	// allowed.
	having bool

	// oneRow: the VALUES of INSERT or MERGE are one row, processed like a select list
	// (EXPR_KIND_VALUES_SINGLE).
	oneRow bool
	merge  bool

	entered bool
	names   *analyzer.OuterScope
	rels    []analyzer.OuterRelation
	unknown bool // the relations could not be determined
}

// aggWalker visits the calls of a syntax tree with the query levels between them
// and the level it starts from, which is ctx, or none for a whole statement.
type aggWalker struct {
	cat    catalog.Catalog
	ctx    *resolveContext
	base   *analyzer.OuterScope // of ctx; set when needed
	scopes []*aggScope          // outermost first
	call   func(e parser.Expr) error
	column func(*parser.ColumnRef)
	rel    func(parser.RangeVar)
	// enterQuery is called for each subquery, bareStar for a `*` in a select list
	// or a call.
	enterQuery, bareStar func()
	// placeSets refuses set-returning functions where they are not allowed.
	placeSets bool
	lastSet   *parser.FuncCall // of the current level (p_last_srf)
	// field is called for each (x).f, and says whether that was all of it.
	field func(*parser.FieldSelect) bool
}

func isAggCall(e parser.Expr, cat catalog.Catalog) bool {
	switch x := e.(type) {
	case *parser.GroupingCall:
		return true
	case *parser.FuncCall:
		return x.Over == nil && x.Operator == nil && (isAggregateFunc(x) || isUserAggregateFunc(x, cat))
	}
	return false
}

func (w *aggWalker) expr(e parser.Expr) error {
	if e == nil {
		return nil
	}
	return w.walk(reflect.ValueOf(e))
}

func (w *aggWalker) exprs(es []parser.Expr) error {
	for _, e := range es {
		if err := w.expr(e); err != nil {
			return err
		}
	}
	return nil
}

func (w *aggWalker) walk(v reflect.Value) error {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return nil
		}
		return w.walk(v.Elem())
	case reflect.Pointer:
		if v.IsNil() || !v.CanInterface() {
			return nil
		}
		switch x := v.Interface().(type) {
		case *parser.IntegerConst, *parser.StringConst, *parser.NullConst, *parser.BooleanConst, *parser.NumericConst, *parser.ParamRef:
			return nil
		case *parser.ColumnRef:
			if w.column != nil {
				w.column(x)
			}
			return nil
		case *parser.FieldSelect:
			if w.field != nil && w.field(x) {
				return nil
			}
		case *parser.StarExpr:
			if w.column != nil && x.Table != "" {
				w.column(&parser.ColumnRef{Schema: x.Schema, Table: x.Table, Column: "*"})
			} else if w.bareStar != nil && x.Table == "" {
				w.bareStar()
			}
			return nil
		case *parser.SelectStmt:
			return w.query(x)
		case *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
			return nil // in WITH; it cannot refer to an outer query
		case *parser.GroupingCall:
			if w.call != nil {
				if err := w.call(x); err != nil {
					return err
				}
			}
		case *parser.FuncCall:
			if isAggCall(x, w.cat) {
				return w.aggregate(x)
			}
			if w.placeSets {
				return w.function(x)
			}
		default:
			if e, ok := x.(parser.Expr); ok && w.placeSets {
				if done, err := w.condition(e); done || err != nil {
					return err
				}
			}
		}
		return w.walk(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if f := v.Field(i); f.CanInterface() {
				if err := w.walk(f); err != nil {
					return err
				}
			}
		}
	case reflect.Slice, reflect.Array:
		switch v.Type().Elem().Kind() {
		case reflect.Interface, reflect.Pointer, reflect.Struct, reflect.Slice:
		default:
			return nil
		}
		for i := 0; i < v.Len(); i++ {
			if err := w.walk(v.Index(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// function is walk for a call that is no aggregate, with check_srf_call_placement
// (parse_func.c).
func (w *aggWalker) function(x *parser.FuncCall) error {
	last := w.lastSet
	if err := w.exprs(x.Args); err != nil {
		return err
	}
	if x.Over != nil {
		if len(w.scopes) > 0 && w.scopes[len(w.scopes)-1].clause == "MERGE WHEN conditions" {
			return &PlanError{Pos: x.Pos(), Code: "42P20", Message: "window functions are not allowed in MERGE WHEN conditions"}
		}
		if err := w.setInCall(last, "window"); err != nil {
			return err
		}
		if f := x.Over.Frame; f != nil {
			last = w.lastSet
			if err := w.exprs([]parser.Expr{f.StartOffset, f.EndOffset}); err != nil {
				return err
			}
			if w.lastSet != last {
				return &PlanError{Pos: w.lastSet.Pos(), Code: "0A000", Message: "set-returning functions are not allowed in window definitions"}
			}
		}
	}
	if err := w.walk(reflect.ValueOf(x).Elem()); err != nil {
		return err
	}
	if strings.EqualFold(x.Name.Name, "coalesce") && x.Name.Schema == "" && w.lastSet != last {
		return w.setMisplaced("COALESCE")
	}
	if x.Over != nil || x.Operator != nil || !w.returnsSet(x) {
		return nil
	}
	w.lastSet = x
	if len(w.scopes) == 0 {
		return nil
	}
	sc := w.scopes[len(w.scopes)-1]
	clause := sc.clause
	if sc.having {
		clause = "HAVING"
	}
	if clause == "VALUES" && sc.oneRow {
		if sc.merge { // that the executor says
			return &PlanError{Pos: x.Pos(), Code: "0A000", Message: "set-valued function called in context that cannot accept a set"}
		}
		return nil
	}
	switch clause {
	case "WHERE", "HAVING", "FILTER", "JOIN conditions", "LIMIT", "OFFSET", "UPDATE", "RETURNING", "MERGE WHEN conditions", "VALUES":
		return &PlanError{Pos: x.Pos(), Code: "0A000", Message: "set-returning functions are not allowed in " + clause}
	}
	return nil
}

// setInCall refuses a set in the arguments of an aggregate or window function,
// before which the last one was last.
func (w *aggWalker) setInCall(last *parser.FuncCall, kind string) error {
	if !w.placeSets || w.lastSet == last {
		return nil
	}
	return &PlanError{Pos: w.lastSet.Pos(), Code: "0A000",
		Message: kind + " function calls cannot contain set-returning function calls",
		Hint:    "You might be able to move the set-returning function into a LATERAL FROM item."}
}

func (w *aggWalker) aggregate(x *parser.FuncCall) error {
	last := w.lastSet
	if err := w.exprs(x.Args); err != nil {
		return err
	}
	if err := w.setInCall(last, "aggregate"); err != nil {
		return err
	}
	for _, by := range [][]parser.SortBy{x.OrderBy, x.WithinGroup} {
		for _, sb := range by {
			if err := w.expr(sb.Expr); err != nil {
				return err
			}
		}
	}
	if err := w.in("FILTER", func() error { return w.expr(x.Filter) }); err != nil || w.call == nil {
		return err
	}
	return w.call(x)
}

// in runs f with the current level in a clause.
func (w *aggWalker) in(clause string, f func() error) error {
	if len(w.scopes) == 0 {
		return f()
	}
	sc := w.scopes[len(w.scopes)-1]
	defer func(c string) { sc.clause = c }(sc.clause)
	sc.clause = clause
	return f()
}

const aggInFrom = "FROM clause of their own query level"

// with walks the queries of c, which do not see the level sc of c.
func (w *aggWalker) with(sc *aggScope, c *parser.WithClause) error {
	if c == nil {
		return nil
	}
	sc.hidden = true
	defer func() { sc.hidden = false }()
	for _, cte := range c.CTEs {
		if err := w.query(cte.Query); err != nil {
			return err
		}
		if cte.DMLBody != nil && w.placeSets {
			if err := w.statement(cte.DMLBody); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *aggWalker) query(s *parser.SelectStmt) error {
	if s == nil {
		return nil
	}
	if w.enterQuery != nil {
		w.enterQuery()
	}
	sc := &aggScope{stmt: s}
	w.scopes = append(w.scopes, sc)
	defer func(last *parser.FuncCall) { w.scopes, w.lastSet = w.scopes[:len(w.scopes)-1], last }(w.lastSet)
	if err := w.with(sc, s.With); err != nil {
		return err
	}
	item := func(rv parser.RangeVar) error {
		if w.rel != nil && rv.Subquery == nil && rv.TableFunc == nil {
			w.rel(rv)
		}
		if rv.TableFunc != nil {
			return w.in("functions in FROM", func() error { return w.tableFunction(rv.TableFunc) })
		}
		if err := w.walk(reflect.ValueOf(rv.TableSample)); err != nil {
			return err
		}
		sc.hidden = !rv.Lateral
		defer func() { sc.hidden = false }()
		return w.in(aggInFrom, func() error { return w.query(rv.Subquery) })
	}
	if len(s.FromExprs) == 0 {
		for _, rv := range s.From {
			if err := item(rv); err != nil {
				return err
			}
		}
	}
	var chain func(it parser.FromExpr) error
	chain = func(it parser.FromExpr) error {
		if err := item(it.Base); err != nil {
			return err
		}
		for _, j := range it.Joins {
			var err error
			if inner, ok := j.Right.GroupedJoin(); ok {
				err = chain(inner)
			} else {
				err = item(j.Right)
			}
			if err != nil {
				return err
			}
			if err := w.in("JOIN conditions", func() error { return w.expr(j.On) }); err != nil {
				return err
			}
		}
		return nil
	}
	for _, it := range s.FromExprs {
		if err := chain(it); err != nil {
			return err
		}
	}
	last := w.lastSet
	for _, t := range s.Targets {
		if err := w.expr(t.Expr); err != nil {
			return err
		}
	}
	if len(s.Locking) > 0 && w.lastSet != last {
		return &PlanError{Code: "0A000", Message: s.Locking[0].Strength.String() + " is not allowed with set-returning functions in the target list"}
	}
	if err := w.in("WHERE", func() error { return w.expr(s.Where) }); err != nil {
		return err
	}
	sc.having = true
	err := w.expr(s.Having)
	if sc.having = false; err != nil {
		return err
	}
	for _, sb := range s.OrderBy {
		if err := w.expr(sb.Expr); err != nil {
			return err
		}
	}
	if err := w.in("GROUP BY", func() error { return w.exprs(s.GroupBy) }); err != nil {
		return err
	}
	if err := w.in("GROUP BY", func() error { return w.walk(reflect.ValueOf(s.GroupingSets)) }); err != nil {
		return err
	}
	if err := w.exprs(s.DistinctOn); err != nil {
		return err
	}
	if err := w.in("LIMIT", func() error { return w.expr(s.Limit) }); err != nil {
		return err
	}
	if err := w.in("OFFSET", func() error { return w.expr(s.Offset) }); err != nil {
		return err
	}
	if err := w.walk(reflect.ValueOf(s.WindowClause)); err != nil {
		return err
	}
	if err := w.in("VALUES", func() error {
		for _, r := range s.ValuesRows {
			if err := w.exprs(r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// The operands of a set operation do not see each other.
	sc.hidden = true
	defer func() { sc.hidden = false }()
	if err := w.query(s.SetOpOperand); err != nil {
		return err
	}
	if s.SetOp != nil {
		return w.query(s.SetOp.Right)
	}
	return nil
}

// enter determines the relations of the i-th level.
func (w *aggWalker) enter(i int) *aggScope {
	sc := w.scopes[i]
	if sc.entered {
		return sc
	}
	sc.entered = true
	parent := w.base
	if i > 0 {
		parent = w.enter(i - 1).names
	} else if parent == nil {
		if w.ctx != nil {
			parent = buildAnalyzerOuterScope(w.ctx)
		}
		w.base = analyzer.NewOuterScope(w.cat, nil, parent).WithCTEs(cteTablesOf(w.cat))
		parent = w.base
	}
	names, rels, err := parent.Enter(sc.stmt, w.cat)
	if err != nil {
		sc.names, sc.unknown = parent, true
		return sc
	}
	sc.names, sc.rels = names, rels
	return sc
}

// level is the number of levels between the walk and the one that has column c,
// or -1. It goes on with the levels of ctx above those in the syntax tree. Without
// a ctx a column that is in none of them counts as one of the level above.
func (w *aggWalker) level(c *parser.ColumnRef) int {
	n := len(w.scopes)
	for _, wholeRow := range []bool{false, true} {
		if wholeRow && (c.Table != "" || c.Schema != "") {
			break
		}
		for i := n - 1; i >= 0; i-- {
			if sc := w.scopes[i]; !sc.hidden && w.scopeHas(i, c, wholeRow) {
				return n - 1 - i
			}
		}
		l := n
		for cur := w.ctx; cur != nil; cur = cur.parent {
			at := *c
			if c.Column == "*" {
				if ctxHasRelation(cur, c) {
					return l
				}
			} else if wholeRow {
				if _, ok, err := resolveWholeRowAt(&at, cur, 0); len(cur.bindings) > 0 && (ok || err != nil) {
					return l
				}
			} else if _, ok, err := resolveColumnRefAt(&at, cur, 0); ok || err != nil {
				return l
			}
			l++
		}
	}
	if w.ctx == nil {
		return n
	}
	return -1
}

func ctxHasRelation(ctx *resolveContext, c *parser.ColumnRef) bool {
	u, _ := usingAliasOf(ctx, c.Table, c.Schema)
	return u != nil || pulledDerivedAliasMatches(ctx, c.Table, c.Schema) != nil ||
		slices.ContainsFunc(ctx.bindings, func(b rangeBinding) bool { return bindingMatchesRelation(b, c.Table, c.Schema) })
}

func (w *aggWalker) scopeHas(i int, c *parser.ColumnRef, wholeRow bool) bool {
	sc := w.scopes[i]
	if len(sc.stmt.From) == 0 && len(sc.stmt.FromExprs) == 0 {
		return false
	}
	rel := c.Table
	if wholeRow {
		rel = c.Column
	}
	if rel != "" {
		return slices.ContainsFunc(sc.stmt.From, func(rv parser.RangeVar) bool { return rangeVarAnswersTo(rv, rel, c.Schema) }) ||
			c.Schema == "" && hasUsingAlias(sc.stmt.FromExprs, rel)
	}
	if sc = w.enter(i); sc.unknown {
		return true
	}
	return slices.ContainsFunc(sc.rels, func(r analyzer.OuterRelation) bool {
		if r.Table == nil {
			return false
		}
		if catalog.HasSystemColumns(r.Table) && slices.Contains([]string{"ctid", "tableoid", "xmin", "xmax", "cmin", "cmax"}, c.Column) {
			return true
		}
		return slices.ContainsFunc(r.Table.Columns, func(col catalog.Column) bool { return col.Name == c.Column })
	})
}

func hasUsingAlias(from []parser.FromExpr, name string) bool {
	return slices.ContainsFunc(from, func(f parser.FromExpr) bool {
		if inner, ok := f.Base.GroupedJoin(); ok && hasUsingAlias([]parser.FromExpr{inner}, name) {
			return true
		}
		return slices.ContainsFunc(f.Joins, func(j parser.JoinExpr) bool {
			inner, ok := j.Right.GroupedJoin()
			return j.UsingAlias == name || ok && hasUsingAlias([]parser.FromExpr{inner}, name)
		})
	})
}

// rangeVarAnswersTo reports whether rel names the FROM item, or one inside a
// parenthesized join without an alias.
func rangeVarAnswersTo(rv parser.RangeVar, rel, schema string) bool {
	if rv.GroupedJoinUnaliased && rv.Subquery != nil {
		return slices.ContainsFunc(rv.Subquery.From, func(in parser.RangeVar) bool { return rangeVarAnswersTo(in, rel, schema) })
	}
	if rv.Alias != "" {
		return schema == "" && rv.Alias == rel
	}
	name := rv.Name
	if rv.TableFunc != nil && name == "" {
		name = rv.TableFunc.Name
	}
	return name == rel && (schema == "" || rv.Schema == "" || rv.Schema == schema)
}

// aggLevel is check_agg_arguments: the level of a call, counted from the walk.
func (w *aggWalker) aggLevel(e parser.Expr) (int, error) {
	minCol, minAgg, minCTE := -1, -1, -1
	var inner parser.Expr
	var cte string
	low := func(to *int, l int) bool {
		if l < 0 || *to >= 0 && *to <= l {
			return false
		}
		*to = l
		return true
	}
	at := len(w.scopes)
	sub := &aggWalker{cat: w.cat, ctx: w.ctx, base: w.base, scopes: slices.Clone(w.scopes)}
	depth := func() int { return len(sub.scopes) - at }
	sub.column = func(c *parser.ColumnRef) {
		if l := sub.level(c); l >= 0 {
			low(&minCol, l-depth())
		}
	}
	sub.call = func(in parser.Expr) error {
		l, err := sub.aggLevel(in)
		if err == nil && low(&minAgg, l-depth()) {
			inner = in
		}
		return err
	}
	sub.rel = func(rv parser.RangeVar) {
		if rv.Schema != "" {
			return
		}
		for i := len(sub.scopes) - 1; i >= 0; i-- {
			if with := sub.scopes[i].stmt.With; with != nil &&
				slices.ContainsFunc(with.CTEs, func(c *parser.CommonTableExpr) bool { return c.Name == rv.Name }) {
				if low(&minCTE, len(sub.scopes)-1-i-depth()) {
					cte = rv.Name
				}
				return
			}
		}
	}
	nested := func() error {
		return &PlanError{Pos: inner.Pos(), Code: "42803", Message: "aggregate function calls cannot be nested"}
	}
	belowCTE := func(l int) error {
		if minCTE < 0 || minCTE >= l {
			return nil
		}
		return &PlanError{Pos: e.Pos(), Code: "0A000", Message: "outer-level aggregate cannot use a nested CTE",
			Detail: "CTE \"" + cte + "\" is below the aggregate's semantic level."}
	}
	var direct []parser.Expr
	var err error
	switch x := e.(type) {
	case *parser.GroupingCall:
		err = sub.exprs(x.Args)
	case *parser.FuncCall:
		if len(x.WithinGroup) > 0 {
			direct = x.Args
		} else {
			err = sub.exprs(x.Args)
		}
		for _, by := range [][]parser.SortBy{x.OrderBy, x.WithinGroup} {
			for _, sb := range by {
				if err == nil {
					err = sub.expr(sb.Expr)
				}
			}
		}
		if err == nil {
			err = sub.expr(x.Filter)
		}
	}
	if err != nil {
		return 0, err
	}
	level := max(minCol, 0)
	if minAgg >= 0 && (minCol < 0 || minAgg < minCol) {
		level = minAgg
	}
	if level == minAgg {
		return 0, nested()
	}
	if err := belowCTE(level); err != nil || len(direct) == 0 {
		return level, err
	}
	minCol, minAgg, minCTE = -1, -1, -1
	var low1 *parser.ColumnRef
	column := sub.column
	sub.column = func(c *parser.ColumnRef) {
		was := minCol
		if column(c); minCol != was {
			low1 = c
		}
	}
	if err := sub.exprs(direct); err != nil {
		return 0, err
	}
	switch {
	case minCol >= 0 && minCol < level:
		return 0, &PlanError{Pos: low1.Pos(), Code: "42803", Message: "outer-level aggregate cannot contain a lower-level variable in its direct arguments"}
	case minAgg >= 0 && minAgg <= level:
		return 0, nested()
	}
	return level, belowCTE(level)
}

// aggNotAllowed is the error of check_agglevels_and_constraints.
func aggNotAllowed(e parser.Expr, clause string) error {
	what := "aggregate functions"
	if _, ok := e.(*parser.GroupingCall); ok {
		what = "grouping operations"
	}
	return &PlanError{Pos: e.Pos(), Code: "42803", Message: what + " are not allowed in " + clause}
}

// checkAggLevels reports the calls in a statement whose level does not allow
// them.
func checkAggLevels(stmt parser.Stmt, cat catalog.Catalog) error {
	w := &aggWalker{cat: cat, placeSets: true}
	w.call = func(e parser.Expr) error {
		l, err := w.aggLevel(e)
		if err != nil {
			return err
		}
		if i := len(w.scopes) - 1 - l; i >= 0 && w.scopes[i].clause != "" {
			return aggNotAllowed(e, w.scopes[i].clause)
		}
		return nil
	}
	return w.statement(stmt)
}

func (w *aggWalker) statement(stmt parser.Stmt) error {
	switch s := stmt.(type) {
	case *parser.SelectStmt:
		return w.query(s)
	case *parser.InsertStmt:
		with := s.With
		if s.Select != nil {
			sel := *s.Select
			if sel.With == nil {
				sel.With, with = with, nil
			}
			if err := w.query(&sel); err != nil {
				return err
			}
		}
		var set, where any
		if s.OnConflict != nil {
			set, where = s.OnConflict.UpdateSet, s.OnConflict.UpdateWhere
		}
		return w.change(with, []parser.RangeVar{s.Target}, s.ReturningOptions, "VALUES", s.Rows, "UPDATE", set, "WHERE", where, "RETURNING", s.Returning)
	case *parser.UpdateStmt:
		return w.change(s.With, append([]parser.RangeVar{s.Target}, s.From...), s.ReturningOptions, "UPDATE", s.Set, "WHERE", s.Where, "RETURNING", s.Returning)
	case *parser.DeleteStmt:
		return w.change(s.With, append([]parser.RangeVar{s.Target}, s.Using...), s.ReturningOptions, "WHERE", s.Where, "RETURNING", s.Returning)
	case *parser.MergeStmt:
		parts := []any{aggInFrom, s.Source.Subquery, "JOIN conditions", s.On}
		for _, c := range s.Clauses {
			parts = append(parts, "MERGE WHEN conditions", c.Condition, "UPDATE", c.UpdateAssigns, "VALUES", c.InsertValues)
		}
		return w.change(s.With, []parser.RangeVar{s.Target, s.Source}, s.ReturningOptions, append(parts, "RETURNING", s.Returning)...)
	}
	return nil
}

// change walks the parts of a data-modifying statement, given as pairs of clause
// and syntax tree, with its relations as one query level.
func (w *aggWalker) change(with *parser.WithClause, rels []parser.RangeVar, returning []parser.ReturningOption, parts ...any) error {
	names := []string{"excluded", "old", "new"}
	for _, o := range returning {
		names = append(names, o.Name)
	}
	for _, name := range names {
		rels = append(rels, parser.RangeVar{Schema: rels[0].Schema, Name: rels[0].Name, Alias: name})
	}
	sc := &aggScope{stmt: &parser.SelectStmt{With: with, From: rels}}
	w.scopes = append(w.scopes, sc)
	defer func() { w.scopes = w.scopes[:len(w.scopes)-1] }()
	if err := w.with(sc, with); err != nil {
		return err
	}
	for i := 0; i < len(parts); i += 2 {
		rows, isRows := parts[i+1].([][]parser.Expr)
		sc.oneRow, sc.merge = !isRows || len(rows) == 1, !isRows
		if v := reflect.ValueOf(parts[i+1]); v.IsValid() {
			if err := w.in(parts[i].(string), func() error { return w.walk(v) }); err != nil {
				return err
			}
		}
	}
	return nil
}

// ownAggCalls collects the calls that query level s, with ctx for its FROM, has
// to compute.
func ownAggCalls(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) (aggs []*parser.FuncCall, groupings []*parser.GroupingCall, err error) {
	w := &aggWalker{cat: cat, ctx: ctx}
	seen := map[string]bool{}
	w.call = func(e parser.Expr) error {
		l, err := w.aggLevel(e)
		if err != nil || l != len(w.scopes) {
			return err
		}
		switch x := e.(type) {
		case *parser.GroupingCall:
			if k := groupingCallKey(x); !seen[k] {
				seen[k] = true
				groupings = append(groupings, x)
			}
		case *parser.FuncCall:
			// M0125-0045: dedup on the QUALIFIED key so count(d1.y) and
			// count(d2.y) both survive collection. buildAggregateStage still
			// merges same-blind-key calls onto one slot unless the blind key
			// is contested, so plain repetition costs nothing extra.
			if k := qualifiedAggregateCallKey(x); !seen[k] {
				seen[k] = true
				aggs = append(aggs, x)
			}
		}
		return nil
	}
	for _, t := range s.Targets {
		if err := w.expr(t.Expr); err != nil {
			return nil, nil, err
		}
	}
	if err := w.expr(s.Having); err != nil {
		return nil, nil, err
	}
	for _, sb := range s.OrderBy {
		if err := w.expr(sb.Expr); err != nil {
			return nil, nil, err
		}
	}
	if err := w.exprs(s.DistinctOn); err != nil {
		return nil, nil, err
	}
	// M0146-0143: a named WINDOW clause's PARTITION BY / ORDER BY belongs to
	// this query level too (`... OVER w ... WINDOW w AS (ORDER BY sum(b))`).
	if err := w.walk(reflect.ValueOf(s.WindowClause)); err != nil {
		return nil, nil, err
	}
	return aggs, groupings, nil
}

// selectHasOwnAgg reports whether a target of s has an aggregate that s computes.
func selectHasOwnAgg(s *parser.SelectStmt, cat catalog.Catalog) (own bool) {
	w := &aggWalker{cat: cat, scopes: []*aggScope{{stmt: s}}}
	w.call = func(c parser.Expr) error {
		l, err := w.aggLevel(c)
		own = own || err == nil && l == len(w.scopes)-1
		return err
	}
	for _, t := range s.Targets {
		if w.expr(t.Expr) != nil {
			return false
		}
	}
	return own
}

// ownAggCall is a call in e that query level ctx has to compute, or nil.
func ownAggCall(e parser.Expr, ctx *resolveContext, cat catalog.Catalog) (own parser.Expr, err error) {
	w := &aggWalker{cat: cat, ctx: ctx}
	w.call = func(c parser.Expr) error {
		l, err := w.aggLevel(c)
		if err == nil && l == len(w.scopes) && own == nil {
			own = c
		}
		return err
	}
	err = w.expr(e)
	return own, err
}

// resolveOuterAgg returns the value of an aggregate or GROUPING call that belongs
// to a level above ctx, or nil if it belongs to ctx.
func resolveOuterAgg(e parser.Expr, ctx *resolveContext) (Expr, error) {
	if ctx == nil || ctx.parent == nil {
		return nil, nil
	}
	l, err := (&aggWalker{cat: ctx.cat, ctx: ctx}).aggLevel(e)
	if err != nil || l == 0 {
		return nil, err
	}
	owner, level := ctx, 0
	for ; l > 0 && owner.parent != nil; l-- {
		if !owner.lateralSibling {
			level++
		}
		owner = owner.parent
	}
	if owner.havingAgg == nil {
		// checkAggLevels has seen the statement, but not what a view or an SQL
		// function put there.
		return nil, aggNotAllowed(e, "WHERE")
	}
	r, err := resolveExprAfterAggregate(e, owner.havingAgg)
	if err != nil {
		return nil, err
	}
	return outerRefOf(r, level), nil
}

// groupedColumns makes the columns in e that a subquery reads from the level of
// agg, or with level 0 this level itself, columns of the aggregate's output.
// missing is one that is not grouped.
func (agg *aggregateSurface) groupedColumns(e Expr, level int) (out Expr, missing *ColumnRef) {
	out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
		var col *ColumnRef
		switch c := n.(type) {
		case *ColumnRef:
			if level != 0 {
				return n
			}
			col = c
		case *OuterColumnRef:
			if level == 0 || c.Level != level {
				return n
			}
			col = &ColumnRef{pos: c.pos, Index: c.Index, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx, DomainTypeOID: c.DomainTypeOID, DomainElemOID: c.DomainElemOID}
		default:
			return n
		}
		slot := agg.columnSlot(col)
		if slot < 0 {
			if missing == nil {
				missing = col
			}
			return n
		}
		grouped := agg.slotRef(slot, col.pos)
		grouped.DomainTypeOID, grouped.DomainElemOID = col.DomainTypeOID, col.DomainElemOID
		if level == 0 {
			return grouped
		}
		return outerRefOf(grouped, level)
	}})
	if !ok {
		panic("groupedColumns: a column reference is not cloneable") // columns, rows, COALESCE and casts
	}
	return out, missing
}

// groupedWholeRow is the row of the relation name after the aggregation. GROUP
// BY can have the row itself or, for a functional dependency, the primary key
// (check_ungrouped_columns).
func (agg *aggregateSurface) groupedWholeRow(pos int, row Expr, name string) (Expr, error) {
	for _, e := range []parser.Expr{parser.NewColumnRef(pos, []string{name}), parser.NewStarExpr(pos, "", name)} {
		if slot, ok := agg.groupByExpr[parserExprKey(e)]; ok && !agg.groupByAmbiguous[parserExprKey(e)] {
			return agg.slotRef(slot, pos), nil
		}
	}
	out, missing := agg.groupedColumns(row, 0)
	if missing != nil || !agg.rowIsDependent(row, name, 0) {
		return nil, &PlanError{Pos: pos, Code: "42803",
			Message: fmt.Sprintf("column \"%s.*\" must appear in the GROUP BY clause or be used in an aggregate function", name)}
	}
	return out, nil
}

// rowIsDependent reports whether the primary key of the relation name is grouped.
// Its row is a variable of its own: GROUP BY with all columns does not have it.
// The row of a join alias is one of columns (flatten_join_alias_vars).
func (agg *aggregateSurface) rowIsDependent(row Expr, name string, level int) bool {
	if u, _ := usingAliasOf(agg.input, name, ""); u != nil {
		return true
	}
	dependent := true
	walkExprRefs(row, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
		var col *ColumnRef
		switch c := n.(type) {
		case *ColumnRef:
			if level == 0 {
				col = c
			}
		case *OuterColumnRef:
			if level > 0 && c.Level == level {
				col = &ColumnRef{Index: c.Index, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
			}
		}
		if col != nil && !agg.prunedInputCols[col.Index] && !isColumnFunctionallyDetermined(col, agg) {
			dependent = false
		}
		return dependent
	}})
	return dependent
}

func (agg *aggregateSurface) slotRef(slot, pos int) *ColumnRef {
	sc := agg.output.schema[slot]
	return withDomain(&ColumnRef{pos: pos, Index: slot, Name: sc.Name, Type: sc.Type, SourceTableIdx: sc.SourceTableIdx}, sc.Domain)
}

// groupedOuterRef makes e, which a subquery reads from the level cur, read the
// row that cur has after its aggregation (check_ungrouped_columns).
func groupedOuterRef(e Expr, x *parser.ColumnRef, cur *resolveContext, level int) (Expr, error) {
	agg := cur.havingAgg
	if agg == nil {
		return e, nil
	}
	// PostgreSQL does not look for a grouped expression below its own level, so
	// the merged column of a FULL JOIN is not one here.
	_, row := e.(*RowExpr)
	out, missing := agg.groupedColumns(e, level)
	if missing == nil && (!row || agg.rowIsDependent(e, x.Column, level)) {
		return out, nil
	}
	name := x.Column + ".*"
	if !row {
		name = agg.columnName(missing)
	}
	return nil, &PlanError{Pos: x.Pos(), Code: "42803", Message: "subquery uses ungrouped column \"" + name + "\" from outer query"}
}

// outerRefOf is a column of an outer query's row, as a subquery reads it.
func outerRefOf(e Expr, level int) Expr {
	if level == 0 {
		return e
	}
	switch c := e.(type) {
	case *ColumnRef:
		return &OuterColumnRef{pos: c.pos, Level: level, Index: c.Index, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx,
			DomainTypeOID: c.DomainTypeOID, DomainElemOID: c.DomainElemOID}
	case *OuterColumnRef:
		out := *c
		out.Level += level
		return &out
	}
	return e
}
