package xlog

// twophase_decode.go — decoding prepared transactions at their PREPARE
// (two-phase logical decoding: decode.c DecodePrepare / DecodeCommit and
// DecodeAbort for a prepared xid, reorderbuffer.c ReorderBufferPrepare /
// ReorderBufferFinishPrepared). M0149-0068a.
//
// With two_phase enabled for the session (pgoutput's "two_phase" option on
// a slot that has two_phase), a prepared transaction goes out at its
// PREPARE record — begin_prepare, its changes, prepare — and its COMMIT
// PREPARED / ROLLBACK PREPARED becomes commit_prepared / rollback_prepared.
// The rules ReorderBufferFinishPrepared follows:
//   - a PREPARE before the slot's two_phase_at is skipped; its COMMIT
//     PREPARED replays it (begin_prepare, changes, prepare, with the
//     prepare's positions) before commit_prepared;
//   - a PREPARE already sent before a restart (at or below the point
//     decoding resumes from) is not sent again, but its COMMIT PREPARED
//     still sends commit_prepared;
//   - a COMMIT / ROLLBACK PREPARED of a transaction the decoder never saw
//     sends nothing.
// After a prepare is sent its changes are dropped, but the transaction stays
// in the reorder buffer, so restart_lsn cannot move past its first change
// (PG's running-xacts horizon keeps prepared transactions the same way).

import (
	"fmt"

	"github.com/goopg/goopg/internal/storage"
)

// TwoPhasePlugin is the output plugin's two-phase API (begin_prepare_cb,
// prepare_cb, commit_prepared_cb, rollback_prepared_cb). Times are
// TimestampTz (µs since 2000-01-01).
type TwoPhasePlugin interface {
	BeginPrepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error
	Prepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error
	CommitPrepared(xid storage.TransactionID, commitLSN, endLSN uint64, commitTime int64, gid string) error
	RollbackPrepared(xid storage.TransactionID, prepareEndLSN, endLSN uint64, prepareTime, rollbackTime int64, gid string) error
}

// StreamPreparePlugin is stream_prepare_cb: a transaction part of which was
// streamed is prepared after its last segment. M0149-0069.
type StreamPreparePlugin interface {
	StreamPrepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error
}

// preparedTxn is what the decoder remembers of a decoded PREPARE.
type preparedTxn struct {
	start, end uint64
	time       int64
	gid        string
	sent       bool
}

// SetTwoPhase enables decoding prepared transactions at their PREPARE from
// two_phase_at on (ctx->twophase, slot->data.two_phase_at).
func (d *Decoder) SetTwoPhase(on bool, twoPhaseAt uint64) {
	d.twoPhase, d.twoPhaseAt = on, twoPhaseAt
}

func (d *Decoder) twoPhasePlugin() (TwoPhasePlugin, bool) {
	if !d.twoPhase {
		return nil, false
	}
	tp, ok := d.plugin.(TwoPhasePlugin)
	return tp, ok
}

func (d *Decoder) alreadySent(end uint64) bool {
	return d.skipThrough != 0 && end <= d.skipThrough
}

// ApplyPrepareAt is DecodePrepare: xid's PREPARE record [start, end) with
// its subtransactions, GID and prepare time.
func (d *Decoder) ApplyPrepareAt(xid storage.TransactionID, subxacts []storage.TransactionID, gid string, start, end uint64, prepareTime int64) error {
	d.commitChildren(xid, subxacts)
	tp, ok := d.twoPhasePlugin()
	if !ok {
		return nil // decoded at its COMMIT PREPARED, as a plain transaction
	}
	if d.prepared == nil {
		d.prepared = map[storage.TransactionID]*preparedTxn{}
	}
	info := &preparedTxn{start: start, end: end, time: prepareTime, gid: gid}
	d.prepared[xid] = info
	if start < d.twoPhaseAt {
		return nil // ReorderBufferSkipPrepare: replayed at COMMIT PREPARED
	}
	if d.alreadySent(end) {
		info.sent = true
		d.dropPreparedChanges(xid)
		return nil
	}
	if err := d.sendPrepared(tp, xid, info); err != nil {
		return err
	}
	info.sent = true
	return nil
}

// sendPrepared sends begin_prepare, the transaction's changes and prepare
// (ReorderBufferReplay of a prepared transaction).
func (d *Decoder) sendPrepared(tp TwoPhasePlugin, xid storage.TransactionID, info *preparedTxn) error {
	if d.onSent != nil {
		restart, _ := d.buf.RestartLSNOf(xid)
		d.onSent(info.end, restart)
	}
	var changes []Change
	streamed := false
	if t, ok := d.buf.txns[xid]; ok {
		changes = t.replay(t.changes)
		d.at(t.beginLSN)
		streamed = t.streamed
	}
	if sp, ok := d.plugin.(StreamingPlugin); ok && streamed {
		// ReorderBufferPrepare of a streamed transaction: the changes
		// queued since its last segment go out as a final segment, then
		// stream_prepare. M0149-0069.
		if spp, ok := d.plugin.(StreamPreparePlugin); ok {
			if len(changes) > 0 {
				if err := sp.StreamStart(xid, false); err != nil {
					return fmt.Errorf("wal: decoder StreamStart(xid=%d): %w", xid, err)
				}
				if err := d.sendChanges(xid, changes); err != nil {
					return err
				}
				if err := sp.StreamStop(); err != nil {
					return fmt.Errorf("wal: decoder StreamStop(xid=%d): %w", xid, err)
				}
			}
			d.at(info.end)
			if err := spp.StreamPrepare(xid, info.start, info.end, info.time, info.gid); err != nil {
				return fmt.Errorf("wal: decoder StreamPrepare(xid=%d): %w", xid, err)
			}
			d.dropPreparedChanges(xid)
			return nil
		}
	}
	if err := tp.BeginPrepare(xid, info.start, info.end, info.time, info.gid); err != nil {
		return fmt.Errorf("wal: decoder BeginPrepare(xid=%d): %w", xid, err)
	}
	if err := d.sendChanges(xid, changes); err != nil {
		return err
	}
	d.at(info.end)
	if err := tp.Prepare(xid, info.start, info.end, info.time, info.gid); err != nil {
		return fmt.Errorf("wal: decoder Prepare(xid=%d): %w", xid, err)
	}
	d.dropPreparedChanges(xid)
	return nil
}

// dropPreparedChanges frees a sent prepared transaction's changes but keeps
// its reorder-buffer entry (and so its restart point) until it finishes.
func (d *Decoder) dropPreparedChanges(xid storage.TransactionID) {
	t, ok := d.buf.txns[xid]
	if !ok {
		return
	}
	d.buf.size -= t.size
	t.size = 0
	t.changes = nil
	t.toast = nil
}

// ApplyCommitPreparedAt is DecodeCommit for a prepared xid. Without two-phase
// decoding it is a plain commit.
func (d *Decoder) ApplyCommitPreparedAt(xid storage.TransactionID, subxacts []storage.TransactionID, start, end uint64, commitTime int64) error {
	tp, ok := d.twoPhasePlugin()
	if !ok {
		return d.ApplyCommitSubxactsAt(xid, subxacts, start, end, 0)
	}
	d.commitChildren(xid, subxacts)
	info := d.prepared[xid]
	if info == nil {
		// ReorderBufferFinishPrepared on an unknown transaction.
		d.buf.Abort(xid)
		return nil
	}
	defer d.finishPrepared(xid)
	if !info.sent && info.start < d.twoPhaseAt && !d.alreadySent(end) {
		if err := d.sendPrepared(tp, xid, info); err != nil {
			return err
		}
	}
	if d.alreadySent(end) {
		return nil
	}
	if d.onSent != nil {
		restart, _ := d.buf.RestartLSNOf(xid)
		d.onSent(end, restart)
	}
	d.at(end)
	if err := tp.CommitPrepared(xid, start, end, commitTime, info.gid); err != nil {
		return fmt.Errorf("wal: decoder CommitPrepared(xid=%d): %w", xid, err)
	}
	return nil
}

// ApplyRollbackPreparedAt is DecodeAbort for a prepared xid.
func (d *Decoder) ApplyRollbackPreparedAt(xid storage.TransactionID, subxacts []storage.TransactionID, end uint64, rollbackTime int64) error {
	tp, ok := d.twoPhasePlugin()
	if !ok {
		return d.ApplyAbortSubxactsAt(xid, subxacts, end)
	}
	for _, sub := range subxacts {
		d.buf.Abort(sub)
		delete(d.parentOf, sub)
	}
	info := d.prepared[xid]
	if info == nil {
		d.buf.Abort(xid)
		return nil
	}
	defer d.finishPrepared(xid)
	if d.alreadySent(end) {
		return nil
	}
	if d.onSent != nil {
		restart, _ := d.buf.RestartLSNOf(xid)
		d.onSent(end, restart)
	}
	d.at(end)
	if err := tp.RollbackPrepared(xid, info.end, end, info.time, rollbackTime, info.gid); err != nil {
		return fmt.Errorf("wal: decoder RollbackPrepared(xid=%d): %w", xid, err)
	}
	return nil
}

// finishPrepared is ReorderBufferCleanupTXN for a finished prepared
// transaction.
func (d *Decoder) finishPrepared(xid storage.TransactionID) {
	d.buf.Abort(xid)
	delete(d.prepared, xid)
}
