package storage

// PruneResult carries the actions taken by PagePruneOpt so the caller can
// emit a WAL record with sufficient information for crash-safe replay.
type PruneResult struct {
	// Redirects is a list of (oldSlot, newSlot) pairs: line pointers that
	// were converted from ItemIDNormal to ItemIDRedirect. The index still
	// points to oldSlot; the redirect leads to the live chain tip newSlot.
	Redirects [][2]uint16
	// Unused is the list of 1-based slot numbers marked ItemIDUnused: dead
	// HEAP_ONLY tuples, which no index entry points at. Under
	// markUnusedNow (VACUUM of a relation with no indexes) the Dead items
	// below land here instead.
	Unused []uint16
	// Dead is the list of 1-based slot numbers marked ItemIDDead with no
	// storage: dead non-HOT tuples and dead chain roots with no live tip.
	// Index entries still point at them, so they stay LP_DEAD until VACUUM
	// has removed those entries (heap_prune_record_dead, pruneheap.c;
	// M0145-0008v).
	Dead []uint16
	// ConflictHorizon is pruneheap.c's latest_xid_removed: the newest
	// committed updater / deleter xmax among the tuples this prune removed
	// (HeapTupleHeaderAdvanceConflictHorizon). The prune record carries it
	// (XLHP_HAS_CONFLICT_HORIZON) so a hot standby cancels the snapshots that
	// could still see those versions; Invalid when none qualifies.
	// M0149-0031a.
	ConflictHorizon TransactionID
}

// advanceConflictHorizon is HeapTupleHeaderAdvanceConflictHorizon for a
// removed tuple: its update xid, unless the inserter aborted, the xmax is
// only a lock (or a multixact, whose update member goopg does not resolve
// here), or the tuple deleted itself.
func (r *PruneResult) advanceConflictHorizon(h HeapTupleHeader) {
	if h.Infomask&HeapXminInvalid != 0 || h.Xmax == InvalidTransactionID || xminAborted(h) {
		return
	}
	if isHeapXmaxLockedOnlyPG(h.Infomask) || h.Infomask&HeapXmaxIsMulti != 0 || h.Xmax == h.Xmin {
		return
	}
	if r.ConflictHorizon == InvalidTransactionID || XIDPrecedes(r.ConflictHorizon, h.Xmax) {
		r.ConflictHorizon = h.Xmax
	}
}

// Reclaimed reports how many line pointers the prune changed.
func (r PruneResult) Reclaimed() int {
	return len(r.Redirects) + len(r.Unused) + len(r.Dead)
}

// PagePruneOpt is the opportunistic page-pruning entry point (M0046-0002).
// It reclaims dead heap tuples inline when the HOT-update path encounters a
// full page, avoiding an unnecessary relation extension.
//
// A tuple is considered universally dead when:
//   - xmax != InvalidTransactionID (a deleting transaction exists)
//   - xmax is not lock-only (it's a genuine delete, not a row lock)
//   - xmax < oldestXmin (the deleting transaction is committed and older
//     than all active snapshots — no future reader can observe this tuple)
//
// For HOT chain roots (NOT HEAP_ONLY_TUPLE): the line pointer is converted to
// ItemIDRedirect pointing to the live chain tip so the index entry remains
// valid. For HOT-only and standalone dead tuples: the line pointer is marked
// ItemIDUnused so future inserts can reuse the slot.
//
// After building the PruneResult, callers must:
//  1. Apply redirects via PageSetItemIDRedirect (already done internally).
//  2. Call VacuumHeapPageBySlots(p, result.Unused) to compact the page.
//  3. Emit a WAL record carrying the PruneResult.
//
// The caller must hold the page's exclusive content lock for the entire call.
func PagePruneOpt(p Page, oldestXmin TransactionID) (PruneResult, error) {
	if oldestXmin == InvalidTransactionID {
		return PruneResult{}, nil
	}

	h := MustHeader(p)
	pruneXID := TransactionID(h.PruneXID())
	if pruneXID == InvalidTransactionID || !XIDPrecedes(pruneXID, oldestXmin) {
		// Fast path: pd_prune_xid not set or not old enough.
		return PruneResult{}, nil
	}

	res, _, err := pagePruneCore(p, oldestXmin, false)
	return res, err
}

// PagePruneXIDSet reports whether p's pd_prune_xid hint is set: some tuple on
// the page may have become prunable since the last prune. It is the cheap
// first test of heap_page_prune_opt (pruneheap.c), made before the horizon is
// computed. The caller holds at least the share content lock.
func PagePruneXIDSet(p Page) bool {
	h, err := Header(p)
	return err == nil && TransactionID(h.PruneXID()) != InvalidTransactionID
}

// PagePruneOnAccessWanted is the rest of heap_page_prune_opt's gate
// (M0145-0008t): pd_prune_xid precedes the oldestXmin horizon, and the page
// is full or has less free space than
// Max(RelationGetTargetPageFreeSpace(fillfactor), BLCKSZ/10). A reader
// prunes a page only when both hold, so pages with room to spare are left for
// VACUUM. The caller holds at least the share content lock.
func PagePruneOnAccessWanted(p Page, oldestXmin TransactionID, fillfactor int) bool {
	h, err := Header(p)
	if err != nil || oldestXmin == InvalidTransactionID {
		return false
	}
	pruneXID := TransactionID(h.PruneXID())
	if pruneXID == InvalidTransactionID || !XIDPrecedes(pruneXID, oldestXmin) {
		return false
	}
	if fillfactor <= 0 || fillfactor > 100 {
		fillfactor = HeapDefaultFillfactor
	}
	minfree := BlockSize * (100 - fillfactor) / 100
	if minfree < BlockSize/10 {
		minfree = BlockSize / 10
	}
	return h.Flags()&PDPageFull != 0 || PageGetHeapFreeSpace(p) < minfree
}

// PageVacuumPrune is the VACUUM-time counterpart of PagePruneOpt. It applies
// the identical HOT-chain-aware, multixact-aware dead-tuple reclamation, but
// UNCONDITIONALLY — VACUUM must prune regardless of the pd_prune_xid hint,
// which is only an optimisation for the opportunistic (HOT-update) path.
//
// Using the shared core (rather than the old naive "xmax < horizon, remove the
// slot" pass) is load-bearing for correctness: a tuple whose xmax is an
// updater-bearing MultiXactId must resolve its updater member before the
// horizon comparison (a raw multi vs xid compare is a category error that can
// prune a live, still-locked row), and a dead HOT chain root must be converted
// to an ItemIDRedirect pointing at the live chain tip so the index entry keeps
// resolving — physically removing the root breaks the chain and the row
// vanishes from index scans. See the freeze-the-dead isolation spec
// (M0118-0009). The caller must hold the page's exclusive content lock.
//
// The second return value is the count of live (LP_NORMAL) tuples remaining on
// the page after the prune — VACUUM threads it into Stats.Live (reltuples).
//
// markUnusedNow is PG's HEAP_PAGE_PRUNE_MARK_UNUSED_NOW, set by VACUUM only
// for a relation with no indexes (vacuumlazy.c): with no index entry to
// remove, a dead non-HOT tuple can go straight to LP_UNUSED.
func PageVacuumPrune(p Page, oldestXmin TransactionID, markUnusedNow bool) (PruneResult, int, error) {
	if oldestXmin == InvalidTransactionID {
		return PruneResult{}, 0, nil
	}
	return pagePruneCore(p, oldestXmin, markUnusedNow)
}

// PageDeadItems returns the 1-based offsets of p's LP_DEAD line pointers, in
// order: the items whose index entries VACUUM must remove, whether this pass
// or an earlier on-access prune left them dead (lazy_scan_prune's
// deadoffsets, vacuumlazy.c; M0145-0008v). The caller holds at least the
// share content lock.
func PageDeadItems(p Page) ([]uint16, error) {
	count, err := PageLinePointerCount(p)
	if err != nil {
		return nil, err
	}
	var dead []uint16
	for idx := 0; idx < count; idx++ {
		item, err := readItemID(p, idx)
		if err != nil {
			return nil, err
		}
		if item.Flags == ItemIDDead {
			dead = append(dead, uint16(idx+1))
		}
	}
	return dead, nil
}

// PageCountVacuumLive counts the LP_NORMAL tuples on p that a prune at
// oldestXmin would keep: the live count PageVacuumPrune returns, without
// touching the page. It is VACUUM's count for a page it could not get a
// cleanup lock on (PG lazy_scan_noprune counts live_tuples the same way and
// leaves the dead ones as missed_dead_tuples; M0145-0008q). The caller holds
// at least the page's share content lock.
func PageCountVacuumLive(p Page, oldestXmin TransactionID) (int, error) {
	count, err := PageLinePointerCount(p)
	if err != nil {
		return 0, err
	}
	live := 0
	for idx := 0; idx < count; idx++ {
		item, err := readItemID(p, idx)
		if err != nil {
			return 0, err
		}
		if item.Flags != ItemIDNormal {
			continue
		}
		off, ln := int(item.Offset), int(item.Length)
		if off < 0 || ln < 0 || off+ln > len(p) {
			continue // skip corrupt items, as pagePruneCore does
		}
		t, err := parseHeapTupleAlias(p[off : off+ln])
		if err != nil {
			continue
		}
		if oldestXmin == InvalidTransactionID || !TupleDeadToAll(t.Header, oldestXmin) {
			live++
		}
	}
	return live, nil
}

// TupleDeadToAll reports whether hdr's tuple is dead to EVERY current and
// future snapshot: xmax set, not lock-only, and the effective updater xid
// is below the oldestXmin horizon. Extracted from pagePruneCore's isDead
// closure (C3-S2) so the executor's index-scan kill-list oracle and the
// prune/VACUUM paths share ONE predicate (design D6: on-access index
// deletion must be a strict subset of what VACUUM may reclaim;
// sibling-paths-must-agree).
//
// For an updater-bearing multixact xmax, hdr.Xmax is a MultiXactId, not a
// transaction id; comparing it to the oldestXmin horizon would be a
// category error (it could spuriously mark a live, only-locked row dead).
// Resolve the updater member and test that xid instead. A multi with no
// updater (only lockers) is not a delete, and an unresolvable multi is
// conservatively NOT dead — never claim dead what we cannot prove dead.
//
// A tuple whose inserter rolled back is dead at once: no snapshot ever sees
// it. P0-E15.
func TupleDeadToAll(hdr HeapTupleHeader, oldestXmin TransactionID) bool {
	if xminAborted(hdr) {
		return true
	}
	if hdr.Xmax == InvalidTransactionID {
		return false
	}
	if IsHeapTupleLockOnly(hdr.Infomask) {
		return false
	}
	effXmax := hdr.Xmax
	if IsHeapTupleXmaxMulti(hdr.Infomask) {
		if ResolveMultiUpdater == nil {
			return false
		}
		upd, hasUpdater, resolved := ResolveMultiUpdater(hdr.Xmax)
		if !resolved || !hasUpdater {
			return false
		}
		effXmax = upd
	}
	// Modular (wraparound-safe) order, as PG's HeapTupleSatisfiesVacuum does
	// via TransactionIdPrecedes: a plain `effXmax >= oldestXmin` flips once the
	// counter wraps past 2^31 and would declare a NEWER deleter's tuple
	// dead-to-all — i.e. reclaim a live row (review/260831-2 ST-2).
	if !XIDPrecedes(effXmax, oldestXmin) {
		return false
	}
	// C3-S3 blocker fix B: the deleter must have COMMITTED. An aborted
	// deleter's stamp survives physically; reclaiming its tuple would
	// destroy a live row. nil hook (unit tests without a server) is
	// conservative: nothing is provably dead.
	return XidCommitted != nil && XidCommitted(effXmax)
}

// pagePruneCore is the shared dead-tuple reclamation kernel behind both
// PagePruneOpt (opportunistic, gated on pd_prune_xid) and PageVacuumPrune
// (VACUUM, unconditional). It builds the multixact/HOT-aware dead set,
// converts dead chain roots to redirects, marks HOT-only and standalone dead
// tuples unused, compacts the page, and clears pd_prune_xid. The second return
// value is the number of surviving LP_NORMAL tuples on the page.
func pagePruneCore(p Page, oldestXmin TransactionID, markUnusedNow bool) (PruneResult, int, error) {
	var result PruneResult
	// recordDead is heap_prune_record_dead_or_unused: a dead item that an
	// index entry may point at becomes LP_DEAD, unless the caller has no
	// index to clean (markUnusedNow).
	recordDead := func(slot uint16) {
		if markUnusedNow {
			result.Unused = append(result.Unused, slot)
		} else {
			result.Dead = append(result.Dead, slot)
		}
	}

	isDead := func(hdr HeapTupleHeader) bool {
		return TupleDeadToAll(hdr, oldestXmin)
	}

	count, err := PageLinePointerCount(p)
	if err != nil {
		return result, 0, err
	}

	liveNormals := 0
	for idx := 0; idx < count; idx++ {
		slot := uint16(idx + 1)
		item, err := readItemID(p, idx)
		if err != nil {
			return result, 0, err
		}
		if item.Flags == ItemIDRedirect {
			// M0131-S31: a root that a PREVIOUS prune already turned into a
			// redirect is still a chain root — upstream's heap_prune_chain
			// starts from redirected roots too (`if (ItemIdIsRedirected(rootlp))`,
			// postgres/src/backend/access/heap/pruneheap.c) and re-points the
			// redirect at the surviving tip. Skipping it, as this loop did, lets
			// the SAME pass mark the redirect's target unused (the target is a
			// dead HEAP_ONLY tuple by then) while the redirect keeps addressing
			// it: the index entry on the root resolves to an LP_UNUSED slot and
			// the row silently disappears from every index scan while a seq scan
			// still returns it. Two HOT updates of one row on a page that prunes
			// were enough to lose it.
			tip := pruneChainTip(p, item.Offset, isDead)
			if tip != 0 && tip != item.Offset {
				if err := PageSetItemIDRedirect(p, slot, tip); err != nil {
					return result, 0, err
				}
				result.Redirects = append(result.Redirects, [2]uint16{slot, tip})
			}
			// tip == 0: the whole chain is dead. The index entry still points
			// at the root, so it becomes LP_DEAD for index vacuum to clean up
			// (heap_prune_chain, pruneheap.c; M0145-0008v).
			if tip == 0 {
				recordDead(slot)
			}
			continue
		}
		if item.Flags != ItemIDNormal {
			continue
		}
		off := int(item.Offset)
		ln := int(item.Length)
		if off < 0 || ln < 0 || off+ln > len(p) {
			continue // skip corrupt items silently
		}
		// review/260831 ST-3: header-only (isDead / IsHeapOnly / IsHotUpdated /
		// CTID); the page is exclusively content-locked for the whole call by
		// contract and t dies with the iteration, so the copying decode's
		// Data+Bitmap allocations were discarded immediately.
		t, err := parseHeapTupleAlias(p[off : off+ln])
		if err != nil {
			continue
		}
		if !isDead(t.Header) {
			liveNormals++
			continue
		}
		result.advanceConflictHorizon(t.Header)

		if t.Header.IsHeapOnly() {
			// HOT-only: not pointed to by any index → mark unused.
			result.Unused = append(result.Unused, slot)
		} else if t.Header.IsHotUpdated() {
			// HOT chain root: the B-tree index points here. Follow the
			// chain to the live tip and create a redirect.
			liveTip := pruneChainTip(p, t.Header.CTID.Offset, isDead)
			if liveTip != 0 && liveTip != slot {
				if err := PageSetItemIDRedirect(p, slot, liveTip); err != nil {
					return result, 0, err
				}
				result.Redirects = append(result.Redirects, [2]uint16{slot, liveTip})
			} else {
				// Entire chain is dead or self-referencing: the index entry
				// points at the root, so it becomes LP_DEAD.
				recordDead(slot)
			}
		} else {
			// Standalone dead tuple (non-HOT delete): an index entry points
			// at it, so it becomes LP_DEAD.
			recordDead(slot)
		}
	}

	if result.Reclaimed() == 0 {
		return result, liveNormals, nil
	}

	// Compact the page: mark unused slots and repack live tuple data.
	// VacuumHeapPageBySlots recomputes the surviving-LP_NORMAL count after the
	// repack (redirected roots become ItemIDRedirect, not normal), so use its
	// Live as the authoritative live-tuple count.
	// The compaction also runs for a redirect-only prune: the redirected
	// roots' tuple bodies must be freed, and the repack of the surviving
	// ItemIDNormal tuples does exactly that.
	vs, err := PruneHeapPageBySlots(p, result.Unused, result.Dead)
	if err != nil {
		return result, 0, err
	}

	// Clear pd_prune_xid: page is pruned; next check is a no-op until
	// new dead-tuple xmax values accumulate.
	MustHeader(p).SetPruneXID(0)
	return result, vs.Live, nil
}

// pruneChainTip follows the CTID chain starting at startSlot and returns
// the slot of the first tuple that is NOT dead (the live chain tip).
// Returns 0 when the entire chain is dead or the chain exceeds the depth limit.
func pruneChainTip(p Page, startSlot uint16, isDead func(HeapTupleHeader) bool) uint16 {
	// A chain lives on one page, so MaxHeapTuplesPerPage is the tightest
	// correct cycle guard; PG's heap_prune_chain sizes its chainitems[] array
	// by exactly this bound. The arbitrary 64 used here until M0131-S32 made
	// long chains unprunable, which is what kept the page permanently full
	// (docs/design/0131-0025).
	const maxChain = MaxHeapTuplesPerPage
	cur := startSlot
	for i := 0; i < maxChain; i++ {
		item, err := readItemID(p, int(cur)-1)
		if err != nil || item.Flags != ItemIDNormal {
			return 0
		}
		off := int(item.Offset)
		ln := int(item.Length)
		if off < 0 || ln < 0 || off+ln > len(p) {
			return 0
		}
		// review/260831 ST-4: header-only chain walk under the same page lock;
		// a long HOT chain paid one tuple copy per hop.
		t, err := parseHeapTupleAlias(p[off : off+ln])
		if err != nil {
			return 0
		}
		if !isDead(t.Header) {
			return cur // live slot found
		}
		// M0131-S31: only a HOT successor lives on this page. A dead member whose
		// update was non-HOT has a t_ctid naming a slot on a DIFFERENT block, and
		// following its offset here lands on an unrelated tuple — which, if live,
		// would make the redirect resolve the root's index entry to a foreign row.
		// PG's heap_prune_chain stops for the same reason (`!HeapTupleHeaderIsHotUpdated`
		// ends the chain, pruneheap.c).
		if !t.Header.IsHotUpdated() {
			return 0
		}
		if t.Header.CTID.Offset == cur {
			return 0 // self-reference guard
		}
		cur = t.Header.CTID.Offset
	}
	return 0
}
