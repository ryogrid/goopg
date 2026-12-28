package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// This file is the Stage-9 (S2c, design bundle D4.2) SubPlan execution
// engine: a per-statement handle that keeps a sublink's inner operator
// tree BUILT across outer rows and re-runs it by the cheapest safe
// mechanism, instead of Build+Open+Close per outer row — the shape
// upstream PostgreSQL never runs (nodeSubplan.c only ever rescans).
//
// It also carries the cacheability gate (the PG-fidelity blocker from
// the bundle review): a correlated sublink whose inner plan contains a
// volatile function or a LockRows node must re-execute per outer row —
// its results may never be served from a value cache. Non-correlated
// sublinks are deliberately NOT gated: an uncorrelated sublink is
// upstream's InitPlan, evaluated once per statement even when volatile
// (make_subplan's initPlan branch has no volatility check), so the
// existing constant-key cache is exactly PG's semantics.

// The handle engine is unconditional. It shipped behind GOOPG_SUBPLAN_RESCAN
// (default on; `=off` restored the pre-Stage-9 Build/Open/Close-per-call
// paths and the CorrSubqOps registry — a lifecycle PG never runs).
// M0147-0036 retired the switch and the legacy paths: no gate, CI or bench
// script ever set it.

// How a handle re-runs its operator tree for a new outer row.
const (
	// rescanReOpen: call Open again on the already-built tree. Every
	// operator on this path is re-Open-safe: indexScanOp detects the
	// re-open and rescans (pre-existing), seqScanOp rewinds in place
	// (Stage 7), limitOp resets its window state (Stage 7), filterOp
	// and projections are stateless, aggregateOp rebuilds from its
	// child on every Open.
	rescanReOpen = iota
	// rescanCloseOpen: Close, then Open. Used for trees containing an
	// operator whose Open is NOT re-entrant (sortOp appends to its
	// buffer; hash joins / MHJ / NLI / window / distinct hold build
	// state) — Close releases everything, Open rebuilds. Still cheaper
	// than a rebuild: the operator tree itself is reused, only its
	// runtime state is reconstructed.
	rescanCloseOpen
	// rescanRebuild: the plan contains a node this file does not
	// model. Fall back to today's behavior — a fresh Build per call —
	// so an unknown operator's lifecycle assumptions are never
	// violated.
	rescanRebuild
	// rescanReplay: the plan is a Materialize, which returns its rows again.
	rescanReplay
)

// subPlanHandle is the per-sublink execution state, keyed by the
// sublink expression's pointer in Context.SubPlanHandles. Handles live
// for the statement; Context.CloseSubPlans tears them down.
type subPlanHandle struct {
	op        Operator
	plan      optimizer.Node
	kind      int
	cacheable bool
	opOpen    bool // op has been Opened and not yet Closed
	built     bool // op is non-nil and usable
	// foreign ends the foreign scans of a plan whose operators stay.
	foreign foreignScanOwner
}

// subPlanExprVolatile reports whether expression e (recursively,
// including nested sublinks' inner plans) contains a call that must
// re-execute per outer row.
//
// Resolution order per FuncCall name: the hardcoded volatile-builtin
// deny list, then the user-routine registry (Volatile "v", or the
// registry default "" which PG treats as VOLATILE). A name in neither
// place is a plain builtin scalar (substring, abs, coalesce-family, …)
// and is treated as non-volatile: goopg's builtins are not registered
// in the catalog routine registry, and refusing to cache on every
// unknown builtin would disable subquery caching wholesale — the
// opposite of PG, whose builtins carry explicit (overwhelmingly i/s)
// provolatile markings.
func subPlanExprVolatile(e optimizer.Expr, ctx *Context) bool {
	vol := false
	optimizer.WalkExprTree(e, func(sub optimizer.Expr) {
		if vol {
			return
		}
		switch x := sub.(type) {
		case *optimizer.MergeActionExpr, *optimizer.MergeWholeRowRef, *optimizer.ReturningExpr:
			vol = true // of the current row, which is no parameter
		case *optimizer.TableOidExpr:
			vol = vol || x.Returned
		case *optimizer.FuncCall:
			name := strings.ToLower(x.Name)
			if catalog.FuncNameIsVolatile(name) {
				vol = true
				return
			}
			// Unmarked is the registry's default, VOLATILE.
			if r := boundRoutine(x, ctx); r != nil && (r.Volatile == "v" || r.Volatile == "") {
				vol = true
			}
		case *optimizer.SubqueryExpr:
			if x.Plan != nil && subPlanContainsVolatile(x.Plan, ctx) {
				vol = true
			}
		case *optimizer.ExistsExpr:
			if x.Plan != nil && subPlanContainsVolatile(x.Plan, ctx) {
				vol = true
			}
		case *optimizer.InExpr:
			if x.Plan != nil && subPlanContainsVolatile(x.Plan, ctx) {
				vol = true
			}
		}
	})
	return vol
}

// subPlanContainsVolatile walks every expression the planner knows how
// to enumerate on n's tree (planner.WalkPlanExprs) looking for volatile
// calls. Expressions on node kinds WalkPlanExprs does not model are not
// seen — the same blind spot today's unconditional result caching has;
// classifySubPlan independently downgrades unknown NODE kinds to
// rescanRebuild, and result caching for those plans keeps today's
// semantics.
func subPlanContainsVolatile(n optimizer.Node, ctx *Context) bool {
	vol := false
	optimizer.WalkPlanExprs(n, func(e optimizer.Expr) {
		if !vol && subPlanExprVolatile(e, ctx) {
			vol = true
		}
	})
	return vol
}

// classifySubPlan walks the inner plan and decides (rescanKind,
// cacheable).
//
//   - Any node kind outside the modelled set → rescanRebuild (never
//     violate an unknown operator's lifecycle).
//   - LockRows anywhere → rescanCloseOpen AND cacheable=false: row
//     locks must stamp for every qualifying outer row (ch.07 M13's
//     FOR-UPDATE case), so neither results nor the operator's drained
//     state may be reused.
//   - Sort / Distinct / WindowAgg / any join family → rescanCloseOpen
//     (their Open is not re-entrant).
//   - Chains of Filter/Project/Aggregate/Limit over SeqScan/IndexScan/
//     Values/GenerateSeries → rescanReOpen; over a keyed single-producer
//     BitmapHeapScan → rescanCloseOpen.
//   - A volatile function anywhere (incl. nested sublinks) →
//     cacheable=false.
func classifySubPlan(n optimizer.Node, ctx *Context) (kind int, cacheable bool) {
	kind = rescanReOpen
	cacheable = true
	var walk func(optimizer.Node)
	walk = func(node optimizer.Node) {
		if node == nil || kind == rescanRebuild {
			return
		}
		switch x := node.(type) {
		case *optimizer.Filter:
			walk(x.Child)
		case *optimizer.SubqueryScan: // a label
			walk(x.Child)
		case *optimizer.Project:
			walk(x.Child)
		case *optimizer.Aggregate:
			walk(x.Child)
		case *optimizer.Limit:
			walk(x.Child)
		case *optimizer.Sort:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Child)
		case *optimizer.IncrementalSort:
			// M0141-S7-exec-b: same classification as Sort — its own oracle
			// (operators_incremental_sort.go) — not audited for bare re-Open
			// safety, so treated identically until it is.
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Child)
		case *optimizer.Distinct:
			// Re-Open-safe since the Stage-9 reset in distinctOp.Open
			// (rows/idx cleared, child re-drained); the tree's kind is
			// then decided by the child.
			walk(x.Child)
		case *optimizer.DistinctOn:
			walk(x.Child)
		case *optimizer.CTEScan: // a recursive query has nodes that are not modelled
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Child)
		case *optimizer.WindowAgg:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Child)
		case *optimizer.LockRows:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			cacheable = false
			walk(x.Child)
		case *optimizer.Join:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Left)
			walk(x.Right)
		case *optimizer.Materialize:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Child)
		case *optimizer.Memoize:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Child)
		case *optimizer.Result:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Child)
		case *optimizer.SetOp:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Left)
			walk(x.Right)
		case *optimizer.NestedLoopIndexJoin:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
			walk(x.Outer)
			walk(x.Inner)
		case *optimizer.BitmapHeapScan:
			// M0146-0015a: a correlated body's outer reference can now be
			// its bitmap probe key, so the keyed single-producer bitmap is a
			// common SubPlan leaf. Same narrowness as planIsIndexScanBased:
			// one BitmapIndexScan producer, whose probe is rebuilt
			// from the key against the current outer binding. Close+Open,
			// not a bare re-Open: openPrep builds a fresh producer on every
			// Open, so re-Opening without Close would leak the previous one.
			// And/Or producers stay unmodelled (rebuild).
			if _, single := x.Outer.(*optimizer.BitmapIndexScan); !single {
				kind = rescanRebuild
				return
			}
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
		case *optimizer.TidScan:
			if kind == rescanReOpen {
				kind = rescanCloseOpen
			}
		case *optimizer.SeqScan, *optimizer.ForeignScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan,
			*optimizer.Values, *optimizer.GenerateSeries, *optimizer.GenerateSubscripts:
			// Leaves. IndexOnlyScan re-Open safety has not been
			// audited; keep it conservative.
			if _, ios := node.(*optimizer.IndexOnlyScan); ios && kind == rescanReOpen {
				kind = rescanCloseOpen
			}
		default:
			kind = rescanRebuild
		}
	}
	if m, ok := n.(*optimizer.Materialize); ok { // keepSubPlanRows
		walk(m.Child)
		kind = rescanReplay
	} else {
		walk(n)
	}
	if cacheable && subPlanContainsVolatile(n, ctx) {
		cacheable = false
	}
	return kind, cacheable
}

// getSubPlanHandle returns (allocating on first use) the handle for
// sublink key whose inner plan is plan.
func getSubPlanHandle(ctx *Context, key optimizer.Expr, plan optimizer.Node) *subPlanHandle {
	if ctx.SubPlanHandles == nil {
		ctx.SubPlanHandles = make(map[optimizer.Expr]*subPlanHandle)
	}
	h, ok := ctx.SubPlanHandles[key]
	if !ok {
		kind, cacheable := classifySubPlan(plan, ctx)
		h = &subPlanHandle{plan: plan, kind: kind, cacheable: cacheable}
		if kind != rescanRebuild {
			h.foreign.begin(ctx, appendForeignScans(nil, plan))
		}
		ctx.SubPlanHandles[key] = h
	}
	return h
}

// subPlanResultCacheable reports whether results of the sublink keyed
// by key (with inner plan `plan`) may be served from a value cache.
// Only meaningful for CORRELATED sublinks — non-correlated ones follow
// InitPlan semantics and cache unconditionally (see the file comment).
func subPlanResultCacheable(ctx *Context, key optimizer.Expr, plan optimizer.Node) bool {
	return getSubPlanHandle(ctx, key, plan).cacheable
}

// acquireSubPlanOp returns an OPEN operator for the sublink's inner
// plan plus a done() the caller must invoke after draining.
//
// Under EXPLAIN ANALYZE the inner plan builds in ctx.explainScope, so the
// SubPlan / InitPlan subtree reports actuals (M0122-0021 slice 3).
//
// The operator is built once per
// statement and re-run per the handle's rescanKind; done() is a no-op —
// the operator stays open, owned by the handle, until CloseSubPlans.
// Counters: the first acquisition and every rescanRebuild count as
// Rebuilds; a reOpen or Close+Open of the retained tree counts as
// Rescans (no Build() ran — Close+Open reconstructs runtime state only,
// which is what upstream's ExecReScan does for hash state too).
func acquireSubPlanOp(ctx *Context, key optimizer.Expr, plan optimizer.Node) (Operator, func(), error) {
	stat := ctx.subPlanStat(key)
	h := getSubPlanHandle(ctx, key, plan)
	noop := func() {}
	if !h.built {
		op, err := buildNode(plan, deformBoundNone, ctx.explainScope)
		if err != nil {
			return nil, nil, err
		}
		h.op = op
		h.built = true
		h.opOpen = false
		stat.Rebuilds++
		if err := h.op.Open(ctx); err != nil {
			_ = h.op.Close()
			h.built = false
			h.op = nil
			return nil, nil, err
		}
		h.opOpen = true
		return h.op, noop, nil
	}

	switch h.kind {
	case rescanReOpen:
		stat.Rescans++
		if err := h.op.Open(ctx); err != nil {
			_ = h.close()
			return nil, nil, err
		}
		h.opOpen = true
	case rescanCloseOpen:
		stat.Rescans++
		if h.opOpen {
			keepHashTables(h.op, true)
			if err := h.op.Close(); err != nil {
				_ = h.close()
				return nil, nil, err
			}
			h.opOpen = false
		}
		if err := h.op.Open(ctx); err != nil {
			_ = h.close()
			return nil, nil, err
		}
		h.opOpen = true
	case rescanReplay:
		r, ok := h.op.(rescannable)
		if !ok || planMaterializeOp(h.op) == nil {
			return nil, nil, fmt.Errorf("SubPlan: no materializeOp was built")
		}
		stat.Rescans++
		if err := r.Rescan(); err != nil {
			_ = h.close()
			return nil, nil, err
		}
	default: // rescanRebuild
		if err := h.close(); err != nil {
			return nil, nil, err
		}
		stat.Rebuilds++
		op, err := buildNode(plan, deformBoundNone, ctx.explainScope)
		if err != nil {
			return nil, nil, err
		}
		h.op = op
		h.built = true
		if err := h.op.Open(ctx); err != nil {
			_ = h.op.Close()
			h.built = false
			h.op = nil
			return nil, nil, err
		}
		h.opOpen = true
	}
	return h.op, noop, nil
}

// close tears down the handle's operator (idempotent).
func (h *subPlanHandle) close() error {
	var err error
	if h.built && h.op != nil {
		keepHashTables(h.op, false)
		err = h.op.Close()
	}
	if ferr := h.foreign.end(); err == nil {
		err = ferr
	}
	h.op = nil
	h.built = false
	h.opOpen = false
	return err
}

// CloseSubPlans closes every SubPlan handle's operator tree and those of the
// WITH queries, and clears the tables. Called at the statement-dispatch teardown seam (simple and
// extended protocol paths); Operator.Close never releases heavyweight
// locks (design bundle ch.04 §10.5), so this is lock-safe at any point
// after execution. Idempotent and nil-safe. The error is the first of a foreign
// scan's end, and one of the statement.
func (c *Context) CloseSubPlans() error {
	if c == nil || len(c.startedCTEs) == 0 && len(c.SubPlanHandles) == 0 {
		return nil
	}
	var first error
	note := func(err error) {
		if first == nil && err != nil {
			first = err
			c.NoteStatementFailed()
		}
	}
	note(c.startedCTEs.close(nil))
	c.startedCTEs = nil
	for _, h := range c.SubPlanHandles {
		note(h.close())
	}
	c.SubPlanHandles = nil
	return first
}
