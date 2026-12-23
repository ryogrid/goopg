package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

// partitionTriggers fires the row triggers that the local partitions of parent
// have themselves, for rows that are inserted into parent. It is nil if there
// are none.
type partitionTriggers struct {
	ctx    *Context
	parent *catalog.Table
	im     *catalog.InMemory
	before bool
}

func newPartitionTriggers(ctx *Context, parent *catalog.Table) *partitionTriggers {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok || parent.PartitionMethod == "" {
		return nil
	}
	p := &partitionTriggers{ctx: ctx, parent: parent, im: im}
	after := false
	for _, leaf := range collectDMLPartitionLeaves(im, parent.OID, ctx.Snap.PartitionDetachEpoch, catalog.NamespaceDBOid(parent.DBOid)) {
		if leaf.ForeignServerName == "" && len(leaf.Triggers) > 0 {
			p.before = p.before || tableHasTrigger(leaf, "before", "insert", true)
			after = after || tableHasTrigger(leaf, "after", "insert", true)
		}
	}
	if !p.before && !after {
		return nil
	}
	return p
}

// beforeRow fires the BEFORE ROW triggers of the partition that row, which has
// parent's columns, is for. flush stores rows that a trigger may look for. The
// result says whether the row is to be stored.
func (p *partitionTriggers) beforeRow(row Row, flush func() error) (Row, bool, error) {
	if p == nil || !p.before {
		return row, true, nil
	}
	leaf, err := routeToAnyPartition(p.parent, row, p.im, p.ctx)
	if err != nil || leaf == nil || !tableHasTrigger(leaf, "before", "insert", true) {
		return row, true, err // the caller reports a missing partition
	}
	if err := flush(); err != nil {
		return nil, false, err
	}
	out, ok, err := fireTriggers(p.ctx, leaf, "before", "insert", nil, remapRowForPartition(p.parent.Columns, leaf.Columns, row))
	if err != nil || !ok {
		return nil, false, err
	}
	row = remapRowForPartition(leaf.Columns, p.parent.Columns, out)
	at, err := routeToAnyPartition(p.parent, row, p.im, p.ctx)
	if err != nil {
		return nil, false, err
	}
	if at == nil || at.OID != leaf.OID {
		if err := computeStoredGenerated(p.ctx, leaf, leaf.Columns, out); err != nil {
			return nil, false, err
		}
		return nil, false, (&ExecError{Code: "23514", Message: fmt.Sprintf("new row for relation %q violates partition constraint", leaf.Name),
			Detail: formatRowForDetail(p.ctx, leaf.Columns, out)}).aboutTable(leaf)
	}
	return row, true, nil
}
