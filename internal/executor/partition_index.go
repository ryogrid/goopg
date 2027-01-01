package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// Indexes of partitioned tables and the indexes of the partitions that belong
// to them (Index.PartitionParentOID, a pg_inherits row on disk).

// setIndexParent is IndexSetParentIndex: idx becomes a partition of the index
// parent, or of none when parent is 0.
func setIndexParent(ctx *Context, idx *catalog.Index, parent uint32) error {
	if idx.PartitionParentOID == parent {
		return nil
	}
	idx.PartitionParentOID = parent
	return rewriteIndexCatalogRows(ctx, idx)
}

// detachPartitionIndexes makes the indexes of a detached partition independent.
func (o *ddlOp) detachPartitionIndexes(tbl *catalog.Table) error {
	for _, idx := range o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if err := setIndexParent(o.ctx, idx, 0); err != nil {
			return err
		}
	}
	return nil
}

// sameIndexInfo is CompareIndexInfo for the index of a partition and that of
// its parent table. The sort order is not part of it.
func sameIndexInfo(parent, child *catalog.Index) bool {
	if child.Method != parent.Method || child.Unique != parent.Unique || child.NullsNotDistinct != parent.NullsNotDistinct ||
		child.IsExclusion != parent.IsExclusion || child.ExclusionOp != parent.ExclusionOp ||
		len(child.Columns) != len(parent.Columns) || !slices.Equal(child.IncludeColumns, parent.IncludeColumns) ||
		child.HasPredicate != parent.HasPredicate || child.PredicateString != parent.PredicateString {
		return false
	}
	at := func(l []string, i int) string {
		if i < len(l) {
			return l[i]
		}
		return ""
	}
	for i := range child.Columns {
		if child.Columns[i] != parent.Columns[i] ||
			at(child.ColExprStrings, i) != at(parent.ColExprStrings, i) ||
			at(child.ColCollations, i) != at(parent.ColCollations, i) ||
			at(child.ColOpClasses, i) != at(parent.ColOpClasses, i) {
			return false
		}
	}
	return true
}

func isConstraintIndex(idx *catalog.Index) bool { return idx.IsConstraint || idx.Primary }

// attachIndexMatches reports whether child can become the partition of parent
// without being named (AttachPartitionEnsureIndexes).
func attachIndexMatches(parent, child *catalog.Index) bool {
	return child.PartitionParentOID == 0 && sameIndexInfo(parent, child) &&
		(!isConstraintIndex(parent) || isConstraintIndex(child) && child.Primary == parent.Primary)
}

// completePartition gives an attached partition what its partitioned table has:
// indexes and row triggers.
func (o *ddlOp) completePartition(pos int, parent, part *catalog.Table) error {
	for _, idx := range indexesInOIDOrder(o.ctx.Catalog.IndexesOnTable(parent, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))) {
		if idx.Method != "btree" || part.ForeignServerName != "" {
			continue
		}
		if err := o.ensurePartitionIndex(pos, part, idx); err != nil {
			return err
		}
	}
	return cloneRowTriggers(o.ctx, parent, part)
}

// ensurePartitionIndex gives the partition part an index that belongs to
// parentIdx: a matching one of its own or a new one.
func (o *ddlOp) ensurePartitionIndex(pos int, part *catalog.Table, parentIdx *catalog.Index) error {
	for _, idx := range indexesInOIDOrder(o.ctx.Catalog.IndexesOnTable(part, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))) {
		if !idx.Invalid && attachIndexMatches(parentIdx, idx) {
			return setIndexParent(o.ctx, idx, parentIdx.OID)
		}
	}
	if err := o.clonePartitionIndex(pos, part, parentIdx); err != nil || !isConstraintIndex(parentIdx) {
		return err
	}
	return o.syncConstraintCatalogRow(part)
}

// withPartitionIndexes runs add, which adds a constraint to tbl, and gives each
// partition its part of the index. With ONLY the index stays invalid until
// those of all partitions are attached (DefineIndex).
func (o *ddlOp) withPartitionIndexes(tbl *catalog.Table, pos int, only bool, add func() error) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || tbl.PartitionMethod == "" {
		return add()
	}
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	had := map[uint32]bool{}
	for _, idx := range im.IndexesOnTable(tbl, dbOid) {
		had[idx.OID] = true
	}
	if err := add(); err != nil {
		return err
	}
	parts := im.PartitionChildren(tbl.OID, dbOid)
	for _, idx := range indexesInOIDOrder(o.ctx.Catalog.IndexesOnTable(tbl, dbOid)) {
		if had[idx.OID] || len(parts) == 0 {
			continue
		}
		if only {
			idx.Invalid = true
			if catalogHeapSyncAvailable(o.ctx) {
				if err := resyncIndexHeapRow(o.ctx, idx); err != nil {
					return err
				}
			}
			continue
		}
		for _, part := range parts {
			if err := o.ensurePartitionIndex(pos, part, idx); err != nil {
				return err
			}
		}
	}
	return nil
}

// clonePartitionIndex is DefineIndex with generateClonedIndexStmt's statement:
// a copy of parentIdx on part and, below it, on the partitions of part.
func (o *ddlOp) clonePartitionIndex(pos int, part *catalog.Table, parentIdx *catalog.Index) error {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	if parentIdx.Primary && slices.ContainsFunc(o.ctx.Catalog.IndexesOnTable(part, dbOid), func(i *catalog.Index) bool { return i.Primary }) {
		return &ExecError{Code: "42P16", Pos: pos, Message: fmt.Sprintf("multiple primary keys for table \"%s\" are not allowed", part.Name)}
	}
	name := parser.ObjectName{Schema: o.explicitSchema(part.Schema)}
	if isConstraintIndex(parentIdx) {
		base := partitionCloneIndexName(part.Name, parentIdx)
		name.Name = base
		for n := 1; ; n++ {
			_, isIndex := o.ctx.Catalog.LookupIndex(name, dbOid)
			_, isTable := o.ctx.Catalog.LookupTable(name, dbOid)
			if !isIndex && !isTable {
				break
			}
			name.Name = fmt.Sprintf("%s%d", base, n)
		}
	} else {
		name.Name = o.autoIndexNameWithIncludes(part, indexNameColumnsPtr(parentIdx.Columns, parentIdx.ColExprs), parentIdx.IncludeColumns, "idx")
	}
	var exprs []parser.Expr
	if len(parentIdx.ColExprs) > 0 {
		exprs = make([]parser.Expr, len(parentIdx.ColExprs))
		for i, e := range parentIdx.ColExprs {
			if e != nil {
				exprs[i] = *e
			}
		}
	}
	props := &btreeIndexProps{
		HasPredicate:       parentIdx.HasPredicate,
		PredicateString:    parentIdx.PredicateString,
		IncludeColumns:     parentIdx.IncludeColumns,
		ColOpClasses:       parentIdx.ColOpClasses,
		ColCollations:      parentIdx.ColCollations,
		Fillfactor:         parentIdx.Fillfactor,
		DeduplicateItems:   parentIdx.DeduplicateItems,
		Deferrable:         parentIdx.Deferrable,
		InitiallyDeferred:  parentIdx.InitiallyDeferred,
		IsConstraint:       parentIdx.IsConstraint,
		PartitionParentOID: parentIdx.OID,
		// generateClonedIndexStmt: the clone takes the parent index's
		// tablespace (parse_utilcmd.c). M0150-0101.
		Tablespace: parentIdx.Tablespace,
	}
	if parentIdx.HasPredicate {
		pred, err := optimizer.ResolveIndexPredicateOf(storedPlanCatalog(o.ctx), parentIdx, part)
		if err != nil {
			return err
		}
		props.Predicate = pred
	}
	if err := o.createBTreeIndex(pos, name, part, parentIdx.Columns, exprs, parentIdx.Unique, parentIdx.Primary,
		parentIdx.NullsNotDistinct, parentIdx.ColDescending, parentIdx.ColNullsFirst, props); err != nil {
		return err
	}
	clone, ok := o.ctx.Catalog.LookupIndex(name, dbOid)
	if !ok {
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("index \"%s\" not found after its creation", name.Name)}
	}
	clone.Predicate = parentIdx.Predicate
	for i, s := range parentIdx.ColExprStrings {
		if s != "" && i < len(clone.ColExprStrings) {
			clone.ColExprStrings[i] = s
		}
	}
	if part.PartitionMethod == "" {
		return nil
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	for _, sub := range im.PartitionChildren(part.OID, dbOid) {
		if sub.ForeignServerName != "" {
			continue
		}
		if err := o.ensurePartitionIndex(pos, sub, clone); err != nil {
			return err
		}
	}
	return nil
}

// attachPartitionIndex is ALTER INDEX parent ATTACH PARTITION name
// (ATExecAttachPartitionIdx).
func (o *ddlOp) attachPartitionIndex(parent *catalog.Index, name parser.ObjectName) error {
	ctx := o.ctx
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || parent.Table == nil {
		return &ExecError{Code: "XX000", Message: "ATTACH PARTITION requires the in-memory catalog"}
	}
	if err := ctx.acquireDDLLockTxn(ctx.Catalog.RelFileNode(parent.Table), lmgr.AccessShareLock); err != nil {
		return err
	}
	child, ok := o.lookupIndexWithSearch(name)
	if !ok {
		if _, isTable := o.lookupTableWithSearch(name); isTable {
			return &ExecError{Code: "42P17", Message: fmt.Sprintf("\"%s\" is not an index", name.Name)}
		}
		return &ExecError{Code: "42704", Message: fmt.Sprintf("index \"%s\" does not exist", name.Name)}
	}
	part := child.Table
	if err := ctx.acquireDDLLockTxn(ctx.Catalog.RelFileNode(part), lmgr.AccessShareLock); err != nil {
		return err
	}
	if err := ctx.acquireDDLLockTxn(ctx.Catalog.IndexRelFileNode(child), lmgr.AccessExclusiveLock); err != nil {
		return err
	}
	if child.PartitionParentOID == parent.OID {
		return nil
	}
	refuse := func(code, detail string, args ...any) error {
		return &ExecError{Code: code,
			Message: fmt.Sprintf("cannot attach index \"%s\" as a partition of index \"%s\"", child.Name, parent.Name),
			Detail:  fmt.Sprintf(detail, args...)}
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(part, dbOid) {
		if idx.PartitionParentOID == parent.OID {
			return refuse("55000", "Another index is already attached for partition \"%s\".", part.Name)
		}
	}
	if child.PartitionParentOID != 0 {
		return refuse("55000", "Index \"%s\" is already attached to another index.", child.Name)
	}
	if !slices.ContainsFunc(im.PartitionChildren(parent.Table.OID, dbOid), func(t *catalog.Table) bool { return t.OID == part.OID }) {
		return refuse("55000", "Index \"%s\" is not an index on any partition of table \"%s\".", child.Name, parent.Table.Name)
	}
	if !sameIndexInfo(parent, child) {
		return refuse("42P17", "The index definitions do not match.")
	}
	if isConstraintIndex(parent) && !isConstraintIndex(child) {
		return refuse("42P17", "The index \"%s\" belongs to a constraint in table \"%s\" but no constraint exists for index \"%s\".",
			parent.Name, parent.Table.Name, child.Name)
	}
	if parent.Primary {
		for _, name := range child.Columns {
			if at := columnNumber(part, name); at >= 0 && !part.Columns[at].NotNull {
				return &ExecError{Code: "42P16", Message: "invalid primary key definition",
					Detail: fmt.Sprintf("Column \"%s\" of relation \"%s\" is not marked NOT NULL.", name, part.Name)}
			}
		}
	}
	if err := setIndexParent(ctx, child, parent.OID); err != nil {
		return err
	}
	return o.validatePartitionedIndex(im, parent)
}

// LinkPartitionedIndexes completes the partitioned indexes of a database after
// a start. An earlier version did not store which index belongs to which, did
// not load the partitioned ones, and so gave later partitions none. A missing
// one makes the partitioned index invalid: a key could be there twice. The
// result names these as "index (partition, ...)".
func LinkPartitionedIndexes(im *catalog.InMemory, dbOid uint32) []string {
	var incomplete []string
	done := map[uint32]bool{}
	var complete func(tbl *catalog.Table)
	complete = func(tbl *catalog.Table) {
		if done[tbl.OID] {
			return
		}
		done[tbl.OID] = true
		parts := im.PartitionChildren(tbl.OID, dbOid)
		slices.SortFunc(parts, func(a, b *catalog.Table) int { return strings.Compare(a.Name, b.Name) })
		for _, idx := range indexesInOIDOrder(im.IndexesOnTable(tbl, dbOid)) {
			if idx.Invalid || idx.Method != "btree" {
				continue // the partitions get no index of another method
			}
			var missing []string
			for _, part := range parts {
				if part.ForeignServerName == "" && !linkPartitionIndex(im, dbOid, part, idx) {
					missing = append(missing, sequenceReference(part))
				}
			}
			if len(missing) > 0 {
				idx.Invalid = true
				incomplete = append(incomplete, sequenceReference(&catalog.Table{Schema: idx.Schema, Name: idx.Name})+" ("+strings.Join(missing, ", ")+")")
			}
		}
		for _, part := range parts {
			if part.PartitionMethod != "" {
				complete(part)
			}
		}
		// An index is valid only if all below it are.
		for _, idx := range im.IndexesOnTable(tbl, dbOid) {
			if slices.ContainsFunc(im.IndexPartitionChildren(idx.OID, dbOid), func(c *catalog.Index) bool { return c.Invalid }) {
				idx.Invalid = true
			}
		}
	}
	var roots []*catalog.Table
	for _, tbl := range im.UserTableHandles(dbOid) {
		if tbl.PartitionMethod != "" && tbl.PartitionParentOID == 0 {
			roots = append(roots, tbl)
		}
	}
	slices.SortFunc(roots, func(a, b *catalog.Table) int { return strings.Compare(a.QualifiedName(), b.QualifiedName()) })
	for _, tbl := range roots {
		complete(tbl)
	}
	return incomplete
}

func linkPartitionIndex(im *catalog.InMemory, dbOid uint32, part *catalog.Table, parent *catalog.Index) bool {
	indexes := indexesInOIDOrder(im.IndexesOnTable(part, dbOid))
	if slices.ContainsFunc(indexes, func(i *catalog.Index) bool { return i.PartitionParentOID == parent.OID }) {
		return true
	}
	for _, idx := range indexes {
		if attachIndexMatches(parent, idx) {
			idx.PartitionParentOID = parent.OID
			return true
		}
	}
	return false
}
