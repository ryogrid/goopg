package nbtree

import (
	"testing"

	"github.com/goopg/goopg/internal/storage"
)

// TestScanStartsAtFirstDuplicate: keys without a heap TID give equal separators
// for all pages that one group of duplicates fills. A scan has to start at the
// first of them.
func TestScanStartsAtFirstDuplicate(t *testing.T) {
	bt, _, cleanup := newTestTree(t)
	defer cleanup()
	const perKey, keys = 3000, 4
	for i := 0; i < perKey*keys; i++ {
		ptr := storage.ItemPointer{Block: storage.BlockNumber(i / 100), Offset: uint16(i%100 + 1)}
		if err := bt.Insert(EncodeInt4(int32(i%keys)*10), ptr); err != nil {
			t.Fatal(err)
		}
	}
	count := func(lo, hi []byte, loExcl, hiExcl bool) int {
		t.Helper()
		seen := map[storage.ItemPointer]bool{}
		if err := bt.RangeScanWithPos(lo, hi, loExcl, hiExcl, func(_ []byte, ptr storage.ItemPointer, _ ScanPos) (bool, error) {
			seen[ptr] = true
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		return len(seen)
	}
	k := func(v int32) []byte { return EncodeInt4(v) }
	for v := int32(0); v < keys*10; v += 10 {
		if got := count(k(v), k(v), false, false); got != perKey {
			t.Errorf("= %d finds %d entries of %d", v, got, perKey)
		}
	}
	for _, c := range []struct {
		name           string
		lo, hi         []byte
		loExcl, hiExcl bool
		groups         int
	}{
		{">= 10", k(10), nil, false, false, 3},
		{"> 10", k(10), nil, true, false, 2},
		{"<= 20", nil, k(20), false, false, 3},
		{"< 20", nil, k(20), false, true, 2},
		{">= 10 and < 30", k(10), k(30), false, true, 2},
		{">= 5 and <= 15", k(5), k(15), false, false, 1},
		{"= 15", k(15), k(15), false, false, 0},
	} {
		if got := count(c.lo, c.hi, c.loExcl, c.hiExcl); got != c.groups*perKey {
			t.Errorf("%s finds %d entries, want %d", c.name, got, c.groups*perKey)
		}
	}
}
