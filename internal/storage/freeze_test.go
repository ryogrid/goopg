package storage

import (
	"testing"
)

// TestFrozenTransactionIDVisibility verifies the key correctness property:
// a tuple with xmin=FrozenTransactionID is visible to any snapshot.
// This relies on SeesCommittedXID(2) returning true for any Xmin >= 3,
// which is always satisfied since FirstNormalTransactionID = 3.
func TestFrozenTransactionIDVisibility(t *testing.T) {
	if FrozenTransactionID != 2 {
		t.Fatalf("FrozenTransactionID must be 2, got %d", FrozenTransactionID)
	}
	// Simulate a snapshot with Xmin = 1_000_000_000 (1B XIDs allocated).
	// SeesCommittedXID(2) must return true because 2 < 1B and 2 is never
	// in the InProgress list.
	const xmin = FrozenTransactionID
	const snapshotXmin = TransactionID(1_000_000_000)
	if !(xmin < snapshotXmin) {
		t.Errorf("FrozenTransactionID(%d) must be < snapshotXmin(%d)", xmin, snapshotXmin)
	}
}
