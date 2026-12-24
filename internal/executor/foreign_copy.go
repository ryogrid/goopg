package executor

import (
	"errors"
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
		c.batch = append(c.batch, row)
		c.batchBytes += c.lineLen
		c.rowsIn++
		if len(c.batch) >= copyMaxBufferedTuples || c.batchBytes >= copyMaxBufferedBytes {
			return c.flushBatch()
		}
		return nil
	}
	stored, err := c.foreign.state.Insert([]Row{row})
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

// flushForeign is CopyMultiInsertBufferFlush for a foreign table.
func (c *CopyFromExecutor) flushForeign() error {
	rows := c.batch
	c.batch, c.batchBytes = nil, 0
	for chunk := range slices.Chunk(rows, c.foreign.state.BatchSize()) {
		if _, err := c.foreign.state.Insert(chunk); err != nil {
			return c.copyError(err)
		}
	}
	return nil
}

// copyError adds the context of CopyFromErrorCallback to an error of a batch.
func (c *CopyFromExecutor) copyError(err error) error {
	var ee *ExecError
	if errors.As(err, &ee) {
		return WithErrorContext(err, "COPY "+c.plan.Table.Name)
	}
	return err
}

// foreignCopyRoute is for a partitioned target with foreign partitions.
type foreignCopyRoute struct {
	*foreignRouter
	after      *afterTriggerQuery // the triggers wait for the end of the COPY
	held, size int                // rows and bytes since the last flush
}

func (c *CopyFromExecutor) beginForeignRoute() {
	if c.ctx == nil || c.plan.Table.PartitionMethod == "" {
		return
	}
	if r := newForeignRouter(c.ctx, c.plan.Table, "insert", nil, 0, nil); r != nil {
		r.context, r.hold, r.single = c.copyError, true, r.captures || c.plan.WhereVolatile || !copyMayBatch(c.ctx, c.plan.Table, c.cols, c.missing)
		c.route = &foreignCopyRoute{foreignRouter: r, after: &c.after}
	}
}

// queued runs f with the queue of the COPY as that of the statement.
func (r *foreignCopyRoute) queued(f func() error) error {
	saved := r.ctx.afterTrigQuery
	r.ctx.afterTrigQuery = r.after
	defer func() { r.ctx.afterTrigQuery = saved }()
	return f()
}

// store reports whether row belongs to a foreign partition, and takes it then.
func (r *foreignCopyRoute) store(row Row, length int, localTrigger bool) (bool, error) {
	leaf, err := r.foreignLeafFor(row)
	if err != nil {
		return false, err
	}
	err = r.queued(func() error {
		switch {
		case leaf != nil:
			if r.held, r.size = r.held+1, r.size+length; r.held > copyMaxBufferedTuples || r.size > copyMaxBufferedBytes {
				r.held, r.size = 1, length
				if err := r.flush(); err != nil {
					return err
				}
			}
			return r.insert(leaf, row, nil)
		case localTrigger:
			return r.flush()
		}
		return nil
	})
	return leaf != nil, err
}

func (r *foreignCopyRoute) finish() (int64, error) {
	var n int64
	err := r.queued(func() error {
		var err error
		if n, err = r.foreignRouter.finish(); err != nil {
			return err
		}
		return fireAfterTriggerQuery(r.ctx, r.after)
	})
	return n, err
}
