package executor

import (
	"context"
	"testing"
	"time"
)

// A leader that waits for its workers leaves on a cancel request, also when no
// worker ends its channel.
func TestReceiveRowEndsOnCancel(t *testing.T) {
	cctx, cancel := context.WithCancel(context.Background())
	ch := make(chan rowBatch, 1)
	ch <- rowBatch{worker: 7}
	ctx := &Context{Ctx: cctx}
	if b, ok, err := receiveRow(ctx, ch); err != nil || !ok || b.worker != 7 {
		t.Fatalf("got %v %v %v", b, ok, err)
	}
	time.AfterFunc(20*time.Millisecond, cancel)
	_, _, err := receiveRow(ctx, ch)
	if ee, isExec := err.(*ExecError); !isExec || ee.Code != "57014" {
		t.Fatalf("got %v, want 57014", err)
	}
	close(ch)
	if _, ok, err := receiveRow(ctx, ch); ok || err != nil {
		t.Fatalf("a closed channel is the end of the rows: %v %v", ok, err)
	}
}

// Shutdown ends although nobody reads what the workers have sent.
func TestShutdownWithoutReader(t *testing.T) {
	g := NewParallelGroup(context.Background())
	ch := make(chan rowBatch)
	for range 3 {
		g.Go(func(ctx context.Context) error {
			select {
			case ch <- rowBatch{}:
			case <-ctx.Done():
			}
			return nil
		})
	}
	done := make(chan error, 1)
	go func() { done <- g.Shutdown() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown waits for a reader")
	}
}
