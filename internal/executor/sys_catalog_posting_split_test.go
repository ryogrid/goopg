package executor

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/storage"
)

// TestSysIndexInsertIntoPostingList: an entry whose TID is inside a posting list of
// an index that PostgreSQL has made splits the list, on the page and when the page
// is split.
func TestSysIndexInsertIntoPostingList(t *testing.T) {
	tid := func(off uint16) storage.ItemPointer { return storage.ItemPointer{Block: 1, Offset: off} }
	tuple := func(key uint32, off uint16) []byte {
		return nbtree.PGBTItemRaw(binary.LittleEndian.AppendUint64(nil, uint64(key)), tid(off))
	}
	cmp := func(a, b []byte) int { return bytes.Compare(a[:4], b[:4]) }
	for _, c := range []struct {
		key, tid  uint16
		list      []uint16
		item      uint16
		itemIndex int
	}{
		{7, 5, []uint16{2, 5, 6}, 9, 1},
		{7, 1, []uint16{2, 6, 9}, 1, 0},
		{7, 11, []uint16{2, 6, 9}, 11, 1},
		{8, 5, []uint16{2, 6, 9}, 5, 1},
	} {
		list := nbtree.PGBTPostingRaw(tuple(7, 2), []storage.ItemPointer{tid(2), tid(6), tid(9)})
		merged, _ := mergeSortedSlice([][]byte{list}, tuple(uint32(c.key), c.tid), cmp)

		page := make(storage.Page, storage.BlockSize)
		if err := storage.InitPage(page); err != nil {
			t.Fatal(err)
		}
		if _, err := storage.PageAddItemRaw(page, list); err != nil {
			t.Fatal(err)
		}
		if err := insertSysTupleAt(page, 1, uint16(c.itemIndex+1), tuple(uint32(c.key), c.tid), cmp); err != nil {
			t.Fatal(err)
		}
		for i, got := range merged {
			if on, err := storage.PageGetItemRaw(page, uint16(i+1)); err != nil || !bytes.Equal(on, got) {
				t.Errorf("%+v: item %d of the page is %x, of the split %x (%v)", c, i, on, got, err)
			}
		}
		if got := nbtree.PGIndexTupleTID(merged[c.itemIndex]); got != tid(c.item) {
			t.Errorf("%+v: the item has %v", c, got)
		}
		var want []storage.ItemPointer
		for _, off := range c.list {
			want = append(want, tid(off))
		}
		if got := merged[1-c.itemIndex]; !bytes.Equal(got, nbtree.PGBTPostingRaw(tuple(7, 2), want)) {
			t.Errorf("%+v: the list is %x", c, got)
		}
	}
}
