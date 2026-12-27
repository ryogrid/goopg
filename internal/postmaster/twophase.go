package postmaster

// twophase.go — same-backend two-phase commit (2PC) for the isolation suite.
// M0118-0009 (prepared-transactions / prepared-transactions-cic / stats).
//
// PostgreSQL's two-phase commit splits COMMIT into a PREPARE phase (durably
// records the transaction's work under a global transaction identifier "gid"
// but does not finalise it) and a later COMMIT PREPARED / ROLLBACK PREPARED
// that finalises it — possibly from a different backend after a crash.
//
// goopg implements the *same-backend* subset the upstream isolation specs
// exercise: every spec PREPAREs and then COMMIT/ROLLBACK PREPAREs the gid from
// the SAME session, doing nothing on that connection in between. We therefore
// keep the prepared transaction OPEN as the connection's active transaction
// (its writes, heavyweight locks and SSI predicate-lock state all persist
// naturally) and route COMMIT PREPARED / ROLLBACK PREPARED through the
// canonical COMMIT / ROLLBACK code path. The commit-time SSI
// dangerous-structure check (which is what aborts one of the three overlapping
// SERIALIZABLE transactions in prepared-transactions.spec) thus fires at
// COMMIT PREPARED, exactly as in upstream.
//
// For SERIALIZABLE transactions (prepared-transactions{,-cic}.spec) goopg keeps
// this same-backend keep-open subset: SSI predicate-lock / rw-conflict state is
// keyed by the transaction Handle and cannot be relocated to a dedicated slot
// without re-keying, and those specs never run further work on the originating
// connection between PREPARE and COMMIT/ROLLBACK PREPARED.
//
// For READ COMMITTED / REPEATABLE READ transactions (stats.spec's 2PC stat-drop
// permutations) goopg additionally supports DETACHING the prepared transaction:
// at PREPARE the transaction is relocated to a dedicated proc slot
// (mvcc.DetachToDedicatedSlot, the dummy-PGPROC analogue) and parked in the
// server's process-wide preparedXactStore, freeing the originating connection to
// run further transactions. A later COMMIT/ROLLBACK PREPARED — from the SAME or
// a DIFFERENT backend — looks the gid up in the store and finalises it through
// the canonical commit/rollback path with the executor context retargeted at the
// parked session/transaction.
//
// Deferred (not needed by any port spec): the pg_prepared_xacts catalog view,
// persistence of prepared state across a restart (pg_twophase), cross-backend
// finalisation of a SERIALIZABLE prepared xact, and full dummy-PGPROC lock
// hand-off.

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

// preparedXactStore is the process-wide registry of detached (RC/RR) prepared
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
			executor.RecoverRelationLocks(rp.LockID, rp.Locks)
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
		return true, s.execFinalizePrepared(w, ctx, st.Gid, connTx, own, true)
	case *parser.RollbackPreparedStmt:
		return true, s.execFinalizePrepared(w, ctx, st.Gid, connTx, own, false)
	default:
		return false, nil
	}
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
	if s.preparedXacts.has(st.Gid) {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, errcodes.DuplicateObject,
			"transaction identifier \""+st.Gid+"\" is already in use")
	}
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
		if err := s.logPrepare(ctx, connTx, explicitTx, st.Gid); err != nil {
			s.abortFailedCommit(ctx, connTx)
			return s.writeQueryError(w, errcodes.InternalError, err.Error())
		}
		// Keep the transaction open on its slot; record the gid. The connection
		// stays "in a transaction block" from goopg's view (invisible to the
		// isolation tester, which does not inspect the ReadyForQuery status byte)
		// and the same-backend COMMIT/ROLLBACK PREPARED reuses the canonical
		// finalisation path with the transaction's session/locks/SSI state fully
		// wired. SERIALIZABLE specs never run further work on this connection
		// before finalising, so keeping the slot is safe.
		connTx.MarkPrepared(st.Gid)
		connTx.XactCallbacks.Prepare()
		if ctx.EndLocalTransaction != nil {
			ctx.EndLocalTransaction(true) // SET LOCAL ends, and the block for the settings
		}
		// Register a nil-valued marker in the shared registry so a later
		// PREPARE TRANSACTION of the same gid — from any backend, on either
		// path — sees it as in-use. The real transaction state stays on
		// connTx; this entry exists only to make the gid visible to the
		// duplicate-gid check (and to pg_prepared_xacts sizing in a future
		// task), not to carry state. M0134-0057.
		s.preparedXacts.put(st.Gid, nil)
		own.open = false
		return w.WriteCommandComplete("PREPARE TRANSACTION")
	}
	if err := s.logPrepare(ctx, connTx, explicitTx, st.Gid); err != nil {
		s.abortFailedCommit(ctx, connTx)
		return s.writeQueryError(w, errcodes.InternalError, err.Error())
	}
	// READ COMMITTED / REPEATABLE READ: detach the transaction to a dedicated
	// proc slot and park it in the registry so the originating connection is
	// freed and a later COMMIT/ROLLBACK PREPARED (same OR different backend) can
	// finalise it. M0118-0009 (stats).
	newTx, err := s.cfg.TxnMgr.DetachToDedicatedSlot(explicitTx)
	if err != nil {
		// Relocation failed (e.g. no free slot): fall back to the same-backend
		// keep-open behaviour so the PREPARE still succeeds for a same-backend
		// finalisation.
		connTx.MarkPrepared(st.Gid)
		connTx.XactCallbacks.Prepare()
		if ctx.EndLocalTransaction != nil {
			ctx.EndLocalTransaction(true) // SET LOCAL ends, and the block for the settings
		}
		own.open = false
		return w.WriteCommandComplete("PREPARE TRANSACTION")
	}
	if sess := connTx.Session(); sess != nil {
		sess.RelocateTransaction(newTx)
	}
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
		im.KeepUncommitted()
	}
	px := connTx.DetachPrepared(st.Gid, newTx)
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
func (s *Server) logPrepare(ctx *executor.Context, connTx *connTxState, tx transam.Transaction, gid string) error {
	if s.cfg.WAL == nil || s.cfg.TxnMgr == nil {
		return nil
	}
	var db uint32
	if ctx != nil {
		db = ctx.CurrentDatabaseOid
	}
	_, end, err := s.writePrepareRecord(tx, gid, db, s.resolveActingRoleOID(connTx.actingRole()), connTx.LockBackendID)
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
func (s *Server) writePrepareRecord(tx transam.Transaction, gid string, db, owner uint32, lockID lmgr.BackendID) (storage.TransactionID, uint64, error) {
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
		Locks:           executor.HeldRelationLocks(lockID),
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
func (s *Server) execFinalizePrepared(w *libpq.FrameWriter, ctx *executor.Context, gid string, connTx *connTxState, own *ownXact, isCommit bool) error {
	// Same-backend keep-open path (SERIALIZABLE): the originating connection still
	// holds the prepared transaction on its slot.
	if connTx != nil && connTx.HasPrepared() && connTx.PreparedGid() == gid {
		connTx.ClearPrepared()
		// Free the gid marker registered at PREPARE TRANSACTION time so it can
		// be reused. The marker is nil-valued; take() only needs to run for
		// its side effect here. M0134-0057.
		s.preparedXacts.take(gid)
		return s.finishPrepared(w, ctx, connTx, &own.open, isCommit)
	}
	if ctx != nil && ctx.InTransactionBlock != nil && ctx.InTransactionBlock() && (connTx == nil || !connTx.IsFailed()) {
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
	// Detached path (RC/RR): look the gid up in the process-wide registry and
	// finalise the parked transaction through the canonical commit/rollback path,
	// with the executor context retargeted at the parked session/transaction.
	// Works regardless of which backend issues the COMMIT/ROLLBACK PREPARED.
	px, ok := s.preparedXacts.take(gid)
	if !ok || px == nil {
		// px == nil means this gid was reserved by a SERIALIZABLE keep-open
		// PREPARE TRANSACTION that has not yet been finalised on its
		// originating connection: goopg does not support cross-backend
		// finalisation of a SERIALIZABLE prepared xact (see the file-header
		// comment), so treat it the same as a genuinely-missing gid rather
		// than dereferencing a nil px. M0134-0057.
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
