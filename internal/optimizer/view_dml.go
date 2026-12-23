package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// viewCmds are the commands a statement does to a view: one, or for a MERGE
// those of its actions.
type viewCmds uint8

const (
	viewCmdInsert viewCmds = 1 << iota
	viewCmdUpdate
	viewCmdDelete
	viewCmdMerge
)

// viewActions is in the order in which MERGE reports a missing trigger.
var viewActions = []struct {
	cmd             viewCmds
	event           string
	verb, ing, trig string
}{
	{viewCmdInsert, "insert", "insert into", "inserting into", "INSERT"},
	{viewCmdUpdate, "update", "update", "updating", "UPDATE"},
	{viewCmdDelete, "delete", "delete from", "deleting from", "DELETE"},
}

// hasInsteadOf is view_has_instead_trigger: v has a trigger for each command.
func hasInsteadOf(v *catalog.Table, cmds viewCmds) bool {
	for _, a := range viewActions {
		if cmds&a.cmd != 0 && !HasRowTrigger(v, catalog.TriggerInsteadOf, a.event) {
			return false
		}
	}
	return true
}

// viewTarget is a view that is the target of a statement (rewriteTargetView).
// The statement goes through levels, the first of which is the view itself, to
// base: a table, or a view whose INSTEAD OF triggers do the work.
type viewTarget struct {
	levels []viewLevel
	base   *catalog.Table
	cmds   viewCmds
	cat    catalog.Catalog
}

type viewLevel struct {
	view *catalog.Table
	from parser.RangeVar
	// Of each column of view: its expression, its position in the relation it
	// is a column of, or -1, and in base; and why it has none.
	exprs    []parser.Expr
	next, at []int
	why      []string
}

// resolveViewTarget walks from v to what a statement on v changes. The error is
// that of a view that cannot be changed. Callers handle a materialized view.
func resolveViewTarget(v *catalog.Table, cat catalog.Catalog, cmds viewCmds, pos int) (*viewTarget, error) {
	t := &viewTarget{cmds: cmds, cat: cat}
	for depth := 0; ; depth++ {
		if v.View == nil || v.IsMatView || hasInsteadOf(v, cmds) {
			t.base = v
			break
		}
		cat = ViewCatalog(cat, v)
		lvl, below, why := viewLevelOf(v, cat, cmds)
		if why == "" && depth > 1000 {
			why = "Views that do not select from a single table or view are not automatically updatable."
		}
		if why != "" {
			return nil, viewNotUpdatableError(pos, v, cmds, why)
		}
		if cmds&viewCmdMerge != 0 {
			for _, a := range viewActions {
				if cmds&a.cmd != 0 && hasInsteadOf(v, a.cmd) {
					return nil, &PlanError{Code: "0A000", Message: fmt.Sprintf("cannot merge into view \"%s\"", v.Name),
						Detail: "MERGE is not supported for views with INSTEAD OF triggers for some actions but not all.",
						Hint:   "To enable merging into the view, either provide a full set of INSTEAD OF triggers or drop the existing INSTEAD OF triggers."}
				}
			}
		}
		t.levels = append(t.levels, lvl)
		v = below
	}
	for k := len(t.levels) - 1; k >= 0; k-- {
		lvl := &t.levels[k]
		lvl.at = append([]int(nil), lvl.next...)
		if k+1 < len(t.levels) {
			for i, n := range lvl.next {
				if n >= 0 {
					lvl.at[i] = t.levels[k+1].at[n]
				}
			}
		}
	}
	return t, nil
}

// viewLevelOf is view_query_is_auto_updatable, with the columns of the view and
// the relation it selects from.
func viewLevelOf(tbl *catalog.Table, cat catalog.Catalog, cmds viewCmds) (lvl viewLevel, from *catalog.Table, why string) {
	v := tbl.View
	refuse := func(why string) (viewLevel, *catalog.Table, string) { return viewLevel{}, nil, why }
	const notSingle = "Views that do not select from a single table or view are not automatically updatable."
	switch {
	case v.SetOp != nil || v.SetOpOperand != nil:
		return refuse("Views containing UNION, INTERSECT, or EXCEPT are not automatically updatable.")
	case v.Distinct || len(v.DistinctOn) > 0:
		return refuse("Views containing DISTINCT are not automatically updatable.")
	case len(v.GroupBy) > 0 || v.GroupingSets != nil:
		return refuse("Views containing GROUP BY are not automatically updatable.")
	case v.Having != nil:
		return refuse("Views containing HAVING are not automatically updatable.")
	case v.With != nil:
		return refuse("Views containing WITH are not automatically updatable.")
	case v.Limit != nil || v.Offset != nil:
		return refuse("Views containing LIMIT or OFFSET are not automatically updatable.")
	}
	for _, t := range v.Targets {
		if exprHasAggregate(t.Expr) || exprHasUserAggregate(t.Expr, cat) {
			return refuse("Views that return aggregate functions are not automatically updatable.")
		}
	}
	for _, t := range v.Targets {
		if parserExprHasWindowFunc(t.Expr) {
			return refuse("Views that return window functions are not automatically updatable.")
		}
	}
	for _, t := range v.Targets {
		if analyzer.ExprHasSRF(t.Expr, cat) {
			return refuse("Views that return set-returning functions are not automatically updatable.")
		}
	}
	if len(v.ValuesRows) > 0 || len(v.From) != 1 || hasJoinClauses(v.FromExprs) {
		return refuse(notSingle)
	}
	rv := v.From[0]
	if rv.Subquery != nil || rv.TableFunc != nil {
		return refuse(notSingle)
	}
	// CreateView marks every view Virtual; a virtual relation that is not a view
	// is a system catalog that is computed.
	b, found := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	if !found || b.Virtual && b.View == nil || b.IsMatView || b.IsSequence {
		return refuse(notSingle)
	}
	if rv.TableSample != nil {
		return refuse("Views containing TABLESAMPLE are not automatically updatable.")
	}
	lvl = viewLevel{view: tbl, from: rv}
	if !lvl.columns(aliasedTable(rv, b)) {
		return refuse(notSingle)
	}
	if cmds&(viewCmdInsert|viewCmdUpdate) != 0 {
		updatable := false
		for _, n := range lvl.next {
			updatable = updatable || n >= 0
		}
		if !updatable {
			return refuse("Views that have no updatable columns are not automatically updatable.")
		}
	}
	return lvl, b, ""
}

// columns finds out what the columns of the view are in b, the relation the view
// selects from (view_col_is_auto_updatable). The names of the view's columns do
// not matter here: they can be given apart from the query, or changed.
func (lvl *viewLevel) columns(b *catalog.Table) bool {
	targets, width := lvl.view.View.Targets, len(lvl.view.Columns)
	stars := 0
	for _, t := range targets {
		if _, ok := t.Expr.(*parser.StarExpr); ok {
			stars++
		}
	}
	add := func(e parser.Expr, next int, why string) {
		lvl.exprs, lvl.next, lvl.why = append(lvl.exprs, e), append(lvl.next, next), append(lvl.why, why)
	}
	for _, t := range targets {
		switch e := t.Expr.(type) {
		case *parser.StarExpr:
			// The stored query keeps the star as written. It stands for the
			// columns that b had then, which are the first ones it has now
			// (M0134-0002 slice 1, bug #17811).
			n := -1
			if stars == 1 {
				n = width - (len(targets) - 1)
			}
			for i, c := range b.Columns {
				if c.Dropped {
					continue
				}
				if n == 0 {
					break
				}
				n--
				add(parser.NewColumnRef(e.Pos(), []string{c.Name}), i, "")
			}
		case *parser.ColumnRef:
			next, why := -1, "View columns that are not columns of their base relation are not updatable."
			if cr := e; cr.Table == "" || strings.EqualFold(cr.Table, lvl.from.Name) && lvl.from.Alias == "" || strings.EqualFold(cr.Table, lvl.from.Alias) {
				for i, c := range b.Columns {
					if !c.Dropped && strings.EqualFold(c.Name, cr.Column) {
						next, why = i, ""
						break
					}
				}
				if next < 0 && isSystemColumn(cr.Column) {
					why = "View columns that refer to system columns are not updatable."
				} else if next < 0 && cr.Table == "" && strings.EqualFold(cr.Column, fromAlias(lvl.from)) {
					why = "View columns that return whole-row references are not updatable."
				}
			}
			add(e, next, why)
		default:
			add(e, -1, "View columns that are not columns of their base relation are not updatable.")
		}
	}
	return len(lvl.next) == width
}

// fromAlias is the name of a FROM item in its query.
func fromAlias(rv parser.RangeVar) string {
	if rv.Alias != "" {
		return rv.Alias
	}
	return rv.Name
}

// checkAssigned verifies that the columns a statement assigns can be, and that
// each of the lists, one for each action, assigns a column of base only once.
func (t *viewTarget) checkAssigned(lists ...[]string) error {
	ords := make([][]int, len(lists))
	for k, lvl := range t.levels {
		modified := make([]bool, len(lvl.view.Columns))
		for l, names := range lists {
			if k == 0 {
				for _, name := range names {
					for i, c := range lvl.view.Columns {
						if strings.EqualFold(c.Name, name) {
							ords[l] = append(ords[l], i)
						}
					}
				}
			}
			for _, i := range ords[l] {
				modified[i] = true
			}
		}
		if t.cmds&viewCmdInsert != 0 {
			for i := range lvl.view.Columns {
				modified[i] = modified[i] || ColumnDefault(t.cat, lvl.view, i) != nil
			}
		}
		for i, m := range modified {
			if m && lvl.next[i] < 0 {
				verb := "merge into"
				switch t.cmds {
				case viewCmdInsert:
					verb = "insert into"
				case viewCmdUpdate:
					verb = "update"
				}
				return &PlanError{Code: "0A000", Detail: lvl.why[i],
					Message: fmt.Sprintf("cannot %s column \"%s\" of view \"%s\"", verb, lvl.view.Columns[i].Name, lvl.view.Name)}
			}
		}
		for l := range ords {
			seen := map[int]int{}
			for j, i := range ords[l] {
				n := lvl.next[i]
				if by, ok := seen[n]; ok {
					name := t.below(k).Columns[n].Name
					if by == i {
						name = lvl.view.Columns[i].Name
					}
					return &PlanError{Code: "42601", Message: fmt.Sprintf("multiple assignments to same column \"%s\"", name)}
				}
				seen[n] = i
				ords[l][j] = n
			}
		}
	}
	return nil
}

// below is the relation that level k selects from.
func (t *viewTarget) below(k int) *catalog.Table {
	if k+1 < len(t.levels) {
		return t.levels[k+1].view
	}
	return t.base
}

// viewColumn is a column of a view that has no name of its own in the view's
// base table: an expression, or a column that the view shows twice.
type viewColumn struct {
	name string
	view *catalog.Table
	expr parser.Expr
	from *rangeBinding // what expr reads
}

// binding is how the columns of level k are found in a row of base; k is
// len(levels) for base itself. The names of prefer win if a column of base has
// several.
//
// The binding's table is base with the names that its columns have in the view,
// so that a statement written with the view's names resolves to rows of base. A
// column that the view does not show has no name.
func (t *viewTarget) binding(k int, prefer []string) rangeBinding {
	if k == len(t.levels) {
		return rangeBinding{table: t.base, sourceIdx: 1, view: t.base.View != nil}
	}
	lvl := t.levels[k]
	proxy := *t.base
	proxy.RowTypeOID = lvl.view.RowTypeOID
	proxy.Columns = append([]catalog.Column(nil), t.base.Columns...)
	for i := range proxy.Columns {
		proxy.Columns[i].Name = ""
	}
	b := rangeBinding{table: &proxy, base: t.base, sourceIdx: 1, view: true, star: make([]int, len(lvl.at))}
	name := func(i int) bool {
		at := lvl.at[i]
		if at < 0 || proxy.Columns[at].Name != "" {
			return false
		}
		proxy.Columns[at].Name, b.star[i] = lvl.view.Columns[i].Name, at
		return true
	}
	named := make([]bool, len(lvl.at))
	for _, p := range prefer {
		for i, c := range lvl.view.Columns {
			if strings.EqualFold(c.Name, p) {
				named[i] = named[i] || name(i)
			}
		}
	}
	var from *rangeBinding
	for i, c := range lvl.view.Columns {
		if named[i] || name(i) {
			continue
		}
		if from == nil {
			from = new(rangeBinding)
			*from = t.source(k)
		}
		b.viewCols = append(b.viewCols, viewColumn{name: c.Name, view: lvl.view, expr: lvl.exprs[i], from: from})
		b.star[i] = -len(b.viewCols)
	}
	return b
}

// source is the binding of what level k selects from, with the names that its
// query uses.
func (t *viewTarget) source(k int) rangeBinding {
	b, from := t.binding(k+1, nil), t.levels[k].from
	b.alias = fromAlias(from)
	if len(from.Columns) == 0 {
		return b
	}
	if b.base == nil {
		b.table, b.base = aliasedTable(from, b.table), b.table
		return b
	}
	b.viewCols = slices.Clone(b.viewCols)
	for i, name := range from.Columns { // table is a copy already
		if i >= len(b.star) {
			break
		}
		if at := b.star[i]; at >= 0 {
			b.table.Columns[at].Name = name
		} else {
			b.viewCols[-1-at].name = name
		}
	}
	return b
}

// aliasedTable is tbl with the column names that the FROM item rv gives it, to
// look up names of the query. Indexes and the like have the names of tbl.
func aliasedTable(rv parser.RangeVar, tbl *catalog.Table) *catalog.Table {
	if len(rv.Columns) == 0 || len(rv.Columns) > len(tbl.Columns) {
		return tbl
	}
	out := *tbl
	out.Columns = slices.Clone(tbl.Columns)
	for i, name := range rv.Columns {
		out.Columns[i].Name = name
	}
	return &out
}

// viewColumnAt resolves the column that star has i < 0 for, in a query level
// below that of the binding.
func (b *rangeBinding) viewColumnAt(i int, ctx *resolveContext, level int) (Expr, error) {
	c := b.viewCols[-1-i]
	from := *c.from
	from.offset, from.sourceIdx, from.ctidColIdx = b.offset, b.sourceIdx, b.ctidColIdx
	sub := newResolveContext([]rangeBinding{from}, nil, ctx.settings)
	sub.cat, sub.rtScope = ViewCatalog(ctx.cat, c.view), rtableScopeFrom(ctx)
	for ; level > 0; level-- {
		sub = &resolveContext{parent: sub, cat: sub.cat, rtScope: sub.rtScope, settings: ctx.settings}
	}
	restore := hideStatementScope(ctx.cat)
	e, err := resolveExpr(c.expr, sub)
	restore()
	if err == nil && b.mergeRowKind > 0 {
		e = &ReturningExpr{pos: e.Pos(), IsOld: b.mergeRowKind == 1, Arg: e}
	}
	return e, err
}

// relation is the table as plans know it: base, or table without one. table is
// only for looking up the names of the statement.
func (b *rangeBinding) relation() *catalog.Table {
	if b.base != nil {
		return b.base
	}
	return b.table
}

// columnName is the name of the i-th column in plans.
func (b *rangeBinding) columnName(i int) string { return b.relation().Columns[i].Name }

// viewColumnNamed is viewColumnAt for a name; nil if there is none.
func (b *rangeBinding) viewColumnNamed(name string, ctx *resolveContext, level int) (Expr, error) {
	for i, c := range b.viewCols {
		if strings.EqualFold(c.name, name) {
			return b.viewColumnAt(-1-i, ctx, level)
		}
	}
	return nil, nil
}

// keepSublinks makes the sublinks in e stay subplans: the pull-up resolves their
// queries again, among the relations and CTEs of the statement.
func keepSublinks(e Expr) {
	walkForeignExpr(e, func(x Expr) {
		if in, ok := x.(*InExpr); ok {
			in.Subquery = nil
		} else if ex, ok := x.(*ExistsExpr); ok {
			ex.Subquery = nil
		}
	})
}

// quals resolves the WHERE clauses of the levels:
//
//   - all is what a row of base has to meet to be seen through all of them.
//   - checked is what WITH CHECK OPTION enforces for a new row (rewriteHandler.c,
//     rewriteTargetView): CASCADED applies to all levels below, LOCAL to its own.
//     It is nil if no level asks for a check. The lowest level comes first, and
//     names has the view of each operand.
func (t *viewTarget) quals(pos int, ps PlannerSettings) (all, checked Expr, names []string, err error) {
	defer hideStatementScope(t.cat)()
	cascaded := false
	cat := t.cat
	for k, lvl := range t.levels {
		cat = ViewCatalog(cat, lvl.view)
		var q Expr
		if lvl.view.View.Where != nil {
			b := t.source(k)
			ctx := newResolveContext([]rangeBinding{b}, tableSchemaWithSource(b.table, 1), ps)
			ctx.cat = cat
			if q, err = resolveExpr(lvl.view.View.Where, ctx); err != nil {
				return nil, nil, nil, err
			}
			keepSublinks(q)
		}
		all = andExpr(pos, all, q)
		if q != nil && (lvl.view.CheckOption != "" || cascaded) {
			checked, names = andExpr(pos, q, checked), append([]string{lvl.view.Name}, names...)
		}
		cascaded = cascaded || lvl.view.CheckOption == "cascaded"
	}
	return all, checked, names, nil
}

// defaults are the DEFAULTs that the views have for columns of base when a row
// is inserted: that of the first level that has one.
func (t *viewTarget) defaults() map[int]parser.Expr {
	out := map[int]parser.Expr{}
	for _, lvl := range t.levels {
		for i := range lvl.view.Columns {
			at := lvl.at[i]
			if at < 0 || out[at] != nil {
				continue
			}
			if d := ColumnDefault(t.cat, lvl.view, i); d != nil {
				out[at] = d
			}
		}
	}
	return out
}

func (t *viewTarget) chain() []*catalog.Table {
	var out []*catalog.Table
	for _, lvl := range t.levels {
		out = append(out, lvl.view)
	}
	return out
}

// dmlTarget is the target of a statement, after it has gone through views.
type dmlTarget struct {
	tbl *catalog.Table // what is changed
	// If the statement names a view:
	chain       []*catalog.Table // the views it goes through
	view        *viewTarget
	proxy       *catalog.Table // see viewTarget.binding
	star        []int
	cols        []viewColumn
	qual, check Expr
	checkNames  []string
	// The name of the target in the statement.
	alias string
	only  bool // ONLY, for a view that in its definition
}

// planDMLTarget finds the table that a statement on tbl changes. lists are the
// columns it assigns, one list for each action.
func planDMLTarget(tbl *catalog.Table, rv parser.RangeVar, cat catalog.Catalog, cmds viewCmds, ps PlannerSettings, pos int, lists ...[]string) (dmlTarget, error) {
	d := dmlTarget{tbl: tbl, alias: rv.Alias, only: rv.Only}
	if tbl.IsMatView {
		return d, &PlanError{Pos: pos, Code: "42809", Message: fmt.Sprintf("cannot change materialized view \"%s\"", tbl.Name)}
	}
	if tbl.View == nil {
		return d, nil
	}
	if d.alias == "" {
		// The table's name is that of base.
		d.alias = tbl.Name
	}
	t, err := resolveViewTarget(tbl, cat, cmds, pos)
	if err != nil {
		return d, err
	}
	d.view, d.tbl = t, t.base
	if len(t.levels) == 0 {
		d.only = false
		return d, nil
	}
	d.only = t.levels[len(t.levels)-1].from.Only
	if err := t.checkAssigned(lists...); err != nil {
		return d, err
	}
	d.chain = t.chain()
	if d.qual, d.check, d.checkNames, err = t.quals(pos, ps); err != nil {
		return d, err
	}
	var prefer []string
	for _, l := range lists {
		prefer = append(prefer, l...)
	}
	b := t.binding(0, prefer)
	d.proxy, d.star, d.cols = b.table, b.star, b.viewCols
	return d, nil
}

// scope is the table whose names the statement uses.
func (d *dmlTarget) scope() *catalog.Table {
	if d.proxy != nil {
		return d.proxy
	}
	return d.tbl
}

// bind completes the binding of the target.
func (d *dmlTarget) bind(b *rangeBinding) {
	b.star, b.viewCols, b.view = d.star, d.cols, d.view != nil
	if d.proxy != nil {
		b.base = d.tbl
	}
}

func (d *dmlTarget) binding() rangeBinding {
	b := rangeBinding{table: d.scope(), alias: d.alias, sourceIdx: 1}
	d.bind(&b)
	return b
}

// rows plans the scan of a target that is a view with INSTEAD OF triggers. where
// is a condition in the statement's names, for a target without other views.
func (d *dmlTarget) rows(pos int, where parser.Expr, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	name := d.tbl.ExplicitName()
	alias := d.tbl.Name
	if len(d.chain) == 0 {
		alias = d.alias
	}
	s := parser.NewSelectStmt(pos)
	rv := parser.NewRangeVar(pos, name.Schema, name.Name, alias)
	s.From = []parser.RangeVar{rv}
	s.FromExprs = []parser.FromExpr{{Base: rv}}
	s.Targets = []parser.ResTarget{{Expr: parser.NewStarExpr(pos, "", "")}}
	s.Where = where
	return planSelectWithSettings(s, cat, ps, scope)
}

// condRows is rows for the rows that meet the statement's condition and those of
// the views in between.
func (d *dmlTarget) condRows(pos int, where parser.Expr, ctx *resolveContext, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	if len(d.chain) == 0 {
		return d.rows(pos, where, cat, ps, scope)
	}
	node, err := d.rows(pos, nil, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	pred := d.qual
	if where != nil {
		w, err := resolveExpr(where, ctx)
		if err != nil {
			return nil, err
		}
		if err := requireBoolean(w, "WHERE"); err != nil {
			return nil, err
		}
		pred = andExpr(pos, pred, w)
	}
	if pred != nil {
		node = &Filter{pos: pos, Child: node, Predicate: pred}
	}
	return node, nil
}

// firstColumns are the names of the first n columns of tbl, which an INSERT
// without a column list assigns.
func firstColumns(tbl *catalog.Table, n int) []string {
	var out []string
	for i := range tbl.Columns {
		if len(out) == n {
			break
		}
		if !tbl.Columns[i].Dropped {
			out = append(out, tbl.Columns[i].Name)
		}
	}
	return out
}

// assignedColumns are the columns of a SET list, one with subscripts only once.
func assignedColumns(set []parser.UpdateAssign) []string {
	var out []string
	parts := map[string]bool{}
	for _, a := range set {
		switch {
		case len(a.Columns) > 0:
			out = append(out, a.Columns...)
		case a.Subscript == nil:
			out = append(out, a.Column)
		case !parts[a.Column]:
			parts[a.Column] = true
			out = append(out, a.Column)
		}
	}
	return out
}

// rewriteViewInsertDefaults replaces the DEFAULTs in the rows of an INSERT into
// a view with that of the first level that has one, as if they were left out.
// It leaves a view with INSTEAD OF triggers to the caller: it is like a table.
func rewriteViewInsertDefaults(s *parser.InsertStmt, v *catalog.Table, cat catalog.Catalog) (done bool, err error) {
	t, err := resolveViewTarget(v, cat, viewCmdInsert, s.Pos())
	if err == nil && len(t.levels) == 0 {
		return false, nil
	}
	var defaults map[int]parser.Expr
	if err == nil {
		defaults = t.defaults()
	}
	if s.DefaultValues {
		s.Rows, s.DefaultValues = [][]parser.Expr{{}}, false
	}
	at := make([]int, 0, len(v.Columns))
	column := func(i int) {
		if t == nil {
			at = append(at, -1)
		} else {
			at = append(at, t.levels[0].at[i])
		}
	}
	if len(s.Columns) == 0 {
		for i := range v.Columns {
			column(i)
		}
	}
	for _, name := range s.Columns {
		c, ok := cat.LookupColumn(v, name)
		if !ok {
			t = nil // planInsert reports it
			at = append(at, -1)
			continue
		}
		column(c.Ordinal)
	}
	for ri, r := range s.Rows {
		copied := false
		for i, e := range r {
			_, marker := e.(*parser.DefaultMarker)
			known := t != nil && i < len(at) && at[i] >= 0
			if known && !marker {
				own, err := insertsDefault(&t.base.Columns[at[i]], s.Overriding)
				if err != nil {
					return true, err
				}
				marker = own
			}
			if !marker {
				continue
			}
			if !copied {
				r, copied = slices.Clone(r), true
				s.Rows[ri] = r
			}
			r[i] = &parser.NullConst{}
			if known {
				def, err := viewDefault(defaults, t.base, at[i], s.Overriding)
				if err != nil {
					return true, err
				}
				if r[i] = def; def == nil {
					r[i] = defaultMarkerReplacement(cat, t.base, at[i])
				}
			}
		}
	}
	return true, nil
}

// withQual is node with one more condition, in the Filter that node may be.
func withQual(node Node, qual Expr) Node {
	if f, ok := node.(*Filter); ok {
		c := *f
		c.Predicate = andExpr(f.pos, qual, f.Predicate)
		return &c
	}
	return &Filter{pos: node.Pos(), Child: node, Predicate: qual}
}

// andExpr combines two possibly-nil boolean Exprs with AND, returning
// whichever side is non-nil when the other is absent.
func andExpr(pos int, left, right Expr) Expr {
	if left == nil {
		return right
	}
	if right == nil {
		return left
	}
	return &BinaryOp{pos: pos, Op: parser.OpAnd, Left: left, Right: right}
}

// viewNotUpdatableError is error_view_not_updatable.
func viewNotUpdatableError(pos int, v *catalog.Table, cmds viewCmds, detail string) *PlanError {
	for _, a := range viewActions {
		if cmds&a.cmd == 0 || hasInsteadOf(v, a.cmd) {
			continue
		}
		hint := fmt.Sprintf("To enable %s the view, provide an INSTEAD OF %s trigger or an unconditional ON %s DO INSTEAD rule.", a.ing, a.trig, a.trig)
		if cmds&viewCmdMerge != 0 {
			hint = fmt.Sprintf("To enable %s the view using MERGE, provide an INSTEAD OF %s trigger.", a.ing, a.trig)
		}
		return &PlanError{Pos: pos, Code: "55000", Message: fmt.Sprintf("cannot %s view \"%s\"", a.verb, v.Name), Detail: detail, Hint: hint}
	}
	return &PlanError{Pos: pos, Code: "XX000", Message: fmt.Sprintf("view \"%s\" is not updatable", v.Name)}
}
