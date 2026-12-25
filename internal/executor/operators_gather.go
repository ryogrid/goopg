package executor

// operators_gather.go — P4 of docs/design/parallel-query/, chapter 05.
//
// gatherOp fans a partial plan out across N goroutines and interleaves their
// output. It is implemented as a legacy Operator on purpose: buildRec's default
// arm wraps unmigrated nodes in an OpAdapter, so the live BuildFastIterator
// path reaches this with no slab changes at all, and each worker builds its own
// operator tree from the shared (read-only) plan.
//
// The three things that are easy to get wrong here, all in Close:
//
//   - drain BEFORE joining, or a worker blocked on a channel send never
//     observes cancellation and Close deadlocks;
//   - join on EVERY path — early LIMIT, error, cancellation — because worker
//     lifetime is strictly nested inside the statement (the statement arena is
//     released by a defer in the dispatcher and cascades to worker arenas);
//   - cancel before waiting, since Wait deliberately does not cancel.

import (
	"context"
	"errors"

	"github.com/goopg/goopg/internal/utils/mmgr"
	"github.com/goopg/goopg/internal/optimizer"
)

// gatherBatchRows is how many rows a worker accumulates before sending.
//
// A send per row would dominate a cheap scan; too large a batch adds latency to
// LIMIT-terminated queries. This is a tuning constant, not a semantic one — the
// value is a starting point to be measured, not a conclusion.
const gatherBatchRows = 256

// gatherChanDepth is the channel capacity in batches per worker. This IS the
// flow control: when the leader falls behind, sends block and workers stop
// producing. PG needs an explicit credit scheme because shm_mq is a fixed
// pre-allocated 64 KiB per worker; a Go channel of slices needs none.
const gatherChanDepth = 2

// rowBatch is one worker's unit of transfer. Rows in it are fully materialised
// — see the ownership contract in parallel_runtime.go.
type rowBatch struct {
	rows []Row
	// tids carries each row's self-tid, index-aligned with rows, when the
	// sending Gather was asked for them (wantCTIDs); nil otherwise. A row's
	// tid is a slot property, not a column, so transferRowForQueue cannot
	// carry it and a worker row would otherwise reach the leader with
	// `ctid` reading NULL (M0146-0051).
	tids   []queueTID
	worker int
}

// queueTID is one row's carried self-tid crossing a Gather queue.
type queueTID struct {
	block uint32
	off   uint16
	ok    bool
}

func slotQueueTID(slot TupleSlot) queueTID {
	b, off, ok := slot.TID()
	return queueTID{block: b, off: off, ok: ok}
}

// stamp sets s's carried tid to t (clearing it when t is not valid).
func (t queueTID) stamp(s *MaterializedSlot) {
	s.ctidBlock, s.ctidOff, s.hasCTID = t.block, t.off, t.ok
}

// gatherOp implements planner.Gather.
type gatherOp struct {
	plan   *optimizer.Gather
	ctx    *Context
	schema optimizer.Schema

	// buildChild constructs a fresh operator tree over the partial plan for
	// one worker. Injected so tests can drive the operator without a planner.
	buildChild func(scope *instrumenter) (Operator, error)

	// bound, when hasBound is set, is how many rows the reader takes at most:
	// no participant has to return more (setTupleBound).
	bound    int64
	hasBound bool

	// borrowLeader is set when Gather sits under a borrowing chain
	// (markScanBorrowChain): the leader's own rows pass straight up, so its
	// tree may borrow only then. Worker trees always may (markWorkerBorrow).
	borrowLeader bool

	// liveCols, when set, marks the only columns of the worker rows any
	// consumer reads (a consumer-complete aggregate's arms directly above;
	// buildCompleteChild). Workers then ship just those as owned copies
	// (transferRowForQueueLive) instead of deep-copying the whole row. nil =
	// every column. M0122-0012 slice 39.
	liveCols []bool

	group   *ParallelGroup
	ch      chan rowBatch
	workers []*Context
	arenas  []*mmgr.Context

	// cur is the batch being drained into Next()'s return values; curTIDs
	// is its tid side-channel (nil unless wantCTIDs).
	cur     []Row
	curTIDs []queueTID
	curIdx  int
	slot    MaterializedSlot

	// wantCTIDs is set by markSortWantCTIDs when a consumer above evaluates
	// `ctid` against this node's rows. The child trees are built only at
	// Open, so the marker is re-applied to each of them there, and worker
	// rows ship their tids in rowBatch.tids (M0146-0051).
	wantCTIDs bool

	closed   bool
	drainErr error
	launched int

	// closerStarted records that the goroutine which closes o.ch is running.
	// Open guarantees it before returning on ANY path — see startChannelCloser.
	closerStarted bool

	// leaderRuns / leaderChild implement parallel_leader_participation: the
	// leader executes a share of the partial plan itself before falling back
	// to draining worker output.
	leaderRuns  bool
	leaderChild Operator

	// selfCancelled records that WE cancelled the group (early Close), so
	// Close can tell a self-inflicted 57014 apart from a genuine failure.
	selfCancelled bool

	// parallelClaimSet is the shared work-claim state every child tree's
	// driving scan is wired to (embedded, so o.pscan / o.pbm / o.pidx still
	// name the individual kinds). Without it each tree would scan the WHOLE
	// relation and the Gather would return N copies of every row — which is
	// exactly what happened the first time these pieces were connected, and
	// what the serial-vs-parallel identity check caught. It is shared with
	// gatherMergeOp so the two cannot drift apart again (see the type's
	// comment in parallel_scan.go).
	*parallelClaimSet

	// ownsSharedBuilds records that this Gather published hash tables on the
	// session context (P8) and must retract them at Close.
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
	// prebuildTable is the instrumentation of the shared hash prebuild
	// (prebuildSharedHashJoins) under EXPLAIN ANALYZE, folded at Close as
	// a leader-side site (M0122-0021 slice 4); nil otherwise.
	prebuildTable nodeStatsTable
}

// EX0-03b (new): setInstrumentScope implements instrumentScopeCarrier,
// storing the scope live at this op's own Build() time. Only the timing
// bool is ever inherited from it — each execution site mints its own
// fresh instrumenter, so the stored table is never reused.
func (o *gatherOp) setInstrumentScope(s *instrumenter) { o.scope = s }

// EX0-03b (new): buildChildForSlot builds one child tree for the given
// execution slot. Instrumented sites (workers, leader) mint a FRESH
// instrumenter inheriting only the timing flag and file its table into
// the pre-sized slot; uninstrumented builds (no stored scope) pass an
// explicit nil. The scope travels as an argument — no package-global
// handoff, no mutex (M-NIGHTLY-instrumentscope-race-fix).
func (o *gatherOp) buildChildForSlot(slot int, wctx *Context) (Operator, error) {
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

func newGatherOp(p *optimizer.Gather, buildChild func(scope *instrumenter) (Operator, error)) *gatherOp {
	return &gatherOp{plan: p, schema: p.Output(), buildChild: buildChild}
}

func (o *gatherOp) Schema() optimizer.Schema { return o.schema }

// WorkersLaunched reports how many workers actually started, which EXPLAIN
// ANALYZE renders as PG's `Workers Launched:`. It can be lower than
// WorkersPlanned once the cluster-wide cap is honoured (P6).
func (o *gatherOp) WorkersLaunched() int { return o.launched }

// collectBitmapScans walks an operator tree and collects all bitmapHeapScanOp
// nodes into dst.
// Follows the same explicit-type-switch pattern as collectShareableJoins.
func collectBitmapScans(op Operator, dst *[]*bitmapHeapScanOp) {
	switch x := op.(type) {
	case *bitmapHeapScanOp:
		*dst = append(*dst, x)
	case *filterOp:
		collectBitmapScans(x.child, dst)
	case *projectOp:
		collectBitmapScans(x.child, dst)
	case *sortOp:
		collectBitmapScans(x.child, dst)
	case *incrementalSortOp:
		collectBitmapScans(x.child, dst)
	case *aggregateOp:
		collectBitmapScans(x.child, dst)
	case *instrumentedOp:
		collectBitmapScans(x.inner, dst)
	case *setOp:
		// M0140-0006c-2: descend both branches so this collection and the
		// plan-side gate (HasBitmapScan, via parallelChildren) agree on
		// what sits under a SetOp. bitmapPrebuildTargets re-collects per
		// branch to attribute each bitmap to its own leaf claim set; this
		// flat walk only decides whether ANY bitmap sits below.
		collectBitmapScans(x.left, dst)
		collectBitmapScans(x.right, dst)
	case *joinOp:
		if probeSideIsLeft(x.plan) {
			collectBitmapScans(x.left, dst)
		} else {
			collectBitmapScans(x.right, dst)
		}
	case *nestedLoopIndexJoinOp:
		// M0142-0005a: descend the partial OUTER only — the bitmap a
		// driving scan under it needs is leader-prebuilt and page-claimed;
		// the re-probed inner takes no claim. A non-capable shape
		// contributes nothing: the claim walks refuse it, so it never
		// reaches workers.
		if optimizer.NestedLoopIndexJoinIsPartialCapable(x.plan) {
			collectBitmapScans(x.outer, dst)
		}
	}
}

// prebuildHashJoins publishes shared hash tables on ctx for the duration of
// this Gather. The leader's own child tree reads them from ctx directly, which
// is why they are set on the session context rather than only on the worker
// copies. Nesting is not a concern: a Gather never appears inside another
// Gather's partial subtree (terminatesPartial refuses it).
func (o *gatherOp) prebuildHashJoins(ctx *Context) error {
	prebuilt, err := prebuildSharedHashJoins(ctx, o.plan.Child, o.buildChild, o.prebuildScope())
	if err != nil {
		return err
	}
	if prebuilt == nil {
		return nil
	}
	ctx.SharedHashBuilds = prebuilt
	o.ownsSharedBuilds = true
	return nil
}

// reset takes back what the last run left, for a Gather that is opened again
// (ExecReScanGather): the inner side of a nested loop runs once for each outer
// row. Without it the new channel had no closer and the statement hung.
func (o *gatherOp) reset() {
	if o.group == nil {
		return
	}
	_ = o.Close()
	o.group, o.ch, o.parallelClaimSet = nil, nil, nil
	o.cur, o.curTIDs, o.curIdx = nil, nil, 0
	o.closed, o.closerStarted, o.selfCancelled, o.leaderRuns = false, false, false, false
	o.drainErr, o.workerTables = nil, nil
}

func (o *gatherOp) Open(ctx *Context) error {
	o.reset()
	o.ctx = ctx
	o.slot = MaterializedSlot{schema: o.schema}

	n := o.plan.WorkersPlanned
	if n < 0 {
		n = 0
	}
	// The cluster-wide cap bounds what a single Gather may launch. Zero means
	// parallelism is disabled outright — NOT "no cap", which is how an earlier
	// version read it and which would have made `SET max_parallel_workers = 0`
	// silently ineffective. This matches the P1 readers, whose fallback for an
	// unreadable GUC is 0 precisely because that is the safe direction.
	if n > ctx.MaxParallelWorkers {
		n = ctx.MaxParallelWorkers
	}
	if n < 0 {
		n = 0
	}

	o.group = NewParallelGroup(ctx.Ctx)
	o.ch = make(chan rowBatch, gatherChanDepth*(n+1))
	// One claim set shared by every child tree, including the leader's.
	o.parallelClaimSet = newParallelClaimSet()

	// M0146-0002: Parallel Hash build states, one per join, published before
	// any worker context exists (NewWorkerContext copies the reference) so
	// every participant reaches the same barrier.
	o.ownsParallelHash = registerParallelHashBuilds(ctx, o.plan.Child, o.group.Context().Done())

	// P8: hash-join build sides run ONCE, here, before anything fans out.
	// This must precede both NewWorkerContext (which copies the reference)
	// and the goroutine launches (which is the publication edge that makes
	// unlocked reads of the tables safe).
	if err := o.prebuildHashJoins(ctx); err != nil {
		// No worker has been launched yet, so Wait returns at once — but the
		// closer still has to run, or Close's drain has nothing to end it.
		o.startChannelCloser()
		return err
	}

	// S5.6: pre-build the bitmap scan (if any) so workers share the result
	// rather than each running their own index scan.
	if err := o.prebuildBitmap(ctx, o.plan.Child, o.buildChild, o.prebuildScope()); err != nil {
		o.startChannelCloser()
		return err
	}

	// M0146-0192: the leader evaluates the initplans the workers reach and
	// hands them the values (ExecInitParallelPlan's initParam).
	initPlans, err := prepareWorkerInitPlans(ctx, o.plan.Child)
	if err != nil {
		o.startChannelCloser()
		return err
	}

	// Worker arenas are allocated HERE, by the leader, before any goroutine
	// starts: mctx.Acquire appends to parent.children without synchronisation,
	// so concurrent acquisition is itself a slice-append race.
	for i := 0; i < n; i++ {
		arena := mmgr.Acquire(ctx.Mctx, mmgr.KindStmt)
		o.arenas = append(o.arenas, arena)
		wctx := NewWorkerContext(ctx, arena, o.group.Context())
		wctx.InitPlanValues = initPlans
		// EX0-03c: stamp the fan-out slot so MergeWorkerContext can tag
		// this worker's sort entries with an explicit index.
		wctx.workerSlot = i
		o.workers = append(o.workers, wctx)
	}
	o.launched = n
	ctx.recordGatherLaunched(o.plan, n)

	// EX0-03b (new): pre-size the indexed per-site table slots (workers
	// 0..n-1, leader slot n) when instrumentation is armed. Indexes are
	// disjoint across goroutines, so no mutex is needed for the stores.
	if o.scope != nil {
		o.workerTables = make([]nodeStatsTable, n+1)
	}

	// Leader participation. PG's parallel_leader_participation has the leader
	// execute a share as well as drain; goopg honours it — and with ZERO
	// workers it is not optional but load-bearing, because a Gather whose
	// workers were all refused would otherwise return no rows at all. A
	// silently empty result is a wrong-results bug, not a degraded plan, so
	// the leader always runs the child when nothing else will.
	o.leaderRuns = n == 0 || ctx.ParallelLeaderParticipation

	for i := 0; i < n; i++ {
		wctx := o.workers[i]
		idx := i
		o.group.Go(func(gctx context.Context) error {
			return o.runWorker(idx, wctx)
		})
	}

	// Close the channel once every worker has finished, so Next() sees a clean
	// end-of-stream rather than having to count workers.
	//
	// This starts HERE — after the last group.Go, before anything that can
	// still fail — and not at the end of Open, because Close's drain loop
	// (`for range o.ch`) terminates only when someone closes o.ch. When the
	// closer was started last, every error return below skipped it and left a
	// live channel with no closer: the statement then hung forever INSIDE
	// Close, at 0 % CPU, with the real error never reaching the client. That
	// is what M0127-P5.9's Q17 "hang" was — >20 min parked in gatherOp.Close
	// while the workers had all exited. The invariant is now: once o.ch
	// exists, a closer for it exists on every path out of Open.
	o.startChannelCloser()

	if o.leaderRuns {
		// EX0-03b: leader instrumented site — fresh table into slot n.
		child, err := o.buildChildForSlot(n, nil)
		if err != nil {
			return err
		}
		if o.wantCTIDs {
			markSortWantCTIDs(child)
		}
		if o.borrowLeader {
			markScanBorrowChain(child)
		}
		// The leader takes blocks from the same allocator as the workers —
		// it is a peer, not an extra full scan.
		o.attachAll(child)
		if err := child.Open(ctx); err != nil {
			_ = child.Close()
			return parallelLeaderOpenError(o.group, err)
		}
		o.leaderChild = child
	}

	return nil
}

// startChannelCloser closes o.ch once every launched worker has finished, so
// Next() sees a clean end-of-stream rather than having to count workers, and so
// Close's drain always terminates.
//
// Idempotent, and it MUST be called after the last group.Go: an empty group's
// Wait returns immediately, so starting it earlier would close the channel out
// from under a worker that has not sent yet (a send on a closed channel panics
// the process, since the panic happens in a goroutine the connection's
// recover() does not cover).
func (o *gatherOp) startChannelCloser() {
	if o.closerStarted {
		return
	}
	o.closerStarted = true
	go func() {
		_ = o.group.Wait()
		close(o.ch)
	}()
}

// runWorker builds this worker's own operator tree and streams materialised
// batches to the leader.
func (o *gatherOp) runWorker(idx int, wctx *Context) error {
	// EX0-03b: worker instrumented site — fresh table into slot idx.
	child, err := o.buildChildForSlot(idx, wctx)
	if err != nil {
		return err
	}
	if o.wantCTIDs {
		markSortWantCTIDs(child)
	}
	// A worker hands each row to transferRowForQueue before pulling the next
	// one, and that copies the row and its arena payloads (the queue is an
	// ownership boundary), so the worker's tree may borrow.
	markScanBorrowChain(child)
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
		case o.ch <- rowBatch{rows: batch, tids: tids, worker: idx}:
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
		// The ownership boundary. Transfer — never cloneRow, never
		// Slot.CopyTo — because both are shallow, preserve ArenaID, and are
		// silently wrong exactly here while passing every serial test.
		if o.wantCTIDs {
			tids = append(tids, slotQueueTID(slot))
		}
		batch = append(batch, transferRowForQueueLive(slot, o.liveCols, &chunk))
		if len(batch) >= gatherBatchRows && !flush() {
			return wctx.Ctx.Err()
		}
	}
	if !flush() {
		return wctx.Ctx.Err()
	}
	return nil
}

func (o *gatherOp) Next() (TupleSlot, error) {
	for {
		if o.curIdx < len(o.cur) {
			row := o.cur[o.curIdx]
			if o.curTIDs != nil {
				o.curTIDs[o.curIdx].stamp(&o.slot)
			}
			o.curIdx++
			o.slot.row = row
			return &o.slot, nil
		}
		// Leader participation, INTERLEAVED with draining — this ordering is
		// load-bearing, not stylistic.
		//
		// An earlier version ran the leader's own child to exhaustion before
		// ever reading the channel. Workers then filled their buffer
		// (gatherChanDepth batches), blocked on send, and contributed nothing
		// further while the leader claimed every remaining block from the
		// shared allocator. Measured effect: parallel and serial were within
		// 1% of each other — the feature was structurally inert, and only an
		// uncontrolled warm-cache comparison made it look like a 1.68x win.
		//
		// PG's gather_getnext has the shape below: try the readers first
		// WITHOUT blocking, and otherwise take ONE tuple from the local plan
		// (nodeGather.c). The leader stays a peer that also drains, rather
		// than a producer that happens to drain afterwards.
		if o.leaderChild != nil {
			select {
			case batch, ok := <-o.ch:
				if ok {
					o.cur, o.curTIDs, o.curIdx = batch.rows, batch.tids, 0
					continue
				}
				// Channel closed: keep taking local rows until exhausted.
			default:
				// Nothing ready from workers; fall through to one local row.
			}
			slot, err := o.leaderChild.Next()
			if err == nil && slot != nil {
				// The leader's own rows never cross a goroutine boundary, so
				// no materialisation is required here.
				return slot, nil
			}
			if err != nil && !errors.Is(err, EOF) {
				return nil, err
			}
			// Leader share exhausted; fall through to draining workers.
			_ = o.leaderChild.Close()
			o.leaderChild = nil
			continue
		}
		batch, ok := <-o.ch
		if !ok {
			// Every worker has finished and the closer has run, so the
			// group's error is settled.
			if err := o.group.Wait(); err != nil {
				return nil, err
			}
			return nil, EOF
		}
		o.cur, o.curTIDs, o.curIdx = batch.rows, batch.tids, 0
	}
}

func (o *gatherOp) Close() error {
	if o.closed {
		return nil
	}
	o.closed = true

	// A Gather that was never Opened launched nothing: no group, no
	// channel, no workers. That shape is real — a cooperative parallel
	// hash build's producers rebuild the whole build subtree and Close
	// it after probing the leader-published shared table, so the Gather
	// under the shared join's build side is Closed without ever being
	// Opened. Cancelling a nil group is a nil-pointer panic, and the
	// panic then cancels the SIBLING producers mid-scan — silently
	// dropping rows (TPC-H Q20 measured 85-99 of 101 suppliers).
	if o.group == nil {
		return nil
	}

	if o.leaderChild != nil {
		_ = o.leaderChild.Close()
		o.leaderChild = nil
	}

	// Order matters and is the whole reason this method is interesting.
	// 1. Cancel, so workers stop producing.
	o.selfCancelled = true
	o.group.Cancel()
	// 2. Drain, so a worker blocked mid-send can observe the cancellation.
	//    Skipping this is the classic Go shutdown deadlock.
	for range o.ch { //nolint:revive // draining for shutdown, values discarded
	}
	// 3. Join. Worker lifetime is strictly nested inside the statement.
	err := o.group.Wait()

	// EX0-03b (new): fold the per-site fresh tables post-join (the Wait
	// above supplies the happens-before edge) into the Context-keyed
	// carrier, copying only rows/loops/time per node.
	foldGatherWorkerStats(o.ctx, o.workerTables)
	foldPrebuildStats(o.ctx, o.prebuildTable)
	o.prebuildTable = nil

	// 4. Fold per-worker notices back, then release the arenas the leader
	//    allocated. Both happen after the join, which supplies the
	//    happens-before edge.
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
		// Retract the published tables so a later serial statement on this
		// session does not adopt a stale build for the same plan node, and
		// unlink the batch files of a spilling build (E-09a) now that no
		// participant can still be reading them.
		releaseSharedHashBuilds(o.ctx)
		o.ownsSharedBuilds = false
	}

	if o.drainErr != nil {
		return o.drainErr
	}
	// A self-inflicted cancellation is not a failure. Closing early — a
	// satisfied LIMIT, an error above the Gather — makes every in-flight
	// worker report 57014, and returning that would turn a normal early exit
	// into a query error. Only surface a worker error when we did not cause
	// it. (Genuine statement cancellation still reaches the client: the
	// statement's own context is already cancelled, and the layers above
	// report it.)
	if err != nil && !o.selfCancelled && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// prebuildScope returns a fresh instrumenter for the shared hash prebuild
// under EXPLAIN ANALYZE (nil otherwise) and keeps its table for Close's fold.
func (o *gatherOp) prebuildScope() *instrumenter {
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
