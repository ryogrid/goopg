package postmaster

// twophase.go — two-phase commit. PREPARE TRANSACTION moves the transaction to a
// slot of its own (DetachToDedicatedSlot, PostgreSQL's dummy PGPROC) and into the
// preparedXactStore of the server, so the connection is free, and any session can
// run COMMIT PREPARED or ROLLBACK PREPARED, which take the path of COMMIT and
// ROLLBACK with the context pointing to the prepared transaction.

import (
	"github.com/goopg/goopg/internal/catalog"
	"fmt"
	"sync"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// preparedXactStore is the process-wide registry of prepared
// transactions, keyed by gid. Each value is a parked connTxState carrying the
// prepared transaction's session, relocated transaction handle and finalisation
// state. M0118-0009 (stats — cross-backend two-phase commit).
type preparedXactStore struct {
	mu sync.Mutex
	m  map[string]*connTxState
	// recovered holds the prepared transactions a restart restored
	// (RecoverPreparedTransactions): no session, only the xid's dedicated
	// proc slot. M0149-0015a.
	recovered map[string]initdb.RecoveredPrepared
}

func newPreparedXactStore() *preparedXactStore {
	return &preparedXactStore{m: make(map[string]*connTxState), recovered: map[string]initdb.RecoveredPrepared{}}
}

// has reports whether a prepared transaction with this gid is registered.
func (p *preparedXactStore) has(gid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.m[gid]
	if !ok {
		_, ok = p.recovered[gid]
	}
	return ok
}

// putRecovered registers a restored prepared transaction.
func (p *preparedXactStore) putRecovered(r initdb.RecoveredPrepared) {
	p.mu.Lock()
	p.recovered[r.GID] = r
	p.mu.Unlock()
}

// AddRecoveredPrepared registers prepared transactions restored after the
// server started — a standby's promotion (RecoverPreparedTransactions).
func (s *Server) AddRecoveredPrepared(list []initdb.RecoveredPrepared) {
	for _, rp := range list {
		if len(rp.Locks) > 0 {
			rp.LockID = s.newLockID()
			executor.RecoverLocks(rp.LockID, rp.Locks)
		}
		s.preparedXacts.putRecovered(rp)
	}
}

// takeRecovered removes and returns the restored prepared transaction gid.
func (p *preparedXactStore) takeRecovered(gid string) (initdb.RecoveredPrepared, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.recovered[gid]
	if ok {
		delete(p.recovered, gid)
	}
	return r, ok
}

// put registers a parked prepared transaction. The caller has already verified
// the gid is free via has().
func (p *preparedXactStore) put(gid string, px *connTxState) {
	p.mu.Lock()
	p.m[gid] = px
	p.mu.Unlock()
}

func (p *preparedXactStore) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.m) + len(p.recovered)
}

// take removes and returns the parked prepared transaction for gid.
func (p *preparedXactStore) take(gid string) (*connTxState, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	px, ok := p.m[gid]
	if ok {
		delete(p.m, gid)
	}
	return px, ok
}

// isTwoPhaseStmt reports whether stmt is a two-phase-commit statement handled
// at the server layer (the planner has no node for them, so they must be kept
// out of the plan-cache pre-plan path). M0118-0009.
func isTwoPhaseStmt(stmt parser.Stmt) bool {
	switch stmt.(type) {
	case *parser.PrepareTransactionStmt, *parser.CommitPreparedStmt, *parser.RollbackPreparedStmt:
		return true
	}
	return false
}

// execTwoPhaseStmt handles PREPARE TRANSACTION / COMMIT PREPARED / ROLLBACK
// PREPARED. It returns handled=true when stmt is one of those (err carries the
// protocol result); handled=false leaves stmt for the normal planning path.
func (s *Server) execTwoPhaseStmt(w *libpq.FrameWriter, ctx *executor.Context, stmt parser.Stmt, connTx *connTxState, own *ownXact) (bool, error) {
	// PREPARE TRANSACTION / COMMIT PREPARED / ROLLBACK PREPARED are allowed
	// in a read-only transaction but not during recovery
	// (ClassifyUtilityCommandAsReadOnly): a standby writes no WAL of its own.
	// M0149-0009a.
	if isTwoPhaseStmt(stmt) && s.cfg.IsStandby != nil && s.cfg.IsStandby() {
		tag := "PREPARE TRANSACTION"
		switch stmt.(type) {
		case *parser.CommitPreparedStmt:
			tag = "COMMIT PREPARED"
		case *parser.RollbackPreparedStmt:
			tag = "ROLLBACK PREPARED"
		}
		return true, s.writeQueryError(w, errcodes.ReadOnlySQLTransaction, "cannot execute "+tag+" during recovery")
	}
	switch st := stmt.(type) {
	case *parser.PrepareTransactionStmt:
		return true, s.execPrepareTransaction(w, ctx, st, connTx, own)
	case *parser.CommitPreparedStmt:
		return true, s.execFinalizePrepared(w, ctx, st.Gid, connTx, true)
	case *parser.RollbackPreparedStmt:
		return true, s.execFinalizePrepared(w, ctx, st.Gid, connTx, false)
	default:
		return false, nil
	}
}

const gidSize = 200 // GIDSIZE

// checkPrepare has the errors of MarkAsPreparing.
func (s *Server) checkPrepare(gid string) *executor.ExecError {
	limit := applyPreparedHooks{s}.MaxPreparedTransactions()
	switch {
	case len(gid) >= gidSize:
		return &executor.ExecError{Code: string(errcodes.InvalidParameterValue), Message: "transaction identifier \"" + gid + "\" is too long"}
	case limit == 0:
		return &executor.ExecError{Code: string(errcodes.ObjectNotInPrerequisiteState), Message: "prepared transactions are disabled",
			Hint: "Set \"max_prepared_transactions\" to a nonzero value."}
	case s.preparedXacts.has(gid):
		return &executor.ExecError{Code: string(errcodes.DuplicateObject), Message: "transaction identifier \"" + gid + "\" is already in use"}
	case s.preparedXacts.count() >= limit:
		return &executor.ExecError{Code: string(errcodes.OutOfMemory), Message: "maximum number of prepared transactions reached",
			Hint: fmt.Sprintf("Increase \"max_prepared_transactions\" (currently %d).", limit)}
	}
	return nil
}

// execPrepareTransaction implements `PREPARE TRANSACTION 'gid'`. It marks the
// open transaction prepared (keeping it open) so a later COMMIT/ROLLBACK
// PREPARED can finalise it. PREPARE TRANSACTION is only valid inside an
// explicit, non-aborted transaction block. M0118-0009.
func (s *Server) execPrepareTransaction(w *libpq.FrameWriter, ctx *executor.Context, st *parser.PrepareTransactionStmt, connTx *connTxState, own *ownXact) error {
	if connTx == nil || !connTx.InExplicit() {
		// EndTransactionBlock warns. An implicit block is prepared all the same.
		_ = w.WriteNoticeResponse(noTransactionInProgressNotice())
		if connTx == nil || ctx.InTransactionBlock == nil || !ctx.InTransactionBlock() {
			return w.WriteCommandComplete("ROLLBACK")
		}
		if out := s.applyVerb(ctx, connTx, &optimizer.Transaction{Verb: optimizer.TxBegin}, &own.open); out.Err != nil {
			return s.writeQueryError(w, out.Err.Code, out.Err.Msg, out.Err.Fields...)
		}
	}
	if connTx.IsFailed() {
		// PREPARE TRANSACTION on an aborted transaction block silently rolls
		// back in PostgreSQL: EndTransactionBlock moves TBLOCK_ABORT →
		// TBLOCK_ABORT_END and PrepareTransactionBlock returns result=false, so
		// no error and no PREPARE result tag are sent — the transaction is just
		// discarded. Reuse the canonical ROLLBACK path (clears the failed state,
		// ends the txn); the subsequent COMMIT/ROLLBACK PREPARED of this gid then
		// reports "does not exist", exactly as upstream. M0118-0009.
		return s.executeOneSimpleStmt(w, ctx, &parser.RollbackStmt{}, connTx, own)
	}
	// PrepareTransaction fires the deferred triggers and closes the cursors
	// first; COMMIT PREPARED does neither. Any error in it aborts the
	// transaction, so later the gid does not exist.
	if err := s.preCommit(ctx, connTx, true); err != nil {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, execErrCode(err), execErrMsg(err), execErrDetailFields(err)...)
	}
	// It refuses a transaction that operated on temporary objects before it
	// checks the gid. AI-20261209-094030-008.
	if bs := connTx.Session(); bs != nil && bs.AccessedTempNamespace() {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"cannot PREPARE a transaction that has operated on temporary objects")
	}
	if ee := s.checkPrepare(st.Gid); ee != nil {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, errcodes.Code(ee.Code), ee.Message, execErrDetailFields(ee)...)
	}
	if connTx.usedNotify() { // AtPrepare_Notify
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"cannot PREPARE a transaction that has executed LISTEN, UNLISTEN, or NOTIFY")
	}
	locks, err := executor.AdvisoryLocksForPrepare(connTx.AdvisoryID)
	if err != nil {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, execErrCode(err), execErrMsg(err))
	}
	locks = append(executor.HeldRelationLocks(connTx.LockBackendID), locks...)
	explicitTx := connTx.Tx()
	if explicitTx.Isolation == transam.IsolationSerializable {
		// SSI dangerous-structure check at PREPARE time. Upstream's
		// PrepareTransaction calls PreCommit_CheckForSerializationFailure before the
		// prepare record is written; a failure aborts the transaction so the later
		// COMMIT PREPARED reports "does not exist". This is what makes the third
		// PREPARE in prepared-transactions.spec (against an already-prepared pivot)
		// fail on itself. On success the SerializableXact is marked PREPARED so a
		// later committer cannot doom it. M0118-0009.
		if explicitTx.Handle != 0 {
			if ssiErr := s.cfg.TxnMgr.PrepareCheckForSerializationFailure(explicitTx.Handle); ssiErr != nil {
				return s.abortForPrepareSSIFailure(w, ctx, connTx, ssiErr)
			}
		}
	}
	if err := s.logPrepare(ctx, connTx, explicitTx, st.Gid, locks); err != nil {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, errcodes.InternalError, err.Error())
	}
	newTx, err := s.cfg.TxnMgr.DetachToDedicatedSlot(explicitTx)
	if err != nil {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, errcodes.InternalError, err.Error())
	}
	if sess := connTx.Session(); sess != nil {
		sess.RelocateTransaction(newTx)
	}
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
		im.KeepUncommitted()
	}
	px := connTx.DetachPrepared(newTx)
	connTx.XactCallbacks.Prepare()
	if ctx.EndLocalTransaction != nil {
		ctx.EndLocalTransaction(true) // SET LOCAL ends, and the block for the settings
	}
	// The prepared transaction is the dummy PGPROC of PostgreSQL's
	// MarkAsPreparing / PostPrepare_Locks: the locks it holds belong to it,
	// not to the backend that prepared it. It keeps the lock identity they
	// were taken under, and the connection gets a fresh one, so a later
	// statement on this same connection waits for them like any other
	// backend (037_invalid_database's DROP DATABASE). M0149-0005.
	connTx.TxnFastLocks.MoveToTable()
	executor.PrepareAdvisoryLocks(connTx.AdvisoryID, px.LockBackendID)
	executor.UnregisterLockBackendPID(px.LockBackendID)
	connTx.LockBackendID = lmgr.BackendID(s.nextBackendID.Add(1))
	executor.RegisterLockBackendPID(connTx.LockBackendID, connTx.BackendPID)
	s.preparedXacts.put(st.Gid, px)
	// M0118-0009 (`stats`, rung 7; design 0118-0131): move the originating
	// backend's staged relation-stat counters into a per-gid 2PC record so the
	// later COMMIT/ROLLBACK PREPARED — from any backend — folds them into that
	// backend's pending counters (AtPrepare_PgStat_Relations). The originating
	// backend's already-pending non-transactional scan counters stay and report
	// normally via its own flush.
	executor.PrepareRelStats(ctx, st.Gid)
	// The per-statement context's transaction-scoped pending enum state moved to
	// the parked holder; clear it so the dispatch write-back does not re-attach it
	// to the now-freed connection.
	if ctx != nil {
		ctx.UncommittedEnums = nil
	}
	// Leave own.open = false: the originating transaction now lives on its
	// dedicated slot (owned by the registry), so the dispatch end must NOT commit
	// or roll back the freed connection slot.
	own.open = false
	return w.WriteCommandComplete("PREPARE TRANSACTION")
}

// logPrepare is EndPrepare's WAL half: the transaction gets an xid if it has
// none (PrepareTransaction calls GetCurrentTransactionId), its two-phase
// state — gid, committed subtransactions, relations to drop on commit or
// abort — is written as an XLOG_XACT_PREPARE record and flushed, and the
// manager remembers the xid so its eventual end record is COMMIT PREPARED /
// ABORT PREPARED. A standby, PG's included, replays the record into a
// prepared transaction it can finish after promotion. M0149-0015a.
func (s *Server) logPrepare(ctx *executor.Context, connTx *connTxState, tx transam.Transaction, gid string, locks []xlog.TwoPhaseLock) error {
	if s.cfg.WAL == nil || s.cfg.TxnMgr == nil {
		return nil
	}
	var db uint32
	if ctx != nil {
		db = ctx.CurrentDatabaseOid
	}
	_, end, err := s.writePrepareRecord(tx, gid, db, s.resolveActingRoleOID(connTx.actingRole()), locks)
	if err != nil {
		return err
	}
	// EndPrepare → SyncRepWaitForLSN(prepare_end_lsn): PREPARE TRANSACTION
	// returns only once the synchronous standbys have the record, so a
	// standby promoted right after can still finish it (M0149-0016).
	if ctx != nil && ctx.SyncRep != nil && ctx.SyncCommitMode != xlog.SyncRepOff && ctx.SyncRep.NeedsWait() {
		_ = ctx.SyncRep.WaitForLSN(ctx.Ctx, end, ctx.SyncCommitMode)
	}
	return nil
}

// writePrepareRecord is EndPrepare's record: tx gets an xid if it has none,
// its two-phase state is written as an XLOG_XACT_PREPARE record and flushed,
// and the manager registers it as prepared. It returns the xid and the
// record's end.
func (s *Server) writePrepareRecord(tx transam.Transaction, gid string, db, owner uint32, locks []xlog.TwoPhaseLock) (storage.TransactionID, uint64, error) {
	xid, err := s.cfg.TxnMgr.AssignXID(tx)
	if err != nil {
		return 0, 0, fmt.Errorf("PREPARE TRANSACTION: assign xid: %w", err)
	}
	subxacts := s.cfg.TxnMgr.SubxidsOf(xid, true)
	// An apply worker's prepare names its replication origin and the remote
	// prepare it finished (StartPrepare's origin_lsn / origin_timestamp,
	// EndPrepare's XLOG_INCLUDE_ORIGIN), so redo moves the origin past it.
	// M0149-0056d.
	origin, _ := s.cfg.TxnMgr.TxnOriginOfXID(xid)
	state := xlog.EncodeTwoPhaseState(xlog.TwoPhaseState{
		XID:             xid,
		Database:        db,
		PreparedAt:      xlog.TimestampTzNow(),
		Owner:           owner,
		GID:             gid,
		Subxacts:        subxacts,
		Locks:           locks,
		CommitRels:      s.cfg.TxnMgr.PendingRelDeletes(xid),
		AbortRels:       s.cfg.TxnMgr.PendingAbortRelDeletes(xid),
		OriginLSN:       origin.LSN,
		OriginTimestamp: origin.Time,
	})
	payload, err := xlog.EncodeXactPreparePGWithOrigin(xid, state, origin.ID)
	if err != nil {
		return 0, 0, err
	}
	_, end, err := s.cfg.WAL.Append(payload)
	if err != nil {
		return 0, 0, fmt.Errorf("PREPARE TRANSACTION: write prepare record: %w", err)
	}
	if err := s.cfg.WAL.FlushUpTo(end); err != nil {
		return 0, 0, fmt.Errorf("PREPARE TRANSACTION: flush prepare record: %w", err)
	}
	s.cfg.TxnMgr.RegisterPrepared(transam.PreparedXact{
		XID: xid, Subxacts: subxacts, GID: gid, State: state, PrepareEndLSN: end,
	})
	return xid, end, nil
}

// abortForPrepareSSIFailure rolls back the transaction whose PREPARE failed the
// SSI dangerous-structure check and reports SQLSTATE 40001, mirroring the
// COMMIT-time SSI rollback in the simple-query dispatch path. The transaction
// is fully torn down (no prepared marker is set) so a subsequent COMMIT/ROLLBACK
// PREPARED of this gid reports "does not exist", exactly as upstream. M0118-0009.
func (s *Server) abortForPrepareSSIFailure(w *libpq.FrameWriter, ctx *executor.Context, connTx *connTxState, ssiErr error) error {
	s.abortFailedCommit(ctx, connTx)
	var ssiFields []libpq.ErrorField
	if sfe, ok := ssiErr.(*transam.SerializationFailureError); ok {
		if d := sfe.Detail(); d != "" {
			ssiFields = append(ssiFields,
				libpq.ErrorField{Code: libpq.FieldDetail, Value: d},
				libpq.ErrorField{Code: libpq.FieldHint, Value: "The transaction might succeed if retried."})
		}
	}
	return s.writeQueryError(w, "40001",
		"could not serialize access due to read/write dependencies among transactions",
		ssiFields...)
}

// execFinalizePrepared implements COMMIT PREPARED / ROLLBACK PREPARED. It
// validates the gid against the connection's prepared transaction, drops the
// prepared marker, then runs COMMIT or ROLLBACK (isCommit) through the
// canonical applyTransactionVerb path so SSI checks,
// deferred catalog operations and NOTIFY publication all behave identically to
// a normal COMMIT/ROLLBACK. M0118-0009.
func (s *Server) execFinalizePrepared(w *libpq.FrameWriter, ctx *executor.Context, gid string, connTx *connTxState, isCommit bool) error {
	if connTx != nil && connTx.IsFailed() {
		return s.writeQueryError(w, "25P02", abortedBlockMessage)
	}
	if ctx != nil && ctx.InTransactionBlock != nil && ctx.InTransactionBlock() {
		what := "ROLLBACK PREPARED"
		if isCommit {
			what = "COMMIT PREPARED"
		}
		return s.writeQueryError(w, errcodes.ActiveSQLTransaction, what+" cannot run inside a transaction block")
	}
	// A prepared transaction a restart restored has no session: finishing it
	// is FinishPreparedTransaction's record + clog work alone, through the
	// manager's commit/abort of its dedicated slot (the xact-marker hook
	// writes COMMIT/ABORT PREPARED and drops the state file).
	if rp, ok := s.preparedXacts.takeRecovered(gid); ok {
		var ferr error
		if isCommit {
			ferr = s.cfg.TxnMgr.Commit(rp.Tx)
		} else {
			ferr = s.cfg.TxnMgr.Rollback(rp.Tx)
		}
		if ferr != nil {
			s.preparedXacts.putRecovered(rp)
			return s.writeQueryError(w, errcodes.InternalError, ferr.Error())
		}
		executor.ReleaseTableLocks(rp.LockID)
		executor.ReleasePreparedAdvisoryLocks(rp.LockID)
		// FinishPreparedTransaction → SyncRepWaitForLSN: the finish record
		// waits for the synchronous standbys like any commit (M0149-0016).
		if ctx != nil && ctx.SyncRep != nil && ctx.WAL != nil &&
			ctx.SyncCommitMode != xlog.SyncRepOff && ctx.SyncRep.NeedsWait() {
			_ = ctx.SyncRep.WaitForLSN(ctx.Ctx, ctx.WAL.FlushedLSN(), ctx.SyncCommitMode)
		}
		if isCommit {
			return w.WriteCommandComplete("COMMIT PREPARED")
		}
		return w.WriteCommandComplete("ROLLBACK PREPARED")
	}
	// The prepared transaction goes through the canonical commit or rollback path,
	// with the context pointing to it.
	px, ok := s.preparedXacts.take(gid)
	if !ok {
		return s.writeQueryError(w, errcodes.UndefinedObject,
			"prepared transaction with identifier \""+gid+"\" does not exist")
	}
	// M0118-0009 (`stats`, rung 7; design 0118-0131): fold the prepared 2PC
	// relation-stat record into THIS (finalising) backend's pending counters using
	// commit/abort math (pgstat_twophase_post{commit,abort}). ctx still carries the
	// finalising connection's session identity (only ctx.Session is retargeted
	// below), so the counts attach to the backend that flushes them next.
	executor.FinalizePreparedRelStats(ctx, gid, isCommit)
	// The issuing connection's statement goes on in its own transaction.
	saved := *ctx
	defer func() {
		ctx.Session, ctx.Tx, ctx.Snap = saved.Session, saved.Tx, saved.Snap
		ctx.UncommittedEnums = saved.UncommittedEnums
		ctx.TxnLockBackendID, ctx.TxnFastLocks = saved.TxnLockBackendID, saved.TxnFastLocks
		ctx.BeginLocalTransaction, ctx.EndLocalTransaction = saved.BeginLocalTransaction, saved.EndLocalTransaction
	}()
	ctx.Session = px.Session()
	ctx.Tx = px.Tx()
	if snap, serr := s.cfg.TxnMgr.SnapshotFor(px.Tx()); serr == nil {
		ctx.Snap = snap
	}
	ctx.UncommittedEnums = px.UncommittedEnums
	ctx.TxnLockBackendID, ctx.TxnFastLocks = px.LockBackendID, nil
	// The parked holder owns its own session/lock lifecycle via px.End() inside
	// the canonical finalise path; the originating connection's SET LOCAL scope
	// is unrelated to this backend's context, so suppress EndLocalTransaction.
	ctx.BeginLocalTransaction = nil
	ctx.EndLocalTransaction = nil
	// Route through the canonical COMMIT/ROLLBACK handling with the parked holder
	// as the active transaction. A throwaway auto-commit flag keeps the finalise
	// from disturbing the issuing connection's own statement bookkeeping.
	var throwaway bool
	return s.finishPrepared(w, ctx, px, &throwaway, isCommit)
}

// finishPrepared ends the prepared transaction held by px.
func (s *Server) finishPrepared(w *libpq.FrameWriter, ctx *executor.Context, px *connTxState, autoCommitPtr *bool, isCommit bool) error {
	verb, tag := optimizer.TxRollback, "ROLLBACK PREPARED"
	if isCommit {
		verb, tag = optimizer.TxCommit, "COMMIT PREPARED"
	}
	out := s.applyTransactionVerb(ctx, px, &optimizer.Transaction{Verb: verb}, autoCommitPtr)
	if out.Err != nil {
		return s.writeQueryError(w, out.Err.Code, out.Err.Msg, out.Err.Fields...)
	}
	for _, fields := range executorNoticeFrames(ctx) {
		_ = w.WriteNoticeResponse(fields)
	}
	return w.WriteCommandComplete(tag)
}
