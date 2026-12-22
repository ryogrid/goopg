package transam

import "testing"

// TestSetReplOriginRemote: replorigin_advance with go_backward takes a free
// entry, may move remote_lsn backwards and leaves local_lsn alone; without
// go_backward it only moves forwards; a full array refuses a new origin.
func TestSetReplOriginRemote(t *testing.T) {
	m := NewManager()
	if !m.SetReplOriginRemote(3, 100, true, 10) {
		t.Fatal("no entry taken")
	}
	m.AdvanceReplOrigin(3, 0, 500)
	if !m.SetReplOriginRemote(3, 50, true, 10) {
		t.Fatal("refused")
	}
	if r, _ := m.ReplOriginProgress(3); r != 50 {
		t.Fatalf("remote = %d, want 50", r)
	}
	m.SetReplOriginRemote(3, 40, false, 10)
	if r, _ := m.ReplOriginProgress(3); r != 50 {
		t.Fatalf("forward-only set moved back to %d", r)
	}
	if st := m.ReplOriginStates(); len(st) != 1 || st[0].LocalLSN != 500 {
		t.Fatalf("states = %+v", st)
	}
	if m.SetReplOriginRemote(4, 1, true, 1) {
		t.Fatal("full array took a new origin")
	}
}
