package transam

import (
	"reflect"
	"testing"
)

// TestReplOriginProgress pins origin.c's progress rules: setup makes an entry
// once and keeps its progress, positions never move backwards, and an origin
// that was never set up, or was dropped, is not brought back by a late
// advance. M0149-0081b.
func TestReplOriginProgress(t *testing.T) {
	m := NewManager()
	check := func(when string, want ...ReplOriginState) {
		t.Helper()
		if got := m.ReplOriginStates(); len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Errorf("%s: %+v, want %+v", when, got, want)
		}
	}
	m.AdvanceReplOrigin(7, 10, 20)
	check("advance without setup")
	if m.SetupReplOrigin(0) {
		t.Error("InvalidRepOriginId was set up")
	}
	if !m.SetupReplOrigin(7) || !m.SetupReplOrigin(3) {
		t.Error("setup did not make an entry")
	}
	m.AdvanceReplOrigin(7, 10, 20)
	if m.SetupReplOrigin(7) {
		t.Error("a second setup made a new entry")
	}
	check("after a second setup", ReplOriginState{ID: 3}, ReplOriginState{ID: 7, RemoteLSN: 10, LocalLSN: 20})
	m.AdvanceReplOrigin(7, 5, 30)
	check("only the local position moved", ReplOriginState{ID: 3}, ReplOriginState{ID: 7, RemoteLSN: 10, LocalLSN: 30})
	m.DropReplOrigin(7)
	m.AdvanceReplOrigin(7, 50, 60)
	check("advance after the drop", ReplOriginState{ID: 3})
}

// TestDetachClearsTxnOrigin: once a transaction is prepared, neither the next
// transaction in its old slot nor the prepared one has its origin. The slot
// used to keep it, so a local transaction could commit under it. M0149-0081b.
func TestDetachClearsTxnOrigin(t *testing.T) {
	m := NewManager()
	tx, err := m.Begin(IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	m.SetTxnOrigin(tx, 7)
	m.SetTxnOriginProgress(tx, 100, 1)
	xid, err := m.AssignXID(tx)
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := m.TxnOriginOfXID(xid); !ok || o.ID != 7 || o.LSN != 100 {
		t.Fatalf("before the prepare: %+v, %v", o, ok)
	}
	prepared, err := m.DetachToDedicatedSlot(tx)
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := m.TxnOriginOfXID(xid); ok {
		t.Errorf("the prepared transaction has origin %+v", o)
	}
	next, err := m.Begin(IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	if next.Handle != tx.Handle {
		t.Fatalf("the next transaction got slot %d, want the released slot %d", next.Handle, tx.Handle)
	}
	nextXID, err := m.AssignXID(next)
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := m.TxnOriginOfXID(nextXID); ok {
		t.Errorf("a local transaction has origin %+v", o)
	}
	// The session that finishes the prepared transaction supplies its own.
	m.SetTxnOrigin(prepared, 9)
	if o, ok := m.TxnOriginOfXID(xid); !ok || o.ID != 9 {
		t.Errorf("finishing: %+v, %v; want origin 9", o, ok)
	}
}
