package optimizer

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ForeignOp is the command a wrapper runs on a foreign table.
type ForeignOp uint8

const (
	ForeignSelect ForeignOp = iota
	ForeignInsert
	ForeignUpdate
	ForeignDelete
	foreignMerge // of a ModifyTree only: MERGE changes no foreign table
)

// FdwModifyPlanRoutine holds the planning callbacks for modifying foreign
// tables. The object that implements it is the FdwPlanRoutine, and it also
// implements executor.FdwModifyRoutine. A wrapper without it is read-only.
type FdwModifyPlanRoutine interface {
	// IsForeignRelUpdatable says which commands the table accepts.
	IsForeignRelUpdatable(srv *catalog.ForeignServer, tbl *catalog.Table) (ins, upd, del bool, err error)
	// PlanForeignModify plans modifying the target row by row and may keep its
	// result in t.FdwPrivate, which must not change afterwards.
	PlanForeignModify(env *FdwEnv, t *ForeignTarget) error
	// PlanDirectModify tries to turn d.Scan and the command into one remote
	// statement. It returns FdwExprs and FdwPrivate for a scan that runs it, or
	// nil if the command has to be done row by row.
	PlanDirectModify(env *FdwEnv, t *ForeignTarget, d *ForeignDirect) (*ForeignPlan, error)
}

// ForeignTarget is the foreign table that an Insert, Update or Delete modifies:
// the parts of ModifyTable and ResultRelInfo that belong to foreign tables.
//
// The source of an INSERT is as for a local table. The Child of an UPDATE or
// DELETE is a subplan whose columns are the new values of SetColumns, the row's
// ctid, then, from OldRow on, the row as it was, and last the columns of other
// relations that RETURNING reads. RETURNING itself and the check of a view are in
// the coordinates of the FROM list: the table's columns, its ctid, and what
// follows from the other items.
type ForeignTarget struct {
	Op      ForeignOp
	Table   *catalog.Table
	Alias   string // the name EXPLAIN shows, if it is not the table's
	Server  *catalog.ForeignServer
	Routine FdwModifyPlanRoutine
	RTIndex int

	// SetColumns are the columns an UPDATE assigns, in table order, and Values
	// what it assigns to them.
	SetColumns []int
	Values     []Expr
	// UpdatedColumns also has the generated columns that depend on them
	// (ExecGetAllUpdatedCols). For an INSERT it has every column.
	UpdatedColumns []int
	DoNothing      bool // ON CONFLICT DO NOTHING
	// HasReturning and CheckOptions say what the row the wrapper returns is used
	// for, Returned which of its columns: those of the table, then ctid.
	HasReturning bool
	CheckOptions bool
	Returned     []bool

	// PrivilegeCheckRole is as in SeqScan. View is the view the statement
	// names instead of the table.
	PrivilegeCheckRole    uint32
	PrivilegeCheckRoleSet bool
	View                  *catalog.Table
	// ReadsView says that the statement reads columns of View.
	ReadsView bool
	// Root is the table that the statement names, if it is one above this. Its
	// privileges are the ones that count then.
	Root *catalog.Table
	// Virtual are the virtual columns that are read of the returned row.
	Virtual []VirtualColumn
	// Captured says that a trigger of that table wants the changed rows as a
	// table, which is an error if there are any.
	Captured bool

	OldRow int // -1 without one
	// Of a join, the old row is one column, the text of a composite value.
	OldRowCopied bool
	Extras []int // coordinates in the FROM list of the last columns of Child
	Width  int   // of the FROM list
	// OldNewAt is as in Insert.
	OldNewAt int
	// returnedOrder has the FROM list's columns that RETURNING reads.
	// -n is returnedRows[n-1], the columns of a row that it names.
	returnedOrder []int
	returnedRows  [][]int

	// tree is set for the description of a target with members, which stands for
	// them while the statement is planned.
	tree *ModifyTree

	// Direct says that Child, a ForeignScan, does the work on the server.
	Direct     bool
	FdwPrivate any
}

// CtidColumn is the column of Child that has the ctid.
func (t *ForeignTarget) CtidColumn() int { return len(t.SetColumns) }

// extrasAt is the first of the columns of Child for Extras.
func (t *ForeignTarget) extrasAt() int {
	at := t.CtidColumn() + 1
	if t.OldRow >= 0 && !t.OldRowCopied {
		at += len(t.Table.Columns)
	}
	return at
}

// ExtraColumns are the columns of row, one of Child, for Extras.
func (t *ForeignTarget) ExtraColumns() (from, to int) {
	return t.extrasAt(), t.extrasAt() + len(t.Extras)
}

// HasRowTrigger reports a row-level trigger of tbl, enabled or not (trigdesc).
func HasRowTrigger(tbl *catalog.Table, timing catalog.TriggerTiming, event string) bool {
	return slices.ContainsFunc(tbl.Triggers, func(t catalog.Trigger) bool {
		return t.ForEachRow && t.Timing == timing && slices.ContainsFunc(t.Events, func(e string) bool { return strings.EqualFold(e, event) })
	})
}

func (op ForeignOp) event() string {
	return [...]string{"select", "insert", "update", "delete", "merge"}[op]
}

// newForeignTarget returns the description of the target of a data-modifying
// statement, nil if it is not a foreign table, if it is one with children (see
// planTreeChange), or if only the row type of the statement matters, and an
// error if the table cannot be modified (CheckValidResultRel).
func newForeignTarget(cat catalog.Catalog, tbl *catalog.Table, only bool, op ForeignOp) (*ForeignTarget, error) {
	refused := [...]string{"", ForeignInsertRefused, ForeignUpdateRefused, ForeignDeleteRefused}[op]
	if tbl.ForeignServerName == "" || planStateOf(cat).withoutWrappers() || modifyTreeOf(cat, tbl, only) != nil {
		return nil, nil
	}
	srv, routine, err := foreignRoutine(cat, tbl)
	if err != nil {
		return nil, err
	}
	mod, ok := routine.(FdwModifyPlanRoutine)
	if !ok {
		return nil, &PlanError{Code: "0A000", Message: fmt.Sprintf(refused, tbl.Name)}
	}
	if fdwSessionOf(cat) == nil {
		return nil, ErrFdwSessionRequired
	}
	ins, upd, del, err := mod.IsForeignRelUpdatable(srv, tbl)
	if err != nil {
		return nil, err
	}
	switch {
	case op == ForeignInsert && !ins:
		err = &PlanError{Code: "55000", Message: fmt.Sprintf("foreign table \"%s\" does not allow inserts", tbl.Name)}
	case op == ForeignUpdate && !upd:
		err = &PlanError{Code: "55000", Message: fmt.Sprintf("foreign table \"%s\" does not allow updates", tbl.Name)}
	case op == ForeignDelete && !del:
		err = &PlanError{Code: "55000", Message: fmt.Sprintf("foreign table \"%s\" does not allow deletes", tbl.Name)}
	}
	if err != nil {
		return nil, err
	}
	planStateOf(cat).foreignLeaves = true
	return &ForeignTarget{Op: op, Table: tbl, Server: srv, Routine: mod, RTIndex: 1, OldRow: -1}, nil
}

// ForeignInsertOptions is what NewForeignInsertTarget has to know of the
// statement. The fields are those of ForeignTarget.
type ForeignInsertOptions struct {
	Returned                   []bool
	HasReturning, CheckOptions bool
	DoNothing                  bool
	PrivilegeCheckRole         uint32
	PrivilegeCheckRoleSet      bool
}

// NewForeignInsertTarget describes foreign table tbl for rows that come from
// elsewhere than a plan (BeginForeignInsert): COPY and tuple routing.
func NewForeignInsertTarget(cat catalog.Catalog, tbl *catalog.Table, o ForeignInsertOptions) (*ForeignTarget, error) {
	cat = withPlanState(cat)
	t, err := newForeignTarget(cat, tbl, true, ForeignInsert)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, errors.New("not a foreign table")
	}
	t.DoNothing, t.HasReturning, t.CheckOptions = o.DoNothing, o.HasReturning, o.CheckOptions
	t.PrivilegeCheckRole, t.PrivilegeCheckRoleSet = o.PrivilegeCheckRole, o.PrivilegeCheckRoleSet
	t.Returned = o.Returned
	t.setAllColumns()
	if t.Virtual, err = virtualColumnsIn(cat, t.Table, t.Returned); err != nil {
		return nil, err
	}
	if err := fetchedColumns(cat, t.Table, t.Returned, false); err != nil {
		return nil, err
	}
	return t, t.Routine.PlanForeignModify(newFdwEnv(cat), t)
}

func (t *ForeignTarget) setAllColumns() {
	for i, c := range t.Table.Columns {
		if !c.Dropped {
			t.UpdatedColumns = append(t.UpdatedColumns, i)
		}
	}
}

// setViewChain records the views between the statement and the table.
func (t *ForeignTarget) setViewChain(chain []*catalog.Table) {
	if len(chain) == 0 {
		return
	}
	t.View = chain[0]
	t.PrivilegeCheckRole, t.PrivilegeCheckRoleSet = viewCheckRole(chain)
}

// viewCheckRole is the role that the table below a chain of views is used as.
func viewCheckRole(chain []*catalog.Table) (uint32, bool) {
	if len(chain) == 0 {
		return 0, false
	}
	last := chain[len(chain)-1]
	if last.SecurityInvokerSet && last.SecurityInvoker {
		return 0, false
	}
	return last.Owner, true
}

// setReturned notes what is read of the row the wrapper returns.
func (t *ForeignTarget) setReturned(returning []Expr, check Expr) {
	t.HasReturning = len(returning) > 0
	t.CheckOptions = check != nil
	t.Returned = ReturnedColumns(returning, len(t.Table.Columns), len(t.Table.Columns)+1, t.OldNewAt)
	if check != nil {
		AddColumns([]Expr{check}, t.Returned)
	}
	for i, c := range t.Table.Columns {
		t.Returned[i] = t.Returned[i] && !c.Dropped
	}
}

// addTargetCtid gives the binding of a foreign target the ctid as a column after
// those of the table.
func addTargetCtid(ctx *resolveContext) {
	b := &ctx.bindings[0]
	b.ctidColIdx = len(b.table.Columns)
	ctx.schema = append(ctx.schema[:len(ctx.schema):len(ctx.schema)],
		SchemaColumn{Name: "ctid", Type: catalog.Type{Name: "tid"}, SourceTableIdx: b.sourceIdx})
}

// foreignChange is an UPDATE or DELETE of a foreign table while its subplan is
// being planned as the query stmt, whose first FROM item is the table.
type foreignChange struct {
	stmt      *parser.SelectStmt
	target    *ForeignTarget
	proxy     *catalog.Table // names the table's columns as the statement does
	star      []int          // see rangeBinding
	viewCols  []viewColumn
	alias     string         // the name the statement uses, and
	scanAlias string         // the scan's, which is not that of a view
	explicit  bool           // the statement gave the alias
	viewQual  Expr
	checkQual Expr
	set       []parser.UpdateAssign
	returning []parser.ResTarget
	options   []parser.ReturningOption
	merge     *mergeJoin
	cursor    string // of WHERE CURRENT OF
	views     int    // see foreignRTable

	rewritten *parser.SelectStmt // stmt after the conditions moved into its subqueries

	bound     bool
	outExprs  []Expr // of RETURNING
	outSchema Schema
}

// changeOf returns the change that s is the subplan of.
func changeOf(cat catalog.Catalog, s *parser.SelectStmt) *foreignChange {
	if st := planStateOf(cat); st != nil && st.change != nil && (st.change.stmt == s || st.change.rewritten == s) {
		return st.change
	}
	return nil
}

// isTarget says that rv is the item that planForeignChange made for the target,
// whose description can be that of readThrough.
func (c *foreignChange) isTarget(rv *parser.RangeVar, tbl *catalog.Table) bool {
	return c.target.tree == nil && rv.Only && c.names(rv, tbl)
}

// computedByScan is s, the subplan of c, with the targets that the scan computes:
// those of SET. RETURNING reads the changed row, where the ctid is another.
func (c *foreignChange) computedByScan(s *parser.SelectStmt) *parser.SelectStmt {
	if c == nil {
		return s
	}
	set := *s
	set.Targets = s.Targets[:c.computed()]
	return &set
}

// changesTree says that rv, which is tbl, is a table with foreign members that is
// changed. The changes are made with the columns that each member has.
func changesTree(cat catalog.Catalog, rv *parser.RangeVar, tbl *catalog.Table) bool {
	st := planStateOf(cat)
	return st != nil && st.change != nil && st.change.target.tree != nil && st.change.names(rv, tbl)
}

func (c *foreignChange) names(rv *parser.RangeVar, tbl *catalog.Table) bool {
	return rv.Pos() == c.stmt.From[0].Pos() && rv.Alias == c.scanAlias && tbl.OID == c.target.Table.OID
}

// viewOfTarget is the name and the columns that the statement knows for rv, if rv is
// the target of a change through a view.
func viewOfTarget(cat catalog.Catalog, rv *parser.RangeVar, tbl *catalog.Table) (string, *catalog.Table) {
	if st := planStateOf(cat); st != nil && st.change != nil && st.change.proxy != nil && st.change.names(rv, tbl) {
		return st.change.alias, st.change.proxy
	}
	return "", nil
}

// foreignChangeInput is an UPDATE or DELETE statement on a foreign table.
type foreignChangeInput struct {
	pos       int
	target    parser.RangeVar
	from      []parser.RangeVar
	where     parser.Expr
	set       []parser.UpdateAssign
	returning []parser.ResTarget
	options   []parser.ReturningOption
	merge     *mergeJoin
	cursor    string // of WHERE CURRENT OF

	dmlTarget
}

// planForeignChange plans the subplan of an UPDATE or DELETE. Its parts are put
// into an ordinary query, so that joins and conditions are planned as for a
// SELECT; what the query returns is replaced by foreignChange.targets.
func planForeignChange(t *ForeignTarget, in foreignChangeInput, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, *foreignChange, error) {
	if in.cursor != "" && (t.tree == nil || t.tree.foreign) {
		return nil, nil, &PlanError{Code: "0A000", Message: "WHERE CURRENT OF is not supported for this table type"}
	}
	t.setViewChain(in.chain)
	ch := &foreignChange{target: t, proxy: in.proxy, star: in.star, viewCols: in.cols, alias: in.target.Alias, explicit: in.target.Alias != "",
		viewQual: in.qual, checkQual: in.check, set: in.set, merge: in.merge, returning: in.returning, options: in.options, cursor: in.cursor, views: len(in.chain)}
	if ch.proxy != nil && len(in.chain) > 0 {
		named := *ch.proxy
		named.Schema, named.Name = in.chain[0].Schema, in.chain[0].Name
		ch.proxy = &named
	}
	if ch.alias == "" {
		ch.alias = t.Table.Name
		if t.View != nil {
			ch.alias = t.View.Name
		}
	}
	ch.scanAlias = ch.alias
	if t.View != nil {
		ch.scanAlias = t.Table.Name
	}
	t.Alias = ch.scanAlias
	schema := t.Table.Schema
	if schema == "" {
		schema = "public"
	}

	s := parser.NewSelectStmt(in.pos)
	rv := parser.NewRangeVar(in.target.Pos(), schema, t.Table.Name, ch.scanAlias)
	rv.Only = t.tree == nil || in.only
	if in.merge != nil && ch.proxy != nil {
		// ON is planned with the FROM list: the item has the names of the view.
		rv.Alias = ch.alias
		for i, c := range ch.proxy.Columns {
			if c.Name == "" {
				c.Name = fmt.Sprintf("\x00%d", i)
			}
			rv.Columns = append(rv.Columns, c.Name)
		}
		ch.scanAlias, t.Alias = ch.alias, ch.alias
	}
	s.From = append([]parser.RangeVar{rv}, in.from...)
	for _, rv := range s.From {
		fe := parser.FromExpr{Base: rv}
		if rv.GroupedJoinUnaliased && len(rv.Subquery.FromExprs) == 1 {
			fe = rv.Subquery.FromExprs[0] // what the parser made the group of
		}
		s.FromExprs = append(s.FromExprs, fe)
	}
	if in.merge != nil {
		in.merge.join(s)
	}
	s.Where = in.where
	// These only tell the planner which columns are read.
	if t.tree != nil {
		// The members have the identity of their rows in junk columns, as the
		// scans of tables whose rows are locked.
		s.Locking = []*parser.LockingClause{{Strength: parser.LockStrengthForUpdate, Targets: []string{ch.scanAlias}}}
	}
	for _, a := range in.set {
		s.Targets = append(s.Targets, parser.ResTarget{Expr: readByAssign(a, ch.alias)})
	}
	if in.merge != nil {
		s.Targets = append(s.Targets, in.merge.reads()...)
	}
	if t.tree == nil {
		s.Targets = append(s.Targets, parser.ResTarget{Expr: parser.NewColumnRef(in.pos, []string{ch.scanAlias, "ctid"})})
		if t.Op == ForeignUpdate {
			s.Targets = append(s.Targets, parser.ResTarget{Expr: parser.NewStarExpr(in.pos, "", ch.scanAlias)})
		}
	}
	s.Targets = append(s.Targets, in.returning...)
	ch.stmt = s

	st := mustPlanState(cat)
	saved := st.change
	st.change = ch
	// The other relations have row marks.
	st.passMarks = t.tree == nil && ch.joined()
	defer func() { st.change = saved }()
	ps.KeepAppendRelsWhole = false // the rows of this plan are identified like those of a SELECT
	node, err := planSelectWithSettings(s, cat, ps, scope)
	if err != nil {
		return nil, nil, err
	}
	if !ch.bound || ch.outExprs == nil && len(in.returning) > 0 {
		return nil, nil, &PlanError{Code: "XX000", Pos: in.pos, Message: "the statement on the foreign table could not be planned"}
	}
	return node, ch, nil
}

// readByAssign is what an assignment reads: one to a part of a column of the relation
// alias reads the subscripts and the old value too (the arguments of a SubscriptingRef
// or a FieldStore).
func readByAssign(a parser.UpdateAssign, alias string) parser.Expr {
	var read []parser.Expr
	part := func(column string, path []parser.Indirection) {
		if len(path) == 0 {
			return
		}
		for _, p := range path {
			if p.Subscript == nil {
				continue
			}
			for _, e := range []parser.Expr{p.Subscript.Upper, p.Subscript.Index} {
				if e != nil {
					read = append(read, e)
				}
			}
		}
		read = append(read, parser.NewColumnRef(a.Pos(), []string{alias, column}))
	}
	part(a.Column, a.Path)
	for i, path := range a.ColumnPaths {
		part(a.Columns[i], path)
	}
	if read == nil {
		return a.Expr
	}
	return parser.NewRowExpr(a.Pos(), append(read, a.Expr))
}

// joined says that the statement has relations besides the target.
func (ch *foreignChange) joined() bool {
	return len(ch.stmt.From) > 1 || whereHasPullableSublink(ch.stmt.Where)
}

// bindView gives b, the binding of the target, the names of the view that the
// statement names.
func (ch *foreignChange) bindView(b *rangeBinding) {
	if ch.proxy != nil {
		b.table, b.base = ch.proxy, ch.target.Table
		b.alias = ch.alias
		b.star, b.viewCols = ch.star, ch.viewCols
	}
}

// bind is called with the FROM list: it gives the first item the names the
// statement uses, and tells the scans what to fetch.
func (ch *foreignChange) bind(from Node, ctx *resolveContext) error {
	t := ch.target
	n := len(t.Table.Columns)
	if len(ctx.bindings) == 0 || ctx.bindings[0].table.OID != t.Table.OID || t.tree == nil && ctx.bindings[0].ctidColIdx != n || ctx.bindings[0].offset != 0 {
		return errors.New("the target is not the first relation of the subplan")
	}
	b := &ctx.bindings[0]
	ch.bindView(b)
	b.view = t.View != nil
	b.blockOriginalName = ch.explicit
	t.RTIndex = 1 // of its statement; the rtid counts the queries in WITH too
	t.Width = len(ctx.schema)
	reads := ch.readsTarget()
	t.ReadsView = reads
	sublinks := false
	walkForeignExpr(ch.viewQual, func(x Expr) { sublinks = sublinks || len(ExprSubplans(x)) > 0 })
	if t.tree != nil {
		t.tree.bind(ch, from, ctx, len(ch.viewCols) > 0 || sublinks)
		ch.bound = true
		return nil
	}
	if t.Op == ForeignUpdate || HasRowTrigger(t.Table, catalog.TriggerBefore, "delete") || HasRowTrigger(t.Table, catalog.TriggerAfter, "delete") {
		t.OldRow = len(ch.assigned()) + 1
		t.OldRowCopied = ch.joined()
	}
	for _, scan := range foreignLeavesOf(from) {
		if scan.RTID != b.rtid { // a subquery numbers its own
			continue
		}
		scan.target = true
		scan.RowMark = LockStrengthForUpdate
		scan.PrivilegeCheckRole, scan.PrivilegeCheckRoleSet = t.PrivilegeCheckRole, t.PrivilegeCheckRoleSet
		scan.SkipPrivilegeCheck = !reads && ch.viewQual == nil
		// What a sublink of the view's condition reads is not in the statement.
		if t.OldRow >= 0 && !t.OldRowCopied || len(ch.viewCols) > 0 || sublinks {
			scan.need = &foreignNeed{all: true, wholeRow: true, rowCopies: t.OldRowCopied}
			continue
		}
		// By name, the ctid could be that of another table: a view has another name
		// than its table.
		s := *ch.stmt
		s.Targets = s.Targets[:len(ch.set)]
		need := statementNeed(&s, ctx)
		scan.setNeed(need)
		need.refs.add(cmp.Or(scan.needKey, scan.nameInQuery()), "ctid")
		need.rowCopies, need.change = t.OldRowCopied, ch
		scan.setNeed(need)
		if ch.proxy != nil {
			need.renameColumns(ch, scan, t.Table.Columns)
		}
	}
	ch.bound = true
	return nil
}

// needOfOthers is what the statement reads of the relations besides the target.
func (ch *foreignChange) needOfOthers(ctx *resolveContext) *foreignNeed {
	s := *ch.stmt
	s.Targets = s.Targets[:ch.computed()]
	n := len(statementNeed(&s, ctx).refs.seq)
	s.Targets = slices.Concat(s.Targets, ch.stmt.Targets[len(ch.stmt.Targets)-len(ch.returning):])
	need := statementNeed(&s, ctx)
	need.change = ch
	if len(ch.returning) > 0 {
		need.returned = n + 1
	}
	return need
}

// computed is the number of targets of the subplan's statement for what it computes.
func (ch *foreignChange) computed() int {
	if ch.merge != nil {
		return len(ch.stmt.Targets) - len(ch.returning)
	}
	return len(ch.set)
}

// assigned are the columns of the SET list, unresolved.
func (ch *foreignChange) assigned() map[string]bool {
	out := map[string]bool{}
	for _, a := range ch.set {
		if a.Column != "" && len(a.Columns) == 0 {
			out[a.Column] = true
		}
		for _, c := range a.Columns {
			out[c] = true
		}
	}
	return out
}

// readsTarget reports whether the statement as written reads a column of the
// target, which takes the SELECT privilege.
func (ch *foreignChange) readsTarget() bool {
	var refs foreignRefs
	refs.collect(reflect.ValueOf(ch.stmt.Where), false)
	for _, a := range ch.set {
		refs.collect(reflect.ValueOf(a.Expr), false)
		refs.collect(reflect.ValueOf(a.Path), false)
		refs.collect(reflect.ValueOf(a.ColumnPaths), false)
	}
	for _, r := range ch.returning {
		refs.collect(reflect.ValueOf(r.Expr), false)
	}
	mine := func(q string) bool { return q == "" || q == ch.alias }
	for q := range refs.whole {
		if mine(q) {
			return true
		}
	}
	table := ch.target.Table
	if ch.proxy != nil {
		table = ch.proxy
	}
	for col, quals := range refs.cols {
		if quals[ch.alias] {
			return true
		}
		if quals[""] && (col == "ctid" || col == ch.alias || slices.ContainsFunc(table.Columns, func(c catalog.Column) bool { return c.Name == col }) ||
			slices.ContainsFunc(ch.viewCols, func(c viewColumn) bool { return c.name == col })) {
			return true
		}
	}
	return false
}

// renameColumns makes the references to a view's columns also name those of its
// table.
func (n *foreignNeed) renameColumns(ch *foreignChange, scan *ForeignScan, table []catalog.Column) {
	key := scan.needKey
	rename := func(refs *foreignRefs) {
		written := refs.n
		add := map[string]bool{}
		for i, c := range ch.proxy.Columns {
			by := refs.cols[c.Name]
			if c.Name != "" && (by[ch.alias] || by[""] || key != "" && by[key] || refs.whole[ch.alias] || key != "" && refs.whole[key] || refs.cols[ch.alias][""]) {
				add[table[i].Name] = true
			}
		}
		for c := range add {
			refs.add(ch.scanAlias, c)
		}
		refs.n = written
	}
	rename(&n.refs)
	for i := range n.conjuncts {
		rename(&n.conjuncts[i].refs)
	}
}

// misplaced is the error for a function that the statement cannot have in its
// SET or RETURNING list.
func (ch *foreignChange) misplaced(agg, window bool) error {
	clause := strings.ToUpper(ch.target.Op.event())
	for _, r := range ch.returning {
		if agg && exprHasAggregate(r.Expr) {
			clause = "RETURNING"
		}
	}
	switch {
	case agg:
		return &PlanError{Code: "42803", Pos: ch.stmt.Pos(), Message: "aggregate functions are not allowed in " + clause}
	case window:
		return &PlanError{Code: "42P20", Pos: ch.stmt.Pos(), Message: "window functions are not allowed in " + clause}
	}
	return &PlanError{Code: "0A000", Pos: ch.stmt.Pos(), Message: "set-returning functions are not allowed in " + clause}
}

// targets resolves what the subplan returns, and the RETURNING list.
func (ch *foreignChange) targets(ctx *resolveContext, cat catalog.Catalog, scope *rtableScope) ([]Expr, Schema, error) {
	if ch.merge != nil {
		return ch.merge.targets(ch, ctx, cat)
	}
	t := ch.target
	table := t.Table
	if ch.proxy != nil {
		table = ch.proxy
	}
	pos := ch.stmt.Pos()
	var exprs []Expr
	var schema Schema
	column := func(i int) {
		c := ctx.schema[i]
		exprs = append(exprs, &ColumnRef{pos: pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx})
		schema = append(schema, c)
	}
	set := make([]Expr, len(table.Columns))
	values := newAssigner(cat, table)
	for _, a := range ch.set {
		if err := applyUpdateAssign(a, values, set, ctx, cat, scope); err != nil {
			return nil, nil, err
		}
	}
	for i, e := range set {
		if e != nil {
			t.SetColumns = append(t.SetColumns, i)
			t.Values = append(t.Values, e)
			exprs = append(exprs, e)
			schema = append(schema, SchemaColumn{Name: t.Table.Columns[i].Name, Type: ExprType(e)})
		}
	}
	n := len(table.Columns)
	others := n + 1 // where the columns of the other relations begin
	if t.tree == nil {
		column(n)
	} else if ctx.bindings[0].tableOidColIdx != n {
		others = n
	} else {
		t.tree.TableoidColumn = n
	}
	if t.OldRow >= 0 && !t.OldRowCopied {
		t.OldRow = len(exprs)
		for i := 0; i < n; i++ {
			column(i)
		}
	}
	if len(ch.returning) > 0 {
		var err error
		if t.tree != nil {
			// The row can have moved from the only member of the plan to another one:
			// the executor puts the member in the place of the target.
			ctx.bindings[0].singleLeafOID = 0
			// Its ctid is that of the row after the change, not that of the plan.
			defer func(at int) { ctx.bindings[0].ctidColIdx = at }(ctx.bindings[0].ctidColIdx)
			ctx.bindings[0].ctidColIdx = 0
		}
		if ch.outExprs, ch.outSchema, t.OldNewAt, err = resolveReturning(ch.returning, ch.options, ctx); err != nil {
			return nil, nil, err
		}
		read := make([]bool, len(ctx.schema))
		AddColumns(ch.outExprs, read)
		for i := others; i < len(read); i++ {
			if read[i] {
				t.Extras = append(t.Extras, i)
				column(i)
			}
		}
	}
	t.setReturned(ch.outExprs, ch.checkQual)
	if t.tree != nil {
		t.tree.Width = len(ctx.schema)
		t.setTreeReturned(ch)
	}
	t.setReturnedOrder(ch.outExprs)
	if t.Op == ForeignUpdate && t.tree == nil {
		if err := t.setUpdatedColumns(); err != nil {
			return nil, nil, err
		}
	}
	return exprs, schema, nil
}

func hasStoredGenerated(tbl *catalog.Table) bool {
	return slices.ContainsFunc(tbl.Columns, func(c catalog.Column) bool { return c.GeneratedExpr != "" && !c.GeneratedVirtual && !c.Dropped })
}

// setUpdatedColumns is get_rel_all_updated_cols.
func (t *ForeignTarget) setUpdatedColumns() error {
	names := map[string]bool{}
	stored := hasStoredGenerated(t.Table) // or upstream looks at none
	for _, i := range t.SetColumns {
		names[t.Table.Columns[i].Name] = true
	}
	for i, c := range t.Table.Columns {
		updated := slices.Contains(t.SetColumns, i)
		if stored && c.GeneratedExpr != "" && !updated {
			stmts, err := parser.Parse("SELECT " + c.GeneratedExpr)
			if err != nil {
				return err
			}
			var refs foreignRefs
			refs.collect(reflect.ValueOf(stmts[0].(*parser.SelectStmt).Targets), false)
			updated = len(refs.whole) > 0
			for col := range refs.cols {
				updated = updated || names[col]
			}
		}
		if updated {
			t.UpdatedColumns = append(t.UpdatedColumns, i)
		}
	}
	return nil
}

// planForeignTargets lets the wrappers plan the changes of foreign tables in the
// statement, once its scans are planned.
func planForeignTargets(root Node, cat catalog.Catalog) error {
	var first error
	forEachPlanNodeDeep(root, func(n Node) {
		var t *ForeignTarget
		var tree *ModifyTree
		var child *Node
		switch x := n.(type) {
		case *Insert:
			t = x.Foreign
		case *Update:
			t, tree, child = x.Foreign, x.Tree, &x.Child
		case *Delete:
			t, tree, child = x.Foreign, x.Tree, &x.Child
		}
		if tree != nil && first == nil {
			first = planTreeTargets(tree, child, cat)
			return
		}
		if t == nil || first != nil {
			return
		}
		if t.Virtual, first = virtualColumnsIn(cat, t.Table, t.Returned); first != nil {
			return
		}
		if first = fetchedColumns(cat, t.Table, t.Returned, false); first != nil {
			return
		}
		env := newFdwEnv(cat)
		if d := t.directScan(child); d != nil {
			fp, err := t.Routine.PlanDirectModify(env, t, d)
			if err != nil {
				first = err
				return
			}
			if fp != nil {
				direct := d.scan(t)
				direct.FdwExprs, direct.FdwPrivate = fp.FdwExprs, fp.FdwPrivate
				*child, t.Direct = direct, true
				return
			}
		}
		first = t.Routine.PlanForeignModify(env, t)
	})
	return first
}

// directScan holds the conditions of make_modifytable, and of the wrapper that
// nothing is left to do above the scan: it returns what the wrapper needs if the
// command could be done on the server alone.
func (t *ForeignTarget) directScan(child *Node) *ForeignDirect {
	if child == nil || !t.canBeDirect() {
		return nil
	}
	p, ok := (*child).(*Project)
	if !ok {
		return nil
	}
	for { // a subquery that was pulled up leaves one for its columns
		below, ok := p.Child.(*Project)
		if !ok {
			break
		}
		over := *p
		over.Child, over.Targets = below.Child, slices.Clone(p.Targets)
		for i, e := range p.Targets {
			if over.Targets[i], ok = replaceColumns(e, below.Targets); !ok {
				return nil
			}
		}
		p = &over
	}
	n := p.Child
	if f, ok := n.(*Filter); ok {
		if b, ok := f.Predicate.(*BooleanConst); !ok || !b.Value {
			return nil
		}
		n = f.Child
	}
	scan, ok := n.(*ForeignScan)
	if !ok || !scan.Planned || scan.limited {
		return nil
	}
	if scan.Rels != nil {
		return t.directJoin(p, scan)
	}
	if !scan.target {
		return nil
	}
	return &ForeignDirect{Scan: scan, Values: t.Values}
}

func (t *ForeignTarget) canBeDirect() bool {
	return !t.CheckOptions && !t.Captured && t.OldNewAt == 0 && !hasStoredGenerated(t.Table) &&
		!HasRowTrigger(t.Table, catalog.TriggerBefore, t.Op.event()) && !HasRowTrigger(t.Table, catalog.TriggerAfter, t.Op.event())
}

// hasForeignTarget reports whether n modifies a foreign table.
func hasForeignTarget(n Node) bool {
	switch x := n.(type) {
	case *Insert:
		return x.Foreign != nil
	case *Update:
		return x.Foreign != nil || x.Tree != nil && x.Tree.foreign
	case *Delete:
		return x.Foreign != nil || x.Tree != nil && x.Tree.foreign
	}
	return false
}
