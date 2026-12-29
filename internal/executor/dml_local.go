package executor

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// dml_local.go changes the rows of local tables for UPDATE and DELETE, with and
// without FROM and USING (ExecUpdate, ExecDelete and ExecCrossPartitionUpdate in
// nodeModifyTable.c). A row is changed as soon as the scan finds it. The scan
// does not meet the versions that the command writes: their command id hides
// them.

// dmlMember is a local table whose rows the statement changes: the target
// itself, an inheritance child or a partition.
type dmlMember struct {
	tbl  *catalog.Table
	rel  storage.RelFileNode
	cols []catalog.Column
	// colMap has the table's column for each column of the target; it is nil if
	// they are the same.
	colMap    []int
	inView    []optimizer.Expr // for a MERGE into a view: what makes a row one of its
	partition bool
	triggers  bool // the target has some
	// virtual are the target's virtual columns that the table computes in
	// another way.
	target  *catalog.Table
	virtual []optimizer.VirtualColumn

	// setRefs are the columns that SET reads, for updateSetRefCols.
	setRefs    []int
	setRefsAll bool

	// match is a condition besides those of the statement.
	match func(Row) (bool, error)

	// quals are the conditions of the statement for a joined row; own are those
	// of them that read the target only, joint those that read more.
	quals, own, joint []optimizer.Expr

	at *storage.ItemPointer // the only row that is changed, for WHERE CURRENT OF

	refs *bool // the answer of referenced
	// passed are the columns whose out-of-line values nothing but the statement reads.
	passed []bool

	attrs *indexAttrs
}

// indexAttrs are the columns that the indexes of a table use: those that a
// foreign key can refer to, and the others.
type indexAttrs struct{ key, other []int }

// indexChanged is HeapDetermineColumnsInfo: whether the values of such keys, or
// of any column that an index uses, differ. The columns of SET do not tell it if a
// trigger or a generated column has changed another one.
func (m *dmlMember) indexChanged(ctx *Context, old, new Row) (key, any bool) {
	if m.attrs == nil {
		m.attrs = &indexAttrs{}
		for _, idx := range ctx.Catalog.IndexesOnTable(m.tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
			for i, col := range m.cols {
				if slices.Contains(idx.Columns, col.Name) && isKeyIndex(idx) {
					m.attrs.key = append(m.attrs.key, i)
				} else if indexReadsColumn(ctx.inMemory(), idx, m.tbl, col.Name) {
					m.attrs.other = append(m.attrs.other, i)
				}
			}
		}
	}
	differ := func(attrs []int) bool {
		return slices.ContainsFunc(attrs, func(i int) bool {
			a, b := old[i], new[i]
			return a.IsNull() != b.IsNull() || !a.IsNull() && (!datumEquals(a, b) || a.Format() != b.Format())
		})
	}
	key = differ(m.attrs.key)
	return key, key || differ(m.attrs.other)
}

// referenced says whether foreign keys refer to the table. It looks at all
// tables, so it is asked only if the answer matters.
func (m *dmlMember) referenced(ctx *Context) bool {
	if m.refs == nil {
		is := fkReferenced(ctx, m.tbl)
		m.refs = &is
	}
	return *m.refs
}

// rowRead says whether event reads the columns of the rows of m, apart from what the
// statement itself does with them.
func (m *dmlMember) rowRead(ctx *Context, event string) bool {
	return tableHasTrigger(m.tbl, "before", event, true) || tableHasTrigger(m.tbl, "after", event, true) || m.referenced(ctx)
}

// toTarget returns row in the column order of the target.
func (m *dmlMember) toTarget(ctx *Context, row Row) (Row, error) {
	if len(m.virtual) == 0 {
		return inParentOrder(row, m.colMap), nil
	}
	row, err := m.detoasted(ctx, row)
	if err != nil {
		return nil, err
	}
	return withVirtual(ctx, m.target, m.virtual, slices.Clone(inParentOrder(row, m.colMap)))
}

// likeTarget says that a row of the table is one of the target as it is.
func (m *dmlMember) likeTarget() bool { return m.colMap == nil && len(m.virtual) == 0 }

// detoasted returns row with its out-of-line values.
func (m *dmlMember) detoasted(ctx *Context, row Row) (Row, error) {
	if !needsDetoast(row) {
		return row, nil
	}
	return DetoastRow(ctx, m.rel, m.cols, row)
}

// fetch reads the row at tid that is changed. Values out of line stay so if only
// the statement can read them; it does that by detoasted.
func (m *dmlMember) fetch(ctx *Context, tid storage.ItemPointer) (Row, error) {
	row, err := fetchStoredRow(ctx, m.tbl, tid)
	if err != nil || !needsDetoast(row) {
		return row, err
	}
	if m.passed == nil {
		m.passed = make([]bool, len(m.cols))
		im, _ := underlyingInMemory(ctx.Catalog)
		plain := !m.partition && partitionParentTable(im, m.tbl) == nil && m.likeTarget() && !m.triggers && len(m.tbl.Triggers) == 0 && len(m.tbl.CheckConstraints) == 0 &&
			len(m.tbl.ForeignKeys) == 0 && !m.referenced(ctx)
		for i, c := range m.cols {
			plain = plain && c.GeneratedExpr == ""
			m.passed[i] = c.DeclaredTypeName == ""
		}
		for _, idx := range ctx.Catalog.IndexesOnTable(m.tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
			for i, c := range m.cols {
				if indexReadsColumn(ctx.inMemory(), idx, m.tbl, c.Name) {
					m.passed[i] = false
				}
			}
		}
		if !plain {
			clear(m.passed)
		}
	}
	for i := range row {
		if !m.passed[i] {
			if row[i], err = DetoastAttr(ctx, m.rel, m.cols[i], row[i]); err != nil {
				return nil, err
			}
		}
	}
	return row, nil
}

func indexReadsColumn(im *catalog.InMemory, idx *catalog.Index, tbl *catalog.Table, name string) bool {
	return slices.Contains(idx.Columns, name) || slices.Contains(idx.IncludeColumns, name) ||
		slices.Contains(indexPredicateColumns(im, idx, tbl), name) || slices.Contains(indexExpressionColumns(im, idx, tbl), name)
}

// dmlTables returns target and its members, without the partitions for which
// cond, which may be nil, is never true (expand_partitioned_rtentry). partition
// says which are partitions.
func dmlTables(ctx *Context, target *catalog.Table, only bool, cond optimizer.Expr) (tables []*catalog.Table, partition map[uint32]bool) {
	tables = []*catalog.Table{target}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || only {
		return tables, nil
	}
	db := catalog.NamespaceDBOid(target.DBOid)
	if target.PartitionMethod != "" {
		partition = map[uint32]bool{}
		if !partitionPruningOn(ctx) {
			cond = nil
		}
		left := optimizer.PruneTargets(im, ctx, target, cond)
		for _, leaf := range collectDMLPartitionLeaves(im, target.OID, ctx.Snap.PartitionDetachEpoch, db) {
			if left(leaf) {
				partition[leaf.OID] = true
				tables = append(tables, leaf)
			}
		}
	}
	return append(tables, im.AllInheritors(target.OID, db, sessionTempOwner(ctx))...), partition
}

// lockTargetMembers locks what the Update, Delete or Merge n changes besides its
// target, which is locked.
func lockTargetMembers(ctx *Context, n optimizer.Node, pruned map[uint32]bool) error {
	var target *catalog.Table
	var only bool
	var cond optimizer.Expr
	switch x := n.(type) {
	case *optimizer.Update:
		target, only = x.Table, x.Only
		if cond = x.FromPred; len(x.FromScans) == 0 && target.PartitionMethod != "" && x.Child != nil {
			_, cond, _, _ = extractScan(x.Child)
		}
	case *optimizer.Delete:
		target, only = x.Table, x.Only
		if cond = x.UsingPred; len(x.UsingScans) == 0 && target.PartitionMethod != "" && x.Child != nil {
			_, cond, _, _ = extractScan(x.Child)
		}
	case *optimizer.Merge:
		target, only, cond = x.Target, x.Only, x.TargetCondition()
	}
	if t := treeOf(n); t != nil {
		for _, tbl := range localMembers(t, pruned) {
			if err := lockTargetMember(ctx, target, tbl); err != nil {
				return err
			}
		}
		return nil
	}
	tables, _ := dmlTables(ctx, target, only, cond)
	for _, tbl := range tables[1:] {
		if tbl.ForeignServerName != "" {
			continue // refused when it is executed
		}
		if err := lockTargetMember(ctx, target, tbl); err != nil {
			return err
		}
	}
	return nil
}

func treeOf(n optimizer.Node) *optimizer.ModifyTree {
	switch x := n.(type) {
	case *optimizer.Update:
		return x.Tree
	case *optimizer.Delete:
		return x.Tree
	case *optimizer.Merge:
		return x.Tree
	}
	return nil
}

func lockTargetMember(ctx *Context, target, tbl *catalog.Table) error {
	if target.PartitionMethod != "" {
		return lockRoutingPathPartitions(ctx, target, tbl)
	}
	return ctx.acquireWriteLockTxn(ctx.Catalog.RelFileNode(tbl))
}

// dmlMembers returns the local tables that a statement on target changes, and
// locks them. cond is as in dmlTables.
func dmlMembers(ctx *Context, target *catalog.Table, only bool, cond optimizer.Expr, refused string) ([]*dmlMember, error) {
	tables, partition := dmlTables(ctx, target, only, cond)
	if refused == "" {
		if err := refuseForeignHeap(ctx, tables...); err != nil {
			return nil, err
		}
	} else if err := refuseForeignTarget(ctx, refused, tables...); err != nil {
		return nil, err
	}
	return dmlMembersOf(ctx, target, tables, partition)
}

// dmlMembersOf is dmlMembers for known tables. partition says which are partitions,
// or all are if target has any and it is nil.
func dmlMembersOf(ctx *Context, target *catalog.Table, tables []*catalog.Table, partition map[uint32]bool) ([]*dmlMember, error) {
	members := make([]*dmlMember, 0, len(tables))
	im, _ := underlyingInMemory(ctx.Catalog)
	for _, tbl := range tables {
		if tbl != target {
			if err := lockTargetMember(ctx, target, tbl); err != nil {
				return nil, err
			}
			// It can have been changed or dropped while this waited
			// (find_all_inheritors).
			if im != nil {
				var ok bool
				if tbl, ok = im.LookupTableByOID(tbl.OID, catalog.NamespaceDBOid(target.DBOid)); !ok {
					continue
				}
			}
		} else if err := ctx.acquireWriteLockTxn(ctx.Catalog.RelFileNode(tbl)); err != nil {
			return nil, err
		}
		m := &dmlMember{tbl: tbl, rel: ctx.Catalog.RelFileNode(tbl), cols: tbl.Columns, partition: partition[tbl.OID] || partition == nil && target.PartitionMethod != "", triggers: len(target.Triggers) > 0}
		if tbl != target {
			if !partitionColOrderMatches(target.Columns, tbl.Columns) {
				m.colMap = buildInheritColMap(target.Columns, tbl.Columns)
			}
			var err error
			m.target = target
			if m.virtual, err = virtualThrough(ctx, target, tbl.Columns); err != nil {
				return nil, err
			}
		}
		members = append(members, m)
	}
	return members, nil
}

// joinRows calls fn with every combination of a row of each set.
func joinRows(sets [][]Row, prefix Row, fn func(Row) error) error {
	if len(sets) == 0 {
		return fn(prefix)
	}
	for _, row := range sets[0] {
		if len(prefix) > 0 {
			row = append(prefix[:len(prefix):len(prefix)], row...)
		}
		if err := joinRows(sets[1:], row, fn); err != nil {
			return err
		}
	}
	return nil
}

// joinSets collects the rows of the items of FROM or USING that meet the
// conditions which read one item only, and gives each member of target its
// conditions. As in a join, a condition on several items is not looked at for rows
// that others have dropped.
func joinSets(ctx *Context, target *catalog.Table, members []*dmlMember, nodes []optimizer.Node, pred optimizer.Expr) ([][]Row, error) {
	widths := []int{len(target.Columns)}
	for _, n := range nodes {
		widths = append(widths, len(n.Output()))
	}
	var alone [][]optimizer.Expr
	var quals, own, joint []optimizer.Expr
	if len(nodes) > 0 {
		var equal []optimizer.Expr
		alone, equal, joint = optimizer.JoinQuals(pred, widths...)
		own, joint = alone[0], slices.Concat(equal, joint)
		quals = slices.Concat(slices.Concat(alone...), joint)
	} else if pred != nil {
		quals = []optimizer.Expr{pred}
		own = quals
	}
	for _, m := range members {
		m.quals, m.own, m.joint = quals, own, joint
		if m.tbl != target {
			for _, q := range []*[]optimizer.Expr{&m.quals, &m.own, &m.joint} {
				*q = optimizer.RetargetTableOid(*q, target.OID, m.tbl.OID)
			}
		}
	}
	sets := make([][]Row, len(nodes))
	before := widths[0]
	for i, n := range nodes {
		rows, err := collectNodeRows(n, ctx)
		if err != nil {
			return nil, err
		}
		if quals := alone[i+1]; len(quals) > 0 {
			joined := make(Row, before+widths[i+1])
			kept := rows[:0]
			for _, row := range rows {
				copy(joined[before:], row)
				if ok, err := allHold(ctx, quals, &MaterializedSlot{row: joined}); err != nil {
					return nil, err
				} else if ok {
					kept = append(kept, row)
				}
			}
			rows = kept
		}
		sets[i] = rows
		before += widths[i+1]
	}
	return sets, nil
}

// allHold is ExecQual: it stops at the first condition that is not true.
func allHold(ctx *Context, quals []optimizer.Expr, slot SlotView) (bool, error) {
	for _, q := range quals {
		v, err := evalExprSlot(q, slot, ctx)
		if err != nil || v.IsNull() || v.Kind != KindBool || !v.BoolValue() {
			return false, err
		}
	}
	return true, nil
}

// rowQualifies evaluates conditions of the statement for a version of a row of m,
// joined with from. at is what ctid reads.
func rowQualifies(ctx *Context, m *dmlMember, quals []optimizer.Expr, version, from Row, at storage.ItemPointer) (bool, error) {
	if m.match != nil {
		if ok, err := m.match(version); err != nil || !ok {
			return false, err
		}
	}
	if len(quals) == 0 {
		return true, nil
	}
	row, err := m.detoasted(ctx, version)
	if err != nil {
		return false, err
	}
	if row, err = m.toTarget(ctx, row); err != nil {
		return false, err
	}
	row = withJoined(row, from)
	return allHold(ctx, quals, &MaterializedSlot{row: row, hasCTID: true, ctidBlock: uint32(at.Block), ctidOff: at.Offset})
}

// memberExprs are expressions with the tableoid of each member of the target.
type memberExprs map[uint32][]optimizer.Expr

func (e *memberExprs) of(exprs []optimizer.Expr, target, tbl *catalog.Table) []optimizer.Expr {
	if tbl.OID == target.OID {
		return exprs
	}
	own, ok := (*e)[tbl.OID]
	if !ok {
		own = optimizer.RetargetTableOid(exprs, target.OID, tbl.OID)
		if *e == nil {
			*e = memberExprs{}
		}
		(*e)[tbl.OID] = own
	}
	return own
}

func withJoined(row, from Row) Row {
	if len(from) == 0 {
		return row
	}
	return append(append(make(Row, 0, len(row)+len(from)), row...), from...)
}

// ownCommand gives the statement a command id if its caller has none, so that
// its scan does not meet what it writes. The returned function takes it back.
func (c *Context) ownCommand() func() {
	if c.CmdID != storage.InvalidCommandId {
		return func() {}
	}
	c.GetCurrentCommandId(true)
	c.CommandCounterIncrement()
	c.CmdID = c.GetCurrentCommandId(true)
	return func() {
		c.CommandCounterIncrement()
		c.CmdID = storage.InvalidCommandId
	}
}

// scanMembers finds the rows of m that meet the conditions, and calls change for
// each of them, once for each row of the join. change says whether it is done
// with the row: PostgreSQL skips the other join rows then, as rows that the
// command itself has changed.
func scanMembers(ctx *Context, m *dmlMember, sets [][]Row, change func(ptr storage.ItemPointer, row, from Row) (bool, error)) error {
	var scanPred optimizer.Expr
	recheck := len(sets) > 0 || !m.likeTarget() || m.match != nil
	if !recheck {
		if len(m.own) > 0 {
			scanPred = m.own[0]
		}
	}
	pair := MaterializedSlot{hasCTID: true} // the target's row and a joined one
	return scanMatchingAt(ctx, m.rel, m.tbl.OID, m.cols, scanPred, m.at, func(blk storage.BlockNumber, slot uint16, row Row) error {
		ptr := storage.ItemPointer{Block: blk, Offset: slot}
		if recheck {
			if ok, err := rowQualifies(ctx, m, m.own, row, nil, ptr); err != nil || !ok {
				return err
			}
		}
		if len(sets) == 0 {
			_, err := change(ptr, row, nil)
			return err
		}
		done := false
		if len(m.joint) > 0 {
			whole, err := m.detoasted(ctx, row)
			if err != nil {
				return err
			}
			if whole, err = m.toTarget(ctx, whole); err != nil {
				return err
			}
			pair.row = append(pair.row[:0], whole...)
			pair.ctidBlock, pair.ctidOff = uint32(blk), slot
		}
		width := len(pair.row)
		return joinRows(sets, nil, func(from Row) error {
			if len(m.joint) > 0 {
				pair.row = append(pair.row[:width], from...)
				if ok, err := allHold(ctx, m.joint, &pair); err != nil || !ok {
					return err
				}
			}
			if done {
				return nil
			}
			var err error
			done, err = change(ptr, row, from)
			return err
		})
	})
}

// updateRow makes a new version of the row at ptr, whose version row the scan
// found.
func (o *updateOp) updateRow(m *dmlMember, ptr storage.ItemPointer, row, from Row) (bool, error) {
	ctx := o.ctx
	if err := refuseCatalogChange(m.tbl); err != nil {
		return false, err
	}
	if err := o.reach(m.tbl); err != nil {
		return false, err
	}
	newRow, err := o.newVersion(m, row, from, ptr)
	if err != nil {
		return false, err
	}
	t := &rowTarget{ctx: ctx, rel: m.rel, cols: m.cols, ptr: ptr, req: multixact.StatusNoKeyUpdate}
	if o.keysChanged { // the lock for triggers: ExecUpdateLockMode
		t.req = multixact.StatusUpdate
	}
	// recheck is EvalPlanQual for the version latest, which another transaction
	// wrote.
	recheck := func(latest Row) (bool, error) {
		if o.merge != nil {
			o.merge.latest, o.merge.ptr = latest, t.ptr
			return false, nil
		}
		var ok bool
		var err error
		if o.tree != nil {
			if ok, err = o.tree.recheck(ctx, t.ptr); ok && err == nil {
				o.given, from = o.tree.given(), o.tree.joined(m.tbl.OID)
			}
		} else {
			ok, err = rowQualifies(ctx, m, m.quals, latest, from, t.ptr)
		}
		if err != nil || !ok {
			return false, err
		}
		row = latest
		newRow, err = o.newVersion(m, row, from, t.ptr)
		return err == nil, err
	}
	// otherColumns says that columns besides those of SET may change.
	otherColumns := m.tbl != o.plan.Table || slices.ContainsFunc(m.cols, func(c catalog.Column) bool { return c.GeneratedExpr != "" })
	if tableHasTrigger(m.tbl, "before", "update", true) {
		latest, gone, err := o.merge.lockRow(t)
		if err != nil || gone {
			return false, err
		}
		if latest != nil {
			if ok, err := recheck(latest); err != nil || !ok {
				return false, err
			}
		}
		ret, ok, err := fireTriggersCols(ctx, m.tbl, "before", "update", row, newRow, o.updateColumns())
		if err != nil || !ok {
			return false, err
		}
		newRow = ret
		if err := m.computeGenerated(ctx, newRow); err != nil {
			return false, err
		}
		otherColumns = true
	}
	deleteFired := false
	for {
		dst, dstRow, err := o.leaves(m, newRow)
		noPartition := err
		moves := dst != nil || isNoPartition(err)
		if err != nil && !moves {
			return false, err
		}
		if moves {
			// The row goes to another partition: ExecCrossPartitionUpdate.
			t.req = multixact.StatusUpdate
			if !deleteFired && tableHasTrigger(m.tbl, "before", "delete", true) {
				latest, gone, err := o.merge.lockRow(t)
				if err != nil || gone {
					return false, err
				}
				if latest != nil {
					if ok, err := recheck(latest); err != nil || !ok {
						return false, err
					}
					continue
				}
				if _, ok, err := fireTriggers(ctx, m.tbl, "before", "delete", row, nil); err != nil || !ok {
					return false, err
				}
				deleteFired = true
			}
			if err := o.checkMoveReferences(m); err != nil {
				return false, err
			}
			moved, err := t.stamp(true)
			if err != nil {
				return false, err
			}
			if moved && dst == nil {
				// Only the insert that comes after the delete looks for a partition.
				return false, noPartition
			}
			if moved {
				return true, o.moveRow(m, dst, t.ptr, row, dstRow, from)
			}
		} else {
			if err := checkRowConstraintsForWrite(ctx, o.plan.Table, m.tbl, m.cols, newRow, o.unchecked); err != nil {
				return false, err
			}
			hot := o.hot && m.tbl == o.plan.Table
			if otherColumns || o.keysChanged {
				key, any := m.indexChanged(ctx, row, newRow)
				t.req = multixact.StatusNoKeyUpdate
				if key {
					t.req = multixact.StatusUpdate
				}
				hot = hot && !any
			}
			stored, ok, err := t.update(m.tbl, row, newRow, hot)
			if err != nil {
				return false, err
			}
			if ok {
				return true, o.updated(m, t.ptr, stored, row, newRow, from)
			}
		}
		verb := "updated"
		if moves {
			verb = "deleted"
		}
		latest, gone, err := o.merge.settleRow(t, verb)
		if err != nil || gone {
			return false, err
		}
		if latest != nil {
			if ok, err := recheck(latest); err != nil || !ok {
				return false, err
			}
		}
	}
}

// condition is what a row of the target has to meet.
func (o *updateOp) condition() optimizer.Expr {
	if len(o.plan.FromScans) > 0 {
		return o.plan.FromPred
	}
	return o.pred
}

// newVersion evaluates SET for the version of a row of m at at, joined with from. A
// column that is not assigned keeps its out-of-line value.
func (o *updateOp) newVersion(m *dmlMember, version, from Row, at storage.ItemPointer) (Row, error) {
	ctx, cols := o.ctx, o.plan.Table.Columns
	var read Row
	var err error
	if m.likeTarget() && len(from) == 0 && o.merge == nil {
		read, err = detoastUpdateEvalRow(ctx, m.rel, m.cols, version, m.setRefs, m.setRefsAll)
	} else if read, err = m.detoasted(ctx, version); err == nil {
		if read, err = m.toTarget(ctx, read); err == nil {
			read = withJoined(read, from)
		}
	}
	if err != nil {
		return nil, err
	}
	// A subquery for several columns is evaluated once for each row.
	clear(ctx.MultiAssignSubqCache)
	old := inParentOrder(version, m.colMap) // the member computes its own columns
	row := make(Row, len(cols))
	copy(row, old)
	set, slot := o.set.of(o.plan.Set, o.plan.Table, m.tbl), returningSlot(read, at, true)
	isSet := func(i int) bool { return i < len(set) && set[i] != nil }
	for i := range cols {
		if isSet(i) {
			if d, ok := o.given[i]; ok {
				row[i] = d
			} else if row[i], err = evalExprSlot(set[i], slot, ctx); err != nil {
				return nil, err
			}
		}
	}
	if err := coerceAssigned(cols, row, isSet, ctx, o.plan.Pos(), func(i int) optimizer.Expr { return set[i] }); err != nil {
		return nil, err
	}
	if m.colMap != nil {
		row = remapParentRowToChild(row, version, cols, m.cols)
	}
	if tableHasTrigger(m.tbl, "before", "update", true) {
		hideGenerated(m.cols, row)
		return row, nil
	}
	return row, m.computeGenerated(ctx, row)
}

// computeGenerated is computeStoredGenerated for a row that may have out-of-line
// values.
func (m *dmlMember) computeGenerated(ctx *Context, row Row) error {
	if !needsDetoast(row) {
		return computeStoredGenerated(ctx, m.tbl, m.cols, row)
	}
	generated := func(c catalog.Column) bool { return c.GeneratedExpr != "" }
	if !slices.ContainsFunc(m.cols, generated) {
		return nil
	}
	full, err := m.detoasted(ctx, row)
	if err != nil {
		return err
	}
	err = computeStoredGenerated(ctx, m.tbl, m.cols, full)
	for i, c := range m.cols {
		if generated(c) {
			row[i] = full[i]
		}
	}
	return err
}

// hideGenerated clears the generated columns of NEW: a BEFORE trigger does not see
// them, and they are computed from what it returns.
func hideGenerated(cols []catalog.Column, row Row) {
	for i := range cols {
		if cols[i].GeneratedExpr != "" {
			row[i] = NullDatum
		}
	}
}

// leaves returns the other partition that newRow belongs to, and the row in its
// column order; for a foreign table, in the target's.
func (o *updateOp) leaves(m *dmlMember, newRow Row) (*catalog.Table, Row, error) {
	target := o.plan.Table
	if target.PartitionMethod == "" {
		if !o.isPartition {
			return nil, nil, nil
		}
		// The row cannot leave the table that the statement names.
		row, err := m.toTarget(o.ctx, newRow)
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, checkPartitionConstraint(o.ctx, target, target.Columns, row, nil)
	}
	dst, err := findLeafPartition(o.ctx, target, inParentOrder(newRow, m.colMap)) // a key has no generated column
	if err != nil {
		return nil, nil, err
	}
	if dst.OID == m.tbl.OID {
		return nil, nil, nil
	}
	// What is stored elsewhere cannot point into this table's TOAST table.
	full, err := m.detoasted(o.ctx, newRow)
	if err != nil {
		return nil, nil, err
	}
	row := inParentOrder(full, m.colMap)
	if dst.ForeignServerName != "" {
		return dst, row, nil
	}
	return dst, remapRowForPartition(o.plan.Table.Columns, dst.Columns, row), nil
}

// keyMayChange is false if no key of m that a foreign key can refer to changes.
func (o *updateOp) keyMayChange(m *dmlMember) bool {
	return o.keysChanged || m.tbl != o.plan.Table || tableHasTrigger(m.tbl, "before", "update", true)
}

// checkMoveReferences refuses to move a row out of a partition if a foreign key
// refers to a table between it and the target (ExecCrossPartitionUpdateForeignKey).
func (o *updateOp) checkMoveReferences(m *dmlMember) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok || !m.referenced(o.ctx) {
		return nil
	}
	target := o.plan.Table
	for up := partitionParentTable(im, m.tbl); up != nil && up.OID != target.OID; up = partitionParentTable(im, up) {
		for _, ref := range im.FindFKsReferencingTable(up) {
			if ref.FK.NotEnforced {
				continue
			}
			return &ExecError{Code: "0A000", Pos: o.plan.Pos(),
				Message: "cannot move tuple across partitions when a non-root ancestor of the source partition is directly referenced in a foreign key",
				Detail:  fmt.Sprintf("A foreign key points to ancestor \"%s\" but not the root ancestor \"%s\".", up.Name, target.Name),
				Hint:    fmt.Sprintf("Consider defining the foreign key on table \"%s\".", target.Name)}
		}
	}
	return nil
}

// moveRow inserts the row that was deleted from m into the partition dst.
func (o *updateOp) moveRow(m *dmlMember, dst *catalog.Table, from storage.ItemPointer, oldRow, row, joined Row) error {
	ctx := o.ctx
	o.retOldFrom = m.tbl
	defer func() { o.retOldFrom = nil }()
	oldParent, err := m.detoasted(ctx, oldRow)
	if err != nil {
		return err
	}
	if oldParent, err = m.toTarget(ctx, oldParent); err != nil {
		return err
	}
	// The row is gone for the foreign keys that refer to the partition itself. For
	// those that refer to the target it has changed (below).
	var action *fkEvent
	if m.referenced(ctx) {
		action = action.withAction(m.tbl, oldRow, nil)
		action.direct = true
	}
	// The rows that MERGE moves are deleted and inserted, those of UPDATE updated.
	gone, come := "update", "update"
	if o.merge != nil {
		gone, come = "delete", "insert"
	}
	if err := o.capture.add(ctx, gone, m.tbl, oldRow, nil); err != nil {
		return err
	}
	if err := queueAfterRowEvent(ctx, m.tbl, "delete", oldRow, nil, nil, action); err != nil {
		return err
	}
	if dst.ForeignServerName != "" {
		if err := o.tree.checkRoute(dst); err != nil {
			return err
		}
		// The router counts the row, if a trigger did not drop it, and has it for
		// RETURNING.
		return o.route.insert(dst, row, o.storedForeign(dst, m.tbl, from, oldParent, o.tree.in(dst, joined)))
	}
	row, ok, err := beforeInsertInPartition(ctx, dst, row, o.route.flush)
	if err != nil || !ok {
		return err
	}
	if err := computeStoredGenerated(ctx, dst, dst.Columns, row); err != nil {
		return err
	}
	if err := checkRoutedRow(ctx, o.plan.Table, dst, row); err != nil {
		return err
	}
	if err := checkRowConstraintsForWrite(ctx, o.plan.Table, dst, dst.Columns, row, o.unchecked); err != nil {
		return err
	}
	if err := checkUniqueIndexesForUpdate(ctx, dst, dst.Columns, nil, row, true, o.plan.Pos(), false); err != nil {
		return err
	}
	rel := ctx.Catalog.RelFileNode(dst)
	ptr, err := writeHeapRowReturning(ctx, rel, dst.Columns, row)
	if err != nil {
		return err
	}
	if err := ssiRecordTupleInsert(ctx, rel, ptr.Block); err != nil {
		return err
	}
	if err := maintainUniqueIndexesForInsert(ctx, dst, dst.Columns, row, ptr); err != nil {
		return err
	}
	parentRow, err := rowOfParent(ctx, o.plan.Table, dst.Columns, row)
	if err != nil {
		return err
	}
	if err := o.capture.add(ctx, come, dst, nil, row); err != nil {
		return err
	}
	if err := queueAfterRowEvent(ctx, dst, "insert", nil, row, nil, fkCheckOf(ctx, o.plan.Table, dst, ptr, nil, parentRow, o.plan.Table.ForeignKeys)); err != nil {
		return err
	}
	if m.referenced(ctx) {
		var changed *fkEvent
		changed = changed.withAction(o.plan.Table, oldParent, parentRow)
		if err := queueAfterRowEvent(ctx, o.plan.Table, "", nil, nil, nil, changed); err != nil {
			return err
		}
	}
	return o.changed(dst, from, ptr, oldParent, parentRow, joined)
}

// updated is ExecUpdateEpilogue.
func (o *updateOp) updated(m *dmlMember, old, stored storage.ItemPointer, oldRow, newRow, from Row) error {
	var check *fkEvent
	switch {
	case m.partition:
		check = fkCheckOf(o.ctx, o.plan.Table, m.tbl, stored, inParentOrder(oldRow, m.colMap), inParentOrder(newRow, m.colMap), o.fks)
	case m.tbl == o.plan.Table:
		check = fkCheckOf(o.ctx, m.tbl, m.tbl, stored, oldRow, newRow, o.fks)
	default:
		check = fkCheckOf(o.ctx, m.tbl, m.tbl, stored, oldRow, newRow, m.tbl.ForeignKeys)
	}
	if o.keyMayChange(m) && m.referenced(o.ctx) {
		check = check.withAction(m.tbl, oldRow, newRow)
	}
	if err := o.capture.add(o.ctx, "update", m.tbl, oldRow, newRow); err != nil {
		return err
	}
	if err := queueAfterRowEvent(o.ctx, m.tbl, "update", oldRow, newRow, o.updateColumns(), check); err != nil {
		return err
	}
	o.syncPgClassRelStats(newRow) // M0146-0064
	if o.plan.ViewCheckQual == nil && len(o.plan.Returning) == 0 && !o.merge.returning() {
		o.rowsAffected++
		return nil
	}
	newRow, err := m.detoasted(o.ctx, newRow)
	if err != nil {
		return err
	}
	if o.plan.OldNewAt > 0 || o.merge != nil {
		if oldRow, err = m.detoasted(o.ctx, oldRow); err != nil {
			return err
		}
	}
	if oldRow, err = m.toTarget(o.ctx, oldRow); err != nil {
		return err
	}
	if newRow, err = m.toTarget(o.ctx, newRow); err != nil {
		return err
	}
	return o.changed(m.tbl, old, stored, oldRow, newRow, from)
}

// changed checks the condition of a view, and evaluates RETURNING. The rows are
// in the target's column order; tbl has the new one.
func (o *updateOp) changed(tbl *catalog.Table, old, stored storage.ItemPointer, oldRow, newRow, from Row) error {
	if o.plan.ViewCheckQual != nil {
		if err := checkViewCheckOption(o.ctx, o.check.of([]optimizer.Expr{o.plan.ViewCheckQual}, o.plan.Table, tbl)[0], o.plan.ViewCheckNames, newRow); err != nil {
			return withFailingRow(o.ctx, err, o.plan.Table.Columns, newRow)
		}
	}
	o.rowsAffected++
	from = o.tree.in(tbl, from)
	if o.merge != nil {
		return o.merge.moved(o.retOldFrom).collectReturningRow(optimizer.MergeActionUpdate, tbl, oldRow, newRow, from, old, stored, true)
	}
	o.retFrom, o.retOldTID = tbl, old
	o.retTID, o.hasRetTID = stored, true
	return o.appendUpdateRetRowWithFrom(oldRow, newRow, from)
}

// prepare finds out what SET changes.
func (o *updateOp) prepare() {
	o.hot, o.keysChanged = hotUpdateEligible(o.plan, o.ctx), updateSetsIndexColumn(o.plan, o.ctx, true)
	o.unchecked = uncheckedColumns(o.plan.Table.Columns, o.plan.Uncertain, nil)
	o.fks = o.childFKsToRecheck()
	if im, ok := o.ctx.Catalog.(*catalog.InMemory); ok {
		o.isPartition = partitionParentTable(im, o.plan.Table) != nil
	}
}

// updateLocal changes the rows of the local members.
func (o *updateOp) updateLocal() error {
	ctx := o.ctx
	defer ctx.ownCommand()()
	if o.plan.Table.View != nil {
		o.fks = nil
		return changeViewRows(ctx, o.plan.Table, o.plan.Child, o.plan.FromScans, o.plan.FromPred, o.updateViewRow)
	}
	if o.tree != nil {
		o.begin(ctx, o.plan)
		o.prepare()
		return o.tree.change(ctx, o.plan.Table, func(m *dmlMember, ptr storage.ItemPointer, row, from Row) (bool, error) {
			o.given = o.tree.given()
			return o.updateRow(m, ptr, row, from)
		}, o.changed)
	}
	members, err := dmlMembers(ctx, o.plan.Table, o.plan.Only, o.condition(), optimizer.ForeignUpdateRefused)
	if err != nil {
		return err
	}
	sets, err := joinSets(ctx, o.plan.Table, members, o.plan.FromScans, o.condition())
	if err != nil {
		return err
	}
	o.prepare()
	for _, m := range members {
		if m.colMap == nil {
			m.setRefs, m.setRefsAll = updateSetRefCols(o.plan.Set, len(m.cols))
		}
		if o.plan.CurrentOf != "" {
			err = changeCurrentOf(ctx, o.plan.CurrentOf, m, sets, func(ptr storage.ItemPointer, row, from Row) (bool, error) {
				return o.updateRow(m, ptr, row, from)
			})
		} else {
			err = scanMembers(ctx, m, sets, func(ptr storage.ItemPointer, row, from Row) (bool, error) {
				return o.updateRow(m, ptr, row, from)
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// deleteRow deletes the row at ptr, whose version row the scan found.
func (o *deleteOp) deleteRow(m *dmlMember, ptr storage.ItemPointer, row, from Row) (bool, error) {
	ctx := o.ctx
	if err := refuseCatalogChange(m.tbl); err != nil {
		return false, err
	}
	if err := o.reach(m.tbl); err != nil {
		return false, err
	}
	t := &rowTarget{ctx: ctx, rel: m.rel, cols: m.cols, ptr: ptr, req: multixact.StatusUpdate, deletes: true}
	recheck := func(latest Row) (bool, error) {
		if o.merge != nil {
			o.merge.latest, o.merge.ptr = latest, t.ptr
			return false, nil
		}
		var ok bool
		var err error
		if o.tree != nil {
			if ok, err = o.tree.recheck(ctx, t.ptr); ok && err == nil {
				from = o.tree.joined(m.tbl.OID)
			}
		} else {
			ok, err = rowQualifies(ctx, m, m.quals, latest, from, t.ptr)
		}
		if ok {
			row = latest
		}
		return ok, err
	}
	if tableHasTrigger(m.tbl, "before", "delete", true) {
		latest, gone, err := o.merge.lockRow(t)
		if err != nil || gone {
			return false, err
		}
		if latest != nil {
			if ok, err := recheck(latest); err != nil || !ok {
				return false, err
			}
		}
		if _, ok, err := fireTriggers(ctx, m.tbl, "before", "delete", row, nil); err != nil || !ok {
			return false, err
		}
	}
	for {
		if ok, err := t.stamp(false); err != nil {
			return false, err
		} else if ok {
			var action *fkEvent
			if m.referenced(ctx) {
				action = action.withAction(m.tbl, row, nil)
			}
			if err := o.capture.add(ctx, "delete", m.tbl, row, nil); err != nil {
				return false, err
			}
			if err := queueAfterRowEvent(ctx, m.tbl, "delete", row, nil, nil, action); err != nil {
				return false, err
			}
			break
		}
		latest, gone, err := o.merge.settleRow(t, "deleted")
		if err != nil || gone {
			return false, err
		}
		if latest != nil {
			if ok, err := recheck(latest); err != nil || !ok {
				return false, err
			}
		}
	}
	if len(o.plan.Returning) == 0 && !o.merge.returning() {
		o.rowsAffected++
		return true, nil
	}
	full, err := m.detoasted(ctx, row)
	if err != nil {
		return false, err
	}
	if full, err = m.toTarget(ctx, full); err != nil {
		return false, err
	}
	return true, o.deleted(m.tbl, t.ptr, full, from)
}

// deleted counts the row of tbl that was deleted at at, and evaluates RETURNING. row
// is in the target's column order.
func (o *deleteOp) deleted(tbl *catalog.Table, at storage.ItemPointer, row, from Row) error {
	o.rowsAffected++
	if o.merge != nil {
		return o.merge.op.collectReturningRow(optimizer.MergeActionDelete, tbl, row, nil, from, at, at, true)
	}
	o.retTID, o.hasRetTID, o.retFrom = at, true, tbl
	return o.appendDeleteRetRowWithUsing(row, from)
}

func (o *deleteOp) condition() optimizer.Expr {
	if len(o.plan.UsingScans) > 0 {
		return o.plan.UsingPred
	}
	return o.pred
}

// deleteLocal deletes the rows of the local members.
func (o *deleteOp) deleteLocal() error {
	ctx := o.ctx
	defer ctx.ownCommand()()
	if o.plan.Table.View != nil {
		return changeViewRows(ctx, o.plan.Table, o.plan.Child, o.plan.UsingScans, o.plan.UsingPred, o.deleteViewRow)
	}
	if o.tree != nil {
		o.tree.byPlace = len(o.plan.Returning) == 0 && o.capture.of("delete") == nil
		return o.tree.change(ctx, o.plan.Table, o.deleteRow, func(tbl *catalog.Table, _, at storage.ItemPointer, _, row, from Row) error {
			return o.deleted(tbl, at, row, from)
		})
	}
	members, err := dmlMembers(ctx, o.plan.Table, o.plan.Only, o.condition(), optimizer.ForeignDeleteRefused)
	if err != nil {
		return err
	}
	sets, err := joinSets(ctx, o.plan.Table, members, o.plan.UsingScans, o.condition())
	if err != nil {
		return err
	}
	for _, m := range members {
		change := func(ptr storage.ItemPointer, row, from Row) (bool, error) {
			return o.deleteRow(m, ptr, row, from)
		}
		if o.plan.CurrentOf != "" {
			err = changeCurrentOf(ctx, o.plan.CurrentOf, m, sets, change)
		} else {
			err = scanMembers(ctx, m, sets, change)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// stamp marks the version as deleted, by an UPDATE that makes a new one or by a
// DELETE; moved says that the new one is in another partition. ok is false if the
// row has changed: the caller has to settle it.
func (t *rowTarget) stamp(moved bool) (ok bool, err error) {
	s, tup, err := t.pin()
	if err != nil || s == nil {
		return false, err
	}
	old, err := loggedOldTuple(t.ctx, t.rel, t.cols, tup)
	if err == nil {
		t.external, err = externalValues(t.ctx, t.cols, &tup)
	}
	if err == nil {
		if moved {
			err = stampMovedPartitionOldTuple(t.ctx, s.Page(), t.ptr.Offset)
		} else {
			err = stampUpdaterXmaxNonHOT(t.ctx, s.Page(), t.ptr.Offset, tup.Header, t.req == multixact.StatusUpdate)
		}
	}
	if err == nil {
		err = markHeapDeleteDirtyAndClearVM(t.ctx, s, t.rel, t.ptr.Block, t.ptr.Offset, effectiveWriterXID(t.ctx), old)
	}
	s.Unlock()
	t.ctx.Pool.Unpin(s)
	if err == nil && (t.deletes || moved) {
		err = toastDeleteReplaced(t.ctx, t.rel, t.cols, t.external, nil)
	}
	if err != nil {
		return false, err
	}
	return true, ssiRecordTupleWrite(t.ctx, t.rel, t.ptr.Block, t.ptr.Offset)
}

// update makes newRow the next version of the row, with its index entries. ok is
// as for stamp. The unique checks come after the old version is marked deleted,
// so that they do not take it for a duplicate.
func (t *rowTarget) update(tbl *catalog.Table, oldRow, newRow Row, hot bool) (stored storage.ItemPointer, ok bool, err error) {
	ctx := t.ctx
	kept, err := keepToasted(ctx, t.rel, t.ptr, t.cols, oldRow, newRow)
	if err != nil {
		return stored, false, err
	}
	var tup preparedHeapTuple
	if hot {
		if tup, err = prepareHeapTuple(ctx, t.rel, t.cols, kept); err != nil {
			return stored, false, err
		}
		var slot uint16
		used, err := tryApplyHOTUpdate(ctx, t.rel, t.cols, t.ptr.Block, t.ptr.Offset, tup, &slot)
		if err != nil {
			return stored, false, err
		}
		if used {
			return storage.ItemPointer{Block: t.ptr.Block, Offset: slot}, true, ssiRecordTupleWrite(ctx, t.rel, t.ptr.Block, t.ptr.Offset)
		}
	}
	if ok, err = t.stamp(false); err != nil {
		return stored, false, err
	}
	if !ok {
		// The caller comes again with another row, whose values are stored anew.
		return stored, false, toastDeleteNew(ctx, t.rel, t.cols, &tup, kept)
	}
	if err = checkUniqueIndexesForUpdate(ctx, tbl, t.cols, oldRow, newRow, false, 0, false); err != nil {
		return stored, false, err
	}
	if tup.bytes == nil {
		if tup, err = prepareHeapTuple(ctx, t.rel, t.cols, kept); err != nil {
			return stored, false, err
		}
	}
	if stored, err = placeHeapTuple(ctx, t.rel, tup); err != nil {
		return stored, false, err
	}
	if err = toastDeleteReplaced(ctx, t.rel, t.cols, t.external, &tup); err != nil {
		return stored, false, err
	}
	if err = maintainUniqueIndexesForInsert(ctx, tbl, t.cols, newRow, stored); err != nil {
		return stored, false, err
	}
	return stored, true, stampOldCtid(ctx, t.rel, t.ptr.Block, t.ptr.Offset, stored)
}

// keepToasted returns newRow with the pointers of oldRow, the version before it at
// tid, for the values that have not changed, so that they are not stored again. The
// pointers are those of the stored tuple: a value of a type that has changed since
// has another size now.
func keepToasted(ctx *Context, rel storage.RelFileNode, tid storage.ItemPointer, cols []catalog.Column, oldRow, newRow Row) (Row, error) {
	out := newRow
	var ptrs []varatt.Pointer
	for i := range min(len(oldRow), len(newRow)) {
		old, d := &oldRow[i], &newRow[i]
		if old.Kind == KindToastPointer || old.Kind != KindString && old.Kind != KindBytes || old.Hi>>32 == 0 ||
			d.Kind != old.Kind || !bytes.Equal(d.BytesValue(), old.BytesValue()) {
			continue
		}
		if ptrs == nil {
			var err error
			if ptrs, err = storedPointers(ctx, rel, tid, cols); err != nil {
				return nil, err
			}
		}
		at := slices.IndexFunc(ptrs, func(p varatt.Pointer) bool { return p.ValueID == uint32(old.Hi>>32) })
		if at < 0 {
			continue
		}
		if &out[0] == &newRow[0] {
			out = slices.Clone(newRow)
		}
		out[i] = NewToastPointerDatum(ptrs[at].Append(nil))
	}
	return out, nil
}

// storedPointers is externalValues of the tuple at tid.
func storedPointers(ctx *Context, rel storage.RelFileNode, tid storage.ItemPointer, cols []catalog.Column) ([]varatt.Pointer, error) {
	buf, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: tid.Block})
	if err != nil {
		return nil, err
	}
	defer ctx.Pool.Unpin(buf)
	buf.RLock()
	defer buf.RUnlock()
	tup, err := storage.PageGetHeapTupleNoCopy(buf.Page(), tid.Offset)
	if err != nil {
		return nil, err
	}
	return externalValues(ctx, cols, &tup)
}
