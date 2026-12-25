package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func forkInode(t *testing.T, dir string, rel uint32, fork ForkNumber) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(RelForkPath(dir, RelFileNode{DBOid: 5, RelOid: rel, Fork: fork}))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return fi
}

// Only a changed fork is written again, and an emptied one is removed.
func TestSaveForksWritesOnlyChanges(t *testing.T) {
	dir := t.TempDir()
	a, b := RelFileNode{DBOid: 5, RelOid: 100}, RelFileNode{DBOid: 5, RelOid: 101}
	fsm, vm := NewFSM(), NewVisibilityMap()
	save := func() {
		t.Helper()
		if err := fsm.FSMSaveForks(dir); err != nil {
			t.Fatal(err)
		}
		if err := vm.VMSaveForks(dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []RelFileNode{a, b} {
		fsm.RecordFreeSpace(rel, 0, 4000)
		vm.SetAllFrozen(rel, 0)
	}
	save()
	check := func(what string, fork ForkNumber, before [2]os.FileInfo, changed [2]bool) {
		t.Helper()
		for i, rel := range []RelFileNode{a, b} {
			now := forkInode(t, dir, rel.RelOid, fork)
			if now == nil || os.SameFile(before[i], now) == changed[i] {
				t.Errorf("%s: fork %d of %d: written again must be %v (now %v)", what, fork, rel.RelOid, changed[i], now)
			}
		}
	}
	stat := func(fork ForkNumber) [2]os.FileInfo {
		return [2]os.FileInfo{forkInode(t, dir, 100, fork), forkInode(t, dir, 101, fork)}
	}
	f0, v0 := stat(FSMFork), stat(VisibilityMapFork)
	fsm.RecordFreeSpace(a, 0, 4001) // the same category
	vm.SetAllVisible(a, 0)
	save()
	check("nothing changed", FSMFork, f0, [2]bool{})
	check("nothing changed", VisibilityMapFork, v0, [2]bool{})

	fsm.RecordFreeSpace(b, 0, 100)
	vm.ClearAllFrozen(b, 0)
	save()
	check("b changed", FSMFork, f0, [2]bool{false, true})
	check("b changed", VisibilityMapFork, v0, [2]bool{false, true})

	// A loaded map has nothing to write.
	fsm, vm = NewFSM(), NewVisibilityMap()
	if err := fsm.FSMLoadForks(dir); err != nil {
		t.Fatal(err)
	}
	if err := vm.VMLoadForks(dir, true); err != nil {
		t.Fatal(err)
	}
	f0, v0 = stat(FSMFork), stat(VisibilityMapFork)
	save()
	check("loaded", FSMFork, f0, [2]bool{})
	check("loaded", VisibilityMapFork, v0, [2]bool{})
	if !vm.AllVisible(b, 0) || vm.AllFrozen(b, 0) {
		t.Error("the bits of b were not kept")
	}

	fsm.DropRelation(a)
	vm.DropRelation(a)
	fsm.TruncateRel(b, 0)
	vm.TruncateRel(b, 0)
	save()
	for _, fork := range []ForkNumber{FSMFork, VisibilityMapFork} {
		if f := stat(fork); f[0] != nil || f[1] != nil {
			t.Errorf("fork %d is left: %v", fork, f)
		}
	}
}

// A dropped database gets no files back, a copied one has the maps of the original.
func TestSaveForksOfDatabases(t *testing.T) {
	dir := t.TempDir()
	rel := RelFileNode{DBOid: 5, RelOid: 100}
	fsm, vm := NewFSM(), NewVisibilityMap()
	fsm.RecordFreeSpace(rel, 0, 4000)
	vm.SetAllVisible(rel, 0)
	fsm.CopyDatabase(5, 6)
	vm.CopyDatabase(5, 6)
	fsm.DropDatabase(5)
	vm.DropDatabase(5)
	if err := fsm.FSMSaveForks(dir); err != nil {
		t.Fatal(err)
	}
	if err := vm.VMSaveForks(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "base", "5")); !os.IsNotExist(err) {
		t.Errorf("the directory of the dropped database is back: %v", err)
	}
	rel.DBOid = 6
	if _, ok := fsm.GetPageWithFreeSpace(rel, 1000); !ok || !vm.AllVisible(rel, 0) {
		t.Error("the copy has no maps")
	}
}
