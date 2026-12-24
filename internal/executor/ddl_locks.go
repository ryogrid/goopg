package executor

import (
	"cmp"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// ddlLocks collects the relations that a statement locks before it reads
// anything of them, in the order in which PostgreSQL locks them.
type ddlLocks struct {
	o     *ddlOp
	im    *catalog.InMemory
	dbOid uint32
	list  []ddlLock
}

type ddlLock struct {
	rel  storage.RelFileNode
	mode lmgr.Mode
}

// lockRelations locks what the statement changes to the end of the
// transaction. Catalog changes are visible to other sessions at once, so these
// locks are also what hides them until the commit.
//
// Waiting for a lock gives the holder time to change what is to be locked, so
// this goes on until all of it was locked before. It reports whether anything
// was locked.
func (o *ddlOp) lockRelations(stmt parser.Stmt) (bool, error) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || o.ctx.BackendID == 0 && o.ctx.TxnLockBackendID == 0 {
		return false, nil
	}
	held := map[ddlLock]bool{}
	for {
		l := &ddlLocks{o: o, im: im, dbOid: ctxSeqDBOid(o.ctx)}
		l.collect(stmt)
		added := false
		for _, k := range l.list {
			if held[k] || k.rel.RelOid < firstNormalObjectOID {
				continue
			}
			if err := o.ctx.acquireDDLLockTxn(k.rel, k.mode); err != nil {
				return true, err
			}
			held[k], added = true, true
		}
		if !added {
			return len(held) > 0, nil
		}
	}
}

func (l *ddlLocks) add(t *catalog.Table, mode lmgr.Mode) {
	if t == nil {
		return
	}
	k := ddlLock{l.o.ctx.Catalog.RelFileNode(t), mode}
	if !slices.Contains(l.list, k) {
		l.list = append(l.list, k)
	}
}

func (l *ddlLocks) index(idx *catalog.Index, mode lmgr.Mode) {
	l.list = append(l.list, ddlLock{l.o.ctx.Catalog.IndexRelFileNode(idx), mode})
}

// tree locks t and, with recurse, its descendants.
func (l *ddlLocks) tree(t *catalog.Table, recurse bool, mode lmgr.Mode) {
	if t == nil {
		return
	}
	if !recurse {
		l.add(t, mode)
		return
	}
	for _, m := range relationTree(l.o.ctx, t) {
		l.add(m, mode)
	}
}

func (l *ddlLocks) named(name parser.ObjectName, mode lmgr.Mode) *catalog.Table {
	if name.Name == "" {
		return nil
	}
	t, ok := l.o.lookupTableWithSearch(name)
	if !ok {
		return nil
	}
	l.add(t, mode)
	return t
}

func (l *ddlLocks) byOID(oid uint32) *catalog.Table {
	if oid == 0 {
		return nil
	}
	t, _ := l.im.LookupTableByOID(oid, l.dbOid)
	return t
}

// defaultPartition locks the default partition of parent, whose constraint
// changes with the other partitions.
func (l *ddlLocks) defaultPartition(parent *catalog.Table) {
	if parent == nil {
		return
	}
	for _, part := range l.im.PartitionChildren(parent.OID, catalog.NamespaceDBOid(parent.DBOid)) {
		if isDefaultPartition(part) {
			l.add(part, lmgr.AccessExclusiveLock)
		}
	}
}

// drop locks t and what goes with it: heap_drop_with_catalog and the objects
// that findDependentObjects reaches.
func (l *ddlLocks) drop(t *catalog.Table, cascade bool) {
	seen := map[uint32]bool{}
	var visit func(t *catalog.Table)
	visit = func(t *catalog.Table) {
		if t == nil || seen[t.OID] {
			return
		}
		seen[t.OID] = true
		parent := (*catalog.Table)(nil)
		if t.PartitionParentOID != 0 {
			// RangeVarCallbackForDropRelation: the parent first, as queries do.
			if parent = l.byOID(t.PartitionParentOID); parent != nil {
				l.add(parent, lmgr.AccessExclusiveLock)
			}
		}
		l.add(t, lmgr.AccessExclusiveLock)
		for _, idx := range l.o.ctx.Catalog.IndexesOnTable(t, l.dbOid) {
			l.index(idx, lmgr.AccessExclusiveLock)
		}
		for i := range t.ForeignKeys { // its triggers on the referenced table
			l.add(l.im.ReferencedTable(&t.ForeignKeys[i], l.dbOid), lmgr.AccessExclusiveLock)
		}
		for _, part := range l.im.PartitionChildren(t.OID, catalog.NamespaceDBOid(t.DBOid)) {
			visit(part)
		}
		if parent != nil && !seen[parent.OID] {
			l.defaultPartition(parent)
		}
		if !cascade {
			return
		}
		for _, child := range l.im.InheritanceChildren(t.OID, catalog.NamespaceDBOid(t.DBOid)) {
			visit(child)
		}
		for ref := t; ref != nil; ref = l.byOID(ref.PartitionParentOID) {
			for _, fk := range l.im.FindFKsReferencingTable(ref) {
				l.add(fk.Child, lmgr.AccessExclusiveLock)
			}
		}
		if t.IsSequence {
			for _, d := range append(sequenceDefaults(l.o.ctx, t), serialDefaults(l.o.ctx, t)...) {
				l.add(d.table, lmgr.AccessExclusiveLock)
			}
			uses := &foreignDDL{ctx: l.o.ctx, im: l.im, dbOid: l.dbOid}
			for _, use := range uses.storedUses(l.o, t.OID) {
				if use.table != nil {
					l.add(use.table, lmgr.AccessExclusiveLock)
				}
			}
		}
		for _, v := range viewsReading(l.im, t, l.dbOid) {
			visit(v)
		}
	}
	visit(t)
}

func (l *ddlLocks) collect(stmt parser.Stmt) {
	switch s := stmt.(type) {
	case *parser.CreateTableStmt:
		l.createTable(s)
	case *parser.CreateIndexStmt:
		// CONCURRENTLY has ShareLock too: goopg builds the index in one pass,
		// which would miss the rows of a concurrent writer.
		t, _ := l.o.lookupTableWithSearch(s.Table)
		l.tree(t, !s.OnOnly, lmgr.ShareLock)
	case *parser.DropIndexStmt:
		if s.Concurrent {
			for _, name := range s.Names {
				if idx, ok := l.o.lookupIndexWithSearch(name); ok && idx.Table != nil {
					l.add(idx.Table, lmgr.ShareUpdateExclusiveLock)
					l.index(idx, lmgr.ShareUpdateExclusiveLock)
				}
			}
		} // else lockDropIndexTree
	case *parser.DropTableStmt:
		l.dropNamed(s.Names, s.Behavior)
	case *parser.DropViewStmt:
		l.dropNamed(s.Names, s.Behavior)
	case *parser.DropCompatStmt:
		switch strings.ToLower(s.ObjType) {
		case "sequence", "materialized view", "foreign table":
			l.dropNamed(s.Names, s.Behavior)
		case "schema":
			if s.Behavior == parser.DropCascade {
				l.dropSchemas(s)
			}
		}
	case *parser.AlterTableStmt:
		l.alterTable(s)
	case *parser.AlterSequenceStmt:
		l.named(s.Name, lmgr.ShareRowExclusiveLock)
	case *parser.CreateViewStmt:
		if s.OrReplace {
			l.named(s.Name, lmgr.AccessExclusiveLock)
		}
	case *parser.CreateTriggerStmt:
		t, _ := l.o.lookupTableWithSearch(s.Table)
		l.tree(t, t != nil && t.PartitionMethod != "" && s.ForEachRow, lmgr.ShareRowExclusiveLock)
	case *parser.DropTriggerStmt:
		t, _ := l.o.lookupTableWithSearch(s.Table)
		l.tree(t, t != nil && t.PartitionMethod != "", lmgr.AccessExclusiveLock)
	case *parser.AlterTriggerRenameStmt:
		t, _ := l.o.lookupTableWithSearch(s.Table)
		l.tree(t, t != nil && t.PartitionMethod != "", lmgr.AccessExclusiveLock)
	case *parser.CreateRuleStmt:
		l.named(s.Table, lmgr.AccessExclusiveLock)
	case *parser.DropRuleStmt:
		l.named(s.Table, lmgr.AccessExclusiveLock)
	case *parser.AlterRuleRenameStmt:
		l.named(s.Table, lmgr.AccessExclusiveLock)
	case *parser.DropFunctionStmt:
		if s.Behavior != parser.DropCascade {
			return
		}
		for _, t := range l.im.AllTables(l.dbOid) {
			if slices.ContainsFunc(t.Triggers, func(tr catalog.Trigger) bool { return strings.EqualFold(tr.FuncName, s.Name.Name) }) {
				l.add(l.byOID(t.OID), lmgr.AccessExclusiveLock)
			}
		}
	case *parser.CreatePolicyStmt:
		l.named(s.Table, lmgr.AccessExclusiveLock)
	case *parser.DropPolicyStmt:
		l.named(s.Table, lmgr.AccessExclusiveLock)
	case *parser.CreateStatisticsStmt:
		l.named(s.FromTable, lmgr.ShareUpdateExclusiveLock)
	case *parser.CommentOnStmt:
		switch s.ObjKind {
		case "table", "view", "sequence", "column", "materialized view", "foreign table":
			l.named(s.ObjName, lmgr.ShareUpdateExclusiveLock)
		case "index":
			if idx, ok := l.o.lookupIndexWithSearch(s.ObjName); ok {
				l.index(idx, lmgr.ShareUpdateExclusiveLock)
			}
		}
	case *parser.CreatePublicationStmt:
		for _, name := range s.Tables {
			l.named(name, lmgr.ShareUpdateExclusiveLock)
		}
	case *parser.AlterPublicationTablesStmt:
		for _, name := range s.Tables {
			l.named(name, lmgr.ShareUpdateExclusiveLock)
		}
	}
}

// dropSchemas locks the relations that go with the schemas or lose something.
func (l *ddlLocks) dropSchemas(s *parser.DropCompatStmt) {
	d, err := l.o.foreignDDL()
	if err != nil {
		return
	}
	var roots []*dropObject
	for _, n := range s.Names {
		if d.im.SchemaExists(n.String(), d.dbOid) {
			roots = append(roots, d.dropSchemaObject(l.o, n.String(), s.Behavior))
		}
	}
	list, _ := planDrop(roots, func(*dropObject) *dropObject { return nil })
	var tables []*catalog.Table
	for _, t := range list {
		if t.obj.table != nil {
			tables = append(tables, t.obj.table)
		}
	}
	slices.SortFunc(tables, func(a, b *catalog.Table) int { return cmp.Compare(a.OID, b.OID) })
	for _, t := range slices.Compact(tables) {
		l.drop(t, false)
	}
}

func (l *ddlLocks) dropNamed(names []parser.ObjectName, behavior parser.DropBehavior) {
	for _, name := range names {
		if t, ok := l.o.lookupTableWithSearch(name); ok {
			l.drop(t, behavior == parser.DropCascade)
		}
	}
}

func (l *ddlLocks) createTable(s *parser.CreateTableStmt) {
	if s.PartitionOf != nil {
		// DefineRelation: the parent's partition descriptor changes.
		l.defaultPartition(l.named(s.PartitionOf.Parent, lmgr.AccessExclusiveLock))
	}
	for _, parent := range s.Inherits {
		l.named(parent, lmgr.ShareUpdateExclusiveLock)
	}
	for _, c := range s.Columns {
		l.referenced(c.RefTable)
	}
	for _, fk := range s.TableForeignKeys {
		l.referenced(fk.RefTable)
	}
}

// referenced locks the table that a new foreign key refers to.
func (l *ddlLocks) referenced(name parser.ObjectName) {
	if name.Name == "" {
		return
	}
	if t, ok := l.o.lookupTableWithSearch(name); ok {
		l.tree(t, t.PartitionMethod != "", lmgr.ShareRowExclusiveLock)
	}
}

func (l *ddlLocks) alterTable(s *parser.AlterTableStmt) {
	t, ok := l.o.lookupTableWithSearch(s.Name)
	if !ok {
		if idx, ok := l.o.lookupIndexWithSearch(s.Name); ok {
			l.alterIndex(idx, s)
		}
		return
	}
	switch {
	case s.SetSchema != "", s.SetLogged != "", s.OwnerTo != "":
		l.add(t, lmgr.AccessExclusiveLock)
		return
	case s.EnableDisableTrigger:
		l.add(t, lmgr.ShareRowExclusiveLock)
		return
	}
	mode := lmgr.ShareUpdateExclusiveLock
	for _, act := range s.Actions {
		if l.finalizes(act) != nil {
			continue
		}
		mode = max(mode, alterTableLockLevel(t, act))
	}
	l.add(t, mode)
	partitioned := t.PartitionMethod != ""
	for _, act := range s.Actions {
		recurse := false
		switch act.Kind {
		case parser.AlterTableAddColumn, parser.AlterTableDropColumn, parser.AlterTableAlterColumnType,
			parser.AlterTableSetExpression, parser.AlterTableDropExpression, parser.AlterTableSetDefault,
			parser.AlterTableDropDefault, parser.AlterTableSetNotNull, parser.AlterTableDropNotNull,
			parser.AlterTableSetStatistics, parser.AlterTableSetStorage, parser.AlterTableSetCompression,
			parser.AlterTableRenameColumn:
			recurse = true
		case parser.AlterTableAddCheck, parser.AlterTableAddNotNull:
			recurse = !act.NoInherit
		case parser.AlterTableAddPrimaryKey, parser.AlterTableAddUnique, parser.AlterTableAddExclude,
			parser.AlterTableAddForeignKey, parser.AlterTableAddIdentity, parser.AlterTableSetIdentity,
			parser.AlterTableDropIdentity, parser.AlterTableAlterConstraint, parser.AlterTableValidateConstraint:
			recurse = partitioned
		case parser.AlterTableDropConstraint:
			recurse = true
			l.dropConstraint(t, act)
		case parser.AlterTableRenameConstraint:
			// An index's name is not inherited.
			if idx := l.constraintIndex(t, act.OldConstraintName); idx != nil {
				l.index(idx, lmgr.ShareUpdateExclusiveLock)
			} else {
				recurse = true
			}
		case parser.AlterTableAttachPartition:
			if act.AttachPartitionOf != nil {
				if part, ok := l.o.lookupTableWithSearch(act.AttachPartitionOf.Parent); ok {
					l.tree(part, true, lmgr.AccessExclusiveLock)
				}
				l.defaultPartition(t)
			}
		case parser.AlterTableDetachPartition:
			if part := l.finalizes(act); part != nil {
				l.add(part, lmgr.AccessExclusiveLock)
			} else if !act.DetachConcurrently {
				l.defaultPartition(t)
				if part, ok := l.im.LookupTable(act.DetachPartitionChild, l.dbOid); ok {
					l.add(part, lmgr.AccessExclusiveLock)
				}
			}
		case parser.AlterTableInherit:
			l.named(act.InheritParent, lmgr.ShareUpdateExclusiveLock)
		}
		l.tree(t, recurse && !s.Only, mode)
		l.referenced(act.RefTable)
		l.referenced(act.Column.RefTable)
	}
}

// finalizes returns the partition of DETACH PARTITION ... FINALIZE.
func (l *ddlLocks) finalizes(act parser.AlterTableAction) *catalog.Table {
	if act.Kind != parser.AlterTableDetachPartition || act.DetachConcurrently {
		return nil
	}
	if part, ok := l.im.LookupTable(act.DetachPartitionChild, l.dbOid); ok && part.DetachPendingEpoch != 0 {
		return part
	}
	return nil
}

func (l *ddlLocks) constraintIndex(t *catalog.Table, name string) *catalog.Index {
	for _, idx := range l.o.ctx.Catalog.IndexesOnTable(t, l.dbOid) {
		if (idx.IsConstraint || idx.Primary || idx.IsExclusion) && idx.Name == name {
			return idx
		}
	}
	return nil
}

// dropConstraint locks the other table of a foreign key that goes, whose
// triggers there go too.
func (l *ddlLocks) dropConstraint(t *catalog.Table, act parser.AlterTableAction) {
	for i := range t.ForeignKeys {
		if t.ForeignKeys[i].Name == act.ConstraintName {
			ref := l.im.ReferencedTable(&t.ForeignKeys[i], l.dbOid)
			l.tree(ref, ref != nil && ref.PartitionMethod != "", lmgr.AccessExclusiveLock)
		}
	}
	idx := l.constraintIndex(t, act.ConstraintName)
	if idx == nil {
		return
	}
	l.index(idx, lmgr.AccessExclusiveLock)
	if !act.Restrict {
		for _, ref := range l.im.FindFKsReferencingTable(t) {
			l.add(ref.Child, lmgr.AccessExclusiveLock)
		}
	}
}

func (l *ddlLocks) alterIndex(idx *catalog.Index, s *parser.AlterTableStmt) {
	mode := lmgr.ShareUpdateExclusiveLock
	for _, act := range s.Actions {
		switch act.Kind {
		case parser.AlterTableRenameTable, parser.AlterTableSetReloptions, parser.AlterTableResetReloptions,
			parser.AlterTableSetStatistics:
		default:
			return // takes its own locks
		}
	}
	l.index(idx, mode)
}

// alterTableLockLevel is AlterTableGetLockLevel, with the level that
// RenameRelation and its like take.
func alterTableLockLevel(t *catalog.Table, act parser.AlterTableAction) lmgr.Mode {
	switch act.Kind {
	case parser.AlterTableAddForeignKey:
		return lmgr.ShareRowExclusiveLock
	case parser.AlterTableSetStatistics, parser.AlterTableAlterColumnSet, parser.AlterTableAlterColumnReset,
		parser.AlterTableClusterOn, parser.AlterTableSetWithoutCluster, parser.AlterTableValidateConstraint,
		parser.AlterTableAttachPartition, parser.AlterTableNoOp:
		return lmgr.ShareUpdateExclusiveLock
	case parser.AlterTableSetReloptions, parser.AlterTableResetReloptions:
		if t.View == nil || t.IsMatView {
			return lmgr.ShareUpdateExclusiveLock
		}
	case parser.AlterTableDetachPartition:
		if act.DetachConcurrently {
			return lmgr.ShareUpdateExclusiveLock
		}
	}
	return lmgr.AccessExclusiveLock
}
