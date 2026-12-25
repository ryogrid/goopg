package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// routineCommandCounterIncrement is goopg's CommandCounterIncrement: it moves
// a stored routine's body one command id past its caller, so the body sees
// everything the calling statement has written so far.
//
// PostgreSQL does this for every statement of a routine that is NOT
// `readonly_func` — i.e. every VOLATILE one
// (postgres/src/backend/executor/functions.c, `postquel_getnext`: "If not
// read-only, be sure to advance the command counter for each command, so that
// all work to date in this transaction is visible", with the active snapshot's
// command id bumped to match; `readonly_func` is set from
// `provolatile != PROVOLATILE_VOLATILE` in `init_sql_fcache`). PL/pgSQL reaches
// the same place through SPI, which increments the counter per statement unless
// the plan is read-only.
//
// STABLE and IMMUTABLE routines keep the caller's command id, which is why the
// volatility test is here and not at the call sites. The only state the command
// id currently gates is the data-modifying-WITH fence and its reveal, so this is
// a no-op for every statement that has no such WITH in flight.
func routineCommandCounterIncrement(child *Context, r *catalog.Routine) {
	if child == nil || r == nil {
		return
	}
	switch strings.ToLower(r.Volatile) {
	case "s", "i":
		return // readonly_func: no CommandCounterIncrement upstream either
	}
	// M0129-S8.2: advance the child's command counter. CommandCounterIncrement
	// only actually advances when the used flag is set (a write happened in
	// the parent), matching PostgreSQL's lazy-advance scheme. Then pin the
	// new command id as the child's es_output_cid.
	child.CommandCounterIncrement()
	child.CmdID = child.GetCurrentCommandId(true)
	// The caller has a copy of the transaction from before another function of
	// the same statement got the XID; its rows would look like those of others.
	if child.Tx.XID == 0 && child.TxnMgr != nil {
		child.Tx.XID = child.TxnMgr.AssignedXID(child.Tx)
	}
}

// cteDMLPrefixOp drives the data-modifying CTEs (INSERT/UPDATE/DELETE/MERGE)
// of one statement. The name is a misnomer: the CTEs are not a prefix. As in
// PostgreSQL the main plan runs first. A CTE that it reads makes a row at the
// moment when a scan asks for one that no scan has asked for before (CteScanNext),
// so that whatever the main plan does with a row happens before the next is
// changed. What is left of them after the main plan runs then (runPending).
// This is observable if the main plan changes a row that a CTE changes too, or
// fires a trigger that looks at the tables.
type cteDMLPrefixOp struct {
	plan  *optimizer.CTEDMLPrefix
	ctx   *Context
	inner Operator // outer query operator
	ctes  []dmlCTE

	// prevPending restores ctx.pendingDMLCTEs at Close, so a nested driver
	// (currently rejected by the analyzer — a data-modifying WITH below the
	// top level is an error, M0125-0051) could not strand the outer one.
	prevPending *cteDMLPrefixOp

	// drained records that the post-body phase has already been attempted, so
	// Close does not repeat what Next already did. failed suppresses that
	// phase after the body raised: PG never reaches ExecutorFinish on the
	// error path either.
	drained bool
	failed  bool

	// scope is the instrumenter active on this op's own Build() call,
	// handed over by maybeInstrument (instrumentScopeCarrier). The DML
	// plans and the outer body below are only buildNode()d at Open()
	// time — long after the top-level EXPLAIN ANALYZE Build() call
	// returned — so Open() passes it down into each nested build to
	// keep those nodes under EXPLAIN ANALYZE's instrumentation.
	scope *instrumenter

	// inserts sends the rows that wait for a server
	// (es_insert_pending_result_relations).
	inserts []func() error
}

func newCTEDMLPrefixOp(p *optimizer.CTEDMLPrefix) *cteDMLPrefixOp {
	return &cteDMLPrefixOp{plan: p}
}

func (o *cteDMLPrefixOp) setInstrumentScope(s *instrumenter) { o.scope = s }

// buildUnderScope builds n under o.scope — the instrumenter live at
// this op's own Build() — so maybeInstrument wraps n's operator (and
// records its stats in the same nodeStatsTable the EXPLAIN renderer
// reads) exactly as if it had been built during the original dispatch.
// The scope travels as an argument — no package-global handoff, no
// mutex (M-NIGHTLY-instrumentscope-race-fix). A nil scope builds
// uninstrumented, same as Build().
func (o *cteDMLPrefixOp) buildUnderScope(n optimizer.Node) (Operator, error) {
	return buildNode(n, deformBoundNone, o.scope)
}

func (o *cteDMLPrefixOp) Schema() optimizer.Schema { return o.plan.Body.Output() }

// RowsAffected reports the top-level statement's count, which is what the
// CommandComplete tag carries: the data-modifying CTEs' rows are not counted
// (PG's es_processed is advanced only by the top-level ModifyTable, see
// ExecModifyTable's canSetTag). M0146-0081.
func (o *cteDMLPrefixOp) RowsAffected() int64 {
	if rc, ok := o.inner.(RowCounter); ok {
		return rc.RowsAffected()
	}
	return 0
}

func (o *cteDMLPrefixOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.ctes = make([]dmlCTE, len(o.plan.DMls))
	for i := range o.ctes {
		o.ctes[i] = dmlCTE{i: i, state: queryState(ctx)}
	}
	o.prevPending = ctx.pendingDMLCTEs
	ctx.pendingDMLCTEs = o

	// The main plan goes first. A MaterializedCTEScan in it asks for the rows.
	inner, err := o.buildUnderScope(o.plan.Body)
	if err != nil {
		ctx.pendingDMLCTEs = o.prevPending
		return err
	}
	if err := inner.Open(ctx); err != nil {
		ctx.pendingDMLCTEs = o.prevPending
		return err
	}
	o.inner = inner
	return nil
}

// dmlCTE is a CTE that changes data: a ModifyTable and the tuplestore of the
// CteScans that read it.
type dmlCTE struct {
	i       int
	op      Operator
	state   *contextState
	rows    []Row
	eof     bool
	running bool // guards against a CTE that reads itself
}

// pull gets the next row of c, which is false at the end.
func (o *cteDMLPrefixOp) pull(c *dmlCTE) (ok bool, err error) {
	if c.eof {
		return false, nil
	}
	if c.running {
		return false, &ExecError{
			Code:    "42P19",
			Pos:     o.plan.Pos(),
			Message: fmt.Sprintf("data-modifying WITH query %q refers to itself", o.plan.Names[c.i]),
		}
	}
	c.running = true
	defer func() { c.running = false }()
	c.state.swap(o.ctx)
	defer c.state.swap(o.ctx)

	if c.op == nil {
		op, err := o.buildUnderScope(o.plan.DMls[c.i])
		if err != nil {
			return false, err
		}
		if s := stepsOf(op); s != nil {
			s.steps()
		}
		c.op = op
		if err := op.Open(o.ctx); err != nil {
			return false, err
		}
	}
	slot, err := c.op.Next()
	if err == EOF {
		c.eof = true
		return false, c.op.Close()
	}
	if err != nil {
		return false, err
	}
	c.rows = append(c.rows, cloneRowOwned(slotRow(slot)))
	return true, nil
}

// steppedOp is an operator that embeds returned.
type steppedOp interface {
	steps()
	endSteps()
}

func stepsOf(op Operator) steppedOp {
	if w, ok := op.(*instrumentedOp); ok {
		op = w.inner
	}
	s, _ := op.(steppedOp)
	return s
}

// runPending is the ExecPostprocessPlan analogue: after the main plan is done,
// every data-modifying CTE nothing pulled from is run to completion.
//
// The order is REVERSE declaration order, which is not an arbitrary choice.
// ExecInitModifyTable files each non-canSetTag ModifyTable with `lcons`, not
// lappend (postgres/src/backend/executor/nodeModifyTable.c), so
// es_auxmodifytables is in reverse initialization order and
// ExecPostprocessPlan walks it head-first. Upstream's own comment gives the
// reason: a later CTE may read an earlier one, and running the later one first
// lets its CteScan drive the earlier one rather than finding its RETURNING
// rows already thrown away. Confirmed on live PG 18.3 (2026-08-06): three
// unreferenced INSERT CTEs a, b, c land at ctid (0,1)=c, (0,2)=b, (0,3)=a.
//
func (o *cteDMLPrefixOp) runPending() error {
	for i := len(o.ctes) - 1; i >= 0; i-- {
		for ok := true; ok; {
			var err error
			if ok, err = o.pull(&o.ctes[i]); err != nil {
				return err
			}
			o.ctes[i].rows = nil // nobody reads them any more
		}
	}
	return nil
}

func (o *cteDMLPrefixOp) Close() error {
	// A cursor closed before its body was exhausted never reached the EOF in
	// Next; PG still runs the leftover CTEs (ExecutorFinish precedes
	// ExecutorEnd), so do it here, with the body still open as it is there.
	var err error
	if !o.drained && !o.failed && o.ctx != nil {
		o.drained = true
		err = o.runPending()
	}
	for i := range o.ctes {
		if c := &o.ctes[i]; c.op != nil && !c.eof { // after an error
			if s := stepsOf(c.op); s != nil {
				s.endSteps()
			}
			c.op.Close()
		}
	}
	if o.ctx != nil {
		o.ctx.pendingDMLCTEs = o.prevPending
	}
	if o.inner != nil {
		if cerr := o.inner.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}

func (o *cteDMLPrefixOp) Next() (TupleSlot, error) {
	slot, err := o.inner.Next()
	switch {
	case err == EOF:
		if !o.drained {
			o.drained = true
			if perr := o.runPending(); perr != nil {
				o.failed = true
				return nil, perr
			}
		}
		return nil, EOF
	case err != nil:
		o.failed = true
	}
	return slot, err
}

// materializedCTEScanOp is CteScan on a CTE that changes data.
type materializedCTEScanOp struct {
	plan *optimizer.MaterializedCTEScan
	from *cteDMLPrefixOp
	cte  *dmlCTE
	idx  int
	// slot is the one slot Next returns, re-pointed at each row (the
	// cteScanOp twin; M0122-0012 slice 38).
	slot MaterializedSlot
}

func newMaterializedCTEScanOp(p *optimizer.MaterializedCTEScan) *materializedCTEScanOp {
	return &materializedCTEScanOp{plan: p}
}

// cteScanOp executes a regular (SELECT) CTE with two modes:
//
//   - Streaming mode: passes rows from child directly, for a self-reference in a
//     recursive term. The rows of a recursive CTE itself are kept (recursiveCTE).
//
//   - Materializing mode (non-recursive CTEs): buffers all rows on first
//     Open(), replays from ctx.CTERowCache on subsequent Open()s. This
//     implements PostgreSQL's CTE optimization-fence: volatile CTEs
//     (e.g. random()) produce the same rows every reference. M0097-0099.
type cteScanOp struct {
	plan      *optimizer.CTEScan
	child     Operator
	streaming bool // true = don't cache; stream from child
	// stable: the body reads no outer value, so its rows live in
	// ctx.CTEStableCache, which no LATERAL re-binding swaps (M0146-0049d2).
	stable bool
	// readsWorkTable: the body depends on the round of a recursive query around it.
	readsWorkTable bool
	// shared has the rows of a recursive query.
	shared *recursiveCTE
	rows   []Row
	idx    int
	// slot is the one slot Next returns, re-pointed at each cached row —
	// PG's CteScan stores every tuple into its single ss_ScanTupleSlot
	// (nodeCtescan.c CteScanNext). The rows themselves live in the CTE
	// cache and outlive the call; only the slot is reused, under the
	// standard per-Next contract the stack-aliased slots of projectOp and
	// indexScanOp already follow. A fresh slot per row was 21 % of TPC-DS
	// Q81's correlated SubPlan, which rescans its CTE once per outer row
	// (M0122-0012 slice 38).
	slot MaterializedSlot
}

func newCteScanOp(p *optimizer.CTEScan, scope *instrumenter) (*cteScanOp, error) {
	// The body builds under the scan's own EXPLAIN ANALYZE scope (nil
	// outside ANALYZE), so the `CTE x` section prints actuals as PG's does
	// (M0122-0021 slice 3); every reference files into the body's one
	// record (scopeStats).
	child, err := buildNode(p.Child, deformBoundNone, scope)
	if err != nil {
		return nil, err
	}
	return &cteScanOp{plan: p, child: child, stable: !optimizer.PlanHasOuterRef(p.Child), readsWorkTable: optimizer.ReadsWorkTable(p.Child)}, nil
}

// cache returns the map this scan's materialisation lives in, creating it
// when create is set: ctx.CTEStableCache for a body that reads no outer
// value, ctx.CTERowCache — which a LATERAL join swaps per outer tuple — for
// one that does.
func (o *cteScanOp) cache(ctx *Context, create bool) map[string][]Row {
	if o.readsWorkTable && o.stable && len(ctx.workTables) > 0 { // until the innermost recursion has its next round
		var t *workTable
		for _, x := range ctx.workTables {
			if t == nil || x.depth > t.depth {
				t = x
			}
		}
		if t.ctes == nil && create {
			t.ctes = make(map[string][]Row)
		}
		return t.ctes
	}
	if o.stable {
		if ctx.CTEStableCache == nil && create {
			ctx.CTEStableCache = make(map[string][]Row)
		}
		return ctx.CTEStableCache
	}
	if ctx.CTERowCache == nil && create {
		ctx.CTERowCache = make(map[string][]Row)
	}
	return ctx.CTERowCache
}

func (o *cteScanOp) Schema() optimizer.Schema { return o.plan.Output() }

// recursiveCTE is a WITH query that calls itself, whose rows are computed when the first
// of its scans needs them (CteScanNext): there may be no end of them.
type recursiveCTE struct {
	op   Operator
	rows []Row
	done bool
}

// row is the i-th row, if there are so many.
func (c *recursiveCTE) row(i int) (Row, bool, error) {
	for i >= len(c.rows) {
		if c.done {
			return nil, false, nil
		}
		slot, err := c.op.Next()
		if err == EOF {
			if err := c.finish(); err != nil {
				return nil, false, err
			}
			continue
		}
		if err != nil {
			return nil, false, err
		}
		c.rows = append(c.rows, cloneRowOwned(slotRow(slot)))
	}
	return c.rows[i], true, nil
}

func (c *recursiveCTE) finish() error {
	if c.done {
		return nil
	}
	c.done = true
	return c.op.Close()
}

func (o *cteScanOp) Open(ctx *Context) error {
	o.shared, o.idx = nil, 0
	switch o.plan.Child.(type) {
	case *optimizer.WorkTableScan:
		o.streaming = true
		return o.child.Open(ctx)
	case *optimizer.RecursiveUnion:
		if !o.stable || o.readsWorkTable {
			o.streaming = true
			return o.child.Open(ctx)
		}
		key := o.plan.DeclKey()
		if o.shared = ctx.recursiveCTEs[key]; o.shared == nil {
			if err := o.child.Open(ctx); err != nil {
				return err
			}
			o.shared = &recursiveCTE{op: o.child}
			if ctx.recursiveCTEs == nil {
				ctx.recursiveCTEs = map[string]*recursiveCTE{}
			}
			ctx.recursiveCTEs[key] = o.shared
		}
		return nil
	}
	// An inlined CTE (PG's inline_cte: one reference, no MATERIALIZED, no
	// volatile function) is an ordinary subquery in PG, which runs its body
	// in-line — there is no second reference to replay for, and a rescan
	// re-executes it. Stream it the same way. M0146-0007.
	if o.plan.Inlined() {
		o.streaming = true
		return o.child.Open(ctx)
	}

	// Key by DECLARATION, not by name: `WITH x` in two disjoint scopes is two
	// declarations that must materialize separately, and keying by "x" made
	// the second replay the first's rows (M0125-0050 — goopg answered 1,1
	// where PG answers 1,2). See planner.CTEScan.DeclKey for why the key is
	// the declaration site rather than the plannedCTE pointer.
	key := o.plan.DeclKey()
	if c := o.cache(ctx, false); c != nil {
		if cached, ok := c[key]; ok {
			// Replay from cache (second or later reference to this CTE).
			o.rows = cached
			o.idx = 0
			return nil
		}
	}
	// First reference: run the child plan and buffer all rows.
	if err := o.child.Open(ctx); err != nil {
		return err
	}
	var rows []Row
	for {
		slot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			o.child.Close()
			return err
		}
		// Clone the row so it survives after child is closed.
		rows = append(rows, cloneRowOwned(slotRow(slot)))
	}
	o.child.Close()
	// Store in cache so subsequent scans can replay.
	o.cache(ctx, true)[key] = rows
	o.rows = rows
	o.idx = 0
	return nil
}

func (o *cteScanOp) Close() error {
	if o.streaming {
		return o.child.Close()
	}
	return nil
}

func (o *cteScanOp) Next() (TupleSlot, error) {
	if o.streaming {
		return o.child.Next()
	}
	var row Row
	more := o.idx < len(o.rows)
	if o.shared != nil {
		var err error
		if row, more, err = o.shared.row(o.idx); err != nil {
			return nil, err
		}
	} else if more {
		row = o.rows[o.idx]
	}
	if !more {
		return nil, EOF
	}
	o.idx++
	o.slot = MaterializedSlot{schema: o.plan.Output(), row: row}
	return &o.slot, nil
}

func (o *materializedCTEScanOp) Schema() optimizer.Schema { return o.plan.Output() }

func (o *materializedCTEScanOp) Open(ctx *Context) error {
	o.idx = 0
	if o.from = ctx.pendingDMLCTEs; o.from != nil {
		for i, n := range o.from.plan.Names {
			if n == o.plan.Name {
				o.cte = &o.from.ctes[i]
				return nil
			}
		}
	}
	return &ExecError{Code: "XX000", Message: fmt.Sprintf("could not find the plan of WITH query %q", o.plan.Name)}
}

func (o *materializedCTEScanOp) Close() error { return nil }

func (o *materializedCTEScanOp) Next() (TupleSlot, error) {
	if o.idx >= len(o.cte.rows) {
		if ok, err := o.from.pull(o.cte); err != nil {
			return nil, err
		} else if !ok {
			return nil, EOF
		}
	}
	row := o.cte.rows[o.idx]
	o.idx++
	o.slot = MaterializedSlot{schema: o.plan.Output(), row: row}
	return &o.slot, nil
}

// queueInserts notes that rows wait to be sent to a server, and says whether
// execPendingInserts will call flush. Outside of a WITH query only the statement
// that queued them has triggers, and it sends them itself.
func queueInserts(ctx *Context, flush func() error) bool {
	if ctx.pendingDMLCTEs == nil {
		return false
	}
	ctx.pendingDMLCTEs.inserts = append(ctx.pendingDMLCTEs.inserts, flush)
	return true
}

// execPendingInserts is ExecPendingInserts: a BEFORE trigger can look for the
// rows that the statement inserted so far.
func execPendingInserts(ctx *Context) error {
	if ctx.pendingDMLCTEs == nil {
		return nil
	}
	list := ctx.pendingDMLCTEs.inserts
	ctx.pendingDMLCTEs.inserts = nil
	for _, flush := range list {
		if err := flush(); err != nil {
			return err
		}
	}
	return nil
}
