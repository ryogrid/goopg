package transam

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

// TestReplOriginCheckpointRoundTrip pins origin.c's
// CheckPointReplicationOrigin / StartupReplicationOrigin file: the magic,
// one 16-byte ReplicationStateOnDisk per origin and a CRC-32C; a restart
// gets each remote_lsn back with no local_lsn, every saved local_lsn was
// flushed first, and redo then moves an origin forward (never back) and
// creates one the file did not hold. M0149-0056d.
func TestReplOriginCheckpointRoundTrip(t *testing.T) {
	dir := t.TempDir()
	m := NewManager()
	m.SetupReplOrigin(7)
	m.SetupReplOrigin(3)
	m.AdvanceReplOrigin(7, 0x1783310, 0x5000)
	m.AdvanceReplOrigin(3, 0x200, 0)
	var flushed []uint64
	if err := m.CheckPointReplicationOrigin(dir, func(lsn uint64) error { flushed = append(flushed, lsn); return nil }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(flushed, []uint64{0x5000}) {
		t.Errorf("flushed %#x, want [0x5000]", flushed)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ReplOriginCheckpointFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 4+2*16+4 || binary.LittleEndian.Uint32(raw) != 0x1257DADE {
		t.Fatalf("file is %d bytes, magic %#x", len(raw), binary.LittleEndian.Uint32(raw))
	}
	if _, err := os.Stat(filepath.Join(dir, ReplOriginCheckpointFile+".tmp")); !os.IsNotExist(err) {
		t.Errorf("temporary file left behind: %v", err)
	}

	r := NewManager()
	if err := r.StartupReplicationOrigin(dir); err != nil {
		t.Fatal(err)
	}
	want := []ReplOriginState{{ID: 3, RemoteLSN: 0x200}, {ID: 7, RemoteLSN: 0x1783310}}
	if got := r.ReplOriginStates(); !reflect.DeepEqual(got, want) {
		t.Errorf("restored %+v, want %+v", got, want)
	}
	r.RedoAdvanceReplOrigin(7, 0x100, 0x6000) // older remote: stays
	r.RedoAdvanceReplOrigin(5, 0x900, 0x7000) // not in the file: created
	if lsn, ok := r.ReplOriginProgress(7); !ok || lsn != 0x1783310 {
		t.Errorf("origin 7 progress = %#x %v", lsn, ok)
	}
	if lsn, ok := r.ReplOriginProgress(5); !ok || lsn != 0x900 {
		t.Errorf("origin 5 progress = %#x %v", lsn, ok)
	}
	if _, ok := r.ReplOriginProgress(4); ok {
		t.Error("origin 4 has progress")
	}
	// A setup after redo keeps the progress.
	if r.SetupReplOrigin(5) {
		t.Error("setup replaced a redone origin")
	}

	// No file: nothing restored, no error.
	if err := NewManager().StartupReplicationOrigin(t.TempDir()); err != nil {
		t.Errorf("missing file: %v", err)
	}
	// A flipped byte fails the CRC; a wrong magic is refused.
	bad := append([]byte(nil), raw...)
	bad[10] ^= 1
	if err := os.WriteFile(filepath.Join(dir, ReplOriginCheckpointFile), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewManager().StartupReplicationOrigin(dir); err == nil || !strings.Contains(err.Error(), "wrong checksum") {
		t.Errorf("corrupt file: %v", err)
	}
	bad = append([]byte(nil), raw...)
	bad[0] ^= 1
	if err := os.WriteFile(filepath.Join(dir, ReplOriginCheckpointFile), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewManager().StartupReplicationOrigin(dir); err == nil || !strings.Contains(err.Error(), "wrong magic") {
		t.Errorf("wrong magic: %v", err)
	}
	// An empty state set is the magic and the CRC alone.
	if err := NewManager().CheckPointReplicationOrigin(dir, nil); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, ReplOriginCheckpointFile)); len(raw) != 8 {
		t.Errorf("empty checkpoint file is %d bytes, want 8", len(raw))
	}
}
