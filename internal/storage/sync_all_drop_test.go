package storage

import (
	"sync"
	"testing"
)

// A relation dropped while SyncAll runs must not make the checkpoint fail.
func TestSyncAllDuringDrop(t *testing.T) {
	mgr := NewManager(ManagerConfig{DataDir: t.TempDir()})
	var wg sync.WaitGroup
	defer wg.Wait()
	for round := uint32(0); round < 20; round++ {
		rels := make([]RelFileNode, 50)
		for i := range rels {
			rels[i] = RelFileNode{DBOid: 5, RelOid: 20000 + round*100 + uint32(i)}
			if _, err := mgr.Extend(rels[i], make([]byte, BlockSize)); err != nil {
				t.Fatal(err)
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, rel := range rels {
				if err := mgr.DropRelation(rel); err != nil {
					t.Error(err)
				}
			}
		}()
		if err := mgr.SyncAll(); err != nil {
			t.Fatal(err)
		}
	}
}
