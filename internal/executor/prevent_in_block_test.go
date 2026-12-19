package executor

import "testing"

// TestPreventInTransactionBlock checks xact.c PreventInTransactionBlock's
// two goopg-visible cases. M0095-0004i5a.
func TestPreventInTransactionBlock(t *testing.T) {
	in := true
	ctx := &Context{InTransactionBlock: func() bool { return in }}
	err := preventInTransactionBlock(ctx, "VACUUM")
	if ee, ok := err.(*ExecError); !ok || ee.Code != "25001" || ee.Message != "VACUUM cannot run inside a transaction block" {
		t.Errorf("in a block: %v", err)
	}
	in = false
	if err := preventInTransactionBlock(ctx, "VACUUM"); err != nil {
		t.Errorf("top level, no block: %v", err)
	}
	ctx.RoutineDepth = 1
	err = preventInTransactionBlock(ctx, "REINDEX CONCURRENTLY")
	if ee, ok := err.(*ExecError); !ok || ee.Message != "REINDEX CONCURRENTLY cannot be executed from a function" {
		t.Errorf("in a routine: %v", err)
	}
}
