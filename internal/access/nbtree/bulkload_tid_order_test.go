package nbtree

import (
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestSortBulkItemsByTID: entries with equal keys are in the order of their TIDs,
// however the build has found them.
func TestSortBulkItemsByTID(t *testing.T) {
	var items []item
	for _, off := range []uint16{65, 150, 166, 71, 2} {
		items = append(items, item{key: []byte{7}, ptr: storage.ItemPointer{Offset: off}})
	}
	items = append(items, item{key: []byte{3}, ptr: storage.ItemPointer{Block: 1, Offset: 9}})
	sortBulkItems(indexFormat{}, items)
	var got []uint16
	for _, it := range items {
		got = append(got, it.ptr.Offset)
	}
	if want := []uint16{9, 2, 65, 71, 150, 166}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
