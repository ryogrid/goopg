package xlog

import "testing"

// TestSlotFailoverSyncedTemporaryPersist: failover and synced survive a
// restart in PG's state-file bytes, and a slot that is not RS_PERSISTENT
// is dropped at startup, as RestoreSlotFromDisk does. M0149-0038.
func TestSlotFailoverSyncedTemporaryPersist(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLogical("fo", "pgoutput", 5, 0x1000); err != nil {
		t.Fatal(err)
	}
	if err := s.SetFailover("fo", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSynced("tmp", "test_decoding", 5, false, true, 0x2000, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSynced("ready", "test_decoding", 5, false, true, 0x3000, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSlot("ready", func(sl *Slot) bool { sl.Temporary = false; return true }); err != nil {
		t.Fatal(err)
	}

	s2, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Get("tmp"); err != ErrSlotNotFound {
		t.Fatalf("temporary synced slot after restart: err = %v, want ErrSlotNotFound", err)
	}
	fo, err := s2.Get("fo")
	if err != nil {
		t.Fatal(err)
	}
	if !fo.Failover || fo.Synced || fo.Temporary {
		t.Fatalf("fo after restart: failover=%v synced=%v temporary=%v", fo.Failover, fo.Synced, fo.Temporary)
	}
	ready, err := s2.Get("ready")
	if err != nil {
		t.Fatal(err)
	}
	if !ready.Failover || !ready.Synced || ready.Temporary || ready.Kind != SlotLogical || ready.Plugin != "test_decoding" {
		t.Fatalf("ready after restart: %+v", ready)
	}
}

// TestCreateSyncedReservesWAL: reserve_wal_for_local_slot — the synced
// slot's restart_lsn is the remote one unless the oldest LSN this server
// keeps (min of the redo pointer and the slots' minimum) is later.
func TestCreateSyncedReservesWAL(t *testing.T) {
	cases := []struct {
		name                 string
		otherSlot            uint64 // an existing slot's restart_lsn, 0 = none
		remote, redo, expect uint64
	}{
		{"remote ahead of redo", 0, 0x5000, 0x4000, 0x5000},
		{"redo ahead of remote", 0, 0x3000, 0x4000, 0x4000},
		{"slot minimum holds WAL before redo", 0x3800, 0x3000, 0x4000, 0x3800},
		{"no redo", 0, 0x3000, 0, 0x3000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := OpenSlots(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if c.otherSlot != 0 {
				if _, err := s.Create("phys", SlotPhysical, c.otherSlot); err != nil {
					t.Fatal(err)
				}
			}
			sl, err := s.CreateSynced("syn", "pgoutput", 5, false, true, c.remote, c.redo)
			if err != nil {
				t.Fatal(err)
			}
			if sl.RestartLSN != c.expect {
				t.Fatalf("restart_lsn = %X, want %X", sl.RestartLSN, c.expect)
			}
			if !sl.Synced || !sl.Temporary || !sl.Failover || sl.ConfirmedFlushLSN != 0 {
				t.Fatalf("new synced slot: %+v", sl)
			}
		})
	}
}
