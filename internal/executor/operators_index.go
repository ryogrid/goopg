package executor

import (
	"fmt"
	"sort"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// hotChainContinues reports whether next is the version that the update
// recorded in prev's xmax created. A rolled-back update leaves HEAP_HOT_UPDATED
// and t_ctid behind, and the slot they name can be pruned and given to another
// row (heap_hot_search_buffer's prev_xmax test). The zero prev starts a chain;
// a frozen xmin no longer tells. P0-E15.
func hotChainContinues(prev, next storage.HeapTupleHeader) bool {
	if prev.Xmin == storage.InvalidTransactionID || next.Xmin < storage.FirstNormalTransactionID {
		return true
	}
	if storage.IsHeapTupleLockOnly(prev.Infomask) {
		return false
	}
	xmax := prev.Xmax
	if storage.IsHeapTupleXmaxMulti(prev.Infomask) {
		if storage.ResolveMultiUpdater == nil {
			return true
		}
		updater, hasUpdater, resolved := storage.ResolveMultiUpdater(xmax)
		if !resolved {
			return true
		}
		if !hasUpdater {
			return false
		}
		xmax = updater
	}
	return xmax == next.Xmin
}

// followHOTChain walks the HOT chain starting at startSlot on the given
// page and returns the first visible tuple along with its actual slot.
// Returns (HeapTuple{}, 0, false) when no visible tuple exists in the chain.
//
// HOT invariant: all versions in a chain reside on the same page, so no
// additional I/O is needed. The caller must hold at least a read lock on
// the page for the duration of this call.
//
// ItemIDRedirect line pointers (created by opportunistic pruning when a chain
// root is freed) are followed transparently — the redirect leads to the live
// chain tip, skipping the freed slots.
// Only the start of a chain can be one: further on it is the root of another
// row, which got the slot after the update that made the link was rolled back.
func followHOTChain(page storage.Page, startSlot uint16, snap transam.Snapshot, xid storage.TransactionID, mxs *multixact.Store, curcid storage.CommandId, combo *transam.ComboCIDStore, subx transam.SubxactResolver) (storage.HeapTuple, uint16, bool) {
	// A chain visits distinct slots of ONE page, so MaxHeapTuplesPerPage is
	// both the tightest correct cycle guard and the only bound PG's
	// heap_hot_search_buffer implies (it loops until at_chain_end). The
	// arbitrary 64 used here until M0131-S32 made the 65th version of a
	// repeatedly-HOT-updated row unreachable through the index while a seq
	// scan still returned the 64th — a silent wrong answer for one client on
	// one row (docs/design/0131-0025).
	const maxChain = storage.MaxHeapTuplesPerPage
	cur := startSlot
	var prev storage.HeapTupleHeader // zero after a redirect
	for i := 0; i < maxChain; i++ {
		// Check line-pointer flags before fetching tuple bytes.
		item, err := storage.PageGetItemID(page, cur)
		if err != nil {
			return storage.HeapTuple{}, 0, false
		}
		if item.Flags == storage.ItemIDRedirect && i == 0 {
			// Pruning converted this slot to a redirect. Follow it.
			next := item.Offset // Offset holds the redirect target slot
			if next == cur {
				return storage.HeapTuple{}, 0, false // self-reference guard
			}
			prev = storage.HeapTupleHeader{}
			cur = next
			continue
		}
		if item.Flags != storage.ItemIDNormal {
			return storage.HeapTuple{}, 0, false // unused or dead slot
		}
		t, err := storage.PageGetHeapTuple(page, cur)
		if err != nil {
			return storage.HeapTuple{}, 0, false
		}
		if !hotChainContinues(prev, t.Header) {
			return storage.HeapTuple{}, 0, false
		}
		if heapTupleVisible(&t.Header, &snap, xid, subx, curcid, combo, mxs) {
			return t, cur, true
		}
		if !t.Header.IsHotUpdated() {
			// Chain end: tuple is not visible and has no successor.
			return storage.HeapTuple{}, 0, false
		}
		prev = t.Header
		next := t.Header.CTID.Offset
		if next == cur {
			return storage.HeapTuple{}, 0, false // self-reference guard
		}
		cur = next
	}
	return storage.HeapTuple{}, 0, false
}

// followHOTChainNoCopy mirrors followHOTChain but uses the no-copy
// PageGetHeapTupleNoCopy variant. Caller MUST hold the page's
// content RLock for the lifetime of the returned tuple — the
// returned tuple.Data aliases the page bytes (M0092-0006).
func followHOTChainNoCopy(page storage.Page, startSlot uint16, snap transam.Snapshot, xid storage.TransactionID, mxs *multixact.Store, curcid storage.CommandId, combo *transam.ComboCIDStore, subx transam.SubxactResolver) (storage.HeapTuple, uint16, bool) {
	// Same bound as followHOTChain — see the rationale there (M0131-S32).
	const maxChain = storage.MaxHeapTuplesPerPage
	cur := startSlot
	var prev storage.HeapTupleHeader // zero after a redirect
	for i := 0; i < maxChain; i++ {
		item, err := storage.PageGetItemID(page, cur)
		if err != nil {
			return storage.HeapTuple{}, 0, false
		}
		if item.Flags == storage.ItemIDRedirect && i == 0 {
			next := item.Offset
			if next == cur {
				return storage.HeapTuple{}, 0, false
			}
			prev = storage.HeapTupleHeader{}
			cur = next
			continue
		}
		if item.Flags != storage.ItemIDNormal {
			return storage.HeapTuple{}, 0, false
		}
		t, err := storage.PageGetHeapTupleNoCopy(page, cur)
		if err != nil {
			return storage.HeapTuple{}, 0, false
		}
		if !hotChainContinues(prev, t.Header) {
			return storage.HeapTuple{}, 0, false
		}
		if heapTupleVisible(&t.Header, &snap, xid, subx, curcid, combo, mxs) {
			return t, cur, true
		}
		if !t.Header.IsHotUpdated() {
			return storage.HeapTuple{}, 0, false
		}
		prev = t.Header
		next := t.Header.CTID.Offset
		if next == cur {
			return storage.HeapTuple{}, 0, false
		}
		cur = next
	}
	return storage.HeapTuple{}, 0, false
}

// eachHeapChainMember iterates the same-page update chain rooted at
// startSlot on an already content-RLocked page: an ItemIDRedirect at
// startSlot is followed and every ItemIDNormal member is yielded to fn in
// chain order. A false return from fn ends the walk; a true return
// continues to the member's HOT successor (IsHotUpdated → CTID.Offset) when
// one exists, and ends it otherwise. A missing slot, a non-normal
// non-redirect line pointer, a self-referencing link, or
// MaxHeapTuplesPerPage hops also end it (same bound as followHOTChain —
// M0131-S32).
//
// Index entries reference the chain ROOT; probes that must judge the live
// row version iterate members and apply their own predicate instead of
// fetching ptr.Offset verbatim — after a committed HOT update the root is
// dead and a raw read reports a false no-match (M0143-0010).
func eachHeapChainMember(page storage.Page, startSlot uint16, fn func(t storage.HeapTuple, slot uint16) bool) {
	cur := startSlot
	var prev storage.HeapTupleHeader // zero after a redirect
	for i := 0; i < storage.MaxHeapTuplesPerPage; i++ {
		item, err := storage.PageGetItemID(page, cur)
		if err != nil {
			return
		}
		if item.Flags == storage.ItemIDRedirect && i == 0 {
			next := item.Offset
			if next == cur {
				return
			}
			prev = storage.HeapTupleHeader{}
			cur = next
			continue
		}
		if item.Flags != storage.ItemIDNormal {
			return
		}
		t, err := storage.PageGetHeapTuple(page, cur)
		if err != nil {
			return
		}
		if !hotChainContinues(prev, t.Header) {
			return
		}
		if !fn(t, cur) {
			return
		}
		if !t.Header.IsHotUpdated() {
			return
		}
		prev = t.Header
		next := t.Header.CTID.Offset
		if next == cur {
			return
		}
		cur = next
	}
}

// heapChainDeadToAll walks the HOT chain from startSlot testing every
// member against storage.TupleDeadToAll (C3-S2: the executor's analog of
// PG heap_hot_search_buffer's all_dead outcome). It returns true only when
// EVERY reachable member is provably dead to all snapshots — the oracle
// that admits an index entry to the kill list (design D6: strict subset of
// VACUUM's reclaim; a single unprovable member vetoes the kill). A broken
// or recycled chain (Unused/Dead line pointer, decode failure) is
// conservatively NOT dead-to-all: the heap slot may already carry an
// unrelated tuple.
func heapChainDeadToAll(page storage.Page, startSlot uint16, oldestXmin storage.TransactionID) bool {
	// Same bound as followHOTChain — see the rationale there (M0131-S32). A
	// short bound here is not a wrong answer (it vetoes the index kill
	// conservatively) but it silently disables kills on long chains.
	const maxChain = storage.MaxHeapTuplesPerPage
	cur := startSlot
	var prev storage.HeapTupleHeader // zero after a redirect
	for i := 0; i < maxChain; i++ {
		item, err := storage.PageGetItemID(page, cur)
		if err != nil {
			return false
		}
		if item.Flags == storage.ItemIDRedirect && i == 0 {
			next := item.Offset
			if next == cur {
				return false
			}
			prev = storage.HeapTupleHeader{}
			cur = next
			continue
		}
		if item.Flags == storage.ItemIDDead {
			// PG heap_hot_search_buffer parity: a heap LP_DEAD line
			// pointer means prune already proved the chain member dead
			// to all snapshots — the most common post-prune kill case.
			return true
		}
		if item.Flags != storage.ItemIDNormal {
			return false
		}
		t, err := storage.PageGetHeapTupleNoCopy(page, cur)
		if err != nil {
			return false
		}
		if !hotChainContinues(prev, t.Header) {
			return false
		}
		if !storage.TupleDeadToAll(t.Header, oldestXmin) {
			return false
		}
		if !t.Header.IsHotUpdated() {
			return true // chain ends here; every member was dead-to-all
		}
		prev = t.Header
		next := t.Header.CTID.Offset
		if next == cur {
			return false
		}
		cur = next
	}
	return false
}

// flushKills runs the deferred exclusive-latched marking pass (C3-S3,
// design §4b) over the kill list collected during Next(). Best-effort:
// KillItems drops anything whose leaf changed since capture (D7).
func (o *indexScanOp) flushKills() {
	if len(o.killList) == 0 || o.tree == nil {
		return
	}
	o.tree.KillItems(o.killList)
	o.killList = o.killList[:0]
}

type indexScanOp struct {
	heapPin      *storage.Slot // see unpinHeap
	heapPinBlock storage.BlockNumber

	// cond is plan.Cond compiled for the per-row filter (C43).
	cond compiledCond
	// filterRemoved counts the visible tuples cond rejected — PG's
	// nfiltered1 on the scan node (execScan.h ExecScan,
	// InstrCountFiltered1), shown as `Rows Removed by Filter`. Handed over
	// by maybeInstrument or the NLI probe sidecar; nil outside EXPLAIN
	// ANALYZE (M0122-0021).
	filterRemoved *int64

	// probeForm resolves the probe key's columns once and forms fixed-width
	// probes from a template (M0122-0012 slice 80).
	probeForm indexProbeForm
	// curSpare is the cursor the equality / range rescan re-aims.
	curSpare *nbtree.ScanCursor
	// rangeLoExcl / rangeHiExcl: the INDEX-ORDER exclusivity of the bounds
	// lookupRangeBounds returned — the plan's operators, swapped for a DESC
	// column, and forced exclusive where an open end became a NULL pivot
	// (nullStopRangeBound). Rescan hands them to the cursor.
	rangeLoExcl, rangeHiExcl bool

	plan *optimizer.IndexScan
	ctx  *Context
	// early is the condition of the Filter above, nil if that evaluates it alone.
	early *indexEarlyQual
	// enumTypes[i] is non-nil when Table.Columns[i] is a user-defined enum,
	// resolved ONCE in openPrep. Before this existed, Next() asked the
	// catalog per column PER ROW — 17.94% of TPC-H CPU on a schema with no
	// enums at all, two thirds of it RWMutex traffic. nil when the scan has
	// no enum column, which is every TPC-H and TPC-DS table.
	// See resolveEnumColumns (enumcols.go).
	enumTypes []*catalog.EnumType
	// colInfo is the per-column decode memo (resolveColTypeInfo), resolved
	// once in openPrep from o.plan.Table.Columns -- the SAME slice Next()
	// decodes with, which is the positional-indexing precondition
	// decodeRowIntoInfo documents. Without it this operator decoded through
	// the public entry points, which hardcode info = nil, so every value
	// re-derived its type facts from a string: 29.70% of TPC-H CPU reached
	// decodeRowRangeInfo this way. seqScanOp already threaded its memo.
	colInfo []colTypeInfo
	// arrayStyle is the session output style an array element or a
	// date-time range bound renders under at decode time, resolved in
	// openPrep when a column needs it (colsHaveArray) — the seq scan's
	// rule. The index scan used the boot default, so a timestamptz[] or
	// tstzrange read through an index ignored SET timezone. M0149-0046e.
	arrayStyle array.OutputStyle
	// M0092-0001: heap-fetch-lazy; M0142-0005b: TID-list-lazy too.
	// `tids`/`poss` are now a per-LEAF batch refilled from `cur` (the
	// leaf-grain nbtree.ScanCursor) only when Next() reaches the batch
	// end — not the whole match set collected eagerly in Rescan. This is
	// the index-side laziness PG's index_getnext_tid gives
	// nodeIndexscan.c: a probe whose consumer stops early (semi/anti
	// inner, LIMIT, a rejecting Filter) never pays to walk the leaf
	// pages it did not need.
	// `tids[i]` holds the (block, index-pointed offset) pair for the
	// i-th match of the CURRENT batch. The HOT-resolved actual
	// slot offset is computed PER Next() and recorded in lastTID for
	// currentTID() — the lockRowsOp consumer.
	//
	// Pre-M0092 the operator also kept `rows []Row` (fully materialised
	// matches via cloneRow per scanFn invocation), which dominated 34 %
	// of allocations in the post-M0091 pgbench select-only profile.
	// The new lazy model decodes one row per Next() into the reusable
	// `scanRow` and returns a slot ALIASING it — caller must consume /
	// Materialize before the next Next() call (standard
	// MaterializedSlot contract).
	tids    []storage.ItemPointer
	idx     int
	lastTID storage.ItemPointer
	hasLast bool

	// C3-S2: physical index-entry positions parallel to tids (from
	// the cursor's per-leaf batch), and the kill list of entries whose
	// whole heap chain proved dead-to-all at the Next() visibility step.
	// S3 turns killList into the deferred exclusive-latched mark pass at
	// Close/Rescan; S2 only collects.
	poss     []nbtree.ScanPos
	killList []nbtree.KillItem

	// M0142-0005b cursor state. `cur` is the live ScanCursor (nil once
	// exhausted); `scanDone` marks the scan fully drained; `sawTID`
	// records that the scan pulled at least one index entry — the
	// deferred SSI gap-lock oracle (ssiRecordIndexScanGapLock used to
	// read len(tids) at Rescan end, when the match set was materialised
	// eagerly; under laziness the answer is known only at exhaustion or
	// Rescan/Close, so finalizeIndexScanSSI fires once per scan at the
	// first of those three). `isFullKeyProbe` is stashed for that
	// deferred call; `ssiDone` makes it once-only.
	cur            *nbtree.ScanCursor
	rcur           *nbtree.ReverseScanCursor // IndexScan.Backward's cursor (M0148-0001c3a3); one of cur/rcur is live
	scanDone       bool
	sawTID         bool
	isFullKeyProbe bool
	ssiDone        bool

	// saopBounds/saopIdx/saopSeen implement the SAOP multi-descent as a
	// lazy chain of per-element cursors: bounds are encoded eagerly at
	// Rescan (same eval timing as the pre-cursor loop, same eager
	// per-element hash-bucket SIREADs), while each element's descent and
	// leaf reads happen only when the chain reaches it — mirroring PG's
	// own lazy array-element advance in index_getnext_tid. saopSeen
	// dedups TIDs across equal array elements (IN (1,1,2)).
	saopBounds [][2][]byte
	// saopExcl is each element's bound exclusivity (lo, hi), aligned with
	// saopBounds (M0148-0001c3a4 (c)).
	saopExcl [][2]bool
	saopIdx  int
	saopSeen   map[storage.ItemPointer]struct{}
	// trailCheck applies IndexScan.TrailingSAOP to each entry's key before
	// it is queued for a heap fetch (M0148-0001c3a4 (i)); built on the first
	// Rescan.
	trailCheck *trailingKeyCheck

	// skip-scan state (M0146-0005v, PG18's `_bt_skiparray`): a probe that
	// binds a NON-leading key column is executed as an outer loop over the
	// distinct values stored in the skipped leading columns — one descent
	// that finds each group's first entry (skipSeek as a strictly-past
	// bound), then one bounded probe descent per group, chained lazily
	// through nextLeafBatch exactly like the SAOP multi-descent. No
	// dedup map: the strictly-past successor guarantees strictly increasing
	// groups, unlike SAOP's possibly-duplicated array elements.
	skip btreeSkipEnum

	// pidx is what the participants share when this scan is the driving scan of a
	// Gather; nil for a serial scan (parallel_scan.go).
	pidx *parallelIndexScanState

	searches *int64 // EXPLAIN ANALYZE's count of descents

	// M0054-0006a: state captured at Open() time and reused across
	// Rescan() calls when the index probe is driven by an outer row
	// from a parent NestedLoopIndexJoin.
	heapRel storage.RelFileNode
	tree    *nbtree.BTree
	// M0072-0001: outerSlot is the slot the parent NLI bound via
	// BindOuter. The slot's Get(col) is read by lookupKey /
	// lookupRangeBounds / lookupKeys via evalExprSlot. nil when this
	// scan is run from a single-table path (the historical case):
	// then `o.plan.Key` / `LowKey` / `HighKey` must reduce to
	// constants. outerWidth is captured at BindOuter time so the
	// per-call evalExprSlot path has a consistent width hint
	// (preserves the legacy `len(o.outerRow)` bound check
	// equivalence without requiring a Width() method on SlotView).
	outerSlot  SlotView
	outerWidth int

	// scanRow is the per-Next decode buffer; reused across every
	// Next() call. The slot returned by Next() aliases this buffer.
	// Acquired in openPrep from the rowPool (M0068-0004), released
	// in Close.
	scanRow Row

	// deformBound is the EX1-02b exclusive deform width: the heap-fetch
	// path deforms columns [0, deformBound) instead of the full row,
	// because the Build-time consumer walk proved no consumer reads past
	// it (union of the parent walk, the leaf-local Cond refs, and the
	// index key columns as belt-and-braces over-widening — never the key
	// probe exprs, which index outer space on an NLI inner). Stamped by
	// both Build paths; 0 means unset and behaves as full width.
	// scanRow stays full-width — only the deform window narrows, so a
	// bound equal to the column count takes the exact pre-EX1-02b path.
	deformBound int
	// prunedBlock / prunedBlockSet remember the heap block the last
	// on-access prune ran for, so the prune runs once per block switch
	// (M0145-0008t).
	prunedBlock    storage.BlockNumber
	prunedBlockSet bool

	// M0092-0007: embedded slot reused across every Next() call so
	// we don't allocate a fresh MaterializedSlot per emission.
	// The returned `&o.slot` pointer is stable across calls; its
	// `row` field is overwritten each Next.
	slot MaterializedSlot

	// hashBucketScan is set in Open when this is a SERIALIZABLE equality scan
	// over a HASH index (design 0118-0099). When true the scan takes a
	// bucket-grain SIREAD on the index instead of a relation-grain / per-tuple
	// heap lock, and the per-tuple reads in Next switch to conflict-out-only so
	// they cannot coarsen into a heap-page lock that would re-introduce the
	// different-bucket false positive (predicate-hash spec).
	hashBucketScan bool
	// hashProbeFingerprint is the blob-format encoding of this scan's probe key
	// (ssiHashProbeFingerprint), which is what the bucket tag must be derived
	// from — NOT the tuple-image search key the same probe descends the tree
	// with. Set by lookupKey/lookupKeys, cleared per Rescan.
	hashProbeFingerprint []byte
}

// setFilterRemoveCounter implements filterRemoveCounter: the probe owns its
// Cond, so it owns the rejection count, as seqScanOp does for its absorbed
// qual.
func (o *indexScanOp) setIndexSearchCounter(n *int64) { o.searches = n }

func (o *indexScanOp) setFilterRemoveCounter(p *int64) { o.filterRemoved = p }

func newIndexScanOp(p *optimizer.IndexScan) *indexScanOp {
	return &indexScanOp{plan: p}
}

func (o *indexScanOp) Schema() optimizer.Schema { return o.plan.Output() }

// Open performs the one-time prep (lock + btree.Open) and then runs
// a single drain pass with no outer row bound (the historical
// single-table-IndexScan path). Parent operators that drive multiple
// probes (M0054-0006 NestedLoopIndexJoin) instead call Open and
// then `Rescan(outerRow)` per outer row.
//
// When o.ctx is already set (operator reused for a correlated scalar
// subquery across multiple outer rows), Open skips openPrep — the lock
// and btree handle are still valid — and just rescans with the new
// outer context. This avoids repeated lock-acquire + btree.Open
// overhead in the subqueryImpl correlated-operator cache path.
func (o *indexScanOp) Open(ctx *Context) error {
	if o.ctx != nil {
		// Reopen: lock already held, btree handle still valid.
		// Update context (new ctx.OuterRows from evalSubquery) and rescan.
		o.ctx = ctx
		return o.Rescan(nil, 0)
	}
	if err := o.openPrep(ctx); err != nil {
		return err
	}
	return o.Rescan(nil, 0)
}

// openPrep does the one-time setup that is independent of any outer
// row binding: context capture, relation lock acquisition, and
// btree.Open. NLI parents call this directly and then issue
// `Rescan(outerRow)` once per outer row without re-acquiring locks
// or re-opening the index.
func (o *indexScanOp) openPrep(ctx *Context) error {
	if ctx.Pool == nil || ctx.Catalog == nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "IndexScan requires storage handles in Context"}
	}
	if o.plan.Table != nil && !ctx.permsChecked && !dmlPrivilegePermittedAs(ctx, o.plan.Table, "SELECT", selectPrivilegeCheckRole(ctx, o.plan.PrivilegeCheckRoleSet, o.plan.PrivilegeCheckRole)) {
		return &ExecError{Code: "42501", Pos: o.plan.Pos(), Message: fmt.Sprintf("permission denied for table %s", o.plan.Table.Name)}
	}
	if err := refuseForeignHeap(ctx, o.plan.Table); err != nil {
		return err
	}
	o.ctx = ctx
	// Resolve enum columns ONCE here, not per row in Next(). See
	// resolveEnumColumns (enumcols.go) for the measurement that motivated it.
	// openPrep runs per execution, which is the lifetime that keeps this
	// memo DDL-safe -- the same rule the sequential scan and colTypeInfo use.
	if o.plan.Table != nil {
		o.enumTypes, _ = resolveEnumColumns(ctx.Catalog, o.plan.Table.Columns)
		o.colInfo = resolveColTypeInfo(o.plan.Table.Columns)
		o.arrayStyle = array.DefaultOutputStyle()
		if colsHaveArray(o.plan.Table.Columns) {
			o.arrayStyle = arrayOutputStyle(ctx)
		}
		// C34: walk past the columns no consumer reads.
		applyIndexReadSet(ctx, o.plan, o.colInfo)
	} else {
		o.enumTypes = nil
		o.colInfo = nil
	}
	if o.early != nil {
		o.early.open(ctx, o.colInfo, o.enumTypes != nil)
	}
	// The TID batch keeps its capacity across Open/Close (M0122-0012 slice
	// 81): a parameterised inner scan under a lateral join is closed and
	// re-opened per outer row — PG's ExecReScan keeps the scan's state — and
	// nil slices made every probe regrow both batches from zero (80 % of the
	// index scan's batch append was growslice on TPC-DS Q14).
	o.tids = o.tids[:0]
	o.poss = o.poss[:0]
	o.killList = nil
	o.idx = 0
	o.hasLast = false
	o.cur = nil
	o.rcur = nil
	o.scanDone = true
	o.sawTID = false
	o.isFullKeyProbe = false
	// ssiDone starts true: no scan is in flight, so the finalize call at
	// the top of the first Rescan must be a no-op. Rescan clears it once
	// a scan verdict is owed.
	o.ssiDone = true
	o.saopBounds = nil
	o.saopExcl = nil
	o.saopIdx = 0
	o.saopSeen = nil
	o.skip.reset(true)
	o.outerSlot = nil
	o.outerWidth = 0

	o.heapRel = ctx.Catalog.RelFileNode(o.plan.Table)
	if err := ctx.acquireRelLock(o.heapRel, lmgr.AccessShareLock); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}
	if err := ctx.acquireScanReadLockTxn(o.heapRel); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}
	// PostgreSQL locks every index of the scanned relation in AccessShare, not
	// only the one this scan probes (get_relation_info opens them all). M0118-0008
	// (partition-drop-index-locking).
	if err := ctx.acquireScanIndexReadLocksTxn(o.plan.Table); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}
	// M0118-0001: the SERIALIZABLE index-scan SIREAD predicate lock is no
	// longer acquired eagerly here. Its granularity depends on what the
	// probe matches and is decided by finalizeIndexScanSSI once the scan's
	// fate is known — at exhaustion, the next Rescan, or Close — via the
	// sawTID oracle (M0142-0005b deferred it past Rescan, where the cursor
	// has not yet been iterated): a matched equality probe relies on the
	// exact per-tuple SIREAD locks recorded in Next, while an empty
	// equality probe (the read-write-unique phantom gap) or a range scan
	// falls back to the relation-grain SIREAD. See ssiRecordIndexScanGapLock
	// for the multiple-row-versions rationale.
	idxRel := ctx.Catalog.IndexRelFileNode(o.plan.Index)
	tree, err := openIndexBTree(ctx, o.plan.Index, idxRel)
	if err != nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
	}
	o.tree = tree
	tree.CountSearches(o.searches)
	return nil
}

// BindOuter is invoked by the M0054-0006 NestedLoopIndexJoin parent
// before each Rescan. The bound slot is the input to evalExprSlot
// when resolving Key / LowKey / HighKey expressions that reference
// outer columns. (M0072-0001: was BindOuter(row Row); reads now go
// through SlotView.Get(col) so the NLI parent passes its persistent
// outerMS slot directly without the legacy `boundRow` concat.)
func (o *indexScanOp) BindOuter(slot SlotView, outerWidth int) {
	o.outerSlot = slot
	o.outerWidth = outerWidth
}

// Rescan re-drains the underlying index after binding an outer slot.
// The historical single-table-IndexScan path calls Open which calls
// Rescan(nil, 0); the M0054-0006 NLI path calls Open once then Rescan
// per outer row.
func (o *indexScanOp) Rescan(outerSlot SlotView, outerWidth int) error {
	o.unpinHeap(true)
	// M0142-0005b: the SSI gap-lock decision is deferred — the previous
	// scan's verdict (if any) is recorded before its state is reset.
	o.finalizeIndexScanSSI()
	o.flushKills() // C3-S3: mark pending kills before discarding them
	if o.skipRangeScan() && o.trailCheck == nil {
		c, err := newIndexColumnCheck(o.ctx, o.plan.Table, o.plan.Index, o.plan.SkipPrefix, func(ref *optimizer.ColumnRef) optimizer.Expr {
			return skipRangePred(ref, o.plan.LowKey, o.plan.HighKey, o.plan.LowOp, o.plan.HighOp)
		})
		if err != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		o.trailCheck = c
	}
	if o.plan.RowCompare != nil && o.trailCheck == nil {
		c, err := newIndexRowCheck(o.ctx, o.plan.Table, o.plan.Index, o.plan.RowCompare)
		if err != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		o.trailCheck = c
	}
	if o.plan.TrailingSAOP != nil && o.trailCheck == nil {
		c, err := newTrailingKeyCheck(o.ctx, o.plan.Table, o.plan.Index, o.plan.TrailingSAOP)
		if err != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		o.trailCheck = c
	}
	o.tids = o.tids[:0]
	o.poss = o.poss[:0]
	o.killList = o.killList[:0]
	o.idx = 0
	o.hasLast = false
	o.cur = nil
	o.rcur = nil
	o.scanDone = true
	o.sawTID = false
	o.ssiDone = false
	o.saopBounds = nil
	o.saopExcl = nil
	o.saopIdx = 0
	o.saopSeen = nil
	o.skip.reset(false)
	o.outerSlot = outerSlot
	o.outerWidth = outerWidth

	if o.tree == nil {
		// Defensive: openPrep must have been called.
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "indexScanOp.Rescan called before Open"}
	}

	// M0118-0001: only a FULL-KEY point lookup on a single-column index can
	// rely on the exact per-tuple SIREAD locks recorded in Next when it
	// matches. A leading-column probe on a composite index (e.g.
	// read-write-unique-4's `WHERE year = 2016` on PK (year, invoice_number))
	// is a RANGE over the unspecified trailing columns: it matches existing
	// rows yet still has a gap a concurrent (2016, N) INSERT could fall into,
	// so it must keep the relation-grain gap lock. Range scans likewise. The
	// decision is finalised by finalizeIndexScanSSI once the scan's fate is
	// known (exhaustion, the next Rescan, or Close — sawTID then plays the
	// role len(tids)>0 played when the set was materialised eagerly).
	o.isFullKeyProbe = len(o.plan.Index.Columns) == 1 &&
		(o.plan.Key != nil || len(o.plan.Keys) > 0 || len(o.plan.SAOPKeys) > 0)
	isFullKeyProbe := o.isFullKeyProbe
	// A hash index supports only single-column equality, so any full-key probe
	// over a declared-hash index is a bucket probe (design 0118-0099). Mark it so
	// the gap-lock and per-tuple-read paths use bucket-grain predicate locking.
	o.hashBucketScan = isFullKeyProbe && o.plan.Index.DeclaredHash
	o.hashProbeFingerprint = nil

	// M0146-0005v: btree skip-scan — an equality probe on a NON-leading key
	// column. Distinct-value enumeration of the skipped prefix plus per-group
	// bounded descents lives in rescanSkip / skipNextGroup. Dispatched BEFORE
	// the SAOP arm on purpose: a plan carrying both shapes is a planner bug,
	// and rescanSkip's shape check is what reports it rather than silently
	// running the SAOP half.
	if o.plan.Backward && ((o.plan.SkipPrefix > 0 && !o.skipRangeScan()) || len(o.plan.SAOPKeys) > 0) {
		// PG runs these backward too (array keys and skip arrays in reverse);
		// goopg's planner does not produce them yet, so one reaching here is a
		// planner bug.
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "backward index scan with a ScalarArrayOp or skip probe is not supported"}
	}
	if o.plan.SkipPrefix > 0 && !o.skipRangeScan() {
		return o.rescanSkip()
	}

	// B-14 (P2-09a): ScalarArrayOp multi-descent (`col = ANY (consts)`).
	// Exactly one probe shape is ever set on the node; SAOPKeys takes
	// precedence here only as a structural first branch, never alongside
	// another shape.
	if len(o.plan.SAOPKeys) > 0 {
		return o.rescanSAOP()
	}

	var loBytes, hiBytes []byte
	// Index-order bound exclusivity for the cursor. The plan's operators for
	// every branch but the range one (whose lookupRangeBounds works it out:
	// DESC swap, NULL pivots).
	loExcl, hiExcl := o.plan.LowOp == parser.OpGt, o.plan.HighOp == parser.OpLt
	if len(o.plan.Keys) > 0 {
		// Multi-column equality probe (M0054-0006-followup-Q9-
		// composite). Encode each leading column from
		// `Index.Columns[0..len(Keys)-1]` in order.
		//
		// `Keys` may bind a strict LEADING PREFIX of the index rather
		// than all of it (PG's `amoptionalkey` prefix probe: only the
		// first index column is required to have a qual,
		// indxpath.c:1029-1076). The suffix padding below is what makes
		// that a range rather than a point lookup, and it is the SAME
		// rule the single-`Key` branch has applied to composite indexes
		// since M0053-0001 — stated once per branch because the two
		// encode their lo bound differently, not because they differ
		// here.
		key, ok, err := o.lookupKeys()
		if err != nil {
			return err
		}
		if !ok {
			o.finalizeIndexScanSSI()
			return nil
		}
		loBytes = key
		hiBytes = key
		// A prefix probe's inclusive upper bound must cover every key
		// whose bound leading columns equal `key`, exactly as the
		// single-`Key` branch does below. A FULL-key probe must not be
		// padded: it is a point lookup and padding it would widen the
		// scan to every duplicate of the whole key, which is the same
		// set only for a unique index.
		if len(o.plan.Keys) < len(o.plan.Index.Columns) {
			hiBytes = o.ctx.compositeUpperBound(o.plan.Index, key)
		}
	} else if o.plan.Key != nil {
		// Single-column equality scan: probe key is both lo and hi.
		key, ok, err := o.lookupKey()
		if err != nil {
			return err
		}
		if !ok {
			o.finalizeIndexScanSSI()
			return nil
		}
		loBytes = key
		hiBytes = key
		// Composite-index leading-column probe (M0053-0001): the inclusive
		// upper bound must cover every key whose leading columns equal `key`.
		// How that is expressed depends on the key format — see
		// (*Context).compositeUpperBound.
		if len(o.plan.Index.Columns) > 1 {
			hiBytes = o.ctx.compositeUpperBound(o.plan.Index, key)
		}
	} else if o.skipRangeScan() {
		// M0148-0001c3a4 (j): a skip scan's range on Columns[SkipPrefix] —
		// the whole index, each entry checked by trailCheck.
		loBytes, hiBytes, loExcl, hiExcl = nil, nil, false, false
	} else {
		// Range scan: evaluate lo/hi bounds independently.
		lo, hiB, ok, err := o.lookupRangeBounds()
		if err != nil {
			return err
		}
		if !ok {
			o.finalizeIndexScanSSI()
			return nil
		}
		loBytes = lo
		hiBytes = hiB
		loExcl, hiExcl = o.rangeLoExcl, o.rangeHiExcl
		// M0134-0001 S4: strict bound ops make the scan stop EXCLUSIVE.
		// Composite padding must follow the bound's strictness: an inclusive hi
		// needs trailing +infinity to cover every key with the same leading
		// columns; an EXCLUSIVE hi must stay a bare prefix so keys equal to the
		// bound compare >= it. The lo side is symmetric: pad only when
		// EXCLUSIVE so the whole equal-key group is skipped. (Tuple-format
		// compositeUpperBound is a no-op; this matters for blob-format indexes.)
		if len(o.plan.Index.Columns) > 1 {
			if loBytes != nil && o.rangeLoExcl {
				loBytes = o.ctx.compositeUpperBound(o.plan.Index, loBytes)
			}
			if hiBytes != nil && !o.rangeHiExcl {
				hiBytes = o.ctx.compositeUpperBound(o.plan.Index, hiBytes)
			}
		}
	}

	// M0142-0005b: fully lazy iteration. Rescan builds only the leaf-grain
	// cursor — the descent NewScanCursor performs — and each Next() pulls
	// one leaf's in-range entries into the tids/poss batch on demand, so a
	// consumer that stops early never walks the leaf pages it did not need
	// (PG's index_getnext_tid model). HOT-chain follow + decode + detoast
	// stay per Next() as M0092-0001 made them.
	//
	// The participants of a Gather share the position (parallelIndexScanState).
	shared := o.pidx.scan(loBytes, hiBytes, loExcl, hiExcl)
	// The cursor is re-aimed, not reallocated, per rescan (M0122-0012 slice
	// 80): PG's btrescan reuses the scan's one BTScanOpaque, and a
	// parameterised inner index scan rescans once per outer row.
	if o.plan.Backward {
		// M0148-0001c3a3: the same bounds, walked from the high end down
		// (nbtree.ReverseScanCursor, _bt_lock_and_validate_left's
		// concurrent-split recovery on every left step).
		rcur, rerr := o.tree.NewReverseScanCursor(loBytes, hiBytes, loExcl, hiExcl, shared)
		if rerr != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: rerr.Error()}
		}
		o.cur, o.rcur = nil, rcur
	} else {
		if o.curSpare == nil {
			o.curSpare = new(nbtree.ScanCursor)
		}
		if err := o.tree.ResetScanCursor(o.curSpare, loBytes, hiBytes, loExcl, hiExcl, shared); err != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		o.cur, o.rcur = o.curSpare, nil
	}
	o.scanDone = false
	if o.hashBucketScan {
		if len(o.hashProbeFingerprint) > 0 {
			// Bucket-grain SIREAD on the hash index in place of the
			// relation-grain gap lock (design 0118-0099). The tag comes from the
			// probe's FINGERPRINT, which is what the INSERT side hashes;
			// loBytes is the tree search key and is a different encoding.
			ssiRecordHashBucketRead(o.ctx, o.heapRel.DBOid, o.plan.Index.OID, o.hashProbeFingerprint)
		} else {
			// No fingerprint (a key part this encoder cannot render): fall back
			// to the relation-grain gap lock below rather than silently holding
			// no predicate lock at all.
			o.hashBucketScan = false
		}
	}
	// The gap-lock decision is deferred: the matching TID set is no longer
	// known until the cursor is iterated. finalizeIndexScanSSI records it
	// once — at scan exhaustion inside Next, at the next Rescan, or at
	// Close — whichever comes first.
	return nil
}

// rescanSAOP performs the ScalarArrayOp multi-descent probe
// (`col = ANY (consts)` over the index's leading column): one point descent
// per array element, with the matching TIDs unioned.
//
// Two semantics details, both mirroring the Filter(InExpr) path this probe
// replaces:
//
//   - Duplicate elements (`IN (1,1,2)`) descend to the same leaf entries.
//     The repeat is suppressed so each matching row is emitted once.
//   - NULL elements match nothing (`col = NULL` is never true) and are
//     skipped, while the remaining elements still probe: `x IN (1, NULL)`
//     matches x=1 and excludes everything else, exactly like the filter.
//
// Per-descent bounds follow the single-Key branch: a leading-column probe
// on a composite index pads the inclusive upper bound via
// compositeUpperBound (M0053-0001). SSI mirrors it too: each descent takes
// its bucket-grain SIREAD on a hash index, and the gap lock is finalised
// over the unioned TID set.
func (o *indexScanOp) rescanSAOP() error {
	// M0142-0005b: element keys are still evaluated and encoded eagerly at
	// Rescan — preserving the pre-cursor eval timing and the eager
	// per-element hash-bucket SIREADs — but each element's descent and leaf
	// reads are deferred into the nextLeafBatch chain: one ScanCursor per
	// element, opened only when the previous element's cursor exhausts
	// (PG likewise advances its array elements lazily inside
	// index_getnext_tid). saopSeen dedups TIDs across equal elements; it
	// holds only TIDs actually pulled.
	o.saopSeen = make(map[storage.ItemPointer]struct{}, len(o.plan.SAOPKeys))
	hashRecorded := false
	windows, err := o.ctx.saopWindows(saopProbeSpec{
		table: o.plan.Table, index: o.plan.Index, prefix: o.plan.RangePrefix, elems: o.plan.SAOPKeys,
		low: o.plan.LowKey, high: o.plan.HighKey, lowOp: o.plan.LowOp, highOp: o.plan.HighOp, pos: o.plan.Pos(),
		op: o.plan.SAOPOp, colQuals: o.plan.SAOPColQuals, tail: o.plan.SAOPTail,
	}, o.tree, o.outerSlot)
	if err != nil {
		return err
	}
	for _, w := range windows {
		o.hashProbeFingerprint = ssiHashProbeFingerprint(o.plan.Index, w.parts)
		if o.hashBucketScan && len(o.hashProbeFingerprint) > 0 {
			ssiRecordHashBucketRead(o.ctx, o.heapRel.DBOid, o.plan.Index.OID, o.hashProbeFingerprint)
			hashRecorded = true
		}
		o.saopBounds = append(o.saopBounds, [2][]byte{w.lo, w.hi})
		o.saopExcl = append(o.saopExcl, [2]bool{w.loExcl, w.hiExcl})
	}
	if o.hashBucketScan && !hashRecorded {
		// No fingerprint (a key part this encoder cannot render, or every
		// element NULL): fall back to the relation-grain gap lock rather
		// than silently holding no predicate lock at all — mirrors the
		// single-key tail in Rescan.
		o.hashBucketScan = false
	}
	// Cursor chain opens lazily in nextLeafBatch. If every element was
	// NULL there is nothing to scan — finalise the gap lock now.
	if len(o.saopBounds) == 0 {
		o.finalizeIndexScanSSI()
		return nil
	}
	o.scanDone = false
	return nil
}

// saopProbeSpec is a ScalarArrayOp probe: optional equality prefix, the
// array's elements on Columns[len(prefix)], optional bounds on the column
// after it — IndexScan's and IndexOnlyScan's SAOP shape.
type saopProbeSpec struct {
	table         *catalog.Table
	index         *catalog.Index
	prefix        []optimizer.Expr
	elems         []optimizer.Expr
	low, high     optimizer.Expr
	lowOp, highOp parser.OpCode
	pos           int
	// op is the array's operator: OpUnknown/OpEq for `= ANY`, or an
	// inequality (`col < ANY (…)`, M0148-0001c3a4 (a)) — a union of
	// half-open ranges, i.e. the one range of the extreme element
	// (_bt_preprocess_array_keys' _bt_find_extreme_element).
	op parser.OpCode
	// colQuals are further quals on the array's column, merged into the
	// array as _bt_preprocess_keys does (M0148-0001c3a4 (i)).
	colQuals []optimizer.SAOPColQual
	// tail are the conditions on the columns behind the array's; low and high are
	// then on the column behind these.
	tail []optimizer.SAOPTailKey
}

// saopWindow is one array element's index-order window and the key parts
// it was probed with (for the hash-bucket SIREAD fingerprint).
type saopWindow struct {
	lo, hi         []byte
	loExcl, hiExcl bool
	parts          []indexProbeKeyPart
}

// saopWindows is the ScalarArrayOp probe's per-element windows, shared by
// indexScanOp and indexOnlyScanOp so the two siblings cannot disagree
// (M0148-0001c3a4 (h)). Empty when a prefix value or a bound is NULL, or
// every element is.
//
//   - Each element's probe key is the prefix's parts plus the element
//     (M0148-0001c3a4 (b)), as _bt_first's scan keys are.
//   - The elements descend in INDEX order, each once:
//     _bt_preprocess_array_keys sorts the array with the column's ordering
//     proc and drops duplicates (_bt_sort_array_elements). The path claims
//     the index's pathkeys, so list order would deliver `IN (182, 183, 5)`'s
//     rows out of order under an elided Sort.
//   - A bound on the next column (PG `((a = ANY (...)) AND (b > 1))`) makes
//     each window indexRangeBounds with prefix + element as the equality
//     prefix, so the DESC swap and the NULL-group stop apply and the bounds
//     are exact index quals (M0148-0001c3a4 (c)).
func (ctx *Context) saopWindows(sp saopProbeSpec, tree *nbtree.BTree, outerSlot SlotView) ([]saopWindow, error) {
	np := len(sp.prefix)
	if np >= len(sp.index.Columns) {
		return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("SAOP probe on %q: an equality prefix of %d keys leaves no array column", sp.index.Name, np)}
	}
	bounded := sp.low != nil || sp.high != nil
	if len(sp.index.Columns) < np+1+len(sp.tail) || bounded && len(sp.index.Columns) < np+2+len(sp.tail) {
		return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("SAOP probe on %q carries more conditions than the index has columns", sp.index.Name)}
	}
	prefixParts := make([]indexProbeKeyPart, 0, np)
	for i, pe := range sp.prefix {
		pcol, pfound := indexKeyColumnAt(ctx, sp.table, sp.index, i)
		if !pfound {
			return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("indexed column %q not found on table %q", sp.index.Columns[i], sp.table.Name)}
		}
		pv, _, perr := ctx.evalProbeBound(pcol, parser.OpEq, pe, outerSlot)
		if perr != nil {
			return nil, perr
		}
		if pv.IsNull() {
			// `col = NULL` matches nothing.
			return nil, nil
		}
		prefixParts = append(prefixParts, indexProbeKeyPart{col: pcol, val: pv, pos: pe.Pos()})
	}
	elems, err := ctx.saopColumnElems(sp, np, prefixParts, sp.elems, sp.op, sp.colQuals, tree, outerSlot)
	if err != nil || len(elems) == 0 {
		return nil, err
	}
	for i, t := range sp.tail {
		// The values of a column do not depend on those before it, so the first
		// combination does for all.
		next, err := ctx.saopColumnElems(sp, np+1+i, elems[0].parts, t.Keys, parser.OpUnknown, t.ColQuals, tree, outerSlot)
		if err != nil || len(next) == 0 {
			return nil, err
		}
		product := make([]saopElem, 0, len(elems)*len(next))
		for _, el := range elems {
			for _, n := range next {
				c := saopElem{
					kes:   append(append(make([]optimizer.Expr, 0, len(el.kes)+1), el.kes...), n.kes...),
					parts: append(append(make([]indexProbeKeyPart, 0, len(el.parts)+1), el.parts...), n.parts[len(n.parts)-1]),
				}
				key, encErr := ctx.indexProbeKey(sp.index, c.parts)
				if encErr != nil {
					return nil, encErr
				}
				c.key = key
				product = append(product, c)
			}
		}
		elems = product
	}
	np += len(sp.tail)
	switch sp.op {
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		// `col < ANY (a, b)` is `col < max(a, b)`: the extreme element in
		// VALUE order — the last in index order, or the first on a DESC
		// column, whose index order is reversed.
		if bounded {
			return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("inequality ScalarArrayOp probe on %q carries a bound on the next column", sp.index.Name)}
		}
		if len(elems) == 0 {
			return nil, nil
		}
		if tree == nil {
			return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: "inequality ScalarArrayOp probe without an index tree to order its elements"}
		}
		wantMax := sp.op == parser.OpLt || sp.op == parser.OpLe
		ext := elems[0]
		if wantMax != rangeColumnReversed(ctx, sp.index, np) {
			ext = elems[len(elems)-1]
		}
		spec := indexRangeSpec{table: sp.table, index: sp.index, prefix: sp.prefix, pos: sp.pos}
		if wantMax {
			spec.high, spec.highOp = ext.kes[0], sp.op
		} else {
			spec.low, spec.lowOp = ext.kes[0], sp.op
		}
		lo, hi, lx, hx, ok, berr := ctx.indexRangeBounds(spec, outerSlot)
		if berr != nil {
			return nil, berr
		}
		if !ok {
			return nil, nil
		}
		return []saopWindow{{lo: lo, hi: hi, loExcl: lx, hiExcl: hx, parts: ext.parts}}, nil
	}
	out := make([]saopWindow, 0, len(elems))
	for _, el := range elems {
		w := saopWindow{lo: el.key, hi: el.key, parts: el.parts}
		if len(sp.index.Columns) > np+1 {
			w.hi = ctx.compositeUpperBound(sp.index, el.key)
		}
		if bounded {
			lo, hi, lx, hx, ok, berr := ctx.indexRangeBounds(indexRangeSpec{
				table: sp.table, index: sp.index, prefix: append(append(make([]optimizer.Expr, 0, np+1), sp.prefix...), el.kes...),
				low: sp.low, high: sp.high, lowOp: sp.lowOp, highOp: sp.highOp, pos: sp.pos,
			}, outerSlot)
			if berr != nil {
				return nil, berr
			}
			if !ok {
				// A NULL bound matches nothing for any element.
				return nil, nil
			}
			w.lo, w.hi, w.loExcl, w.hiExcl = lo, hi, lx, hx
		}
		out = append(out, w)
	}
	return out, nil
}

// saopElem is a value of the array, with those of the columns behind it if there are
// any: the expressions and the key of the index up to there.
type saopElem struct {
	kes   []optimizer.Expr
	parts []indexProbeKeyPart
	key   []byte
	// clamped: the element lies beyond the column's range, on the side
	// where an inequality with it holds for every value.
	clamped bool
}

// saopColumnElems are the values that exprs and colQuals leave for column np of the
// index, in its order and each once. prefixParts are values of the columns before.
func (ctx *Context) saopColumnElems(sp saopProbeSpec, np int, prefixParts []indexProbeKeyPart, exprs []optimizer.Expr, op parser.OpCode,
	colQuals []optimizer.SAOPColQual, tree *nbtree.BTree, outerSlot SlotView) ([]saopElem, error) {
	col, ok := indexKeyColumnAt(ctx, sp.table, sp.index, np)
	if !ok {
		return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("indexed column %q not found on table %q", sp.index.Columns[np], sp.table.Name)}
	}
	elemOp := op
	switch elemOp {
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		elemOp = parser.OpEq
	}
	elemExprs, err := ctx.saopArrayElems(*col, exprs, outerSlot)
	if err != nil {
		return nil, err
	}
	elems := make([]saopElem, 0, len(elemExprs))
	for _, ke := range elemExprs {
		raw, err := evalExprSlot(ke, outerSlot, ctx)
		if err != nil {
			return nil, err
		}
		v, _, err := ctx.probeBound(col, elemOp, raw, ke)
		if err != nil {
			return nil, err
		}
		if v.IsNull() {
			continue
		}
		parts := append(append(make([]indexProbeKeyPart, 0, np+1), prefixParts...), indexProbeKeyPart{col: col, val: v, pos: ke.Pos()})
		key, encErr := ctx.indexProbeKey(sp.index, parts)
		if encErr != nil {
			return nil, encErr
		}
		elems = append(elems, saopElem{kes: []optimizer.Expr{ke}, parts: parts, key: key, clamped: v.Kind == KindInt && v.Int != raw.Int})
	}
	if tree != nil && len(elems) > 1 {
		sort.SliceStable(elems, func(i, j int) bool { return tree.CompareLowBound(elems[i].key, elems[j].key) < 0 })
		uniq := elems[:1]
		for _, e := range elems[1:] {
			if tree.CompareLowBound(e.key, uniq[len(uniq)-1].key) != 0 {
				uniq = append(uniq, e)
			} else if e.clamped {
				uniq[len(uniq)-1] = e
			}
		}
		elems = uniq
	}
	if len(colQuals) > 0 && len(elems) > 0 {
		// _bt_preprocess_keys merges the column's other quals into the
		// array: another array keeps the intersection, a bound keeps the
		// elements it admits (_bt_merge_arrays, _bt_compare_array_scankey_args).
		if tree == nil {
			return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: "ScalarArrayOp column quals without an index tree to compare them"}
		}
		reversed := rangeColumnReversed(ctx, sp.index, np)
		qualKey := func(op parser.OpCode, e optimizer.Expr) ([]byte, parser.OpCode, bool, error) {
			v, op, err := ctx.evalProbeBound(col, op, e, outerSlot)
			if err != nil || v.IsNull() {
				return nil, op, false, err
			}
			k, encErr := ctx.indexProbeKey(sp.index, append(append(make([]indexProbeKeyPart, 0, np+1), prefixParts...), indexProbeKeyPart{col: col, val: v, pos: e.Pos()}))
			if encErr != nil {
				return nil, op, false, encErr
			}
			return k, op, true, nil
		}
		for _, q := range colQuals {
			var keep []saopElem
			if q.Array != nil {
				var keys [][]byte
				for _, ae := range q.Array {
					k, _, ok, err := qualKey(parser.OpEq, ae)
					if err != nil {
						return nil, err
					}
					if ok {
						keys = append(keys, k)
					}
				}
				for _, el := range elems {
					for _, k := range keys {
						if tree.CompareLowBound(el.key, k) == 0 {
							keep = append(keep, el)
							break
						}
					}
				}
			} else {
				k, op, ok, err := qualKey(q.Op, q.Key)
				if err != nil {
					return nil, err
				}
				if !ok {
					// `col op NULL` admits nothing.
					return nil, nil
				}
				for _, el := range elems {
					c := tree.CompareLowBound(el.key, k)
					if reversed {
						c = -c
					}
					var admit bool
					switch op {
					case parser.OpLt:
						admit = c < 0
					case parser.OpLe:
						admit = c <= 0
					case parser.OpGt:
						admit = c > 0
					case parser.OpGe:
						admit = c >= 0
					case parser.OpEq:
						admit = c == 0
					default:
						return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("ScalarArrayOp column qual with operator %v", q.Op)}
					}
					if admit {
						keep = append(keep, el)
					}
				}
			}
			elems = keep
		}
		if len(elems) == 0 {
			return nil, nil
		}
	}
	return elems, nil
}

// rescanSkip initialises a btree skip-scan (M0146-0005v, PG18's
// `_bt_skiparray`, nbtpreprocesskeys.c): an equality probe whose keys bind
// columns [SkipPrefix, SkipPrefix+len(Keys)) while the leading SkipPrefix
// columns carry no qual at all.
//
// The probe becomes an outer loop over the DISTINCT values the index
// stores in the skipped prefix. PG backfills a procedurally-generated
// ScalarArrayOp-style skip array per unbound leading column; the executor
// equivalent here is an enumeration descent that lands on each prefix
// group's first entry, followed by that group's ordinary bounded descent
// (the Keys probe under the prefix). Both runs stay lazy: the group's
// cursor opens only when the previous group's cursor exhausts, so a
// consumer that stops early (semi/anti inner, LIMIT) pays for the groups
// it actually read plus one enumeration descent — never a full index scan.
//
// The bound column values are evaluated ONCE per Rescan — the same eval
// timing lookupKeys applies — and re-joined with each enumerated prefix to
// form that group's probe bounds. A NULL bound matches nothing anywhere,
// which empties the whole scan (same rule as a NULL probe key).
func (o *indexScanOp) rescanSkip() error {
	s := o.plan.SkipPrefix
	ncols := len(o.plan.Index.Columns)
	// Planner contract: skip is an equality run strictly inside the key,
	// never mixed with the other probe shapes. A violation is a planner
	// bug, not a scan shape to interpret — report it like the lookupKeys
	// count guard does.
	if s < 1 || s >= ncols || len(o.plan.Keys) == 0 || s+len(o.plan.Keys) > ncols ||
		len(o.plan.SAOPKeys) > 0 || o.plan.Key != nil || o.plan.LowKey != nil ||
		o.plan.HighKey != nil || len(o.plan.RangePrefix) > 0 {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
			"indexScanOp: skip scan on index %q carries an incompatible probe shape (SkipPrefix=%d, Keys=%d, columns=%d)",
			o.plan.Index.Name, s, len(o.plan.Keys), ncols)}
	}
	empty, err := o.skip.init(o.ctx, o.plan.Index, s, o.plan.Keys, o.outerSlot, o.plan.Pos(), "indexScanOp")
	if err != nil {
		return err
	}
	if empty {
		// `col = NULL` is never true — in ANY prefix group, so the whole
		// scan is empty. Same early-out as lookupKeys.
		o.finalizeIndexScanSSI()
		return nil
	}
	o.scanDone = false
	return nil
}

// skipNextGroup advances the skip enumeration to the next distinct value of
// the skipped prefix and returns the bounded probe for that group as
// (lo, hi) — both inclusive — or ok=false when no further group exists.
//
// The enumeration is a pair of strictly-increasing descent positions:
//
//   - tuple format: the group's prefix is decoded back to datums
//     (pgIndexTupleKeyDatums), re-encoded as a pivot of SkipPrefix
//     attributes, and the NEXT group's first entry is the first entry
//     strictly past that pivot — `compareHigh` treats a truncated bound
//     as plus infinity beyond its named attributes, so an exclusive lo
//     pivot skips every entry sharing the prefix (pgkeycmp.go).
//   - blob format: the prefix is the concatenated column encodings,
//     split by decodeIndexKeyColumn's consumed byte counts; the successor
//     is the byte-string increment of the prefix (order-preserving column
//     encodings are prefix-free, so no other group's prefix can extend it
//     — byteInc lands on or before the next group's first entry).
//
// The group's own probe is (prefix || bound columns) as one pivot of
// SkipPrefix+len(Keys) attributes for the tuple format — lo == hi, with
// the truncated-hi rule covering the unbound tail — or the byte
// concatenation plus the usual upper padding for the blob format.
func (o *indexScanOp) skipNextGroup() (lo, hi []byte, ok bool, err error) {
	return o.skip.next(o.ctx, o.tree, o.plan.Index, o.plan.SkipPrefix, o.plan.Pos(), "indexScanOp")
}

// byteKeySuccessor returns the smallest byte string greater than every
// extension of k — k with its last non-0xFF byte incremented and the
// trailing 0xFF run zeroed — or nil when k is all 0xFF (no successor
// exists). Used by the blob-format skip enumeration: order-preserving
// column encodings are prefix-free, so this lands at or before the first
// entry of the next distinct prefix group.
func byteKeySuccessor(k []byte) []byte {
	out := append([]byte(nil), k...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i] != 0xFF {
			out[i]++
			return out
		}
		out[i] = 0
	}
	return nil
}

// ssiRecordIndexScanGapLock finalises the SERIALIZABLE index-scan SIREAD
// predicate lock after Rescan has determined the matching TID set.
//
// A matched full-key probe (isFullKeyProbe && len(tids) > 0) relies on the
// exact per-tuple SIREAD locks recorded in Next: each locks the precise
// (block, slot) version the reader actually observed. A coarser relation-grain
// lock would over-approximate — it covers EVERY version of the matched key, so
// a later SERIALIZABLE writer that overwrites a DIFFERENT version (one the
// reader never read) would spuriously find this reader in its conflict-in walk
// and install a false rw-edge. That false edge is exactly what made the
// multiple-row-versions spec over-abort (the intermediate s2 write produces a
// version s3 overwrites, which s1 never read, so s1→s3 must NOT form).
//
// isFullKeyProbe is true only for a point lookup that binds every index column
// of a single-column index. A leading-column probe on a composite index, an
// empty probe (the read-write-unique phantom gap, where no tuple was read so no
// per-tuple lock exists), and a range scan all retain the relation-grain SIREAD
// — the walk-reachable analog of upstream's btree PredicateLockPage — because
// each leaves a gap a phantom INSERT could fall into. ssiRecordRelationRead
// gates to SERIALIZABLE and excludes system relations; temp / matview relations
// are filtered here.
// finalizeIndexScanSSI records the deferred SERIALIZABLE gap-lock
// decision for the scan that just ended. M0142-0005b moved this off
// Rescan's tail: with the leaf-grain cursor the match set is not known
// until iteration ends (or the scan is superseded/closed), so "did the
// probe match any index entry" is read from sawTID — set by the batch
// pull — rather than from a materialised len(tids). It runs at most once
// per scan (ssiDone) at the first of: Next() hitting exhaustion, the next
// Rescan, or Close. Registering at any of those is still strictly before
// commit, preserving the rw-edge semantics the eager version registered
// at Rescan end.
func (o *indexScanOp) finalizeIndexScanSSI() {
	if o.ssiDone {
		return
	}
	o.ssiDone = true
	o.ssiRecordIndexScanGapLock(o.isFullKeyProbe)
}

func (o *indexScanOp) ssiRecordIndexScanGapLock(isFullKeyProbe bool) {
	if isFullKeyProbe && o.sawTID {
		return
	}
	if o.hashBucketScan {
		// A hash bucket probe never takes the relation-grain gap lock — the
		// bucket-grain SIREAD (taken in Open from the probe key) is the whole
		// phantom mechanism, even when the probe matched no tuple. Design
		// 0118-0099.
		return
	}
	if o.plan.Table == nil || (!o.plan.Table.Temp && !o.plan.Table.IsMatView) {
		ssiRecordRelationRead(o.ctx, o.heapRel)
	}
}

// scanAppendEntry is the cursor's per-item callback: it records the TID
// and its kill-list coordinates into the current per-leaf batch, deduping
// across SAOP array elements when a dedup map is installed, and marks
// sawTID — the deferred gap-lock oracle — on every index entry pulled
// (a duplicate-suppressed entry still proves the probe touched the index).
// The key argument aliases the pinned leaf; only the trailing-array check
// reads it, synchronously.
func (o *indexScanOp) scanAppendEntry(key []byte, ptr storage.ItemPointer, pos nbtree.ScanPos) (bool, error) {
	o.sawTID = true
	if o.trailCheck != nil {
		// M0148-0001c3a4 (i): the trailing array is an index qual — an
		// entry it rejects is never fetched.
		ok, err := o.trailCheck.admits(key)
		if err != nil {
			return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		if !ok {
			return true, nil
		}
	}
	if o.saopSeen != nil {
		if _, dup := o.saopSeen[ptr]; dup {
			return true, nil
		}
		o.saopSeen[ptr] = struct{}{}
	}
	o.tids = append(o.tids, ptr)
	o.poss = append(o.poss, pos) // C3-S2: kill-list coordinates
	return true, nil
}

// nextLeafBatch refills o.tids/o.poss with the in-range entries of the
// next leaf page the scan cursor admits. It returns more=true only when
// the new batch is non-empty; more=false means the scan (including any
// remaining SAOP elements) is exhausted. Leaves the cursor skipped —
// Gather-declined blocks, high-key recovery leaves, admitted leaves with
// no in-range items — are consumed inside the loop.
func (o *indexScanOp) nextLeafBatch() (more bool, err error) {
	if o.plan.SkipPrefix > 0 && !o.skipRangeScan() && o.skip.canWalk() {
		// M0145-0008af: the skip scan's leaf walk (btree_skip.go walkLeaf),
		// one leaf per call, matching entries appended to this batch.
		for {
			o.tids = o.tids[:0]
			o.poss = o.poss[:0]
			o.idx = 0
			more, werr := o.skip.walkLeaf(o.ctx, o.tree, o.plan.Index, o.plan.SkipPrefix, o.plan.Pos(), "indexScanOp", o.pidx, o.scanAppendEntry)
			if werr != nil {
				return false, werr
			}
			if len(o.tids) > 0 {
				return true, nil
			}
			if !more {
				return false, nil
			}
		}
	}
	for o.rcur != nil {
		// M0148-0001c3a3: a backward scan reads one leaf per batch, its
		// entries already in descending order.
		o.tids = o.tids[:0]
		o.poss = o.poss[:0]
		o.idx = 0
		ok, cerr := o.rcur.Next(o.scanAppendEntry)
		if cerr != nil {
			return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: cerr.Error()}
		}
		if !ok {
			o.rcur = nil
			return false, nil
		}
		if len(o.tids) > 0 {
			return true, nil
		}
	}
	for {
		if o.cur == nil {
			// Skip-scan (M0146-0005v): the active cursor is exhausted (or
			// never opened) — enumerate the next distinct prefix and open
			// its bounded descent. Enumeration laziness is what keeps an
			// early-stopping consumer from paying for groups it never read.
			if o.plan.SkipPrefix > 0 && !o.skipRangeScan() {
				lo, hi, ok, err := o.skipNextGroup()
				if err != nil {
					return false, err
				}
				if !ok {
					return false, nil
				}
				cur, cerr := o.tree.NewScanCursor(lo, hi, false, false, o.pidx.scan(lo, hi, false, false))
				if cerr != nil {
					return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: cerr.Error()}
				}
				o.cur = cur
				continue
			}
			// The active cursor is exhausted (or never opened): open the
			// next SAOP element's descent, if any. A non-SAOP scan has
			// no bounds queued, so this also terminates it.
			if o.saopIdx >= len(o.saopBounds) {
				return false, nil
			}
			b, x := o.saopBounds[o.saopIdx], o.saopExcl[o.saopIdx]
			o.saopIdx++
			// Each element's own exclusivity (indexRangeBounds); an
			// unbounded element's prefix window is inclusive.
			if o.curSpare == nil {
				o.curSpare = new(nbtree.ScanCursor)
			}
			if cerr := o.tree.NextWindow(o.curSpare, b[0], b[1], x[0], x[1], o.pidx.scan(b[0], b[1], x[0], x[1])); cerr != nil {
				return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: cerr.Error()}
			}
			o.cur = o.curSpare
			continue
		}
		o.tids = o.tids[:0]
		o.poss = o.poss[:0]
		o.idx = 0
		ok, cerr := o.cur.Next(o.scanAppendEntry)
		if cerr != nil {
			return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: cerr.Error()}
		}
		if !ok {
			o.cur = nil
			continue
		}
		if len(o.tids) == 0 {
			continue
		}
		return true, nil
	}
}

// pinHeap pins the heap page of the next tuple, or returns the one that is still pinned.
func (o *indexScanOp) pinHeap(blk storage.BlockNumber) (*storage.Slot, error) {
	if o.heapPin != nil && o.heapPinBlock == blk {
		return o.heapPin, nil
	}
	o.unpinHeap(true)
	slot, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: o.heapRel, Block: blk})
	if err != nil {
		return nil, err
	}
	o.heapPin, o.heapPinBlock = slot, blk
	return slot, nil
}

// unpinHeap keeps the pin, if not forced, for a next tuple on the same page.
// heapam_index_fetch_tuple keeps the last one until the scan ends. Here a scan that
// nobody asks again must not hinder VACUUM.
func (o *indexScanOp) unpinHeap(force bool) {
	if o.heapPin == nil || !force && o.idx < len(o.tids) && o.tids[o.idx].Block == o.heapPinBlock {
		return
	}
	o.ctx.Pool.Unpin(o.heapPin)
	o.heapPin = nil
}

func (o *indexScanOp) Next() (TupleSlot, error) {
	// M0092-0001: lazy iteration. Pin heap, follow HOT, decode into
	// the reusable scanRow, return slot aliasing it. Caller must
	// consume / Materialize before the next Next() call.
	// Loop instead of recursion to bound stack growth on workloads
	// that skip many invisible tuples (vacuum-pending dead rows).
	for {
		if o.idx >= len(o.tids) {
			// M0142-0005b: refill the per-leaf TID batch from the cursor.
			// nextLeafBatch guarantees the batch is non-empty when more=true.
			more, err := o.nextLeafBatch()
			if err != nil {
				return nil, err
			}
			if !more {
				o.scanDone = true
				o.finalizeIndexScanSSI()
				o.hasLast = false
				return nil, EOF
			}
			continue
		}
		ptr := o.tids[o.idx]
		o.idx++
		slot, err := o.pinHeap(ptr.Block)
		if err != nil {
			return nil, err
		}
		// heapam_index_fetch_tuple prunes when it moves to a new heap
		// buffer (M0145-0008t); consecutive TIDs on one block prune once.
		if !o.prunedBlockSet || o.prunedBlock != ptr.Block {
			o.prunedBlock, o.prunedBlockSet = ptr.Block, true
			pruneHeapPageOnAccess(o.ctx, slot, o.plan.Table, o.heapRel, ptr.Block)
		}
		// M0092-0006: hold the RLock across decode so we can use
		// followHOTChainNoCopy → tuple.Data aliases the page bytes.
		// The RLock blocks heap writers on this page for the
		// duration of one tuple decode (~hundreds of ns for int
		// rows, ~µs for wide rows) — bounded write-starvation,
		// acceptable per the M0091-0002 audit.
		slot.RLock()
		tuple, actualSlot, found := followHOTChainNoCopy(slot.Page(), ptr.Offset, o.ctx.Snap, o.ctx.Tx.XID, o.ctx.MultiXact, o.ctx.CmdID, o.ctx.comboStore(), o.ctx.subxactResolver())
		if !found {
			// C3-S2 kill-list oracle: invisible-to-me is upgraded to
			// dead-to-ALL only when every HOT-chain member proves dead
			// under the OldestXmin horizon (the same predicate prune/
			// VACUUM use — design D6). tidIdx is o.idx-1: Next() has
			// already advanced past the tid it is resolving.
			if o.ctx.TxnMgr != nil {
				if tidIdx := o.idx - 1; tidIdx >= 0 && tidIdx < len(o.poss) {
					if heapChainDeadToAll(slot.Page(), ptr.Offset, o.ctx.TxnMgr.OldestXmin()) {
						o.killList = append(o.killList, nbtree.KillItem{Pos: o.poss[tidIdx], Ptr: ptr})
					}
				}
			}
			// M0118-0001: SSI phantom conflict-out for an index-scanned tuple
			// that is physically present at this TID but invisible to us because
			// a concurrent transaction inserted it. Register the reader→inserter
			// rw-edge — the index-scan analog of the seq-scan invisible-tuple
			// path (operators_storage.go) — so an INSERT-before-READ ordering
			// still closes the dangerous structure (read-write-unique-3: each
			// session probes the key, finds the peer's in-flight insert
			// invisible, then inserts the duplicate itself). ssiActive gates the
			// extra page read to SERIALIZABLE; the Manager filters the aborted /
			// committed-before-snapshot (wr-dependency) cases.
			var invisXmin storage.TransactionID
			if ssiActive(o.ctx) {
				if raw, terr := storage.PageGetHeapTuple(slot.Page(), ptr.Offset); terr == nil {
					invisXmin = raw.Header.Xmin
				}
			}
			slot.RUnlock()
			o.unpinHeap(false)
			// Tuple invisible (deleted / not yet committed at snap);
			// register the SSI conflict-out then skip this TID.
			if invisXmin != storage.InvalidTransactionID {
				if serr := ssiRecordInvisibleTupleRead(o.ctx, o.heapRel, invisXmin); serr != nil {
					return nil, serr
				}
			}
			continue
		}
		if o.scanRow == nil || len(o.scanRow) != len(o.plan.Table.Columns) {
			n := len(o.plan.Table.Columns)
			o.scanRow = acquireRow(max(n, len(o.Schema())))[:n]
		}
		// EX1-02b: narrowed heap deform, same discipline as seqScanOp — only
		// [0, deformBound) is deformed and the tail keeps its previous
		// contents (poisoned at deform time when the debug flag is armed).
		// A bound equal to the width takes the exact pre-EX1-02b path.
		cols := o.plan.Table.Columns
		survivorBound := len(cols)
		if o.deformBound > 0 && o.deformBound < survivorBound {
			survivorBound = o.deformBound
		}
		var decErr error
		rejected, from, off := false, 0, 0
		if o.early != nil {
			rejected, from, off, decErr = o.early.rejects(o, &tuple, int(tuple.Header.Infomask2&storage.HeapNattsMask))
		}
		if rejected || decErr != nil {
			// nothing more to decode
		} else if survivorBound < len(cols) || from > 0 {
			// Tuple-decompose + range-decode by name: there is NO HeapTuple
			// range helper, so natts comes from Infomask2 at this site.
			natts := int(tuple.Header.Infomask2 & storage.HeapNattsMask)
			_, decErr = decodeRowRangeInfo(o.scanRow, cols, o.colInfo, tuple.Data, tuple.Bitmap, natts, nil, o.arrayStyle, from, survivorBound, off)
			poisonDeformTail(o.scanRow, survivorBound)
		} else {
			natts2 := int(tuple.Header.Infomask2 & storage.HeapNattsMask)
			decErr = decodeRowIntoInfo(o.scanRow, cols, o.colInfo, tuple.Data, tuple.Bitmap, natts2, nil, o.arrayStyle)
		}
		slot.RUnlock()
		o.unpinHeap(false)
		if decErr != nil {
			return nil, unreadableTuple(o.heapRel, storage.ItemPointer{Block: ptr.Block, Offset: actualSlot}, decErr)
		}
		if rejected {
			if err := o.ssiRead(tuple.Header.Xmin, tuple.Header.Xmax, ptr.Block, actualSlot); err != nil {
				return nil, err
			}
			if o.early.rejected++; o.early.rejected&0xFFF == 0 && o.ctx.Ctx != nil {
				if err := o.ctx.Ctx.Err(); err != nil {
					return nil, statementCanceled(err)
				}
			}
			continue
		}
		row := o.scanRow
		// Convert KindString enum column values to KindEnum (sort order) so
		// Filter predicates can compare by declaration order. M0097-0022.
		// Resolved once in openPrep; a no-op (single nil check) when the
		// scan has no enum column.
		applyEnumColumns(row, o.enumTypes)
	// EX1-03a: bound-narrowed detoast over the same survivor window
	// the EX1-02b deform above narrowed to — only i < survivorBound is
	// resolved. Prefix-scoped needsDetoastPrefix pairing is load-bearing:
	// the undeformed tail still holds the previous tuple's datums (or
	// poison when armed), so whole-row needsDetoast here could
	// false-positive on a stale tail pointer and skip a LIVE tuple.
	if needsDetoastPrefix(row, survivorBound) {
		detoasted, err := DetoastRowBound(o.ctx, o.heapRel, o.plan.Table.Columns, row, survivorBound)
			if err != nil {
				return nil, err
			}
			row = detoasted
		}
		// M0119-0004-ACLHEAP: render a heap-backed ACL column (pg_type.typacl /
		// pg_attribute.attacl) from its _aclitem blob to canonical aclitemout text.
		// pg_dump's getColumnACLs reaches pg_attribute by an attrelid index scan, so
		// the seqScanOp inline hook is not enough — render here too (no-op off the
		// catalogs / for a NULL ACL).
		renderHeapACLColumnInto(o.ctx.Catalog, o.plan.Table, o.plan.Table.Columns, row)
		// PG's `Filter:` on an Index Scan: the relation's local quals, evaluated
		// per heap tuple the probe returned. Set only on an NLI inner, where the
		// quals cannot live in a *Filter above (plan.go, IndexScan.Cond).
		//
		// Evaluated HERE — after the tuple is fetched and detoasted, before the
		// row is emitted — but deliberately NOT short-circuiting the two things
		// below it:
		//
		//   - the SSI hooks still run for a filtered-out tuple, because PG takes
		//     the predicate lock in the heap fetch (`PredicateLockTID`, before
		//     `ExecQual`). A tuple that was READ and then rejected still forms
		//     the rw-edge; skipping it would be a SERIALIZABLE false negative.
		//   - `lastTID`/`hasLast` are advanced only when the row is kept, since
		//     `currentTID` is documented as the most recently EMITTED row and
		//     lockRowsOp stamps that TID. Advancing on a rejected tuple would
		//     point it at a row the plan never returned.
		keepRow := true
		if o.plan.Cond != nil {
			d, cerr := o.cond.eval(o.plan.Cond, row, o.ctx)
			if cerr != nil {
				return nil, cerr
			}
			keepRow = !d.IsNull() && d.Kind == KindBool && d.BoolValue()
			if !keepRow && o.filterRemoved != nil {
				*o.filterRemoved++
			}
		}
		if keepRow {
			// Record the actual (HOT-resolved) live slot for
			// currentTID() — lockRowsOp stamps the live version.
			o.lastTID = storage.ItemPointer{Block: ptr.Block, Offset: actualSlot}
			o.hasLast = true
		}
		// M0104-0007: SSI read-path hook on the HOT-resolved live slot.
		// Helper short-circuits for RC/RR; for SERIALIZABLE this installs a
		// tuple-grain predicate lock and an rw-conflict edge to the writer
		// identified by the visible tuple's xmin.
		// M0118-0001: a non-nil error means the reader closed a dangerous
		// structure to an already-committed writer and must abort the scan
		// mid-statement (40001). The heap page RLock/pin was already released
		// above (after the decode), so just propagate the error.
		if err := o.ssiRead(tuple.Header.Xmin, tuple.Header.Xmax, ptr.Block, actualSlot); err != nil {
			return nil, err
		}
		if !keepRow {
			continue
		}
		// M0092-0007: stack-aliased slot — reuse o.slot across
		// every Next() call. Caller must consume / Materialize
		// before the next Next() invocation.
		// M0128-P6.1 resjunk-ctid rowmark: when the scan's schema
		// has been extended with a trailing ctid column, append
		// the TID (scanCtidDatum) so it rides the row through
		// the plan tree.
		tableCols := len(o.plan.Table.Columns)
		if schema := o.Schema(); len(schema) > tableCols {
			for i := tableCols; i < len(schema); i++ {
				row = append(row, scanCtidDatum(&schema[i], storage.ItemPointer{Block: ptr.Block, Offset: actualSlot}))
			}
		}
		o.slot.schema = o.Schema()
		o.slot.row = row
		// M0146-0046: the heap tuple's TID rides the slot for the `ctid`
		// system column, as seqScanOp and bitmapHeapScanOp stamp it — the
		// HOT-resolved live version, the tuple whose columns were decoded.
		o.slot.hasCTID = true
		o.slot.ctidBlock = uint32(ptr.Block)
		o.slot.ctidOff = actualSlot
		// take2, sibling of the seqScanOp check: this operator decodes at
		// len(o.plan.Table.Columns) while advertising o.plan.Output(), the same
		// pairing P4-01b broke. Off unless GOOPG_ASSERT_ROW_SHAPE=1.
		assertRowShapeInline("indexScanOp", o.slot.schema, len(o.slot.row))
		return &o.slot, nil
	}
}

// ssiRead is the SSI hook for a visible tuple that was read, also for one that the
// condition rejects.
func (o *indexScanOp) ssiRead(xmin, xmax storage.TransactionID, block storage.BlockNumber, off uint16) error {
	if o.hashBucketScan {
		// Conflict-out only: the bucket-grain SIREAD on the index (Open)
		// covers the phantom; a heap tuple SIREAD here would coarsen to a
		// heap-page lock and re-introduce the different-bucket false positive
		// (design 0118-0099). The write-before-read same-bucket edge still
		// forms via this conflict-out against the in-flight inserter's xmin.
		return ssiConflictOutTupleRead(o.ctx, xmin, xmax)
	}
	return ssiRecordTupleRead(o.ctx, o.heapRel, block, off, xmin, xmax)
}

func (o *indexScanOp) Close() error {
	o.unpinHeap(true)
	o.finalizeIndexScanSSI() // M0142-0005b: record the deferred gap-lock decision
	o.flushKills()           // C3-S3: mark pending kills before releasing state
	// Capacity kept for a re-Open (see openPrep).
	o.tids = o.tids[:0]
	o.poss = o.poss[:0]
	o.killList = nil
	o.cur = nil
	o.rcur = nil
	o.saopBounds = nil
	o.saopExcl = nil
	o.saopSeen = nil
	o.skip.reset(true)
	o.hasLast = false
	if o.scanRow != nil {
		// EX1-02b: scrub tail poison so a poisoned buffer never leaks into
		// a later flag-off scan.
		//
		// The buffer itself is KEPT (M0122-0012 slice 36): a nested loop's
		// inner probe is closed and re-opened for every outer row, and
		// dropping it here made every probe allocate a fresh full-width row
		// (4.1 s of 30 s CPU on TPC-DS Q14's item_pkey probe shape). The
		// slot Next returns aliases scanRow until the next Next under the
		// standard contract; a re-Open followed by Next is no different, so
		// reuse across Close is the same aliasing the scan already has
		// across rows. PG keeps a scan's slot for the node's life the same
		// way (ExecReScanIndexScan does not free ss_ScanTupleSlot).
		scrubDeformPoison(o.scanRow)
	}
	return nil
}

// currentTID returns the (rel, ItemPointer) of the most recently
// emitted row, or ok=false before the first Next() call / past
// EOF. Mirrors seqScanOp.currentTID for the index-scan path so
// lockRowsOp can stamp per-row lock-only xmax (M0021 step 2c).
//
// M0092-0001: returns the HOT-resolved actual slot (lastTID),
// recorded by Next() during the HOT-chain follow. Before M0092
// the operator pre-collected `tids[]` of HOT-resolved offsets
// during scanFn; the lazy refactor moves HOT-follow to Next()
// and stashes the result in lastTID.
func (o *indexScanOp) currentTID() (storage.RelFileNode, storage.ItemPointer, bool) {
	if !o.hasLast {
		return storage.RelFileNode{}, storage.ItemPointer{}, false
	}
	rel := o.ctx.Catalog.RelFileNode(o.plan.Table)
	return rel, o.lastTID, true
}

// lookupKeys evaluates each `Keys[i]` against the bound outer row
// and concatenates the per-column B-tree encodings to form the
// multi-column equality probe key. Returns ok=false when any
// component evaluates to NULL — equality on NULL is unknown, so
// the probe correctly produces zero rows. (M0054-0006-followup-
// Q9-composite.)
func (o *indexScanOp) lookupKeys() ([]byte, bool, error) {
	if len(o.plan.Keys) == 0 || len(o.plan.Keys) > len(o.plan.Index.Columns) {
		// Defensive: the planner is contractually required to supply a
		// non-empty LEADING PREFIX of the index columns — at most one
		// Key per index column, with no gaps, since `Keys[i]` binds
		// `Index.Columns[i]` positionally. A count outside that range is
		// a planner bug, surfaced as runtime XX000 with the index name
		// so the bug is named at the failure site. A SHORT list is legal
		// (prefix probe) and is padded by the caller; there is no
		// representation for a gap, which is why `indexPathClauses`
		// declines rather than shortening one.
		return nil, false, &ExecError{
			Code: "XX000", Pos: o.plan.Pos(),
			Message: fmt.Sprintf("indexScanOp.lookupKeys: planner supplied %d keys for index %q with %d columns", len(o.plan.Keys), o.plan.Index.Name, len(o.plan.Index.Columns)),
		}
	}
	parts := make([]indexProbeKeyPart, 0, len(o.plan.Keys))
	for i, ke := range o.plan.Keys {
		v, err := evalExprSlot(ke, o.outerSlot, o.ctx)
		if err != nil {
			return nil, false, err
		}
		if v.IsNull() {
			return nil, false, nil
		}
		colName := o.plan.Index.Columns[i]
		col, found := o.probeForm.colAt(o.ctx, o.plan.Table, o.plan.Index, i)
		if !found {
			return nil, false, &ExecError{
				Code: "XX000", Pos: o.plan.Pos(),
				Message: fmt.Sprintf("indexed column %q not found on table %q", colName, o.plan.Table.Name),
			}
		}
		if v, err = o.ctx.probeValue(col, v, ke); err != nil || v.IsNull() {
			return nil, false, err
		}
		parts = append(parts, indexProbeKeyPart{col: col, val: v, pos: ke.Pos()})
	}
	probe, encErr := o.probeForm.form(o.ctx, o.plan.Index, parts)
	if encErr != nil {
		return nil, false, encErr
	}
	o.hashProbeFingerprint = ssiHashProbeFingerprint(o.plan.Index, parts)
	return probe, true, nil
}

func (o *indexScanOp) lookupKey() ([]byte, bool, error) {
	v, err := evalExprSlot(o.plan.Key, o.outerSlot, o.ctx)
	if err != nil {
		return nil, false, err
	}
	if v.IsNull() {
		return nil, false, nil
	}
	// Look up the indexed column on the underlying table so the
	// probe encoding matches what backfill stored. The index is
	// always single-column in v0 (createSingleColumnBTreeIndex
	// enforces this).
	col, ok := o.probeForm.colAt(o.ctx, o.plan.Table, o.plan.Index, 0)
	if !ok {
		return nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf("indexed column %q not found on table %q", o.plan.Index.Columns[0], o.plan.Table.Name)}
	}
	if v, err = o.ctx.probeValue(col, v, o.plan.Key); err != nil || v.IsNull() {
		return nil, false, err
	}
	parts := []indexProbeKeyPart{{col: col, val: v, pos: o.plan.Key.Pos()}}
	key, encErr := o.probeForm.form(o.ctx, o.plan.Index, parts)
	if encErr != nil {
		return nil, false, encErr
	}
	// The SSI bucket tag is derived from the FINGERPRINT of the same parts, not
	// from `key` — see ssiHashProbeFingerprint.
	o.hashProbeFingerprint = ssiHashProbeFingerprint(o.plan.Index, parts)
	return key, true, nil
}

// lookupRangeBounds evaluates LowKey and HighKey for a range scan.
// Returns (loKey, hiKey, ok, err). ok=false when a non-nil bound
// evaluates to NULL (the scan should produce no rows). Either loKey
// or hiKey may be nil for an open-ended range.
func (o *indexScanOp) lookupRangeBounds() (loKey []byte, hiKey []byte, ok bool, err error) {
	loKey, hiKey, o.rangeLoExcl, o.rangeHiExcl, ok, err = o.ctx.indexRangeBounds(indexRangeSpec{
		table: o.plan.Table, index: o.plan.Index, prefix: o.plan.RangePrefix,
		low: o.plan.LowKey, high: o.plan.HighKey, lowOp: o.plan.LowOp, highOp: o.plan.HighOp,
		nullTest: o.plan.LeadingNullTest, extraNullTests: o.plan.ExtraNullTests,
		pos: o.plan.Pos(),
	}, o.outerSlot)
	return loKey, hiKey, ok, err
}

// indexRangeSpec is one btree range probe: VALUE bounds low/high (`col
// >(=) low`, `col <(=) high`) on index column len(prefix), behind the
// equality prefix. The plain index scan and, since M0146-0061, the bitmap
// index scan both probe through it.
type indexRangeSpec struct {
	table         *catalog.Table
	index         *catalog.Index
	prefix        []optimizer.Expr
	low, high     optimizer.Expr
	lowOp, highOp parser.OpCode
	// nullTest is a NullTest index qual on the same column
	// (IndexScan.LeadingNullTest, M0148-0001c3a): IS NULL probes only the
	// column's NULL group, IS NOT NULL stops the scan at it.
	nullTest optimizer.IndexNullTest
	// extraNullTests are the column's further NullTest quals; a mix of IS
	// NULL and IS NOT NULL matches nothing (M0148-0001c3a2).
	extraNullTests []optimizer.ExtraIndexNullTest
	pos            int
}

// indexRangeBounds computes the INDEX-ORDER bounds and their exclusivity for
// a range probe. ok=false when a bound or prefix key evaluates to NULL (the
// probe matches nothing).
func (ctx *Context) indexRangeBounds(sp indexRangeSpec, outerSlot SlotView) (loKey, hiKey []byte, loExcl, hiExcl, ok bool, err error) {
	// M0145-0029 slice 2b: an equality prefix (RangePrefix) moves the bounds
	// onto the column after it; each bound is then the prefix's parts plus the
	// bound's own part. With no prefix this is the leading-column range scan,
	// byte for byte as before.
	if optimizer.NullTestsContradict(sp.nullTest, sp.extraNullTests) {
		// _bt_preprocess_keys: `IS NULL AND IS NOT NULL` on one column is
		// unsatisfiable, and the scan returns nothing.
		return nil, nil, false, false, false, nil
	}
	np := len(sp.prefix)
	if np >= len(sp.index.Columns) {
		return nil, nil, false, false, false, &ExecError{
			Code: "XX000", Pos: sp.pos,
			Message: fmt.Sprintf("indexRangeBounds: range prefix of %d keys leaves no column to bound on index %q", np, sp.index.Name),
		}
	}
	prefix := make([]indexProbeKeyPart, 0, np+1)
	for i, ke := range sp.prefix {
		pcol, pfound := indexKeyColumnAt(ctx, sp.table, sp.index, i)
		if !pfound {
			return nil, nil, false, false, false, &ExecError{
				Code: "XX000", Pos: sp.pos,
				Message: fmt.Sprintf("indexed column %q not found on table %q", sp.index.Columns[i], sp.table.Name),
			}
		}
		v, _, evalErr := ctx.evalProbeBound(pcol, parser.OpEq, ke, outerSlot)
		if evalErr != nil {
			return nil, nil, false, false, false, evalErr
		}
		if v.IsNull() {
			// `col = NULL` matches nothing.
			return nil, nil, false, false, false, nil
		}
		prefix = append(prefix, indexProbeKeyPart{col: pcol, val: v, pos: ke.Pos()})
	}
	col, found := indexKeyColumnAt(ctx, sp.table, sp.index, np)
	if !found {
		return nil, nil, false, false, false, &ExecError{
			Code:    "XX000",
			Pos:     sp.pos,
			Message: fmt.Sprintf("indexed column %q not found on table %q", sp.index.Columns[np], sp.table.Name),
		}
	}
	withBound := func(part indexProbeKeyPart) []indexProbeKeyPart {
		out := make([]indexProbeKeyPart, 0, np+1)
		out = append(out, prefix...)
		return append(out, part)
	}

	// The plan's bounds are VALUE bounds: LowKey is `col >(=) v`, HighKey is
	// `col <(=) v`. The cursor wants INDEX-ORDER bounds. For an ascending
	// column they coincide; for a DESC column of a tuple-format index the
	// comparator reverses the order, so the value bounds swap ends — `a > 97`
	// is everything BEFORE 97 in index order. (A blob-format index ignores
	// DESC in its byte order, so it never swaps.) Before this the DESC case
	// used the ascending ends: `a > 97` on (a DESC) returned 2910 of 3000
	// rows instead of 60, and BETWEEN returned none.
	valueKey := func(e optimizer.Expr, op *parser.OpCode) ([]byte, bool, error) {
		v, boundOp, evalErr := ctx.evalProbeBound(col, *op, e, outerSlot)
		*op = boundOp
		if evalErr != nil {
			return nil, false, evalErr
		}
		if v.IsNull() {
			// A NULL bound: no row can satisfy `col op NULL`.
			return nil, false, nil
		}
		k, encErr := ctx.indexProbeKey(sp.index, withBound(indexProbeKeyPart{col: col, val: v, pos: e.Pos()}))
		if encErr != nil {
			return nil, false, encErr
		}
		return k, true, nil
	}
	var vLo, vHi []byte
	if sp.low != nil {
		k, present, kerr := valueKey(sp.low, &sp.lowOp)
		if kerr != nil {
			return nil, nil, false, false, false, kerr
		}
		if !present {
			return nil, nil, false, false, false, nil
		}
		vLo = k
	}
	if sp.high != nil {
		k, present, kerr := valueKey(sp.high, &sp.highOp)
		if kerr != nil {
			return nil, nil, false, false, false, kerr
		}
		if !present {
			return nil, nil, false, false, false, nil
		}
		vHi = k
	}
	loExcl, hiExcl = sp.lowOp == parser.OpGt, sp.highOp == parser.OpLt
	if rangeColumnReversed(ctx, sp.index, np) {
		vLo, vHi = vHi, vLo
		loExcl, hiExcl = hiExcl, loExcl
	}
	loKey, hiKey = vLo, vHi
	if loKey == nil && np > 0 {
		// No bound at the index-order low end: start at the first entry with
		// the equality prefix — the same inclusive prefix key a Keys probe
		// starts at.
		k, encErr := ctx.indexProbeKey(sp.index, prefix)
		if encErr != nil {
			return nil, nil, false, false, false, encErr
		}
		loKey, loExcl = k, false
	}
	if hiKey == nil && np > 0 {
		// No bound at the index-order high end: stop after the last entry with
		// the equality prefix — the padded prefix bound a Keys probe uses.
		k, encErr := ctx.indexProbeKey(sp.index, prefix)
		if encErr != nil {
			return nil, nil, false, false, false, encErr
		}
		hiKey, hiExcl = ctx.compositeUpperBound(sp.index, k), false
	}

	// M0148-0001c3a: `col IS NULL` (SK_SEARCHNULL) is the column's NULL group
	// — every entry whose key starts with the prefix and a NULL there,
	// bounded inclusively on both ends like an equality-prefix probe. With a
	// value bound beside it the qual is unsatisfiable (no NULL satisfies a
	// comparison; _bt_preprocess_keys reports it so), and the scan is empty.
	// The planner files the qual only for an index that stores NULL-keyed
	// entries, so a cluster without them is a planner bug here.
	if sp.nullTest == optimizer.IndexNullTestIsNull {
		if sp.low != nil || sp.high != nil {
			return nil, nil, false, false, false, nil
		}
		k, _, stop, nerr := ctx.nullStopRangeBound(sp.index, prefix, col, np)
		if nerr != nil {
			return nil, nil, false, false, false, nerr
		}
		if !stop {
			return nil, nil, false, false, false, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf(
				"indexRangeBounds: IS NULL index qual on index %q, which stores no NULL-keyed entries", sp.index.Name)}
		}
		return k, ctx.compositeUpperBound(sp.index, k), false, false, true, nil
	}

	// An open end must not run into the NULL-keyed entries a capable cluster
	// stores: `a > 5` excludes NULL, but the NULL group sits at one end of the
	// index order. Only when the column carries exactly ONE value bound: with
	// none this is a full scan or an equality-prefix probe, and both must keep
	// the NULL entries (`a = 10` on (a, b) includes (10, NULL)) — unless an
	// `IS NOT NULL` index qual (SK_SEARCHNOTNULL, M0148-0001c3a) excludes
	// them, which stops the unbounded scan at the NULL group the same way.
	notNullOnly := sp.nullTest == optimizer.IndexNullTestIsNotNull && vLo == nil && vHi == nil
	if (vLo == nil) != (vHi == nil) || notNullOnly {
		if k, atHigh, stop, err := ctx.nullStopRangeBound(sp.index, prefix, col, np); err != nil {
			return nil, nil, false, false, false, err
		} else if stop {
			if atHigh && vHi == nil {
				hiKey, hiExcl = k, true
			} else if !atHigh && vLo == nil {
				loKey, loExcl = k, true
			}
		}
	}

	// ok = true as long as at least one bound is specified (the scan is valid)
	return loKey, hiKey, loExcl, hiExcl, true, nil
}

// compositeUpperPaddingLen is how many 0xFF bytes are appended to a
// leading-column key to form an inclusive upper bound for a composite
// index probe (M0053-0001). It must exceed the maximum suffix-column
// encoding for any plausible composite key. 64 bytes covers up to
// ~8 trailing int4/int8 columns, ~3 NUMERIC(38) columns, or 1 varchar(60).
// This is a SCAN-KEY padding, not an on-disk bound: separators are suffix-
// truncated (M0130-S11.4 3b-3c) but a leaf key is not, so the padding has to
// cover a whole trailing key encoding.
const compositeUpperPaddingLen = 64

// appendCompositeUpperPadding returns key with `compositeUpperPaddingLen`
// trailing 0xFF bytes. Caller-owned slice; the input is not aliased.
func appendCompositeUpperPadding(key []byte) []byte {
	out := make([]byte, len(key)+compositeUpperPaddingLen)
	copy(out, key)
	for i := len(key); i < len(out); i++ {
		out[i] = 0xFF
	}
	return out
}

// skipRangeScan reports PG 18's skip scan with a range on
// Columns[SkipPrefix] and no Keys (M0148-0001c3a4 (j)): the whole index is
// read and trailCheck admits each entry. SkipPrefix with Keys is the
// equality skip run (rescanSkip).
func (o *indexScanOp) skipRangeScan() bool {
	return o.plan.SkipPrefix > 0 && len(o.plan.Keys) == 0 && (o.plan.LowKey != nil || o.plan.HighKey != nil)
}

