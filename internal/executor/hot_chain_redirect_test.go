package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage"
)

// TestHOTChainEndsAtLaterRedirect: the update of the row in slot 1 was rolled
// back, and slot 2, which its link names, has become the redirected root of
// another row. That row is no version of the first one.
func TestHOTChainEndsAtLaterRedirect(t *testing.T) {
	page := make(storage.Page, storage.BlockSize)
	if err := storage.InitPage(page); err != nil {
		t.Fatal(err)
	}
	add := func(h storage.HeapTupleHeader) {
		t.Helper()
		if _, err := storage.PageAddHeapTuple(page, storage.HeapTuple{Header: h, Data: []byte{1, 2, 3, 4}}); err != nil {
			t.Fatal(err)
		}
	}
	add(storage.HeapTupleHeader{Xmin: 20, Xmax: 10, Infomask2: storage.HeapHotUpdated, CTID: storage.ItemPointer{Offset: 2}})
	add(storage.HeapTupleHeader{Xmin: 5})
	add(storage.HeapTupleHeader{Xmin: 5, Infomask: storage.HeapXmaxInvalid, Infomask2: storage.HeapOnlyTuple, CTID: storage.ItemPointer{Offset: 3}})
	if err := storage.PageSetItemIDRedirect(page, 2, 3); err != nil {
		t.Fatal(err)
	}

	members := func(start uint16) (got []uint16) {
		eachHeapChainMember(page, start, func(_ storage.HeapTuple, slot uint16) bool {
			got = append(got, slot)
			return true
		})
		return got
	}
	if got := members(1); len(got) != 1 || got[0] != 1 {
		t.Errorf("chain of slot 1: %v", got)
	}
	if got := members(2); len(got) != 1 || got[0] != 3 {
		t.Errorf("chain of slot 2: %v", got)
	}

	// Slot 1 was inserted after the snapshot.
	snap := transam.Snapshot{Xmin: 8, Xmax: 8}
	for name, follow := range map[string]func(uint16) (uint16, bool){
		"copy": func(start uint16) (uint16, bool) {
			_, slot, ok := followHOTChain(page, start, snap, 0, nil, 0, nil, transam.NoSubxacts{})
			return slot, ok
		},
		"no copy": func(start uint16) (uint16, bool) {
			_, slot, ok := followHOTChainNoCopy(page, start, snap, 0, nil, 0, nil, transam.NoSubxacts{})
			return slot, ok
		},
	} {
		if slot, ok := follow(1); ok {
			t.Errorf("%s: slot 1 leads to the row in slot %d", name, slot)
		}
		if slot, ok := follow(2); !ok || slot != 3 {
			t.Errorf("%s: slot 2 leads to %d, %v", name, slot, ok)
		}
	}
}
