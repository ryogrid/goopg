package executor

import (
	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// tuple_update_status.go says what a command that wants to change a row finds
// there: HeapTupleSatisfiesUpdate (heapam_visibility.c), and the wait and the
// way to the newest version around it (heap_update, heap_delete and
// heapam_tuple_lock). It never decides what to do about the answer: UPDATE,
// DELETE, MERGE and ON CONFLICT differ in that (nodeModifyTable.c).

// tmResult is TM_Result.
type tmResult uint8

const (
	tmOK            tmResult = iota
	tmInvisible              // written by this command, or a later one
	tmSelfModified           // changed by this command, or a later one
	tmUpdated                // updated by another transaction
	tmDeleted                // deleted by another transaction
	tmBeingModified          // the transaction that changes it is still open
)

// tmFailure is TM_FailureData. xmax is the transaction that changed the row,
// never a MultiXactId.
type tmFailure struct {
	xmax storage.TransactionID
	cmax storage.CommandId   // for tmSelfModified
	ctid storage.ItemPointer // the next version, for tmUpdated
	// moved says that the next version is in another partition.
	moved bool
}

// heapTupleUpdateStatus is HeapTupleSatisfiesUpdate for the tuple h at self,
// except that row locks count as tmOK: only some of them are in the way of an
// update (conflictingRowLockHolders).
//
// It asks the transaction manager, not the snapshot: a transaction that began
// after the snapshot was taken is in none of the snapshot's lists.
func (c *Context) heapTupleUpdateStatus(h *storage.HeapTupleHeader, self storage.ItemPointer) (tmResult, tmFailure) {
	xmaxUnset := h.Xmax == storage.InvalidTransactionID || h.Infomask&storage.HeapXmaxInvalid != 0
	if xmaxUnset || storage.IsHeapTupleLockOnly(h.Infomask) {
		if c.isOwnXID(h.Xmin) && transam.GetCmin(*h, c.comboStore()) >= c.outputCommandID() {
			return tmInvisible, tmFailure{}
		}
		return tmOK, tmFailure{}
	}
	f := tmFailure{xmax: h.Xmax, ctid: h.CTID}
	if storage.IsHeapTupleXmaxMulti(h.Infomask) {
		if f.xmax = multixactUpdaterXID(c.MultiXact, h.Xmax); f.xmax == storage.InvalidTransactionID {
			return tmOK, tmFailure{}
		}
	}
	if c.isOwnXID(f.xmax) {
		f.cmax = transam.GetCmax(*h, c.comboStore())
		if f.cmax < c.outputCommandID() {
			return tmInvisible, f
		}
		return tmSelfModified, f
	}
	switch c.xidStatus(f.xmax) {
	case transam.XidVisInProgress:
		return tmBeingModified, f
	case transam.XidVisAborted:
		return tmOK, tmFailure{}
	}
	f.moved = storage.IsMovedToAnotherPartition(h.CTID)
	if !f.moved && isChainTailCTID(h.CTID, self.Block, self.Offset) {
		return tmDeleted, f
	}
	return tmUpdated, f
}

// xidStatus says whether another transaction is open, committed or rolled back.
func (c *Context) xidStatus(xid storage.TransactionID) transam.XidVisibilityStatus {
	if c.TxnMgr == nil {
		switch {
		case c.Snap.HasAborted(xid):
			return transam.XidVisAborted
		case c.Snap.HasInProgress(xid):
			return transam.XidVisInProgress
		}
		return transam.XidVisCommitted
	}
	// In this order, as TransactionIdIsInProgress comes before
	// TransactionIdDidCommit: the transaction may end in between.
	if c.TxnMgr.IsXIDActive(xid) {
		return transam.XidVisInProgress
	}
	if c.TxnMgr.HasAbortedXID(xid) || c.TxnMgr.IsAborted(xid) {
		return transam.XidVisAborted
	}
	return transam.XidVisCommitted
}

// rowTarget is a row that a command is about to change.
type rowTarget struct {
	ctx  *Context
	rel  storage.RelFileNode
	cols []catalog.Column
	ptr  storage.ItemPointer // the version that is changed
	// req is the lock that the change needs.
	req multixact.Status
	// follow makes settle go to the newest version in REPEATABLE READ too.
	follow bool
	// deletes and locks are set if the change is no update.
	deletes, locks bool
	// external are the values out of line of the version that was marked as deleted.
	external []varatt.Pointer
}

// waitingFor says for what settle waits, at a version whose state is st. prior is the
// transaction that made it if it is not the first.
func (t *rowTarget) waitingFor(prior storage.TransactionID, st tmResult) *lockWait {
	format := waitUpdate
	switch {
	case prior != storage.InvalidTransactionID && st == tmBeingModified:
		format = waitFetchUpdated // EvalPlanQualFetch
	case prior != storage.InvalidTransactionID || t.locks:
		format = waitLock
	case t.deletes:
		format = waitDelete
	}
	return &lockWait{format: format, ptr: t.ptr, rel: t.rel}
}

// pin returns the row's page, locked, if the row can be changed now. It returns
// nil if the row has to be settled first.
func (t *rowTarget) pin() (*storage.Slot, storage.HeapTuple, error) {
	s, err := t.ctx.Pool.Pin(storage.BufferTag{Rel: t.rel, Block: t.ptr.Block})
	if err != nil {
		return nil, storage.HeapTuple{}, err
	}
	s.Lock()
	tup, gerr := storage.PageGetHeapTuple(s.Page(), t.ptr.Offset)
	if gerr == nil {
		st, _ := t.ctx.heapTupleUpdateStatus(&tup.Header, t.ptr)
		if st == tmOK && len(conflictingRowLockHolders(t.ctx, tup.Header, t.req)) == 0 {
			return s, tup, nil
		}
	}
	s.Unlock()
	t.ctx.Pool.Unpin(s)
	return nil, storage.HeapTuple{}, nil
}

// settle waits until no other transaction is changing the row, and goes to its
// newest version, as heapam_tuple_lock with TUPLE_LOCK_FLAG_FIND_LAST_VERSION.
// The answer is
//   - tmOK, with the row if t.ptr is another version than before: the caller
//     has to look at its conditions again;
//   - tmDeleted, tmSelfModified or tmInvisible.
//
// In REPEATABLE READ and up it is an error if another transaction changed the
// row. The snapshot stays what it is: subqueries are evaluated with it also when
// the conditions are evaluated again (EvalPlanQual).
func (t *rowTarget) settle() (tmResult, tmFailure, Row, error) {
	ctx := t.ctx
	prior := storage.InvalidTransactionID // the transaction that wrote t.ptr, if it was followed to
	tagged := false
	for {
		if ctx.Ctx != nil && ctx.Ctx.Err() != nil {
			return 0, tmFailure{}, nil, statementCanceled(ctx.Ctx.Err())
		}
		ctx.releaseTupleLock(t.rel, t.ptr)
		s, err := ctx.Pool.Pin(storage.BufferTag{Rel: t.rel, Block: t.ptr.Block})
		if err != nil {
			return 0, tmFailure{}, nil, err
		}
		s.RLock()
		tup, gerr := storage.PageGetHeapTuple(s.Page(), t.ptr.Offset)
		var st tmResult
		var f tmFailure
		if gerr == nil {
			// With the page locked: an updater writes t_ctid after xmax, and must not
			// do that and commit in between. The row would look deleted.
			st, f = ctx.heapTupleUpdateStatus(&tup.Header, t.ptr)
		}
		s.RUnlock()
		ctx.Pool.Unpin(s)
		// An empty line pointer, or another row in it: the row was deleted and
		// vacuumed away.
		if gerr != nil || prior != storage.InvalidTransactionID && tup.Header.Xmin != prior {
			return tmDeleted, tmFailure{}, nil, nil
		}
		var wait []storage.TransactionID
		switch st {
		case tmOK:
			if wait = conflictingRowLockHolders(ctx, tup.Header, t.req); len(wait) > 0 {
				break
			}
			if prior == storage.InvalidTransactionID {
				return tmOK, f, nil, nil
			}
			row, derr := ctx.decodeHeapTuple(t.cols, tup)
			return tmOK, f, row, derr
		case tmBeingModified:
			wait = []storage.TransactionID{f.xmax}
		case tmUpdated, tmDeleted:
			if ctx.Tx.Isolation != transam.IsolationReadCommitted && !(t.follow && (st == tmUpdated || prior != storage.InvalidTransactionID)) {
				what := "update"
				if st == tmDeleted {
					what = "delete"
				}
				return 0, f, nil, &ExecError{Code: "40001",
					Message: "could not serialize access due to concurrent " + what}
			}
			if st == tmDeleted {
				return st, f, nil, nil
			}
			if f.moved {
				return 0, f, nil, errMovedToAnotherPartition(0)
			}
			prior, t.ptr, tagged = f.xmax, f.ctid, false
			continue
		default:
			if prior == storage.InvalidTransactionID {
				return st, f, nil, nil
			}
			// Behind the version of another transaction are those that this one
			// made: the last one counts, not the first that this command changed.
			if f.xmax == storage.InvalidTransactionID {
				return tmSelfModified, tmFailure{xmax: prior, cmax: transam.GetCmin(tup.Header, ctx.comboStore())}, nil, nil
			}
			if storage.IsMovedToAnotherPartition(f.ctid) {
				return 0, f, nil, errMovedToAnotherPartition(0)
			}
			if isChainTailCTID(f.ctid, t.ptr.Block, t.ptr.Offset) {
				return tmDeleted, f, nil, nil
			}
			prior, t.ptr, tagged = f.xmax, f.ctid, false
			continue
		}
		// The tuple lock makes those that wait for the row get it in the order
		// they came (heap_acquire_tuplock). Not if this transaction has a lock on
		// the row itself: the one before may be waiting for that.
		if !tagged && !selfRowLockMember(ctx, tup.Header) {
			if err := ctx.acquireTupleLock(t.rel, t.ptr, tupleLockHwMode(t.req)); err != nil {
				return 0, f, nil, err
			}
			tagged = true
		}
		if wfgDebug {
			wfgNoteTarget(ctx.Tx.XID, t.rel, t.ptr.Block, t.ptr.Offset, tup.Header)
		}
		for _, xid := range wait {
			if err := waitForXact(ctx, xid, t.waitingFor(prior, st)); err != nil {
				return 0, f, nil, err
			}
		}
	}
}

// lock is settle that also locks the version it finds, for a BEFORE ROW trigger:
// what the trigger sees must be what is changed after it (GetTupleForTrigger).
func (t *rowTarget) lock() (tmResult, tmFailure, Row, error) {
	var latest Row
	defer func(locks bool) { t.locks = locks }(t.locks)
	t.locks = true
	for {
		st, f, row, err := t.settle()
		if err != nil || st != tmOK {
			return st, f, nil, err
		}
		if row != nil {
			latest = row
		}
		if t.ctx.TxnMgr == nil {
			return st, f, latest, nil
		}
		s, tup, err := t.pin()
		if err != nil {
			return st, f, nil, err
		}
		if s == nil {
			continue
		}
		o := &lockRowsOp{ctx: t.ctx, lockStrength: storage.HeapXmaxExclLock, lockKeysUpdated: t.req == multixact.StatusUpdate}
		err = o.stampOwnLock(s, t.rel, t.ptr, tup.Header)
		s.Unlock()
		t.ctx.Pool.Unpin(s)
		return st, f, latest, err
	}
}

// found is what UPDATE and DELETE make of the answer of settle or lock: gone says
// that there is nothing to do for the row. verb is for the message.
//
// If the command itself has changed the row already, which a join with several
// rows for one target row or a WITH query can do, nothing is done. A change by a
// later command (a trigger, or a function in the query) can neither be undone nor
// ignored.
func (t *rowTarget) found(st tmResult, f tmFailure, verb string) (gone bool, err error) {
	switch st {
	case tmDeleted:
		return true, nil
	case tmSelfModified:
		if f.cmax != t.ctx.outputCommandID() {
			return true, errTupleAlreadyModified(verb)
		}
		return true, nil
	case tmInvisible:
		return true, t.invisible(map[string]string{"updated": "update", "deleted": "delete"}[verb])
	}
	return false, nil
}

func (t *rowTarget) invisible(what string) error {
	return &ExecError{Code: "55000", Message: "attempted to " + what + " invisible tuple"}
}

// waitForXact waits for the end of a transaction (XactLockTableWait). The error
// is that this one is waited for too, directly or not, or the end of the
// statement. at says what for, if not nil.
func waitForXact(ctx *Context, xid storage.TransactionID, at *lockWait) *ExecError {
	err := awaitXact(ctx, xid)
	if err == nil || at == nil {
		return err
	}
	return ctx.inErrContext(at, func() error { return err }).(*ExecError)
}

func awaitXact(ctx *Context, xid storage.TransactionID) *ExecError {
	if ctx.TxnMgr == nil {
		return nil
	}
	if ctx.Tx.XID != storage.InvalidTransactionID {
		if wfgDebug && ctx.Activity != nil {
			wfgDebugActivity.CompareAndSwap(nil, ctx.Activity)
		}
		// The transactions are the nodes of the graph, not their parts.
		defer ctx.noteLockWaiter(ctx.Tx.XID)()
		if registerWFGAndCheckCycle(ctx.Tx.XID, ctx.TxnMgr.TopLevelXid(xid)) {
			return errDeadlock()
		}
		defer deregisterWFG(ctx.Tx.XID)
	}
	if werr := ctx.TxnMgr.WaitForXID(ctx.Ctx, xid); werr != nil {
		return statementCanceled(werr)
	}
	if ctx.afterTrigQuery != nil {
		ctx.afterTrigQuery.waited = true
	}
	return nil
}

func errDeadlock() *ExecError {
	return &ExecError{Code: "40P01", Message: "deadlock detected", Hint: "See server log for query details."}
}

// stampCmax writes the command id of a change into the old version, whose header
// was hdr before it. A version that this transaction inserted keeps the command
// that inserted it (HeapTupleHeaderAdjustCmax).
func stampCmax(ctx *Context, page storage.Page, slot uint16, hdr storage.HeapTupleHeader) error {
	cid := ctx.outputCommandID()
	if ctx.isOwnXID(hdr.Xmin) {
		transam.AdjustCmax(&hdr, cid, ctx.comboStore())
		return storage.PageSetHeapTupleCmax(page, slot, hdr.GetRawCommandId(), storage.IsHeapComboCID(hdr.Infomask))
	}
	return storage.PageSetHeapTupleCmax(page, slot, cid, false)
}

// setTupleDeleted marks a version, whose header is hdr, as deleted by xmax in
// this command. Without the command id the field keeps the one of the command
// that inserted the version, and this transaction goes on seeing the row if
// that one is not lower than its own.
func setTupleDeleted(ctx *Context, page storage.Page, slot uint16, hdr storage.HeapTupleHeader, xmax storage.TransactionID) error {
	if err := storage.PageSetHeapTupleXmax(page, slot, xmax); err != nil {
		return err
	}
	return stampCmax(ctx, page, slot, hdr)
}
