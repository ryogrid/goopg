package executor

// applyworker_twophase.go — applying two-phase transactions (worker.c
// apply_handle_begin_prepare / apply_handle_prepare /
// apply_handle_commit_prepared / apply_handle_rollback_prepared, two_phase
// = on). M0149-0068b.
//
// A subscription whose two_phase is enabled receives a publisher's PREPARE
// TRANSACTION as begin_prepare, the changes and prepare: the subscriber
// prepares the applied transaction under the gid pg_gid_<subid>_<xid>
// (TwoPhaseTransactionGid), and COMMIT / ROLLBACK PREPARED arrive as
// commit_prepared / rollback_prepared for that gid. goopg's PREPARE
// TRANSACTION machinery lives in the server; the apply worker reaches it
// through ApplyPreparedHooks.

import (
	"fmt"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// ApplyPreparedHooks is the server's two-phase machinery as an apply worker
// uses it.
type ApplyPreparedHooks interface {
	// MaxPreparedTransactions is the max_prepared_transactions setting.
	MaxPreparedTransactions() int
	// PrepareApplyTransaction prepares tx (PrepareTransactionBlock): it
	// writes the prepare record and parks the transaction under gid; tx
	// is no longer the caller's.
	// lockID owns the transaction's relation locks, which stay with it.
	PrepareApplyTransaction(tx transam.Transaction, gid string, dbOid uint32, lockID lmgr.BackendID) error
	// FinishPreparedApply commits or rolls back the prepared transaction
	// gid (FinishPreparedTransaction); found is false when there is none.
	// origin is the finishing session's replication origin state.
	FinishPreparedApply(gid string, commit bool, origin transam.TxnOrigin) (found bool, err error)
	// PreparedExists reports a prepared transaction gid (LookupGXact).
	PreparedExists(gid string) bool
}

// SetTwoPhase records that the subscription's two_phase is enabled.
func (w *ApplyWorker) SetTwoPhase(on bool) { w.twoPhase = on }

// SetPreparedHooks installs the server's two-phase machinery.
func (w *ApplyWorker) SetPreparedHooks(h ApplyPreparedHooks) { w.prepared = h }

// twoPhaseGid is TwoPhaseTransactionGid: pg_gid_<subid>_<xid>.
func (w *ApplyWorker) twoPhaseGid(m *xlog.DecodedMessage) (string, uint32, error) {
	if w.pubsub == nil {
		return "", 0, fmt.Errorf("applyworker: two-phase message without a subscription")
	}
	sub, ok := w.pubsub.LookupSubscriptionByOID(w.subOID)
	if !ok {
		return "", 0, fmt.Errorf("applyworker: subscription %q not found", w.subName)
	}
	return fmt.Sprintf("pg_gid_%d_%d", sub.OID, m.XID), sub.DBOid, nil
}

// applyBeginPrepare is apply_handle_begin_prepare: the prepared
// transaction's changes follow, applied in a transaction of their own.
func (w *ApplyWorker) applyBeginPrepare(m *xlog.DecodedMessage) error {
	return w.applyBegin(&xlog.DecodedMessage{Kind: 'B', XID: m.XID, CommitLSN: m.PrepareLSN, CommitTime: m.PrepareTime})
}

// applyPrepare is apply_handle_prepare: the applied transaction becomes a
// prepared transaction under its gid.
func (w *ApplyWorker) applyPrepare(m *xlog.DecodedMessage) error {
	gid, dbOid, err := w.twoPhaseGid(m)
	if err != nil {
		return err
	}
	if w.prepared == nil || w.prepared.MaxPreparedTransactions() == 0 {
		// MarkAsPreparing with max_prepared_transactions = 0.
		w.SafeRollback()
		return &ExecError{Code: "55000", Message: "prepared transactions are disabled",
			Hint: "Set \"max_prepared_transactions\" to a nonzero value."}
	}
	if w.prepared.PreparedExists(gid) {
		// Already prepared by an earlier connection whose position the
		// publisher had not yet confirmed: the changes were applied a second
		// time in this transaction, which is discarded. (PG's origin
		// progress makes the publisher skip the prepare; ledgered.)
		w.SafeRollback()
		return nil
	}
	if !w.inXact {
		// An empty prepared transaction is still prepared (begin_replication_step).
		if err := w.applyBegin(&xlog.DecodedMessage{Kind: 'B', XID: m.XID, CommitLSN: m.PrepareLSN}); err != nil {
			return err
		}
	}
	w.txnMgr.SetTxnOriginProgress(w.currentTx, m.EndLSN, int64(m.PrepareTime))
	// apply_handle_prepare: a skipped transaction still prepares (empty),
	// then subskiplsn is cleared. M0149-0071b.
	w.stopSkipping()
	if err := w.prepared.PrepareApplyTransaction(w.currentTx, gid, dbOid, w.lockID()); err != nil {
		w.SafeRollback()
		return err
	}
	// The transaction now belongs to the prepared-transaction registry.
	w.handOverLocks()
	w.inXact = false
	w.leaderHandle.Store(0)
	w.currentTx = transam.Transaction{}
	w.promoteSyncedRels(m.EndLSN)
	w.log().Info("logical apply: prepare", "sub", w.subName, "xid", m.XID, "gid", gid, "lsn", m.PrepareLSN)
	w.clearSkipLSN(m.PrepareLSN)
	return nil
}

// applyFinishPrepared is apply_handle_commit_prepared /
// apply_handle_rollback_prepared: a prepared transaction this subscription
// never prepared (it predates two_phase being enabled, or a restart lost
// it) is skipped, as LookupGXact does.
func (w *ApplyWorker) applyFinishPrepared(m *xlog.DecodedMessage, commit bool) error {
	gid, _, err := w.twoPhaseGid(m)
	if err != nil {
		return err
	}
	if w.prepared == nil {
		return nil
	}
	// replorigin_session_origin_lsn / _timestamp name the remote COMMIT or
	// ROLLBACK PREPARED. M0149-0081b.
	found, err := w.prepared.FinishPreparedApply(gid, commit,
		transam.TxnOrigin{ID: w.replOrigin(), LSN: m.EndLSN, Time: int64(m.CommitTime)})
	if err != nil {
		return err
	}
	w.log().Info("logical apply: finish prepared", "sub", w.subName, "gid", gid, "commit", commit, "found", found)
	w.promoteSyncedRels(m.EndLSN)
	// clear_subscription_skip_lsn(end_lsn / rollback_end_lsn). M0149-0071b.
	w.clearSkipLSN(m.EndLSN)
	return nil
}
