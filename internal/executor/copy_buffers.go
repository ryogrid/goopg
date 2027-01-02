package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// maxPartitionBuffers is copyfrom.c's MAX_PARTITION_BUFFERS.
const maxPartitionBuffers = 32

// copyBuffer has the rows of a COPY FROM for one relation (CopyMultiInsertBuffer).
type copyBuffer struct {
	tbl   *catalog.Table
	rows  []Row            // with the columns of tbl
	lines []int64          // the line of each, for the errors of indexes
	bulk  *bulkInsertState // nil for a foreign table
	send  func([]Row) error
}

// copyBuffers is CopyMultiInsertInfo: the relations that got rows, in the order
// of their first ones, and what they hold together.
type copyBuffers struct {
	list        []*copyBuffer
	rows, bytes int
}

func (b *copyBuffers) of(tbl *catalog.Table) *copyBuffer {
	for _, x := range b.list {
		if x.tbl == tbl {
			return x
		}
	}
	return nil
}

// buffer keeps row for tbl, and writes all buffers when they are full. send
// writes the rows of a foreign table.
func (c *CopyFromExecutor) buffer(tbl *catalog.Table, row Row, send func([]Row) error) error {
	b := c.buffers.of(tbl)
	if b == nil {
		b = &copyBuffer{tbl: tbl, send: send}
		if send == nil {
			b.bulk = newBulkInsertState(c.ctx.Catalog.RelFileNode(tbl))
		}
		c.buffers.list = append(c.buffers.list, b)
	}
	b.rows, b.lines = append(b.rows, row), append(b.lines, c.at.lineNo)
	c.buffers.rows++
	c.buffers.bytes += c.lineLen
	if c.buffers.rows >= copyMaxBufferedTuples || c.buffers.bytes >= copyMaxBufferedBytes {
		return c.flushBuffers(tbl)
	}
	return nil
}

// flushBuffers is CopyMultiInsertInfoFlush. It keeps the buffer of current.
func (c *CopyFromExecutor) flushBuffers(current *catalog.Table) error {
	if c.buffers.rows == 0 {
		return nil
	}
	defer c.inOwnQuery()()
	for _, b := range c.buffers.list {
		if len(b.rows) == 0 {
			continue
		}
		rows, lines := b.rows, b.lines
		b.rows, b.lines = nil, nil
		var err error
		if b.send != nil {
			err = b.send(rows)
		} else {
			c.rowsIn += int64(len(rows))
			err = c.flushLocal(b, rows, lines)
		}
		if err != nil {
			return err
		}
	}
	c.buffers.rows, c.buffers.bytes = 0, 0
	for len(c.buffers.list) > maxPartitionBuffers {
		first := c.buffers.list[0]
		c.buffers.list = slices.Delete(c.buffers.list, 0, 1)
		if first.tbl == current {
			c.buffers.list = append(c.buffers.list, first)
		}
	}
	return nil
}

// flushLocal is CopyMultiInsertBufferFlush for a table of this server: all rows
// go to the heap, and then each gets its index entries and events.
func (c *CopyFromExecutor) flushLocal(b *copyBuffer, rows []Row, lines []int64) error {
	saved := c.at
	c.at.line = nil
	defer func() { c.at = saved }()
	rel, cols := b.bulk.rel, b.tbl.Columns
	prepared := make([]preparedHeapTuple, len(rows))
	defer c.frozenWrites()()
	for i, row := range rows {
		var err error
		if prepared[i], err = prepareHeapTuple(c.ctx, rel, cols, row); err != nil {
			return c.ctx.withErrContext(err)
		}
	}
	places, err := heapMultiInsert(c.ctx, rel, prepared, b.bulk)
	c.ctx.insertFrozen = false // the index entries and AFTER ROW events below are not the COPY's rows
	if err != nil {
		return c.ctx.withErrContext(err)
	}
	recordRelInsert(c.ctx, tableOIDFromCatalog(b.tbl), int64(len(rows)))
	if !c.followsRows(b.tbl) {
		return nil
	}
	for i, row := range rows {
		c.at.lineNo = lines[i]
		err := checkUniqueIndexesForInsert(c.ctx, b.tbl, cols, row, c.plan.Pos())
		if err == nil {
			err = c.finishRow(b.tbl, row, places[i])
		}
		if err != nil {
			return c.ctx.withErrContext(err)
		}
	}
	return nil
}

// followsRows reports whether a row stored in tbl has index entries, triggers or
// foreign keys.
func (c *CopyFromExecutor) followsRows(tbl *catalog.Table) bool {
	return len(tbl.Triggers) > 0 || len(tbl.ForeignKeys) > 0 || len(c.plan.Table.ForeignKeys) > 0 || tbl.PartitionParentOID != 0 ||
		len(c.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(c.ctx.CurrentDatabaseOid))) > 0
}

// finishRow makes the index entries of row, which is stored in tbl at ptr, and
// queues its AFTER ROW events. They fire when all rows are there (endStatement).
func (c *CopyFromExecutor) finishRow(tbl *catalog.Table, row Row, ptr storage.ItemPointer) error {
	if err := ssiRecordIndexInserts(c.ctx, tbl, row); err != nil {
		return err
	}
	if err := maintainUniqueIndexesForInsert(c.ctx, tbl, tbl.Columns, row, ptr); err != nil {
		return err
	}
	defer c.inOwnQuery()()
	target := c.plan.Table
	inTarget := row
	if tbl != target {
		inTarget = remapRowForPartition(tbl.Columns, target.Columns, row)
	}
	if err := c.capture.add(c.ctx, "insert", tbl, nil, row); err != nil {
		return err
	}
	return queueAfterRowEvent(c.ctx, tbl, "insert", nil, row, nil, fkCheckOf(c.ctx, target, tbl, ptr, nil, inTarget, target.ForeignKeys))
}

// storeRow stores one row at once (CIM_SINGLE).
func (c *CopyFromExecutor) storeRow(tbl *catalog.Table, row Row) error {
	if err := checkUniqueIndexesForInsert(c.ctx, tbl, tbl.Columns, row, c.plan.Pos()); err != nil {
		return err
	}
	rel := c.ctx.Catalog.RelFileNode(tbl)
	if c.bulk == nil || c.bulk.rel != rel {
		c.bulk = newBulkInsertState(rel)
	}
	c.ctx.bulkInsert = c.bulk
	restore := c.frozenWrites()
	ptr, err := writeHeapRowReturning(c.ctx, rel, tbl.Columns, row)
	restore()
	c.ctx.bulkInsert = nil
	if err != nil {
		return err
	}
	if err := ssiRecordTupleInsert(c.ctx, rel, ptr.Block); err != nil {
		return err
	}
	recordRelInsert(c.ctx, tableOIDFromCatalog(tbl), 1)
	c.rowsIn++
	return c.finishRow(tbl, row, ptr)
}

// frozenWrites sets TABLE_INSERT_FROZEN for the heap writes of a COPY FREEZE
// (CopyFrom: ti_options |= TABLE_INSERT_FROZEN) and returns what clears it.
func (c *CopyFromExecutor) frozenWrites() func() {
	if !optimizer.CopyFreeze(c.plan.Options) {
		return func() {}
	}
	c.ctx.insertFrozen = true
	return func() { c.ctx.insertFrozen = false }
}
