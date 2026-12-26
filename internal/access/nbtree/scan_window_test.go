package nbtree

import (
	"math/rand"
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// ScanWindow finds what RangeScan finds for ranges in any order, also when the tree
// splits between two of them, and descends once for ranges that begin on one leaf.
func TestScanWindow(t *testing.T) {
	bt, _, cleanup := newTestTree(t)
	defer cleanup()
	insert := func(k int) {
		// Three entries of each key, so that keys go over the end of a page.
		for off := uint16(1); off <= 3; off++ {
			if err := bt.Insert(EncodeInt4(int32(k)), storage.ItemPointer{Block: storage.BlockNumber(k + 1), Offset: off}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < 3000; i++ {
		insert(4 * i)
	}
	rnd := rand.New(rand.NewSource(1))
	var cur ScanCursor
	var searches int64
	at := 0
	for i := 0; i < 6000; i++ {
		switch rnd.Intn(4) {
		case 0:
			at = rnd.Intn(12100) - 50
		case 1:
			at += rnd.Intn(300) - 100
		default:
			at += rnd.Intn(8)
		}
		if i%5 == 0 {
			insert(rnd.Intn(12000))
		}
		lo, hi := EncodeInt4(int32(at)), EncodeInt4(int32(at+rnd.Intn(6)))
		loExcl, hiExcl := rnd.Intn(4) == 0, rnd.Intn(4) == 0
		var want, got []storage.ItemPointer
		into := func(to *[]storage.ItemPointer) func([]byte, storage.ItemPointer, ScanPos) (bool, error) {
			return func(_ []byte, p storage.ItemPointer, _ ScanPos) (bool, error) {
				*to = append(*to, p)
				return true, nil
			}
		}
		if err := bt.RangeScanWithPos(lo, hi, loExcl, hiExcl, into(&want)); err != nil {
			t.Fatal(err)
		}
		bt.CountSearches(&searches)
		if err := bt.ScanWindow(&cur, lo, hi, loExcl, hiExcl, nil, into(&got)); err != nil {
			t.Fatal(err)
		}
		bt.CountSearches(nil)
		if !slices.Equal(got, want) {
			t.Fatalf("range %d from %d: %v instead of %v", i, at, got, want)
		}
	}
	if searches < 500 || searches > 4000 {
		t.Errorf("%d descents for 6000 ranges", searches)
	}
}
