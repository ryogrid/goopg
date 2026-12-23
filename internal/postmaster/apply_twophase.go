package postmaster

// apply_twophase.go — the server's two-phase machinery as a logical
// replication apply worker uses it (executor.ApplyPreparedHooks), and the
// pg_subscription row write the apply launcher uses for
// UpdateTwoPhaseState. M0149-0068b.

import (
	"fmt"
	"strconv"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// applyPreparedHooks implements executor.ApplyPreparedHooks. An apply
// worker's prepared transaction has no session: like one a restart
// restored, it is only its dedicated proc slot, finished through the
// manager's Commit / Rollback (whose xact-marker hook writes COMMIT /
// ABORT PREPARED).
type applyPreparedHooks struct{ s *Server }

func (h applyPreparedHooks) MaxPreparedTransactions() int {
	if h.s.cfg.Registry == nil {
		return 0
	}
	v, ok := h.s.cfg.Registry.Get("max_prepared_transactions")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(v.Display())
	if err != nil {
		return 0
	}
	return n
}

func (h applyPreparedHooks) PreparedExists(gid string) bool {
	return h.s.preparedXacts.has(gid)
}

// PrepareApplyTransaction is PrepareTransactionBlock + PrepareTransaction
// for an apply worker's transaction: the prepare record, then the
// transaction moves to a dedicated slot and is registered under gid.
func (h applyPreparedHooks) PrepareApplyTransaction(tx transam.Transaction, gid string, dbOid uint32, lockID lmgr.BackendID) error {
	s := h.s
	if s.cfg.TxnMgr == nil || s.cfg.WAL == nil {
		return fmt.Errorf("PREPARE TRANSACTION: no transaction manager or WAL")
	}
	if s.preparedXacts.has(gid) {
		return &executor.ExecError{Code: "42710", Message: "transaction identifier \"" + gid + "\" is already in use"}
	}
	xid, end, err := s.writePrepareRecord(tx, gid, dbOid, 10 /* BOOTSTRAP_SUPERUSERID: the apply worker's role */, lockID)
	if err != nil {
		return err
	}
	// EndPrepare: replorigin_session_advance(replorigin_session_origin_lsn,
	// gxact->prepare_end_lsn). M0149-0081b.
	if origin, ok := s.cfg.TxnMgr.TxnOriginOfXID(xid); ok {
		s.cfg.TxnMgr.AdvanceReplOrigin(origin.ID, origin.LSN, end)
	}
	newTx, err := s.cfg.TxnMgr.DetachToDedicatedSlot(tx)
	if err != nil {
		return fmt.Errorf("PREPARE TRANSACTION: %w", err)
	}
	s.preparedXacts.putRecovered(initdb.RecoveredPrepared{
		GID: gid, XID: xid, Tx: newTx, Database: dbOid, Owner: 10, PreparedAt: xlog.TimestampTzNow(),
		LockID: lockID,
	})
	return nil
}

// FinishPreparedApply is FinishPreparedTransaction for gid.
func (h applyPreparedHooks) FinishPreparedApply(gid string, commit bool, origin transam.TxnOrigin) (bool, error) {
	s := h.s
	rp, ok := s.preparedXacts.takeRecovered(gid)
	if !ok {
		return false, nil
	}
	// The finishing session's origin, which its record advances
	// (RecordTransactionCommitPrepared / RecordTransactionAbortPrepared).
	if origin.ID != 0 {
		s.cfg.TxnMgr.SetTxnOrigin(rp.Tx, origin.ID)
		s.cfg.TxnMgr.SetTxnOriginProgress(rp.Tx, origin.LSN, origin.Time)
	}
	var err error
	if commit {
		err = s.cfg.TxnMgr.Commit(rp.Tx)
	} else {
		err = s.cfg.TxnMgr.Rollback(rp.Tx)
	}
	if err != nil {
		s.preparedXacts.putRecovered(rp)
		return true, err
	}
	executor.ReleaseTableLocks(rp.LockID)
	return true, nil
}

// persistSubscriptionRow writes sub's pg_subscription row in a transaction
// of its own (the apply worker's UpdateTwoPhaseState).
func (s *Server) persistSubscriptionRow(sub catalog.Subscription) {
	if s.cfg.TxnMgr == nil || s.cfg.Pool == nil {
		return
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return
	}
	snap, err := s.cfg.TxnMgr.SnapshotFor(tx)
	if err != nil {
		_ = s.cfg.TxnMgr.Rollback(tx)
		return
	}
	ectx := executor.NewContext()
	ectx.Pool = s.cfg.Pool
	ectx.Catalog = s.cfg.Catalog
	ectx.TxnMgr = s.cfg.TxnMgr
	ectx.MultiXact = s.cfg.MultiXact
	ectx.FSM = s.cfg.FSM
	ectx.VM = s.cfg.VM
	ectx.WAL = s.cfg.WAL
	ectx.Tx = tx
	ectx.Snap = snap
	ectx.CurrentDatabaseOid = sub.DBOid
	if err := executor.JournalSubscriptionRow(ectx, &sub); err != nil {
		_ = s.cfg.TxnMgr.Rollback(ectx.Tx)
		s.cfg.Logger.Warn("pg_subscription row write failed", "subscription", sub.Name, "err", err)
		return
	}
	if err := ectx.CommitTransaction(ectx.Tx); err != nil {
		s.cfg.Logger.Warn("pg_subscription row commit failed", "subscription", sub.Name, "err", err)
	}
}
