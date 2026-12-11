package executor

import (
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// LogStandbySnapshot is LogStandbySnapshot (standby.c): it appends an
// XLOG_RUNNING_XACTS record describing the transactions running now. A
// logical slot is created with its restart point just before it
// (ReplicationSlotReserveWal), so a PG 18.3 node decoding the slot — a
// standby promoted from goopg, or PG started on goopg's files — finds the
// record its snapshot builder needs to reach a consistent point at once
// instead of skipping the first transactions. The snapshot maps as the
// checkpointer's RunningXactsFn does: InProgress = running xids, Xmin =
// oldest running, Xmax-1 = latestCompletedXid. M0149-0036 / M0149-0129.
func LogStandbySnapshot(w *xlog.Writer, mgr *transam.Manager) error {
	_, err := logStandbySnapshotLSN(w, mgr)
	return err
}

// logStandbySnapshotLSN is LogStandbySnapshot returning the record's end LSN
// (what PG's LogStandbySnapshot returns from XLogInsert); 0 when nothing was
// written.
func logStandbySnapshotLSN(w *xlog.Writer, mgr *transam.Manager) (uint64, error) {
	if w == nil || mgr == nil {
		return 0, nil
	}
	snap := mgr.FreshSnapshot()
	var xids []uint32
	for _, x := range snap.InProgress {
		xids = append(xids, uint32(x))
	}
	next := uint32(mgr.NextXID())
	if next < 3 {
		next = 3
	}
	rec, err := xlog.EncodeRunningXactsPG(next, uint32(snap.Xmin), uint32(snap.Xmax-1), xids)
	if err != nil {
		return 0, err
	}
	_, end, err := w.Append(rec)
	return end, err
}
