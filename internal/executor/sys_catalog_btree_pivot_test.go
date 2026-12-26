package executor

import (
	"encoding/binary"
	"math/rand"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// TestPivotAwareCmpTruncatedPivot: a PG suffix-truncated pivot (t_info
// INDEX_ALT_TID_MASK, attribute count in the t_tid offset) compares on its
// present attributes only; a key equal on them sorts after it, and a
// zero-attribute pivot is minus infinity. The full-key comparator alone
// sliced past the short pivot and panicked. M0149-0016.
func TestPivotAwareCmpTruncatedPivot(t *testing.T) {
	// pg_attribute_relid_attnum_index: (oid, int2).
	key := buildIndexTupleOidInt2Key(7, 5, 500, 3)
	pivot := func(relid uint32, natts uint16) []byte {
		it := make([]byte, sysIndexTupleHoff+8)
		binary.LittleEndian.PutUint16(it[4:6], natts)
		binary.LittleEndian.PutUint16(it[6:8], uint16(len(it))|indexAltTIDMask)
		binary.LittleEndian.PutUint32(it[sysIndexTupleHoff:], relid)
		return it[:sysIndexTupleHoff+4] // only the present attribute's bytes
	}
	cmp := pivotAwareCmp(pgAttributeRelidAttnumIndexOID, cmpKeyOidInt2, nil)
	if c := cmp(key, pivot(500, 1)); c <= 0 {
		t.Fatalf("key equal on the present attribute must sort after the pivot, got %d", c)
	}
	if c := cmp(key, pivot(600, 1)); c >= 0 {
		t.Fatalf("key below the pivot's relid must sort before it, got %d", c)
	}
	if c := cmp(key, pivot(400, 1)); c <= 0 {
		t.Fatalf("key above the pivot's relid must sort after it, got %d", c)
	}
	if c := cmp(key, pivot(9999, 0)); c <= 0 {
		t.Fatalf("a zero-attribute pivot is minus infinity, got %d", c)
	}
	// All attributes present and equal: a pivot without a heap TID sorts before
	// the key, with one the heap TIDs decide.
	full := SysBtreePivot(buildIndexTupleOidInt2Key(7, 1, 500, 2), key, 2)
	if c := cmp(key, full); c <= 0 {
		t.Fatalf("key vs pivot without a heap TID = %d, want > 0", c)
	}
	for off, want := range map[uint16]int{4: 1, 5: 0, 6: -1} {
		if c := cmp(key, SysBtreePivot(buildIndexTupleOidInt2Key(7, off, 500, 3), key, 2)); c != want {
			t.Fatalf("key vs pivot with offset %d = %d, want %d", off, c, want)
		}
	}
}

// TestSysBtreeSplitAmongEqualKeys: an index scan of PostgreSQL finds all entries
// of a key whose run crosses pages, however the entries got there. It has no heap
// TID to look for, so it counts a pivot with all attributes and no TID as smaller
// than an equal key (_bt_compare) and starts right of it.
func TestSysBtreeSplitAmongEqualKeys(t *testing.T) {
	const oid = 2674 // pg_depend (refclassid, refobjid, refobjsubid)
	d := catalogIndexDefByOID[oid]
	meta, _ := keyMetaForSysBtree(oid)
	tuple := func(obj, n int) []byte {
		row := Row{NewIntDatum(1259), NewIntDatum(1), NewIntDatum(0), NewIntDatum(1259), NewIntDatum(int64(obj)), NewIntDatum(0), NewStringDatum("n")}
		it, err := buildCatalogIndexTuple(d, row, storage.ItemPointer{Block: storage.BlockNumber(n / 100), Offset: uint16(n%100 + 1)})
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	kc := catalogIndexKeyCmp(d)
	const objects, each = 40, 700 // each run is longer than a page
	check := func(t *testing.T, ctx *Context, rel storage.RelFileNode) {
		t.Helper()
		root, level, err := readSysBtreeMeta(ctx, rel)
		if err != nil {
			t.Fatal(err)
		}
		for obj := range objects {
			key := tuple(obj, 0)[sysIndexTupleHoff:]
			after := func(pivot []byte) bool { // the scan key sorts after the pivot
				c := kc(key, pivot[sysIndexTupleHoff:])
				return c > 0 || c == 0 && binary.LittleEndian.Uint16(pivot[4:6])&btPivotHeapTIDAttr == 0
			}
			blk := root
			for range level {
				img, err := readSysBtreePageImage(ctx, rel, blk)
				if err != nil {
					t.Fatal(err)
				}
				blk = decodeChildFromTID(img.items[0])
				for _, it := range img.items[1:] {
					if !after(it) {
						break
					}
					blk = decodeChildFromTID(it)
				}
			}
			found, last := 0, [6]byte{}
			for blk != pNoneBlock {
				img, err := readSysBtreePageImage(ctx, rel, blk)
				if err != nil {
					t.Fatal(err)
				}
				for _, it := range img.items {
					if kc(key, it[sysIndexTupleHoff:]) == 0 {
						tid, _ := sysBtreeItemTIDs(it)
						if found > 0 && cmpHeapTID(last, tid) >= 0 {
							t.Fatalf("object %d: heap TIDs out of order", obj)
						}
						last = tid
						found++
					}
				}
				if img.highKey != nil && kc(key, img.highKey[sysIndexTupleHoff:]) < 0 {
					break
				}
				blk = img.next
			}
			if found != each {
				t.Errorf("object %d: found %d of %d entries", obj, found, each)
			}
		}
	}
	t.Run("insert", func(t *testing.T) {
		ctx, _, cleanup := newDDLFixture(t)
		defer cleanup()
		rel := storage.RelFileNode{DBOid: catalog.DefaultDBOid, RelOid: oid, Fork: storage.MainFork}
		empty, err := buildBulkSysBtreeLayout(nil, meta.tupleSize, meta.nkeyatts)
		if err != nil {
			t.Fatal(err)
		}
		writeSysBtreeImage(t, ctx, oid, empty)
		for _, n := range rand.New(rand.NewSource(1)).Perm(objects * each) {
			if err := insertCanonicalSysBtreeLeaf(ctx, oid, tuple(n%objects, n/objects), kc); err != nil {
				t.Fatal(err)
			}
		}
		check(t, ctx, rel)
	})
	t.Run("bulk", func(t *testing.T) {
		ctx, _, cleanup := newDDLFixture(t)
		defer cleanup()
		rel := storage.RelFileNode{DBOid: catalog.DefaultDBOid, RelOid: oid, Fork: storage.MainFork}
		var all [][]byte
		for obj := range objects {
			for n := range each {
				all = append(all, tuple(obj, n))
			}
		}
		image, err := buildBulkSysBtreeLayout(all, meta.tupleSize, meta.nkeyatts)
		if err != nil {
			t.Fatal(err)
		}
		writeSysBtreeImage(t, ctx, oid, image)
		check(t, ctx, rel)
	})
}
