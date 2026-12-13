package xlog

import (
	"path/filepath"
	"testing"
)

// TestShutdownCheckpointLimitsSavedSlots: from the shutdown checkpoint on, a
// logical slot is never saved with a position past the start of the
// checkpoint record, even when the subscriber confirms that record
// (038_save_logical_slots_shutdown). A confirmation below the limit that
// arrives after the checkpoint is still saved: losing it could make a goopg
// subscriber apply a transaction twice. An online checkpoint sets no limit.
// M0149-0083b.
func TestShutdownCheckpointLimitsSavedSlots(t *testing.T) {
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
	for _, name := range []string{"caught_up", "behind"} {
		if _, err := slots.CreateLogical(name, "pgoutput", 5, start); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := slots.Create("phys", SlotPhysical, start); err != nil {
		t.Fatal(err)
	}

	calls, limit := 0, uint64(0)
	cp := NewCheckpointer(&fakeFlusher{}, w, CheckpointerConfig{PGCompatCheckpoints: true})
	cp.SetShutdownSlotsFn(func(lsn uint64) {
		calls++
		limit = lsn
		if got := w.WrittenLSN(); got != lsn {
			t.Errorf("the limit is %d but WAL already ends at %d: the record was written first", lsn, got)
		}
		slots.LimitSavedLSNs(lsn)
	})
	if err := cp.CheckpointNow(); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Error("an online checkpoint limited the slots")
	}
	middle := record()
	last := record()
	if err := slots.AdvanceLogicalFeedback("caught_up", last, last); err != nil {
		t.Fatal(err)
	}
	if err := cp.CheckpointShutdown(); err != nil {
		t.Fatal(err)
	}
	end := w.WrittenLSN()
	if calls != 1 || limit != last || end <= limit {
		t.Fatalf("calls %d, limit %d, WAL end %d; want 1 call with limit %d before the end", calls, limit, end, last)
	}

	// The walsenders are still connected.
	if err := slots.AdvanceLogicalFeedback("caught_up", end, end); err != nil {
		t.Fatal(err)
	}
	if err := slots.AdvanceLogicalFeedback("behind", middle, middle); err != nil {
		t.Fatal(err)
	}
	if err := slots.AdvanceConfirmedFlushLSN("phys", end); err != nil {
		t.Fatal(err)
	}
	if sl, _ := slots.Get("caught_up"); sl.ConfirmedFlushLSN != end {
		t.Errorf("in memory: confirmed %d, want %d", sl.ConfirmedFlushLSN, end)
	}
	reopened, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]uint64{"caught_up": limit, "behind": middle, "phys": end} {
		sl, err := reopened.Get(name)
		if err != nil || sl.ConfirmedFlushLSN != want || sl.RestartLSN != want {
			t.Errorf("%s saved at confirmed %d, restart %d (%v); want %d", name, sl.ConfirmedFlushLSN, sl.RestartLSN, err, want)
		}
	}
}
