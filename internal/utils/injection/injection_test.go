package injection

import (
	"testing"
	"time"
)

// TestInjectionPointActions pins the PG 18.3 injection_points semantics the
// recovery TAP tests rely on (047_checkpoint_physical_slot,
// 046_checkpoint_logical_slot): a detached point is a no-op, "error" and
// "notice" report PG's texts, and "wait" parks the caller, reports the wait
// event, and resumes on wakeup — which fails when nobody is waiting.
func TestInjectionPointActions(t *testing.T) {
	reset()
	defer reset()

	if n, err := Run("p", Reporter{}); n != "" || err != nil {
		t.Fatalf("detached point: %q, %v", n, err)
	}
	if err := Attach("p", "bogus"); err == nil || err.Error() != `incorrect action "bogus" for injection point creation` {
		t.Fatalf("bad action: %v", err)
	}
	if err := Attach("p", "error"); err != nil {
		t.Fatal(err)
	}
	if err := Attach("p", "notice"); err == nil || err.Error() != `injection point "p" already defined` {
		t.Fatalf("duplicate attach: %v", err)
	}
	if _, err := Run("p", Reporter{}); err == nil || err.Error() != "error triggered for injection point p" {
		t.Fatalf("error action: %v", err)
	}
	if err := Detach("p"); err != nil {
		t.Fatal(err)
	}
	if err := Detach("p"); err == nil || err.Error() != `could not detach injection point "p"` {
		t.Fatalf("second detach: %v", err)
	}
	if err := Attach("n", "notice"); err != nil {
		t.Fatal(err)
	}
	if n, err := Run("n", Reporter{}); err != nil || n != "notice triggered for injection point n" {
		t.Fatalf("notice action: %q, %v", n, err)
	}

	if err := Wakeup("w"); err == nil || err.Error() != "could not find injection point w to wake up" {
		t.Fatalf("wakeup with no waiter: %v", err)
	}
	if err := Attach("w", "wait"); err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Run("w", Reporter{
			WaitStart: func(typ, ev string) { started <- typ + "/" + ev },
		})
	}()
	select {
	case ev := <-started:
		if ev != "InjectionPoint/w" {
			t.Fatalf("wait event = %q", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never reported its wait event")
	}
	select {
	case <-done:
		t.Fatal("wait action returned before wakeup")
	case <-time.After(50 * time.Millisecond):
	}
	if err := Wakeup("w"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not released by wakeup")
	}
}

// TestWaitInterrupt: a waiting point leaves through Reporter.Interrupt with
// ErrInterrupted, frees its wait slot, and reports the end of its wait.
func TestWaitInterrupt(t *testing.T) {
	reset()
	defer reset()
	if err := Attach("w", "wait"); err != nil {
		t.Fatal(err)
	}
	interrupt := make(chan struct{})
	ended := make(chan struct{}, 1)
	started := make(chan struct{}, 1)
	errc := make(chan error, 1)
	go func() {
		_, err := Run("w", Reporter{
			WaitStart: func(string, string) { started <- struct{}{} },
			WaitEnd:   func() { ended <- struct{}{} },
			Interrupt: interrupt,
		})
		errc <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never started")
	}
	close(interrupt)
	select {
	case err := <-errc:
		if err != ErrInterrupted {
			t.Fatalf("err = %v, want ErrInterrupted", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not released by interrupt")
	}
	select {
	case <-ended:
	default:
		t.Fatal("WaitEnd not called")
	}
	// The slot is free again: nothing is left to wake.
	if err := Wakeup("w"); err == nil {
		t.Fatal("Wakeup found a waiter after the interrupt")
	}
}
