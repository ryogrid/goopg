package transam

import (
	"slices"
	"math"
	"testing"
)

// TestAcquireConnSlotSurvivesCursorWraparound is the review/260831-2 TA-4
// guard. AcquireConnSlot's rotating cursor is a free-running atomic.Int32, so
// after 2^31 cumulative connections it wraps negative — and `1 + (start+off) %
// int32(sz-1)` is then zero or negative, which either hands out the reserved
// slot 0 or panics with a negative index. A long-lived server does reach that
// count.
func TestAcquireConnSlotSurvivesCursorWraparound(t *testing.T) {
	m := NewManager()
	// Park the cursor just below the wrap so the loop below crosses it.
	m.connSlotCursor.Store(math.MaxInt32 - 2)

	for i := 0; i < 8; i++ {
		p, err := m.AcquireConnSlot()
		if err != nil {
			t.Fatalf("acquire %d across the cursor wrap: %v", i, err)
		}
		if p <= 0 || int(p) >= len(m.procArray.slots) {
			t.Fatalf("acquire %d returned slot %d, outside the valid range [1, %d)", i, p, len(m.procArray.slots))
		}
		m.ReleaseConnSlot(p)
	}
}

// An internal transaction, as VACUUM's, does not get the slot of a connection
// that is between two transactions, and no connection gets the slot of an
// internal transaction. Sharing one, each would end the other's transaction.
func TestInternalTransactionHasItsOwnSlot(t *testing.T) {
	m := NewManager()
	m.connSlotCursor.Store(-1) // start with slot 1, as Begin does
	var conns []int32
	for range 5 {
		slot, err := m.AcquireConnSlot()
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, slot)
	}
	for range 3 {
		internal, err := m.Begin(IsolationReadCommitted)
		if err != nil {
			t.Fatal(err)
		}
		at := int32(internal.Handle) - 1
		if slices.Contains(conns, at) {
			t.Fatalf("the internal transaction is in slot %d of a connection", at)
		}
		m.connSlotCursor.Store(at - 2) // the next to be tried is at
		slot, err := m.AcquireConnSlot()
		if err != nil {
			t.Fatal(err)
		}
		if slot == at {
			t.Fatalf("a connection got slot %d of the internal transaction", at)
		}
		m.ReleaseConnSlot(slot)

		tx, err := m.Begin(IsolationReadCommitted, conns[0])
		if err != nil {
			t.Fatal(err)
		}
		xid, err := m.AssignXID(tx)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Commit(internal); err != nil {
			t.Fatal(err)
		}
		if _, running := m.runningXIDs(); !slices.Contains(running, xid) {
			t.Fatal("the end of the internal transaction ended the connection's")
		}
		if err := m.Commit(tx); err != nil {
			t.Fatal(err)
		}
		m.connSlotCursor.Store(at - 2)
		if slot, err = m.AcquireConnSlot(); err != nil || slot != at {
			t.Fatalf("slot %d is not free after its transaction: got %d, %v", at, slot, err)
		}
		m.ReleaseConnSlot(slot)
	}
}

// Connections cannot take all slots: a statement such as VACUUM still finds one
// for its own transaction.
func TestConnectionsLeaveSlotsForInternalTransactions(t *testing.T) {
	m := NewManager()
	conns := 0
	for ; conns < ConnSlotCount; conns++ {
		if _, err := m.AcquireConnSlot(); err != nil {
			break
		}
	}
	if conns == ConnSlotCount {
		t.Fatal("every slot went to a connection")
	}
	for i := range reservedInternalSlots {
		if _, err := m.Begin(IsolationReadCommitted); err != nil {
			t.Fatalf("internal transaction %d with %d connections: %v", i+1, conns, err)
		}
	}
}
