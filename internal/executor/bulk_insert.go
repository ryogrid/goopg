package executor

import (
	"errors"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// M0146-0009h — COPY FROM's bulk insert state and multi-insert page plan.
//
// PG's COPY keeps one BulkInsertState per target relation for the whole
// statement (copyfrom.c CopyMultiInsertBufferInit / GetBulkInsertState) and
// inserts through it. With a bistate, RelationGetBufferForTuple (hio.c) looks
// for room on the page it used last (current_buf), then on the pages the last
// bulk extension left unused (next_free .. last_free), then in the FSM, and
// only then extends — and RelationAddBlocks extends by the pages the caller
// asked for, raised to everything this bistate has extended by so far and
// capped at 64. The pages of the last extension that the load never reaches
// stay empty at the end of the relation, so a loaded PG table counts more
// relpages than it has data pages (TPC-DS SF0.25 `item`: 1238 + 46).
//
// The pages a multi-insert asks for are heap_multi_insert's estimate of what
// the rest of its batch needs (heap_multi_insert_pages), which is why COPY's
// flush prepares the whole batch before placing any of it.

// maxBuffersToExtendBy is hio.c's MAX_BUFFERS_TO_EXTEND_BY.
const maxBuffersToExtendBy = 64

// itemIDSize is sizeof(ItemIdData), one line pointer.
const itemIDSize = 4

type bulkInsertState struct {
	rel storage.RelFileNode

	// current_buf: the page the last tuple went to.
	cur     storage.BlockNumber
	haveCur bool
	// next_free / last_free: pages of the last bulk extension not used yet.
	nextFree, lastFree storage.BlockNumber
	haveFree           bool
	// already_extended_by: every page this state has extended the relation by.
	alreadyExtendedBy int
}

func newBulkInsertState(rel storage.RelFileNode) *bulkInsertState {
	return &bulkInsertState{rel: rel}
}

// heapPagePlan is npages and npages_used of heap_multi_insert.
type heapPagePlan struct{ pages, used int }

// next returns for how many pages the rest of a batch asks. onEmpty says that
// the last page was empty before the batch came to it.
func (p *heapPagePlan) next(rest []preparedHeapTuple, saveFree int, onEmpty bool) int {
	if !onEmpty {
		p.pages, p.used = heapMultiInsertPages(rest, saveFree), 0
	} else {
		p.used++
	}
	// The plan can run out: other sessions put tuples on the pages that were
	// found empty.
	return max(p.pages-p.used, 1)
}

// heapMultiInsertPages is heap_multi_insert_pages (heapam.c): the pages the
// tuples need when packed in order, each page holding what fits after the
// fillfactor reserve.
func heapMultiInsertPages(tuples []preparedHeapTuple, saveFree int) int {
	pageAvail := storage.BlockSize - storage.SizeOfPageHeaderData - saveFree
	npages := 1
	for _, t := range tuples {
		tupSz := itemIDSize + maxAlign(len(t.bytes))
		if pageAvail < tupSz {
			npages++
			pageAvail = storage.BlockSize - storage.SizeOfPageHeaderData - saveFree
		}
		pageAvail -= tupSz
	}
	return npages
}

// heapMultiInsert is heap_multi_insert: it adds the tuples in order, locks each
// page once and writes one record for all that go to it. It returns their places.
func heapMultiInsert(ctx *Context, rel storage.RelFileNode, tuples []preparedHeapTuple, bs *bulkInsertState) ([]storage.ItemPointer, error) {
	ff := ctx.heapFillfactor(rel)
	if ff <= 0 {
		ff = storage.HeapDefaultFillfactor
	}
	saveFree := storage.BlockSize * (100 - ff) / 100
	places := make([]storage.ItemPointer, 0, len(tuples))
	var plan heapPagePlan
	onEmpty := false
	put := func(blk storage.BlockNumber, reserve int) (bool, error) {
		n, empty, err := putHeapTuples(ctx, rel, blk, tuples[len(places):], reserve, saveFree, &places)
		onEmpty = empty
		return n > 0, err
	}
	for done := 0; done < len(tuples); done = len(places) {
		if err := checkInterrupts(ctx); err != nil {
			return nil, err
		}
		rest := tuples[done:]
		pages := plan.next(rest, saveFree, onEmpty)
		// The current page did not take the next tuple, if it has some already.
		blk, err := bs.getBuffer(ctx, storage.HeapInsertTargetFreeSpace(len(rest[0].bytes), ff), pages, put, done > 0)
		if err != nil {
			return nil, err
		}
		bs.cur, bs.haveCur = blk, true
	}
	last := storage.InvalidBlockNumber
	for _, at := range places {
		if at.Block == last {
			continue
		}
		last = at.Block
		if err := ssiRecordTupleInsert(ctx, rel, last); err != nil {
			return nil, err
		}
	}
	return places, nil
}

// putHeapTuples adds the first of tuples to blk if the page has reserve bytes
// of room, and then those that leave saveFree bytes. It appends their places,
// and returns how many there are and whether the page was empty.
func putHeapTuples(ctx *Context, rel storage.RelFileNode, blk storage.BlockNumber, tuples []preparedHeapTuple, reserve, saveFree int, places *[]storage.ItemPointer) (int, bool, error) {
	slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
	if err != nil {
		return 0, false, err
	}
	defer ctx.Pool.Unpin(slot)
	slot.Lock()
	defer slot.Unlock()
	page := slot.Page()
	if storage.IsNew(page) {
		if err := storage.InitPage(page); err != nil {
			return 0, false, err
		}
	}
	empty := int(storage.MustHeader(page).Lower()) == storage.SizeOfPageHeaderData
	// Without a record the tuples must not stay: their line pointers go away
	// with the old header.
	before := slices.Clone(page[:storage.MustHeader(page).Lower()])
	var offsets []uint16
	var added [][]byte
	var failed error
	for i, t := range tuples {
		if i > 0 {
			reserve = maxAlign(len(t.bytes)) + saveFree
		}
		if (i > 0 || reserve > 0) && storage.PageGetHeapFreeSpace(page) < reserve {
			break
		}
		at, err := storage.PageAddMarshaledTuple(page, t.bytes)
		if errors.Is(err, storage.ErrNoSpaceInPage) {
			break
		}
		if err != nil {
			failed = err // after those that are on the page are logged
			break
		}
		self := storage.ItemPointer{Block: blk, Offset: at}
		if failed = storage.PageSetHeapTupleCtid(page, at, self); failed != nil {
			copy(page, before)
			return 0, false, failed
		}
		storage.PutItemPointer(t.bytes[12:18], self)
		offsets, added = append(offsets, at), append(added, t.bytes)
		*places = append(*places, self)
	}
	if len(added) == 0 {
		if ctx.FSM != nil {
			ctx.FSM.RecordFreeSpaceForPage(rel, blk, page)
		}
		return 0, empty, failed
	}
	// heap_multi_insert: frozen rows on a page that was empty make it
	// all-visible (all_frozen_set; the record says XLH_INSERT_ALL_FROZEN_SET),
	// and frozen rows never clear the page's bits.
	allFrozenSet := ctx.insertFrozen && empty
	if allFrozenSet {
		storage.PageSetAllVisible(page)
	}
	if err := logHeapMultiInsert(ctx.Pool, slot, rel, blk, offsets, added, empty, len(added) == len(tuples)); err != nil {
		copy(page, before)
		*places = (*places)[:len(*places)-len(added)]
		return 0, empty, err
	}
	switch {
	case ctx.VM == nil:
	case allFrozenSet:
		ctx.VM.SetAllFrozen(rel, blk)
	case !ctx.insertFrozen:
		ctx.VM.ClearBlockNoWAL(rel, blk)
	}
	return len(added), empty, failed
}

// logHeapMultiInsert marks the page in slot, which the caller has locked, as
// changed by the tuples and writes their record.
func logHeapMultiInsert(pool *storage.Pool, slot *storage.Slot, rel storage.RelFileNode, blk storage.BlockNumber, offsets []uint16, tuples [][]byte, empty, last bool) error {
	log := pool.LogHeapMultiInsert()
	if log == nil {
		pool.MarkDirty(slot)
		return nil
	}
	if empty {
		return pool.MarkDirtyWillInitRecord(slot, func() (storage.LSN, error) {
			return log(rel, blk, offsets, tuples, true, last)
		})
	}
	return pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
		return log(rel, blk, offsets, tuples, false, last, image)
	})
}

// heapFreeSpaceOf is PageGetHeapFreeSpace of blk, read under its content
// lock: the pageFreeSpace RelationGetBufferForTuple hands the FSM when it
// leaves a page.
func heapFreeSpaceOf(ctx *Context, rel storage.RelFileNode, blk storage.BlockNumber) (int, error) {
	slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
	if err != nil {
		return 0, err
	}
	slot.Lock()
	free := storage.PageGetHeapFreeSpace(slot.Page())
	slot.Unlock()
	ctx.Pool.Unpin(slot)
	return free, nil
}

// recordFreeSpaceOf enters blk into the FSM.
func recordFreeSpaceOf(ctx *Context, rel storage.RelFileNode, blk storage.BlockNumber) error {
	if ctx.FSM == nil {
		return nil
	}
	slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
	if err != nil {
		return err
	}
	slot.Lock()
	ctx.FSM.RecordFreeSpaceForPage(rel, blk, slot.Page())
	slot.Unlock()
	ctx.Pool.Unpin(slot)
	return nil
}

// getBuffer is RelationGetBufferForTuple with a bistate (hio.c): the current
// page, the bulk extension's next free page, the FSM, then an extension. try
// adds the tuple to a page with reserve bytes of room. The FSM learns of what a
// page has left when it is left for another one, not before.
// skipCur skips the first try of the current page when the caller has just
// found it full.
func (bs *bulkInsertState) getBuffer(ctx *Context, targetFreeSpace, numPages int,
	try func(blk storage.BlockNumber, reserve int) (bool, error), skipCur bool) (storage.BlockNumber, error) {
	rel := bs.rel
	var target storage.BlockNumber
	have := false
	if bs.haveCur {
		target, have = bs.cur, true
	} else {
		// RelationGetTargetBlock: goopg caches no smgr_targblock, so a
		// fresh state starts from the FSM, then the last page (hio.c:576-597).
		skipCur = false
		n, err := ctx.Pool.NBlocks(rel)
		if err != nil {
			return 0, err
		}
		if blk, ok := ctx.FSM.PGGetPageWithFreeSpace(rel, targetFreeSpace, n); ok {
			target, have = blk, true
		} else if n > 0 {
			target, have = n-1, true
		}
	}
loop:
	for have {
		if !skipCur {
			ok, err := try(target, targetFreeSpace)
			if err != nil {
				return 0, err
			}
			if ok {
				return target, nil
			}
		}
		if bs.haveFree {
			// RecordPageWithFreeSpace; a try that failed has done it.
			if skipCur {
				if err := recordFreeSpaceOf(ctx, rel, target); err != nil {
					return 0, err
				}
			}
			skipCur = false
			target = bs.nextFree
			if bs.nextFree >= bs.lastFree {
				bs.haveFree = false
			} else {
				bs.nextFree++
			}
			continue
		}
		skipCur = false
		// RecordAndGetPageWithFreeSpace: the old page's FSM leaf first,
		// searched from its hint, then the whole tree (M0146-0216).
		pageFree, err := heapFreeSpaceOf(ctx, rel, target)
		if err != nil {
			return 0, err
		}
		n, err := ctx.Pool.NBlocks(rel)
		if err != nil {
			return 0, err
		}
		target, have = ctx.FSM.PGRecordAndGetPageWithFreeSpace(rel, target, pageFree, targetFreeSpace, n)
	}
	first, ok, err := bs.extend(ctx, numPages, try)
	if err != nil {
		return 0, err
	}
	if !ok {
		if err := checkFilledByOthers(ctx, rel, first); err != nil {
			return 0, err
		}
		target, have, skipCur = first, true, true
		goto loop
	}
	return first, nil
}

// extend is RelationAddBlocks with a bistate (hio.c): extend by the pages the
// caller needs, at least by as many as this state has extended by before, at
// most by 64; remember the extra pages as next_free and enter those beyond the
// caller's own need into the FSM. goopg counts no extension-lock waiters, so
// the waiter multiplier is that of a lone loader. The result false means that
// the first new page did not take the tuple.
func (bs *bulkInsertState) extend(ctx *Context, numPages int,
	try func(storage.BlockNumber, int) (bool, error)) (storage.BlockNumber, bool, error) {
	rel := bs.rel
	extendBy := max(numPages, bs.alreadyExtendedBy)
	extendBy = min(extendBy, maxBuffersToExtendBy)
	notInFSM := numPages

	unlock, _ := lockHeapExtend(rel, ctx.ProcNum)
	first, err := ctx.Pool.ExtendRelationBatchWithXID(rel, extendBy, ctx.Tx.XID)
	unlock()
	if err != nil {
		return 0, false, err
	}
	if ctx.FSM != nil {
		emptyFree := uint16(storage.BlockSize - storage.SizeOfPageHeaderData)
		for i := notInFSM; i < extendBy; i++ {
			ctx.FSM.RecordFreeSpace(rel, first+storage.BlockNumber(i), emptyFree)
		}
		// FreeSpaceMapVacuumRange(relation, first_fsm_block, last_block):
		// the range end is exclusive, so the extension's last page stays out
		// of the upper levels — and every FSM page visited restarts its
		// search hint at slot 0.
		if notInFSM < extendBy {
			ctx.FSM.PGVacuumRange(rel, first+storage.BlockNumber(notInFSM), first+storage.BlockNumber(extendBy-1))
		}
	}
	if extendBy > 1 {
		bs.nextFree, bs.lastFree, bs.haveFree = first+1, first+storage.BlockNumber(extendBy-1), true
	} else {
		bs.haveFree = false
	}
	bs.alreadyExtendedBy += extendBy
	ok, err := try(first, 0)
	if err != nil {
		return 0, false, err
	}
	return first, ok, nil
}

// copyUsesMultiInsert is CopyFrom's CIM_MULTI test (copyfrom.c): no BEFORE
// or INSTEAD OF row insert trigger and no volatile default for a column the
// COPY does not supply — such a trigger or default may query the table, and
// must see every earlier row already there. nextval does not count
// (contain_volatile_functions_not_nextval). A partitioned table must not have a
// trigger with a transition table either; the triggers of the partitions are
// looked at when a row comes to them.
func copyUsesMultiInsert(ctx *Context, tbl *catalog.Table, cols []catalog.Column, missing []bool) bool {
	if tbl == nil || tbl.PartitionMethod != "" && optimizer.CapturesNewRows(tbl, "insert") {
		return false
	}
	for _, tr := range tbl.Triggers {
		if !tr.ForEachRow || (tr.Timing != catalog.TriggerBefore && tr.Timing != catalog.TriggerInsteadOf) {
			continue
		}
		for _, ev := range tr.Events {
			if strings.EqualFold(ev, "insert") {
				return false
			}
		}
	}
	for i, m := range missing {
		if m && i < len(cols) {
			if def := optimizer.ColumnDefault(ctx.Catalog, tbl, i); def != nil && defaultExprVolatile(ctx, def) {
				return false
			}
		}
	}
	return true
}

// defaultExprVolatile reports a volatile function other than nextval in a
// column default's parse tree.
func defaultExprVolatile(ctx *Context, e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.FuncCall:
		name := strings.ToLower(x.Name.Name)
		if name != "nextval" {
			if catalog.FuncNameIsVolatile(name) {
				return true
			}
			if ctx != nil && ctx.Catalog != nil {
				if rs := routineRegistry(ctx); rs != nil {
					for _, r := range rs.LookupByName(x.Name) {
						if r.Volatile == "v" || r.Volatile == "" {
							return true
						}
					}
				}
			}
		}
		for _, a := range x.Args {
			if defaultExprVolatile(ctx, a) {
				return true
			}
		}
	case *parser.CastExpr:
		return defaultExprVolatile(ctx, x.Operand)
	case *parser.BinaryOp:
		return defaultExprVolatile(ctx, x.Left) || defaultExprVolatile(ctx, x.Right)
	case *parser.UnaryOp:
		return defaultExprVolatile(ctx, x.Operand)
	case *parser.CaseExpr:
		if x.Operand != nil && defaultExprVolatile(ctx, x.Operand) {
			return true
		}
		for _, w := range x.Whens {
			if defaultExprVolatile(ctx, w.When) || defaultExprVolatile(ctx, w.Then) {
				return true
			}
		}
		if x.Else != nil {
			return defaultExprVolatile(ctx, x.Else)
		}
	}
	return false
}
