package executor

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// Each partition has a copy of the row triggers of its partitioned table, which
// is what fires: tgparentid (Trigger.ParentOID) leads back to the original.
// Statement triggers stay where they are.

// addTrigger is the end of CreateTriggerFiringOn: it gives trig to tbl and a copy
// to each partition.
func addTrigger(ctx *Context, tbl *catalog.Table, trig catalog.Trigger, replace bool) error {
	at := slices.IndexFunc(tbl.Triggers, func(t catalog.Trigger) bool { return t.Name == trig.Name })
	if at >= 0 {
		old := &tbl.Triggers[at]
		taken := func(format string) error {
			return &ExecError{Code: "42710", Message: fmt.Sprintf("trigger \"%s\" for relation \"%s\" "+format, trig.Name, tbl.Name)}
		}
		switch {
		case !replace:
			return taken("already exists")
		case old.ParentOID != 0 && trig.ParentOID == 0:
			return taken("is an internal or a child trigger")
		case old.IsConstraint:
			return taken("is a constraint trigger")
		}
		trig.OID = old.OID
	} else {
		trig.OID = ctx.Catalog.AllocOID()
	}
	trig.TableOID = tbl.OID
	if trig.IsConstraint { // its pg_constraint row, contype 't'
		trig.ConstraintOID = ctx.Catalog.AllocOID()
	}
	list := slices.Clone(tbl.Triggers)
	replaced, first := at >= 0, len(list)+len(tbl.InternalTriggers) == 0
	if replaced {
		list[at] = trig
	} else {
		at, list = len(list), append(list, trig)
	}
	changeTable(ctx, tbl, func() { tbl.Triggers = list })
	if catalogHeapSyncAvailable(ctx) {
		if first { // relhastriggers
			if err := resyncTableClassHeapRowForIndexSet(ctx, tbl); err != nil {
				return err
			}
		}
		if err := ctx.MaterializeWriterXID(); err != nil {
			return err
		}
		if replaced {
			stampCatalogRows(ctx, pgTriggerRel(tableCatalogHeapDBOid(ctx)), ctx.Tx.XID, func(data []byte) bool {
				return len(data) >= 4 && binary.LittleEndian.Uint32(data) == trig.OID
			})
		}
		if err := writeTriggerRow(ctx, tbl, &tbl.Triggers[at]); err != nil {
			return err
		}
		if err := syncTableDepend(ctx, tbl, nil); err != nil {
			return err
		}
	}
	if !trig.ForEachRow {
		return nil
	}
	return eachPartition(ctx, tbl, func(part *catalog.Table) error {
		if err := ctx.acquireDDLLockTxn(ctx.Catalog.RelFileNode(part), lmgr.ShareRowExclusiveLock); err != nil {
			return err
		}
		clone, err := triggerClone(&trig, tbl, part)
		if err != nil {
			return err
		}
		return addTrigger(ctx, part, clone, replace)
	})
}

// changeTable changes the triggers of a table in place. ALTER TABLE undoes all its
// changes at once, and before those recorded on their own.
func changeTable(ctx *Context, tbl *catalog.Table, change func()) {
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok && im.Tracks() {
		catalog.Track(im, tbl)
	} else {
		triggers, internal := tbl.Triggers, tbl.InternalTriggers
		recordCatalogUndo(ctx, func() { tbl.Triggers, tbl.InternalTriggers = triggers, internal })
	}
	change()
}

func eachPartition(ctx *Context, tbl *catalog.Table, do func(*catalog.Table) error) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || tbl.PartitionMethod == "" {
		return nil
	}
	for _, part := range im.PartitionChildren(tbl.OID, ctxSeqDBOid(ctx)) {
		if err := do(part); err != nil {
			return err
		}
	}
	return nil
}

// triggerClone is trig, a row trigger of parent, for the partition part.
func triggerClone(trig *catalog.Trigger, parent, part *catalog.Table) (catalog.Trigger, error) {
	if trig.IsConstraint && part.ForeignServerName != "" {
		return catalog.Trigger{}, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is a foreign table", part.Name),
			Detail: "Foreign tables cannot have constraint triggers."}
	}
	clone := *trig
	clone.OID, clone.ConstraintOID, clone.TableOID, clone.ParentOID = 0, 0, part.OID, trig.OID
	clone.Events, clone.UpdateColumns, clone.Args = slices.Clone(trig.Events), slices.Clone(trig.UpdateColumns), slices.Clone(trig.Args)
	switch {
	case trig.WhenExpr != nil:
		clone.StoredWhen = "" // the columns have other numbers
	case trig.StoredWhen != "" && !sameColumnOrder(parent, part):
		return clone, &ExecError{Code: "0A000", Message: fmt.Sprintf("the WHEN condition of trigger \"%s\" is not supported", trig.Name)}
	}
	return clone, nil
}

func sameColumnOrder(a, b *catalog.Table) bool {
	return slices.EqualFunc(a.Columns, b.Columns, func(x, y catalog.Column) bool { return x.Name == y.Name })
}

// cloneRowTriggers is CloneRowTriggersToPartition. A copy that is there stays.
func cloneRowTriggers(ctx *Context, parent, part *catalog.Table) error {
	for i := range parent.Triggers {
		t := &parent.Triggers[i]
		if !t.ForEachRow || hasCloneOf(part, t.OID) {
			continue
		}
		clone, err := triggerClone(t, parent, part)
		if err != nil {
			return err
		}
		if err := addTrigger(ctx, part, clone, false); err != nil {
			return err
		}
	}
	return nil
}

// matchTriggerClones makes the copies on part those of the triggers that parent
// has now.
func matchTriggerClones(ctx *Context, parent, part *catalog.Table) error {
	original := map[uint32]bool{}
	for _, t := range parent.Triggers {
		original[t.OID] = t.ForEachRow
	}
	if err := removeTriggers(ctx, part, func(t *catalog.Trigger) bool {
		return !t.Internal && t.ParentOID != 0 && !original[t.ParentOID]
	}); err != nil {
		return err
	}
	return cloneRowTriggers(ctx, parent, part)
}

func hasCloneOf(part *catalog.Table, oid uint32) bool {
	return slices.ContainsFunc(part.Triggers, func(t catalog.Trigger) bool { return t.ParentOID == oid })
}

// dropTriggerClones is DropClonedTriggersFromPartition.
func dropTriggerClones(ctx *Context, part *catalog.Table) error {
	return removeTriggers(ctx, part, func(t *catalog.Trigger) bool { return t.ParentOID != 0 && !t.Internal })
}

// checkBecomesPartition is the check of ATExecAttachPartition for triggers.
func checkBecomesPartition(tbl *catalog.Table) error {
	for _, t := range tbl.Triggers {
		if t.ForEachRow && (t.OldTransitionTable != "" || t.NewTransitionTable != "") {
			return &ExecError{Code: "0A000", Message: fmt.Sprintf("trigger \"%s\" prevents table \"%s\" from becoming a partition", t.Name, tbl.Name),
				Detail: "ROW triggers with transition tables are not supported on partitions."}
		}
	}
	return nil
}

// checkTriggerDroppable refuses to drop a copy without its original.
func checkTriggerDroppable(ctx *Context, tbl *catalog.Table, t *catalog.Trigger) error {
	if t.ParentOID == 0 {
		return nil
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	parent := partitionParentTable(im, tbl)
	if parent == nil {
		return nil
	}
	for i := range parent.Triggers {
		if p := &parent.Triggers[i]; p.OID == t.ParentOID {
			needs := triggerDesc(ctx, parent, p)
			return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot drop %s because %s requires it", triggerDesc(ctx, tbl, t), needs),
				Hint: fmt.Sprintf("You can drop %s instead.", needs)}
		}
	}
	return nil
}

// beforeInsertInPartition fires the BEFORE ROW triggers of part, the partition
// that row was routed to, and says whether the row is to be stored. flush sends
// the rows that wait for foreign partitions: a trigger can look for them.
func beforeInsertInPartition(ctx *Context, part *catalog.Table, row Row, flush func() error) (Row, bool, error) {
	if !tableHasTrigger(part, "before", "insert", true) {
		return row, true, nil
	}
	if err := flush(); err != nil {
		return nil, false, err
	}
	return fireTriggers(ctx, part, "before", "insert", nil, row)
}

// checkRoutedRow is ExecInsert's use of ExecPartitionCheck for a row that was
// routed from root to part and has the columns of part. Unless a trigger could
// change it, only the default partitions are checked.
func checkRoutedRow(ctx *Context, root, part *catalog.Table, row Row) error {
	from := root
	if tableHasTrigger(part, "before", "insert", true) {
		from = nil
	}
	err := checkPartitionConstraint(ctx, part, part.Columns, row, from)
	if e, ok := err.(*ExecError); ok && e.Code == "23514" && root.OID != part.OID {
		inRoot, err := rowOfParent(ctx, root, part.Columns, row)
		if err != nil {
			return err
		}
		e.Detail = formatRowForDetail(ctx, root.Columns, inRoot)
	}
	return err
}

// stillInPartition is the check of ExecBRInsertTriggers after a copy of a trigger
// of the partitioned table has run.
func stillInPartition(ctx *Context, trigger string, tbl *catalog.Table, row Row) error {
	err := checkPartitionConstraint(ctx, tbl, tbl.Columns, row, nil)
	if e, ok := err.(*ExecError); !ok || e.Code != "23514" {
		return err
	}
	schema := tbl.Schema
	if schema == "" {
		schema = "public"
	}
	return &ExecError{Code: "0A000", Message: "moving row to another partition during a BEFORE FOR EACH ROW trigger is not supported",
		Detail: fmt.Sprintf("Before executing trigger \"%s\", the row was to be in partition \"%s.%s\".", trigger, schema, tbl.Name)}
}

// setTriggerMode is EnableDisableTrigger for the triggers for which pick holds,
// and for their copies unless only is set.
func setTriggerMode(ctx *Context, tbl *catalog.Table, mode byte, only bool, pick func(*catalog.Trigger) bool) (found bool, err error) {
	change := func(list []catalog.Trigger) []catalog.Trigger {
		list = slices.Clone(list)
		for i := range list {
			if pick(&list[i]) {
				found, list[i].Enabled = true, mode
			}
		}
		return list
	}
	triggers, internal := change(tbl.Triggers), change(tbl.InternalTriggers)
	if !found {
		return false, nil
	}
	if !reflect.DeepEqual(triggers, tbl.Triggers) || !reflect.DeepEqual(internal, tbl.InternalTriggers) {
		changeTable(ctx, tbl, func() { tbl.Triggers, tbl.InternalTriggers = triggers, internal })
		if err := replaceTriggerRows(ctx, tbl); err != nil {
			return true, err
		}
	}
	if only {
		return true, nil
	}
	parents := map[uint32]bool{}
	for i := range triggers {
		if t := &triggers[i]; pick(t) && t.ForEachRow {
			parents[t.OID] = true
		}
	}
	if len(parents) == 0 {
		return true, nil
	}
	return true, eachPartition(ctx, tbl, func(part *catalog.Table) error {
		_, err := setTriggerMode(ctx, part, mode, false, func(t *catalog.Trigger) bool { return parents[t.ParentOID] })
		return err
	})
}

// execRenameTrigger is renametrig.
func (o *ddlOp) execRenameTrigger(s *parser.AlterTriggerRenameStmt) error {
	tbl, ok := o.lookupTableWithSearch(s.Table)
	if !ok {
		return &ExecError{Code: "42P01", Pos: s.Pos(), Message: fmt.Sprintf("relation \"%s\" does not exist", s.Table.String())}
	}
	at := slices.IndexFunc(tbl.Triggers, func(t catalog.Trigger) bool { return t.Name == s.Name })
	if at < 0 {
		return &ExecError{Code: "42704", Message: fmt.Sprintf("trigger \"%s\" for table \"%s\" does not exist", s.Name, tbl.Name)}
	}
	if tbl.Triggers[at].ParentOID != 0 {
		e := &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot rename trigger \"%s\" on table \"%s\"", s.Name, tbl.Name)}
		if im, ok := underlyingInMemory(o.ctx.Catalog); ok {
			if parent := partitionParentTable(im, tbl); parent != nil {
				e.Hint = fmt.Sprintf("Rename the trigger on the partitioned table \"%s\" instead.", parent.Name)
			}
		}
		return e
	}
	return renameTrigger(o.ctx, tbl, at, s.NewName, s.Name)
}

func renameTrigger(ctx *Context, tbl *catalog.Table, at int, name, expected string) error {
	t := tbl.Triggers[at]
	if t.Name != name {
		if slices.ContainsFunc(tbl.Triggers, func(t catalog.Trigger) bool { return t.Name == name }) {
			return &ExecError{Code: "42710", Message: fmt.Sprintf("trigger \"%s\" for relation \"%s\" already exists", name, tbl.Name)}
		}
		if t.Name != expected {
			ctx.AddNotice(fmt.Sprintf("renamed trigger \"%s\" on relation \"%s\"", t.Name, tbl.Name))
		}
		list := slices.Clone(tbl.Triggers)
		list[at].Name = name
		changeTable(ctx, tbl, func() { tbl.Triggers = list })
		if err := replaceTriggerRows(ctx, tbl); err != nil {
			return err
		}
	}
	return eachPartition(ctx, tbl, func(part *catalog.Table) error {
		i := slices.IndexFunc(part.Triggers, func(p catalog.Trigger) bool { return p.ParentOID == t.OID })
		if i < 0 {
			return nil
		}
		return renameTrigger(ctx, part, i, name, t.Name)
	})
}
