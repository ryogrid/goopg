package optimizer

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// RelPermission is what a statement needs on one relation of its range table
// (RTEPermissionInfo). It is taken from the statement as parsed: relations and
// columns that the planner drops count too, and inheritance children do not.
type RelPermission struct {
	Table *catalog.Table
	// Role is checked instead of the user who runs the statement if RoleSet
	// (checkAsUser): the owner of the view that names the relation. A plan is
	// shared by all sessions, so the running user is known only at execution.
	Role    uint32
	RoleSet bool

	Select, Insert, Update, Delete bool
	// RowLock: Update is there for FOR UPDATE or FOR SHARE only. Copy: the
	// statement is COPY.
	RowLock, Copy bool
	// The columns read and written as indexes into Table.Columns. No column at
	// all means that a right on any column is enough.
	Selected, Inserted, Updated []int
	// AllColumns is a whole-row reference.
	AllColumns bool
	// SystemColumns are the names of those read.
	SystemColumns []string

	depth int
	// ctes are the CTEs around the relation. One that nothing refers to is not
	// planned, and asks for nothing (SS_process_ctes).
	ctes []*permOutput
}

// planPermissions is embedded in the nodes that can be the top of a plan.
type planPermissions struct {
	perms   *[]RelPermission
	schemas *[]parser.ObjectName
	// private says that the plan has values that hold for its session only.
	private bool
	// serial says that no part of the plan may run in a parallel worker.
	serial bool
}

func (p *planPermissions) setSerial()                       { p.serial = true }
func (p *planPermissions) isSerial() bool                   { return p.serial }
func (p *planPermissions) setPrivate()                      { p.private = true }
func (p *planPermissions) isPrivate() bool                  { return p.private }
func (p *planPermissions) relPermissions() *[]RelPermission { return p.perms }
func (p *planPermissions) schemaRefs() []parser.ObjectName {
	if p.schemas == nil {
		return nil
	}
	return *p.schemas
}
func (p *planPermissions) setRelPermissions(l *[]RelPermission, schemas []parser.ObjectName) {
	p.perms, p.schemas = l, &schemas
}

type permissionHolder interface {
	setPrivate()
	isPrivate() bool
	setSerial()
	isSerial() bool
	relPermissions() *[]RelPermission
	schemaRefs() []parser.ObjectName
	setRelPermissions(*[]RelPermission, []parser.ObjectName)
}

// PlanPermissions returns the permissions of the statement that n is the plan
// of, and whether n has a list at all.
func PlanPermissions(n Node) ([]RelPermission, bool) {
	if h := findPermissions(n); h != nil {
		return *h.relPermissions(), true
	}
	return nil, false
}

// PlanSchemas returns the names that the statement looks up in a schema it
// names, which needs USAGE on that.
func PlanSchemas(n Node) []parser.ObjectName {
	if h := findPermissions(n); h != nil {
		return h.schemaRefs()
	}
	return nil
}

func findPermissions(n Node) permissionHolder {
	if n == nil {
		return nil
	}
	if h, ok := n.(permissionHolder); ok && h.relPermissions() != nil {
		return h
	}
	for _, c := range PlanChildren(n) {
		if p := findPermissions(c); p != nil {
			return p
		}
	}
	return nil
}

// PlanIsPrivate reports whether no other session may use the plan n.
func PlanIsPrivate(n Node) bool {
	h, ok := n.(permissionHolder)
	return ok && h.isPrivate()
}

// stampPermissions hangs perms on the top of a finished plan. A top that cannot
// carry them must not run unchecked.
func stampPermissions(n Node, perms []RelPermission, schemas []parser.ObjectName) error {
	if h, ok := n.(permissionHolder); ok {
		h.setRelPermissions(&perms, schemas)
		return nil
	}
	if len(perms) > 0 {
		return &PlanError{Code: "XX000", Message: "no place for the permissions of a " + reflect.TypeOf(n).String()}
	}
	return nil
}

// statementPermissions lists the relations of stmt with what it needs on them.
// It resolves names only, and reports no error: the planner does. A name that it
// cannot resolve counts for every relation that could have it. The one error is
// a view that reads itself, which cannot be planned.
func statementPermissions(stmt parser.Stmt, cat catalog.Catalog) ([]RelPermission, error) {
	switch stmt.(type) {
	case *parser.CreateTableStmt, *parser.CreateMatViewStmt, *parser.DeclareCursorStmt:
		return nil, nil // their query is planned, and checked, on its own
	}
	c := &permCollector{cat: cat}
	var outer *permScope
	if st := planStateOf(cat); st != nil && len(st.named) > 0 {
		outer = &permScope{ctes: map[string]*permOutput{}}
		for _, s := range st.named {
			o := &permOutput{}
			for _, col := range s.Columns {
				o.cols = append(o.cols, col.Name)
			}
			outer.ctes[s.Name] = o
		}
	}
	c.statement(stmt, outer)
	if c.circle != nil {
		return nil, &PlanError{Code: "42P17", Message: fmt.Sprintf("infinite recursion detected in rules for relation \"%s\"", c.circle.Name)}
	}
	out := make([]RelPermission, 0, len(c.perms))
	for _, p := range c.perms {
		if slices.ContainsFunc(p.ctes, func(o *permOutput) bool { return !o.used }) {
			continue
		}
		if p.Select || p.Insert || p.Update || p.Delete {
			out = append(out, *p)
		}
	}
	// The rewriter adds the relations of a view after those of the query.
	slices.SortStableFunc(out, func(a, b RelPermission) int { return a.depth - b.depth })
	return out, nil
}

// circularView reports a view that reads itself.
func circularView(v *catalog.Table, cat catalog.Catalog) bool {
	c := &permCollector{cat: cat}
	c.viewBody(v)
	return c.circle != nil
}

// checkSchemaUsage is the check of LookupExplicitNamespace for the names of a
// statement. It comes before the planner says what the schema holds.
func checkSchemaUsage(refs []parser.ObjectName, cat catalog.Catalog) error {
	sp := searchPathOf(cat)
	if sp == nil || sp.Usage == nil {
		return nil
	}
	for _, n := range refs {
		if !sp.Usage(n.Schema) {
			return &PlanError{Code: "42501", Pos: n.Pos(), Message: "permission denied for schema " + n.Schema}
		}
	}
	return nil
}

// checkConstant is checkSchemaUsage for a literal without a type that becomes a value
// of the type typ, unless it was one already when a view or a default was made.
func checkConstant(cat catalog.Catalog, e Expr, typ string) error {
	lit, ok := e.(*StringConst)
	if !ok || !strings.HasPrefix(typ, "reg") {
		return nil
	}
	sp := searchPathOf(cat)
	if sp != nil && sp.Resolved {
		return nil
	}
	refs := slices.DeleteFunc(parser.ConstantSchemaRefs(typ, lit.Value, lit.pos), func(n parser.ObjectName) bool {
		return catalog.IsStoredName(n.Schema)
	})
	if st := planStateOf(cat); st != nil && !st.inView {
		st.schemas = append(st.schemas, refs...)
	}
	return checkSchemaUsage(refs, cat)
}

// ignoreSchemaUsage is for the body of a view: its names were looked up when
// it was created.
func ignoreSchemaUsage(cat catalog.Catalog) func() {
	if sp := searchPathOf(cat); sp != nil {
		return sp.IgnoreUsage()
	}
	return func() {}
}

func searchPathOf(cat catalog.Catalog) *catalog.SearchPathCatalog {
	for cat != nil {
		if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
			return sp
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return nil
		}
		cat = u.Unwrap()
	}
	return nil
}

type permCollector struct {
	cat     catalog.Catalog
	perms   []*RelPermission
	role    uint32
	roleSet bool
	views   []uint32       // the views being expanded (activeRIRs)
	circle  *catalog.Table // the first view found in its own expansion
	depth   int
	ctes    []*permOutput // the CTEs being read
}

// permScope is one query level, or part of one while its FROM is read.
type permScope struct {
	parent  *permScope
	rels    []permRel
	ctes    map[string]*permOutput
	outputs []string // the names of the select list
}

// permRel is an entry of FROM.
type permRel struct {
	table, schema string // the relation's own name
	alias         string
	cols          []string
	open          bool // there may be more columns than cols
	perm          *RelPermission
	below         []*RelPermission // the relations in the FROM of a subquery
	parts         []permRel        // the relations of a join with an alias
}

// permOutput is what a subquery returns.
type permOutput struct {
	cols  []string
	open  bool
	below []*RelPermission
	used  bool // a CTE that something refers to
}

func (c *permCollector) add(t *catalog.Table) *RelPermission {
	p := &RelPermission{Table: t, Role: c.role, RoleSet: c.roleSet, depth: c.depth, ctes: slices.Clip(c.ctes)}
	c.perms = append(c.perms, p)
	return p
}

func (c *permCollector) lookup(rv parser.RangeVar) *catalog.Table {
	t, ok := c.cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	if !ok {
		if t, ok = toastTable(c.cat, rv.Schema, rv.Name); !ok {
			return nil
		}
	}
	return t
}

func (c *permCollector) statement(stmt parser.Stmt, sc *permScope) *permOutput {
	switch s := stmt.(type) {
	case *parser.SelectStmt:
		return c.query(s, sc)
	case *parser.InsertStmt:
		return c.insert(s, sc)
	case *parser.UpdateStmt:
		return c.update(s, sc)
	case *parser.DeleteStmt:
		return c.delete(s, sc)
	case *parser.MergeStmt:
		return c.merge(s, sc)
	case *parser.ExplainStmt:
		return c.statement(s.Inner, sc)
	case *parser.CreateTableStmt:
		if s.SelectSource != nil {
			c.query(s.SelectSource, sc)
		}
	case *parser.CreateMatViewStmt:
		if s.Query != nil {
			c.query(s.Query, sc)
		}
	case *parser.DeclareCursorStmt:
		return c.statement(s.Query, sc)
	case *parser.CopyStmt:
		switch {
		case s.Query != nil:
			c.query(s.Query, sc)
		case s.QueryDML != nil:
			c.statement(s.QueryDML, sc)
		default:
			c.copyTable(s)
		}
	}
	return &permOutput{open: true}
}

func (c *permCollector) copyTable(s *parser.CopyStmt) {
	t, ok := c.cat.LookupTable(s.Table)
	if !ok {
		return
	}
	r := c.relation(t, parser.RangeVar{})
	p := r.perm
	p.Copy = true
	list := &p.Selected
	if s.Direction == parser.CopyFrom {
		p.Insert, list = true, &p.Inserted
	} else {
		p.Select = true
	}
	*list = c.targetColumns(t, s.Columns, len(t.Columns))
	if s.Where != nil {
		c.walk(s.Where, &permScope{rels: []permRel{r}})
		p.Select = p.Select || len(p.Selected) > 0
	}
}

// with adds the CTEs of w to sc, which is the level that w belongs to.
func (c *permCollector) with(w *parser.WithClause, sc *permScope) {
	if w == nil {
		return
	}
	if sc.ctes == nil {
		sc.ctes = map[string]*permOutput{}
	}
	set := func(cte *parser.CommonTableExpr, out *permOutput) {
		cols := slices.Clone(out.cols)
		for i, n := range cte.Columns {
			if i < len(cols) {
				cols[i] = n
			} else {
				cols = append(cols, n)
			}
		}
		o := sc.ctes[cte.Name]
		if o == nil {
			o = &permOutput{}
			sc.ctes[cte.Name] = o
		}
		o.cols, o.open = cols, out.open
	}
	if w.Recursive {
		for _, cte := range w.CTEs { // each sees all; the columns follow below
			set(cte, &permOutput{open: true})
		}
	}
	ctes := slices.Clone(w.CTEs)
	if items, err := w.Items(); err == nil {
		for i, it := range items {
			ctes[i] = it.CommonTableExpr
		}
	}
	for _, cte := range ctes {
		if cte.DMLBody != nil {
			set(cte, c.statement(cte.DMLBody, sc))
		} else if cte.Query != nil {
			o := sc.ctes[cte.Name]
			if o == nil {
				o = &permOutput{}
			}
			c.ctes = append(c.ctes, o)
			out := c.query(cte.Query, sc)
			c.ctes = c.ctes[:len(c.ctes)-1]
			sc.ctes[cte.Name] = o
			set(cte, out)
		}
	}
}

func (c *permCollector) query(s *parser.SelectStmt, parent *permScope) *permOutput {
	c.depth++
	defer func() { c.depth-- }()
	sc := &permScope{parent: parent}
	c.with(s.With, sc)
	var out *permOutput
	switch {
	case s.SetOpOperand != nil:
		out = c.query(s.SetOpOperand, sc)
	case len(s.ValuesRows) > 0:
		out = &permOutput{}
		for i := range s.ValuesRows[0] {
			out.cols = append(out.cols, "column"+strconv.Itoa(i+1))
		}
		c.walk(s.ValuesRows, sc)
	default:
		out = c.selectBody(s, sc)
	}
	if s.SetOp != nil {
		right := c.query(s.SetOp.Right, sc)
		out.below = append(slices.Clone(out.below), right.below...)
	}
	c.walk(s.Limit, sc)
	c.walk(s.Offset, sc)
	// ORDER BY of a set operation or of VALUES names output columns only.
	return out
}

func (c *permCollector) selectBody(s *parser.SelectStmt, sc *permScope) *permOutput {
	c.from(s.FromExprs, s.From, sc, sc)
	out := &permOutput{}
	for i := range sc.rels {
		r := &sc.rels[i]
		if r.perm != nil {
			out.below = append(out.below, r.perm)
		}
		out.below = append(out.below, r.below...)
	}
	for _, t := range s.Targets {
		switch x := t.Expr.(type) {
		case *parser.StarExpr:
			for _, r := range sc.rels {
				if x.Table == "" || r.answersTo(x.Schema, x.Table) {
					out.cols = append(out.cols, r.cols...)
					out.open = out.open || r.open
				}
			}
		case *parser.IndirectionStar:
			out.open = true
		case *parser.ColumnRef:
			out.cols = append(out.cols, orName(t.Alias, x.Column))
		case *parser.FuncCall:
			out.cols = append(out.cols, orName(t.Alias, x.Name.Name))
		default:
			out.cols = append(out.cols, t.Alias)
			out.open = out.open || t.Alias == "" // named after its cast, CASE ...
		}
	}
	sc.outputs = out.cols
	c.walk(s.Targets, sc)
	c.walk(s.Where, sc)
	c.walk(s.Having, sc)
	c.walk(s.GroupBy, sc)
	c.walk(s.GroupingSets, sc)
	c.walk(s.WindowClause, sc)
	for _, e := range s.DistinctOn {
		c.sortKey(e, sc)
	}
	if s.SetOp == nil {
		for _, k := range s.OrderBy {
			c.sortKey(k.Expr, sc)
		}
	}
	for _, l := range s.Locking {
		c.lock(l, sc)
	}
	return out
}

func orName(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sortKey reads a key of ORDER BY or DISTINCT ON: a bare name is an output
// column first (findTargetlistEntrySQL92).
func (c *permCollector) sortKey(e parser.Expr, sc *permScope) {
	if x, ok := e.(*parser.ColumnRef); ok && x.Table == "" && x.Schema == "" && containsFold(sc.outputs, x.Column) {
		return
	}
	c.walk(e, sc)
}

// lock adds the right to update: ACL_SELECT_FOR_UPDATE is ACL_UPDATE.
func (c *permCollector) lock(l *parser.LockingClause, sc *permScope) {
	for i := range sc.rels {
		r := &sc.rels[i]
		if len(l.Targets) > 0 && !slices.ContainsFunc(l.Targets, func(n string) bool {
			return n == orName(r.alias, r.table)
		}) {
			continue
		}
		if r.perm != nil {
			r.perm.Update, r.perm.RowLock = true, true
		}
		for _, p := range r.below {
			p.Update, p.RowLock = true, true
		}
	}
}

// from adds the relations of a FROM list to sc. level is the query level, which
// sc is a part of when it stands for a join.
func (c *permCollector) from(items []parser.FromExpr, flat []parser.RangeVar, sc, level *permScope) {
	if len(items) == 0 {
		for _, rv := range flat {
			sc.rels = append(sc.rels, c.rangeVar(rv, sc, level)...)
		}
		return
	}
	for _, item := range items {
		// ON sees the relations of its own join first.
		join := &permScope{parent: sc, rels: c.rangeVar(item.Base, sc, level)}
		for _, j := range item.Joins {
			left := join.rels
			right := c.rangeVar(j.Right, join, level)
			join.rels = append(slices.Clip(left), right...)
			using := j.Using
			if j.Natural {
				for _, r := range right {
					for _, n := range r.cols {
						if slices.ContainsFunc(left, func(l permRel) bool { return containsFold(l.cols, n) }) {
							using = append(slices.Clip(using), n)
						}
					}
				}
			}
			for _, n := range using { // both inputs are read, by the join's qual
				for i := range join.rels {
					join.rels[i].column(n)
				}
			}
			c.walk(j.On, join)
		}
		sc.rels = append(sc.rels, join.rels...)
	}
}

// rangeVar reads one item of FROM. sc has the relations to its left, which only
// LATERAL and function arguments see.
func (c *permCollector) rangeVar(rv parser.RangeVar, sc, level *permScope) []permRel {
	c.walk(rv.TableSample, sc)
	if rv.Subquery != nil {
		if rv.GroupedJoinUnaliased { // a join in parentheses is of this level
			in := &permScope{parent: sc}
			c.from(rv.Subquery.FromExprs, rv.Subquery.From, in, level)
			return in.rels
		}
		if rv.InParentheses() {
			in := &permScope{parent: sc}
			c.from(rv.Subquery.FromExprs, rv.Subquery.From, in, level)
			j := permRel{alias: rv.Alias, parts: in.rels}
			for _, r := range in.rels {
				j.cols, j.open = append(j.cols, r.cols...), j.open || r.open
				if r.perm != nil {
					j.below = append(j.below, r.perm)
				}
				j.below = append(j.below, r.below...)
			}
			if len(rv.Columns) > 0 { // which column has which name is not followed
				j.cols, j.parts = renamed(j.cols, rv.Columns), nil
				for i := range in.rels {
					in.rels[i].wholeRow()
				}
			}
			return []permRel{j}
		}
		outer := sc
		if !rv.Lateral {
			outer = &permScope{parent: level.parent, ctes: level.ctes}
		}
		out := c.query(rv.Subquery, outer)
		return []permRel{{alias: rv.Alias, cols: renamed(out.cols, rv.Columns), open: out.open, below: out.below}}
	}
	if rv.TableFunc != nil {
		c.walk(rv.TableFunc.Args, sc)
		c.walk(rv.TableFunc.RowsFuncs, sc)
		return []permRel{{alias: orName(rv.Alias, rv.TableFunc.Name), cols: rv.Columns, open: true}}
	}
	if rv.Schema == "" {
		for s := sc; s != nil; s = s.parent {
			if cte := s.ctes[rv.Name]; cte != nil {
				if !slices.Contains(c.ctes, cte) { // its own recursion does not count
					cte.used = true
				}
				return []permRel{{table: rv.Name, alias: rv.Alias, cols: renamed(cte.cols, rv.Columns), open: cte.open}}
			}
		}
	}
	t := c.lookup(rv)
	if t == nil {
		return []permRel{{table: rv.Name, schema: rv.Schema, alias: rv.Alias, open: true}}
	}
	r := c.relation(t, rv)
	r.perm.Select = true
	if t.View != nil && !t.IsMatView && !catalog.IsSystemRelation(t.OID) {
		r.below = c.viewBody(t).below
	}
	return []permRel{r}
}

// relation makes the entry of a stored relation. It asks for no right yet.
func (c *permCollector) relation(t *catalog.Table, rv parser.RangeVar) permRel {
	cols := make([]string, len(t.Columns))
	for i, col := range t.Columns {
		cols[i] = col.Name
	}
	return permRel{table: t.Name, schema: t.Schema, alias: rv.Alias, cols: renamed(cols, rv.Columns), perm: c.add(t)}
}

func renamed(cols, aliases []string) []string {
	if len(aliases) == 0 {
		return cols
	}
	out := slices.Clone(cols)
	for i, a := range aliases {
		if i < len(out) {
			out[i] = a
		} else {
			out = append(out, a)
		}
	}
	return out
}

// asOwnerOf runs read with the role that a view's relations are checked as: its
// owner, or the running user if it is a security_invoker view
// (RelationBuildRuleLock), also when another view names it.
func (c *permCollector) asOwnerOf(v *catalog.Table, read func()) {
	role, set, depth, cat := c.role, c.roleSet, c.depth, c.cat
	defer func() { c.role, c.roleSet, c.depth, c.cat = role, set, depth, cat }()
	defer ignoreSchemaUsage(cat)()
	c.cat = ViewCatalog(cat, v)
	c.depth += 100 // after the query's own
	c.role, c.roleSet = v.Owner, true
	if v.SecurityInvokerSet && v.SecurityInvoker {
		c.role, c.roleSet = 0, false
	}
	if slices.Contains(c.views, v.OID) {
		if c.circle == nil {
			c.circle = v
		}
		return
	}
	c.views = append(c.views, v.OID)
	read()
	c.views = c.views[:len(c.views)-1]
}

func (c *permCollector) viewBody(v *catalog.Table) *permOutput {
	out := &permOutput{}
	c.asOwnerOf(v, func() { out = c.query(v.View, nil) })
	return out
}

// targetColumns are the columns named by names, or the first n.
func (c *permCollector) targetColumns(t *catalog.Table, names []string, n int) []int {
	var out []int
	for i, col := range t.Columns {
		if len(names) == 0 && i < n && !col.Dropped || containsFold(names, col.Name) {
			out = append(out, i)
		}
	}
	return out
}

func containsFold(list []string, name string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return s != "" && s == name })
}

// target makes the entry of the relation that a statement changes. finish hands
// the rights on to the relation below if it is a view (rewriteTargetView).
func (c *permCollector) target(rv parser.RangeVar) (*permRel, func()) {
	t := c.lookup(rv)
	if t == nil {
		return &permRel{table: rv.Name, schema: rv.Schema, alias: rv.Alias, open: true, perm: &RelPermission{}}, func() {}
	}
	r := c.relation(t, rv)
	return &r, func() { c.throughView(r.perm) }
}

func (c *permCollector) throughView(p *RelPermission) {
	v := p.Table
	if v.View == nil || v.IsMatView {
		return
	}
	var cmds viewCmds
	for cmd, does := range map[viewCmds]bool{viewCmdInsert: p.Insert, viewCmdUpdate: p.Update, viewCmdDelete: p.Delete} {
		if does {
			cmds |= cmd
		}
	}
	lvl, _, why := viewLevelOf(v, ViewCatalog(c.cat, v), cmds)
	if hasInsteadOf(v, cmds) || why != "" {
		// INSTEAD OF triggers: all but INSERT read the view.
		if p.Update || p.Delete {
			c.viewBody(v)
		}
		return
	}
	c.asOwnerOf(v, func() {
		rv := v.View.From[0]
		t := c.lookup(rv)
		if t == nil {
			return
		}
		b := c.relation(t, rv)
		sc := &permScope{rels: []permRel{b}}
		c.walk(v.View.Targets, sc)
		n := len(c.perms)
		c.walk(v.View.Where, sc)
		if !p.Update && !p.Delete && v.CheckOption == "" {
			c.perms = c.perms[:n] // an INSERT does not evaluate the condition
		}
		b.perm.Select, b.perm.Insert, b.perm.Update, b.perm.Delete = p.Select, p.Insert, p.Update, p.Delete
		for _, i := range p.Inserted {
			if n := lvl.next[i]; n >= 0 {
				b.perm.Inserted = append(b.perm.Inserted, n)
			}
		}
		for _, i := range p.Updated {
			if n := lvl.next[i]; n >= 0 {
				b.perm.Updated = append(b.perm.Updated, n)
			}
		}
		c.throughView(b.perm)
	})
}

// returning reads RETURNING, which knows the target also as old and new.
func (c *permCollector) returning(list []parser.ResTarget, sc *permScope, target *permRel) *permOutput {
	if len(list) == 0 {
		return &permOutput{}
	}
	in := &permScope{parent: sc.parent, ctes: sc.ctes, rels: slices.Clone(sc.rels)}
	for _, n := range []string{"old", "new"} {
		if !slices.ContainsFunc(in.rels, func(r permRel) bool { return r.answersTo("", n) }) {
			v := *target
			v.table, v.schema, v.alias = "", "", n
			in.rels = append(in.rels, v)
		}
	}
	c.walk(list, in)
	return &permOutput{open: true}
}

func (c *permCollector) insert(s *parser.InsertStmt, parent *permScope) *permOutput {
	c.depth++
	defer func() { c.depth-- }()
	sc := &permScope{parent: parent}
	c.with(s.With, sc)
	t, finish := c.target(s.Target)
	defer finish()
	t.perm.Insert = true
	if t.perm.Table != nil {
		n := len(t.perm.Table.Columns)
		switch {
		case s.DefaultValues:
			n = 0
		case len(s.Rows) > 0:
			n = len(s.Rows[0])
		}
		if s.Select != nil {
			if out := c.query(s.Select, sc); !out.open {
				n = len(out.cols)
			}
		}
		if !s.DefaultValues {
			t.perm.Inserted = c.targetColumns(t.perm.Table, s.Columns, n)
		}
	}
	c.walk(s.Rows, sc)
	sc.rels = []permRel{*t}
	if oc := s.OnConflict; oc != nil {
		if a := oc.Target; a != nil {
			for _, n := range a.Columns {
				t.column(n)
			}
			c.walk(a.Exprs, sc)
			c.walk(a.Where, sc)
			if a.Constraint != "" {
				t.constraint(a.Constraint, c.cat)
			}
		}
		if oc.Action == parser.OnConflictUpdate {
			t.perm.Update = true
			in := &permScope{parent: sc.parent, ctes: sc.ctes, rels: []permRel{*t, {alias: "excluded", cols: t.cols, open: true}}}
			// A bare name is the target's.
			in.rels[1].cols = nil
			c.assign(oc.UpdateSet, t, in)
			c.walk(oc.UpdateWhere, in)
		}
	}
	return c.returning(s.Returning, sc, t)
}

// constraint marks the columns of a constraint that ON CONFLICT names.
func (r *permRel) constraint(name string, cat catalog.Catalog) {
	if r.perm.Table != nil {
		r.perm.Select = true
		for _, idx := range cat.IndexesOnTable(r.perm.Table, catalog.NamespaceDBOid(r.perm.Table.DBOid)) {
			if idx.Name == name {
				for _, n := range idx.Columns {
					r.column(n)
				}
				return
			}
		}
		r.perm.AllColumns = true
	}
}

func (c *permCollector) assign(set []parser.UpdateAssign, t *permRel, sc *permScope) {
	for _, a := range set {
		for _, to := range a.Targets() {
			if i := slices.IndexFunc(t.cols, func(s string) bool { return s == to.Column }); i >= 0 {
				t.perm.Updated = append(t.perm.Updated, i)
			}
			c.walk(to.Path, sc)
		}
		c.walk(a.Expr, sc)
	}
}

func (c *permCollector) update(s *parser.UpdateStmt, parent *permScope) *permOutput {
	c.depth++
	defer func() { c.depth-- }()
	sc := &permScope{parent: parent}
	c.with(s.With, sc)
	t, finish := c.target(s.Target)
	defer finish()
	t.perm.Update = true
	c.from(nil, s.From, sc, sc)
	sc.rels = append([]permRel{*t}, sc.rels...)
	c.assign(s.Set, t, sc)
	c.walk(s.Where, sc)
	return c.returning(s.Returning, sc, t)
}

func (c *permCollector) delete(s *parser.DeleteStmt, parent *permScope) *permOutput {
	c.depth++
	defer func() { c.depth-- }()
	sc := &permScope{parent: parent}
	c.with(s.With, sc)
	t, finish := c.target(s.Target)
	defer finish()
	t.perm.Delete = true
	c.from(nil, s.Using, sc, sc)
	sc.rels = append([]permRel{*t}, sc.rels...)
	c.walk(s.Where, sc)
	return c.returning(s.Returning, sc, t)
}

func (c *permCollector) merge(s *parser.MergeStmt, parent *permScope) *permOutput {
	c.depth++
	defer func() { c.depth-- }()
	sc := &permScope{parent: parent}
	c.with(s.With, sc)
	t, finish := c.target(s.Target)
	defer finish()
	for _, w := range s.Clauses {
		switch w.Action { // transformMergeStmt
		case parser.MergeActionInsert:
			t.perm.Insert = true
		case parser.MergeActionUpdate:
			t.perm.Update = true
		case parser.MergeActionDelete:
			t.perm.Delete = true
		default:
			t.perm.Select = true
		}
	}
	c.from(nil, []parser.RangeVar{s.Source}, sc, sc)
	sc.rels = append([]permRel{*t}, sc.rels...)
	c.walk(s.On, sc)
	for _, w := range s.Clauses {
		in := *sc
		switch { // setNamespaceForMergeWhen
		case w.BySource:
			in.rels = sc.rels[:1]
		case !w.Matched:
			in.rels = sc.rels[1:]
		}
		c.walk(w.Condition, &in)
		c.assign(w.UpdateAssigns, t, &in)
		c.walk(w.InsertValues, &in)
		c.walk(w.InsertColumnPaths, &in)
		if w.Action == parser.MergeActionInsert && len(w.InsertValues) > 0 && t.perm.Table != nil {
			t.perm.Inserted = append(t.perm.Inserted, c.targetColumns(t.perm.Table, w.InsertColumns, len(w.InsertValues))...)
		}
	}
	return c.returning(s.Returning, sc, t)
}

func (r *permRel) answersTo(schema, name string) bool {
	if r.alias != "" {
		return schema == "" && r.alias == name
	}
	return r.table == name && (schema == "" || r.schema == "" || r.schema == schema)
}

// column marks column name as read and reports whether r has it.
func (r *permRel) column(name string) bool {
	i := slices.IndexFunc(r.cols, func(s string) bool { return s == name })
	if i < 0 {
		return false
	}
	for k := range r.parts {
		r.parts[k].column(name)
	}
	if r.perm != nil {
		r.perm.Select = true
		if !slices.Contains(r.perm.Selected, i) {
			r.perm.Selected = append(r.perm.Selected, i)
		}
	}
	return true
}

func (r *permRel) wholeRow() {
	for k := range r.parts {
		r.parts[k].wholeRow()
	}
	if r.perm != nil {
		r.perm.Select, r.perm.AllColumns = true, true
	}
}

func (p *RelPermission) systemColumn(name string) {
	if p.Select = true; !slices.Contains(p.SystemColumns, name) {
		p.SystemColumns = append(p.SystemColumns, name)
	}
}

func isSystemColumn(name string) bool {
	switch strings.ToLower(name) {
	case "ctid", "xmin", "cmin", "xmax", "cmax", "tableoid":
		return true
	}
	return false
}

// columnRef marks what x reads (markVarForSelectPriv).
func (c *permCollector) columnRef(x *parser.ColumnRef, sc *permScope) {
	if x.Table != "" {
		for s := sc; s != nil; s = s.parent {
			found := false
			for i := range s.rels {
				r := &s.rels[i]
				if !r.answersTo(x.Schema, x.Table) {
					continue
				}
				found = true
				switch {
				case r.column(x.Column) || r.perm == nil:
				case isSystemColumn(x.Column):
					r.perm.systemColumn(x.Column)
				default: // a function of the row, written as a column
					r.wholeRow()
				}
			}
			if found {
				return
			}
		}
		unresolved(sc)
		return
	}
	open := false
	for s := sc; s != nil; s = s.parent {
		found := false
		for i := range s.rels {
			found = s.rels[i].column(x.Column) || found
			open = open || s.rels[i].open
		}
		if found {
			return
		}
	}
	for s := sc; s != nil && isSystemColumn(x.Column); s = s.parent {
		found := false
		for _, r := range s.rels {
			if r.perm != nil {
				r.perm.systemColumn(x.Column)
				found = true
			}
		}
		if found {
			return
		}
	}
	for s := sc; s != nil; s = s.parent {
		for i := range s.rels {
			if s.rels[i].answersTo("", x.Column) {
				s.rels[i].wholeRow()
				return
			}
		}
	}
	// GROUP BY takes the name of an output column that no relation has.
	if open || sc != nil && containsFold(sc.outputs, x.Column) {
		return
	}
	unresolved(sc)
}

// unresolved counts a name that nothing here has for every relation in sight.
func unresolved(sc *permScope) {
	for s := sc; s != nil; s = s.parent {
		for i := range s.rels {
			s.rels[i].wholeRow()
		}
	}
}

func (c *permCollector) star(x *parser.StarExpr, sc *permScope) {
	if x.Table == "" {
		if sc != nil {
			for i := range sc.rels {
				sc.rels[i].wholeRow()
			}
		}
		return
	}
	for s := sc; s != nil; s = s.parent {
		for i := range s.rels {
			if s.rels[i].answersTo(x.Schema, x.Table) {
				s.rels[i].wholeRow()
				return
			}
		}
	}
}

// walk reads every expression in v, a part of a syntax tree. It goes by the
// fields of the nodes, so that no kind of expression can be forgotten.
func (c *permCollector) walk(v any, sc *permScope) {
	if v != nil {
		c.walkValue(reflect.ValueOf(v), sc)
	}
}

func (c *permCollector) walkValue(v reflect.Value, sc *permScope) {
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			c.walkValue(v.Elem(), sc)
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		switch x := v.Interface().(type) {
		case *parser.ColumnRef:
			c.columnRef(x, sc)
			return
		case *parser.StarExpr:
			c.star(x, sc)
			return
		case *parser.SelectStmt:
			c.query(x, sc)
			return
		case *parser.FuncCall:
			if len(x.Args) == 1 { // count(*) reads no column
				if st, ok := x.Args[0].(*parser.StarExpr); ok && st.Table == "" {
					c.walk(x.Filter, sc)
					c.walk(x.Over, sc)
					return
				}
			}
		}
		c.walkValue(v.Elem(), sc)
	case reflect.Struct:
		for _, i := range nodeFields(v.Type()) {
			c.walkValue(v.Field(i), sc)
		}
	case reflect.Slice, reflect.Array:
		if holdsNodes(v.Type().Elem()) {
			for i := 0; i < v.Len(); i++ {
				c.walkValue(v.Index(i), sc)
			}
		}
	}
}

var nodeFieldCache sync.Map // reflect.Type -> []int

// nodeFields are the fields of a syntax tree struct that can hold nodes.
func nodeFields(t reflect.Type) []int {
	if f, ok := nodeFieldCache.Load(t); ok {
		return f.([]int)
	}
	var out []int
	for i := 0; i < t.NumField(); i++ {
		if f := t.Field(i); f.IsExported() && holdsNodes(f.Type) {
			out = append(out, i)
		}
	}
	nodeFieldCache.Store(t, out)
	return out
}

func holdsNodes(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Struct:
		return true
	case reflect.Slice, reflect.Array:
		return holdsNodes(t.Elem())
	}
	return false
}
