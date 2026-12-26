package executor

import "testing"

// TestParallelWorkerHook: the hook that shows a parallel apply worker in
// pg_stat_subscription runs when the worker starts, and the function it
// returned has run by the time the leader has stopped the worker, as on an
// apply worker restart. M0149-0081a.
func TestParallelWorkerHook(t *testing.T) {
	ctx, cat, cleanup := newStorageFixture(t)
	defer cleanup()
	w := NewApplyWorker(cat, ctx.Pool, ctx.TxnMgr)
	started, exited := 0, make(chan struct{}, 2)
	w.SetParallelWorkerHook(func() (*ApplyProc, func()) {
		started++
		return nil, func() { exited <- struct{}{} }
	})
	if w.startParallelWorker(600) == nil || w.startParallelWorker(601) == nil {
		t.Fatal("the parallel apply workers did not start")
	}
	if started != 2 || len(exited) != 0 {
		t.Fatalf("running: %d started, %d exited; want 2, 0", started, len(exited))
	}
	w.stopParallelWorkers()
	if len(exited) != 2 {
		t.Errorf("stopped: %d exited, want 2", len(exited))
	}
}
