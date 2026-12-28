package executor

// applyworker_parallel.go — parallel apply of streamed transactions
// (applyparallelworker.c, streaming = parallel). M0149-0063c.
//
// With streaming = parallel the leader apply worker hands each streamed
// transaction to a parallel apply worker, which applies the changes as
// their segments arrive — in its own transaction, concurrently with the
// leader's work on other transactions — and commits (or rolls back) when
// the leader forwards the stream commit (abort). The leader waits for that
// to finish before it moves on (pa_wait_for_xact_finish), so commits stay
// in the publisher's order. At most max_parallel_apply_workers_per_subscription
// workers run at once; a streamed transaction that finds none free is
// applied by the leader from its spool (TRANS_LEADER_SERIALIZE). Under
// debug_logical_replication_streaming = immediate the leader serializes
// every streamed transaction (pa_switch_to_partial_serialize) and says so.
//
// goopg's workers are goroutines fed by a channel (PG: a background worker
// and a shm_mq).

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// paWorker is one parallel apply worker.
type paWorker struct {
	xid storage.TransactionID
	w   *ApplyWorker
	in  chan *xlog.DecodedMessage
	// out carries the result of a stream commit / abort, or the first
	// failure (after which the worker drains its input).
	out  chan error
	done chan struct{}
	// handle is the worker's open transaction handle (0 when none), and
	// leaderNode its leader's wait-for-graph pseudo node.
	handle atomic.Uint64
	// cancel ends the worker's waits, when the leader stops it.
	cancel     context.CancelFunc
	leaderNode storage.TransactionID
	// serialized marks partial serialization (pa_switch_to_partial_serialize):
	// the worker's queue was full, so the leader spools the rest of the
	// transaction (pending) and hands it over with the stream commit.
	// Written by the leader; pending is read by the worker only after it
	// receives the commit (the channel orders the two).
	serialized bool
	pending    []*xlog.DecodedMessage
	// applied is the worker's log of the changes applied in its open
	// transaction, so a subtransaction abort can undo that subtransaction's
	// changes and everything after them (worker-side only). M0149-0066.
	applied []*xlog.DecodedMessage
	// onExit is what the leader's SetParallelWorkerHook returned.
	onExit func()
}

// send is pa_send_data: queue m for the worker, or, when its queue is full
// (PG: shm_mq_send did not finish within SHM_SEND_TIMEOUT_MS), switch to
// partial serialization so the leader never blocks on a worker that may be
// waiting on another transaction.
func (w *ApplyWorker) paSend(pa *paWorker, m *xlog.DecodedMessage) {
	if !pa.serialized {
		select {
		case pa.in <- m:
			return
		default:
			pa.serialized = true
			w.log().Info(fmt.Sprintf("logical replication apply worker will serialize the remaining changes of remote transaction %d to a file", pa.xid))
		}
	}
	if m.Kind != 'E' {
		pa.pending = append(pa.pending, m)
	}
}

// SetStreamingParallel marks the subscription's streaming = parallel.
func (w *ApplyWorker) SetStreamingParallel(on bool) { w.parallel = on }

// SetParallelWorkerHook sets the function called when a parallel apply
// worker starts; the function it returns is called when that worker exits.
// It registers the worker in pg_stat_subscription (M0149-0081a), and returns the
// owner of its locks.
func (w *ApplyWorker) SetParallelWorkerHook(fn func() (*ApplyProc, func())) { w.onParallelStart = fn }

// SetSettingFunc lets the worker read the subscriber's GUCs
// (max_parallel_apply_workers_per_subscription,
// debug_logical_replication_streaming).
func (w *ApplyWorker) SetSettingFunc(fn func(name string) (string, bool)) { w.setting = fn }

func (w *ApplyWorker) settingValue(name, def string) string {
	if w.setting != nil {
		if v, ok := w.setting(name); ok {
			return v
		}
	}
	return def
}

// startParallelWorker is pa_allocate_worker + pa_launch_parallel_worker:
// nil when no worker slot is free or the leader must serialize.
func (w *ApplyWorker) startParallelWorker(xid storage.TransactionID) *paWorker {
	if strings.EqualFold(w.settingValue("debug_logical_replication_streaming", "buffered"), "immediate") {
		w.log().Info(fmt.Sprintf("logical replication apply worker will serialize the remaining changes of remote transaction %d to a file", xid))
		return nil
	}
	max, err := strconv.Atoi(w.settingValue("max_parallel_apply_workers_per_subscription", "2"))
	if err != nil {
		max = 2
	}
	if len(w.paWorkers) >= max {
		return nil
	}
	// pa_can_start: with subskiplsn set the leader keeps the transaction
	// (serialized) so it can skip it. M0149-0071b.
	if w.skipLSNSet() {
		return nil
	}
	child := NewApplyWorker(w.cat, w.pool, w.txnMgr)
	child.pubsub, child.subOID, child.subName = w.pubsub, w.subOID, w.subName
	child.ownerSuperuser, child.ownerSuperuserKnown = w.ownerSuperuser, w.ownerSuperuserKnown
	child.logger = w.logger
	child.prepared, child.twoPhase = w.prepared, w.twoPhase
	child.paChild = true
	child.tracksFlush = w.tracksFlush
	child.setting = w.setting
	parent := w.ctx
	if parent == nil {
		parent = context.Background()
	}
	var cancel context.CancelFunc
	child.ctx, cancel = context.WithCancel(parent)
	for oid, r := range w.relations {
		cp := *r
		child.relations[oid] = &cp
	}
	pa := &paWorker{
		xid:        xid,
		w:          child,
		in:         make(chan *xlog.DecodedMessage, 4096),
		out:        make(chan error, 1),
		done:       make(chan struct{}),
		leaderNode: w.leaderWFGNode(),
		cancel:     cancel,
	}
	if w.paWorkers == nil {
		w.paWorkers = map[storage.TransactionID]*paWorker{}
	}
	w.paWorkers[xid] = pa
	if w.onParallelStart != nil {
		child.proc, pa.onExit = w.onParallelStart()
	}
	go pa.run()
	return pa
}

// run is ParallelApplyWorkerMain's loop: apply each change in the
// worker's transaction, report each chunk at its stream stop, and finish
// at the stream commit or abort.
func (pa *paWorker) run() {
	defer close(pa.done)
	defer pa.cancel()
	if pa.onExit != nil {
		defer pa.onExit() // before done: the leader then sees it gone
	}
	w := pa.w
	defer w.proc.Attach()()
	var failed error
	applied := 0
	finish := func(err error) {
		pa.rollback()
		pa.out <- err
	}
	for {
		// Waiting for the leader's next message is a wait on the leader
		// (PG: the stream lock the leader holds while it sends): while the
		// transaction is open it joins the wait-for graph, and a cycle
		// through the leader makes this worker the deadlock victim.
		var myXID storage.TransactionID
		forget := func() {}
		if failed == nil && w.inXact {
			pa.handle.Store(uint64(w.currentTx.Handle))
			if myXID = w.txnMgr.XIDOfHandle(w.currentTx.Handle); myXID != 0 {
				// The leader waiting on this very worker is the leader
				// handing it its next message, not a deadlock.
				forget = noteLockWaiter(myXID, w.lockID())
				if registerWFGFeedingCheckCycle(myXID, pa.leaderNode) {
					failed = errApplyDeadlock()
					w.log().Error(pgServerLogText(failed.(*ExecError)))
					pa.rollback()
					myXID = 0
				}
			}
		}
		m, ok := <-pa.in
		if myXID != 0 {
			deregisterWFG(myXID)
		}
		forget()
		if !ok {
			break
		}
		if failed != nil {
			if m.Kind == 'c' || m.Kind == 'p' || (m.Kind == 'A' && (m.SubXID == 0 || m.SubXID == m.XID)) {
				finish(failed)
				return
			}
			continue
		}
		switch m.Kind {
		case 'E':
			// apply_handle_stream_stop in a parallel apply worker.
			w.log().Debug(fmt.Sprintf("applied %d changes in the streaming chunk", applied))
			applied = 0
		case 'c':
			if !w.inXact {
				if err := w.applyBegin(&xlog.DecodedMessage{Kind: 'B', XID: pa.xid, CommitLSN: m.CommitLSN, CommitTime: m.CommitTime}); err != nil {
					finish(err)
					return
				}
			}
			// The serialized remainder (apply_spooled_messages in the
			// worker, after pa_switch_to_partial_serialize).
			for _, dm := range pa.pending {
				var err error
				if dm.Kind == 'A' {
					err = pa.rollbackSubxact(dm.SubXID)
				} else {
					err = pa.apply(dm)
				}
				if err != nil {
					finish(err)
					return
				}
			}
			err := w.applyCommit(&xlog.DecodedMessage{Kind: 'C', CommitLSN: m.CommitLSN, EndLSN: m.EndLSN, CommitTime: m.CommitTime})
			if err == nil {
				w.log().Debug("finished processing the STREAM COMMIT command")
			} else {
				pa.logOwnError(err)
			}
			pa.out <- err
			return
		case 'p':
			// apply_handle_stream_prepare in a parallel apply worker
			// (TRANS_PARALLEL_APPLY): the transaction it has applied is
			// prepared under its gid. M0149-0069.
			if !w.inXact {
				if err := w.applyBegin(&xlog.DecodedMessage{Kind: 'B', XID: pa.xid, CommitLSN: m.PrepareLSN, CommitTime: m.PrepareTime}); err != nil {
					finish(err)
					return
				}
			}
			for _, dm := range pa.pending {
				var err error
				if dm.Kind == 'A' {
					err = pa.rollbackSubxact(dm.SubXID)
				} else {
					err = pa.apply(dm)
				}
				if err != nil {
					finish(err)
					return
				}
			}
			err := w.applyPrepare(m)
			if err == nil {
				w.log().Debug("finished processing the STREAM PREPARE command")
			} else {
				pa.logOwnError(err)
			}
			pa.out <- err
			return
		case 'A':
			if m.SubXID != 0 && m.SubXID != m.XID {
				// pa_stream_abort for a subtransaction: undo its changes
				// and keep the transaction open.
				if err := pa.rollbackSubxact(m.SubXID); err != nil {
					failed = err
					pa.rollback()
				}
				continue
			}
			finish(nil)
			w.log().Debug("finished processing the STREAM ABORT command")
			return
		default:
			if !w.inXact {
				if err := w.applyBegin(&xlog.DecodedMessage{Kind: 'B', XID: pa.xid}); err != nil {
					failed = err
					continue
				}
				// Published before the first change, which may block on
				// another worker's row: the leader's finishParallel needs it
				// to see that wait.
				pa.handle.Store(uint64(w.currentTx.Handle))
			}
			if err := pa.apply(m); err != nil {
				// The worker is as good as gone (PG: it exits). Others must not
				// wait for its locks until the leader learns of it.
				failed = err
				pa.rollback()
				continue
			}
			applied++
		}
	}
	// The leader went away (ResetStreams): discard the transaction.
	pa.rollback()
}

// rollback ends the worker's transaction, if one is open.
func (pa *paWorker) rollback() {
	if pa.w.inXact {
		pa.w.rollbackTx()
	}
	pa.handle.Store(0)
}

// apply applies one change in the worker's transaction and logs it.
func (pa *paWorker) apply(m *xlog.DecodedMessage) error {
	w := pa.w
	if !w.inXact {
		if err := w.applyBegin(&xlog.DecodedMessage{Kind: 'B', XID: pa.xid}); err != nil {
			return err
		}
		pa.handle.Store(uint64(w.currentTx.Handle))
	}
	if _, err := w.ApplyMessage(m); err != nil {
		return err
	}
	pa.applied = append(pa.applied, m)
	return nil
}

// rollbackSubxact is pa_stream_abort for subtransaction sub: its changes,
// and every change after its first one, are undone, as PG's
// RollbackToSavepoint to the savepoint the worker defined at sub's first
// change does. goopg's apply transaction has no savepoints, so the worker
// rolls the transaction back and re-applies the changes before that point
// (ledgered). An unknown sub (no change of it was applied) is a no-op.
func (pa *paWorker) rollbackSubxact(sub storage.TransactionID) error {
	cut := -1
	for i, m := range pa.applied {
		if m.XID == sub {
			cut = i
			break
		}
	}
	if cut < 0 {
		return nil
	}
	w := pa.w
	keep := pa.applied[:cut]
	pa.applied = nil
	if w.inXact {
		// The relation locks stay until the end, as PG keeps those from
		// before the savepoint.
		_ = w.txnMgr.Rollback(w.currentTx)
		w.inXact = false
		w.currentTx = transam.Transaction{}
		pa.handle.Store(0)
	}
	for _, m := range keep {
		if err := pa.apply(m); err != nil {
			return err
		}
	}
	if !w.inXact {
		w.releaseLocks()
	}
	return nil
}

// finishParallel forwards a stream commit / abort to xid's worker and
// waits for it (pa_wait_for_xact_finish).
func (w *ApplyWorker) finishParallel(pa *paWorker, m *xlog.DecodedMessage) error {
	// The leader now waits on the worker: a cycle back to the leader (the
	// worker blocked on another worker that waits for the leader) is a
	// deadlock, and the leader is its victim. The check comes before the
	// stream commit is forwarded, so a victim leader never lets the worker
	// commit (its restart discards every worker's transaction).
	w.finishing.Store(pa)
	defer w.finishing.Store(nil)
	if paXID := w.txnMgr.XIDOfHandle(transam.TxnHandle(pa.handle.Load())); paXID != 0 {
		node := w.leaderWFGNode()
		if registerWFGFeedingCheckCycle(node, paXID) {
			return errApplyDeadlock()
		}
		defer deregisterWFG(node)
	}
	pa.in <- m
	err := <-pa.out
	<-pa.done
	delete(w.paWorkers, pa.xid)
	if err != nil {
		return paExitedError(err)
	}
	return nil
}

// paExitedError is what the leader raises for a parallel apply worker's
// error (pa_process_spooled_messages_if_required → ProcessParallelApplyMessage
// 'E'): the worker has logged the error itself; the leader reports "exited
// due to error" with the worker's context plus "logical replication
// parallel apply worker". M0149-0070.
func paExitedError(err error) error {
	ctx := "logical replication parallel apply worker"
	var ee *ExecError
	if errors.As(err, &ee) && ee.Context != "" {
		ctx = ee.Context + "\n" + ctx
	}
	return &ExecError{Code: "55000", Message: "logical replication parallel apply worker exited due to error", Context: ctx}
}

// logOwnError logs an error the worker raised outside ApplyMessage (which
// logs its own), as the parallel apply worker's ereport(ERROR) does.
func (pa *paWorker) logOwnError(err error) {
	var ee *ExecError
	if errors.As(err, &ee) {
		pa.w.log().Error(pgServerLogText(ee))
	}
}

// stopParallelWorkers ends every parallel apply worker, discarding their
// transactions (the leader is restarting).
func (w *ApplyWorker) stopParallelWorkers() {
	// Close every input first: a worker blocked on another worker's
	// transaction is released only once that one rolls back.
	for _, pa := range w.paWorkers {
		pa.cancel()
		close(pa.in)
	}
	for xid, pa := range w.paWorkers {
		<-pa.done
		delete(w.paWorkers, xid)
	}
}

// applyWaitForUniqueInserters waits, through the unique indexes' in-flight
// check, for any other open transaction inserting row's keys, then takes
// a fresh snapshot so applyFindConflicts sees its outcome. A committed
// duplicate is left to applyFindConflicts (insert_exists); a wait cycle is
// 40P01.
func applyWaitForUniqueInserters(ctx *Context, tbl *catalog.Table, row Row) error {
	return applyUniqueWait(ctx, func() error { return checkUniqueIndexesForInsertExcept(ctx, tbl, tbl.Columns, row, 0, 0, true) })
}

// applyWaitForUniqueUpdaters is applyWaitForUniqueInserters for an UPDATE that
// replaces oldRow with newRow.
func applyWaitForUniqueUpdaters(ctx *Context, tbl *catalog.Table, oldRow, newRow Row) error {
	return applyUniqueWait(ctx, func() error { return checkUniqueIndexesForUpdate(ctx, tbl, tbl.Columns, oldRow, newRow, false, 0, true) })
}

func applyUniqueWait(ctx *Context, check func() error) error {
	if ctx.TxnMgr == nil {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	if ctx.Ctx == nil {
		ctx.Ctx = context.Background()
	}
	err := check()
	if err == nil {
		return nil
	}
	if isUniqueViolation(err) {
		applyFreshSnapshot(ctx)
		return nil
	}
	return err
}

// applyIndexError is a failed index insert for the row written at self.
type applyIndexError struct {
	error
	self storage.ItemPointer
}

func (e *applyIndexError) Unwrap() error { return e.error }

func applyFreshSnapshot(ctx *Context) {
	if snap, err := ctx.TxnMgr.SnapshotFor(ctx.Tx); err == nil {
		ctx.Snap = snap.Clone()
	}
}

// applyLateConflict turns the duplicate key error of an index insert into the
// conflict report: another transaction inserted the key after
// applyFindConflicts had looked (ExecInsertIndexTuples finds it, then
// CheckAndReportConflict reports it). Any other error is returned as it is.
// M0149-0124.
func (w *ApplyWorker) applyLateConflict(ctx *Context, rel storage.RelFileNode, tbl *catalog.Table, kind string, row Row, err error) error {
	var ie *applyIndexError
	if !errors.As(err, &ie) {
		return err
	}
	err = ie.error
	if !isUniqueViolation(err) || ctx.TxnMgr == nil {
		return err
	}
	applyFreshSnapshot(ctx)
	conflicts, ferr := applyFindConflicts(ctx, rel, tbl, tbl.Columns, row, &ie.self)
	if ferr != nil || len(conflicts) == 0 {
		return err
	}
	return w.applyConflictError(ctx, tbl, tbl.Columns, kind, conflicts, row)
}

// leaderWFGNode is the leader's pseudo node in the wait-for graph: a
// parallel worker waiting for its next message waits on it, and it waits
// on the worker the leader is finishing, else on the leader's own open
// transaction (whatever that transaction waits for).
func (w *ApplyWorker) leaderWFGNode() storage.TransactionID {
	if w.wfgNode == 0 {
		w.wfgNode = registerWFGPseudo(func() storage.TransactionID {
			if pa := w.finishing.Load(); pa != nil {
				return w.txnMgr.XIDOfHandle(transam.TxnHandle(pa.handle.Load()))
			}
			if h := w.leaderHandle.Load(); h != 0 {
				return w.txnMgr.XIDOfHandle(transam.TxnHandle(h))
			}
			return storage.InvalidTransactionID
		})
	}
	return w.wfgNode
}

// errApplyDeadlock is PG's deadlock_detected as the apply workers report it.
func errApplyDeadlock() *ExecError { return &ExecError{Code: "40P01", Message: "deadlock detected"} }
