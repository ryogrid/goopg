package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
)

// TestLiveXactSettingIsolation pins guc_tables.c's binding of
// transaction_isolation to XactIsoLevel: SHOW and current_setting report the
// running transaction's level, not a stored default. M0095-0004i12.
func TestLiveXactSettingIsolation(t *testing.T) {
	ctx := NewContext()
	if _, ok := liveXactSetting(ctx, "transaction_isolation"); ok {
		t.Error("no transaction: want ok=false so the stored GUC is used")
	}
	for _, lvl := range []transam.IsolationLevel{transam.IsolationReadCommitted, transam.IsolationRepeatableRead, transam.IsolationSerializable} {
		ctx.Tx = transam.Transaction{Handle: 1, Isolation: lvl}
		if v, ok := liveXactSetting(ctx, "Transaction_Isolation"); !ok || v != lvl.String() {
			t.Errorf("level %v: got %q ok=%v", lvl, v, ok)
		}
	}
	if _, ok := liveXactSetting(ctx, "work_mem"); ok {
		t.Error("work_mem is not transaction-bound")
	}
}
