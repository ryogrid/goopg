package activity

import "testing"

// TestCustomWaitEventRoundTrip pins that a wait event registered at run time
// (WaitEventInjectionPointNew: an injection point's name) reaches
// pg_stat_activity with its type, as recovery TAP tests' wait_for_event
// polls for it (M0149-0079a). Before, an unknown name packed to code 0 and
// the row showed no wait at all.
func TestCustomWaitEventRoundTrip(t *testing.T) {
	r := NewActivityRegistry(4)
	pn := r.RegisterBackground(CheckpointerIdx, &Backend{PID: "cp-0", BackendType: "checkpointer", State: "active"})
	c1 := RegisterCustomWaitEvent("checkpoint-before-old-wal-removal")
	if c1 < customWaitBase || RegisterCustomWaitEvent("checkpoint-before-old-wal-removal") != c1 {
		t.Fatalf("registration code %d not stable", c1)
	}
	r.WaitEventStart(pn, WaitTypeInjectionPoint, "checkpoint-before-old-wal-removal")
	var got *Backend
	for _, b := range r.Snapshot() {
		if b.BackendType == "checkpointer" {
			b := b
			got = &b
		}
	}
	if got == nil || got.WaitEventType != WaitTypeInjectionPoint || got.WaitEvent != "checkpoint-before-old-wal-removal" {
		t.Fatalf("checkpointer row = %+v, want InjectionPoint/checkpoint-before-old-wal-removal", got)
	}
	r.WaitEventEnd(pn)
	for _, b := range r.Snapshot() {
		if b.BackendType == "checkpointer" && (b.WaitEvent != "" || b.WaitEventType != "") {
			t.Fatalf("wait not cleared: %+v", b)
		}
	}
}
