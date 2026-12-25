package executor

import (
	"fmt"
	"math/big"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// indexOnlyScanOp implements IndexOnlyScan (M0046-0004): when the Visibility
// Map marks a heap page ALL_VISIBLE, the operator decodes projected column
// values from the B-tree key bytes and returns them without fetching the heap.
// For pages not yet marked ALL_VISIBLE it falls back to a full heap fetch
// so MVCC visibility is always respected.
type indexOnlyScanOp struct {
	// cond is plan.Cond compiled for the per-row filter (C43).
	cond compiledCond
	// filterRemoved: as indexScanOp.filterRemoved (M0122-0021).
	filterRemoved *int64

	// probeForm resolves the probe key's columns once and forms fixed-width
	// probes from a template (M0122-0012 slice 80).
	probeForm indexProbeForm
	// keyDesc … keyVals are decodeRowFromKey's per-descriptor key columns,
	// names and deform scratch (M0122-0012 slice 82).
	keyDesc  *nbtree.PGIndexKeyDesc
	keyCols  []*catalog.Column
	keyNames []string
	keyImgs  [][]byte
	keyNulls []bool
	keyVals  []Datum
	// rangeLoExcl / rangeHiExcl: index-order bound exclusivity, as on
	// indexScanOp (DESC swap, NULL pivots). Set by every lookupRangeBounds;
	// the plan's operators otherwise.
	rangeLoExcl, rangeHiExcl bool
	rangeBoundsSet           bool

	plan *optimizer.IndexOnlyScan
	ctx  *Context
	rows []Row
	idx  int
	// tids are the places of rows, kept for a cursor if keepTIDs is set.
	tids     []storage.ItemPointer
	keepTIDs bool
	// pidx is the shared leaf-block claim set when this scan is a Gather
	// worker's driving scan; nil for a serial scan, and a nil receiver
	// claims every block (parallel_scan.go). M0134-0189.
	pidx *parallelIndexScanState
	// leafMemo caches this worker's verdict per leaf and the most recent one
	// — see leafClaimMemo (parallel_scan.go) for why the shared set is
	// consulted at most once per block per worker rather than once per entry
	// (q16 1.6s -> 5.7s otherwise). Shared with the plain index scan since
	// C-19c so the two partitions cannot drift.
	leafMemo leafClaimMemo

	searches *int64 // EXPLAIN ANALYZE's count of descents
	// arrayStyle is the session DateStyle/TimeZone an array element's output
	// function reads, resolved once in Open. M0119-0006.
	arrayStyle array.OutputStyle
	// coveredHeapIdx[i] is the position of Covered[i] in the table's column
	// list, and coveredEnum[i] maps that column's enum labels to sort orders
	// (nil when the column is not an enum). review/260831 EO2-6/EO2-7: both
	// used to be recomputed PER ROW — a linear name scan over every table
	// column, and an enum lookup plus a linear label scan.
	coveredHeapIdx []int
	coveredEnum    []map[string]float64
	// coveredKeyIdx[i] is the position of Covered[i] among the index's key
	// columns, resolved once per scan (review/260831 EO2-7: the projection
	// used to go through a freshly allocated map[string]Datum per row).
	coveredKeyIdx []int
	// M0092-0007: embedded slot reused across every Next() call
	// so we don't allocate a fresh MaterializedSlot per emission.
	slot MaterializedSlot
	// heapFetchCount, when non-nil, is incremented once per index entry
	// whose heap page was NOT ALL_VISIBLE and therefore required a heap
	// fetch — the EXPLAIN ANALYZE "Heap Fetches" tally (design 0118-0102).
	// Set by maybeInstrument only under EXPLAIN ANALYZE; nil otherwise.
	heapFetchCount *int64
	// touchedBlocks records the heap blocks visited on the non-ALL_VISIBLE
	// fallback path; for a TEMPORARY relation they are opportunistically pruned
	// after the scan so a subsequent index-only scan reflects PG's prune-on-read
	// (horizons.spec, M0118-0009). nil keys are never inserted.
	touchedBlocks map[storage.BlockNumber]struct{}
	// State captured by openPrep and reused across every Rescan: the locks it
	// took are held for the operator's lifetime and the btree handle stays
	// valid, so an NLI parent probing once per outer row re-enters only Rescan.
	// `tree != nil` is also what Open reads to detect a re-Open.
	heapRel   storage.RelFileNode
	tree      *nbtree.BTree
	isHashIdx bool
	// outerSlot / outerWidth are bound by a NestedLoopIndexJoin parent before
	// each Rescan (BindOuter); the probe helpers resolve Key/Keys/LowKey/HighKey
	// against the slot. nil on the single-table path, where those expressions
	// must reduce to constants.
	outerSlot  SlotView
	outerWidth int
	// hashProbeFingerprint is the blob-format encoding of this scan's probe key
	// (ssiHashProbeFingerprint) — the bytes the hash-bucket SIREAD tag must be
	// derived from, as opposed to the tuple-image search key the same probe
	// descends the tree with. Set by lookupKey/lookupKeys.
	hashProbeFingerprint []byte
}

// setHeapFetchCounter implements the heapFetchCounter interface so EXPLAIN
// ANALYZE can surface this scan's heap-fetch count (design 0118-0102).
func (o *indexOnlyScanOp) setHeapFetchCounter(c *int64) { o.heapFetchCount = c }

// setFilterRemoveCounter implements filterRemoveCounter (see indexScanOp's).
func (o *indexOnlyScanOp) setIndexSearchCounter(n *int64) { o.searches = n }

func (o *indexOnlyScanOp) setFilterRemoveCounter(p *int64) { o.filterRemoved = p }

func newIndexOnlyScanOp(p *optimizer.IndexOnlyScan) *indexOnlyScanOp {
	return &indexOnlyScanOp{plan: p}
}

func (o *indexOnlyScanOp) Schema() optimizer.Schema { return o.plan.Output() }

// Open is the single-table entry point: one-time setup, then one scan.
//
// The split into `openPrep` + `Rescan` mirrors `indexScanOp`
// (operators_index.go:274/292/353/362) exactly, and for the same reason: a
// `NestedLoopIndexJoin` parent calls `openPrep` ONCE and then `Rescan` per outer
// row, so the relation locks, the relation-grain SIREAD and `btree.Open` must
// not be repeated per probe — while the probe key, the bitmap of matched rows
// and the temp-page prune must be redone on every one.
//
// Which half each piece belongs to is mirrored from that sibling rather than
// re-derived, because the SSI allocation is the part that would be a
// correctness bug rather than a slow query if it were guessed wrong.
func (o *indexOnlyScanOp) Open(ctx *Context) error {
	if o.tree != nil {
		// Reopen (e.g. a re-executed subplan): locks are still held and the
		// btree handle is still valid, so only the scan is redone.
		o.ctx = ctx
		return o.Rescan(nil, 0)
	}
	if err := o.openPrep(ctx); err != nil {
		return err
	}
	return o.Rescan(nil, 0)
}

// openPrep is the one-time half: everything independent of any outer-row
// binding. See Open for why the boundary sits where it does.
func (o *indexOnlyScanOp) openPrep(ctx *Context) error {
	if ctx.Pool == nil || ctx.Catalog == nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(),
			Message: "IndexOnlyScan requires storage handles"}
	}
	if o.plan.Table != nil && !ctx.permsChecked && !dmlPrivilegePermittedAs(ctx, o.plan.Table, "SELECT", selectPrivilegeCheckRole(ctx, o.plan.PrivilegeCheckRoleSet, o.plan.PrivilegeCheckRole)) {
		return &ExecError{Code: "42501", Pos: o.plan.Pos(), Message: fmt.Sprintf("permission denied for table %s", o.plan.Table.Name)}
	}
	if err := refuseForeignHeap(ctx, o.plan.Table); err != nil {
		return err
	}
	o.ctx = ctx
	// The array element output style, resolved once per scan (M0119-0006). An
	// index-only scan renders array elements from the KEY rather than the heap;
	// it is the seq/bitmap scans' sibling and must agree with them, so it reads
	// the same session GUCs through the same helper.
	o.arrayStyle = arrayOutputStyle(ctx)

	heapRel := ctx.Catalog.RelFileNode(o.plan.Table)
	o.heapRel = heapRel
	if err := ctx.acquireRelLock(heapRel, lmgr.AccessShareLock); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}
	if err := ctx.acquireScanReadLockTxn(heapRel); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}
	// PostgreSQL locks every index of the scanned relation in AccessShare, not
	// only the one this scan reads (get_relation_info opens them all). M0118-0008
	// (partition-drop-index-locking).
	if err := ctx.acquireScanIndexReadLocksTxn(o.plan.Table); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}

	// M0118-0009 (design 0118-0099): a hash index supports only equality, and PG
	// takes a PAGE-grain predicate lock on the probed bucket (PredicateLockPage in
	// hash.c) rather than a relation-grain lock — so a concurrent INSERT into a
	// DIFFERENT bucket forms no rw-conflict (predicate-hash "reduced false
	// positives"). For a hash index we therefore SKIP the relation-grain SIREAD
	// here and instead take the bucket-grain lock once the probe key is encoded
	// (below); the per-tuple heap reads also switch to conflict-out-only so they
	// do not coarsen into a heap-page lock that would re-introduce the false
	// positive. DeclaredHash marks an index created `USING hash` (Method stays
	// "btree" since goopg builds it on the B-tree substrate).
	isHashIdx := o.plan.Index != nil && o.plan.Index.DeclaredHash
	o.isHashIdx = isHashIdx
	// M0118-0001: a SERIALIZABLE index-only scan takes a relation-level SIREAD
	// predicate lock on the heap relation, exactly like the seq-scan and
	// (heap-fetching) index-scan paths. Acquired BEFORE the probe-bound lookups
	// below so it is held even when the scan matches no key — that empty-result
	// case is precisely the phantom the lock must cover (read-write-unique-2/-3
	// probe a non-existent key first, then both INSERT it). Gated to
	// SERIALIZABLE inside ssiRecordRelationRead; temp / matview relations are
	// excluded as PredicateLockingNeededForRelation requires.
	if !isHashIdx && (o.plan.Table == nil || (!o.plan.Table.Temp && !o.plan.Table.IsMatView)) {
		ssiRecordRelationRead(ctx, heapRel)
	}

	idxRel := ctx.Catalog.IndexRelFileNode(o.plan.Index)
	tree, err := openIndexBTree(ctx, o.plan.Index, idxRel)
	if err != nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
	}
	o.tree = tree
	if o.pidx.searchesHere() {
		tree.CountSearches(o.searches)
	}
	return nil

}

// BindOuter records the slot a NestedLoopIndexJoin parent binds before each
// Rescan; the probe helpers resolve Key/Keys/LowKey/HighKey against it. Mirrors
// indexScanOp.BindOuter.
func (o *indexOnlyScanOp) BindOuter(slot SlotView, outerWidth int) {
	o.outerSlot = slot
	o.outerWidth = outerWidth
}

// Rescan re-drains the index after binding an outer slot. The single-table path
// reaches it through Open with a nil slot; an NLI parent calls it once per outer
// row.
func (o *indexOnlyScanOp) Rescan(outerSlot SlotView, outerWidth int) error {
	if o.tree == nil {
		// Defensive: openPrep must have run.
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "indexOnlyScanOp.Rescan called before Open"}
	}
	o.rows, o.tids = o.rows[:0], o.tids[:0]
	o.idx = 0
	o.touchedBlocks = nil
	o.outerSlot = outerSlot
	o.outerWidth = outerWidth
	ctx := o.ctx
	heapRel := o.heapRel
	tree := o.tree
	isHashIdx := o.isHashIdx
	o.hashProbeFingerprint = nil
	var loBytes, hiBytes []byte
	o.rangeBoundsSet = false
	// M0146-0005bt: an index-only skip probe — the shared btree skip
	// enumeration (btree_skip.go), one bounded range scan per distinct
	// value of the skipped key prefix, all materialised here as every
	// other shape is.
	var skip *btreeSkipEnum
	// M0148-0001c3a4 (h): an index-only ScalarArrayOp probe — the same
	// per-element windows as indexScanOp's (saopWindows: sorted,
	// de-duplicated, bounds on the second column), each drained in order.
	var saopWins []saopWindow
	// skipRange checks a skip-range scan's entries (M0148-0001c3a4 (j)).
	var skipRange *trailingKeyCheck
	switch {
	case len(o.plan.SAOPKeys) > 0:
		// Keys, when set, is the equality prefix ahead of the array
		// (M0148-0001c3a4 (i)).
		if isHashIdx || o.plan.SkipPrefix > 0 || o.plan.Key != nil || len(o.plan.Keys)+1 > len(o.plan.Index.Columns) {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
				"indexOnlyScanOp: ScalarArrayOp probe on index %q carries an incompatible probe shape", o.plan.Index.Name)}
		}
		wins, err := ctx.saopWindows(saopProbeSpec{
			table: o.plan.Table, index: o.plan.Index, prefix: o.plan.Keys, elems: o.plan.SAOPKeys,
			low: o.plan.LowKey, high: o.plan.HighKey, lowOp: o.plan.LowOp, highOp: o.plan.HighOp, pos: o.plan.Pos(),
			op: o.plan.SAOPOp, colQuals: o.plan.SAOPColQuals,
		}, tree, o.outerSlot)
		if err != nil {
			return err
		}
		if len(wins) == 0 {
			return nil
		}
		saopWins = wins
	case o.plan.SkipPrefix > 0 && len(o.plan.Keys) == 0:
		// M0148-0001c3a4 (j): a skip scan's range on Columns[SkipPrefix],
		// with nothing bound before it. The whole index is read in order and
		// each entry's key column is checked against the bounds, before any
		// heap fetch — the entries nbtree's skip arrays would visit, without
		// its repositioning (ledgered).
		if isHashIdx || o.plan.Key != nil || (o.plan.LowKey == nil && o.plan.HighKey == nil) || o.plan.SkipPrefix >= len(o.plan.Index.Columns) {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
				"indexOnlyScanOp: skip-range scan on index %q carries an incompatible probe shape", o.plan.Index.Name)}
		}
		c, err := newIndexColumnCheck(ctx, o.plan.Table, o.plan.Index, o.plan.SkipPrefix, func(ref *optimizer.ColumnRef) optimizer.Expr {
			return skipRangePred(ref, o.plan.LowKey, o.plan.HighKey, o.plan.LowOp, o.plan.HighOp)
		})
		if err != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		skipRange = c
		// Unbounded read: the LowOp/HighOp strictness belongs to the
		// checked column, not to these (nil) scan bounds.
		o.rangeLoExcl, o.rangeHiExcl, o.rangeBoundsSet = false, false, true
	case o.plan.SkipPrefix > 0:
		sp := o.plan.SkipPrefix
		if isHashIdx || len(o.plan.Keys) == 0 || o.plan.Key != nil || o.plan.LowKey != nil ||
			o.plan.HighKey != nil || sp+len(o.plan.Keys) > len(o.plan.Index.Columns) {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
				"indexOnlyScanOp: skip scan on index %q carries an incompatible probe shape (SkipPrefix=%d, Keys=%d, columns=%d)",
				o.plan.Index.Name, sp, len(o.plan.Keys), len(o.plan.Index.Columns))}
		}
		skip = &btreeSkipEnum{}
		empty, err := skip.init(ctx, o.plan.Index, sp, o.plan.Keys, o.outerSlot, o.plan.Pos(), "indexOnlyScanOp")
		if err != nil {
			return err
		}
		if empty {
			return nil
		}
	case len(o.plan.Keys) > 0:
		// Multi-column equality probe (M0054-0006 composite), preserved
		// through IOS promotion by M0116-0003.
		//
		// `Keys` may bind a strict LEADING PREFIX of the index, since a
		// prefix `*IndexScan` is promotable like any other (PG's
		// `amoptionalkey`, indxpath.c:1029-1076). A full key addresses
		// one B-tree leaf entry exactly and must NOT be padded; a
		// prefix must be, or the scan stops at the first entry instead
		// of covering every entry sharing the prefix. Kept identical to
		// `indexScanOp`'s branch — the two probe the same index for the
		// same plan node, so they cannot be allowed to disagree.
		key, ok, err := o.lookupKeys()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		loBytes = key
		hiBytes = key
		if len(o.plan.Keys) < len(o.plan.Index.Columns) {
			hiBytes = o.ctx.compositeUpperBound(o.plan.Index, key)
		}
	case o.plan.Key != nil:
		key, ok, err := o.lookupKey()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		loBytes = key
		hiBytes = key
		if len(o.plan.Index.Columns) > 1 {
			hiBytes = o.ctx.compositeUpperBound(o.plan.Index, key)
		}
	default:
		lo, hi, ok, err := o.lookupRangeBounds()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		loBytes = lo
		hiBytes = hi
		// M0134-0001 S4 (class 8): kept identical to `indexScanOp`'s range
		// branch — the two probe the same index for the same plan node, so
		// they cannot be allowed to disagree. Composite padding follows the
		// bound's strictness: an inclusive hi needs trailing +infinity to
		// cover every key sharing the leading columns; an EXCLUSIVE hi stays
		// a bare prefix. The lo side is symmetric: pad only when EXCLUSIVE so
		// the whole equal-key group is skipped.
		if len(o.plan.Index.Columns) > 1 {
			if loBytes != nil && o.rangeLoExcl {
				loBytes = o.ctx.compositeUpperBound(o.plan.Index, loBytes)
			}
			if hiBytes != nil && !o.rangeHiExcl {
				hiBytes = o.ctx.compositeUpperBound(o.plan.Index, hiBytes)
			}
		}
	}

	// Hash-index equality probe: take the bucket-grain SIREAD on the index
	// (design 0118-0099) in place of the relation-grain lock skipped above. The
	// tag comes from the probe's FINGERPRINT (ssiHashProbeFingerprint) — the
	// same encoding ssiRecordHashIndexInsert hashes — NOT from loBytes, which is
	// the tree search key and, for a describable index, a tuple image. No-op
	// outside SERIALIZABLE. When no fingerprint could be made (a range probe, or
	// an unencodable key part) the relation-grain lock skipped above is taken
	// after all: over-approximating is safe, holding nothing is not.
	if isHashIdx {
		if len(o.hashProbeFingerprint) > 0 {
			ssiRecordHashBucketRead(ctx, heapRel.DBOid, o.plan.Index.OID, o.hashProbeFingerprint)
		} else if o.plan.Table == nil || (!o.plan.Table.Temp && !o.plan.Table.IsMatView) {
			ssiRecordRelationRead(ctx, heapRel)
		}
	}

	// Some key encodings cannot be inverted (interval's key is the lossy
	// comparison span — btree_interval_key.go), so the decode-from-key fast
	// path below has nothing to decode. Reading the heap instead is always
	// correct, just slower — and it is what the ALL_VISIBLE flag is an
	// optimization over — whereas letting decodeRowFromKey error would fail the
	// whole query. Decided once per scan: it is a property of the index's
	// column types, not of the row.
	keyDecodable := o.indexKeyIsDecodable()

	// M0148-0001c3a4 (i): the array on the second column behind the leading
	// range, checked per entry like nbtree's non-leading array key.
	trailing, err := o.trailingSAOPQual()
	if err != nil {
		return err
	}
	trailingAdmits := func(row Row) (bool, error) { return predAdmits(ctx, trailing, row) }

	scanFn := func(key []byte, ptr storage.ItemPointer) (bool, error) {
		if skipRange != nil {
			ok, err := skipRange.admits(key)
			if err != nil {
				return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
			}
			if !ok {
				return true, nil
			}
		}
		allVisible := keyDecodable && ctx.VM != nil && ctx.VM.AllVisible(heapRel, ptr.Block)
		if trailing != nil && (allVisible || keyDecodable) {
			// The index qual is applied to the index entry before any heap
			// fetch (Heap Fetches counts only entries that pass it).
			row, err := o.decodeRowFromKey(key)
			if err != nil {
				return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(),
					Message: fmt.Sprintf("IOS decode: %v", err)}
			}
			ok, err := trailingAdmits(row)
			if err != nil {
				return false, err
			}
			if !ok {
				return true, nil
			}
			if allVisible {
				o.addRow(row, ptr)
				return true, nil
			}
		}
		// Fast path: ALL_VISIBLE → decode from key, zero heap reads.
		if allVisible {
			row, err := o.decodeRowFromKey(key)
			if err != nil {
				return false, &ExecError{Code: "XX000", Pos: o.plan.Pos(),
					Message: fmt.Sprintf("IOS decode: %v", err)}
			}
			o.addRow(row, ptr)
			return true, nil
		}

		// Fallback: heap fetch + HOT chain + MVCC. The page was not ALL_VISIBLE.
		slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: heapRel, Block: ptr.Block})
		if err != nil {
			return false, err
		}
		slot.RLock()
		// Peek the index entry's root line pointer first. If it was reclaimed
		// (LP_UNUSED / LP_DEAD) by a prior prune — the goopg analog of an index
		// entry PG's kill_prior_tuple would have marked LP_DEAD — this entry
		// resolves to no heap tuple: it costs no heap fetch and yields no row.
		// Skipping it here is what drops "Heap Fetches" to 0 on a re-scan after a
		// temp relation's deleted rows are pruned (horizons.spec, M0118-0009).
		if rootID, idErr := storage.PageGetItemID(slot.Page(), ptr.Offset); idErr == nil &&
			(rootID.Flags == storage.ItemIDUnused || rootID.Flags == storage.ItemIDDead) {
			slot.RUnlock()
			ctx.Pool.Unpin(slot)
			return true, nil
		}
		// A genuine heap fetch — count it for EXPLAIN ANALYZE "Heap Fetches"
		// (design 0118-0102), mirroring upstream's ioss_HeapFetches++ which fires
		// per visited entry regardless of the eventual visibility verdict.
		if o.heapFetchCount != nil {
			*o.heapFetchCount++
		}
		if o.plan.Table != nil && o.plan.Table.Temp {
			if o.touchedBlocks == nil {
				o.touchedBlocks = make(map[storage.BlockNumber]struct{})
			}
			o.touchedBlocks[ptr.Block] = struct{}{}
		}
		tuple, actualSlot, found := followHOTChain(slot.Page(), ptr.Offset, ctx.Snap, ctx.Tx.XID, ctx.MultiXact,
			ctx.CmdID, ctx.comboStore(), ctx.subxactResolver())
		// M0118-0001: SSI phantom conflict-out for an index-only-scanned tuple
		// present at this TID but invisible because a concurrent transaction
		// inserted it — the IOS analog of the seq-scan invisible-tuple path. The
		// VM bit is cleared by a concurrent in-flight insert, so this fallback
		// (non-ALL_VISIBLE) branch is exactly where that phantom surfaces.
		var invisXmin storage.TransactionID
		if !found && ssiActive(ctx) {
			if raw, terr := storage.PageGetHeapTuple(slot.Page(), ptr.Offset); terr == nil {
				invisXmin = raw.Header.Xmin
			}
		}
		slot.RUnlock()
		ctx.Pool.Unpin(slot)
		if !found {
			if invisXmin != storage.InvalidTransactionID {
				if serr := ssiRecordInvisibleTupleRead(ctx, heapRel, invisXmin); serr != nil {
					return false, serr
				}
			}
			return true, nil
		}
		// M0118-0001: SSI read-path per-tuple conflict-out on the HOT-resolved
		// live version. The ALL_VISIBLE fast path needs no heap tuple, but this
		// non-ALL_VISIBLE fallback already fetched it, so record the rw-edge
		// against the tuple's xmin (a concurrent inserter) AND xmax (a concurrent
		// deleter/updater) — the latter is the referential-integrity write-skew
		// edge where this reader sees a row an in-flight SERIALIZABLE peer has
		// DELETEd. Mirrors the heap-fetching index-scan path
		// (operators_index.go); the helper short-circuits for RC/RR and the
		// tuple-grain predicate lock it would take is pruned by the relation-grain
		// SIREAD already held (ssiRecordRelationRead above). The page RLock/pin is
		// released above, so a non-nil error (reader closed a dangerous structure
		// to an already-committed writer) propagates as a mid-statement 40001.
		if isHashIdx {
			// Hash bucket page lock already covers the phantom (above); a heap
			// tuple SIREAD here would coarsen to a heap-page lock and re-introduce
			// the different-bucket false positive. Keep conflict-out only so the
			// write-before-read same-bucket edge still forms (design 0118-0099).
			if serr := ssiConflictOutTupleRead(ctx, tuple.Header.Xmin, tuple.Header.Xmax); serr != nil {
				return false, serr
			}
		} else if serr := ssiRecordTupleRead(ctx, heapRel, ptr.Block, actualSlot, tuple.Header.Xmin, tuple.Header.Xmax); serr != nil {
			return false, serr
		}
		row, err := o.decodeRowFromHeap(tuple)
		if err != nil {
			return false, err
		}
		if trailing != nil && !keyDecodable {
			// An undecodable key (interval's lossy span): the heap row
			// carries the column.
			ok, err := trailingAdmits(row)
			if err != nil {
				return false, err
			}
			if !ok {
				return true, nil
			}
		}
		o.addRow(row, storage.ItemPointer{Block: ptr.Block, Offset: actualSlot})
		return true, nil
	}

	scanPosFn := func(key []byte, ptr storage.ItemPointer, _ nbtree.ScanPos) (bool, error) {
		return scanFn(key, ptr)
	}
	// nil for a serial scan, so the scan behaves exactly as it always has.
	var leafFilter func(storage.BlockNumber) bool
	if o.pidx != nil {
		leafFilter = o.ownsLeaf
	}

	// RangeScanWithPosLeafFilter rather than RangeScan: the leaf filter is
	// what partitions the scan across workers, and the bounds semantics are
	// identical — RangeScan is rangeScanPos with both ends inclusive. The two
	// bool flags carry the bound strictness (M0134-0001 S4 class 8); they are
	// false for every producer that leaves LowOp/HighOp at OpUnknown.
	loExcl, hiExcl := o.plan.LowOp == parser.OpGt, o.plan.HighOp == parser.OpLt
	if o.rangeBoundsSet {
		loExcl, hiExcl = o.rangeLoExcl, o.rangeHiExcl
	}
	if saopWins != nil {
		var cur nbtree.ScanCursor
		for _, w := range saopWins {
			if err := tree.ScanWindow(&cur, w.lo, w.hi, w.loExcl, w.hiExcl, leafFilter, scanPosFn); err != nil {
				return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
			}
		}
	} else if skip != nil && skip.canWalk() {
		// M0145-0008af: the skip scan's leaf walk (btree_skip.go walkLeaf) —
		// the index scan's sibling walks the same groups lazily.
		for {
			more, err := skip.walkLeaf(ctx, tree, o.plan.Index, o.plan.SkipPrefix, o.plan.Pos(), "indexOnlyScanOp", leafFilter, scanPosFn)
			if err != nil {
				return err
			}
			if !more {
				break
			}
		}
	} else if skip != nil {
		for {
			lo, hi, ok, err := skip.next(ctx, tree, o.plan.Index, o.plan.SkipPrefix, o.plan.Pos(), "indexOnlyScanOp")
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if err := tree.RangeScanWithPosLeafFilter(lo, hi, false, false, leafFilter, scanPosFn); err != nil {
				return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
			}
		}
	} else if err := tree.RangeScanWithPosLeafFilter(loBytes, hiBytes, loExcl, hiExcl, leafFilter, scanPosFn); err != nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
	}

	// S6 max rewrite: a Backward IOS emits the materialised rows in reverse.
	// o.rows is only complete once RangeScan has run (Open materialises the
	// whole index range before Next ever runs), so the start index is derived
	// here — not at the top of Open, where o.rows is still nil.
	if o.plan.Backward {
		o.idx = len(o.rows) - 1
	}

	// Prune-on-read for TEMPORARY relations (horizons.spec, M0118-0009). PG
	// opportunistically prunes a heap page whenever a scan visits it; for a temp
	// relation that prune uses the session-local horizon (GlobalVisTempRels), so
	// rows the owning backend deleted in a committed statement are reclaimed even
	// while another session holds an older snapshot — that session cannot see the
	// temp table at all. Permanent relations are deliberately NOT pruned here:
	// their reclamation flows through VACUUM at the global horizon. We do NOT set
	// the VM ALL_VISIBLE bit, so a subsequent scan stays on this heap-checking
	// fallback path and skips the now-LP_UNUSED entries (see the root-line-pointer
	// peek above) instead of trusting the index key, which would resurrect the
	// deleted rows.
	o.pruneTouchedTempPages(ctx, heapRel)
	return nil
}

// pruneTouchedTempPages opportunistically reclaims dead tuples on the heap
// blocks this index-only scan fetched, for a TEMPORARY relation only, using the
// session-local horizon. Mirrors vacuumCore's reclamation kernel
// (storage.PageVacuumPrune + the LogHeapPruneOpt WAL hook / MarkDirty fallback)
// but takes no relation lock and never touches the Visibility Map. Best-effort:
// any error leaves the page untouched rather than failing the read.
// ownsLeaf reports whether this worker processes entries from leaf block blk,
// memoising the shared claim (leafClaimMemo).
func (o *indexOnlyScanOp) ownsLeaf(blk storage.BlockNumber) bool {
	return o.leafMemo.owns(o.pidx, blk)
}

func (o *indexOnlyScanOp) pruneTouchedTempPages(ctx *Context, heapRel storage.RelFileNode) {
	if len(o.touchedBlocks) == 0 || ctx.Pool == nil || ctx.TxnMgr == nil {
		return
	}
	if o.plan.Table == nil || !o.plan.Table.Temp {
		return
	}
	horizon := ctx.TxnMgr.OldestXminForProc(int32(ctx.Tx.Handle) - 1)
	if horizon == storage.InvalidTransactionID {
		return
	}
	logPrune := ctx.Pool.LogHeapPruneOpt()
	for blk := range o.touchedBlocks {
		slot, err := ctx.Pool.Pin(storage.BufferTag{Rel: heapRel, Block: blk})
		if err != nil {
			continue
		}
		page := slot.Page()
		if storage.IsNew(page) {
			ctx.Pool.Unpin(slot)
			continue
		}
		// Pruning moves tuple bytes: take the cleanup lock, and skip a page
		// someone else still has pinned, as heap_page_prune_opt does with
		// ConditionalLockBufferForCleanup (M0145-0008q).
		if !ctx.Pool.ConditionalLockForCleanup(slot) {
			ctx.Pool.Unpin(slot)
			continue
		}
		pr, _, perr := storage.PageVacuumPrune(page, horizon, false)
		if perr != nil || pr.Reclaimed() == 0 {
			slot.Unlock()
			ctx.Pool.Unpin(slot)
			continue
		}
		if logPrune != nil {
			blkCopy := blk
			_ = ctx.Pool.MarkDirtyChangeRecordImage(slot, func(image storage.Page) (storage.LSN, error) {
				return logPrune(heapRel, blkCopy, pr.Redirects, pr.Dead, pr.Unused, pr.ConflictHorizon, image)
			})
		} else {
			ctx.Pool.MarkDirty(slot)
		}
		slot.Unlock()
		ctx.Pool.Unpin(slot)
	}
}

func (o *indexOnlyScanOp) addRow(row Row, tid storage.ItemPointer) {
	o.rows = append(o.rows, row)
	if o.keepTIDs {
		o.tids = append(o.tids, tid)
	}
}

// currentTID is the place of the row that Next returned last, if keepTIDs is set.
func (o *indexOnlyScanOp) currentTID() (storage.RelFileNode, storage.ItemPointer, bool) {
	at := o.idx - 1
	if o.plan.Backward {
		at = o.idx + 1
	}
	if at < 0 || at >= len(o.tids) {
		return storage.RelFileNode{}, storage.ItemPointer{}, false
	}
	return o.heapRel, o.tids[at], true
}

func (o *indexOnlyScanOp) Next() (TupleSlot, error) {
	// S6 min/max rewrite: the IOS carries a residual `col IS NOT NULL` qual in
	// Cond that could not be pushed into the btree probe (planagg.c pushes it as
	// an index qual; goopg's probe is equality/range-shaped). Skip rows that do
	// not satisfy it. Nil Cond means no filtering.
	//
	// The max (Backward) rewrite steps the materialised rows in reverse — and
	// MUST keep this same Cond check: emitting o.rows[len-1] without it leaks a
	// NULL for a table that contains NULLs (the NULL-trap rule).
	step := 1
	if o.plan.Backward {
		step = -1
	}
	for o.idx >= 0 && o.idx < len(o.rows) {
		r := o.rows[o.idx]
		o.idx += step
		if o.plan.Cond != nil {
			d, err := o.cond.eval(o.plan.Cond, r, o.ctx)
			if err != nil {
				return nil, err
			}
			if d.IsNull() || d.Kind != KindBool || !d.BoolValue() {
				if o.filterRemoved != nil {
					*o.filterRemoved++
				}
				continue
			}
		}
		// M0092-0007: stack-aliased slot reused across Next() calls.
		o.slot.schema = o.Schema()
		o.slot.row = r
		return &o.slot, nil
	}
	return nil, EOF
}

func (o *indexOnlyScanOp) Close() error {
	o.rows = nil
	return nil
}

// indexKeyIsDecodable reports whether decodeRowFromKey can invert this index's
// key. False for an index any of whose key columns has a deliberately
// non-invertible encoding — `interval`, whose key is upstream's
// interval_cmp_value span (btree_interval_key.go), and any ARRAY whose element
// type the key layer cannot render back (btree_key_decodable.go, which owns the
// whole answer). The whole index is declined rather than the single column
// because the composite walk decodes columns in order and cannot skip one whose
// byte width it does not know.
//
// It also asks the narrower question indexKeyColumnRendersHeapText owns (34th
// slice): a key that inverts to the right VALUE but the wrong SPELLING is worse
// than a refusal, because the scan succeeds and prints a different row than the
// heap would. `numeric` is that case — its key has no display scale — and it is
// asked only of the BLOB key format, since the display scale is present on the
// pgIndexKeyDesc (PG tuple-image) path, whose key carries per-attribute datums.
// decodeRowFromKey routes on that same descriptor, so the two agree on which
// decode this predicate is judging.
func (o *indexOnlyScanOp) indexKeyIsDecodable() bool {
	return indexKeyDecodable(o.ctx, o.plan.Table, o.plan.Index)
}

// decodeRowFromKey extracts covered column values from a B-tree key.
func (o *indexOnlyScanOp) decodeRowFromKey(key []byte) (Row, error) {
	// Tuple format (M0130-S11.4 slice 3b-2c-ii-B2-c, the flip): the key is one
	// IndexTuple image, not a concatenation of order-preserving segments, so
	// neither the single-column fast lane nor the running-offset loop below can
	// read it — they would consume a type's width out of a null bitmap and an
	// alignment hole. `pgIndexTupleKeyDatums` is the inverse of the encoder that
	// wrote it; the projection onto Covered is shared with the blob path, since
	// only the DECODE differs between the two formats, never which columns the
	// scan is answering from.
	if desc := o.ctx.pgIndexKeyDesc(o.plan.Index); desc != nil {
		// The key columns, their names and the deform scratch are resolved
		// once per descriptor, not per matched entry (M0122-0012 slice 82):
		// PG's index_deform_tuple writes into the scan's slot. The decoded
		// values go through a reused buffer; projectKeyVals copies them into
		// the entry's own row.
		if o.keyDesc != desc {
			o.keyDesc = desc
			o.keyCols = pgIndexKeyColumns(o.plan.Index)
			o.keyNames = make([]string, len(o.keyCols))
			for i, kc := range o.keyCols {
				o.keyNames[i] = kc.Name
			}
			n := desc.NKeyAtts()
			o.keyImgs, o.keyNulls, o.keyVals = make([][]byte, n), make([]bool, n), make([]Datum, n)
		}
		vals, err := pgIndexTupleKeyDatumsInto(desc, o.keyCols, key, o.keyImgs, o.keyNulls, o.keyVals)
		if err != nil {
			return nil, err
		}
		return o.projectKeyVals(o.keyNames, vals)
	}
	if len(o.plan.Index.Columns) == 1 && len(o.plan.Covered) == 1 {
		d, err := decodeBTreeKeyToDatumStyled(key, o.plan.Covered[0], o.arrayStyle)
		if err != nil {
			return nil, err
		}
		return Row{d}, nil
	}
	// Multi-column: decode all key columns in declaration order, then project.
	// EX1-02b: stop decoding after the highest covered key ordinal — decode
	// THROUGH gaps (offsets are sequential, so a gap column's bytes must
	// still be walked to reach higher ordinals). No codec change.
	maxKey := len(o.plan.Index.Columns) - 1
	if m, ok := iosMaxCoveredKeyPos(o.plan); ok && m < maxKey {
		maxKey = m
	}
	vals := make([]Datum, 0, maxKey+1)
	off := 0
	for ki, colName := range o.plan.Index.Columns {
		if ki > maxKey {
			break
		}
		col, ok := o.ctx.Catalog.LookupColumn(o.plan.Table, colName)
		if !ok {
			return nil, fmt.Errorf("IOS: index column %q not in catalog", colName)
		}
		d, n, err := decodeIndexKeyColumnStyled(key[off:], *col, o.arrayStyle)
		if err != nil {
			return nil, fmt.Errorf("IOS key col %q: %w", colName, err)
		}
		vals = append(vals, d)
		off += n
	}
	return o.projectKeyVals(o.plan.Index.Columns, vals)
}

// projectKeyVals picks the scan's output columns out of the decoded key
// attributes, using a position map resolved once per scan.
//
// review/260831 EO2-7: this was a map[string]Datum built per row and then read
// back per covered column. keyCols is fixed for the life of the scan — it comes
// from the index definition — so the positions are resolved on the first row.
func (o *indexOnlyScanOp) projectKeyVals(keyNames []string, vals []Datum) (Row, error) {
	if o.coveredKeyIdx == nil {
		idx := make([]int, len(o.plan.Covered))
		for i, col := range o.plan.Covered {
			idx[i] = -1
			for j, kn := range keyNames {
				if kn == col.Name {
					idx[i] = j
					break
				}
			}
			if idx[i] < 0 {
				return nil, fmt.Errorf("IOS: covered column %q not decoded", col.Name)
			}
		}
		o.coveredKeyIdx = idx
	}
	row := make(Row, len(o.plan.Covered))
	for i, j := range o.coveredKeyIdx {
		if j >= len(vals) {
			return nil, fmt.Errorf("IOS: covered column %q not decoded", o.plan.Covered[i].Name)
		}
		row[i] = vals[j]
	}
	return row, nil
}

// numericDatumFromBig wraps a decoded NUMERIC mantissa/scale pair in a Datum,
// taking the int64 fast lane when the mantissa fits and the big.Int overflow
// lane otherwise — the same split the codec makes (see datum.go). M0119-0006.
func numericDatumFromBig(m *big.Int, scale int16) Datum {
	if m.IsInt64() {
		return NewNumericInt64Datum(m.Int64(), scale)
	}
	return NewNumericBigDatum(m, scale)
}

// decodeIndexKeyColumn decodes one column from a B-tree key slice and returns
// the Datum plus the number of bytes consumed. Used by the multi-column path.
func decodeIndexKeyColumn(key []byte, col catalog.Column) (Datum, int, error) {
	return decodeIndexKeyColumnStyled(key, col, array.DefaultOutputStyle())
}

// decodeIndexKeyColumnStyled is decodeIndexKeyColumn under an explicit array
// output style; only an ARRAY key column of a date/timestamp/timestamptz
// element type reads it (M0119-0006).
func decodeIndexKeyColumnStyled(key []byte, col catalog.Column, st array.OutputStyle) (Datum, int, error) {
	typeName := col.Type.Name
	// Fixed-width branches must slice `key` to the type's exact byte
	// width before delegating — btree.DecodeInt4 / DecodeInt8 enforce
	// `len(b) == width`, which fails when the multi-column loop passes
	// the still-trailing remainder of a composite key.
	// ARRAY column: Type.Name is the ELEMENT type, so every predicate below (and
	// in decodeScalarBTreeKey) answers for the element and would consume the
	// element's width out of a longer array segment. Route arrays first, the
	// mirror of encodeBTreeKeyForColumn's own array-first routing. M0119-0006.
	if col.Type.IsArray {
		return decodeArrayBTreeKey(key, col, st)
	}
	// int2 / oid / bool / bytea / time (btree_scalar_keys.go). Routed BEFORE the
	// switch below so neither of these types can reach the `default:` arm, which
	// reads any 8 leading bytes as an enum float8 without ever erroring.
	if d, n, handled, err := decodeScalarBTreeKey(key, typeName); handled {
		return d, n, err
	}
	switch {
	case isInt4Type(typeName):
		if len(key) < 4 {
			return NullDatum, 0, fmt.Errorf("btree: int4 key truncated, got %d bytes", len(key))
		}
		v, err := nbtree.DecodeInt4(key[:4])
		return Datum{Kind: KindInt, Int: int64(v)}, 4, err
	case isInt8Type(typeName):
		if len(key) < 8 {
			return NullDatum, 0, fmt.Errorf("btree: int8 key truncated, got %d bytes", len(key))
		}
		v, err := nbtree.DecodeInt8(key[:8])
		return Datum{Kind: KindInt, Int: v}, 8, err
	case isFloat8Type(typeName):
		if len(key) < 8 {
			return NullDatum, 0, fmt.Errorf("btree: float8 key truncated, got %d bytes", len(key))
		}
		v, err := nbtree.DecodeFloat8(key[:8])
		return floatTextDatum(PGFloatOut(v, 64)), 8, err
	case isTimestampType(typeName) || isTimestamptzType(typeName):
		// timestamp and timestamptz share the int64-micros key form. M0118-0001.
		if len(key) < 8 {
			return NullDatum, 0, fmt.Errorf("btree: timestamp key truncated, got %d bytes", len(key))
		}
		v, err := nbtree.DecodeTimestamp(key[:8])
		// The key form is shared but the TYPE is not: an index-only scan answers
		// the column from the key, so this datum reaches the user in place of the
		// heap's, and must carry the same subtype the heap decode assigns
		// (decodeValuePG, codec.go). M0119-0006 (41st slice).
		return newTimestampDatumFromPGMicros(v, isTimestamptzType(typeName)), 8, err
	case isDateType(typeName):
		// date is encoded as int4 days since the PG epoch. M0118-0001.
		if len(key) < 4 {
			return NullDatum, 0, fmt.Errorf("btree: date key truncated, got %d bytes", len(key))
		}
		v, err := nbtree.DecodeInt4(key[:4])
		if err != nil {
			return NullDatum, 0, err
		}
		d, ok := newDateDatumFromPGDays(v)
		if !ok {
			return NullDatum, 0, fmt.Errorf("btree: date key %d out of range", v)
		}
		return d, 4, nil
	case isNumericType(typeName):
		// NUMERIC keys are variable-length but self-delimiting, so the
		// composite walk can consume exactly this column. Value-preserving,
		// not byte-preserving: EncodeNumericKey strips trailing mantissa
		// zeros, so 1.50 decodes as (15, scale 1). M0119-0006.
		m, scale, n, err := nbtree.DecodeNumericKey(key)
		if err != nil {
			return NullDatum, 0, err
		}
		return numericDatumFromBig(m, scale), n, nil
	case isVarcharType(typeName), isCharType(typeName), isTextType(typeName), isNameType(typeName),
		typeName == "uuid":
		raw, n, err := nbtree.DecodeVarcharLen(key)
		return NewStringDatum(string(raw)), n, err
	default:
		// For unknown types (e.g. user-defined enums encoded as float8), attempt float8 decode.
		// Enum values are encoded via btree.EncodeFloat8(sortOrder) in encodeBTreeKeyForColumn.
		if len(key) < 8 {
			return NullDatum, 0, fmt.Errorf("IOS: unsupported key type %q (too short for float8)", typeName)
		}
		f, err := nbtree.DecodeFloat8(key[:8])
		if err != nil {
			return NullDatum, 0, fmt.Errorf("IOS: unsupported key type %q", typeName)
		}
		// Return as KindEnum with sort order; label unknown at this stage.
		return NewEnumDatum(f, ""), 8, nil
	}
}

// iosMaxCoveredKeyPos reports the highest position in the index's key-column
// order occupied by a Covered column. ok=false when any Covered column is not
// among the index key columns — then the key loop must decode everything
// (zero codec change: the caller only ever stops early, never skips).
func iosMaxCoveredKeyPos(p *optimizer.IndexOnlyScan) (max int, ok bool) {
	max = -1
	for _, col := range p.Covered {
		pos := -1
		for j, kn := range p.Index.Columns {
			if kn == col.Name {
				pos = j
				break
			}
		}
		if pos < 0 {
			return 0, false
		}
		if pos > max {
			max = pos
		}
	}
	return max, true
}

// iosHeapFallbackWidth is the exclusive heap-decode width for the
// non-ALL_VISIBLE fallback: [0, maxCovered+1), where maxCovered is the highest
// heap ordinal among the Covered columns. Gaps over-decode (offsets are
// sequential, so the range must still walk THROUGH them); a subset helper
// only if the gap cost ever matters.
func iosHeapFallbackWidth(p *optimizer.IndexOnlyScan) int {
	max := -1
	for _, col := range p.Covered {
		for j, tc := range p.Table.Columns {
			if tc.Name == col.Name {
				if j > max {
					max = j
				}
				break
			}
		}
	}
	return max + 1
}

// decodeRowFromHeap projects only the covered columns from a full heap tuple.
func (o *indexOnlyScanOp) decodeRowFromHeap(t storage.HeapTuple) (Row, error) {
	o.ensureCoveredMaps()
	// EX1-02b: subset decode — only [0, maxCovered+1) can be read through the
	// Covered projection below. A width at or past full takes the exact
	// pre-EX1-02b path.
	if to := iosHeapFallbackWidth(o.plan); to > 0 && to < len(o.plan.Table.Columns) {
		// Tuple-decompose + range-decode by name: there is NO HeapTuple
		// range helper, so natts comes from Infomask2 at this site. The
		// unstyled (default) array style matches the full path below.
		natts := int(t.Header.Infomask2 & storage.HeapNattsMask)
		fullRow := make(Row, len(o.plan.Table.Columns))
		if _, err := DecodeRowRangeIntoMctxPGTupleStyled(fullRow, o.plan.Table.Columns, t.Data, t.Bitmap, natts, nil, array.DefaultOutputStyle(), 0, to, 0); err != nil {
			return nil, err
		}
		return o.projectHeapRow(fullRow), nil
	}
	fullRow, err := DecodeHeapTupleRow(o.plan.Table.Columns, t, nil)
	if err != nil {
		return nil, err
	}
	return o.projectHeapRow(fullRow), nil
}

// projectHeapRow picks the scan's output columns out of a decoded heap row,
// converting enum spellings to sort orders like the key path must.
func (o *indexOnlyScanOp) projectHeapRow(fullRow Row) Row {
	row := make(Row, len(o.plan.Covered))
	for i, j := range o.coveredHeapIdx {
		if j >= 0 && j < len(fullRow) {
			row[i] = fullRow[j]
		}
	}
	// Convert KindString enum values to KindEnum (sort order) for correct
	// comparison in Filter predicates. M0097-0022.
	for i, labels := range o.coveredEnum {
		if labels == nil || row[i].Kind != KindString {
			continue
		}
		if order, ok := labels[row[i].StringValue()]; ok {
			row[i] = NewEnumDatum(order, row[i].StringValue())
		}
	}
	return row
}

// ensureCoveredMaps resolves, once per scan, where each Covered column lives in
// the table's column list and which of them are enums (with their label ->
// sort-order table). review/260831 EO2-6/EO2-7.
func (o *indexOnlyScanOp) ensureCoveredMaps() {
	if o.coveredHeapIdx != nil {
		return
	}
	o.coveredHeapIdx = make([]int, len(o.plan.Covered))
	o.coveredEnum = make([]map[string]float64, len(o.plan.Covered))
	im, hasIM := o.ctx.Catalog.(*catalog.InMemory)
	for i, col := range o.plan.Covered {
		o.coveredHeapIdx[i] = -1
		for j, tc := range o.plan.Table.Columns {
			if tc.Name == col.Name {
				o.coveredHeapIdx[i] = j
				break
			}
		}
		if !hasIM {
			continue
		}
		if et, isEnum := im.LookupEnum(col.Type.Name); isEnum {
			labels := make(map[string]float64, len(et.Values))
			for _, ev := range et.Values {
				labels[ev.Label] = ev.SortOrder
			}
			o.coveredEnum[i] = labels
		}
	}
}

// decodeBTreeKeyToDatum inverts the B-tree key encoding for a single column
// back to an executor Datum.
func decodeBTreeKeyToDatum(key []byte, col catalog.Column) (Datum, error) {
	return decodeBTreeKeyToDatumStyled(key, col, array.DefaultOutputStyle())
}

// decodeBTreeKeyToDatumStyled is decodeBTreeKeyToDatum under an explicit array
// output style (M0119-0006).
func decodeBTreeKeyToDatumStyled(key []byte, col catalog.Column, st array.OutputStyle) (Datum, error) {
	typeName := col.Type.Name
	// Sibling of decodeIndexKeyColumn's array routing (same ordering rationale:
	// an array's Type.Name is its ELEMENT type name, so it must not reach any
	// scalar predicate). Strict on the width: a single-column key is the whole
	// key, so bytes trailing the array's end marker mean this is not the
	// encoding we think it is. M0119-0006.
	if col.Type.IsArray {
		d, n, err := decodeArrayBTreeKey(key, col, st)
		if err != nil {
			return NullDatum, err
		}
		if n != len(key) {
			return NullDatum, fmt.Errorf("btree: array key for column %q has %d trailing bytes", col.Name, len(key)-n)
		}
		return d, nil
	}
	// Sibling of decodeIndexKeyColumn's routing — both must invert
	// encodeScalarBTreeKey, or an int2/oid/bool/bytea/time key column decodes
	// one way in a single-column IOS and another way in a composite one.
	if d, _, handled, err := decodeScalarBTreeKey(key, typeName); handled {
		return d, err
	}
	switch {
	case isInt4Type(typeName):
		v, err := nbtree.DecodeInt4(key)
		if err != nil {
			return NullDatum, err
		}
		return Datum{Kind: KindInt, Int: int64(v)}, nil

	case isInt8Type(typeName):
		v, err := nbtree.DecodeInt8(key)
		if err != nil {
			return NullDatum, err
		}
		return Datum{Kind: KindInt, Int: v}, nil

	case isFloat8Type(typeName):
		v, err := nbtree.DecodeFloat8(key)
		if err != nil {
			return NullDatum, err
		}
		return floatTextDatum(PGFloatOut(v, 64)), nil

	case isNumericType(typeName):
		// Sibling of the multi-column branch in decodeIndexKeyColumn — both
		// must invert EncodeNumericKey, or a NUMERIC key column decodes one
		// way in a single-column IOS and another way in a composite one.
		// M0119-0006.
		m, scale, _, err := nbtree.DecodeNumericKey(key)
		if err != nil {
			return NullDatum, err
		}
		return numericDatumFromBig(m, scale), nil

	case isVarcharType(typeName), isCharType(typeName), isTextType(typeName), isNameType(typeName),
		typeName == "uuid":
		// uuid rides EncodeVarchar (its canonical lowercase-hex text compares as
		// uuid_cmp's memcmp does), and its sibling decodeIndexKeyColumn has
		// always listed it here. Without this arm uuid reached the `default:`
		// enum guess below, which reads the first 8 ASCII bytes as a float8 sort
		// order and NEVER errors: a single-column index-only scan over a uuid
		// column answered from the key returned an empty enum Datum instead of
		// the uuid. Latent today only because a uuid index takes the PG
		// tuple-image key path (pgIndexTupleKeys), which is exactly why the
		// blob sibling drifted. M0119-0006, Hard-won Rule #2.
		b, err := nbtree.DecodeVarchar(key)
		if err != nil {
			return NullDatum, err
		}
		return NewStringDatum(string(b)), nil

	case isTimestampType(typeName) || isTimestamptzType(typeName):
		// timestamp and timestamptz share the int64-micros key form. M0118-0001.
		v, err := nbtree.DecodeTimestamp(key)
		if err != nil {
			return NullDatum, err
		}
		// Sibling of decodeIndexKeyColumn's arm above — both must tag, or the
		// same column decodes one way in a single-column index-only scan and
		// another way in a composite one. M0119-0006 (41st slice).
		return newTimestampDatumFromPGMicros(v, isTimestamptzType(typeName)), nil

	case isDateType(typeName):
		// date is encoded as int4 days since the PG epoch. M0118-0001.
		v, err := nbtree.DecodeInt4(key)
		if err != nil {
			return NullDatum, err
		}
		d, ok := newDateDatumFromPGDays(v)
		if !ok {
			return NullDatum, fmt.Errorf("btree: date key %d out of range", v)
		}
		return d, nil

	default:
		// Unknown type: attempt float8 decode for user-defined enums. M0097-0022.
		if len(key) < 8 {
			return NullDatum, fmt.Errorf("index-only scan: unsupported key type %q for key decode", typeName)
		}
		f, err2 := nbtree.DecodeFloat8(key[:8])
		if err2 != nil {
			return NullDatum, fmt.Errorf("index-only scan: unsupported key type %q for key decode", typeName)
		}
		return NewEnumDatum(f, ""), nil
	}
}

// lookupKeys evaluates Keys[i] in declared order and concatenates the
// per-column B-tree encodings, mirroring indexScanOp.lookupKeys. Carries
// the M0054-0006 composite probe through IOS promotion (M0116-0003).
// Any NULL component short-circuits to ok=false — equality on NULL is
// unknown, so the probe correctly produces zero rows.
// The three probe helpers resolve their expressions against `o.outerSlot`, not
// against a nil row. They took `nil` before this operator could be an NLI inner,
// which was correct then and would be a SILENT wrong answer now: an inner's
// probe key references OUTER columns, and evaluating it against no row yields
// whatever the nil path produces rather than an error. Mirrors indexScanOp's
// helpers, which have always been slot-aware. A nil slot is the single-table
// case, where the planner guarantees these reduce to constants.
func (o *indexOnlyScanOp) lookupKeys() ([]byte, bool, error) {
	if len(o.plan.Keys) == 0 || len(o.plan.Keys) > len(o.plan.Index.Columns) {
		return nil, false, &ExecError{
			Code: "XX000", Pos: o.plan.Pos(),
			Message: fmt.Sprintf("indexOnlyScanOp.lookupKeys: planner supplied %d keys for index %q with %d columns",
				len(o.plan.Keys), o.plan.Index.Name, len(o.plan.Index.Columns)),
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

// lookupKey evaluates the equality probe key expression.
// Note: encodeBTreeKeyForColumn returns *ExecError (not error), so we
// must guard against the nil-pointer-in-interface issue explicitly.
func (o *indexOnlyScanOp) lookupKey() ([]byte, bool, error) {
	v, err := evalExprSlot(o.plan.Key, o.outerSlot, o.ctx)
	if err != nil {
		return nil, false, err
	}
	if v.IsNull() {
		return nil, false, nil
	}
	col, ok := o.probeForm.colAt(o.ctx, o.plan.Table, o.plan.Index, 0)
	if !ok {
		return nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(),
			Message: fmt.Sprintf("indexed column %q not found", o.plan.Index.Columns[0])}
	}
	if v, err = o.ctx.probeValue(col, v, o.plan.Key); err != nil || v.IsNull() {
		return nil, false, err
	}
	parts := []indexProbeKeyPart{{col: col, val: v, pos: o.plan.Key.Pos()}}
	k, encErr := o.probeForm.form(o.ctx, o.plan.Index, parts)
	if encErr != nil {
		return nil, false, encErr
	}
	// The SSI bucket tag is derived from the FINGERPRINT of the same parts, not
	// from `k` — see ssiHashProbeFingerprint.
	o.hashProbeFingerprint = ssiHashProbeFingerprint(o.plan.Index, parts)
	return k, true, nil
}

func (o *indexOnlyScanOp) lookupRangeBounds() (lo, hi []byte, ok bool, err error) {
	// M0148-0001c3a2: contradictory NullTest quals match nothing, as in
	// indexRangeBounds (sibling paths).
	if optimizer.NullTestsContradict(o.plan.LeadingNullTest, o.plan.ExtraNullTests) {
		return nil, nil, false, nil
	}
	col, found := o.probeForm.colAt(o.ctx, o.plan.Table, o.plan.Index, 0)
	if !found {
		return nil, nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(),
			Message: fmt.Sprintf("indexed column %q not found", o.plan.Index.Columns[0])}
	}
	// Value bounds → index-order bounds, as the index scan does
	// (indexScanOp.lookupRangeBounds): a DESC column of a tuple-format index
	// swaps the ends and their strictness.
	lowOp, highOp := o.plan.LowOp, o.plan.HighOp
	valueKey := func(e optimizer.Expr, op *parser.OpCode) ([]byte, bool, error) {
		v, boundOp, evalE := o.ctx.evalProbeBound(col, *op, e, o.outerSlot)
		*op = boundOp
		if evalE != nil {
			return nil, false, evalE
		}
		if v.IsNull() {
			return nil, false, nil
		}
		k, encE := o.ctx.indexProbeKey(o.plan.Index, []indexProbeKeyPart{{col: col, val: v, pos: e.Pos()}})
		if encE != nil {
			return nil, false, encE
		}
		return k, true, nil
	}
	var vLo, vHi []byte
	if o.plan.LowKey != nil {
		k, present, kerr := valueKey(o.plan.LowKey, &lowOp)
		if kerr != nil {
			return nil, nil, false, kerr
		}
		if !present {
			return nil, nil, false, nil
		}
		vLo = k
	}
	if o.plan.HighKey != nil {
		k, present, kerr := valueKey(o.plan.HighKey, &highOp)
		if kerr != nil {
			return nil, nil, false, kerr
		}
		if !present {
			return nil, nil, false, nil
		}
		vHi = k
	}
	loExcl, hiExcl := lowOp == parser.OpGt, highOp == parser.OpLt
	if rangeColumnReversed(o.ctx, o.plan.Index, 0) {
		vLo, vHi = vHi, vLo
		loExcl, hiExcl = hiExcl, loExcl
	}
	lo, hi = vLo, vHi
	// M0148-0001c3a: the NullTest index qual, exactly as indexRangeBounds
	// applies it for the plain index scan (sibling paths): IS NULL is the
	// NULL group (empty beside a value bound), IS NOT NULL the NULL stop.
	if o.plan.LeadingNullTest == optimizer.IndexNullTestIsNull {
		if o.plan.LowKey != nil || o.plan.HighKey != nil {
			return nil, nil, false, nil
		}
		k, _, stop, nerr := o.ctx.nullStopRangeBound(o.plan.Index, nil, col, 0)
		if nerr != nil {
			return nil, nil, false, nerr
		}
		if !stop {
			return nil, nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
				"index-only scan: IS NULL index qual on index %q, which stores no NULL-keyed entries", o.plan.Index.Name)}
		}
		o.rangeLoExcl, o.rangeHiExcl, o.rangeBoundsSet = false, false, true
		return k, o.ctx.compositeUpperBound(o.plan.Index, k), true, nil
	}
	notNullOnly := o.plan.LeadingNullTest == optimizer.IndexNullTestIsNotNull && vLo == nil && vHi == nil
	// Same open-end NULL stop as the index scan (nullStopRangeBound), and
	// only for a one-sided range — or an IS NOT NULL index qual: a
	// bound-less index-only scan is otherwise a full scan and keeps every
	// entry.
	if (vLo == nil) != (vHi == nil) || notNullOnly {
		k, atHigh, stop, nerr := o.ctx.nullStopRangeBound(o.plan.Index, nil, col, 0)
		if nerr != nil {
			return nil, nil, false, nerr
		}
		if stop {
			if atHigh && vHi == nil {
				hi, hiExcl = k, true
			} else if !atHigh && vLo == nil {
				lo, loExcl = k, true
			}
		}
	}
	o.rangeLoExcl, o.rangeHiExcl, o.rangeBoundsSet = loExcl, hiExcl, true
	return lo, hi, true, nil
}

// trailingSAOPQual is IndexOnlyScan.TrailingSAOP as a predicate over the
// scan's output row (M0148-0001c3a4 (i)): `col = ANY (elems)` AND each
// column qual. nil when the scan has none. The planner files the array only
// when its column is covered.
func (o *indexOnlyScanOp) trailingSAOPQual() (optimizer.Expr, error) {
	if rc := o.plan.RowCompare; rc != nil {
		// M0148-0001c3a12: the row comparison over the covered columns.
		out := o.plan.Output()
		bad := false
		pred, ok := optimizer.CloneExprReplacingColumnRefs(rc, func(cr *optimizer.ColumnRef) optimizer.Expr {
			for i, sc := range out {
				if sc.Name == cr.Name {
					return &optimizer.ColumnRef{Index: i, Name: cr.Name, Type: sc.Type}
				}
			}
			bad = true
			return nil
		})
		if !ok || bad {
			return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
				"indexOnlyScanOp: row comparison column not covered by index %q", o.plan.Index.Name)}
		}
		return pred, nil
	}
	ts := o.plan.TrailingSAOP
	if ts == nil {
		return nil, nil
	}
	if len(o.plan.Index.Columns) < 2 {
		return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
			"indexOnlyScanOp: trailing ScalarArrayOp on single-column index %q", o.plan.Index.Name)}
	}
	col := o.plan.Index.Columns[1]
	var ref *optimizer.ColumnRef
	for i, sc := range o.plan.Output() {
		if sc.Name == col {
			ref = &optimizer.ColumnRef{Index: i, Name: col, Type: sc.Type}
			break
		}
	}
	if ref == nil {
		return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf(
			"indexOnlyScanOp: trailing ScalarArrayOp column %q is not covered by index %q", col, o.plan.Index.Name)}
	}
	return trailingSAOPPred(ref, ts), nil
}
