package executor

// parallel_runtime.go — P3 of docs/design/parallel-query/: the tuple-ownership
// boundary and the failure machinery. Chapter 03 §3 and §4.
//
// Neither existed before. The executor propagates errors purely by return value
// up the Next() chain, ExecError has no Unwrap, and there is no errgroup or
// error-channel pattern anywhere to copy — so "first error wins" has to be made
// explicit rather than emergent.

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// ── tuple ownership ─────────────────────────────────────────────────────────

// MaterializeForTransfer returns a row that is safe to hand to another
// goroutine. It is the ONLY sanctioned way to move a row across a worker
// boundary.
//
// Two independent reasons a raw slot is not safe, either sufficient:
//
//  1. Slot aliasing. Scans, projectOp, the NLI and the slab path's reused
//     output slot all return buffers overwritten on the next Next(). Sending
//     one races the producer's own next iteration.
//
//  2. Arena lifetime. A KindString/KindBytes Datum with ArenaID != 0 is an
//     (offset, length) into an mctx arena, and seqScanOp resets its per-page
//     arena at every block boundary — exactly the cadence at which a parallel
//     worker takes new work. A row that crossed unpromoted would be read by
//     the leader after the producer recycled the bytes underneath it.
//
// What must NOT be used instead: cloneRow and Slot.CopyTo. Both are shallow
// and preserve ArenaID. They are correct within one goroutine and silently
// wrong across one, they are the obvious-looking helpers, and they pass every
// single-threaded test. This is the single easiest mistake to make in the
// whole parallel design.
func MaterializeForTransfer(row Row) Row {
	return cloneRowOwned(row)
}

// transferRowForQueue is the EX2-02c first cut: ownership transfer across the
// gather worker queue under the arena rules above.
//
// MaterializeForTransfer unconditionally copies: acquireRow + O(width) Datum
// promotion on every row. That copy defeats BOTH hazards (slot aliasing and
// arena lifetime), but only one hazard applies to every slot kind:
//
//   - *VirtualSlot.Row() allocates a FRESH pooled row per call (slot.go:174;
//     audit A12) that no producer ever reuses — the slice is sole-owned by
//     the caller the moment it returns. Only the arena hazard remains, and
//     it is directly testable with rowHasArena. When the row is arena-free
//     the fresh buffer transfers as-is (zero further copies); otherwise it
//     is promoted with cloneRowOwned and the source buffer is released back
//     to the pool (today that buffer leaks — A12 churn).
//   - Every other slot kind (*Slot, *MaterializedSlot, *PackedSlot) returns
//     a view over a producer-reused buffer (slab Cells, projectOp.o.out,
//     scanRow, or — for a PackedSlot — its own deform scratch), so the slice
//     MUST be copied regardless of arena content. That path stays exactly
//     MaterializeForTransfer.
//
//     *PackedSlot is named explicitly because this list is what a future
//     producer will read to decide whether its slot kind needs handling
//     here, and the answer for a packed slot is "no, the default is already
//     correct" — its Row() aliases a scratch that the next Load overwrites,
//     which is exactly the condition the copy exists for. It is therefore
//     the same class as R-0's documentation-only site (04 §9.1), not a
//     missing arm. Recorded during the D-03 review, which found this site
//     absent from both the slice's own list and §9.1's table.
//
// Sharing owned (ArenaID == 0) Datum payloads across the queue is safe: ints
// and other value kinds copy by value, and owned Buf bytes are never mutated
// in place (read-only convention, cf. cloneRow). Use AssertTransferable in
// tests to pin the contract; it is O(width) and not for the send path.
func transferRowForQueue(slot TupleSlot) Row {
	if vs, ok := slot.(*VirtualSlot); ok {
		row := vs.Row()
		if !rowHasArena(row) {
			return row
		}
		owned := cloneRowOwned(row)
		releaseRow(row)
		return owned
	}
	return MaterializeForTransfer(slot.Row())
}

// transferRowForQueueLive is transferRowForQueue for a worker whose rows are
// read only in the columns live marks (gatherOp.liveCols): only those cross
// the queue as owned copies, every other cell arrives NULL. PG's workers send
// the projected tuple, not the whole join row; goopg's Gather sits below the
// projection, so the mask is how the copy is kept to what the leader reads.
// A nil live is transferRowForQueue.
//
// The shipped rows are carved from chunk (nil: one allocation per row), and
// the slot is read cell by cell, live cells only: a join's VirtualSlot.Row()
// would first gather every column of the join row into a scratch row that the
// copy then read again (M0122-0012 slice 66).
func transferRowForQueueLive(slot TupleSlot, live []bool, chunk *rowChunk) Row {
	if live == nil {
		// Every column crosses: a join's VirtualSlot is read cell by cell
		// into a chunk row, each cell detached, rather than gathered into a
		// scratch row by Row() and then cloned again by cloneRowOwned — two
		// row allocations per shipped row (M0122-0012 slice 85; TPC-DS Q10's
		// workers shipped 1.92 M join rows that way). The values are
		// transferRowForQueue's.
		if vs, ok := slot.(*VirtualSlot); ok {
			dst := chunk.take(vs.Width())
			for i := range dst {
				dst[i] = vs.Get(i).MaterializeArena()
			}
			return dst
		}
		return transferRowForQueue(slot)
	}
	if seqScanDeformPoison {
		return cloneRowOwnedLive(slot.Row(), live)
	}
	if vs, ok := slot.(*VirtualSlot); ok {
		dst := chunk.take(vs.Width())
		for i := range min(len(live), len(dst)) {
			if live[i] {
				dst[i] = vs.Get(i).MaterializeArena()
			}
		}
		return dst
	}
	src := slot.Row()
	dst := chunk.take(len(src))
	for i := range min(len(live), len(src)) {
		if live[i] {
			dst[i] = src[i].MaterializeArena()
		}
	}
	return dst
}

// AssertTransferable reports whether every datum in row is safe to read from
// another goroutine, returning a descriptive error when one is not.
//
// The check is `ArenaID == 0 || ArenaID == PermContextID` on EVERY kind, not
// just KindString/KindBytes. That distinction is the whole point: a
// big-mantissa KindNumeric can ALSO be arena-backed (its ArenaID + packed
// offset/length address an mctx payload — a dense hash build re-homes one
// into its build arena), and MaterializeArena detaches it into an owned
// payload just as it does a string. Checking only strings would let an
// arena-backed big numeric through. (Value-producing code builds big numerics
// owned since M0122-0016; they no longer live in the permanent arena.)
//
// Intended for tests and debug builds; it is O(width) per row and not meant
// for the production send path.
func AssertTransferable(row Row) error {
	for i, d := range row {
		if d.ArenaID == 0 || d.ArenaID == mmgr.PermContextID {
			continue
		}
		return fmt.Errorf(
			"column %d (kind %v) still references arena %d: rows crossing a worker "+
				"boundary must go through MaterializeForTransfer, not cloneRow or Slot.CopyTo",
			i, d.Kind, d.ArenaID)
	}
	return nil
}

// ── failure and cancellation ────────────────────────────────────────────────

// parallelErrBox collects worker failures under a first-error-wins rule.
//
// Which error surfaces when two workers fail simultaneously is genuinely
// non-deterministic. PG has the same property, so tests must assert an error
// of the right CLASS rather than a specific one.
type parallelErrBox struct {
	once sync.Once
	err  error
}

// record keeps err if it is the first non-nil error seen, and reports whether
// this call was the one that won.
func (b *parallelErrBox) record(err error) bool {
	if err == nil {
		return false
	}
	won := false
	b.once.Do(func() {
		b.err = err
		won = true
	})
	return won
}

// err returns the winning error, or nil.
func (b *parallelErrBox) get() error { return b.err }

// ParallelGroup runs worker functions and gives the leader one error and a
// clean shutdown. It is deliberately narrower than errgroup: it owns the
// cancellation context, converts panics, and guarantees that Wait joins every
// goroutine even when the leader stops consuming early.
type ParallelGroup struct {
	cancel context.CancelFunc
	ctx    context.Context
	wg     sync.WaitGroup
	errBox parallelErrBox
	jit    *jit.Context // of the leader; each worker holds a reference while it runs
}

// newParallelGroup returns a group for the workers of leader.
func newParallelGroup(leader *Context) *ParallelGroup {
	g := NewParallelGroup(leader.Ctx)
	g.jit = leader.jit
	return g
}

// NewParallelGroup derives a cancellable child of parent. Cancelling the child
// stops all workers; cancelling the parent — statement timeout, client EOF via
// the MSG_PEEK watcher, an explicit cancel — propagates automatically, so
// workers keep the throttled ctx.Err() polling they already do at block and
// row-batch boundaries with no change.
func NewParallelGroup(parent context.Context) *ParallelGroup {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &ParallelGroup{ctx: ctx, cancel: cancel}
}

// Context returns the group's cancellation context, to be threaded into each
// worker's executor context.
func (g *ParallelGroup) Context() context.Context { return g.ctx }

// Go starts one worker.
//
// A panic in a goroutine the server did not start kills the PROCESS — serveConn
// has a recover(), but it only protects the connection goroutine. Converting
// the panic here to an ExecError (XX000) makes the blast radius a failed query,
// which is what PG has: a crashed worker fails the query, not the cluster.
//
// The first error, however it arose, cancels the siblings.
func (g *ParallelGroup) Go(fn func(ctx context.Context) error) {
	g.wg.Add(1)
	g.jit.Retain()
	go func() {
		defer g.wg.Done()
		defer g.jit.Release()
		defer func() {
			if r := recover(); r != nil {
				g.fail(&ExecError{
					Code:    "XX000",
					Message: fmt.Sprintf("parallel worker panic: %v", r),
				})
			}
		}()
		if err := fn(g.ctx); err != nil {
			g.fail(err)
		}
	}()
}

// goWorker is Go for a worker with the context w. Whatever w has started for functions and
// not ended, for a panic perhaps, is released when fn has returned, and not before.
func (g *ParallelGroup) goWorker(w *Context, fn func(ctx context.Context) error) {
	g.Go(func(ctx context.Context) error {
		defer w.jits.releaseAll()
		return fn(ctx)
	})
}

// fail records an error and stops the other workers.
func (g *ParallelGroup) fail(err error) {
	g.errBox.record(err)
	g.cancel()
}

// Wait joins every worker and returns the first error, then releases the
// group's context.
//
// It deliberately does NOT cancel up front. An earlier version did, and it was
// wrong in a way worth recording: cancelling before joining means a worker
// blocked on ctx.Done() wakes and reports context.Canceled, which can win the
// first-error race against a sibling's genuine failure. The caller would then
// see "context canceled" instead of the error that actually caused the query
// to fail. Cancellation is a CONSEQUENCE of failure here, not a peer of it.
//
// A caller that terminates early (LIMIT satisfied, error above the Gather) uses
// Shutdown: Wait alone waits for the workers to finish naturally, and for ever
// if one of them waits for the caller to read its rows.
//
// Worker lifetime is strictly nested inside the statement: the statement mctx
// is released by a defer in the dispatcher and cascades to the workers'
// arenas, and statement-end lock release runs on the statement backend ID — so
// a worker outliving Wait would read freed memory and hold locks that no
// longer exist.
func (g *ParallelGroup) Wait() error {
	g.wg.Wait()
	g.cancel() // release the context's resources; all workers have returned
	return g.errBox.get()
}

// Cancel stops the workers without waiting. Wait must still be called.
func (g *ParallelGroup) Cancel() { g.cancel() }

// receiveRow waits for the next message of the workers. Their channel ends when
// they do, and they end on a cancel request, but the leader looks at the
// interrupt itself as well (WaitLatch with CHECK_FOR_INTERRUPTS): it has to
// leave although a worker does not.
func receiveRow[T any](ctx *Context, ch <-chan T) (msg T, ok bool, err error) {
	select {
	case msg, ok = <-ch:
		return msg, ok, nil
	default:
	}
	var done <-chan struct{}
	if ctx != nil && ctx.Ctx != nil {
		done = ctx.Ctx.Done()
	}
	select {
	case msg, ok = <-ch:
		return msg, ok, nil
	case <-done:
		return msg, false, statementCanceled(ctx.Ctx.Err())
	}
}

// Shutdown stops the workers and joins them. A worker sends its rows only in a
// select with the group's context, so nobody has to read what is left.
func (g *ParallelGroup) Shutdown() error {
	g.cancel()
	return g.Wait()
}

// parallelLeaderOpenError picks the error a Gather returns when opening the
// leader's own share failed with err. errParallelHashAbandoned only stops a
// participant from probing: the group's first failure caused it and is what
// the client must see, as when a worker fails during Next. fail records the
// error before it cancels, so the failure is readable once the context is done
// and the workers need not be joined here (Close joins them). A participant
// that panicked in its build reports abandoned before its recover reaches
// fail, which is why this waits. No recorded failure means the statement
// itself was cancelled.
func parallelLeaderOpenError(g *ParallelGroup, err error) error {
	if !errors.Is(err, errParallelHashAbandoned) {
		return err
	}
	<-g.ctx.Done()
	if failure := g.errBox.get(); failure != nil {
		return failure
	}
	return g.ctx.Err()
}
