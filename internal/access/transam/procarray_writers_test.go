package transam

import (
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// The bits of ProcArray.writing follow the xids in the slots, also for a transaction
// that moves to another slot when it is prepared.
func TestProcArrayWriters(t *testing.T) {
	m := NewManager()
	check := func(what string, want ...storage.TransactionID) {
		t.Helper()
		var got, all []storage.TransactionID
		m.procArray.writers(func(xid storage.TransactionID) { got = append(got, xid) })
		for i := range m.procArray.slots {
			if xid := m.procArray.slots[i].xid.Load(); xid != 0 {
				all = append(all, storage.TransactionID(xid))
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) || len(all) != len(want) {
			t.Fatalf("%s: writers %v, in the slots %v, want %v", what, got, all, want)
		}
		for i := range m.procArray.writing {
			if n := m.procArray.writing[i].Load(); len(want) == 0 && n != 0 {
				t.Fatalf("%s: bits %x of word %d are left", what, n, i)
			}
		}
	}
	begin := func(slot int32) Transaction {
		t.Helper()
		tx, err := m.Begin(IsolationReadCommitted, slot)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	assign := func(tx Transaction) storage.TransactionID {
		t.Helper()
		xid, err := m.AssignXID(tx)
		if err != nil {
			t.Fatal(err)
		}
		return xid
	}
	a, b := begin(3), begin(900)
	check("no xid")
	xa := assign(a)
	xb := assign(b)
	check("both", xa, xb)
	prepared, err := m.DetachToDedicatedSlot(b)
	if err != nil {
		t.Fatal(err)
	}
	check("prepared", xa, xb)
	if err := m.Commit(a); err != nil {
		t.Fatal(err)
	}
	check("one ended", xb)
	if err := m.Rollback(prepared); err != nil {
		t.Fatal(err)
	}
	check("both ended")
}
