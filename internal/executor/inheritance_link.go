package executor

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// changeableInheritance is ATPrepAddInherit; ATExecDropInherit has the check
// of partitions too.
func changeableInheritance(im *catalog.InMemory, tbl *catalog.Table, add bool) error {
	switch {
	case add && tbl.OfTypeOID != 0:
		return &ExecError{Code: "42809", Message: "cannot change inheritance of typed table"}
	case im.IsPartitionChild(tbl.OID):
		return &ExecError{Code: "42809", Message: "cannot change inheritance of a partition"}
	case add && tbl.PartitionMethod != "":
		return &ExecError{Code: "42809", Message: "cannot change inheritance of partitioned table"}
	}
	return nil
}

// changeInheritance is ATExecAddInherit and ATExecDropInherit.
func (o *ddlOp) changeInheritance(tbl *catalog.Table, act parser.AlterTableAction, add bool) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	if err := changeableInheritance(im, tbl, add); err != nil {
		return err
	}
	parent, ok := o.lookupTableWithSearch(act.InheritParent)
	if !ok {
		return &ExecError{Code: "42P01", Pos: act.Pos(), Message: fmt.Sprintf("relation \"%s\" does not exist", act.InheritParent.String())}
	}
	if add {
		if err := o.ctx.acquireDDLLockTxn(o.ctx.Catalog.RelFileNode(parent), lmgr.ShareUpdateExclusiveLock); err != nil {
			return err
		}
	}
	if err := o.ctx.acquireDDLLockTxn(o.ctx.Catalog.RelFileNode(tbl), lmgr.AccessExclusiveLock); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = act.Pos()
		}
		return err
	}
	has := slices.Contains(tbl.InheritsParentOIDs, parent.OID)
	if add {
		if err := o.checkInheritFrom(im, parent, tbl, has); err != nil {
			return err
		}
	} else if !has {
		return &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" is not a parent of relation \"%s\"", parent.Name, tbl.Name)}
	}
	if tm := o.ctx.TxnMgr; tm != nil && o.ctx.Tx.Handle != 0 {
		im.MarkInheritanceChangePending() // see childDefinitions
		tm.AtEnd(o.ctx.Tx.Handle, func(transam.XactMarker) { im.UnmarkInheritanceChangePending() })
	}
	return setInheritance(o.ctx, im, parent, tbl, add)
}

func (o *ddlOp) checkInheritFrom(im *catalog.InMemory, parent, child *catalog.Table, has bool) error {
	switch {
	case parent.Temp && !child.Temp:
		return &ExecError{Code: "42809", Message: fmt.Sprintf("cannot inherit from temporary relation \"%s\"", parent.Name)}
	case parent.PartitionMethod != "":
		return &ExecError{Code: "42809", Message: fmt.Sprintf("cannot inherit from partitioned table \"%s\"", parent.Name)}
	case im.IsPartitionChild(parent.OID):
		return &ExecError{Code: "42809", Message: "cannot inherit from a partition"}
	case parent.OID == child.OID || im.IsInheritanceDescendant(child.OID, parent.OID):
		return &ExecError{Code: "42P07", Message: "circular inheritance not allowed",
			Detail: fmt.Sprintf("\"%s\" is already a child of \"%s\".", parent.Name, child.Name)}
	}
	for _, trig := range child.Triggers {
		if trig.ForEachRow && (trig.OldTransitionTable != "" || trig.NewTransitionTable != "") {
			return &ExecError{Code: "0A000",
				Message: fmt.Sprintf("trigger \"%s\" prevents table \"%s\" from becoming an inheritance child", trig.Name, child.Name),
				Detail:  "ROW triggers with transition tables are not supported in inheritance hierarchies."}
		}
	}
	if has {
		return &ExecError{Code: "42P07", Message: fmt.Sprintf("relation \"%s\" would be inherited from more than once", parent.Name)}
	}
	if err := checkMergedColumns(o.ctx.Catalog, parent, child); err != nil {
		return err
	}
	probe := *child
	probe.NotNullConstraints = slices.Clone(child.NotNullConstraints)
	probe.NamedChecks = slices.Clone(child.NamedChecks)
	if err := mergeChecksOnAttach(parent, &probe, false); err != nil {
		return err
	}
	return mergeNotNullOnAttach(parent, &probe, false)
}

// undoColumnsAndConstraints makes ROLLBACK bring back the columns and the CHECK
// and NOT NULL constraints of tbl, which the caller changes in place.
func undoColumnsAndConstraints(ctx *Context, tbl *catalog.Table) {
	cols, checks, notNulls := tbl.Columns, tbl.NamedChecks, tbl.NotNullConstraints
	recordCatalogUndo(ctx, func() { tbl.Columns, tbl.NamedChecks, tbl.NotNullConstraints = cols, checks, notNulls })
	tbl.Columns, tbl.NamedChecks, tbl.NotNullConstraints = slices.Clone(cols), slices.Clone(checks), slices.Clone(notNulls)
}

// mergeChecksOnAttach is MergeConstraintsIntoExisting for CHECK constraints:
// child must have those of parent, which become inherited.
func mergeChecksOnAttach(parent, child *catalog.Table, isPartition bool) error {
	for _, p := range parent.NamedChecks {
		if p.NoInherit {
			continue
		}
		c := namedCheck(child, p.Name)
		if c == nil {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("child table is missing constraint \"%s\"", p.Name)}
		}
		if !sameCheckExpr(p.Expr, c.Expr) {
			return &ExecError{Code: "42804",
				Message: fmt.Sprintf("child table \"%s\" has different definition for check constraint \"%s\"", child.Name, p.Name)}
		}
		conflict := ""
		switch {
		case c.NoInherit:
			conflict = "non-inherited"
		case !p.NotValid && !p.NotEnforced && !c.NotEnforced && c.NotValid:
			conflict = "NOT VALID"
		case !p.NotEnforced && c.NotEnforced:
			conflict = "NOT ENFORCED"
		}
		if conflict != "" {
			return &ExecError{Code: "42P17",
				Message: fmt.Sprintf("constraint \"%s\" conflicts with %s constraint on child table \"%s\"", c.Name, conflict, child.Name)}
		}
		c.InhCount++
		c.IsLocal = c.IsLocal && !isPartition
	}
	return nil
}

// unmergeChecksOnDetach is the part of RemoveInheritance for them.
func unmergeChecksOnDetach(parent, child *catalog.Table) {
	for _, p := range parent.NamedChecks {
		if c := namedCheck(child, p.Name); c != nil && !p.NoInherit && c.InhCount > 0 {
			c.InhCount--
			c.IsLocal = c.IsLocal || c.InhCount == 0
		}
	}
}

// setInheritance makes or removes the link and writes the child's catalog
// rows, which a restart reads it from.
func setInheritance(ctx *Context, im *catalog.InMemory, parent, child *catalog.Table, add bool) error {
	parents, cols := child.InheritsParentOIDs, child.Columns
	undoColumnsAndConstraints(ctx, child)
	recordCatalogUndo(ctx, func() {
		child.InheritsParentOIDs = parents
		if add {
			im.UnregisterInheritanceChild(parent.OID, child.OID)
		} else {
			im.RegisterInheritanceChild(parent.OID, child.OID)
		}
	})
	if add {
		if err := mergeChecksOnAttach(parent, child, false); err != nil {
			return err
		}
		if err := mergeNotNullOnAttach(parent, child, false); err != nil {
			return err
		}
		child.InheritsParentOIDs = append(slices.Clone(parents), parent.OID)
		im.RegisterInheritanceChild(parent.OID, child.OID)
		if err := writeInheritsDependRow(ctx, child.OID, parent.OID); err != nil {
			return err
		}
		if err := markHasSubclass(ctx, parent); err != nil {
			return err
		}
	} else {
		unmergeNotNullOnDetach(parent, child)
		unmergeChecksOnDetach(parent, child)
		child.InheritsParentOIDs = slices.DeleteFunc(slices.Clone(parents), func(oid uint32) bool { return oid == parent.OID })
		im.UnregisterInheritanceChild(parent.OID, child.OID)
		child.Columns = slices.Clone(cols)
		for i := range child.Columns {
			c := &child.Columns[i]
			named := func(p catalog.Column) bool { return !p.Dropped && p.Name == c.Name }
			c.Inherited = c.Inherited && !(slices.ContainsFunc(parent.Columns, named) &&
				!slices.ContainsFunc(child.InheritsParentOIDs, func(oid uint32) bool {
					other, ok := im.LookupTableByOID(oid, ctxSeqDBOid(ctx))
					return ok && slices.ContainsFunc(other.Columns, named)
				}))
		}
		if err := deleteInheritsDependRow(ctx, child.OID, parent.OID); err != nil {
			return err
		}
	}
	return resyncPartitionLinkCtx(ctx, child)
}

// markHasSubclass is SetRelationHasSubclass, called after a child was added.
func markHasSubclass(ctx *Context, parent *catalog.Table) error {
	if im, ok := underlyingInMemory(ctx.Catalog); ok && len(im.InheritanceChildren(parent.OID, ctxSeqDBOid(ctx))) > 1 {
		return nil
	}
	return resyncTableClassHeapRowForIndexSet(ctx, parent)
}

func deleteInheritsDependRow(ctx *Context, childOID, parentOID uint32) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampOwnAndLegacyCatalogRows(ctx, pgDependRelOID, ctx.Tx.XID, func(data []byte) bool {
		// classid 0, objid 4, objsubid 8, refclassid 12, refobjid 16,
		// refobjsubid 20, deptype 24.
		return len(data) >= 25 && data[24] == 'n' &&
			binary.LittleEndian.Uint32(data) == catalog.RelationRelationId && binary.LittleEndian.Uint32(data[4:]) == childOID &&
			binary.LittleEndian.Uint32(data[8:]) == 0 &&
			binary.LittleEndian.Uint32(data[12:]) == catalog.RelationRelationId && binary.LittleEndian.Uint32(data[16:]) == parentOID
	})
	mirrorDependCatalogFiles(ctx)
	return nil
}
