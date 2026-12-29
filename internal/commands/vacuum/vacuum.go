// Package vacuum implements goopg's v0 VACUUM and ANALYZE.
//
// Scope and growth path are documented in
// docs/design/0016-vacuum-and-analyze.md. v0 reclaims dead heap tuples
// at page granularity, returns full-scan ANALYZE statistics, and
// provides a REINDEX bridge for B-tree cleanup until per-entry index
// removal lands.
package vacuum

import (
	"errors"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/activity"
)

// Stats summarises the outcome of one Vacuum invocation across every
// block in the relation.
type Stats struct {
	Pages  int // blocks visited
	Live   int // tuples that survived this pass
	Dead   int // tuples reclaimed (LP_NORMAL -> LP_UNUSED)
	// Of the survivors: the rows that a new transaction sees, and the deleted ones
	// that an old one may see.
	LiveTuples, RecentlyDead int
	// The relation's pages before and after the truncation.
	TotalPages, RelPages int
	Frozen int // tuples of which an id was frozen
	// SkippedAllVisible / SkippedAllFrozen count blocks jumped by the VM
	// skip. Callers must not advance relfrozenxid when SkippedAllVisible > 0
	// on a non-aggressive pass (vacuumlazy.c skippedallvis guard); all-frozen
	// skips never stall advancement.
	SkippedAllVisible int
	SkippedAllFrozen  int
	// SkippedPinned counts blocks a non-aggressive pass left unpruned
	// because another backend held a pin (no cleanup lock without
	// waiting; M0145-0008q). Their ids were read, though.
	SkippedPinned int
	OldestXmin        storage.TransactionID
	// The table's relfrozenxid and relminmxid after a pass with Cutoffs: no
	// block that was looked at has an older id. Zero if blocks were left out.
	NewRelFrozenXID storage.TransactionID
	NewRelMinMXID   multixact.MultiXactId
	// DeadTIDs is the list of heap (block, offset) pointers that were
	// reclaimed in this pass. Index vacuum uses these to remove stale
	// index entries (M0047-0002).
	DeadTIDs []storage.ItemPointer
}

// VacuumOptions controls optional vacuum behaviours beyond the core dead-tuple
// reclamation. All fields are optional; zero values disable the feature.
type VacuumOptions struct {
	// FSM, when non-nil, receives updated free-space entries after each page
	// prune so subsequent INSERTs can reuse freed space (M0046-0003).
	FSM *storage.FSM
	// VM, when non-nil, gets ALL_VISIBLE bits set per page after the prune
	// so index-only scans can skip heap fetches (M0046-0004).
	VM *storage.VisibilityMap
	// Delay paces the pass, or cancels it.
	Delay *Delay
	// Truncate drops trailing all-empty blocks after the scan
	// (vacuum_truncate GUC / reloption / statement param).
	Truncate bool
	// LockForTruncate tries to lock the relation against all others
	// (ConditionalLockRelation with AccessExclusiveLock). Without it nothing is
	// truncated: a row that another session puts into the tail would be lost.
	LockForTruncate func() (TruncateLock, bool)
	// FailsafeAge, when > 0 and the horizon's XID age reaches it, disables
	// skipping AND cost delays for this pass (upstream failsafe,
	// vacuumlazy.c:793–800 analog; GUC vacuum_failsafe_age).
	FailsafeAge int64
	// Aggressive forces a full scan of every block, ignoring VM skips —
	// upstream's cutoff-driven escalation / DISABLE_PAGE_SKIPPING
	// (vacuumlazy.c:793–800). Anti-wraparound autovacuum and VACUUM (FREEZE)
	// set this.
	Aggressive bool
	// IgnoreVisibilityMap scans the blocks that the visibility map says to skip.
	IgnoreVisibilityMap bool
	// Cutoffs, when set, activates tuple freezing. MultiXact has the members of
	// the MultiXactIds.
	Cutoffs   *Cutoffs
	MultiXact *multixact.Store
	// Horizon, when > 0, overrides the dead-tuple reclamation cutoff that
	// vacuumCore otherwise derives from mgr.OldestXmin(). The VACUUM operator
	// passes the session-local horizon (mgr.OldestXminForProc) for TEMPORARY
	// relations so a concurrent session's older snapshot does not pin reclamation
	// of temp-table rows it cannot see (horizons.spec, M0118-0009).
	Horizon storage.TransactionID
	// MaxDeadItemBytes is the dead-item store's budget, maintenance_work_mem
	// (autovacuum_work_mem for autovacuum) in bytes; 0 = unlimited. When the
	// store passes it mid-scan, FlushDeadItems runs the index and second heap
	// passes on what was collected so far (lazy_scan_heap → lazy_vacuum) and
	// the scan continues with an empty store. M0149-0033d.
	MaxDeadItemBytes int64
	FlushDeadItems   func(tids []storage.ItemPointer) error
	// LastDeadItems does the same with those that are left after the scan,
	// before the truncation.
	LastDeadItems func(stats Stats) error
	// Progress, when non-nil, receives pg_stat_progress_vacuum updates.
	Progress *Progress
}

// VacuumWithOptions is the full-featured Vacuum entry point. All optional
// behaviours (FSM, VM, freeze) are controlled through opts.
func VacuumWithOptions(pool *storage.Pool, mgr *transam.Manager, rel storage.RelFileNode,
	opts VacuumOptions) (Stats, error) {
	return vacuumCore(pool, mgr, rel, opts)
}

// Vacuum runs a heap page-prune across every block of rel using the
// MVCC-derived oldest-xmin horizon. Pages that no longer contain dead
// tuples are still pinned and re-flushed only if any tuple was
// reclaimed; otherwise they're left untouched.
//
// Reclamation goes through the HOT-chain / multixact-aware
// `storage.PageVacuumPrune` (the sibling of the opportunistic
// `PagePruneOpt`): dead HOT chain roots become `ItemIDRedirect` so the
// index entry keeps resolving to the live tip, and an updater-bearing
// multixact xmax is resolved to its updater before the horizon compare.
// When the buffer pool has a `LogHeapPruneOpt` hook wired (the normal
// runtime case), each pruned page emits a logical prune redo record
// carrying the redirect + unused slot lists — replay reproduces the
// same redirects bit-for-bit. When the hook is absent (test pools),
// Vacuum falls back to MarkDirty so the FPI-on-every-dirty path keeps
// the change durable.
//
// VACUUM does not touch indexes — see Reindex for the bridge until
// B-tree page deletion lands.
func Vacuum(pool *storage.Pool, mgr *transam.Manager, rel storage.RelFileNode) (Stats, error) {
	return vacuumCore(pool, mgr, rel, VacuumOptions{})
}

// VacuumWithFSM is Vacuum with a Free Space Map (M0046-0003).
func VacuumWithFSM(pool *storage.Pool, mgr *transam.Manager, rel storage.RelFileNode, fsm *storage.FSM) (Stats, error) {
	return vacuumCore(pool, mgr, rel, VacuumOptions{FSM: fsm})
}

// VacuumWithFSMAndVM runs vacuum, updating both the FSM (M0046-0003) and the
// Visibility Map (M0046-0004).
func VacuumWithFSMAndVM(pool *storage.Pool, mgr *transam.Manager, rel storage.RelFileNode,
	fsm *storage.FSM, vm *storage.VisibilityMap) (Stats, error) {
	return vacuumCore(pool, mgr, rel, VacuumOptions{FSM: fsm, VM: vm})
}

// skipPagesThreshold is SKIP_PAGES_THRESHOLD (vacuumlazy.c).
const skipPagesThreshold = 32

func vacuumCore(pool *storage.Pool, mgr *transam.Manager, rel storage.RelFileNode,
	opts VacuumOptions) (Stats, error) {
	horizon := opts.Horizon
	if horizon == storage.InvalidTransactionID {
		horizon = mgr.OldestXmin()
	}
	nBlocks, err := pool.NBlocks(rel)
	if err != nil {
		return Stats{}, err
	}
	stats := Stats{OldestXmin: horizon, TotalPages: int(nBlocks), RelPages: int(nBlocks)}
	var freeze *freezer
	left := oldest{}
	if opts.Cutoffs != nil {
		freeze = &freezer{cut: *opts.Cutoffs, mxs: opts.MultiXact, rel: rel, running: mgr.IsXIDActive, committed: storage.XidCommitted}
		left = oldest{freeze.cut.OldestXmin, freeze.cut.OldestMxact}
	}
	logPrune := pool.LogHeapPruneOpt()
	counter := tupleCounter{mxs: opts.MultiXact, running: mgr.IsXIDActive, committed: storage.XidCommitted}
	count := func(page storage.Page) error {
		live, dead, err := counter.page(page)
		stats.LiveTuples += live
		stats.RecentlyDead += dead
		return err
	}

	// Failsafe escalation (upstream vacuum_failsafe_age): when the horizon's
	// age is critical, behave aggressively and drop cost pacing so the pass
	// finishes fast and advances relfrozenxid.
	if opts.FailsafeAge > 0 && mgr != nil {
		if nextXID := mgr.NextXID(); nextXID > horizon &&
			int64(nextXID-horizon) >= opts.FailsafeAge {
			opts.Aggressive = true
			if opts.Delay != nil {
				opts.Delay.failsafe = true
			}
		}
	}
	nonempty := storage.BlockNumber(0) // nonempty_pages
	skipping := !opts.Aggressive && !opts.IgnoreVisibilityMap
	// looked is the end of the last run of all-visible blocks, and skipTo as far as
	// they are skipped: short runs are read (SKIP_PAGES_THRESHOLD).
	var looked, skipTo storage.BlockNumber
	if p := opts.Progress; p != nil {
		p.HeapBlksTotal.Store(int64(nBlocks))
		p.MaxDeadTupleBytes.Store(opts.MaxDeadItemBytes)
		p.setPhase(PhaseScanHeap)
	}
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		if err := opts.Delay.Point(); err != nil {
			return stats, err
		}
		// lazy_scan_heap: when the dead-item store has outgrown its budget,
		// vacuum the indexes and the heap for what it holds (lazy_vacuum)
		// before reading the next block.
		if opts.FlushDeadItems != nil && opts.MaxDeadItemBytes > 0 && len(stats.DeadTIDs) > 0 &&
			DeadItemsBytes(stats.DeadTIDs) > opts.MaxDeadItemBytes {
			if err := opts.FlushDeadItems(stats.DeadTIDs); err != nil {
				return stats, err
			}
			stats.DeadTIDs = nil
			if p := opts.Progress; p != nil {
				p.DeadTupleBytes.Store(0)
				p.NumDeadItemIDs.Store(0)
				p.setPhase(PhaseScanHeap)
			}
		}
		if p := opts.Progress; p != nil {
			p.HeapBlksScanned.Store(int64(blk))
		}
		// VM skip (upstream heap_vac_scan_next_block): a non-aggressive pass
		// jumps all-visible blocks entirely — EXCEPT the final block, which
		// upstream always scans for tail-truncation decisions
		// (access/heap/vacuumlazy.c:1726–1729). All-frozen skips are counted
		// separately so they do not stall relfrozenxid advancement.
		isLastBlock := blk == nBlocks-1
		if skipping && opts.VM != nil && blk >= looked {
			for looked = blk; looked < nBlocks-1 && opts.VM.AllVisible(rel, looked); looked++ {
			}
			if looked-blk >= skipPagesThreshold {
				skipTo = looked
			}
			looked = max(looked, blk+1)
		}
		if blk < skipTo && !isLastBlock && opts.VM.AllVisible(rel, blk) {
			if opts.VM.AllFrozen(rel, blk) {
				stats.SkippedAllFrozen++
			} else {
				stats.SkippedAllVisible++
			}
			// A skipped block was NOT examined, so it must be assumed
			// non-empty: it is all-visible, which for a heap page means it
			// holds live tuples. Upstream advances `vacrel->nonempty_pages`
			// on this very path (heap_vac_scan_next_block, vacuumlazy.c) —
			// without it, a trailing run of skipped all-visible blocks looks
			// empty to the truncation step below and live data is dropped.
			nonempty = blk + 1
			continue
		}
		slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			return stats, err
		}
		page := slot.Page()
		// Skip uninitialised pages; an extension may have allocated
		// the block without writing tuples yet.
		slot.RLock()
		isNew := storage.IsNew(page)
		slot.RUnlock()
		if isNew {
			pool.Unpin(slot)
			stats.Pages++
			continue
		}
		// Take the page's cleanup lock: the exclusive content lock, held
		// while this pin is the only one, because the repack moves tuple
		// bytes a pinned reader may still be using (M0145-0008q). PG's
		// lazy_scan_heap tries ConditionalLockBufferForCleanup first; a
		// non-aggressive pass that cannot get it scans the page without
		// pruning (lazy_scan_noprune), and only an aggressive pass waits.
		// goopg's non-aggressive pass does the same under the share lock:
		// it counts the tuples the prune would keep (reltuples), assumes
		// the page non-empty for truncation, and neither prunes, freezes
		// nor sets VM bits.
		if !pool.ConditionalLockForCleanup(slot) {
			if !opts.Aggressive {
				slot.RLock()
				live, lerr := storage.PageCountVacuumLive(page, horizon)
				if freeze != nil && lerr == nil {
					var ids oldest
					ids, _, lerr = freeze.unfrozen(page)
					left.merge(ids)
				}
				if lerr == nil {
					lerr = count(page)
				}
				slot.RUnlock()
				pool.Unpin(slot)
				if lerr != nil {
					return stats, lerr
				}
				stats.Pages++
				stats.Live += live
				stats.SkippedPinned++
				nonempty = blk + 1
				opts.Delay.Page(false)
				continue
			}
			lockForCleanupReportingWait(pool, slot)
		}

		pageDirty := false

		// Dead-tuple reclamation pass. PageVacuumPrune is HOT-chain-aware
		// (dead chain roots become ItemIDRedirect so the index entry keeps
		// resolving to the live tip) and multixact-aware (an updater-bearing
		// multi xmax resolves its updater before the horizon compare). The old
		// naive "xmax < horizon → remove slot" pass broke HOT chains and treated
		// a raw MultiXactId as an xid — see the freeze-the-dead spec (M0118-0009).
		// markUnusedNow stays false: vacuumCore does not know whether the
		// relation has indexes, so a dead non-HOT tuple is left LP_DEAD for
		// the index pass (PG sets it only for an index-less relation).
		pr, liveOnPage, err := storage.PageVacuumPrune(page, horizon, false)
		if err != nil {
			slot.Unlock()
			pool.Unpin(slot)
			return stats, err
		}
		// Dead items do not make the page non-empty for the truncation: they
		// are gone by then, or countNondeletablePages finds them.
		if liveOnPage > 0 {
			nonempty = blk + 1
		}
		reclaimed := pr.Reclaimed()
		stats.Live += liveOnPage
		if reclaimed > 0 {
			if logPrune != nil {
				err = pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
					return logPrune(rel, blk, pr.Redirects, pr.Dead, pr.Unused, pr.ConflictHorizon, image)
				})
				if err != nil {
					slot.Unlock()
					pool.Unpin(slot)
					return stats, err
				}
			} else {
				pool.MarkDirty(slot)
			}
			pageDirty = true
			stats.Dead += reclaimed
			// Reclaiming items does not make the page non-empty for tail
			// truncation (vacuumlazy.c hastup counts only NORMAL/REDIRECT
			// survivors): the used-pointer check above already reflects the
			// post-prune state.
		}
		// Collect dead TIDs for index vacuum (M0047-0002): every LP_DEAD item
		// on the page, whether this prune or an earlier on-access prune left
		// it dead (lazy_scan_prune's deadoffsets; M0145-0008v). Unused items
		// have no index entry; redirected roots keep theirs valid.
		deadItems, derr := storage.PageDeadItems(page)
		if derr != nil {
			slot.Unlock()
			pool.Unpin(slot)
			return stats, derr
		}
		for _, s := range deadItems {
			stats.DeadTIDs = append(stats.DeadTIDs, storage.ItemPointer{Block: blk, Offset: s})
		}
		if p := opts.Progress; p != nil && len(deadItems) > 0 {
			p.NumDeadItemIDs.Store(int64(len(stats.DeadTIDs)))
			p.DeadTupleBytes.Store(DeadItemsBytes(stats.DeadTIDs))
		}

		if err := count(page); err != nil {
			slot.Unlock()
			pool.Unpin(slot)
			return stats, err
		}
		if freeze != nil {
			slots, ids, err := freeze.freezePage(page)
			if err == nil && len(slots) > 0 {
				if logFrz := pool.LogHeapFreeze(); logFrz != nil {
					err = pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
						return logFrz(rel, blk, page, slots, image)
					})
				} else {
					pool.MarkDirty(slot)
				}
				pageDirty = true
				stats.Frozen += len(slots)
			}
			if err != nil {
				slot.Unlock()
				pool.Unpin(slot)
				return stats, err
			}
			left.merge(ids)
		}

		// Record updated free space in FSM (M0046-0003).
		if opts.FSM != nil {
			opts.FSM.RecordFreeSpaceForPage(rel, blk, page)
		}
		// Update VM bits (M0046-0004 + probe-audit two-bit extension):
		// ALL_VISIBLE when every remaining tuple is visible to the horizon;
		// additionally ALL_FROZEN when no tuple has an id that is not frozen.
		//
		// The heap page's PD_ALL_VISIBLE goes with the map's ALL_VISIBLE bit
		// (M0122-0012 C47): lazy_scan_prune sets it with PageSetAllVisible and
		// dirties the page before visibilitymap_set, and clears it with the
		// map when the page is no longer all-visible (vacuumlazy.c). The map
		// record's redo sets it on a standby (recovery.go), so this keeps the
		// primary's pages the same. A seq scan skips per-tuple visibility on
		// a page with the bit.
		if opts.VM != nil {
			vis := Visibility{VM: opts.VM, OldestXmin: horizon}
			set, dirtied := vis.mark(pool, slot, rel, blk)
			if !set {
				if storage.PageClearAllVisible(page) {
					pool.MarkDirty(slot)
					dirtied = true
				}
				opts.VM.ClearBlockNoWAL(rel, blk)
			}
			pageDirty = pageDirty || dirtied
		}
		slot.Unlock()
		pool.Unpin(slot)
		opts.Delay.Page(pageDirty)
		stats.Pages++
		// stats.Live / stats.Dead are accumulated in the reclamation pass above.
	}

	if freeze != nil && stats.SkippedAllVisible == 0 {
		stats.NewRelFrozenXID, stats.NewRelMinMXID = left.xid, left.multi
	}
	if p := opts.Progress; p != nil {
		p.HeapBlksScanned.Store(int64(nBlocks))
	}
	// lazy_scan_heap's last FreeSpaceMapVacuumRange (vacuumlazy.c): the
	// space recorded above becomes visible to searches from the FSM root,
	// which RecordPageWithFreeSpace alone does not do (M0146-0216).
	if opts.FSM != nil && nBlocks > 0 {
		opts.FSM.PGVacuumRange(rel, 0, nBlocks)
		opts.FSM.ForgetTargetBlocks(rel)
	}

	// Tail truncation (vacuum_truncate): drop trailing never-populated /
	// fully-empty blocks. WAL-first emission + invalidation + smgr shrink are
	// encapsulated in the pool helper.
	if opts.LastDeadItems != nil {
		if err := opts.LastDeadItems(stats); err != nil {
			return stats, err
		}
	}
	if keep := nonempty; opts.Truncate && opts.LockForTruncate != nil && keep < nBlocks && shouldAttemptTruncation(nBlocks, keep) {
		if err := truncateHeap(pool, rel, nBlocks, keep, opts); err != nil {
			return stats, err
		}
		n, err := pool.NBlocks(rel)
		if err != nil {
			return stats, err
		}
		stats.RelPages = int(n)
	}
	return stats, nil
}

// TruncateLock is an AccessExclusiveLock on the relation.
type TruncateLock struct {
	Release func()
	// Wanted reports whether somebody waits for a lock on the relation.
	Wanted func() bool
}

// vacuumlazy.c's VACUUM_TRUNCATE_LOCK_CHECK_INTERVAL, _WAIT_INTERVAL and
// _TIMEOUT.
const (
	truncateLockCheckInterval = 20 * time.Millisecond
	truncateLockWaitInterval  = 50 * time.Millisecond
	truncateLockTimeout       = 5 * time.Second
)

// truncateHeap is lazy_truncate_heap: it removes the pages from nonempty on that
// are still empty once nobody else uses the relation, which had nBlocks when the
// scan began. If the lock is not to be had, the pages stay.
func truncateHeap(pool *storage.Pool, rel storage.RelFileNode, nBlocks, nonempty storage.BlockNumber, opts VacuumOptions) error {
	for {
		var lock TruncateLock
		for start := time.Now(); ; time.Sleep(truncateLockWaitInterval) {
			var ok bool
			if lock, ok = opts.LockForTruncate(); ok {
				break
			}
			if time.Since(start) > truncateLockTimeout {
				return nil
			}
		}
		again, err := func() (bool, error) {
			defer lock.Release()
			// Pages that were added since then are not empty.
			if n, err := pool.NBlocks(rel); err != nil || n != nBlocks {
				return false, err
			}
			keep, wanted, err := countNondeletablePages(pool, rel, nBlocks, nonempty, lock)
			if err != nil || keep >= nBlocks {
				return false, err
			}
			if err := pool.TruncateRelationTail(rel, keep); err != nil {
				return false, err
			}
			// smgrtruncate truncates the FSM with the heap
			// (FreeSpaceMapPrepareTruncateRel): a free-space entry
			// left for a removed block sends the next insert past EOF.
			opts.FSM.TruncateRel(rel, keep)
			// Same for the visibility map (visibilitymap_prepare_truncate):
			// a stale all-visible bit past the new end would over-report
			// relallvisible and hand a re-extended page visibility it
			// never earned.
			opts.VM.TruncateRel(rel, keep)
			nBlocks = keep
			return wanted && keep > nonempty, nil
		}()
		if err != nil || !again {
			return err
		}
	}
}

// countNondeletablePages is count_nondeletable_pages: it looks again, from the
// end, whether the pages are empty, since others could write to them until the
// lock was taken. It stops early if somebody else wants a lock.
func countNondeletablePages(pool *storage.Pool, rel storage.RelFileNode, nBlocks, nonempty storage.BlockNumber, lock TruncateLock) (keep storage.BlockNumber, wanted bool, err error) {
	checked := time.Now()
	for blk := nBlocks; blk > nonempty; {
		if blk%32 == 0 && time.Since(checked) >= truncateLockCheckInterval {
			if lock.Wanted() {
				return blk, true, nil
			}
			checked = time.Now()
		}
		blk--
		s, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			return nBlocks, false, err
		}
		s.RLock()
		used := 0
		if !storage.IsNew(s.Page()) {
			used, err = storage.PageUsedLinePointerCount(s.Page())
		}
		s.RUnlock()
		pool.Unpin(s)
		if err != nil {
			return nBlocks, false, err
		}
		if used > 0 {
			return blk + 1, false, nil
		}
	}
	return nonempty, false, nil
}

// relTruncateMinimum and relTruncateFraction are vacuumlazy.c's
// REL_TRUNCATE_MINIMUM and REL_TRUNCATE_FRACTION.
const (
	relTruncateMinimum  = 1000
	relTruncateFraction = 16
)

// shouldAttemptTruncation is vacuumlazy.c's should_attempt_truncation: give
// back a relation's empty tail only when it is at least REL_TRUNCATE_MINIMUM
// pages or 1/REL_TRUNCATE_FRACTION of the relation. A smaller tail — such as
// the unused pages of a COPY's last bulk extension (M0146-0009h) — stays.
func shouldAttemptTruncation(relPages, nonemptyPages storage.BlockNumber) bool {
	possiblyFreeable := relPages - nonemptyPages
	return possiblyFreeable > 0 &&
		(possiblyFreeable >= relTruncateMinimum || possiblyFreeable >= relPages/relTruncateFraction)
}

// AnalyzeStats is the v0 ANALYZE output. Sampling and per-column
// histograms are deferred — see the design doc.
type AnalyzeStats struct {
	Pages    int
	Rows     int     // visible (not just live-on-page) tuples
	AvgWidth float64 // average bytes-per-tuple including header
}

// Analyze walks every block of rel and returns row count plus average
// tuple width. v0 uses a fresh snapshot from mgr to count "currently
// live" tuples, matching upstream's reltuples definition.
func Analyze(pool *storage.Pool, mgr *transam.Manager, rel storage.RelFileNode, mxs *multixact.Store) (AnalyzeStats, error) {
	tx, err := mgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return AnalyzeStats{}, err
	}
	defer mgr.Rollback(tx)
	snap, err := mgr.SnapshotFor(tx)
	if err != nil {
		return AnalyzeStats{}, err
	}
	nBlocks, err := pool.NBlocks(rel)
	if err != nil {
		return AnalyzeStats{}, err
	}
	out := AnalyzeStats{Pages: int(nBlocks)}
	var totalBytes int64
	for blk := storage.BlockNumber(0); blk < nBlocks; blk++ {
		slot, err := pool.Pin(storage.BufferTag{Rel: rel, Block: blk})
		if err != nil {
			return out, err
		}
		page := slot.Page()
		if storage.IsNew(page) {
			pool.Unpin(slot)
			continue
		}
		count, err := storage.PageLinePointerCount(page)
		if err != nil {
			pool.Unpin(slot)
			return out, err
		}
		for s := uint16(1); s <= uint16(count); s++ {
			t, err := storage.PageGetHeapTuple(page, s)
			if errors.Is(err, storage.ErrUnsupportedItem) {
				// LP_UNUSED / LP_DEAD / LP_REDIRECT slot — not a live
				// tuple, but not a corruption signal either.
				continue
			}
			if err != nil {
				pool.Unpin(slot)
				return out, err
			}
			// MultiXact store threaded from the caller (the autovacuum
			// Launcher's process-shared store; nil disables the multi path).
			// Resolves an updater-bearing multi xmax to its updater before
			// judging visibility so the live-row count does not undercount a
			// live, only-row-locked tuple as invisible. M0118-0003.
			if !transam.TupleVisibleSubxact(t.Header, snap, tx.XID, mgr, storage.InvalidCommandId, nil, mxs) {
				continue
			}
			out.Rows++
			totalBytes += int64(int(t.Header.Hoff) + len(t.Data))
		}
		pool.Unpin(slot)
	}
	if out.Rows > 0 {
		out.AvgWidth = float64(totalBytes) / float64(out.Rows)
	}
	return out, nil
}

// Visibility is what decides a page's visibility-map bits: the pass's
// OldestXmin. A nil VM leaves the map alone.
type Visibility struct {
	VM         *storage.VisibilityMap
	OldestXmin storage.TransactionID
}

// mark sets the page's all-visible or all-frozen bit if the page qualifies.
// The caller holds the page's exclusive content lock.
func (v Visibility) mark(pool *storage.Pool, slot *storage.Slot, rel storage.RelFileNode, blk storage.BlockNumber) (set, dirtied bool) {
	if v.VM == nil {
		return false, false
	}
	page := slot.Page()
	switch {
	case storage.PageAllFrozen(page):
		dirtied = setPageAllVisible(pool, slot, page)
		v.VM.SetAllFrozen(rel, blk)
	case storage.PageAllVisible(page, v.OldestXmin):
		dirtied = setPageAllVisible(pool, slot, page)
		v.VM.SetAllVisible(rel, blk)
	default:
		return false, false
	}
	return true, dirtied
}

// setPageAllVisible sets the page's PD_ALL_VISIBLE and dirties it when it was
// not already set, reporting whether it did (PageSetAllVisible +
// MarkBufferDirty in lazy_scan_prune). The caller holds the page's cleanup
// lock.
func setPageAllVisible(pool *storage.Pool, slot *storage.Slot, page storage.Page) bool {
	if storage.PageIsAllVisible(page) {
		return false
	}
	storage.PageSetAllVisible(page)
	pool.MarkDirty(slot)
	return true
}

// lockForCleanupReportingWait is LockBufferForCleanup's wait as
// pg_stat_activity shows it: while another backend's pin keeps the cleanup
// lock away, the vacuuming backend reports wait_event_type BufferPin /
// wait_event BufferPin (pgstat_report_wait_start(WAIT_EVENT_BUFFER_PIN) in
// bufmgr.c). M0149-0033c.
func lockForCleanupReportingWait(pool *storage.Pool, slot *storage.Slot) {
	if pool.ConditionalLockForCleanup(slot) {
		return
	}
	reg, procNum, ok := activity.LookupCurrentGoroutine()
	if ok && reg != nil {
		reg.WaitEventStart(procNum, activity.WaitTypeBufferPin, activity.WaitBufferPin)
		defer reg.WaitEventEnd(procNum)
	}
	pool.LockForCleanup(slot)
}
