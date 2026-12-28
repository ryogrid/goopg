package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/optimizer"
)

// foreignCopy is what COPY FROM keeps for a foreign target.
type foreignCopy struct {
	state   ForeignModifyState
	input   *ForeignInput
	columns []int
}

// beginForeignCopy returns nil if the table is not foreign.
func beginForeignCopy(ctx *Context, plan *optimizer.Copy) (*foreignCopy, error) {
	if plan.Table.ForeignServerName == "" {
		return nil, nil
	}
	t, err := optimizer.NewForeignInsertTarget(ctxPlanCatalog(ctx), plan.Table, optimizer.ForeignInsertOptions{})
	if err != nil {
		return nil, planErrorAsExec(err)
	}
	if err := checkForeignTarget(ctx, t, "INSERT"); err != nil {
		return nil, err
	}
	routine, err := foreignModifyRoutine(t)
	if err != nil {
		return nil, err
	}
	c := &foreignCopy{input: newForeignRowInput(ctx, plan.Table.Columns), columns: t.UpdatedColumns}
	c.state, err = routine.BeginForeignModify(ctx, t)
	return c, err
}

// storeForeignRow is the end of CopyFrom's loop for a foreign table.
func (c *CopyFromExecutor) storeForeignRow(row Row) error {
	for _, i := range c.foreign.columns {
		d, err := c.foreign.input.Datum(i, row[i])
		if err != nil {
			return err
		}
		row[i] = d
	}
	if c.multiInsert && c.foreign.state.BatchSize() > 1 {
		return c.buffer(c.plan.Table, row, c.sendForeign)
	}
	return c.insertForeign([]Row{row})
}

// insertForeign counts the rows that the server took, and queues their events.
func (c *CopyFromExecutor) insertForeign(rows []Row) error {
	stored, err := c.foreign.state.Insert(rows)
	if err != nil {
		return err
	}
	for _, r := range stored {
		c.rowsIn++
		if err := c.queueForeign(r[:len(c.cols)]); err != nil {
			return err
		}
	}
	return nil
}

func (c *CopyFromExecutor) queueForeign(row Row) error {
	saved := c.ctx.afterTrigQuery
	c.ctx.afterTrigQuery = &c.after
	defer func() { c.ctx.afterTrigQuery = saved }()
	return queueAfterRowTriggers(c.ctx, c.plan.Table, "insert", nil, row, nil)
}

// sendForeign is CopyMultiInsertBufferFlush for a foreign table.
func (c *CopyFromExecutor) sendForeign(rows []Row) error {
	for chunk := range slices.Chunk(rows, c.foreign.state.BatchSize()) {
		if err := c.insertForeign(chunk); err != nil {
			return c.copyError(err)
		}
	}
	return nil
}

// copyError gives an error of a batch its context, which names only the table.
func (c *CopyFromExecutor) copyError(err error) error {
	c.at.table = true
	defer func() { c.at.table = false }()
	return c.ctx.withErrContext(err)
}

// beginForeignRoute is for a partitioned target with foreign partitions.
func (c *CopyFromExecutor) beginForeignRoute() {
	if c.ctx == nil || c.plan.Table.PartitionMethod == "" {
		return
	}
	if r := newForeignRouter(c.ctx, c.plan.Table, "insert", nil, 0, nil); r != nil {
		r.context, r.single = c.copyError, !c.multiInsert
		c.route = r
	}
}

// storeInShard reports whether row belongs to a foreign partition, and takes it
// then.
func (c *CopyFromExecutor) storeInShard(row Row) (bool, error) {
	tbl, err := c.route.foreignLeafFor(row)
	if err != nil || tbl == nil {
		return false, err
	}
	saved := c.ctx.afterTrigQuery
	c.ctx.afterTrigQuery = &c.after
	defer func() { c.ctx.afterTrigQuery = saved }()
	flush := func() error { return c.flushBuffers(tbl) }
	leaf, out, ok, err := c.route.prepare(tbl, row, flush)
	if err != nil || !ok {
		return true, err
	}
	if leaf.batch > 1 && !tableHasTrigger(tbl, "before", "insert", true) {
		return true, c.buffer(tbl, out, func(rows []Row) error {
			leaf.rows = rows
			return c.route.sendAll(leaf)
		})
	}
	if err := flush(); err != nil {
		return true, err
	}
	return true, c.route.send(leaf, []Row{out}, nil)
}
