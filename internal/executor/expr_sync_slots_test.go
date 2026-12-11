package executor

import (
	"context"
	"errors"
	"testing"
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
