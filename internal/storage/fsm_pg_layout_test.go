package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestFSMForkUsesPGLayout pins M0149-0016h against a real PG 18.3 FSM fork
// (testdata/pg18_fsm_fork.bin: a 26-page heap after DELETE + VACUUM, three
// FSM pages — root at block 0, level 1 at block 1, the leaf at block 2, as
// fsm_logical_to_physical lays them out). goopg read every fork as its own
// leaves-first layout, so a PG-written fork was misread or refused ("2 pages
// is not a well-formed FSM tree" stopped a promoted goopg standby of a PG
// primary in recovery/t/008).
//   - reading PG's fork yields its 26 leaf values;
//   - writing those values back gives PG's page tree node for node;
//   - a fork cut short (truncation, or one rebuilt from hint FPIs) reads
//     without error, missing leaf pages as empty;
//   - a multi-leaf relation round-trips through the PG layout.
func TestFSMForkUsesPGLayout(t *testing.T) {
	pgFork, err := os.ReadFile("testdata/pg18_fsm_fork.bin")
	if err != nil {
		t.Fatal(err)
	}
	if len(pgFork) != 3*BlockSize {
		t.Fatalf("fixture is %d bytes, want 3 pages", len(pgFork))
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "16405_fsm")
	if err := os.WriteFile(path, pgFork, 0o600); err != nil {
		t.Fatal(err)
	}
	free, err := ReadFSMFork(path)
	if err != nil {
		t.Fatal(err)
	}
	nonzero := 0
	for blk, v := range free {
		if v != 0 {
			nonzero++
			if blk >= 26 {
				t.Errorf("heap block %d past the relation's 26 pages has free space %d", blk, v)
			}
		}
	}
	if nonzero == 0 {
		t.Fatal("no free space read from PG's leaf page")
	}

	// Write the 26 values back: every page's fp_nodes equals PG's.
	out := filepath.Join(dir, "rewritten_fsm")
	if err := WriteFSMFork(out, free[:26]); err != nil {
		t.Fatal(err)
	}
	ours, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(ours) != len(pgFork) {
		t.Fatalf("goopg fork is %d pages, PG's %d", len(ours)/BlockSize, len(pgFork)/BlockSize)
	}
	nodes := func(fork []byte, blk int) []byte {
		start := blk*BlockSize + fsmPageHeaderSize + fsmNextSlotSize
		return fork[start : start+fsmNodesPerPage]
	}
	for blk := 0; blk < 3; blk++ {
		if !bytes.Equal(nodes(ours, blk), nodes(pgFork, blk)) {
			t.Errorf("block %d: fp_nodes differ from PG's", blk)
		}
	}

	// Cut short: only the upper pages remain.
	short := filepath.Join(dir, "short_fsm")
	if err := os.WriteFile(short, pgFork[:2*BlockSize], 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadFSMFork(short); err != nil || len(got) != 0 {
		t.Errorf("2-page fork: %d entries, err %v; want none, no error", len(got), err)
	}

	// A relation over one leaf page: leaves at blocks 2 and 3.
	big := make([]uint16, fsmSlotsPerPage+10)
	big[5], big[fsmSlotsPerPage+7] = 4000, 8000
	bigPath := filepath.Join(dir, "big_fsm")
	if err := WriteFSMFork(bigPath, big); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(bigPath); st.Size() != 4*BlockSize {
		t.Errorf("two-leaf fork is %d pages, want 4", st.Size()/BlockSize)
	}
	back, err := ReadFSMFork(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if back[5] == 0 || back[fsmSlotsPerPage+7] == 0 || back[6] != 0 {
		t.Errorf("round trip lost values: [5]=%d [%d]=%d [6]=%d", back[5], fsmSlotsPerPage+7, back[fsmSlotsPerPage+7], back[6])
	}
}
