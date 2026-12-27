package executor

import (
	"fmt"
	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/mmgr"
	"github.com/goopg/goopg/internal/utils/adt/array"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// ---------------------------------------------------------------------------
// bitmapProducer — the interface a bitmap-producing subtree must satisfy.
// The heap scan calls buildBitmap() once to get the filled TIDBitmap.
// ---------------------------------------------------------------------------

type bitmapProducer interface {
	buildBitmap(ctx *Context) (*TIDBitmap, error)
}

// bitmapOuterBinder is the half of `nliInner` a bitmap PRODUCER needs when the
// heap scan above it is a nested-loop inner: the probe key references outer
// columns, so the slot has to reach the node that encodes the key. BitmapAnd /
// BitmapOr forward it to their children; a producer that cannot be
// parameterised simply does not implement it, and the heap scan then binds
// nothing — which is the unparameterised case and needs no binding.
type bitmapOuterBinder interface {
	BindOuter(slot SlotView, outerWidth int)
}

// ---------------------------------------------------------------------------
// bitmapIndexScanOp — PG's BitmapIndexScan (nodeBitmapIndexscan.c).
// MultiExec-style: no Next(), only buildBitmap().
// ---------------------------------------------------------------------------

type bitmapIndexScanOp struct {
	plan *optimizer.BitmapIndexScan
	ctx  *Context

	heapRel storage.RelFileNode
	tree    *nbtree.BTree

	// scanRow is lazily allocated for evalExpr (needs a Row context).
	scanRow Row

	// outerSlot / outerWidth are bound by a nested-loop parent (BindOuter) when
	// the bitmap heap scan above this node is a parameterised inner. The probe
	// encoders resolve Key/Keys against the slot; nil is the unparameterised
	// case, where the planner guarantees those reduce to constants.
	outerSlot  SlotView
	outerWidth int
	probeForm  indexProbeForm // as in indexScanOp

	// rangeLoExcl / rangeHiExcl: the INDEX-ORDER exclusivity of a range
	// probe's bounds (M0146-0061), set by lookupBounds as indexRangeBounds
	// returns them (a DESC column swaps the plan's operators).
	rangeLoExcl, rangeHiExcl bool

	// lastTuples is the TID count of the last buildBitmap — PG's nTuples,
	// which EXPLAIN ANALYZE reports as the node's rows (M0122-0021).
	lastTuples int64

	searches *int64 // EXPLAIN ANALYZE's count of descents
}

func (o *bitmapIndexScanOp) setIndexSearchCounter(n *int64) { o.searches = n }

func (o *bitmapIndexScanOp) lastBitmapTuples() int64 { return o.lastTuples }

func newBitmapIndexScanOp(p *optimizer.BitmapIndexScan) *bitmapIndexScanOp {
	return &bitmapIndexScanOp{plan: p}
}

func (o *bitmapIndexScanOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *bitmapIndexScanOp) Open(ctx *Context) error {
	if ctx.Pool == nil || ctx.Catalog == nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "BitmapIndexScan requires storage handles in Context"}
	}
	o.ctx = ctx
	o.heapRel = ctx.Catalog.RelFileNode(o.plan.Table)

	// Acquire relation locks (mirrors indexScanOp.openPrep).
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
	if err := ctx.acquireScanIndexReadLocksTxn(o.plan.Table); err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
			ee.Pos = o.plan.Pos()
		}
		return err
	}

	// Open the B-tree index.
	idxRel := ctx.Catalog.IndexRelFileNode(o.plan.Index)
	tree, err := openIndexBTree(ctx, o.plan.Index, idxRel)
	if err != nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
	}
	o.tree = tree
	tree.CountSearches(o.searches)
	return nil
}

// BindOuter records the slot a nested-loop parent binds before each rescan; the
// probe encoders resolve Key/Keys against it. See bitmapOuterBinder.
func (o *bitmapIndexScanOp) BindOuter(slot SlotView, outerWidth int) {
	o.outerSlot = slot
	o.outerWidth = outerWidth
}

func (o *bitmapIndexScanOp) Close() error {
	o.tree = nil
	o.ctx = nil
	if o.scanRow != nil {
		releaseRow(o.scanRow)
		o.scanRow = nil
	}
	return nil
}

// Next panics — a BitmapIndexScan is never executed via the pull model.
func (o *bitmapIndexScanOp) Next() (TupleSlot, error) {
	panic("BitmapIndexScan does not support ExecProcNode call")
}

// buildBitmap runs the index scan and returns a filled TIDBitmap.
func (o *bitmapIndexScanOp) buildBitmap(ctx *Context) (*TIDBitmap, error) {
	if o.tree == nil {
		if err := o.Open(ctx); err != nil {
			return nil, err
		}
	}
	// tbm is sized by work_mem.
	maxEntries := tbmCalculateMaxEntries(o.ctx.WorkMem)
	tbm := &TIDBitmap{maxEntries: maxEntries}
	o.lastTuples = 0

	// Determine whether recheck is needed (prefix scan on composite index).
	recheck := o.needsRecheck()

	// M0148-0001c3a2: a ScalarArrayOp qual probes once per array element
	// into the one bitmap — the union the index's array keys give PG.
	if len(o.plan.SAOPKeys) > 0 {
		if err := o.buildSAOPBitmap(tbm, recheck); err != nil {
			return nil, err
		}
		tbmLossify(tbm)
		return tbm, nil
	}

	// M0148-0001c3a4 (j): a skip scan's range on Columns[SkipPrefix] — the
	// whole index, each entry's key column checked against the bounds.
	if o.plan.SkipPrefix > 0 {
		c, err := newIndexColumnCheck(o.ctx, o.plan.Table, o.plan.Index, o.plan.SkipPrefix, func(ref *optimizer.ColumnRef) optimizer.Expr {
			return skipRangePred(ref, o.plan.LowKey, o.plan.HighKey, o.plan.LowOp, o.plan.HighOp)
		})
		if err != nil {
			return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		if tbm.entries == nil {
			tbm.entries = make(map[storage.BlockNumber]*pageEntry)
		}
		var checkErr error
		scanFn := func(key []byte, ptr storage.ItemPointer, _ nbtree.ScanPos) (bool, error) {
			ok, err := c.admits(key)
			if err != nil {
				checkErr = err
				return false, err
			}
			if ok {
				tbm.addOne(ptr.Block, ptr.Offset, false)
				o.lastTuples++
			}
			return true, nil
		}
		if err := o.tree.RangeScanWithPos(nil, nil, false, false, scanFn); err != nil {
			if checkErr != nil {
				return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: checkErr.Error()}
			}
			return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		tbmLossify(tbm)
		return tbm, nil
	}

	// Compute the lo/hi key bounds (same logic as indexScanOp.Rescan).
	loBytes, hiBytes, nullKey, err := o.lookupBounds()
	if err != nil {
		return nil, err
	}
	// R49 Slice B: a NULL probe key matches nothing (PG btree semantics;
	// the sibling index arm returns ok=false). Return the TBM empty — still
	// work_mem-sized, so tbmLossify sees a well-formed bitmap. Without this,
	// (nil, nil) bounds would run an open-ended full scan per NULL outer row.
	if nullKey {
		return tbm, nil
	}

	// Scan the B-tree and feed TIDs into the bitmap.
	//
	// review/260831 EO1-7: this used to wrap each TID in a one-element slice
	// and call tbmAddTuples, allocating once per index entry — a bitmap index
	// scan over a million matching rows allocated a million single-element
	// slices to throw away. addOne is what tbmAddTuples loops over anyway; the
	// two things it does before that loop (create the entry map, remember that
	// recheck was requested) are done here instead, and recheckAny is still
	// only set when a tuple is actually added, as it was.
	if tbm.entries == nil {
		tbm.entries = make(map[storage.BlockNumber]*pageEntry)
	}
	// M0148-0001c3a12: a row comparison's bound is lossy; each entry is
	// checked against the comparison itself.
	var rowCheck *trailingKeyCheck
	if o.plan.RowCompare != nil {
		c, err := newIndexRowCheck(o.ctx, o.plan.Table, o.plan.Index, o.plan.RowCompare)
		if err != nil {
			return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
		rowCheck = c
	}
	var checkErr error
	scanFn := func(key []byte, ptr storage.ItemPointer, _ nbtree.ScanPos) (bool, error) {
		if rowCheck != nil {
			ok, err := rowCheck.admits(key)
			if err != nil {
				checkErr = err
				return false, err
			}
			if !ok {
				return true, nil
			}
		}
		if recheck {
			tbm.recheckAny = true
		}
		tbm.addOne(ptr.Block, ptr.Offset, recheck)
		o.lastTuples++
		return true, nil
	}
	if err := o.tree.RangeScanWithPos(loBytes, hiBytes, o.rangeLoExcl, o.rangeHiExcl, scanFn); err != nil {
		if checkErr != nil {
			return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: checkErr.Error()}
		}
		return nil, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
	}

	// Lossify if over budget.
	tbmLossify(tbm)
	return tbm, nil
}

// buildSAOPBitmap fills tbm with the TIDs of every entry matching the
// equality Keys followed by one of the SAOPKeys elements on the next index
// column. A NULL element matches nothing under `=` and is skipped (a NULL
// prefix key, nothing at all); a repeated element is probed once, as
// _bt_preprocess_array_keys deduplicates the array.
func (o *bitmapIndexScanOp) buildSAOPBitmap(tbm *TIDBitmap, recheck bool) error {
	if len(o.plan.Keys) >= len(o.plan.Index.Columns) {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "bitmap ScalarArrayOp qual past the index's last column"}
	}
	// M0148-0001c3a4: the same per-element windows as the index scans'
	// (saopWindows: the equality Keys as the prefix, elements sorted and
	// de-duplicated, an inequality array reduced to its extreme element),
	// so the three ScalarArrayOp probes cannot disagree.
	windows, err := o.ctx.saopWindows(saopProbeSpec{
		table: o.plan.Table, index: o.plan.Index, prefix: o.plan.Keys, elems: o.plan.SAOPKeys,
		pos: o.plan.Pos(), op: o.plan.SAOPOp, colQuals: o.plan.SAOPColQuals, tail: o.plan.SAOPTail,
		low: o.plan.LowKey, high: o.plan.HighKey, lowOp: o.plan.LowOp, highOp: o.plan.HighOp,
	}, o.tree, o.outerSlot)
	if err != nil {
		return err
	}
	if tbm.entries == nil {
		tbm.entries = make(map[storage.BlockNumber]*pageEntry)
	}
	scanFn := func(_ []byte, ptr storage.ItemPointer, _ nbtree.ScanPos) (bool, error) {
		if recheck {
			tbm.recheckAny = true
		}
		tbm.addOne(ptr.Block, ptr.Offset, recheck)
		o.lastTuples++
		return true, nil
	}
	var cur nbtree.ScanCursor
	for _, w := range windows {
		if err := o.tree.ScanWindow(&cur, w.lo, w.hi, w.loExcl, w.hiExcl, nil, scanFn); err != nil {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: err.Error()}
		}
	}
	return nil
}

// needsRecheck returns true when the index scan uses only a prefix of a
// composite index key — the remaining key columns' conditions must be
// rechecked against the heap tuple.
func (o *bitmapIndexScanOp) needsRecheck() bool {
	if len(o.plan.Index.Columns) == 0 {
		return false
	}
	if len(o.plan.SAOPKeys) > 0 {
		return len(o.plan.Keys)+1+len(o.plan.SAOPTail) < len(o.plan.Index.Columns)
	}
	// M0148-0001c3a4 (j): the skip scan checks every entry exactly.
	if o.plan.SkipPrefix > 0 {
		return false
	}
	// Key covers the first N columns; if there are more index columns,
	// the trailing conditions need recheck.
	if len(o.plan.Keys) > 0 {
		return len(o.plan.Keys) < len(o.plan.Index.Columns)
	}
	// Single-column equality (or a leading-column range, M0146-0061) on a
	// composite index — recheck needed if there are more columns beyond
	// the leading one.
	if (o.plan.Key != nil || o.plan.LowKey != nil || o.plan.HighKey != nil) && len(o.plan.Index.Columns) > 1 {
		return true
	}
	return false
}

// lookupBounds computes the lo/hi key bytes for the index scan. nullKey
// reports a NULL probe key, which matches nothing — kept distinct from the
// key-less full scan (lo=hi=nil, nullKey=false) so buildBitmap can return an
// empty TBM instead of scanning everything per NULL outer row.
func (o *bitmapIndexScanOp) lookupBounds() (loBytes, hiBytes []byte, nullKey bool, err error) {
	p := o.plan
	if p.Key == nil && len(p.Keys) == 0 && p.LowKey == nil && p.HighKey == nil &&
		p.LeadingNullTest == optimizer.IndexNullTestNone && p.Index.Columns[0] == "" {
		return nil, nil, false, nil // a partial index read for its predicate; its key is an expression
	}
	col, found := o.probeForm.colAt(o.ctx, o.plan.Table, o.plan.Index, 0)
	if !found {
		return nil, nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "column not found for index key"}
	}

	// Ensure scanRow is allocated for evalExpr.
	if o.scanRow == nil {
		o.scanRow = acquireRow(len(o.plan.Table.Columns))
	}

	o.rangeLoExcl, o.rangeHiExcl = false, false
	// M0148-0001c3a1: a NullTest index qual — behind the equality Keys or on
	// the leading column beside the bounds — probes through the same bound
	// computation as the plain index scan (the Keys are its prefix).
	if o.plan.LeadingNullTest != optimizer.IndexNullTestNone {
		lo, hi, loExcl, hiExcl, ok, rerr := o.ctx.indexRangeBounds(indexRangeSpec{
			table: o.plan.Table, index: o.plan.Index, prefix: o.plan.Keys,
			low: o.plan.LowKey, high: o.plan.HighKey, lowOp: o.plan.LowOp, highOp: o.plan.HighOp,
			nullTest: o.plan.LeadingNullTest, extraNullTests: o.plan.ExtraNullTests,
			pos: o.plan.Pos(),
		}, o.outerSlot)
		if rerr != nil {
			return nil, nil, false, rerr
		}
		if !ok {
			return nil, nil, true, nil
		}
		o.rangeLoExcl, o.rangeHiExcl = loExcl, hiExcl
		return lo, hi, false, nil
	}
	if o.plan.LowKey != nil || o.plan.HighKey != nil {
		// M0146-0061: a leading-column range probe, bounded exactly as the
		// plain index scan bounds it (DESC swap, strictness, the NULL-keyed
		// entries an open end must not run into).
		// M0148-0001c3a2: behind the equality Keys when there are any.
		lo, hi, loExcl, hiExcl, ok, rerr := o.ctx.indexRangeBounds(indexRangeSpec{
			table: o.plan.Table, index: o.plan.Index, prefix: o.plan.Keys,
			low: o.plan.LowKey, high: o.plan.HighKey, lowOp: o.plan.LowOp, highOp: o.plan.HighOp,
			pos: o.plan.Pos(),
		}, o.outerSlot)
		if rerr != nil {
			return nil, nil, false, rerr
		}
		if !ok {
			// A NULL bound: `col op NULL` matches nothing.
			return nil, nil, true, nil
		}
		o.rangeLoExcl, o.rangeHiExcl = loExcl, hiExcl
		return lo, hi, false, nil
	}
	if len(o.plan.Keys) > 0 {
		// Multi-column equality: encode all keys.
		return o.lookupKeys(col)
	}
	if o.plan.Key != nil {
		// Single-column equality.
		return o.lookupKey(col)
	}
	// No scan key means scan all. loBytes=nil, hiBytes=nil.
	return nil, nil, false, nil
}

// lookupKey encodes a single-column equality key.
func (o *bitmapIndexScanOp) lookupKey(col *catalog.Column) (lo, hi []byte, nullKey bool, err error) {
	val, _, evalErr := o.ctx.evalProbeBound(col, parser.OpEq, o.plan.Key, o.outerSlot)
	if evalErr != nil {
		return nil, nil, false, evalErr
	}
	if val.IsNull() {
		return nil, nil, true, nil // empty probe
	}
	key, encErr := o.probeForm.form(o.ctx, o.plan.Index, []indexProbeKeyPart{{col: col, val: val, pos: o.plan.Pos()}})
	if encErr != nil {
		return nil, nil, false, encErr
	}
	lo = key
	hi = key
	if len(o.plan.Index.Columns) > 1 {
		hi = o.ctx.compositeUpperBound(o.plan.Index, key)
	}
	return lo, hi, false, nil
}

// lookupKeys encodes multi-column equality keys.
func (o *bitmapIndexScanOp) lookupKeys(firstCol *catalog.Column) (lo, hi []byte, nullKey bool, err error) {
	// Encode each leading column in order.
	parts := make([]indexProbeKeyPart, 0, len(o.plan.Keys))
	for i, keyExpr := range o.plan.Keys {
		keyCol, found := o.probeForm.colAt(o.ctx, o.plan.Table, o.plan.Index, i)
		if !found {
			return nil, nil, false, &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "column not found for index key"}
		}
		val, _, evalErr := o.ctx.evalProbeBound(keyCol, parser.OpEq, keyExpr, o.outerSlot)
		if evalErr != nil {
			return nil, nil, false, evalErr
		}
		if val.IsNull() {
			return nil, nil, true, nil // empty probe
		}
		parts = append(parts, indexProbeKeyPart{col: keyCol, val: val, pos: o.plan.Pos()})
	}
	keyBytes, encErr := o.probeForm.form(o.ctx, o.plan.Index, parts)
	if encErr != nil {
		return nil, nil, false, encErr
	}
	_ = firstCol // unified interface; first column is looked up per-key in the loop
	return keyBytes, keyBytes, false, nil
}

// ---------------------------------------------------------------------------
// bitmapHeapScanOp — PG's BitmapHeapScan (nodeBitmapHeapscan.c).
// Standard pull-model operator that iterates the TIDBitmap and fetches
// heap tuples in physical order.
// ---------------------------------------------------------------------------

type bitmapHeapScanOp struct {
	// cond is plan.Cond compiled for the per-row filter (C43).
	cond compiledCond

	// scope is the EXPLAIN ANALYZE instrumenter live at this op's own Build
	// (instrumentScopeCarrier). The bitmap-producing subtree builds in
	// openPrep, long after that Build returned, and is instrumented in it
	// so Bitmap Index Scan / BitmapAnd / BitmapOr report actuals as PG's do
	// (M0122-0021). nil outside EXPLAIN ANALYZE.
	scope *instrumenter
	// filterRemoved: the tuples Cond rejected (see indexScanOp's).
	filterRemoved *int64

	// borrowRows is set at Build when every operator up to a borrowing root
	// consumes each row before the next Next() and keeps nothing of it
	// (markScanBorrowChain): emitRow then yields scanRow instead of a clone
	// (M0122-0012 C21).
	borrowRows bool
	// colInfo is the per-column decode memo; see Open.
	colInfo []colTypeInfo
	plan *optimizer.BitmapHeapScan
	ctx  *Context
	tbl  *catalog.Table
	rel  storage.RelFileNode

	// Cached outer bitmap producer.
	outer       Operator
	outerBitmap bitmapProducer

	// R49 Slice B: NLI-probe recheck state. BindOuter retains the bound outer
	// slot and builds recheckSlot, a VirtualSlot over [outerMS, innerMS] in
	// merged outer++inner coordinates — the same shape as the NLI driver's
	// virtualOut — so evalBitmapQual can evaluate a BitmapQual carrying outer
	// refs. innerMS.row is refreshed to o.scanRow per tuple at the top of
	// evalBitmapQual. Nil unless bound (standalone bitmaps never receive
	// BindOuter and keep the legacy inner-row eval). recheckErr carries a
	// BindOuter-time width-assumption failure to evalBitmapQual, since
	// BindOuter has no error return.
	outerSlot   SlotView
	outerWidth  int
	innerMS     *MaterializedSlot
	recheckSlot *VirtualSlot
	recheckErr  error

	// TIDBitmap iterator state.
	tbm  *TIDBitmap
	iter *tbmIterator

	// The page of the scan: its visible tuples that the bitmap names (preparePage),
	// and the next one of them.
	pinned    *storage.Slot
	pageBuf   storage.Page
	pageBlock storage.BlockNumber
	vis       []visibleTuple
	visAt     int
	offsets   []uint16 // of the bitmap's entry for the page
	pageTuple storage.HeapTuple
	// recheck: BitmapQual decides for each tuple of the page.
	recheck bool
	// snap and cmdID are the snapshot of the scan (see seqScanOp).
	snap  transam.Snapshot
	cmdID storage.CommandId

	// scanRow is reused per Next() — zero allocation per tuple.
	scanRow Row
	// deformBound is the EX1-02b exclusive deform width: the heap-fetch
	// path deforms columns [0, deformBound) instead of the full row,
	// because the Build-time walk proved no consumer reads past it
	// (BitmapQual recheck refs + Cond refs folded first, then unioned
	// with the parent walk — either declining re-widens the whole
	// bound). Stamped by both Build paths; 0 means unset and behaves as
	// full width. scanRow stays full-width — only the deform window
	// narrows, so a bound equal to the column count takes the exact
	// pre-EX1-02b path.
	deformBound int
	enumTypes   []*catalog.EnumType // see indexScanOp
	// mctx is the per-page byte arena for varlena payloads.
	mctx *mmgr.Context
	// slot is the embedded MaterializedSlot reused every Next().
	slot MaterializedSlot
	// cols maps column index → catalog.Column for decode.
	cols []catalog.Column

	// arrayStyle / arrayStyleLive mirror seqScanOp's: the session
	// DateStyle/TimeZone an array element's output function needs, resolved
	// once in Open and only for a relation that has an array column. The two
	// scans are siblings — a bitmap heap scan and a seq scan of the same array
	// column must print the same text. M0119-0006.
	arrayStyle     array.OutputStyle
	arrayStyleLive bool

	// Stats.
	exactPages int64
	lossyPages int64
	// statExact / statLossy are the node's EXPLAIN ANALYZE page counters
	// (heapBlocksCounter), bumped beside exactPages / lossyPages; nil
	// outside ANALYZE (M0122-0021).
	statExact, statLossy *int64
	// recheckRemoved: the tuples the BitmapQual recheck rejected
	// (recheckRemoveCounter); nil outside ANALYZE (M0122-0021).
	recheckRemoved *int64

	// pbm, when non-nil, makes this a PARALLEL bitmap scan: pages are claimed
	// from a shared atomic allocator instead of iterating locally, so N
	// workers partition the bitmap's sorted block list. The bitmap itself is
	// built once by the leader before fan-out. (S5.6)
	pbm *parallelBitmapState

	// ownBitmap flags that this operator built the bitmap itself and must
	// release it at Close. false when the bitmap is shared (pbm != nil).
	ownBitmap bool
}

func newBitmapHeapScanOp(p *optimizer.BitmapHeapScan) *bitmapHeapScanOp {
	return &bitmapHeapScanOp{plan: p}
}

func (o *bitmapHeapScanOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *bitmapHeapScanOp) setInstrumentScope(s *instrumenter) { o.scope = s }

// setFilterRemoveCounter implements filterRemoveCounter (see indexScanOp's).
func (o *bitmapHeapScanOp) setFilterRemoveCounter(p *int64) { o.filterRemoved = p }

// setRecheckRemoveCounter implements recheckRemoveCounter.
func (o *bitmapHeapScanOp) setRecheckRemoveCounter(p *int64) { o.recheckRemoved = p }

// setHeapBlocksCounters implements heapBlocksCounter.
func (o *bitmapHeapScanOp) setHeapBlocksCounters(exact, lossy *int64) {
	o.statExact, o.statLossy = exact, lossy
}

// countPage records one heap page fetched from an exact or a lossy bitmap
// entry — PG counts every page BitmapHeapScanNextBlock reads
// (heapam_handler.c), visible tuples or not.
func (o *bitmapHeapScanOp) countPage(lossy bool) {
	if lossy {
		o.lossyPages++
		if o.statLossy != nil {
			*o.statLossy++
		}
		return
	}
	o.exactPages++
	if o.statExact != nil {
		*o.statExact++
	}
}

// Open is the single-scan entry point: one-time setup, then let Next build the
// bitmap lazily. A nested-loop parent instead calls openPrep once and Rescan per
// outer row — see Rescan for what each probe must discard.
func (o *bitmapHeapScanOp) Open(ctx *Context) error {
	return o.openPrep(ctx)
}

// BindOuter forwards the parent's slot to the bitmap PRODUCER, which is where
// the probe key is encoded. A producer that cannot be parameterised does not
// implement bitmapOuterBinder and simply receives nothing.
func (o *bitmapHeapScanOp) BindOuter(slot SlotView, outerWidth int) {
	o.outerSlot = slot
	o.outerWidth = outerWidth
	o.recheckSlot = nil
	o.recheckErr = nil
	// R49 Slice B: build the combined recheck slot when an outer row is
	// bound. The driver passes its persistent *MaterializedSlot (a TupleSlot);
	// anything else cannot source a VirtualSlot, so the legacy path stays.
	if ts, ok := slot.(TupleSlot); ok && ts != nil && outerWidth > 0 {
		innerOut := o.plan.Output()
		innerW := len(innerOut)
		// Width assumption (SLICE-B.md review note 2): the heap's Output is
		// the full leaf schema, so merged-coord inner refs alias table
		// ordinals 1:1 and scanRow (length len(tbl.Columns)) is
		// dimension-compatible. A projection pushdown between table and heap
		// Output would silently break this — fail named, not wrong.
		// innerW may exceed the table width when wireRowMarkCtidColumns
		// appended resjunk ctid columns (M0128-P6.1): they trail the table
		// columns, so merged-coord refs still alias table ordinals 1:1 and
		// innerMS (refreshed with table-width scanRow) stays valid.
		if o.tbl != nil && innerW < len(o.tbl.Columns) {
			o.recheckErr = &ExecError{Code: "XX000", Pos: o.plan.Pos(),
				Message: fmt.Sprintf("BitmapHeapScan NLI recheck: inner Output width %d != table %q width %d; merged-coord BitmapQual refs would mis-resolve",
					innerW, o.tbl.Name, len(o.tbl.Columns))}
		} else {
			if o.innerMS == nil {
				o.innerMS = SlotFromRow(innerOut, nil)
			}
			cols := make([]virtualCol, 0, outerWidth+innerW)
			for i := 0; i < outerWidth; i++ {
				cols = append(cols, virtualCol{sourceIdx: 0, sourceCol: int16(i)})
			}
			for i := 0; i < innerW; i++ {
				cols = append(cols, virtualCol{sourceIdx: 1, sourceCol: int16(i)})
			}
			// Nil schema: recheck eval addresses columns by index only
			// (evalExprSlot's ColumnRef fast path bounds-checks Width());
			// the heap op does not know the join's merged schema.
			o.recheckSlot = NewVirtualSlot(nil, []TupleSlot{ts, o.innerMS}, cols)
		}
	}
	if b, ok := o.outerBitmap.(bitmapOuterBinder); ok {
		b.BindOuter(slot, outerWidth)
	}
}

// Rescan discards the previous probe's bitmap and page state so the next Next()
// rebuilds from the newly bound outer row.
//
// `tbm` is the one that matters: Next builds it lazily on `o.tbm == nil`, so
// leaving it set would silently reuse the PREVIOUS outer row's TID set — every
// probe after the first returning the first probe's rows, which is a wrong
// answer and not a slow one. The pinned page must be released rather than
// dropped, or the buffer leaks one pin per outer row.
func (o *bitmapHeapScanOp) Rescan(outerSlot SlotView, outerWidth int) error {
	o.BindOuter(outerSlot, outerWidth)
	o.releasePinned()
	o.tbm = nil
	o.iter = nil
	o.ownBitmap = false
	o.snap, o.cmdID = o.ctx.Snap, o.ctx.CmdID
	return nil
}

func (o *bitmapHeapScanOp) openPrep(ctx *Context) error {
	if ctx.Pool == nil || ctx.Catalog == nil {
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "BitmapHeapScan requires storage handles in Context"}
	}
	o.ctx = ctx
	o.snap, o.cmdID = ctx.Snap, ctx.CmdID
	o.tbl = o.plan.Table
	if o.tbl != nil && !ctx.permsChecked && !dmlPrivilegePermittedAs(ctx, o.tbl, "SELECT", selectPrivilegeCheckRole(ctx, o.plan.PrivilegeCheckRoleSet, o.plan.PrivilegeCheckRole)) {
		return &ExecError{Code: "42501", Pos: o.plan.Pos(), Message: fmt.Sprintf("permission denied for table %s", o.tbl.Name)}
	}
	if err := refuseForeignHeap(ctx, o.tbl); err != nil {
		return err
	}
	o.rel = ctx.Catalog.RelFileNode(o.plan.Table)

	// Resolve columns for decode.
	o.cols = make([]catalog.Column, len(o.tbl.Columns))
	for i, c := range o.tbl.Columns {
		col, found := ctx.Catalog.LookupColumn(o.tbl, c.Name)
		if !found {
			o.cols[i] = c
		} else {
			o.cols[i] = *col
		}
	}
	// Per-column decode memo, resolved from the slice decodeScanRow walks.
	// This operator previously decoded through the public entry points,
	// which hardcode info = nil -- 39.18 s of TPC-DS's 272.72 s reached
	// decodeRowRangeInfo that way and re-derived every value's type facts
	// from a string. seqScanOp already threaded its memo; this is the same
	// divergence. See decodeRowIntoInfo for the positional precondition.
	o.colInfo = resolveColTypeInfo(o.cols)
	o.enumTypes, _ = resolveEnumColumns(ctx.Catalog, o.cols)
	o.arrayStyleLive = colsHaveArray(o.cols)
	if o.arrayStyleLive {
		o.arrayStyle = arrayOutputStyle(ctx)
	}

	// Create mctx for per-page byte arena.
	if ctx.Mctx != nil {
		o.mctx = mmgr.Acquire(ctx.Mctx, mmgr.KindExpr)
	}

	// SSI phantom coverage (M-NIGHTLY ReadWriteUnique4): PG's bitmap index
	// scan predicate-locks every index leaf page it visits (btgetbitmap ->
	// _bt_first/_bt_readpage PredicateLockPage), so a concurrent insert of a
	// key in the scanned range conflicts in. goopg keeps no btree-page SIREAD
	// locks; like indexScanOp's gap lock it takes the relation grain instead.
	// Without this a SERIALIZABLE read through a bitmap plan held no predicate
	// lock at all.
	if o.tbl == nil || (!o.tbl.Temp && !o.tbl.IsMatView) {
		ssiRecordRelationRead(ctx, o.rel)
	}

	// S5.6: when a parallel bitmap state is attached, the bitmap was already
	// built by the leader and published there. Workers skip building the outer
	// tree entirely — they claim pages from the shared allocator.
	if o.pbm != nil {
		return nil
	}

	// Build the outer operator (a BitmapIndexScan or BitmapAnd/BitmapOr tree).
	outerOp, err := buildNode(o.plan.Outer, deformBoundFull, o.scope)
	if err != nil {
		return err
	}
	if err := outerOp.Open(ctx); err != nil {
		outerOp.Close()
		return err
	}
	o.outer = outerOp
	var ok bool
	o.outerBitmap, ok = outerOp.(bitmapProducer)
	if !ok {
		outerOp.Close()
		return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: fmt.Sprintf("BitmapHeapScan outer is a %T, which is not a bitmap producer", o.plan.Outer)}
	}
	return nil
}

func (o *bitmapHeapScanOp) Close() error {
	o.releasePinned()
	if o.outer != nil {
		o.outer.Close()
		o.outer = nil
	}
	if o.mctx != nil {
		o.mctx.Release()
		o.mctx = nil
	}
	if o.scanRow != nil {
		// EX1-02b: scrub tail poison so a poisoned buffer never leaks into
		// a later flag-off scan. The buffer is kept for the next Open, as
		// indexScanOp.Close keeps its own (M0122-0012 slice 36): a nested
		// loop's inner re-opens it for every outer row.
		scrubDeformPoison(o.scanRow)
	}
	o.outerBitmap = nil
	o.tbm = nil
	o.iter = nil
	o.ctx = nil
	return nil
}

// releasePinned leaves the current page, if any.
func (o *bitmapHeapScanOp) releasePinned() {
	o.vis, o.visAt = o.vis[:0], 0
	if o.pinned != nil {
		o.ctx.Pool.Unpin(o.pinned)
		o.pinned = nil
		o.pageBuf = nil
	}
}

// Next returns the next tuple that the bitmap names.
func (o *bitmapHeapScanOp) Next() (TupleSlot, error) {
	for {
		for o.visAt < len(o.vis) {
			v := &o.vis[o.visAt]
			o.visAt++
			if slot, err := o.finishTuple(v); err != nil || slot != nil {
				return slot, err
			}
		}
		if more, err := o.nextPage(); err != nil {
			return nil, err
		} else if !more {
			o.releasePinned()
			return nil, EOF
		}
	}
}

// nextPage is BitmapHeapScanNextBlock: it goes to the next page of the bitmap, or of
// the bitmap that the participants of a parallel scan share. It reports false after
// the last one.
func (o *bitmapHeapScanOp) nextPage() (bool, error) {
	if o.ctx.Ctx != nil {
		if err := o.ctx.Ctx.Err(); err != nil {
			return false, statementCanceled(err)
		}
	}
	var page BitmapPageResult
	if o.pbm != nil {
		block, entry, ok := o.pbm.nextPage()
		if !ok {
			return false, nil
		}
		page = BitmapPageResult{Block: block, Lossy: entry.isLossy, Recheck: entry.recheck, internalPage: entry}
	} else {
		if o.tbm == nil {
			tbm, err := o.outerBitmap.buildBitmap(o.ctx)
			if err != nil {
				return false, err
			}
			o.tbm = tbm
			o.iter = tbmBeginIterate(tbm)
			o.ownBitmap = true
		}
		if !o.iter.nextPage(&page) {
			return false, nil
		}
	}
	o.releasePinned()
	slot, err := o.ctx.Pool.Pin(storage.BufferTag{Rel: o.rel, Block: page.Block})
	if err != nil {
		return false, err
	}
	pruneHeapPageOnAccess(o.ctx, slot, o.tbl, o.rel, page.Block)
	o.pinned, o.pageBuf, o.pageBlock = slot, slot.Page(), page.Block
	o.countPage(page.Lossy)
	if o.mctx != nil {
		o.mctx.Reset()
	}
	o.recheck = page.Lossy || page.Recheck
	return true, o.preparePage(&page)
}

// finishTuple decodes a tuple and decides whether the scan returns it; if not, the
// slot is nil.
func (o *bitmapHeapScanOp) finishTuple(v *visibleTuple) (TupleSlot, error) {
	if o.scanRow == nil || len(o.scanRow) != len(o.tbl.Columns) {
		o.scanRow = acquireRow(len(o.tbl.Columns))
	}
	data, bitmap := v.body(o.pageBuf)
	if err := o.decodeScanRow(data, bitmap, int(v.natts)); err != nil {
		return nil, unreadableTuple(o.rel, storage.ItemPointer{Block: o.pageBlock, Offset: v.slot}, err)
	}
	bound := len(o.cols)
	if o.deformBound > 0 {
		bound = min(bound, o.deformBound)
	}
	applyEnumColumns(o.scanRow[:bound], o.enumTypes)
	if needsDetoastPrefix(o.scanRow, bound) {
		full, err := DetoastRowBound(o.ctx, o.rel, o.cols, o.scanRow, bound)
		if err != nil {
			return nil, err
		}
		copy(o.scanRow, full)
	}
	if o.recheck && len(o.plan.BitmapQual) > 0 {
		passed, err := o.evalBitmapQual()
		if err != nil {
			return nil, err
		}
		if !passed {
			if o.recheckRemoved != nil {
				*o.recheckRemoved++
			}
			return nil, nil
		}
	}
	// PG's `Filter:` on a Bitmap Heap Scan: the relation's local quals,
	// evaluated on EVERY tuple — unlike BitmapQual above, which is the recheck
	// list and fires only on a lossy entry. Set only on an NLI inner, where the
	// quals cannot live in a *Filter above (plan.go, BitmapHeapScan.Cond).
	if o.plan.Cond != nil {
		d, err := o.cond.eval(o.plan.Cond, o.scanRow, o.ctx)
		if err != nil {
			return nil, err
		}
		if d.IsNull() || d.Kind != KindBool || !d.BoolValue() {
			if o.filterRemoved != nil {
				*o.filterRemoved++
			}
			return nil, nil
		}
	}
	return o.emitRow(o.pageBlock, v.slot), nil
}

// emitRow builds the output slot for a fetched tuple at (block, offset), the
// place of the version itself and not of its HOT chain's root.
// Two stampings make the op a full sibling of seqScanOp/indexScanOp for
// rowmark (FOR UPDATE) TID surfacing:
//
//  1. resjunk ctid (M0128-P6.1): when wireRowMarkCtidColumns extended the
//     scan's schema past the table's own columns, the trailing slots carry
//     this tuple's TID (scanCtidDatum) so it rides the
//     row through the plan tree to lockRowsOp's CtidResno read.
//  2. slot side-channel: hasCTID/ctidBlock/ctidOff on the emitted slot —
//     the same stamp seqScanOp applies (M0097-0038), consumed by
//     nextLocked's ms.hasCTID fallback for shapes the column path
//     cannot cover (self-joins skip injection).
func (o *bitmapHeapScanOp) emitRow(block storage.BlockNumber, offset uint16) TupleSlot {
	// A parent that consumes each row before its next Next() and keeps
	// nothing of it (borrowRows, markScanBorrowChain) takes scanRow itself —
	// PG stores the buffer tuple in the scan slot (ExecStoreBufferHeapTuple).
	// The row slice is reused and its arena-backed values live until the
	// arena resets at the next page, both inside a later Next(). A scan that
	// also emits ctid columns builds a longer row and keeps the clone.
	var row Row
	if o.borrowRows && len(o.plan.Output()) == len(o.scanRow) {
		row = o.scanRow
	} else {
		row = cloneRowOwnedPrefixRoom(o.scanRow, len(o.scanRow), max(0, len(o.plan.Output())-len(o.cols)))
	}
	for i := len(o.cols); i < len(o.plan.Output()); i++ {
		row = append(row, scanCtidDatum(&o.plan.Output()[i], storage.ItemPointer{Block: block, Offset: offset}))
	}
	o.slot = MaterializedSlot{schema: o.plan.Output(), row: row}
	o.slot.hasCTID = true
	o.slot.ctidBlock = uint32(block)
	o.slot.ctidOff = offset
	return &o.slot
}

// currentTID implements currentTIDProvider (M0021 step 2): the (rel,
// ItemPointer) of the most recently emitted row, ok=false once the scan
// is exhausted or closed — the same contract as seqScanOp (the page pin is
// released at EOF/Close), so a build-side scan drained at hash-join Open
// reports false and lockRowsOp falls through to the slot's hasCTID stamp.
func (o *bitmapHeapScanOp) currentTID() (storage.RelFileNode, storage.ItemPointer, bool) {
	if o.pinned == nil || !o.slot.hasCTID {
		return storage.RelFileNode{}, storage.ItemPointer{}, false
	}
	return o.rel, storage.ItemPointer{
		Block:  storage.BlockNumber(o.slot.ctidBlock),
		Offset: o.slot.ctidOff,
	}, true
}

// evalBitmapQual evaluates the BitmapHeapScan's BitmapQual against the
// current scanRow.
func (o *bitmapHeapScanOp) evalBitmapQual() (bool, error) {
	// R49 Slice B: an NLI-probe BitmapQual lives in merged outer++inner
	// coordinates and evaluates against the combined row. Two-slot
	// discipline: plan.Cond stays leaf-local against scanRow (evaluated at
	// the fetch sites, untouched here); only BitmapQual moves slots.
	if o.recheckErr != nil {
		return false, o.recheckErr
	}
	if o.recheckSlot != nil {
		// Refresh the inner source to this tuple — the NLI driver pattern
		// (outerMS.row/innerMS.row per row).
		o.innerMS.row = o.scanRow
		for _, qual := range o.plan.BitmapQual {
			val, err := evalExprSlot(qual, o.recheckSlot, o.ctx)
			if err != nil {
				return false, err
			}
			if val.IsNull() {
				// NULL qual → false (strict boolean semantics, same as
				// the join Predicate this recheck replaces).
				return false, nil
			}
			if !val.BoolValue() {
				return false, nil
			}
		}
		return true, nil
	}
	for _, qual := range o.plan.BitmapQual {
		val, err := evalExpr(qual, o.scanRow, o.ctx)
		if err != nil {
			return false, err
		}
		if val.IsNull() {
			// NULL qual → false (strict boolean semantics).
			return false, nil
		}
		// BoolValue returns false for non-boolean values, matching
		// the strict boolean semantics: NULL → false, non-bool → false.
		if !val.BoolValue() {
			return false, nil
		}
	}
	return true, nil
}

// ---------------------------------------------------------------------------
// bitmapAndOp / bitmapOrOp — combine multiple bitmap-producing subtrees.
// ---------------------------------------------------------------------------

type bitmapAndOp struct {
	plan       *optimizer.BitmapAnd
	inputs     []Operator
	inputBitmaps []bitmapProducer
	ctx        *Context
	// scope is the EXPLAIN ANALYZE instrumenter live at this op's own
	// Build (instrumentScopeCarrier); its inputs build in Open.
	scope *instrumenter
}

func (o *bitmapAndOp) setInstrumentScope(s *instrumenter) { o.scope = s }

func newBitmapAndOp(p *optimizer.BitmapAnd) *bitmapAndOp {
	return &bitmapAndOp{plan: p}
}

func (o *bitmapAndOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *bitmapAndOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.inputs = make([]Operator, len(o.plan.Inputs))
	o.inputBitmaps = make([]bitmapProducer, len(o.plan.Inputs))
	for i, input := range o.plan.Inputs {
		op, err := buildNode(input, deformBoundFull, o.scope)
		if err != nil {
			return err
		}
		if err := op.Open(ctx); err != nil {
			return err
		}
		bp, ok := op.(bitmapProducer)
		if !ok {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "BitmapAnd input is not a bitmap producer"}
		}
		o.inputs[i] = op
		o.inputBitmaps[i] = bp
	}
	return nil
}

func (o *bitmapAndOp) Close() error {
	for _, op := range o.inputs {
		if op != nil {
			op.Close()
		}
	}
	o.inputs = nil
	o.inputBitmaps = nil
	o.ctx = nil
	return nil
}

// Next panics — BitmapAnd is MultiExec-style.
func (o *bitmapAndOp) Next() (TupleSlot, error) {
	panic("BitmapAnd does not support ExecProcNode call")
}

// BindOuter forwards to every input, so a parameterised probe nested under a
// BitmapAnd still sees the outer row. An input that cannot be parameterised
// does not implement bitmapOuterBinder and is skipped.
func (o *bitmapAndOp) BindOuter(slot SlotView, outerWidth int) {
	for _, in := range o.inputBitmaps {
		if b, ok := in.(bitmapOuterBinder); ok {
			b.BindOuter(slot, outerWidth)
		}
	}
}

func (o *bitmapAndOp) buildBitmap(ctx *Context) (*TIDBitmap, error) {
	if len(o.inputBitmaps) == 0 {
		return &TIDBitmap{}, nil
	}
	first, err := o.inputBitmaps[0].buildBitmap(ctx)
	if err != nil {
		return nil, err
	}
	for i := 1; i < len(o.inputBitmaps); i++ {
		other, err := o.inputBitmaps[i].buildBitmap(ctx)
		if err != nil {
			return nil, err
		}
		tbmIntersect(first, other)
	}
	return first, nil
}

type bitmapOrOp struct {
	plan         *optimizer.BitmapOr
	inputs       []Operator
	inputBitmaps []bitmapProducer
	ctx          *Context
	// scope: as bitmapAndOp.scope.
	scope *instrumenter
}

func (o *bitmapOrOp) setInstrumentScope(s *instrumenter) { o.scope = s }

func newBitmapOrOp(p *optimizer.BitmapOr) *bitmapOrOp {
	return &bitmapOrOp{plan: p}
}

func (o *bitmapOrOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *bitmapOrOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.inputs = make([]Operator, len(o.plan.Inputs))
	o.inputBitmaps = make([]bitmapProducer, len(o.plan.Inputs))
	for i, input := range o.plan.Inputs {
		op, err := buildNode(input, deformBoundFull, o.scope)
		if err != nil {
			return err
		}
		if err := op.Open(ctx); err != nil {
			return err
		}
		bp, ok := op.(bitmapProducer)
		if !ok {
			return &ExecError{Code: "XX000", Pos: o.plan.Pos(), Message: "BitmapOr input is not a bitmap producer"}
		}
		o.inputs[i] = op
		o.inputBitmaps[i] = bp
	}
	return nil
}

func (o *bitmapOrOp) Close() error {
	for _, op := range o.inputs {
		if op != nil {
			op.Close()
		}
	}
	o.inputs = nil
	o.inputBitmaps = nil
	o.ctx = nil
	return nil
}

// Next panics — BitmapOr is MultiExec-style.
func (o *bitmapOrOp) Next() (TupleSlot, error) {
	panic("BitmapOr does not support ExecProcNode call")
}

// BindOuter forwards to every input — see bitmapAndOp.BindOuter.
func (o *bitmapOrOp) BindOuter(slot SlotView, outerWidth int) {
	for _, in := range o.inputBitmaps {
		if b, ok := in.(bitmapOuterBinder); ok {
			b.BindOuter(slot, outerWidth)
		}
	}
}

func (o *bitmapOrOp) buildBitmap(ctx *Context) (*TIDBitmap, error) {
	if len(o.inputBitmaps) == 0 {
		return &TIDBitmap{}, nil
	}
	first, err := o.inputBitmaps[0].buildBitmap(ctx)
	if err != nil {
		return nil, err
	}
	for i := 1; i < len(o.inputBitmaps); i++ {
		other, err := o.inputBitmaps[i].buildBitmap(ctx)
		if err != nil {
			return nil, err
		}
		tbmUnion(first, other)
	}
	return first, nil
}

// decodeScanRow is bitmapHeapScanOp's sibling of seqScanOp.decodeScanRow: it
// routes through the styled decoder only when the relation has an array column,
// so the two scan shapes render the same array text under the same session
// GUCs. M0119-0006.
//
// EX1-02b: when a narrowed deformBound is stamped, only [0, deformBound) is
// deformed and the tail is poisoned when the debug flag is armed. The bound
// already covers the recheck (BitmapQual) and Cond readers — they were folded
// first at build — so the recheck below never reads past the window. A bound
// equal to the width takes the exact pre-EX1-02b path.
func (o *bitmapHeapScanOp) decodeScanRow(data, bitmap []byte, storedNatts int) error {
	st := array.DefaultOutputStyle()
	if o.arrayStyleLive {
		st = o.arrayStyle
	}
	if o.deformBound > 0 && o.deformBound < len(o.cols) {
		_, err := decodeRowRangeInfo(o.scanRow, o.cols, o.colInfo, data, bitmap, storedNatts, o.mctx, st, 0, o.deformBound, 0)
		if err != nil {
			return err
		}
		poisonDeformTail(o.scanRow, o.deformBound)
		return nil
	}
	if o.arrayStyleLive {
		return decodeRowIntoInfo(o.scanRow, o.cols, o.colInfo, data, bitmap, storedNatts, o.mctx, o.arrayStyle)
	}
	return decodeRowIntoInfo(o.scanRow, o.cols, o.colInfo, data, bitmap, storedNatts, o.mctx, array.DefaultOutputStyle())
}
