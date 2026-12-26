package initdb

import (
	"fmt"
	"path/filepath"

	"github.com/goopg/goopg/internal/storage"
)

// ctidHalvesFeature says that every t_ctid that is still followed has its block
// number in the two halves of PostgreSQL's BlockIdData. An older goopg stored it
// as one little-endian number.
const ctidHalvesFeature = "heap_ctid_halves"

// convertPreparedCTIDs converts the t_ctid of the rows that prepared transactions
// have deleted or updated: a session that waits for one of them follows it. Of
// all other rows, no transaction from before the restart needs it.
func convertPreparedCTIDs(dataDir string, pool *storage.Pool, prepared func(storage.TransactionID) bool) error {
	open := func(h storage.HeapTupleHeader) bool {
		return storage.IsHeapTupleXmaxMulti(h.Infomask) || prepared(h.Xmax)
	}
	rels, err := mainForks(dataDir)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		n, err := pool.NBlocks(rel)
		if err != nil {
			return err
		}
		blocks, err := heapBlocksWith(filepath.Join(dataDir, pool.RelPath(rel)), func(p storage.Page, blk storage.BlockNumber) (bool, error) {
			changed, err := storage.PageConvertCTIDs(p, blk, n, open)
			return changed > 0, err
		})
		if err != nil {
			return err
		}
		if err := convertCTIDsOf(pool, rel, blocks, open); err != nil {
			return err
		}
	}
	return nil
}

func convertCTIDsOf(pool *storage.Pool, rel storage.RelFileNode, blocks []storage.BlockNumber, matters func(storage.HeapTupleHeader) bool) error {
	n, err := pool.NBlocks(rel)
	if err != nil {
		return err
	}
	for _, blk := range blocks {
		slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			return err
		}
		slot.Lock()
		changed, err := storage.PageConvertCTIDs(slot.Page(), blk, n, matters)
		if changed > 0 {
			pool.MarkDirty(slot)
		}
		slot.Unlock()
		pool.Unpin(slot)
		if err != nil {
			return fmt.Errorf("block %d of %s: %w", blk, pool.RelPath(rel), err)
		}
	}
	return nil
}
