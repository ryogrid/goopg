package xlog

import "testing"

// TestGetWALAvailability walks the cases of GetWALAvailability (xlog.c) with
// 1MB segments and the write position in segment 10. The expected values are
// worked out by hand from PG's code. M0149-0078b.
func TestGetWALAvailability(t *testing.T) {
	const M = 1024 * 1024
	curr := uint64(10*M + 100)
	at := func(seg uint64) uint64 { return seg*M + 5 }
	def := KeepSettings{MaxWALSizeMB: 4, WALKeepSizeMB: 0, MaxSlotWALKeepSizeMB: -1}
	for _, tc := range []struct {
		name        string
		target      uint64
		set         KeepSettings
		lastRemoved uint64
		want        WALAvailability
	}{
		{"no reservation", 0, def, 0, WALAvailInvalidLSN},
		// max_wal_size 4MB keeps segments from 10-(4+1) = 5.
		{"within max_wal_size", at(8), def, 0, WALAvailReserved},
		{"oldest within max_wal_size", at(5), def, 0, WALAvailReserved},
		{"kept by the slot beyond max_wal_size", at(3), def, 0, WALAvailExtended},
		// max_slot_wal_keep_size 2MB: slots keep from segment 8 only.
		{"past the slot limit, still on disk", at(3), KeepSettings{4, 0, 2, 0}, 2, WALAvailUnreserved},
		{"past the slot limit, removed", at(3), KeepSettings{4, 0, 2, 0}, 3, WALAvailRemoved},
		{"within the slot limit", at(8), KeepSettings{4, 0, 2, 0}, 7, WALAvailReserved},
		// wal_keep_size 8MB keeps from segment 2, overriding the slot limit.
		{"wal_keep_size overrides the slot limit", at(3), KeepSettings{4, 8, 2, 0}, 0, WALAvailExtended},
		// wal_keep_size larger than the WAL written: down to segment 1.
		{"wal_keep_size from segment 1", at(1), KeepSettings{4, 64, 2, 0}, 0, WALAvailExtended},
	} {
		st := WALState{CurrPos: curr, MinSlotLSN: tc.target, LastRemovedSegNo: tc.lastRemoved, SegSize: M, Settings: tc.set}
		if got := GetWALAvailability(tc.target, st); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}

	// Another slot further back is what keeps WAL (XLogGetReplicationSlotMinimumLSN).
	st := WALState{CurrPos: curr, MinSlotLSN: at(2), SegSize: M, Settings: def}
	if got := GetWALAvailability(at(3), st); got != WALAvailExtended {
		t.Errorf("kept by another slot: got %d, want extended", got)
	}
	// The oldest unsummarized LSN keeps WAL too.
	st = WALState{CurrPos: curr, MinSlotLSN: at(8), ExtraKeepLSN: at(3), SegSize: M, Settings: KeepSettings{4, 0, 2, 0}}
	if got := GetWALAvailability(at(3), st); got != WALAvailExtended {
		t.Errorf("kept for summarization: got %d, want extended", got)
	}
}

// TestSafeWALSize is safe_wal_size in pg_get_replication_slots: the bytes left
// before the slot's segment falls out of the larger of
// max_slot_wal_keep_size and wal_keep_size. M0149-0078b.
func TestSafeWALSize(t *testing.T) {
	const M = 1024 * 1024
	curr := uint64(10*M + 100)
	for _, tc := range []struct {
		restart uint64
		set     KeepSettings
		want    int64
	}{
		{8*M + 5, KeepSettings{4, 0, 6, 0}, 15*M - int64(curr)},
		{8*M + 5, KeepSettings{4, 8, 6, 0}, 17*M - int64(curr)},
		{3*M + 5, KeepSettings{4, 0, 2, 0}, 6*M - int64(curr)}, // negative: unreserved
		{0, KeepSettings{4, 0, 1, 0}, 2*M - int64(curr)},       // a slot that reserves no WAL
	} {
		if got := SafeWALSize(tc.restart, curr, tc.set, M); got != tc.want {
			t.Errorf("restart %d %+v: got %d, want %d", tc.restart, tc.set, got, tc.want)
		}
	}
	// Segments smaller than 1MB (goopg's unit tests) count by bytes.
	if got := mbToSegs(1, 512); got != 2048 {
		t.Errorf("mbToSegs(1MB, 512) = %d, want 2048", got)
	}
}

// TestWriterRecordsLastRemovedSegment: XLogGetLastRemovedSegno is the newest
// segment removed or recycled, 0 before the first. M0149-0078b.
func TestWriterRecordsLastRemovedSegment(t *testing.T) {
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: t.TempDir(), SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 5)
	if got := w.LastRemovedSegNo(); got != 0 {
		t.Fatalf("before any removal: %d, want 0", got)
	}
	if _, _, err := w.RemoveOldSegments(uint64(3*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	if got := w.LastRemovedSegNo(); got != 2 {
		t.Fatalf("after removing up to segment 3: %d, want 2", got)
	}
	// A later, smaller removal does not move it back.
	if _, _, err := w.RemoveOldSegments(uint64(segSize + 1)); err != nil {
		t.Fatal(err)
	}
	if got := w.LastRemovedSegNo(); got != 2 {
		t.Fatalf("after a smaller removal: %d, want 2", got)
	}
}

// TestRetainerFollowsLiveSettings: with Settings set, a reload of
// max_slot_wal_keep_size reaches the next Retain. M0149-0078b.
func TestRetainerFollowsLiveSettings(t *testing.T) {
	walDir := t.TempDir()
	const segSize = retentionTestSegSize
	w, err := NewWriter(Config{WALDir: walDir, SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 3)
	slots, err := OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("laggy", SlotPhysical, 1); err != nil {
		t.Fatal(err)
	}
	r := &SlotAwareRetainer{Writer: w, Slots: slots, MaxSlotKeepBytes: 32, Settings: slots.KeepSettings}
	if err := r.Retain(uint64(3*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	if sl, _ := slots.Get("laggy"); sl.Invalidated {
		t.Fatal("invalidated under the default (unlimited) setting: the startup field won")
	}
	slots.SetKeepSettings(KeepSettings{MaxWALSizeMB: 1024, MaxSlotWALKeepSizeMB: 0})
	if err := r.Retain(uint64(3*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	// 0 is a limit that keeps no slot WAL, as in PG (KeepLogSeg); only -1
	// is unlimited. M0149-0072c.
	if sl, _ := slots.Get("laggy"); !sl.Invalidated {
		t.Fatal("max_slot_wal_keep_size 0 did not invalidate the lagging slot")
	}
	// A reload to a positive limit reaches MaxSlotKeepBytes.
	slots.SetKeepSettings(KeepSettings{MaxWALSizeMB: 1024, MaxSlotWALKeepSizeMB: 1})
	if err := r.Retain(uint64(3*segSize + 1)); err != nil {
		t.Fatal(err)
	}
	if r.MaxSlotKeepBytes != 1024*1024 {
		t.Fatalf("MaxSlotKeepBytes = %d after a reload to 1MB, want %d", r.MaxSlotKeepBytes, 1024*1024)
	}
}

// WAL written after the checkpoint record does not count for the lag of a slot:
// KeepLogSeg gets the end of the record.
func TestRetainMeasuresLagAtCheckpoint(t *testing.T) {
	const segSize = int64(1 << 20)
	w, err := NewWriter(Config{WALDir: t.TempDir(), SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendThroughSegment(t, w, segSize, 4)
	slots, err := OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("rep", SlotPhysical, uint64(segSize)+40); err != nil {
		t.Fatal(err)
	}
	slots.SetKeepSettings(KeepSettings{MaxWALSizeMB: 1024, MaxSlotWALKeepSizeMB: 2})
	r := &SlotAwareRetainer{Writer: w, Slots: slots, Settings: slots.KeepSettings}
	invalidated := func(recPtr uint64) bool {
		t.Helper()
		if err := r.RetainAt(recPtr, recPtr); err != nil {
			t.Fatal(err)
		}
		sl, err := slots.Get("rep")
		if err != nil {
			t.Fatal(err)
		}
		return sl.Invalidated
	}
	if invalidated(uint64(3*segSize) + 100) {
		t.Error("the slot is 2 segments behind the checkpoint and was invalidated")
	}
	if !invalidated(uint64(4*segSize) + 100) {
		t.Error("the slot is 3 segments behind the checkpoint and was not invalidated")
	}
}
