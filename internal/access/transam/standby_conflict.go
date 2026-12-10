package transam

import "github.com/goopg/goopg/internal/storage"

// ProcsWithXminAtOrBefore is the xmin test of procarray.c's
// GetConflictingVirtualXIDs: the proc slots whose snapshot xmin is set and
// does not follow limitXmin — the backends whose snapshots might still need
// the row versions a replayed record with snapshotConflictHorizon
// limitXmin removes. A hot standby cancels them
// (ResolveRecoveryConflictWithSnapshot). M0149-0031a.
func (m *Manager) ProcsWithXminAtOrBefore(limitXmin storage.TransactionID) []int32 {
	var out []int32
	for i := range m.procArray.slots {
		s := &m.procArray.slots[i]
		if s.inTxn.Load() == 0 {
			continue
		}
		xmin := s.xmin.Load()
		if xmin == ^uint64(0) || xmin == 0 || storage.TransactionID(xmin) > limitXmin {
			continue
		}
		out = append(out, int32(i))
	}
	return out
}

// ProcsInTransaction is GetConflictingVirtualXIDs(InvalidTransactionId,
// InvalidOid): every proc slot running a transaction. Replay of a
// tablespace drop that finds temp files conflicts with all of them, since
// any backend may be using the tablespace for temp files
// (ResolveRecoveryConflictWithTablespace). M0149-0031d.
func (m *Manager) ProcsInTransaction() []int32 {
	var out []int32
	for i := range m.procArray.slots {
		if m.procArray.slots[i].inTxn.Load() != 0 {
			out = append(out, int32(i))
		}
	}
	return out
}
