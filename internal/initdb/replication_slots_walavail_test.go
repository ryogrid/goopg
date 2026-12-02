package initdb

import (
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestSlotWALColumns pins how pg_get_replication_slots (slotfuncs.c) turns a
// slot's WAL availability into wal_status and safe_wal_size. M0149-0078b.
func TestSlotWALColumns(t *testing.T) {
	const M = 1024 * 1024
	st := &xlog.WALState{CurrPos: 10*M + 100, MinSlotLSN: 3*M + 5, SegSize: M,
		Settings: xlog.KeepSettings{MaxWALSizeMB: 4, MaxSlotWALKeepSizeMB: -1}}
	limited := *st
	limited.Settings.MaxSlotWALKeepSizeMB = 2
	limited.LastRemovedSegNo = 3
	null := catalog.VirtualNull
	for _, tc := range []struct {
		name             string
		slot             xlog.Slot
		st               *xlog.WALState
		status, safeSize string
	}{
		{"no reservation, no limit", xlog.Slot{}, st, null, null},
		{"no reservation, a limit", xlog.Slot{}, &limited, null, "-7340132"}, // (0+2+1)MB - curr
		{"extended, no limit", xlog.Slot{RestartLSN: 3*M + 5}, st, "extended", null},
		{"removed under a limit", xlog.Slot{RestartLSN: 3*M + 5}, &limited, "lost", null},
		{"invalidated", xlog.Slot{RestartLSN: 3*M + 5, Invalidated: true}, &limited, "lost", null},
		// A walsender still holds it: unreserved, and safe_wal_size counts.
		{"invalidated, held", xlog.Slot{RestartLSN: 3*M + 5, Invalidated: true, ActivePID: 7}, &limited, "unreserved", "-4194404"},
		{"no WAL writer", xlog.Slot{RestartLSN: 3*M + 5}, nil, "reserved", null},
	} {
		status, safe := slotWALColumns(tc.slot, tc.st)
		if status != tc.status || safe != tc.safeSize {
			t.Errorf("%s: (%q, %q), want (%q, %q)", tc.name, status, safe, tc.status, tc.safeSize)
		}
	}
}

// TestReplicationSlotsViewReadsRemovedSegments: the view takes the oldest
// segment on disk from the WAL writer (XLogGetLastRemovedSegno), so a slot
// whose WAL is past its limit shows unreserved while the segment is still
// there and lost once it is removed, even before anything invalidates the
// slot. M0149-0078b.
func TestReplicationSlotsViewReadsRemovedSegments(t *testing.T) {
	const segSize = 512
	dir := t.TempDir()
	w, err := xlog.NewWriter(xlog.Config{WALDir: filepath.Join(dir, "pg_wal"), SegmentSize: segSize})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for w.WrittenLSN() < 6*segSize {
		if _, _, err := w.Append(make([]byte, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.FlushUpTo(w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	slots, err := xlog.OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("s", xlog.SlotPhysical, 2*segSize+10); err != nil {
		t.Fatal(err)
	}
	// max_slot_wal_keep_size 0: slots keep nothing back.
	slots.SetKeepSettings(xlog.KeepSettings{MaxWALSizeMB: 1024, MaxSlotWALKeepSizeMB: 0})
	cat := catalog.NewInMemory()
	if err := registerReplicationSlotsView(cat, slots, w); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_replication_slots"})
	if !ok {
		t.Fatal("view not registered")
	}
	status := func() string { return tbl.VirtualRows()[0][12] }
	if got := status(); got != "unreserved" {
		t.Fatalf("before removal: %q, want unreserved", got)
	}
	if _, _, err := w.RemoveOldSegments(4*segSize + 1); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != "lost" {
		t.Fatalf("after segment 2 was removed: %q, want lost", got)
	}
}
