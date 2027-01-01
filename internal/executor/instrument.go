package executor

// EXPLAIN ANALYZE instrumentation wrapper (M0018-0003).
// instrumentedOp wraps an inner Operator and tracks rows
// emitted, loops (Open call count), and wall-clock timing.
//
// See docs/design/0018-0003-explain-analyze-instrumentation.md.

import (
	"fmt"
	"time"

	"github.com/goopg/goopg/internal/utils/mmgr"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// nodeStats holds the per-Node runtime counters EXPLAIN ANALYZE
// renders. The map below is keyed by planner.Node identity so
// the EXPLAIN renderer can look up stats while walking the
// (already-built) plan tree.
type nodeStats struct {
	rowsOut    int64
	loops      int64
	startupNs  int64 // time inside the node up to its first row, summed over loops (PG instr->startup)
	totalNs    int64 // time inside the node's Open and Next calls, every loop (PG instr->total)
	timing     bool  // tracks whether time.Now() snapshots are taken
	gotFirst   bool  // first Next-since-Open returned a row
	loopNs     int64 // time inside the node so far this loop (PG instr->counter)
	// heapFetches counts the heap tuples an IndexOnlyScan had to fetch
	// because the page was not ALL_VISIBLE (design 0118-0102). Mirrors
	// upstream's IndexOnlyScanState.ioss_HeapFetches, surfaced by EXPLAIN
	// ANALYZE as the "Heap Fetches" line / JSON key. The IOS operator
	// increments it directly via a pointer handed to it in maybeInstrument.
	heapFetches int64

	// indexSearches counts the descents of an index scan (nsearches).
	indexSearches int64

	// exactPages / lossyPages count the heap pages a Bitmap Heap Scan
	// fetched from an exact / a lossy bitmap entry — PG's
	// BitmapHeapScanState.stats (heapam_handler.c BitmapHeapScanNextBlock),
	// surfaced as `Heap Blocks: exact=N lossy=M` (explain.c
	// show_tidbitmap_info). Handed to the operator by maybeInstrument
	// (heapBlocksCounter). M0122-0021.
	exactPages int64
	lossyPages int64

	// recheckRejected counts the tuples a Bitmap Heap Scan's recheck of
	// the original index qual rejected — PG's nfiltered2 on that node
	// (nodeBitmapHeapscan.c BitmapHeapNext, InstrCountFiltered2), surfaced
	// as `Rows Removed by Index Recheck` (M0122-0021).
	recheckRejected int64

	// filterRejected counts tuples a Filter operator rejected (scan-level
	// qual). Mirrors upstream's Instrumentation.nfiltered1 for scan nodes,
	// surfaced by EXPLAIN ANALYZE as "Rows Removed by Filter".
	filterRejected int64

	conflicts conflictCounts

	// joinFilterRejected counts tuples a join operator rejected on its join
	// residual qual. Mirrors upstream's Instrumentation.nfiltered1 for join
	// nodes, surfaced by EXPLAIN ANALYZE as "Rows Removed by Join Filter".
	joinFilterRejected int64

	// probeFilterRejected is the share of joinFilterRejected a
	// parameterized nested loop attributes to the part of its residual
	// EXPLAIN renders as the inner scan's Filter (PG's ppi_clauses): a
	// rejected row whose moved part fails counts here, as PG's scan qual
	// would have rejected it before the join qual ran. Set only when the
	// residual splits across both lines (probeFilterAttributor).
	probeFilterRejected int64

	// bufHit / bufRead / bufDirtied / bufWritten are the cumulative
	// shared-buffer hit/read/dirtied/written counts EXPLAIN (ANALYZE,
	// BUFFERS) attributes to this node, inclusive of its children (same
	// nested-stopwatch semantics as totalNs above — a parent's Next() call
	// fully executes its child's Next() calls before returning, so the
	// pool-counter delta of the call naturally rolls up
	// whatever the subtree touched). The bufBase* fields hold the
	// storage.Pool snapshot taken when the call began (InstrStartNode).
	bufHit, bufRead, bufDirtied, bufWritten                 int64
	bufBaseHit, bufBaseRead, bufBaseDirtied, bufBaseWritten int64

	// tempRead / tempWritten count the blocks of temporary files.
	tempRead, tempWritten         int64
	tempBaseRead, tempBaseWritten int64

	// bufReadTimeNs / bufWriteTimeNs are the cumulative real wall-clock
	// nanoseconds EXPLAIN (ANALYZE, BUFFERS)'s "I/O Timings:" line
	// attributes to this node, diffed the same nested-stopwatch way as
	// bufHit/bufRead above. bufWriteTimeNs folds storage.Pool's extend
	// time in alongside write time, mirroring upstream's
	// pgstat_count_io_op_time (postgres/src/backend/utils/activity/
	// pgstat_io.c), which buckets IOOP_EXTEND under
	// pgstat_count_buffer_write_time / shared_blk_write_time — EXPLAIN has
	// no separate "extend=" term. Both stay zero when track_io_timing is
	// off (the Pool accumulators never advance), so no extra gate is
	// needed beyond the nonzero check formatIOTimingsLine already does.
	bufReadTimeNs, bufWriteTimeNs         int64
	bufBaseReadTimeNs, bufBaseWriteTimeNs int64

	// walRecords / walBytes are the cumulative WAL record count and
	// payload bytes EXPLAIN (ANALYZE, WAL) attributes to this node,
	// inclusive of its children (nested-stopwatch semantics like buffers
	// above). The walBase* fields hold the last-seen Pool.WalCounters()
	// snapshot for delta computation. M0122-0003.
	walRecords, walBytes         int64
	walBaseRecords, walBaseBytes int64

	// memAllocated / memPeak are the cumulative mctx memory counters
	// EXPLAIN (ANALYZE, MEMORY) attributes to this node, inclusive of
	// its children (nested-stopwatch semantics). memAllocated is the
	// total cap of all chunks ever created; memPeak is the high-water
	// mark of in-use bytes. The memBase* fields hold the last-seen
	// Context.Usage() snapshot for delta computation. M0122-0003.
	memAllocated, memPeak         int64
	memBaseAllocated, memBasePeak int64
}

// instrumentedOp wraps inner so the EXPLAIN ANALYZE renderer can
// surface actual-rows / loops / timing per Node.
type instrumentedOp struct {
	inner Operator
	plan  optimizer.Node
	stats *nodeStats
	pool  *storage.Pool  // captured from ctx.Pool in Open; nil-safe (BUFFERS off / no ctx.Pool)
	sctx  *mmgr.Context  // captured from ctx.Mctx in Open; nil-safe (MEMORY off / no ctx.Mctx)
	read  bool           // Next was called in this loop (PG instr->running)
}

// underlying lets `setChildBorrow` (M0054-0005a-followup) reach
// the wrapped operator so EXPLAIN ANALYZE wiring does not block
// the borrow contract.
func (o *instrumentedOp) underlying() Operator { return o.inner }

// Schema delegates to the wrapped operator. EXPLAIN ANALYZE never
// changes the executed plan's output schema — the wrap is a pure
// counter sidecar.
func (o *instrumentedOp) Schema() optimizer.Schema { return o.inner.Schema() }

// Open increments the loop counter, times the wrapped Open (when timing is
// enabled), and resets the per-loop counter so a rescan starts a fresh
// cycle.
func (o *instrumentedOp) Open(ctx *Context) error {
	o.stats.loops++
	o.read = false
	o.setSources(ctx)
	o.stats.startUsage(o.pool, o.sctx)
	defer o.stats.stopUsage(o.pool, o.sctx)
	if !o.stats.timing {
		return o.inner.Open(ctx)
	}
	// The stopwatch runs only inside this node's own calls, as PG's
	// InstrStartNode/InstrStopNode pair does (M0122-0020). Open is timed
	// because goopg operators do there the work PG's first ExecProcNode
	// does (hash build, sort, materialise).
	o.stats.gotFirst = false
	start := time.Now()
	err := o.inner.Open(ctx)
	d := time.Since(start).Nanoseconds()
	o.stats.loopNs = d
	o.stats.totalNs += d
	return err
}

// setSources captures the buffer / WAL / memory sources.
func (o *instrumentedOp) setSources(ctx *Context) {
	if ctx != nil {
		o.pool, o.sctx = ctx.Pool, ctx.Mctx
	}
}

// startUsage notes the counters when a call of the node begins, as InstrStartNode:
// what is read between two calls is not the node's.
func (s *nodeStats) startUsage(pool *storage.Pool, sctx *mmgr.Context) {
	if u := pool.Usage(); u != nil {
		s.bufBaseHit, s.bufBaseRead, s.bufBaseDirtied, s.bufBaseWritten = u.Hit.Load(), u.Read.Load(), u.Dirtied.Load(), u.Written.Load()
		s.bufBaseReadTimeNs, s.bufBaseWriteTimeNs = u.ReadTime.Load(), u.WriteTime.Load()
		s.tempBaseRead, s.tempBaseWritten = u.TempRead.Load(), u.TempWritten.Load()
		s.walBaseRecords, s.walBaseBytes = pool.WalCounters()
	}
	if sctx != nil {
		s.memBaseAllocated, s.memBasePeak = sctx.Usage()
	}
}

// stopUsage adds what the call has used.
func (s *nodeStats) stopUsage(pool *storage.Pool, sctx *mmgr.Context) {
	if u := pool.Usage(); u != nil {
		s.bufHit += u.Hit.Load() - s.bufBaseHit
		s.bufRead += u.Read.Load() - s.bufBaseRead
		s.bufDirtied += u.Dirtied.Load() - s.bufBaseDirtied
		s.bufWritten += u.Written.Load() - s.bufBaseWritten
		s.bufReadTimeNs += u.ReadTime.Load() - s.bufBaseReadTimeNs
		s.bufWriteTimeNs += u.WriteTime.Load() - s.bufBaseWriteTimeNs
		s.tempRead += u.TempRead.Load() - s.tempBaseRead
		s.tempWritten += u.TempWritten.Load() - s.tempBaseWritten
		recs, bytes := pool.WalCounters()
		s.walRecords += recs - s.walBaseRecords
		s.walBytes += bytes - s.walBaseBytes
	}
	// EXPLAIN (ANALYZE, MEMORY): diff the mctx context usage.
	// Independent of pool (mctx is per-statement, not per-pool).
	if sctx != nil {
		allocated, peak := sctx.Usage()
		s.memAllocated += allocated - s.memBaseAllocated
		s.memPeak += peak - s.memBasePeak
	}
}

// bufferUsage has the counters of the statement, nil if it does not count.
func (c *Context) bufferUsage() *storage.BufferUsage {
	if c == nil {
		return nil
	}
	return c.Pool.Usage()
}

func (c *Context) tempWritten() int64 {
	if u := c.bufferUsage(); u != nil {
		return u.TempWritten.Load()
	}
	return 0
}

// blocks has the counters of blocks alone, for a participant that runs beside others.
func (s *nodeStats) blocks() nodeStats {
	var b nodeStats
	b.addUsage(s)
	b.walRecords, b.walBytes = 0, 0
	return b
}

// addUsage adds the blocks that o has counted (BufferUsageAdd).
func (s *nodeStats) addUsage(o *nodeStats) {
	s.bufHit += o.bufHit
	s.bufRead += o.bufRead
	s.bufDirtied += o.bufDirtied
	s.bufWritten += o.bufWritten
	s.bufReadTimeNs += o.bufReadTimeNs
	s.bufWriteTimeNs += o.bufWriteTimeNs
	s.tempRead += o.tempRead
	s.tempWritten += o.tempWritten
	s.walRecords += o.walRecords
	s.walBytes += o.walBytes
}

// instrumentedBitmapOp instruments a bitmap producer (BitmapIndexScan,
// BitmapAnd, BitmapOr). PG runs these through MultiExecProcNode, never
// ExecProcNode: each MultiExec call is one loop, and the node's rows are
// the TIDs it added — InstrStopNode(instrument, nTuples) in
// MultiExecBitmapIndexScan, 0 in MultiExecBitmapAnd / MultiExecBitmapOr
// (nodeBitmapIndexscan.c, nodeBitmapAnd.c, nodeBitmapOr.c). goopg's
// counterpart of MultiExec is buildBitmap, so the loop and row counters
// move there; Open is the ExecInit-time setup PG does not instrument.
// (M0122-0021 residual 2.)
type instrumentedBitmapOp struct {
	instrumentedOp
}

// bitmapTupleCounter reports the TIDs the producer's last buildBitmap
// added — PG's nTuples. Producers that do not implement it (BitmapAnd,
// BitmapOr) report 0 rows, as PG's do.
type bitmapTupleCounter interface {
	lastBitmapTuples() int64
}

func (o *instrumentedBitmapOp) Open(ctx *Context) error {
	o.setSources(ctx)
	return o.inner.Open(ctx)
}

func (o *instrumentedBitmapOp) buildBitmap(ctx *Context) (*TIDBitmap, error) {
	var start time.Time
	if o.stats.timing {
		start = time.Now()
	}
	o.stats.startUsage(o.pool, o.sctx)
	tbm, err := o.inner.(bitmapProducer).buildBitmap(ctx)
	o.stats.stopUsage(o.pool, o.sctx)
	o.stats.loops++
	if o.stats.timing {
		// One call is one whole loop: PG's first InstrStopNode of the
		// cycle is also its last, so startup equals the loop's time.
		d := time.Since(start).Nanoseconds()
		o.stats.loopNs = d
		o.stats.totalNs += d
		o.stats.startupNs += d
	}
	if err != nil {
		return nil, err
	}
	if tc, ok := o.inner.(bitmapTupleCounter); ok {
		o.stats.rowsOut += tc.lastBitmapTuples()
	}
	return tbm, nil
}

// BindOuter forwards a nested-loop parent's slot to the wrapped producer
// (bitmapOuterBinder); a producer that cannot be parameterised ignores it.
func (o *instrumentedBitmapOp) BindOuter(slot SlotView, outerWidth int) {
	if b, ok := o.inner.(bitmapOuterBinder); ok {
		b.BindOuter(slot, outerWidth)
	}
}

// Next adds the call's own duration into the loop and running totals and
// (on the first non-EOF row of this Open cycle) adds the loop's time so far
// into the startup sum.
func (o *instrumentedOp) Next() (TupleSlot, error) {
	o.read = true
	var start time.Time
	if o.stats.timing {
		start = time.Now()
	}
	o.stats.startUsage(o.pool, o.sctx)
	slot, err := o.inner.Next()
	o.stats.stopUsage(o.pool, o.sctx)
	if o.stats.timing {
		// Every call counts, the one returning EOF included, and only the
		// time spent inside it — not the parent's work between calls.
		d := time.Since(start).Nanoseconds()
		o.stats.loopNs += d
		o.stats.totalNs += d
	}
	if err == EOF {
		if fs, ok := o.inner.(*foreignScanOp); ok && fs.member != nil && !fs.counted {
			// The rows that were changed where they are.
			fs.counted = true
			o.stats.rowsOut += fs.member.processed
		}
		return nil, EOF
	}
	if err != nil {
		return nil, err
	}
	o.stats.rowsOut++
	if o.stats.timing && !o.stats.gotFirst {
		// PG's InstrEndLoop adds each cycle's firsttuple — the node's
		// counter at its first row — into startup (instrument.c:117,154);
		// EXPLAIN divides the sum by nloops.
		o.stats.startupNs += o.stats.loopNs
		o.stats.gotFirst = true
	}
	return slot, nil
}

// Close finalises the duration. RowsAffected (DML) is forwarded
// via type-assertion so `INSERT N` still reaches the wire layer
// when the operator is wrapped.
func (o *instrumentedOp) Close() error {
	o.stats.startUsage(o.pool, o.sctx)
	err := o.inner.Close()
	o.stats.stopUsage(o.pool, o.sctx)
	return err
}

// Rescan forwards the rescannable contract to the wrapped operator
// (M0146-0010): under EXPLAIN ANALYZE a nested loop's materialised inner
// arrives instrumented, and the join's per-outer-row Rescan must reach the
// materializeOp inside or the inner would replay wrongly — while rows keep
// flowing through Next() so the Materialize node's counters stay live.
func (o *instrumentedOp) Rescan() error {
	if r, ok := o.inner.(rescannable); ok {
		// ExecReScan ends a loop only if the node ran in it (InstrEndLoop).
		if o.read {
			o.read = false
			o.stats.loops++
			o.stats.gotFirst = false
			o.stats.loopNs = 0
		}
		o.stats.startUsage(o.pool, o.sctx)
		defer o.stats.stopUsage(o.pool, o.sctx)
		return r.Rescan()
	}
	return fmt.Errorf("instrumentedOp: wrapped operator %T is not rescannable", o.inner)
}

// RowsAffected delegates so wrapped DML operators continue to
// report their RowsAffected through the wire layer's
// CommandComplete tag.
func (o *instrumentedOp) RowsAffected() int64 {
	if rc, ok := o.inner.(RowCounter); ok {
		return rc.RowsAffected()
	}
	return 0
}

// instrumentedNLIInner is maybeInstrument's twin for a nested-loop index
// join's inner side (M0122-0021 slice 2). The probe and its Memoize are not
// Operators — the join drives them through nliInner's BindOuter / Rescan /
// Next — so buildNode built them bare and they reported no actuals at all,
// serially and below a Gather alike. PG instruments both nodes: a Memoize
// loops once per rescan (ExecReScanMemoize per outer row) and its probe
// once per cache miss, since only a miss reaches it (nodeMemoize.c
// ExecMemoize). Counting a loop per Rescan here yields exactly those
// numbers. The stats file under the plan node in the active scope, so a
// per-site scope below a Gather folds them like any other node.
type instrumentedNLIInner struct {
	inner nliInner
	stats *nodeStats
	pool  *storage.Pool
	sctx  *mmgr.Context
}

// instrumentedMemoProbe is the same sidecar for the probe a Memoize caches:
// memoProbe additionally hands over the probe's keys.
type instrumentedMemoProbe struct {
	*instrumentedNLIInner
	probe memoProbe
}

func newInstrumentedNLIInner(plan optimizer.Node, in nliInner, scope *instrumenter) *instrumentedNLIInner {
	stats := scopeStats(plan, scope)
	if hf, ok := in.(heapFetchCounter); ok {
		hf.setHeapFetchCounter(&stats.heapFetches)
	}
	if is, ok := in.(indexSearchCounter); ok {
		is.setIndexSearchCounter(&stats.indexSearches)
	}
	if fr, ok := in.(filterRemoveCounter); ok {
		fr.setFilterRemoveCounter(&stats.filterRejected)
	}
	if hb, ok := in.(heapBlocksCounter); ok {
		hb.setHeapBlocksCounters(&stats.exactPages, &stats.lossyPages)
	}
	if rr, ok := in.(recheckRemoveCounter); ok {
		rr.setRecheckRemoveCounter(&stats.recheckRejected)
	}
	// A bitmap heap probe builds its bitmap-producing subtree in Open, so
	// it needs the scope to instrument that subtree (M0122-0021).
	if sc, ok := in.(instrumentScopeCarrier); ok {
		sc.setInstrumentScope(scope)
	}
	return &instrumentedNLIInner{inner: in, stats: stats}
}

// instrumentNLIInner wraps an NLI inner (a bare probe or a Memoize) when an
// instrumentation scope is live; with none it returns in unchanged.
func instrumentNLIInner(plan optimizer.Node, in nliInner, scope *instrumenter) nliInner {
	if scope == nil || in == nil || plan == nil {
		return in
	}
	return newInstrumentedNLIInner(plan, in, scope)
}

// instrumentMemoProbe wraps the probe under a Memoize when a scope is live.
func instrumentMemoProbe(plan optimizer.Node, in memoProbe, scope *instrumenter) memoProbe {
	if scope == nil || in == nil || plan == nil {
		return in
	}
	return &instrumentedMemoProbe{instrumentedNLIInner: newInstrumentedNLIInner(plan, in, scope), probe: in}
}

func (o *instrumentedMemoProbe) probeKeys() []optimizer.Expr { return o.probe.probeKeys() }

func (o *instrumentedNLIInner) Schema() optimizer.Schema       { return o.inner.Schema() }
func (o *instrumentedNLIInner) BindOuter(slot SlotView, w int) { o.inner.BindOuter(slot, w) }
func (o *instrumentedNLIInner) Close() error                   { return o.inner.Close() }
func (o *instrumentedNLIInner) unwrapNLIInner() nliInner       { return o.inner }

func (o *instrumentedNLIInner) openPrep(ctx *Context) error {
	if ctx != nil {
		o.pool, o.sctx = ctx.Pool, ctx.Mctx
	}
	return o.inner.openPrep(ctx)
}

// Rescan starts a loop: PG's rescan ends the previous cycle (InstrEndLoop)
// and the next ExecProcNode starts a new one. The probe's descent happens
// here, so the call is timed into the loop like an Operator's Open.
func (o *instrumentedNLIInner) Rescan(outerSlot SlotView, outerWidth int) error {
	o.stats.loops++
	o.stats.gotFirst = false
	o.stats.loopNs = 0
	o.stats.startUsage(o.pool, o.sctx)
	defer o.stats.stopUsage(o.pool, o.sctx)
	if !o.stats.timing {
		return o.inner.Rescan(outerSlot, outerWidth)
	}
	start := time.Now()
	err := o.inner.Rescan(outerSlot, outerWidth)
	d := time.Since(start).Nanoseconds()
	o.stats.loopNs = d
	o.stats.totalNs += d
	return err
}

// Next mirrors instrumentedOp.Next: rows returned, the call's own time, and
// the loop's time to its first row into startup.
func (o *instrumentedNLIInner) Next() (TupleSlot, error) {
	var start time.Time
	if o.stats.timing {
		start = time.Now()
	}
	o.stats.startUsage(o.pool, o.sctx)
	slot, err := o.inner.Next()
	o.stats.stopUsage(o.pool, o.sctx)
	if o.stats.timing {
		d := time.Since(start).Nanoseconds()
		o.stats.loopNs += d
		o.stats.totalNs += d
	}
	if err != nil {
		return slot, err
	}
	o.stats.rowsOut++
	if o.stats.timing && !o.stats.gotFirst {
		o.stats.startupNs += o.stats.loopNs
		o.stats.gotFirst = true
	}
	return slot, nil
}

// unwrapNLIInner strips EXPLAIN ANALYZE sidecars so the FOR UPDATE
// TID-provider walks see the concrete probe.
func unwrapNLIInner(in nliInner) nliInner {
	for {
		w, ok := in.(interface{ unwrapNLIInner() nliInner })
		if !ok {
			return in
		}
		in = w.unwrapNLIInner()
	}
}

// instrumentScopeCarrier is implemented by operators whose child-plan
// buildNode calls happen lazily, inside their own Open(), rather than
// during the original Build() dispatch that constructed them (e.g.
// cteDMLPrefixOp — see operators_cte_dml.go). By the time such an
// Open() runs, the scope that was live during the top-level
// EXPLAIN ANALYZE Build() call is no longer in any caller's hand,
// so a nested buildNode call from inside Open() would see no active
// scope and skip wrapping entirely — the nested nodes would report
// plan-only estimates with no actual rows/time. maybeInstrument hands
// such operators the instrumenter active on their OWN Build() call so
// they can pass it down into their nested builds explicitly.
type instrumentScopeCarrier interface {
	setInstrumentScope(*instrumenter)
}

// heapFetchCounter is implemented by operators that fetch heap tuples
// behind an index-only scan and want EXPLAIN ANALYZE to report a "Heap
// Fetches" count (design 0118-0102). maybeInstrument hands the operator
// a pointer to its node's stats.heapFetches so it can ++ on each fetch.
type heapFetchCounter interface {
	setHeapFetchCounter(*int64)
}

// indexSearchCounter is implemented by the index scans, which count their descents.
type indexSearchCounter interface {
	setIndexSearchCounter(*int64)
}

// conflictCounts are the source rows of an INSERT ... ON CONFLICT that met a conflict,
// and those of them that the WHERE of DO UPDATE left alone.
type conflictCounts struct{ rows, filtered int64 }

// filterRemoveCounter is implemented by operators that evaluate scan
// filter qual(s) and reject rows that don't qualify. maybeInstrument
// hands the operator a pointer to its node's stats.filterRejected so
// it can ++ on each rejection. Surfaces as "Rows Removed by Filter".
type filterRemoveCounter interface {
	setFilterRemoveCounter(*int64)
}

// heapBlocksCounter is implemented by the bitmap heap scan: maybeInstrument
// hands it its node's stats.exactPages / stats.lossyPages so the scan can ++
// one of them per heap page fetched. Surfaces as "Heap Blocks:".
type heapBlocksCounter interface {
	setHeapBlocksCounters(exact, lossy *int64)
}

// recheckRemoveCounter is implemented by the bitmap heap scan: it ++es
// stats.recheckRejected for each tuple its index-qual recheck rejects.
// Surfaces as "Rows Removed by Index Recheck".
type recheckRemoveCounter interface {
	setRecheckRemoveCounter(*int64)
}

// joinFilterRemoveCounter is implemented by join operators that
// evaluate join residual qual(s) and reject candidate matches.
// maybeInstrument hands the operator a pointer to its node's
// stats.joinFilterRejected so it can ++ on each rejection. Surfaces
// as "Rows Removed by Join Filter".
type joinFilterRemoveCounter interface {
	setJoinFilterRemoveCounter(*int64)
}

// probeFilterAttributor is implemented by the parameterized nested-loop
// operators. When EXPLAIN splits a residual between the inner scan's Filter
// and the join line (paramQualPlacement), maybeInstrument hands the operator
// the moved part (join-row coordinates) and a counter: on each rejection the
// operator re-evaluates that part and counts the row there when it fails.
// Only rejected rows pay the extra evaluation, and only under ANALYZE.
type probeFilterAttributor interface {
	setProbeFilterAttribution(probe optimizer.Expr, counter *int64)
}

// nodeStatsTable maps a planner.Node back to its instrumentation
// counters. The EXPLAIN ANALYZE renderer walks the plan tree the
// same way the static path does and looks up stats in this map
// for each visited node.
type nodeStatsTable map[optimizer.Node]*nodeStats

// gatherLaunchedTable maps a planner Gather/GatherMerge node back to the
// worker count its operator actually launched, which EXPLAIN ANALYZE renders
// as PG's `Workers Launched:` line. The renderer sees plan nodes, never
// operators, so the count must travel keyed by plan node — the same reason
// hash-join stats travel via ctx.HashJoinStats. Recorded in
// gatherOp/gatherMergeOp.Open; a node with no entry (plain EXPLAIN, which
// never executes) renders no line.
type gatherLaunchedTable map[optimizer.Node]int

// recordGatherLaunched records how many workers a Gather/GatherMerge
// actually launched, keyed by plan node. Nil-receiver safe so Open paths can
// call it unconditionally; the map is allocated lazily so serial statements
// never grow one.
func (c *Context) recordGatherLaunched(n optimizer.Node, launched int) {
	if c == nil || n == nil {
		return
	}
	if c.GatherLaunched == nil {
		c.GatherLaunched = make(gatherLaunchedTable)
	}
	c.GatherLaunched[n] = launched
}

// instrumenter is the instrumentation scope buildNode threads through
// its dispatch as an explicit parameter. When non-nil, every successful
// buildNode arm returns an *instrumentedOp wrapping its result so child-
// site buildNode calls inside the dispatch arms get their wraps too
// (the wrap propagates recursively through the natural build tree).
// nil disables instrumentation — every existing caller path is
// byte-for-byte unchanged.
//
// M-NIGHTLY-instrumentscope-race-fix: this used to be a package global
// swapped under a mutex by every scope-handoff site. Gather workers
// build concurrently, and a lazily-built SubPlan subtree reached
// mid-Next() from another goroutine read the global with no lock —
// a real data race (take3-instrumentscope-datarace,
// e18-instrumentscope-global-races-coop-producers). The scope is now a
// plain function argument: there is no shared mutable state left to
// race on, and no mutex.
type instrumenter struct {
	timing bool
	table  nodeStatsTable
	// built, if set, collects the operators, which stay as they are (prepareJit).
	built *[]Operator
}

// withInstrumentation runs fn under a fresh instrumenter. Returns
// the populated stats table.
func withInstrumentation(timing bool, fn func(scope *instrumenter) (Operator, error)) (Operator, nodeStatsTable, error) {
	cur := &instrumenter{timing: timing, table: make(nodeStatsTable)}
	op, err := fn(cur)
	if err != nil {
		return nil, nil, err
	}
	return op, cur.table, nil
}

// EX0-03b (new): workerNodeStat is one worker's (or the leader's) folded
// per-plan-node counters for EXPLAIN ANALYZE's `Worker N:` lines. Only
// these four fields travel — rows/loops/time are final at EOF+flush
// (touched only in Open/Next), while Close's stopUsage mutates
// buf/WAL/memory only, so copying nothing else is both sufficient and
// load-bearing for the collection invariant.
type workerNodeStat struct {
	Worker    int
	RowsOut   int64
	Loops     int64
	StartupNs int64
	TotalNs   int64
	// FilterRejected is the site's scan-qual rejection count. PG folds
	// nfiltered1 from every worker into the leader (instrument.c:187) and
	// EXPLAIN divides the total by nloops; without carrying it here a
	// parallel plan would report only what the LEADER rejected — and after
	// E-17 absorbed the qual into the scan, the scan is what runs inside
	// workers.
	FilterRejected int64
	// JoinFilterRejected / ProbeFilterRejected / HeapFetches are the site's
	// remaining per-node counters (nodeStats' joinFilterRejected,
	// probeFilterRejected, heapFetches). PG's InstrAggNode folds every one
	// of them into the node's own instrumentation, so the node line's
	// `Rows Removed by Join Filter`, a parameterized probe's moved-Filter
	// subtraction and `Heap Fetches` all need the per-site values
	// (M0122-0021).
	JoinFilterRejected  int64
	ProbeFilterRejected int64
	HeapFetches         int64
	IndexSearches       int64
	// ExactPages / LossyPages are the site's Bitmap Heap Scan page counts.
	// Unlike the counters above PG does NOT sum them into the node: the
	// `Heap Blocks:` line is the leader's own pages, and each worker's
	// print as a `Worker N:  Heap Blocks:` line (explain.c
	// show_tidbitmap_info over sinstrument). M0122-0021.
	ExactPages int64
	LossyPages int64
	// RecheckRejected is the site's nfiltered2; summed into the node like
	// FilterRejected (instrument.c InstrAggNode).
	RecheckRejected int64
	// Blocks has the blocks that the site used.
	Blocks nodeStats
	// Leader marks the leader's site (the last slot). PG keeps the
	// leader's counters in planstate->instrument and prints `Worker N:`
	// lines only for worker_instrument, so the leader never gets a line
	// of its own — it only contributes to the node-line aggregate.
	Leader bool
}

// EX0-03b (new): workerNodeStatsTable maps a shared inner-plan Node back
// to one entry per execution site (worker slots 0..n-1, leader slot n),
// folded post-join in gatherOp/gatherMergeOp.Close. Carried on Context
// like gatherLaunchedTable and threaded through the ANALYZE walkers.
type workerNodeStatsTable map[optimizer.Node][]workerNodeStat

// EX0-03b (new): foldGatherWorkerStats appends each non-nil slot table's
// four copied fields into ctx's carrier. Slots are visited in index order
// so each node's slice is deterministically ordered by Worker; map
// iteration only chooses which node is visited first, never slice order.
// Nil slots (a site that never built) and nil entries contribute nothing.
func foldGatherWorkerStats(ctx *Context, tables []nodeStatsTable) {
	if ctx == nil {
		return
	}
	for idx, tab := range tables {
		if tab == nil {
			continue
		}
		for node, st := range tab {
			if node == nil || st == nil {
				continue
			}
			if ctx.GatherWorkerStats == nil {
				ctx.GatherWorkerStats = make(workerNodeStatsTable)
			}
			ctx.GatherWorkerStats[node] = append(ctx.GatherWorkerStats[node], workerNodeStat{
				Worker:    idx,
				RowsOut:   st.rowsOut,
				Loops:     st.loops,
				StartupNs: st.startupNs,
				TotalNs:   st.totalNs,

				FilterRejected:      st.filterRejected,
				JoinFilterRejected:  st.joinFilterRejected,
				ProbeFilterRejected: st.probeFilterRejected,
				HeapFetches:         st.heapFetches,
				IndexSearches:       st.indexSearches,
				ExactPages:          st.exactPages,
				LossyPages:          st.lossyPages,
				RecheckRejected:     st.recheckRejected,
				Blocks:              st.blocks(),
				Leader:              idx == len(tables)-1,
			})
		}
	}
}

// aggregateWorkerInstrumentation gives every node that ran below a Gather
// one node-level stats entry summed over all of its execution sites —
// workers and leader — as PG's ExecParallelRetrieveInstrumentation does
// with InstrAggNode (execParallel.c, instrument.c:166): startup, total,
// ntuples, nloops, nfiltered1 and nfiltered2 add up, and EXPLAIN divides
// by the summed nloops (explain.c ExplainNode). Without it such a node has
// no stats entry at all — each site files into its own fresh table — and
// its line printed no `(actual …)`, while the per-site `Worker N:` lines
// carried the only numbers (M0122-0021).
//
// An existing entry is added to, not replaced: since M0122-0021 slices 3-4
// the statement scope legitimately holds counters for such a node — work the
// leader built lazily in its own Context (a SubPlan, a cooperative build) —
// while each site's eagerly built tree files only into the site's table, so
// nothing is counted twice. WAL and memory counters are not aggregated: those of WAL are
// the server's, which the other sites advance, too.
func aggregateWorkerInstrumentation(stats nodeStatsTable, workers workerNodeStatsTable, timing bool) nodeStatsTable {
	if len(workers) == 0 {
		return stats
	}
	if stats == nil {
		stats = make(nodeStatsTable)
	}
	for node, ws := range workers {
		if node == nil || len(ws) == 0 {
			continue
		}
		agg := &nodeStats{timing: timing}
		if prev, ok := stats[node]; ok && prev != nil {
			cp := *prev
			agg = &cp
		}
		for _, w := range ws {
			agg.rowsOut += w.RowsOut
			agg.loops += w.Loops
			agg.startupNs += w.StartupNs
			agg.totalNs += w.TotalNs
			agg.filterRejected += w.FilterRejected
			agg.joinFilterRejected += w.JoinFilterRejected
			agg.probeFilterRejected += w.ProbeFilterRejected
			agg.heapFetches += w.HeapFetches
			agg.indexSearches += w.IndexSearches
			agg.recheckRejected += w.RecheckRejected
			agg.addUsage(&w.Blocks)
			if w.Leader {
				agg.exactPages += w.ExactPages
				agg.lossyPages += w.LossyPages
			}
		}
		if agg.loops == 0 {
			// No site ever opened the node. Today that is a shared hash
			// build input (prebuildSharedHashJoins builds it once,
			// uninstrumented, before any site runs), so `loops=0` would
			// misreport work that did happen; leave the node as it was.
			continue
		}
		stats[node] = agg
	}
	return stats
}

// scopeStats returns plan's stats record in scope, creating it on first
// use. A plan node can be built more than once in one scope — every
// reference to a materialized CTE builds an operator over the one shared
// body node, and a SubPlan rebuilt per outer row (rescanRebuild) builds its
// inner plan again. PG has one PlanState and one Instrumentation per plan
// node across all its loops, so every build of the node files into the same
// record: a replaying reference that never opens its body adds nothing, and
// a rebuilt SubPlan's loops accumulate instead of the last build's
// overwriting them (M0122-0021 slice 3).
func scopeStats(plan optimizer.Node, scope *instrumenter) *nodeStats {
	if s, ok := scope.table[plan]; ok && s != nil {
		return s
	}
	s := &nodeStats{timing: scope.timing}
	scope.table[plan] = s
	return s
}

// maybeInstrument is called by buildNode right before each switch arm
// returns. When scope is non-nil it allocates a stats
// record keyed on plan and wraps op; when nil it returns op
// unchanged (keeping every existing path unchanged byte-for-byte).
func maybeInstrument(plan optimizer.Node, op Operator, scope *instrumenter) Operator {
	if scope == nil || op == nil {
		return op
	}
	if scope.built != nil {
		*scope.built = append(*scope.built, op)
		return op
	}
	stats := scopeStats(plan, scope)
	// Hand an IndexOnlyScan (or any heap-fetch-counting operator) a pointer
	// to its stats.heapFetches so it can tally heap fetches during Open;
	// the EXPLAIN ANALYZE renderer reads them back via the table. (0118-0102)
	if hf, ok := op.(heapFetchCounter); ok {
		hf.setHeapFetchCounter(&stats.heapFetches)
	}
	if is, ok := op.(indexSearchCounter); ok {
		is.setIndexSearchCounter(&stats.indexSearches)
	}
	if up, ok := op.(*upsertOp); ok {
		up.conflicts = &stats.conflicts
	}
	if fr, ok := op.(filterRemoveCounter); ok {
		fr.setFilterRemoveCounter(&stats.filterRejected)
	}
	if hb, ok := op.(heapBlocksCounter); ok {
		hb.setHeapBlocksCounters(&stats.exactPages, &stats.lossyPages)
	}
	if rr, ok := op.(recheckRemoveCounter); ok {
		rr.setRecheckRemoveCounter(&stats.recheckRejected)
	}
	if jf, ok := op.(joinFilterRemoveCounter); ok {
		jf.setJoinFilterRemoveCounter(&stats.joinFilterRejected)
	}
	if pa, ok := op.(probeFilterAttributor); ok {
		if probe, join, applies := paramQualPlacement(plan); applies && probe != nil && join != nil {
			pa.setProbeFilterAttribution(probe, &stats.probeFilterRejected)
		}
	}
	if sc, ok := op.(instrumentScopeCarrier); ok {
		sc.setInstrumentScope(scope)
	}
	if _, ok := op.(bitmapProducer); ok {
		return &instrumentedBitmapOp{instrumentedOp{inner: op, plan: plan, stats: stats}}
	}
	return &instrumentedOp{inner: op, plan: plan, stats: stats}
}

// foldPrebuildStats folds a Gather's shared hash prebuild instrumentation
// into the per-site carrier as one more leader-side site (M0122-0021 slice
// 4). goopg builds each shareable hash join's table ONCE, in the leader, and
// the participants adopt it, so the build input reports one loop. PG with
// parallel_hash off has every participant build its own copy and reports
// loops = participants (nodeHash.c MultiExecHash per participant) — an
// execution difference this records rather than imitates. Leader-flagged, so
// it never renders as a `Worker N:` line.
func foldPrebuildStats(ctx *Context, table nodeStatsTable) {
	if ctx == nil || len(table) == 0 {
		return
	}
	for node, st := range table {
		if node == nil || st == nil || st.loops == 0 {
			continue
		}
		if ctx.GatherWorkerStats == nil {
			ctx.GatherWorkerStats = make(workerNodeStatsTable)
		}
		ctx.GatherWorkerStats[node] = append(ctx.GatherWorkerStats[node], workerNodeStat{
			Worker:    -1,
			RowsOut:   st.rowsOut,
			Loops:     st.loops,
			StartupNs: st.startupNs,
			TotalNs:   st.totalNs,

			FilterRejected:      st.filterRejected,
			JoinFilterRejected:  st.joinFilterRejected,
			ProbeFilterRejected: st.probeFilterRejected,
			HeapFetches:         st.heapFetches,
			IndexSearches:       st.indexSearches,
			ExactPages:          st.exactPages,
			LossyPages:          st.lossyPages,
			RecheckRejected:     st.recheckRejected,
			Blocks:              st.blocks(),
			Leader:              true,
		})
	}
}

// foldPrebuildUsage gives the blocks that the leader used for the hash tables of
// prebuilt to the joins that read them and to the nodes above, up to n. What a
// participant counts for these does not have them. It returns the sum.
func foldPrebuildUsage(ctx *Context, n optimizer.Node, prebuilt nodeStatsTable) nodeStats {
	var sum nodeStats
	if ctx == nil || n == nil || len(prebuilt) == 0 {
		return sum
	}
	if s := prebuilt[n]; s != nil && s.loops > 0 {
		return s.blocks()
	}
	for _, c := range optimizer.PlanChildren(n) {
		used := foldPrebuildUsage(ctx, c, prebuilt)
		sum.addUsage(&used)
	}
	if j, ok := n.(*optimizer.Join); ok {
		build := j.Right
		if !probeSideIsLeft(j) {
			build = j.Left
		}
		if s := hashInputStats(build, prebuilt); s != nil && s.loops > 0 {
			sum.tempWritten += ctx.hashJoinStat(j).BuildTempWritten
		}
	}
	if formatBuffersLine(&sum) != "" {
		if ctx.GatherWorkerStats == nil {
			ctx.GatherWorkerStats = make(workerNodeStatsTable)
		}
		ctx.GatherWorkerStats[n] = append(ctx.GatherWorkerStats[n], workerNodeStat{Worker: -1, Blocks: sum, Leader: true})
	}
	return sum
}
