package initdb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/misc"
)

// multiXactWALFeature says that every MultiXactId in the cluster's tables is in
// pg_multixact, and that a WAL record made it. goopg had them in memory only, and
// then for a short time in the files without records.
const multiXactWALFeature = "multixact-wal"

// repairLostMultiXacts replaces the MultiXactIds that nobody knows any more. Rows
// with one that had an updater are hidden. If the newer version is still there,
// its xmin is the updater. If not, the row was deleted, or updated by a
// transaction that was rolled back and whose version was pruned. It was deleted
// if an index has given up its entry. Otherwise it cannot be known, and the row
// is shown again, since a row too many can be deleted and one too few is lost.
// The log has each of them.
//
// It reads every table once in the life of a cluster. It must run when no
// transaction is active but prepared ones, which prepared knows.
func repairLostMultiXacts(dataDir string, pool *storage.Pool, vm *storage.VisibilityMap, cat catalog.Catalog, mx *multixact.Store, prepared func(storage.TransactionID) bool) error {
	known := func(multi storage.TransactionID) bool {
		_, ok := mx.Members(multixact.MultiXactId(multi))
		return ok
	}
	rels, err := mainForks(dataDir)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		blocks, err := heapBlocksWith(filepath.Join(dataDir, pool.RelPath(rel)), func(p storage.Page, blk storage.BlockNumber) (bool, error) {
			_, highest, err := storage.PageLostMultis(p, blk, known)
			return highest != 0, err
		})
		if err != nil {
			return err
		}
		if len(blocks) == 0 {
			continue
		}
		if err := convertCTIDsOf(pool, rel, blocks, func(storage.HeapTupleHeader) bool { return true }); err != nil {
			return err
		}
		tbl := tableOf(cat, rel)
		lost := map[storage.BlockNumber][]storage.LostMulti{}
		var unknown []storage.ItemPointer
		for _, blk := range blocks {
			found, highest, err := lostMultisOf(pool, rel, blk, known)
			if err != nil {
				return fmt.Errorf("block %d of %s: %w", blk, pool.RelPath(rel), err)
			}
			mx.AdvancePast(multixact.MultiXactId(highest))
			lost[blk] = found
			for _, m := range found {
				if !m.LockOnly && m.Updater == storage.InvalidTransactionID {
					unknown = append(unknown, storage.ItemPointer{Block: blk, Offset: m.Slot})
				}
			}
		}
		deleted := map[storage.ItemPointer]bool{}
		if im, ok := cat.(*catalog.InMemory); ok && tbl != nil && len(unknown) > 0 {
			if deleted, err = executor.RowsDeadInIndexes(im, pool, tbl, unknown); err != nil {
				return fmt.Errorf("indexes of %s: %w", tbl.Name, err)
			}
		}
		var restored, shown []storage.ItemPointer
		xmax := map[storage.ItemPointer]storage.TransactionID{}
		for _, blk := range blocks {
			for _, m := range lost[blk] {
				at := storage.ItemPointer{Block: blk, Offset: m.Slot}
				switch {
				case m.LockOnly:
				case deleted[at]:
					xmax[at] = storage.FrozenTransactionID
				case m.Updater == storage.InvalidTransactionID:
					shown = append(shown, at)
				case m.Updater < storage.FirstNormalTransactionID || storage.XidCommitted(m.Updater) || prepared(m.Updater):
					xmax[at] = m.Updater
				default:
					restored = append(restored, at)
				}
			}
		}
		// The log comes first: after a crash the check does not find the rows of
		// the pages that were written.
		table := pool.RelPath(rel)
		if tbl != nil {
			table = fmt.Sprintf("%s.%s (%s)", tbl.Schema, tbl.Name, table)
		}
		if len(restored) > 0 {
			slog.Warn("rows of a rolled back update were hidden, because their MultiXactId was not saved, and are visible again; check the table's unique indexes",
				"table", table, "rows", len(restored), "ctids", ctidRanges(restored))
		}
		if len(shown) > 0 {
			slog.Warn("rows were hidden because their MultiXactId was not saved; it is not known whether they were deleted, and they are visible again; check them",
				"table", table, "rows", len(shown), "ctids", ctidRanges(shown))
		}
		for _, blk := range blocks {
			if len(lost[blk]) == 0 {
				continue
			}
			slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
			if err != nil {
				return err
			}
			slot.Lock()
			for _, m := range lost[blk] {
				if err = storage.PageReplaceLostMulti(slot.Page(), m.Slot, xmax[storage.ItemPointer{Block: blk, Offset: m.Slot}]); err != nil {
					break
				}
			}
			vm.ClearBlock(rel, blk)
			pool.MarkDirty(slot)
			slot.Unlock()
			pool.Unpin(slot)
			if err != nil {
				return fmt.Errorf("block %d of %s: %w", blk, pool.RelPath(rel), err)
			}
		}
	}
	return nil
}

// ctidRanges writes all rows, since they cannot be found again later. The rows
// from one ctid to another on the same page are "(blk,from)-(blk,to)".
func ctidRanges(rows []storage.ItemPointer) string {
	var b strings.Builder
	for i := 0; i < len(rows); {
		j := i
		for j+1 < len(rows) && rows[j+1] == (storage.ItemPointer{Block: rows[j].Block, Offset: rows[j].Offset + 1}) {
			j++
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "(%d,%d)", rows[i].Block, rows[i].Offset)
		if j > i {
			fmt.Fprintf(&b, "-(%d,%d)", rows[j].Block, rows[j].Offset)
		}
		i = j + 1
	}
	return b.String()
}

// xminAt is the xmin of the version that a non-HOT update made at next.
func xminAt(pool *storage.Pool, rel storage.RelFileNode, next storage.ItemPointer) (storage.TransactionID, error) {
	if n, err := pool.NBlocks(rel); err != nil || next.Block >= n {
		return storage.InvalidTransactionID, err
	}
	slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: next.Block})
	if err != nil {
		return storage.InvalidTransactionID, err
	}
	defer pool.Unpin(slot)
	slot.RLock()
	defer slot.RUnlock()
	return storage.SuccessorXmin(slot.Page(), next.Offset, false), nil
}

// lostMultisOf is PageLostMultis for a block, with the updaters whose version is
// on another page.
func lostMultisOf(pool *storage.Pool, rel storage.RelFileNode, blk storage.BlockNumber, known func(storage.TransactionID) bool) ([]storage.LostMulti, storage.TransactionID, error) {
	slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
	if err != nil {
		return nil, 0, err
	}
	slot.RLock()
	lost, highest, err := storage.PageLostMultis(slot.Page(), blk, known)
	slot.RUnlock()
	pool.Unpin(slot)
	for i := range lost {
		if m := &lost[i]; err == nil && m.Next != (storage.ItemPointer{}) {
			m.Updater, err = xminAt(pool, rel, m.Next)
		}
	}
	return lost, highest, err
}

func tableOf(cat catalog.Catalog, rel storage.RelFileNode) *catalog.Table {
	im, ok := cat.(*catalog.InMemory)
	if !ok {
		return nil
	}
	for _, t := range im.AllTables(rel.DBOid) {
		if im.RelFileNode(t).Canonical() == rel.Canonical() {
			return t
		}
	}
	return nil
}

// mainForks lists the main forks of all relations, but not temporary ones.
func mainForks(dataDir string) ([]storage.RelFileNode, error) {
	type place struct {
		dir     string
		tblspc  uint32
		dbPlace bool
	}
	places := []place{{dir: "global"}, {dir: "base", dbPlace: true}}
	oids := func(dir string) (out []uint32, err error) {
		ents, err := os.ReadDir(filepath.Join(dataDir, dir))
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		for _, e := range ents {
			if n, perr := strconv.ParseUint(e.Name(), 10, 32); perr == nil {
				out = append(out, uint32(n))
			}
		}
		slices.Sort(out)
		return out, err
	}
	spaces, err := oids("pg_tblspc")
	if err != nil {
		return nil, err
	}
	for _, ts := range spaces {
		places = append(places, place{dir: filepath.Join("pg_tblspc", fmt.Sprint(ts), misc.TablespaceVersionDirectory), tblspc: ts, dbPlace: true})
	}
	var rels []storage.RelFileNode
	for _, p := range places {
		dbs := []uint32{0}
		if p.dbPlace {
			if dbs, err = oids(p.dir); err != nil {
				return nil, err
			}
		}
		for _, db := range dbs {
			dir := p.dir
			if p.dbPlace {
				dir = filepath.Join(dir, fmt.Sprint(db))
			}
			files, err := oids(dir)
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				rels = append(rels, storage.RelFileNode{TblOid: p.tblspc, DBOid: db, RelOid: f})
			}
		}
	}
	return rels, nil
}

// heapBlocksWith lists the blocks of a heap that has picks. It reads the file and
// its further segments, not through the buffer pool, which needs no change if
// there is nothing.
func heapBlocksWith(path string, has func(storage.Page, storage.BlockNumber) (bool, error)) (blocks []storage.BlockNumber, err error) {
	buf := make([]byte, 64*storage.BlockSize)
	for seg, blk := 0, storage.BlockNumber(0); ; seg++ {
		name := path
		if seg > 0 {
			name = fmt.Sprintf("%s.%d", path, seg)
		}
		f, err := os.Open(name)
		if errors.Is(err, os.ErrNotExist) {
			return blocks, nil
		}
		if err != nil {
			return nil, err
		}
		for {
			n, rerr := io.ReadFull(f, buf)
			for off := 0; off+storage.BlockSize <= n; off += storage.BlockSize {
				p := storage.Page(buf[off : off+storage.BlockSize])
				special, lower := binary.LittleEndian.Uint16(p[16:]), binary.LittleEndian.Uint16(p[12:])
				if special != storage.BlockSize && lower != 0 {
					_ = f.Close()
					return nil, nil // an index or a sequence
				}
				if lower != 0 {
					if found, err := has(p, blk); err != nil {
						slog.Warn("could not look for rows of an older version", "file", name, "block", blk, "err", err)
					} else if found {
						blocks = append(blocks, blk)
					}
				}
				blk++
			}
			if rerr != nil {
				_ = f.Close()
				if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
					break
				}
				return nil, rerr
			}
		}
	}
}
