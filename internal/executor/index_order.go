package executor

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"

	"github.com/goopg/goopg/internal/access/amcheck"
	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// Earlier versions gave an index on a serial column a collation in pg_index
// and, after a restart, compared its keys as text. Entries they inserted then
// are in the wrong place, and an index they rebuilt is all in another order.
// The row does not tell, so the first use of the index looks at the tree.

// CheckIndexOrder makes the first use of idx check its entries. Until then
// nothing has changed the index, so the check can read the file.
func CheckIndexOrder(mgr *storage.Manager, cat *catalog.InMemory, idx *catalog.Index) {
	idx.Order = catalog.NewIndexOrder(func() bool {
		if indexIsOrdered(mgr, cat, idx) {
			return true
		}
		slog.Warn("an earlier version of the server put entries of an index on a serial column in the wrong order; the index is not used, and inserts and updates that need a new entry in it are refused, until rows with duplicate keys are removed and REINDEX INDEX is run", "index", idx.Schema+"."+idx.Name)
		return false
	})
}

// indexIsOrdered reports whether every entry of a btree is where a search
// under the index's present comparison looks for it. An index without a file
// has no entries.
func indexIsOrdered(mgr *storage.Manager, cat *catalog.InMemory, idx *catalog.Index) bool {
	rel := cat.IndexRelFileNode(idx)
	n, err := mgr.NBlocks(rel)
	if err != nil {
		return false
	}
	if n == 0 {
		return true
	}
	src := func(blk storage.BlockNumber) (storage.Page, error) {
		p := make(storage.Page, storage.BlockSize)
		return p, mgr.ReadBlock(rel, blk, p)
	}
	return btreeIsOrdered(src, n, nbtree.IndexFormatFor((&Context{Catalog: cat}).pgIndexKeyDesc(idx)))
}

func btreeIsOrdered(src amcheck.PageSource, nblocks storage.BlockNumber, keyFmt nbtree.IndexFormat) bool {
	meta, err := src(nbtree.MetaBlock)
	if err != nil {
		return false
	}
	root := nbtree.ParseMeta(meta).Root
	if root == 0 {
		return true
	}
	visited := storage.BlockNumber(0)
	// ordered checks the page at blk and what is below it. The keys have to be
	// within lo and hi, the separators that lead a search here; nil is no bound.
	var ordered func(blk storage.BlockNumber, lo, hi []byte) bool
	ordered = func(blk storage.BlockNumber, lo, hi []byte) bool {
		for {
			if visited++; blk >= nblocks || visited > nblocks {
				return false
			}
			p, err := src(blk)
			if err != nil {
				return false
			}
			op := nbtree.ParseOpaque(p)
			if op.IsDeleted() {
				return false
			}
			if op.IsHalfDead() {
				return true // empty
			}
			high, hasHigh, err := keyFmt.PageHighKey(p)
			if err != nil {
				return false
			}
			top := hi
			if hasHigh {
				if top = bytes.Clone(high); hi != nil && keyFmt.Compare(top, hi) > 0 {
					return false
				}
			}
			if op.IsLeaf() {
				keys, err := keyFmt.PageItemKeys(p)
				if err != nil || !slices.IsSortedFunc(keys, keyFmt.Compare) {
					return false
				}
				if len(keys) > 0 && (lo != nil && keyFmt.Compare(keys[0], lo) < 0 || top != nil && keyFmt.Compare(keys[len(keys)-1], top) > 0) {
					return false
				}
			} else {
				links, err := keyFmt.PageDownlinks(p)
				if err != nil || len(links) == 0 {
					return false
				}
				from := lo
				for i, l := range links {
					to := top
					if i+1 < len(links) {
						to = links[i+1].Key
						if from != nil && keyFmt.Compare(to, from) < 0 || top != nil && keyFmt.Compare(to, top) > 0 {
							return false
						}
					}
					if !ordered(l.Child, from, to) {
						return false
					}
					from = to
				}
			}
			// The right half of an unfinished split has no downlink yet.
			if !op.HasIncompleteSplit() {
				return true
			}
			blk, lo = op.Next, top
		}
	}
	return ordered(root, nil, nil)
}

// misorderedIndexError is what an access to an index in the wrong order gets.
// Answers and unique checks from it would be wrong, and an entry added to it
// could be lost.
func misorderedIndexError(idx *catalog.Index) error {
	return &ExecError{
		Code:    "XX002",
		Message: fmt.Sprintf("index \"%s\" is not in order", idx.Name),
		Detail:  "An earlier version of the server compared the keys of a serial column as text after a restart.",
		Hint:    "Remove rows with duplicate keys, if any, and run REINDEX INDEX.",
	}
}
