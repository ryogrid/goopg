package xlog

import (
	"path/filepath"
	"testing"
)

// TestRetainKeepsReservedSlotsWALBesideUnreservedSlot: a physical slot that
// has not reserved WAL has restart_lsn 0. It must not hide the other slots
// from the WAL removal, which reads 0 as "no slot needs WAL", and it holds
// back none itself (ReplicationSlotsComputeRequiredLSN, slot.c). M0149-0078a.
func TestRetainKeepsReservedSlotsWALBesideUnreservedSlot(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 5)
	slots, err := OpenSlots(filepath.Dir(walDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("unreserved", SlotPhysical, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("reserved", SlotPhysical, uint64(2*segSize)); err != nil {
		t.Fatal(err)
	}
	// The registry is a map: call it often enough to visit the two slots in
	// both orders, because a bug can show in only one of them.
	for i := 0; i < 200; i++ {
		if got := slots.MinRestartLSN(); got != uint64(2*segSize) {
			t.Fatalf("MinRestartLSN = %d, want the reserved slot's %d", got, 2*segSize)
		}
	}
	r := &SlotAwareRetainer{Writer: w, Slots: slots}
	if err := r.Retain(uint64(5*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	if got := segmentNames(t, walDir); len(got) == 0 || got[0] != formatSegmentName(2) {
		t.Fatalf("segments = %v, want the oldest to be %s", got, formatSegmentName(2))
	}

	// Alone, the unreserved slot keeps nothing.
	if err := slots.Drop("reserved"); err != nil {
		t.Fatal(err)
	}
	if got := slots.MinRestartLSN(); got != 0 {
		t.Fatalf("MinRestartLSN with only an unreserved slot = %d, want 0", got)
	}
	if err := r.Retain(uint64(5*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	if got := segmentNames(t, walDir); len(got) == 0 || got[0] != formatSegmentName(5) {
		t.Fatalf("segments = %v, want the oldest to be %s", got, formatSegmentName(5))
	}
}

// TestUnreservedSlotHasNoLag: restart_lsn 0 is not a position, so the slot is
// neither invalidated nor warned about, however much WAL there is. Its first
// standby reply reserves WAL, and from then on it counts. M0149-0078a.
func TestUnreservedSlotHasNoLag(t *testing.T) {
	walDir := filepath.Join(t.TempDir(), "pg_wal")
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 3)
	slots, err := OpenSlots(filepath.Dir(walDir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("u", SlotPhysical, 0); err != nil {
		t.Fatal(err)
	}
	// 3000 is inside the warning range of a slot at position 0
	// (TestSlotAwareRetainerEmitsLagWarning); 32 is far past the limit.
	for _, limit := range []int64{3000, 32} {
		logs := newLogCapture()
		r := &SlotAwareRetainer{Writer: w, Slots: slots, MaxSlotKeepBytes: limit, Logger: logs.logger()}
		if err := r.Retain(uint64(3*segSize + 1)); err != nil {
			t.Fatal(err)
		}
		if sl, _ := slots.Get("u"); sl.Invalidated {
			t.Fatalf("limit %d: the unreserved slot was invalidated", limit)
		}
		for _, e := range logs.entries() {
			if e["event"] == EventSlotLagWarning {
				t.Errorf("limit %d: lag warning for the unreserved slot: %v", limit, e)
			}
		}
	}
	if err := slots.AdvanceConfirmedFlushLSN("u", 10); err != nil {
		t.Fatal(err)
	}
	if got := slots.MinRestartLSN(); got != 10 {
		t.Fatalf("MinRestartLSN after the first reply = %d, want 10", got)
	}
	if inv, err := slots.InvalidateLagging(w.WrittenLSN(), 32); err != nil || len(inv) != 1 {
		t.Fatalf("invalidated after the first reply = %v, %v; want [u]", inv, err)
	}
}
