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
	t, err := optimizer.NewForeignInsertTarget(ctxPlanCatalog(ctx), plan.Table, nil, false)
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
			return c.copyError(err)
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
		return c.copyError(err)
	}
	for _, r := range stored {
		c.rowsIn++
		if c.hasRowAfter {
			c.afterRows = append(c.afterRows, cloneRowOwned(r[:len(c.cols)]))
		}
	}
	return nil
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

// copyError adds the context of CopyFromErrorCallback.
func (c *CopyFromExecutor) copyError(err error) error {
	var ee *ExecError
	if errors.As(err, &ee) {
		return WithErrorContext(err, c.copyContext())
	}
	return err
}
