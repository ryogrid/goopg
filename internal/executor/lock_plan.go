package executor

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// LockPlan locks the relations of node, which was planned after ctx.LockEpoch
// was read, and returns a plan that is still right now that they are locked.
//
// goopg changes its catalog in place, so a plan made while another
// transaction altered or rewrote a table can hold that transaction's column
// list and file, and the statement's snapshot may not see the rows in the
// file. PostgreSQL locks a table before it reads its definition and checks a
// cached plan again once it has the locks (AcquireExecutorLocks,
// RevalidateCachedQuery). Here an AccessExclusiveLock released since LockEpoch
// means that this may have happened: refresh takes a new snapshot where the
// isolation level allows one, and replan makes the plan again.
//
// rels are node's relations when the caller has them, as with a cached plan.
//
// Every execution of a plan passes here, so the permissions are checked here as
// well (ExecCheckPermissions).
func LockPlan(ctx *Context, node optimizer.Node, rels []optimizer.PlanRelation, refresh func() error, replan func() (optimizer.Node, error)) (optimizer.Node, error) {
	node, err := lockPlan(ctx, node, rels, refresh, replan)
	if err != nil {
		return nil, err
	}
	if err := checkPlanPermissions(ctx, node); err != nil {
		return nil, err
	}
	return node, nil
}

// TableUse is a table or an index that a running statement or a cursor has open.
type TableUse struct {
	OID uint32
	// Write says that rows are written to the table: all its indexes are open, too.
	Write bool
}

// setLockedTables notes the tables that the executor opens for a plan: a
// partitioned table that is only read is not among them, nor is a pruned partition.
func (c *Context) setLockedTables(rels []optimizer.PlanRelation, pruned map[uint32]bool) {
	c.lockedTables = nil
	n := len(rels)
	for i := range rels {
		n += len(rels[i].Indexes)
	}
	if n == 0 {
		return
	}
	uses := make([]TableUse, 0, n)
	for i := range rels {
		r := &rels[i]
		if r.Table.View != nil && !r.Table.IsMatView || !r.Write && r.Table.PartitionMethod != "" || r.Root != 0 && pruned[r.Table.OID] {
			continue
		}
		uses = append(uses, TableUse{r.Table.OID, r.Write})
		for _, idx := range r.Indexes {
			uses = append(uses, TableUse{OID: idx})
		}
	}
	c.lockedTables = uses
}

// TakeLockedTables returns those of the plan that LockPlan returned last. A cursor
// keeps them: its statement does not hold them.
func (c *Context) TakeLockedTables() []TableUse {
	uses := c.lockedTables
	c.lockedTables = nil
	return uses
}

// HeldTables are the tables that a running statement keeps in use.
type HeldTables struct {
	session *BasicSession
	uses    []TableUse
}

// HoldTables keeps the tables of the plan that LockPlan returned last in use until
// Release is called (checkTableNotInUse).
func (c *Context) HoldTables() HeldTables {
	uses := c.TakeLockedTables()
	s, ok := c.Session.(*BasicSession)
	if !ok || s == nil || len(uses) == 0 {
		return HeldTables{}
	}
	s.activeMu.Lock()
	s.activeUses = append(s.activeUses, uses)
	s.activeMu.Unlock()
	return HeldTables{s, uses}
}

// Release can be called again.
func (h *HeldTables) Release() {
	s := h.session
	if s == nil {
		return
	}
	h.session = nil
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	for i := len(s.activeUses) - 1; i >= 0; i-- { // mostly the last one
		if &s.activeUses[i][0] == &h.uses[0] {
			s.activeUses = slices.Delete(s.activeUses, i, i+1)
			return
		}
	}
}

// checkTableNotInUse is CheckTableNotInUse: a statement cannot take away or rewrite
// a table that an open cursor or a statement around it reads.
func checkTableNotInUse(ctx *Context, tbl *catalog.Table, stmt string) error {
	if ctx.relationInUse(TableUse{OID: tbl.OID}) {
		return usedByActiveQueries(stmt, tbl.Name)
	}
	if s, ok := ctx.Session.(*BasicSession); ok && s != nil && s.triggerPendingOn(tbl.OID) {
		return &ExecError{Code: "55006", Message: fmt.Sprintf("cannot %s \"%s\" because it has pending trigger events", stmt, tbl.Name)}
	}
	return nil
}

// checkIndexNotInUse is CheckTableNotInUse of an index. A table that is written has
// all its indexes open.
func checkIndexNotInUse(ctx *Context, idx *catalog.Index, stmt string) error {
	if ctx.relationInUse(TableUse{OID: idx.OID}) || idx.Table != nil && ctx.relationInUse(TableUse{idx.Table.OID, true}) {
		return usedByActiveQueries(stmt, idx.Name)
	}
	return nil
}

// relationInUse asks for a use for writing if u is one.
func (c *Context) relationInUse(u TableUse) bool {
	s, ok := c.Session.(*BasicSession)
	return ok && s != nil && s.uses(u) || !u.Write && c.CursorUses != nil && c.CursorUses(u.OID)
}

func usedByActiveQueries(stmt, name string) error {
	return &ExecError{Code: "55006", Message: fmt.Sprintf("cannot %s \"%s\" because it is being used by active queries in this session", stmt, name)}
}

func lockPlan(ctx *Context, node optimizer.Node, rels []optimizer.PlanRelation, refresh func() error, replan func() (optimizer.Node, error)) (optimizer.Node, error) {
	if ctx.BackendID == 0 && ctx.TxnLockBackendID == 0 {
		ctx.lockedTables = nil
		return node, nil
	}
	held := map[uint32]bool(nil)
	if rels == nil {
		rels = optimizer.PlanRelations(node)
	}
	for _, r := range rels {
		if err := checkForeignDroppedColumn(r.Table); err != nil {
			return nil, err
		}
	}
	first, before := node, childDefinitions(ctx, rels)
	for {
		added := false
		path := uint32(0) // the parent of partitions whose ancestors are locked
		var pruned map[uint32]bool
		if slices.ContainsFunc(rels, func(r optimizer.PlanRelation) bool { return r.Root != 0 }) {
			pruned = prunedPartitions(ctx, node)
		}
		for _, r := range rels {
			if held[r.Table.OID] || r.Root != 0 && pruned[r.Table.OID] {
				continue
			}
			mode := lmgr.AccessShareLock
			if r.Write {
				mode = lmgr.RowExclusiveLock
			} else if r.RowLock {
				mode = lmgr.RowShareLock
			}
			// A partition after its parents, as DROP TABLE locks them.
			if r.Root != 0 && r.Table.PartitionParentOID != 0 && r.Table.PartitionParentOID != path {
				path = r.Table.PartitionParentOID
				if err := lockPartitionPath(ctx, r.Root, r.Table, mode); err != nil {
					return nil, err
				}
			}
			if err := ctx.acquireRelLockMaybeTransient(ctx.Catalog.RelFileNode(r.Table), mode); err != nil {
				return nil, err
			}
			if r.Modify != nil {
				if err := lockTargetMembers(ctx, r.Modify, pruned); err != nil {
					return nil, err
				}
			}
			added = true
		}
		// A plan whose relations were all locked before it was made cannot be
		// out of date, whatever happened to others.
		epoch := ExclusiveLockEpoch()
		if !added || epoch == ctx.LockEpoch {
			ctx.setLockedTables(rels, pruned)
			return node, nil
		}
		if held == nil {
			held = map[uint32]bool{}
		}
		for _, r := range rels {
			held[r.Table.OID] = true
		}
		ctx.LockEpoch = epoch
		if err := refresh(); err != nil {
			return nil, err
		}
		var err error
		if node, err = replan(); err != nil {
			return nil, err
		}
		rels = optimizer.PlanRelations(node)
		if before != nil {
			if keep, err := before.keepPlan(ctx, rels); err != nil || keep {
				ctx.setLockedTables(rels, nil)
				return first, err
			}
		}
		before = nil
	}
}

// lockPartitionPath locks the partitioned table root and the partitions between
// it and leaf.
func lockPartitionPath(ctx *Context, root uint32, leaf *catalog.Table, mode lmgr.Mode) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	var path []*catalog.Table
	for cur := leaf; ok && cur.OID != root && cur.PartitionParentOID != 0; {
		if cur, ok = im.LookupTableByOID(cur.PartitionParentOID, catalog.NamespaceDBOid(cur.DBOid)); ok {
			path = append(path, cur)
		}
	}
	for _, t := range slices.Backward(path) {
		if err := ctx.acquireRelLockMaybeTransient(ctx.Catalog.RelFileNode(t), mode); err != nil {
			return err
		}
	}
	return nil
}

func checkForeignDroppedColumn(t *catalog.Table) error {
	if t == nil || !t.ForeignDroppedColumn {
		return nil
	}
	return &ExecError{Code: "0A000",
		Message: fmt.Sprintf("table \"%s\" has a column that a PostgreSQL server dropped", t.Name),
		Detail:  "The rows still contain the column, and goopg cannot read or write them.",
		Hint:    "Create the table again in PostgreSQL, for example with CREATE TABLE AS."}
}

// relDefinitions is what a plan took from the definitions of its relations.
type relDefinitions map[*catalog.Table]relDefinition

type relDefinition struct {
	rel     storage.RelFileNode
	columns []catalog.Column
	indexes []storage.RelFileNode
}

func (ctx *Context) relDefinition(t *catalog.Table) relDefinition {
	d := relDefinition{rel: ctx.Catalog.RelFileNode(t), columns: slices.Clone(t.Columns)}
	for i := range d.columns { // no matter to a plan, and NO INHERIT clears it
		d.columns[i].Inherited = false
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(t, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		d.indexes = append(d.indexes, ctx.Catalog.IndexRelFileNode(idx))
	}
	return d
}

// childDefinitions records the relations of a plan while another transaction
// is changing an inheritance tree. It returns nil when nobody is, or when the
// relations may have changed since they were planned.
func childDefinitions(ctx *Context, rels []optimizer.PlanRelation) relDefinitions {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || len(rels) < 2 || !im.HasPendingInheritanceChange() {
		return nil
	}
	defs := relDefinitions{}
	for _, r := range rels {
		defs[r.Table] = ctx.relDefinition(r.Table)
	}
	if ExclusiveLockEpoch() != ctx.LockEpoch {
		return nil
	}
	return defs
}

// keepPlan reports whether the plan the definitions were recorded for is to be
// used although a new one, over rels, was made. PostgreSQL finds the children
// of a table before it locks them (find_all_inheritors), so a child that was
// taken out of the tree while the statement waited for it is still read.
// Like PostgreSQL, which opens it then, it fails when the columns of such a
// child have changed. After another change of it (ADD COLUMN, TRUNCATE) goopg
// uses the new plan, without the child.
func (defs relDefinitions) keepPlan(ctx *Context, rels []optimizer.PlanRelation) (bool, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return false, nil
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	same := true
	var lost []*catalog.Table
	for t, d := range defs {
		now, ok := im.LookupTableByOID(t.OID, dbOid)
		if ok && !slices.ContainsFunc(rels, func(r optimizer.PlanRelation) bool { return r.Table.OID == t.OID }) {
			lost = append(lost, t)
		}
		same = same && ok && reflect.DeepEqual(d, ctx.relDefinition(now))
	}
	slices.SortFunc(lost, func(a, b *catalog.Table) int { return cmp.Compare(a.OID, b.OID) })
	for _, t := range lost {
		now, _ := im.LookupTableByOID(t.OID, dbOid)
		for _, oid := range t.InheritsParentOIDs {
			if parent, ok := im.LookupTableByOID(oid, dbOid); ok && now != nil {
				if err := checkInheritedColumns(ctx.Catalog, parent, now); err != nil {
					return false, err
				}
			}
		}
	}
	return same && len(lost) > 0, nil
}

// checkInheritedColumns is the checks of make_inh_translation_list
// (appendinfo.c).
func checkInheritedColumns(cat catalog.Catalog, parent, child *catalog.Table) error {
	for _, p := range parent.Columns {
		if p.Dropped {
			continue
		}
		i := slices.IndexFunc(child.Columns, func(c catalog.Column) bool { return !c.Dropped && c.Name == p.Name })
		if i < 0 {
			return &ExecError{Code: "XX000", Message: fmt.Sprintf("could not find inherited attribute \"%s\" of relation \"%s\"", p.Name, child.Name)}
		}
		differs := attributeDiffers(cat, parent, p, child, child.Columns[i])
		if differs("atttypid") || differs("atttypmod") {
			return &ExecError{Code: "42611", Message: fmt.Sprintf("attribute \"%s\" of relation \"%s\" does not match parent's type", p.Name, child.Name)}
		}
		if differs("attcollation") {
			return &ExecError{Code: "42611", Message: fmt.Sprintf("attribute \"%s\" of relation \"%s\" does not match parent's collation", p.Name, child.Name)}
		}
	}
	return nil
}

// planNested plans a statement a function or the system runs inside another
// one, and locks its relations. ctx must be the function call's own: a table
// rewritten since the outer statement began needs a newer snapshot.
func planNested(ctx *Context, stmt parser.Stmt) (optimizer.Node, error) {
	return planNestedIn(ctx, stmt, func() catalog.Catalog { return ctxPlanCatalog(ctx) })
}

// planNestedIn is planNested with the names looked up in the catalog that names returns.
func planNestedIn(ctx *Context, stmt parser.Stmt, names func() catalog.Catalog) (optimizer.Node, error) {
	if StmtRequiresSnapshot(stmt) {
		if err := ctx.takeSnapshot(); err != nil {
			return nil, err
		}
	}
	return planLocked(ctx, func() (optimizer.Node, error) {
		cat := names()
		// Each call makes its plan, so it makes a custom one.
		if len(ctx.Params) > 0 && !generic(ctx) {
			cat = WithParamValues(ctx, cat)
		}
		return planInStatement(ctx, stmt, cat)
	})
}

func generic(ctx *Context) bool {
	if ctx.GetSetting == nil {
		return false
	}
	mode, _ := ctx.GetSetting("plan_cache_mode")
	return strings.EqualFold(mode, "force_generic_plan")
}

// planInStatement plans a query of ctx's statement, with which it ends.
func planInStatement(ctx *Context, stmt parser.Stmt, cat catalog.Catalog) (optimizer.Node, error) {
	node, _, err := planWithRelations(ctx, stmt, cat)
	return node, err
}

// planWithRelations is planInStatement. relations is the size of the range table.
func planWithRelations(ctx *Context, stmt parser.Stmt, cat catalog.Catalog) (node optimizer.Node, relations int, err error) {
	ps := optimizer.DefaultPlannerSettings()
	if ctx.PlannerSettings != nil {
		ps = ctx.PlannerSettings()
		cat = withScanToggles(ctx, cat, ps)
	}
	node, relations, err = optimizer.PlanWithCost(stmt, cat, optimizer.NestedPlannerSettings(cat, ps).WithContext(ctx.Ctx))
	if err != nil {
		if canceled := checkInterrupts(ctx); canceled != nil {
			return nil, 0, canceled
		}
	}
	return node, relations, err
}

// withScanToggles gives cat the scan settings of now: a function can have changed them
// since the statement of the client started.
func withScanToggles(ctx *Context, cat catalog.Catalog, ps optimizer.PlannerSettings) catalog.Catalog {
	sp, ok := cat.(*catalog.SearchPathCatalog)
	if !ok {
		return cat
	}
	indexOnly := true
	if ctx.GetSetting != nil {
		v, _ := ctx.GetSetting("enable_indexonlyscan")
		indexOnly = v != "off"
	}
	if sp.DisableSeqScan == !ps.EnableSeqScan && sp.DisableIndexScan == !ps.EnableIndexScan &&
		sp.DisableBitmapScan == !ps.EnableBitmapScan && sp.DisableIndexOnlyScan == !indexOnly {
		return cat
	}
	cp := *sp
	cp.DisableSeqScan, cp.DisableIndexScan = !ps.EnableSeqScan, !ps.EnableIndexScan
	cp.DisableBitmapScan, cp.DisableIndexOnlyScan = !ps.EnableBitmapScan, !indexOnly
	return &cp
}

// planLocked makes a plan and locks its relations.
func planLocked(ctx *Context, plan func() (optimizer.Node, error)) (optimizer.Node, error) {
	node, err := plan()
	if err != nil {
		return nil, err
	}
	return LockPlan(ctx, node, nil, snapshotRefresh(ctx), plan)
}

// snapshotRefresh takes a new snapshot where the isolation level allows one.
func snapshotRefresh(ctx *Context) func() error {
	return func() error {
		if ctx.TxnMgr == nil {
			return nil
		}
		snap, err := ctx.TxnMgr.SnapshotFor(ctx.Tx)
		if err != nil {
			return err
		}
		ctx.Snap = snap
		return nil
	}
}
