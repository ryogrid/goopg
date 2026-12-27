package nbtree

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestBulkCreatePageCounts: relpages of CREATE INDEX on an int4 column with n different
// values in PG 18.3. An internal page is filled to 70 percent only, so that 110000 rows
// need a third level.
func TestBulkCreatePageCounts(t *testing.T) {
	for _, tc := range []struct {
		n     int
		pages storage.BlockNumber
		level uint32
	}{{100000, 276, 1}, {110000, 305, 2}} {
		pool, rel := newBulkTestPool(t)
		entries := make([]BulkEntry, tc.n)
		for i := range entries {
			entries[i] = BulkEntry{Key: EncodeInt4(int32(i)), Ptr: storage.ItemPointer{Block: storage.BlockNumber(i / 200), Offset: uint16(i%200 + 1)}}
		}
		bt, err := BulkCreate(pool, rel, entries)
		if err != nil {
			t.Fatal(err)
		}
		pages, err := pool.NBlocks(rel)
		if err != nil {
			t.Fatal(err)
		}
		slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: 0})
		if err != nil {
			t.Fatal(err)
		}
		slot.RLock()
		level := ParseMeta(slot.Page()).Level
		slot.RUnlock()
		pool.Unpin(slot)
		if pages != tc.pages || level != tc.level {
			t.Errorf("%d rows: %d pages, root at level %d, want %d and %d", tc.n, pages, level, tc.pages, tc.level)
		}
		for _, i := range []int{0, 366, 104000 % tc.n, tc.n - 1} {
			if _, ok, err := bt.Search(entries[i].Key); err != nil || !ok {
				t.Errorf("key %d: %v, %v", i, ok, err)
			}
		}
	}
}
