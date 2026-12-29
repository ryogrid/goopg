package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// removeColumn is what is left of ATExecDropColumn once the checks are done:
// the column goes from the rows, from the catalog and with it the indexes and
// constraints of the table that use it, its sequence and its extended
// statistics. The rows are copied into a new file, each to its old place.
func (o *ddlOp) removeColumn(tbl *catalog.Table, drop int) error {
	ctx := o.ctx
	name := tbl.Columns[drop].Name
	rules, err := storedRulesOver(ctx, tbl, drop)
	if err != nil {
		return err
	}
	for _, idx := range ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if indexUsesColumn(idx, name) {
			if err := o.dropTableIndex(idx); err != nil {
				return err
			}
		}
	}

	if err := o.dropColumnDependents(tbl, name); err != nil {
		return err
	}

	users := o.rowTypeUsers(tbl)
	var reader *Context
	if len(users) > 0 {
		if reader = o.rowTypeReader(tbl, drop); reader == nil {
			return &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for type %d", tbl.RowTypeOID)}
		}
	}
	before := []int{drop}
	for _, at := range tbl.DroppedBefore {
		if at > drop {
			at--
		}
		before = append(before, at)
	}
	tbl.DroppedBefore = before
	oldCols := tbl.Columns
	newCols := make([]catalog.Column, 0, len(oldCols)-1)
	newCols = append(append(newCols, oldCols[:drop]...), oldCols[drop+1:]...)
	for i := range newCols {
		newCols[i].Ordinal = i
	}
	if ctx.Pool != nil && tbl.ForeignServerName == "" && len(tbl.PartitionKey) == 0 {
		w, err := beginTableRewrite(ctx, tbl)
		if err != nil {
			return err
		}
		remover := newColumnRemover(oldCols, drop)
		err = mapRelationPages(ctx, w.oldRel, w.newRel, remover.page)
		if err == nil && w.hasOld {
			err = mapRelationPages(ctx, w.oldToast, w.newToast, remover.toastPage)
			if err == nil {
				err = w.indexToast()
			}
		}
		if err != nil {
			w.abandon()
			return err
		}
		if err := w.swap(); err != nil {
			return err
		}
	}
	if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
		sess.RecordSavepointUndo(func() { tbl.Columns = oldCols })
	}
	tbl.Columns = newCols
	if err := o.renumberAttributes(tbl, drop); err != nil {
		return err
	}
	if err := rewriteStoredRules(ctx, rules); err != nil {
		return err
	}
	if err := o.rewriteRowTypeUsers(users, reader); err != nil {
		return err
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		return followColumnInViews(ctx, im, tbl.OID, columnChange{kind: 'd', at: drop, columns: oldCols})
	}
	return nil
}

// dropColumnUsers is what DROP COLUMN does to the views, triggers, policies
// and foreign keys that name the column: an error, or with CASCADE they go.
// With recurse the columns of the children go with it.
func (o *ddlOp) dropColumnUsers(tbl *catalog.Table, at int, recurse bool, behavior parser.DropBehavior) error {
	d, err := o.foreignDDL()
	if err != nil {
		return nil // such a catalog has none
	}
	used := false
	var columns []*dropObject
	var add func(tbl *catalog.Table, at int)
	dropped := map[uint32]bool{}
	add = func(tbl *catalog.Table, at int) {
		dropped[tbl.OID] = true
		if recurse {
			for _, child := range append(d.im.PartitionChildren(tbl.OID, d.dbOid), d.im.InheritanceChildren(tbl.OID, d.dbOid)...) {
				if i := columnNumber(child, tbl.Columns[at].Name); i >= 0 && (child.PartitionParentOID != 0 || child.Columns[i].Inherited) &&
					!dropped[child.OID] && columnParents(d.im, child, tbl.Columns[at].Name, dropped) == 0 {
					add(child, i)
				}
			}
		}
		users := d.columnUsers(o, tbl, at)
		used = used || len(users) > 0
		columns = append(columns, &dropObject{class: depClassClass, oid: tbl.OID, sub: at + 1,
			desc: fmt.Sprintf("column %s of %s", tbl.Columns[at].Name, relationDependencyDesc(shownTable(o.ctx, tbl))),
			deps: func() []*dropObject { return users }})
	}
	add(tbl, at)
	if !used {
		return nil
	}
	return o.performDeletions(columns, behavior)
}

func (d *foreignDDL) columnUsers(o *ddlOp, tbl *catalog.Table, at int) (users []*dropObject) {
	users = d.keysToColumn(o, tbl, at)
	for _, v := range viewsUsingColumn(o.ctx, d.im, tbl, at) {
		users = append(users, d.dropTableObject(o, v))
	}
	for i := range tbl.Triggers {
		// A copy goes with its original.
		if t := &tbl.Triggers[i]; t.ParentOID == 0 && triggerUsesColumn(tbl, t, at) {
			users = append(users, d.dropTriggerObject(tbl, *t))
		}
	}
	users = append(users, d.columnPublications(tbl, tbl.Columns[at].Name)...)
	for _, t := range d.im.UserRelations(d.dbOid) {
		for _, p := range t.Policies {
			if t.OID == tbl.OID && policyUsesColumn(o.ctx, tbl, p, at) || policySubqueryUsesColumn(o.ctx, t, p, tbl, at) {
				users = append(users, d.dropPolicyObject(t, p))
			}
		}
	}
	return users
}

// dropColumnDependents removes what has an automatic dependency on the column
// besides the indexes. A CHECK left behind would refuse every row.
func (o *ddlOp) dropColumnDependents(tbl *catalog.Table, column string) error {
	ctx := o.ctx
	is := func(c string) bool { return c == column }
	checks, named, fks, notNull := tbl.CheckConstraints, tbl.NamedChecks, tbl.ForeignKeys, tbl.NotNullConstraints
	recordCatalogUndo(ctx, func() {
		tbl.CheckConstraints, tbl.NamedChecks, tbl.ForeignKeys, tbl.NotNullConstraints = checks, named, fks, notNull
	})
	tbl.CheckConstraints, tbl.NamedChecks = nil, nil
	for i, c := range checks {
		if sqlExprUsesColumn(c, column) {
			continue
		}
		tbl.CheckConstraints = append(tbl.CheckConstraints, c)
		if i < len(named) {
			tbl.NamedChecks = append(tbl.NamedChecks, named[i])
		}
	}
	tbl.ForeignKeys = slices.DeleteFunc(slices.Clone(fks), func(fk catalog.ForeignKey) bool {
		return slices.ContainsFunc(fk.Columns, is)
	})
	if err := removeInternalTriggers(ctx, func(t *catalog.Trigger) bool {
		return slices.ContainsFunc(fks, func(fk catalog.ForeignKey) bool {
			return fk.OID == t.ConstraintOID && slices.ContainsFunc(fk.Columns, is)
		})
	}); err != nil {
		return err
	}
	tbl.NotNullConstraints = slices.DeleteFunc(slices.Clone(notNull), func(nn catalog.NamedNotNullConstraint) bool {
		return is(nn.ColName)
	})

	for _, seq := range ownedSequences(ctx.Catalog, tbl.OID, column, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		saveSequences(ctx, false, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), seq)
		DropSequence(seq, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
		o.dropOwnedSequenceRelation(seq)
	}

	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	for _, st := range im.StatisticsObjectsForTable(tbl.OID, ctxSeqDBOid(ctx)) {
		uses := slices.ContainsFunc(st.Columns, is) ||
			slices.Contains(nodes.VarColumns(st.StoredExprs), int16(tableColumnIndex(tbl, column)+1))
		for _, e := range st.Exprs {
			uses = uses || sqlExprUsesColumn(e, column)
		}
		if !uses {
			continue
		}
		if err := dropStatisticsObject(ctx, im, st); err != nil {
			return err
		}
	}
	return nil
}

// dropStatisticsObject is DROP STATISTICS of an object that goes with its
// table or a column.
func dropStatisticsObject(ctx *Context, im *catalog.InMemory, st *catalog.StatisticsObject) error {
	if !im.DropStatistics(st.Name, st.Schema, st.DBOid) {
		return nil
	}
	recordCatalogUndo(ctx, func() { im.RestoreStatistics(st) })
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampStatisticExtRows(ctx, st.OID, ctx.Tx.XID)
	stampStatisticExtDataRows(ctx, st.OID, ctx.Tx.XID)
	return nil
}

// dropOwnedSequenceRelation removes the relation and catalog rows of a
// sequence that went with its owner.
func (o *ddlOp) dropOwnedSequenceRelation(seqName string) {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	if o.ctx.WAL != nil {
		dropSequenceCatalogHeapRow(o.ctx, seqName, dbOid)
	}
	seqObj := parser.ObjectName{Name: seqName}
	if i := lastDotIndex(seqName); i >= 0 {
		seqObj = parser.ObjectName{Schema: seqName[:i], Name: seqName[i+1:]}
	}
	dropSequenceRelation(o.ctx, seqObj, dbOid)
}

// indexUsesColumn reports whether an index depends on a column of its table:
// as a key, in INCLUDE, in an expression or in the predicate.
func indexUsesColumn(idx *catalog.Index, column string) bool {
	for _, c := range idx.Columns {
		if c == column {
			return true
		}
	}
	for _, c := range idx.IncludeColumns {
		if c == column {
			return true
		}
	}
	for _, e := range idx.ColExprs {
		if e != nil && exprUsesColumn(*e, column) {
			return true
		}
	}
	if idx.Predicate != nil {
		return exprUsesColumn(idx.Predicate, column)
	}
	return idx.PredicateString != "" && sqlExprUsesColumn(idx.PredicateString, column)
}

func exprUsesColumn(e parser.Expr, column string) bool {
	used := false
	optimizer.ParserColumnRefs(e, func(r *parser.ColumnRef) {
		used = used || r.Column == column
	})
	return used
}

// dropTableIndex removes an index that goes with something of its table.
func (o *ddlOp) dropTableIndex(idx *catalog.Index) error {
	ctx := o.ctx
	rel := ctx.Catalog.IndexRelFileNode(idx)
	if err := ctx.lockRelationExclusive(rel); err != nil {
		return err
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	if err := ctx.Catalog.DropIndex(idx.ExplicitName(), dbOid); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if sess, ok := ctx.Session.(*BasicSession); ok && sess.TracksDDLUndo() {
			sess.RecordSavepointUndo(func() { im.RestoreIndex(idx, dbOid) })
		}
	}
	if err := removeInternalTriggers(ctx, func(t *catalog.Trigger) bool {
		return t.FuncOID == uniqueKeyRecheckOID && t.ConstrIndOID == idx.OID
	}); err != nil {
		return err
	}
	if ctx.Pool != nil && ctx.Pool.Exists(rel) {
		if err := dropRelationStorage(ctx, rel, false); err != nil {
			return err
		}
	}
	if ctx.TxnMgr != nil {
		ctx.TxnMgr.SetRelcacheInvalPending()
	}
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	for _, dbOid := range tableCatalogDBOids(ctx) {
		deleteCatalogRowsForOID(ctx, dbOid, idx.OID, ctx.Tx.XID)
		stampIndexRowsForIndexOID(ctx, dbOid, idx.OID, ctx.Tx.XID)
		stampConstraintRowsForIndex(ctx, dbOid, idx.OID, ctx.Tx.XID)
	}
	return dropRelationDepend(ctx, idx.OID)
}

// dropIndexConstraint is ALTER TABLE ... DROP CONSTRAINT for a constraint that
// is an index.
func (o *ddlOp) dropIndexConstraint(tbl *catalog.Table, idx *catalog.Index, restrict bool) error {
	if idx.PartitionParentOID != 0 {
		return &ExecError{Code: "42P16", Message: fmt.Sprintf("cannot drop inherited constraint %q of relation %q", idx.Name, tbl.Name)}
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	behavior := parser.DropCascade
	if restrict {
		behavior = parser.DropDefault
	}
	return o.performDeletions([]*dropObject{{class: pgConstraintRelOID, oid: idx.OID,
		desc: "constraint " + pgQuoteIdent(idx.Name) + " on " + d.relationDesc(tbl),
		deps: func() []*dropObject { return append(d.primaryKeyViews(o, tbl, idx), d.dropIndexObject(o, idx)) },
		drop: func() error { return o.dropConstraintIndex(tbl, idx) }}}, behavior)
}

// dropConstraintIndex removes a constraint that is an index, and the indexes
// of the partitions that belong to it.
func (o *ddlOp) dropConstraintIndex(tbl *catalog.Table, idx *catalog.Index) error {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	if im, ok := underlyingInMemory(o.ctx.Catalog); ok {
		for _, part := range im.PartitionChildren(tbl.OID, dbOid) {
			for _, child := range o.ctx.Catalog.IndexesOnTable(part, dbOid) {
				if child.PartitionParentOID == idx.OID {
					if err := o.dropConstraintIndex(part, child); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := o.dropTableIndex(idx); err != nil {
		return err
	}
	return o.syncConstraintCatalogRow(tbl)
}
