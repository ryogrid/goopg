package replication

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/utils/misc"
)

// As WaitForWALToBecomeAvailable: the first failure after a long time is followed
// by another try at once, the next one waits for the rest of
// wal_retrieve_retry_interval.
func TestWalReceiverRetryWait(t *testing.T) {
	registry := misc.BuildDefaultRegistry()
	r := &retryWait{registry: registry}
	now := time.Now()
	if d := r.left(now); d != 0 {
		t.Errorf("first failure waits %v", d)
	}
	r.lastFail = now.Add(-2 * time.Second)
	if d := r.left(now); d != 3*time.Second {
		t.Errorf("waits %v 2s after the last failure, want 3s", d)
	}
	r.lastFail = now.Add(-6 * time.Second)
	if d := r.left(now); d != 0 {
		t.Errorf("waits %v 6s after the last failure", d)
	}
	if err := registry.Set("wal_retrieve_retry_interval", "300ms", misc.SourceCommandLine); err != nil {
		t.Fatal(err)
	}
	r.lastFail = now
	if d := r.left(now); d != 300*time.Millisecond {
		t.Errorf("waits %v, want 300ms", d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if start := time.Now(); !r.wait(ctx) || r.lastFail.Before(start) {
		t.Error("wait does not note the time of the failure")
	}
	cancel()
	if r.wait(ctx) {
		t.Error("wait goes on after cancel")
	}
}
