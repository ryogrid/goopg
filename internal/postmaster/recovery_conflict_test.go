package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestSignalRecoveryConflict: the startup process's signal records the
// conflict reason before terminating the backend, so its FATAL names the
// conflict (errdetail_recovery_conflict); the first reason wins. M0149-0031a.
func TestSignalRecoveryConflict(t *testing.T) {
	r := newCancelRegistry()
	e := r.register(4244001, 1)
	terminated := 0
	e.setTerminate(func() { terminated++ })
	if !r.signalRecoveryConflict(4244001, catalog.RecoveryConflictLock) {
		t.Fatal("signal to a registered backend reported missing")
	}
	r.signalRecoveryConflict(4244001, catalog.RecoveryConflictDatabase)
	if terminated != 2 {
		t.Fatalf("terminate fired %d times, want 2", terminated)
	}
	if got := catalog.RecoveryConflictReason(e.conflictReason.Load()); got != catalog.RecoveryConflictLock {
		t.Fatalf("reason = %d, want lock", got)
	}
	if r.signalRecoveryConflict(4244002, catalog.RecoveryConflictLock) {
		t.Fatal("signal to an unknown pid reported delivered")
	}
	if recoveryConflictDetail(catalog.RecoveryConflictDatabase) != "User was connected to a database that must be dropped." {
		t.Fatal("database conflict DETAIL differs from errdetail_recovery_conflict")
	}
}
