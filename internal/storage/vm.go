package storage

import (
	"log/slog"
	"sync"
	"sync/atomic"
)

// vmKey identifies a heap relation (without fork) for Visibility Map lookups.
type vmKey struct{ DBOid, RelOid uint32 }

// vmKeyFor keys a relation's map by its canonical identity (StorageDBOid),
// as buffer tags are: a caller holding a slot's tag and one holding the
// catalog's RelFileNode must reach the same bits (M0149-0001a1 S1).
func vmKeyFor(rel RelFileNode) vmKey { return vmKey{StorageDBOid(rel.DBOid), rel.RelOid} }

// VM bit flags per heap block are declared in vm_fork.go (VMAllVisible=0x01,
// VMAllFrozen=0x02 — upstream visibilitymap.c two-bit layout, which the
// on-disk fork already implemented). Semantics:
//
//   - VMAllVisible: every tuple visible to all snapshots — index-only scans
//     skip the heap fetch; VACUUM may skip the page unless aggressive.
//   - VMAllFrozen: additionally, every tuple is at-or-below the freeze cutoff.
//     Skips of all-frozen pages never stall relfrozenxid advancement
//     (vacuumlazy.c skippedallvis counts only visible-not-frozen skips).

// VisibilityMap is the in-memory visibility map for heap relations (M0046-0004).
//
// Each heap page carries two bits (VMAllVisible / VMAllFrozen). VACUUM sets
// ALL_VISIBLE after verifying that all remaining tuples on a page have
// committed xmin < OldestXmin and no un-resolved xmax, and ALL_FROZEN when in
// addition every tuple is at-or-below the pass's freeze cutoff. Any insert,
// delete, or update on a page clears both bits.
//
// Thread-safe. All methods are nil-safe.
type VisibilityMap struct {
	mu    sync.RWMutex
	pages map[vmKey][]uint8 // indexed by BlockNumber; bitmask of VM* flags
	// dirty holds the relations whose fork file VMSaveForks has to write, or to
	// remove if they are no longer in pages. A TRUNCATE keeps the relfilenode.
	dirty map[vmKey]bool
	// noSync mirrors fsync = off.
	noSync atomic.Bool
	// walHook, when set, WAL-logs every change of the map (M0146-0063): PG's
	// visibilitymap_set / visibilitymap_clear are WAL-logged, which is what
	// makes the map trustworthy after a crash. Called under mu, so the WAL
	// order of changes to one block matches the order they were applied.
	walHook VMWALHook
}

// VMWALHook writes one visibility-map change record. flags is a VMWAL* value.
type VMWALHook func(rel RelFileNode, blk BlockNumber, flags uint8) error

// VM change-record flags (the native RecordKindHeapVisible flags byte). A
// record with none of them clears both bits of the block.
const (
	VMWALSetAllVisible   uint8 = 0x01
	VMWALSetAllFrozen    uint8 = 0x02
	VMWALClearFrozenOnly uint8 = 0x04
	VMWALDropRelation    uint8 = 0x08
)

// VMWALLoggedFeature is the goopg_features (formerly global/pg_goopg_features) capability saying that
// every change of this cluster's visibility map is WAL-logged and its forks
// are saved at each checkpoint, so a crash start may load them and let replay
// bring them up to date. A cluster without it (initdb'd, or last run, by a
// binary older than M0146-0063) discards its forks after a crash instead.
const VMWALLoggedFeature = "visibility_map_wal_logged"

// NewVisibilityMap allocates an empty VisibilityMap.
func NewVisibilityMap() *VisibilityMap {
	return &VisibilityMap{pages: make(map[vmKey][]uint8)}
}

// SetWALHook installs the change-record writer. Install it once replay and the
// fork load are done: changes made before it are not logged.
func (v *VisibilityMap) SetWALHook(fn VMWALHook) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.walHook = fn
}

// logChange writes one change record. Caller holds mu. A write failure leaves
// the in-memory change applied and unlogged; it is reported, since a crash
// before the next checkpoint save could then restore a stale bit.
func (v *VisibilityMap) logChange(rel RelFileNode, blk BlockNumber, flags uint8) {
	if v.walHook == nil {
		return
	}
	// The record names the heap relation itself (main fork), whatever fork
	// the caller's RelFileNode carried; redo addresses its _vm fork.
	rel = RelFileNode{DBOid: rel.DBOid, RelOid: rel.RelOid}
	if err := v.walHook(rel, blk, flags); err != nil {
		slog.Error("visibility map: WAL record write failed", "rel", rel.RelOid, "block", blk, "flags", flags, "err", err)
	}
}

func (v *VisibilityMap) touchLocked(key vmKey) {
	if v.dirty == nil {
		v.dirty = make(map[vmKey]bool)
	}
	v.dirty[key] = true
}

// SetFsyncDisabled mirrors fsync = off.
func (v *VisibilityMap) SetFsyncDisabled(off bool) {
	if v != nil {
		v.noSync.Store(off)
	}
}

func (v *VisibilityMap) bitsFor(key vmKey, blk BlockNumber) uint8 {
	blocks := v.pages[key]
	if int(blk) >= len(blocks) {
		return 0
	}
	return blocks[blk]
}

func (v *VisibilityMap) setBits(key vmKey, blk BlockNumber, mask uint8) {
	blocks := v.pages[key]
	for int(blk) >= len(blocks) {
		blocks = append(blocks, 0)
	}
	blocks[blk] |= mask
	v.pages[key] = blocks
	v.touchLocked(key)
}

func (v *VisibilityMap) clearBits(key vmKey, blk BlockNumber, mask uint8) {
	blocks := v.pages[key]
	if int(blk) < len(blocks) {
		blocks[blk] &^= mask
		v.touchLocked(key)
	}
}

// AllVisible reports whether all tuples on rel/blk are visible to every
// snapshot. Returns false for any nil receiver or unknown block.
func (v *VisibilityMap) AllVisible(rel RelFileNode, blk BlockNumber) bool {
	if v == nil {
		return false
	}
	key := vmKeyFor(rel)
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.bitsFor(key, blk)&VMAllVisible != 0
}

// AllFrozen reports whether every tuple on rel/blk is frozen (or older than
// any conceivable freeze cutoff). Skips of such pages never stall
// relfrozenxid advancement.
func (v *VisibilityMap) AllFrozen(rel RelFileNode, blk BlockNumber) bool {
	if v == nil {
		return false
	}
	key := vmKeyFor(rel)
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.bitsFor(key, blk)&VMAllFrozen != 0
}

// SetAllVisible marks rel/blk as ALL_VISIBLE.
func (v *VisibilityMap) SetAllVisible(rel RelFileNode, blk BlockNumber) {
	if v == nil {
		return
	}
	key := vmKeyFor(rel)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bitsFor(key, blk)&VMAllVisible != 0 {
		return
	}
	v.setBits(key, blk, VMAllVisible)
	v.logChange(rel, blk, VMWALSetAllVisible)
}

// SetAllFrozen marks rel/blk as ALL_FROZEN (implies ALL_VISIBLE).
func (v *VisibilityMap) SetAllFrozen(rel RelFileNode, blk BlockNumber) {
	if v == nil {
		return
	}
	key := vmKeyFor(rel)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bitsFor(key, blk)&(VMAllVisible|VMAllFrozen) == VMAllVisible|VMAllFrozen {
		return
	}
	v.setBits(key, blk, VMAllVisible|VMAllFrozen)
	v.logChange(rel, blk, VMWALSetAllVisible|VMWALSetAllFrozen)
}

// ClearBlock clears BOTH bits for rel/blk. Called when any tuple on the page
// is inserted, deleted, or updated.
func (v *VisibilityMap) ClearBlock(rel RelFileNode, blk BlockNumber) {
	if v == nil {
		return
	}
	key := vmKeyFor(rel)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bitsFor(key, blk) == 0 {
		return
	}
	v.clearBits(key, blk, VMAllVisible|VMAllFrozen)
	v.logChange(rel, blk, 0)
}

// ClearBlockNoWAL is ClearBlock without a change record, for the two clears PG
// logs no separate record for: a heap change whose own WAL record carries
// XLH_*_ALL_VISIBLE_CLEARED (heap_insert, heap_delete, heap_update — the
// caller logged it while the bits were still set), and VACUUM's corrective
// clear of a page found not all-visible (lazy_scan_heap's visibilitymap_clear,
// which is unlogged).
func (v *VisibilityMap) ClearBlockNoWAL(rel RelFileNode, blk BlockNumber) {
	if v == nil {
		return
	}
	key := vmKeyFor(rel)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bitsFor(key, blk) == 0 {
		return
	}
	v.clearBits(key, blk, VMAllVisible|VMAllFrozen)
}

// ClearAllFrozen clears only the ALL_FROZEN bit for rel/blk, keeping
// ALL_VISIBLE. A row lock stamps a locker xmax that VACUUM must later freeze
// away, so the page is no longer all-frozen, yet every tuple stays visible to
// all: heap_lock_tuple clears VISIBILITYMAP_ALL_FROZEN alone (heapam.c).
// M0146-0063b.
func (v *VisibilityMap) ClearAllFrozen(rel RelFileNode, blk BlockNumber) {
	v.clearAllFrozen(rel, blk, true)
}

// ClearAllFrozenNoWAL is ClearAllFrozen for a lock whose record says it
// (XLH_LOCK_ALL_FROZEN_CLEARED).
func (v *VisibilityMap) ClearAllFrozenNoWAL(rel RelFileNode, blk BlockNumber) {
	v.clearAllFrozen(rel, blk, false)
}

func (v *VisibilityMap) clearAllFrozen(rel RelFileNode, blk BlockNumber, logIt bool) {
	if v == nil {
		return
	}
	key := vmKeyFor(rel)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bitsFor(key, blk)&VMAllFrozen == 0 {
		return
	}
	v.clearBits(key, blk, VMAllFrozen)
	if logIt {
		v.logChange(rel, blk, VMWALClearFrozenOnly)
	}
}

// TruncateRel forgets the bits for blocks at or beyond nblocks, as
// visibilitymap_prepare_truncate does when a heap is truncated: a stale
// all-visible bit past the new end would over-report relallvisible, and a
// re-extended block would inherit bits belonging to removed pages. No WAL
// hook is needed — the heap's own truncate record precedes the change, and
// its redo truncates the on-disk _vm fork (smgr_redo's SMGR_TRUNCATE_VM arm).
// Nil-safe.
func (v *VisibilityMap) TruncateRel(rel RelFileNode, nblocks BlockNumber) {
	if v == nil {
		return
	}
	key := vmKeyFor(rel)
	v.mu.Lock()
	defer v.mu.Unlock()
	pages := v.pages[key]
	if int(nblocks) >= len(pages) {
		return
	}
	v.pages[key] = pages[:nblocks]
	v.touchLocked(key)
}

// DropRelation removes all VM entries for rel. Called on DROP TABLE / TRUNCATE
// to prevent stale visibility bits from being returned for future relations
// with the same OID.
func (v *VisibilityMap) DropRelation(rel RelFileNode) {
	v.dropRelation(rel, true)
}

// DropRelationNoWAL forgets rel's map without a change record, for a caller
// whose own WAL already removes the fork: a DROP's commit record lists the
// relation, and replay unlinks every fork (DropRelationFiles); a TRUNCATE's
// XLOG_SMGR_TRUNCATE carries SMGR_TRUNCATE_VM. PG logs no separate
// visibility-map record in either case. M0149-0002.
func (v *VisibilityMap) DropRelationNoWAL(rel RelFileNode) {
	v.dropRelation(rel, false)
}

func (v *VisibilityMap) dropRelation(rel RelFileNode, logIt bool) {
	if v == nil {
		return
	}
	key := vmKeyFor(rel)
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.pages[key]; !ok {
		return
	}
	delete(v.pages, key)
	v.touchLocked(key)
	if logIt {
		v.logChange(rel, 0, VMWALDropRelation)
	}
}

// DropDatabase forgets the relations of a database whose directory is removed.
func (v *VisibilityMap) DropDatabase(dbOid uint32) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for key := range v.pages {
		if key.DBOid == dbOid {
			delete(v.pages, key)
		}
	}
	for key := range v.dirty {
		if key.DBOid == dbOid {
			delete(v.dirty, key)
		}
	}
}

// CopyDatabase gives the relations of database dst, a copy of the files of src,
// the bits of the originals: without them no change in dst would clear a bit of
// the copied fork, and the next start would read it.
func (v *VisibilityMap) CopyDatabase(src, dst uint32) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	pages := make(map[vmKey][]uint8)
	for key, p := range v.pages {
		if key.DBOid == src {
			pages[vmKey{dst, key.RelOid}] = append([]uint8(nil), p...)
		}
	}
	for key, p := range pages {
		v.pages[key] = p
		v.touchLocked(key)
	}
}

// PageAllVisible checks whether every LP_NORMAL tuple on the page p has a
// committed xmin before horizon and no valid xmax (i.e. not deleted), and that
// no LP_DEAD item is left: index entries still point at those
// (heap_page_is_all_visible, vacuumlazy.c). Used by VACUUM to decide whether
// to set the ALL_VISIBLE bit.
//
// Returns false on any parse error to keep the caller's logic conservative.
func PageAllVisible(p Page, horizon TransactionID) bool {
	if horizon == InvalidTransactionID {
		return false
	}
	count, err := PageLinePointerCount(p)
	if err != nil {
		return false
	}
	for idx := 0; idx < count; idx++ {
		item, err := readItemID(p, idx)
		if err != nil {
			return false
		}
		if item.Flags == ItemIDDead {
			return false
		}
		if item.Flags != ItemIDNormal {
			continue // unused / redirect — skip
		}
		off := int(item.Offset)
		ln := int(item.Length)
		if off < 0 || ln < 0 || off+ln > len(p) {
			return false
		}
		// review/260831 ST-2: only the header is read below, and t does not
		// escape the iteration — the caller (VACUUM's per-page pass) holds the
		// page pinned and content-locked across the call, so the aliasing
		// decode is safe and skips two copies per tuple.
		t, err := parseHeapTupleAlias(p[off : off+ln])
		if err != nil {
			return false
		}
		// Tuple must have a committed xmin before the global horizon.
		// review/260831-2 ST-7: the comparison is circular (PG's
		// TransactionIdPrecedes in heap_page_is_all_visible); a plain `>=`
		// reads every pre-wraparound xmin as newer than a post-wraparound
		// horizon and permanently refuses the ALL_VISIBLE bit.
		if !xminVisibleToAll(t.Header, horizon) {
			return false
		}
		// Tuple must not be deleted. An updater-bearing multixact xmax
		// (IS_MULTI && !LOCK_ONLY) lands here as "deleted" and correctly fails
		// all-visible — the conservative direction needs no multixact resolution
		// (resolving could only ever mark MORE pages all-visible, and an
		// all-locker multi already carries LOCK_ONLY, so it is handled below).
		if x := t.Header.Xmax; x != InvalidTransactionID && !IsHeapTupleLockOnly(t.Header.Infomask) {
			aborted := t.Header.Infomask&HeapXmaxInvalid != 0 ||
				t.Header.Infomask&HeapXmaxIsMulti == 0 && XIDPrecedes(x, horizon) && XidCommitted != nil && !XidCommitted(x)
			if !aborted {
				return false
			}
		}
	}
	return true
}

// PageAllFrozen reports whether no tuple on p has a transaction id or
// MultiXactId that is not frozen, so that the page can carry the ALL_FROZEN bit:
// a VACUUM that skips it may still advance relfrozenxid and relminmxid.
func PageAllFrozen(p Page) bool {
	count, err := PageLinePointerCount(p)
	if err != nil {
		return false
	}
	for idx := 0; idx < count; idx++ {
		item, err := readItemID(p, idx)
		if err != nil {
			return false
		}
		if item.Flags == ItemIDDead {
			return false
		}
		if item.Flags != ItemIDNormal {
			continue
		}
		off := int(item.Offset)
		ln := int(item.Length)
		if off < 0 || ln < 0 || off+ln > len(p) {
			return false
		}
		// review/260831 ST-2: only the header is read below, and t does not
		// escape the iteration — the caller (VACUUM's per-page pass) holds the
		// page pinned and content-locked across the call, so the aliasing
		// decode is safe and skips two copies per tuple.
		t, err := parseHeapTupleAlias(p[off : off+ln])
		if err != nil {
			return false
		}
		if h := t.Header; h.Xmin >= FirstNormalTransactionID && !HeapXminIsFrozen(h.Infomask) || h.Xmin == InvalidTransactionID || h.Xmax != InvalidTransactionID {
			return false
		}
	}
	return true
}

// CountAllVisible returns the number of blocks with the ALL_VISIBLE bit set
// for rel (pg_class.relallvisible). 0 for nil receiver.
func (v *VisibilityMap) CountAllVisible(rel RelFileNode) int32 {
	return v.count(rel, VMAllVisible)
}

// CountAllFrozen is the same for pg_class.relallfrozen.
func (v *VisibilityMap) CountAllFrozen(rel RelFileNode) int32 {
	return v.count(rel, VMAllFrozen)
}

func (v *VisibilityMap) count(rel RelFileNode, flag uint8) int32 {
	if v == nil {
		return 0
	}
	key := vmKeyFor(rel)
	v.mu.RLock()
	defer v.mu.RUnlock()
	n := int32(0)
	for _, mask := range v.pages[key] {
		if mask&flag != 0 {
			n++
		}
	}
	return n
}
