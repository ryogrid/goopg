package xlog

import (
	"path/filepath"
	"testing"
)

// TestConfirmationSavedAtCheckpoint: a subscriber's confirmation that moves
// only confirmed_flush_lsn changes memory and marks the slot dirty; the
// next checkpoint saves it (LogicalConfirmReceivedLocation,
// CheckPointReplicationSlots). A move of restart_lsn is still saved at once.
// Saving on every reply held a PG subscriber's catch-up back by tens of
// seconds with fsync on (AI-20270102-000001-005).
func TestConfirmationSavedAtCheckpoint(t *testing.T) {
	dir := t.TempDir()
	w, err := NewWriter(Config{WALDir: filepath.Join(dir, "pg_wal")})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	slots, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := func() uint64 {
		t.Helper()
		if _, _, err := w.Append([]byte("a change to replicate")); err != nil {
			t.Fatal(err)
		}
		return w.WrittenLSN()
	}
	start := record()
	if _, err := slots.CreateLogical("s", "pgoutput", 5, start); err != nil {
		t.Fatal(err)
	}
	saved := func() (confirmed, restart uint64) {
		t.Helper()
		r, err := OpenSlots(dir)
		if err != nil {
			t.Fatal(err)
		}
		sl, err := r.Get("s")
		if err != nil {
			t.Fatal(err)
		}
		return sl.ConfirmedFlushLSN, sl.RestartLSN
	}

	a := record()
	if err := slots.AdvanceLogicalFeedback("s", a, start); err != nil { // restart cannot move
		t.Fatal(err)
	}
	if sl, _ := slots.Get("s"); sl.ConfirmedFlushLSN != a {
		t.Fatalf("in memory: confirmed %d, want %d", sl.ConfirmedFlushLSN, a)
	}
	if c, _ := saved(); c != start {
		t.Fatalf("a confirmation alone was saved: confirmed %d on disk, want %d", c, start)
	}

	cp := NewCheckpointer(&fakeFlusher{}, w, CheckpointerConfig{PGCompatCheckpoints: true})
	cp.SetSaveSlotsFn(slots.SaveDirty)
	if err := cp.CheckpointNow(); err != nil {
		t.Fatal(err)
	}
	if c, _ := saved(); c != a {
		t.Fatalf("after the checkpoint: confirmed %d on disk, want %d", c, a)
	}

	b := record()
	if err := slots.AdvanceLogicalFeedback("s", b, b); err != nil { // restart moves
		t.Fatal(err)
	}
	if c, r := saved(); c != b || r != b {
		t.Fatalf("a restart_lsn move was not saved at once: confirmed %d, restart %d, want %d", c, r, b)
	}
}
