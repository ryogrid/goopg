package transam

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

func storageXID(x uint32) storage.TransactionID { return storage.TransactionID(x) }

// TestRollbackAbortsSubtransactions pins M0149-0066 against PG 18.3's
// RecordTransactionAbort → TransactionIdAbortTree: a top-level rollback
// aborts its subtransactions too. goopg recorded only the top-level xid,
// so a row inserted inside a SAVEPOINT of a rolled-back transaction —
// its xmin the subxid — was taken as committed by every reader that does
// not walk the subxact map (index / bitmap heap fetches, the unique
// check): it reappeared in bitmap scans and blocked re-inserting its key.
func TestRollbackAbortsSubtransactions(t *testing.T) {
	m := NewManager()
	tx, err := m.Begin(IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	xid, err := m.AssignXID(tx)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := m.AllocateSubXid(xid)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := m.AllocateSubXid(sub)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Rollback(tx); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		name string
		xid  uint32
	}{{"top", uint32(xid)}, {"sub", uint32(sub)}, {"inner", uint32(inner)}} {
		if !m.HasAbortedXID(storageXID(x.xid)) {
			t.Errorf("%s xid %d not recorded aborted after the top-level rollback", x.name, x.xid)
		}
	}
	tx2, _ := m.Begin(IsolationReadCommitted)
	defer m.Rollback(tx2)
	snap, err := m.SnapshotFor(tx2)
	if err != nil {
		t.Fatal(err)
	}
	if snap.SeesCommittedXID(sub) || snap.SeesCommittedXID(inner) {
		t.Errorf("a later snapshot sees the rolled-back transaction's subxids as committed")
	}
}
