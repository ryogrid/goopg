package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// Versions before SysBtreePivot divided runs of equal keys between two pages of a
// catalog index without a heap TID in the pivot, initdb's pg_depend included.
// PostgreSQL does not find the entries of the left page then.

// damagedSysBtrees lists the btree indexes of a catalog that have such pages.
func damagedSysBtrees(ctx *Context, relOID uint32) (damaged []sysBtreeRepair, err error) {
	dbOid := tableCatalogHeapDBOid(ctx)
	pgIndex := storage.RelFileNode{DBOid: dbOid, RelOid: catalogRelFileOID(ctx, dbOid, catalog.IndexRelationId), Fork: storage.MainFork}
	var indexes []sysBtreeRepair
	eachCatalogTuple(ctx, pgIndex, func(ht storage.HeapTuple) {
		le := binary.LittleEndian
		if len(ht.Data) < 12 || le.Uint32(ht.Data[4:]) != relOID {
			return
		}
		db := dbOid
		if sharedCatalogRelOIDs[relOID] {
			db = 0
		}
		oid := le.Uint32(ht.Data)
		indexes = append(indexes, sysBtreeRepair{
			rel:      storage.RelFileNode{DBOid: db, RelOid: catalogRelFileOID(ctx, db, oid), Fork: storage.MainFork},
			nkeyatts: le.Uint16(ht.Data[10:]),
		})
	})
	for _, r := range indexes {
		if n, err := ctx.Pool.NBlocks(r.rel); err != nil || n <= sysBtreeRootBlock {
			continue
		}
		bad, err := r.read(ctx)
		if err != nil {
			return nil, fmt.Errorf("index %d: %w", r.rel.RelOid, err)
		}
		if bad {
			damaged = append(damaged, r)
		}
	}
	return damaged, nil
}

type sysBtreeRepair struct {
	rel      storage.RelFileNode
	nkeyatts uint16
	allEqual bool // BTMetaPageData.btm_allequalimage
	items    [][]byte
}

// read collects the leaf tuples and reports whether a pivot lacks its heap TID.
func (r *sysBtreeRepair) read(ctx *Context) (bad bool, err error) {
	meta, err := ctx.Pool.Pin(storage.BufferTag{Rel: r.rel, Block: 0})
	if err != nil {
		return false, err
	}
	meta.Lock()
	r.allEqual = meta.Page()[storage.SizeOfPageHeaderData+40] == 1
	meta.Unlock()
	ctx.Pool.Unpin(meta)
	blk, level, err := readSysBtreeMeta(ctx, r.rel)
	if err != nil || blk == pNoneBlock {
		return false, err
	}
	for ; level > 0; level-- {
		img, err := readSysBtreePageImage(ctx, r.rel, blk)
		if err != nil {
			return false, err
		}
		if len(img.items) == 0 {
			return false, fmt.Errorf("internal blk %d has no downlinks", blk)
		}
		blk = decodeChildFromTID(img.items[0])
	}
	var highKey []byte
	for blk != pNoneBlock {
		img, err := readSysBtreePageImage(ctx, r.rel, blk)
		if err != nil {
			return false, err
		}
		if n := len(r.items); n > 0 && len(img.items) > 0 && highKey != nil {
			want := SysBtreePivot(r.items[n-1], img.items[0], r.nkeyatts)
			lacks := func(pivot []byte) bool { return binary.LittleEndian.Uint16(pivot[4:6])&btPivotHeapTIDAttr == 0 }
			bad = bad || !lacks(want) && lacks(highKey)
		}
		r.items = append(r.items, img.items...)
		highKey, blk = img.highKey, img.next
	}
	return bad, nil
}

// write builds the index anew, with equal keys in the order of their heap TIDs.
func (r *sysBtreeRepair) write(ctx *Context) error {
	key := func(it []byte) []byte { return withoutPostingList(it)[sizeOfIndexTupleHdr:] }
	for i := 0; i < len(r.items); {
		j := i + 1
		for j < len(r.items) && bytes.Equal(key(r.items[i]), key(r.items[j])) {
			j++
		}
		slices.SortStableFunc(r.items[i:j], func(a, b []byte) int {
			x, _ := sysBtreeItemTIDs(a)
			y, _ := sysBtreeItemTIDs(b)
			return cmpHeapTID(x, y)
		})
		i = j
	}
	image, err := buildBulkSysBtreeLayoutVariable(r.items, r.nkeyatts)
	if err != nil {
		return err
	}
	if r.allEqual {
		image[storage.SizeOfPageHeaderData+40] = 1
	}
	return overwriteSysBtree(ctx, r.rel, image)
}

// systemCatalogState is partitionState for a system catalog, and with repair
// convertPartitions.
func systemCatalogState(ctx *Context, relOID uint32, repair bool) (Datum, error) {
	damaged, err := damagedSysBtrees(ctx, relOID)
	if err != nil {
		return NullDatum, err
	}
	if repair {
		for _, r := range damaged {
			if err := r.write(ctx); err != nil {
				return NullDatum, fmt.Errorf("index %d: %w", r.rel.RelOid, err)
			}
		}
		return NewBoolDatum(true), nil
	}
	if len(damaged) > 0 {
		return NewStringDatum("index"), nil
	}
	return NewStringDatum(""), nil
}
