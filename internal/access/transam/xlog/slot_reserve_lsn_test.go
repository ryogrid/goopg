package xlog

import "testing"

// TestPhysicalSlotReserveLSN pins ReplicationSlotReserveWal's choice for a
// physical slot (slot.c): the last checkpoint's redo pointer
// (GetRedoRecPtr), at or below the end of WAL, so 047_checkpoint_physical_slot's
// pg_replication_slot_advance(slot, pg_current_wal_lsn()) right after
// creation succeeds. goopg reserved at end of WAL + 1, above
// pg_current_wal_lsn(), and the advance failed "cannot advance replication
// slot to X, minimum is X+1" (M0149-0079b).
func TestPhysicalSlotReserveLSN(t *testing.T) {
	for _, c := range []struct {
		name                 string
		redo1, written, want uint64
	}{
		{"redo pointer, PG byte LSN", 0x1000400 + 1, 0x1000408, 0x1000400},
		{"redo at end of WAL", 0x1000408 + 1, 0x1000408, 0x1000408},
		{"no checkpoint yet", 0, 0x1000408, 0x1000408},
		{"redo past end of WAL is not trusted", 0x2000000, 0x1000408, 0x1000408},
		{"empty WAL", 0, 0, 1},
	} {
		if got := PhysicalSlotReserveLSN(c.redo1, c.written); got != c.want {
			t.Errorf("%s: PhysicalSlotReserveLSN(%#x, %#x) = %#x, want %#x", c.name, c.redo1, c.written, got, c.want)
		}
		if got := PhysicalSlotReserveLSN(c.redo1, c.written); c.written > 0 && got > c.written {
			t.Errorf("%s: reserved %#x above the end of WAL %#x", c.name, got, c.written)
		}
	}
}
