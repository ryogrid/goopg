package nbtree

import (
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// deadBelow is a checker for a heap where the rows on the blocks below it are dead.
type deadBelow struct {
	block storage.BlockNumber
	asked atomic.Int64
}

func (d *deadBelow) Conflicts(ptr storage.ItemPointer) (bool, error) {
	d.asked.Add(1)
	return ptr.Block >= d.block, nil
}

func newUniqueTree(t *testing.T, opts Options) (*BTree, func() *BTree) {
	t.Helper()
	bt, pool, cleanup := newTestTree(t)
	t.Cleanup(cleanup)
	rel := bt.rel
	rel.RelOid++
	if _, err := CreateWithOptions(pool, rel, opts); err != nil {
		t.Fatal(err)
	}
	open := func() *BTree {
		h, err := OpenWithOptions(pool, rel, opts)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	return open(), open
}

func nullKey(t *testing.T, tid storage.ItemPointer) []byte {
	t.Helper()
	return tup(t, int4Desc().Attrs, [][]byte{nil}, tid)
}

// Of several inserters of a key exactly one succeeds, also if the key has more dead
// entries than fit on a page, or is a NULL that is not distinct.
func TestInsertUniqueConcurrently(t *testing.T) {
	t.Run("tuples", func(t *testing.T) { testInsertUniqueConcurrently(t, int4Desc()) })
	t.Run("blobs", func(t *testing.T) { testInsertUniqueConcurrently(t, nil) })
}

func testInsertUniqueConcurrently(t *testing.T, desc *PGIndexKeyDesc) {
	const live, sessions, keys = 1000, 8, 400
	bt, open := newUniqueTree(t, Options{KeyDesc: desc, NullsNotDistinct: true})
	key := func(k int, tid storage.ItemPointer) []byte {
		if desc == nil {
			return EncodeInt4(int32(k))
		}
		if k == 0 {
			return nullKey(t, tid)
		}
		return tup(t, desc.Attrs, [][]byte{int4Val(int32(k))}, tid)
	}
	for _, k := range []int{0, 7, 200} {
		for i := range 6000 {
			tid := storage.ItemPointer{Block: storage.BlockNumber(i / 100), Offset: uint16(i%100 + 1)}
			if err := bt.Insert(key(k, tid), tid); err != nil {
				t.Fatal(err)
			}
		}
	}
	var won, inserted [keys]atomic.Int64
	var wg sync.WaitGroup
	for s := range sessions {
		wg.Go(func() {
			h, dup, r := open(), &deadBelow{block: live}, rand.New(rand.NewSource(int64(s)))
			order := r.Perm(keys)
			if s%2 == 0 { // at the right edge
				for i := range order {
					order[i] = i
				}
			}
			for _, k := range order {
				// Rows with a low and with a high place among the entries of the key.
				tid := storage.ItemPointer{Block: storage.BlockNumber(live + (s*7+k)%sessions), Offset: uint16(s*keys + k + 1)}
				conflict, err := h.InsertUnique(key(k, tid), tid, dup, UniqueYes)
				if err != nil {
					t.Errorf("key %d: %v", k, err)
					return
				}
				if !conflict {
					won[k].Add(1)
				}
			}
		})
	}
	wg.Wait()
	bt = open()
	var prev []byte
	if err := bt.RangeScan(nil, nil, func(raw []byte, ptr storage.ItemPointer) (bool, error) {
		raw = append([]byte(nil), raw...)
		if desc != nil {
			SetPGIndexTupleTID(raw, ptr)
		}
		if c := bt.format().compare(prev, raw); prev != nil && (c > 0 || c == 0 && desc != nil) {
			t.Errorf("entry %v is out of order", ptr)
		}
		prev = raw
		if ptr.Block >= live {
			inserted[(int(ptr.Offset)-1)%keys].Add(1)
		}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	for k := range keys {
		if won[k].Load() != 1 || inserted[k].Load() != 1 {
			t.Errorf("key %d: %d sessions inserted it, the index has %d live entries", k, won[k].Load(), inserted[k].Load())
		}
	}
}

func TestInsertUniqueModes(t *testing.T) {
	at := func(b, o int) storage.ItemPointer {
		return storage.ItemPointer{Block: storage.BlockNumber(b), Offset: uint16(o)}
	}
	desc := int4Desc()
	for _, nnd := range []bool{false, true} {
		bt, _ := newUniqueTree(t, Options{KeyDesc: desc, NullsNotDistinct: nnd})
		dup := &deadBelow{block: 5}
		try := func(raw []byte, tid storage.ItemPointer, mode UniqueCheck, want bool) {
			t.Helper()
			if conflict, err := bt.InsertUnique(raw, tid, dup, mode); err != nil || conflict != want {
				t.Errorf("nulls not distinct %v, %v: conflict %v, want %v (%v)", nnd, tid, conflict, want, err)
			}
		}
		one := func(tid storage.ItemPointer) []byte { return tup(t, desc.Attrs, [][]byte{int4Val(1)}, tid) }
		try(one(at(9, 1)), at(9, 1), UniqueYes, false)
		try(one(at(2, 1)), at(2, 1), UniqueYes, true)
		try(one(at(3, 1)), at(3, 1), UniquePartial, true) // inserted all the same
		try(nullKey(t, at(9, 2)), at(9, 2), UniqueYes, false)
		try(nullKey(t, at(9, 3)), at(9, 3), UniqueYes, nnd)
		var got []storage.ItemPointer
		if err := bt.RangeScan(nil, nil, func(_ []byte, ptr storage.ItemPointer) (bool, error) {
			got = append(got, ptr)
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 4, true: 3}[nnd]; len(got) != want {
			t.Errorf("nulls not distinct %v: entries %v, want %d", nnd, got, want)
		}
	}
}

// The live entry is found wherever it is among more dead ones than fit on a page.
func TestInsertUniqueFindsTheLiveEntry(t *testing.T) {
	const live, entries = 1000, 1500
	for name, desc := range map[string]*PGIndexKeyDesc{"tuples": int4Desc(), "blobs": nil} {
		for at := 0; at < entries; at += 100 {
			bt, _ := newUniqueTree(t, Options{KeyDesc: desc})
			dup := &deadBelow{block: live}
			insert := func(block, i int) bool {
				tid := storage.ItemPointer{Block: storage.BlockNumber(block), Offset: uint16(i%200 + 1)}
				key := EncodeInt4(7)
				if desc != nil {
					key = tup(t, desc.Attrs, [][]byte{int4Val(7)}, tid)
				}
				var err error
				conflict := false
				if i%2 == 0 {
					err = bt.Insert(key, tid)
				} else {
					conflict, err = bt.InsertUnique(key, tid, dup, UniquePartial)
				}
				if err != nil {
					t.Fatal(err)
				}
				return conflict
			}
			for i := range entries {
				if i == at {
					insert(live, i)
				} else {
					insert(i/200, i)
				}
			}
			if !insert(live+1, 1) {
				t.Errorf("%s: the live entry, inserted as number %d, was not found", name, at)
			}
		}
	}
}
