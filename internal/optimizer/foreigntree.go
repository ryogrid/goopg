package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// ModifyTree describes the target of an UPDATE, DELETE or MERGE: a table, with its
// partitions or inheritance children. The child of the statement's node
// is one plan, with an Append of the members where a plain table has its scan. A
// row of it has the new values of SetColumns, then what RETURNING reads of other
// tables, and then junk columns, which say what row of which member it is and
// what rows of the other tables it was joined with.
type ModifyTree struct {
	// List is every table to change, in the order of the Append. Partitions that
	// the planner has excluded are left out.
	List []ModifyMember
	// Expanded says that the target has members of its own, with names of their own
	// in EXPLAIN. Else it is the one table of List.
	Expanded bool
	// CheckRole is ForeignTarget.PrivilegeCheckRole for rows moved to foreign
	// partitions.
	CheckRole    uint32
	CheckRoleSet bool

	SetColumns []int // of the target
	// Extras are the coordinates in the FROM list of the columns after those,
	// Width is that of the FROM list, and TableoidColumn the coordinate of the
	// member's OID, or -1.
	Extras         []int
	Width          int
	TableoidColumn int
	// Ctid is the name of the junk column with the row's ctid, and CtidAt,
	// TableoidAt and RowAt where the child has it, the member's OID and, for a
	// foreign table, a copy of the row; -1 if it has none.
	Ctid                      string
	CtidAt, TableoidAt, RowAt int
	// Recheck says that the child can be computed again for another version of the
	// target's row (EvalPlanQual).
	Recheck bool

	// Alias is the name of the target in the statement.
	Alias string

	lock   *LockRows // what PostgreSQL's target list has for the child
	root   *catalog.Table
	op     ForeignOp
	// foreign says that there are foreign members, and oldRow that they return
	// copies of their rows.
	foreign, oldRow bool
	// Pruned says that List lacks members which initial pruning took out of the
	// Append below. Only EXPLAIN has such a tree.
	Pruned bool
}

func modifyTreeAt(n Node) *ModifyTree {
	switch x := n.(type) {
	case *Update:
		return x.Tree
	case *Delete:
		return x.Tree
	case *Merge:
		return x.Tree
	}
	return nil
}

// Locked is the node that would lock the rows of child, the statement's plan, if
// it were a query, for EXPLAIN.
func (t *ModifyTree) Locked(child Node) *LockRows {
	lr := *t.lock
	lr.Child = child
	return &lr
}

// Result is the projection of child, the plan of the statement, if PostgreSQL has a
// Result for it above the Append of an inheritance tree, which is first.
func (t *ModifyTree) Result(child Node) (proj *Project, first Node) {
	lr := t.Locked(child)
	if proj, first = lr.Projection(); proj == nil || !lr.NeedsResult(first, lr.PlanTargets(proj, nil)) {
		return nil, nil
	}
	return proj, first
}

// Changes says that c is a column of one of the tables to change.
func (t *ModifyTree) Changes(c RelOutput) bool {
	return slices.ContainsFunc(t.List, func(m ModifyMember) bool { return c == leafOutput(m.Scan, c.Column) })
}

// Root is the target.
func (t *ModifyTree) Root() *catalog.Table { return t.root }

// recheckable says that no row needs a test besides that of Recheck: servers test
// the rows that they change themselves.
func (t *ModifyTree) recheckable() bool {
	return t.Recheck || !slices.ContainsFunc(t.List, func(m ModifyMember) bool { return m.Foreign == nil })
}

// ModifyMember is one table of a ModifyTree.
type ModifyMember struct {
	Table *catalog.Table
	Scan  Node // its scan, for the name that EXPLAIN shows
	// Foreign is the target that a foreign table is. If it is Direct, Scan does
	// the work.
	Foreign *ForeignTarget
}

// HasForeignLeaf reports whether tbl has a foreign table among its partitions.
func HasForeignLeaf(im *catalog.InMemory, tbl *catalog.Table, detachEpoch uint64) bool {
	return tbl.PartitionMethod != "" && im.HasForeignServers() &&
		slices.ContainsFunc(collectAllPartitionLeaves(im, tbl, detachEpoch), func(t *catalog.Table) bool { return t.ForeignServerName != "" })
}

// capturesRows reports a trigger of tbl that has a transition table for event
// (MakeTransitionCaptureState): for the new rows, or for any if old is set.
func capturesRows(tbl *catalog.Table, event string, old bool) bool {
	return slices.ContainsFunc(tbl.Triggers, func(t catalog.Trigger) bool {
		return (t.NewTransitionTable != "" || old && t.OldTransitionTable != "") &&
			slices.ContainsFunc(t.Events, func(e string) bool { return strings.EqualFold(e, event) })
	})
}

// CapturesNewRows reports a trigger of tbl that has the new rows of event as a
// transition table.
func CapturesNewRows(tbl *catalog.Table, event string) bool { return capturesRows(tbl, event, false) }

// CapturesRows reports a trigger of tbl that has rows of event as a transition table.
func CapturesRows(tbl *catalog.Table, event string) bool { return capturesRows(tbl, event, true) }

// modifyTreeOf is expand_inherited_rtentry for a target: tbl and its children, or
// its partitions. It is nil for a target whose rows no scan identifies: a view with
// triggers, a system catalog, or a foreign table alone.
func modifyTreeOf(cat catalog.Catalog, tbl *catalog.Table, only bool) []*catalog.Table {
	im := inMemoryCat(cat)
	if im == nil || tbl.View != nil || tbl.Virtual || tbl.Schema == "pg_catalog" || tbl.Schema == "information_schema" {
		return nil
	}
	var members []*catalog.Table
	if only {
		members = []*catalog.Table{tbl}
	} else if tbl.PartitionMethod != "" {
		members = collectAllPartitionLeaves(im, tbl, currentPartitionDetachEpoch(cat))
	} else {
		members = append([]*catalog.Table{tbl}, im.AllInheritors(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid), currentTempOwner(cat))...)
	}
	if len(members) == 1 && tbl.ForeignServerName != "" && !planStateOf(cat).withoutWrappers() {
		return nil
	}
	return members
}

// planTreeChange plans an UPDATE or DELETE as a query for the rows to change.
func planTreeChange(op ForeignOp, in foreignChangeInput, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (*ModifyTree, Node, *foreignChange, error) {
	tree := &ModifyTree{root: in.tbl, op: op, TableoidColumn: -1}
	tree.CheckRole, tree.CheckRoleSet = viewCheckRole(in.chain)
	members := map[uint32]*catalog.Table{}
	tables := modifyTreeOf(cat, in.tbl, in.only)
	tree.Expanded = len(tables) != 1 || tables[0].OID != in.tbl.OID
	for _, m := range tables {
		if m.ForeignServerName == "" {
			continue
		}
		m = readThrough(in.tbl, m)
		members[m.OID] = m
		tree.foreign = true
		tree.oldRow = tree.oldRow || op == ForeignUpdate || HasRowTrigger(m, catalog.TriggerBefore, "delete") || HasRowTrigger(m, catalog.TriggerAfter, "delete")
	}
	root := &ForeignTarget{Op: op, Table: in.tbl, OldRow: -1, tree: tree}
	node, ch, err := planForeignChange(root, in, cat, ps, scope)
	if err != nil {
		return nil, nil, nil, err
	}
	lock, ok := node.(*LockRows)
	if !ok || len(lock.Locks) == 0 {
		return nil, nil, nil, &PlanError{Code: "XX000", Pos: in.pos, Message: fmt.Sprintf("unexpected plan %T of a statement that changes foreign tables", node)}
	}
	child := lock.Child
	tree.lock, lock.tree = lock, tree
	tree.Alias = root.Alias
	tree.SetColumns, tree.Extras, tree.Recheck, tree.Ctid = root.SetColumns, root.Extras, lock.Recheck, lock.Locks[0].CtidName()
	junk := func(name string) int {
		return slices.IndexFunc(child.Output(), func(c SchemaColumn) bool { return c.Resjunk && c.Name == name })
	}
	tree.CtidAt, tree.TableoidAt, tree.RowAt = junk(tree.Ctid), junk(lock.Locks[0].TableoidName()), junk(oldRowMark(tree.Ctid))
	for _, leaf := range treeLeaves(child, tree.Ctid) {
		m := ModifyMember{Table: ScanTable(leaf), Scan: leaf}
		if fs, ok := leaf.(*ForeignScan); ok {
			if op == foreignMerge {
				return nil, nil, nil, mergeUnsupported(fs.Table)
			}
			tbl := members[fs.Table.OID]
			if tbl == nil {
				return nil, nil, nil, &PlanError{Code: "XX000", Pos: in.pos, Message: fmt.Sprintf("foreign table \"%s\" is not a target", fs.Table.Name)}
			}
			t, err := newForeignTarget(cat, tbl, true, op)
			if err != nil {
				return nil, nil, nil, err
			}
			if t == nil { // for the columns of the statement alone
				continue
			}
			t.Root, t.Captured = in.tbl, capturesRows(in.tbl, op.event(), true)
			m.Table, m.Foreign = t.Table, t
			if err := m.Foreign.setMember(root, ch.checkQual, fs); err != nil {
				return nil, nil, nil, err
			}
		}
		tree.List = append(tree.List, m)
	}
	if len(tree.List) > 0 && (tree.CtidAt < 0 || len(tree.List) > 1 && tree.TableoidAt < 0) {
		return nil, nil, nil, &PlanError{Code: "XX000", Pos: in.pos, Message: "the plan has no row identity for the table to change"}
	}
	return tree, child, ch, nil
}

// bind tells the scans of the members that their tables are changed. all says that
// all columns are needed, whatever the statement reads.
func (t *ModifyTree) bind(ch *foreignChange, from Node, ctx *resolveContext, all bool) {
	s := *ch.stmt
	s.Targets = s.Targets[:len(s.Targets)-len(ch.returning)] // what RETURNING reads comes from the change
	var need *foreignNeed
	scope := rtableScopeFrom(ctx)
	for _, scan := range foreignLeavesOf(from) {
		if scope.markedRel(scan.RTID) != ctx.bindings[0].rtid {
			continue
		}
		scan.target, scan.tree, scan.NeedCtid = true, t, true
		scan.RowMark = LockStrengthForUpdate
		scan.PrivilegeCheckRole, scan.PrivilegeCheckRoleSet, scan.SkipPrivilegeCheck = t.CheckRole, t.CheckRoleSet, true
		if need == nil {
			if need = statementNeed(&s, ctx); all {
				need.all, need.wholeRow = true, true
			}
			if ch.proxy != nil {
				need.renameColumns(ch, scan, t.root.Columns)
			}
		}
		scan.ownNeed = need
	}
}

// setTreeReturned notes that RETURNING or the condition of a view reads the ctid.
func (t *ForeignTarget) setTreeReturned(ch *foreignChange) {
	n := len(t.Table.Columns)
	t.Returned[n] = false // the column there is the tableoid
	exprs := slices.Clone(ch.outExprs)
	if ch.checkQual != nil {
		exprs = append(exprs, ch.checkQual)
	}
	if t.OldNewAt > 0 {
		t.Returned[n] = ReturnedColumns(ch.outExprs, n, n, t.OldNewAt)[n]
	}
	for _, e := range exprs {
		WalkExprHostScope(e, func(x Expr) {
			if _, ok := x.(*CTIDExpr); ok {
				t.Returned[n] = true
			}
		})
	}
}

// assigned is Update.Set: the values are those of the child. A literal is kept,
// as an error of its type has its position.
func (t *ModifyTree) assigned(ch *foreignChange) []Expr {
	set := make([]Expr, len(t.root.Columns))
	for i, at := range t.SetColumns {
		e := ch.target.Values[i]
		if _, literal := e.(*StringConst); !literal {
			e = &NullConst{pos: e.Pos(), Type: ExprType(e)}
		}
		set[at] = e
	}
	return set
}

// oldRowMark is the name of the column that goes with a ctid column of a foreign
// table to change, with a copy of the row.
func oldRowMark(ctid string) string {
	return copyMarkPrefix + strings.TrimPrefix(ctid, ctidMarkPrefix)
}

// treeLeaves are the scans below n that return the junk column ctid.
func treeLeaves(n Node, ctid string) []Node {
	var out []Node
	var walk func(Node)
	walk = func(n Node) {
		if fs, ok := n.(*ForeignScan); ok {
			if fs.tree != nil {
				out = append(out, fs)
			}
			return
		}
		if tbl, _, schema := heapScanOf(n); tbl != nil {
			if RowMarkColumn(*schema) == ctid {
				out = append(out, n)
			}
			return
		}
		for _, k := range boundaryWalkChildren(n) {
			walk(k)
		}
	}
	walk(n)
	return out
}

// setMember gives t, whose scan is scan, what the statement on root does with it.
func (t *ForeignTarget) setMember(root *ForeignTarget, check Expr, scan *ForeignScan) error {
	t.RTIndex, t.Alias = scan.RTIndex, scan.Alias
	t.PrivilegeCheckRole, t.PrivilegeCheckRoleSet = root.tree.CheckRole, root.tree.CheckRoleSet
	cols := MemberColumns(root.Table, t.Table)
	at := func(i int) int { // -1 if t does not have the column
		if i < len(cols) {
			return cols[i]
		}
		return len(t.Table.Columns) // ctid
	}
	for _, i := range root.SetColumns {
		t.SetColumns = append(t.SetColumns, cols[i])
	}
	t.HasReturning, t.CheckOptions, t.OldNewAt = root.HasReturning, root.CheckOptions, root.OldNewAt
	t.Returned = make([]bool, len(t.Table.Columns)+1)
	for i, used := range root.Returned {
		if j := at(i); used && j >= 0 {
			t.Returned[j] = true
		}
	}
	for _, i := range root.returnedOrder {
		if i < 0 {
			continue // no member is joined
		}
		if j := at(i); j >= 0 {
			t.returnedOrder = append(t.returnedOrder, j)
		}
	}
	if t.Op == ForeignUpdate {
		return t.setUpdatedColumns()
	}
	return nil
}

// planTreeTargets is the part of planForeignTargets for the members of a tree.
func planTreeTargets(tree *ModifyTree, child *Node, cat catalog.Catalog) error {
	slots := tree.directSlots(child)
	for i := range tree.List {
		m := &tree.List[i]
		t := m.Foreign
		if t == nil {
			continue
		}
		var err error
		if t.Virtual, err = virtualColumnsIn(cat, t.Table, t.Returned); err != nil {
			return err
		}
		if err := fetchedColumns(cat, t.Table, t.Returned, false); err != nil {
			return err
		}
		env := newFdwEnv(cat)
		if slot := slots[m.Scan]; slot.node != nil && t.canBeDirect() {
			d := &ForeignDirect{Scan: m.Scan.(*ForeignScan)}
			ok := true
			for _, e := range slot.values {
				moved, err := toMember(e, tree.root, t.Table)
				if ok = ok && err == nil; ok {
					d.Values = append(d.Values, moved)
				}
			}
			t.Values = d.Values
			if ok && !d.Scan.limited {
				fp, err := t.Routine.PlanDirectModify(env, t, d)
				if err != nil {
					return err
				}
				if fp != nil {
					scan := d.scan(t)
					scan.FdwExprs, scan.FdwPrivate, scan.Async = fp.FdwExprs, fp.FdwPrivate, false
					scan.schema = (*slot.node).Output()
					*slot.node, m.Scan, t.Direct = scan, scan, true
					continue
				}
			}
		}
		if err := t.Routine.PlanForeignModify(env, t); err != nil {
			return err
		}
	}
	return nil
}

// directSlot is the place of a scan in the plan if nothing is done with its rows
// but computing the new values, over the target's columns.
type directSlot struct {
	node   *Node
	values []Expr
}

// directSlots finds the scans of the members that the plan of the statement
// returns as they are.
func (t *ModifyTree) directSlots(child *Node) map[Node]directSlot {
	out := map[Node]directSlot{}
	top, ok := (*child).(*Project)
	if !ok || len(t.Extras) > 0 {
		return out
	}
	values := top.Targets[:len(t.SetColumns)]
	add := func(slot *Node) {
		n := *slot
		for {
			switch x := n.(type) {
			case *Project:
				n = x.Child
				continue
			case *Filter:
				if b, ok := x.Predicate.(*BooleanConst); ok && b.Value {
					n = x.Child
					continue
				}
			case *ForeignScan:
				if x.tree != nil {
					out[x] = directSlot{slot, values}
				}
			}
			return
		}
	}
	so, ok := top.Child.(*SetOp)
	if !ok {
		add(child)
		return out
	}
	var walk func(*SetOp)
	walk = func(s *SetOp) {
		for _, side := range [...]*Node{&s.Left, &s.Right} {
			if l, ok := (*side).(*SetOp); ok && l.All && l.Op == parser.SetOpUnion {
				walk(l)
			} else {
				add(side)
			}
		}
	}
	walk(so)
	return out
}

// memberColumn finds a parent's column in a child, by name (make_inh_translation_list).
func memberColumn(leaf *catalog.Table, c catalog.Column) int {
	if c.Dropped {
		return -1
	}
	return slices.IndexFunc(leaf.Columns, func(l catalog.Column) bool { return !l.Dropped && l.Name == c.Name })
}

// MemberColumns maps root's columns to leaf's, -1 if there is none.
func MemberColumns(root, leaf *catalog.Table) []int {
	out := make([]int, len(root.Columns))
	for i, c := range root.Columns {
		out[i] = memberColumn(leaf, c)
	}
	return out
}

// toMember translates an expression on root to one on leaf (adjust_appendrel_attrs).
func toMember(e Expr, root, leaf *catalog.Table) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	cols := MemberColumns(root, leaf)
	out, ok := CloneExprReplacingColumnRefs(e, func(c *ColumnRef) Expr {
		if c.Index < 0 || c.Index >= len(cols) || cols[c.Index] < 0 || cols[c.Index] == c.Index {
			return nil
		}
		moved := *c
		moved.Index = cols[c.Index]
		return &moved
	})
	if !ok || exprHasSublinkPlan(e) && !slices.Equal(cols, identity(len(cols))) {
		return nil, &PlanError{Code: "0A000", Message: fmt.Sprintf("condition of the view cannot be translated for foreign table \"%s\"", leaf.Name)}
	}
	return out, nil
}

func identity(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// RetargetTableOid returns exprs with to as the tableoid of a row from
// partition or child to of from, the target of the statement. Other relations
// of the statement keep theirs. RETURNING has TableOidExpr.Returned instead.
func RetargetTableOid(exprs []Expr, from, to uint32) []Expr {
	out := make([]Expr, len(exprs))
	for i, e := range exprs {
		out[i] = e
		reads := false
		walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(n Expr) bool {
			_, is := n.(*TableOidExpr)
			reads = reads || is
			return true
		}})
		if !reads {
			continue
		}
		if c, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
			if t, ok := n.(*TableOidExpr); ok && t.TableOID == from && t.SourceTableIdx <= 1 {
				c := *t
				c.TableOID = to
				return &c
			}
			return n
		}}); ok {
			out[i] = c
		}
	}
	return out
}

func isIntegerType(t catalog.Type) bool {
	switch t.Name {
	case "int2", "smallint", "int4", "int", "integer", "int8", "bigint":
		return !t.IsArray
	}
	return false
}
