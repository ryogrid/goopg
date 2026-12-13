package xlog

import (
	"path/filepath"
	"testing"
)

// TestRetainZeroSlotKeepSizeInvalidates: max_slot_wal_keep_size = 0 is a limit
// that keeps no WAL for slots, so a slot behind the redo pointer's segment is
// invalidated (KeepLogSeg: `if (max_slot_wal_keep_size_mb >= 0)`, xlog.c).
// Only -1 means no limit. 040 sets 64kB on a standby, which the MB GUC rounds
// to 0, and expects its synced slot invalidated with wal_removed at the next
// restartpoint; goopg used to read 0 as no limit. M0149-0072c.
func TestRetainZeroSlotKeepSizeInvalidates(t *testing.T) {
	for _, tc := range []struct {
		mb          int64
		invalidated bool
	}{
		{-1, false},
		{0, true},
	} {
		walDir := filepath.Join(t.TempDir(), "pg_wal")
		const segSize = retentionTestSegSize
		w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
		if err != nil {
			t.Fatal(err)
		}
		appendThroughSegment(t, w, segSize, 5)
		slots, err := OpenSlots(filepath.Dir(walDir))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := slots.Create("lagging", SlotPhysical, uint64(2*segSize)); err != nil {
			t.Fatal(err)
		}
		set := KeepSettings{MaxWALSizeMB: 1024, MaxSlotWALKeepSizeMB: tc.mb}
		r := &SlotAwareRetainer{Writer: w, Slots: slots, Settings: func() KeepSettings { return set }}
		if err := r.Retain(uint64(5*segSize + 1)); err != nil {
			t.Fatal(err)
		}
		got, err := slots.Get("lagging")
		if err != nil {
			t.Fatal(err)
		}
		if got.Invalidated != tc.invalidated {
			t.Errorf("max_slot_wal_keep_size=%d: invalidated=%v, want %v", tc.mb, got.Invalidated, tc.invalidated)
		}
		w.Close()
	}
}
