package replication

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
)

// TestSQLSlotChangesHoldsSlot: pg_logical_slot_get_changes_guts acquires the
// slot for the call. It refuses a slot another backend holds, naming that
// backend and leaving it the holder, and every exit of its own frees the
// slot. M0149-0082b.
func TestSQLSlotChangesHoldsSlot(t *testing.T) {
	dir := t.TempDir()
	walDir := filepath.Join(dir, "pg_wal")
	w, err := xlog.NewWriter(xlog.Config{WALDir: walDir})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	slots, err := xlog.OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.CreateLogical("lo", "pgoutput", "postgres", w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("ph", xlog.SlotPhysical, w.WrittenLSN()); err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: Config{WAL: w, Slots: slots, WALDirPath: walDir, Catalog: catalog.NewInMemory()}}

	const pid, other = 41, 42
	check := func(slot string, options []string, wantCode, wantMsg string) {
		t.Helper()
		_, err := h.SQLSlotChanges(pid, slot, false, options, 5, 0)
		if wantCode == "" {
			if err != nil {
				t.Errorf("%s %v: %v", slot, options, err)
			}
			return
		}
		var ee *executor.ExecError
		if !errors.As(err, &ee) || ee.Code != wantCode || ee.Message != wantMsg {
			t.Errorf("%s %v: err = %#v, want %s %q", slot, options, err, wantCode, wantMsg)
		}
	}
	holder := func(slot string, want int32) {
		t.Helper()
		sl, err := slots.Get(slot)
		if err != nil {
			t.Fatal(err)
		}
		if sl.ActivePID != want {
			t.Errorf("%s held by %d, want %d", slot, sl.ActivePID, want)
		}
	}

	check("missing", nil, "42704", `replication slot "missing" does not exist`)
	check("ph", nil, "55000", "cannot use physical replication slot for logical decoding")
	holder("ph", 0)
	check("lo", []string{"proto_version"}, "0A000", "array must have even number of elements")
	holder("lo", 0)
	check("lo", nil, "", "")
	holder("lo", 0)

	if err := slots.Acquire("lo", other); err != nil {
		t.Fatal(err)
	}
	check("lo", nil, "55006", `replication slot "lo" is active for PID 42`)
	holder("lo", other)
}
