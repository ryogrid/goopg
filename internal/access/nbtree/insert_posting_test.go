package nbtree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestInsertIntoPostingList: items with TIDs inside posting lists keep the page in
// order, and redo makes the same page.
func TestInsertIntoPostingList(t *testing.T) {
	desc := int4Desc()
	f := indexFormat{desc: desc}
	newItem := func(k int32, off int) item {
		tid := storage.ItemPointer{Block: storage.BlockNumber(off / 50), Offset: uint16(off%50 + 1)}
		return item{ptr: tid, key: tup(t, desc.Attrs, [][]byte{int4Val(k)}, tid)}
	}
	for seed := range int64(50) {
		rnd := rand.New(rand.NewSource(seed))
		next := storage.BlockNumber(PNone)
		if seed%2 == 1 {
			next = 9
		}
		page, replay := newReplayPage(t, next), newReplayPage(t, next)
		var later []item
		slot := uint16(1)
		for k := range int32(3) {
			var tids []storage.ItemPointer
			for _, off := range rnd.Perm(400)[:30] {
				later = append(later, newItem(k, off))
			}
			sortBulkItems(f, later[len(later)-30:])
			list := append([]item(nil), later[len(later)-30:]...)
			later = later[:len(later)-30]
			for i, it := range list {
				if i%2 == 0 {
					tids = append(tids, it.ptr)
				} else {
					later = append(later, it)
				}
			}
			raw := f.marshalPosting(list[0].key, tids)
			for _, p := range []storage.Page{page, replay} {
				if _, err := pgInsertItemRawAt(p, slot, raw); err != nil {
					t.Fatal(err)
				}
			}
			slot++
		}
		rnd.Shuffle(len(later), func(i, j int) { later[i], later[j] = later[j], later[i] })
		splits := 0
		for _, it := range later {
			at, err := insertItemSorted(f, page, it)
			if err != nil {
				t.Fatal(err)
			}
			raw, offnum := f.marshal(it), pgPhysOffnum(page, at.lineIdx)
			if at.postingOff == 0 {
				err = ApplyInsertRecordAt(replay, raw, offnum)
			} else {
				splits++
				err = ApplyInsertPostingRecordAt(replay, append(binary.LittleEndian.AppendUint16(nil, at.postingOff), raw...), offnum)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if splits == 0 {
			t.Fatal("no posting list was split")
		}
		want, got := pageItemRaws(t, page), pageItemRaws(t, replay)
		if len(want) != len(got) {
			t.Fatalf("seed %d: redo has %d items, the page %d", seed, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(want[i], got[i]) {
				t.Fatalf("seed %d: item %d differs after redo", seed, i+1)
			}
		}
		items, err := f.pageItems(page)
		if err != nil || len(items) != 90 {
			t.Fatalf("seed %d: %d entries, want 90 (%v)", seed, len(items), err)
		}
		for i := 1; i < len(items); i++ {
			if f.compare(items[i-1].key, items[i].key) >= 0 {
				t.Fatalf("seed %d: entry %d is out of order", seed, i)
			}
		}
	}
}

// TestInsertIntoPostingListNotInPlace: a dead list, or one that has the TID, is not
// split. The page stays as it is and the caller rewrites it.
func TestInsertIntoPostingListNotInPlace(t *testing.T) {
	desc := int4Desc()
	f := indexFormat{desc: desc}
	at := func(off uint16) item {
		tid := storage.ItemPointer{Block: 1, Offset: off}
		return item{ptr: tid, key: tup(t, desc.Attrs, [][]byte{int4Val(5)}, tid)}
	}
	for _, dead := range []bool{false, true} {
		page := newReplayPage(t, PNone)
		raw := f.marshalPosting(at(2).key, []storage.ItemPointer{at(2).ptr, at(4).ptr, at(6).ptr})
		if _, err := pgInsertItemRawAt(page, 1, raw); err != nil {
			t.Fatal(err)
		}
		it := at(4)
		if dead {
			it = at(3)
			if err := pgSetItemIDDead(page, 1); err != nil {
				t.Fatal(err)
			}
		}
		before := bytes.Clone(page)
		if _, err := insertItemSorted(f, page, it); !errors.Is(err, errPostingNeedsRewrite) {
			t.Errorf("dead %v: got %v", dead, err)
		}
		if !bytes.Equal(before, page) {
			t.Errorf("dead %v: the page has changed", dead)
		}
	}
}
