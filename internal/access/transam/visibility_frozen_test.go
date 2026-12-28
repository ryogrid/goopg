package transam

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestTupleVisibleXminFrozenHint pins M0149-0029g: a tuple with both xmin hint
// bits set is HEAP_XMIN_FROZEN (htup_details.h) — visible to every snapshot,
// its xmin kept only for forensics — not "xmin invalid". PG's VACUUM FULL
// rewrite and VACUUM FREEZE write such tuples; a goopg standby of a PG primary
// read every row of a VACUUM FULLed table as aborted (count 0 for 4000). The
// INVALID bit alone still means the inserter aborted. Both visibility twins
// (TupleVisible, TupleVisibleSubxact) are checked.
func TestTupleVisibleXminFrozenHint(t *testing.T) {
	// xmin 754 is in progress for this snapshot, so only the frozen hint
	// can make the tuple visible.
	snap := Snapshot{Xmin: 700, Xmax: 800, InProgress: []storage.TransactionID{754}}
	const current = storage.TransactionID(790)
	cases := []struct {
		name     string
		infomask uint16
		want     bool
	}{
		{"frozen (COMMITTED|INVALID), xmin kept", storage.HeapXminFrozen | storage.HeapXmaxInvalid, true},
		{"INVALID alone: inserter aborted", storage.HeapXminInvalid | storage.HeapXmaxInvalid, false},
		{"no hint, xmin in progress", storage.HeapXmaxInvalid, false},
	}
	for _, c := range cases {
		h := storage.HeapTupleHeader{Xmin: 754, Xmax: storage.InvalidTransactionID, Infomask: c.infomask}
		if got := TupleVisible(h, snap, current, 0, nil, nil); got != c.want {
			t.Errorf("TupleVisible %s = %v, want %v", c.name, got, c.want)
		}
		if got := TupleVisibleSubxact(h, snap, current, NoSubxacts{}, 0, nil, nil); got != c.want {
			t.Errorf("TupleVisibleSubxact %s = %v, want %v", c.name, got, c.want)
		}
	}
	if !storage.HeapXminIsFrozen(storage.HeapXminFrozen) || storage.HeapXminIsInvalid(storage.HeapXminFrozen) {
		t.Fatal("HEAP_XMIN_FROZEN must test frozen and not invalid")
	}
}
