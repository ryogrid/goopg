package initdb

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// RecoveredPrepared is a prepared transaction a restart brought back.
type RecoveredPrepared struct {
	GID string
	XID storage.TransactionID
	// Tx holds the restored transaction's dedicated proc slot; COMMIT /
	// ROLLBACK PREPARED finish it through Manager.Commit / Rollback.
	Tx         transam.Transaction
	Database   uint32
	Owner      uint32
	PreparedAt int64
	// Locks are the relation locks from its state file, and LockID has them in
	// the running server.
	Locks  []xlog.TwoPhaseLock
	LockID lmgr.BackendID
}

// twoPhaseRedo collects the prepared transactions of a start:
//
//  1. every pg_twophase/<XID> file (CRC-checked) is a prepared transaction
//     whose PREPARE preceded the last checkpoint's redo point;
//  2. the WAL from redo onward adds each XLOG_XACT_PREPARE
//     (PrepareRedoAdd) and drops each COMMIT/ABORT PREPARED
//     (PrepareRedoRemove) — their clog stamps come from replayCLogFromWAL;
//  3. what is left is put back in progress (Manager.RestorePrepared) and
//     returned for the server to finish later.
//
// A file for a transaction whose finishing record is replayed is removed.
// M0149-0015a.
type twoPhaseRedo struct {
	dir   string
	found map[storage.TransactionID]*pendingPrepared
}

type pendingPrepared struct {
	st     xlog.ParsedTwoPhaseState
	raw    []byte
	end    uint64
	onDisk bool
}

// readTwoPhaseFiles is step 1 (restoreTwoPhaseData).
func readTwoPhaseFiles(dataDir string) (*twoPhaseRedo, error) {
	found := map[storage.TransactionID]*pendingPrepared{}

	dir := filepath.Join(dataDir, transam.TwoPhaseDirName)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || len(name) != 16 {
			continue
		}
		if _, perr := strconv.ParseUint(name, 16, 64); perr != nil {
			continue
		}
		raw, rerr := transam.ReadTwoPhaseFile(filepath.Join(dir, name))
		if rerr != nil {
			// ProcessTwoPhaseBuffer: a corrupt file is a WARNING and the file
			// is ignored.
			slog.Warn("removing corrupt two-phase state file", "file", name, "err", rerr)
			continue
		}
		st, perr := xlog.ParseTwoPhaseState(raw)
		if perr != nil {
			slog.Warn("ignoring unreadable two-phase state file", "file", name, "err", perr)
			continue
		}
		found[st.XID] = &pendingPrepared{st: st, raw: raw, onDisk: true}
	}

	return &twoPhaseRedo{dir: dir, found: found}, nil
}

// record is step 2, for one record of the WAL.
func (p2 *twoPhaseRedo) record(r xlog.Record) error {
	if r.XLog == nil || r.XLog.Header.Rmid != xlog.RmgrXact {
		return nil
	}
	op := r.XLog.Header.Info & xlog.XlogXactOpMask
	switch op {
	case xlog.XlogXactPrepare:
		st, perr := xlog.ParseTwoPhaseState(r.XLog.MainData)
		if perr != nil {
			return fmt.Errorf("prepare record at %X: %w", r.EndLSN, perr)
		}
		raw := append([]byte(nil), r.XLog.MainData...)
		if p, ok := p2.found[st.XID]; ok && p.onDisk {
			// Already restored from its file (PrepareRedoAdd skips a
			// transaction whose state file exists).
			p.end = r.EndLSN
			return nil
		}
		p2.found[st.XID] = &pendingPrepared{st: st, raw: raw, end: r.EndLSN}
	case xlog.XlogXactCommitPrepared, xlog.XlogXactAbortPrepared:
		p, perr := xlog.ParseXactRecord(r.XLog.Header.Info, r.XLog.MainData)
		if perr != nil {
			return fmt.Errorf("finish-prepared record at %X: %w", r.EndLSN, perr)
		}
		xid := storage.TransactionID(p.TwophaseXid)
		if q, ok := p2.found[xid]; ok && q.onDisk {
			_ = os.Remove(filepath.Join(p2.dir, transam.TwoPhaseFileName(xid)))
		}
		delete(p2.found, xid)
	}
	return nil
}

// restore is step 3 (RecoverPreparedTransactions).
func (p2 *twoPhaseRedo) restore(txnMgr *transam.Manager, clog *transam.CLog, standby bool) ([]RecoveredPrepared, error) {
	found := p2.found
	xids := make([]storage.TransactionID, 0, len(found))
	for x := range found {
		xids = append(xids, x)
	}
	sort.Slice(xids, func(i, j int) bool { return xids[i] < xids[j] })
	var out []RecoveredPrepared
	for _, x := range xids {
		p := found[x]
		if st := clog.GetStatus(x); st == transam.TxnStatusCommitted || st == transam.TxnStatusAborted {
			slog.Warn(fmt.Sprintf("removing stale two-phase state file for transaction %d", x))
			if p.onDisk {
				_ = os.Remove(filepath.Join(p2.dir, transam.TwoPhaseFileName(x)))
			}
			continue
		}
		px := transam.PreparedXact{
			XID: x, Subxacts: p.st.Subxacts, GID: p.st.GID, State: p.raw,
			PrepareEndLSN: p.end, OnDisk: p.onDisk,
		}
		if standby {
			// A standby keeps them as replay does (StandbyRecoverPreparedTransactions):
			// registered, xids unknown in clog so recovery snapshots treat them
			// in progress; promotion gives them proc slots.
			txnMgr.RegisterPrepared(px)
			high := x
			for _, sub := range p.st.Subxacts {
				high = max(high, sub)
			}
			if txnMgr.NextXID() <= high {
				txnMgr.SetNextXID(high + 1)
			}
			slog.Info("recovering prepared transaction", "xid", x, "gid", p.st.GID, "subxacts", len(p.st.Subxacts), "standby", true)
			continue
		}
		tx, rerr := txnMgr.RestorePrepared(px)
		if rerr != nil {
			return nil, rerr
		}
		slog.Info("recovering prepared transaction", "xid", x, "gid", p.st.GID, "subxacts", len(p.st.Subxacts))
		out = append(out, RecoveredPrepared{
			GID: p.st.GID, XID: x, Tx: tx, Database: p.st.Database, Owner: p.st.Owner, PreparedAt: p.st.PreparedAt, Locks: p.st.Locks,
		})
	}
	return out, nil
}

// mergeSubxids is a ∪ b in a's order then b's — a prepared transaction's
// children from its two-phase state plus any the manager tracked live.
func mergeSubxids(a, b []storage.TransactionID) []storage.TransactionID {
	if len(b) == 0 {
		return a
	}
	seen := make(map[storage.TransactionID]bool, len(a)+len(b))
	out := make([]storage.TransactionID, 0, len(a)+len(b))
	for _, l := range [][]storage.TransactionID{a, b} {
		for _, x := range l {
			if !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	return out
}
