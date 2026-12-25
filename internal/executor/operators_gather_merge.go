package executor

// operators_gather_merge.go — P7 of docs/design/parallel-query/, chapter 05 §4.
//
// gatherMergeOp is gatherOp with output ordering preserved. Each worker's
// stream is already sorted by the node's keys; the leader merges them.
//
// The merge primitive is not new: sortHeap (operators.go) already merges N
// sorted spill files for the external sort, and takes an arbitrary `less`. This
// reuses it with worker channels as the sources — the same algorithm PG's
// nodeGatherMerge.c uses, over a different transport.
//
// The one structural difference from plain Gather: the leader cannot drain a
// batch at a time. It must hold ONE row per worker at all times (the heap
// front), so it interleaves at row granularity.

import (
	"container/heap"
	"context"
	"errors"
	"strings"

	"github.com/goopg/goopg/internal/utils/mmgr"
	"github.com/goopg/goopg/internal/optimizer"
)

// gmSource is one ordered input to the merge: a worker's channel, or the
// leader's own child.
type gmSource struct {
	// cur is the row at this source's front, valid while live.
	cur Row
	// curTID is cur's carried self-tid (valid only under wantCTIDs).
	curTID queueTID
	// curKeys holds cur's sort-key values, evaluated once when the row was
	// pulled. review/260831 EO1-13: the heap comparator used to evaluate every
	// key expression on both rows of every comparison, so each output row paid
	// O(keys · log sources) evaluations instead of O(keys).
	curKeys []Datum
	live    bool
	// ch is non-nil for a worker source.
	ch <-chan rowBatch
	// pending holds rows already received from ch but not yet consumed;
	// pendingTIDs is its tid side-channel (nil unless wantCTIDs).
	pending     []Row
	pendingTIDs []queueTID
	// local is non-nil for the leader's own share.
	local Operator
	// Compact transfer (gatherMergeOp.liveIdx): full holds the two scratch
	// rows cur alternates between, flip the one cur is; compact is the
	// leader's own share's reused compact row.
	full    [2]Row
	flip    int
	compact Row
}

// gatherMergeOp implements planner.GatherMerge.
type gatherMergeOp struct {
	plan       *optimizer.GatherMerge
	ctx        *Context
	schema     optimizer.Schema
	buildChild func(scope *instrumenter) (Operator, error)

	// bound, when hasBound is set, is how many rows the reader takes at most:
	// no participant has to return more (setTupleBound).
	bound    int64
	hasBound bool

	group   *ParallelGroup
	chans   []chan rowBatch
	workers []*Context
	arenas  []*mmgr.Context

	// E-10: the SAME claim set gatherOp uses, embedded so o.pscan / o.pbm /
	// o.pidx name the individual kinds. Before this, Gather Merge attached
	// only the sequential-scan allocator, so a Gather Merge over a partial
	// INDEX path had every participant walk the whole index and returned
	// (workers+1) copies of every row, correctly ordered. See
	// parallelClaimSet in parallel_scan.go.
	*parallelClaimSet

	sources  []*gmSource
	h        *gmHeap
	keys     []optimizer.SortKey
	// keyText marks the character-string keys (sortKeyTextFlags) for
	// mergeKeysLess's string arm.
	keyText []bool
	records recordKeys
	sortErr  error
	slot     MaterializedSlot
	launched int

	// wantCTIDs: see gatherOp.wantCTIDs. Here the tids also feed the merge
	// keys — a `ctid` key evaluated on a bare Row reads NULL — so keySlot
	// presents a row and its tid to evalSortKeyValueSlot (M0146-0051).
	wantCTIDs bool
	keySlot   MaterializedSlot

	closed        bool
	selfCancelled bool

	// ownsSharedBuilds — see gatherOp; P8 hash tables published on ctx.
	ownsSharedBuilds bool
	// ownsParallelHash records that this Gather published Parallel Hash
	// build states on ctx (M0146-0002) and must retract them at Close.
	ownsParallelHash bool

	// EX0-03b (new): scope is the instrumenter active on this op's own
	// Build() call, handed over by maybeInstrument (instrumentScopeCarrier).
	// workerTables holds one FRESH nodeStatsTable per execution site —
	// worker i fills slot i, the leader fills slot n — folded post-join in
	// Close into ctx.GatherWorkerStats. Pre-sized in Open; nil (unarmed)
	// when no instrumentation scope was stored.
	scope        *instrumenter
	workerTables []nodeStatsTable
	// prebuildTable — see gatherOp.prebuildTable (M0122-0021 slice 4).
	prebuildTable nodeStatsTable

	// liveCols, when set, marks the only columns of the worker (and the
	// leader's own) rows that the merge keys and the consumers above read;
	// only those are transferred, the rest arrive NULL (gatherOp.liveCols,
	// transferRowForQueueLive). nil = every column. M0122-0012 slice 63.
	liveCols []bool
	// borrowOut is set at Build when the parent reads each row before its
	// next Next and keeps nothing of the row slice (aggregateBorrowsGatherRows).
	// Open then sets liveIdx — the live columns in order — when liveCols
	// marks fewer columns than the row has: every participant ships compact
	// rows holding just those cells (transferRowCompact), and the leader
	// expands each into one of its source's two scratch rows (expandLive)
	// instead of receiving a full-width row per tuple (M0122-0012 slice 88).
	borrowOut bool
	liveIdx   []int
}

// EX0-03b (new): setInstrumentScope implements instrumentScopeCarrier,
// storing the scope live at this op's own Build() time. Only the timing
// bool is ever inherited from it — each execution site mints its own
// fresh instrumenter, so the stored table is never reused.
func (o *gatherMergeOp) setInstrumentScope(s *instrumenter) { o.scope = s }

// EX0-03b (new): buildChildForSlot builds one child tree for the given
// execution slot. Instrumented sites (workers, leader) mint a FRESH
// instrumenter inheriting only the timing flag and file its table into
// the pre-sized slot; uninstrumented builds (no stored scope) pass an
// explicit nil. The scope travels as an argument — no package-global
// handoff, no mutex (M-NIGHTLY-instrumentscope-race-fix).
func (o *gatherMergeOp) buildChildForSlot(slot int, wctx *Context) (Operator, error) {
	if o.scope == nil {
		op, err := o.buildChild(nil)
		if err == nil && o.hasBound {
			setTupleBound(op, o.bound)
		}
		return op, err
	}
	fresh := &instrumenter{timing: o.scope.timing, table: make(nodeStatsTable)}
	op, err := o.buildChild(fresh)
	if err != nil {
		return nil, err
	}
	// M0122-0021 slice 4: a worker's lazily built subtrees (SubPlans,
	// cooperative builds) file into its own site table, which only its
	// goroutine touches; the leader keeps the statement scope.
	if wctx != nil {
		wctx.explainScope = fresh
	}
	if slot >= 0 && slot < len(o.workerTables) {
		o.workerTables[slot] = fresh.table
	}
	if o.hasBound {
		setTupleBound(op, o.bound)
	}
	return op, nil
}

func newGatherMergeOp(p *optimizer.GatherMerge, buildChild func(scope *instrumenter) (Operator, error)) *gatherMergeOp {
	return &gatherMergeOp{plan: p, schema: p.Output(), buildChild: buildChild, keys: p.Keys, keyText: sortKeyTextFlags(p.Keys)}
}

func (o *gatherMergeOp) Schema() optimizer.Schema { return o.schema }

// WorkersLaunched reports the worker count for EXPLAIN ANALYZE.
func (o *gatherMergeOp) WorkersLaunched() int { return o.launched }

// reset takes back what the last run left, for a Gather Merge that is opened
// again (ExecReScanGatherMerge, see gatherOp.reset): the workers of the second
// run closed the channels of the first.
func (o *gatherMergeOp) reset() {
	if o.group == nil {
		return
	}
	_ = o.Close()
	o.group, o.chans, o.parallelClaimSet = nil, nil, nil
	o.sources, o.h = nil, nil
	o.closed, o.selfCancelled = false, false
	o.sortErr, o.workerTables = nil, nil
}

func (o *gatherMergeOp) Open(ctx *Context) error {
	o.reset()
	o.ctx = ctx
	o.slot = MaterializedSlot{schema: o.schema}
	o.keySlot = MaterializedSlot{schema: o.schema}
	o.liveIdx = nil
	if o.borrowOut && o.liveCols != nil && !o.wantCTIDs {
		var idx []int
		for i, l := range o.liveCols {
			if l && i < len(o.schema) {
				idx = append(idx, i)
			}
		}
		if len(idx) < len(o.schema) {
			o.liveIdx = idx
		}
	}

	n := o.plan.WorkersPlanned
	if n < 0 {
		n = 0
	}
	if n > ctx.MaxParallelWorkers {
		n = ctx.MaxParallelWorkers
	}
	if n < 0 {
		n = 0
	}

	o.group = NewParallelGroup(ctx.Ctx)
	o.parallelClaimSet = newParallelClaimSet()

	// M0146-0002: Parallel Hash build states, one per join, published before
	// any worker context exists (NewWorkerContext copies the reference) so
	// every participant reaches the same barrier.
	o.ownsParallelHash = registerParallelHashBuilds(ctx, o.plan.Child, o.group.Context().Done())

	// P8: build shared hash tables once, before fan-out. Same ordering
	// requirement as gatherOp — before worker contexts, before goroutines.
	prebuilt, err := prebuildSharedHashJoins(ctx, o.plan.Child, o.buildChild, o.prebuildScope())
	if err != nil {
		return err
	}
	if prebuilt != nil {
		ctx.SharedHashBuilds = prebuilt
		o.ownsSharedBuilds = true
	}

	// S5.6, via the shared claim set: pre-build the bitmap once so every
	// participant claims disjoint pages from it. gatherOp has done this since
	// S5.6; Gather Merge did not, which is the same sibling-drift class as the
	// index claim set below.
	if err := o.prebuildBitmap(ctx, o.plan.Child, o.buildChild, o.prebuildScope()); err != nil {
		return err
	}

	// Unlike plain Gather, each worker gets its OWN channel: the merge needs
	// to know which stream a row came from, because it must take the next row
	// from that same stream to keep the heap correct. One shared channel would
	// interleave the streams and destroy the ordering the node exists to
	// preserve.
	// M0146-0192: initplan values for the workers, evaluated here in the
	// leader (ExecInitParallelPlan's initParam).
	initPlans, err := prepareWorkerInitPlans(ctx, o.plan.Child)
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		arena := mmgr.Acquire(ctx.Mctx, mmgr.KindStmt)
		o.arenas = append(o.arenas, arena)
		wctx := NewWorkerContext(ctx, arena, o.group.Context())
		wctx.InitPlanValues = initPlans
		// EX0-03c: stamp the fan-out slot so MergeWorkerContext can tag
		// this worker's sort entries with an explicit index.
		wctx.workerSlot = i
		o.workers = append(o.workers, wctx)
		o.chans = append(o.chans, make(chan rowBatch, gatherChanDepth))
	}
	o.launched = n
	ctx.recordGatherLaunched(o.plan, n)

	// EX0-03b (new): pre-size the indexed per-site table slots (workers
	// 0..n-1, leader slot n) when instrumentation is armed. Indexes are
	// disjoint across goroutines, so no mutex is needed for the stores.
	if o.scope != nil {
		o.workerTables = make([]nodeStatsTable, n+1)
	}

	for i := 0; i < n; i++ {
		wctx, idx := o.workers[i], i
		o.group.Go(func(gctx context.Context) error {
			return o.runWorker(idx, wctx)
		})
	}

	// Leader participation: with zero workers it is not optional, or the node
	// returns nothing.
	if n == 0 || ctx.ParallelLeaderParticipation {
		// EX0-03b: leader Open-time instrumented site — fresh table into
		// slot n.
		child, err := o.buildChildForSlot(n, nil)
		if err != nil {
			return err
		}
		if o.wantCTIDs {
			markSortWantCTIDs(child)
		}
		o.attachAll(child)
		if err := child.Open(ctx); err != nil {
			_ = child.Close()
			return parallelLeaderOpenError(o.group, err)
		}
		o.sources = append(o.sources, &gmSource{local: child, live: true})
	}
	for i := 0; i < n; i++ {
		o.sources = append(o.sources, &gmSource{ch: o.chans[i], live: true})
	}

	// Prime every source, then build the heap. A source that yields nothing is
	// dropped before the heap is formed rather than special-cased inside it.
	live := o.sources[:0]
	for _, src := range o.sources {
		ok, err := o.advance(src)
		if err != nil {
			return err
		}
		if ok {
			live = append(live, src)
		}
	}
	o.sources = live

	o.h = &gmHeap{less: o.lessKeys}
	o.h.srcs = append(o.h.srcs, o.sources...)
	heap.Init(o.h)
	return nil
}

// gmHeap is the merge front: one entry per live source, ordered by the node's
// sort keys.
//
// The design said to reuse sortOp's sortHeap, and the ALGORITHM is exactly
// that — but sortHeap is typed on *sortSource, the external sort's spill-file
// cursor. Reusing the type would have meant adding a parallel-query field to a
// struct that has nothing to do with parallelism, so every future reader of the
// sort operator would meet it. Fifteen lines of heap boilerplate is the cheaper
// trade.
type gmHeap struct {
	srcs []*gmSource
	less func(a, b []Datum) bool
}

func (h *gmHeap) Len() int           { return len(h.srcs) }
func (h *gmHeap) Less(i, j int) bool { return h.less(h.srcs[i].curKeys, h.srcs[j].curKeys) }
func (h *gmHeap) Swap(i, j int)      { h.srcs[i], h.srcs[j] = h.srcs[j], h.srcs[i] }
func (h *gmHeap) Push(x any)         { h.srcs = append(h.srcs, x.(*gmSource)) }
func (h *gmHeap) Pop() any {
	n := len(h.srcs)
	x := h.srcs[n-1]
	h.srcs = h.srcs[:n-1]
	return x
}

func (o *gatherMergeOp) runWorker(idx int, wctx *Context) error {
	// EX0-03b: worker instrumented site — fresh table into slot idx.
	// The channel MUST be closed on EVERY exit path, and therefore before the
	// first `return`: Close drains with `for range ch`, which ends only when
	// someone closes it. With the close deferred after the build and Open
	// below, a failure in either left a live channel with no closer and the
	// statement parked forever inside Close at 0% CPU with the real error
	// never reaching the client. That is exactly M0127-P5.9's Q17 "hang",
	// which gatherOp fixed (startChannelCloser) and this sibling did not.
	defer close(o.chans[idx])
	child, err := o.buildChildForSlot(idx, wctx)
	if err != nil {
		return err
	}
	if o.wantCTIDs {
		markSortWantCTIDs(child)
	}
	o.attachAll(child)
	defer func() { _ = child.Close() }()
	if err := child.Open(wctx); err != nil {
		return err
	}

	batch := make([]Row, 0, gatherBatchRows)
	var chunk rowChunk
	var tids []queueTID
	if o.wantCTIDs {
		tids = make([]queueTID, 0, gatherBatchRows)
	}
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		select {
		case o.chans[idx] <- rowBatch{rows: batch, tids: tids, worker: idx}:
			batch = make([]Row, 0, gatherBatchRows)
			if o.wantCTIDs {
				tids = make([]queueTID, 0, gatherBatchRows)
			}
			return true
		case <-wctx.Ctx.Done():
			return false
		}
	}

	for {
		if err := wctx.Ctx.Err(); err != nil {
			return statementCanceled(err)
		}
		slot, err := child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		if slot == nil {
			continue
		}
		if o.wantCTIDs {
			tids = append(tids, slotQueueTID(slot))
		}
		if o.liveIdx != nil {
			batch = append(batch, transferRowCompact(slot, o.liveIdx, chunk.take(len(o.liveIdx))))
		} else {
			batch = append(batch, transferRowForQueueLive(slot, o.liveCols, &chunk))
		}
		if len(batch) >= gatherBatchRows && !flush() {
			return wctx.Ctx.Err()
		}
	}
	if !flush() {
		return wctx.Ctx.Err()
	}
	return nil
}

// advance pulls the next row for src, returning false when it is exhausted.
// It also evaluates that row's sort keys once, up front (review/260831
// EO1-13), so the heap comparator only compares Datums.
func (o *gatherMergeOp) advance(src *gmSource) (bool, error) {
	ok, err := o.advanceRow(src)
	if err != nil || !ok {
		return ok, err
	}
	if o.liveIdx != nil {
		src.cur = o.expandLive(src, src.cur)
	}
	// The source's key slice is reused: the heap compares only the fronts'
	// keys, and Next has taken the popped row before advancing its source.
	kv := src.curKeys
	if len(kv) != len(o.keys) {
		kv = make([]Datum, len(o.keys))
	}
	var keyView SlotView = rowSlotView(src.cur)
	if o.wantCTIDs {
		o.keySlot.row = src.cur
		src.curTID.stamp(&o.keySlot)
		keyView = &o.keySlot
	}
	for i, k := range o.keys {
		v, err := evalSortKeyValueSlot(k.Source(), keyView, o.ctx)
		if err != nil {
			return false, err
		}
		kv[i] = v
	}
	src.curKeys = kv
	return true, nil
}

// advanceRow is advance without the key evaluation: it moves src to its next
// row and reports whether one was available.
func (o *gatherMergeOp) advanceRow(src *gmSource) (bool, error) {
	if src.local != nil {
		slot, err := src.local.Next()
		if errors.Is(err, EOF) {
			_ = src.local.Close()
			src.local, src.live = nil, false
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// The leader's own rows do not cross a goroutine boundary, but they DO
		// have to survive until the heap pops them — several Next() calls
		// later — so they must be transferred like any retained row.
		if o.wantCTIDs {
			src.curTID = slotQueueTID(slot)
		}
		if o.liveIdx != nil {
			// Expanded before the next pull, so one compact row serves.
			src.compact = transferRowCompact(slot, o.liveIdx, reuseRowLen(src.compact, len(o.liveIdx)))
			src.cur = src.compact
			return true, nil
		}
		src.cur = transferRowForQueueLive(slot, o.liveCols, nil)
		return true, nil
	}
	for len(src.pending) == 0 {
		batch, ok := <-src.ch
		if !ok {
			src.live = false
			return false, nil
		}
		src.pending, src.pendingTIDs = batch.rows, batch.tids
	}
	src.cur = src.pending[0]
	src.pending = src.pending[1:]
	if src.pendingTIDs != nil {
		src.curTID = src.pendingTIDs[0]
		src.pendingTIDs = src.pendingTIDs[1:]
	}
	return true, nil
}

// lessKeys orders two sources by their PRECOMPUTED sort-key values (see
// advance). Comparison errors are captured rather than returned so the
// comparator stays a strict weak ordering, matching sortOp's own discipline.
func (o *gatherMergeOp) lessKeys(a, b []Datum) bool {
	return mergeRecordKeysLess(o.ctx, &o.records, o.keys, o.keyText, a, b, &o.sortErr)
}

// mergeKeysLess orders two rows by their PRECOMPUTED sort-key values. It is
// the one comparator every ordered merge shares — gatherMergeOp's heap and
// the ordered-merge setOp (Merge Append, M0141-S2b-4c) — and it must agree
// with sortOp.lessKeyVals, because each merge orders streams those Sorts
// produced. Comparison errors are recorded in *errp (first one wins) rather
// than returned, so the comparator stays a strict weak ordering.
//
// keyText marks the character-string keys (sortKeyTextFlags). Like
// lessKeyVals (M0122-0012 C26) it reads the key Datums in place and sends a
// pair of strings under such a key straight to strings.Compare — PG's Gather
// Merge heap compares with the key's SortSupport comparator
// (heap_compare_slots → ApplySortComparator). The merge comparator had kept
// the copying, compareDatumTyped form (M0122-0012 C30).
func mergeKeysLess(keys []optimizer.SortKey, keyText []bool, a, b []Datum, errp *error) bool {
	return mergeRecordKeysLess(nil, &recordKeys{}, keys, keyText, a, b, errp)
}

func mergeRecordKeysLess(ctx *Context, records *recordKeys, keys []optimizer.SortKey, keyText []bool, a, b []Datum, errp *error) bool {
	for i := range keys {
		pa, pb := &a[i], &b[i]
		// NULL placement is `NullsFirst`, NOT `Desc`. The two coincide
		// only for PG's DEFAULTS (NULLS LAST for ASC, NULLS FIRST for DESC,
		// which is how `sortByNullsFirst` resolves an omitted clause), so the
		// old `Desc` form agreed with `sortOp` by accident and disagreed the
		// moment a query wrote NULLS FIRST/LAST explicitly.
		//
		// That is a WRONG-RESULTS bug, not a cosmetic one, and it was live:
		// each worker's Sort ordered NULLs one way and this merge re-ordered
		// them the other, so the leader interleaved them as soon as one worker
		// exhausted its NULLs. Measured on HEAD before the fix, over a
		// Gather Merge -> Sort -> Seq Scan plan:
		//
		//   select nullif(l_linenumber,1) from lineitem
		//     order by 1 asc nulls first
		//   -> a NULL surfaced at row 1183498, AFTER non-NULLs (PG: correct)
		an, bn := pa.Kind == KindNull, pb.Kind == KindNull
		if an || bn {
			if an && bn {
				continue
			}
			if an {
				return keys[i].NullsFirst
			}
			return !keys[i].NullsFirst
		}
		// The sort comparator's arms (sortOp.lessKeyVals).
		var cmp int
		if pa.Kind == KindString && pb.Kind == KindString && i < len(keyText) && keyText[i] {
			cmp = strings.Compare(datumStringInPlace(pa), datumStringInPlace(pb))
		} else {
			_, using := keys[i].Expr.(*optimizer.SortUsing)
			ok := false
			if !using {
				cmp, ok = fastCompareDatum(pa, pb)
			}
			if !ok {
				var err error
				if cmp, err = records.compare(ctx, keys, i, *pa, *pb); err != nil {
					if *errp == nil {
						*errp = err
					}
					return false
				}
			}
		}
		if cmp == 0 {
			continue
		}
		if keys[i].Desc {
			return cmp > 0
		}
		return cmp < 0
	}
	return false
}

func (o *gatherMergeOp) Next() (TupleSlot, error) {
	if o.sortErr != nil {
		return nil, o.sortErr
	}
	if o.h == nil || o.h.Len() == 0 {
		if err := o.group.Wait(); err != nil && !o.selfCancelled {
			return nil, err
		}
		return nil, EOF
	}

	src := o.h.srcs[0]
	row, tid := src.cur, src.curTID

	ok, err := o.advance(src)
	if err != nil {
		return nil, err
	}
	if ok {
		heap.Fix(o.h, 0)
	} else {
		// Exhausted stream leaves the heap, exactly as nodeGatherMerge.c
		// removes a finished reader.
		heap.Pop(o.h)
	}

	if o.sortErr != nil {
		return nil, o.sortErr
	}
	o.slot.row = row
	if o.wantCTIDs {
		tid.stamp(&o.slot)
	}
	return &o.slot, nil
}

func (o *gatherMergeOp) Close() error {
	if o.closed {
		return nil
	}
	o.closed = true

	for _, src := range o.sources {
		if src.local != nil {
			_ = src.local.Close()
			src.local = nil
		}
	}

	// Same ordering as gatherOp.Close, and for the same reason: cancel, then
	// DRAIN so a worker blocked mid-send can observe it, then join. The
	// group==nil guard is gatherOp.Close's: a Merge that was never Opened
	// (e.g. a child of a shared hash build's build side, Closed but never
	// Opened by a cooperative producer) launched nothing, and cancelling a
	// nil group is a nil-pointer panic that then cancels sibling producers
	// mid-scan — silently dropping rows.
	if o.group == nil {
		return nil
	}
	o.selfCancelled = true
	o.group.Cancel()
	for _, ch := range o.chans {
		for range ch { //nolint:revive // draining for shutdown
		}
	}
	err := o.group.Wait()

	// EX0-03b (new): fold the per-site fresh tables post-join (the Wait
	// above supplies the happens-before edge) into the Context-keyed
	// carrier, copying only rows/loops/time per node.
	foldGatherWorkerStats(o.ctx, o.workerTables)
	foldPrebuildStats(o.ctx, o.prebuildTable)
	o.prebuildTable = nil

	for _, w := range o.workers {
		MergeWorkerContext(o.ctx, w)
	}
	for _, a := range o.arenas {
		a.Release()
	}
	o.workers, o.arenas = nil, nil
	if o.ownsParallelHash && o.ctx != nil {
		// Retract after the join: no participant can still be reading.
		// A spilled build's batch files go with it (M0146-0090).
		releaseParallelHashBuilds(o.ctx)
		o.ownsParallelHash = false
	}
	if o.ownsSharedBuilds && o.ctx != nil {
		// E-09a: retract and unlink the batch files after the join.
		releaseSharedHashBuilds(o.ctx)
		o.ownsSharedBuilds = false
	}

	if o.sortErr != nil {
		return o.sortErr
	}
	if err != nil && !o.selfCancelled && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// transferRowCompact is transferRowForQueueLive for a compact queue row: dst
// (len(liveIdx) cells) receives the slot's live columns in order, each
// detached from its arena (M0122-0012 slice 88).
func transferRowCompact(slot TupleSlot, liveIdx []int, dst Row) Row {
	w := slot.Width()
	for j, c := range liveIdx {
		if c < w {
			dst[j] = slot.Get(c).MaterializeArena()
		} else {
			dst[j] = NullDatum
		}
	}
	return dst
}

// expandLive places a compact row's cells at their columns in the next of
// src's two scratch rows. The row Next returned last is the other one, so it
// stays intact until the parent's next call, which is all a borrowing parent
// reads it for. A dead cell is never written: it keeps the zero Datum (NULL,
// as transferRowForQueueLive leaves it), or the deform poison when that is
// armed.
func (o *gatherMergeOp) expandLive(src *gmSource, compact Row) Row {
	src.flip ^= 1
	full := src.full[src.flip]
	if len(full) != len(o.schema) {
		full = make(Row, len(o.schema))
		if seqScanDeformPoison {
			dead := deformPoisonDatum()
			for i := range full {
				full[i] = dead
			}
		}
		src.full[src.flip] = full
	}
	for j, c := range o.liveIdx {
		full[c] = compact[j]
	}
	return full
}

// prebuildScope — see gatherOp.prebuildScope (M0122-0021 slice 4).
func (o *gatherMergeOp) prebuildScope() *instrumenter {
	if o.scope == nil {
		return nil
	}
	// The hash and bitmap prebuilds share one table, folded (and reset)
	// once at Close.
	if o.prebuildTable == nil {
		o.prebuildTable = make(nodeStatsTable)
	}
	return &instrumenter{timing: o.scope.timing, table: o.prebuildTable}
}
