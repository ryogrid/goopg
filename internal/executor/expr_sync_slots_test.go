package executor

import (
	"context"
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/optimizer"
)

// TestPgSyncReplicationSlots pins M0149-0072b: pg_sync_replication_slots()
// refuses a server that is not in recovery with slotfuncs.c's 55000 message,
// and on a standby runs the configured synchronization pass, reporting its
// error with the error's own SQLSTATE.
func TestPgSyncReplicationSlots(t *testing.T) {
	saved := SyncReplicationSlotsFunc
	t.Cleanup(func() { SyncReplicationSlotsFunc = saved })
	calls := 0
	SyncReplicationSlotsFunc = func(context.Context) error { calls++; return nil }

	_, err := evalPgSyncReplicationSlots(nil, &Context{})
	var ee *ExecError
	if !errors.As(err, &ee) || ee.Code != "55000" || ee.Message != "replication slots can only be synchronized to a standby server" {
		t.Fatalf("non-standby: err = %v", err)
	}
	if calls != 0 {
		t.Fatalf("non-standby ran a sync pass")
	}
	if _, err := evalPgSyncReplicationSlots(nil, &Context{IsStandby: true}); err != nil || calls != 1 {
		t.Fatalf("standby: err = %v, calls = %d", err, calls)
	}
	SyncReplicationSlotsFunc = func(context.Context) error { return sqlStateErr{"22023", "bad"} }
	if _, err := evalPgSyncReplicationSlots(nil, &Context{IsStandby: true}); !errors.As(err, &ee) || ee.Code != "22023" {
		t.Fatalf("sync error: err = %v, want SQLSTATE 22023", err)
	}
}

type sqlStateErr struct{ code, msg string }

func (e sqlStateErr) Error() string    { return e.msg }
func (e sqlStateErr) SQLState() string { return e.code }

// TestPgDropReplicationSlotRefusesSyncedOnStandby pins M0149-0072c: in
// recovery a slot synced from the primary cannot be dropped by the user
// (ReplicationSlotDrop, slot.c). Off a standby, or for a slot the user
// created, the drop goes through.
func TestPgDropReplicationSlotRefusesSyncedOnStandby(t *testing.T) {
	slots, err := xlog.OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.CreateSynced("synced_slot", "pgoutput", 5, false, true, 100, 100); err != nil {
		t.Fatal(err)
	}
	drop := func(name string, standby bool) error {
		fc := &optimizer.FuncCall{Name: "pg_drop_replication_slot",
			Args: []optimizer.Expr{&optimizer.StringConst{Value: name}}}
		_, err := evalPgDropReplicationSlot(fc, nil, &Context{ReplSlots: slots, IsStandby: standby})
		return err
	}
	var ee *ExecError
	if err := drop("synced_slot", true); !errors.As(err, &ee) || ee.Code != "55000" ||
		ee.Message != `cannot drop replication slot "synced_slot"` ||
		ee.Detail != "This replication slot is being synchronized from the primary server." {
		t.Fatalf("standby drop of a synced slot: err = %v", err)
	}
	if err := drop("synced_slot", false); err != nil {
		t.Fatalf("primary drop of a synced slot: %v", err)
	}
}
