package activity

import (
	"strconv"
	"testing"
)

// The logical replication workers have slots of their own, which come free with
// them, and are no connections of the database.
func TestRegisterLogicalWorker(t *testing.T) {
	r := NewActivityRegistry(4)
	seen := map[int32]bool{}
	for i := range LogicalWorkerSlots {
		n, ok := r.RegisterLogicalWorker(&Backend{PID: strconv.Itoa(1000 + i), DatName: "db"})
		if !ok || seen[n] {
			t.Fatalf("worker %d: slot %d, %v", i, n, ok)
		}
		seen[n] = true
	}
	if _, ok := r.RegisterLogicalWorker(&Backend{PID: "9"}); ok {
		t.Error("there was a slot for one worker too many")
	}
	if n := r.CountByDatName("db"); n != 0 {
		t.Errorf("%d connections, want 0", n)
	}
	r.Unregister("1003")
	if _, ok := r.RegisterLogicalWorker(&Backend{PID: "9"}); !ok {
		t.Error("the slot did not come free")
	}
}

func TestSwapCurrentGoroutine(t *testing.T) {
	r := NewActivityRegistry(4)
	SetCurrentGoroutine(r, 1)
	defer ClearCurrentGoroutine()
	id := goroutineID()
	restore := SwapCurrentGoroutine(r, 2)
	if got := goroutineActivityMap[id].procNum; got != 2 {
		t.Errorf("slot %d, want 2", got)
	}
	restore()
	if got := goroutineActivityMap[id].procNum; got != 1 {
		t.Errorf("slot %d after restore, want 1", got)
	}
}
