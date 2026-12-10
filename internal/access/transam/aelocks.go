package transam

import "github.com/goopg/goopg/internal/storage"

// MarkAccessExclusiveLocked records that the top-level transaction xid took
// and logged an AccessExclusiveLock (MyXactFlags |=
// XACT_FLAGS_ACQUIREDACCESSEXCLUSIVELOCK); its commit or abort record then
// carries XACT_XINFO_HAS_AE_LOCKS. M0149-0031a.
func (m *Manager) MarkAccessExclusiveLocked(xid storage.TransactionID) {
	if xid == 0 {
		return
	}
	m.aeLocked.Store(xid, struct{}{})
}

// TakeAccessExclusiveLocked reports whether xid was marked and forgets it.
func (m *Manager) TakeAccessExclusiveLocked(xid storage.TransactionID) bool {
	_, ok := m.aeLocked.LoadAndDelete(xid)
	return ok
}
