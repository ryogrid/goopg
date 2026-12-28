package initdb

// replayCLogFromWAL scans all WAL records after the last checkpoint and
// stamps commit/abort status into the clog and advances txnMgr.NextXID.
//
// PostgreSQL handles this in StartupXLOG via xact_redo_commit /
// xact_redo_abort: the CLOG (pg_xact) is treated as a write-behind cache
// whose authoritative state is the WAL, not an independent durable store.
// goopg mirrors that contract here: after physical WAL replay restores heap
// pages, a second pass over the same WAL records ensures every committed or
// aborted XID is visible to the clog and that txnMgr.NextXID is at least
// max(committed/aborted XID) + 1.
//
// This handles the narrow crash window where the WAL commit record was
// fsynced (making the transaction durable) but the clog flat-file and SLRU
// writes had not yet completed. It is complementary to the SLRU-load
// performed by EnablePGSLRUMirror (which covers the common SIGKILL case
// where the SLRU fsync completed but the flat-file write may be stale).
//
// (M0106-0013)

import (
	"encoding/binary"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// nativeKindByte reports whether r.Payload[0] may be read as a goopg
// RecordKind tag, given that the caller needs at least minLen payload bytes.
// The kind byte is only trustworthy when the record's (xl_rmid, xl_info) is
// the pair recordKindToRmgrInfo assigns to it: a structurally real PG record
// carries raw struct bytes there, and its first byte can collide with a
// RecordKind constant — IsGoopgNativeRecord's own documentation names the
// WAL-scanning startup paths as the callers that must ask first. Both scanners
// in this file used to switch on the byte unguarded, latent only because a
// PG-format record reaches them with a nil Payload (review/260831-2 IN-3).
func nativeKindByte(r xlog.Record, minLen int) bool {
	return len(r.Payload) >= minLen && xlog.IsGoopgNativeRecord(r)
}

// xactRedo is the part of redo that concerns transactions: the commit log, the
// next xid and OID, replication origins and prepared transactions.
type xactRedo struct {
	clog     *transam.CLog
	txnMgr   *transam.Manager
	twoPhase *twoPhaseRedo
	nextOID  uint32
	seen     bool // a record of a transaction's end
}

// record is called for each record before its pages are changed.
func (x *xactRedo) record(r xlog.Record) error {
	if err := x.twoPhase.record(r); err != nil {
		return err
	}
	if r.XLog != nil && r.XLog.Header.Rmid == xlog.RmgrXLog && r.XLog.Header.Info&xlog.XLRRmgrInfoMask == xlog.XlogXLogNextOid {
		// PostgreSQL sets the counter to the record's value, for the
		// wraparound that goopg's counter does not have.
		if oid, err := xlog.DecodeXLogNextOid(r.XLog.MainData); err == nil {
			x.nextOID = max(x.nextOID, oid)
		}
	}
	if nativeKindByte(r, 5) && (r.Payload[0] == xlog.RecordKindXactCommit || r.Payload[0] == xlog.RecordKindXactAbort) ||
		r.XLog != nil && r.XLog.Header.Rmid == xlog.RmgrXact && r.XLog.Header.XID != 0 {
		x.seen = true
	}
	// M0131-S30.7: nextXID must be beyond EVERY replayed record's XID,
	// not only the XIDs that reached a commit/abort record. Upstream does
	// exactly this, unconditionally, for each record it applies:
	// AdvanceNextFullTransactionIdPastXid(record->xl_xid) in
	// ApplyWalRecord (postgres/src/backend/access/transam/xlogrecovery.c:1942).
	//
	// Without it goopg's post-crash nextXID was max(committed XID)+1, so
	// the XIDs of transactions that were IN FLIGHT at the crash — whose
	// heap records are in the WAL (a concurrent commit flushes them) and
	// ARE replayed — got handed out again to new transactions. When such a
	// new transaction committed, it stamped the crashed transaction's XID
	// Committed and resurrected its replayed half, tearing an atomic
	// transaction apart. Measured on the preserved crashprobe30 clusters:
	// WAL tail carried XIDs up to 59985 with the last commit at 59974,
	// while the restarted server resumed at nextXid 59977.
	//
	// Advancing here also tightens the MarkUnknownAsAborted sweep in
	// initdb.Open, which stamps every still-Unknown XID below nextXID
	// Aborted — that is what makes an in-flight transaction's replayed
	// tuples correctly invisible, as upstream's clog-absent XIDs are.
	if r.XLog != nil && r.XLog.Header.XID != 0 {
		x.txnMgr.SetNextXID(storage.TransactionID(r.XLog.Header.XID) + 1)
	}
	// --- Native goopg commit/abort records ---
	if nativeKindByte(r, xlog.XactRecordSize) {
		switch r.Payload[0] {
		case xlog.RecordKindXactCommit:
			xid := storage.TransactionID(binary.LittleEndian.Uint32(r.Payload[1:5]))
			xactStampAndAdvance(x.clog, x.txnMgr, xid, true)
			return nil
		case xlog.RecordKindXactAbort:
			xid := storage.TransactionID(binary.LittleEndian.Uint32(r.Payload[1:5]))
			xactStampAndAdvance(x.clog, x.txnMgr, xid, false)
			return nil
		case xlog.RecordKindClogTruncate:
			// G9: re-apply the (idempotent) CLOG truncation so the
			// post-recovery clog matches the durable WAL state. PG's
			// clog_redo CLOG_TRUNCATE branch does the same
			// (postgres/src/backend/access/transam/clog.c:1131).
			oldestXid := storage.TransactionID(binary.LittleEndian.Uint32(r.Payload[1:5]))
			replayClogTruncate(x.clog, oldestXid)
			return nil
		}
	}
	// --- Canonical PG-format records (emitted alongside native in
	//     PageHeaders mode, M0106-0010 batched-46). ---
	if r.XLog != nil && r.XLog.Header.Rmid == xlog.RmgrXact {
		// M0131-S22: dispatch on the OPCODE. This branch used to read
		// "isCommit := info&OpMask == XLOG_XACT_COMMIT" and stamp
		// unconditionally, which made every RM_XACT_ID record that is not a
		// commit — XLOG_XACT_ASSIGNMENT (0x50) and XLOG_XACT_INVALIDATIONS
		// (0x60), both of which a real PG tail carries for any
		// savepoint-using or catalog-touching workload — stamp its
		// (still-running!) XID ABORTED. Upstream's xact_redo (xact.c:6398)
		// switches on the opcode and touches the clog only for
		// COMMIT/ABORT (and their two-phase variants, which goopg refuses
		// in the physical pass).
		op := r.XLog.Header.Info & xlog.XlogXactOpMask
		replayXactOrigin(x.txnMgr, r, op)
		prepared := op == xlog.XlogXactCommitPrepared || op == xlog.XlogXactAbortPrepared
		if op != xlog.XlogXactCommit && op != xlog.XlogXactAbort && !prepared {
			return nil
		}
		xid := storage.TransactionID(r.XLog.Header.XID)
		if prepared {
			// COMMIT/ABORT PREPARED finish the record's twophase xid, not
			// the header xid (xact_redo, xact.c). M0149-0012.
			parsed, perr := xlog.ParseXactRecord(r.XLog.Header.Info, r.XLog.MainData)
			if perr != nil || parsed.TwophaseXid == 0 {
				return nil
			}
			xid = storage.TransactionID(parsed.TwophaseXid)
		}
		if xid == 0 {
			return nil
		}
		isCommit := op == xlog.XlogXactCommit || op == xlog.XlogXactCommitPrepared
		xactStampAndAdvance(x.clog, x.txnMgr, xid, isCommit)
		// M0131-S22: stamp the whole transaction TREE, as
		// TransactionIdCommitTree / TransactionIdAbortTree do
		// (xact.c:6182, 6259). Without this a committed transaction's
		// subtransaction XIDs stay Unknown and initdb.Open's
		// MarkUnknownAsAborted sweep stamps them Aborted, so every row
		// written after a SAVEPOINT disappears from an otherwise-committed
		// transaction. A body goopg cannot parse leaves the top-level stamp
		// standing (the pre-S22 behaviour) rather than failing the start:
		// the reader already CRC-verified these bytes, so a parse error
		// means an unfamiliar record shape, and the top-level status is
		// still strictly better than none.
		if parsed, perr := xlog.ParseXactRecord(r.XLog.Header.Info, r.XLog.MainData); perr == nil {
			for _, sub := range parsed.Subxacts {
				xactStampAndAdvance(x.clog, x.txnMgr, storage.TransactionID(sub), isCommit)
			}
		}
		return nil
	}
	// A9: PG-format clog truncation (RM_CLOG / CLOG_TRUNCATE). Decode the
	// xl_clog_truncate body and re-apply the (idempotent) truncation — the
	// PG-format twin of the native RecordKindClogTruncate branch above.
	if r.XLog != nil && r.XLog.Header.Rmid == xlog.RmgrCLOG &&
		(r.XLog.Header.Info&xlog.XLRRmgrInfoMask) == xlog.XlogClogTruncate {
		_, oldestXact, _, derr := xlog.DecodeXLogClogTruncate(r.XLog.MainData)
		if derr == nil {
			replayClogTruncate(x.clog, oldestXact)
		}
	}
	return nil
}

// replayClogTruncate re-applies a CLOG_TRUNCATE record (G9). Truncation is
// idempotent: TruncateCLOG advances oldestClogXid monotonically and removes
// only segments/banks/flat-file-prefix entirely below oldestXid's page, so
// replaying the same (or an older) record after recovery is a no-op. Errors
// are logged-and-ignored at the caller's discretion; the WAL record is the
// authoritative durability guarantee. We pass the in-recovery clog so its
// truncate-logger hook is NOT re-fired (open.go installs the logger only
// after this replay pass completes), preventing a recursive WAL append
// during recovery.
func replayClogTruncate(clog *transam.CLog, oldestXid storage.TransactionID) {
	if oldestXid == storage.InvalidTransactionID {
		return
	}
	_ = clog.TruncateCLOG(oldestXid)
}

// xactStampAndAdvance stamps the clog and advances txnMgr.NextXID past xid.
// Errors from SetCommitted/SetAborted are silently ignored (the WAL record
// is the authoritative durability guarantee; the clog is a write-behind
// cache per M0106-0013 design).
func xactStampAndAdvance(clog *transam.CLog, txnMgr *transam.Manager, xid storage.TransactionID, commit bool) {
	if xid == storage.InvalidTransactionID {
		return
	}
	if commit {
		_ = clog.SetCommitted(xid)
	} else {
		_ = clog.SetAborted(xid)
	}
	txnMgr.SetNextXID(xid + 1)
}

// replayXactOrigin is the replication-origin step of xact redo: a commit or
// abort record naming an origin (xact_redo_commit / xact_redo_abort) and a
// prepare record (PrepareRedoAdd) move that origin to the remote position
// they carry, with the record's end as its local position
// (replorigin_advance, go_backward = false). It runs after
// StartupReplicationOrigin restored the checkpoint's positions. M0149-0056d.
func replayXactOrigin(txnMgr *transam.Manager, r xlog.Record, op uint8) {
	id := r.XLog.RecordOrigin
	if id == 0 {
		return
	}
	switch op {
	case xlog.XlogXactPrepare:
		if st, err := xlog.ParseTwoPhaseState(r.XLog.MainData); err == nil {
			txnMgr.RedoAdvanceReplOrigin(id, st.OriginLSN, r.EndLSN)
		}
	case xlog.XlogXactCommit, xlog.XlogXactAbort, xlog.XlogXactCommitPrepared, xlog.XlogXactAbortPrepared:
		if parsed, err := xlog.ParseXactRecord(r.XLog.Header.Info, r.XLog.MainData); err == nil {
			txnMgr.RedoAdvanceReplOrigin(id, parsed.OriginLSN, r.EndLSN)
		}
	}
}
