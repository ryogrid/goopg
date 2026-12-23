package xlog

import (
	"errors"
	"strings"
	"testing"
)

// TestSlotsCheckStartupRequirements pins RestoreSlotFromDisk's startup
// refusal (slot.c), M0149-0039: a logical slot below wal_level logical, or on a
// standby with hot_standby off, stops the server with PG's message and hint; a
// primary, or a standby with hot_standby on, is fine.
func TestSlotsCheckStartupRequirements(t *testing.T) {
	s, err := OpenSlots(t.TempDir())
	if err != nil {
		t.Fatalf("OpenSlots: %v", err)
	}
	if _, err := s.Create("phys", SlotPhysical, 0); err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.m["logi"] = &Slot{Name: "logi", Kind: SlotLogical}

	for _, tc := range []struct {
		wal               string
		standby, hot      bool
		wantMsg, wantHint string
	}{
		{"logical", false, false, "", ""},
		{"replica", false, true, `logical replication slot "logi" exists, but "wal_level" < "logical"`, `Change "wal_level" to be "logical" or higher.`},
		{"minimal", true, true, `logical replication slot "logi" exists, but "wal_level" < "logical"`, `Change "wal_level" to be "logical" or higher.`},
		{"logical", true, true, "", ""},
		{"logical", true, false, `logical replication slot "logi" exists on the standby, but "hot_standby" = "off"`, `Change "hot_standby" to be "on".`},
	} {
		err := s.CheckStartupRequirements(tc.wal, tc.standby, tc.hot)
		var se *SlotStartupError
		if tc.wantMsg == "" {
			if err != nil {
				t.Errorf("%+v: unexpected %v", tc, err)
			}
			continue
		}
		if !errors.As(err, &se) || se.Msg != tc.wantMsg || !strings.EqualFold(se.Hint, tc.wantHint) {
			t.Errorf("%+v: got %#v, want %q / %q", tc, err, tc.wantMsg, tc.wantHint)
		}
	}
}

// TestSlotsHorizonConflictsAndInvalidate pins RS_INVAL_HORIZON (slot.c
// DetermineSlotInvalidationCause), M0149-0039: only valid logical slots of
// the record's database (or any, for a shared catalog) whose catalog_xmin the
// horizon passes conflict; an active one is not marked until released; the
// cause survives as rows_removed in the state file.
func TestSlotsHorizonConflictsAndInvalidate(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSlots(dir)
	if err != nil {
		t.Fatalf("OpenSlots: %v", err)
	}
	for _, n := range []string{"a", "b", "c"} {
		if _, err := s.CreateLogical(n, "test_decoding", 16384, 100); err != nil {
			t.Fatalf("CreateLogical: %v", err)
		}
	}
	_ = s.AdvanceCatalogXmin("a", 700)
	_ = s.AdvanceCatalogXmin("b", 800)
	_ = s.AdvanceCatalogXmin("c", 700)
	s.m["c"].DatabaseOID = 5
	got := s.HorizonConflicts(16384, 750)
	if len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("HorizonConflicts(16384, 750) = %v, want [a]", got)
	}
	if got := s.HorizonConflicts(0, 750); len(got) != 2 {
		t.Fatalf("HorizonConflicts(shared, 750) = %d slots, want 2 (a, c)", len(got))
	}
	s.m["a"].ActivePID = 42
	if done, _ := s.InvalidateHorizon("a"); done {
		t.Fatalf("an active slot was invalidated")
	}
	s.m["a"].ActivePID = 0
	if done, err := s.InvalidateHorizon("a"); !done || err != nil {
		t.Fatalf("InvalidateHorizon(a) = %v, %v", done, err)
	}
	if _, err := s.Copy("a", "a_copy", true, ""); err == nil || err.Error() != `cannot copy invalidated replication slot "a"` {
		t.Fatalf("Copy(invalidated) err = %v", err)
	}
	cp, err := s.Copy("b", "b_copy", true, "")
	if err != nil || cp.CatalogXmin != 800 || cp.RestartLSN != 100 || cp.Plugin != "test_decoding" {
		t.Fatalf("Copy(b) = %+v, %v", cp, err)
	}
	if _, err := s.Copy("b", "b_phys", false, ""); err == nil {
		t.Fatalf("copying a logical slot as physical succeeded")
	}
	re, err := OpenSlots(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	a, _ := re.Get("a")
	if !a.Invalidated || a.InvalidationCause != SlotInvalidationCauseHorizon {
		t.Fatalf("after restart a = invalidated %v cause %q, want rows_removed", a.Invalidated, a.InvalidationCause)
	}
}

// TestSlotsWalLevelInvalidation pins RS_INVAL_WAL_LEVEL, M0149-0039: every
// valid logical slot conflicts (physical ones never do), an active slot is
// not marked until released, and wal_level_insufficient survives a restart
// as RS_INVAL_WAL_LEVEL in the state file.
func TestSlotsWalLevelInvalidation(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSlots(dir)
	if err != nil {
		t.Fatalf("OpenSlots: %v", err)
	}
	if _, err := s.Create("phys", SlotPhysical, 0); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, n := range []string{"l1", "l2"} {
		if _, err := s.CreateLogical(n, "test_decoding", 16384, 100); err != nil {
			t.Fatalf("CreateLogical: %v", err)
		}
	}
	if got := s.LogicalConflicts(); len(got) != 2 || got[0].Name != "l1" || got[1].Name != "l2" {
		t.Fatalf("LogicalConflicts = %v, want [l1 l2]", got)
	}
	s.m["l2"].ActivePID = 7
	if done, _ := s.InvalidateLogical("l2", SlotInvalidationCauseWalLevel); done {
		t.Fatalf("an active slot was invalidated")
	}
	if done, err := s.InvalidateLogical("l1", SlotInvalidationCauseWalLevel); !done || err != nil {
		t.Fatalf("InvalidateLogical(l1) = %v, %v", done, err)
	}
	if got := s.LogicalConflicts(); len(got) != 1 || got[0].Name != "l2" {
		t.Fatalf("after invalidating l1, LogicalConflicts = %v", got)
	}
	re, err := OpenSlots(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if l1, _ := re.Get("l1"); !l1.Invalidated || l1.InvalidationCause != SlotInvalidationCauseWalLevel {
		t.Fatalf("after restart l1 = invalidated %v cause %q, want wal_level_insufficient", l1.Invalidated, l1.InvalidationCause)
	}
}

// TestParameterChangeWalLevelOf: the wal_level an XLOG_PARAMETER_CHANGE
// carries reaches the replay hook; other records do not. M0149-0039.
func TestParameterChangeWalLevelOf(t *testing.T) {
	main := make([]byte, 28)
	main[20] = 1 // replica
	rec := Record{XLog: &XLogDecodedRecord{Header: XLogRecord{Rmid: RmgrXLog, Info: xlogXLogParameterChange}, MainData: main}}
	if lvl, ok := ParameterChangeWalLevelOf(rec); !ok || lvl != 1 {
		t.Fatalf("ParameterChangeWalLevelOf = %d, %v; want 1, true", lvl, ok)
	}
	rec.XLog.Header.Rmid = RmgrHeap2
	if _, ok := ParameterChangeWalLevelOf(rec); ok {
		t.Fatalf("a heap2 record reported a wal_level")
	}
}
