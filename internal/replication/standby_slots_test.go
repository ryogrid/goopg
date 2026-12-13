package replication

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// TestStandbySlotsHaveCaughtup pins StandbySlotsHaveCaughtup (slot.c) as
// ported for M0149-0072e: with synchronized_standby_slots empty nothing waits;
// otherwise every listed slot must exist, be physical, be valid and have a
// restart_lsn at or past the target, and a slot that is behind with no
// walsender is reported with PG's "does not have active_pid" WARNING.
func TestStandbySlotsHaveCaughtup(t *testing.T) {
	slots, err := xlog.OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("sb1_slot", xlog.SlotPhysical, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := slots.CreateLogical("lslot", "pgoutput", 5, 100); err != nil {
		t.Fatal(err)
	}
	var gucV atomic.Value
	gucV.Store("")
	setGUC := func(v string) { gucV.Store(v) }
	var logBuf bytes.Buffer
	h := &Handler{cfg: Config{Slots: slots,
		Logger:  slog.New(slog.NewTextHandler(&logBuf, nil)),
		Setting: func(name string) (string, bool) { return gucV.Load().(string), name == "synchronized_standby_slots" }}}
	fresh := func() *standbySlotsWaiter { return &standbySlotsWaiter{s: h} }

	if !fresh().caughtUp(500) {
		t.Fatal("empty synchronized_standby_slots must not wait")
	}
	setGUC("SB1_SLOT")
	if !fresh().caughtUp(100) {
		t.Fatal("unquoted names are downcased; restart_lsn 100 has reached 100")
	}
	logBuf.Reset()
	if fresh().caughtUp(200) {
		t.Fatal("restart_lsn 100 has not reached 200")
	}
	if !strings.Contains(logBuf.String(), `replication slot \"sb1_slot\" specified in parameter \"synchronized_standby_slots\" does not have active_pid`) {
		t.Fatalf("missing the inactive-slot WARNING; log:\n%s", logBuf.String())
	}
	// A walsender holds the slot: still behind, but no WARNING.
	if err := slots.Acquire("sb1_slot", 42); err != nil {
		t.Fatal(err)
	}
	logBuf.Reset()
	if fresh().caughtUp(200) || logBuf.Len() != 0 {
		t.Fatalf("active slot behind: want false and no log, got log %q", logBuf.String())
	}
	for _, bad := range []string{"nosuch", "lslot"} {
		setGUC(bad)
		if fresh().caughtUp(50) {
			t.Errorf("synchronized_standby_slots=%s: want false", bad)
		}
	}
	// A reload that empties the list ends a wait.
	setGUC("sb1_slot")
	done := make(chan error, 1)
	go func() { done <- fresh().wait(context.Background(), 200) }()
	time.Sleep(50 * time.Millisecond)
	setGUC("")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not end after synchronized_standby_slots was emptied")
	}
}
