package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestStandbyPinHolders: a standby scan's pin is found by the page it pins
// until it is dropped, and two scans of one backend count separately.
// M0149-0031c.
func TestStandbyPinHolders(t *testing.T) {
	tag := storage.BufferTag{Rel: storage.RelFileNode{DBOid: 4245001, RelOid: 4245002}, Block: 0}
	noteStandbyPin(7, tag)
	noteStandbyPin(7, tag)
	noteStandbyPin(9, tag)
	if h := StandbyPinHolders(tag); len(h) != 2 {
		t.Fatalf("holders %v, want procs 7 and 9", h)
	}
	dropStandbyPin(9, tag)
	dropStandbyPin(7, tag)
	if h := StandbyPinHolders(tag); len(h) != 1 || h[0] != 7 {
		t.Fatalf("holders %v, want [7] (its second pin is still held)", h)
	}
	dropStandbyPin(7, tag)
	if h := StandbyPinHolders(tag); len(h) != 0 {
		t.Fatalf("holders %v after every pin dropped", h)
	}
}
