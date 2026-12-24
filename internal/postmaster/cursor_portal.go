package postmaster

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// cursorPortal is the open executor state of a DECLAREd cursor — PG's
// Portal between PortalStart (DECLARE) and PortalDrop (CLOSE / end of
// transaction). The plan stays open and each FETCH pulls only the rows it
// needs (PortalRunFetch), so the cursor's scan state — its snapshot, its
// position, the spill files of its tuplestores — lives as long as the cursor,
// as in PG. Rows already pulled are kept in cursorEntry.Rows (the portal's
// tuplestore), which is what backward FETCH and WHERE CURRENT OF read.
// M0149-0031b.
type cursorPortal struct {
	op   executor.Operator
	ectx *executor.Context
	mctx *mmgr.Context
	// cancel ends the context the plan was opened under.
	cancel context.CancelFunc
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
func (p *cursorPortal) close(abort bool) {
	if p == nil {
		return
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
	_ = p.op.Close()
	p.ectx.CloseSubPlans()
	p.ectx.ReleaseSpillFiles()
	if p.mctx != nil {
		p.mctx.Release()
	}
	if p.cancel != nil {
		p.cancel()
	}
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
	p.ectx.Ctx = ctx
	defer forwardPortalNotices(p.ectx, stmt)
	for want < 0 || len(cur.Rows) < want {
		slot, err := p.op.Next()
		if err == executor.EOF {
			p.close(false)
			cur.portal = nil
			return nil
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
	row := slot.Materialize().Row()
	cloned := make(executor.Row, len(row))
	copy(cloned, row)
	cur.Rows = append(cur.Rows, cloned)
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
		at.Rows = cur.madeOf[cur.Pos-1]
	}
	return at, nil
}

// closeCursorPortals drops the portals of the given cursors.
func closeCursorPortals(entries []*cursorEntry, abort bool) {
	for _, e := range entries {
		if e.portal != nil {
			e.portal.close(abort)
			e.portal = nil
		}
	}
}
