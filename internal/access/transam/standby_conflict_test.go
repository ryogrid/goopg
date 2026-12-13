package transam

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestProcsWithXminAtOrBefore: a backend whose snapshot xmin is at or
// before a replayed record's conflict horizon conflicts with it; one whose
// xmin follows the horizon, or that holds no snapshot, does not.
// M0149-0031a.
func TestProcsWithXminAtOrBefore(t *testing.T) {
	m := NewManager()
	m.procArray.slots[3].inTxn.Store(1)
	m.procArray.slots[3].xmin.Store(100)
	m.procArray.slots[4].inTxn.Store(1)
	m.procArray.slots[4].xmin.Store(200)
	m.procArray.slots[5].inTxn.Store(1)
	m.procArray.slots[5].xmin.Store(^uint64(0))
	got := m.ProcsWithXminAtOrBefore(storage.TransactionID(150))
	if len(got) != 1 || got[0] != 3 {
		t.Fatalf("conflicting procs at horizon 150 = %v, want [3]", got)
	}
	if got := m.ProcsWithXminAtOrBefore(storage.TransactionID(200)); len(got) != 2 {
		t.Fatalf("conflicting procs at horizon 200 = %v, want [3 4]", got)
	}
}
