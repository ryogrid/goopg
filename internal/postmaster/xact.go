package postmaster

import (
	"context"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/storage/lmgr/lockwait"
	"github.com/goopg/goopg/internal/utils/misc"
)

// preCommit is the part of CommitTransaction (xact.c) that may still fail and
// run user code, ahead of the ON COMMIT actions and the commit record: the
// commit of the open subtransactions (CommitTransactionCommand), deferred
// constraint triggers and checks, the open cursors, and then the PRE_COMMIT
// callbacks. Firing triggers can open cursors and materialising a cursor can
// queue triggers, so the two repeat until neither has work left. isPrepare is PREPARE TRANSACTION. An error must
// abort the transaction.
func (s *Server) preCommit(ctx *executor.Context, connTx *connTxState, isPrepare bool) error {
	if ctx == nil {
		return nil
	}
	sess, _ := ctx.Session.(*executor.BasicSession)
	if connTx != nil && connTx.Session() != nil {
		sess = connTx.Session()
	}
	if sess != nil && sess.InExplicitTransaction() {
		if err := executor.CommitSubxacts(ctx, sess, 0); err != nil {
			return err
		}
	}
	for {
		if sess != nil {
			if err := runDeferredConstraints(ctx, sess); err != nil {
				return err
			}
		}
		if connTx == nil {
			return nil
		}
		changed, err := connTx.preCommitPortals(ctx, isPrepare)
		if err != nil {
			return err
		}
		if !changed {
			break
		}
	}
	if isPrepare {
		return connTx.XactCallbacks.PrePrepare(ctx)
	}
	return connTx.XactCallbacks.PreCommit(ctx)
}

// runDeferredConstraints is AfterTriggerFireDeferred for an explicit block:
// deferred constraint triggers first, then the FOREIGN KEY (23503), UNIQUE /
// PRIMARY KEY (23505) and EXCLUDE (23P01) checks queued on the session. The
// simple-query dispatch bypasses transactionOp.execCommit, so they run here,
// under a fresh snapshot (Manager.FreshSnapshot) so that a concurrently
// committed parent row satisfies an FK check even under REPEATABLE READ.
// 0119-0004, P0-E14.
func runDeferredConstraints(ctx *executor.Context, sess *executor.BasicSession) error {
	for _, run := range []func(*executor.Context, *executor.BasicSession) error{
		executor.RunDeferredTriggerEvents,
		executor.RunDeferredFKChecks,
		executor.RunDeferredUniqueChecks,
		executor.RunDeferredExclusionChecks,
	} {
		if err := run(ctx, sess); err != nil {
			return err
		}
	}
	return nil
}

// ownXact is a transaction the server opened for a client that is not in a
// transaction block: the one a simple-query message, an extended-protocol
// Execute or a COPY runs in. It is committed by commit, or aborted by abort
// once the statement's ErrorResponse has gone out (connTxState.runAbortXact).
type ownXact struct {
	s      *Server
	connTx *connTxState // may be nil (tests without connection state)
	sess   *misc.SessionRegistry
	slot   []int32 // the connection's ProcArray slot; none lets the manager pick
	tx     transam.Transaction
	// open is cleared when the transaction ends or when a BEGIN turns it into
	// the connection's transaction block; dispatch passes &open around as its
	// auto-commit flag.
	open bool
	// ectx is the statement's context, set as soon as it exists.
	ectx *executor.Context
	// advisoryOwner holds the transaction's advisory locks.
	advisoryOwner any
	// releaseLocks drops the locks of the statement; may be nil.
	releaseLocks func()
	backendID    lmgr.BackendID // of the statements, see wireStatementLocks
	// ddl is set if a statement has changed the catalog.
	ddl bool
}

// begin starts the transaction (StartTransaction) at the session's default
// isolation level.
func (x *ownXact) begin() error { return x.beginAt(sessionDefaultIsolation(x.sess)) }

func (x *ownXact) beginAt(level transam.IsolationLevel) error {
	tx, err := x.s.cfg.TxnMgr.Begin(level, x.slot...)
	if err != nil {
		return err
	}
	x.tx, x.open = tx, true
	if x.connTx != nil {
		x.connTx.setAbortXact(x.abort)
		x.connTx.XactCallbacks.Begin()
	}
	return nil
}

// beginNext starts the transaction that follows a COMMIT or ROLLBACK inside a
// message or a procedure and points the statement's context and ctx, the one of
// the running routine, at it.
func (x *ownXact) beginNext(ctx *executor.Context, level transam.IsolationLevel) error {
	if err := x.beginAt(level); err != nil {
		return err
	}
	snap, err := x.s.statementSnapshot(x.tx, false)
	if err != nil {
		return err // the caller reports it, which aborts x
	}
	x.ectx.Tx, x.ectx.Snap = x.tx, snap
	ctx.Tx, ctx.Snap = x.tx, snap
	return nil
}

// endStatement runs the checks that are due at the end of a statement
// (AfterTriggerEndQuery): DEFERRABLE unique constraints that are not deferred.
func (x *ownXact) endStatement() error {
	if bs, ok := x.ectx.Session.(*executor.BasicSession); ok {
		return executor.RunStmtEndDeferredUniqueChecks(x.ectx, bs)
	}
	return nil
}

// commit is CommitTransaction; it does nothing when x belongs to a transaction
// block. On error the transaction is still open and the caller must report the
// error, which aborts it.
func (x *ownXact) commit() error {
	if !x.open {
		return nil
	}
	if err := x.s.preCommit(x.ectx, x.connTx, false); err != nil {
		return err
	}
	if err := x.ectx.CommitTransaction(x.tx); err != nil {
		return err
	}
	x.finish((*executor.XactCallbacks).Commit)
	x.s.publishPendingNotify(x.connTx)
	x.sess.EndImplicitTransaction(true)
	return nil
}

// abort is AbortTransaction. It does nothing when x already ended or belongs
// to a transaction block.
func (x *ownXact) abort() {
	if !x.open {
		return
	}
	x.connTx.dropPortals()
	if x.ectx != nil {
		// The cleanup runs even when a cancel or timeout is why we are here.
		if ctx := x.ectx.Ctx; ctx != nil {
			x.ectx.Ctx = context.WithoutCancel(ctx)
			defer func() { x.ectx.Ctx = ctx }()
		}
		// What the failed statements had done outside their heap rows, such as
		// the in-memory registration of a relation created earlier in the same
		// message, is put back while the XID is still live.
		if bs, ok := x.ectx.Session.(*executor.BasicSession); ok && !bs.InExplicitTransaction() {
			executor.ProcessRollbackUndos(x.ectx, bs)
		}
	}
	_ = x.s.cfg.TxnMgr.Rollback(x.tx)
	x.finish((*executor.XactCallbacks).Abort)
	if x.connTx != nil {
		x.connTx.takePendingNotify() // AtAbort_Notify
	}
	x.sess.EndImplicitTransaction(false)
}

// chain is SPI_commit / SPI_rollback: it ends the transaction and starts the
// next one for the procedure to go on in. Settings made with SET LOCAL and the
// undo records of the statement's session end with the transaction.
func (x *ownXact) chain(ctx *executor.Context, rollback, keepModes bool) error {
	modes := ctx.XactModes()
	if rollback {
		x.abort()
	} else if err := x.commit(); err != nil {
		return err
	}
	if bs, ok := x.ectx.Session.(*executor.BasicSession); ok {
		bs.EndExplicitTransaction()
	}
	x.sess.BeginImplicitTransaction(false)
	ctx.Now = time.Now()
	x.ectx.Now = ctx.Now
	if !keepModes {
		return x.beginNext(ctx, sessionDefaultIsolation(x.sess))
	}
	if err := x.beginNext(ctx, modes.Isolation); err != nil {
		return err
	}
	ctx.SetXactModes(modes)
	return nil
}

// isolationChanged is Context.IsolationChanged.
func (x *ownXact) isolationChanged(level transam.IsolationLevel) {
	if x.open {
		x.tx.Isolation, x.ectx.Tx.Isolation = level, level
	}
}

// betweenRelations is Context.CommitBetweenRelations for a statement sent by
// the client, not by a function.
func (x *ownXact) betweenRelations(stmt parser.Stmt) func(*executor.Context) error {
	switch stmt.(type) {
	case *parser.VacuumStmt, *parser.AnalyzeStmt, *parser.ClusterStmt, *parser.ReindexStmt:
		return func(ctx *executor.Context) error { return x.chain(ctx, false, false) }
	}
	return nil
}

// finish is what commit and abort share once the transaction's fate is known.
// As in xact.c the callbacks (callback) run before the locks are released.
func (x *ownXact) finish(callback func(*executor.XactCallbacks)) {
	x.open = false
	if x.ddl && x.s.pc != nil {
		x.s.pc.Invalidate()
	}
	x.ddl = false
	if x.connTx != nil {
		x.connTx.setAbortXact(nil)
		if x.connTx.pipeline == x {
			x.connTx.pipeline = nil
		}
		callback(x.connTx.XactCallbacks)
	}
	executor.ReleaseAdvisoryTransactionLocks(x.advisoryOwner)
	if x.releaseLocks != nil {
		x.releaseLocks()
	}
}

// abortUnlessReported is abort for a function that returns its error instead
// of writing it. When the connection's writer aborts after each ErrorResponse
// that is left to happen, so that the client sees the error before anything the
// abort has to say.
func (x *ownXact) abortUnlessReported() {
	if x.connTx == nil || !x.connTx.abortsOnError {
		x.abort()
	}
}

// setAbortXact sets what runAbortXact does.
func (c *connTxState) setAbortXact(fn func()) {
	c.mu.Lock()
	c.abortXact = fn
	c.mu.Unlock()
}

// runAbortXact runs abortXact, once.
func (c *connTxState) runAbortXact() {
	c.mu.Lock()
	fn := c.abortXact
	c.abortXact = nil
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// abortFailedCommit aborts the block whose COMMIT or PREPARE TRANSACTION raised
// an error. The caller reports the error; where the connection's writer aborts
// after an ErrorResponse, the abort waits for that.
func (s *Server) abortFailedCommit(ctx *executor.Context, connTx *connTxState) {
	if connTx.abortsOnError {
		connTx.setAbortXact(func() { s.abortExplicitBlock(ctx, connTx) })
		return
	}
	s.abortExplicitBlock(ctx, connTx)
}

// installXactHooks connects a connection's frame writer to its transaction
// state: the status byte of ReadyForQuery, and AbortCurrentTransaction, which
// PostgresMain runs after sending an ErrorResponse and before anything else.
func (s *Server) installXactHooks(w *libpq.FrameWriter, sess *misc.SessionRegistry, connTx *connTxState) {
	connTx.abortsOnError = true
	connTx.XactCallbacks = &executor.XactCallbacks{
		Warning: func(code, msg, detail, hint, where string) {
			_ = w.WriteNoticeResponse(noticeFields("WARNING", code, msg, detail, hint, where))
		},
	}
	// The activity changes with ReadyForQuery, as in PostgresMain: after an error too, and
	// after the commit, which may run the query of a cursor WITH HOLD.
	w.TxStatusFn = func(afterError bool) libpq.TransactionStatus {
		status := connTx.wireStatus(afterError)
		if reg := s.cfg.Activity; reg != nil {
			state := "idle"
			switch status {
			case libpq.TxStatusInTransaction:
				state = "idle in transaction"
			case libpq.TxStatusInFailedTransaction:
				state = "idle in transaction (aborted)"
			}
			reg.UpdateState(connTx.ProcNum, state, "")
		}
		return status
	}
	w.OnErrorSent = func() {
		connTx.runAbortXact()
		if !connTx.InExplicit() {
			// An Execute that needs no transaction of the storage: SET, NOTIFY.
			connTx.takePendingNotify()
			sess.EndImplicitTransaction(false)
		} else if !connTx.IsFailed() {
			connTx.abortCurrentLevel(s.cfg.TxnMgr)
		}
	}
	if s.onSession != nil {
		s.onSession(connTx)
	}
}

// abortCurrentLevel is AbortCurrentTransaction for an error inside a
// transaction block: the innermost level aborts, and the block stays open and
// failed until the client ends it.
func (c *connTxState) abortCurrentLevel(mgr *transam.Manager) {
	level := 1
	if sess := c.Session(); sess != nil {
		level = sess.NestLevel()
	}
	if level == 1 {
		c.dropPortals()
	} else {
		c.Session().CloseCursorsOfLevel(level) // AtSubAbort_Portals
	}
	c.Fail()
	c.ReleasePinnedSnapshotOnFail(mgr)
	c.releaseAbortedXIDs(mgr)
	c.XactCallbacks.AbortCurrent(level)
}

// statementContext returns the context a statement runs under, which ends with
// ctx or after statement_timeout, and the one of the commit that follows it, to
// which statement_timeout does not apply (finish_xact_command). Both carry
// lock_timeout for the lock waits.
func statementContext(ctx context.Context, sess *misc.SessionRegistry) (stmt, commit context.Context, cancel context.CancelFunc) {
	if ms := sessionLockTimeout(sess); ms > 0 {
		ctx = lockwait.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
	}
	if ms := sessionStatementTimeout(sess); ms > 0 {
		stmt, cancel = context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
		return stmt, ctx, cancel
	}
	return ctx, ctx, func() {}
}

// wireNotices has the notices and warnings of ectx's statement sent to the
// client as they are raised.
func wireNotices(ectx *executor.Context, w *libpq.FrameWriter) {
	ectx.SendNotice = func(severity, code, msg, detail, hint, where string) {
		_ = w.WriteNoticeResponse(noticeFields(severity, code, msg, detail, hint, where))
		_ = w.Flush()
	}
}

// noticeFields builds a NoticeResponse; empty optional fields are left out.
func noticeFields(severity, code, msg, detail, hint, where string) []libpq.ErrorField {
	fields := []libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: severity},
		{Code: libpq.FieldSeverityNonLocal, Value: severity},
		{Code: libpq.FieldSQLState, Value: code},
		{Code: libpq.FieldMessage, Value: msg},
	}
	for _, f := range []libpq.ErrorField{
		{Code: libpq.FieldDetail, Value: detail},
		{Code: libpq.FieldHint, Value: hint},
		{Code: libpq.FieldWhere, Value: where},
	} {
		if f.Value != "" {
			fields = append(fields, f)
		}
	}
	return fields
}
