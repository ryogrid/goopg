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
		c := &o.ctes[i]
		c.i, c.state = i, queryState(ctx)
		c.rows.reset(ctx, ctx.cteStorage(dmlCTEKey(o.plan.Names[i])))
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
	rows    tupleStore
	eof     bool
	running bool // guards against a CTE that reads itself
}

// dmlCTEKey is the key of a CTE that changes data in Context.CTEStorage.
func dmlCTEKey(name string) string { return "dml:" + name }

// pull gets the next row of c, which is false at the end, and stores it if keep is set.
func (o *cteDMLPrefixOp) pull(c *dmlCTE, keep bool) (ok bool, err error) {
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
	if !keep {
		return true, nil
	}
	return true, c.rows.append(cloneRowOwned(slotRow(slot)))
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
			if ok, err = o.pull(&o.ctes[i], false); err != nil {
				return err
			}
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
		o.ctes[i].rows.close()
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
	rows tupleReader
	// slot is the one slot Next returns, re-pointed at each row (the
	// cteScanOp twin; M0122-0012 slice 38).
	slot MaterializedSlot
}

func newMaterializedCTEScanOp(p *optimizer.MaterializedCTEScan) *materializedCTEScanOp {
	return &materializedCTEScanOp{plan: p}
}

// cteScanOp is CteScan: it returns the rows of a WITH query, which all scans of the
// query share, so that a volatile function in it is called once for each row
// (M0097-0099). A scan streams the rows of its own plan if there is nothing to share:
// for the self-reference in a recursive term and for a query that was inlined.
type cteScanOp struct {
	plan      *optimizer.CTEScan
	child     Operator
	streaming bool
	// stable: the query reads no outer value, so it runs once in the statement
	// (M0146-0049d2).
	stable bool
	// readsWorkTable: it depends on the round of a recursive query around it.
	readsWorkTable bool

	from *cteRows
	idx  int
	rows tupleReader
	// slot is the one slot Next returns, as PG's ss_ScanTupleSlot. A fresh slot per
	// row was 21 % of TPC-DS Q81's correlated SubPlan, which rescans its CTE once
	// per outer row (M0122-0012 slice 38).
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

func (o *cteScanOp) Schema() optimizer.Schema { return o.plan.Output() }

// cteRows are the rows of a WITH query as far as some scan has asked for them
// (CteScanNext).
type cteRows struct {
	op    Operator // nil when it has returned all rows
	store tupleStore
}

// newCTERows opens op for the WITH query with the given key.
func newCTERows(ctx *Context, key string, op Operator) (*cteRows, error) {
	if err := op.Open(ctx); err != nil {
		return nil, err
	}
	c := &cteRows{op: op}
	c.store.reset(ctx, ctx.cteStorage(key))
	return c, nil
}

// pull stores one more row, if there is one.
func (c *cteRows) pull() (bool, error) {
	if c.op == nil {
		return false, nil
	}
	slot, err := c.op.Next()
	if err == EOF {
		return false, c.finish()
	}
	if err != nil {
		return false, err
	}
	return true, c.store.append(cloneRowOwned(slotRow(slot)))
}

func (c *cteRows) finish() error {
	op := c.op
	if op == nil {
		return nil
	}
	c.op = nil
	return op.Close()
}

// cteCache has the WITH queries of one scope by their declaration (CTEScan.DeclKey):
// `WITH x` in two scopes is two queries (M0125-0050).
type cteCache map[string]*cteRows

// close ends the queries that are not in keep too, which is the enclosing scope.
func (c cteCache) close(keep cteCache) error {
	var first error
	for key, r := range c {
		if keep[key] != r {
			if err := r.finish(); first == nil {
				first = err
			}
			r.store.close()
		}
	}
	return first
}

func (o *cteScanOp) Open(ctx *Context) error {
	o.idx = 0
	o.slot.schema = o.plan.Output()
	_, self := o.plan.Child.(*optimizer.WorkTableScan)
	_, recursive := o.plan.Child.(*optimizer.RecursiveUnion)
	once := o.stable && !o.readsWorkTable
	// An inlined CTE (PG's inline_cte: one reference, no MATERIALIZED, no volatile
	// function) is an ordinary subquery in PG. M0146-0007.
	o.streaming = self || recursive && !once || !recursive && o.plan.Inlined()
	if o.streaming {
		return o.child.Open(ctx)
	}
	key := o.plan.DeclKey()
	cache := &ctx.CTERowCache // which a LATERAL join swaps for each outer row
	if once {
		cache = &ctx.startedCTEs
	} else if t := ctx.innermostWorkTable(); o.stable && t != nil {
		cache = &t.ctes // until the recursion has its next round
	}
	if o.from = (*cache)[key]; o.from != nil {
		return nil
	}
	from, err := newCTERows(ctx, key, o.child)
	if err != nil {
		return err
	}
	if !once {
		// The next scan may run where the outer values are others.
		for more := true; more; {
			if more, err = from.pull(); err != nil {
				_ = from.finish()
				from.store.close()
				return err
			}
		}
	}
	if *cache == nil {
		*cache = cteCache{}
	}
	(*cache)[key], o.from = from, from
	return nil
}

func (o *cteScanOp) Close() error {
	o.from = nil
	if o.streaming {
		return o.child.Close()
	}
	return nil
}

func (o *cteScanOp) Next() (TupleSlot, error) {
	if o.streaming {
		return o.child.Next()
	}
	if o.idx >= o.from.store.count {
		if ok, err := o.from.pull(); err != nil {
			return nil, err
		} else if !ok {
			return nil, EOF
		}
	}
	row, err := o.from.store.at(&o.rows, o.idx)
	if err != nil {
		return nil, err
	}
	o.idx++
	o.slot.row = row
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
	if o.idx >= o.cte.rows.count {
		if ok, err := o.from.pull(o.cte, true); err != nil {
			return nil, err
		} else if !ok {
			return nil, EOF
		}
	}
	row, err := o.cte.rows.at(&o.rows, o.idx)
	if err != nil {
		return nil, err
	}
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
