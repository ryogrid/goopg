package storage

import "testing"

// TestFSMGrowthIsAmortized: a load records page after page; the array must not
// be copied for each of them. A truncated relation that grows again must not
// see the old entries.
func TestFSMGrowthIsAmortized(t *testing.T) {
	f := NewFSM()
	rel := RelFileNode{DBOid: 5, RelOid: 16384}
	copies, last := 0, 0
	for blk := BlockNumber(0); blk < 20000; blk++ {
		f.RecordFreeSpace(rel, blk, 4000)
		if c := cap(f.pages[fsmKeyFor(rel)]); c != last {
			copies, last = copies+1, c
		}
	}
	if copies > 100 {
		t.Errorf("the array was copied %d times for 20000 pages", copies)
	}
	f.TruncateRel(rel, 10)
	f.RecordFreeSpace(rel, 20, 100)
	if got := f.pages[fsmKeyFor(rel)][15]; got != 0 {
		t.Errorf("block 15 has %d bytes free after the truncation, want 0", got)
	}
}
