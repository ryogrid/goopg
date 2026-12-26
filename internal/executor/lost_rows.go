package executor

import (
	"bytes"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// RowsDeadInIndexes returns those of the row versions tids of tbl whose index
// entry is marked as dead or gone. An entry gets there only when its row, with
// all versions of its HOT chain, is dead for everybody, so the row was deleted.
// Only a primary key tells by the absence of an entry: others can be partial or
// lack NULL keys.
func RowsDeadInIndexes(cat *catalog.InMemory, pool *storage.Pool, tbl *catalog.Table, tids []storage.ItemPointer) (map[storage.ItemPointer]bool, error) {
	rel := cat.RelFileNode(tbl)
	members := map[storage.ItemPointer][]storage.ItemPointer{} // by the root of the chain
	for _, tid := range tids {
		slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: tid.Block})
		if err != nil {
			return nil, err
		}
		slot.RLock()
		page := storage.Page(bytes.Clone(slot.Page()))
		slot.RUnlock()
		pool.Unpin(slot)
		if root, ok := heapChainRootOffset(page, tid.Offset); ok {
			at := storage.ItemPointer{Block: tid.Block, Offset: root}
			members[at] = append(members[at], tid)
		}
	}
	dead := map[storage.ItemPointer]bool{}
	isDead := func(root storage.ItemPointer) {
		for _, tid := range members[root] {
			dead[tid] = true
		}
	}
	for _, idx := range cat.IndexesOnTable(tbl, catalog.NamespaceDBOid(tbl.DBOid)) {
		if idx.Method != "btree" || idx.Invalid {
			continue
		}
		irel := cat.IndexRelFileNode(idx)
		n, err := pool.NBlocks(irel)
		if err != nil {
			return nil, err
		}
		seen := map[storage.ItemPointer]bool{}
		for blk := storage.BlockNumber(1); blk < n; blk++ {
			slot, err := pool.Pin(storage.BufferTag{Rel: irel, Block: blk})
			if err != nil {
				return nil, err
			}
			slot.RLock()
			err = nbtree.LeafHeapTIDs(slot.Page(), func(tid storage.ItemPointer, entryDead bool) {
				if members[tid] != nil {
					seen[tid] = true
					if entryDead {
						isDead(tid)
					}
				}
			})
			slot.RUnlock()
			pool.Unpin(slot)
			if err != nil {
				return nil, err
			}
		}
		if idx.Primary {
			for root := range members {
				if !seen[root] {
					isDead(root)
				}
			}
		}
	}
	return dead, nil
}
