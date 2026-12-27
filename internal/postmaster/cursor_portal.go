package postmaster

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// cursorPortal is the open executor state of a DECLAREd cursor — PG's
// Portal between PortalStart (DECLARE) and PortalDrop (CLOSE / end of
// transaction). The first FETCH opens the plan, it stays open and each FETCH pulls only the rows it
// needs (PortalRunFetch), so the cursor's scan state — its snapshot, its
// position, the spill files of its tuplestores — lives as long as the cursor,
// as in PG. Rows already pulled are kept in cursorEntry.Rows (the portal's
// tuplestore), which is what backward FETCH and WHERE CURRENT OF read.
// M0149-0031b.
type cursorPortal struct {
	op   executor.Operator
	ectx *executor.Context
	mctx *mmgr.Context
	// cancel ends the context the plan was opened under; nil until it is open.
	cancel context.CancelFunc
}

// open opens the plan for the statement that needs the first row. An operator
// here reads the whole input of a hash table, a sort or an aggregate when it is
// opened, which ExecProcNode does. At the DECLARE that would also keep the
// shards of a postgres_fdw coordinator from working at the same time: it waits
// for each DECLARE, and only the FETCH is asynchronous.
func (p *cursorPortal) open(stmt context.Context) error {
	// The portal outlives the statement, whose context is cancelled when it
	// ends; an operator that keeps the context it was opened with keeps the
	// portal's instead. Until the plan is open a cancel or a timeout of the
	// statement ends the portal's context too.
	c := newPortalOpenContext()
	p.ectx.Ctx, p.cancel = c, c.cancel
	opened := c.follow(stmt)
	defer opened()
	return p.op.Open(p.ectx)
}

// newCursorContext derives the cursor's executor context from the DECLARE
// statement's. It is a copy, so the statements that follow in the same
// transaction — which refresh their snapshot, command counter and query
// cancellation per statement — do not change what the cursor sees: the
// cursor keeps the DECLARE-time snapshot, as a portal keeps its own. Per-
// statement resources the portal must own instead of the DECLARE statement
// (spill files, sublink plans, the memory context) start fresh here and are
// released by close.
func newCursorContext(stmt *executor.Context, mctx *mmgr.Context) *executor.Context {
	c := executor.NewPortalContext(stmt)
	c.Mctx = mctx
	return c
}

// portalOpenContext is the context a cursor's plan is opened with. Err gives the
// reason of the statement that ended it, which tells a timeout from a cancel.
type portalOpenContext struct {
	context.Context
	cancel context.CancelFunc
	reason atomic.Pointer[error]
}

func newPortalOpenContext() *portalOpenContext {
	c := &portalOpenContext{}
	c.Context, c.cancel = context.WithCancel(context.Background())
	return c
}

func (c *portalOpenContext) Err() error {
	if err := c.Context.Err(); err == nil {
		return nil
	} else if r := c.reason.Load(); r != nil {
		return *r
	} else {
		return err
	}
}

// follow ends c together with stmt, until the returned function is called.
func (c *portalOpenContext) follow(stmt context.Context) (stop func() bool) {
	if stmt == nil {
		return func() bool { return true }
	}
	return context.AfterFunc(stmt, func() {
		err := stmt.Err()
		c.reason.Store(&err)
		c.cancel()
	})
}

// close is PortalDrop: the plan, its sublink plans, its spill files and its
// memory go. In an abort the plan is not shut down in order (AtAbort_Portals):
// a plan that sees its context cancelled leaves its foreign cursors to the
// remote transaction's end.
//
// The error is that of a foreign scan's end, or of the triggers of a statement that
// changes rows.
func (p *cursorPortal) close(abort bool) error {
	if p == nil {
		return nil
	}
	ctx := p.ectx.Ctx // that of the last FETCH, which is over
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	if abort {
		cancel()
	}
	p.ectx.Ctx = ctx
	var err error
	if p.cancel != nil {
		err = p.op.Close()
	}
	p.ectx.EndForeignScans()
	if serr := p.ectx.CloseSubPlans(); err == nil {
		err = serr
	}
	p.ectx.ReleaseSpillFiles()
	if p.mctx != nil {
		p.mctx.Release()
	}
	if p.cancel != nil {
		p.cancel()
	}
	return err
}

// fillCursor pulls rows from the cursor's portal until it holds want rows
// (want < 0: all of them), under ctx — the FETCH statement's context, so
// cancelling the FETCH cancels the pull. The portal is closed once its plan
// is exhausted or fails.
//
// Notices and warnings the pull raises go to stmt, the FETCH statement's
// context, so they reach the client with the FETCH (nil: discarded).
func fillCursor(ctx context.Context, stmt *executor.Context, cur *cursorEntry, want int) error {
	p := cur.portal
	if p == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if cur.whole && want != 0 {
		want = -1
	}
	p.ectx.CalledFrom(stmt)
	defer forwardPortalNotices(p.ectx, stmt)
	unique := p.ectx.QueuedUniqueChecks()
	if p.cancel == nil && (want < 0 || cur.pulled() < want) {
		if err := p.open(ctx); err != nil {
			p.close(true)
			cur.portal = nil
			return err
		}
	}
	p.ectx.Ctx = ctx
	for want < 0 || cur.pulled() < want {
		slot, err := p.op.Next()
		if err == executor.EOF {
			err := p.close(false)
			cur.portal = nil
			if err == nil && cur.whole {
				err = p.ectx.CheckQueuedUnique(unique)
			}
			return err
		}
		if err != nil {
			p.close(true)
			cur.portal = nil
			return err
		}
		appendCursorRow(cur, slot)
	}
	return nil
}

// forwardPortalNotices moves the notices a portal pull raised to the
// statement that ran it.
func forwardPortalNotices(portal, stmt *executor.Context) {
	if stmt != nil {
		stmt.Notices = append(stmt.Notices, portal.Notices...)
		stmt.NoticesWithDetail = append(stmt.NoticesWithDetail, portal.NoticesWithDetail...)
		stmt.Warnings = append(stmt.Warnings, portal.Warnings...)
	}
	portal.Notices, portal.NoticesWithDetail, portal.Warnings = nil, nil, nil
}

// appendCursorRow adds one row to the cursor's buffer.
func appendCursorRow(cur *cursorEntry, slot executor.TupleSlot) {
	if slot == nil {
		return
	}
	cur.Rows = append(cur.Rows, slot.Materialize().Row())
	cur.madeOf = append(cur.madeOf, cur.tables.Rows())
}

// cursorPosition is executor.Context.Cursor for a connection.
func (c *connTxState) cursorPosition(name string) (*executor.CursorPosition, error) {
	cur, ok := c.cursorLookup(name)
	if !ok {
		return nil, nil
	}
	if cur.held {
		return nil, &executor.ExecError{Code: "24000", Message: fmt.Sprintf("cursor \"%s\" is held from a previous transaction", name)}
	}
	at := &executor.CursorPosition{Tables: cur.tables, OnRow: cur.Pos > 0 && !cur.AtEnd}
	if at.OnRow {
		at.Rows = cur.madeOf[cur.Pos-1-cur.dropped]
	}
	return at, nil
}

// fetch is DoPortalRunFetch. n is the number for the command tag, which MOVE has
// too; MOVE has no use for the rows.
func (cur *cursorEntry) fetch(ctx context.Context, stmt *executor.Context, f *parser.FetchStmt) (rows []executor.Row, n int, err error) {
	if cur.failed {
		return nil, 0, &executor.ExecError{Code: "55000", Message: fmt.Sprintf("portal \"%s\" cannot be run", f.CursorName)}
	}
	defer func() { cur.failed = err != nil }() // MarkPortalFailed
	if stmt.Ctx != nil {
		ctx = stmt.Ctx // with the timeouts of the statement
	}
	run := func(forward bool, count int64) error {
		rows, err = cur.run(ctx, stmt, forward, count)
		return err
	}
	direction, count := f.Direction, f.Count
	switch {
	case direction == parser.FetchAbsolute && count > 0:
		// Without a step back if the row is ahead of the current one.
		if pos := cur.steps(); count > pos {
			count -= pos
		} else if err = cur.rewind(); err != nil {
			return nil, 0, err
		}
		direction = parser.FetchRelative
	case direction == parser.FetchAbsolute && count < 0:
		if err := run(true, parser.FetchAll); err != nil {
			return nil, 0, err
		}
		direction = parser.FetchRelative
	case direction == parser.FetchAbsolute:
		return nil, 0, cur.rewind()
	case direction == parser.FetchBackward && count != parser.FetchAll:
		direction, count = parser.FetchForward, -count
	}
	if direction == parser.FetchRelative && count != 0 {
		if skip := max(count, -count) - 1; skip > 0 {
			if err := run(count > 0, skip); err != nil {
				return nil, 0, err
			}
		}
		err = run(count > 0, 1)
		return rows, len(rows), err
	}
	switch {
	case direction == parser.FetchBackward && f.Move: // all
		n = cur.Pos
		if n > 0 && !cur.AtEnd {
			n--
		}
		return nil, n, cur.rewind()
	case direction == parser.FetchBackward:
		err = run(false, count)
	case count < 0:
		err = run(false, -count)
	case count > 0:
		err = run(true, count)
	case cur.Pos > 0 && !cur.AtEnd: // the current row again
		if !f.Move {
			err = cur.stepBack()
		}
		rows = cur.Rows[cur.Pos-1-cur.dropped : cur.Pos-cur.dropped]
	}
	if err != nil {
		return nil, 0, err
	}
	return rows, len(rows), nil
}

// pulled is the number of rows that the plan has returned.
func (cur *cursorEntry) pulled() int { return cur.dropped + len(cur.Rows) }

// cursorKeepRows is how far a cursor goes before it gives rows back that it can
// be sent back to: until then going back does not cost a second run.
const cursorKeepRows = 10000

// dropPassed gives the rows before the current one back, if the cursor cannot
// go back to them or can read them again. Otherwise a cursor would hold the whole
// result, and those of postgres_fdw read whole tables.
func (cur *cursorEntry) dropPassed() {
	n := cur.Pos - 1 - cur.dropped
	if n <= 0 || cur.held || cur.options&parser.CursorNoScroll == 0 && (cur.again == nil || cur.keep || cur.Pos < cursorKeepRows) {
		return
	}
	clear(cur.Rows[:n])
	clear(cur.madeOf[:n])
	cur.Rows, cur.madeOf = cur.Rows[n:], cur.madeOf[n:]
	cur.dropped += n
}

// recall runs the plan again up to row n, after which the cursor keeps its rows.
// For n = 0, the cursor starts again and nothing is known of its next steps.
func (cur *cursorEntry) recall(ctx context.Context, n int) error {
	if err := closeCursorPortals([]*cursorEntry{cur}, false); err != nil {
		return err
	}
	cur.Rows, cur.madeOf, cur.dropped = nil, nil, 0
	if err := cur.again(); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	cur.keep = true
	if err := fillCursor(ctx, nil, cur, n); err != nil {
		return err
	}
	if cur.pulled() < n { // the table was truncated or rewritten by this transaction
		return &executor.ExecError{Code: "55000", Message: "the rows of the cursor cannot be read again"}
	}
	return nil
}

// steps is the number of rows that a forward fetch has passed, with the end as one.
func (cur *cursorEntry) steps() int64 {
	if cur.AtEnd {
		return int64(cur.Pos) + 1
	}
	return int64(cur.Pos)
}

// run is PortalRunSelect, for a count above 0. It returns the rows it passes.
func (cur *cursorEntry) run(ctx context.Context, stmt *executor.Context, forward bool, count int64) (rows []executor.Row, err error) {
	if forward {
		if cur.AtEnd {
			return nil, nil
		}
		if cur.Pos < cur.dropped {
			if err := cur.recall(ctx, cur.Pos); err != nil {
				return nil, err
			}
		}
		cur.dropPassed()
		want := -1
		if count < math.MaxInt-int64(cur.Pos) {
			want = cur.Pos + int(count)
		}
		if err := fillCursor(ctx, stmt, cur, want); err != nil {
			return nil, err
		}
		rows = cur.Rows[cur.Pos-cur.dropped:]
		if int64(len(rows)) > count {
			rows = rows[:count]
		}
		cur.Pos += len(rows)
		cur.AtEnd = int64(len(rows)) < count
		return rows, nil
	}
	if err := cur.stepBack(); err != nil {
		return nil, err
	}
	if cur.dropped > 0 {
		if err := cur.recall(ctx, cur.Pos); err != nil {
			return nil, err
		}
	}
	at := cur.steps()
	for at > 1 && int64(len(rows)) < count {
		at--
		rows = append(rows, cur.Rows[at-1])
	}
	if int64(len(rows)) < count {
		at = 0
	}
	cur.Pos, cur.AtEnd = int(at), cur.AtEnd && cur.Pos == 0
	return rows, nil
}

// rewind is DoPortalRewind.
func (cur *cursorEntry) rewind() error {
	if cur.Pos > 0 || cur.AtEnd {
		if err := cur.stepBack(); err != nil {
			return err
		}
	}
	cur.Pos, cur.AtEnd = 0, false
	return nil
}

// stepBack refuses to go back in a cursor with NO SCROLL.
func (cur *cursorEntry) stepBack() error {
	if cur.options&parser.CursorNoScroll == 0 {
		return nil
	}
	return &executor.ExecError{Code: "55000", Message: "cursor can only scan forward", Hint: "Declare it with SCROLL option to enable backward scan."}
}

// cursorRows are the rows of pg_cursors.
func (c *connTxState) cursorRows() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var rows [][]string
	for name, cur := range c.Cursors {
		has := func(o parser.CursorOptions) string { return strconv.FormatBool(cur.options&o != 0) }
		rows = append(rows, []string{name, cur.SQL, has(parser.CursorHold), has(parser.CursorBinary), has(parser.CursorScroll),
			cur.declared.UTC().Format("2006-01-02 15:04:05.999999+00")})
	}
	slices.SortFunc(rows, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	return rows
}

// cursorUses says whether an open cursor reads the table. A cursor that is held has
// its rows, one that has given all of them still counts.
func (c *connTxState) cursorUses(oid uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cur := range c.Cursors {
		if !cur.held && slices.ContainsFunc(cur.uses, func(u executor.TableUse) bool { return u.OID == oid }) {
			return true
		}
	}
	return false
}

// closeCursorPortals drops the portals of the given cursors.
func closeCursorPortals(entries []*cursorEntry, abort bool) (err error) {
	for _, e := range entries {
		if e.forget != nil {
			e.forget()
		}
		if e.portal != nil {
			// After an error the transaction aborts.
			err = cmp.Or(err, e.portal.close(abort || err != nil))
			e.portal = nil
		}
	}
	return err
}
