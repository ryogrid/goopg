package optimizer

import (
	"cmp"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// viewPlanDepth is a goroutine-local-ish counter that prevents infinite
// recursion when planning circular view definitions. Each call to Plan that
// plans a view body increments it; exceeding maxViewPlanDepth returns a
// cycle error instead of growing the stack. Because Go lacks true TLS, we
// use an atomic process-global counter — it's conservative (may incorrectly
// detect "cycles" under extreme parallel planning) but prevents crashes.
// M0097: lock-test circular view (lock_view2 ↔ lock_view3 cycle guard).
var viewPlanDepth atomic.Int32

const maxViewPlanDepth = 64

// PlanError is the planner's structured error. SQLSTATE-style codes
// align with upstream's `errcodes.txt`; the analyzer/executor passes
// them through to the wire-protocol ErrorResponse encoder.
type PlanError struct {
	Pos     int
	Code    string
	Message string
	Hint    string // optional hint message (emitted as 'H' field in wire protocol)
	Detail  string // optional detail message (emitted as 'D' field in wire protocol)
	Context string // of an input function that ran while planning

	literal bool // see IsLiteralError
}

func (e *PlanError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("planner error: %s (byte %d)", e.Message, e.Pos)
	}
	return fmt.Sprintf("%s: %s (byte %d)", e.Code, e.Message, e.Pos)
}

// Plan converts a parser statement into a plan tree. The catalog is
// consulted for name resolution; DDL statements pass through to the
// executor without decomposing here (catalog mutation happens at
// execute time).
// PlanSchemaOnly plans a SELECT statement to determine its output schema but
// suppresses runtime evaluation errors (e.g. division by zero) from constant
// folding. Used by CREATE MATERIALIZED VIEW WITH NO DATA where the query is
// planned only for schema inference and will never be executed.
func PlanSchemaOnly(s *parser.SelectStmt, cat catalog.Catalog) (_ Node, err error) {
	defer planPanicAsError(&err)
	// P0-E8: one planState per top-level statement (planstate.go).
	cat = withPlanState(cat)
	if err := rewriteIndirectionStarTargets(s); err != nil {
		return nil, err
	}
	cat = WithSchemaOnly(cat)
	s, err = analyzeStmt(s, cat)
	if err != nil {
		return nil, err
	}
	if err := checkAggLevels(s, cat); err != nil {
		return nil, err
	}
	// A-01(ii) cut 1: one RTID scope per top-level statement (F1 — the
	// scope is created here, not at the planSelectWithSettings head,
	// which re-runs on every recursion and would fork the counter).
	node, err := planSelectWithSettings(s, cat, DefaultPlannerSettings(), newRtableScope())
	if err != nil {
		// For 22xxx runtime errors (division by zero etc.), planSelect returns
		// the partially-folded plan alongside the error. The schema is still
		// valid — use it for schema inference. The query will never execute.
		if pe, ok := err.(*PlanError); ok && len(pe.Code) >= 2 && pe.Code[:2] == "22" && node != nil {
			return node, nil
		}
		return nil, err
	}
	return node, nil
}

// ResolveIndexPredicate resolves a partial-index WHERE-clause expression
// against the given table's column schema and returns a planner Expr that the
// executor can evaluate via evalExpr. Returns nil if predicate is nil.
// Used by the CREATE INDEX bulk-build path to filter rows for partial indexes.
// Without a catalog the calls of user functions in it are bound at execution
// (BindFuncCall) and have no known type.
func ResolveIndexPredicate(cat catalog.Catalog, predicate parser.Expr, tbl *catalog.Table) (Expr, error) {
	if predicate == nil {
		return nil, nil
	}
	// DDL predicate resolution: no session, and no cost decision is taken
	// from this context, so the planner defaults are the honest value.
	ctx := singleBindingContext(tbl, tbl.Name, DefaultPlannerSettings())
	if cat != nil {
		ctx.cat = withPlanState(cat)
	}
	e, err := resolveExpr(predicate, ctx)
	if err != nil {
		return nil, err
	}
	// As in RelationGetIndexPredicate: the clauses of a query are simplified too.
	return foldValue(e, ctx.cat)
}

// ResolveExprOver resolves an expression of a DDL statement over the given
// tables, a condition when construct names a clause.
func ResolveExprOver(e parser.Expr, cat catalog.Catalog, construct string, tables []*catalog.Table, aliases []string) (Expr, error) {
	var bindings []rangeBinding
	var schema Schema
	for i, t := range tables {
		alias := aliases[i]
		if alias == "" {
			alias = t.Name
		}
		bindings = append(bindings, rangeBinding{table: t, alias: alias, offset: len(schema), sourceIdx: int16(i + 1)})
		schema = append(schema, tableSchemaWithSource(t, int16(i+1))...)
	}
	ctx := newResolveContext(bindings, schema, DefaultPlannerSettings())
	ctx.cat = withPlanState(cat)
	r, err := resolveExpr(e, ctx)
	if err == nil && construct != "" {
		err = coerceToBoolean(cat, &r, construct)
	}
	return r, err
}

// CheckExprOver analyzes the expression as a statement would be: it finds the errors
// about types that ResolveExprOver leaves to the analyzer.
func CheckExprOver(e parser.Expr, cat catalog.Catalog, tables []*catalog.Table, aliases []string) error {
	rels := make([]analyzer.OuterRelation, len(tables))
	for i, t := range tables {
		if rels[i] = (analyzer.OuterRelation{Table: t, Alias: aliases[i]}); aliases[i] == "" {
			rels[i].Alias = t.Name
		}
	}
	return toPlanError(analyzer.NewOuterScope(cat, rels, nil).CheckExpr(e))
}

// planPanicAsError makes a panic of the planner an error of the statement, as
// elog(ERROR) is for PostgreSQL's planner, and logs where it came from.
// Planning changes no data, so the session can go on.
func planPanicAsError(err *error) {
	r := recover()
	if r == nil {
		return
	}
	if i, ok := r.(interrupted); ok {
		*err = i.planError()
		return
	}
	slog.Error("panic in the planner", "panic", r, "stack", string(debug.Stack()))
	*err = &PlanError{Code: "XX000", Message: fmt.Sprint(r)}
}

// Plan is the public planning entry: dispatch to the per-statement
// planner, then run the PARAM_EXEC lowering pass (D4.1,
// subplan_lower.go) exactly once over the finished tree — after every
// rewrite that can remove or reshape sublinks, and with one flat
// param-slot space for the whole statement (nested planSelect calls
// must not each run it, or slot IDs would collide across levels).
func Plan(stmt parser.Stmt, cat catalog.Catalog) (Node, error) {
	return PlanWithSettings(stmt, cat, NestedPlannerSettings(cat, DefaultPlannerSettings()))
}

// NestedPlannerSettings are the settings for a statement that the client did not
// send, such as one in a function: its session's. It is never parallel.
func NestedPlannerSettings(cat catalog.Catalog, settings PlannerSettings) PlannerSettings {
	settings.ParallelStatementOK = false
	settings.readLiteralSettings(cat)
	return settings
}

// PlanWithSettings is Plan with an explicit per-statement planner context.
//
// take2 P2-01. `Plan` keeps its signature because it has thirty call sites and
// most of them (plpgsql, FK checks, DDL) have no session to draw settings from;
// the postmaster converts its own call sites in P2-02, which is itself blocked
// on P2-04 because the plan cache is cross-session and carries no GUC
// fingerprint.
func PlanWithSettings(stmt parser.Stmt, cat catalog.Catalog, plannerSet PlannerSettings) (Node, error) {
	node, _, err := planWithRtableSize(stmt, cat, plannerSet)
	return node, err
}

// PlanWithCost is PlanWithSettings that also reports what cached_plan_cost needs:
// the size of the range table.
func PlanWithCost(stmt parser.Stmt, cat catalog.Catalog, plannerSet PlannerSettings) (node Node, relations int, err error) {
	return planWithRtableSize(stmt, cat, plannerSet)
}

// planWithRtableSize is PlanWithSettings that also reports the statement's
// range-table size — PG's list_length(plannedstmt->rtable) less its RTE_GROUP
// entry, which EXPLAIN reads as es->rtable_size (explain.c ExplainPrintPlan).
// Every RTE consumes one RTID from the statement scope (rtableScope F6:
// FROM relations, subquery / view / VALUES / function entries — pulled up or
// not — partition and inheritance children, sublink and CTE bodies), so the
// scope's allocation count is that size. EXPLAIN needs it because a
// subquery or view RTE leaves no node in a plan whose Subquery Scan was
// pulled up or stripped, yet PG still qualifies upper-node columns
// (`useprefix = es->rtable_size > 1`) for it. M0148-0001e.
func planWithRtableSize(stmt parser.Stmt, cat catalog.Catalog, plannerSet PlannerSettings) (_ Node, _ int, err error) {
	defer planPanicAsError(&err)
	switch stmt.(type) {
	case *parser.BeginStmt, *parser.CommitStmt, *parser.RollbackStmt, *parser.SavepointStmt, *parser.ReleaseSavepointStmt, *parser.RollbackToSavepointStmt:
		// Nothing below concerns them, and they are planned for each execution.
		node, err := planStmtWithSettings(stmt, cat, plannerSet, nil)
		return node, 0, err
	}
	// P0-E8: one planState per top-level statement (planstate.go); a
	// re-entrant call (a view body, EXPLAIN's inner statement, COPY
	// (query)) already carries its statement's and shares it.
	cat = withPlanState(cat)
	st := planStateOf(cat)
	defer func(saved PlannerSettings) { st.settings = saved }(st.settings)
	st.settings = plannerSet
	st.settings.TupleFraction = 0
	outermost := !st.permsTaken
	var perms []RelPermission
	var schemas []parser.ObjectName
	if outermost && !st.schemaOnly { // before anything rewrites the statement
		sp := searchPathOf(cat)
		if sp == nil || !sp.Resolved {
			schemas = parser.SchemaRefs(stmt)
		}
		if sp != nil && sp.Usage != nil {
			defer func(was func(string) bool) { sp.Written = was }(sp.Written)
			names := sync.OnceValue(func() map[string]bool { return parser.BareNames(stmt) })
			sp.Written = func(name string) bool { return names()[name] }
		}
		if err := checkSchemaUsage(schemas, cat); err != nil {
			return nil, 0, err
		}
		var err error
		if perms, err = statementPermissions(stmt, cat); err != nil {
			return nil, 0, err
		}
	}
	st.permsTaken = true
	if _, isExplain := stmt.(*parser.ExplainStmt); !isExplain {
		st.depth++
		defer func() { st.depth-- }()
	}
	st.statement = true
	before := *st
	node, size, err := planPruned(stmt, cat, plannerSet)
	if err == nil && st.parallelUnsafe && plannerSet.MaxParallelWorkersPerGather > 0 && subtreeHasGather(node) {
		*st = before
		plannerSet.MaxParallelWorkersPerGather = 0
		node, size, err = planPruned(stmt, cat, plannerSet)
	}
	if err != nil {
		return node, size, err
	}
	if st.depth == 1 {
		node = placeTargets(node, cat, plannerSet.TupleFraction > 0)
	}
	if outermost {
		if err := stampPermissions(node, append(perms, st.perms...), append(schemas, st.schemas...)); err != nil {
			return nil, 0, err
		}
	}
	if st.unshared {
		if h, ok := node.(permissionHolder); ok {
			h.setPrivate()
		}
	}
	if st.parallelUnsafe {
		if h, ok := node.(permissionHolder); ok {
			h.setSerial()
		}
	}
	return node, size, nil
}

// hasMoreRTEs says that a statement on one relation has other range-table
// entries: subqueries, views, a partition beside its table, or the row that an INSERT without a SELECT has.
func hasMoreRTEs(stmt parser.Stmt, cat catalog.Catalog) bool {
	if _, ok := stmt.(*parser.InsertStmt); ok || parser.HasSubquery(stmt) {
		return true
	}
	hasOwn := func(schema, name string) bool {
		t, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: name})
		return ok && (t.View != nil && !t.IsMatView || t.PartitionMethod != "")
	}
	for name := range parser.BareNames(stmt) {
		if hasOwn("", name) {
			return true
		}
	}
	return slices.ContainsFunc(parser.SchemaRefs(stmt), func(n parser.ObjectName) bool { return hasOwn(n.Schema, n.Name) })
}

// hasModifyingCTE is Query.hasModifyingCTE; the parser allows such a WITH at the top
// of a statement only.
func hasModifyingCTE(w *parser.WithClause) bool {
	return w != nil && slices.ContainsFunc(w.CTEs, func(c *parser.CommonTableExpr) bool { return c.DMLBody != nil })
}

// finishScans gives the scans of a planned tree their conditions, and foreign scans
// their plans. plain is that of planOnce.
func finishScans(node Node, plain bool, cat catalog.Catalog, plannerSet PlannerSettings) (Node, error) {
	st := planStateOf(cat)
	if !plain {
		pushQualsThroughSingleRefCTEs(node)
	}
	canonicalizeDateTimeLiterals(node, plannerSet)
	// M0148-0001k: a restriction on an inheritance / partition appendrel
	// filters at every member scan, as set_append_rel_size gives each
	// child rel its own translated copy (appendrel_pushdown.go).
	node = prunePlan(node, cat)
	if !plain {
		pushAppendRelRestrictions(node)
	}
	if st.fdwErr != nil {
		return nil, st.fdwErr
	}
	if st.foreignLeaves {
		// Before the passes that rewrite expressions, so that the wrappers'
		// expressions take part in them.
		if err := planForeignLeaves(node, cat); err != nil {
			return nil, err
		}
	}
	// M0148-0001c3: a partial index scan drops the restrictions its
	// predicate implies (create_indexscan_plan's qpqual; locking and
	// modifying plans keep them for the EPQ recheck).
	return dropPartialIndexImpliedQuals(cat, node), nil
}

func planOnce(stmt parser.Stmt, cat catalog.Catalog, plannerSet PlannerSettings) (Node, int, error) {
	st := planStateOf(cat)
	// C-19g's remainder: the STATEMENT-shape half of `statementIsParallelSafe`
	// (parallel.go). A bare SELECT is the one shape the post-pass has ever
	// parallelised; every other top-level statement — DML, DDL, utility — is
	// refused there, so it is refused here.
	//
	// This only ever NARROWS. The flag is set by the postmaster's
	// `plannerSettingsFrom`, which is reached exclusively from the top-level
	// statement sites, and it is false in `DefaultPlannerSettings` — so every
	// `optimizer.Plan` caller starts closed. That asymmetry is load-bearing
	// rather than stylistic: a view body is planned by a RE-ENTRANT `Plan`
	// call from inside `planScanRangeVar` (planner.go:3440) and its result
	// becomes a LEAF of the enclosing statement's join search. Deriving the
	// flag here from the statement shape alone marked that body a top-level
	// SELECT, the leaf came back carrying `Finalize -> Gather -> Partial`
	// (TPC-H Q15b).
	// A nested scope must be closed BY DEFAULT, not closed by enumeration.
	switch s := stmt.(type) {
	case *parser.SelectStmt:
		// The one shape that keeps the flag, unless it locks rows on any level
		// (max_parallel_hazard_walker: rowMarks) or has a WITH that changes data
		// (standard_planner). A Gather would also lose the ctid that LockRows needs.
		if selectTreeHasLocking(s) || hasModifyingCTE(s.With) {
			plannerSet.ParallelStatementOK, plannerSet.MaxParallelWorkersPerGather = false, 0
		}
	case *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
		// No part of a statement that changes data is parallel (standard_planner).
		// A Gather would lose the ctid of the rows to change, too.
		plannerSet.ParallelStatementOK, plannerSet.MaxParallelWorkersPerGather = false, 0
	case *parser.ExplainStmt:
		// TRANSPARENT, and this is not a convenience. EXPLAIN plans its
		// inner statement through a recursive `PlanWithSettings` call
		// (planner.go:325) under the SAME settings, precisely so that what a
		// user READS is what the session would execute. Clearing the flag on
		// the wrapper made EXPLAIN show a serial aggregate for a statement
		// that ran the split — measured: with the post-pass stood down, the
		// TPC-H census read 0/22 queries carrying a Gather while the digest
		// arm's Q1 was running 43% faster. The recursion re-tests the inner
		// statement's shape, so nothing is admitted here that a direct
		// SELECT would not be.
	default:
		plannerSet.ParallelStatementOK = false
	}
	// A-01(ii) cut 1: one RTID scope per top-level statement (F1).
	scope := newRtableScope()
	node, err := planStmtWithSettings(stmt, cat, plannerSet, scope)
	if err != nil {
		return nil, 0, err
	}
	// M0125-0035 CTE-body arm: carry a restriction sitting on a
	// single-reference CTE's output through the reference into the body
	// (PG 12+ cte_inline + subquery qual pushdown). Runs from Plan()'s
	// tail because that is the first point where every reference has
	// been planned and plannedCTE.refs is final — an inner scope's pass
	// could see refs==1 while a later sibling subquery adds a second
	// reference to the same shared body.
	// What follows for sublinks, subqueries, sets and joins has nothing to do for a
	// plan that reads one table.
	plain := scope.next == 2 && isPlainPlan(node)
	if node, err = finishScans(node, plain, cat, plannerSet); err != nil {
		return nil, 0, err
	}
	if !plain {
		for _, h := range hashedExistsIn(node) {
			if h.Plan, err = finishScans(h.Plan, false, cat, plannerSet); err != nil {
				return nil, 0, err
			}
		}
		chooseSubPlans(node)
	}
	// M0127-P2.2 RETIRED `reselectDegenerateHashKeys` here. Qual placement
	// (the two passes above plus the per-scope join pass) can pin a hash
	// join's key column to a constant on BOTH inputs, which collapsed the
	// hash table into one bucket (Q78's top spine); that pass worked around
	// it by re-picking the single key pair away from the pinned column. The
	// executor now keys on the FULL equi-pair list (`Join.HashKeys`, P2.1 →
	// `ExecHashKeyPlan`, P2.2), so a pinned column merely contributes
	// nothing to bucket spread — exactly as in PG, where the choice never
	// existed. With nothing to choose there is nothing to re-pick.
	// M0125-0036 (C3): turn a correlated EXISTS that no pass could make a
	// semi-join into a hashable uncorrelated ANY sublink (upstream's
	// convert_EXISTS_to_ANY). Must run AFTER every index-rewriting pass —
	// it synthesises a host-scope ColumnRef out of the body's
	// OuterColumnRef — and BEFORE lowering, which is what would otherwise
	// bind that correlation to a PARAM_EXEC slot.
	if !plain {
		node = rewriteExistsToAny(node)
		node = lowerSubPlanParams(node, &mustPlanState(cat).params)
		attachPartitionPruning(node, cat)
	}
	// B-01c APPLYING half, slice (b): narrow the upper sites whose stamped
	// input target the key-preservation gate passes (upper_narrow_apply.go).
	//
	// Placed HERE, at Plan()'s tail, and not at the stamp site inside
	// planSelect: the rewriters above this line — `rewriteExistsToAny`
	// (which synthesises a host-scope ColumnRef out of a body's
	// OuterColumnRef) and `lowerSubPlanParams` (which rebinds correlated
	// refs to PARAM_EXEC slots) — both change the expressions this pass has
	// to re-base, so running before them would re-base a tree that is then
	// rewritten again. It runs BEFORE `assertSearchedBoundariesIntact` on
	// purpose: that assertion is the independent detector for the coordinate
	// class this pass operates in, and it must see the narrowed tree.
	node = applyUpperNarrowing(node)
	// M0127-P2.1: publish every hash/merge join's FULL equi-pair list on
	// Join.HashKeys. Deliberately the LAST thing Plan() does — the list
	// aliases expressions the passes above rewrite in place, so deriving
	// it after the final rewriter (lowerSubPlanParams, which rebinds
	// correlated refs to PARAM_EXEC slots) is what makes staleness
	// impossible rather than a maintenance obligation on every pass.
	// See join_hash_keys.go.
	fillJoinHashKeys(node, cat)
	// M0127-P5.9-c: the search boundary's coordinate map, re-checked on the
	// FINISHED tree. Every producer-side guard in createplanroot.go runs before
	// the passes that turned out to be able to rewrite the map; this one runs
	// after all of them. A no-op boolean test with `GOOPG_PGSHAPED_DP` off.
	assertSearchedBoundariesIntact(node)
	// M0146-0005w: upstream's setrefs cleans up trivial SubqueryScan nodes
	// LAST (clean_up_removed_plan_level) — a label survives only when the
	// leaf's consumption is non-trivial. Runs after the boundary assert on
	// purpose: the assert verifies the as-planned coordinate map, and this
	// pass removes labelling nodes only.
	// M0146-0005av: an inlined CTE reference PG could not pull up is a
	// subquery RTE there too; wrap it before the strip decides.
	// M0146-0005dn: window run conditions are a subquery_planner decision,
	// made before setrefs strips trivial SubqueryScans.
	if plain {
		if top, ok := chargeTarget(node).(initPlanCharger); ok {
			top.markQueryLevelTop() // as chargeInitPlans
		}
	} else {
		node = pushWindowRunConditions(node)
		var wrappedCTE bool
		node, wrappedCTE = wrapInlinedCTEScans(node)
		// M0146-0093: an appendrel's members PG keeps as subquery RTEs get
		// their "*SELECT* n" SubqueryScan, before the renumbering that reads
		// the levels the wrappers mark and the strip that decides them.
		flattenAppendRels(node)
		wrapAppendRelMembers(node)
		// M0146-0005df: renumber RTIDs into PG's flattened range-table order
		// while the SubqueryScan wrappers still mark the levels PG keeps.
		renumberRTIDsFlatRtableOrder(node, scope.pulledViews(), scope.rtableOrder())
		// M0146-0005dr: SS_charge_for_initplans — each query level's top node
		// carries its initPlans' cost. Before the strip, while the Subquery Scan
		// wrappers still mark the levels PG keeps; EXPLAIN's own inner
		// statement is charged by its recursive call.
		if _, isExplain := stmt.(*parser.ExplainStmt); !isExplain {
			chargeInitPlans(node)
		}
		node = stripTrivialSubqueryScans(node, scope.derivedSubtrees, wrappedCTE)
		// M0146-0091: setrefs walks every subplan too — strip inside each
		// sublink / InitPlan body, which hang off expressions the pass above
		// does not follow.
		stripSublinkBodies(node, scope.derivedSubtrees, wrappedCTE)
	}
	// M0146-0034: record which index scan carries the ORDER BY, for the
	// parallel post-pass that runs on this plan without the statement.
	markIndexOrderRelied(node, stmt)
	if !plain {
		node = gateAppendMembers(node)
	}
	if st.foreignLeaves && plannerSet.EnableAsyncAppend {
		markAsyncAppends(node, cat)
	}
	// markTargetListOrigins: resorigtbl / resorigcol of a SELECT's output,
	// for RowDescription (M0149-0001h1a40).
	if sel, ok := stmt.(*parser.SelectStmt); ok {
		stampTargetOrigins(sel, node, cat)
	}
	return node, int(scope.next-1) - st.prune.dropped + st.prune.excluded, nil
}

// isPlainPlan says that n reads one table, without sublinks.
func isPlainPlan(n Node) bool {
	for {
		if len(NodeSublinks(n)) > 0 {
			return false
		}
		switch x := n.(type) {
		case *Update:
			if x.Tree == nil || x.Tree.foreign {
				return false
			}
			n = x.Child
		case *Delete:
			if x.Tree == nil || x.Tree.foreign {
				return false
			}
			n = x.Child
		case *LockRows:
			n = x.Child
		case *Project:
			n = x.Child
		case *Filter:
			n = x.Child
		case *Sort:
			n = x.Child
		case *Limit:
			n = x.Child
		case *Aggregate:
			if x.PartialSource != nil {
				return false
			}
			n = x.Child
		case *SeqScan, *IndexScan, *IndexOnlyScan, *TidScan:
			return true
		default:
			return false
		}
	}
}

func planStmt(stmt parser.Stmt, cat catalog.Catalog) (Node, error) {
	return planStmtWithSettings(stmt, cat, DefaultPlannerSettings(), nil)
}

// withInsertDefaults puts the columns' defaults in the place of DEFAULT in VALUES
// and in ON CONFLICT DO UPDATE (rewriteValuesRTE), and fills up short rows. It
// changes a copy: a prepared statement is planned again, and then the defaults can
// be others.
func withInsertDefaults(s *parser.InsertStmt, cat catalog.Catalog) (*parser.InsertStmt, error) {
	copied := *s
	copied.Rows = slices.Clone(s.Rows)
	copied.Columns = slices.Clip(s.Columns)
	s = &copied
	if err := rewriteInsertDefaultMarkers(s, cat); err != nil {
		return nil, err
	}
	if target, ok := cat.LookupTable(parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name}); ok && s.OnConflict != nil {
		oc := *s.OnConflict
		var err error
		if oc.UpdateSet, err = defaultAssignments(oc.UpdateSet, target, cat); err != nil {
			return nil, err
		}
		s.OnConflict = &oc
	}
	return s, nil
}

// withUpdateDefaults does so for SET.
func withUpdateDefaults(s *parser.UpdateStmt, cat catalog.Catalog) (*parser.UpdateStmt, error) {
	target, ok := cat.LookupTable(parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})
	if !ok {
		return s, nil
	}
	set, err := defaultAssignments(s.Set, target, cat)
	if err != nil {
		return nil, err
	}
	copied := *s
	copied.Set = set
	return &copied, nil
}

func planStmtWithSettings(stmt parser.Stmt, cat catalog.Catalog, plannerSet PlannerSettings, scope *rtableScope) (Node, error) {
	cat = withPlanState(cat) // P0-E8: idempotent; a direct caller still gets one scope below
	switch s := stmt.(type) {
	case *parser.SelectStmt:
		// Rewrite `(srf(...)).*` target-list indirection-stars into
		// FROM-clause SRF references before the analyzer runs. The
		// analyzer has no IndirectionStar handler — moving the
		// rewrite here keeps the downstream pipeline free of the new
		// AST node. M0103-0008 probe-survival.
		if err := rewriteIndirectionStarTargets(s); err != nil {
			return nil, err
		}
		s, err := analyzeStmt(s, cat)
		if err != nil {
			return nil, err
		}
		if err := checkAggLevels(s, cat); err != nil {
			return nil, err
		}
		return planSelectWithSettings(s, cat, plannerSet, scope)
	case *parser.InsertStmt:
		s, err := withInsertDefaults(s, cat)
		if err != nil {
			return nil, err
		}
		s, err = analyzeStmt(s, cat)
		if err != nil {
			return nil, err
		}
		if err := checkAggLevels(s, cat); err != nil {
			return nil, err
		}
		// EX3-03 cut 1 (F2): DML statements receive the session settings —
		// INSERT…SELECT, UPDATE…FROM and DELETE…USING all run join searches
		// and subquery interiors that must price in the statement's currency.
		// Scoping DML out was the alternative; the join-bearing shapes above
		// are why threading won.
		return planInsert(s, cat, plannerSet, scope)
	case *parser.UpdateStmt:
		s, err := withUpdateDefaults(s, cat)
		if err != nil {
			return nil, err
		}
		s, err = analyzeStmt(s, cat)
		if err != nil {
			return nil, err
		}
		if err := checkAggLevels(s, cat); err != nil {
			return nil, err
		}
		// B-12f: the UPDATE statement's settings ride along so the
		// multi-assign subquery site (applyUpdateAssign) prices under
		// the session's GUCs via ctx.settings.
		return planUpdate(s, cat, plannerSet, scope)
	case *parser.DeleteStmt:
		s, err := analyzeStmt(s, cat)
		if err != nil {
			return nil, err
		}
		if err := checkAggLevels(s, cat); err != nil {
			return nil, err
		}
		return planDelete(s, cat, plannerSet, scope)
	case *parser.MergeStmt:
		if err := checkAggLevels(s, cat); err != nil {
			return nil, err
		}
		// EX3-03 cut 1 (F2): MERGE's USING source routinely holds a join
		// tree, so it threads settings like the other DML entry points.
		return planMerge(s, cat, plannerSet, scope)

	case *parser.CreateTableStmt, *parser.DropTableStmt,
		*parser.CreateIndexStmt, *parser.DropIndexStmt,
		*parser.CreateViewStmt, *parser.DropViewStmt,
		*parser.TruncateStmt, *parser.AlterTableStmt,
		*parser.CreateFunctionStmt, *parser.DropFunctionStmt, *parser.AlterFunctionStmt,
		*parser.CreateProcedureStmt, *parser.DropProcedureStmt,
		*parser.CreateTriggerStmt, *parser.DropTriggerStmt, *parser.AlterTriggerRenameStmt,
		*parser.CreatePolicyStmt, *parser.DropPolicyStmt, *parser.DropOwnedStmt,
		*parser.CreateRuleStmt, *parser.DropRuleStmt, *parser.AlterRuleRenameStmt,
		*parser.DropCompatStmt,
		*parser.CreateSequenceStmt, *parser.AlterSequenceStmt,
		*parser.CreateMatViewStmt, *parser.RefreshMatViewStmt,
		*parser.CompatNoopStmt, *parser.RoleStmt,
		*parser.CreateFdwStmt, *parser.AlterFdwStmt,
		*parser.CreateForeignServerStmt, *parser.AlterForeignServerStmt,
		*parser.CreateUserMappingStmt, *parser.AlterUserMappingStmt, *parser.DropUserMappingStmt,
		*parser.ImportForeignSchemaStmt,
		*parser.CommentOnStmt,
		*parser.CreateStatisticsStmt,
		*parser.AlterStatisticsStmt,
		*parser.AlterSchemaStmt,
		*parser.AlterLargeObjectOwnerStmt,
		*parser.LockTableStmt,
		*parser.CreateTypeStmt, *parser.AlterTypeStmt, *parser.DropTypeStmt,
		*parser.CreateDomainStmt, *parser.DropDomainStmt, *parser.AlterDomainStmt,
		*parser.AlterTSConfigStmt, *parser.AlterTSDictStmt,
		*parser.CreateAggregateStmt,
		*parser.CreateExtensionStmt, *parser.AlterExtensionStmt, *parser.AlterExtensionSchemaStmt,
		*parser.AlterExtensionContentsStmt, *parser.LoadStmt,
		*parser.CreateCollationStmt, *parser.AlterCollationStmt, *parser.AlterOpClassStmt, *parser.AlterConversionStmt,
		*parser.CreateTablespaceStmt, *parser.DropTablespaceStmt, *parser.AlterTablespaceStmt,
		*parser.CreateOpClassStmt, *parser.AlterOperatorSetStmt, *parser.AlterOpFamilyAddStmt,
		*parser.AlterOpFamilyDropStmt,
		*parser.CreateEventTriggerStmt, *parser.AlterEventTriggerStmt,
		*parser.CreateAccessMethodStmt,
		*parser.CreateLanguageStmt,
		*parser.AlterDefaultPrivilegesStmt:
		return &DDL{pos: stmt.Pos(), Stmt: stmt}, nil

	case *parser.CreatePublicationStmt, *parser.DropPublicationStmt,
		*parser.CreateSubscriptionStmt, *parser.DropSubscriptionStmt,
		*parser.AlterPublicationOwnerStmt, *parser.AlterPublicationRenameStmt, *parser.AlterPublicationTablesStmt, *parser.AlterPublicationOptionsStmt, *parser.AlterSubscriptionOwnerStmt,
		*parser.AlterSubscriptionEnableStmt, *parser.AlterSubscriptionConnectionStmt, *parser.AlterSubscriptionRenameStmt, *parser.AlterSubscriptionSkipStmt, *parser.AlterSubscriptionSetStmt, *parser.AlterSubscriptionPublicationsStmt:
		// M0008 logical-replication DDL flows through DDL too;
		// the executor's DDL operator handles them by mutating
		// the runtime's *catalog.PubSub registry. See
		// docs/design/0008-0003-publication-subscription-ddl.md.
		return &DDL{pos: stmt.Pos(), Stmt: stmt}, nil

	case *parser.DoStmt:
		// DO $$ body $$ — anonymous PL/pgSQL block. M0097-0003.
		return &DDL{pos: stmt.Pos(), Stmt: stmt}, nil

	case *parser.BeginStmt:
		return &Transaction{pos: s.Pos(), Verb: TxBegin, IsolationLevel: s.IsolationLevel, ReadOnly: s.ReadOnly, ReadWrite: s.ReadWrite, Deferrable: s.Deferrable}, nil
	case *parser.CommitStmt:
		return &Transaction{pos: s.Pos(), Verb: TxCommit}, nil
	case *parser.RollbackStmt:
		return &Transaction{pos: s.Pos(), Verb: TxRollback}, nil
	case *parser.SavepointStmt:
		return &Transaction{pos: s.Pos(), Verb: TxSavepoint, Name: s.Name}, nil
	case *parser.ReleaseSavepointStmt:
		return &Transaction{pos: s.Pos(), Verb: TxRelease, Name: s.Name}, nil
	case *parser.RollbackToSavepointStmt:
		return &Transaction{pos: s.Pos(), Verb: TxRollbackTo, Name: s.Name}, nil

	case *parser.VacuumStmt, *parser.AnalyzeStmt,
		*parser.ShowStmt, *parser.SetStmt, *parser.ResetStmt, *parser.AlterSystemStmt,
		*parser.ReindexStmt, *parser.ClusterStmt,
		*parser.SetTransactionStmt, *parser.SetConstraintsStmt,
		*parser.PrepareStmt, *parser.ExecuteStmt, *parser.DeallocateStmt,
		*parser.DiscardStmt:
		return &Utility{pos: stmt.Pos(), Stmt: stmt}, nil

	case *parser.CheckpointStmt:
		return &Checkpoint{pos: s.Pos()}, nil

	case *parser.ExplainStmt:
		// M0018-0003 lifts the Stage A ANALYZE rejection: the
		// executor's explainOp now drives the inner plan
		// through an instrumentation wrapper and reports actual
		// rows/loops/timing per node.
		//
		// EXPLAIN DECLARE c CURSOR FOR <query> explains the cursor's
		// underlying query, mirroring PG's ExplainOneUtility →
		// ExplainOneQuery dispatch for a DeclareCursorStmt. The cursor
		// is never created; only its query is planned and rendered.
		explainInner, isCursor := s.Inner, false
		if dc, ok := explainInner.(*parser.DeclareCursorStmt); ok {
			explainInner = dc.Query
			plannerSet = plannerSet.ForCursor()
			isCursor = true
		}
		// take2 P2-02: EXPLAIN must plan its inner statement under the SAME
		// settings as the statement itself, or `SET random_page_cost = …;
		// EXPLAIN …` shows the costs of a plan the session would not get.
		// This was the gap that made the live probe show unchanged costs while
		// every unit test passed — EXPLAIN is the only way a user OBSERVES a
		// cost, so of all the recursive entry points this is the one that must
		// not default.
		plannerSet.Verbose = s.Options.Verbose
		planStart := time.Now()
		inner, rtableSize, err := planWithRtableSize(explainInner, cat, plannerSet)
		if err != nil {
			return nil, err
		}
		planningNs := time.Since(planStart).Nanoseconds()
		if h, ok := inner.(permissionHolder); ok && isCursor {
			h.setSerial()
		}
		if rtableSize == 1 && hasMoreRTEs(explainInner, cat) {
			rtableSize = 2 // what was pulled up is still in the range table
		}
		return &Explain{pos: s.Pos(), Options: s.Options, Child: inner, PlanningNs: planningNs, RtableSize: rtableSize}, nil

	case *parser.CopyStmt:
		// EX3-03 cut 1: COPY (SELECT …) plans a full SELECT, so it threads
		// the statement's settings like every other SELECT-bearing path.
		return planCopy(s, cat, plannerSet, scope)

	case *parser.CallStmt:
		return planCall(s, cat)
	}
	return nil, &PlanError{
		Pos:     stmt.Pos(),
		Code:    "0A000", // feature_not_supported
		Message: fmt.Sprintf("unsupported statement type %T", stmt),
	}
}

func toPlanError(err error) error {
	if ae, ok := err.(*analyzer.AnalyzeError); ok {
		return &PlanError{Pos: ae.Pos, Code: ae.Code, Message: ae.Message, Hint: ae.Hint, Detail: ae.Detail}
	}
	return err
}

// sortByNullsFirst computes the effective NullsFirst flag for a parser.SortBy.
// PostgreSQL defaults: ASC → NULLS LAST (false), DESC → NULLS FIRST (true).
func sortByNullsFirst(sb parser.SortBy) bool {
	if sb.NullsFirst != nil {
		return *sb.NullsFirst
	}
	return sb.Desc // DESC default: nulls first; ASC default: nulls last
}

// resolveContext holds the per-statement name-resolution scope.
//
// v0 only supports single-relation FROM clauses, so this is just one
// table plus its emitted Schema; multi-table joins extend this with
// a per-RangeVar list.
type resolveContext struct {
	table  *catalog.Table
	alias  string
	schema Schema // schema produced by the input scan
	// bindings keeps every FROM-clause relation in output-column order.
	bindings []rangeBinding
	// pulledDerived / pulledQuals: the FROM-clause subqueries pulled up into
	// this scope's join search (derivedpullup.go, M0146-0028) — the name view
	// of each (its alias and output columns, resolved to the body columns
	// they rename) and the bodies' resolved WHERE conjuncts, ANDed into this
	// scope's WHERE by planSelect.
	pulledDerived []*pulledDerivedRel
	// pullupModes holds the sublinks that are not to be pulled up as flat lists
	// of relations, by body (demotePullup); opaqueFrom says that the FROM clause
	// is one leaf (searchAboveFrom).
	pullupModes map[pullupKey]pullupMode
	opaqueFrom  bool
	// draftExists are the conditions of WHERE that are an EXISTS, while it is resolved.
	draftExists []*parser.ExistsExpr
	// repeatPullup pulls the sublinks up again without the one that the search
	// refused. false if there is none.
	repeatPullup func() bool
	// foreignNeed and foreignRTLen are what the query reads and the length of its
	// range table, for foreign scans (annotateForeignLeaves).
	foreignNeed  *foreignNeed
	foreignRTLen int
	// foreignRels are the relations with the members of which numberMembers began.
	foreignRels []fromRel
	// foreignBodies are the entries of the subqueries of FROM that the query keeps.
	foreignBodies []foreignRTBody
	// rtable is what numberRelations made of the statement.
	rtable *foreignRTable

	pulledQuals   []Expr
	// pulledQualCtx maps each top-level conjunct of a pulled body's WHERE
	// to the body context it was resolved in (M0146-0028f). The jointree
	// sublink pull-up binds a sublink in that conjunct against it — PG runs
	// pull_up_sublinks on the subquery before splicing it — because the
	// body's relations are hidden from the statement's own name lookup.
	pulledQualCtx map[Expr]*resolveContext
	// cat threads the catalog through so subexpression rewrites
	// (currently subquery planning) can recurse into Plan() without
	// every helper taking it as a separate argument. Populated by
	// the top-level planSelect; nil for utility contexts that
	// don't need catalog access.
	cat catalog.Catalog
	// parent is set when this resolveContext is for a subquery —
	// used by resolveColumnRef to walk up the lexical scope when
	// a column doesn't resolve locally. Implements upstream's
	// Var.varlevelsup by counting how many parent links to walk.
	// nil for the top-level SELECT.
	parent *resolveContext
	// groupingSetsWrapAll is pull_up_simple_subquery's
	// `if (parse->groupingSets) rvcontext.wrap_option = REPLACE_WRAP_ALL`
	// (prepjointree.c) for this statement's pulled sublink bodies: under real
	// grouping sets PG wraps every pulled output in a PlaceHolderVar, so a
	// semijoin's RHS operand is no plain Var — reduce_unique_semijoins cannot
	// prove it unique and create_unique_path cannot take its free NOOP arm
	// (M0146-0177/0179, TPC-DS Q70). Set before the sublink pull-up.
	groupingSetsWrapAll bool
	// settings is the per-statement planner context (plannersettings.go).
	//
	// It is resolved DIRECTLY, never by walking `parent`: `parent` is assigned
	// after construction from the package-level `planParent`, whose own comment
	// records that it is goroutine-thread-unsafe, so a parent walk could read a
	// concurrently-planning session's settings and silently produce a plan
	// costed with another connection's GUCs. Every path that reaches a cost
	// site stamps this field itself.
	settings PlannerSettings
	// lateralSibling marks a lateral context that is at the SAME
	// correlated-subquery nesting level as its parent — it extends
	// the current FROM-clause scope horizontally, not vertically.
	// resolveColumnRef does NOT increment the level counter when
	// walking through a lateralSibling context, so OuterColumnRef
	// nodes get the correct level for the executor's OuterRows stack.
	// M0097-0065.
	lateralSibling bool
	// allowMergeAction enables resolution of merge_action() FuncCall to
	// MergeActionExpr in MERGE RETURNING context. M0100-0007.
	allowMergeAction bool

	// havingAgg, when non-nil, marks this context as the outer parent
	// for a HAVING clause subquery. Aggregate function calls that match
	// entries in havingAgg.aggregateByKey are "outer aggregate refs" —
	// they reference the pre-computed value for the current group — and
	// are replaced with OuterColumnRef pointing to the aggregate output
	// column. Without this, the executor pushes the aggregate *output*
	// row (fewer columns than the input) and resolving the outer column
	// ref at its input-schema index fails with "out of range". M0097-0035.
	havingAgg *aggregateSurface

	// joinlist is what `deconstruct_jointree` decided about this FROM
	// clause: which of its relations belong to ONE join search problem and
	// which are subproblems planned separately (collapse.go, 03 §6). Its
	// leaf indices subscript `bindings` directly, which is why it is
	// computed in `planFromClause`/`planFromRangeVars` beside the bindings
	// rather than re-derived later from a parse tree that is no longer in
	// scope — those are the only two places where the FROM order and the
	// binding order are the same walk.
	//
	// M0127-P5.8: nil in every context that is not a FROM clause (subquery
	// scopes, ON CONFLICT's `excluded`, DML targets), and read by
	// `tryPGShapedJoinSearch` (joinsearchseam.go) since P5.9-b.
	joinlist joinlist

	// joinInfoList is root->join_info_list: every SpecialJoinInfo built
	// during jointree deconstruction, in bottom-up order. Populated by
	// deconstructJointree and consumed by join_is_legal (P1.2+). M0128-P1.1.
	joinInfoList []*SpecialJoinInfo

	// jtPullup is the jointree pipeline's sublink pull-up record
	// (M0145-0003, jointreepullup.go): WHERE-clause EXISTS/NOT-EXISTS
	// bodies bound against a provisional scope and converted to
	// semi/anti leaf entries for the one join-search problem. nil on
	// the legacy pipeline and on every scope the pull-up pass declined
	// — the seam reads it inside tryPGShapedJoinSearch, where the
	// emitting prefix's real leaf count is known.
	jtPullup *jtPullup
	// onSublinks are the sublinks in ON clauses that it can take.
	onSublinks []onSublink

	// jtScope is the jointree pipeline's leaf/link record table
	// (M0145-0005 slice 3, jointreescope.go): what planFromItem
	// attached and what each join's leaf range is, recorded at
	// construction time so the seam's extractScopeLeaves builds the
	// same tuple extractSearchLeaves derives by walking the node
	// chain. Pinned to the chain it was built beside (root); nil for
	// contexts that did not come out of planFromClause's FromExprs
	// arm (planFromRangeVars, DML, subquery scopes).
	jtScope *jtScopeTable

	// appendrelMember marks this resolveContext as a UNION ALL
	// appendrel's MEMBER scope (M0145-0004): the member plans through
	// the join search even for a single-leaf FROM, so its searched rel
	// carries the PartialPathlist the parent's SETOP rel picks from
	// (allpaths.c:1412-1453's per-child choice). The seam reads it to
	// lower the one-relation floor `minSearchRels()` imposes —
	// upstream has no such floor at all (set_base_rel_pathlists runs
	// for every base rel). Set only inside planSelectImpl for a scope
	// that arrived carrying plannerSet.appendrelMember; cleared for
	// deeper scopes by the same one-level bound.
	appendrelMember bool
	// droppedAggs is Aggregate.DroppedAggs.
	droppedAggs bool
	// appendrelOtherMember narrows appendrelMember to a member PG pulls up
	// into the parent query, so its one relation is RELOPT_OTHER_MEMBER_REL
	// and skips compute_parallel_worker's size cutoffs (M0146-0132).
	appendrelOtherMember bool

	// existsSublinkBody marks this resolveContext as the scope of an EXISTS body
	// (PlannerSettings.existsSublinkBody).
	existsSublinkBody bool

	// antiForcedNullCols: the "table\x00column" keys whose IS NULL conjunct
	// forced a LEFT->ANTI conversion reduceOuterJoins (reduce_outer_joins.go)
	// transplanted in this statement (R40/K69). Those conjuncts must not
	// reach resolveExpr — the ANTI join's Output() (plan.go) no longer
	// carries the nullable side's columns, and PG's own reduce_outer_joins
	// drops the identical conjuncts for the identical reason (prepjointree.c:
	// "must be removed to prevent bogus selectivity calculations"). Column
	// keys, not table names: PG's ANTI rule is var-granular, so one column of
	// a table may force the conversion while others keep filtering. Nil in
	// every context that is not a top-level FROM clause, same convention
	// as joinlist/joinInfoList above.
	antiForcedNullCols map[string]bool
	// usedTests are conjuncts of WHERE clauses that a join of a pulled body has used
	// up in the same way.
	usedTests map[parser.Expr]bool
	// reducedFrom is the statement's FROM list with reduce_outer_joins'
	// verdicts applied (planFromClauseItems), for readers that need the
	// joins as the deconstruction sees them. The AST keeps the written
	// types (M0146-0005bn); nil when the FROM walk did not run.
	reducedFrom []parser.FromExpr

	// tupleFraction is `PlannerInfo.tuple_fraction`: how much of the result
	// will actually be fetched, which decides whether a fast-start path may
	// win at the search root (`finalPath`) and whether one is worth keeping
	// at all (`RelOptInfo.ConsiderStartup`).
	//
	// It lives on the context for the same reason `joinlist` does — the join
	// search runs from `tryJoinSearch` / `runJoinSearchBelowPinned`, neither of
	// which is handed the statement — and it is set where PG sets it, before
	// the first rel exists. 0 (fetch everything) in every context that is not
	// a top-level FROM clause. M0127-P5.9-b; see `searchTupleFraction`.
	tupleFraction float64

	// rootCheapestTotal is set when an aggregate stage sits between the join
	// search and the final rel (M0146-0150). PG applies the tuple fraction
	// only at final_rel (get_cheapest_fractional_path, planner.c): the
	// grouping step consumes the scan/join rel through its
	// cheapest_total_path (create_grouping_paths' hashed and plain arms) and
	// each presorted path (its sorted arm). So the search root hands up
	// CheapestTotal there, while the fraction still drives ConsiderStartup.
	rootCheapestTotal bool

	// queryPathkeys is `PlannerInfo.query_pathkeys`: the ordering the
	// statement itself wants from the scan/join level, in this context's
	// binding coordinates (C-07/P3-06, querypathkeys.go). Derived by
	// `deriveQueryPathkeys` at the same two points `tupleFraction` is fixed,
	// and for the same reason: the ORDER BY / GROUP BY clauses are not
	// resolved into SortKeys until far below the search. Empty in every
	// context that is not a top-level FROM clause.
	queryPathkeys    []PathKey
	queryPathkeysCut bool // the statement wants more (queryPathkeySets.cut)
	target           targetCost // of the scan or join (scanJoinTarget)
	selectColumns    []*parser.ColumnRef
	lateTarget       targetCost // what it leaves for the sorted rows
	resolved         map[parser.Expr]Expr // select-list entries with sublinks (selectListTarget)
	// groupPathkeys / distinctPathkeys are `PlannerInfo.group_pathkeys` and
	// `distinct_pathkeys`, from the same derivation (M0146-0223):
	// truncate_useless_pathkeys keeps a join ordering that either can use,
	// whichever list became query_pathkeys.
	groupPathkeys    []PathKey
	distinctPathkeys []PathKey

	// neededCols / neededColsKnown: the statement's needed-column set,
	// computed once per `planSelect` (pathindexonlyneed.go) and handed to the
	// join-order search so `addIndexOnlyPaths` can answer `check_index_only`
	// and the search boundary can license padded holes (M0134-0187).
	neededCols      map[string]bool
	neededColsKnown bool

	// outputCols / outputColsKnown: the statement's above-tree needed-column
	// set (outputColumnNames, pathindexonlyneed.go), computed beside
	// neededCols. Take2 P4-01 Slice 3: the union needed above the scan/join
	// tree from which per-joinrel keep-sets derive. Unknown (or nil) means
	// "narrow nothing beyond the statement-wide set".
	outputCols      map[string]bool
	outputColsKnown bool

	// pinAbove marks a context whose join search runs below a pinned
	// semi/anti spine (runJoinSearchBelowPinned): the spine's quals and
	// retained filters read the searched subtree's output from above, so
	// parent-aware narrowing is declined there. Take2 P4-01 Slice 3.
	pinAbove bool

	// upper is this planning scope's upper-relation registry (upperrel.go,
	// take3 C-11): `PlannerInfo.upper_rels`, constructed once per
	// `planSelectWithSettings` and stamped on the contexts that function
	// builds directly. The stage builders (`buildAggregateStage`,
	// `buildWindowStage`) return contexts of their own without it, which
	// is why the ORDERED producer (C-12) reads the function-local registry
	// rather than this field: the field is the carrier for readers that
	// only hold a context. Nil in every context that is not a planning
	// scope of its own.
	upper *upperRels

	// rtScope is the statement's rtableScope (A-01(ii) cut 2): the
	// allocator that hands out statement-unique range-table identities
	// (RTIDs, PostgreSQL's varno analogue). Stamped explicitly wherever
	// a scope is at hand (planSelectWithSettings' top context, DML
	// contexts, FROM-clause lateral contexts); everywhere else it is
	// read via rtableScopeFrom, which walks the parent chain. A pointer
	// field copies fine across *lateralCtx struct copies — never store
	// the scope by value. Nil means "no scope in reach" (utility
	// contexts, unthreaded paths) and degrades to RTID 0, i.e. today's
	// rendering; it is never created outside Plan()/PlanSchemaOnly/
	// PlanWithSettings (review F1).
	rtScope *rtableScope
}

type rangeBinding struct {
	table  *catalog.Table
	alias  string
	offset int // first output-column index for this relation
	// base, if set, is the table that table shows under other names. Plans use
	// the names of base.
	base *catalog.Table
	// star, if set, lists the columns of `*` and of the whole row, which are
	// in another order than table's.
	star []int
	// viewCols are the columns that table does not have: star has -1-i for the
	// i-th.
	viewCols []viewColumn
	// returns and returnsOID are the composite type that a function in FROM returns.
	returns    string
	returnsOID uint32
	// scalar marks a function in FROM whose result is no row: the name of the
	// relation means its one column (makeWholeRowVar with allowScalar).
	scalar bool
	// neverNull: no outer join of the statement can replace the row by NULLs. It is
	// not set while the FROM clause itself is planned.
	neverNull bool
	// view marks a target that is a view: it has no system columns, though table
	// is its base table.
	view bool
	// qualifiedOnly hides this binding from the unqualified
	// column-resolution path AND restricts qualified matches to
	// alias-only (never via the underlying table's catalog name).
	// Used by ON CONFLICT DO UPDATE (M0017-0002) to wire the
	// `excluded` pseudo-table — same `*catalog.Table` as the
	// target — without making bare `col` ambiguous or letting
	// `<target>.col` accidentally match the excluded side.
	// Mirrors the analyzer's scopeRel.qualifiedOnly.
	qualifiedOnly bool
	// blockOriginalName makes using the underlying table's catalog name
	// (rather than the alias) a hard error. Set in DELETE when an explicit
	// alias is provided: "DELETE FROM t AS a WHERE t.col" must fail.
	// M0097-0003.
	blockOriginalName bool
	// usingHidden lists column names that are hidden from unqualified lookup
	// because they were supplied in a JOIN USING clause and the other side's
	// column is the canonical reference. Prevents "column is ambiguous" errors
	// when both join sides have the same column name. M0097-0003.
	usingHidden []string
	checked     []subqueryCheck
	merged      []mergedColumn  // of FULL JOIN USING
	joined      *joinedBindings // of the first binding of a FROM item
	usingAs     []usingAlias    // the aliases that joins from here on give to USING
	usingReads  []usingRead     // of all joins of a FROM item, at its first binding
	// sourceIdx is a per-FROM-clause monotonic identifier
	// (M0071-0009) propagated into SchemaColumn.SourceTableIdx
	// for every column produced by this binding. Distinct values
	// for self-join siblings (Q21's lineitem l1/l2/l3) make the
	// (Name, SourceTableIdx) pair unique even when Name alone
	// collides. Counter starts at 1; zero means "no identity
	// assigned" (CTE / subquery-only / ON CONFLICT excluded) and
	// falls back to Name-only matching in downstream rebinds.
	sourceIdx int16
	// rtid is the same RTE's statement-wide range-table identity
	// (A-01(ii)), consumed in planScanRangeVar alongside the RTID
	// stamped on the scan node itself. Substitution sites that rebuild
	// the scan from ctx (no source node in hand) copy this field so the
	// replacement stamps the identical identity instead of RTID 0, which
	// the explain_names migration would otherwise drop from registration.
	rtid int32
	// mergeRowKind: 0=normal, 1=old row, 2=new row of RETURNING.
	// Bare alias references produce a MergeWholeRowRef (NULL-aware composite)
	// instead of a RowExpr for absent rows in MERGE RETURNING. M0100-0007.
	mergeRowKind int
	// notReferenceable marks a binding that is present in scope for
	// error-diagnostic purposes only — any attempt to actually
	// reference it (qualified or unqualified) produces the PG
	// "invalid reference … cannot be referenced from this part of
	// the query" error. Used to surface a helpful diagnostic when
	// `excluded` is referenced in the RETURNING clause of an INSERT
	// … ON CONFLICT DO UPDATE (excluded is in-scope for DO UPDATE
	// SET/WHERE but not for RETURNING).
	notReferenceable bool
	// cteRef marks a reference to a WITH query, kept as a CTE scan or
	// inlined (M0146-0007f plans it as a subquery). PG's parse analysis
	// sees it as RTE_CTE either way, inlining being a planner step, so a
	// bare FOR UPDATE locks nothing through it and FOR UPDATE OF it is an
	// error (transformLockingClause). M0146-0007g.
	cteRef bool
	// tableOidColIdx, when > 0, holds the relative offset within
	// this binding's row of the synthetic `tableoid` column. Set
	// by the planner-side per-leaf Project wrapping in partition
	// (and inheritance) unions to len(b.table.Columns), so a
	// partitioned-table query like `SELECT tableoid::regclass FROM
	// foo` reports the actual leaf relname (e.g. `foo2`). Zero
	// means "not present"; resolveColumnRefAt then synthesises a
	// constant `&TableOidExpr{TableOID: b.table.OID}` for the
	// `tableoid` reference instead — correct for non-partitioned
	// base relations. M0100-0005y.
	tableOidColIdx int
	// singleLeafOID is the one leaf partition a partitioned table's scan
	// collapsed to (M0148-0001c3a5 (a)): `tableoid` is that leaf's OID,
	// not the parent's. Zero otherwise.
	singleLeafOID uint32
	// ctidColIdx, when > 0, is the relative offset of the scan's trailing
	// `ctid` column (wrapWithCtid, M0146-0238); zero means the reference
	// reads the scan's TID side channel.
	ctidColIdx int
	// appendrel marks a binding whose subquery passed the
	// is_simple_union_all port (jointreeappendrel.go): a non-LATERAL
	// FROM-clause `(... UNION ALL ...) alias` on the jointree pipeline.
	// `addAppendRelPartialPaths` reads it — via baseRelInfo.appendrel —
	// to hoist the leaf's Parallel Append candidate onto the search
	// leaf rel (M0145-0004). Never set on the legacy pipeline, so the
	// flag is the arm gate as well as the admissibility record.
	appendrel bool
	// pulledHidden marks a leaf binding that came from a pulled-up
	// FROM-clause subquery's body (derivedpullup.go, M0146-0028): a real
	// leaf of this scope's search, but — like PG's pulled-up RTEs — not
	// reachable by name from the parent query. Name resolution skips it;
	// the derived alias resolves through resolveContext.pulledDerived.
	pulledHidden bool
	// chainName is the name of the relation in the ON clauses of a chain that has
	// taken in a subquery (derivedpullup_chain.go).
	chainName string
	// pulledLock is then the lock on the subquery.
	pulledLock inheritedLock
}

func tableSchema(t *catalog.Table) Schema {
	// Legacy callers that don't track source identity get 0 in
	// the SchemaColumn.SourceTableIdx slot, which downstream
	// rebind helpers treat as "unknown" and fall back to
	// Name-only matching.
	return tableSchemaWithSource(t, 0)
}

// tableSchemaWithSource (M0071-0009) is tableSchema's variant

// wrapWithTableoid wraps `child` in a Project that copies the child's
// schema 1:1 and adds a trailing `tableoid` column populated with the
// constant `oid` of `tableOID`. Used by the per-leaf SeqScan wrapping
// in partition (and inheritance) unions so a `tableoid::regclass`
// reference reports the actual leaf relname (e.g. `foo2` rather than
// the partitioned-parent `foo`). The binding's `tableOidColIdx` is set
// to len(b.table.Columns) at the call site so resolveColumnRefAt
// resolves `tableoid` to the trailing slot. M0100-0005y.
func wrapWithTableoid(child Node, tableOID uint32, sourceIdx int16, pos int) Node {
	in := child.Output()
	targets := make([]Expr, len(in)+1)
	for i, c := range in {
		targets[i] = &ColumnRef{pos: pos, Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	targets[len(in)] = &IntegerConst{pos: pos, Value: int64(tableOID)}
	out := make(Schema, len(in)+1)
	copy(out, in)
	out[len(in)] = SchemaColumn{Name: "tableoid", Type: catalog.Type{Name: "oid"}, SourceTableIdx: sourceIdx}
	return &Project{pos: pos, Child: child, Targets: targets, schema: out}
}

// that stamps each produced SchemaColumn with the given
// SourceTableIdx. Callers building rangeBindings thread their
// per-FROM monotonic source identifier in here; legacy callers
// that don't track source identity (-1) keep Name-only behavior.
func tableSchemaWithSource(t *catalog.Table, sourceIdx int16) Schema {
	out := make(Schema, len(t.Columns))
	for i, c := range t.Columns {
		out[i] = SchemaColumn{Name: c.Name, Type: c.Type, SourceTableIdx: sourceIdx}
	}
	return out
}

// memberSchema is tableSchemaWithSource for a partition or child of parent,
// which the FROM item rv names.
func memberSchema(rv parser.RangeVar, parent, member *catalog.Table, sourceIdx int16) Schema {
	out := tableSchemaWithSource(member, sourceIdx)
	for i, alias := range rv.Columns {
		for k := range out {
			if out[k].Name == parent.Columns[i].Name {
				out[k].Alias = alias
			}
		}
	}
	return out
}

// tooManyColumnAliases is ERRCODE_INVALID_COLUMN_REFERENCE with no error
// position, as buildRelationAliases raises it (M0146-0028g).
func tooManyColumnAliases(alias string, have, want int) error {
	return &PlanError{Code: "42P10",
		Message: fmt.Sprintf("table %q has %d columns available but %d columns specified", alias, have, want)}
}

// cteRefSchema is a CTE reference's published row: the body's columns,
// each stamped with the reference's own range-table id. The body's ids
// number another query level, so two references to one CTE (TPC-DS Q39's
// `inv inv1, inv inv2`) would otherwise publish the same ids, and a
// column of the second would deparse as the first's.
func cteRefSchema(body Schema, sourceIdx int16) Schema {
	out := make(Schema, len(body))
	for i, c := range body {
		c.SourceTableIdx = sourceIdx
		out[i] = c
	}
	return out
}

// inMergeReturning reports whether merge_action() is allowed, also in a
// subquery of the RETURNING list.
func (ctx *resolveContext) inMergeReturning() bool {
	for ; ctx != nil; ctx = ctx.parent {
		if ctx.allowMergeAction {
			return true
		}
	}
	return false
}

func newResolveContext(bindings []rangeBinding, schema Schema, ps PlannerSettings) *resolveContext {
	// settings starts at the DEFAULTS, never at the zero value. A zero
	// PlannerSettings would price every page and tuple at 0.0, so a context
	// that some path forgot to stamp would silently produce nonsense rather
	// than today's behaviour. Defaulting here makes an unstamped context
	// exactly as correct as the tree was before P2-01, which is what keeps
	// this commit plan-neutral.
	ctx := &resolveContext{
		schema:   schema,
		bindings: append([]rangeBinding(nil), bindings...),
		settings: ps,
	}
	if len(ctx.bindings) > 0 {
		ctx.table = ctx.bindings[0].table
		ctx.alias = ctx.bindings[0].alias
	}
	return ctx
}

func singleBindingContext(table *catalog.Table, alias string, ps PlannerSettings) *resolveContext {
	// Single-binding scope (INSERT/UPDATE/DELETE/COPY targets,
	// view substitution helpers): SourceTableIdx 1 because the
	// scope only ever has one binding and disambiguation isn't
	// needed; 0 stays reserved for "unknown / derived".
	b := rangeBinding{table: table, alias: alias, offset: 0, sourceIdx: 1}
	return newResolveContext([]rangeBinding{b}, tableSchemaWithSource(table, 1), ps)
}

// ResolveAlterColumnTypeUsing resolves a USING expression from
// `ALTER COLUMN name TYPE t USING expr` against the table's ORIGINAL column
// list, so ColumnRefs resolve to old-column positions. PostgreSQL parses the
// USING expr against the original table row type before the column type is
// changed (ATPrepAlterColumnType — postgres/src/backend/commands/
// tablecmds.c:14373), and the executor then evaluates it per old tuple
// (ATRewriteTable, tablecmds.c:6126). M0134-0002 C2 slice 5.
func ResolveAlterColumnTypeUsing(table *catalog.Table, e parser.Expr) (Expr, error) {
	// As ResolveIndexPredicate above: expression resolution only.
	return resolveExpr(e, singleBindingContext(table, "", DefaultPlannerSettings()))
}

// ResolveColumnDefault resolves a column's DEFAULT expression for per-row
// evaluation by a statement that fills omitted columns outside an INSERT
// plan — COPY FROM, whose BeginCopyFrom prepares each omitted column's
// default once (build_column_default + ExecPrepareExpr, copyfrom.c) and
// evaluates it per row. The resolve context is the one planInsert uses for
// its appended defaults, so both paths compute the same value (M0146-0054).
func ResolveColumnDefault(e parser.Expr, cat catalog.Catalog) (Expr, error) {
	// P0-E8: a sublink in the expression plans under its own planState.
	return resolveExpr(e, &resolveContext{cat: withPlanState(cat), settings: DefaultPlannerSettings()})
}

func appendSchema(left, right Schema) Schema {
	out := make(Schema, 0, len(left)+len(right))
	out = append(out, left...)
	out = append(out, right...)
	return out
}

func hasJoinClauses(items []parser.FromExpr) bool {
	for _, item := range items {
		if len(item.Joins) > 0 {
			return true
		}
	}
	return false
}

// setOpKeyword renders a set-operation type as its SQL keyword for error
// messages (matching PostgreSQL's "each UNION query must have …"). M0097-0024.
// wrapSetOpSortLimit applies a trailing ORDER BY / LIMIT / OFFSET to a set
// operation. Per SQL, sort keys reference the combined result's output
// columns only — by 1-based position or by output column name — not arbitrary
// expressions over the input relations. M0097-0024.
// C-17 (P4-08): `upper` is the statement's upper-rel registry and
// `tupleFraction` its `root->tuple_fraction`, so the trailing ORDER BY builds
// the ORDERED upper rel through `createOrderedPaths` instead of a bare
// `&Sort{}`. Before this, a set-op statement was the one shape whose top-level
// sort was still priced at zero (the pre-C-12 state) and whose LIMIT could not
// reach `cost_tuplesort`'s bounded arm (C-13b) — `UNION … ORDER BY … LIMIT n`
// is the exact shape that arm exists for.
func wrapSetOpSortLimit(s *parser.SelectStmt, node Node, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope, upper *upperRels, tupleFraction float64) (Node, error) {
	out := node.Output()
	ctx := newResolveContext(nil, out, ps)
	ctx.cat = cat
	// A-01(ii) cut 2: ORDER BY / LIMIT over a set-op may hang a sublink
	// (`UNION ... ORDER BY (SELECT ...)`), so the sort context carries
	// the statement scope too.
	ctx.rtScope = scope

	var keys []SortKey
	if len(s.OrderBy) > 0 {
		keys = make([]SortKey, 0, len(s.OrderBy))
		for _, sb := range s.OrderBy {
			e, err := findOutputColumn(sb.Expr, "ORDER BY", out)
			if err != nil {
				return nil, err
			}
			if e == nil {
				// The other expressions cannot be computed above the operation
				// (transformSetOperationStmt); their own errors come first.
				if _, err := resolveExpr(sb.Expr, ctx); err != nil {
					return nil, err
				}
				return nil, &PlanError{Pos: exprLocationPos(sb.Expr), Code: "0A000", Message: "invalid UNION/INTERSECT/EXCEPT ORDER BY clause",
					Detail: "Only result column names can be used, not expressions or functions.",
					Hint:   "Add the expression/function to every SELECT, or move the UNION into a FROM clause."}
			}
			k, err := sortKey(cat, sb, e)
			if err != nil {
				return nil, err
			}
			keys = append(keys, k)
		}
		// C-17: the ORDERED upper rel, with the same `limit_tuples` bound the
		// non-set-op ORDER BY site derives (`limitTuplesForOrderedSort`,
		// resolved against `ctx` — the set-op output context built above, the
		// one the LIMIT clause's own resolution uses a few lines below).
		// M0141-S2a-fix1-sweep-a: `out` above is already the set-op's own
		// finished output row — nothing wider sits between it and the Sort
		// to narrow away — so this arm passes no keep (full-width, same as
		// before the sweep).
		node = createOrderedPaths(upper, node, keys, s.Pos(), ps.costParams(),
			tupleFraction, limitTuplesForOrderedSort(s, cat), nil)
	}

	if s.Limit != nil || s.Offset != nil || s.WithTies {
		var lim, off Expr
		if s.Limit != nil {
			e, err := resolveLimitCount(s, ctx, cat)
			if err != nil {
				return nil, err
			}
			lim = e
		}
		if s.Offset != nil {
			e, err := resolveLimit(s.Offset, ctx, cat, "OFFSET")
			if err != nil {
				return nil, err
			}
			off = e
		}
		// Collect ORDER BY key expressions for WITH TIES comparison.
		var tiesKeys []Expr
		if s.WithTies {
			for _, k := range keys {
				tiesKeys = append(tiesKeys, k.Expr)
			}
		}
		if limitNeeded(lim, off) {
			node = &Limit{pos: s.Pos(), Child: node, Limit: lim, Offset: off,
				WithTies: s.WithTies, TiesKeys: tiesKeys}
		}
	}
	return node, nil
}

// setOpNeedsCast reports whether a column from the right UNION branch (type
// rname) needs a runtime cast to match the left branch type (lname).
// We only cast when the right side has a generic text/unknown type and the
// left side has a specific typed type that can validate the string. This
// handles cases like `SELECT '3.4'::numeric UNION SELECT 'foo'` (where 'foo'
// needs numeric validation) without incorrectly coercing widening situations
// like `SELECT 1 UNION SELECT 2.2` (int ∪ numeric → should stay numeric).
// M0097-0056.
func setOpNeedsCast(lname, rname string) bool {
	if lname == rname || lname == "" || rname == "" {
		return false
	}
	// Only cast when the right side is a generic text/string type and
	// the left side is a more specific type that validates the string.
	isGenericString := func(t string) bool {
		return t == "text" || t == "varchar" || t == "bpchar" || t == "char" ||
			t == "name" || t == "" || t == "unknown"
	}
	if !isGenericString(rname) {
		return false // right is already typed; let executor handle it
	}
	// Left is a non-string type: validate right's string against it.
	return !isGenericString(lname)
}

// setOpNumericRank orders PostgreSQL's TYPCATEGORY_NUMERIC ('N') types by the
// implicit-coercion lattice select_common_type walks: a narrower type coerces
// implicitly to a wider one but not the reverse, so the wider one wins. Within
// this category the lattice is a total order, which is what lets goopg resolve
// a set operation PAIRWISE (see setOpCommonType) and still land on the answer
// PostgreSQL gets by considering every member at once.
//
// float4/float8 sit above the exact types because int/numeric coerce to them
// implicitly and not back; float8 is additionally the category's PREFERRED
// type, and since it is already the maximum here the preference rule needs no
// separate arm.
//
// Returns 0 for anything outside the category, including `unknown`.
func setOpNumericRank(name string) int {
	switch name {
	case "int2", "smallint", "smallserial", "serial2":
		return 1
	case "int4", "integer", "int", "serial", "serial4":
		return 2
	case "int8", "bigint", "bigserial", "serial8":
		return 3
	case "numeric", "decimal":
		return 4
	case "float4", "real":
		return 5
	case "float8", "double precision":
		return 6
	}
	return 0
}

// setOpCommonTypeName is select_common_type for two equal types and for two numeric
// ones. setOpCommonType asks the catalog about all others.
func setOpCommonTypeName(l, r string) (string, bool) {
	if l == r {
		return l, true
	}
	lr, rr := setOpNumericRank(l), setOpNumericRank(r)
	if lr == 0 || rr == 0 {
		return "", false
	}
	if lr >= rr {
		return l, true
	}
	return r, true
}

// setOpUnifyBranches coerces BOTH branches of a set operation to the per-column
// common type, so the accumulated node's schema — which `SetOp.Output()` reads
// off its LEFT input — reports the resolved type rather than the first member's.
//
// Coercing the left branch as well as the right is the whole point: the
// previous code cast only the right branch to the left's schema, which is what
// made the first member win. With both sides coerced, `SetOp.Output()` needs no
// change to become correct.
//
// A literal takes the type of the other side. One on the right is left to
// wrapSetOpBranchWithCasts.
func setOpUnifyBranches(cat catalog.Catalog, what string, pos int, left, right Node) (Node, Node, error) {
	ls, rs := left.Output(), right.Output()
	n := min(len(ls), len(rs))
	deduceSetOpParams(cat, left, right, n)
	common := make([]string, n)
	anyLeft, anyRight := false, false
	for i := 0; i < n; i++ {
		lt, rt := ls[i].Type, rs[i].Type
		c, ok := setOpTypeName(lt), sameSetOpType(lt, rt)
		le, re := setOpLiteral(left, i), setOpLiteral(right, i)
		switch {
		case le != nil && re != nil:
			// A later branch meets text. The literal itself may stay as it is.
			if ls[i].Type.Name == UnknownTypeName {
				common[i], anyLeft = "text", true
			}
			continue
		case le != nil && !ok:
			c, ok = setOpTypeName(rt), true
		case re != nil && !ok:
			if !lt.IsArray {
				continue
			}
			ok = true
		case !ok && !lt.IsArray && !rt.IsArray:
			c, ok = setOpCommonTypeName(lt.Name, rt.Name)
		}
		if !ok {
			var err error
			if c, err = setOpCommonType(cat, what, left, right, i); err != nil {
				return nil, nil, err
			}
		}
		if c == "" {
			continue
		}
		common[i] = c
		anyLeft = anyLeft || c != setOpTypeName(lt)
		anyRight = anyRight || c != setOpTypeName(rt)
	}
	if anyLeft {
		left = setOpCastBranchTo(pos, left, common)
	}
	if anyRight {
		right = setOpCastBranchTo(pos, right, common)
	}
	return left, right, nil
}

func sameSetOpType(l, r catalog.Type) bool {
	return setOpTypeName(l) == setOpTypeName(r)
}

// setOpTypeName is the name of a type as in a cast, with [] for an array.
func setOpTypeName(t catalog.Type) string {
	if t.IsArray && !strings.HasSuffix(t.Name, "[]") {
		return arrayNameOf(t)
	}
	return t.Name
}

// setOpLiteral returns the untyped literal or NULL that a branch has as column i.
func setOpLiteral(n Node, i int) Expr {
	if p, ok := n.(*Project); ok && i < len(p.Targets) && isUntypedLiteral(p.Targets[i]) {
		return p.Targets[i]
	}
	return nil
}

// setOpCommonType is select_common_type for column i of the two branches, "" if goopg
// does not know one of the types.
func setOpCommonType(cat catalog.Catalog, what string, left, right Node, i int) (string, error) {
	c := parsefunc.NewCatalog(cat)
	types := []uint32{setOpColumnType(c, left, i), setOpColumnType(c, right, i)}
	if types[0] == 0 || types[1] == 0 || types[0] == types[1] {
		return "", nil
	}
	common := c.SelectCommonType(types)
	if common == 0 {
		return "", &PlanError{Pos: setOpColumnPos(right, i), Code: "42804", Message: fmt.Sprintf("%s types %s and %s cannot be matched",
			what, c.FormatTypeBE(types[0]), c.FormatTypeBE(types[1]))}
	}
	for side, n := range []Node{left, right} {
		if !c.CanCoerceType(types[side:side+1], []uint32{common}, parsefunc.CoerceImplicit) {
			return "", &PlanError{Pos: setOpColumnPos(n, i), Code: "42846", Message: fmt.Sprintf("%s could not convert type %s to %s",
				what, c.FormatTypeBE(types[side]), c.FormatTypeBE(common))}
		}
	}
	return c.GoopgTypeName(common), nil
}

func setOpColumnType(c *parsefunc.Catalog, n Node, i int) (oid uint32) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			oid = 0
		}
	}()
	if p, ok := n.(*Project); ok && !isUntypedLiteral(p.Targets[i]) {
		return argTyper{c}.typeOf(p.Targets[i])
	}
	return argTyper{c}.typeOf(columnRefsOf(n.Output())[i])
}

// setOpColumnPos is the position of column i in the first query of a branch, 0 if it
// is a column of a VALUES list.
func setOpColumnPos(n Node, i int) int {
	for {
		switch x := n.(type) {
		case *Project:
			if _, values := x.Child.(*Values); values {
				if _, col := x.Targets[i].(*ColumnRef); col {
					return 0
				}
			}
			return exprStartPos(x.Targets[i])
		case *SetOp:
			n = x.Left
		case *Distinct:
			n = x.Child
		case *DistinctOn:
			n = x.Child
		case *Sort:
			n = x.Child
		case *Limit:
			n = x.Child
		case *Values:
			if len(x.Rows) == 1 {
				return exprStartPos(x.Rows[0][i])
			}
			return 0
		default:
			return n.Pos()
		}
	}
}

// setOpBranchTypesDiffer is `!tlist_same_datatypes(member_tlist, colTypes)`
// (`postgres/src/backend/optimizer/util/tlist.c:257`) for one link of the
// chain, asked at the only moment it is still answerable: before
// setOpUnifyBranches coerces both branches to their common type.
//
// Upstream compares each member's output types against the TOP-LEVEL
// colTypes. Comparing the two branches of every link is equivalent for a
// chain: colTypes is the first member's types, and if every adjacent pair
// agrees then all members agree with the first — while a single
// disagreeing pair is a member that differs from colTypes.
//
// A nested link that already answered false stays false, which is
// is_simple_union_all_recurse's `&&` over larg and rarg.
//
// Differing column COUNTS also answer false (upstream's "tlist longer than
// colTypes" / "tlist shorter" arms), though the caller rejects that case
// earlier with 42601. Typmods and collations are deliberately NOT compared:
// upstream's own comment is "currently no callers care about comparing
// typmods".
func setOpBranchTypesDiffer(left, right Node) bool {
	if l, ok := left.(*SetOp); ok && l.TlistTypesDiffer {
		return true
	}
	if r, ok := right.(*SetOp); ok && r.TlistTypesDiffer {
		return true
	}
	ls, rs := left.Output(), right.Output()
	if len(ls) != len(rs) {
		return true
	}
	for i := range ls {
		if !sameSetOpTypeName(ls[i].Type.Name, rs[i].Type.Name) {
			return true
		}
	}
	return false
}

// sameSetOpTypeName decides whether two type SPELLINGS denote the same type.
//
// Upstream compares `exprType()` — OIDs — where `decimal` and `numeric` are
// one type (1700), as are `int` and `int4`. goopg carries the spelling the
// statement used, so a raw name comparison reports a difference that does not
// exist: measured on TPC-DS Q5, whose union mixes a table column with
// `cast(0 as decimal(7,2))`, a name comparison refused a union PostgreSQL
// flattens, and removed the Parallel Append shape M0145-0004 had landed.
//
// `catalog.ArgTypeDisplayAlias` is the existing single alias table (its own
// doc argues for exactly one, "no second alias source to drift"): every
// spelling of a base type folds to its SQL display name, so two names denote
// the same type iff they fold alike. It is a DISPLAY mapping being used for
// identity, which is sound in this direction — distinct types never share a
// display name — but it is not an OID, so a genuinely OID-level question
// (domains over the same base type) is outside what it can answer. That is a
// conservative direction here: it can only report "same", i.e. keep a union
// flattenable, never refuse one PG would allow.
func sameSetOpTypeName(a, b string) bool {
	return catalog.ArgTypeDisplayAlias(a) == catalog.ArgTypeDisplayAlias(b)
}

// setOpCastBranchTo projects one set-operation branch, casting each column whose
// resolved common type differs from the branch's own. An empty entry in
// `common` means the column was declined by setOpCommonTypeName and is passed
// through untouched.
func setOpCastBranchTo(pos int, branch Node, common []string) Node {
	sch := branch.Output()
	targets := make([]Expr, len(sch))
	out := make(Schema, len(sch))
	for i := range sch {
		var e Expr = &ColumnRef{pos: pos, Index: i, Name: sch[i].Name,
			Type: sch[i].Type, SourceTableIdx: sch[i].SourceTableIdx}
		out[i] = sch[i]
		if i < len(common) && common[i] != "" && common[i] != setOpTypeName(sch[i].Type) {
			x := &CastExpr{pos: pos, Operand: e, TargetType: common[i], SourceType: setOpTypeName(sch[i].Type)}
			if lit := setOpLiteral(branch, i); lit != nil {
				x.pos, x.SourceType = lit.Pos(), "unknown"
			}
			e = x
			out[i] = SchemaColumn{Name: sch[i].Name,
				Type:           catalog.Type{Name: strings.TrimSuffix(common[i], "[]"), IsArray: strings.HasSuffix(common[i], "[]")},
				SourceTableIdx: sch[i].SourceTableIdx,
				Resjunk:        sch[i].Resjunk}
		}
		targets[i] = e
	}
	return &Project{pos: pos, Child: branch, Targets: targets, schema: out}
}

// wrapSetOpBranchWithCasts wraps the right branch of a UNION/INTERSECT/EXCEPT
// in a Project node with CastExpr nodes for columns where the right branch has
// a generic text type but the left branch has a specific typed type. This
// ensures that string values are validated at evaluation time
// (e.g., 'foo'::numeric fails at run time). M0097-0056.
func wrapSetOpBranchWithCasts(pos int, leftSchema Schema, right Node) Node {
	rightSchema := right.Output()
	// Check if any column needs a cast.
	needCast := false
	for i, lc := range leftSchema {
		if i >= len(rightSchema) {
			break
		}
		if setOpNeedsCast(lc.Type.Name, rightSchema[i].Type.Name) {
			needCast = true
			break
		}
	}
	if !needCast {
		return right
	}
	// Build a Project with CastExpr for columns that need validation.
	targets := make([]Expr, len(rightSchema))
	outSchema := make(Schema, len(rightSchema))
	for i := range rightSchema {
		var expr Expr = &ColumnRef{pos: pos, Index: i}
		lc := leftSchema[i]
		rc := rightSchema[i]
		if setOpNeedsCast(lc.Type.Name, rc.Type.Name) {
			at := pos
			if lit := setOpLiteral(right, i); lit != nil {
				at = lit.Pos()
			}
			expr = &CastExpr{
				pos:        at,
				Operand:    expr,
				TargetType: lc.Type.Name,
				SourceType: rc.Type.Name,
			}
		}
		targets[i] = expr
		outSchema[i] = SchemaColumn{Name: rc.Name, Type: lc.Type}
		outSchema[i].Type.Args = nil // the cast is to the type without a typmod
	}
	return &Project{pos: pos, Child: right, Targets: targets, schema: outSchema}
}

func setOpKeyword(t parser.SetOpType) string {
	switch t {
	case parser.SetOpIntersect:
		return "INTERSECT"
	case parser.SetOpExcept:
		return "EXCEPT"
	default:
		return "UNION"
	}
}

// setOpBindsTighter reports whether set-operator `inner` binds more tightly
// than `outer`. PostgreSQL declares the precedence in gram.y:
//
//	%left		UNION EXCEPT
//	%left		INTERSECT
//
// (postgres/src/backend/parser/gram.y:825-826 — later declaration wins), so
// INTERSECT binds tighter than UNION and EXCEPT, which tie with each other.
// foldSetOpRange below (M0125-0016) consults this to group maximal INTERSECT
// runs before the UNION/EXCEPT left-fold.
//
// It used to have a second caller — the paren-boundary decision (M0125-0006),
// which had to avoid cutting a chain at a ')' when the operator written after
// it bound tighter. That case no longer exists: text after a ')' now builds a
// grouping node, so a parenthesised operand never shares a chain with the
// operators around it and precedence is decided here alone. M0125-0020.
func setOpBindsTighter(inner, outer parser.SetOpType) bool {
	return inner == parser.SetOpIntersect && outer != parser.SetOpIntersect
}

// planSelectWithSettings plans one SELECT scope through the jointree-first
// pipeline (M0145): WHERE sublinks pulled up into the jointree before the
// join-order search, one search problem per scope. Every planning scope re-enters here —
// subqueries, CTE bodies, set-op branches — matching the way PG's
// subquery_planner recurses per Query. The legacy node-tree pipeline and
// its GOOPG_JOINTREE_PIPELINE selection knob were deleted by M0145-0008's
// legacy-deletion slices.
func planSelectWithSettings(s *parser.SelectStmt, cat catalog.Catalog, plannerSet PlannerSettings, scope *rtableScope) (Node, error) {
	checkInterrupts(plannerSet.ctx)
	tupleFraction := plannerSet.TupleFraction
	plannerSet.TupleFraction = 0
	cat = withPlanState(cat) // P0-E8: idempotent; a direct caller still gets one scope below
	change := changeOf(cat, s)
	if st := mustPlanState(cat); st.passLock.strength != 0 || st.passGroup != nil || st.passMarks || len(s.Locking) > 0 || st.lock.inherited.strength != 0 || st.lock.clauses != nil || st.lock.marks {
		saved := st.lock
		st.lock = lockScope{inherited: st.passLock, clauses: s.Locking, filtered: s.Where != nil, marks: st.passMarks}
		if st.passGroup != nil {
			st.lock.clauses = st.passGroup
		}
		st.passLock, st.passGroup, st.passMarks = inheritedLock{}, nil, false
		defer func() { st.lock = saved }()
		var err error
		if s, err = withInheritedLock(s, st.lock.inherited, cat); err != nil {
			return nil, err
		}
	}
	// M0103-0008: indirection-star rewrite runs at Plan() entry
	// before the analyzer; nested-SELECT planning paths (subqueries,
	// UNION branches) reach planSelectWithSettings directly without
	// going through Plan, so we re-run the rewrite here as an idempotent pass.
	if err := rewriteIndirectionStarTargets(s); err != nil {
		return nil, err
	}

	// GROUPING SETS/ROLLUP/CUBE: normalise the GROUP BY list to the
	// deduplicated union of the sets so buildAggregateStage can build ONE
	// aggregate node covering every level, the way PostgreSQL does. This
	// used to expand the clause into a UNION ALL chain of plain-GROUP-BY
	// branches — the SQL:1999 definition, but not upstream's plan shape and
	// not its cost. M0122-0004, replaced by M0125-0048; see
	// groupingsets.go. Recursive planSelect calls (nested subqueries, the
	// set-op chain's head operand) reach this same idempotent check.
	prepareGroupingSets(s)
	// M0146-0024: subquery_planner moves aggregate-free HAVING conjuncts
	// into WHERE (a copy of s; the parse tree is not mutated).
	s = moveHavingToWhere(s, cat, plannerSet)

	// C-11: this scope's upper-rel registry. One per invocation — a
	// subquery, a CTE body and a view body each plan through their own
	// call and so get their own — and stamped on every context this
	// function builds below.
	upper := newUpperRels()
	upper.cat = cat

	// Pre-plan WITH-list CTEs so FROM-clause references can
	// substitute them in. Restorer pops the CTE scope back to
	// the caller's view when this Plan call returns. nil-WITH
	// returns a no-op restorer.
	// A-01(ii) cut 2: CTE bodies allocate from the statement scope.
	// EX3-03 cut 1: CTE bodies routinely contain the join tree — they plan
	// under the statement's settings.
	restore, dmlPlans, err := preplanWithClause(s.With, s, cat, plannerSet, scope)
	if err != nil {
		return nil, err
	}
	defer restore()

	if s.SetOp != nil {
		// Flatten the right-associative parse tree into a flat list of
		// (stmt, op) pairs and rebuild left-to-right so that
		//   A UNION B UNION ALL C → (A UNION B) UNION ALL C
		// instead of the right-associative
		//   A UNION (B UNION ALL C).
		// SQL set operations are left-associative at equal precedence
		// (INTERSECT binds tighter than UNION/EXCEPT, but left-associativity
		// within a level is always required). M0097-0042.
		//
		// When the RHS of a set-op is explicitly parenthesised
		// (rightStmt.Parenthesized == true), we stop flattening: the user
		// wrote explicit parens to override associativity, so the inner
		// compound is treated as an atomic unit by planSelect recursion.
		// e.g. `1.1 UNION (SELECT 2 UNION ALL SELECT 2)` → outer UNION deduplicates.
		type setOpSegment struct {
			opType parser.SetOpType
			opAll  bool
			opPos  int
			stmt   *parser.SelectStmt
			// cutAt is the node whose SetOp must be detached while this
			// segment is planned, so the branch plan sees exactly the
			// operand and not the rest of the chain. nil means "plan stmt
			// with its chain intact" — the atomic-operand case below.
			cutAt *parser.SelectStmt
		}
		var segments []setOpSegment
		{
			cur := s
			for cur.SetOp != nil {
				rightStmt := cur.SetOp.Right
				seg := setOpSegment{
					opType: cur.SetOp.Type,
					opAll:  cur.SetOp.All,
					opPos:  cur.SetOp.Pos(),
					stmt:   rightStmt,
				}
				if rightStmt.Parenthesized && rightStmt.SetOp != nil {
					// A parenthesised operand that is itself a compound —
					// `A UNION (B EXCEPT C)`. Parenthesized means the ')'
					// closed with nothing after it (a trailing set-operator
					// would have produced a grouping node instead,
					// M0125-0020), so this operand ends the chain: plan it
					// with its chain intact and stop flattening.
					segments = append(segments, seg)
					break
				}
				seg.cutAt = rightStmt
				segments = append(segments, seg)
				cur = rightStmt
			}
		}
		// Temporarily clear all SetOps so planSelect on each leaf doesn't
		// recurse into the chain again. Also clear ORDER BY / LIMIT /
		// OFFSET from the left branch — these belong to the whole set-op
		// result and are applied by wrapSetOpSortLimit below, not to the
		// leftmost branch alone. Without this, `SELECT * FROM t INTERSECT
		// … ORDER BY 1` would try to resolve the positional ORDER BY
		// against the unexpanded StarExpr. M0097-0042.
		// savedSetOps[0] is s's own chain head; savedSetOps[i+1] belongs to
		// segment i's cut node (nil when that segment is planned with its
		// chain intact). Keying on cutAt rather than on "every segment but the
		// last" is what lets a partially-parenthesised operand be cut at its
		// paren boundary instead of at its end. M0125-0006.
		// M0146-0093: an appendrel's members (pull_up_simple_union_all)
		// that PG keeps as subquery RTEs get their "*SELECT* n" wrapper.
		// Only a flat UNION ALL chain numbers its leaves as the segments do.
		var appendRel *appendRelLabel
		if plannerSet.appendrelLabel {
			appendRel = &appendRelLabel{}
			for _, seg := range segments {
				if seg.cutAt == nil || seg.opType != parser.SetOpUnion || !seg.opAll {
					appendRel = nil
					break
				}
			}
		}
		// flatten_simple_union_all, and pull_up_simple_union_all for a subquery.
		flatUnion := !slices.ContainsFunc(segments, func(seg setOpSegment) bool {
			return seg.cutAt == nil || seg.opType != parser.SetOpUnion || !seg.opAll
		})
		if st := planStateOf(cat); st != nil {
			st.prune.queries = true
		}
		savedSetOps := make([]*parser.SetOpClause, len(segments)+1)
		savedSetOps[0] = s.SetOp
		s.SetOp = nil
		for i, seg := range segments {
			if seg.cutAt == nil {
				continue
			}
			savedSetOps[i+1] = seg.cutAt.SetOp
			seg.cutAt.SetOp = nil
		}
		// s's own ORDER BY / LIMIT / OFFSET always belong to the WHOLE chain
		// (wrapSetOpSortLimit applies them at the very end), so the leftmost
		// branch must be planned without them. A sort/limit written inside a
		// parenthesised branch is not here at all: it lives on that branch's
		// own SelectStmt, one level below a grouping node. M0125-0020.
		savedOrderBy := s.OrderBy
		savedLimit := s.Limit
		savedOffset := s.Offset
		savedTies := s.WithTies
		// C-17 (P4-08): the WHOLE chain's `root->tuple_fraction`, taken from
		// the clauses just saved — they are about to be nil'd for the branch
		// recursion, and this is the only point at which the set-op
		// statement's own LIMIT/OFFSET are both present and known to belong
		// to the chain rather than to a branch. It feeds the SETOP rel below
		// and the ORDERED rel `wrapSetOpSortLimit` builds at the end, which
		// were the last two producers still being handed a literal 0.
		setOpTupleFraction := searchTupleFraction(savedLimit, savedOffset, tupleFraction, cat)
		s.OrderBy = nil
		s.Limit = nil
		s.Offset = nil
		s.WithTies = false
		// The WITH list also belongs to the whole chain and was preplanned
		// above. Left attached, the leftmost branch would preplan it again
		// into a scope of its own, so every branch counted its references
		// against a different plannedCTE and a CTE read by two branches
		// looked single-reference to each (inlined twice where PG keeps one
		// `CTE <name>` with two CTE Scans).
		savedWith := s.With
		s.With = nil
		// Plan the leftmost branch: s without its SetOp chain and without the
		// whole chain's sort/limit. When s is a grouping node this recursion
		// lands on the SetOpOperand branch below and plans the parenthesised
		// operand — including that operand's own ORDER BY / LIMIT.
		// A-01(ii) cut 2: branches share the statement scope (uniqueness is
		// what matters; PG numbers each branch's rtable separately, but
		// goopg renders one flat plan, so one flat namespace is the model).
		// B-12e: and the statement's settings (plannerSet), resolved
		// directly from this parameter — never parent/lateral — so each
		// operand's join search prices under the session's GUCs.
		left, err := planSelectWithSettings(s, cat, plannerSet, scope)
		leftSafe := err == nil && flatUnion && isSafeAppendMember(s, left, scope)
		// Restore everything (plan cache may reuse the AST).
		s.SetOp = savedSetOps[0]
		for i, seg := range segments {
			if seg.cutAt != nil {
				seg.cutAt.SetOp = savedSetOps[i+1]
			}
		}
		s.OrderBy = savedOrderBy
		s.Limit = savedLimit
		s.Offset = savedOffset
		s.WithTies = savedTies
		s.With = savedWith
		if err != nil {
			return nil, err
		}
		leftAppendMember := 0
		if appendRel != nil && !leftSafe {
			leftAppendMember = 1
		}
		// planSegment plans segment i's operand alone.
		//
		// Cut segments had their SetOp saved+cleared above, then restored
		// early for plan-cache correctness. Re-cut before planning so
		// the branch plan sees only this operand and does not
		// recursively re-flatten the already-flattened chain. M0097-0050.
		// A segment with cutAt == nil is a fully-parenthesised compound that
		// must retain its SetOp so the inner compound is planned as one
		// atomic operand.
		planSegment := func(i int) (Node, error) {
			seg := segments[i]
			if seg.cutAt != nil {
				seg.cutAt.SetOp = nil
			}
			// A-01(ii) cut 2: shares the statement scope (see left branch above).
			// B-12e: and the statement's settings (plannerSet) — same
			// hand-threading as the left branch.
			right, rerr := planSelectWithSettings(seg.stmt, cat, plannerSet, scope)
			if seg.cutAt != nil {
				seg.cutAt.SetOp = savedSetOps[i+1] // restore for plan-cache
			}
			return right, rerr
		}
		// applySetOp joins `right` onto `acc` using segment i's operator.
		// `acc` is whatever the fold has accumulated on the operator's left —
		// the running left-deep result at this precedence level, NOT
		// necessarily the leftmost branch, so type unification and the
		// column-count check are re-based on it rather than on a flat index.
		// M0125-0016.
		// unionFolds records, for each UNION result this fold built, its
		// leaf branches and whether it was UNION ALL — the input to
		// plan_union_children's fold rule below (M0141-S2b-4a).
		type unionFoldRec struct {
			leaves []Node
			all    bool
		}
		unionFolds := map[Node]unionFoldRec{}
		applySetOp := func(acc, right Node, i int) (Node, error) {
			seg := segments[i]
			// Each branch must project the same number of columns.
			if lc, rc := len(acc.Output()), len(right.Output()); lc != rc {
				return nil, &PlanError{
					Pos:     seg.opPos,
					Code:    "42601",
					Message: fmt.Sprintf("each %s query must have the same number of columns", setOpKeyword(seg.opType)),
				}
			}
			// Type unification: wrap the right branch in a Project with CastExpr
			// nodes for columns where the left and right types differ. This ensures
			// that string values like 'foo' are validated when the left branch
			// declares a typed column (e.g. numeric). M0097-0056.
			// select_common_type FIRST: resolve each column's common type
			// across both branches and coerce BOTH to it, so the resolved type
			// is what `SetOp.Output()` reports. Columns this declines fall
			// through to the generic-string validation below, unchanged.
			// tlist_same_datatypes (tlist.c:257), captured BEFORE the
			// coercion below: upstream's is_simple_union_all_recurse
			// (prepjointree.c:2258) compares each member's output types
			// against the top-level colTypes and refuses to flatten when
			// they differ. Once setOpUnifyBranches has run every branch
			// agrees by construction, so this is the only point the
			// question can still be asked. M0145-0004.
			// M0146-0093: the appendrel member numbers this link's sides
			// carry, decided on the branches as planned (before any cast
			// Project the unification below adds).
			memberLeft, memberRight := 0, 0
			rightSafe := flatUnion && isSafeAppendMember(seg.stmt, right, scope)
			if appendRel != nil {
				if i == 0 {
					memberLeft = leftAppendMember
				}
				if !rightSafe {
					memberRight = i + 2
				}
			}
			typesDiffer := setOpBranchTypesDiffer(acc, right)
			var castErr error
			if acc, right, castErr = setOpUserCasts(cat, setOpKeyword(seg.opType), acc, right); castErr != nil {
				return nil, castErr
			}
			if acc, right, castErr = setOpUnifyBranches(cat, setOpKeyword(seg.opType), seg.opPos, acc, right); castErr != nil {
				return nil, castErr
			}
			right = wrapSetOpBranchWithCasts(seg.opPos, acc.Output(), right)
			// A deduplicating set operation compares its columns for
			// equality (get_sort_group_operators). M0149-0001h1a41.
			if !seg.opAll {
				if err := checkSetOpEquality(acc.Output(), s); err != nil {
					return nil, err
				}
			}
			// C-18 (P4-09): the SETOP upper rel's path for this node —
			// `createSetOpPaths` (windowsetoppaths.go) prices the two
			// branches and the set work and rebuilds the node through
			// `createPlanNode`. Single candidate (goopg's `setOp` has one
			// executor form per node), so the emitted node is field-for-field
			// the one built here. C-17 threads the chain's own tuple
			// fraction in.
			//
			// Only the genuine set operation is filed here. The
			// partition/inheritance fan-outs also build `*SetOp{All: true}`,
			// but those are PG APPENDRELS below the upper-rel pipeline, not
			// set operations — see windowsetoppaths.go's header.
			if seg.opType != parser.SetOpUnion {
				return createSetOpPaths(upper, &SetOp{pos: s.Pos(), Left: acc, Right: right, Op: seg.opType, All: seg.opAll,
					TlistTypesDiffer: typesDiffer}, plannerSet, setOpTupleFraction)
			}
			// M0141-S2b-4a: `plan_union_children` (prepunion.c:1269). A child
			// that is itself a UNION built by this fold is folded into the
			// parent when its `all` equals the parent's or the child is ALL
			// (a UNION ALL pulls up into a UNION: the distinct step removes
			// its duplicates anyway). A branch the type unification above
			// rewrapped is a new node, absent from the map, so it stays one
			// leaf — upstream's colTypes-equality condition.
			leavesOf := func(n Node) []Node {
				if r, ok := unionFolds[n]; ok && (r.all == seg.opAll || r.all) {
					return r.leaves
				}
				return []Node{n}
			}
			leaves := append(append([]Node(nil), leavesOf(acc)...), leavesOf(right)...)
			if seg.opAll {
				out, err := createSetOpPaths(upper, &SetOp{pos: s.Pos(), Left: acc, Right: right, Op: seg.opType, All: true,
					TlistTypesDiffer: typesDiffer, appendRel: appendRel,
					pulledUp:         [2]bool{i == 0 && leftSafe, rightSafe},
					appendMemberLeft: memberLeft, appendMemberRight: memberRight}, plannerSet, setOpTupleFraction)
				if err == nil {
					unionFolds[out] = unionFoldRec{leaves: leaves, all: true}
				}
				return out, err
			}
			// UNION (distinct): one distinct step over a left-deep UNION ALL
			// chain of every folded leaf. The chain renders as one n-ary
			// Append; createUnionDistinctPaths elects hashed vs Sort -> Unique
			// over it, as generate_union_paths does.
			chain := leaves[0]
			for _, b := range leaves[1:] {
				next, err := createSetOpPaths(upper, &SetOp{pos: s.Pos(), Left: chain, Right: b, Op: parser.SetOpUnion, All: true,
					TlistTypesDiffer: typesDiffer, UnionDistinctInput: true}, plannerSet, setOpTupleFraction)
				if err != nil {
					return nil, err
				}
				chain = next
			}
			out, err := createUnionDistinctPaths(upper, &Distinct{pos: s.Pos(), Child: chain, schema: chain.Output()},
				leaves, plannerSet, setOpTupleFraction)
			if err == nil {
				unionFolds[out] = unionFoldRec{leaves: leaves, all: false}
			}
			return out, err
		}
		// foldSetOpRange folds segments[lo:hi) onto acc, honouring PostgreSQL's
		// set-operator precedence: INTERSECT binds tighter than UNION/EXCEPT
		// (gram.y:825-826), and each level is left-associative.
		//
		// goopg used to fold the flat segment list left-deep regardless of the
		// operator, so a BARE `A UNION B INTERSECT C` planned as
		// `(A UNION B) INTERSECT C` and returned the wrong rows — a wrong-answer
		// defect no row-count gate could see. The explicitly-parenthesised
		// spelling was already correct via setOpBindsTighter at the paren
		// boundary; this makes the bare spelling agree. M0125-0016.
		//
		// The shape is a two-level precedence climb: a maximal INTERSECT run is
		// folded into a single operand before it becomes the right-hand side of
		// the enclosing UNION/EXCEPT fold. A run that starts at `lo` has no
		// UNION/EXCEPT to its left inside this range, so it attaches directly to
		// acc.
		foldSetOpRange := func(acc Node, lo, hi int) (Node, error) {
			i := lo
			for i < hi && segments[i].opType == parser.SetOpIntersect {
				right, err := planSegment(i)
				if err != nil {
					return nil, err
				}
				if acc, err = applySetOp(acc, right, i); err != nil {
					return nil, err
				}
				i++
			}
			for i < hi {
				opIdx := i
				right, err := planSegment(i)
				if err != nil {
					return nil, err
				}
				i++
				// Absorb the INTERSECT run that follows this operand: it binds
				// tighter than segments[opIdx]'s UNION/EXCEPT, so it groups with
				// what follows rather than with what precedes.
				for i < hi && setOpBindsTighter(segments[i].opType, segments[opIdx].opType) {
					inner, ierr := planSegment(i)
					if ierr != nil {
						return nil, ierr
					}
					if right, ierr = applySetOp(right, inner, i); ierr != nil {
						return nil, ierr
					}
					i++
				}
				if acc, err = applySetOp(acc, right, opIdx); err != nil {
					return nil, err
				}
			}
			return acc, nil
		}
		if left, err = foldSetOpRange(left, 0, len(segments)); err != nil {
			return nil, err
		}
		// M0146-0112: a UNION ALL member that is a dummy rel (a constant-false
		// WHERE) is dropped, as PG's Append skips it.
		left = pruneDummyUnionAllArms(left)
		// Restore final ORDER BY / LIMIT / OFFSET.
		s.OrderBy = savedOrderBy
		s.Limit = savedLimit
		s.Offset = savedOffset
		s.WithTies = savedTies
		// A trailing ORDER BY / LIMIT / OFFSET binds to the whole set
		// operation and references the combined output columns by name
		// or 1-based position (PostgreSQL §7.6). copyselect uses
		// `… UNION … ORDER BY 1`. M0097-0024.
		// The chain's data-modifying CTEs run once, ahead of the whole set
		// operation — the branches no longer preplan the WITH list.
		out, err := wrapSetOpSortLimit(s, left, cat, plannerSet, scope, upper, setOpTupleFraction)
		if err != nil {
			return nil, err
		}
		return wrapDMLCTEPrefix(out, dmlPlans), nil
	}
	// A grouping node stands for a parenthesised set-op operand with nothing
	// left of its own chain to fold — `(A UNION B) ORDER BY 1 LIMIT 2`, or the
	// leftmost branch of a chain reached from the block above with its SetOp
	// detached. Its value is the operand's; its own sort/limit (whatever was
	// written after the ')') wraps that value and resolves against the
	// operand's output columns, exactly as a trailing set-op sort/limit does.
	// M0125-0020.
	if s.SetOpOperand != nil {
		// A-01(ii) cut 2: shares the statement scope (see set-op branches above).
		// B-12e: and the statement's settings (plannerSet) — a parenthesised
		// operand plans under the session's GUCs, never the hard-wired defaults.
		st := mustPlanState(cat)
		st.passLock = st.lock.inherited
		operand, err := planSelectWithSettings(s.LockedOperand(), cat, plannerSet, scope)
		if err != nil {
			return nil, err
		}
		// C-17: a grouping node's own trailing sort/limit belongs to the
		// parenthesised operand it wraps; its fraction is this statement's.
		out, err := wrapSetOpSortLimit(s, operand, cat, plannerSet, scope, upper, searchTupleFraction(s.Limit, s.Offset, tupleFraction, cat))
		if err != nil {
			return nil, err
		}
		return wrapDMLCTEPrefix(out, dmlPlans), nil
	}
	// s.Distinct with empty target list is invalid in PostgreSQL (syntax error).
	// With targets it is handled by wrapping the final plan with a Distinct node.
	// See the wrapping below. M0097-0005.
	if s.Distinct && len(s.Targets) == 0 {
		return nil, &PlanError{
			Pos:     s.Pos(),
			Code:    "42601",
			Message: "syntax error at or near \"from\"",
		}
	}

	if s, err = inlineSetReturning(s, cat); err != nil {
		return nil, err
	}

	isSimpleSingle := len(s.From) == 1 && (len(s.FromExprs) == 0 || (len(s.FromExprs) == 1 && len(s.FromExprs[0].Joins) == 0))

	// M0145-0004: a UNION ALL appendrel's member scope carries
	// `plannerSet.appendrelMember` — it lifts the isSimpleSingle bypass
	// here so the member plans through the join search and its searched
	// rel carries a PartialPathlist the SETOP rel's partial arms can pick
	// from (jointreeappendrel.go). Read once, then cleared: the lift is
	// bounded to THIS scope — the member's own nested subqueries plan
	// under a cleared flag, exactly as they did before. The setop fold
	// above returns before this point for the union scope itself, so the
	// flag reaches member scopes intact.
	appendrelMember := plannerSet.appendrelMember
	// M0146-0132: a member PG pulls up into the parent (is_simple_subquery
	// && is_safe_append_member) is a RELOPT_OTHER_MEMBER_REL there, and
	// compute_parallel_worker exempts it from the parallel size cutoffs.
	// Decided on the member's own AST, before the rewrites below.
	appendrelOtherMember := appendrelMember && isSafeAppendMemberStmt(s, scope) &&
		!mayNeedAggregateStage(s, cat) && !needsWindowStage(s)
	plannerSet.appendrelMember = false
	plannerSet.appendrelLabel = false
	use := plannerSet.subquery
	plannerSet.subquery = nil
	// The same one-scope bound for the mark of an EXISTS body.
	existsSublinkBody := plannerSet.existsSublinkBody
	plannerSet.existsSublinkBody = false
	written := len(s.OrderBy)
	s = orderByDistinctOn(s)

	// M0145-0005 slice 4 (m0145-0005 design doc §"Slice 4"): the
	// one-relation scope is a searched problem like any other —
	// `make_one_rel` runs `set_base_rel_pathlists` (allpaths.c:221)
	// unconditionally before looking at the joinlist, so a single-FROM-item
	// statement routes through planFromClause and the join search. (The
	// legacy rule-based single-table bypass was deleted in M0145-0008.)
	var node Node
	var ctx *resolveContext

	if len(s.ValuesRows) > 0 && len(s.From) == 0 && len(s.Targets) == 0 {
		// Standalone VALUES statement: VALUES (r1), (r2), ...
		// M0097-0049. Return directly after building the node and applying
		// ORDER BY / LIMIT so we don't pass through the target-list projection
		// path (which would collapse to 0 columns for empty Targets).
		return planStandaloneValuesSelect(s, cat, plannerSet, scope)
	} else if len(s.From) == 0 {
		// Constant SELECT — `SELECT 1`. The target list resolves
		// against the empty schema.
		ctx = newResolveContext(nil, nil, plannerSet)
		ctx.cat = cat
		ctx.upper = upper
		node = &Values{
			pos:    s.Pos(),
			Rows:   [][]Expr{{}},
			schema: nil,
		}
	} else {
		// Cost-based join-order reordering: when every comma-FROM
		// take2 P3-12: the pre-search greedy FROM-list permutation
		// (reorderCommaFromByCardinality) is GONE. It placed
		// small-cardinality relations first, which was a join-ORDER
		// decision taken before the cost-based search ran — so it
		// biased the search's input rather than informing it, and the
		// search then had to re-derive an order from a list already
		// permuted on a different rule. The search chooses join order
		// on cost; a greedy pre-pass can only take that choice away.
		var err error
		// M0146-0005bn: subquery_push_qual runs before the subquery is
		// planned (subquerypushqual_ast.go).
		// M0146-0005dl: remove_useless_joins — an unread LEFT JOIN to a
		// unique-keyed table never reaches the FROM-clause planner.
		s = removeUselessLeftJoins(s, cat)
		// M0146-0115: remove_useless_self_joins — an inner self-join on a
		// unique key keeps one of the two scans.
		if change == nil {
			s = removeUselessSelfJoins(s, cat)
		}
		// M0146-0094: set_append_rel_size's push of the appendrel's
		// restrictions into its UNION ALL members.
		s = pushWhereQualsIntoUnionAllItems(s, cat, scope)
		s = pushWhereQualsIntoSubqueries(s, cat, scope)
		node, ctx, err = planFromClause(s, cat, plannerSet, scope)
		if err != nil {
			return nil, err
		}
		// M0145-0004: an appendrel member's ctx carries the flag to the
		// seam, where it lowers the one-relation floor so a single-leaf
		// member (`SELECT … FROM t`) still gets a searched rel — the
		// PartialPathlist carrier the parent's SETOP rel picks from.
		// Bounded to this scope: plannerSet.appendrelMember was already
		// cleared above, so the member's own nested subqueries do not
		// inherit it.
		if appendrelMember && ctx != nil {
			ctx.appendrelMember = true
			ctx.appendrelOtherMember = appendrelOtherMember
		}
		if existsSublinkBody && ctx != nil {
			ctx.existsSublinkBody = true
		}
	}
	// Make the catalog reachable from every resolveExpr call in
	// this SELECT — subquery planning recurses into Plan(inner,
	// cat) by reading ctx.cat. Set unconditionally so the
	// FROM-less and FROM-bearing branches converge.
	//
	// planParent (set by planSelectWithParent) wires the
	// lexical-scope parent for correlated subqueries — the
	// inner SELECT's top-level ctx points up to the outer
	// SELECT so resolveColumnRef can walk up.
	if ctx != nil {
		ctx.cat = cat
		ctx.parent = planParentOf(cat)
		// take2 P2-01: the per-statement planner context. Stamped DIRECTLY
		// here, in the same place `cat` and `parent` are, and resolved by the
		// cost sites from this field alone — never by walking `parent`, which
		// once came from the goroutine-unsafe package global `planParent`
		// (now the per-statement planState.parent, P0-E8).
		ctx.settings = plannerSet
		// A-01(ii) cut 2: the statement's rtableScope, stamped DIRECTLY
		// like the fields above. Sublink planners without the pointer
		// at hand read it back via rtableScopeFrom's parent walk.
		ctx.rtScope = scope
		// C-17 (P4-08): `root->tuple_fraction`, stamped HERE — the
		// convergent point every FROM arm reaches, before the join search
		// and before any upper rel is fetched. That is upstream's position:
		// `grouping_planner` folds LIMIT/OFFSET into the fraction at its
		// very top ("Tweak caller-supplied tuple_fraction if have
		// LIMIT/OFFSET", planner.c:1451) and only then calls
		// `query_planner`, so EVERY rel it later fetches — search rels and
		// the six upper rels alike — sees the same number.
		//
		// It used to be stamped in TWO places instead (the `s.Where != nil`
		// arm and the outer-link arm below), which covered the join search
		// but left a WHERE-less statement at zero: `SELECT … FROM t ORDER BY
		// a LIMIT 10` reached `create_ordered_paths` claiming all rows were
		// wanted, so `ConsiderStartup` was false on the ORDERED rel and
		// `getCheapestFractionalPath` degenerated to cheapest-total. The
		// search's own behaviour is unchanged by the move: both arms that
		// call `tryJoinSearch` already stamped it, and this assignment is
		// the same pure `searchTupleFraction` call, just earlier and
		// unconditional.
		ctx.tupleFraction = searchTupleFraction(s.Limit, s.Offset, tupleFraction, cat)
		var err error
		if s, err = use.dropUnusedAggregates(s, ctx, cat); err != nil {
			return nil, err
		}
		ctx.rootCheapestTotal = needsAggregateStage(s, ctx, cat)
	}

	// M0146-0028: a pulled-up FROM subquery's WHERE is part of this scope's
	// qual (pull_up_simple_subquery appends the subquery's quals to the
	// parent's), so a WHERE-less statement with pulled bodies takes this arm.
	var pulledQuals []Expr
	if ctx != nil {
		pulledQuals = ctx.pulledQuals
	}
	if change != nil {
		if err := change.bind(node, ctx); err != nil {
			return nil, err
		}
		if change.cursor != "" {
			node = currentRowScans(node, ctx.bindings[0].rtid, rtableScopeFrom(ctx), change.cursor)
		}
		if change.viewQual != nil {
			pulledQuals = append(pulledQuals[:len(pulledQuals):len(pulledQuals)], change.viewQual)
		}
	}
	if ctx != nil {
		pulledQuals = append(takeInnerOnSublinks(node, 0, ctx), pulledQuals...)
		ctx.onSublinks = nullableOnSublinks(node, 0, false, ctx)
	}
	pullUpSublinks := func(from Node, pred Expr) error {
		ctx.groupingSetsWrapAll = statementHasGroupingSets(s)
		joinlistBefore := ctx.joinlist
		ctx.jtPullup = pullUpSublinksIntoJointree(pred, ctx, cat, plannerSet)
		if err := ctx.planDraftsAgain(pred); err != nil {
			return err
		}
		numberPulledSublinks(from, s, ctx)
		ctx.repeatPullup = func() bool {
			if ctx.jtPullup == nil || !ctx.demotePullup(ctx.jtPullup.refused) {
				return false
			}
			ctx.joinlist = joinlistBefore
			ctx.jtPullup = pullUpSublinksIntoJointree(pred, ctx, cat, plannerSet)
			// The draft is a valid plan, too. An error of its foreign server comes again
			// when the plan runs.
			_ = ctx.planDraftsAgain(pred)
			numberPulledSublinks(from, s, ctx)
			return true
		}
		return nil
	}
	if s.Where != nil || len(pulledQuals) > 0 {
		// M0127-P5.6-g-iv: PG's `canonicalize_qual` (prepqual.c), which
		// upstream runs from `preprocess_expression` at exactly this point —
		// after parse analysis, before the qual is distributed to
		// baserestrictinfo / joinquals. It hoists the conjuncts common to
		// every arm of an OR out of the OR, so TPC-H Q19's thrice-repeated
		// `p_partkey = l_partkey` becomes one top-level join clause instead of
		// three residual ones the estimator charges DEFAULT_EQ_SEL for on top
		// of the equi-join key it already priced. See qual_canonical.go for
		// the full statement of why. `s` itself is NOT mutated: the parse tree
		// is shared with the view/rule deparsers, which must keep rendering
		// the query as written.
		//
		// R40/K69: same discipline, same reason — a reduceOuterJoins LEFT->
		// ANTI transplant (planFromClause, reduce_outer_joins.go) needs the
		// specific WHERE conjunct that forced it stripped, as PG does
		// (prepjointree.c: "must be removed to prevent bogus selectivity
		// calculations"). `whereClause` is a local rewrite; `s.Where` is
		// untouched, same as `whereQual` below.
		whereClause := s.Where
		if whereClause = withoutConjuncts(whereClause, ctx.usedTests); whereClause != nil && len(ctx.antiForcedNullCols) > 0 {
			whereClause = stripForcingNullQuals(whereClause, ctx.antiForcedNullCols, buildTableMap(s.FromExprs, cat), cat)
		}
		var whereQual parser.Expr
		if whereClause != nil {
			whereQual = canonicalizeQual(whereClause)
		}
		// R40/K69: whereQual can be nil here when a reduceOuterJoins
		// ANTI transplant's forcing conjunct was the ENTIRE WHERE
		// clause (stripForcingNullQuals above) — mirror the
		// single-relation arm's `rewritten == nil` convention
		// (restriction_is_always_true) rather than calling resolveExpr
		// on a nil Expr, which its own type switch does not special-
		// case and would reach a default/error arm.
		var pred Expr
		if whereQual != nil {
			var err error
			ctx.draftExists = existsConjuncts(whereQual)
			pred, err = resolveExpr(whereQual, ctx)
			ctx.draftExists = nil
			if err != nil {
				return nil, err
			}
			if err = coerceToBoolean(cat, &pred, "WHERE"); err != nil {
				return nil, err
			}
			// R44/K83 step A: see the sibling call in the single-relation
			// arm above.
			if pred, err = expandVirtual(pred, ctx.bindings, neverNullRow, cat); err != nil {
				return nil, err
			}
			if pred, err = foldQualConstants(pred, cat); err != nil {
				return nil, err
			}
			// M0145-0005: the NOT NULL-driven reduction PG applies to
			// every single-baserel restriction clause
			// (`restriction_is_always_true` / `restriction_is_always_false`,
			// initsplan.c's `add_base_clause_to_rel`). Slice 4 routed
			// single-table+WHERE scopes through THIS arm, so the reduction
			// lives here: without it `WHERE not_null_col IS NULL` plans as
			// a real scan under a Filter instead of PG's childless
			// `Result / One-Time Filter: false`. Single-binding scopes
			// only; widening it to multi-relation scopes is a separate,
			// corpus-visible change — ledgered, not smuggled in.
			reduced := false
			if len(ctx.bindings) > 1 && len(pulledQuals) == 0 && len(ctx.pulledDerived) == 0 &&
				fromJoinsInnerOnly(ctx.reducedFromOr(s.FromExprs)) {
				// M0146-0038: the same reduction for a scope of several
				// relations joined without outer joins — no Var of this
				// WHERE is nulled by a join, so `expr_is_nonnullable`'s
				// varnullingrels test passes for all of them (TPC-DS Q51's
				// `ws_item_sk IS NOT NULL` beside `ws_sold_date_sk =
				// d_date_sk`). Only always-true conjuncts are dropped; an
				// always-false one keeps the predicate as written, since
				// PG's constant-FALSE baserestrictinfo empties one
				// relation of a join goopg would otherwise still plan.
				if rewritten, alwaysFalse := reduceNotNullQualsWith(pred, scopeNonNullable(ctx.bindings)); !alwaysFalse {
					if rewritten == nil {
						reduced = true
					} else {
						pred = rewritten
					}
				}
			}
			if len(ctx.bindings) == 1 {
				rewritten, alwaysFalse := reduceNotNullQuals(pred,
					ctx.bindings[0].relation(), int(ctx.bindings[0].sourceIdx))
				switch {
				case alwaysFalse:
					// The childless Result the chooser arm builds, for
					// the reason stated there: PG emits no scan under a
					// false One-Time Filter.
					scanSchema := node.Output()
					node = &Result{pos: s.Where.Pos(), Targets: identityResultTargets(scanSchema),
						OneTimeFilter: &BooleanConst{pos: s.Where.Pos(), Value: false},
						Child:         nil, schema: scanSchema}
					reduced = true
				case rewritten == nil:
					// Every conjunct was always-true: the bare scan, no
					// Filter node at all.
					reduced = true
				default:
					pred = rewritten
				}
			}
			if reduced {
				// Downstream reads `whereQual != nil` as "there is a
				// Filter to search under" — the pre-DP arm asserts
				// `node.(*Filter)` on that basis. A reduced scope has no
				// Filter and nothing left to search, so the clause is
				// spent here.
				whereQual = nil
			} else {
				if len(pulledQuals) > 0 {
					// M0146-0116: the pulled bodies' quals first — PG
					// distributes a FromExpr's items before its own quals
					// (deconstruct_recurse), and that order is the
					// equivalence classes' member order.
					if change != nil && len(ctx.pulledDerived) == 0 {
						// rewriteTargetView puts a view's own last.
						pred = combineAnd(append([]Expr{pred}, pulledQuals...))
					} else {
						pred = combineAnd(append(append([]Expr{}, pulledQuals...), pred))
					}
				}
				node = &Filter{pos: s.Where.Pos(), Child: node, Predicate: pred}
			}
		}
		if whereQual == nil && len(pulledQuals) > 0 {
			// M0146-0028: no parent WHERE (or a fully stripped one) — the
			// pulled bodies' quals are the whole Filter.
			node = &Filter{pos: s.Pos(), Child: node, Predicate: combineAnd(pulledQuals)}
		}
		if f, ok := node.(*Filter); ok && scopeExcluded(f.Child, f.Predicate, appendrelOtherMember, cat, ctx.settings.ConstraintExclusion) {
			node, whereQual = dummyRelResult(f.Child), nil
		}
		// M0127-P5.9-b's `root->tuple_fraction` assignment lived HERE,
		// inside the WHERE arm, until C-17 (P4-08) moved it to the
		// convergent stamping block above — same call, same value, but
		// reached by every FROM arm rather than only the two that run the
		// join search. See the comment there.
		// C-07: `standard_qp_callback` runs here for the same reason
		// `preprocess_limit` does — before `query_planner` builds a rel.
		ctx.setQueryPathkeys(s)
		ctx.target, ctx.selectColumns = ctx.scanJoinTarget(change.computedByScan(s), cat), selectListColumns(s)
		reads := withoutPulledStars(s, ctx.pulledDerived)
		ctx.neededCols, ctx.neededColsKnown = neededColumnNames(reads)
		ctx.outputCols, ctx.outputColsKnown = outputColumnNames(reads)
		addPulledBodyColumnNames(ctx)
		addBareStarOnlyNeededColumns(ctx, s)
		expandWholeRowColumnNames(ctx, s, cat)
		annotateForeignLeaves(node, s, ctx, cat)
		// M0145-0003: the WHERE-clause sublinks are pulled up HERE —
		// PG's pull_up_sublinks position, before join-order search —
		// into leaf entries + SpecialJoinInfo on ctx.jtPullup, which
		// tryJoinSearch folds into the one search problem
		// (jointreepullup.go). The predicate itself is NOT rewritten: a
		// pulled sublink keeps its planned body, and is a SubPlan if the
		// search declines it.
		if f, okf := node.(*Filter); okf {
			if err := pullUpSublinks(f.Child, f.Predicate); err != nil {
				return nil, err
			}
			if ctx.jtPullup != nil {
				// M0145-0007 slice 3 census (nlicensus.go).
				noteSublinkRoute(spineRouteJointree)
			} else if countSublinksInExpr(f.Predicate) > 0 {
				noteSublinkRoute(spineRouteKept)
			}
		} else if len(ctx.onSublinks) > 0 {
			if err := pullUpSublinks(node, nil); err != nil {
				return nil, err
			}
		}
		// R40/K69: a fully-stripped WHERE (stripForcingNullQuals elided
		// the entire clause) leaves `node` as the bare join tree, never
		// a Filter — the `whereQual == nil` arm below.
		if n, err := pushForeignSubqueries(node, ctx, cat); err != nil {
			return nil, err
		} else if n != nil {
			node = n
		} else if f, ok := node.(*Filter); ok {
			// Run the join-order search over the left-deep CROSS
			// chain. Until M0127-P6.3 this door led to the
			// subset-bitmask bushy DP (bushy.go, deleted); it now
			// leads to the PG-shaped search alone. See
			// joinsearchseam.go.
			if newChild, newPred := tryJoinSearch(f.Child, f.Predicate, ctx, cat); newPred == nil {
				node = newChild // all conjuncts consumed → remove Filter
			} else if newChild != f.Child {
				f.Child = newChild
				f.Predicate = newPred
				node = pushPredicatesIntoCrossJoins(node, cat)
			} else {
				// Comma-FROM produces a left-deep CROSS-join chain.
				// Push WHERE-side equalities into the deepest Join
				// whose schema spans both sides so the planner can
				// pick hash join instead of running a Cartesian
				// product through Filter. See
				// internal/planner/pushdown.go.
				node = pushPredicatesIntoCrossJoins(node, cat)
			}
		} else if whereQual == nil {
			// R40/K69: the WHERE clause existed (`s.Where != nil`) but
			// was entirely the forcing IS NULL conjunct(s)
			// `stripForcingNullQuals` elided — `node` is the bare join
			// tree, not a `*Filter`, so neither arm above runs. The
			// join-order search must still run so an ANTI-demoted item
			// gets a cost-based join order rather than the untouched
			// left-deep CROSS chain (K27's eligibility axis) — mirrors
			// the WHERE-less `joinTreeHasOuterLink` arm below exactly
			// (nil predicate, same `tryJoinSearch` call).
			if newChild, newPred := tryJoinSearch(node, nil, ctx, cat); newPred == nil {
				node = newChild
			} else if newChild != node {
				node = &Filter{pos: node.Pos(), Child: newChild, Predicate: newPred}
			}
		}
		// Push outer-only quals below a LATERAL join onto its outer
		// child so a side-effecting lateral RHS (e.g. verify_heapam)
		// is only opened for outer rows that pass the restriction.
		// See pushOuterQualsIntoLaterals in pushdown.go.
		node = pushOuterQualsIntoLaterals(node)

		// M0145-0008: the one-relation rule-based index producer, on a scope
		// the search left as a bare seq-scan tree.
		//
		// It was restored at the cutover because the search's base-rel
		// pathlist then had no producer for a correlated (outer-reference)
		// key, so TPC-H Q17's correlated body came out `Filter{SeqScan}`,
		// read as not probe-cheap (`innerPlanIsIndexProbeCheap`) and was
		// decorrelated into a whole-table GROUP BY (1021 ms -> 11155 ms).
		// M0146-0015a gave the search that producer, and on TPC-H and
		// TPC-DS SF0.25 this rule no longer fires on a correlated scope.
		// Its correlated half (an IndexScan keyed on an outer column) is
		// retired (M0146-0073): it last covered an outer key goopg typed
		// int8 against an int4 index column, which M0146-0062 fixed. The
		// uncorrelated half remains and can override a costed Seq Scan PG
		// keeps (M0146-0060).
		//
		// Its multi-conjunct twin `flattenStrandedSeqScanFilters`
		// (M0145-0027) is deleted (M0146-0012 slice 2): the search
		// builds Q20's probe itself, and the flatten only replaced a
		// searched leaf with an unsearched one priced far under PG
		// (TPC-DS Q41's correlated item scan 180 vs PG's 4029).
		// M0146-0028b: not for a pulled-up derived table — the index
		// producer rebuilds the scan from the statement's own WHERE alone
		// and would drop the pulled body's quals.
		//
		// M0146-0060: it now fires only for a LIKE prefix, the one restriction
		// whose index path the search does not build (PG derives the
		// `col ~>=~ 'pfx' AND col ~<~ 'pfy'` index quals in
		// match_pattern_prefix, indxpath.c / like_support.c). Every other
		// uncorrelated restriction is the costed search's call: with
		// statistics it elects PG's Index / Bitmap / Index Only Scan, and on
		// a relation where PG keeps its Seq Scan the rule no longer overrides
		// it with a heuristic index scan that never competed on cost.
		if isSimpleSingle && whereQual != nil && len(ctx.pulledDerived) == 0 && planIsBareSeqScanTree(node) {
			onlyFrom := len(s.From) == 1 && s.From[0].Only
			if whereForIndex := injectLikeRangePredicates(whereQual, ctx.isByteaColumn); whereForIndex != whereQual {
				if idxNode, ok, err := planIndexScanFromWhere(whereForIndex, ctx, cat, !onlyFrom); err != nil {
					return nil, err
				} else if ok {
					node = idxNode
				}
			}
		}
	} else {
		// M0145-0005 slice 4, unconditional since the M0145-0008 legacy
		// deletion: every filterless scope reaches the seam. A WHERE-less
		// single-table statement (`SELECT … FROM t`) is the one-relation
		// search the floor admits, and a filterless inner join is searched
		// whole. A declined seam still returns the tree untouched.
		// M0145-0004: a UNION ALL appendrel's
		// member scope plans through the join search even when the
		// member has no WHERE and no outer link (a bare `SELECT … FROM t`
		// member, the benchmark corpus's dominant shape). PG gives every
		// appendrel member its own rel with a full pathlist — the
		// partial_pathlist the parent's add_paths_to_append_rel picks
		// from; the searchedTree stamp is what carries that rel out to
		// setOpBranchRelOf.
		//
		// M0134-0188: a FROM tree with no WHERE at all. No *Filter wrapper
		// exists, so the seam chain above — which lives entirely inside the
		// `s.Where != nil` branch — never ran for such a statement, and its
		// scans kept their syntactic access methods unexamined. TPC-H Q13's
		// `customer LEFT JOIN orders` subquery is exactly this shape, and its
		// customer scan can only become PG's covering `Index Only Scan
		// using customer_pk` through the search's base-rel path generation.
		//
		// The search is invoked with a nil predicate (an empty conjunct
		// list); a declined search returns the tree untouched, and a residual
		// can only arise from unconsumed ON quals, which the Filter below
		// preserves exactly as the *Filter arm's does. The needed-column set
		// is populated here for the same reason the WHERE arm populates it:
		// the search reads it. (`tupleFraction` was stamped for both arms at
		// the convergent block above — C-17.)
		// C-07: as in the `*Filter` arm above.
		ctx.setQueryPathkeys(s)
		ctx.target, ctx.selectColumns = ctx.scanJoinTarget(change.computedByScan(s), cat), selectListColumns(s)
		reads := withoutPulledStars(s, ctx.pulledDerived)
		ctx.neededCols, ctx.neededColsKnown = neededColumnNames(reads)
		ctx.outputCols, ctx.outputColsKnown = outputColumnNames(reads)
		addPulledBodyColumnNames(ctx)
		addBareStarOnlyNeededColumns(ctx, s)
		expandWholeRowColumnNames(ctx, s, cat)
		annotateForeignLeaves(node, s, ctx, cat)
		if len(ctx.onSublinks) > 0 {
			if err := pullUpSublinks(node, nil); err != nil {
				return nil, err
			}
		}
		if n, err := pushForeignSubqueries(node, ctx, cat); err != nil {
			return nil, err
		} else if n != nil {
			node = n
		} else if newChild, newPred := tryJoinSearch(node, nil, ctx, cat); newPred == nil {
			node = newChild
		} else if newChild != node {
			node = &Filter{pos: node.Pos(), Child: newChild, Predicate: newPred}
		}
	}

	// The MultiHashJoin packing pass (`rewriteMultiWayChain`, guarded by
	// `mhjPackingEnabled`) ran here until M0127-P6.2 deleted it (08 §4). PG has
	// no MHJ, so the search's binary tree is now final and the
	// order-then-rewrite mismatch that regressed Q9 cannot recur.
	//
	// M0054-0006a-pre: walk the plan tree and route single-table
	// constant-RHS equality predicates from `*Filter` wrappers into
	// the matching `*SeqScan` input by rewriting it to `*IndexScan`.
	// Closes the M0054-0003d Q8 case
	// (`p_type = 'ECONOMY ANODIZED STEEL'` →
	// `Index Scan using idx_part_type on part`).
	node = rewriteScanInputsWithSingleTablePredicates(node, cat, plannerSet)
	// (M0054-0006's nested-loop-index post-pass, rewriteJoinsToNLI, ran
	// here until M0147-0051 deleted it: PG has no such pass, and once
	// M0147-0053 let the search build its last customer it rewrote no join.)
	// `remapColumnRefsAfterRewrite(node)` ran here until C-20b (take3 08
	// §9.2): a tree walk that had mutated nothing since M0127-P6.2 deleted
	// the MHJ posmap it was built around. joinlayout.go carries the proof.
	// `remapWithBindings(node, ctx.bindings)` was the second pass here —
	// "use FROM-clause bindings to correct any remaining order differences
	// (OID != FROM order)" — until C-20b measured it moving zero ColumnRefs
	// across TPC-H and TPC-DS on both GOOPG_PGSHAPED_DP arms. joinlayout.go
	// carries the census.
	// RC-1b's `pushSingleSourceFiltersAfterRemap` ran here — after the remap,
	// so that ColumnRef indices and table offsets finally shared one
	// coordinate space — until M0127-P6.2 deleted it with the node it pushed
	// into. Its position in this pipeline is the surviving lesson: the
	// binary-Join sibling below is pinned to the same point for the same
	// reason (see its own note).
	// M0125-0004 (TPC-DS Q75): the binary-join sibling of the pass
	// above. Copy a residual conjunct that references exactly one input
	// of an INNER Join onto that input, so a single-relation restriction
	// is applied before the side-mixed residual runs — PG's
	// distribute_restrictinfo_to_rels placement. Pinned HERE, after the
	// last applyJoinTreePosMap (inside remapWithBindings): a conjunct pushed
	// before that walker runs would land in the wrong coordinate space, and
	// (in the packed-node shape RC-1b hit) would never be revisited at all.
	// Design: docs/design/0125-0004-q75-join-residual-evaluation-order.md.
	// C-02c: the pass may splice out Filters whose every conjunct moved
	// below, so it returns the replacement tree.
	node = pushSingleSideQualsIntoInnerJoinInputs(node)
	if n, err := pushForeignJoinTrees(node, ctx, cat); err != nil {
		return nil, err
	} else {
		node = n
	}
	// M0145-0008o: PG's gating plan for pseudoconstant WHERE quals — an
	// uncorrelated sublink conjunct becomes a Result's One-Time Filter above
	// the scope's FROM tree instead of a per-row Filter (create_gating_plan).
	node = gatePseudoconstantQuals(node, cat)
	// M0146-0129: an outer join whose ON clause is constant FALSE / NULL
	// never reads its nullable side; PG plans that side as a dummy rel
	// (populate_joinrel_with_paths' JOIN_LEFT arm).
	node = dummyConstantFalseOuterJoinSides(node)
	memoizeLaterals(node, cat, plannerSet.costParams())

	ctx.chargeScanJoinTarget(node)

	if change == nil { // the RETURNING list has names of its own
		if s, err = expandStars(s, ctx); err != nil {
			return nil, err
		}
	}

	// S6 (0134-0001 P2) min/max rewrite, forward half: port
	// preprocess_minmax_aggregates (planagg.c:73) so a bare `min(<col>)`
	// aggregate becomes `Result → InitPlan → Limit → IndexOnlyScan|SeqScan`,
	// matching PG's EXPLAIN (costs off) for the forward min blocks. Runs BEFORE
	// buildAggregateStage (upstream calls it from grouping_planner right before
	// query_planner — planner.c:1617). On a rewrite the Result is returned
	// directly; on a
	// rejection we fall through to the ordinary Aggregate path untouched.
	//
	// S19 (M0134-0001): ORDER BY / SELECT DISTINCT are no longer gated inside
	// rewriteMinMaxAggregates (PG's planagg.c doesn't gate on them either —
	// see the comment there). wrapMinMaxOrderByDistinct re-attaches the
	// equivalent Sort/Distinct wrap, mirroring the shared ORDER BY sort build
	// (~1428-1518 below) and the plain-DISTINCT Unique wrap (~1824-1855
	// below) so the executed semantics stay identical to the un-rewritten
	// Aggregate path. If any ORDER BY item can't be resolved against the
	// rewritten output (or the query is DISTINCT ON), wrapMinMaxOrderByDistinct
	// declines (ok=false) and we fall through to the ordinary Aggregate path —
	// the escape hatch: a declined rewrite is always correct, a wrong wrap is
	// not.
	// C-12: `root->tuple_fraction` as the ORDERED upper rel will see it,
	// read HERE because `ctx` is still the FROM-clause context the join
	// search stamped it on — `buildAggregateStage`, `buildWindowStage` and
	// the SRF arm each replace `ctx` with one over their own output schema,
	// and the ORDER BY sites below would read a zero off any of those.
	orderTupleFraction := ctx.tupleFraction
	fromCtx := ctx
	// C-13b: `cost_tuplesort`'s `limit_tuples` as the ORDERED upper rel will
	// see it, read HERE beside the fraction for the same reason — resolved
	// against the FROM-clause context, before the aggregate/window/SRF
	// stages replace it. -1 unless the statement carries a constant
	// LIMIT (+ optional constant OFFSET) without WITH TIES; the SRF
	// post-sort arm always passes -1 (`have_postponed_srfs`, planner.c:1856).
	orderLimitTuples := limitTuplesForOrderedSort(s, cat)
	var minmax Node // to be compared with the aggregation
	if rewritten, byCost, ok, err := rewriteMinMaxAggregates(s, ctx, cat); err != nil {
		return nil, err
	} else if ok {
		if wrapped, wrapOK := wrapMinMaxOrderByDistinct(s, rewritten, cat, plannerSet, upper, orderTupleFraction); wrapOK {
			if !byCost {
				return wrapped, nil
			}
			minmax = wrapped
		}
	}

	var agg *aggregateSurface
	// `savedBindings := ctx.bindings` was taken here because
	// `buildAggregateStage` replaces ctx with the aggregate's own scope,
	// and the two bindings-keyed remap passes below (aggregate exprs, top
	// Project) had to run against the FROM-clause bindings the targets were
	// resolved in. Both passes were deleted by C-20b, and the snapshot with
	// them.
	if needsAggregateStage(s, ctx, cat) {
		var having Expr
		var err error
		node, ctx, agg, having, err = buildAggregateStage(s, node, ctx, cat)
		if err != nil {
			return nil, err
		}
		if having != nil {
			node = &Filter{pos: s.Having.Pos(), Child: node, Predicate: having}
		}
		// `remapAggExprsWithBindings` ran here, remapping the aggregate
		// stage's GroupExprs / Agg.Arg (never the HAVING predicate, which
		// uses aggregate-output indices) from FROM-clause order onto the
		// actual scan offsets — until C-20b measured it moving nothing on
		// either corpus. joinlayout.go carries the census.
		// C-15 (P4-06): the aggregate is the GROUP_AGG upper rel's path
		// now — `create_grouping_paths` over the finished child, priced
		// by `cost_agg` (groupingpaths.go) — and no longer the bare node
		// three GUC-gated rules mutate. The S8 rules' outcome logic
		// (index-ordered input, presorted keys, enable_hashagg bridge)
		// survives inside the producer as candidate builders; what is
		// gone is GUC-gated outcome-forcing with no price comparison.
		// Same spec, winning strategy, priced input. The producer writes the
		// winner back onto agg.node in place (the rules mutated in place,
		// so node, the HAVING filter, and agg.node alias it).
		// M0145-0008m: every functionally-dependent column read above the
		// aggregate joins the Passthrough list BEFORE the election, so no
		// candidate that narrows the aggregate's input can omit it.
		prefetchFuncDepPassthroughs(s, agg)
		agg.node.read = columnsAboveGrouping(s, agg)
		grouped, gerr := createGroupingPaths(upper, agg.node, having, cat, plannerSet, orderTupleFraction)
		if gerr != nil {
			return nil, gerr
		}
		if grouped != Node(agg.node) { // partition by partition, with HAVING
			agg.serial, agg.appended, node = node, grouped, grouped
		}
		// B-01c second cut: the producer above may replace the
		// Aggregate's child with a narrower IndexOnlyScan and remap the
		// group-input indices to the new positions, so the
		// construction-time keep (projected against the old child
		// schema) is recomputed-or-unknown here. Keys-only — the upper
		// tree is not built yet. Payload-only, no plan change.
		stampAggregateInputTarget(agg.node, nil)
	} else if s.Having != nil {
		return nil, &PlanError{
			Pos:     s.Having.Pos(),
			Code:    "42803",
			Message: "column must appear in the GROUP BY clause or be used in an aggregate function",
		}
	}

	// M0103-0008 final sub-step: lower target-list IndirectionStar with
	// aggregate args (e.g. `(srf(array_agg(...))).*`) into a ProjectSet
	// wrapper sitting above the Aggregate node. The libpqrcv
	// `fetch_table_list` probe against a goopg publisher hits exactly
	// this shape.
	var ps *ProjectSet
	if agg != nil {
		for _, t := range s.Targets {
			is, ok := t.Expr.(*parser.IndirectionStar)
			if !ok {
				continue
			}
			fc, ok := is.Source.(*parser.FuncCall)
			if !ok {
				return nil, &PlanError{Pos: is.Pos(), Code: "0A000",
					Message: "(expr).* requires a function-call source"}
			}
			compName := fc.Name.Name
			compSchema := projectSetCompositeSchema(compName)
			if compSchema == nil {
				return nil, &PlanError{Pos: fc.Pos(), Code: "0A000",
					Message: fmt.Sprintf("set-returning function %q is not supported in ProjectSet", compName)}
			}
			args := make([]Expr, 0, len(fc.Args))
			for _, a := range fc.Args {
				pa, err := resolveExprAfterAggregate(a, agg)
				if err != nil {
					return nil, err
				}
				args = append(args, pa)
			}
			ps = &ProjectSet{
				pos:     is.Pos(),
				Child:   node,
				SrfName: compName,
				SrfArgs: args,
				schema:  compSchema,
			}
			node = ps
			// Downstream resolution (ORDER BY, LIMIT, target list)
			// reads from the ProjectSet's expanded output, not the
			// aggregate. Reset ctx + agg so the existing branches
			// hit the non-aggregate path.
			ctx = newResolveContext(nil, ps.Output(), plannerSet)
			ctx.cat = cat
			ctx.upper = upper
			// A-01(ii) cut 2: rebuilt contexts keep the statement scope.
			ctx.rtScope = scope
			agg = nil
			break
		}
	}

	var win *windowSurface
	if needsWindowStage(s) {
		var err error
		node, ctx, win, err = buildWindowStage(s, node, ctx, agg, cat, upper, plannerSet, orderTupleFraction, ps)
		if err != nil {
			return nil, err
		}
	}

	// items is s with each ORDER BY and DISTINCT ON item replaced by what it
	// names in the select list.
	itemCtx := ctx // ctx changes with the ProjectSet
	names := selectListNames{s.Targets, func(ts []parser.ResTarget) ([]Expr, Schema, error) {
		switch {
		case win != nil:
			return resolveTargetsAfterWindow(ts, win)
		case agg != nil:
			return resolveTargetsAfterAggregate(ts, agg)
		}
		return resolveTargets(ts, itemCtx)
	}}
	items, err := names.namedItems(s, written, ps)
	if err != nil {
		return nil, err
	}

	// SELECT-list SRF expansion (generate_series in SELECT target list). M0097-0045.
	// Sort placement depends on whether ORDER BY references:
	//   (a) PS output columns (SELECT list aliases / column names) → sort AFTER PS
	//   (b) base-table columns not in SELECT list (e.g. tenthous)  → sort BEFORE PS
	// Decision: try to resolve each ORDER BY key against the PS output schema first.
	// If ALL keys resolve in PS output → sort after PS.
	// If ANY key only resolves in child schema → sort before PS (pre-sort).
	var selectSrfPending *ProjectSet // set when SRF is detected; applied after sort
	var selectSrfPreSort bool        // true → sort BEFORE PS
	// Also run SRF detection when agg != nil: an aggregate result row can be
	// expanded by generate_series/unnest in the same SELECT list. M0097-0035.
	hidden := 0 // the ORDER BY items at the end of the list
	if ps == nil {
		with, n := withSetKeys(s, items, written, cat)
		srfPS, srfErr := buildSelectSrfProjectSet(with, node, ctx, agg, win)
		if srfErr != nil {
			return nil, srfErr
		}
		if srfPS != nil {
			if with != s {
				s, hidden, names.targets = with, n, with.Targets
				if items, err = names.namedItems(s, written, ps); err != nil {
					return nil, err
				}
				for i := len(srfPS.schema) - n; i < len(srfPS.schema); i++ {
					srfPS.schema[i].Name, srfPS.schema[i].Resjunk = "?column?", true
				}
			}
			selectSrfPending = srfPS
			// PostgreSQL sorts before the expansion unless a set-returning
			// function is a key itself (make_sort_input_target).
			selectSrfPreSort = written > 0 && !s.Distinct && !sortsBySet(items, srfPS, ctx, agg, win, cat)
		}
	}

	// The target of the last stage is computed below the Sort.
	var (
		targets    []Expr
		schema     Schema
		targetsErr error
		resolved   bool
	)
	if late := ctx.lateTarget; agg != nil || win != nil {
		if change == nil && ps == nil && selectSrfPending == nil {
			if resolved = true; win != nil {
				targets, schema, targetsErr = resolveTargetsAfterWindow(s.Targets, win)
			} else {
				targets, schema, targetsErr = resolveTargetsAfterAggregate(s.Targets, agg)
			}
			if targetsErr != nil {
				return nil, targetsErr
			}
			entries := slices.Clone(targets)
			if len(targets) == len(s.Targets) {
				for _, o := range s.OrderBy {
					if e := resolveOrderBySubstitution(o.Expr, s.Targets); targetNumber(e, s.Targets) < 0 && !hasParserSublink(e) {
						if r, err := resolveKey(e, ctx, agg, win); err == nil {
							entries = append(entries, r)
						}
					}
				}
			}
			var grouped *Aggregate
			kind := UpperWindow
			if agg != nil {
				grouped = agg.node
			}
			if win == nil {
				kind = UpperGroupAgg
			}
			now, wait := sortInputTarget(s, entries, orderTupleFraction > 0, cat, aggOutputOps(grouped))
			chargeUpperTarget(plannerSet.costParams(), fetchUpperRel(upper, kind, 0, orderTupleFraction), node, now)
			late = wait
		}
		ctx.lateTarget = late
	}
	lateTarget := ctx.lateTarget

	// Build ORDER BY sort keys.  For SRF mode:
	//   - Pre-sort (selectSrfPreSort): resolve against child schema (ctx unchanged).
	//   - Post-sort (default SRF): resolve against PS output schema.
	// Build pre-sort keys now; post-sort keys are built after PS is wired in.
	var keys []SortKey
	// keyExprs has the expression of each key, keySort the node that sorts by
	// them (stampSortTargets).
	var keyExprs []parser.Expr
	var keySort Node
	// keysWritten counts the keys of the ORDER BY clause itself.
	keysWritten := 0
	if len(s.DistinctOn) > 0 {
		if err := checkDistinctOn(items, s.DistinctOn, written, ctx, agg, win); err != nil {
			return nil, err
		}
	}
	unsorted, targetCtx := node, ctx
	// orderBy has the keys that the Sort does without, too.
	var orderBy []SortKey
	var classes *columnClasses
	if ps == nil && (len(s.OrderBy) > 0 || s.Distinct || len(s.DistinctOn) > 0) {
		classes = newColumnClasses(s, fromCtx)
	}
	// B-01c Slice 1: the ORDER BY Sort node built below (normal/pre-sort arm
	// and SRF post-sort arm), for the finalized above-aware re-stamp just
	// before return. Construction-time stamping is keys-only (above unknown
	// until the Limit/Project upper tree exists); the re-stamp overwrites it
	// with keys ∪ above. Both stamps are assert-only — no plan mutation.
	var orderSort *Sort
	if len(s.OrderBy) > 0 && (selectSrfPending == nil || selectSrfPreSort) {
		// Normal path OR SRF pre-sort path.
		keys = make([]SortKey, 0, len(items.OrderBy))
		for i, sb := range items.OrderBy {
			// The names are resolved BEFORE the column resolver, so the
			// post-aggregate path sees the same parser.Expr that built the
			// aggregate stage's target (TPC-H Q3, Q5, Q9, Q10, Q21).
			expr := sb.Expr
			// M0146-0005ak: an item a WHERE constant pins sorts nothing
			// (PG's redundant sort pathkey, groupkeyconst.go).
			e, err := resolveKey(expr, ctx, agg, win)
			if err != nil {
				return nil, err
			}
			constant := itemPinned(expr, s, classes, fromCtx) || isConstantKey(e, cat)
			if !constant || targetNumber(expr, s.Targets) < 0 {
				orderBy = append(orderBy, SortKey{Expr: e, Constant: constant})
			}
			if constant {
				if _, err := sortKey(cat, sb, e); err != nil {
					return nil, err
				}
				continue
			}
			k, err := sortKey(cat, sb, e)
			if err != nil {
				return nil, err
			}
			if s.Distinct || slices.ContainsFunc(s.GroupBy, func(g parser.Expr) bool { return parserSortExprEqual(g, sb.Expr, s) }) {
				if err := checkOwnEquality(sb, k); err != nil {
					return nil, err
				}
			}
			if i >= written && hasSortKey(keys, k) {
				continue
			}
			keys = append(keys, k)
			keyExprs = append(keyExprs, expr)
			if i < written {
				keysWritten++
			}
		}
		// M0141-S2a-fix1-sweep-a: derive the ORDERED rel's narrow cost-input
		// keep-set (sort keys ∪ the statement's own final SELECT-list
		// output columns) before costing, the plain top-level ORDER BY arm
		// only (ordered_input_narrow.go). Declines to nil (today's
		// full-width sizing) whenever a ProjectSet of either kind is
		// pending — its expanded schema is not this function's to name.
		var orderedNarrowKeep []int
		if selectSrfPending == nil {
			if aboveNames, ok := finalSelectOutputNames(s, ctx, agg, win, ps, false); ok {
				if keep, ok2 := deriveOrderedSortInputKeep(keys, aboveNames, ok, node); ok2 {
					orderedNarrowKeep = keep
				}
			}
		}
		// C-12 (P4-03): the ORDER BY Sort is the ORDERED upper rel's path
		// now — `create_ordered_paths` over the finished child, priced by
		// `cost_sort` through `addPath` (upperordered.go) — and no longer
		// the bare `&Sort{…}` rewrite. Same node at the same position with
		// the same keys; what changed is that the node carries a real
		// cost, external-merge arm included. The registry is the
		// function-local `upper` rather than `ctx.upper`: the aggregate and
		// window stages hand back contexts of their own, and the rel must
		// be this scope's whichever context is current.
		// R47 slice 2 (K101): before stacking the Sort, let the ORDERED
		// rel adjudicate the GROUP_AGG survivors — a sorted candidate
		// whose emission order already delivers the ORDER BY needs no
		// Sort (PG's `create_ordered_paths` over ALL input paths).
		// Normal arm only: SRF pre/post-sort shapes are excluded, and
		// any decline runs the call below on the pristine rel.
		var loopBuilt Node
		loopElected := false
		if selectSrfPending == nil {
			loopBuilt, loopElected = electOrderedGrouping(upper, agg, node, keys, s.Pos(), plannerSet.costParams(), orderTupleFraction, orderLimitTuples, orderedNarrowKeep)
		}
		if loopElected {
			node = loopBuilt
		} else {
			limitTuples := orderLimitTuples
			if selectSrfPending != nil {
				limitTuples = -1 // have_postponed_srfs: a row may expand to none
			}
			node = createOrderedPaths(upper, node, keys, s.Pos(), plannerSet.costParams(), orderTupleFraction, limitTuples, orderedNarrowKeep)
		}
		if s.Distinct && len(s.DistinctOn) == 0 && agg == nil && win == nil && selectSrfPending == nil {
			// create_distinct_paths chooses among all paths of the input, and
			// ORDER BY comes after it.
			node = unsorted
		}
		if node != unsorted {
			keySort = node
		}
		if srt, ok := node.(*Sort); ok {
			// B-01c Slice 1: keys-only construction stamp (above not yet
			// built); the above-aware re-stamp happens before return.
			// Assert-only. `createSortPlan` does not stamp (DESIGN §5.2).
			orderSort = srt
			stampSortInputTarget(orderSort, nil)
		}
	}
	// Wire the ProjectSet into the plan (after pre-sort if applicable).
	// Then build post-sort keys on the PS output if needed.
	distinctDone := false
	if selectSrfPending != nil {
		if d := distinctOnBelowSet(items, node, ctx, agg, win); d != nil && selectSrfPreSort {
			node, distinctDone = d, true
		}
		selectSrfPending.Child = node
		node = selectSrfPending
		ps = selectSrfPending
		ctx = newResolveContext(nil, selectSrfPending.schema, plannerSet)
		ctx.cat = cat
		ctx.upper = upper
		// A-01(ii) cut 2: rebuilt contexts keep the statement scope.
		ctx.rtScope = scope
		// Post-sort: an item is a column of the ProjectSet, the one of the
		// target it is equal to or one added for it.
		if len(s.OrderBy) > 0 && !selectSrfPreSort {
			psSchema := selectSrfPending.schema
			keys = make([]SortKey, 0, len(s.OrderBy))
			unsorted = node
			for i, sb := range items.OrderBy {
				var e Expr
				if j := names.indexOf(sb.Expr); j >= 0 && j < len(psSchema) {
					e = &ColumnRef{pos: sb.Expr.Pos(), Index: j, Name: psSchema[j].Name, Type: psSchema[j].Type}
				} else {
					in, err := resolveKey(sb.Expr, targetCtx, agg, win)
					if err != nil {
						return nil, err
					}
					e = selectSrfPending.columnFor(sb.Expr, in, s.Targets)
				}
				k, err := sortKey(cat, sb, e)
				if err != nil {
					return nil, err
				}
				if i >= written && hasSortKey(keys, k) {
					continue
				}
				keys = append(keys, k)
				keyExprs = append(keyExprs, sb.Expr)
				if i < written {
					keysWritten++
				}
			}
			// C-12: the SRF post-sort arm goes through the same ORDERED
			// rel producer as the normal arm. PG hands this arm no LIMIT
			// bound (`have_postponed_srfs ? -1.0 : limit_tuples`,
			// planner.c:1856) — the Sort sits above the ProjectSet
			// expansion, so the pre-expansion count is not a bound on its
			// input; the fraction itself is the statement's, captured above.
			// M0141-S2a-fix1-sweep-a: the SRF post-sort Sort already runs
			// directly over the ProjectSet's own output — nothing wider
			// sits between them to narrow away — so this arm passes no
			// keep (full-width, unchanged by the sweep).
			node = createOrderedPaths(upper, node, keys, s.Pos(), plannerSet.costParams(), orderTupleFraction, -1, nil)
			if node != unsorted {
				keySort = node
			}
			if srt, ok := node.(*Sort); ok {
				// B-01c Slice 1: SRF post-sort arm — same keys-only stamp as the normal arm.
				orderSort = srt
				stampSortInputTarget(orderSort, nil)
			}
		}
	}
	var deferredLim, deferredOff Expr
	deduplicates := (s.Distinct || len(s.DistinctOn) > 0) && !distinctDone
	if s.Limit != nil || s.Offset != nil || s.WithTies {
		var lim, off Expr
		if s.Limit != nil {
			e, err := resolveLimitCount(s, ctx, cat)
			if err != nil {
				return nil, err
			}
			lim = e
		}
		if s.Offset != nil {
			e, err := resolveLimit(s.Offset, ctx, cat, "OFFSET")
			if err != nil {
				return nil, err
			}
			off = e
		}
		// Collect ORDER BY key expressions for WITH TIES comparison.
		var tiesKeys []Expr
		if s.WithTies {
			for i, k := range keys[:keysWritten] {
				e := k.Expr
				if selectSrfPreSort {
					e = selectSrfPending.columnFor(keyExprs[i], e, s.Targets)
				}
				tiesKeys = append(tiesKeys, e)
			}
		}
		if deduplicates {
			// R83: LIMIT counts the rows that DISTINCT returns; it is put
			// above that stage below.
			deferredLim, deferredOff = lim, off
		} else if limitNeeded(lim, off) {
			node = &Limit{pos: s.Pos(), Child: node, Limit: lim, Offset: off,
				WithTies: s.WithTies, TiesKeys: tiesKeys}
		}
	}

	if resolved {
		// above
	} else if change != nil {
		if ps != nil || win != nil || agg != nil {
			return nil, change.misplaced(agg != nil, win != nil)
		}
		targets, schema, err = change.targets(ctx, cat, scope)
	} else if ps != nil {
		// Identity passthrough over the ProjectSet's expanded composite.
		// The IndirectionStar in s.Targets is consumed by the ProjectSet;
		// the wrapping Project becomes a no-op identity that surfaces the
		// expanded columns.
		schema = ps.Output()
		if selectSrfPending != nil {
			schema = schema[:len(s.Targets)-hidden] // columnFor may have added others
		}
		targets = make([]Expr, len(schema))
		for i, sc := range schema {
			targets[i] = &ColumnRef{pos: ps.pos, Index: i, Name: sc.Name, Type: sc.Type}
		}
	} else if win != nil {
		targets, schema, err = resolveTargetsAfterWindow(s.Targets, win)
	} else if agg == nil {
		targets, schema, err = resolveTargets(s.Targets, ctx)
	} else {
		targets, schema, err = resolveTargetsAfterAggregate(s.Targets, agg)
	}
	if err != nil {
		return nil, err
	}
	// Constant-degenerate-aggregate optimization: when the aggregate has no
	// GROUP BY, no aggregate calls, all SELECT targets are constants, and the
	// HAVING is a constant expression, skip the table scan entirely and return
	// a constant result (0 or 1 rows). This matches PostgreSQL's plan for
	// SELECT 1 FROM t WHERE expr HAVING 1<2 (comment "not scanning the table").
	// M0097-0003.
	if agg != nil && win == nil {
		// Find the innermost aggregate node (may be wrapped in HAVING Filter).
		var innerAgg *Aggregate
		if a, ok := node.(*Aggregate); ok {
			innerAgg = a
		} else if f, ok := node.(*Filter); ok {
			if a, ok2 := f.Child.(*Aggregate); ok2 {
				innerAgg = a
			}
		}
		if innerAgg != nil && len(innerAgg.GroupExprs) == 0 && len(innerAgg.Aggs) == 0 && !innerAgg.GroupedNoKeys {
			allConst := true
			for _, t := range targets {
				if !isConstantPlanExpr(t) {
					allConst = false
					break
				}
			}
			if allConst {
				// Evaluate HAVING at plan time.
				emitRow := true // default: no HAVING → 1 row
				if s.Having != nil {
					// Find the HAVING expression from the filter wrapper.
					var havingExpr Expr
					if f, ok := node.(*Filter); ok {
						havingExpr = f.Predicate
					}
					if havingExpr != nil && isConstantPlanExpr(havingExpr) {
						result, ok := evalConstantBool(havingExpr)
						if ok {
							emitRow = result
						}
					}
				}
				if emitRow {
					// One empty-row source so Project evaluates the constant targets once.
					emptyRow := make([]Expr, 0)
					constSource := &Values{pos: s.Pos(), Rows: [][]Expr{emptyRow}, schema: Schema{}}
					return &Project{pos: s.Pos(), Child: constSource, Targets: targets, schema: schema}, nil
				}
				// HAVING is constant-false → 0 rows.
				emptySource := &Values{pos: s.Pos(), Rows: nil, schema: Schema{}}
				return &Project{pos: s.Pos(), Child: emptySource, Targets: targets, schema: schema}, nil
			}
		}
	}

	if agg != nil && agg.appended != nil && len(agg.appended.Output()) != len(agg.node.Output()) {
		return nil, &PlanError{Pos: s.Pos(), Code: "XX000", Message: "a column was added to a partitionwise grouping"}
	}
	if agg != nil && win == nil && ps == nil && selectSrfPending == nil && !agg.node.readsOnly(targets, keys) {
		return nil, &PlanError{Pos: s.Pos(), Code: "XX000", Message: "a column that the grouping does not have is read above it"}
	}
	entries := targets
	if selectSrfPending != nil {
		entries = selectSrfPending.OtherExprs
	}
	stampSortTargets(keySort, keys, func(i int) int {
		if cr, ok := keys[i].Expr.(*ColumnRef); ok && selectSrfPending != nil && !selectSrfPreSort {
			return cr.Index
		}
		return outputNumber(keyExprs[i], keys[i].Expr, s.Targets, entries)
	})
	// DISTINCT ON and the WITH TIES above it read columns of the select list. An
	// expression that is not in the list is added for them.
	visible := schema
	var distinctCols []int
	var distinctTies []Expr
	onePerDistinct := ps == nil && selectSrfPending == nil && len(s.Locking) == 0
	if len(s.DistinctOn) > 0 && !distinctDone {
		column := func(written parser.Expr, e Expr) int {
			list := entries
			if selectSrfPending != nil {
				if j := names.indexOf(written); j >= 0 {
					return j
				}
				// The ProjectSet has it, or gets it as a column of its own.
				e, list = selectSrfPending.columnFor(written, e, s.Targets), targets
			}
			if j := outputNumber(written, e, s.Targets, list); j >= 0 {
				return j
			}
			targets = append(targets[:len(targets):len(targets)], e)
			schema = append(schema[:len(schema):len(schema)], SchemaColumn{Name: "?column?", Type: exprType(e), Resjunk: true})
			return len(targets) - 1
		}
		for _, d := range items.DistinctOn {
			e, err := resolveKey(d, targetCtx, agg, win)
			if err != nil {
				return nil, err
			}
			distinctCols = append(distinctCols, column(d, e))
			onePerDistinct = onePerDistinct && (itemPinned(d, s, classes, fromCtx) || isConstantKey(e, cat))
		}
		if s.WithTies {
			for i, k := range keys[:keysWritten] {
				e, err := resolveKey(keyExprs[i], targetCtx, agg, win)
				if err != nil {
					return nil, err
				}
				j := column(keyExprs[i], e)
				distinctTies = append(distinctTies, &ColumnRef{pos: k.Expr.Pos(), Index: j, Name: schema[j].Name, Type: exprType(k.Expr)})
			}
		}
	}

	var constants []bool
	if s.Distinct && ps == nil && selectSrfPending == nil {
		constants = constantTargets(s, targets, classes, fromCtx, agg != nil || win != nil)
	}
	proj := &Project{pos: s.Pos(), Child: node, Targets: targets, schema: schema}
	if lateTarget != (targetCost{}) {
		proj.ownTarget = lateTarget.asResult(plannerSet.costParams())
	}
	if proj, err = pushForeignUpper(proj, s, keys, cat); err != nil {
		return nil, err
	}
	if len(orderBy) == 0 {
		orderBy = keys
	}
	proj.orderBy = orderBy
	if change == nil {
		proj.place = &evalPlace{limited: s.Limit != nil || orderTupleFraction > 0, refs: distinctCols, all: s.Distinct}
		if selectSrfPending != nil {
			selectSrfPending.place = proj.place
		}
	}

	// Promote to IndexOnlyScan (M0046-0004) only when there are no locking
	// clauses. FOR UPDATE / FOR SHARE rely on the IndexScan leaf being
	// accessible via lockRowsOp's currentTIDProvider chain.
	var out Node
	// ... and only when the session left the index-only shape enabled
	// (review/260831-2 X-8): tryPromoteIndexOnlyScan takes no catalog, so the
	// toggle is read here, at its single call site.
	if len(s.Locking) == 0 && !indexOnlyScanRejected(cat) {
		if promoted := tryPromoteIndexOnlyScan(proj); promoted != proj {
			out = promoted
		} else if promoted := tryPromoteOrderedIndexOnlyScan(proj, cat); promoted != proj {
			// `enable_seqscan = off` + ORDER BY on a covering index ⇒ ordered
			// IndexOnlyScan, dropping the Sort. Design 0118-0103 (horizons).
			out = promoted
		}
	}
	if out == nil {
		out = Node(proj)
	}
	// `remapTopProjection` ran here. resolveTargets resolves SELECT targets
	// against ctx.bindings, which holds FROM-clause offsets — but
	// rewriteMultiWayChain / bushy DP could re-lay out the underlying join
	// tree (e.g. OID-sorted MHJ output), so the pass remapped the
	// freshly-added Project's targets (and any Sort keys above the join
	// tree) with the same bindings posMap, so they landed at actual scan
	// offsets — the inline-view subqueries (TPC-H Q7/Q8/Q9) were the shape
	// it was for.
	// Deleted by C-20b: measured over both corpora and both
	// GOOPG_PGSHAPED_DP arms, it was reached up to 194 times and moved
	// nothing, and the plans are byte-identical without it.
	// M0021-0002 — wrap the SELECT plan in a LockRows node carrying the
	// resolved per-relation locking intent; the executor consumes Locks to
	// acquire row-level pessimistic locks before returning rows. A clause
	// that marks no relation (every FROM item a WITH query, M0146-0007g)
	// gets no LockRows: PG's query then has no rowMarks.
	var locks []LockedRel
	if len(s.Locking) > 0 {
		var lerr error
		locks, lerr = resolveLockedRels(s, ctx)
		if lerr != nil {
			return nil, lerr
		}
	}
	if len(locks) > 0 || locksForeignRel(s, ctx) && !foreignScanIsAll(out) {
		// M0129-S6 resjunk-ctid column-path re-enable: wire ctid columns
		// into leaf scan schemas, then rebase the whole plan's expression
		// coordinates (rebaseRowMarkPlan — the goopg analogue of PG's
		// setrefs.c Var remap — covers join predicates, hash/merge keys,
		// filter/sort/agg keys, etc., not just the top Project). The slot
		// side-channel (MaterializedSlot.hasCTID) remains as belt-and-braces
		// for plan shapes the column path cannot cover (CTE scans, VALUES).
		// M0129-0003 §2.
		// M0143-0009: the AI-007 self-join guard is retired — the rebase
		// repairs every expression coordinate after injection, so
		// self-joins take the real ctid path like any other shape.
		if err := planForeignMarks(out, cat); err != nil {
			return nil, err
		}
		scope := rtableScopeFrom(ctx)
		recheck := canRecheckRows(out, locks, scope)
		numCtid, others, oldW := wireRowMarks(out, locks, recheck, scope)
		if numCtid+others > 0 {
			if !rebaseRowMarkPlan(out, oldW) {
				return nil, &PlanError{Pos: s.Locking[0].Pos(), Code: "XX000", Message: "could not move the columns of a locked row"}
			}
			resolveRowMarkCtidResnos(out, locks)
			recheck = recheck && surfaceRecheckMarks(out)
			// NumCtidCols must count only ctids that actually surfaced into
			// the LockRows child's output row — a leaf injection that could
			// not thread up (schema-pinning ancestor it can't cross) occupies
			// no position there, and counting it would make the Output()
			// trailing-strip fallback drop a real user column.
			// AI-20260920-005626-006.
			numCtid = 0
			for i := range locks {
				if locks[i].CtidResno >= 0 {
					numCtid++
				}
			}
		}
		// PG plans `Limit → LockRows → Sort`; the plan above has the Limit below
		// the top projection. M0118-0003.
		if lifted := liftLimitAboveLockRows(out, locks, s.Locking[0].Pos(), numCtid); lifted != nil {
			out = lifted
			if lr, ok := out.(*Limit).Child.(*LockRows); ok {
				lr.Recheck, lr.members, lr.rowTypes = recheck, scope.members(), scope.rowTypes()
			}
		} else {
			out = &LockRows{pos: s.Locking[0].Pos(), Child: out, Locks: locks, NumCtidCols: numCtid, Recheck: recheck, members: scope.members(), rowTypes: scope.rowTypes()}
		}
	}
	if change != nil && change.target.tree == nil && change.joined() {
		keepMarkedSubqueries(out)
	}
	if change != nil && change.target.OldRowCopied {
		if err := change.target.wireOldRow(out, cat); err != nil {
			return nil, err
		}
	}
	// Collapse all-constant sub-expressions in the final plan tree.
	// A non-nil return means a constant evaluation error (e.g. division by zero)
	// occurred in a potentially-reachable sub-expression. M0097-0047.
	if foldErr := foldPlanConstants(out, cat); foldErr != nil {
		// For 22xxx runtime errors (division by zero, etc.) return the partially-
		// folded plan together with the error so callers that only need the schema
		// (e.g. CREATE MATERIALIZED VIEW WITH NO DATA) can use out.Output().
		if pe, ok := foldErr.(*PlanError); ok && len(pe.Code) >= 2 && pe.Code[:2] == "22" {
			return out, foldErr
		}
		return nil, foldErr
	}
	// DISTINCT ON (expr [, ...]): implement ordered deduplication. The Sort is
	// by these keys first (orderByDistinctOn). M0097-0005.
	if distinctCols != nil && onePerDistinct {
		out = &Limit{pos: s.Pos(), Child: out, Limit: &IntegerConst{pos: s.Pos(), Value: 1}}
	} else if distinctCols != nil {
		out = &DistinctOn{pos: s.Pos(), Child: out, KeyCols: distinctCols, schema: out.Output()}
	}
	// SELECT DISTINCT: the DISTINCT upper rel's path now (C-16) — hashed
	// vs unique-over-sorted candidates priced against each other
	// (distinctpaths.go) — and no longer the bare wrapper. Applied after
	// sorting so ORDER BY is respected. M0097-0005. Gated on empty
	// DistinctOn (defense-in-depth: both parsers leave Distinct=false for
	// DISTINCT ON today, but the ast.go contract claims otherwise).
	// transformDistinctClause: every DISTINCT key needs an equality
	// operator (M0149-0001h1a41).
	if s.Distinct && len(s.DistinctOn) == 0 {
		if err := checkDistinctEquality(out.Output(), s); err != nil {
			return nil, err
		}
	}
	// distinctOrder has the output column of each ORDER BY item.
	var distinctOrder []int
	if s.Distinct && len(s.DistinctOn) == 0 {
		for i, sb := range items.OrderBy {
			j := outputNumber(sb.Expr, nil, s.Targets, targets)
			if j < 0 && selectSrfPending != nil {
				j = names.indexOf(sb.Expr)
			}
			if j < 0 {
				own, err := resolveKey(sb.Expr, targetCtx, agg, win)
				if err != nil {
					return nil, err
				}
				j = outputNumber(sb.Expr, own, s.Targets, entries)
			}
			if j < 0 || j >= len(visible) {
				return nil, &PlanError{Pos: exprLocationPos(s.OrderBy[i].Expr), Code: "42P10",
					Message: "for SELECT DISTINCT, ORDER BY expressions must appear in select list"}
			}
			distinctOrder = append(distinctOrder, j)
		}
	}
	if len(constants) > 0 && !slices.Contains(constants, false) {
		// M0146-0113: every distinct key is constant or WHERE-pinned, so
		// PG's distinct_pathkeys is empty and the DISTINCT is a LIMIT 1
		// (create_final_distinct_paths).
		out = &Limit{pos: s.Pos(), Child: out, Limit: &IntegerConst{pos: s.Pos(), Value: 1}}
	} else if s.Distinct && len(s.DistinctOn) == 0 {
		// The ORDER BY keys are resolved against the DISTINCT output first
		// (DISTINCT keeps its input's schema, so out.Output() is it).
		var outerKeys []SortKey
		if len(s.OrderBy) > 0 {
			distinctOut := out.Output()
			outerKeys = make([]SortKey, 0, len(s.OrderBy))
			for i, sb := range items.OrderBy {
				if distinctOrder[i] < len(constants) && constants[distinctOrder[i]] {
					continue
				}
				sc := distinctOut[distinctOrder[i]]
				e := &ColumnRef{pos: sb.Expr.Pos(), Index: distinctOrder[i], Name: sc.Name, Type: sc.Type}
				k, err := sortKey(cat, sb, e)
				if err != nil {
					return nil, err
				}
				outerKeys = append(outerKeys, k)
			}
		}
		// M0141-S2b-4d: PG plans DISTINCT over the unsorted input
		// (create_distinct_paths) and applies ORDER BY afterwards
		// (create_ordered_paths), with the distinct clause ordered by the
		// ORDER BY (transformDistinctClause). goopg's ORDER BY stage has
		// already stacked its Sort below the DISTINCT; when every ORDER BY
		// key resolved against the DISTINCT output, that Sort is taken out
		// again, and the unique candidate sorts on the distinct clause
		// instead, so its output delivers the ORDER BY without a second Sort.
		child := out
		var clauseKeys []SortKey
		if len(outerKeys) > 0 && selectSrfPending == nil {
			if spliced, ok := spliceOrderSortBelowDistinct(out, orderSort); ok {
				child = spliced
			}
			clauseKeys = distinctClauseKeys(outerKeys, child.Output())
		}
		for _, k := range outerKeys {
			distinctTies = append(distinctTies, k.Expr)
		}
		spec := &Distinct{pos: s.Pos(), Child: child, schema: child.Output(), SortKeys: clauseKeys}
		spec.Redundant = constants
		if agg == nil && win == nil && constants != nil {
			spec.markRepeated(targets, classes)
			outerKeys = slices.DeleteFunc(outerKeys, func(k SortKey) bool { return spec.isRedundant(k.Expr) })
		}
		// The registry is this scope's function-local `upper` (C-11), as
		// the ORDER BY and aggregate sites read it.
		dnode, derr := createDistinctPaths(upper, spec, cat, plannerSet, orderTupleFraction)
		if derr != nil {
			return nil, derr
		}
		out = dnode
		if len(outerKeys) > 0 {
			// M0141-S2b-1: let the ORDERED rel adjudicate BOTH
			// `addDistinctPaths` candidates (hashed, unique-over-sorted)
			// against outerKeys before falling back to the legacy
			// single-node `distinctOutputSatisfiesOrder` check + always-Sort.
			if built, ok := electOrderedDistinct(upper, spec, outerKeys, s.Pos(), plannerSet.costParams(), orderTupleFraction, orderLimitTuples); ok {
				out = built
			} else if !distinctOutputSatisfiesOrder(out, outerKeys) {
				out = &Sort{pos: s.Pos(), Child: out, Keys: outerKeys}
			}
		}
	}
	// R83: deferred LIMIT above DISTINCT (see the LIMIT stage above).
	if limitNeeded(deferredLim, deferredOff) {
		out = &Limit{pos: s.Pos(), Child: out, Limit: deferredLim, Offset: deferredOff,
			WithTies: s.WithTies, TiesKeys: distinctTies}
	}
	if len(visible) < len(schema) {
		out = &Project{pos: s.Pos(), Child: out, Targets: columnRefsOf(visible), schema: visible}
	}
	// B-01c Slice 1: finalized above-aware re-stamp of the ORDER BY Sort
	// (keys-only at construction, keys ∪ above now). Overwrite-only,
	// assert-only — no plan mutation. A detached Sort (dropped by the
	// ordered-index-only promotion) simply re-stamps keys-only-or-unknown.
	if orderSort != nil {
		stampSortInputTarget(orderSort, out)
	}
	if agg != nil {
		noteGrouping(out, agg.node)
	}
	if minmax != nil && legacyDisplayCostOf(minmax).TotalCost <= legacyDisplayCostOf(out).TotalCost {
		out = minmax
	}
	return wrapDMLCTEPrefix(out, dmlPlans), nil
}

// resolveLockedRels walks the parsed locking clauses and
// produces one LockedRel per (clause, FROM-clause range
// variable) pair in the effective target set. When a clause
// supplies an OF list, only those names produce LockedRels;
// otherwise every range variable in the FROM clause is locked
// per upstream's bare-FOR-UPDATE-locks-everything semantics.
//
// Mirrors upstream's expand_targetlist_to_locks step inside
// preprocess_rowmarks. The analyzer (M0021-0001 step 2) has
// already verified the OF target names resolve, so this
// helper's lookup paths are second-line defence.
// liftLimitAboveLockRows restructures `Project(Limit(child))` into
// `Limit(LockRows(Project(child)))`, so the row lock claims rows in the LIMIT's
// order and stops after LIMIT (+OFFSET) rows (PG plans `Limit → LockRows →
// Sort`): a row that is skipped, or that a concurrent update removed from the
// result, does not count. The
// LIMIT/OFFSET expressions are duplicated onto the LockRows (LimitCount /
// OffsetCount) so the executor can cap its drain. Returns the new top node, or
// nil when no lift applies (caller falls back to the default LockRows wrap):
//   - the top node is not a Project directly wrapping a Limit, or
//   - the Limit uses WITH TIES (its emission count is data-dependent and can
//     exceed LIMIT, which the fixed drain cap cannot model).
func liftLimitAboveLockRows(out Node, locks []LockedRel, pos int, numCtid int) Node {
	proj, ok := out.(*Project)
	if !ok {
		return nil
	}
	lim, ok := proj.Child.(*Limit)
	if !ok || lim.WithTies {
		return nil
	}
	// Detach the Limit: the Project now wraps the Limit's child (Sort/Scan)
	// directly, the LockRows wraps the Project, and the Limit re-wraps the
	// LockRows at the top.
	proj.Child = lim.Child
	lock := &LockRows{
		pos:         pos,
		Child:       out,
		Locks:       locks,
		LimitCount:  lim.Limit,
		OffsetCount: lim.Offset,
		NumCtidCols: numCtid,
	}
	lim.Child = lock
	return lim
}

// withInheritedLock adds the locking clause of a query level further out to a
// subquery or view that it covers (transformLockingClause, markQueryForLocking).
// It names the local tables of s, since a ForeignScan reads the lock scope. A
// statement that groups or combines rows is an error (preprocess_rowmarks).
func withInheritedLock(s *parser.SelectStmt, lock inheritedLock, cat catalog.Catalog) (*parser.SelectStmt, error) {
	if lock.strength == 0 || lock.marked || s.SetOp != nil || s.SetOpOperand != nil {
		return s, nil
	}
	if slices.ContainsFunc(s.From, func(rv parser.RangeVar) bool { return locksRows(rv, cat) }) {
		if err := analyzer.CheckSelectLocking(s, lock.parsed, cat); err != nil {
			return nil, toPlanError(err)
		}
	}
	var names []string
	add := func(rv parser.RangeVar) {
		if hasLocalTable(rv, cat) {
			name := rv.Alias
			if name == "" {
				name = rv.Name
			}
			names = append(names, name)
		}
	}
	for _, fe := range s.FromExprs {
		add(fe.Base)
		for _, j := range fe.Joins {
			add(j.Right)
		}
	}
	names = slices.DeleteFunc(names, func(n string) bool { return n == "" })
	if len(names) == 0 {
		return s, nil
	}
	out := *s
	out.Locking = append(slices.Clone(s.Locking), &parser.LockingClause{Strength: lock.parsed, Targets: names, WaitPolicy: lock.wait})
	return &out, nil
}

// hasLocalTable reports a table of rv, or inside it, whose rows are here.
func hasLocalTable(rv parser.RangeVar, cat catalog.Catalog) bool {
	if rv.TableFunc != nil {
		return false
	}
	if rv.Subquery != nil {
		for _, fe := range rv.Subquery.FromExprs {
			if hasLocalTable(fe.Base, cat) {
				return true
			}
			for _, j := range fe.Joins {
				if hasLocalTable(j.Right, cat) {
					return true
				}
			}
		}
		return false
	}
	if rv.Schema == "" {
		if _, cte := plannedCTEsOf(cat)[rv.Name]; cte {
			return false
		}
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	return ok && tbl.OID != 0 && tbl.ForeignServerName == ""
}

func resolveLockedRels(s *parser.SelectStmt, ctx *resolveContext) ([]LockedRel, error) {
	if ctx == nil {
		return nil, nil // no FROM, nothing to lock
	}
	var out []LockedRel
	// Assign sequential 1-based rowmarkIds, one per binding (range-table
	// entry). Self-joins produce distinct bindings for the same physical OID
	// and each gets its own id. PG's rowmarkId is per-range-table-entry too.
	// M0128-P6.1 resjunk-ctid rowmark.
	seen := map[string]int{} // "OID@offset" → rowmarkId (dedup: same binding across multiple clauses)
	change := changeOf(ctx.cat, s)
	emit := func(b rangeBinding, strength LockStrength, policy LockWaitPolicy) {
		if b.table.ForeignServerName != "" && change == nil {
			// Its wrapper locks the rows (ForeignScan.RowMark).
			return
		}
		if b.table.OID == 0 || b.table.View != nil && !b.table.IsMatView {
			// The relations inside are locked there; see withInheritedLock.
			return
		}
		key := fmt.Sprintf("%d@%d", b.table.OID, b.offset)
		if id, ok := seen[key]; ok {
			// applyLockingClause: the strongest lock, and NOWAIT before SKIP
			// LOCKED before waiting.
			lk := &out[id-1]
			if lockRank(strength) > lockRank(lk.Strength) {
				lk.Strength = strength
			}
			if policy == LockWaitNoWait || lk.WaitPolicy == LockWaitBlock {
				lk.WaitPolicy = policy
			}
			return
		}
		seen[key] = len(out) + 1
		out = append(out, LockedRel{
			Table: b.relation(), Alias: b.alias,
			Strength: strength, WaitPolicy: policy,
			ColOffset: b.offset,
			RTID:      b.rtid,
			RowMarkId: len(out) + 1,
			CtidResno: -1, // wired later by the plan builder
		})
	}
	if change != nil {
		emit(ctx.bindings[0], LockStrengthForUpdate, LockWaitBlock) // whatever name a view gave it
		return out, nil
	}
	for _, lc := range s.Locking {
		strength := lockStrengthFromParser(lc.Strength)
		policy := lockWaitPolicyFromParser(lc.WaitPolicy)
		if len(lc.Targets) == 0 {
			for _, b := range ctx.bindings {
				// transformLockingClause's all-rels loop ignores RTE_CTE:
				// a WITH query's rows are not locked. M0146-0007g.
				if b.cteRef || b.pulledHidden {
					continue
				}
				emit(b, strength, policy)
			}
			continue
		}
		for _, name := range lc.Targets {
			// The analysis refused unknown names; the others are in a join in
			// parentheses, which locks them itself.
			if b, ok := findBindingByName(ctx.bindings, name); ok {
				emit(b, strength, policy)
			}
		}
	}
	// pull_up_simple_subquery appends the row marks of the subquery.
	for _, b := range ctx.bindings {
		if b.pulledHidden && b.pulledLock.strength != 0 && !b.cteRef {
			emit(b, b.pulledLock.strength, lockWaitPolicyFromParser(b.pulledLock.wait))
		}
	}
	return out, nil
}

// lockStrengthFromParser maps a parser row-locking strength to its planner
// counterpart 1:1, preserving the full four-way FOR UPDATE / FOR NO KEY UPDATE /
// FOR SHARE / FOR KEY SHARE distinction. The executor needs the precise strength
// to stamp the correct tuple-lock infomask bits and record the right MultiXact
// member status — a no-key UPDATE must not conflict with a FOR KEY SHARE lock,
// which collapsing KEY SHARE→SHARE / NO KEY UPDATE→UPDATE would break (M0118-0003,
// docs/design/0118-0002). The only consumer of LockedRel.Strength is the
// lockRowsOp executor, so widening from two strengths to four is local.
func lockStrengthFromParser(s parser.LockStrength) LockStrength {
	switch s {
	case parser.LockStrengthForUpdate:
		return LockStrengthForUpdate
	case parser.LockStrengthForNoKeyUpdate:
		return LockStrengthForNoKeyUpdate
	case parser.LockStrengthForShare:
		return LockStrengthForShare
	case parser.LockStrengthForKeyShare:
		return LockStrengthForKeyShare
	}
	return LockStrengthForUpdate
}

func lockWaitPolicyFromParser(p parser.LockWaitPolicy) LockWaitPolicy {
	switch p {
	case parser.LockWaitNoWait:
		return LockWaitNoWait
	case parser.LockWaitSkipLocked:
		return LockWaitSkipLocked
	}
	return LockWaitBlock
}

func findBindingByName(bindings []rangeBinding, name string) (rangeBinding, bool) {
	for _, b := range bindings {
		if b.qualifiedOnly || b.pulledHidden {
			continue
		}
		if b.alias != "" {
			if name == b.alias {
				return b, true
			}
			continue
		}
		if name == b.table.Name {
			return b, true
		}
	}
	return rangeBinding{}, false
}

// wireRowMarkCtidColumns appends a resjunk ctid column (Resjunk-marked,
// M0143-0009) to the schema of every rowmarked leaf scan — SeqScan,
// IndexScan, BitmapHeapScan, the three leaves the executor can surface a
// heap TID from — and returns the number wired plus oldW, the pre-injection
// output width of every visited node (the caller's rebase walk needs
// pre-shift widths to build position remaps). Wired locks get the
// CtidResno=-2 "wired, resno pending" sentinel; resolveRowMarkCtidResnos
// assigns real resnos after the rebase. Locks whose scan cannot be wired
// (e.g. a CTE scan) keep -1 and the executor falls back to the
// walker/side-channel path. M0128-P6.1 resjunk-ctid rowmark.
func wireRowMarkCtidColumns(root Node, locks []LockedRel) (int, map[Node]int) {
	numCtid, _, oldW := wireRowMarks(root, locks, false, nil)
	return numCtid, oldW
}

// wireRowMarks is wireRowMarkCtidColumns. If recheck is set, the other leaves
// get columns for EvalPlanQual too (addRecheckMark); others is their number.
func wireRowMarks(root Node, locks []LockedRel, recheck bool, scope *rtableScope) (numCtid, others int, oldW map[Node]int) {
	if len(locks) == 0 && !recheck {
		return 0, 0, nil
	}
	return wireMarks(root, locks, recheck, scope)
}

// wireMarks also works without locks, for wireOldRow.
func wireMarks(root Node, locks []LockedRel, recheck bool, scope *rtableScope) (numCtid, others int, oldW map[Node]int) {
	tagScan := func(leaf Node) {
		if fs, ok := leaf.(*ForeignScan); ok {
			if fs.tree == nil {
				if fs.copyOfTarget() >= 0 && addRecheckMark(fs, 1) {
					others++
				}
				return
			}
			lk := lockOfRel(fs.Table, fs.Alias, fs.RTID, locks, scope)
			if lk == nil {
				return
			}
			fs.marked = true
			fs.schema = append(fs.schema[:len(fs.schema):len(fs.schema)], SchemaColumn{Name: lk.CtidName(), Type: catalog.Type{Name: "tid"}, SourceTableIdx: -1, Resjunk: true})
			if fs.tree.oldRow {
				fs.schema = append(fs.schema, SchemaColumn{Name: oldRowMark(lk.CtidName()), Type: catalog.Type{Name: "record"}, SourceTableIdx: -1, Resjunk: true})
			}
			if lk.CtidResno == -1 {
				lk.CtidResno = -2
				numCtid++
			}
			return
		}
		lk := lockOf(leaf, locks, scope)
		if lk == nil {
			return
		}
		tbl, _, schema := heapScanOf(leaf)
		lk.Leaves = append(lk.Leaves, tbl)
		*schema = append((*schema)[:len(*schema):len(*schema)], SchemaColumn{Name: lk.CtidName(), Type: catalog.Type{Name: "tid"}, SourceTableIdx: -1, Resjunk: true})
		if lk.CtidResno == -1 {
			lk.CtidResno = -2 // wired; real resno resolved post-rebase
			numCtid++
		}
	}
	oldW = map[Node]int{}
	var walk func(n Node)
	walk = func(n Node) {
		if n == nil {
			return
		}
		if (recheck || len(locks) == 0) && copiedLeaf(n) {
			oldW[n] = len(n.Output())
			return
		}
		// Snapshot BEFORE descending: pass-through Output()s read their
		// (still untouched) child schemas, so every entry records the
		// pre-injection width.
		oldW[n] = len(n.Output())
		switch s := n.(type) {
		case *SeqScan, *IndexScan, *BitmapHeapScan, *ForeignScan, *TidScan:
			tagScan(n)
		case *Project:
			walk(s.Child)
		case *Result:
			walk(s.Child)
		case *ProjectSet:
			walk(s.Child)
		case *Filter:
			walk(s.Child)
		case *Sort:
			walk(s.Child)
		case *IncrementalSort:
			walk(s.Child)
		case *Limit:
			walk(s.Child)
		case *Distinct:
			walk(s.Child)
		case *DistinctOn:
			walk(s.Child)
		case *OrdinalityWrap:
			walk(s.Child)
		case *Aggregate:
			walk(s.Child)
		case *WindowAgg:
			walk(s.Child)
		case *Memoize:
			walk(s.Child)
		case *Materialize:
			walk(s.Child)
		case *LockRows:
			walk(s.Child)
		case *Join:
			walk(s.Left)
			walk(s.Right)
		case *SetOp:
			for _, m := range AppendMembers(s) {
				walk(m)
			}
		case *NestedLoopIndexJoin:
			walk(s.Outer)
			walk(s.Inner)
		// DML wrappers / utility nodes that wrap a plan: walk their child.
		case *Update:
			walk(s.Child)
		case *Delete:
			walk(s.Child)
		case *Insert:
			if s.Source != nil {
				walk(s.Source)
			}
		}
	}
	walk(root)
	if recheck {
		others += markOtherLeaves(root, len(locks)+1, oldW, scope)
	}
	if numCtid+others == 0 {
		return 0, 0, nil
	}
	return numCtid, others, oldW
}

// rebaseRowMarkPlan is the goopg analogue of PostgreSQL's setrefs.c Var
// remap, run after wireRowMarkCtidColumns appended resjunk ctid columns to
// leaf scan schemas. Injection only ever appends at a leaf's tail, so a
// column's position shifts only through concat nodes (joins): left-side
// positions keep their indices while every right-side position moves right
// by the left child's growth. Before this walk existed
// (recomputeIntermediateSchemas rebased only *Project targets), any
// rowmarked leaf that wasn't the rightmost scan corrupted every merged-row
// expression — the join predicate read the ctid datum and `FOR UPDATE` over
// a join returned zero rows. M0143-0009.
//
// The walk is post-order and returns for each node a remap []int of length
// oldW[n] (the node's output width before injection) mapping old output
// position → new output position. Positions ≥ len(remap) — the appended
// ctids — are never referenced by pre-injection expressions and need no
// entry. It reports whether all references could be moved.
func rebaseRowMarkPlan(root Node, oldW map[Node]int) bool {
	// seen dedupes *ColumnRef objects across the whole walk: plan fields
	// alias each other (HashKeys[0] is LeftKey/RightKey by pointer; cloned
	// key exprs share inner refs with Predicate — see fillOneJoinHashKeys
	// and the M0097-0060 comment in planner.go), and a pushed-down conjunct
	// can share refs between a join predicate and an ancestor filter. Each
	// map is a pure old→new position function, so a ref remapped once must
	// never be remapped again.
	seen := &rebased{refs: map[*ColumnRef]bool{}, plans: map[*Node]bool{}}
	// carry is false below a node that surfaceRowMarkCtid stops at.
	carry := true
	var walk func(n Node) []int
	walk = func(n Node) []int {
		if n == nil {
			return nil
		}
		oldLen, snap := oldW[n]
		if !snap {
			oldLen = len(n.Output()) // untouched subtree — identity width
		}
		switch n.(type) {
		case *Aggregate, *WindowAgg, *OrdinalityWrap:
			defer func(c bool) { carry = c }(carry)
			carry = false
		}
		switch v := n.(type) {
		case *Join:
			lm := walk(v.Left)
			rm := walk(v.Right)
			if v.Lateral {
				right, ok := rebaseLateralRefs(v.Right, lm)
				if !ok {
					seen.failed = true
				}
				v.Right = right
			}
			newLW := len(v.Left.Output())
			if v.Type != JoinTypeSemi && v.Type != JoinTypeAnti {
				v.schema = appendSchema(v.Left.Output(), v.Right.Output())
			}
			merged := concatRemap(lm, rm, newLW)
			// All join-side exprs are MERGED-coords (the executor evaluates
			// keys through mergedKeySlot/VirtualSlot views over the
			// [left ++ right] row — operators_join_agg.go mergedKeySlot,
			// join_merge_stream.go keySlot.rebind).
			rebaseExprRefsSeen(v.Predicate, merged, seen)
			rebaseExprRefsSeen(v.LeftKey, merged, seen)
			rebaseExprRefsSeen(v.RightKey, merged, seen)
			for _, kp := range v.HashKeys {
				rebaseExprRefsSeen(kp.Left, merged, seen)
				rebaseExprRefsSeen(kp.Right, merged, seen)
			}
			if v.Type == JoinTypeSemi || v.Type == JoinTypeAnti {
				if carry {
					v.marks = marksOf(v.Type, v.Right)
				}
				return lm
			}
			if v.Type.IsRightSemiAnti() {
				if carry {
					v.marks = marksOf(v.Type, v.Left)
				}
				return rm
			}
			return merged
		case *NestedLoopIndexJoin:
			om := walk(v.Outer)
			im := walk(v.Inner)
			if v.Type != JoinTypeSemi && v.Type != JoinTypeAnti {
				v.schema = appendSchema(v.Outer.Output(), v.Inner.Output())
			}
			merged := concatRemap(om, im, len(v.Outer.Output()))
			rebaseExprRefsSeen(v.Predicate, merged, seen)
			// Probe keys on the inner scan are OUTER-scoped (nl_index_join.go
			// binds them by name against the outer node's output): rebase
			// them against the outer map, not the inner's.
			rebaseNLIProbeKeys(v.Inner, om, seen)
			if b, ok := v.Inner.(*BitmapHeapScan); ok {
				for _, q := range b.BitmapQual {
					rebaseExprRefsSeen(q, merged, seen) // over the joined row
				}
			}
			if v.Type == JoinTypeSemi || v.Type == JoinTypeAnti {
				if carry {
					v.marks = marksOf(v.Type, v.Inner)
				}
				v.schema = withInnerMarks(v.Outer, v.Inner, v.marks)
				return om
			}
			return merged
		case *SetOp:
			alignAppendMarks(v, walk)
			return identityRemap(oldLen)
		case *Project:
			cm := walk(v.Child)
			for _, t := range v.Targets {
				rebaseExprRefsSeen(t, cm, seen)
			}
			// The marks have to be here before the nodes above are done: they
			// move the columns to the right of this node.
			for i, c := range v.Child.Output() {
				if carry && c.Resjunk {
					carryMark(&v.Targets, &v.schema, v.pos, i, c)
				}
			}
			return identityRemap(oldLen)
		case *Filter:
			cm := walk(v.Child)
			rebaseExprRefsSeen(v.Predicate, cm, seen)
			for i := range v.PushedBelow {
				rebaseExprRefsSeen(v.PushedBelow[i], cm, seen)
			}
			return cm
		case *Sort:
			cm := walk(v.Child)
			for i := range v.Keys {
				rebaseExprRefsSeen(v.Keys[i].Expr, cm, seen)
			}
			remapIntPositions(v.InputTarget, cm)
			return cm
		case *IncrementalSort:
			cm := walk(v.Child)
			for i := range v.Keys {
				rebaseExprRefsSeen(v.Keys[i].Expr, cm, seen)
			}
			return cm
		case *Limit:
			cm := walk(v.Child)
			rebaseExprRefsSeen(v.Limit, cm, seen)
			rebaseExprRefsSeen(v.Offset, cm, seen)
			for i := range v.TiesKeys {
				rebaseExprRefsSeen(v.TiesKeys[i], cm, seen)
			}
			return cm
		case *Distinct:
			cm := walk(v.Child)
			v.schema = v.Child.Output()
			return cm
		case *DistinctOn:
			cm := walk(v.Child)
			remapIntPositions(v.KeyCols, cm)
			v.schema = v.Child.Output()
			return cm
		case *OrdinalityWrap:
			cm := walk(v.Child)
			newChild := v.Child.Output()
			v.schema = append(appendSchema(nil, newChild), v.schema[len(cm):]...)
			out := append([]int{}, cm...)
			for i := len(cm); i < oldLen; i++ {
				out = append(out, len(newChild)+i-len(cm))
			}
			return out
		case *ProjectSet:
			cm := walk(v.Child)
			for i := range v.SrfArgs {
				rebaseExprRefsSeen(v.SrfArgs[i], cm, seen)
			}
			for i := range v.OtherExprs {
				rebaseExprRefsSeen(v.OtherExprs[i], cm, seen)
			}
			newChild := v.Child.Output()
			v.schema = append(appendSchema(nil, newChild), v.schema[len(cm):]...)
			v.ChildWidth += len(newChild) - len(cm)
			v.EvalRowWidth += len(newChild) - len(cm)
			out := append([]int{}, cm...)
			for i := len(cm); i < oldLen; i++ {
				out = append(out, len(newChild)+i-len(cm))
			}
			return out
		case *Aggregate:
			cm := walk(v.Child)
			for _, e := range v.GroupExprs {
				rebaseExprRefsSeen(e, cm, seen)
			}
			for _, e := range v.Passthrough {
				rebaseExprRefsSeen(e, cm, seen)
			}
			for i := range v.Aggs {
				a := &v.Aggs[i]
				rebaseExprRefsSeen(a.Arg, cm, seen)
				rebaseExprRefsSeen(a.Arg2, cm, seen)
				for _, e := range a.ExtraArgs {
					rebaseExprRefsSeen(e, cm, seen)
				}
				rebaseExprRefsSeen(a.Filter, cm, seen)
				for _, sk := range a.OrderBy {
					rebaseExprRefsSeen(sk.Expr, cm, seen)
				}
				for _, sk := range a.WithinGroupOrderBy {
					rebaseExprRefsSeen(sk.Expr, cm, seen)
				}
			}
			remapIntPositions(v.InputTarget, cm)
			return identityRemap(oldLen)
		case *WindowAgg:
			cm := walk(v.Child)
			for _, e := range v.PartitionBy {
				rebaseExprRefsSeen(e, cm, seen)
			}
			for _, sk := range v.OrderBy {
				rebaseExprRefsSeen(sk.Expr, cm, seen)
			}
			for i := range v.Funcs {
				for _, e := range v.Funcs[i].Args {
					rebaseExprRefsSeen(e, cm, seen)
				}
				rebaseExprRefsSeen(v.Funcs[i].Filter, cm, seen)
			}
			if v.Frame != nil {
				rebaseExprRefsSeen(v.Frame.StartOffset, cm, seen)
				rebaseExprRefsSeen(v.Frame.EndOffset, cm, seen)
			}
			remapIntPositions(v.InputTarget, cm)
			return identityRemap(oldLen)
		case *Memoize:
			cm := walk(v.Child)
			for _, e := range v.KeyExprs {
				rebaseExprRefsSeen(e, cm, seen)
			}
			return cm
		case *Materialize:
			// M0146-0010: transparent — no exprs of its own to rebase.
			return walk(v.Child)
		case *LockRows:
			cm := walk(v.Child)
			rebaseExprRefsSeen(v.LimitCount, cm, seen)
			rebaseExprRefsSeen(v.OffsetCount, cm, seen)
			return identityRemap(oldLen)
		case *Result:
			var cm []int
			if v.Child != nil {
				cm = walk(v.Child)
				for _, t := range v.Targets {
					rebaseExprRefsSeen(t, cm, seen)
				}
				for i, c := range v.Child.Output() {
					if carry && c.Resjunk {
						carryMark(&v.Targets, &v.schema, v.pos, i, c)
					}
				}
			}
			return identityRemap(oldLen)
		case *Gather:
			cm := walk(v.Child)
			v.schema = v.Child.Output()
			return cm
		case *GatherMerge:
			cm := walk(v.Child)
			for i := range v.Keys {
				rebaseExprRefsSeen(v.Keys[i].Expr, cm, seen)
			}
			v.schema = v.Child.Output()
			return cm
		case *RecursiveUnion:
			walk(v.Anchor)
			walk(v.Recursive)
			return identityRemap(oldLen)
		case *CTEDMLPrefix:
			for _, d := range v.DMls {
				walk(d)
			}
			walk(v.Body)
			return identityRemap(oldLen)
		// DML wrappers: unreachable under a rowmark (FOR UPDATE is a SELECT
		// clause), but kept symmetric with the tagging walk so a future
		// injection point cannot silently corrupt their expressions.
		case *Update:
			cm := walk(v.Child)
			for _, e := range v.Set {
				rebaseExprRefsSeen(e, cm, seen)
			}
			for _, e := range v.Returning {
				rebaseExprRefsSeen(e, cm, seen)
			}
			rebaseExprRefsSeen(v.FromPred, cm, seen)
			rebaseExprRefsSeen(v.ViewCheckQual, cm, seen)
			return identityRemap(oldLen)
		case *Delete:
			cm := walk(v.Child)
			for _, e := range v.Returning {
				rebaseExprRefsSeen(e, cm, seen)
			}
			rebaseExprRefsSeen(v.UsingPred, cm, seen)
			return identityRemap(oldLen)
		case *Insert:
			if v.Source != nil {
				walk(v.Source)
			}
			return identityRemap(oldLen)
		default:
			// Leaves (SeqScan, IndexScan, BitmapHeapScan, Values, SRF scans,
			// …): appends grow only the tail, so old positions are unchanged.
			// Leaf-local exprs (IndexScan.Cond, BitmapHeapScan.BitmapQual)
			// keep their coordinates; NLI outer-scoped probe keys are
			// handled by the NestedLoopIndexJoin arm above.
			return identityRemap(oldLen)
		}
	}
	walk(root)
	return !seen.failed
}

// resolveRowMarkCtidResnos runs after rebaseRowMarkPlan. When the plan root
// is a *Project it appends the resjunk ctid ColumnRef targets so the values
// survive projection (the Index is resolved by name against the child
// schema — the ctid<N> names are unique by construction), then resolves
// every wired lock's CtidResno to its column's position in the root's
// output — previously this ran only for Project roots, leaving join-rooted
// plans (SELECT *) with ctid columns nothing could find. It also shifts
// each LockedRel.ColOffset (the binding's column position in the merged
// row) past any ctid insertions before it, keeping the EPQ refetch-merge
// writes pointed at the right cells. Locks that could not be wired keep
// CtidResno=-1 (executor falls back to the side-channel path). M0143-0009.
func resolveRowMarkCtidResnos(root Node, locks []LockedRel) {
	ctidType := catalog.Type{Name: "tid"}
	var ctidPositions []int
	for i := range locks {
		if locks[i].CtidResno != -2 {
			continue
		}
		name := fmt.Sprintf("ctid%d", locks[i].RowMarkId)
		locks[i].CtidResno = -1
		// Thread the ctid up through schema-pinning ancestors before resolving:
		// an intermediate Project pins its own schema, so a leaf-injected ctid
		// never reaches the LockRows child row on its own — the lookup that
		// used to run here against proj.Child.Output() then failed, leaving
		// NumCtidCols > 0 with no resjunk column to strip, which dropped a real
		// user column from the result (AI-20260920-005626-006).
		if p := surfaceRowMarkCtid(root, name, ctidType); p >= 0 {
			locks[i].CtidResno = p
			ctidPositions = append(ctidPositions, p)
		}
	}
	outSchema := root.Output()
	// ColOffset names the binding's first column in the ORIGINAL merged row;
	// a ctid inserted at the end of an earlier leaf segment shifts every
	// binding that starts at or after it. A ctid whose final position is f
	// was inserted at old-coordinate position f minus the number of earlier
	// insertions, so sorting the final positions recovers the insertion
	// points exactly.
	sort.Ints(ctidPositions)
	for i := range locks {
		if locks[i].Table == nil {
			continue
		}
		for k, f := range ctidPositions {
			if f-k <= locks[i].ColOffset {
				locks[i].ColOffset++
			}
		}
	}
	// ColPos: the exact position of each of the locked relation's columns in
	// the LockRows child's output row. ColOffset+i only coincides with that
	// when the child's layout is the FROM-order merged row; a top Project may
	// subset or reorder columns, so the EPQ refetch-merge needs the resolved
	// positions. Each leaf column is found in the root output by its
	// (Name, SourceTableIdx) identity. nil when the leaf or a column can't be
	// located — the executor then falls back to ColOffset+i.
	for i := range locks {
		if locks[i].CtidResno < 0 {
			continue
		}
		leaf := findCtidLeafSchema(root, fmt.Sprintf("ctid%d", locks[i].RowMarkId))
		if leaf == nil {
			continue
		}
		// A projected output may not carry every locked-rel column; those
		// keep pos=-1 (nothing to merge into) rather than voiding the map.
		pos := make([]int, 0, len(leaf))
		for _, lc := range leaf {
			if lc.Resjunk {
				continue
			}
			p := -1
			for j, c := range outSchema {
				if c.Name == lc.Name && c.SourceTableIdx == lc.SourceTableIdx {
					p = j
					break
				}
			}
			if p < 0 {
				p = findLockedColByTarget(root, outSchema, lc)
			}
			pos = append(pos, p)
		}
		locks[i].ColPos = pos
	}
}

// findLockedColByTarget resolves a locked relation's leaf column to its
// position in the root output when the output SCHEMA NAME no longer matches
// the leaf's — which is what a target-list alias does: `SELECT ta.value AS
// ta_value` renames the schema column, so the leaf's (Name, SourceTableIdx)
// identity is absent from outSchema and the name scan above yields -1 for
// EVERY column. That is indistinguishable, at the merge site, from "this
// column is genuinely not carried in the output", so the EPQ refetch-merge
// silently writes nothing and the row keeps its PRE-update values
// (isolation spec eval-plan-qual, permutation `updateforss readforss c1 c2`,
// whose step aliases all three targets).
//
// A Project's TARGET expression keeps the column's original identity even
// when its schema entry is aliased — `ColumnRef.Name` is the resolved source
// column name — so the target list is the reliable coordinate. Upstream has
// no equivalent ambiguity: ExecLockRows addresses the rowmark's columns by
// attnum through the relation's tuple descriptor (execMain.c's
// EvalPlanQualFetchRowMark), never by output name.
//
// Returns -1 when no Project target matches, preserving the existing
// "column not carried in the output" meaning for a genuinely absent column.
func findLockedColByTarget(root Node, outSchema Schema, lc SchemaColumn) int {
	proj := findTopProjectForOutput(root, len(outSchema))
	if proj == nil {
		return -1
	}
	for j, tgt := range proj.Targets {
		if j >= len(outSchema) {
			break
		}
		cr, ok := tgt.(*ColumnRef)
		if !ok {
			continue
		}
		if cr.Name == lc.Name && cr.SourceTableIdx == lc.SourceTableIdx {
			return j
		}
	}
	return -1
}

// findTopProjectForOutput returns the highest Project at or below n whose
// output width matches the row the merge addresses, so a target index is a
// valid position in that row. Width equality is the guard that keeps this
// from returning a Project under a node that reshapes the row.
func findTopProjectForOutput(n Node, width int) *Project {
	if n == nil {
		return nil
	}
	if p, ok := n.(*Project); ok && len(p.Output()) == width {
		return p
	}
	for _, c := range boundaryWalkChildren(n) {
		if r := findTopProjectForOutput(c, width); r != nil {
			return r
		}
	}
	return nil
}

// carryMark adds the junk column at of the child to the output of a Project or
// Result.
func carryMark(targets *[]Expr, schema *Schema, pos, at int, c SchemaColumn) {
	*targets = append(*targets, markRef(pos, at, c))
	*schema = append(*schema, SchemaColumn{Name: c.Name, Type: c.Type, SourceTableIdx: -1, Resjunk: true})
}

func markRef(pos, at int, c SchemaColumn) Expr {
	return &ColumnRef{pos: pos, Index: at, Name: c.Name, Type: c.Type, SourceTableIdx: -1}
}

// surfaceRowMarkCtid returns ctidName's position in n.Output(), threading the
// column up through schema-pinning ancestors first. A leaf-injected resjunk
// column only propagates through nodes whose Output() derives live from the
// child; a Project pins its own schema and needs an explicit pass-through
// target. Returns -1 when the column cannot surface (e.g. below an
// Aggregate/WindowAgg/OrdinalityWrap/ProjectSet, whose pinned schemas are not
// rebuilt here) — the lock then keeps CtidResno=-1 and the executor uses the
// walker/side-channel paths. M0143-0009 follow-up (AI-20260920-005626-006):
// multi-Project plans buried the ctid below the top Project, so resno
// resolution failed while NumCtidCols still counted the leaf injection and
// LockRows' trailing-strip ate a user column.
func surfaceRowMarkCtid(n Node, ctidName string, ctidType catalog.Type) int {
	if n == nil {
		return -1
	}
	// Nodes whose pinned schema interleaves or synthesizes columns: a leaf ctid cannot be threaded through them without
	// invalidating their own layout, and PG cannot lock rows across these
	// boundaries anyway. Do not recurse — leave the subtree untouched.
	switch n.(type) {
	case *Aggregate, *WindowAgg, *OrdinalityWrap:
		return -1
	}
	// Children first: a pinned schema rebuilt or extended below must already
	// carry the column before this node's Output() can expose it. The members of
	// an Append have it already (alignAppendMarks).
	if _, ok := n.(*SetOp); !ok {
		for _, ch := range boundaryWalkChildren(n) {
			surfaceRowMarkCtid(ch, ctidName, ctidType)
		}
	}
	carry := func(targets *[]Expr, schema *Schema, child Node) int {
		mark := func(c SchemaColumn) bool { return c.Name == ctidName && c.Resjunk }
		if i := slices.IndexFunc(*schema, mark); i >= 0 {
			return i
		}
		at := slices.IndexFunc(child.Output(), mark)
		if at < 0 {
			return -1
		}
		carryMark(targets, schema, n.Pos(), at, SchemaColumn{Name: ctidName, Type: ctidType})
		return len(*schema) - 1
	}
	switch v := n.(type) {
	case *Project:
		return carry(&v.Targets, &v.schema, v.Child)
	case *Result:
		if v.Child != nil {
			return carry(&v.Targets, &v.schema, v.Child)
		}
	}
	// Rebuild the pinned schemas that concat or mirror child output so a
	// freshly-threaded column appears in this node's Output().
	switch v := n.(type) {
	case *Join:
		if v.Type != JoinTypeSemi && v.Type != JoinTypeAnti {
			v.schema = appendSchema(v.Left.Output(), v.Right.Output())
		}
	case *NestedLoopIndexJoin:
		v.schema = withInnerMarks(v.Outer, v.Inner, v.marks)
		if v.Type != JoinTypeSemi && v.Type != JoinTypeAnti {
			v.schema = appendSchema(v.Outer.Output(), v.Inner.Output())
		}
	case *Distinct:
		v.schema = v.Child.Output()
	case *DistinctOn:
		v.schema = v.Child.Output()
	}
	for i, c := range n.Output() {
		if c.Name == ctidName && c.Resjunk {
			return i
		}
	}
	return -1
}

// findCtidLeafSchema returns the schema of the leaf scan carrying the ctid
// column named ctidName, or nil when no leaf carries it.
func findCtidLeafSchema(n Node, ctidName string) Schema {
	if n == nil {
		return nil
	}
	switch s := n.(type) {
	case *SeqScan:
		if schemaHasCtidCol(s.schema, ctidName) {
			return s.schema
		}
	case *IndexScan:
		if schemaHasCtidCol(s.schema, ctidName) {
			return s.schema
		}
	case *BitmapHeapScan:
		if schemaHasCtidCol(s.schema, ctidName) {
			return s.schema
		}
	case *TidScan:
		if schemaHasCtidCol(s.schema, ctidName) {
			return s.schema
		}
	}
	for _, c := range boundaryWalkChildren(n) {
		if r := findCtidLeafSchema(c, ctidName); r != nil {
			return r
		}
	}
	return nil
}

func schemaHasCtidCol(schema Schema, ctidName string) bool {
	for _, c := range schema {
		if c.Name == ctidName && c.Resjunk {
			return true
		}
	}
	return false
}

// identityRemap returns the position-preserving old→new map of length n.
func identityRemap(n int) []int {
	m := make([]int, n)
	for i := range m {
		m[i] = i
	}
	return m
}

// concatRemap merges a left-child and right-child output remap into the
// join's merged-row remap. The merged row is [new left output] ++ [new
// right output], so an old right-side position j (stored at merged index
// len(left)+j) lands at newLeftW + right[j].
func concatRemap(left, right []int, newLeftW int) []int {
	out := make([]int, 0, len(left)+len(right))
	out = append(out, left...)
	for _, p := range right {
		out = append(out, newLeftW+p)
	}
	return out
}

// remapIntPositions rebases a list of absolute child-row positions
// (UsingCols, DistinctOn.KeyCols, InputTarget keep-lists) through remap.
// Out-of-range entries pass through unchanged (defensive — no legitimate
// position exceeds the old width).
func remapIntPositions(cols []int, remap []int) {
	for i, p := range cols {
		if p >= 0 && p < len(remap) {
			cols[i] = remap[p]
		}
	}
}

// rebaseExprRefs rewrites every same-scope ColumnRef.Index in e through
// remap. Sub-expressions that open a new evaluation scope (subqueries) are
// skipped via exprChildSlots slot kinds, matching the old name-keyed
// fixColumnRefsInExpr walk.
func rebaseExprRefs(e Expr, remap []int) {
	rebaseExprRefsSeen(e, remap, &rebased{refs: map[*ColumnRef]bool{}, plans: map[*Node]bool{}})
}

// rebased is what rebaseRowMarkPlan has moved: the parts of a plan share
// expressions.
type rebased struct {
	refs   map[*ColumnRef]bool
	plans  map[*Node]bool
	failed bool
}

// rebaseExprRefsSeen is rebaseExprRefs with a caller-supplied dedupe set:
// plan fields can share *ColumnRef objects (HashKeys[0] aliases
// LeftKey/RightKey BY POINTER, and non-ColumnRef key exprs share their
// inner refs with Predicate — join_hash_keys.go fillOneJoinHashKeys), so
// rebasing each field independently would apply the remap twice to a
// shared ref. Pass one seen-set per (node, remap) pair.
func rebaseExprRefsSeen(e Expr, remap []int, seen *rebased) {
	if e == nil || len(remap) == 0 {
		return
	}
	if cr, ok := e.(*ColumnRef); ok {
		if seen.refs[cr] {
			return
		}
		seen.refs[cr] = true
		if cr.Index >= 0 && cr.Index < len(remap) {
			cr.Index = remap[cr.Index]
		}
		return
	}
	slots, _ := exprChildSlots(e)
	for _, s := range slots {
		if s.kind == slotSameScope && s.expr != nil {
			rebaseExprRefsSeen(*s.expr, remap, seen)
		}
		if s.kind == slotInnerPlan && s.plan != nil && *s.plan != nil && !seen.plans[s.plan] {
			// The references of a sublink that has no parameters yet.
			seen.plans[s.plan] = true
			inner, ok := rebaseLateralRefs(*s.plan, remap)
			if !ok {
				seen.failed = true
			}
			*s.plan = inner
		}
	}
}

// rebaseNLIProbeKeys rebases a NestedLoopIndexJoin inner probe's key
// expressions, which are bound against the OUTER node's output row
// (nl_index_join.go re-binds them by name), through the outer remap.
// Leaf-local residuals (IndexScan.Cond, BitmapHeapScan.BitmapQual/Cond) are
// deliberately untouched — leaf appends never move a leaf's own positions.
func rebaseNLIProbeKeys(inner Node, outerMap []int, seen *rebased) {
	switch in := inner.(type) {
	case *IndexScan:
		rebaseExprRefsSeen(in.Key, outerMap, seen)
		for _, e := range in.Keys {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
		for _, e := range in.SAOPKeys {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
		// M0145-0029 slice 2b: a range probe's equality prefix.
		for _, e := range in.RangePrefix {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
		rebaseExprRefsSeen(in.LowKey, outerMap, seen)
		rebaseExprRefsSeen(in.HighKey, outerMap, seen)
	case *IndexOnlyScan:
		rebaseExprRefsSeen(in.Key, outerMap, seen)
		for _, e := range in.Keys {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
		for _, e := range in.SAOPKeys {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
		rebaseExprRefsSeen(in.LowKey, outerMap, seen)
		rebaseExprRefsSeen(in.HighKey, outerMap, seen)
	case *BitmapHeapScan:
		rebaseBitmapProbeKeys(in.Outer, outerMap, seen)
	}
}

// rebaseBitmapProbeKeys rebases the outer-scoped key expressions inside a
// parameterized BitmapHeapScan's bitmap subtree.
func rebaseBitmapProbeKeys(n Node, outerMap []int, seen *rebased) {
	switch b := n.(type) {
	case *BitmapIndexScan:
		rebaseExprRefsSeen(b.Key, outerMap, seen)
		for _, e := range b.Keys {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
		for _, e := range b.SAOPKeys {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
		rebaseExprRefsSeen(b.LowKey, outerMap, seen)
		rebaseExprRefsSeen(b.HighKey, outerMap, seen)
		for _, e := range b.Pred {
			rebaseExprRefsSeen(e, outerMap, seen)
		}
	case *BitmapAnd:
		for _, c := range b.Inputs {
			rebaseBitmapProbeKeys(c, outerMap, seen)
		}
	case *BitmapOr:
		for _, c := range b.Inputs {
			rebaseBitmapProbeKeys(c, outerMap, seen)
		}
	}
}

// rtableScope allocates statement-unique range-table identities (RTIDs)
// for A-01(ii): PostgreSQL's varno analogue.
//
// Created once per top-level statement in Plan()/PlanSchemaOnly/
// PlanWithSettings (review F1: NOT at the planSelectWithSettings head,
// which re-runs on every recursion — set-op branches, CTE bodies — and
// would fork the counter per level, the exact bug being fixed) and
// threaded explicitly down every re-entrant planning path (cut 2:
// derived tables, sublink planners, CTE bodies, set-op branches, DML)
// alongside planParent.
//
// It is NOT hung off PlannerSettings (a by-value struct copied at every
// call site — a counter there would fork) and NOT a package global (the
// planParent pattern is already documented as goroutine-thread-unsafe
// technical debt; duplicating it for a second channel would be
// indefensible).
//
// The counter starts at 1; 0 is reserved as "no identity" (utility
// contexts and paths cut 2 leaves unthreaded), which keeps today's
// unqualified rendering. Allocation order is first-encounter order
// during planning (outer FROM left-to-right, then nested as reached),
// hence a pure function of (statement, catalog) and plan-cache safe:
// no session state may feed the allocator.
//
// F6 (recorded choice): every FROM-clause RTE consumes one RTID —
// including VALUES and table-function RTEs, which PG counts in rtindex
// order too — even though only the §4 minimal-set scan nodes stamp it.
// An unstamped consumption becomes a numbering hole, which is
// PG-faithful; losing 1:1 correspondence with PG rtindex would not be.
//
// F7 (recorded choice): each partition / inheritance fan-out leaf
// consumes its own RTID; see planScanRangeVar.
type rtableScope struct {
	next int32
	// derivedSubtrees registers every FROM-subquery leaf's subtree root —
	// wrapped in a SubqueryScan or not — so Plan()'s tail can bound each
	// derived scope for the setrefs-style triviality pass
	// (stripTrivialSubqueryScans). Unwrapped subtrees are still separate
	// binding scopes (a simple subquery keeps its own column namespace),
	// so they must be recorded just like wrapped ones. M0146-0005w.
	derivedSubtrees []Node
	// appendMemberOrigWhere maps a UNION ALL member that took pushed
	// restriction quals (pushWhereQualsIntoUnionAllItems, M0146-0094) to
	// its WHERE before the push: is_safe_append_member is decided on the
	// member PG's pull-up saw, before set_append_rel_size pushes anything.
	appendMemberOrigWhere map[*parser.SelectStmt]parser.Expr
	// pulledViewRoots marks the planned root of each expanded view that
	// carries no SubqueryScan level boundary (M0148-0001i1): PG either pulls
	// such a view up — appending its range table after the parent's own
	// entries (pull_up_simple_subquery) — or keeps it as a level of its
	// own; either way its relations follow the parent level's in the flat
	// range table, which renumberRTIDsFlatRtableOrder reproduces.
	pulledViewRoots map[Node]bool
	// ctid is the ctid-column decision of the statement whose FROM clause
	// is being planned (statementCtidNeed, M0146-0238); ctidPulled marks a
	// sublink body planned for splicing into its parent's join.
	ctid       *ctidNeed
	ctidPulled bool
	// ctidStmt is that statement, for foreignCtidWants.
	ctidStmt parser.Stmt
	// tableoid is what tableoidWants found in tableoidStmt.
	tableoid     *ctidNeed
	tableoidStmt parser.Stmt
	// nullable is set for takeNullable.
	nullable bool
	// appendParent has the RTID of the inheritance parent for those of the
	// members of its Append.
	appendParent map[int32]int32
	// expansion lists the entries that expand_inherited_rtentry adds for a
	// relation, by its RTID.
	expansion map[int32][]expandedRel
	// insertSelect is the SELECT of an INSERT.
	insertSelect *parser.SelectStmt
	// rel has the place of each numbered relation, by RTID (numberRelations).
	rel map[int32]relPlace
	// order has the relations of the queries that were numbered, by RTID.
	order map[int32]rtPlace
	// rowType has the name of the partitioned table for those of its partitions.
	rowType map[int32]string
	// chain has the relations of pulled bodies by their names in join chains, and
	// chainNames is the number of those names.
	chain      map[string]*chainLeaf
	chainNames int
	// holders has the relations that each PlaceHolder is computed from, and marks says
	// that the scan planned now has to return tableoid (chainLeaf.marks).
	holders [][]string
	markers []rowMarker
	marks   bool
}

// allocMember is Alloc for a member of the Append that stands for parent.
func (s *rtableScope) allocMember(parent int32, tbl *catalog.Table, of *partitionedRel) int32 {
	id := s.Alloc()
	s.setMember(id, parent)
	s.expand(parent, id, tbl, of)
	return id
}

// setMember says that the scan with the RTID id is of a member of parent. A
// member without an Append has the parent's own.
func (s *rtableScope) setMember(id, parent int32) {
	if s == nil {
		return
	}
	if s.appendParent == nil {
		s.appendParent = map[int32]int32{}
	}
	s.appendParent[id] = parent
}

// expandedRel is a table below a partitioned table or an inheritance parent. One
// that is partitioned itself has no scan and no RTID.
type expandedRel struct {
	rtid  int32
	table uint32
	of    *partitionedRel
}

func (s *rtableScope) expand(parent, rtid int32, tbl *catalog.Table, of *partitionedRel) {
	if s == nil {
		return
	}
	if s.expansion == nil {
		s.expansion = map[int32][]expandedRel{}
	}
	s.expansion[parent] = append(s.expansion[parent], expandedRel{rtid, tbl.OID, of})
}

// markedRel is the RTID of the relation whose rows the scan with this RTID
// returns.
func (s *rtableScope) markedRel(rtid int32) int32 {
	if s != nil {
		if parent := s.appendParent[rtid]; parent != 0 {
			return parent
		}
	}
	return rtid
}

// memberOfLocal reports whether scan is of a member of an inheritance tree with
// tables of this server.
func (s *rtableScope) memberOfLocal(scan *ForeignScan) bool {
	return s != nil && s.appendParent[scan.RTID] != 0 && (!scan.foreignRoot || scan.localMembers)
}

func (s *rtableScope) setRowType(id int32, parent *catalog.Table) {
	if s == nil {
		return
	}
	if s.rowType == nil {
		s.rowType = map[int32]string{}
	}
	s.rowType[id] = parent.Name
}

func (s *rtableScope) rowTypes() map[int32]string {
	if s == nil {
		return nil
	}
	return s.rowType
}

func (s *rtableScope) members() map[int32]int32 {
	if s == nil {
		return nil
	}
	return s.appendParent
}

// recordAppendMemberOrigWhere notes member m's WHERE before a push.
func (s *rtableScope) recordAppendMemberOrigWhere(m *parser.SelectStmt, where parser.Expr) {
	if s == nil || m == nil {
		return
	}
	if s.appendMemberOrigWhere == nil {
		s.appendMemberOrigWhere = map[*parser.SelectStmt]parser.Expr{}
	}
	s.appendMemberOrigWhere[m] = where
}

// appendMemberWhere is member m's own WHERE, before any pushed quals.
func (s *rtableScope) appendMemberWhere(m *parser.SelectStmt) parser.Expr {
	if s != nil {
		if w, ok := s.appendMemberOrigWhere[m]; ok {
			return w
		}
	}
	return m.Where
}

// recordDerivedSubtree appends a FROM-subquery leaf subtree root to the
// scope's registry. Nil-receiver safe, matching Alloc: callers on the
// unthreaded utility paths simply record nothing (the triviality pass
// then under-bounds, which only ever over-keeps a label). M0146-0005w.
func (s *rtableScope) recordDerivedSubtree(n Node) {
	if s == nil || n == nil {
		return
	}
	s.derivedSubtrees = append(s.derivedSubtrees, n)
}

func newRtableScope() *rtableScope { return &rtableScope{next: 1} }

// Alloc returns the next statement-unique RTID. Nil-receiver safe: a nil
// scope (utility contexts and paths cut 2 leaves unthreaded — tablefunc
// args, DDL helpers, the unexported planStmt entry) yields 0, i.e.
// today's rendering.
func (s *rtableScope) Alloc() int32 {
	if s == nil {
		return 0
	}
	id := s.next
	s.next++
	return id
}

// pulledViews is the pulledViewRoots set, nil-safe.
func (s *rtableScope) pulledViews() map[Node]bool {
	if s == nil {
		return nil
	}
	return s.pulledViewRoots
}

// rtableOrder is order, nil-safe.
func (s *rtableScope) rtableOrder() map[int32]rtPlace {
	if s == nil {
		return nil
	}
	return s.order
}

// rtableScopeFrom returns the statement scope reachable from ctx by
// walking the resolveContext parent chain, or nil when no scope is in
// reach. A-01(ii) cut 2: this is how the Expr-level sublink planners
// (which cannot take a scope parameter without churning resolveExpr's
// signature at every call site) thread the F1 pointer down — the scope
// itself still travels explicitly everywhere else, and it is still
// created only in Plan()/PlanSchemaOnly/PlanWithSettings, never here.
func rtableScopeFrom(ctx *resolveContext) *rtableScope {
	for c := ctx; c != nil; c = c.parent {
		if c.rtScope != nil {
			return c.rtScope
		}
	}
	return nil
}

func planFromClause(s *parser.SelectStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, *resolveContext, error) {
	cat = withPlanState(cat) // P0-E8: idempotent; a direct caller still gets one scope below
	if scope != nil {
		saved, savedStmt := scope.ctid, scope.ctidStmt
		scope.ctid, scope.ctidStmt = statementCtidNeed(s, scope.ctidPulled), s
		scope.ctidPulled = false
		defer func() { scope.ctid, scope.ctidStmt = saved, savedStmt }()
	}
	if len(s.FromExprs) == 0 {
		return planFromRangeVars(s.From, cat, ps, scope)
	}
	// M0146-0028: pull simple FROM-clause subqueries into this scope's join
	// search (derivedpullup.go). A pull-up attempt that fails to resolve
	// leaves no trace — the scope's RTID counter and derived-subtree registry
	// are restored — and the FROM clause is planned exactly as before.
	items, cands, onQuals := expandDerivedPullups(s, derivedPullupOn, cat)
	for _, inChain := range []bool{true, false} {
		if inChain && !mayPullUpChain(s, items, scope, cat) || !inChain && cands == nil {
			continue
		}
		var next int32
		var nDerived int
		if scope != nil {
			next, nDerived = scope.next, len(scope.derivedSubtrees)
		}
		pulled := &fromPullups{cands: slices.Clip(cands), onQuals: onQuals, inChain: inChain}
		node, rctx, ok, err := planFromClauseItems(s, items, pulled, cat, ps, scope)
		if err == nil && ok {
			for _, c := range pulled.cands {
				takeBackPulledBodyRefs(c.cte)
			}
			return node, rctx, nil
		}
		if scope != nil {
			scope.next = next
			scope.derivedSubtrees = scope.derivedSubtrees[:nDerived]
		}
	}
	node, rctx, _, err := planFromClauseItems(s, s.FromExprs, &fromPullups{}, cat, ps, scope)
	return node, rctx, err
}

// fromPullups are the subqueries of FROM that are pulled up.
type fromPullups struct {
	cands   []*derivedPullupCandidate
	onQuals []parser.Expr
	// inChain asks for the operands of join chains, too. They are added to cands.
	inChain bool
}

// planFromClauseItems is planFromClause's FROM walk over `items` — the
// statement's FROM list, or its expansion with pulled-up subquery bodies
// (M0146-0028) described by `cands`. ok=false reports a pull-up that did not
// resolve; the caller then re-plans without it.
func planFromClauseItems(s *parser.SelectStmt, items []parser.FromExpr, pulled *fromPullups, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, *resolveContext, bool, error) {
	cands, onQuals := pulled.cands, pulled.onQuals
	var root Node
	var bindings []rangeBinding
	// M0145-0005 slice 3: the accumulated leaf/link table — each item's
	// planFromItem emits its own local table; concatenating them in FROM
	// order reproduces the walk's DFS order across the comma items.
	jtTab := &jtScopeTable{}
	// antiForcedNullCols (R40/K69): the union, across every FROM item, of
	// the column keys whose IS NULL conjunct forced a LEFT->ANTI conversion
	// reduceOuterJoins transplanted. Stashed on rctx below so the
	// WHERE-handling arm in planSelect can strip exactly those conjuncts
	// before they are resolved — see stripForcingNullQuals and
	// resolveContext.antiForcedNullCols.
	var antiForcedNullCols map[string]bool
	// Counter starts at 1; zero is reserved as the "unknown /
	// derived" sentinel for SchemaColumn.SourceTableIdx.
	nextSourceIdx := int16(1)
	usedTests := map[parser.Expr]bool{} // see resolveContext
	reduced := make([]parser.FromExpr, len(items)) // as the joins are planned
	var written []parser.FromExpr                  // those of the statement, before pullUpChain
	for itemIdx, rawItem := range items {
		// An item of a pulled-up body has the conditions of the body above it, and
		// those of the queries above on the columns of the body.
		demoteWhere := s.Where
		var above aboveConditions
		owner := pulledCandidateOwning(cands, itemIdx)
		if owner != nil {
			owner.usedTests = usedTests
			above = owner.conditionsAbove(s)
			demoteWhere = andParserConjuncts(append(splitParserConjuncts(owner.body.Where, nil), splitParserConjuncts(above.where(), nil)...))
		}
		item, itemAntiCols := reduceOuterJoins(rawItem, demoteWhere, cat)
		if owner == nil {
			written = append(written, item)
		}
		var chain *chainPullup
		if pulled.inChain {
			query := s
			if owner != nil {
				query = owner.body
			}
			if item, chain, _ = pullUpChain(item, query, demoteWhere, owner, owner.catalog(cat), scope.chainNames); chain != nil {
				scope.addChain(chain)
				cands = append(cands, chain.cands...)
			}
		}
		reduced[itemIdx] = item
		for _, c := range above.usedTests(itemAntiCols, cat) {
			usedTests[c] = true
		}
		if chain != nil {
			for _, c := range chain.usedTests {
				usedTests[c] = true
				for _, up := range above {
					if up.in == c {
						usedTests[up.written] = true
					}
				}
			}
		}
		if owner != nil {
			owner.antiForced = mergeSets(owner.antiForced, itemAntiCols)
		} else {
			antiForcedNullCols = mergeSets(antiForcedNullCols, itemAntiCols)
		}
		// LATERAL semantics for FROM-clause SRFs (M0103-0008):
		// the partial FROM-list context is threaded down so each
		// item's SRF args see siblings to its left.
		var lateralCtx *resolveContext
		// A join pushes its left row only for such an item, which costs the
		// outer references in the item one level.
		lateral := item.MayBeLateral()
		if len(bindings) > 0 && lateral {
			lateralCtx = newResolveContext(bindings, root.Output(), ps)
			lateralCtx.cat = cat
			lateralCtx.parent = planParentOf(cat)
			// A-01(ii) cut 2: carry the statement scope so a sublink in
			// a later FROM item resolves its RTIDs from this statement.
			lateralCtx.rtScope = scope
		}
		restoreOwner := func() {}
		if owner != nil && owner.view != nil {
			restoreOwner = setViewOwner(cat, owner.view)
		}
		st := mustPlanState(cat)
		lock := st.lock
		if owner != nil {
			st.lock = owner.lockIn(lock)
		}
		itemNode, itemBindings, itemScope, err := planFromItem(item, owner.catalog(cat), &nextSourceIdx, lateralCtx, ps, scope)
		bodyLock := st.lock.inherited
		st.lock = lock
		restoreOwner()
		if err != nil {
			return nil, nil, false, err
		}
		if owner != nil && owner.view != nil && !(owner.view.SecurityInvokerSet && owner.view.SecurityInvoker) {
			tagViewOwnerScans(itemNode, owner.view.Owner)
		}
		jtTab.appendTable(itemScope)
		if chain != nil {
			chain.bindChain(itemBindings, len(bindings))
		}
		// M0146-0028: a pulled-up body's leaves are this scope's leaves but
		// not nameable from it; record where each body's bindings land.
		for _, c := range cands {
			if itemIdx == c.itemLo {
				c.bindLo = len(bindings)
			}
			if itemIdx >= c.itemLo && itemIdx < c.itemHi {
				for i := range itemBindings {
					itemBindings[i].pulledHidden = true
					itemBindings[i].pulledLock = bodyLock
				}
			}
			if itemIdx == c.itemHi-1 {
				c.bindHi = len(bindings) + len(itemBindings)
			}
		}
		if root == nil {
			root = itemNode
			bindings = itemBindings
			continue
		}
		if lateral {
			var settled Node
			if settled, lateral = settleLateral(itemNode); settled != itemNode {
				jtTab.replaceLeaf(itemNode, settled)
				itemNode = settled
			}
		}
		shift := len(root.Output())
		shifted := make([]rangeBinding, len(itemBindings))
		for i := range itemBindings {
			shifted[i] = itemBindings[i]
			shifted[i].offset += shift
		}
		root = &Join{
			pos:     item.Pos(),
			Type:    JoinTypeCross,
			Left:    root,
			Right:   itemNode,
			schema:  appendSchema(root.Output(), itemNode.Output()),
			Lateral: lateral,
		}
		bindings = append(bindings, shifted...)
	}
	if root == nil {
		return nil, nil, false, &PlanError{Pos: s.Pos(), Code: "42601", Message: "SELECT FROM requires at least one relation"}
	}
	pulled.cands = cands
	markNeverNull(bindings, reduced)
	rctx := newResolveContext(bindings, root.Output(), ps)
	// A-01(ii) cut 2: carry the statement scope (see lateralCtx above).
	rctx.rtScope = scope
	if len(cands) > 0 {
		rels, quals, qualCtx, ok := resolvePulledDerived(cands, bindings, root.Output(), cat, ps, scope)
		if !ok {
			return nil, nil, false, nil
		}
		rctx.pulledDerived, rctx.pulledQuals, rctx.pulledQualCtx = rels, quals, qualCtx
		// M0146-0028e: the ON clauses of a split inner join chain resolve
		// at the statement's level, where every operand (and a pulled
		// derived operand's alias) is in scope.
		if len(onQuals) > 0 {
			rctx.cat, rctx.parent = cat, planParentOf(cat)
			for _, on := range onQuals {
				q, err := resolveExpr(canonicalizeQual(on), rctx)
				if err != nil {
					return nil, nil, false, nil
				}
				if q, err = foldQualConstants(q, cat); err != nil {
					return nil, nil, false, nil
				}
				rctx.pulledQuals = append(rctx.pulledQuals, q)
			}
		}
	}
	// R40/K69: see antiForcedNullCols' declaration above.
	rctx.antiForcedNullCols, rctx.usedTests = antiForcedNullCols, usedTests
	// M0127-P5.8: decide what enters one search problem HERE, where the FROM
	// walk that numbered these bindings is still the current walk (collapse.go).
	// Inert until P5.9 — nothing reads `joinlist` yet.
	items = reduced
	for i := range rctx.bindings {
		scope.writtenAlias(&rctx.bindings[i])
	}
	// A pulled derived item stood in the written list as a join-free Base, so
	// the statement's own items are what an inner-only test over the written
	// list would have seen reduced.
	if rctx.reducedFrom = written; written == nil {
		rctx.reducedFrom = []parser.FromExpr{}
	}
	if lock := mustPlanState(cat).lock; lock.inherited.strength != 0 || len(lock.clauses) > 0 {
		for i, it := range items {
			lock, owner := lock, pulledCandidateOwning(cands, i)
			if owner != nil {
				lock = owner.lockIn(lock)
			}
			if err := checkLockedNullable(it, lock, bindings, owner.catalog(cat)); err != nil {
				return nil, nil, false, err
			}
		}
	}
	// C-01 P3-01: thread the name → leaf scope so SpecialJoinInfo
	// Min/LhsStrict population can resolve ON-clause names (syn fallback
	// on any uncertainty — never an underestimate).
	// C-04a: the join_info_list comes from the DECONSTRUCTION, not from a
	// walk of the joinlist's `sjinfo` fields — an outer join that does not
	// pin has no item to carry one, and losing its ordering constraint would
	// let the search reorder across the outer join. See
	// `deconstructJointreeScopedSJI`.
	rctx.joinlist, rctx.joinInfoList = deconstructJointreeScopedSJI(items, defaultCollapseLimits(), newSjiScope(items, cat))
	// M0145-0005 slice 3: pin the table to the exact chain it was built
	// beside — the seam consumes it only while `jtScope.root == chain`,
	// so a pre-search rewrite that grafts a different root (the S5a
	// post-unnest Phase B chain) falls back to the node walk.
	jtTab.root = root
	rctx.jtScope = jtTab
	return root, rctx, true, nil
}

func planFromRangeVars(from []parser.RangeVar, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, *resolveContext, error) {
	var root Node
	var bindings []rangeBinding
	// Counter starts at 1; zero is reserved as the "unknown /
	// derived" sentinel for SchemaColumn.SourceTableIdx.
	nextSourceIdx := int16(1)
	for _, rv := range from {
		// LATERAL semantics for FROM-clause SRFs (M0103-0008): pass
		// the accumulated bindings/schema as the resolution scope so
		// `pg_get_publication_tables(p.pubname)` resolves p.pubname
		// against earlier FROM items. nil for the first item.
		var lateralCtx *resolveContext
		if len(bindings) > 0 && rv.MayBeLateral() {
			lateralCtx = newResolveContext(bindings, root.Output(), ps)
			lateralCtx.cat = cat
			lateralCtx.parent = planParentOf(cat)
			// A-01(ii) cut 2: carry the statement scope (see planFromClause).
			lateralCtx.rtScope = scope
		}
		n, b, err := planScanRangeVar(rv, cat, nextSourceIdx, lateralCtx, ps, scope)
		if err != nil {
			return nil, nil, err
		}
		nextSourceIdx++
		if root == nil {
			root = n
			bindings = append(bindings, b)
			continue
		}
		b.offset += len(root.Output())
		lateral := lateralCtx != nil
		if lateral {
			n, lateral = settleLateral(n)
		}
		root = &Join{
			pos:     rv.Pos(),
			Type:    JoinTypeCross,
			Left:    root,
			Right:   n,
			schema:  appendSchema(root.Output(), n.Output()),
			Lateral: lateral,
		}
		bindings = append(bindings, b)
	}
	if root == nil {
		return nil, nil, &PlanError{Pos: 0, Code: "42601", Message: "SELECT FROM requires at least one relation"}
	}
	rctx := newResolveContext(bindings, root.Output(), ps)
	// A-01(ii) cut 2: carry the statement scope (see planFromClause).
	rctx.rtScope = scope
	// M0127-P5.8: a JOIN-free FROM list is one search problem of `len(from)`
	// relations whatever the collapse GUCs say — upstream's unconditional
	// `sub_members <= 1` merge (collapse.go, 03 §6).
	rctx.joinlist = deconstructRangeVars(len(bindings))
	return root, rctx, nil
}

// withoutSiblings is the outer scope of the ON clauses in a FROM item that is
// planned with the items before it in lateral. They do not see these items, but
// an outer reference counts the rows that the joins above push.
func withoutSiblings(lateral *resolveContext, cat catalog.Catalog) *resolveContext {
	outer := planParentOf(cat)
	if lateral == nil || lateral == outer {
		return outer
	}
	return &resolveContext{parent: withoutSiblings(lateral.parent, cat)}
}

// settleLateral reports whether n, a FROM item planned with its left siblings as
// level 1, reads one of them, so that the join has to run it for each left row.
// An item that reads only an enclosing query is returned as if it had been planned
// without the siblings; a join keeps its levels and is run for each left row.
func settleLateral(n Node) (Node, bool) {
	switch n.(type) {
	case *CTEScan:
		// The body belongs to the query of its WITH list, where no sibling
		// is visible (M0146-0071).
		return n, false
	case *Join:
		return n, planHasOuterRef(n)
	}
	refs := escapingRefs(n)
	switch {
	case !refs.ok:
		return n, planHasOuterRef(n)
	case refs.own || !refs.above:
		return n, refs.own
	}
	lowered, ok := lowerOuterRefs(n)
	if !ok {
		return n, true
	}
	return lowered, false
}

// ExprContainsColumnRef reports whether a resolved planner expression references
// any table column (a *ColumnRef). It is the exported entry point used by the
// executor's CREATE INDEX const-folding of partial-index predicates.
func ExprContainsColumnRef(e Expr) bool { return exprContainsColumnRef(e) }

// exprContainsColumnRef reports whether e reads a column of the current
// scope. It walks with the exhaustive exprChildSlots driver (exprwalk.go),
// not the hand-written walkExprTree, whose missing arms made this answer
// "no" for a column under an unlisted node — `col IS NOT NULL` once, and
// `('-H') >= (c2::text) COLLATE "C"` (upstream create_index) until
// 2026-09-24 — and CREATE INDEX then const-folded a column predicate on a
// nil slot (XX000 "column ref c2/1 on nil slot"). An unenumerated type
// fails closed: it counts as containing a column, which only ever costs a
// missed constant fold. Inner plans are another scope and are not entered.
func exprContainsColumnRef(e Expr) bool {
	if e == nil {
		return false
	}
	found := false
	complete := walkExprRefs(e, scopeIgnore, exprVisitor{Visit: func(node Expr) bool {
		if found {
			return false
		}
		if _, ok := node.(*ColumnRef); ok {
			found = true
			return false
		}
		return true
	}})
	return found || !complete
}

func planFromItem(item parser.FromExpr, cat catalog.Catalog, nextSourceIdx *int16, lateralCtx *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, []rangeBinding, *jtScopeTable, error) {
	nullable := scope.takeNullable() // the whole item is
	nullableFrom := 0                // the relations before this link are on a nullable side
	for i, j := range item.Joins {
		if j.Type == parser.JoinRight || j.Type == parser.JoinFull {
			nullableFrom = i + 1
		}
	}
	if scope != nil {
		scope.nullable = nullable || nullableFrom > 0
	}
	onParent := withoutSiblings(lateralCtx, cat)
	leftNode, leftBinding, err := planFromLeaf(item.Base, cat, *nextSourceIdx, lateralCtx, ps, scope)
	if err != nil {
		return nil, nil, nil, err
	}
	// M0145-0005 slice 3: record the leaf/link table the jointree
	// pipeline's seam reads instead of re-walking this chain
	// (jointreescope.go). One leaf per attachment point, one link per
	// join, in exactly the DFS order extractSearchLeaves visits.
	tab := &jtScopeTable{}
	tab.addLeaf(leftNode, false)
	*nextSourceIdx++
	leftBindings := []rangeBinding{leftBinding}
	leftCtx := newResolveContext(leftBindings, leftNode.Output(), ps)
	// M0134-0011c: give every per-join resolve context a catalog handle
	// so IN (subquery) / EXISTS in a JOIN ... ON clause can plan the
	// sublink via planInExpr (planner.go's `ctx.cat == nil` guard) the
	// same way the WHERE/target-list path already does. Previously
	// only the TOP-LEVEL ctx got `.cat` (planFromClause's post-hoc
	// patch-up), which runs AFTER every ON clause here is resolved.
	leftCtx.cat = cat
	// A-01(ii) cut 2: carry the statement scope for the same reason —
	// an ON-clause sublink must allocate from this statement (F4).
	leftCtx.rtScope = scope
	for ji, j := range item.Joins {
		// LATERAL on the right side of a JOIN can reference the
		// left side, and through it the FROM items to the left of this
		// one (lateralCtx). M0146-0032: they are two levels, not one —
		// the join's openLateral pushes only ITS left row, while the
		// earlier comma items' row is pushed by the enclosing comma join.
		// Flattening both into one level (mergeResolveContexts) bound
		// `a.q1` in `FROM a, x LEFT JOIN LATERAL (SELECT a.q1 ...)` to
		// position 0 of x's row — x.q1. Chain them instead: the left side
		// at level 1, the earlier items as its parent at level 2.
		// The right side of a RIGHT or FULL JOIN cannot read the left one
		// (checkLateralRefOK): it is run once, with the levels of the left side.
		joinLateralCtx := lateralCtx
		lateral := false
		if !j.Right.MayBeLateral() {
			joinLateralCtx = nil
		} else if j.Type != parser.JoinRight && j.Type != parser.JoinFull {
			lateral = true
			chained := *leftCtx
			if chained.parent = lateralCtx; lateralCtx == nil {
				chained.parent = planParentOf(cat)
			}
			joinLateralCtx = &chained
		}
		if scope != nil {
			scope.nullable = nullable || ji+1 < nullableFrom || j.Type == parser.JoinLeft || j.Type == parser.JoinFull || j.Type == parser.JoinAnti
		}
		var rightNode Node
		var rightBindings []rangeBinding
		var rightTab *jtScopeTable // of a join on the right side
		if inner, ok := j.Right.GroupedJoin(); ok {
			// The parentheses of a join do not hide its tables.
			rightNode, rightBindings, rightTab, err = planFromItem(inner, cat, nextSourceIdx, joinLateralCtx, ps, scope)
		} else {
			rightBindings = make([]rangeBinding, 1)
			rightNode, rightBindings[0], err = planFromLeaf(j.Right, cat, *nextSourceIdx, joinLateralCtx, ps, scope)
			*nextSourceIdx++
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if lateral {
			rightNode, lateral = settleLateral(rightNode)
		}
		for i := range rightBindings {
			rightBindings[i].offset += len(leftCtx.schema)
		}
		rightCtx := newResolveContext(rightBindings, appendSchema(leftCtx.schema, rightNode.Output()), ps)
		rightCtx.cat = cat
		// A-01(ii) cut 2: carry the statement scope (see leftCtx above).
		rightCtx.rtScope = scope
		mergedCtx, err := joinedContext(&j, leftCtx, rightCtx)
		if err != nil {
			return nil, nil, nil, err
		}

		pred, err := planJoinPredicate(j, item, ji, leftCtx, rightCtx, mergedCtx, onParent, cat)
		if err != nil {
			return nil, nil, nil, err
		}
		joinType := mapJoinType(j.Type)
		// M0063-0005: for LEFT JOIN, partition the ON conjuncts.
		// Single-inner-side conjuncts (referencing only the right
		// range-var's columns) move to a Filter wrapping the
		// inner plan BEFORE the join, so the join's residual
		// Predicate can decompose into a clean equi-pair and the
		// hash path can fire. The classic Q13 shape:
		//   `customer LEFT JOIN orders ON c_custkey = o_custkey
		//      AND o_comment NOT LIKE '%special%requests%'`
		// previously fell through to a Nested Loop because the
		// AND-chain didn't split as a single equality. Pushing
		// the inner-only NOT-LIKE before the join leaves a clean
		// equi-pair on `c_custkey = o_custkey` that
		// `splitEqualityForHash` accepts. Outer-only conjuncts
		// CANNOT move (LEFT JOIN preserves unmatched outer
		// rows); they stay in the join Predicate.
		// The relations of a join on the right side have no node to filter.
		if joinType == JoinTypeLeft && pred != nil && rightTab == nil {
			leftWidth := len(leftCtx.schema)
			totalWidth := leftWidth + len(rightNode.Output())
			conjuncts := splitAnd(pred)
			var keep []Expr
			var innerOnly []Expr
			for _, c := range conjuncts {
				if classifyConjunctSide(c, leftWidth, totalWidth) == sideRight && !sublinkReadsRow(c) {
					innerOnly = append(innerOnly, c)
				} else {
					keep = append(keep, c)
				}
			}
			if len(innerOnly) > 0 {
				// Inner-only conjuncts were resolved against the
				// merged outer schema; their ColumnRef.Index values
				// reference the inner range-var at outer-cumulative
				// offset `leftWidth`. Now that they evaluate against
				// the inner-only row, shift each ColumnRef.Index by
				// `-leftWidth` so it points into the inner schema.
				shifted := make([]Expr, len(innerOnly))
				for i, c := range innerOnly {
					shifted[i] = shiftColumnRefsBy(c, -leftWidth)
				}
				rightNode = &Filter{
					pos:       j.Pos(),
					Child:     rightNode,
					Predicate: combineAnd(shifted),
					// LeafLocal (M0077-0001 convention): Predicate's
					// ColumnRef.Index values are now leaf-local to
					// rightNode's own output schema, NOT FROM-
					// cumulative. Without this, the post-rewrite
					// posMap passes (applyJoinTreePosMap /
					// remapPosMapAfterRewrite, run later via
					// remapWithBindings / remapExprRefsToMHJ) treat
					// the index as a stale FROM-cumulative offset and
					// remap it again, corrupting it a second time
					// (tpch/Q13-regression: `customer LEFT JOIN
					// orders ON c_custkey = o_custkey AND o_comment
					// NOT LIKE '%special%requests%'` — o_comment's
					// already-correct local index 8 got remapped to
					// 0, resolving to o_orderdate instead).
					LeafLocal: true,
					onQual:    true,
				}
			}
			pred = combineAnd(keep)
		}
		jn := &Join{
			pos:       j.Pos(),
			Type:      joinType,
			Left:      leftNode,
			Right:     rightNode,
			Predicate: pred,
			schema:    mergedCtx.schema,
			Lateral:   lateral,
			NoMatch:   j.Type == parser.JoinAnti || j.NoMatch,
		}
		// Pick a specialised equality join algorithm when the
		// predicate decomposes into disjoint-side keys:
		//   - INNER / LEFT: hash join (M0003 rule); cost-driven
		//     override for INNER when stats are present (M0006).
		//   - RIGHT / FULL: hash join too since M0127-P4.2 — the merge
		//     pin they used to carry was an executor gap (no outer
		//     fill), not a semantic one.
		// CROSS and non-equality predicates stay on nested-loop.
		leftWidth := len(leftCtx.schema)
		if lk, rk, ok := splitEqualityForHash(pred, leftWidth, cat); ok {
			// M0097-0060: Clone the ColumnRefs returned by
			// splitEqualityForHash before assigning to LeftKey/RightKey.
			// splitEqualityForHash returns the BinaryOp's inner Left/Right
			// pointers directly.  A later pass that
			// walks those same Predicate ColumnRef objects and may mutate
			// their Index (when the name is ambiguous on the intended side
			// it falls back to the opposite side).  Without cloning, that
			// mutation corrupts LeftKey/RightKey through the shared pointer,
			// causing chained NATURAL JOIN / USING queries to hash-probe on
			// the wrong column (0 rows).
			if cr, ok2 := lk.(*ColumnRef); ok2 {
				clone := *cr
				lk = &clone
			}
			if cr, ok2 := rk.(*ColumnRef); ok2 {
				clone := *cr
				rk = &clone
			}
			jn.LeftKey = lk
			jn.RightKey = rk
			// M0097-0058: skip hash-join for subquery-derived sides.
			// When a FROM-clause subquery (containing INTERSECT,
			// EXCEPT, or other non-scan children) is on either side
			// of a join, the column indices stored in the join-key
			// ColumnRefs refer to the global FROM-clause schema
			// rather than the subquery's own output.  Converting
			// such a join to a hash join places a projection on
			// the build side that references the wrong columns,
			// causing an index-out-of-bounds panic at execution
			// time (e.g. TPC-DS Q8: INTERSECT in a FROM subquery
			// joined with three base tables).
			if containsSetOp(jn.Left) || containsSetOp(jn.Right) {
				// Keep the join as nested-loop; the planner
				// will re-evaluate at plan-finalisation time
				// when bindings are rebuilt.
			} else {
				switch jn.Type {
				case JoinTypeInner, JoinTypeLeft:
					jn.Algo = JoinAlgoHash
				case JoinTypeRight, JoinTypeFull:
					// RIGHT and FULL take merge. M0127-P4.2's hash-or-merge
					// choice for them sat behind GOOPG_HASH_OUTER_JOIN (default
					// off) and was retired by M0147-0014: neither arm is PG's
					// add_paths_to_joinrel — the PG-shaped search prices hash
					// and merge for these types itself, and this post-search
					// assignment serves only the trees it did not build.
					jn.Algo = JoinAlgoMerge
				}
				// INNER joins: let the cost model pick when both sides
				// have row estimates. Hash stays the M0003 fallback
				// when either side is unanalysed.
				if jn.Type == JoinTypeInner {
					lRows := EstimateRows(jn.Left)
					rRows := EstimateRows(jn.Right)
					if algo, ok := chooseInnerJoinAlgo(lRows, rRows); ok {
						jn.Algo = algo
					}
					// Build-side selection: when the cost-driven (or
					// rule-driven) algorithm landed on hash, build on
					// the smaller side. LEFT joins keep the right-as-
					// build default because the executor's outer-row
					// emission walks the left (preserved) side as the
					// probe stream.
					if jn.Algo == JoinAlgoHash && lRows > 0 && rRows > 0 && lRows < rRows {
						jn.BuildLeft = true
					}
				}
			}
		} // close else from allLeavesAreTableScans guard
		// M0145-0005 slice 3: record the link + right leaf (or fold the
		// table to one opaque leaf for a non-descendable join type).
		tab.addJoin(jn, rightTab)
		leftNode = jn
		leftCtx = mergedCtx
	}
	return leftNode, leftCtx.bindings, tab, nil
}

func groupedJoinRelations(rv parser.RangeVar, cat catalog.Catalog) ([]analyzer.OuterRelation, error) {
	if !rv.GroupedJoinUnaliased {
		return nil, nil
	}
	return analyzer.GroupedJoinRelations(rv, cat, cteTablesOf(cat))
}

func cteTablesOf(cat catalog.Catalog) map[string]*catalog.Table {
	ctes := map[string]*catalog.Table{}
	for name, ce := range plannedCTEsOf(cat) {
		ctes[name] = ce.table
	}
	return ctes
}

// groupedJoinSystemColumns returns the system columns that the statement reads
// of a relation inside the join.
func groupedJoinSystemColumns(b rangeBinding, scope *rtableScope) []string {
	if !bindingIsRelation(b) {
		return nil
	}
	var names []string
	if scope.ctidWants(b.alias, b.table.Name, b.table.ForeignServerName == "") {
		names = append(names, "ctid")
	}
	if scope.tableoidWants(b.alias, b.table.Name) {
		names = append(names, "tableoid")
	}
	return names
}

// partitionedBetween are the partitioned tables between leaf and tbl, the lowest first.
func partitionedBetween(im *catalog.InMemory, tbl, leaf *catalog.Table) (chain []*catalog.Table) {
	for anc := leaf; anc.PartitionParentOID != 0 && anc.PartitionParentOID != tbl.OID; {
		p, ok := im.LookupTableByOID(anc.PartitionParentOID, catalog.NamespaceDBOid(anc.DBOid))
		if !ok {
			break
		}
		chain = append(chain, p)
		anc = p
	}
	return chain
}

func planScanRangeVar(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, rangeBinding, error) {
	// A-01(ii): consume one RTID for this RTE up front (F6 — every RTE
	// counts, including VALUES / table-function / subquery / view
	// entries, even though only the §4 minimal-set scans below stamp it;
	// unstamped consumptions become PG-faithful numbering holes). A nil
	// scope (utility contexts and paths cut 2 leaves unthreaded) yields
	// 0 → today's rendering.
	rtid := scope.Alloc()
	nullable := scope.takeNullable()
	if rv.Subquery != nil {
		if rv.GroupedJoinUnaliased {
			var err error
			if rv, err = withGroupedJoinColumns(rv, cat, scope); err != nil {
				return nil, rangeBinding{}, err
			}
		}
		return planSubqueryRangeVar(rv, cat, sourceIdx, lateralCtx, ps, scope)
	}
	if rv.TableFunc != nil {
		if lateralCtx != nil {
			// The siblings are a level of their own, as for a subquery.
			lateralCtx = &resolveContext{cat: cat, parent: lateralCtx, settings: ps, rtScope: scope}
		}
		node, b, err := planTableFuncRangeVar(rv, cat, sourceIdx, lateralCtx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		b.qualifiedOnly = rv.OfTarget
		b.scalar = analyzer.IsScalarFunction(cat, rv, b.table)
		// M0148-0001f: the function RTE's RTID (consumed above) reaches the
		// scan node EXPLAIN names it by. generate_series first — the SRF the
		// regress suites qualify most (`s2.s2`).
		if gs, ok := node.(*GenerateSeries); ok && gs.RTID == 0 {
			gs.RTID = rtid
		}
		if us, ok := node.(*UserSrfScan); ok && us.RTID == 0 {
			us.RTID = rtid
		}
		return node, b, nil
	}
	// CTE substitution (M0016-0002): an unschemed name takes the
	// CTE before falling through to the catalog. CTE names are
	// unschemed in upstream so `pg_catalog.foo` always hits the
	// catalog. Multiple consumers each get a fresh plan reference
	// (Stage A inlining). The body is wrapped in a CTEScan so
	// EXPLAIN can label the inlined subtree (M0016-0004).
	if rv.Schema == "" {
		if ce := lookupPlannedCTE(cat, rv.Name); ce != nil {
			alias := rv.Alias
			if alias == "" {
				alias = ce.name
			}
			// M0146-0007f: a multiply-referenced NOT MATERIALIZED CTE is
			// inlined into each reference (inline_cte), planned here as an
			// ordinary subquery. An alias list longer than the CTE's columns
			// keeps the CTE arm and its error.
			if (ce.inlinesEachReference() || ce.inlinesAsUnionAll()) &&
				rv.TableSample == nil && len(rv.Columns) <= len(ce.schema) {
				return planCTEReferenceAsSubquery(rv, ce, alias, cat, sourceIdx, lateralCtx, ps, scope)
			}
			if len(rv.Columns) > len(ce.schema) {
				return nil, rangeBinding{}, tooManyColumnAliases(alias, len(ce.schema), len(rv.Columns))
			}
			schema := cteRefSchema(ce.schema, sourceIdx)
			b := rangeBinding{table: ce.table, alias: alias, offset: 0, sourceIdx: sourceIdx, cteRef: true}
			if len(rv.Columns) > 0 {
				renamed := *ce.table
				renamed.Columns = slices.Clone(ce.table.Columns)
				for i, name := range rv.Columns {
					schema[i].Name = name
					if i < len(renamed.Columns) {
						renamed.Columns[i].Name = name
					}
				}
				b.table = &renamed
			}
			if ce.isDML {
				// DML CTE: rows are materialized at runtime in
				// the CTE's operator; use MaterializedCTEScan.
				scan := &MaterializedCTEScan{
					pos:       rv.Pos(),
					Name:      ce.name,
					Alias:     alias,
					schema:    schema,
					RTID:      rtid,
					SourceIdx: sourceIdx,
					rows:      returnedRows(ce.body),
				}
				return scan, b, nil
			}
			// Statement-wide reference count for the cte_inline decision.
			// Every reference — FROM clauses and sublink subqueries alike —
			// is planned through this one site, so the count can only be
			// exact or an overcount (a replanned-and-discarded subtree
			// increments too), never an undercount. Overcounting declines
			// inlining, which is the safe direction. M0125-0035.
			ce.refs++
			if scope != nil && ce.astRefs == 1 && ce.inlineEligible && ce.materialized != "materialized" && !ce.volatile {
				// Like a subquery in FROM: this is the only reference.
				ref := rv
				ref.Alias, ref.Subquery = alias, ce.query
				names := outputNames(ce.schema)
				copy(names, rv.Columns)
				ce.body = removeUnusedOutputs(ce.body, names, &ref, scope.ctidStmt, cat)
			}
			scan := &CTEScan{
				pos:       rv.Pos(),
				Name:      ce.name,
				Alias:     alias,
				Child:     ce.bodyAtLevel(queryLevel(planParentOf(cat))),
				schema:    schema,
				cte:       ce,
				RTID:      rtid,
				SourceIdx: sourceIdx,
			}
			return scan, b, nil
		}
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	if !ok {
		return nil, rangeBinding{}, &PlanError{
			Pos:     rv.Pos(),
			Code:    "42P01",
			Message: fmt.Sprintf("relation %q does not exist", parser.ObjectName{Schema: rv.Schema, Name: rv.Name}),
		}
	}
	if rv.TableSample != nil && (tbl.ForeignServerName != "" || tbl.IsSequence || tbl.View != nil && !tbl.IsMatView) {
		return nil, rangeBinding{}, &PlanError{Pos: rv.Pos(), Code: "0A000",
			Message: "TABLESAMPLE clause can only be applied to tables and materialized views"}
	}
	// Validate column alias count when provided: AS t(c1, c2, ...).
	// PostgreSQL raises an error only if MORE aliases are given than there are columns.
	// Partial alias lists (fewer aliases than columns) are allowed. M0097-0003.
	if len(rv.Columns) > 0 && len(rv.Columns) > len(tbl.Columns) {
		return nil, rangeBinding{}, tooManyColumnAliases(rv.Alias, len(tbl.Columns), len(rv.Columns))
	}
	if st := planStateOf(cat); st != nil && st.change != nil && st.change.isTarget(&rv, tbl) {
		tbl = st.change.target.Table
	}
	b := rangeBinding{table: tbl, alias: rv.Alias, offset: 0, sourceIdx: sourceIdx, rtid: rtid}
	baseSchema := tableSchemaWithSource(tbl, sourceIdx)
	// Apply column alias renaming from FROM tbl AS alias (col1, col2, ...).
	// The parser stores the alias list in rv.Columns. The names of the query
	// find the columns, but the plan of a table has the table's own names:
	// indexes, statistics and constraints are matched by them, and an alias
	// can be the name of another column.
	if len(rv.Columns) > 0 {
		if tbl.View != nil && !tbl.IsMatView {
			renamed := make(Schema, len(baseSchema))
			copy(renamed, baseSchema)
			for i, colName := range rv.Columns {
				renamed[i].Name = colName
			}
			baseSchema = renamed
		} else {
			b.base = tbl
			for i, colName := range rv.Columns {
				baseSchema[i].Alias = colName
			}
		}
		b.table = aliasedTable(rv, tbl)
	}
	ctx := newResolveContext([]rangeBinding{b}, baseSchema, ps)
	// A-01(ii) cut 2: carry the statement scope so TABLE-sample and
	// expansion helpers resolving against this context keep it.
	ctx.rtScope = scope
	// TABLESAMPLE (M0134-0175). Resolved ONCE, above the inheritance and
	// partition expansions below, because upstream applies the sample to
	// every leaf of an expanded Append — `select count(*) from person
	// tablesample bernoulli (100)` plans as four Sample Scans, not one
	// Sample Scan over a Seq-Scan Append. Sharing one descriptor across the
	// children also shares the seed, which is what makes the per-leaf
	// samples jointly reproducible under REPEATABLE.
	tsSpec, err := resolveTableSample(rv.TableSample, ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	// View: plan the stored inner SELECT and substitute its
	// node. The outer ctx's schema (built from the view's
	// catalog Table) takes precedence for downstream name
	// resolution — the inner SELECT's target-list names are
	// only relevant when the view didn't supply an explicit
	// alias list. Column count must match what the view
	// declared; v0 reports a planner error otherwise.
	// Materialized views that have been populated are stored as heap data —
	// do NOT replan their SELECT body (treat them as regular heap tables).
	// Unpopulated matviews (WITH NO DATA) return 0 rows (also heap, just empty).
	if tbl.UnreadableRule != "" && !tbl.IsMatView {
		return nil, rangeBinding{}, &PlanError{
			Pos:     rv.Pos(),
			Code:    "0A000",
			Message: fmt.Sprintf("the query of view %q, which a PostgreSQL server stored, cannot be read", tbl.Name),
			Detail:  tbl.UnreadableRule,
			Hint:    "Create the view again.",
		}
	}
	// CREATE VIEW may read a view that reads itself; only its columns count.
	if tbl.View != nil && !tbl.IsMatView && !(planStateOf(cat).schemaOnlyPlan() && circularView(tbl, cat)) {
		// Cycle guard: prevent infinite recursion on circular view definitions.
		depth := viewPlanDepth.Add(1)
		defer viewPlanDepth.Add(-1)
		if depth > maxViewPlanDepth {
			return nil, rangeBinding{}, &PlanError{
				Pos:     rv.Pos(),
				Code:    "42P10",
				Message: fmt.Sprintf("view %q has a circular definition", tbl.QualifiedName()),
			}
		}
		// M0148-0001i1: the rewriter's expansion (fireRIRrules). PG replaces
		// a view reference by a subquery RTE holding the view's query, with
		// the reference's refname (the alias, else the view's name) and the
		// view's column names as its column aliases; the planner then plans
		// it like any FROM subquery, in the statement's own range table
		// (so EXPLAIN qualifies `pagg_test.y`) and with its pathkeys visible
		// to the outer query (convert_subquery_pathkeys — no redundant top
		// Sort over an ordered view, aggregates.sql v_pagg_test). The view
		// body used to be planned as a separate statement under a renaming
		// Project. The derived-table path also applies the statement's own
		// planner settings (M0148-0001i). Views that can be pulled up into the
		// parent's join search do not get here (viewAsDerivedItem).
		vrv := rv
		vrv.Schema, vrv.Name = "", ""
		vrv.Subquery = tbl.View
		if rv.ViewBody != nil {
			vrv.Subquery, vrv.ViewBody = rv.ViewBody, nil
		}
		vrv.TableFunc = nil
		vrv.TableSample = nil
		vrv.Only = false
		if vrv.Alias == "" {
			vrv.Alias = tbl.Name
		}
		cols := make([]string, len(tbl.Columns))
		for i, c := range tbl.Columns {
			cols[i] = c.Name
		}
		for i, c := range rv.Columns {
			if i < len(cols) {
				cols[i] = c
			}
		}
		vrv.Columns = cols
		restoreOwner := setViewOwner(cat, tbl)
		if st := planStateOf(cat); st != nil {
			st.prune.queries = true
		}
		node, vb, err := planSubqueryRangeVar(vrv, ViewCatalog(cat, tbl), sourceIdx, nil, ps, scope)
		restoreOwner()
		if err != nil {
			return nil, rangeBinding{}, err
		}
		// PostgreSQL runs a view's underlying-table reads as the view owner
		// (security-definer-like), not the querying role, unless the view
		// opted into `WITH (security_invoker = true)` — in which case the
		// querying role's own privileges apply straight through, so leave
		// every scan's PrivilegeCheckRole unset. M0122-0008 (view-owner
		// privilege gap).
		if !(tbl.SecurityInvokerSet && tbl.SecurityInvoker) {
			tagViewOwnerScans(node, tbl.Owner)
		}
		if _, kept := node.(*SubqueryScan); !kept && scope != nil {
			if scope.pulledViewRoots == nil {
				scope.pulledViewRoots = map[Node]bool{}
			}
			scope.pulledViewRoots[node] = true
		}
		if n := len(node.Output()); n != len(tbl.Columns) {
			return nil, rangeBinding{}, &PlanError{
				Pos:     rv.Pos(),
				Code:    "42P10",
				Message: fmt.Sprintf("view %q has %d columns but its body produces %d", tbl.Name, len(tbl.Columns), n),
			}
		}
		// The view keeps its own rowtype: a whole-row reference to it is
		// of type reltype, not record (M0149-0001h1a36).
		// Without an alias, schema.view.column names it, too.
		if vb.table != nil {
			vt := *vb.table
			vt.RowTypeOID = tbl.RowTypeOID
			if rv.Alias == "" {
				vt.Schema = tbl.Schema
				if vt.Schema == "" {
					vt.Schema = "public"
				}
			}
			vb.table = &vt
		}
		return node, vb, nil
	}
	if tbl.Virtual {
		values := buildVirtualValues(rv.Pos(), tbl, ctx.schema)
		values.Alias, values.RTID = rv.Alias, rtid
		var node Node = values
		if nullable && scope.tableoidWants(rv.Alias, tbl.Name) {
			node = addTableoidColumn(node, &b, sourceIdx, rv.Pos())
		}
		return node, b, nil
	}
	// Partition-aware scan (M0096-0007): when scanning a partitioned table,
	// produce a union of SeqScans over all leaf partitions (recursing through
	// nested partitioned children). Multi-level partition hierarchies require
	// collecting ALL leaf descendants, not only direct children. FROM ONLY reads
	// the table itself, which has no rows.
	if len(tbl.PartitionKey) > 0 && !rv.Only {
		if im := inMemoryCat(cat); im != nil {
			// Collect all leaf partitions recursively, dropping any child
			// concurrently detach-pending at or before this statement's
			// snapshot epoch (snapshot-relative partition visibility).
			// Design 0118-0059 (M0118-0008).
			leaves, partitioned := planStateOf(cat).expanded(tbl, &rv, collectAllPartitionLeaves(im, tbl, currentPartitionDetachEpoch(cat)),
				pruneBeforeScan(tbl, &rv, scope, ctx, cat))
			// M0148-0001c3a5 (a): one leaf in the parent's column order. PG's
			// appendrel of one child plans the child as the rel's only member
			// and drops the single-child Append (setrefs), so EXPLAIN shows the
			// child scan under the parent's refname (`Seq Scan on
			// parted_minmax1 parted_minmax`) with every path the child has.
			// goopg returns the bare leaf scan — a search leaf, unlike the
			// tableoid Project the union wrapping adds — and resolves
			// `tableoid` to the leaf through the binding.
			for i, leaf := range leaves {
				if t := readThrough(tbl, leaf); t != leaf {
					leaves = slices.Clone(leaves)
					leaves[i] = t
				}
			}
			if len(leaves) == 1 && leaves[0].ForeignServerName != "" && !changesTree(cat, &rv, tbl) {
				if t := inOrderOf(leaves[0], tbl); t != nil {
					leaves = []*catalog.Table{t}
				}
			}
			if len(leaves) == 1 && sameColumns(leaves[0].Columns, tbl.Columns) {
				leaf := leaves[0]
				alias := rv.Alias
				if alias == "" {
					alias = tbl.Name
				}
				leafScan := &SeqScan{pos: rv.Pos(), Table: leaf, Alias: alias, schema: memberSchema(rv, tbl, leaf, sourceIdx), LockParentOID: tbl.OID, TableSample: tsSpec, RTID: rtid,
					EstRelRows: stage1RelSizeRows(cat, leaf), SmallDim: smallDimensionTag(cat, leaf), UniqueKeys: uniqueKeyColumnSets(cat, leaf), exprKeys: exprKeysOf(cat, leaf)}
				for _, p := range slices.Backward(partitionedBetween(im, tbl, leaf)) {
					scope.expand(rtid, 0, p, partitioned)
				}
				scope.setMember(rtid, rtid)
				scope.expand(rtid, rtid, leaf, partitioned)
				scope.setRowType(rtid, tbl)
				b.singleLeafOID = leaf.OID
				leafNode, err := tableLeaf(cat, leafScan)
				if err != nil {
					return nil, rangeBinding{}, err
				}
				leafNode = scope.addCtid(leafNode, &b, alias, rv.Pos())
				if nullable && scope.tableoidWants(rv.Alias, tbl.Name) {
					leafNode = addTableoidColumn(leafNode, &b, sourceIdx, rv.Pos())
				}
				ctx.schema = leafNode.Output()
				return leafNode, b, nil
			}
			if len(leaves) > 0 {
				// Build a UNION ALL of SeqScans over all leaf partitions.
				// Per-leaf wrap with a Project that adds `tableoid`
				// as the trailing slot so a `tableoid::regclass`
				// reference reports the actual leaf relname (M0100-0005y).
				var root Node
				// A-01(ii) cut 1 (F7): each fan-out leaf consumes its
				// own RTID. With one leaf it reuses this RTE's
				// allocation; with several, M0148-0001d gives this
				// RTE's RTID to the Append itself (below) — PG's
				// Append carries the partitioned parent as apprelids,
				// so set_rtable_names names the parent and Append-level
				// columns print `p_t1.a`, not the first leaf's
				// `p_t1_1.a` (aggregates.out:1271-1280) — and every leaf
				// allocates fresh.
				firstLeaf := len(leaves) == 1
				// expand_single_inheritance_child: a child RTE's alias is the
				// parent's refname, so set_rtable_names prints the members
				// `<parent>_N` (`Seq Scan on pp1 pp_1`) once the Append has
				// claimed the bare name (M0148-0001k).
				memberAlias := rv.Alias
				if memberAlias == "" {
					memberAlias = tbl.Name
				}
				// expand_partitioned_rtentry gives an intermediate
				// partitioned child its own RTE just before its own
				// partitions (depth first). It is named only when a node
				// references it — the Merge Append of a sub-partitioned
				// member (M0148-0001c3a8c) — so its RTID is allocated here
				// in that position and kept on the appendrel.
				var subpartRTIDs map[uint32]int32
				memberCtid := scope != nil && scope.ctid.wants(memberAlias)
				for _, leaf := range leaves {
					chain := partitionedBetween(im, tbl, leaf)
					if len(leaves) == 1 {
						for _, p := range slices.Backward(chain) {
							scope.expand(rtid, 0, p, partitioned)
						}
					} else {
						for ci := len(chain) - 1; ci >= 0; ci-- {
							if _, done := subpartRTIDs[chain[ci].OID]; done {
								continue
							}
							if subpartRTIDs == nil {
								subpartRTIDs = map[uint32]int32{}
							}
							subpartRTIDs[chain[ci].OID] = scope.Alloc()
							scope.expand(rtid, 0, chain[ci], partitioned)
						}
					}
					leafRTID := rtid
					if !firstLeaf {
						leafRTID = scope.allocMember(rtid, leaf, partitioned)
					} else {
						scope.setMember(rtid, rtid)
						scope.expand(rtid, rtid, leaf, partitioned)
					}
					scope.setRowType(leafRTID, tbl)
					firstLeaf = false
					// The SeqScan must use the leaf's OWN physical schema so
					// the decoder reads columns in the right order. When the leaf
					// has a different column order from the root partition table,
					// buildInheritanceRemapProject wraps the scan in a Project
					// that reorders to the root table's logical schema.
					leafPhysSchema := memberSchema(rv, tbl, leaf, sourceIdx)
					leafScan := &SeqScan{pos: rv.Pos(), Table: leaf, Alias: memberAlias, schema: leafPhysSchema, LockParentOID: tbl.OID, TableSample: tsSpec, RTID: leafRTID,
						EstRelRows: stage1RelSizeRows(cat, leaf), SmallDim: smallDimensionTag(cat, leaf), UniqueKeys: uniqueKeyColumnSets(cat, leaf), exprKeys: exprKeysOf(cat, leaf)}
					leafNode, err := memberLeaf(cat, leafScan, tbl, rv, scope)
					if err != nil {
						return nil, rangeBinding{}, err
					}
					if !sameColumns(leaf.Columns, tbl.Columns) {
						if leafNode, err = buildInheritanceRemapProject(cat, &rv, leafNode, tbl, leaf, sourceIdx); err != nil {
							return nil, rangeBinding{}, err
						}
					}
					if memberCtid {
						leafNode = wrapWithCtid(leafNode, sourceIdx, rv.Pos())
					}
					wrapped := wrapWithTableoid(leafNode, leaf.OID, sourceIdx, rv.Pos())
					if root == nil {
						root = wrapped
					} else {
						root = &SetOp{
							pos:   rv.Pos(),
							Left:  root,
							Right: wrapped,
							All:   true,
						}
					}
				}
				if top, ok := root.(*SetOp); ok {
					top.RTID = rtid
					top.AppendRelName = rv.Alias
					if top.AppendRelName == "" {
						top.AppendRelName = tbl.Name
					}
					top.partScheme = newPartScheme(describePartitions(cat, tbl), tbl, leaves, partitioned.allOf(leaves))
					top.subpartRTIDs = subpartRTIDs
					top.partitioned = partitioned
				}
				if root != nil {
					b.setMemberColumns(memberCtid)
					ctx.schema = root.Output()
					return root, b, nil
				}
			}
		}
	}
	// Inheritance-aware scan (M0096-0009): when scanning a table that has
	// inheritance children, produce a UNION ALL of SeqScans over the parent
	// AND all descendants.  Unlike partitioned tables (where the parent has no
	// rows), an inherited parent may itself contain rows, so the parent scan
	// is always included first.  M0097-0046: expand recursively so that
	// grandchildren (e.g. stud_emp → emp → person) are included too.
	// FROM ONLY tablename skips all children (M0097-0099).
	if im := inMemoryCat(cat); im != nil && !rv.Only {
		allDesc := im.AllInheritors(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid), currentTempOwner(cat))

		if len(allDesc) > 0 {
			members, inherited := planStateOf(cat).expanded(tbl, &rv, append([]*catalog.Table{tbl}, allDesc...), nil)
			// The Append is the parent RTE (apprelids) and every member —
			// the parent's own scan included — is an expanded child RTE
			// aliased with the parent's refname, so EXPLAIN prints
			// `Seq Scan on minmaxtest minmaxtest_1`, `… minmaxtest1
			// minmaxtest_2` (expand_single_inheritance_child,
			// set_rtable_names; M0148-0001k).
			memberAlias := rv.Alias
			if memberAlias == "" {
				memberAlias = tbl.Name
			}
			single := len(members) == 1
			localMembers := slices.ContainsFunc(members, func(m *catalog.Table) bool { return m.ForeignServerName == "" })
			var root Node
			memberCtid := scope != nil && scope.ctid.wants(memberAlias)
			for _, m := range members {
				m = readThrough(tbl, m)
				// Use the child's own physical schema for the SeqScan so that
				// physical column indices are correct for the child's row layout.
				// A-01(ii) cut 1 (F7): each fan-out leaf consumes its own RTID; a
				// table that is left alone has no Append above it to take rtid.
				memberRTID := rtid
				if single {
					scope.setMember(rtid, rtid)
					if len(tbl.PartitionKey) > 0 || m != tbl {
						scope.expand(rtid, rtid, m, inherited)
					}
				} else {
					memberRTID = scope.allocMember(rtid, m, inherited)
				}
				memberScan := &SeqScan{pos: rv.Pos(), Table: m, Alias: memberAlias, schema: ctx.schema, TableSample: tsSpec, RTID: memberRTID,
					EstRelRows: stage1RelSizeRows(cat, m), SmallDim: smallDimensionTag(cat, m), UniqueKeys: uniqueKeyColumnSets(cat, m), exprKeys: exprKeysOf(cat, m)}
				if m != tbl {
					// SkipIfVanished: this child was identified before locking it; if a
					// concurrent DROP of the child commits while the scan waits on its
					// lock, skip the now-gone child instead of erroring. M0118-0008
					// (alter-table-4 perm 3). InheritParentOID drives the post-lock
					// type re-validation against the parent (alter-table-4 perm 4).
					memberScan.schema, memberScan.SkipIfVanished, memberScan.InheritParentOID = memberSchema(rv, tbl, m, sourceIdx), true, tbl.OID
				}
				if single && (m == tbl || sameColumns(m.Columns, tbl.Columns)) {
					// As for a partitioned table above: a search leaf like any table.
					n, err := tableLeaf(cat, memberScan)
					if err != nil {
						return nil, rangeBinding{}, err
					}
					if m != tbl {
						b.singleLeafOID = m.OID
					}
					if fs, ok := n.(*ForeignScan); ok {
						fs.foreignRoot = tbl.ForeignServerName != ""
					}
					n = scope.addCtid(n, &b, memberAlias, rv.Pos())
					if nullable && scope.tableoidWants(rv.Alias, tbl.Name) {
						n = addTableoidColumn(n, &b, sourceIdx, rv.Pos())
					}
					ctx.schema = n.Output()
					return n, b, nil
				}
				n, err := memberLeaf(cat, memberScan, tbl, rv, scope)
				if err != nil {
					return nil, rangeBinding{}, err
				}
				if fs, ok := n.(*ForeignScan); ok {
					fs.foreignRoot, fs.localMembers = tbl.ForeignServerName != "", localMembers
				}
				if m != tbl {
					// If the child has a different column order than the parent,
					// wrap the scan in a remap Project that emits columns in parent
					// schema order (matching the UNION ALL left side).
					if n, err = buildInheritanceRemapProject(cat, &rv, n, tbl, m, sourceIdx); err != nil {
						return nil, rangeBinding{}, err
					}
				}
				if memberCtid {
					n = wrapWithCtid(n, sourceIdx, rv.Pos())
				}
				// Wrap with tableoid so each row carries the correct leaf OID.
				n = wrapWithTableoid(n, m.OID, sourceIdx, rv.Pos())
				if root == nil {
					root = n
					continue
				}
				root = &SetOp{pos: rv.Pos(), Left: root, Right: n, All: true}
			}
			if top, ok := root.(*SetOp); ok {
				top.RTID = rtid
				top.AppendRelName = memberAlias
				top.partitioned = inherited
			}
			b.setMemberColumns(memberCtid)
			ctx.schema = root.Output()
			return root, b, nil
		}
	}
	scan := &SeqScan{pos: rv.Pos(), Table: tbl, Alias: rv.Alias, schema: ctx.schema, TableSample: tsSpec, RTID: rtid,
		EstRelRows: stage1RelSizeRows(cat, tbl), SmallDim: smallDimensionTag(cat, tbl), UniqueKeys: uniqueKeyColumnSets(cat, tbl), exprKeys: exprKeysOf(cat, tbl)}
	ref := rv.Alias
	if ref == "" {
		ref = tbl.Name
	}
	if tbl.ForeignServerName != "" {
		node, err := tableLeaf(cat, scan)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		node = scope.addCtid(node, &b, ref, rv.Pos())
		if nullable && scope.tableoidWants(rv.Alias, tbl.Name) {
			node = addTableoidColumn(node, &b, sourceIdx, rv.Pos())
		}
		return node, b, nil
	}
	var node Node = scan
	if bindingIsRelation(b) {
		node = scope.addCtid(scan, &b, ref, rv.Pos())
	}
	if nullable && bindingIsRelation(b) && scope.tableoidWants(rv.Alias, tbl.Name) {
		node = addTableoidColumn(node, &b, sourceIdx, rv.Pos())
	}
	return node, b, nil
}

// resolveTableSample lifts the parser's RangeTableSample into a
// TableSampleSpec, resolving the argument and REPEATABLE expressions against
// the scan's own scope. Nil in, nil out — the overwhelmingly common case.
//
// Upstream resolves these with EXPR_KIND_FROM_FUNCTION (parse_clause.c:960),
// which is what makes `TABLESAMPLE bernoulli(('1'::text < '0'::text)::int)`
// legal: the argument is an ordinary scalar expression, merely one that cannot
// see the relation being sampled (it is not in scope yet at that point in
// upstream's transform). goopg resolves against a context that DOES include
// the sampled relation, so a column reference here would resolve rather than
// error — a laxity, recorded in the deferral ledger rather than papered over,
// since rejecting it needs a scope distinction the resolver does not have.
func resolveTableSample(ts *parser.RangeTableSample, ctx *resolveContext) (*TableSampleSpec, error) {
	if ts == nil {
		return nil, nil
	}
	spec := &TableSampleSpec{pos: ts.Pos(), Method: ts.Method}
	for _, a := range ts.Args {
		e, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, err
		}
		spec.Args = append(spec.Args, e)
	}
	if ts.Repeatable != nil {
		e, err := resolveExpr(ts.Repeatable, ctx)
		if err != nil {
			return nil, err
		}
		spec.Repeatable = e
	}
	return spec, nil
}

// stage1RelSizeRows is the single stamping point for the relation-size
// fallback's stage-1 consumer (M0125-0003). It returns 0 — leaving the plan
// byte-identical to the pre-M0125-0003 planner — unless the flag is on, which
// is what makes the landing commit inert.
func stage1RelSizeRows(cat catalog.Catalog, tbl *catalog.Table) int64 {
	return relSizeFallbackRows(cat, tbl)
}

// remapSubqueryColumnRefs walks the plan tree rooted at n and REPAIRS every
// Project node whose bare-ColumnRef targets carry a column index that does not
// address the Project's own child output schema.  The original output schema
// (column names and types) is preserved; only demonstrably-broken ColumnRef
// indices are rebuilt.
//
// This is a safety-normalisation pass applied after planning a FROM-clause
// subquery: if outer resolve-context leakage caused the sub-SELECT's Project
// to reference columns by their global FROM-clause index rather than by the
// subquery's own output index, this pass corrects those indices before the
// executor ever sees them.
//
// M0125-0010: it used to rebind EVERY target unconditionally, by matching
// cr.Name against the child schema and taking the first hit.  An output
// schema's names are not unique — an Aggregate names its outputs after the
// aggregate *function*, so `select * from (select sum(a), sum(b) from t) d`
// gave a child schema of [sum, sum] and both targets bound to slot 0,
// returning sum(a) twice (TPC-DS Q21 Q28 Q46 Q66 Q68 Q79).  The repair is now
// conditional: a target whose existing index already addresses a same-named
// child column is left alone, so correct plans — the overwhelming majority —
// are never touched, and duplicate names cannot collapse.  Only an index that
// is out of range, or that points at a differently-named column (the actual
// leakage signature this pass exists for), is re-derived by name.  Same
// failure mode as M0125-0009: an ambiguous key resolved by taking the first
// match.
func remapSubqueryColumnRefs(n Node) Node {
	if n == nil {
		return nil
	}
	switch x := n.(type) {
	case *Project:
		// Recurse into child first.
		x.Child = remapSubqueryColumnRefs(x.Child)
		childSchema := x.Child.Output()
		// Repair only the targets whose index does not address the child.
		newTargets := make([]Expr, len(x.Targets))
		for i, t := range x.Targets {
			cr, ok := t.(*ColumnRef)
			if !ok {
				newTargets[i] = t // keep non-ColumnRef expressions
				continue
			}
			// Already sound: the index is in range and names the same
			// column the ref asks for.  This is the only branch that can
			// distinguish two same-named child columns from each other,
			// so it must run before any name-based search (M0125-0010).
			if cr.Index >= 0 && cr.Index < len(childSchema) &&
				cr.Name == childSchema[cr.Index].Name {
				newTargets[i] = t
				continue
			}
			// Broken index (out of range, or naming a different column):
			// re-derive it from the child output by name.  A duplicate
			// name here is genuinely ambiguous — the first match is a
			// best effort on a plan that is already wrong.
			found := false
			for j, sc := range childSchema {
				if cr.Name == sc.Name {
					clone := *cr
					clone.Index = j
					newTargets[i] = &clone
					found = true
					break
				}
			}
			if !found {
				newTargets[i] = t // keep as-is
			}
		}
		x.Targets = newTargets
		return x

	case *Join:
		x.Left = remapSubqueryColumnRefs(x.Left)
		x.Right = remapSubqueryColumnRefs(x.Right)
	case *Filter:
		x.Child = remapSubqueryColumnRefs(x.Child)
	case *Sort:
		x.Child = remapSubqueryColumnRefs(x.Child)
	case *Aggregate:
		x.Child = remapSubqueryColumnRefs(x.Child)
	case *Limit:
		x.Child = remapSubqueryColumnRefs(x.Child)
	case *SetOp:
		x.Left = remapSubqueryColumnRefs(x.Left)
		x.Right = remapSubqueryColumnRefs(x.Right)
	case *Gather:
		x.Child = remapSubqueryColumnRefs(x.Child)
	}
	return n
}

// containsSetOp reports whether the plan subtree rooted at n contains
// a SetOp or RecursiveUnion node.  Hash-join conversion must be skipped
// when a join side contains a set operation because the column indices
// in join-key ColumnRefs were resolved against the global FROM-clause
// schema and do not match the SetOp's narrow output schema.
func containsSetOp(n Node) bool {
	if _, ok := n.(*SetOp); ok {
		return true
	}
	if _, ok := n.(*RecursiveUnion); ok {
		return true
	}
	if j, ok := n.(*Join); ok {
		return containsSetOp(j.Left) || containsSetOp(j.Right)
	}
	if f, ok := n.(*Filter); ok {
		return containsSetOp(f.Child)
	}
	if p, ok := n.(*Project); ok {
		return containsSetOp(p.Child)
	}
	if s, ok := n.(*Sort); ok {
		return containsSetOp(s.Child)
	}
	if a, ok := n.(*Aggregate); ok {
		return containsSetOp(a.Child)
	}
	if l, ok := n.(*Limit); ok {
		return containsSetOp(l.Child)
	}
	if sq, ok := n.(*SubqueryScan); ok {
		// M0146-0005w: the wrapper labels a set-operation arm, so the
		// guard below it must still see the SetOp inside — same answer
		// the unwrapped subtree gave.
		return containsSetOp(sq.Child)
	}
	return false
}

// inMemoryCat unwraps a Catalog to its underlying *catalog.InMemory, peeling
// through SearchPathCatalog layers. Returns nil if the core is not InMemory.
// Required because SearchPathCatalog wraps InMemory for search-path resolution
// but planner internals need the concrete type for partition/inheritance BFS.
// M0097-0022.
func inMemoryCat(cat catalog.Catalog) *catalog.InMemory {
	type unwrapper interface {
		Unwrap() catalog.Catalog
	}
	for {
		if im, ok := cat.(*catalog.InMemory); ok {
			return im
		}
		if u, ok := cat.(unwrapper); ok {
			cat = u.Unwrap()
		} else {
			return nil
		}
	}
}

// tempOwnerCarrier is satisfied by *catalog.SearchPathCatalog: it surfaces the
// querying session's temp-relation ownership token. currentTempOwner walks the
// catalog wrapper chain (peeling SearchPathCatalog/etc. via Unwrap, like
// inMemoryCat) looking for the first carrier. Returns "" when no session
// identity is attached (internal/test contexts) so legacy single-session
// behaviour is preserved. Design 0118-0036.
func currentTempOwner(cat catalog.Catalog) string {
	type carrier interface{ CurrentTempOwner() string }
	type unwrapper interface{ Unwrap() catalog.Catalog }
	for {
		if c, ok := cat.(carrier); ok {
			if tok := c.CurrentTempOwner(); tok != "" {
				return tok
			}
		}
		if u, ok := cat.(unwrapper); ok {
			cat = u.Unwrap()
		} else {
			return ""
		}
	}
}

// currentSeqScanDisabled walks the catalog wrapper chain (peeling
// SearchPathCatalog/etc. via Unwrap, like currentTempOwner) and reports whether
// the querying session set `enable_seqscan = off`. Returns false when no carrier
// is attached (internal/test contexts) so legacy rule-based plans are unchanged.
// The single consumer is tryPromoteOrderedIndexOnlyScan, which uses it as the
// gate to replace a Sort-over-SeqScan with an ordered covering IndexOnlyScan —
// matching PG, which picks the IOS once the SeqScan is disabled. Design
// 0118-0103 (M0118-0009 horizons enabler).
func currentSeqScanDisabled(cat catalog.Catalog) bool {
	type carrier interface{ SeqScanDisabled() bool }
	type unwrapper interface{ Unwrap() catalog.Catalog }
	for {
		if c, ok := cat.(carrier); ok {
			if c.SeqScanDisabled() {
				return true
			}
		}
		if u, ok := cat.(unwrapper); ok {
			cat = u.Unwrap()
		} else {
			return false
		}
	}
}

// currentIndexScanDisabled / currentBitmapScanDisabled /
// currentIndexOnlyScanDisabled are the enable_indexscan / enable_bitmapscan /
// enable_indexonlyscan siblings of currentSeqScanDisabled, walking the same
// catalog wrapper chain for the same kind of carrier. Until review/260831-2
// X-8 the three GUCs were accepted and ignored (defaults.go's "v0's planner
// ignores them" registration), so `SET enable_indexscan = off` left the index
// plan in place where PG falls back to a bitmap and then to a seq scan.
//
// Upstream prices a disabled node instead of removing it (costsize.c's
// disabled-node accounting), so PG can still pick a disabled shape when it is
// the ONLY one; goopg's scan choice is rule-based, so the toggle instead makes
// the producer DECLINE and the caller fall through to the next shape. The
// observable matrix on the PG 18.3 oracle is reproduced either way:
//
//	enable_indexonlyscan=off            IndexOnlyScan -> IndexScan
//	enable_indexscan=off                Index/IndexOnlyScan -> BitmapHeapScan
//	enable_indexscan+bitmapscan=off     -> SeqScan
//
// Note the second row: an IndexOnlyScan is costed by cost_index too, so
// enable_indexscan=off disables it as well — indexOnlyScanRejected below is
// the OR of the two toggles, not enable_indexonlyscan alone.
func currentIndexScanDisabled(cat catalog.Catalog) bool {
	return scanToggleDisabled(cat, func(c any) (bool, bool) {
		t, ok := c.(interface{ IndexScanDisabled() bool })
		if !ok {
			return false, false
		}
		return t.IndexScanDisabled(), true
	})
}

// currentBitmapScanDisabled — see currentIndexScanDisabled.
func currentBitmapScanDisabled(cat catalog.Catalog) bool {
	return scanToggleDisabled(cat, func(c any) (bool, bool) {
		t, ok := c.(interface{ BitmapScanDisabled() bool })
		if !ok {
			return false, false
		}
		return t.BitmapScanDisabled(), true
	})
}

// indexOnlyScanRejected reports whether an IndexOnlyScan shape is off the table
// for this session — enable_indexonlyscan = off, or enable_indexscan = off
// (which disables the index-only shape too; see currentIndexScanDisabled).
func indexOnlyScanRejected(cat catalog.Catalog) bool {
	if currentIndexScanDisabled(cat) {
		return true
	}
	return scanToggleDisabled(cat, func(c any) (bool, bool) {
		t, ok := c.(interface{ IndexOnlyScanDisabled() bool })
		if !ok {
			return false, false
		}
		return t.IndexOnlyScanDisabled(), true
	})
}

// indexOnlyHardDisabled is the generation gate that stays a gate under
// B-17d: `enable_indexonlyscan = off` builds no index-only path
// (`check_index_only`, indxpath.c), mirroring `enable_memoize` in
// `get_memoize_path`. Unlike indexOnlyScanRejected it does NOT include
// `enable_indexscan = off`, which PG counts on the path (cost_index)
// instead of gating — so the searched index-only producer consults this,
// while the rule-based legacy choice keeps the OR.
func indexOnlyHardDisabled(cat catalog.Catalog) bool {
	return scanToggleDisabled(cat, func(c any) (bool, bool) {
		t, ok := c.(interface{ IndexOnlyScanDisabled() bool })
		if !ok {
			return false, false
		}
		return t.IndexOnlyScanDisabled(), true
	})
}

// scanToggleDisabled peels the catalog wrapper chain (Unwrap, exactly as
// currentSeqScanDisabled) and reports whether any carrier answers "disabled"
// through read. Returns false when no carrier is attached (internal/test
// contexts), so legacy rule-based plans are unchanged. review/260831-2 X-8.
func scanToggleDisabled(cat catalog.Catalog, read func(any) (bool, bool)) bool {
	type unwrapper interface{ Unwrap() catalog.Catalog }
	for {
		if disabled, ok := read(cat); ok && disabled {
			return true
		}
		u, ok := cat.(unwrapper)
		if !ok {
			return false
		}
		cat = u.Unwrap()
	}
}

// currentPartitionDetachEpoch walks the catalog wrapper chain (peeling
// SearchPathCatalog/etc. via Unwrap, like currentTempOwner) and returns the
// querying statement's snapshot partition-detach epoch. The partition-scan
// expansion drops a child marked detach-pending at or before this epoch
// (catalog.VisiblePartitionChildren), so a READ COMMITTED statement (fresh
// snapshot, higher epoch) omits a concurrently-detached partition while a
// REPEATABLE READ transaction (snapshot frozen at BEGIN, lower epoch) still
// sees it. Returns 0 when no snapshot epoch is attached (legacy/test contexts),
// which disables filtering. Design 0118-0059 (M0118-0008).
func currentPartitionDetachEpoch(cat catalog.Catalog) uint64 {
	type carrier interface{ CurrentPartitionDetachEpoch() uint64 }
	type unwrapper interface{ Unwrap() catalog.Catalog }
	for {
		if c, ok := cat.(carrier); ok {
			if e := c.CurrentPartitionDetachEpoch(); e != 0 {
				return e
			}
		}
		if u, ok := cat.(unwrapper); ok {
			cat = u.Unwrap()
		} else {
			return 0
		}
	}
}

// collectAllPartitionLeaves does a BFS over the partition hierarchy rooted at
// parentOID and returns all LEAF partitions (non-partitioned tables). Nested
// partitioned tables (which are themselves PARTITION BY) are NOT included in
// the result — only their leaf descendants are. This is required for correct
// scanning of multi-level partition hierarchies (e.g. range_parted → part_b_10_b_20
// (partitioned) → part_c_1_100 (leaf)). M0097-0105.
func collectAllPartitionLeaves(im *catalog.InMemory, root *catalog.Table, detachEpoch uint64) []*catalog.Table {
	var leaves []*catalog.Table
	seen := make(map[uint32]bool)
	// expand_partitioned_rtentry (inherit.c): the partitions in PartitionDesc
	// (bound) order, each sub-partitioned child expanded in place —
	// depth-first — so the leaves come out in the order PG's appendrel lists
	// them (M0148-0001c3a9 slice 1, partitionDescOrder).
	var walk func(parent *catalog.Table, oid uint32)
	walk = func(parent *catalog.Table, oid uint32) {
		// VisiblePartitionChildren drops a child stamped detach-pending at or
		// before detachEpoch at every level, so a concurrently-detached
		// intermediate node (and all its leaves) vanishes from the scan for
		// snapshots after the detach. Design 0118-0059 (M0118-0008).
		kids := catalog.VisiblePartitionChildren(im.PartitionChildren(oid, catalog.NamespaceDBOid(root.DBOid)), detachEpoch) // M0150-0001: the root's database
		if parent != nil {
			kids = partitionDescOrder(describePartitions(im, parent), kids)
		}
		for _, child := range kids {
			if seen[child.OID] {
				continue
			}
			seen[child.OID] = true
			if len(child.PartitionKey) > 0 {
				// Intermediate partitioned node: recurse into its children.
				walk(child, child.OID)
			} else {
				leaves = append(leaves, child)
			}
		}
	}
	walk(root, root.OID)
	return leaves
}

// sameColumns reports that rows of one are rows of the other: the names are the
// same in the same order, and virtual columns are computed the same way.
func sameColumns(a, b []catalog.Column) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || (isVirtual(&a[i]) || isVirtual(&b[i])) && a[i].GeneratedExpr != b[i].GeneratedExpr {
			return false
		}
	}
	return true
}

// inOrderOf is the foreign table t with its columns in the order of parent. Its
// rows come from the server column by column, so the scan can return them like
// that, and the join search sees a foreign table and no projection. nil means
// that this is not possible or not needed.
func inOrderOf(t, parent *catalog.Table) *catalog.Table {
	if sameColumns(t.Columns, parent.Columns) {
		return nil
	}
	out := *t
	out.Columns = make([]catalog.Column, len(parent.Columns))
	for i, p := range parent.Columns {
		at := slices.IndexFunc(t.Columns, func(c catalog.Column) bool { return !c.Dropped && c.Name == p.Name })
		if at < 0 || p.Dropped || isVirtual(&t.Columns[at]) || isVirtual(&p) {
			return nil
		}
		out.Columns[i] = t.Columns[at]
	}
	return &out
}

// buildInheritanceRemapProject wraps childScan in a Project that emits
// columns in the same order as the parent table schema.  When a child
// table has the same column order as the parent (the common case), a
// bare ColumnRef pass-through is generated and the executor will inline
// the trivial projection.  When column order differs (e.g. CREATE TABLE
// child(b, a) INHERITS parent(a, b)), the ColumnRef indices are
// permuted so that `a` always refers to the child's physical `a` column
// regardless of its ordinal position.  Child-only columns (not in
// parent) are dropped so the UNION ALL arms have identical width.
func buildInheritanceRemapProject(cat catalog.Catalog, rv *parser.RangeVar, childScan Node, parent, child *catalog.Table, sourceIdx int16) (Node, error) {
	pos := rv.Pos()
	// Build a name→childIndex map for fast lookup.
	childIdxByName := make(map[string]int, len(child.Columns))
	for i, c := range child.Columns {
		childIdxByName[c.Name] = i
	}

	targets := make([]Expr, 0, len(parent.Columns))
	outSchema := make(Schema, 0, len(parent.Columns))
	needsRemap := false
	for parentIdx, pc := range parent.Columns {
		childIdx, ok := childIdxByName[pc.Name]
		if !ok {
			// Column exists in parent but not in child (shouldn't normally
			// happen in valid inheritance, but guard defensively).
			targets = append(targets, &NullConst{pos: pos})
			outSchema = append(outSchema, SchemaColumn{Name: pc.Name, Type: pc.Type, SourceTableIdx: sourceIdx})
			needsRemap = true
			continue
		}
		if childIdx != parentIdx {
			needsRemap = true
		}
		targets = append(targets, &ColumnRef{Index: childIdx, Name: pc.Name, Type: pc.Type})
		outSchema = append(outSchema, SchemaColumn{Name: pc.Name, Type: pc.Type, SourceTableIdx: sourceIdx})
	}
	// If the child has more columns than the parent (child-only columns to
	// drop), a remap Project is required even if the shared columns are in the
	// same order positions.
	if len(child.Columns) > len(parent.Columns) {
		needsRemap = true
	}
	virtual, err := VirtualColumnsThrough(cat, parent, child.Columns)
	if err != nil {
		return nil, err
	}
	exprs := map[int]Expr{}
	if !needsRemap && len(virtual) == 0 {
		// Column order matches parent — no remap needed; return scan as-is.
		// Update the scan's schema to match parent-ordered schema (same
		// content, different SchemaColumn.SourceTableIdx encoding is fine).
		return childScan, nil
	}
	for _, v := range virtual {
		e, ok := CloneExprReplacingColumnRefs(v.Expr, func(c *ColumnRef) Expr { return targets[c.Index] })
		if !ok {
			return nil, &PlanError{Pos: pos, Code: "0A000", Message: fmt.Sprintf("cannot read generated column %q of the partition or child table %q through its parent", parent.Columns[v.Index].Name, child.Name)}
		}
		exprs[v.Index] = e
	}
	out := &Project{pos: pos, Child: childScan, Targets: targets, schema: outSchema}
	if len(exprs) > 0 {
		out.virtual = &virtualMember{parent: parent, alias: rv.Alias, renamed: len(rv.Columns) > 0}
		if out.virtual.alias == "" {
			out.virtual.alias = parent.Name
		}
		for i, e := range exprs {
			targets[i] = e
			out.virtual.at = append(out.virtual.at, i)
		}
		if st := planStateOf(cat); st != nil {
			st.virtualMembers = true
		}
	}
	return out, nil
}

// buildVirtualValues materialises a virtual table's current rows as
// a Values plan node. The catalog provides the rows as text; we wrap
// each cell in a planner.StringConst so downstream Filter/Project
// nodes can apply WHERE/SELECT predicates exactly as they do over a
// SeqScan.
// TypedVirtualCell returns a typed constant expression for a single virtual
// catalog-table cell. The catalog supplies virtual rows as text; wrapping
// every cell in a StringConst made integer-family and boolean columns compare
// and aggregate *lexicographically* rather than by value — e.g. the
// pg_backend_memory_contexts query `total_bytes >= free_bytes` evaluated
// "1048576" >= "524288" as text (false) instead of 1048576 >= 524288 (true,
// the sysviews-regress expectation). Integer-family and boolean column types
// are now parsed to IntegerConst / BooleanConst so downstream Filter and
// Aggregate nodes see the correct Datum kind. Any value that does not parse
// for its declared type falls back to StringConst, preserving prior behavior
// (and display is keyed on column type, so typed cells render identically).
//
// IMPORTANT: the executor's rematerialiseVirtualRows must call this same
// helper — the two paths are siblings and must stay in sync (a virtual row
// typed one way at plan time and another at Open would diverge silently).
func TypedVirtualCell(pos int, value, colType string) Expr {
	// An explicit NULL sentinel overrides all type-specific parsing: it lets a
	// VirtualRows builder emit SQL NULL for a column whose empty string is a
	// real non-NULL value (e.g. a `text` collicurules that must read NULL, not
	// ''). See catalog.VirtualNull.
	if value == catalog.VirtualNull {
		return &NullConst{pos: pos}
	}
	switch colType {
	case "int2", "int4", "int8", "integer", "bigint", "smallint",
		"oid", "xid", "cid", "regproc", "regprocedure":
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			return &IntegerConst{pos: pos, Value: n}
		}
	case "oidvector":
		// Sort numerically by first (or only) OID; display as text (like PG oidvector).
		// For single-element oidvectors, parse to IntegerConst for numeric sort.
		// Multi-element ("20 23") falls back to StringConst (text sort).
		parts := strings.Fields(value)
		if len(parts) == 1 {
			if n, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
				return &IntegerConst{pos: pos, Value: n}
			}
		}
	case "bool", "boolean":
		switch value {
		case "t", "true", "TRUE", "yes", "on", "1":
			return &BooleanConst{pos: pos, Value: true}
		case "f", "false", "FALSE", "no", "off", "0":
			return &BooleanConst{pos: pos, Value: false}
		}
	case "numeric", "decimal", "float4", "float8", "real", "double precision":
		// Return as NumericConst so numeric columns in virtual tables sort
		// numerically rather than lexicographically (e.g. pg_enum.enumsortorder).
		// M0097-enum-sort-numeric.
		if value != "" {
			return &NumericConst{pos: pos, Value: value}
		}
	case "text[]", "_text", "aclitem[]", "_aclitem", "oid[]", "_oid",
		"int2[]", "_int2", "int4[]", "_int4", "char[]", "_char",
		"name[]", "_name", "float4[]", "_float4", "anyarray":
		// Array-typed virtual-catalog columns. An empty cell denotes SQL NULL
		// (the PostgreSQL convention for an absent reloptions / relacl /
		// proconfig / … value), NOT an empty string. Routed through the
		// default StringConst branch a bare "" is parsed by the array
		// machinery as a single empty-string element ({""}), which made
		// pg_dump emit a spurious `WITH (""='')` clause for a table with no
		// reloptions (DU-002 slice 47: nonemptyReloptions saw strlen>2). A
		// non-empty value is the array text literal ("{a,b}") and passes
		// through verbatim.
		if value == "" {
			return &NullConst{pos: pos}
		}
		return &StringConst{pos: pos, Value: value}
	case "timestamptz", "timestamp with time zone":
		// A timestamptz catalog/statistics column (pg_stat_activity.backend_start,
		// stats_reset, …) is a timestamptz value, not text: `now() -
		// backend_start` is an interval and the output follows the session's
		// TimeZone. The cell is timestamptz_in's input text, so the value is
		// that text cast to timestamptz. An empty cell is SQL NULL.
		// M0095-0004c3.
		if value == "" {
			return &NullConst{pos: pos}
		}
		return &CastExpr{pos: pos, Operand: &StringConst{pos: pos, Value: value}, TargetType: "timestamptz", SourceType: "text"}
	case "pg_lsn", "interval", "inet":
		if value == "" {
			return &NullConst{pos: pos}
		}
		return &CastExpr{pos: pos, Operand: &StringConst{pos: pos, Value: value}, TargetType: colType, SourceType: "text"}
	case "pg_node_tree":
		// Decompiled-expression catalog columns (relpartbound, pg_attrdef.adbin,
		// pg_constraint.conbin, pg_index.indexprs/indpred, …). PostgreSQL stores
		// SQL NULL when the expression is absent — e.g. relpartbound is NULL for a
		// non-partition (and for a partition detached via DETACH … CONCURRENTLY,
		// which is exactly what detach-partition-concurrently-1's s3i tests:
		// `relpartbound IS NULL` flips f→t once the detach finalizes). An empty
		// cell routed through the default StringConst branch yields a non-NULL
		// empty string, so `IS NULL` would wrongly read false. Design 0118-0059.
		if value == "" {
			return &NullConst{pos: pos}
		}
		return &StringConst{pos: pos, Value: value}
	}
	return &StringConst{pos: pos, Value: value}
}

func buildVirtualValues(pos int, tbl *catalog.Table, schema Schema) *Values {
	n := 0
	if tbl.VirtualRows != nil {
		n = len(tbl.VirtualRows())
	}
	// VirtualSource is preserved so the executor re-materialises the
	// rows at run time (the plan cache may otherwise serve a stale
	// snapshot — see M0094-0005); the plan keeps only their count.
	return &Values{pos: pos, schema: schema, VirtualSource: tbl, VirtualRowCount: n}
}

// planStandaloneValuesSelect plans a standalone `VALUES (r1), (r2), ...` statement.
// Columns are named "column1", "column2", ... (PostgreSQL convention). Types
// are inferred from the first row's expressions. ORDER BY / LIMIT are applied
// inline. M0097-0049.
func planStandaloneValuesSelect(s *parser.SelectStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	rows := s.ValuesRows
	if len(rows) == 0 {
		return nil, &PlanError{Pos: s.Pos(), Code: "42601", Message: "VALUES must have at least one row"}
	}
	nCols := len(rows[0])
	// EX3-03 cut 1 (F5 audit): a scalar subquery inside VALUES prices under
	// the statement's settings — stamp ps, not the zero value.
	innerCtx := &resolveContext{cat: cat, settings: ps, parent: planParentOf(cat)}
	// A-01(ii) cut 2: VALUES cells may hang scalar subqueries, which
	// allocate from the statement scope (F6 consumes one RTID for the
	// VALUES RTE itself at the planScanRangeVar/statement level).
	innerCtx.rtScope = scope
	planRows := make([][]Expr, len(rows))
	for i, row := range rows {
		if len(row) != nCols {
			return nil, &PlanError{Pos: s.Pos(), Code: "42601",
				Message: fmt.Sprintf("VALUES row %d has wrong number of columns: expected %d, got %d", i+1, nCols, len(row))}
		}
		planRow := make([]Expr, nCols)
		for j, e := range row {
			r, err := resolveExpr(e, innerCtx)
			if err != nil {
				return nil, err
			}
			planRow[j] = r
		}
		planRows[i] = planRow
	}
	// Infer column types by unifying across all rows (not just the first).
	// This handles e.g. VALUES (1,2), (3,8), (7,77.7) where col2 must be numeric.
	schema := make(Schema, nCols)
	for i := 0; i < nCols; i++ {
		name := fmt.Sprintf("column%d", i+1)
		if err := castValuesColumn(cat, planRows, i); err != nil {
			return nil, err
		}
		typ := resolveValuesColumnType(planRows, i)
		typ, err := coerceValuesColumn(planRows, i, typ)
		if err != nil {
			return nil, err
		}
		schema[i] = SchemaColumn{Name: name, Type: typ}
	}
	var node Node = &Values{pos: s.Pos(), Rows: planRows, schema: schema}

	// Apply ORDER BY if present (e.g. VALUES (3),(1) ORDER BY 1).
	item := &catalog.Table{Name: "*VALUES*"}
	for _, c := range schema {
		item.Columns = append(item.Columns, catalog.Column{Name: c.Name, Type: c.Type})
	}
	sortCtx := newResolveContext([]rangeBinding{{table: item, alias: item.Name}}, schema, ps)
	sortCtx.cat = cat
	sortCtx.parent = innerCtx.parent
	// A-01(ii) cut 2: keep the statement scope (see innerCtx above).
	sortCtx.rtScope = scope
	keys := make([]SortKey, 0, len(s.OrderBy))
	if len(s.OrderBy) > 0 {
		for _, sb := range s.OrderBy {
			e, err := findOutputColumn(sb.Expr, "ORDER BY", schema)
			if err != nil {
				return nil, err
			}
			if e == nil {
				if e, err = resolveExpr(sb.Expr, sortCtx); err != nil {
					return nil, err
				}
			}
			k, err := sortKey(cat, sb, e)
			if err != nil {
				return nil, err
			}
			keys = append(keys, k)
		}
		node = &Sort{pos: s.Pos(), Child: node, Keys: keys}
	}

	// Apply LIMIT / OFFSET if present.
	if s.Limit != nil || s.Offset != nil {
		var lim, off Expr
		if s.Limit != nil {
			e, err := resolveLimitCount(s, sortCtx, cat)
			if err != nil {
				return nil, err
			}
			lim = e
		}
		if s.Offset != nil {
			e, err := resolveLimit(s.Offset, sortCtx, cat, "OFFSET")
			if err != nil {
				return nil, err
			}
			off = e
		}
		if limitNeeded(lim, off) {
			l := &Limit{pos: s.Pos(), Child: node, Limit: lim, Offset: off, WithTies: s.WithTies}
			if s.WithTies {
				for _, k := range keys {
					l.TiesKeys = append(l.TiesKeys, k.Expr)
				}
			}
			node = l
		}
	}
	return node, nil
}

// checkVarFree is checkExprIsVarFree: r reads no column of its query level.
func checkVarFree(r Expr, clause string) error {
	pos := -1
	WalkExprTree(r, func(sub Expr) {
		if c, ok := sub.(*ColumnRef); ok && pos < 0 {
			pos = c.Pos()
		}
	})
	exprsHaveEscapingOuterRef(0, func(o *OuterColumnRef, depth int) bool {
		if o.Level == depth && pos < 0 {
			pos = o.Pos()
		}
		return pos >= 0
	}, r)
	if pos >= 0 {
		return &PlanError{Pos: pos, Code: "42P10", Message: "argument of " + clause + " must not contain variables"}
	}
	return nil
}

// resolveLimitCount resolves the LIMIT or FETCH count of s.
func resolveLimitCount(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) (Expr, error) {
	if _, null := s.Limit.(*parser.NullConst); null && s.WithTies {
		return nil, &PlanError{Pos: -1, Code: "2201W", Message: "row count cannot be null in FETCH FIRST ... WITH TIES clause"}
	}
	return resolveLimit(s.Limit, ctx, cat, "LIMIT")
}

// resolveLimit is transformLimitClause (parse_clause.c): the value is a bigint,
// without columns of this query level.
func resolveLimit(e parser.Expr, ctx *resolveContext, cat catalog.Catalog, clause string) (Expr, error) {
	if ctx.cat == nil { // above an aggregate or a window function
		c := *ctx
		c.cat = cat
		ctx = &c
	}
	r, err := resolveExpr(e, ctx)
	if err != nil {
		return nil, err
	}
	if err := checkVarFree(r, clause); err != nil {
		return nil, err
	}
	switch commonTypeCanonical(exprType(r).Name) {
	case "numeric", "float4", "float8":
		return &CastExpr{pos: r.Pos(), Operand: r, TargetType: "int8", SourceType: exprType(r).Name}, nil
	}
	if c, ok := r.(*StringConst); ok {
		return &CastExpr{pos: r.Pos(), Operand: c, TargetType: "int8", SourceType: UnknownTypeName}, nil
	}
	return foldValue(r, ctx.cat)
}

// planValuesSubquery plans a `(VALUES (r1), (r2), ...) AS alias (col1, col2)`
// subquery in the FROM clause. The column names come from the alias column list
// or from synthetic names like "column1", "column2". M0097-0003.
//
// lateralCtx provides outer-scope bindings for LATERAL contexts. When
// non-nil, qualified star expressions like `n.*` are expanded to the columns
// of the named table binding (may be 0 columns for a table with no columns).
// M0097-0020.
func planValuesSubquery(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, rangeBinding, error) {
	rows := rv.Subquery.ValuesRows
	if len(rows) == 0 {
		return nil, rangeBinding{}, &PlanError{Pos: rv.Pos(), Code: "0A000", Message: "VALUES must have at least one row"}
	}
	// EX3-03 cut 1 (F5 audit): cat is set so scalar subqueries inside VALUES
	// can be planned (M0097-0020) — those price under ps, not zero.
	ctx := &resolveContext{cat: cat, settings: ps}
	if lateralCtx != nil {
		ctx.parent = lateralCtx
	} else {
		// M0146-0015h: same wiring as planSubqueryRangeVar's nil arm —
		// non-LATERAL closes same-level siblings, not outer levels.
		ctx.parent = planParentOf(cat)
	}
	// A-01(ii) cut 2: VALUES cells may hang scalar subqueries (F6 records
	// the RTE consumption at the planScanRangeVar level); they allocate
	// from the explicit scope, falling back to the lateral chain.
	ctx.rtScope = scope
	if ctx.rtScope == nil {
		ctx.rtScope = rtableScopeFrom(lateralCtx)
	}

	// Expand any star expressions in the first row to determine nCols.
	// `tbl.*` in a LATERAL VALUES expands to all columns of tbl. M0097-0020.
	expandRow := func(row []parser.Expr) ([]parser.Expr, error) {
		var out []parser.Expr
		for _, e := range row {
			star, ok := e.(*parser.StarExpr)
			if !ok || star.Table == "" || lateralCtx == nil {
				out = append(out, e)
				continue
			}
			// Qualified star: expand to columns of the named table.
			expanded := false
			for _, b := range lateralCtx.bindings {
				tname := b.alias
				if tname == "" {
					tname = b.table.Name
				}
				if star.Table != tname {
					continue
				}
				for _, c := range b.table.Columns {
					out = append(out, &parser.ColumnRef{Column: c.Name})
				}
				expanded = true
				break
			}
			if !expanded {
				out = append(out, e) // leave as-is; will error later
			}
		}
		return out, nil
	}

	expandedFirst, err := expandRow(rows[0])
	if err != nil {
		return nil, rangeBinding{}, err
	}
	nCols := len(expandedFirst)

	planRows := make([][]Expr, len(rows))
	for i, row := range rows {
		expanded, err := expandRow(row)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		if len(expanded) != nCols {
			return nil, rangeBinding{}, &PlanError{Pos: rv.Pos(), Code: "42601",
				Message: fmt.Sprintf("VALUES row %d has wrong number of columns: expected %d, got %d", i+1, nCols, len(expanded))}
		}
		planRow := make([]Expr, nCols)
		for j, e := range expanded {
			r, err := resolveExpr(e, ctx)
			if err != nil {
				return nil, rangeBinding{}, err
			}
			planRow[j] = r
		}
		planRows[i] = planRow
	}
	// Build schema: use column alias list or synthetic names.
	cols := make([]catalog.Column, nCols)
	schema := make(Schema, nCols)
	for i := 0; i < nCols; i++ {
		var name string
		if i < len(rv.Columns) && rv.Columns[i] != "" {
			name = rv.Columns[i]
		} else {
			name = fmt.Sprintf("column%d", i+1)
		}
		// Type: select_common_type over every row, not just the first —
		// `(VALUES ('2015-01-02'), ('2015-04-01'::date))` must resolve to date
		// whichever row carries the cast. M0134-0156.
		if err := castValuesColumn(cat, planRows, i); err != nil {
			return nil, rangeBinding{}, err
		}
		typ := resolveValuesColumnType(planRows, i)
		typ, err := coerceValuesColumn(planRows, i, typ)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		cols[i] = catalog.Column{Name: name, Type: typ}
		schema[i] = SchemaColumn{Name: name, Type: typ}
	}
	tbl := &catalog.Table{Name: rv.Alias, Columns: cols}
	node := &Values{pos: rv.Pos(), Rows: planRows, schema: schema}
	b := rangeBinding{table: tbl, alias: rv.Alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planSubqueryRangeVar plans a `(SELECT …) AS alias` derived
// table. The inner SELECT is planned with the same catalog so
// nested derived tables / view refs / subqueries work; the
// resulting plan node's Output() schema becomes the binding's
// columns. Names come from the subquery's target-list aliases
// or v0's deriveTargetName fallback (mirrors the analyzer's
// synthesizeSubqueryTable). The synthetic *catalog.Table is
// never registered in the catalog — it lives only to satisfy
// the rangeBinding contract that downstream column resolution
// uses.
//
// ps is the outer statement's PlannerSettings (B-12d): forwarded
// untouched to planSelectWithParent so the inner join search prices
// under the session's settings, never the hard-wired defaults.
// Never parent.settings / lateralCtx.settings — see
// planSelectWithParent's wrong-scope note.
// subqueryHasNoPartialPaths reports a FROM subquery whose final rel PG gives
// no partial paths: one with ORDER BY, or with a LIMIT or OFFSET that
// limit_needed counts. P0-E27.
func subqueryHasNoPartialPaths(sel *parser.SelectStmt) bool {
	if sel == nil {
		return false
	}
	return len(sel.OrderBy) > 0 || parserLimitNeeded(sel.Limit, sel.Offset)
}

// parserLimitNeeded is limitNeeded on the parser's LIMIT / OFFSET: LIMIT
// NULL (LIMIT ALL) and OFFSET 0 / NULL, through casts, plan no Limit.
func parserLimitNeeded(lim, off parser.Expr) bool {
	unwrap := func(e parser.Expr) parser.Expr {
		for {
			c, ok := e.(*parser.CastExpr)
			if !ok {
				return e
			}
			e = c.Operand
		}
	}
	if lim != nil {
		if _, isNull := unwrap(lim).(*parser.NullConst); !isNull {
			return true
		}
	}
	if off != nil {
		v := unwrap(off)
		if _, isNull := v.(*parser.NullConst); !isNull {
			if c, isInt := v.(*parser.IntegerConst); !isInt || c.Value != 0 {
				return true
			}
		}
	}
	return false
}

func planSubqueryRangeVar(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, rangeBinding, error) {
	node, b, err := planSubqueryItem(rv, cat, sourceIdx, lateralCtx, ps, scope)
	if err == nil {
		b.checked = checksOf(rv, b, node, cat, ps)
	}
	return node, b, err
}

func planSubqueryItem(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, rangeBinding, error) {
	// M0146-0015i: PG limits sibling FROM-item visibility to explicitly
	// LATERAL items (and implicitly-lateral table functions); a non-LATERAL
	// derived table or VALUES reached past earlier comma items gets a
	// sibling-bearing lateralCtx anyway because the FROM planner builds it
	// unconditionally for SRF/table-function arguments. Strip the bindings
	// here so sibling names stop resolving (42P01, matching PG), while the
	// context still costs one outer level — a comma-item join flips
	// Join.Lateral on a resolved OuterColumnRef and openLateral pushes the
	// left row, so the single parent hop keeps OuterColumnRef.Level
	// consistent with the executor's OuterRows stack. For a join right side
	// the incoming ctx is already the binding-free marker M0146-0015h
	// built, so the strip is a no-op there.
	if !rv.MayBeLateral() && lateralCtx != nil {
		stripped := *lateralCtx
		stripped.bindings = nil
		stripped.schema = nil
		stripped.table = nil
		stripped.alias = ""
		stripped.lateralSibling = false
		stripped.joinlist = nil
		if stripped.parent == nil {
			stripped.parent = planParentOf(cat)
		}
		lateralCtx = &stripped
	}
	// Handle bare VALUES(...) subquery: `FROM (VALUES (r1), (r2)) AS t(c1, c2)`.
	// M0097-0003. Pass lateralCtx so qualified star (n.*) can be expanded. M0097-0020.
	if v := rv.Subquery; len(v.ValuesRows) > 0 && len(v.OrderBy) == 0 && v.Limit == nil && v.Offset == nil {
		return planValuesSubquery(rv, cat, sourceIdx, lateralCtx, ps, scope)
	}
	// LATERAL subquery: use planSelectWithParent so the inner SELECT can
	// resolve correlated references to outer-scope columns. M0097-0064.
	// buildAnalyzerOuterScope checks ctx.cat != nil; copy lateralCtx with
	// cat set so the analyzer outer-scope chain is built correctly.
	var inner Node
	var err error
	// M0145-0004: `is_simple_union_all` (prepjointree.c:2214) on the
	// subquery's chain — jointree arm and non-LATERAL only, matching the
	// binding mark and the member-search flag below. A LATERAL union's
	// members may cross-reference earlier FROM items; PG propagates
	// rte->lateral to them, which this slice does not express.
	// lateralCtx is also supplied to a non-LATERAL FROM item merely so its
	// table-function arguments could resolve earlier siblings. It is not the
	// SQL LATERAL property: only RangeVar.Lateral makes the UNION member
	// potentially parameterised and therefore ineligible for this one-shot
	// appendrel path.
	appendrelSubquery := !rv.Lateral &&
		subqueryChainIsSimpleUnionAll(rv.Subquery)
	// M0146-0093: the member wrappers' mark, on both arms below.
	ps.appendrelLabel = appendrelSubquery
	if scope != nil {
		ps.subquery = &subqueryUse{&rv, scope.ctidStmt}
	}
	st := mustPlanState(cat)
	st.passMarks = (len(st.lock.clauses) > 0 || st.lock.marks) && (rv.InParentheses() || isSimpleSubquery(rv.Subquery))
	if rv.GroupedJoinUnaliased {
		st.passLock, st.passGroup = st.lock.inherited, st.lock.clauses
		st.passLock.marked = true
	} else {
		st.passLock, st.passGroup = st.lock.passTo(rv.Alias), nil
		st.passLock.marked = false
		if rv.InParentheses() {
			// An alias does not hide the tables of the join from OF.
			rv.Subquery = withClausesOf(rv.Subquery, st.lock.clauses)
		}
	}
	if lateralCtx != nil {
		latCtxWithCat := *lateralCtx
		latCtxWithCat.cat = cat
		// Chain to the current planParent so that outer-query columns
		// (e.g. `s` from the main SELECT) remain visible inside nested
		// derived-table subqueries. Without this, a correlated reference
		// in an OFFSET/LIMIT/WHERE inside a derived table two levels deep
		// fails with "column does not exist".
		// Mark as lateralSibling so resolveColumnRef does NOT increment
		// the outer-ref level when crossing this context — it represents
		// the same correlated-subquery boundary as planParent, not a new
		// one. This keeps OuterColumnRef.Level consistent with the
		// executor's OuterRows stack depth. M0097-0065.
		if latCtxWithCat.parent == nil {
			latCtxWithCat.parent = planParentOf(cat)
			// Do NOT set lateralSibling=true: openLateral() pushes the left-side
			// row onto ctx.OuterRows per right-side re-evaluation, so the lateral
			// boundary introduces a new OuterRows depth level at runtime. Leaving
			// lateralSibling false makes level increments agree with the executor's
			// stack depth, so OuterColumnRef.Level correctly addresses ctx.OuterRows.
			// This fixes OFFSET/LIMIT expressions that reference outer variables
			// inside lateral subqueries nested within scalar subqueries. M0097-0065.
		}
		// A-01(ii) cut 2: the struct copy above carries lateralCtx.rtScope
		// when set; stamp explicitly so the inner statement allocates from
		// this statement even when the lateral context predates threading.
		// The scope also travels as planSelectWithParent's explicit param
		// (F1: threaded, never created).
		latCtxWithCat.rtScope = scope
		inner, err = planSelectWithParent(rv.Subquery, cat, &latCtxWithCat, ps, scope)
	} else {
		// Non-correlated derived table. Plan via planSelectWithParent
		// (nil outer scope) rather than Plan(): the outer statement's
		// Plan() already analyzed the whole tree — including this
		// subquery — under the correct scope (with the WITH-list CTE
		// names visible). Calling Plan() here would re-run the analyzer
		// on the subquery STANDALONE, which cannot see the enclosing
		// WITH scope and rejects a FROM-clause CTE reference with
		// "relation \"x\" does not exist" (e.g.
		//   WITH x(a) AS (SELECT 1) SELECT a FROM (SELECT a FROM x) s).
		// planSelectWithParent skips the analyzer re-pass and inherits
		// the package-level planCTEs map so the CTE substitutes in.
		// Mirrors the lateral branch above. M0110-0003 AC-002 gap #4.
		// A-01(ii) cut 2: the inner statement shares this statement's
		// scope (F1: threaded, never created), so its scans cannot
		// collide with the outer level's.
		// B-12d: and this statement's settings (ps), so the inner
		// join search prices under the session's GUCs.
		//
		// M0145-0004: an admissible UNION ALL subquery's member scopes
		// plan through the join search — the appendrel's members need
		// searched rels (and their PartialPathlists) for the leaf's
		// Parallel Append candidate to exist at all. Set only on the
		// jointree arm and only for a simple UNION ALL chain; the flag
		// is consumed and cleared inside each member scope, so nothing
		// deeper inherits it (plannersettings.go).
		ps.appendrelMember = appendrelSubquery
		// M0146-0015h: non-LATERAL hides same-level FROM siblings, not
		// outer query levels — PG links the parent ParseState for every
		// subquery-in-FROM regardless of rte->lateral, so a correlated
		// ref inside the derived body (WHERE/ON/targets) must reach the
		// enclosing scope. planParent is that enclosing statement's ctx;
		// its bindings never include this statement's own FROM items, so
		// sibling visibility stays closed while level-1 outer refs land
		// on the pushed subplan-boundary row (no openLateral hop exists
		// on this arm).
		inner, err = planSelectWithParent(rv.Subquery, cat, planParentOf(cat), ps, scope)
	}
	if err != nil {
		return nil, rangeBinding{}, err
	}
	// M0097-0058: remap ColumnRef indices in all Project nodes within the
	// subquery plan to use position-based indices (0..N-1) relative to each
	// Project's own child output.  This normalises away any column-index
	// corruption from outer resolve-context leakage during sub-SELECT
	// planning — without this, a non-lateral subquery's Project may
	// reference columns by their global FROM-clause index (e.g. 57)
	// instead of by the subquery's own output index (e.g. 0), causing an
	// index-out-of-bounds crash at execution time.
	inner = remapSubqueryColumnRefs(inner)
	innerSchema := inner.Output()
	// Use the inner plan's output schema as the source of truth for the
	// derived table's columns: it already accounts for star-expansion
	// (e.g. an inner `SELECT __irs_0.*` over a FROM-clause SRF expands
	// into one schema entry per SRF return column), which a target-list
	// walk would miss because the target list still holds the single
	// StarExpr. M0103-0008 (IndirectionStar derived-subquery propagation).
	// Explicit column-alias list (SELECT …) AS t (c1, c2) overrides the
	// inner schema's names.
	cols := make([]catalog.Column, 0, len(innerSchema))
	schema := make(Schema, 0, len(innerSchema))
	for i, sc := range innerSchema {
		name := sc.Name
		if i < len(rv.Columns) && rv.Columns[i] != "" {
			name = rv.Columns[i]
		}
		if name == "" {
			name = fmt.Sprintf("?column?%d", i+1)
		}
		cols = append(cols, catalog.Column{Name: name, Type: sc.Type})
		// Subquery columns are derived (an inner SELECT's
		// computed targets); they have no base-table identity at
		// the outer scope. The binding's sourceIdx still gets the
		// caller's monotonic value so qualified `sub.col`
		// references can be disambiguated against sibling
		// bindings, but the columns themselves stay at 0
		// (Go zero-value = unknown).
		schema = append(schema, SchemaColumn{Name: name, Type: sc.Type})
	}
	if scope != nil {
		inner = removeUnusedOutputs(inner, outputNames(schema), &rv, scope.ctidStmt, cat)
	}
	tbl := &catalog.Table{Name: rv.Alias, Columns: cols}
	b := rangeBinding{table: tbl, alias: rv.Alias, offset: 0, sourceIdx: sourceIdx}
	// M0145-0004: mark the appendrel candidate — the admissibility
	// computed above (jointree arm, non-LATERAL, simple UNION ALL
	// chain). addAppendRelPartialPaths reads it via
	// baseRelInfo.appendrel to hoist the leaf's Parallel Append
	// candidate onto the search leaf rel; the flag is unset on the
	// legacy arm, so off-knob behaviour is unchanged by construction.
	b.appendrel = appendrelSubquery
	// M0146-0005w: a subquery PG's is_simple_subquery could not pull up
	// stays an RTE_SUBQUERY and renders `Subquery Scan on <alias>`. The
	// appendrel candidate is the one set-op shape that IS pulled up
	// (is_simple_union_all), so it keeps its inline path; every other
	// non-simple leaf gets the labelling wrapper.
	if appendrelSubquery {
		// M0146-0093: the member wrappers name their columns through the
		// appendrel's binding.
		recordAppendRelBinding(inner, sourceIdx, schema)
		if out := inner.Output(); !sameNames(out, schema) {
			base := *tbl
			base.Columns = slices.Clone(cols)
			for i := range out {
				base.Columns[i].Name = out[i].Name
			}
			b.base = &base
		}
	}
	// P0-E27: a subquery with ORDER BY / LIMIT / OFFSET exposes no partial
	// paths; its top node walls off every parallel split above it.
	if !appendrelSubquery && subqueryHasNoPartialPaths(rv.Subquery) {
		markPartialWall(inner)
	}
	needsScan := !appendrelSubquery && derivedSubqueryNeedsScan(rv.Subquery, inner)
	if needsScan || appendrelSubquery {
		markForeignOutputsOf(inner, rv.Subquery, sourceIdx, cmp.Or(rv.Alias, rv.Name), schema, cat)
	}
	if needsScan {
		inner = &SubqueryScan{pos: rv.Pos(), Alias: rv.Alias, Child: inner, schema: schema, src: sourceIdx,
			resjunk: selectHasResjunk(rv.Subquery)}
		if partialWallAt(inner.(*SubqueryScan).Child) {
			markPartialWall(inner)
		}
	} else if p, ok := inner.(*Project); ok {
		// M0146-0029: the columns of a derived leaf "stay at 0" (above) —
		// but an UNLABELLED leaf publishes its root's own schema, whose
		// SourceTableIdx values are the INNER scope's numbering (restarted
		// at 1 per query level). An outer reference to `ss1.x` carries the
		// OUTER binding's id, which can equal an inner id of a sibling
		// leg's column of the same name, so a lookup by (Name,
		// SourceTableIdx) finds the wrong leg. Publish the root's columns at 0, as the labelled
		// form already does, so resolution falls back to names and abstains
		// on a genuine ambiguity. A copy, because the planned root can be
		// shared.
		inner = projectWithSchema(p, schema)
		if !appendrelSubquery {
			markForeignLeavesOf(p, rv.Subquery, sourceIdx, cmp.Or(rv.Alias, rv.Name), schema, cat)
		}
	} else if !appendrelSubquery && !sameNames(inner.Output(), schema) {
		inner = &Project{pos: rv.Pos(), Child: inner, Targets: columnRefsOf(inner.Output()), schema: schema}
	}
	// Register the leaf subtree root whether or not it got the label —
	// the triviality pass needs every derived scope's boundary to bound
	// column-consumption per scope (setrefs.c trivial_subqueryscan).
	scope.recordDerivedSubtree(inner)
	if !rv.GroupedJoinUnaliased {
		inner = ownNullsOf(inner)
	}
	return inner, b, nil
}

// ownNullsOf sets OwnNulls on the select list of the derived table n where it can
// matter.
func ownNullsOf(n Node) Node {
	switch x := n.(type) {
	case *Project:
		if !slices.ContainsFunc(x.Targets, func(e Expr) bool {
			_, outer := e.(*OuterColumnRef)
			_, col := e.(*ColumnRef)
			return outer || col && hasOuterJoin(x.Child)
		}) {
			return n
		}
		c := *x
		c.OwnNulls = true
		return &c
	case *SubqueryScan:
		x.Child = ownNullsOf(x.Child)
	case *Sort:
		x.Child = ownNullsOf(x.Child)
	case *Limit:
		x.Child = ownNullsOf(x.Child)
	}
	return n
}

func hasOuterJoin(n Node) bool {
	if j, ok := n.(*Join); ok && (j.Type == JoinTypeLeft || j.Type == JoinTypeRight || j.Type == JoinTypeFull) {
		return true
	}
	return n != nil && slices.ContainsFunc(PlanChildren(n), hasOuterJoin)
}

// markNeverNull tells the relations that no outer join of items can replace by
// NULLs.
func markNeverNull(bindings []rangeBinding, items []parser.FromExpr) {
	nullable := map[string]bool{} // has the relations of items only
	add := func(names []string, is bool) {
		for _, n := range names {
			nullable[n] = nullable[n] || is
		}
	}
	var walk func(item parser.FromExpr)
	walk = func(item parser.FromExpr) {
		left := rangeVarNames(item.Base)
		add(left, false)
		if inner, ok := item.Base.GroupedJoin(); ok {
			walk(inner)
		}
		for _, j := range item.Joins {
			right := rangeVarNames(j.Right)
			add(right, j.Type != parser.JoinInner && j.Type != parser.JoinCross && j.Type != parser.JoinRight)
			add(left, j.Type == parser.JoinRight || j.Type == parser.JoinFull)
			if inner, ok := j.Right.GroupedJoin(); ok {
				walk(inner)
			}
			left = append(slices.Clip(left), right...)
		}
	}
	for _, item := range items {
		walk(item)
	}
	for i := range bindings {
		name := bindings[i].alias
		if name == "" && bindings[i].table != nil {
			name = bindings[i].table.Name
		}
		is, known := nullable[name]
		bindings[i].neverNull = known && !is
	}
}

// projectWithSchema is p, or a copy of it, with the names and sources of
// schema: what the outer query calls the columns, `AS t (c1, c2)` included, is
// what the re-resolvers by name look for.
func projectWithSchema(p *Project, schema Schema) Node {
	if slices.EqualFunc(p.schema, schema, func(a, b SchemaColumn) bool {
		return a.Name == b.Name && a.SourceTableIdx == b.SourceTableIdx
	}) {
		return p
	}
	c := *p
	c.schema = append(Schema(nil), p.schema...)
	for i := range c.schema {
		c.schema[i].Name, c.schema[i].SourceTableIdx = schema[i].Name, 0
	}
	return &c
}

func outputNames(s Schema) []string {
	out := make([]string, len(s))
	for i, c := range s {
		out[i] = c.Name
	}
	return out
}

func sameNames(a, b Schema) bool {
	return slices.EqualFunc(a, b, func(x, y SchemaColumn) bool { return x.Name == y.Name })
}

func columnRefsOf(s Schema) []Expr {
	out := make([]Expr, len(s))
	for i, c := range s {
		out[i] = &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	return out
}

// derivedSubqueryNeedsScan reports whether a FROM-clause subquery must keep
// a SubqueryScan leaf in the finished plan — the inverse of PG's
// is_simple_subquery (postgres/src/backend/optimizer/prep/prepjointree.c),
// which pulls a range-table subquery into an appendrel only for a bare
// SELECT. Every clause-level refusal there maps to a field here; the
// target-level properties (hasAggs, windowFuncs, hasTargetSRFs) are read
// off the PLANNED subtree's shape — Aggregate, WindowAgg and ProjectSet
// are the resolved form of the same properties, which also covers
// user-defined aggregates and SETOF routines no name list would catch.
// M0146-0005w.
func derivedSubqueryNeedsScan(s *parser.SelectStmt, inner Node) bool {
	if s == nil {
		return false
	}
	if s.SetOp != nil || s.SetOpOperand != nil ||
		len(s.GroupBy) > 0 || s.GroupingSets != nil || s.Having != nil ||
		len(s.OrderBy) > 0 || s.Distinct || len(s.DistinctOn) > 0 ||
		s.Limit != nil || s.Offset != nil || s.WithTies ||
		s.With != nil || len(s.Locking) > 0 {
		return true
	}
	return derivedSubqueryComputes(inner)
}

func derivedSubqueryComputes(inner Node) bool {
	return subqueryPlanContains(inner, func(n Node) bool {
		switch n.(type) {
		case *Aggregate, *WindowAgg, *ProjectSet:
			return true
		}
		return false
	})
}

// subqueryPlanContains reports whether the subtree rooted at n holds a
// node matching want. Children come from planChildNodes' reflection over
// exported Node fields, so the walk stays correct for node kinds it does
// not name. M0146-0005w.
//
// M0146-0097: the walk stays at the subquery's own query level, as
// is_simple_subquery's hasAggs / hasWindowFuncs / hasTargetSRFs do. A nested
// FROM subquery kept as a subquery (its SubqueryScan), a CTE body and a set
// operation's arms are levels of their own: an aggregate or window inside one
// of them does not make this subquery non-simple. (TPC-DS Q44's `asceding`
// selects * from a ranked derived table; PG pulls it up, and goopg wrapped it
// because the window sat one level down.)
func subqueryPlanContains(n Node, want func(Node) bool) bool {
	if n == nil {
		return false
	}
	if want(n) {
		return true
	}
	switch n.(type) {
	case *SubqueryScan, *CTEScan, *SetOp:
		return false
	}
	kids, ok := planChildNodes(n)
	if !ok {
		return false
	}
	for _, k := range kids {
		if subqueryPlanContains(k, want) {
			return true
		}
	}
	return false
}

// rewriteIndirectionStarTargets is a thin adapter that delegates to the
// parser-level rewrite helper. M0103-0008 probe-survival: the rewrite
// lives in the parser so every parsed SelectStmt (including nested
// subqueries) gets the rewrite, while the aggregate-arg rejection (which
// uses planner-side aggregate semantics) is surfaced here as a clean
// PlanError.
func rewriteIndirectionStarTargets(s *parser.SelectStmt) error {
	// Pass nil for onAggregate so aggregate-arg IndirectionStars stay in place;
	// planSelect detects and lowers them into ProjectSet (M0103-0008 final
	// sub-step). Non-aggregate IndirectionStars are still rewritten into
	// FROM-clause SRF references.
	return parser.RewriteIndirectionStarTargets(s, nil)
}

// projectSetCompositeSchema returns the expanded composite-row schema for a
// supported set-returning function. nil means the SRF cannot be lowered into
// ProjectSet from a `(srf(<agg>)).*` shape — currently only
// pg_get_publication_tables is supported, matching the libpqrcv
// fetch_table_list probe shape. M0103-0008.
func projectSetCompositeSchema(name string) Schema {
	switch name {
	case "pg_get_publication_tables":
		return Schema{
			SchemaColumn{Name: "pubid", Type: catalog.Type{Name: "oid"}},
			SchemaColumn{Name: "relid", Type: catalog.Type{Name: "oid"}},
			SchemaColumn{Name: "attrs", Type: catalog.Type{Name: "int2vector"}},
			SchemaColumn{Name: "qual", Type: catalog.Type{Name: "pg_node_tree"}},
		}
	}
	return nil
}

// builtinSRFRoutine is the synthetic routine a select-list call of a
// built-in table function runs through (UserSrfCol, Language "internal"),
// or nil when fc is not one or has an argument count pg_proc does not
// accept. Its return type is the single column's type, or record.
func builtinSRFRoutine(fc *parser.FuncCall) *catalog.Routine {
	if fc.Name.Schema != "" && fc.Name.Schema != "pg_catalog" {
		return nil
	}
	name := strings.ToLower(fc.Name.Name)
	spec, ok := builtinSRFSpecs[name]
	if !ok || len(fc.Args) < spec.minArgs || len(fc.Args) > spec.maxArgs {
		return nil
	}
	if name == "pg_ls_dir" && len(fc.Args) == 2 {
		return nil
	}
	cols, ok := catalog.LookupBuiltinSRFColumns(name)
	if !ok {
		return nil
	}
	ret := catalog.Type{Name: "record"}
	if len(cols.Types) == 1 {
		ret = catalog.Type{Name: cols.Types[0]}
	}
	return &catalog.Routine{Name: name, Language: "internal", ReturnsSet: true, ReturnType: ret}
}

// isNestedSRFName reports whether fname is a built-in set-returning function
// that buildSelectSrfProjectSet expands when it appears nested inside a larger
// SELECT-list target expression (e.g. `generate_series(1,n) % 4`,
// `unnest(a) + 1`); bare and FROM-clause SRFs keep their existing paths.
// M0118-0008, M0149-0001h1a78.
func isNestedSRFName(fname string) bool {
	return strings.EqualFold(fname, "generate_series") || strings.EqualFold(fname, "unnest") || strings.EqualFold(fname, "string_to_table")
}

// nestedSRFArityOK reports whether a nested SRF call has an arity the
// ProjectSet wrapper can expand: generate_series takes 2 to 4 arguments and a
// target-list unnest exactly one (the multi-array form is FROM-only).
func nestedSRFArityOK(fc *FuncCall) bool {
	switch {
	case strings.EqualFold(fc.Name, "unnest"):
		return len(fc.Args) == 1
	case strings.EqualFold(fc.Name, "string_to_table"):
		return len(fc.Args) == 2 || len(fc.Args) == 3
	case strings.EqualFold(fc.Name, "regexp_matches"):
		return len(fc.Args) == 2 || len(fc.Args) == 3
	case strings.EqualFold(fc.Name, "generate_series"):
		return len(fc.Args) >= 2 && len(fc.Args) <= 4
	}
	return true // a user SETOF routine, matched on its argument count
}

// foldPgTypeof replaces pg_typeof's argument with its type name. A
// set-returning call inside the argument still has to run, because it sets the
// number of rows, so the argument is kept as a second argument that the
// executor does not read; buildSelectSrfProjectSet finds the call there.
func foldPgTypeof(pos int, arg Expr) *FuncCall {
	typ := exprType(arg)
	if p, ok := arg.(*ParamRef); ok {
		typ = p.Type
	}
	args := []Expr{&StringConst{Value: pgTypeofDisplayName(typ)}}
	// A whole-row reference to a relation is of the relation's rowtype: the
	// argument carries the type OID itself (M0149-0001h1a36).
	if row, ok := arg.(*RowExpr); ok && row.RowTypeOID != 0 {
		args[0] = &IntegerConst{pos: pos, Value: int64(row.RowTypeOID)}
	} else if typ.RowTypeOID != 0 && !typ.IsArray {
		args[0] = &IntegerConst{pos: pos, Value: int64(typ.RowTypeOID)}
	}
	// A column declared over a domain is of the domain type, not its base
	// (the Var's vartype is the attribute's atttypid). M0149-0001h1a41.
	if oid := declaredDomainTypeOID(arg); oid != 0 {
		args[0] = &IntegerConst{pos: pos, Value: int64(oid)}
	}
	if findFirstNestedSRF(arg) != nil {
		args = append(args, arg)
	}
	return &FuncCall{pos: pos, Name: "pg_typeof", Args: args}
}

// findFirstNestedSRF returns the first set-returning FuncCall (DFS) inside a
// resolved SELECT-list target expression, or nil when none is present. It walks
// the same node kinds as replaceExprNode so the two stay in lockstep. M0118-0008.
func findFirstNestedSRF(e Expr) *FuncCall {
	return findFirstNestedSRFWith(e, func(fc *FuncCall) bool { return isNestedSRFName(fc.Name) })
}

// findFirstNestedSRFWith is findFirstNestedSRF with the set-returning test
// supplied by the caller, so buildSelectSrfProjectSet can also recognise
// regexp_matches and the catalog's SETOF routines. M0149-0001h1a78.
func findFirstNestedSRFWith(e Expr, isSRF func(*FuncCall) bool) *FuncCall {
	findFirstNestedSRF := func(e Expr) *FuncCall { return findFirstNestedSRFWith(e, isSRF) }
	switch x := e.(type) {
	case *FuncCall:
		if isSRF(x) {
			return x
		}
		for _, a := range x.Args {
			if f := findFirstNestedSRF(a); f != nil {
				return f
			}
		}
	case *BinaryOp:
		if f := findFirstNestedSRF(x.Left); f != nil {
			return f
		}
		return findFirstNestedSRF(x.Right)
	case *UnaryOp:
		return findFirstNestedSRF(x.Operand)
	case *CastExpr:
		return findFirstNestedSRF(x.Operand)
	case *CollateExpr:
		return findFirstNestedSRF(x.Operand)
	case *SortUsing:
		return findFirstNestedSRF(x.Operand)
	case *CaseExpr:
		if f := findFirstNestedSRF(x.Operand); f != nil {
			return f
		}
		for _, w := range x.Whens {
			if f := findFirstNestedSRF(w.When); f != nil {
				return f
			}
			if f := findFirstNestedSRF(w.Then); f != nil {
				return f
			}
		}
		return findFirstNestedSRF(x.Else)
	}
	return nil
}

// replaceExprNode returns a copy of e with the node target (matched by pointer
// identity) replaced by repl. Mirrors findFirstNestedSRF's node coverage and
// shiftColumnRefsBy's rebuild discipline. M0118-0008.
func replaceExprNode(e Expr, target Expr, repl Expr) Expr {
	if e == nil {
		return nil
	}
	if e == target {
		return repl
	}
	switch x := e.(type) {
	case *FuncCall:
		args := make([]Expr, len(x.Args))
		for i, a := range x.Args {
			args[i] = replaceExprNode(a, target, repl)
		}
		return x.withArgs(args)
	case *BinaryOp:
		return &BinaryOp{pos: x.Pos(), Op: x.Op, Left: replaceExprNode(x.Left, target, repl), Right: replaceExprNode(x.Right, target, repl), ResultType: x.ResultType}
	case *UnaryOp:
		return &UnaryOp{pos: x.Pos(), Op: x.Op, Operand: replaceExprNode(x.Operand, target, repl)}
	case *CastExpr:
		return x.withOperand(replaceExprNode(x.Operand, target, repl))
	case *CollateExpr:
		return &CollateExpr{pos: x.Pos(), Operand: replaceExprNode(x.Operand, target, repl), CollationName: x.CollationName}
	case *SortUsing:
		return x.withOperand(replaceExprNode(x.Operand, target, repl))
	case *CaseExpr:
		whens := make([]CaseWhen, len(x.Whens))
		for i, w := range x.Whens {
			whens[i] = CaseWhen{When: replaceExprNode(w.When, target, repl), Then: replaceExprNode(w.Then, target, repl)}
		}
		return &CaseExpr{pos: x.Pos(), Operand: replaceExprNode(x.Operand, target, repl), Whens: whens, Else: replaceExprNode(x.Else, target, repl), PlaceHolder: x.PlaceHolder}
	}
	return e
}

// buildSelectSrfProjectSet detects generate_series(...) and user-defined SETOF
// function calls in the SELECT target list and wraps the child node in a
// ProjectSet that expands the SRFs. Multiple SRF calls are "zipped" together
// (each step advances all SRFs in lockstep; NULL-pads the shorter ones).
// Non-SRF targets are evaluated once per child row and repeated for each step.
// Returns nil, nil when no SRF is present in the target list. M0097-0045/0020.
func buildSelectSrfProjectSet(s *parser.SelectStmt, child Node, ctx *resolveContext, agg *aggregateSurface, win *windowSurface) (*ProjectSet, error) {
	resolve := func(e parser.Expr) (Expr, error) { return resolveKey(e, ctx, agg, win) }
	type srfEntry struct {
		colIdx int
		pos    int
		args   []parser.Expr
	}
	type userSrfEntry struct {
		colIdx  int
		pos     int
		args    []Expr
		routine *catalog.Routine
	}
	type unnestEntry struct {
		colIdx   int
		arrExpr  parser.Expr
		castType string // element-level cast type (e.g. "int4"); empty = no cast. M0097-0035.
		funcName string // the SQL function the unnest stands in for (string_to_table); "" = unnest
	}
	type regexpMatchesEntry struct {
		colIdx      int
		stringExpr  parser.Expr
		patternExpr parser.Expr
		flagsExpr   parser.Expr // nil when not given
	}
	var srfs []srfEntry
	var unnests []unnestEntry
	var regexpMatchesEntries []regexpMatchesEntry
	var userSrfs []userSrfEntry
	for i, t := range s.Targets {
		// Unwrap a CastExpr to find the underlying SRF (e.g. unnest(...)::int). M0097-0035.
		targetExpr := t.Expr
		var srfCastType string
		if castExpr, isCast := targetExpr.(*parser.CastExpr); isCast {
			if _, isFc := castExpr.Operand.(*parser.FuncCall); isFc {
				targetExpr = castExpr.Operand
				srfCastType = castExpr.Type.Name
			}
		}
		fc, ok := targetExpr.(*parser.FuncCall)
		if !ok {
			continue
		}
		if strings.EqualFold(fc.Name.Name, "generate_series") {
			if len(fc.Args) < 2 || len(fc.Args) > 4 {
				return nil, &PlanError{Pos: fc.Pos(), Code: "42883",
					Message: "generate_series requires 2 to 4 arguments"}
			}
			e := srfEntry{colIdx: i, pos: fc.Pos(), args: fc.Args}
			srfs = append(srfs, e)
			continue
		}
		// string_to_table(s, d[, n]) in the target list is the unnest of
		// string_to_array(s, d[, n]): the same split_text rows
		// (text_to_table). M0149-0001h1a78f.
		if strings.EqualFold(fc.Name.Name, "string_to_table") && (len(fc.Args) == 2 || len(fc.Args) == 3) {
			unnests = append(unnests, unnestEntry{colIdx: i, arrExpr: &parser.FuncCall{Name: parser.ObjectName{Name: "string_to_array"}, Args: fc.Args}, castType: srfCastType, funcName: "string_to_table"})
			continue
		}
		// unnest(array) → one row per element. M0097-0106.
		// Also handles (unnest(array))::type for element-level casting. M0097-0035.
		if strings.EqualFold(fc.Name.Name, "unnest") {
			if len(fc.Args) != 1 {
				return nil, &PlanError{Pos: fc.Pos(), Code: "42883",
					Message: "unnest requires exactly 1 argument"}
			}
			unnests = append(unnests, unnestEntry{colIdx: i, arrExpr: fc.Args[0], castType: srfCastType})
			continue
		}
		// regexp_matches(string, pattern[, flags]) → setof text[], one row
		// per match with the 'g' flag (else at most one row). Target-list
		// only — the FROM-clause form is unwired. M0122-0002.
		if strings.EqualFold(fc.Name.Name, "regexp_matches") {
			if len(fc.Args) < 2 || len(fc.Args) > 3 {
				return nil, &PlanError{Pos: fc.Pos(), Code: "42883",
					Message: "regexp_matches requires 2 or 3 arguments"}
			}
			e := regexpMatchesEntry{colIdx: i, stringExpr: fc.Args[0], patternExpr: fc.Args[1]}
			if len(fc.Args) == 3 {
				e.flagsExpr = fc.Args[2]
			}
			regexpMatchesEntries = append(regexpMatchesEntries, e)
			continue
		}
		// A built-in table function planned as a BuiltinSRFScan in FROM
		// (pg_ls_dir, pg_stat_file, pg_logical_slot_*_changes) may also be
		// called in the select list: one row per result row, the value
		// itself for a SETOF scalar and the record for a multi-column
		// result, as ExecMakeFunctionResultSet does. M0149-0035a.
		if r := builtinSRFRoutine(fc); r != nil {
			args := make([]Expr, len(fc.Args))
			for j, a := range fc.Args {
				var err error
				if args[j], err = resolve(a); err != nil {
					return nil, err
				}
			}
			userSrfs = append(userSrfs, userSrfEntry{colIdx: i, pos: fc.Pos(), args: args, routine: r})
			continue
		}
		// Check if the function is a user-defined SETOF SQL function. M0097-0020.
		if ctx != nil {
			e, ok, err := resolveRoutineCall(ctx.cat, fc, resolve)
			if err != nil {
				return nil, err
			}
			if call, isCall := e.(*FuncCall); ok && isCall {
				if r := call.Routine(ctx.cat); r != nil && expandsAsUserSRF(r) {
					userSrfs = append(userSrfs, userSrfEntry{colIdx: i, pos: fc.Pos(), args: call.Args, routine: r})
				}
			}
		}
	}
	// Build per-column resolved expressions.
	srfColMap := make(map[int]bool, len(srfs)+len(unnests)+len(regexpMatchesEntries)+len(userSrfs))
	for _, e := range srfs {
		srfColMap[e.colIdx] = true
	}
	for _, e := range unnests {
		srfColMap[e.colIdx] = true
	}
	for _, e := range regexpMatchesEntries {
		srfColMap[e.colIdx] = true
	}
	for _, e := range userSrfs {
		srfColMap[e.colIdx] = true
	}

	// Detect a set-returning function nested inside a larger SELECT-list target
	// expression (e.g. `generate_series(1,n) % 4`). Such a target is not a bare
	// SRF FuncCall, so the loop above skipped it and the normal scalar path
	// would collapse the SRF to its start value — silently dropping rows
	// (M0118-0008). We resolve the target, locate the nested SRF, and rewrite it
	// into a wrapper expression that reads the SRF's expanded per-step value from
	// a temp eval-row slot.
	type nestedSRFSlot struct {
		srfNode *FuncCall        // the nested SRF call (resolved args reused verbatim)
		slotIdx int              // temp eval-row slot holding the raw per-step SRF value
		routine *catalog.Routine // the SETOF routine for a user function; nil for builtins
	}
	type wrappedSRF struct {
		expr  Expr            // wrapper expr (each SRF replaced by a ColumnRef temp slot)
		slots []nestedSRFSlot // every SRF the expression holds, zipped like bare ones
	}
	// nestedUserSRF is the SETOF sql/plpgsql routine a resolved call names, or
	// nil — the routines the bare-target scan above expands as UserSrfCols.
	nestedUserSRF := func(fc *FuncCall) *catalog.Routine {
		if ctx == nil {
			return nil
		}
		if r := fc.Routine(ctx.cat); r != nil && expandsAsUserSRF(r) {
			return r
		}
		return nil
	}
	childWidth := 0
	if child != nil {
		childWidth = len(child.Output())
	}
	wrapped := make(map[int]wrappedSRF)
	wrapSlot := 0
	for i, t := range s.Targets {
		if srfColMap[i] {
			continue
		}
		var resolved Expr
		var rerr error
		resolved, rerr = resolve(t.Expr)
		if rerr != nil {
			continue // let the normal target-resolution path report the error
		}
		// Replace every nested SRF, not only the first: PG's ProjectSet runs
		// all the SRFs of `unnest(a) * generate_series(1, 3)` in lockstep and
		// the Result above applies the operator (split_pathtarget_at_srfs).
		expr := resolved
		var slots []nestedSRFSlot
		for {
			srfNode := findFirstNestedSRFWith(expr, func(fc *FuncCall) bool {
				return isNestedSRFName(fc.Name) || strings.EqualFold(fc.Name, "regexp_matches") || nestedUserSRF(fc) != nil
			})
			if srfNode == nil {
				break
			}
			if !nestedSRFArityOK(srfNode) {
				slots = nil
				break
			}
			slotIdx := childWidth + wrapSlot + len(slots)
			repl := &ColumnRef{pos: srfNode.Pos(), Index: slotIdx, Name: strings.ToLower(srfNode.Name), Type: exprType(srfNode)}
			expr = replaceExprNode(expr, srfNode, repl)
			slots = append(slots, nestedSRFSlot{srfNode: srfNode, slotIdx: slotIdx, routine: nestedUserSRF(srfNode)})
		}
		if len(slots) == 0 {
			continue
		}
		wrapped[i] = wrappedSRF{expr: expr, slots: slots}
		wrapSlot += len(slots)
	}

	if len(srfs) == 0 && len(unnests) == 0 && len(regexpMatchesEntries) == 0 && len(userSrfs) == 0 && len(wrapped) == 0 {
		return nil, nil
	}

	schema := make(Schema, len(s.Targets))
	otherExprs := make([]Expr, len(s.Targets))
	for i, t := range s.Targets {
		alias := t.Alias
		if w, isWrapped := wrapped[i]; isWrapped {
			// Nested-SRF column: the output is the enclosing wrapper expression
			// (the raw SRF value lives in a temp eval-row slot). M0118-0008.
			// FigureColname over the SQL the user wrote: the resolved
			// target has lost the subscript's base call name.
			name := t.Alias
			if name == "" {
				name = parser.FigureIndexColname(t.Expr)
			}
			if name == "" {
				name = "?column?"
			}
			schema[i] = SchemaColumn{Name: name, Type: exprType(w.expr)}
			otherExprs[i] = nil // filled by the wrapper, not as a passthrough
			continue
		}
		if srfColMap[i] {
			// SRF column: determine output name and type.
			name := alias
			if name == "" {
				// Unwrap CastExpr for name: (unnest(...))::int → "unnest"
				nameExpr := t.Expr
				if ce, isCe := nameExpr.(*parser.CastExpr); isCe {
					nameExpr = ce.Operand
				}
				if fc, ok := nameExpr.(*parser.FuncCall); ok {
					name = strings.ToLower(fc.Name.Name)
				} else {
					name = "?column?"
				}
			}
			retType := catalog.Type{Name: "int8"} // generate_series default
			// Check if this is an unnest SRF and get its element type.
			for _, u := range unnests {
				if u.colIdx == i {
					// If there's an explicit cast, use that type.
					if u.castType != "" {
						retType = catalog.Type{Name: u.castType}
						break
					}
					// Infer element type from array arg type (strip ALL [] for 2D). M0097-0125.
					arrType := "text" // default
					// Unwrap CastExpr to get the inner FuncCall.
					innerExpr := t.Expr
					if ce, isCe := innerExpr.(*parser.CastExpr); isCe {
						innerExpr = ce.Operand
					}
					if fc2, ok := innerExpr.(*parser.FuncCall); ok && len(fc2.Args) == 1 {
						if resolved, err2 := resolve(fc2.Args[0]); err2 == nil {
							arrType = unnestElemType(resolved).Name
						}
					}
					retType = catalog.Type{Name: arrType}
					break
				}
			}
			// Check if this is a user SRF and get its return type.
			for _, u := range userSrfs {
				if u.colIdx == i {
					retType = catalog.Type{Name: typeNameWithArray(u.routine.ReturnType)}
					break
				}
			}
			// regexp_matches always returns text[]. M0122-0002.
			for _, rm := range regexpMatchesEntries {
				if rm.colIdx == i {
					retType = catalog.Type{Name: "text[]"}
					break
				}
			}
			schema[i] = SchemaColumn{Name: name, Type: retType}
			// otherExprs[i] stays nil — executor fills this from SRF
		} else {
			expr, err := resolve(t.Expr)
			if err != nil {
				return nil, err
			}
			name, ty := targetMeta(expr, t)
			schema[i] = SchemaColumn{Name: name, Type: ty}
			otherExprs[i] = expr
		}
	}

	// Resolve generate_series SRF args against ctx.
	srfCols := make([]SrfCol, len(srfs))
	for k, e := range srfs {
		args := make([]Expr, len(e.args))
		for j, a := range e.args {
			r, err := resolve(a)
			if err != nil {
				return nil, err
			}
			args[j] = r
		}
		if err := checkGenerateSeriesArgs(args, e.pos); err != nil {
			return nil, err
		}
		srfCols[k] = newGenerateSeriesCol(e.colIdx, args)
		schema[e.colIdx].Type = catalog.Type{Name: srfCols[k].Type}
	}

	// canonicalScalarTypeName folds a scalar type's spellings (int/integer/
	// int4, bigint/int8, …) to one name; other names are lower-cased as is.
	canonicalScalarTypeName := func(t string) string {
		switch t = strings.TrimSpace(t); t {
		case "int", "integer":
			return "int4"
		case "bigint":
			return "int8"
		case "smallint":
			return "int2"
		case "real":
			return "float4"
		case "double precision", "float":
			return "float8"
		case "boolean":
			return "bool"
		case "decimal":
			return "numeric"
		case "character varying":
			return "varchar"
		}
		return t
	}
	// Resolve unnest array args against ctx. M0097-0106.
	// When no explicit cast is given, infer the element type from the array type
	// so the executor produces correctly-typed elements (e.g. int4 not text). M0097-0035.
	unnestCols := make([]UnnestCol, len(unnests))
	for k, u := range unnests {
		arrResolved, err := resolve(u.arrExpr)
		if err != nil {
			return nil, err
		}
		castType := u.castType
		if castType == "" {
			castType = unnestElementCastType(typeNameWithArray(exprType(arrResolved)))
		}
		// M0148-0001i3: a cast the SQL wrote over the unnest that changes the
		// element type is an expression over the SRF, which PG evaluates in a
		// Result above the ProjectSet (split_pathtarget_at_srfs); the
		// inferred element type, or a cast to the element's own type (a
		// no-op coercion the parser drops), is not.
		explicitCast := false
		if u.castType != "" {
			elem := exprType(arrResolved).Name
			for strings.HasSuffix(elem, "[]") {
				elem = elem[:len(elem)-2]
			}
			explicitCast = canonicalScalarTypeName(u.castType) != canonicalScalarTypeName(elem)
		}
		unnestCols[k] = UnnestCol{ColIdx: u.colIdx, ArrExpr: arrResolved, CastType: castType, ExplicitCast: explicitCast, FuncName: u.funcName}
	}

	// Resolve regexp_matches args against ctx. M0122-0002.
	regexpMatchesCols := make([]RegexpMatchesCol, len(regexpMatchesEntries))
	for k, e := range regexpMatchesEntries {
		strResolved, err := resolve(e.stringExpr)
		if err != nil {
			return nil, err
		}
		patResolved, err := resolve(e.patternExpr)
		if err != nil {
			return nil, err
		}
		var flagsResolved Expr
		if e.flagsExpr != nil {
			flagsResolved, err = resolve(e.flagsExpr)
			if err != nil {
				return nil, err
			}
		}
		regexpMatchesCols[k] = RegexpMatchesCol{ColIdx: e.colIdx, StringExpr: strResolved, PatternExpr: patResolved, FlagsExpr: flagsResolved}
	}

	// Resolve user SETOF function args against ctx. M0097-0020.
	userSrfCols := make([]UserSrfCol, len(userSrfs))
	for k, u := range userSrfs {
		userSrfCols[k] = UserSrfCol{ColIdx: u.colIdx, FuncPos: u.pos, Args: u.args, Routine: u.routine}
	}

	// Nested-SRF wrappers: each expands a generate_series into its temp slot
	// (Wrapped: true → executor writes the raw value to the eval row, not the
	// output row) and applies the enclosing scalar expression. M0118-0008.
	wrappers := make([]SrfWrapper, 0, len(wrapped))
	for i, w := range wrapped {
		for _, sl := range w.slots {
			if sl.routine != nil {
				userSrfCols = append(userSrfCols, UserSrfCol{ColIdx: sl.slotIdx, FuncPos: sl.srfNode.Pos(), Args: sl.srfNode.Args, Routine: sl.routine, Wrapped: true})
				continue
			}
			if strings.EqualFold(sl.srfNode.Name, "regexp_matches") {
				rc := RegexpMatchesCol{ColIdx: sl.slotIdx, StringExpr: sl.srfNode.Args[0], PatternExpr: sl.srfNode.Args[1], Wrapped: true}
				if len(sl.srfNode.Args) == 3 {
					rc.FlagsExpr = sl.srfNode.Args[2]
				}
				regexpMatchesCols = append(regexpMatchesCols, rc)
				continue
			}
			if strings.EqualFold(sl.srfNode.Name, "string_to_table") {
				arr := &FuncCall{Name: "string_to_array", Args: sl.srfNode.Args}
				unnestCols = append(unnestCols, UnnestCol{ColIdx: sl.slotIdx, ArrExpr: arr, Wrapped: true, FuncName: "string_to_table"})
				continue
			}
			if strings.EqualFold(sl.srfNode.Name, "unnest") {
				arr := sl.srfNode.Args[0]
				unnestCols = append(unnestCols, UnnestCol{ColIdx: sl.slotIdx, ArrExpr: arr, CastType: unnestElementCastType(typeNameWithArray(exprType(arr))), Wrapped: true})
				continue
			}
			sc := newGenerateSeriesCol(sl.slotIdx, sl.srfNode.Args)
			sc.Wrapped = true
			srfCols = append(srfCols, sc)
		}
		wrappers = append(wrappers, SrfWrapper{OutCol: i, Expr: w.expr})
	}

	return &ProjectSet{
		pos:               s.Pos(),
		Child:             child,
		SrfCols:           srfCols,
		UnnestCols:        unnestCols,
		RegexpMatchesCols: regexpMatchesCols,
		UserSrfCols:       userSrfCols,
		OtherExprs:        otherExprs,
		schema:            schema,
		Wrappers:          wrappers,
		ChildWidth:        childWidth,
		EvalRowWidth:      childWidth + wrapSlot,
	}, nil
}

// arrayFuncType is the type of a function that returns an array like its argument.
func arrayFuncType(x *FuncCall) catalog.Type {
	for _, a := range x.Args {
		if t := exprType(a); t.IsArray || strings.HasSuffix(t.Name, "[]") {
			return t
		}
		if strings.HasSuffix(strings.ToLower(x.Name), "array_fill") {
			if t := exprType(a); t.Name != "" && t.Name != UnknownTypeName {
				return catalog.Type{Name: arrayNameOf(t)}
			}
		}
	}
	return catalog.Type{Name: "text"}
}

// unnestElemType is the type of the elements of an array, whatever its dimensions.
func unnestElemType(arr Expr) catalog.Type {
	at := typeNameWithArray(exprType(arr))
	base := at
	for strings.HasSuffix(base, "[]") {
		base = base[:len(base)-2]
	}
	if base == at || base == "" {
		return catalog.Type{Name: "text"}
	}
	return catalog.Type{Name: base}
}

// unnestElementCastType is the element-level cast a target-list unnest applies
// so the executor produces typed elements (int4, not text): the canonical
// scalar name of the array type's element, or "" when the type is not an
// array of one of those scalars. Strips every [] suffix, since unnest
// flattens all dimensions. M0097-0035, M0097-0125.
func unnestElementCastType(arrayType string) string {
	at := arrayType
	base := at
	for strings.HasSuffix(base, "[]") {
		base = base[:len(base)-2]
	}
	if base == at {
		return ""
	}
	switch base {
	case "int4", "int", "integer":
		return "int4"
	case "int8", "bigint":
		return "int8"
	case "int2", "smallint":
		return "int2"
	case "float4", "real":
		return "float4"
	case "float8", "double precision", "float":
		return "float8"
	case "bool", "boolean":
		return "bool"
	case "numeric", "decimal":
		return "numeric"
	}
	return ""
}

// exprOutputName returns a human-readable column name for an expression that
// has no explicit alias. Matches PostgreSQL's heuristic used in SELECT lists.
func exprOutputName(e parser.Expr) string {
	switch x := e.(type) {
	case *parser.ColumnRef:
		return x.Column
	case *parser.FuncCall:
		if x.Operator != nil {
			return "?column?"
		}
		return x.Name.Name
	case *parser.ArraySubqueryExpr:
		_ = x
		return "array"
	case *parser.ArraySubscriptExpr:
		if name := parser.FigureIndexColname(x); name != "" {
			return name
		}
	}
	return "?column?"
}

// wrapOrdinality wraps node and binding with an OrdinalityWrap plan node,
// appending a bigint ordinality column as the last column. The ordinality
// column name is taken from the last element of rv.Columns (if present) or
// defaults to "ordinality".
func wrapOrdinality(node Node, b rangeBinding, rv parser.RangeVar, sourceIdx int16) (Node, rangeBinding) {
	ordColName := "ordinality"
	// If column aliases were provided, the last one names the ordinality column.
	// The preceding ones were already applied when planning the child node. With
	// fewer aliases than the child has columns, the last is one of the child's.
	childSchema := node.Output()
	childCols := b.table.Columns
	if n := len(rv.Columns); n > len(childCols) {
		ordColName = rv.Columns[n-1]
	} else if n > 0 {
		childSchema, childCols = slices.Clone(childSchema), slices.Clone(childCols)
		childSchema[n-1].Name, childCols[n-1].Name = rv.Columns[n-1], rv.Columns[n-1]
	}
	ordCol := SchemaColumn{Name: ordColName, Type: catalog.Type{Name: "int8"}, SourceTableIdx: sourceIdx}
	newSchema := append(append(Schema(nil), childSchema...), ordCol)
	wrapped := &OrdinalityWrap{pos: node.Pos(), Child: node, OrdColName: ordColName, schema: newSchema}
	// Also extend the binding table columns
	newCols := append(append([]catalog.Column(nil), childCols...), catalog.Column{
		Name: ordColName, Type: catalog.Type{Name: "int8"}, Ordinal: len(childCols),
	})
	newTbl := &catalog.Table{Name: b.table.Name, Columns: newCols, Virtual: b.table.Virtual}
	return wrapped, rangeBinding{table: newTbl, alias: b.alias, offset: b.offset, sourceIdx: b.sourceIdx}
}

// userRoutineColumnSchema computes the FROM-clause column schema for a
// user-defined routine used as a table-function source, shared between the
// SETOF and non-SETOF (scalar) arms of planTableFuncRangeVar. PG treats
// naming/typing as shared machinery independent of proretset:
// postgres/src/backend/parser/parse_clause.c:463 transformRangeFunction
// builds funcnames/funcexprs/coldeflists for every function regardless of
// set-ness, resolving types via
// postgres/src/backend/utils/fmgr/funcapi.c:299/:410
// get_expr_result_type/get_func_result_type. Returns one catalog.Column per
// OUT parameter, or the composite return type's own columns, or a single
// scalar column named alias — with colAliases (from rv.Columns, minus a
// stripped WITH ORDINALITY tail) overriding names positionally. M0134-0015c.
func userRoutineColumnSchema(cat catalog.Catalog, r *catalog.Routine, alias string, colAliases []string) []catalog.Column {
	return catalog.RoutineResultColumns(cat, r, alias, colAliases)
}

// planTableFuncRangeVar plans a table-valued function in the FROM clause.
// Currently only generate_series(start, stop[, step]) and pg_input_error_info(value, type)
// are supported.
func planTableFuncRangeVar(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if userCasts(cat) != nil && len(tf.RowsFuncs) == 0 {
		ctx := &resolveContext{cat: cat}
		if lateralCtx != nil {
			ctx = lateralCtx
		}
		args, err := castCallArgs(cat, tf.Pos(), parser.ObjectName{Schema: rv.Schema, Name: tf.Name}, tf.Args, func(e parser.Expr) (Expr, error) { return resolveExpr(e, ctx) })
		if err != nil {
			return nil, rangeBinding{}, err
		}
		cp := *tf
		cp.Args = args
		tf, rv.TableFunc = &cp, &cp
	}
	deduceFuncArgs(cat, tf, lateralCtx)
	// ROWS FROM(func1, func2, ...) [WITH ORDINALITY]
	if len(tf.RowsFuncs) > 0 {
		return planRowsFrom(rv, cat, sourceIdx, lateralCtx)
	}
	if analyzer.IsRecordFunction(tf.Name) {
		return planJSONRecord(rv, cat, sourceIdx, lateralCtx)
	}
	bound, err := bindTableFunc(cat, rv.Schema, tf, tf.Name, tf.Args, tf.ArgNames, tf.Variadic, lateralCtx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	if bound != nil && bound.builtinArgs != nil {
		cp := *tf
		cp.Args, cp.ArgNames, cp.Variadic = bound.builtinArgs, nil, false
		rv.TableFunc, tf = &cp, &cp
	} else if bound != nil {
		return planUserTableFunc(rv, cat, bound, sourceIdx)
	}
	if strings.EqualFold(tf.Name, "pg_input_error_info") {
		return planPgInputErrorInfo(rv, cat, sourceIdx)
	}
	if strings.EqualFold(tf.Name, "parse_ident") {
		return planScalarFuncScan(rv, cat, sourceIdx, "text[]")
	}
	if strings.EqualFold(tf.Name, "pg_restore_attribute_stats") || strings.EqualFold(tf.Name, "pg_restore_relation_stats") {
		// PG 18 statistics import in FROM position, the form pg_dump
		// --statistics emits (`SELECT * FROM pg_catalog.pg_restore_..._stats(...)`):
		// a scalar boolean function scanned once for one row, as
		// ExecMakeTableFunctionResult does for any non-SETOF function.
		// M0146-0215.
		return planScalarFuncScan(rv, cat, sourceIdx, "bool")
	}
	if strings.EqualFold(tf.Name, "pg_get_publication_tables") {
		return planPgGetPublicationTables(rv, cat, sourceIdx, lateralCtx)
	}
	if strings.EqualFold(tf.Name, "pg_available_wal_summaries") {
		return planPgAvailableWalSummaries(rv, sourceIdx)
	}
	if strings.EqualFold(tf.Name, "pg_get_wal_summarizer_state") {
		return planPgGetWalSummarizerState(rv, sourceIdx)
	}
	if strings.EqualFold(tf.Name, "pg_control_checkpoint") {
		return planPgControlCheckpoint(rv, sourceIdx)
	}
	if strings.EqualFold(tf.Name, "pg_control_system") {
		return planPgControlRecord(rv, sourceIdx, "pg_control_system", PgControlSystemColumns, PgControlSystemTypes)
	}
	if strings.EqualFold(tf.Name, "pg_backup_stop") {
		// pg_backup_stop([wait_for_archive]) is not SETOF: it returns one
		// record of OUT parameters (lsn, labelfile, spcmapfile), and in FROM
		// position ExecMakeTableFunctionResult scans it once, one column per
		// OUT parameter (pg_proc.dat). M0149-0021.
		return planRecordFuncScan(rv, cat, sourceIdx, []string{"lsn", "labelfile", "spcmapfile"}, []string{"pg_lsn", "text", "text"})
	}
	if strings.EqualFold(tf.Name, "pg_create_logical_replication_slot") || strings.EqualFold(tf.Name, "pg_create_physical_replication_slot") {
		// Both return one record of OUT parameters (slot_name, lsn)
		// (pg_proc.dat); `SELECT * FROM pg_create_logical_replication_slot(…)`
		// scans it once. M0149-0060.
		return planRecordFuncScan(rv, cat, sourceIdx, []string{"slot_name", "lsn"}, []string{"name", "pg_lsn"})
	}
	if strings.EqualFold(tf.Name, "pg_get_catalog_foreign_keys") {
		return planPgGetCatalogForeignKeys(rv, sourceIdx)
	}
	if strings.EqualFold(tf.Name, "pg_get_sequence_data") {
		return planPgGetSequenceData(rv, cat, sourceIdx, funcArgContext(cat, lateralCtx))
	}
	if strings.EqualFold(tf.Name, "pg_wal_summary_contents") {
		return planPgWalSummaryContents(rv, cat, sourceIdx, funcArgContext(cat, lateralCtx))
	}
	if strings.EqualFold(tf.Name, "pg_sequence_parameters") {
		return planPgSequenceParameters(rv, cat, sourceIdx, funcArgContext(cat, lateralCtx))
	}
	if strings.EqualFold(tf.Name, "ts_token_type") {
		return planTSTokenType(rv, cat, sourceIdx, funcArgContext(cat, lateralCtx))
	}
	if strings.EqualFold(tf.Name, "verify_heapam") {
		return planVerifyHeapam(rv, cat, sourceIdx, funcArgContext(cat, lateralCtx))
	}
	if strings.EqualFold(tf.Name, "pg_partition_tree") || strings.EqualFold(tf.Name, "pg_partition_ancestors") {
		// pg_partition_tree / pg_partition_ancestors — multi-row SRF that traverses
		// the catalog partition hierarchy. Uses the PgPartitionTree plan node which
		// materialises all rows on Open(). M0097-0023.
		isTree := strings.EqualFold(tf.Name, "pg_partition_tree")
		alias := rv.Alias
		if alias == "" {
			if isTree {
				alias = "pg_partition_tree"
			} else {
				alias = "relid"
			}
		}
		// The argument resolves against the lateral siblings and the outer
		// scope chain, as pg_options_to_table's does: the copy_data origin
		// check CREATE SUBSCRIPTION sends the publisher correlates
		// pg_partition_ancestors(PS.srrelid) on the enclosing join
		// (check_publications_origin). M0149-0062a.
		ctx := &resolveContext{cat: cat, parent: planParentOf(cat), settings: DefaultPlannerSettings()}
		if lateralCtx != nil {
			if lateralCtx.parent == nil {
				cp := *lateralCtx
				cp.parent = planParentOf(cat)
				ctx = &cp
			} else {
				ctx = lateralCtx
			}
		}
		var arg Expr
		if len(tf.Args) > 0 {
			var err error
			arg, err = resolveExpr(tf.Args[0], ctx)
			if err != nil {
				return nil, rangeBinding{}, err
			}
		}
		var schema Schema
		var cols []catalog.Column
		if isTree {
			// pg_partition_tree output: relid regclass, parentrelid regclass, isleaf bool, level int4
			colNames := []string{"relid", "parentrelid", "isleaf", "level"}
			if len(rv.Columns) >= 4 {
				colNames = rv.Columns[:4]
			}
			schema = Schema{
				SchemaColumn{Name: colNames[0], Type: catalog.Type{Name: "regclass"}, SourceTableIdx: sourceIdx},
				SchemaColumn{Name: colNames[1], Type: catalog.Type{Name: "regclass"}, SourceTableIdx: sourceIdx},
				SchemaColumn{Name: colNames[2], Type: catalog.Type{Name: "bool"}, SourceTableIdx: sourceIdx},
				SchemaColumn{Name: colNames[3], Type: catalog.Type{Name: "int4"}, SourceTableIdx: sourceIdx},
			}
			cols = []catalog.Column{
				{Name: colNames[0], Type: catalog.Type{Name: "regclass"}, Ordinal: 0},
				{Name: colNames[1], Type: catalog.Type{Name: "regclass"}, Ordinal: 1},
				{Name: colNames[2], Type: catalog.Type{Name: "bool"}, Ordinal: 2},
				{Name: colNames[3], Type: catalog.Type{Name: "int4"}, Ordinal: 3},
			}
		} else {
			// pg_partition_ancestors output: relid regclass
			colName := "relid"
			if len(rv.Columns) >= 1 {
				colName = rv.Columns[0]
			}
			schema = Schema{
				SchemaColumn{Name: colName, Type: catalog.Type{Name: "regclass"}, SourceTableIdx: sourceIdx},
			}
			cols = []catalog.Column{
				{Name: colName, Type: catalog.Type{Name: "regclass"}, Ordinal: 0},
			}
		}
		node := &PgPartitionTree{pos: tf.Pos(), FuncName: tf.Name, Arg: arg, schema: schema}
		tbl := &catalog.Table{Name: alias, Columns: cols}
		b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
		if tf.WithOrdinality { // psql's \d
			node2, b2 := wrapOrdinality(node, b, rv, sourceIdx)
			return node2, b2, nil
		}
		return node, b, nil
	}
	if strings.EqualFold(tf.Name, "pg_options_to_table") {
		return planPgOptionsToTable(rv, cat, sourceIdx, lateralCtx)
	}
	if strings.EqualFold(tf.Name, "string_to_table") {
		return planFromStringToTable(rv, cat, sourceIdx, lateralCtx)
	}
	if strings.EqualFold(tf.Name, "unnest") {
		return planFromUnnest(rv, cat, sourceIdx, lateralCtx)
	}
	if strings.EqualFold(tf.Name, "regexp_matches") {
		return planFromRegexpMatches(rv, cat, sourceIdx, lateralCtx)
	}
	if strings.EqualFold(tf.Name, "regexp_split_to_table") {
		return planFromRegexpSplitToTable(rv, cat, sourceIdx, lateralCtx)
	}
	if IsBuiltinSRF(tf.Name) {
		return planBuiltinSRF(rv, cat, sourceIdx, lateralCtx)
	}
	if strings.EqualFold(tf.Name, "generate_subscripts") {
		return planGenerateSubscripts(rv, cat, sourceIdx, lateralCtx)
	}
	if !strings.EqualFold(tf.Name, "generate_series") {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "0A000",
			Message: fmt.Sprintf("table-valued function %q not supported", tf.Name)}
	}
	if len(tf.Args) < 2 || len(tf.Args) > 4 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "generate_series requires 2 to 4 arguments"}
	}
	// Build arg context: lateral siblings + outer-scope parent chain so
	// correlated references like pr.prattrs in generate_series args resolve.
	// EX3-03 cut 1 (F5 audit): fallback stamps the defaults, never zero.
	argCtx := &resolveContext{cat: cat, parent: planParentOf(cat), settings: DefaultPlannerSettings()}
	if lateralCtx != nil {
		if lateralCtx.parent == nil {
			cp := *lateralCtx
			cp.parent = planParentOf(cat)
			argCtx = &cp
		} else {
			argCtx = lateralCtx
		}
	}
	seriesArgs := make([]Expr, len(tf.Args))
	for i, a := range tf.Args {
		var err error
		if seriesArgs[i], err = resolveExpr(a, argCtx); err != nil {
			return nil, rangeBinding{}, err
		}
	}
	if err := checkGenerateSeriesArgs(seriesArgs, tf.Pos()); err != nil {
		return nil, rangeBinding{}, err
	}
	series := newGenerateSeriesCol(0, seriesArgs)
	alias := rv.Alias
	if alias == "" {
		alias = "generate_series"
	}
	// Strip ordinality alias from column list if WITH ORDINALITY.
	gsColAliases := rv.Columns
	if tf.WithOrdinality && len(gsColAliases) > 0 {
		gsColAliases = gsColAliases[:len(gsColAliases)-1]
	}
	colName := alias
	if len(gsColAliases) > 0 {
		colName = gsColAliases[0]
	}
	seriesType := series.Type
	tbl := &catalog.Table{
		Name: alias,
		Columns: []catalog.Column{
			{Name: colName, Type: catalog.Type{Name: seriesType}, Ordinal: 0},
		},
	}
	schema := Schema{SchemaColumn{Name: colName, Type: catalog.Type{Name: seriesType}, SourceTableIdx: sourceIdx}}
	node := &GenerateSeries{pos: tf.Pos(), Start: series.Start, Stop: series.Stop, Step: series.Step, Zone: series.Zone, Alias: alias, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	if tf.WithOrdinality {
		node2, b2 := wrapOrdinality(node, b, rv, sourceIdx)
		return node2, b2, nil
	}
	return node, b, nil
}

// planRowsFrom plans ROWS FROM(func1, func2, ...) [WITH ORDINALITY].
// Each function is planned as a UserSrfScan/GenerateSeries/FromUnnest. The
// results are zipped side-by-side with NULL-padding for shorter outputs.
func planRowsFrom(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	// Strip ordinality alias from column list if WITH ORDINALITY.
	colAliases := rv.Columns
	if tf.WithOrdinality && len(colAliases) > 0 {
		colAliases = colAliases[:len(colAliases)-1]
	}
	var funcNodes []Node
	var schema Schema
	var tableCols []catalog.Column
	for _, entry := range tf.RowsFuncs {
		// Each function is one of its own in FROM. The alias of the item names
		// the column of an only function, as in addRangeTableEntryForFunction.
		item := rv
		item.Columns = nil
		if len(tf.RowsFuncs) > 1 || item.Alias == "" {
			item.Alias = entry.Name
		}
		call := *tf
		call.Name, call.Args, call.RowsFuncs, call.WithOrdinality = entry.Name, entry.Args, nil, false
		if len(entry.ColDefs) > 0 {
			call.ColDefs = entry.ColDefs
		}
		call.ArgNames, call.Variadic = entry.ArgNames, entry.Variadic
		item.TableFunc = &call
		node, b, err := planTableFuncRangeVar(item, cat, sourceIdx, lateralCtx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		for _, c := range b.table.Columns {
			if c.Ordinal = len(tableCols); c.Ordinal < len(colAliases) {
				c.Name = colAliases[c.Ordinal]
			}
			tableCols = append(tableCols, c)
			schema = append(schema, SchemaColumn{Name: c.Name, Type: c.Type, SourceTableIdx: sourceIdx})
		}
		funcNodes = append(funcNodes, node)
	}
	alias := rv.Alias
	if alias == "" {
		alias = "rows_from"
	}
	tbl := &catalog.Table{Name: alias, Columns: tableCols}
	rowsFromNode := &RowsFrom{pos: tf.Pos(), Funcs: funcNodes, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	if tf.WithOrdinality {
		rowsFromNode2, b2 := wrapOrdinality(rowsFromNode, b, rv, sourceIdx)
		return rowsFromNode2, b2, nil
	}
	return rowsFromNode, b, nil
}

// planScalarFuncScan plans a scalar function in FROM clause that returns one
// planGenerateSubscripts plans generate_subscripts(arr, dim[, reverse]) FROM clause SRF.
// Returns 1..array_length(arr, dim) integer subscripts. M0097-0117.
func planGenerateSubscripts(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) < 2 || len(tf.Args) > 3 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "generate_subscripts requires 2 or 3 arguments"}
	}
	ctx := &resolveContext{cat: cat}
	if lateralCtx != nil {
		ctx = lateralCtx
	}
	arrExpr, err := resolveExpr(tf.Args[0], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	dimExpr, err := resolveExpr(tf.Args[1], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	var revExpr Expr
	if len(tf.Args) == 3 {
		revExpr, err = resolveExpr(tf.Args[2], ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
	}
	alias := rv.Alias
	if alias == "" {
		alias = "generate_subscripts"
	}
	colName := alias
	if len(rv.Columns) > 0 {
		colName = rv.Columns[0]
	}
	tbl := &catalog.Table{
		Name: alias,
		Columns: []catalog.Column{
			{Name: colName, Type: catalog.Type{Name: "int4"}, Ordinal: 0},
		},
	}
	schema := Schema{SchemaColumn{Name: colName, Type: catalog.Type{Name: "int4"}, SourceTableIdx: sourceIdx}}
	node := &GenerateSubscripts{pos: tf.Pos(), ArrExpr: arrExpr, Dim: dimExpr, Reversed: revExpr, Alias: alias, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// row with a single column of the given colType. Used for parse_ident etc.
// planPgOptionsToTable plans FROM pg_options_to_table(text[]) — splits each
// "name=value" (or bare "name") option element into (option_name, option_value)
// rows. Output columns are option_name/option_value (text), overridable by an
// AS alias(col, col) list. DU-002 slice 17 (M0110-0001).
func planPgOptionsToTable(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) == 0 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "function pg_options_to_table() does not exist"}
	}
	// Build arg context: lateral siblings + outer-scope parent chain so a
	// CORRELATED array argument — e.g. pg_dump's
	// `ARRAY(SELECT … FROM pg_options_to_table(fdwoptions))` where
	// fdwoptions references the outer pg_foreign_data_wrapper row — resolves
	// up the lexical scope. Mirrors generate_series. DU-002 slice 18.
	// EX3-03 cut 1 (F5 audit): fallback stamps the defaults, never zero.
	argCtx := &resolveContext{cat: cat, parent: planParentOf(cat), settings: DefaultPlannerSettings()}
	if lateralCtx != nil {
		if lateralCtx.parent == nil {
			cp := *lateralCtx
			cp.parent = planParentOf(cat)
			argCtx = &cp
		} else {
			argCtx = lateralCtx
		}
	}
	arg, err := resolveExpr(tf.Args[0], argCtx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	alias := rv.Alias
	if alias == "" {
		alias = "pg_options_to_table"
	}
	nameCol, valueCol := "option_name", "option_value"
	if len(rv.Columns) >= 1 {
		nameCol = rv.Columns[0]
	}
	if len(rv.Columns) >= 2 {
		valueCol = rv.Columns[1]
	}
	textType := catalog.Type{Name: "text"}
	schema := Schema{
		SchemaColumn{Name: nameCol, Type: textType, SourceTableIdx: sourceIdx},
		SchemaColumn{Name: valueCol, Type: textType, SourceTableIdx: sourceIdx},
	}
	cols := []catalog.Column{
		{Name: nameCol, Type: textType, Ordinal: 0},
		{Name: valueCol, Type: textType, Ordinal: 1},
	}
	node := &PgOptionsToTable{pos: tf.Pos(), Arg: arg, schema: schema}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planFromUnnest plans FROM unnest(array_expr [, ...]) alias(col [, ...]).
// Single-arg: expands one array into one row per element. M0097-0035.
// Multi-arg: zips multiple arrays, NULL-padding shorter ones. M0097-0xxx.
func planFromUnnest(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) == 0 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "unnest requires at least 1 argument"}
	}
	// Build arg context: lateral siblings + outer-scope parent chain so a
	// CORRELATED unnest argument — e.g. pg_dump's getEventTriggers
	// `array(select quote_literal(x) from unnest(evttags) as t(x))` where
	// evttags references the outer pg_event_trigger row — resolves up the
	// lexical scope. Mirrors generate_series / pg_options_to_table. DU-002 slice 23.
	ctx := &resolveContext{cat: cat, parent: planParentOf(cat)}
	if lateralCtx != nil {
		if lateralCtx.parent == nil {
			cp := *lateralCtx
			cp.parent = planParentOf(cat)
			ctx = &cp
		} else {
			ctx = lateralCtx
		}
	}
	alias := rv.Alias
	if alias == "" {
		alias = "unnest"
	}
	// Strip ordinality alias from column list if WITH ORDINALITY.
	colAliases := rv.Columns
	if tf.WithOrdinality && len(colAliases) > 0 {
		colAliases = colAliases[:len(colAliases)-1]
	}
	if len(tf.Args) == 1 {
		// Single-arg form (original behaviour).
		arrExpr, err := resolveExpr(tf.Args[0], ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		colName := alias
		if len(colAliases) > 0 {
			colName = colAliases[0]
		}
		elemType := unnestElemType(arrExpr)
		tbl := &catalog.Table{
			Name: alias,
			Columns: []catalog.Column{
				{Name: colName, Type: elemType, Ordinal: 0},
			},
		}
		schema := Schema{SchemaColumn{Name: colName, Type: elemType, SourceTableIdx: sourceIdx}}
		node := &FromUnnest{pos: tf.Pos(), ArrExpr: arrExpr, Alias: alias, schema: schema}
		b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
		if tf.WithOrdinality {
			node2, b2 := wrapOrdinality(node, b, rv, sourceIdx)
			return node2, b2, nil
		}
		return node, b, nil
	}
	// Multi-arg form: zip N arrays. Each array becomes one output column.
	arrExprs := make([]Expr, len(tf.Args))
	for i, a := range tf.Args {
		resolved, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		arrExprs[i] = resolved
	}
	// Column names: from alias list, or "unnest" for each column.
	var tableCols []catalog.Column
	var schema Schema
	for i, arrExpr := range arrExprs {
		colName := "unnest"
		if i < len(colAliases) {
			colName = colAliases[i]
		}
		elemType := unnestElemType(arrExpr)
		tableCols = append(tableCols, catalog.Column{Name: colName, Type: elemType, Ordinal: i})
		schema = append(schema, SchemaColumn{Name: colName, Type: elemType, SourceTableIdx: sourceIdx})
	}
	tbl := &catalog.Table{Name: alias, Columns: tableCols}
	node := &FromUnnest{pos: tf.Pos(), ArrExprs: arrExprs, Alias: alias, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	if tf.WithOrdinality {
		node2, b2 := wrapOrdinality(node, b, rv, sourceIdx)
		return node2, b2, nil
	}
	return node, b, nil
}

// planFromRegexpMatches plans FROM regexp_matches(string, pattern[, flags])
// [AS alias(col)] [WITH ORDINALITY]. Produces a single text[] output column
// (default name "regexp_matches", the same default PG uses); one row per
// match when flags contains 'g', at most one row otherwise, zero rows on no
// match — mirrors the SELECT-list RegexpMatchesCol SRF semantics. M0122-0002
// follow-up (the FROM-clause form deferred by that earlier loop).
func planFromRegexpMatches(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) < 2 || len(tf.Args) > 3 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "regexp_matches requires 2 or 3 arguments"}
	}
	// Build arg context: lateral siblings + outer-scope parent chain, mirrors
	// planFromUnnest/planPgOptionsToTable so a correlated pattern/string
	// argument resolves up the lexical scope.
	ctx := &resolveContext{cat: cat, parent: planParentOf(cat)}
	if lateralCtx != nil {
		if lateralCtx.parent == nil {
			cp := *lateralCtx
			cp.parent = planParentOf(cat)
			ctx = &cp
		} else {
			ctx = lateralCtx
		}
	}
	stringExpr, err := resolveExpr(tf.Args[0], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	patternExpr, err := resolveExpr(tf.Args[1], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	var flagsExpr Expr
	if len(tf.Args) == 3 {
		flagsExpr, err = resolveExpr(tf.Args[2], ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
	}
	alias := rv.Alias
	if alias == "" {
		alias = "regexp_matches"
	}
	colAliases := rv.Columns
	if tf.WithOrdinality && len(colAliases) > 0 {
		colAliases = colAliases[:len(colAliases)-1]
	}
	colName := alias
	if len(colAliases) > 0 {
		colName = colAliases[0]
	}
	colType := catalog.Type{Name: "text[]"}
	tbl := &catalog.Table{Name: alias, Columns: []catalog.Column{{Name: colName, Type: colType, Ordinal: 0}}}
	schema := Schema{SchemaColumn{Name: colName, Type: colType, SourceTableIdx: sourceIdx}}
	node := &FromRegexpMatches{pos: tf.Pos(), StringExpr: stringExpr, PatternExpr: patternExpr, FlagsExpr: flagsExpr, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	if tf.WithOrdinality {
		node2, b2 := wrapOrdinality(node, b, rv, sourceIdx)
		return node2, b2, nil
	}
	return node, b, nil
}

// planFromStringToTable plans FROM string_to_table(string, delimiter[,
// null_string]) (text_to_table, text_to_table_null in varlena.c). Its rows
// are exactly unnest(string_to_array(...)): the same split_text, one row per
// field, none for a NULL or empty string. The scan is planned as that unnest
// and keeps the function's name and arguments for EXPLAIN; the default
// column name is string_to_table. M0149-0001h1a78f.
func planFromStringToTable(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) < 2 || len(tf.Args) > 3 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "function string_to_table requires 2 or 3 arguments"}
	}
	tf2 := *tf
	tf2.Name = "unnest"
	tf2.Args = []parser.Expr{&parser.FuncCall{Name: parser.ObjectName{Name: "string_to_array"}, Args: tf.Args}}
	rv2 := rv
	rv2.TableFunc = &tf2
	if rv2.Alias == "" {
		rv2.Alias = "string_to_table"
	}
	node, b, err := planFromUnnest(rv2, cat, sourceIdx, lateralCtx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	fu, ok := node.(*FromUnnest)
	if !ok {
		if ow, isOW := node.(*OrdinalityWrap); isOW {
			fu, ok = ow.Child.(*FromUnnest)
		}
	}
	if ok {
		fu.FuncName = "string_to_table"
		if fc, isFC := fu.ArrExpr.(*FuncCall); isFC {
			fu.FuncArgs = fc.Args
		}
	}
	return node, b, nil
}

// planFromRegexpSplitToTable plans FROM regexp_split_to_table(string,
// pattern[, flags]) [AS alias(col)] [WITH ORDINALITY]. Produces a single
// text output column (default name "regexp_split_to_table", the same
// default PG uses); N matches always produce N+1 rows (the 'g' flag is
// rejected, then glob=true is forced internally — split always finds ALL
// matches). Mirrors planFromRegexpMatches. M0134-0070 Round D.
func planFromRegexpSplitToTable(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) < 2 || len(tf.Args) > 3 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "regexp_split_to_table requires 2 or 3 arguments"}
	}
	// Build arg context: lateral siblings + outer-scope parent chain, mirrors
	// planFromRegexpMatches so a correlated pattern/string argument resolves
	// up the lexical scope.
	ctx := &resolveContext{cat: cat, parent: planParentOf(cat)}
	if lateralCtx != nil {
		if lateralCtx.parent == nil {
			cp := *lateralCtx
			cp.parent = planParentOf(cat)
			ctx = &cp
		} else {
			ctx = lateralCtx
		}
	}
	stringExpr, err := resolveExpr(tf.Args[0], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	patternExpr, err := resolveExpr(tf.Args[1], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	var flagsExpr Expr
	if len(tf.Args) == 3 {
		flagsExpr, err = resolveExpr(tf.Args[2], ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
	}
	alias := rv.Alias
	if alias == "" {
		alias = "regexp_split_to_table"
	}
	colAliases := rv.Columns
	if tf.WithOrdinality && len(colAliases) > 0 {
		colAliases = colAliases[:len(colAliases)-1]
	}
	colName := alias
	if len(colAliases) > 0 {
		colName = colAliases[0]
	}
	colType := catalog.Type{Name: "text"}
	tbl := &catalog.Table{Name: alias, Columns: []catalog.Column{{Name: colName, Type: colType, Ordinal: 0}}}
	schema := Schema{SchemaColumn{Name: colName, Type: colType, SourceTableIdx: sourceIdx}}
	node := &FromRegexpSplitToTable{pos: tf.Pos(), StringExpr: stringExpr, PatternExpr: patternExpr, FlagsExpr: flagsExpr, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	if tf.WithOrdinality {
		node2, b2 := wrapOrdinality(node, b, rv, sourceIdx)
		return node2, b2, nil
	}
	return node, b, nil
}

func planScalarFuncScan(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, colType string) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	alias := rv.Alias
	if alias == "" {
		alias = tf.Name
	}
	colName := alias
	if len(rv.Columns) > 0 {
		colName = rv.Columns[0]
	}
	ctx := &resolveContext{cat: cat}
	args := make([]Expr, 0, len(tf.Args))
	for _, a := range tf.Args {
		pa, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		args = append(args, pa)
	}
	fc := &FuncCall{pos: tf.Pos(), Name: strings.ToLower(tf.Name), Args: args}
	schema := Schema{SchemaColumn{Name: colName, Type: catalog.Type{Name: colType}, SourceTableIdx: sourceIdx}}
	tbl := &catalog.Table{
		Name:    alias,
		Columns: []catalog.Column{{Name: colName, Type: catalog.Type{Name: colType}, Ordinal: 0}},
	}
	node := &ScalarFuncScan{pos: tf.Pos(), Func: fc, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planRecordFuncScan plans a non-SETOF builtin that returns a record of OUT
// parameters in FROM position: a ScalarFuncScan called once, whose composite
// result the operator splits into one column per OUT parameter (colNames,
// colTypes), with rv.Columns overriding the names positionally.
func planRecordFuncScan(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, colNames, colTypes []string) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	alias := rv.Alias
	if alias == "" {
		alias = tf.Name
	}
	ctx := &resolveContext{cat: cat}
	args := make([]Expr, 0, len(tf.Args))
	for _, a := range tf.Args {
		pa, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		args = append(args, pa)
	}
	names := append([]string(nil), colNames...)
	for i := range names {
		if i < len(rv.Columns) {
			names[i] = rv.Columns[i]
		}
	}
	schema := make(Schema, len(names))
	cols := make([]catalog.Column, len(names))
	for i := range names {
		schema[i] = SchemaColumn{Name: names[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: names[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	fc := &FuncCall{pos: tf.Pos(), Name: strings.ToLower(tf.Name), Args: args}
	node := &ScalarFuncScan{pos: tf.Pos(), Func: fc, schema: schema, Row: true}
	b := rangeBinding{table: &catalog.Table{Name: alias, Columns: cols}, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgInputErrorInfo plans SELECT * FROM pg_input_error_info(value, type).
// Returns a PgInputErrorInfo node with the standard 4-column output schema.
// M0097-0003.
func planPgInputErrorInfo(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) != 2 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "pg_input_error_info requires 2 arguments"}
	}
	ctx := &resolveContext{cat: cat}
	val, err := resolveExpr(tf.Args[0], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	typ, err := resolveExpr(tf.Args[1], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	alias := rv.Alias
	if alias == "" {
		alias = "pg_input_error_info"
	}
	schema := Schema{
		SchemaColumn{Name: "message", Type: catalog.Type{Name: "text"}},
		SchemaColumn{Name: "detail", Type: catalog.Type{Name: "text"}},
		SchemaColumn{Name: "hint", Type: catalog.Type{Name: "text"}},
		SchemaColumn{Name: "sql_error_code", Type: catalog.Type{Name: "text"}},
	}
	tbl := &catalog.Table{
		Name: alias,
		Columns: []catalog.Column{
			{Name: "message", Type: catalog.Type{Name: "text"}},
			{Name: "detail", Type: catalog.Type{Name: "text"}},
			{Name: "hint", Type: catalog.Type{Name: "text"}},
			{Name: "sql_error_code", Type: catalog.Type{Name: "text"}},
		},
	}
	node := &PgInputErrorInfo{pos: tf.Pos(), Value: val, Type: typ, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgGetPublicationTables routes a FROM-clause invocation of
// `pg_get_publication_tables(VARIADIC text[])` into a `PgGetPublicationTables`
// plan node. The publication-name argument is resolved as a regular expression;
// the VARIADIC marker is recorded at parse time but ignored here — the runtime
// operator accepts either a text[] (the VARIADIC spread shape) or any number
// of plain text arguments. M0103-0008 probe-survival.
func planPgGetPublicationTables(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	ctx := lateralCtx
	if ctx == nil {
		ctx = &resolveContext{cat: cat}
	}
	args := make([]Expr, 0, len(tf.Args))
	for _, a := range tf.Args {
		resolved, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		args = append(args, resolved)
	}
	alias := rv.Alias
	if alias == "" {
		alias = "pg_get_publication_tables"
	}
	colNames := []string{"pubid", "relid", "attrs", "qual"}
	if len(rv.Columns) > 0 {
		for i := range colNames {
			if i < len(rv.Columns) {
				colNames[i] = rv.Columns[i]
			}
		}
	}
	colTypes := []string{"oid", "oid", "int2vector", "pg_node_tree"}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgGetPublicationTables{pos: tf.Pos(), Args: args, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgAvailableWalSummaries routes a FROM-clause invocation of
// pg_available_wal_summaries() into a PgAvailableWalSummaries plan node.
// goopg v0 has no WAL summarizer, so the operator always returns 0 rows.
// M0095-0002.
func planPgAvailableWalSummaries(rv parser.RangeVar, sourceIdx int16) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	alias := rv.Alias
	if alias == "" {
		alias = "pg_available_wal_summaries"
	}
	colNames := []string{"tli", "start_lsn", "end_lsn"}
	colTypes := []string{"int8", "pg_lsn", "pg_lsn"}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgAvailableWalSummaries{pos: tf.Pos(), schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgGetWalSummarizerState routes a FROM-clause invocation of
// pg_get_wal_summarizer_state() into a one-row PgAvailableWalSummaries node
// with Func set. M0122-0009 S4b.
func planPgGetWalSummarizerState(rv parser.RangeVar, sourceIdx int16) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	alias := rv.Alias
	if alias == "" {
		alias = "pg_get_wal_summarizer_state"
	}
	colNames := []string{"summarized_tli", "summarized_lsn", "pending_lsn", "summarizer_pid"}
	for i := range colNames {
		if i < len(rv.Columns) {
			colNames[i] = rv.Columns[i]
		}
	}
	colTypes := []string{"int8", "pg_lsn", "pg_lsn", "int4"}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgAvailableWalSummaries{pos: tf.Pos(), Func: "pg_get_wal_summarizer_state", schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// PgControlCheckpointColumns are pg_control_checkpoint()'s OUT columns and
// types (pg_proc.dat, misc/pg_controldata.c). M0149-0076.
var PgControlCheckpointColumns = []string{"checkpoint_lsn", "redo_lsn", "redo_wal_file", "timeline_id",
	"prev_timeline_id", "full_page_writes", "next_xid", "next_oid", "next_multixact_id", "next_multi_offset",
	"oldest_xid", "oldest_xid_dbid", "oldest_active_xid", "oldest_multi_xid", "oldest_multi_dbid",
	"oldest_commit_ts_xid", "newest_commit_ts_xid", "checkpoint_time"}

// PgControlCheckpointTypes are the types of PgControlCheckpointColumns.
var PgControlCheckpointTypes = []string{"pg_lsn", "pg_lsn", "text", "int4", "int4", "bool", "text", "oid",
	"xid", "xid", "xid", "oid", "xid", "xid", "oid", "xid", "xid", "timestamptz"}

// PgControlSystemColumns / PgControlSystemTypes are pg_control_system()'s
// OUT columns (pg_proc.dat). M0095-0004b5.
var PgControlSystemColumns = []string{"pg_control_version", "catalog_version_no", "system_identifier", "pg_control_last_modified"}
var PgControlSystemTypes = []string{"int4", "int4", "int8", "timestamptz"}

// planPgControlRecord routes a zero-argument pg_control_*() record function
// into the shared SRF node, one column per OUT parameter. M0095-0004b5.
func planPgControlRecord(rv parser.RangeVar, sourceIdx int16, fn string, names, types []string) (Node, rangeBinding, error) {
	alias := rv.Alias
	if alias == "" {
		alias = fn
	}
	colNames := append([]string(nil), names...)
	for i := range colNames {
		if i < len(rv.Columns) {
			colNames[i] = rv.Columns[i]
		}
	}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: types[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: types[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgAvailableWalSummaries{pos: rv.TableFunc.Pos(), Func: fn, schema: schema}
	return node, rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}, nil
}

// planPgControlCheckpoint routes pg_control_checkpoint() into the shared
// zero-argument SRF node (PgAvailableWalSummaries with Func set). M0149-0076.
func planPgControlCheckpoint(rv parser.RangeVar, sourceIdx int16) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	alias := rv.Alias
	if alias == "" {
		alias = "pg_control_checkpoint"
	}
	colNames := append([]string(nil), PgControlCheckpointColumns...)
	for i := range colNames {
		if i < len(rv.Columns) {
			colNames[i] = rv.Columns[i]
		}
	}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: PgControlCheckpointTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: PgControlCheckpointTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgAvailableWalSummaries{pos: tf.Pos(), Func: "pg_control_checkpoint", schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgGetCatalogForeignKeys routes a FROM-clause invocation of
// pg_get_catalog_foreign_keys() into a PgGetCatalogForeignKeys plan node.
// M0134-0146.
func planPgGetCatalogForeignKeys(rv parser.RangeVar, sourceIdx int16) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	alias := rv.Alias
	if alias == "" {
		alias = "pg_get_catalog_foreign_keys"
	}
	colNames := []string{"fktable", "fkcols", "pktable", "pkcols", "is_array", "is_opt"}
	colTypes := []catalog.Type{
		{Name: "regclass"},
		{Name: "text", IsArray: true},
		{Name: "regclass"},
		{Name: "text", IsArray: true},
		{Name: "bool"},
		{Name: "bool"},
	}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: colTypes[i], SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: colTypes[i], Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgGetCatalogForeignKeys{pos: tf.Pos(), schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgGetSequenceData routes a FROM-clause invocation of
// pg_get_sequence_data(regclass) into a PgGetSequenceData plan node. pg_dump's
// getSequences comma-joins it with pg_catalog.pg_sequence
// (`FROM pg_sequence, pg_get_sequence_data(seqrelid)`); the seqrelid argument is
// a correlated reference to the sibling pg_sequence range-table entry, so it is
// resolved against the lateral outer context (mirrors planPgGetPublicationTables
// / planVerifyHeapam). goopg's pg_sequence view is empty, so the operator is
// never executed and always returns 0 rows (last_value int8, is_called bool).
// M0110-0001 (DU-002 slice 32).
func planPgGetSequenceData(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	ctx := lateralCtx
	if ctx == nil {
		ctx = &resolveContext{cat: cat}
	}
	args := make([]Expr, 0, len(tf.Args))
	for _, a := range tf.Args {
		resolved, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		args = append(args, resolved)
	}
	alias := rv.Alias
	if alias == "" {
		alias = "pg_get_sequence_data"
	}
	colNames := []string{"last_value", "is_called"}
	if len(rv.Columns) > 0 {
		for i := range colNames {
			if i < len(rv.Columns) {
				colNames[i] = rv.Columns[i]
			}
		}
	}
	colTypes := []string{"int8", "bool"}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgGetSequenceData{pos: tf.Pos(), Args: args, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgWalSummaryContents routes a FROM-clause invocation of
// pg_wal_summary_contents(tli, start_lsn, end_lsn) into a PgWalSummaryContents
// node. The arguments resolve against the lateral outer context, as for
// planPgGetSequenceData. M0122-0009 S4a.
func planPgWalSummaryContents(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	ctx := lateralCtx
	if ctx == nil {
		ctx = &resolveContext{cat: cat}
	}
	if len(tf.Args) != 3 {
		return nil, rangeBinding{}, fmt.Errorf("function pg_wal_summary_contents takes 3 arguments, got %d", len(tf.Args))
	}
	args := make([]Expr, 0, len(tf.Args))
	for _, a := range tf.Args {
		resolved, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		args = append(args, resolved)
	}
	alias := rv.Alias
	if alias == "" {
		alias = "pg_wal_summary_contents"
	}
	colNames := []string{"relfilenode", "reltablespace", "reldatabase", "relforknumber", "relblocknumber", "is_limit_block"}
	for i := range colNames {
		if i < len(rv.Columns) {
			colNames[i] = rv.Columns[i]
		}
	}
	colTypes := []string{"oid", "oid", "oid", "int2", "int8", "bool"}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgWalSummaryContents{pos: tf.Pos(), Args: args, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planPgSequenceParameters translates a table-function reference to
// pg_sequence_parameters(regclass) into a PgSequenceParameters plan node.
// Takes a single, plain (non-lateral) regclass argument. PG oracle:
// postgres/src/backend/commands/sequence.c:1740 pg_sequence_parameters;
// pg_proc.dat:3426-3431. M0134-0069.
func planPgSequenceParameters(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	ctx := lateralCtx
	if ctx == nil {
		ctx = &resolveContext{cat: cat}
	}
	if len(tf.Args) != 1 {
		return nil, rangeBinding{}, &PlanError{
			Code:    "42883",
			Message: fmt.Sprintf("function pg_sequence_parameters(%d args) does not exist", len(tf.Args))}
	}
	arg, err := resolveExpr(tf.Args[0], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	alias := rv.Alias
	if alias == "" {
		alias = "pg_sequence_parameters"
	}
	colNames := []string{"start_value", "minimum_value", "maximum_value", "increment", "cycle_option", "cache_size", "data_type"}
	if len(rv.Columns) > 0 {
		for i := range colNames {
			if i < len(rv.Columns) {
				colNames[i] = rv.Columns[i]
			}
		}
	}
	colTypes := []string{"int8", "int8", "int8", "int8", "bool", "int8", "oid"}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &PgSequenceParameters{pos: tf.Pos(), Arg: arg, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// typedText tells a character string from a literal, which can still be of any type.
func typedText(e Expr) bool {
	c, literal := e.(*StringConst)
	return isTextLikeType(exprType(e).Name) && !(literal && c.IsUntyped())
}

// funcArgContext is the context of the arguments of a function in FROM: without siblings
// they can still use the outer query.
func funcArgContext(cat catalog.Catalog, lateralCtx *resolveContext) *resolveContext {
	if lateralCtx != nil {
		return lateralCtx
	}
	return &resolveContext{cat: cat, parent: planParentOf(cat)}
}

// planTSTokenType routes a FROM-clause invocation of ts_token_type(oid) into
// a TSTokenType plan node. pg_dump's dumpTSConfig calls it with a literal
// `'%u'::pg_catalog.oid` argument (not lateral), but the arg is still
// resolved against lateralCtx (falling back to an empty context) to accept
// either shape, mirroring planPgGetSequenceData. DU-002 slice 446
// (M0119-0004).
func planTSTokenType(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) != 1 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "ts_token_type requires 1 argument"}
	}
	ctx := lateralCtx
	if ctx == nil {
		ctx = &resolveContext{cat: cat, parent: planParentOf(cat)}
	}
	arg, err := resolveExpr(tf.Args[0], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	alias := rv.Alias
	if alias == "" {
		alias = "ts_token_type"
	}
	colNames := []string{"tokid", "alias", "description"}
	if len(rv.Columns) > 0 {
		for i := range colNames {
			if i < len(rv.Columns) {
				colNames[i] = rv.Columns[i]
			}
		}
	}
	colTypes := []string{"int4", "text", "text"}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	node := &TSTokenType{pos: tf.Pos(), Arg: arg, schema: schema}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

// planVerifyHeapam routes a FROM-clause verify_heapam(regclass, ...) invocation
// into a VerifyHeapam plan node (slice S3 of docs/design/0110-0008). The first
// positional argument is the relation; the optional 5th/6th positional arguments
// (matching the upstream signature relation, on_error_stop, check_toast, skip,
// startblock, endblock) are the block-range bounds. The intermediate
// on_error_stop / check_toast / skip arguments are accepted (so the upstream
// argument list type-checks) but carry no semantics here — see the VerifyHeapam
// node doc. Output schema is the upstream SETOF (blkno int8, offnum int8,
// attnum int4, msg text). M0110-0003.
func planVerifyHeapam(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	if len(tf.Args) == 0 {
		return nil, rangeBinding{}, &PlanError{Pos: tf.Pos(), Code: "42883",
			Message: "function verify_heapam() does not exist",
			Hint:    "verify_heapam requires a relation argument"}
	}
	// Resolve argument expressions against the lateral outer context so a
	// correlated reference like `c.oid` in
	//   FROM pg_catalog.pg_class c, verify_heapam(relation := c.oid, …) v
	// (the implicit-LATERAL comma-join pg_amcheck emits) resolves against the
	// sibling `pg_class c` range-table entry. Mirrors planPgGetPublicationTables;
	// nodeReferencesOuter then routes the wrapping Join through its per-outer-row
	// lateral driver, and verifyHeapamOp evaluates the arg against the bound
	// outer slot. M0110-0003 gap #6.
	ctx := lateralCtx
	if ctx == nil {
		ctx = &resolveContext{cat: cat}
	}
	arg, err := resolveExpr(tf.Args[0], ctx)
	if err != nil {
		return nil, rangeBinding{}, err
	}
	var startBlock, endBlock Expr
	if len(tf.Args) >= 5 {
		if startBlock, err = resolveExpr(tf.Args[4], ctx); err != nil {
			return nil, rangeBinding{}, err
		}
	}
	if len(tf.Args) >= 6 {
		if endBlock, err = resolveExpr(tf.Args[5], ctx); err != nil {
			return nil, rangeBinding{}, err
		}
	}

	alias := rv.Alias
	if alias == "" {
		alias = "verify_heapam"
	}
	colNames := []string{"blkno", "offnum", "attnum", "msg"}
	colTypes := []string{"int8", "int8", "int4", "text"}
	if len(rv.Columns) >= len(colNames) {
		colNames = rv.Columns[:len(colNames)]
	}
	schema := make(Schema, len(colNames))
	cols := make([]catalog.Column, len(colNames))
	for i := range colNames {
		schema[i] = SchemaColumn{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, SourceTableIdx: sourceIdx}
		cols[i] = catalog.Column{Name: colNames[i], Type: catalog.Type{Name: colTypes[i]}, Ordinal: i}
	}
	node := &VerifyHeapam{pos: tf.Pos(), Arg: arg, StartBlock: startBlock, EndBlock: endBlock, schema: schema}
	tbl := &catalog.Table{Name: alias, Columns: cols}
	b := rangeBinding{table: tbl, alias: alias, offset: 0, sourceIdx: sourceIdx}
	return node, b, nil
}

func planJoinPredicate(join parser.JoinExpr, item parser.FromExpr, k int, leftCtx, rightCtx, mergedCtx, parent *resolveContext, cat catalog.Catalog) (Expr, error) {
	if join.Type == parser.JoinCross {
		return nil, nil
	}
	if join.On != nil {
		// R44/K83 step A: ON-clause quals reach the estimator by a different
		// route than WHERE (planJoinPredicate -> chainOnQual ->
		// joinsearchseam), so they must be folded here too or the round is
		// WHERE-only (K86).
		//
		// Outer references in an ON clause (`e.hundred = a.hundred` inside a
		// correlated subquery) resolve one level up, exactly as WHERE-clause
		// outer references do — PG's parse_expr walks the parent ParseState
		// chain from every jointree level (parse_relation.c's p_parentParseState
		// hand-off). planFromItem builds mergedCtx as a sibling of the
		// statement ctx, which only receives `parent = planParent` after the
		// whole FROM clause returns, so ON resolution saw no parent and the
		// ref died 42703 "column does not exist" (regress subselect shape:
		// `... left join e on ... and e.hundred = a.hundred`). Stamp the
		// parent on a copy: mergedCtx itself stays parent-free so the
		// USING/NATURAL name lookups below and the next iteration's
		// `leftCtx = mergedCtx` keep their local-only behaviour.
		onCtx := *mergedCtx
		onCtx.parent = parent
		onPred, onErr := resolveExpr(join.On, &onCtx)
		if onErr != nil {
			return nil, onErr
		}
		if onErr = coerceToBoolean(cat, &onPred, "JOIN/ON"); onErr != nil {
			return nil, onErr
		}
		// M0145-0017 step 1: census sublinks sitting in an explicit join's ON
		// clause. This is the ONE clause position where upstream's reach
		// exceeds goopg's — `pull_up_sublinks_jointree_recurse` runs the
		// pull-up on every jointree level's quals, ON clauses included, while
		// goopg's `pullUpSublinksIntoJointree` walks the top-level WHERE only.
		// Every other never-reached position (target list, HAVING, nested
		// expression contexts) keeps its SubPlan in PG too, so ON is where a
		// real gap could hide.
		noteOnQualSublinks(join.Type, onPred)
		if onPred, onErr = expandVirtualOn(onPred, onCtx.bindings, item, k, join.Right, cat); onErr != nil {
			return nil, onErr
		}
		return foldQualConstants(onPred, cat)
	}
	if join.Natural || len(join.Using) > 0 {
		return buildUsingPredicate(join.Pos(), join.Using, leftCtx, rightCtx)
	}
	return nil, &PlanError{Pos: join.Pos(), Code: "42601", Message: "JOIN requires ON or USING"}
}

func buildUsingPredicate(pos int, cols []string, leftCtx, rightCtx *resolveContext) (Expr, error) {
	var pred Expr
	for _, col := range cols {
		l, r, err := usingColumns(pos, col, leftCtx, rightCtx)
		if err != nil {
			return nil, err
		}
		l, r = coerceMixedOperands(l, r)
		eq := &BinaryOp{pos: pos, Op: parser.OpEq, Left: l, Right: r}
		if pred == nil {
			pred = eq
		} else {
			pred = &BinaryOp{pos: pos, Op: parser.OpAnd, Left: pred, Right: eq}
		}
	}
	return pred, nil
}

// splitEqualityForHash inspects a join predicate and reports
// whether it's a single equality whose two sides reference
// disjoint join inputs (one only the left, the other only the
// right). leftWidth is the column count of the left input; any
// ColumnRef with Index < leftWidth is "left-side", >= leftWidth
// is "right-side".
//
// Returns (leftKey, rightKey, true) when the equality can be
// turned into hash keys. The returned keys are oriented so
// `leftKey` references the left input only and `rightKey` the
// right; a `right.col = left.col` predicate is silently flipped
// at this layer so the executor can stay one-direction.
//
// resolveOrderBySubstitution rewrites an ORDER BY expression to
// the underlying target-list expression when the user wrote a
// bare alias or a positional index. Returns `expr` unchanged
// when neither rewrite applies. This mirrors upstream's
// `transformSortClause` lookup order: positional, then alias,
// then full expression resolution. Qualified column references
// (`t.col`) are NOT substituted — those refer to FROM-clause
// columns even if a target shares the bare name. TPC-H Q3, Q5,
// Q9, Q10, Q21 use the alias form (`ORDER BY revenue DESC`).
func resolveOrderBySubstitution(expr parser.Expr, targets []parser.ResTarget) parser.Expr {
	return parser.SelectListItem(expr, targets)
}

// OR, range predicates, and equalities whose operands span both
// sides all fall back to (nil, nil, false) — the planner keeps the
// nested-loop algorithm for those.
//
// An AND-of-equalities predicate (explicit multi-column
// `JOIN ... ON a=b AND c=d`) hashes on the FIRST conjunct that
// decomposes into disjoint sides; `pred` itself (all conjuncts,
// untouched) stays on `jn.Predicate` and the executor's
// joinPredicateMatchSlot re-checks it in full per hash match, so
// the remaining conjuncts are never silently dropped — the same
// hash-key-plus-residual-recheck mechanism TPC-H Q9's bushy DP
// already relies on for a base-relation join with two equalities.
// Without this, a 2+-key equi-join against an expensive derived-
// table side (e.g. TPC-H Q20's `partsupp JOIN (SELECT ... GROUP BY
// l_partkey, l_suppkey)`) forced a Nested Loop that recomputed the
// GROUP BY aggregate once per outer partsupp row (M-NIGHTLY
// tpch/Q20-timeout).
//
// M0127-P2.1: the conjunct walk itself now lives in
// `forEachEqualityForHash` (join_hash_keys.go), which
// `splitAllEqualitiesForHash` uses to publish the FULL pair list on
// `Join.HashKeys`. Stopping at the first pair here keeps this function's
// behaviour byte-identical to its pre-P2.1 form, and sharing the core
// means the single-pair and full-list views cannot drift apart about
// what counts as a hash key.
func splitEqualityForHash(pred Expr, leftWidth int, cat catalog.Catalog) (Expr, Expr, bool) {
	var l, r Expr
	forEachEqualityForHash(pred, leftWidth, JoinAlgoHash, cat, func(le, re Expr) bool {
		l, r = le, re
		return false
	})
	if l == nil {
		return nil, nil, false
	}
	return l, r, true
}

type joinSide int

const (
	sideUnknown joinSide = iota
	sideLeft
	sideRight
	sideMixed
)

// exprSide classifies which join input(s) e references. Pure
// constants and row-independent leaves resolve as sideUnknown and
// combine with anything; references to the left input are sideLeft, to
// the right are sideRight; if both appear — or e names a value the
// composed row cannot cleanly supply — the result is sideMixed, which
// splitEqualityForHash reads as "not a hash key".
//
// M0125-0002 commit 5: built on walkExprRefs / exprChildSlots instead
// of its own 15-of-32 type switch. Child structure comes from the
// primitive, so a ColumnRef under IS NULL, a collation, a row
// constructor, IS DISTINCT FROM or a literal-list IN — all fallen
// through to sideMixed by the old arms — now classifies the conjunct,
// and an `=` over such shapes can reach the hash path instead of
// silently declining. Like cloneExprShiftIdx (commit 2) and unlike the
// visitors of commits 3–4, this walker has always failed CLOSED — an
// unenumerated kind cost an optimisation, never a wrong answer — so an
// unknown type still resolves sideMixed rather than panicking.
//
// Scope policy: scopeVeto. A node carrying an inner Plan
// (*SubqueryExpr / *ExistsExpr / a lowered *InExpr /
// *ArraySubqueryExpr / *MultiAssignSubq*) is not a per-row hashable
// key; the veto preserves the old fall-through decline regardless of
// what the node's same-scope Args merged to. *OuterColumnRef and
// *CTIDExpr are vetoed explicitly, because exprChildSlots correctly
// reports both as childless leaves and a completeness-driven
// conversion would otherwise ADMIT them: an outer ref is fixed only
// per outer binding (a cached hash table would go stale across
// re-executions), and ctid is injected into the scanned row's slot
// (MaterializedSlot.hasCTID) so a side misattribution would hash the
// wrong side's ctid. *ExecParamRef, *TableOidExpr (OID fixed at plan
// time) and the Merge* leaves (executor-ctx-driven) join the ParamRef
// class instead — commit 2's row-independence argument.
func exprSide(e Expr, leftWidth int) joinSide {
	return exprSideUnder(e, leftWidth, scopeVeto)
}

// exprSideUnder is exprSide with the inner-plan policy as a parameter.
// hashKeyExprSide passes scopeIgnore for an operand whose only sublinks are
// PARAM_EXEC SubPlans, whose sides are those of their Args (M0146-0207).
func exprSideUnder(e Expr, leftWidth int, pol scopePolicy) joinSide {
	side := sideUnknown
	ok := walkExprRefs(e, pol, exprVisitor{
		Visit: func(x Expr) bool {
			switch ref := x.(type) {
			case *ColumnRef:
				if ref.Index < leftWidth {
					side = mergeSides(side, sideLeft)
				} else {
					side = mergeSides(side, sideRight)
				}
			case *OuterColumnRef, *CTIDExpr:
				side = sideMixed // absorbing under mergeSides
			}
			return true
		},
	})
	if !ok {
		// Aborted: an inner-plan child (scopeVeto) or an unenumerated
		// type. Both were sideMixed under the old switch.
		return sideMixed
	}
	return side
}

func mergeSides(a, b joinSide) joinSide {
	if a == sideUnknown {
		return b
	}
	if b == sideUnknown {
		return a
	}
	if a == b {
		return a
	}
	return sideMixed
}

// mapJoinType: an anti join of the FROM list comes from reduceOuterJoins and is a
// LEFT join with Join.NoMatch.
func mapJoinType(t parser.JoinType) JoinType {
	switch t {
	case parser.JoinLeft, parser.JoinAnti:
		return JoinTypeLeft
	case parser.JoinRight:
		return JoinTypeRight
	case parser.JoinFull:
		return JoinTypeFull
	case parser.JoinCross:
		return JoinTypeCross
	default:
		return JoinTypeInner
	}
}

type aggregateBinding struct {
	index int
	typ   catalog.Type
}

type aggregateSurface struct {
	input           *resolveContext
	output          *resolveContext
	groupByExpr     map[string]int
	groupByInputCol map[int]int
	// groupByAmbiguous marks parserExprKey values claimed by more than one
	// GROUP BY item. parserExprKey deliberately drops the table qualifier, so
	// every alias of a self-joined table hashes to the same key and only the
	// last one keeps the slot. Where that happens the name no longer identifies
	// a slot and the target list must resolve by binding instead. M0125-0044.
	groupByAmbiguous map[string]bool
	// groupByExprQual is the same map as groupByExpr but keyed WITH the
	// ColumnRef qualifiers, so d1.d_year and d2.d_year occupy separate
	// entries. Consulted only for a contested key. M0125-0044.
	groupByExprQual map[string]int
	// groupByBound has the slot of each boundGroupKey.
	groupByBound   map[string]int
	// groupByPruned has those of the GROUP BY items that group nothing.
	groupByPruned map[string]bool
	aggregateByKey map[string]aggregateBinding
	// aggregateAmbiguous marks aggregateCallKey values claimed by more than
	// one distinct aggregate call. The key builds its argument part on
	// parserExprKey, so count(d1.y) and count(d2.y) over a self-joined table
	// hash equal and only one kept a slot — right cardinality, wrong values,
	// the aggregate half of the -0044 GROUP BY collapse. M0125-0045.
	aggregateAmbiguous map[string]bool
	// aggregateByKeyQual is aggregateByKey keyed WITH the ColumnRef
	// qualifiers. Consulted only for a contested key. M0125-0045.
	aggregateByKeyQual map[string]aggregateBinding
	// groupingCallCol maps groupingCallKey → the aggregate output column
	// holding that GROUPING(...) call's per-set bitmask. Populated by
	// buildAggregateStage before target resolution. M0125-0048.
	groupingCallCol map[string]int
	// groupCommonSlots is the set of group-expression slots present in EVERY
	// grouping set — PostgreSQL's gset_common. nil means "no grouping sets",
	// i.e. every slot is common. Only these slots may prove a functional
	// dependency; see isColumnFunctionallyDetermined. M0125-0048.
	groupCommonSlots map[int]bool
	// appended is the plan of the grouping if it is an Append of the grouped
	// partitions, and serial the plan without, with HAVING above node.
	appended, serial Node
	// node is the Aggregate plan node; mutated by resolveExprAfterAggregate
	// when functionally-determined passthrough columns are discovered.
	node *Aggregate
	// funcDepCols maps input column index → output schema index for columns
	// that are functionally determined by the GROUP BY key. M0097-0003.
	funcDepCols map[int]int
	// originalGroupInputCols records the input-column indices of every plain
	// ColumnRef in the ORIGINAL GROUP BY (before remove_useless_groupby_columns
	// pruning). isColumnFunctionallyDetermined consults this instead of the
	// post-prune groupByInputCol, because PG's check_functional_grouping
	// (src/backend/parser/parse_agg.c) validates the target list against the
	// FULL group clause BEFORE initsplan.c:412 prunes it — a key column that
	// pruning dropped still proves the dependency. M0134-0001 S7.
	originalGroupInputCols map[int]bool
	// prunedInputCols records input-column indices that
	// remove_useless_groupby_columns pruned from the group keys.
	// resolveExprAfterAggregate / resolveTargetsAfterAggregate accept these
	// columns as functionally-determined passthroughs WITHOUT re-running the
	// dependency proof: PG's parse analysis already accepted them against the
	// full GROUP BY, so pruning cannot invalidate them. M0134-0001 S7.
	prunedInputCols map[int]bool
	// cat is the catalog, used to look up user-defined aggregates.
	cat catalog.Catalog
}

type windowBinding struct {
	index int
	typ   catalog.Type
}

type windowSurface struct {
	input       *resolveContext
	agg         *aggregateSurface
	output      *resolveContext
	windowByKey map[string]windowBinding
}

// needsAggregateStage reports whether s, with ctx for its FROM, is grouped or
// has an aggregate to compute, maybe one written in a subquery.
func needsAggregateStage(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) bool {
	if len(s.GroupBy) > 0 || s.GroupingSets != nil || s.Having != nil {
		return true
	}
	aggs, groupings, err := ownAggCalls(s, ctx, cat)
	return err != nil || len(aggs)+len(groupings) > 0
}

// mayNeedAggregateStage is needsAggregateStage before the FROM of s is planned.
// It counts aggregates of an outer query too.
func mayNeedAggregateStage(s *parser.SelectStmt, cat catalog.Catalog) bool {
	if len(s.GroupBy) > 0 {
		return true
	}
	// GROUP BY GROUPING SETS (()) — every set is empty, so the union
	// prepareGroupingSets built is empty too, but the clause still asks for a
	// grouped aggregate (of one, grand-total, level). M0125-0048.
	if s.GroupingSets != nil {
		return true
	}
	hasAgg := func(e parser.Expr) bool {
		return exprHasAggregate(e) || exprHasUserAggregate(e, cat)
	}
	for _, t := range s.Targets {
		if hasAgg(t.Expr) {
			return true
		}
	}
	if s.Having != nil {
		// HAVING without aggregates: degenerate aggregate — PostgreSQL still treats
		// the whole table as a single group (SQL spec §7.11). M0097-0003.
		return true
	}
	for _, sb := range s.OrderBy {
		if hasAgg(sb.Expr) {
			return true
		}
	}
	// M0146-0143: as collectAggregateCalls — a named window's spec.
	for _, nw := range s.WindowClause {
		if nw.Def == nil {
			continue
		}
		for _, p := range nw.Def.PartitionBy {
			if hasAgg(p) {
				return true
			}
		}
		for _, o := range nw.Def.OrderBy {
			if hasAgg(o.Expr) {
				return true
			}
		}
	}
	return false
}

func needsWindowStage(s *parser.SelectStmt) bool {
	for _, t := range s.Targets {
		if parserExprHasWindowFunc(t.Expr) {
			return true
		}
	}
	for _, sb := range s.OrderBy {
		expr := resolveOrderBySubstitution(sb.Expr, s.Targets)
		if parserExprHasWindowFunc(expr) {
			return true
		}
	}
	return false
}

// buildWindowStage builds one `*WindowAgg` per distinct window specification
// and chains them. C-18 (P4-09): each group is additionally the WINDOW upper
// rel's one path — `createWindowPaths` (windowsetoppaths.go) prices the node
// (its internal sort included) and rebuilds it through `createPlanNode`, on
// the same rails C-15/C-16 put the aggregate and DISTINCT stages on. The
// group IS the unit PG prices (`create_one_window_path` emits one WindowAgg
// per `activeWindows` entry, planner.c:4620), so the producer runs inside the
// loop, not once around it. Single candidate ⇒ same node, same fields.
//
// `upper` is the statement's upper-rel registry, `ps` its planner settings
// and `tupleFraction` its `root->tuple_fraction` — all three threaded from
// `planSelectWithSettings`, because `inputCtx` is replaced per group and a
// fraction read off a derived context would be zero (the C-12 lesson).
// `starPS`, when non-nil, is the composite-star ProjectSet the caller built
// ahead of this stage (`(expr).*` lowering) — M0141-S2a-fix1-sweep-b reads
// it only to decline the narrow-keep derivation below, the same guard
// `finalSelectOutputNames` (ordered_input_narrow.go) already applies to the
// ORDER BY Sort site.
func buildWindowStage(s *parser.SelectStmt, child Node, inputCtx *resolveContext, agg *aggregateSurface, cat catalog.Catalog, upper *upperRels, ps PlannerSettings, tupleFraction float64, starPS *ProjectSet) (Node, *resolveContext, *windowSurface, error) {
	calls, err := collectWindowCalls(s)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(calls) == 0 {
		return child, inputCtx, nil, nil
	}

	// Group calls by distinct window specification (PartitionBy + OrderBy + Frame).
	// Each group becomes its own WindowAgg node, chained so the output of one
	// feeds the input of the next — downstream window functions can reference
	// earlier window-function results, matching PG semantics.
	type specGroup struct {
		key   string
		calls []*parser.FuncCall
	}
	var groups []*specGroup
	groupByKey := map[string]*specGroup{}
	for _, fc := range calls {
		key := windowSpecKey(fc.Over)
		if g, ok := groupByKey[key]; ok {
			g.calls = append(g.calls, fc)
		} else {
			g := &specGroup{key: key, calls: []*parser.FuncCall{fc}}
			groups = append(groups, g)
			groupByKey[key] = g
		}
	}

	// M0146-0005dm: stack the WindowAggs in select_active_windows order —
	// the window with the stronger (and larger-ref) sort lowest — and name
	// them after sorting, as grouping_planner does.
	if len(groups) > 1 {
		defs := make([]*parser.WindowDef, len(groups))
		for i, g := range groups {
			defs[i] = g.calls[0].Over
		}
		keyCtx := inputCtx
		if agg != nil {
			keyCtx = agg.input
		}
		perm := orderWindowDefsLikePG(s, defs, keyCtx)
		sorted := make([]*specGroup, len(groups))
		for i, j := range perm {
			sorted[i] = groups[j]
		}
		groups = sorted
	}
	groupNames := make([]string, len(groups))
	for i, g := range groups {
		groupNames[i] = windowClauseName(s, g.calls)
	}
	nameUnnamedWindows(groupNames)

	fromCtx := inputCtx
	if agg != nil {
		fromCtx = agg.input
	}
	var classes *columnClasses
	if starPS == nil {
		classes = newColumnClasses(s, fromCtx)
	}
	currentChild := child
	currentCtx := inputCtx
	combinedByKey := make(map[string]windowBinding)
	// C-18 (P4-09): every spec group's `*WindowAgg`, bottom-up — upstream's
	// `activeWindows` list, which `create_one_window_path` consumes as a
	// single stack of paths.
	var windowChain []*WindowAgg

	// The input columns come first in the output of each window, so everything is
	// resolved in inputCtx: only that has the names of the relations.
	for gi, g := range groups {
		partition := make([]Expr, 0, len(g.calls[0].Over.PartitionBy))
		written := make([]Expr, 0, cap(partition))
		for _, p := range g.calls[0].Over.PartitionBy {
			r, err := resolveExprForWindowInput(p, inputCtx, agg)
			if err != nil {
				return nil, nil, nil, err
			}
			if holdsSet(r, cat) {
				return nil, nil, nil, setBelow(p.Pos(), "PARTITION BY")
			}
			written = append(written, r)
			if itemPinned(p, s, classes, fromCtx) || isConstantKey(r, cat) {
				continue // make_pathkeys_for_window
			}
			partition = append(partition, r)
		}
		order := make([]SortKey, 0, len(g.calls[0].Over.OrderBy))
		for _, ob := range g.calls[0].Over.OrderBy {
			r, err := resolveExprForWindowInput(ob.Expr, inputCtx, agg)
			if err != nil {
				return nil, nil, nil, err
			}
			if holdsSet(r, cat) {
				return nil, nil, nil, setBelow(ob.Expr.Pos(), "a window's ORDER BY")
			}
			k, err := sortKey(cat, ob, r)
			if err != nil {
				return nil, nil, nil, err
			}
			order = append(order, k)
		}

		outputSchema := append(Schema(nil), currentCtx.schema...)
		if below := currentChild.Output(); len(below) > len(outputSchema) {
			// The rows also have the columns of a subquery that became a semi join.
			outputSchema = append(Schema(nil), below...)
		}
		funcs := make([]WindowFunc, 0, len(g.calls))
		byKey := make(map[string]windowBinding, len(g.calls))
		for _, fc := range g.calls {
			k := windowCallKey(fc)
			if _, exists := byKey[k]; exists {
				continue
			}
			wf, err := buildWindowFunc(fc, inputCtx, agg)
			if err != nil {
				return nil, nil, nil, err
			}
			idx := len(outputSchema)
			funcs = append(funcs, wf)
			outputSchema = append(outputSchema, SchemaColumn{Name: fc.Name.Name, Type: wf.Type})
			byKey[k] = windowBinding{index: idx, typ: wf.Type}
		}

		frame, err := resolveWindowFrame(g.calls[0].Over.Frame, inputCtx, agg)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := checkRangeOffsets(cat, g.calls[0].Over.Frame, order); err != nil {
			return nil, nil, nil, err
		}

		windowNode := &WindowAgg{
			pos:         s.Pos(),
			Name:        groupNames[gi],
			Child:       currentChild,
			PartitionBy: partition,
			partition:   written,
			OrderBy:     order,
			Funcs:       funcs,
			Frame:       frame,
			schema:      outputSchema,
		}
		// B-01c third cut: keys-only construction stamp (above not yet
		// built). Payload-only, no plan change — mirrors the Aggregate
		// (buildAggregateStage) and Sort construction stamps. It runs on the
		// node built here, and the C-18 producer's field copy carries the
		// stamp into the emitted twin.
		stampWindowInputTarget(windowNode, nil)
		// C-18 (P4-09): collect the chain bottom-up for the WINDOW upper
		// rel's single path, built after the loop (`create_one_window_path`
		// stacks every clause on ONE path and add_paths it once).
		windowChain = append(windowChain, windowNode)
		currentChild = windowNode
		currentCtx = newResolveContext(nil, outputSchema, inputCtx.settings)
		// A-01(ii) cut 2: derived stage contexts inherit the statement
		// scope so a sublink above the stage keeps this statement's RTIDs.
		currentCtx.rtScope = rtableScopeFrom(inputCtx)

		for k, v := range byKey {
			combinedByKey[k] = v
		}
	}

	// C-18 (P4-09): the WINDOW upper rel's one path over the whole chain.
	// The producer returns a fresh chain of `*WindowAgg`s with the same specs
	// over the same input (single candidate ⇒ field-for-field the nodes built
	// above), and the stage adopts its top. The `windowSurface` carries only
	// contexts and column bindings, both derived from schemas the copies
	// share, so it needs no rebuild.
	if len(windowChain) > 0 {
		// M0141-S2a-fix1-sweep-b: derive the WINDOW chain's narrow cost-input
		// keep-sets (window_sort_narrow.go) before costing — `combinedByKey`
		// and `currentCtx` are already exactly what `surface` below will
		// hold, so this throwaway windowSurface is a byte-for-byte preview,
		// not a second resolution. Declines to nil (today's full-width
		// sizing) whenever a composite-star ProjectSet is pending, the same
		// guard the ORDER BY site applies.
		aboveNames, aboveKnown := finalSelectOutputNames(s, inputCtx, agg,
			&windowSurface{input: inputCtx, agg: agg, output: currentCtx, windowByKey: combinedByKey},
			starPS, false)
		chainKeep, chainKnown := deriveWindowChainNarrowKeeps(windowChain, aboveNames, aboveKnown)
		if !chainKnown {
			chainKeep = nil
		}
		relKeep, relKnown := deriveWindowRelNarrowKeep(windowChain[len(windowChain)-1], aboveNames, aboveKnown)
		if !relKnown {
			relKeep = nil
		}
		if agg != nil {
			chargeUpperTarget(ps.costParams(), nil, child, windowKeysTarget(windowChain, agg.node))
		}
		built, werr := createWindowPaths(upper, windowChain, child, ps, tupleFraction, chainKeep, relKeep)
		if werr != nil {
			return nil, nil, nil, werr
		}
		currentChild = built
	}

	surface := &windowSurface{input: inputCtx, agg: agg, output: currentCtx, windowByKey: combinedByKey}
	return currentChild, currentCtx, surface, nil
}

// windowClauseName is the WINDOW-clause name a spec group's WindowAgg
// carries, or "" for an unnamed window. It mirrors where parse_agg.c's
// transformWindowFuncCall points a call's winref: a bare `OVER name` names
// that clause; any other OVER clause reuses the first p_windowdefs entry it
// equals — the WINDOW clause's own entries come first, and an entry matches
// only when both or neither carry the same refname.
func windowClauseName(s *parser.SelectStmt, calls []*parser.FuncCall) string {
	for _, fc := range calls {
		if fc.Over == nil {
			continue
		}
		if fc.Over.IsBareRef {
			return fc.Over.RefName
		}
		key := windowSpecKey(fc.Over)
		for _, nw := range s.WindowClause {
			if nw.Def == nil || nw.Def.RefName != fc.Over.RefName {
				continue
			}
			if windowSpecKey(nw.Def) == key {
				return nw.Name
			}
		}
	}
	return ""
}

// nameUnnamedWindows is planner.c's name_active_windows: every unnamed
// window, in activeWindows order (the chain's bottom-up order), takes the
// first "wN" not already used by a named window of the same query level.
func nameUnnamedWindows(names []string) {
	next := 1
	for i := range names {
		if names[i] != "" {
			continue
		}
		for {
			cand := fmt.Sprintf("w%d", next)
			next++
			taken := false
			for _, n := range names {
				if n == cand {
					taken = true
					break
				}
			}
			if !taken {
				names[i] = cand
				break
			}
		}
	}
}

func collectWindowCalls(s *parser.SelectStmt) ([]*parser.FuncCall, error) {
	seen := map[string]struct{}{}
	out := make([]*parser.FuncCall, 0)
	visit := func(e parser.Expr) error {
		return walkExpr(e, func(fc *parser.FuncCall) error {
			if fc.Over == nil {
				return nil
			}
			k := windowCallKey(fc)
			if _, ok := seen[k]; ok {
				return nil
			}
			seen[k] = struct{}{}
			out = append(out, fc)
			return nil
		})
	}
	for _, t := range s.Targets {
		if err := visit(t.Expr); err != nil {
			return nil, err
		}
	}
	for _, sb := range s.OrderBy {
		expr := resolveOrderBySubstitution(sb.Expr, s.Targets)
		if err := visit(expr); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// resolveWindowFrame resolves a parser.WindowFrame's offset
// expressions into planner Exprs, the same way buildWindowStage
// resolves PARTITION BY/ORDER BY/FILTER expressions for the window's
// input. Returns nil for a nil frame (default frame — unchanged
// executor behavior). The analyzer has already rejected RANGE and
// validated bound ordering (and, for GROUPS, that an ORDER BY clause
// is present), so this only needs to carry the already-validated
// shape through, including Mode (ROWS or GROUPS) — the executor
// dispatches its frame-bounds arithmetic on it.
func resolveWindowFrame(fr *parser.WindowFrame, inputCtx *resolveContext, agg *aggregateSurface) (*WindowFrame, error) {
	if fr == nil {
		return nil, nil
	}
	out := &WindowFrame{Mode: fr.Mode, StartKind: fr.StartKind, EndKind: fr.EndKind, Exclusion: fr.Exclusion, HasBetween: fr.HasBetween}
	for _, o := range []struct {
		e  parser.Expr
		to *Expr
	}{{fr.StartOffset, &out.StartOffset}, {fr.EndOffset, &out.EndOffset}} {
		if o.e == nil {
			continue
		}
		r, err := resolveExprForWindowInput(o.e, inputCtx, agg)
		if err != nil {
			return nil, err
		}
		clause := map[parser.FrameMode]string{parser.FrameModeRows: "ROWS", parser.FrameModeRange: "RANGE", parser.FrameModeGroups: "GROUPS"}[fr.Mode]
		if err := checkVarFree(r, clause); err != nil {
			return nil, err
		}
		*o.to = r
	}
	return out, nil
}

func buildWindowFunc(fc *parser.FuncCall, inputCtx *resolveContext, agg *aggregateSurface) (WindowFunc, error) {
	if userCasts(inputCtx.cat) != nil {
		args, err := castCallArgs(inputCtx.cat, fc.Pos(), fc.Name, fc.Args, func(e parser.Expr) (Expr, error) { return resolveExprForWindowInput(e, inputCtx, agg) })
		if err != nil {
			return WindowFunc{}, err
		}
		cp := *fc
		cp.Args = args
		fc = &cp
	}
	name := strings.ToLower(fc.Name.Name)
	switch name {
	case "row_number", "rank", "dense_rank":
		if fc.Star || fc.Distinct || len(fc.Args) != 0 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: fmt.Sprintf("window function %s() does not accept arguments, DISTINCT, or * in v0", name)}
		}
		return WindowFunc{pos: fc.Pos(), Name: name, Type: catalog.Type{Name: "int8"}}, nil
	case "lag", "lead":
		if fc.Star || fc.Distinct || len(fc.Args) < 1 || len(fc.Args) > 3 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: fmt.Sprintf("window function %s() requires 1 to 3 arguments", name)}
		}
		args := make([]Expr, 0, len(fc.Args))
		for _, a := range fc.Args {
			resolved, err := resolveExprForWindowInput(a, inputCtx, agg)
			if err != nil {
				return WindowFunc{}, err
			}
			args = append(args, resolved)
		}
		return valueWindowFunc(inputCtx.cat, fc.Pos(), name, args)
	case "sum", "count", "avg", "min", "max":
		// DISTINCT / ORDER BY within the argument list mirror real
		// PostgreSQL restrictions on aggregate window functions (see
		// parse_func.c's transformAggregateCall), not a v0 gap.
		if fc.Distinct {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "0A000", Message: "DISTINCT is not implemented for window functions"}
		}
		if len(fc.OrderBy) > 0 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "0A000", Message: "aggregate ORDER BY is not implemented for window functions"}
		}
		var filterExpr Expr
		if fc.Filter != nil {
			var ferr error
			filterExpr, ferr = resolveExprForWindowInput(fc.Filter, inputCtx, agg)
			if ferr == nil {
				ferr = coerceToBoolean(inputCtx.cat, &filterExpr, "FILTER")
			}
			if ferr != nil {
				return WindowFunc{}, ferr
			}
		}
		if fc.Star {
			if name != "count" {
				return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: fmt.Sprintf("%s(*) is not supported", name)}
			}
			return WindowFunc{pos: fc.Pos(), Name: name, Type: catalog.Type{Name: "int8"}, Star: true, Filter: filterExpr}, nil
		}
		if len(fc.Args) != 1 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: fmt.Sprintf("%s() requires exactly one argument", name)}
		}
		argResolved, err := resolveExprForWindowInput(fc.Args[0], inputCtx, agg)
		if err != nil {
			return WindowFunc{}, err
		}
		inputTyp := exprType(argResolved)
		var outTyp catalog.Type
		switch name {
		case "count":
			outTyp = catalog.Type{Name: "int8"}
		case "sum":
			outTyp = sumResultType(inputTyp)
		case "avg":
			if strings.EqualFold(inputTyp.Name, "interval") && !inputTyp.IsArray {
				outTyp = catalog.Type{Name: "interval"} // interval_avg. M0149-0001h1a79.
			} else if isFloatTypeName(inputTyp.Name) {
				outTyp = catalog.Type{Name: "float8"}
			} else {
				outTyp = catalog.Type{Name: "numeric"}
			}
		case "min", "max":
			outTyp = minMaxType(inputTyp)
		}
		return WindowFunc{pos: fc.Pos(), Name: name, Type: outTyp, Args: []Expr{argResolved}, Filter: filterExpr, InputType: inputTyp}, nil
	case "first_value", "last_value":
		if fc.Star || fc.Distinct || len(fc.Args) != 1 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: fmt.Sprintf("window function %s() requires exactly one argument", name)}
		}
		argResolved, err := resolveExprForWindowInput(fc.Args[0], inputCtx, agg)
		if err != nil {
			return WindowFunc{}, err
		}
		return valueWindowFunc(inputCtx.cat, fc.Pos(), name, []Expr{argResolved})
	case "nth_value":
		if fc.Star || fc.Distinct || len(fc.Args) != 2 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: "window function nth_value() requires exactly two arguments"}
		}
		args := make([]Expr, 0, 2)
		for _, a := range fc.Args {
			resolved, err := resolveExprForWindowInput(a, inputCtx, agg)
			if err != nil {
				return WindowFunc{}, err
			}
			args = append(args, resolved)
		}
		return valueWindowFunc(inputCtx.cat, fc.Pos(), name, args)
	case "cume_dist", "percent_rank":
		if fc.Star || fc.Distinct || len(fc.Args) != 0 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: fmt.Sprintf("window function %s() does not accept arguments, DISTINCT, or * in v0", name)}
		}
		return WindowFunc{pos: fc.Pos(), Name: name, Type: catalog.Type{Name: "float8"}}, nil
	case "ntile":
		if fc.Star || fc.Distinct || len(fc.Args) != 1 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: "window function ntile() requires exactly one argument"}
		}
		argResolved, err := resolveExprForWindowInput(fc.Args[0], inputCtx, agg)
		if err != nil {
			return WindowFunc{}, err
		}
		return WindowFunc{pos: fc.Pos(), Name: name, Type: catalog.Type{Name: "int4"}, Args: []Expr{argResolved}}, nil
	default:
		// PostgreSQL has no window-function allow-list: any ordinary
		// aggregate is usable as a window function
		// (postgres/src/backend/parser/parse_agg.c:transformWindowFuncCall).
		// This is the planner's twin of analyzeWindowFuncCall's default
		// arm (internal/parser/analyzer/analyzer.go) — a fourth serial
		// gate the M0134-0022b brief's 3-site scope did not name; without
		// widening it too, the analyzer's ACCEPT is immediately re-rejected
		// here with the same "not supported in v0 <stage>" shape, net diff
		// reduction zero. M0134-0022b.
		if !isAggregateFuncName(fc) {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "0A000", Message: fmt.Sprintf("window function %q is not supported in v0 planner", name)}
		}
		if fc.Distinct {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "0A000", Message: "DISTINCT is not implemented for window functions"}
		}
		if len(fc.OrderBy) > 0 {
			return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "0A000", Message: "aggregate ORDER BY is not implemented for window functions"}
		}
		var filterExpr Expr
		if fc.Filter != nil {
			var ferr error
			filterExpr, ferr = resolveExprForWindowInput(fc.Filter, inputCtx, agg)
			if ferr == nil {
				ferr = coerceToBoolean(inputCtx.cat, &filterExpr, "FILTER")
			}
			if ferr != nil {
				return WindowFunc{}, ferr
			}
		}
		if fc.Star {
			if name != "count" {
				return WindowFunc{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: fmt.Sprintf("%s(*) is not supported", name)}
			}
			return WindowFunc{pos: fc.Pos(), Name: name, Type: catalog.Type{Name: "int8"}, Star: true, Filter: filterExpr}, nil
		}
		args := make([]Expr, 0, len(fc.Args))
		for _, a := range fc.Args {
			resolved, err := resolveExprForWindowInput(a, inputCtx, agg)
			if err != nil {
				return WindowFunc{}, err
			}
			if name == "string_agg" {
				resolved = unpadded(resolved)
			}
			args = append(args, resolved)
		}
		var argType catalog.Type
		if len(args) > 0 {
			argType = exprType(args[0])
		}
		// The concrete result type is resolved by the executor's
		// aggregate machinery (aggHelper.applyAgg/finishAgg via
		// windowFuncToAggregateCall), same as the ordinary (non-window)
		// aggregate path — "unknown" here mirrors resolveExpr's default
		// FuncCall handling for these same names.
		outType := catalog.Type{Name: "unknown"}
		if j, ok := JSONAggregate(name); ok {
			if err := j.args(name, args, false, fc.Pos()); err != nil {
				return WindowFunc{}, err
			}
			argType, outType = exprType(args[0]), j.resultType()
		}
		return WindowFunc{pos: fc.Pos(), Name: name, Type: outType, Args: args, Filter: filterExpr, InputType: argType}, nil
	}
}

// windowCallKey is the same for window calls that are written the same, but for the
// spelling of names. `t1.c` and `c` are two calls: which column c is is not known
// here, and PostgreSQL compares the windows as written, too.
func windowCallKey(fc *parser.FuncCall) string {
	b := strings.Builder{}
	b.WriteString(fc.Name.String())
	b.WriteString("|")
	if fc.Star {
		b.WriteString("*")
	}
	if fc.Distinct {
		b.WriteString("distinct|")
	}
	for _, a := range fc.Args {
		b.WriteString(parserExprKey(a))
		b.WriteString("|")
	}
	if fc.Filter != nil {
		b.WriteString("filter:")
		b.WriteString(parserExprKey(fc.Filter))
		b.WriteString("|")
	}
	b.WriteString("over:")
	b.WriteString(windowSpecKey(fc.Over))
	appendRefQualifiers(&b, reflect.ValueOf(fc), 0)
	return b.String()
}

func windowSpecKey(w *parser.WindowDef) string {
	if w == nil {
		return ""
	}
	b := strings.Builder{}
	b.WriteString("p:")
	for _, p := range w.PartitionBy {
		b.WriteString(parserExprKey(p))
		b.WriteString("|")
	}
	b.WriteString("o:")
	for _, o := range w.OrderBy {
		b.WriteString(parserExprKey(o.Expr))
		if o.Desc {
			b.WriteString(":desc")
		} else {
			b.WriteString(":asc")
		}
		b.WriteString(o.UsingOp)
		// M0146-0048: the effective NULLS ordering is part of the window's
		// sort (PG keeps `ORDER BY x NULLS FIRST` and `ORDER BY x` as two
		// windows); keying on it normalises an explicit default (`ASC NULLS
		// LAST`) to the implicit one.
		if sortByNullsFirst(o) {
			b.WriteString(":nf")
		} else {
			b.WriteString(":nl")
		}
		b.WriteString("|")
	}
	b.WriteString("f:")
	b.WriteString(windowFrameKey(w.Frame))
	appendRefQualifiers(&b, reflect.ValueOf(w), 0)
	return b.String()
}

// windowFrameKey renders a parser.WindowFrame into a comparison key
// for windowSpecKey, so two window calls with different explicit
// frame clauses (or one with a frame and one without) are correctly
// treated as distinct window specifications rather than silently
// sharing one WindowAgg node's Frame.
func windowFrameKey(fr *parser.WindowFrame) string {
	if fr == nil {
		return ""
	}
	b := strings.Builder{}
	fmt.Fprintf(&b, "%d:%d:%d:%d:", fr.Mode, fr.StartKind, fr.EndKind, fr.Exclusion)
	if fr.StartOffset != nil {
		b.WriteString(parserExprKey(fr.StartOffset))
	}
	b.WriteString("|")
	if fr.EndOffset != nil {
		b.WriteString(parserExprKey(fr.EndOffset))
	}
	return b.String()
}

// pruneUselessGroupByColumns is PostgreSQL's remove_useless_groupby_columns
// (postgres/src/backend/optimizer/plan/initsplan.c:412), over every base
// relation of the FROM clause.
//
// For each base relation, when a GROUP BY lists two or more of its columns and
// some non-deferrable unique/PK index on it has a key that is a proper subset
// of those columns, the surplus group columns are functionally determined by
// the key and PG drops them, grouping on the minimal set. Relations are
// decided independently and the drops are unioned (PG's `surplusvars[k]`,
// one bitmapset per range-table entry); PG applies no outer-join guard, since
// a NULL-extended key still determines its NULL-extended dependents. The
// pruned columns remain addressable as functionally-determined passthroughs
// because parse analysis validated them against the FULL group clause before
// pruning ran (see aggregateSurface.prunedInputCols).
//
// M0145-0008i widened this from the single-relation arm to every relation;
// the per-relation decision is uselessGroupByKeyForBinding, unchanged.
//
// Returns keep[i] == false for each group expression to drop, plus the
// input-schema indices of the pruned ColumnRefs. Returns (nil, nil) when no
// relation can drop anything — fail-closed, matching PG's "skip" paths.
func pruneUselessGroupByColumns(groupExprs []Expr, inputCtx *resolveContext, cat catalog.Catalog) ([]bool, map[int]bool) {
	// Guard: at least two GROUP BY items (initsplan.c:422).
	if len(groupExprs) < 2 {
		return nil, nil
	}
	// Per base relation (PG's `rte->rtekind == RTE_RELATION`), the winning
	// key's column set, keyed by the binding's source index. Subquery, CTE,
	// VALUES and function-scan bindings carry a SYNTHESISED catalog.Table with
	// no OID, and a view binding carries the view's own; neither is a plain
	// relation with keys, so both are skipped explicitly rather than relying
	// on IndexesOnTable finding nothing for them.
	keyBySource := map[int16]map[string]bool{}
	for i := range inputCtx.bindings {
		b := &inputCtx.bindings[i]
		if b.table == nil || b.table.OID == 0 || b.table.View != nil {
			continue
		}
		if inKey := uselessGroupByKeyForBinding(groupExprs, b, cat); inKey != nil {
			keyBySource[b.sourceIdx] = inKey
		}
	}
	if len(keyBySource) == 0 {
		return nil, nil
	}
	// Mark surplus: a relation's group ColumnRefs whose column is not in that
	// relation's winning key. PG keeps the original group order with the
	// surplus removed and always keeps non-Var / outer-Var items
	// (initsplan.c:610-625).
	keep := make([]bool, len(groupExprs))
	prunedInputCols := map[int]bool{}
	for i, g := range groupExprs {
		keep[i] = true
		cr, ok := g.(*ColumnRef)
		if !ok {
			continue
		}
		if inKey, has := keyBySource[cr.SourceTableIdx]; has && !inKey[cr.Name] {
			keep[i] = false
			prunedInputCols[cr.Index] = true
		}
	}
	return keep, prunedInputCols
}

// uselessGroupByKeyForBinding is one relation's turn in
// remove_useless_groupby_columns: the column set of the smallest qualifying
// unique key that is a proper subset of this relation's grouped columns, or
// nil when the relation cannot drop anything.
func uselessGroupByKeyForBinding(groupExprs []Expr, base *rangeBinding, cat catalog.Catalog) map[string]bool {
	tbl := base.relation()
	// Guard: an inheritance parent may produce duplicate rows from its child
	// rels, which would not collapse under GROUP BY; partitioned tables are
	// exempt because their children partition disjoint row sets (initsplan.c:502).
	if isInheritanceParentBinding(base) {
		return nil
	}
	// Collect the GROUP BY items that are plain ColumnRefs of this relation,
	// keyed by column name (a base-relation name maps 1:1 to an attno).
	groupColByName := map[string]bool{}
	for _, g := range groupExprs {
		cr, ok := g.(*ColumnRef)
		if !ok || cr.SourceTableIdx != base.sourceIdx {
			continue
		}
		groupColByName[cr.Name] = true
	}
	// Guard: at least two DISTINCT columns of this relation must be grouped
	// (initsplan.c:507, bms_membership(relattnos) == BMS_MULTIPLE) — one column
	// cannot make a redundant pair.
	if len(groupColByName) < 2 {
		return nil
	}
	// Scan the relation's indexes for a qualifying unique key with the fewest
	// columns (initsplan.c:578) — the fewer the key columns, the more surplus
	// columns can be dropped from the GROUP BY.
	notNullByName := map[string]bool{}
	for _, c := range tbl.Columns {
		notNullByName[c.Name] = c.NotNull
	}
	var bestKey []string
	bestN := int(^uint(0) >> 1)
	for _, idx := range plannerIndexes(cat, tbl) {
		// Non-unique, deferrable, partial, or expression indexes cannot prove
		// a functional dependency (initsplan.c:527-532).
		if !idx.Unique || idx.Deferrable || idx.InitiallyDeferred || idx.HasPredicate {
			continue
		}
		hasExprCol := false
		for _, c := range idx.Columns {
			if c == "" {
				hasExprCol = true
				break
			}
		}
		if hasExprCol {
			continue
		}
		// Every key column must be NOT NULL — duplicate NULLs would otherwise
		// collapse under GROUP BY — unless the index declares NULLS NOT
		// DISTINCT, which permits exactly one NULL row (initsplan.c:546-552).
		if !idx.NullsNotDistinct {
			notNullOK := true
			for _, c := range idx.Columns {
				if !notNullByName[c] {
					notNullOK = false
					break
				}
			}
			if !notNullOK {
				continue
			}
		}
		// The index key must be a PROPER subset of the group columns
		// (initsplan.c:567, bms_subset_compare == BMS_SUBSET1). A key equal to
		// the whole group leaves nothing to remove.
		properSubset := true
		for _, c := range idx.Columns {
			if !groupColByName[c] {
				properSubset = false
				break
			}
		}
		if properSubset && len(idx.Columns) >= len(groupColByName) {
			properSubset = false
		}
		if !properSubset {
			continue
		}
		if len(idx.Columns) < bestN {
			bestN = len(idx.Columns)
			bestKey = idx.Columns
		}
	}
	if bestKey == nil {
		return nil
	}
	// Guard: a partitioned table's unique index is only a safe key if it covers
	// the ENTIRE partition key. PG enforces this at index creation — "unique
	// constraint on partitioned table must include all partitioning columns",
	// SQLSTATE 0A000 (postgres/src/backend/commands/indexcmds.c:1093) — so PG
	// never sees a partitioned unique index missing a partitioning column. goopg
	// lacks that DDL enforcement, so a PG-legal-but-goopg-accepted index like
	// UNIQUE(b) on PARTITION BY LIST(a) would otherwise let pruning collapse two
	// rows with equal b in different partitions into one. Fail closed instead:
	// if any partition-key column is absent from the winning key, do not prune.
	// No-op for all PG-legal DDL, where the partition key is necessarily a prefix
	// of every unique key (p_t1's PK(a,b) covers partition key a, so the S7
	// prune there is preserved).
	if len(tbl.PartitionKey) > 0 {
		inKey := map[string]bool{}
		for _, c := range bestKey {
			inKey[c] = true
		}
		for _, c := range tbl.PartitionKey {
			if !inKey[c] {
				return nil
			}
		}
	}
	inKey := map[string]bool{}
	for _, c := range bestKey {
		inKey[c] = true
	}
	return inKey
}

// groupByNameIsInputColumn is a name-*visibility* probe (not a bind) for
// PG's EXPR_KIND_GROUP_BY gate: postgres/src/backend/parser/parse_clause.c
// :2056-2076 findTargetlistEntrySQL92 tries colNameToVar (a FROM-clause
// input column) BEFORE the target-list alias/output-name match — the
// opposite priority from ORDER BY, where the target-list name always wins.
// It reports whether `name` is visible as an ordinary relation column, or
// (via usingHidden) as the left side's column standing in for a JOIN USING
// merged pseudo-column, among the top-level bindings of ctx.
//
// This deliberately does NOT raise on an ambiguous match — colNameToVar
// does, but goopg's resolveExpr(g, inputCtx) call immediately following the
// (skipped) substitution already reports that same ambiguity with the
// correct PG diagnostic, so "visible (possibly ambiguously)" is enough for
// this probe to defer to.
func groupByNameIsInputColumn(name string, ctx *resolveContext) bool {
	if len(ctx.bindings) == 0 {
		for _, col := range ctx.schema {
			if col.Name == name {
				return true
			}
		}
		return false
	}
	for _, r := range ctx.pulledDerived {
		for _, n := range r.names {
			if n == name {
				return true
			}
		}
	}
	for _, b := range ctx.bindings {
		if b.qualifiedOnly || b.pulledHidden {
			continue
		}
		for _, c := range b.table.Columns {
			if c.Name != name {
				continue
			}
			hidden := false
			for _, uh := range b.usingHidden {
				if uh == c.Name {
					hidden = true
					break
				}
			}
			if !hidden {
				return true
			}
		}
	}
	return false
}

func buildAggregateStage(s *parser.SelectStmt, child Node, inputCtx *resolveContext, cat catalog.Catalog) (Node, *resolveContext, *aggregateSurface, Expr, error) {
	aggCalls, groupingCalls, err := ownAggCalls(s, inputCtx, cat)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	groupExprs := make([]Expr, 0, len(s.GroupBy))
	groupByExpr := map[string]int{}
	groupByInputCol := map[int]int{}
	groupByAmbiguous := map[string]bool{}
	groupByExprQual := map[string]int{}
	groupByBound, groupByPruned := map[string]int{}, map[string]bool{}
	outputSchema := make(Schema, 0, len(s.GroupBy)+len(s.Targets))

	var items []GroupItem
	// groupOrigIdx[k] is the s.GroupBy index GroupExprs[k] came from, so that
	// buildGroupClause can match each key against ORDER BY by its written form.
	var groupOrigIdx []int
	for at, g := range s.GroupBy {
		written := g
		// GROUP BY accepts target-list aliases and positional
		// indices (PG extension; TPC-H Q7 leans on it). Run the
		// same substitution as ORDER BY so the resolved
		// expression — and the parserExprKey we record below —
		// matches what the target list and ORDER BY look up.
		//
		// PG's EXPR_KIND_GROUP_BY gate (parse_clause.c:2056-2076
		// findTargetlistEntrySQL92) inverts ORDER BY's priority: a
		// FROM-clause input column — including a JOIN USING merged
		// pseudo-column — outranks a target-list alias/output-name
		// match. Skip the substitution when the bare name is already
		// visible as an input column, so it resolves as one below.
		if cr, isColRef := g.(*parser.ColumnRef); !(isColRef && cr.Table == "" && cr.Schema == "" && groupByNameIsInputColumn(cr.Column, inputCtx)) {
			names := selectListNames{s.Targets, func(ts []parser.ResTarget) ([]Expr, Schema, error) { return resolveTargets(ts, inputCtx) }}
			syntax, _, err := names.find(g, "GROUP BY")
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if syntax != nil {
				g = syntax
			}
		}
		g = withoutUsingAlias(g, inputCtx)
		// Positional GROUP BY that wasn't substituted → out-of-range position. M0097-0003.
		if ic, ok := g.(*parser.IntegerConst); ok && g == written {
			return nil, nil, nil, nil, &PlanError{Pos: g.Pos(), Code: "42P10",
				Message: fmt.Sprintf("GROUP BY position %d is not in select list", ic.Value)}
		}
		// checkAggLevels has seen g as written, not a target it stands for.
		if own, err := ownAggCall(g, inputCtx, cat); err != nil {
			return nil, nil, nil, nil, err
		} else if own != nil {
			return nil, nil, nil, nil, aggNotAllowed(own, "GROUP BY")
		}
		r, err := resolveExpr(g, inputCtx)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if targetNumber(g, s.Targets) < 0 && holdsSet(r, cat) {
			return nil, nil, nil, nil, setBelow(g.Pos(), "GROUP BY")
		}
		// A key that is there already groups nothing more (pathkey_is_redundant).
		idx := len(outputSchema)
		if s.GroupingSets == nil && !targetIsVolatile(r, cat) {
			if same := slices.IndexFunc(groupExprs, func(e Expr) bool { return exprEqual(e, r) }); same >= 0 {
				idx = same
			}
		}
		key := parserExprKey(g)
		// M0125-0044: two GROUP BY items can collide on one qualifier-blind key
		// — d1.d_year and d2.d_year over a self-joined date_dim both hash to
		// "c:d_year" — and the map keeps only the last. Record the collision so
		// the target list resolves such references by binding instead of by
		// name. GROUP BY a, a is NOT ambiguous: it names one slot twice, which
		// is why the check is "already bound to the same slot", not "duplicate
		// key". groupByInputCol is read before this iteration writes to it, so
		// the second alias is correctly seen as unbound rather than as slot 0.
		if prev, dup := groupByExpr[key]; dup {
			sameSlot := false
			if c, isCol := r.(*ColumnRef); isCol {
				if at, bound := groupByInputCol[c.Index]; bound && at == prev {
					sameSlot = true
				}
			}
			if !sameSlot {
				groupByAmbiguous[key] = true
			}
		}
		bound := boundGroupKey(g, inputCtx)
		if hasParserSublink(g) {
			if _, taken := groupByBound[bound]; !taken {
				groupByBound[bound] = idx
			}
			bound = boundSublinkKey(g, inputCtx)
		}
		if at, same := groupByBound[bound]; same && s.GroupingSets != nil {
			// One column under two names is null in the sets that have neither.
			groupByExpr[key], groupByExprQual[qualifiedGroupKey(g)] = at, at
			continue
		}
		groupByExpr[key] = idx
		groupByExprQual[qualifiedGroupKey(g)] = idx
		groupByBound[bound] = idx
		if c, ok := r.(*ColumnRef); ok {
			groupByInputCol[c.Index] = idx
		}
		if err := checkEqualityType(r, written.Pos()); err != nil {
			return nil, nil, nil, nil, err
		}
		item := GroupItem{Key: idx, Input: -1, Target: targetNumber(g, s.Targets), Expr: r}
		if slices.ContainsFunc(s.Targets[:max(item.Target, 0)], func(t parser.ResTarget) bool { _, star := t.Expr.(*parser.StarExpr); return star }) {
			item.Target = -1
		}
		if c, ok := r.(*ColumnRef); ok {
			item.Input = c.Index
		}
		items = append(items, item)
		if idx < len(groupExprs) {
			continue
		}
		groupExprs = append(groupExprs, r)
		groupOrigIdx = append(groupOrigIdx, at)
		outputSchema = append(outputSchema, SchemaColumn{Name: groupExprName(r), Type: exprType(r)})
	}

	// M0134-0001 S7: single-relation arm of PG's remove_useless_groupby_columns
	// (initsplan.c:412). If a unique/PK index makes part of the GROUP BY
	// redundant, drop the surplus columns from the group keys so the executor
	// groups on the minimal key. The pruned columns are still addressable as
	// functionally-determined passthroughs: parse analysis validated them
	// against the FULL group clause, so resolveExprAfterAggregate /
	// resolveTargetsAfterAggregate accept them via prunedInputCols without a
	// fresh dependency proof.
	//
	// originalGroupInputCols is the input-index set of the WHOLE pre-prune
	// group clause. isColumnFunctionallyDetermined consults it (instead of the
	// post-prune groupByInputCol) because PG's check_functional_grouping
	// (src/backend/parser/parse_agg.c) validates the target list before this
	// pruning runs — a key column that pruning dropped still proves the
	// dependency.
	originalGroupInputCols := map[int]bool{}
	for inputIdx := range groupByInputCol {
		originalGroupInputCols[inputIdx] = true
	}
	prunedInputCols := map[int]bool{}
	classes := newColumnClasses(s, inputCtx)
	// GROUPING(...) calls and grouping sets both depend on the full column set,
	// so neither can coexist with pruning (initsplan.c:426).
	if s.GroupingSets == nil && len(groupingCalls) == 0 {
		// M0146-0005ak: two prunings, in PG's order —
		// remove_useless_groupby_columns (initsplan.c, query_planner time),
		// then the redundant-pathkey filter standard_qp_callback applies
		// to what remains (groupkeyconst.go).
		for pass := 0; pass < 2; pass++ {
			var keep []bool
			var pruned map[int]bool
			if pass == 0 {
				keep, pruned = pruneUselessGroupByColumns(groupExprs, inputCtx, cat)
			} else {
				shown := make([]bool, len(groupExprs))
				for _, it := range items {
					if it.Key >= 0 && it.Target >= 0 {
						shown[it.Key] = true
					}
				}
				keep, pruned = redundantConstGroupKeys(groupExprs, classes, shown, cat)
			}
			if keep != nil {
				// Remap slot indices: kept item i moves to slot oldToNew[i]. PG
				// keeps the ORIGINAL group order with the surplus removed
				// (initsplan.c:610-625). Aggregate and grouping-mask output columns
				// are appended AFTER the group columns, so compacting the prefix
				// shifts their indices automatically.
				oldToNew := make([]int, len(groupExprs))
				newIdx := 0
				for i := range groupExprs {
					if keep[i] {
						oldToNew[i] = newIdx
						newIdx++
					} else {
						oldToNew[i] = -1
					}
				}
				newGroupExprs := make([]Expr, 0, newIdx)
				newSchema := make(Schema, 0, newIdx)
				var newOrigIdx []int
				for i := range groupExprs {
					if keep[i] {
						newGroupExprs = append(newGroupExprs, groupExprs[i])
						newSchema = append(newSchema, outputSchema[i])
						if groupOrigIdx != nil {
							newOrigIdx = append(newOrigIdx, groupOrigIdx[i])
						}
					}
				}
				groupExprs = newGroupExprs
				if groupOrigIdx != nil {
					groupOrigIdx = newOrigIdx
				}
				outputSchema = newSchema
				for key, old := range groupByExpr {
					if old >= 0 && old < len(oldToNew) && oldToNew[old] >= 0 {
						groupByExpr[key] = oldToNew[old]
					} else {
						delete(groupByExpr, key)
					}
				}
				for key, old := range groupByExprQual {
					if old >= 0 && old < len(oldToNew) && oldToNew[old] >= 0 {
						groupByExprQual[key] = oldToNew[old]
					} else {
						delete(groupByExprQual, key)
					}
				}
				for key, old := range groupByBound {
					if old >= 0 && old < len(oldToNew) && oldToNew[old] >= 0 {
						groupByBound[key] = oldToNew[old]
					} else {
						delete(groupByBound, key)
						groupByPruned[key] = true
					}
				}
				for inputIdx, old := range groupByInputCol {
					if old >= 0 && old < len(oldToNew) && oldToNew[old] >= 0 {
						groupByInputCol[inputIdx] = oldToNew[old]
					} else {
						delete(groupByInputCol, inputIdx)
					}
				}
				for k := range pruned {
					prunedInputCols[k] = true
				}
				for i := range items {
					if items[i].Key >= 0 {
						items[i].Key = oldToNew[items[i].Key]
					}
				}
			}
		}
	}

	// M0125-0045: mark blind keys claimed by more than one distinct call.
	// aggregateCallKey drops ColumnRef qualifiers (its argument part is
	// parserExprKey), so count(d1.y) and count(d2.y) over a self-joined table
	// hash equal and the exists-check below discarded the second — right
	// cardinality, wrong values, the aggregate half of -0044's GROUP BY
	// collapse. A key is contested only when the QUALIFIED forms differ:
	// count(y) written twice still shares one slot. Contested calls are keyed
	// on the qualified form, which can split count(y)/count(t.y) of the same
	// binding into two slots — redundant computation, never a wrong answer
	// (PG merges those by equal() over the resolved Aggref args,
	// src/backend/nodes/equalfuncs.c, which goopg has no resolved-form key
	// for; ledger row 2026-08-01).
	aggAmbiguous := map[string]bool{}
	{
		firstQual := map[string]string{}
		markContested := func(fc *parser.FuncCall) {
			k := aggregateCallKey(fc)
			qk := qualifiedAggregateCallKey(fc)
			if prev, seen := firstQual[k]; seen {
				if prev != qk {
					aggAmbiguous[k] = true
				}
				return
			}
			firstQual[k] = qk
		}
		for _, fc := range aggCalls {
			markContested(fc)
		}
	}
	aggByKey := make(map[string]aggregateBinding, len(aggCalls))
	aggByKeyQual := make(map[string]aggregateBinding, len(aggCalls))
	plannedAggs := make([]AggregateCall, 0, len(aggCalls))
	for _, fc := range aggCalls {
		k := aggregateCallKey(fc)
		qk := qualifiedAggregateCallKey(fc)
		if aggAmbiguous[k] {
			if _, exists := aggByKeyQual[qk]; exists {
				continue
			}
		} else if _, exists := aggByKey[k]; exists {
			continue
		}
		pa, err := buildAggregateCall(fc, inputCtx, cat)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		// Validate: for hypothetical-set aggregates (rank, dense_rank, cume_dist, percent_rank),
		// direct args must not be ungrouped column refs. M0097-0122.
		if isHypotheticalSetAggName(pa.Name) && pa.Arg != nil {
			if cr, ok := pa.Arg.(*ColumnRef); ok {
				if !originalGroupInputCols[cr.Index] {
					qualName := cr.Name
					for _, b := range inputCtx.bindings {
						if b.table != nil && len(b.table.Columns) > 0 {
							if cr.Index >= b.offset && cr.Index < b.offset+len(b.table.Columns) {
								if b.alias != "" {
									qualName = b.alias + "." + cr.Name
								}
								break
							}
						}
					}
					return nil, nil, nil, nil, &PlanError{
						// PG points at the ungrouped direct-arg Var, not the
						// aggregate funcall head (rank(x) → `x`). M0134-0001 P3b.
						Pos:     cr.Pos(),
						Code:    "42803",
						Message: fmt.Sprintf(`column "%s" must appear in the GROUP BY clause or be used in an aggregate function`, qualName),
						Detail:  "Direct arguments of an ordered-set aggregate must use only grouped columns.",
					}
				}
			}
		}
		idx := len(outputSchema)
		aggByKey[k] = aggregateBinding{index: idx, typ: pa.Type}
		aggByKeyQual[qk] = aggregateBinding{index: idx, typ: pa.Type}
		plannedAggs = append(plannedAggs, pa)
		outputSchema = append(outputSchema, SchemaColumn{Name: fc.Name.Name, Type: pa.Type})
	}

	// Assign shared state slots for user-defined aggregates that share sfunc/stype/args/distinct/filter.
	// PG calls sfunc once per row when multiple aggregates share the same transition state.
	// This eliminates duplicate NOTICE/side-effect calls for identical sfunc invocations. M0097-0035.
	{
		// M0148-0001j: find_compatible_trans (prepagg.c) shares a transition
		// state only between aggregates whose whole argument list and
		// DISTINCT / ORDER BY clauses are equal — `my_avg(x ORDER BY x DESC)`
		// and `my_sum(x)` each run their own transition calls.
		type stateKey struct {
			sfunc                          uint32
			stype, argKey, initcond        string
			noInitcond bool
			distinct                       bool
			filterKey                      string
			orderKey                       string
		}
		slotByKey := map[stateKey]int{}
		nextSlot := 0
		for i := range plannedAggs {
			pa := &plannedAggs[i]
			if pa.UserAgg == nil {
				// Non-user aggregates do not share state.
				pa.SharedStateSlot = -1
				continue
			}
			if pa.Filter != nil {
				// Filtered aggregates share state only when filters match (handle via key).
			}
			argK := ""
			for ai, a := range aggregateArgExprs(pa) {
				if ai > 0 {
					argK += "\x00"
				}
				argK += planExprContentKey(a)
			}
			orderK := ""
			for _, sk := range pa.OrderBy {
				orderK += fmt.Sprintf("%s/%t/%t\x00", planExprContentKey(sk.Expr), sk.Desc, sk.NullsFirst)
			}
			filterK := ""
			if pa.Filter != nil {
				filterK = planExprContentKey(pa.Filter)
			}
			sk := stateKey{
				sfunc:     pa.UserAgg.SFuncOID,
				stype:     pa.UserAgg.SType,
				argKey:    argK,
				distinct:  pa.Distinct,
				filterKey: filterK,
				orderKey:  orderK,
				noInitcond: pa.UserAgg.InitCond == nil,
			}
			if pa.UserAgg.InitCond != nil {
				sk.initcond = *pa.UserAgg.InitCond // aggregates with different INITCONDs must not share state
			}
			if slot, exists := slotByKey[sk]; exists {
				pa.SharedStateSlot = slot
			} else {
				slotByKey[sk] = nextSlot
				pa.SharedStateSlot = nextSlot
				nextSlot++
			}
		}
	}

	// M0125-0048: GROUP BY GROUPING SETS / ROLLUP / CUBE. ONE node covers
	// every level — GroupExprs already holds the deduplicated union of the
	// sets (prepareGroupingSets), gsSets says which of those columns each set
	// keeps, and each distinct GROUPING(...) call takes an output column
	// carrying its per-set bitmask.
	//
	// The grouping columns are allocated HERE, before the target list is
	// resolved, because resolveTargetsAfterAggregate appends
	// functionally-determined passthrough columns as it discovers them and the
	// executor emits [group exprs, aggregates, grouping masks, passthrough]
	// in that fixed order.
	var gsSets [][]int
	var groupingMasks [][]int64
	var groupingMaskSlots [][]int
	var groupCommonSlots map[int]bool
	groupingCallCol := map[string]int{}
	if s.GroupingSets != nil {
		gsSets, err = groupingSetIndices(s.GroupingSets, s.Targets, groupByExpr, groupByExprQual)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		groupCommonSlots = commonGroupingSlots(gsSets)
	}
	if calls := groupingCalls; len(calls) > 0 {
		maskSets := gsSets
		if maskSets == nil {
			// GROUPING(...) under a plain GROUP BY: one implicit set holding
			// every grouping column, so every bit is 0. PostgreSQL accepts
			// this and returns 0 (functions-aggregate.html, GROUPING).
			all := make([]int, len(groupExprs))
			for i := range all {
				all[i] = i
			}
			maskSets = [][]int{all}
		}
		for _, gc := range calls {
			masks, slots, mErr := groupingCallMasksSlots(gc, maskSets, s.Targets, groupByExpr, groupByExprQual)
			if mErr != nil {
				return nil, nil, nil, nil, mErr
			}
			groupingCallCol[groupingCallKey(gc)] = len(outputSchema)
			groupingMasks = append(groupingMasks, masks)
			groupingMaskSlots = append(groupingMaskSlots, slots)
			// PostgreSQL names the column "grouping" (GroupingFunc's
			// FigureColname case in parse_target.c).
			outputSchema = append(outputSchema, SchemaColumn{Name: "grouping", Type: catalog.Type{Name: "int4"}})
		}
	}

	aggNode := &Aggregate{
		pos:           s.Pos(),
		Child:         child,
		GroupExprs:    groupExprs,
		Aggs:          plannedAggs,
		schema:        outputSchema,
		GroupingSets:  gsSets,
		GroupingMasks: groupingMasks,
		// EXPLAIN-only: the GROUPING(...) arguments' group slots.
		GroupingMaskSlots: groupingMaskSlots,
		DroppedAggs:       inputCtx.droppedAggs,
	}
	if gsSets == nil {
		aggNode.Written = items
	}
	// M0146-0102: every GROUP BY key was constant-pinned and pruned — PG's
	// keyless grouped aggregate, which emits no row over empty input.
	if len(groupExprs) == 0 && len(s.GroupBy) > 0 && gsSets == nil {
		aggNode.GroupedNoKeys = true
	}
	// M0146-0101: the GROUP BY items pruned above, for the uniqueness proof.
	if len(prunedInputCols) > 0 {
		aggNode.PrunedGroupInputs = make([]int, 0, len(prunedInputCols))
		for k := range prunedInputCols {
			aggNode.PrunedGroupInputs = append(aggNode.PrunedGroupInputs, k)
		}
		sort.Ints(aggNode.PrunedGroupInputs)
	}
	// M0145-0008d: processed_groupClause (groupclause.go). Grouping sets and
	// the default order leave it nil.
	if gsSets == nil && groupOrigIdx != nil && len(groupOrigIdx) == len(groupExprs) {
		aggNode.GroupClause = buildGroupClause(s, groupOrigIdx)
	}
	// M0146-0020b: preprocess_grouping_sets' rollups, steered by ORDER BY
	// when they form one chain.
	if gsSets != nil {
		aggNode.Rollups = ExtractGroupingRollups(gsSets, groupingSetsSortSlots(s, groupOrigIdx, len(groupExprs)))
	}
	// B-01c second cut: keys-only construction stamp (above not yet built,
	// passthroughs not yet appended — the append sites below re-stamp to
	// unknown). Assert-only, no plan mutation.
	stampAggregateInputTarget(aggNode, nil)

	for i := range plannedAggs {
		a := &plannedAggs[i]
		for j := range a.OrderBy {
			a.OrderBy[j].Constant = classes.constantKey(a.OrderBy[j].Expr, cat)
		}
		if a.Distinct {
			for _, arg := range aggregateArgExprs(a) {
				a.constantArgs = append(a.constantArgs, classes.constantKey(arg, cat))
			}
		}
	}
	outputCtx := newResolveContext(nil, outputSchema, inputCtx.settings)
	// A-01(ii) cut 2: derived stage contexts inherit the statement scope
	// (see buildWindowStage).
	outputCtx.rtScope = rtableScopeFrom(inputCtx)
	surface := &aggregateSurface{
		input:                  inputCtx,
		output:                 outputCtx,
		groupByExpr:            groupByExpr,
		groupByInputCol:        groupByInputCol,
		groupByAmbiguous:       groupByAmbiguous,
		groupByExprQual:        groupByExprQual,
		groupByBound:           groupByBound,
		groupByPruned:          groupByPruned,
		aggregateByKey:         aggByKey,
		aggregateAmbiguous:     aggAmbiguous,
		aggregateByKeyQual:     aggByKeyQual,
		groupingCallCol:        groupingCallCol,
		groupCommonSlots:       groupCommonSlots,
		node:                   aggNode,
		funcDepCols:            map[int]int{},
		originalGroupInputCols: originalGroupInputCols,
		prunedInputCols:        prunedInputCols,
		cat:                    cat,
	}

	var having Expr
	if s.Having != nil {
		having, err = resolveExprAfterAggregate(s.Having, surface)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if err = coerceToBoolean(cat, &having, "HAVING"); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	return aggNode, outputCtx, surface, having, nil
}

// isConstantPlanExpr reports whether e can be evaluated without any row data.
// Used by the constant-degenerate-aggregate optimization. M0097-0003.
func isConstantPlanExpr(e Expr) bool {
	switch x := e.(type) {
	case *IntegerConst, *NumericConst, *StringConst, *BooleanConst, *NullConst, *TypedStringLit:
		return true
	case *BinaryOp:
		return isConstantPlanExpr(x.Left) && isConstantPlanExpr(x.Right)
	case *UnaryOp:
		return isConstantPlanExpr(x.Operand)
	case *CastExpr:
		return isConstantPlanExpr(x.Operand)
	case *IsBoolExpr:
		return isConstantPlanExpr(x.Operand)
	case *IsNullExpr:
		return isConstantPlanExpr(x.Operand)
	case *IsDistinctFromExpr:
		return isConstantPlanExpr(x.Left) && isConstantPlanExpr(x.Right)
	}
	return false
}

// evalConstantBool evaluates a constant boolean expression at plan time.
// Returns (result, ok=true) if evaluation succeeded, (false, false) if not constant. M0097-0003.
func evalConstantBool(e Expr) (bool, bool) {
	if b, ok := e.(*BooleanConst); ok {
		return b.Value, true
	}
	if n, ok := e.(*IsNullExpr); ok {
		if isConstantPlanExpr(n.Operand) {
			_, isNull := n.Operand.(*NullConst)
			result := isNull
			if n.Negated {
				result = !result
			}
			return result, true
		}
	}
	if b, ok := e.(*BinaryOp); ok {
		// Compare two integer constants at plan time.
		li, lok := b.Left.(*IntegerConst)
		ri, rok := b.Right.(*IntegerConst)
		if lok && rok {
			l, r := li.Value, ri.Value
			switch b.Op {
			case parser.OpLt:
				return l < r, true
			case parser.OpLe:
				return l <= r, true
			case parser.OpGt:
				return l > r, true
			case parser.OpGe:
				return l >= r, true
			case parser.OpEq:
				return l == r, true
			case parser.OpNe:
				return l != r, true
			}
		}
	}
	return false, false
}

// isTextLikePlannerType returns true for string-like types that can be compared
// with name type (implicitly cast to name for truncation). M0097-0003.
func isTextLikePlannerType(name string) bool {
	switch name {
	case "text", "varchar", "char", "bpchar", "character varying", "name", "unknown", "":
		return true
	}
	return false
}

// isUserDefinedPlannerType returns true for non-empty, non-builtin type names.
// Used to detect user-defined types (enums, domains) for implicit comparison cast.
// M0097-enum-cmp.
func isUserDefinedPlannerType(name string) bool {
	if name == "" || name == "unknown" {
		return false
	}
	switch name {
	case "text", "varchar", "char", "bpchar", "character varying",
		"name", "citext",
		"int2", "smallint", "int4", "integer", "int", "int8", "bigint",
		"serial", "smallserial", "bigserial",
		"float4", "real", "float8", "double precision", "double", "float",
		"numeric", "decimal",
		"bool", "boolean",
		"date", "time", "timetz", "timestamp", "timestamptz", "interval",
		"oid", "uuid", "pg_lsn", "xid", "xid8", "cid", "regproc",
		"bytea", "varbit", "bit", "json", "jsonb",
		"tid", "money":
		return false
	}
	return true
}

func groupExprName(e Expr) string {
	// PostgreSQL has exactly one implicit-column-label routine — FigureColname
	// (parse_target.c) — and grouping does not change it: `SELECT EXTRACT(year
	// FROM d), count(*) ... GROUP BY 1` labels the first column "extract", the
	// same as without the GROUP BY. goopg's targetMeta is that routine; this
	// used to be an independent mini-copy handling only ColumnRef and FuncCall,
	// so every other labelled node kind (ExtractExpr, CASE, typed literals,
	// scalar subqueries) silently degraded to "?column?" once a GROUP BY was
	// present. Delegate instead of duplicating. M0134-0156.
	name, _ := targetMeta(e, parser.ResTarget{})
	return name
}

// buildHavingParentCtx creates a parent resolveContext for EXISTS/subquery
// expressions inside a HAVING clause. It wraps agg.input with a havingAgg
// pointer so that resolveExpr, when encountering an aggregate function call
// whose key matches one of the outer query's aggregates, replaces it with an
// OuterColumnRef to the pre-computed aggregate output column. This prevents the
// "outer column ref X/idx=N out of range" error that occurs when the executor
// pushes the aggregate output row (which has fewer columns than the input) as
// the outer row for HAVING subqueries. M0097-0035.
func buildHavingParentCtx(agg *aggregateSurface) *resolveContext {
	return &resolveContext{
		table:    agg.input.table,
		alias:    agg.input.alias,
		schema:   agg.input.schema,
		bindings: agg.input.bindings,
		// M0146-0028: pulled-up derived tables stay nameable from HAVING
		// sublinks exactly as the bindings do.
		pulledDerived: agg.input.pulledDerived,
		cat:           agg.input.cat,
		parent:        agg.input.parent,
		havingAgg:     agg,
		// EX3-03 cut 1 (F5 audit): this parent carries HAVING subqueries,
		// so it inherits the scope's settings — a zero here would price
		// the subquery's search at 0.0 instead of the statement's budget.
		settings: agg.input.settings,
		// A-01(ii) cut 2: HAVING may hang a sublink (resolved via the
		// sublink planners off this context), so the statement scope
		// rides along field-by-field like the rest.
		rtScope: rtableScopeFrom(agg.input),
	}
}

// groupBySlotContested maps a target-list expression onto the GROUP BY slot it
// occupies, for the case where parserExprKey alone cannot say which one that is.
//
// It exists because parserExprKey is deliberately qualifier-blind — GROUP BY c
// has to satisfy SELECT t.c, and lower(c) has to satisfy lower(t.c), neither of
// which the parser can tell apart before column resolution (M0097-0003). The
// cost of that blindness is that every alias of a self-joined table collapses
// onto one key: with GROUP BY d1.d_year, d2.d_year both items hash to
// "c:d_year" and only the last keeps the slot, so the target list projects one
// alias's value for both.
//
// Two answers are tried, in this order:
//
//   - the qualified key, which is what actually distinguishes d1.d_year from
//     d2.d_year at parser level, and which covers computed keys (d1.y + 0) as
//     well as bare columns;
//   - failing that, for a bare column, the input-column map — this catches the
//     mixed spelling GROUP BY y, d2.y, where SELECT d1.y is the unqualified
//     item's column under a different spelling.
//
// Deliberately NOT tried: comparing resolved expressions against
// Aggregate.GroupExprs. Those are indexed against the aggregate's CHILD schema,
// which join reordering permutes, so a freshly resolved copy of the identical
// expression can carry a different ColumnRef.Index and read unequal — measured,
// not assumed (a d2.y whose group-key twin had been remapped from index 5 to 1).
//
// Returns found=false whenever it cannot place the expression; the caller then
// stops trusting the contested key rather than falling back to it. Aggregate
// calls are excluded — they are dispatched by aggregateByKey. M0125-0044.
func groupBySlotContested(e parser.Expr, agg *aggregateSurface) (int, bool) {
	if exprHasAggregate(e) {
		return 0, false
	}
	if slot, ok := agg.groupByExprQual[qualifiedGroupKey(e)]; ok {
		return slot, true
	}
	if cr, isColRef := e.(*parser.ColumnRef); isColRef {
		resolved, err := resolveColumnRef(cr, agg.input)
		if err != nil {
			return 0, false
		}
		col, isCol := resolved.(*ColumnRef)
		if !isCol {
			return 0, false
		}
		slot, ok := agg.groupByInputCol[col.Index]
		return slot, ok
	}
	return 0, false
}

// columnSlot is the column of the aggregate's output that has the input column
// col, or -1 if the column is not grouped.
func (agg *aggregateSurface) columnSlot(col *ColumnRef) int {
	if idx, ok := agg.groupByInputCol[col.Index]; ok {
		return idx
	}
	return agg.dependentSlot(col)
}

// dependentSlot is the output column for one that the GROUP BY key functionally
// determines, or -1.
// PostgreSQL SQL92 extension: when GROUP BY covers a primary key of some
// table, all other columns of that table are functionally determined and
// may appear in SELECT without being in GROUP BY or an aggregate. M0097-0003.
func (agg *aggregateSurface) dependentSlot(col *ColumnRef) int {
	if outIdx, alreadyAdded := agg.funcDepCols[col.Index]; alreadyAdded {
		return outIdx
	}
	// prunedInputCols short-circuits the proof for columns
	// remove_useless_groupby_columns dropped from the keys: parse analysis
	// already accepted them against the FULL group clause (PG's
	// check_functional_grouping), so pruning cannot invalidate them — and
	// the unique-index case proves nothing via the PK-only
	// isColumnFunctionallyDetermined. M0134-0001 S7.
	if !agg.prunedInputCols[col.Index] && !isColumnFunctionallyDetermined(col, agg) {
		return -1
	}
	// Lazily add this column as a passthrough in the Aggregate node.
	// The executor evaluates Passthrough expressions from the first row
	// of each group and appends them to the output row.
	outIdx := len(agg.node.schema)
	sc := SchemaColumn{Name: col.Name, Type: col.Type, SourceTableIdx: col.SourceTableIdx}
	agg.node.schema = append(agg.node.schema, sc)
	agg.output.schema = append(agg.output.schema, sc)
	// Passthrough expression references the child/input ColumnRef.
	agg.node.Passthrough = append(agg.node.Passthrough, col)
	// B-01c second cut: passthrough presence declines the
	// group-input target (walkPlanExprs omits it) — re-stamp
	// flips the payload to unknown. Payload-only, no plan change.
	stampAggregateInputTarget(agg.node, nil)
	agg.funcDepCols[col.Index] = outIdx
	return outIdx
}

// columnName is an input column as error messages name it ("table.col").
func (agg *aggregateSurface) columnName(col *ColumnRef) string {
	for _, b := range agg.input.bindings {
		if b.sourceIdx == col.SourceTableIdx {
			tbl := b.alias
			if tbl == "" {
				tbl = b.table.Name
			}
			name := col.Name
			if at := col.Index - b.offset; b.base != nil && at >= 0 && at < len(b.table.Columns) {
				name = b.table.Columns[at].Name
			}
			if tbl != "" {
				return tbl + "." + name
			}
			return name
		}
	}
	return col.Name
}

func resolveExprAfterAggregate(e parser.Expr, agg *aggregateSurface) (Expr, error) {
	n, err := resolveExprAfterAggregateNode(e, agg)
	if err == nil {
		n, err = castNode(agg.cat, n)
	}
	if err == nil && agg.input != nil {
		deduceParams(agg.input.cat, e, n)
	}
	return n, err
}

func resolveExprAfterAggregateNode(e parser.Expr, agg *aggregateSurface) (Expr, error) {
	// GROUPING(...) resolves to the aggregate output column buildAggregateStage
	// allocated for it: the bitmask depends only on which grouping set produced
	// the row, never on data, so the executor fills the column per set and the
	// projection reads it like any other. Checked before the group-key lookup
	// because a GroupingCall is not a grouping expression itself. M0125-0048.
	if gc, ok := e.(*parser.GroupingCall); ok {
		if r, err := resolveOuterAgg(gc, agg.input); r != nil || err != nil {
			return r, err
		}
		idx, found := agg.groupingCallCol[groupingCallKey(gc)]
		if !found {
			return nil, &PlanError{
				Pos:     gc.Pos(),
				Code:    "42803",
				Message: "arguments to GROUPING must be grouping expressions of the associated query level",
			}
		}
		return &ColumnRef{pos: gc.Pos(), Index: idx, Name: agg.output.schema[idx].Name, Type: agg.output.schema[idx].Type}, nil
	}
	e = withoutUsingAlias(e, agg.input)
	e, err := expandRowStars(e, agg.input)
	if err != nil {
		return nil, err
	}
	// A column of a relation is not one that a join has merged from it, unless both
	// are the same variable (flatten_join_alias_vars).
	if idx, ok := agg.groupSlot(e); ok {
		return &ColumnRef{pos: e.Pos(), Index: idx, Name: agg.output.schema[idx].Name, Type: agg.output.schema[idx].Type}, nil
	}
	if len(agg.groupByPruned) > 0 && agg.groupByPruned[boundGroupKey(e, agg.input)] {
		// It is grouped (check_ungrouped_columns), but it is a constant since a
		// subquery has been pulled up.
		if r, err := resolveExpr(e, agg.input); err == nil && !readsOwnRow(r) {
			return r, nil
		}
	}
	switch x := e.(type) {
	case *starItem:
		out, missing := agg.groupedColumns(x.value, 0)
		if missing != nil {
			return nil, &PlanError{Pos: x.Pos(), Code: "42803",
				Message: fmt.Sprintf("column %q must appear in the GROUP BY clause or be used in an aggregate function", agg.columnName(missing))}
		}
		return withPos(out, x.Pos()), nil
	case *parser.IntegerConst:
		return &IntegerConst{pos: x.Pos(), Value: x.Value}, nil
	case *parser.NumericConst:
		return &NumericConst{pos: x.Pos(), Value: x.Value}, nil
	case *parser.StringConst:
		return &StringConst{pos: x.Pos(), Value: x.Value, BitString: x.BitString, Type: literalType(x.BitString)}, nil
	case *parser.TypedStringLit:
		return &TypedStringLit{pos: x.Pos(), Type: x.Type, Value: x.Value}, nil
	case *parser.IntervalLit:
		return &IntervalLit{pos: x.Pos(), Value: x.Value, Unit: x.Unit, Qualified: x.Qualified, HasPrec: x.HasPrec, Prec: x.Prec, Typmod: x.Typmod, PreComputed: x.PreComputed, PreMonths: x.PreMonths, PreDays: x.PreDays, PreMicros: x.PreMicros}, nil
	case *parser.SubqueryExpr:
		return planSubqueryExpr(x, buildHavingParentCtx(agg))
	case *parser.ArraySubqueryExpr:
		return planArraySubqueryExpr(x, buildHavingParentCtx(agg))
	case *parser.FieldSelect:
		r, err := resolveFieldSelectAfterAggregate(x, agg)
		if err != nil {
			if call := fieldFunctionOf(x, err, agg.cat, func(a parser.Expr) (Expr, error) { return resolveExprAfterAggregate(a, agg) }); call != nil {
				return resolveExprAfterAggregate(call, agg)
			}
		}
		return r, err
	case *parser.CollateExpr:
		inner, err := resolveExprAfterAggregate(x.Operand, agg)
		if err != nil {
			return nil, err
		}
		return &CollateExpr{pos: x.Pos(), Operand: inner, CollationName: x.CollationName}, nil
	case *parser.InExpr:
		if x.Subquery == nil {
			return resolveInListAfterAggregate(x, agg)
		}
		return resolveInSubqueryAfterAggregate(x, agg)
	case *parser.ExistsExpr:
		return planExistsExpr(x, buildHavingParentCtx(agg))
	case *parser.LikeEscapePattern:
		// Mirrors the resolveExpr case: only ever the Right operand of a
		// LIKE/ILIKE BinaryOp. M0134-0070.
		pat, err := resolveExprAfterAggregate(x.Pattern, agg)
		if err != nil {
			return nil, err
		}
		esc, err := resolveExprAfterAggregate(x.Escape, agg)
		if err != nil {
			return nil, err
		}
		return &LikeEscapePattern{pos: x.Pos(), Pattern: pat, Escape: esc}, nil
	case *parser.IsNullExpr:
		operand, err := resolveExprAfterAggregate(x.Operand, agg)
		if err != nil {
			return nil, err
		}
		return &IsNullExpr{pos: x.Pos(), Operand: operand, Negated: x.Negated}, nil
	case *parser.IsBoolExpr:
		operand, err := resolveExprAfterAggregate(x.Operand, agg)
		if err != nil {
			return nil, err
		}
		return &IsBoolExpr{pos: x.Pos(), Operand: operand, TestTrue: x.TestTrue, TestFalse: x.TestFalse, Negated: x.Negated}, nil
	case *parser.IsDistinctFromExpr:
		if tree, err := rowComparisonAsBooleanTree(x); err != nil {
			return nil, err
		} else if tree != nil {
			return resolveExprAfterAggregate(tree, agg)
		}
		lv, err := resolveExprAfterAggregate(x.Left, agg)
		if err != nil {
			return nil, err
		}
		rv, err := resolveExprAfterAggregate(x.Right, agg)
		if err != nil {
			return nil, err
		}
		if err := checkArrayOperator(agg.cat, x.Pos(), parser.OpEq, lv, rv); err != nil {
			return nil, err
		}
		if err := coerceDistinct(agg.cat, x.Pos(), &lv, &rv); err != nil {
			return nil, err
		}
		lv, rv = coerceComparisonOperands(lv, rv)
		return newIsDistinct(x.Pos(), lv, rv, x.Negated), nil
	case *parser.RowExpr:
		row := &RowExpr{pos: x.Pos(), Constructor: true}
		for _, elem := range x.Elems {
			re, err := resolveExprAfterAggregate(elem, agg)
			if err != nil {
				return nil, err
			}
			row.Elems, row.Types = append(row.Elems, re), append(row.Types, exprType(re))
		}
		return row, nil
	case *parser.ExtractExpr:
		src, err := resolveExprAfterAggregate(x.Source, agg)
		if err != nil {
			return nil, err
		}
		e := &ExtractExpr{pos: x.Pos(), Field: x.Field, Source: src, SourceTypeName: exprType(src).Name}
		return e, checkExtract(e, agg.cat)
	case *parser.NullConst:
		return &NullConst{pos: x.Pos(), Type: unknownType()}, nil
	case *parser.BooleanConst:
		return &BooleanConst{pos: x.Pos(), Value: x.Value}, nil
	case *parser.ParamRef:
		return newParam(x, agg.input.cat), nil
	case *parser.CaseExpr:
		// Resolve each sub-expression through the aggregate surface so that
		// GROUP BY expressions inside the CASE are correctly remapped to the
		// aggregate output ColumnRefs. M0097-0035.
		return resolveCaseExprAfterAggregate(x, agg)
	case *parser.ColumnRef:
		resolved, err := resolveColumnRef(x, agg.input)
		if err != nil {
			return nil, err
		}
		// M0134-0025: a correlated (outer-level) reference is not part of this
		// query's grouping surface at all — PG's check_ungrouped_columns
		// (parse_agg.c) skips any Var with varlevelsup != 0. Return it
		// unchanged: no groupByInputCol/funcDepCols lookup, no Passthrough
		// registration, since that machinery proves LOCAL GROUP BY membership
		// only and OuterColumnRef.Index addresses ctx.OuterRows[Level], a
		// different address space than agg.input's local child schema.
		if oc, ok := resolved.(*OuterColumnRef); ok {
			return oc, nil
		}
		col, isCol := resolved.(*ColumnRef)
		if !isCol && isMergedColumn(x, agg.input) {
			// Its two columns may be grouped (flatten_join_alias_vars).
			out, missing := agg.groupedColumns(resolved, 0)
			if missing != nil {
				// The columns of the merged one have no position.
				return nil, &PlanError{Code: "42803",
					Message: fmt.Sprintf("column %q must appear in the GROUP BY clause or be used in an aggregate function", agg.columnName(missing))}
			}
			return out, nil
		}
		if name, ok := pulledOutputName(x, agg.input); ok && !isCol && !agg.groupByPruned[boundGroupKey(x, agg.input)] {
			return nil, &PlanError{Pos: x.Pos(), Code: "42803",
				Message: fmt.Sprintf("column %q must appear in the GROUP BY clause or be used in an aggregate function", name)}
		}
		if !isCol && !readsOwnRow(resolved) {
			return resolved, nil // a merged column or a row of an outer query
		}
		if !isCol {
			return agg.groupedWholeRow(x.Pos(), resolved, x.Column)
		}
		idx, ok := agg.groupByInputCol[col.Index]
		if !ok {
			if idx = agg.dependentSlot(col); idx >= 0 {
				return &ColumnRef{pos: x.Pos(), Index: idx, Name: agg.output.schema[idx].Name, Type: agg.output.schema[idx].Type}, nil
			}
			colName, ok := pulledOutputName(x, agg.input)
			if !ok {
				colName = agg.columnName(col)
			}
			return nil, &PlanError{
				Pos:     x.Pos(),
				Code:    "42803",
				Message: fmt.Sprintf("column %q must appear in the GROUP BY clause or be used in an aggregate function", colName),
			}
		}
		return &ColumnRef{pos: x.Pos(), Index: idx, Name: agg.output.schema[idx].Name, Type: agg.output.schema[idx].Type}, nil
	case *parser.BinaryOp:
		if tree, err := rowComparisonAsBooleanTree(x); err != nil {
			return nil, err
		} else if tree != nil {
			return resolveExprAfterAggregate(tree, agg)
		}
		l, err := resolveExprAfterAggregate(x.Left, agg)
		if err != nil {
			return nil, err
		}
		r, err := resolveExprAfterAggregate(x.Right, agg)
		if err != nil {
			return nil, err
		}
		if e, ok, err := resolveOverloadedOperator(agg.cat, x.Pos(), x.Op, l, r); ok || err != nil {
			return e, err
		}
		if err := checkArrayOperator(agg.cat, x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		}
		if ok, err := markRowCompareSublink(agg.cat, x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			// No operand coercion: the row is compared element by element.
			return &BinaryOp{pos: x.Pos(), Op: x.Op, Left: l, Right: r}, nil
		}
		l, r = overBaseType(agg.cat, l), overBaseType(agg.cat, r)
		if err := coerceLiterals(agg.cat, x.Pos(), operatorName(x.Op), &l, &r); err != nil {
			return nil, err
		}
		if isDateTimeComparison(x.Op) {
			l, r = coerceComparisonOperands(l, r)
		}
		if fc, ok := bitStringOpCall(x.Pos(), x.Op, l, r); ok {
			return fc, nil
		}
		if fc, ok := moneyArithCall(x.Pos(), x.Op, l, r); ok {
			return fc, nil
		}
		if e, ok, err := timeArithCall(x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			return e, nil
		}
		if e, ok, err := dateTimeLiteralCall(x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			return e, nil
		}
		if e, ok := rangeOpCall(agg.cat, x.Pos(), x.Op, l, r); ok {
			return e, nil
		}
		if x.Op == parser.OpConcat {
			l, r = coerceArrayLiterals(moneyConcatOperand(l), moneyConcatOperand(r))
		}
		l, r = coerceArithmeticOperands(x.Op, l, r)
		node := &BinaryOp{pos: x.Pos(), Op: x.Op, Left: l, Right: r}
		switch x.Op {
		case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
			node.ResultType = exprType(node).Name
		}
		return node, nil
	case *parser.UnaryOp:
		op, err := resolveExprAfterAggregate(x.Operand, agg)
		if err != nil {
			return nil, err
		}
		if e, ok, err := resolveOverloadedOperator(agg.cat, x.Pos(), x.Op, op); ok || err != nil {
			return e, err
		}
		op = overBaseType(agg.cat, op)
		if x.Op == parser.OpBitNot && isBitStringType(exprType(op)) {
			return &FuncCall{pos: x.Pos(), Name: "bitnot", Args: []Expr{op}, ReturnType: "bit", Operator: "~"}, nil
		}
		return &UnaryOp{pos: x.Pos(), Op: x.Op, Operand: op}, nil
	case *parser.CastExpr:
		if e, err := castArrayConstructor(agg.cat, x, func(e parser.Expr) (Expr, error) { return resolveExprAfterAggregate(e, agg) }); e != nil || err != nil {
			return e, err
		}
		// M0097-0003: emit CastExpr so the executor can coerce at runtime.
		operand, err := resolveExprAfterAggregate(x.Operand, agg)
		if err != nil {
			return nil, err
		}
		typeName := castTypeName(agg.cat, x.Type)
		typmod := encodeTypmod(typeName, x.Typmods)
		return resolveCast(agg.cat, x.Pos(), operand, typeName, typmod)
	case *parser.FuncCall:
		if x.Over != nil {
			return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "window functions must be planned via WindowAgg"}
		}
		if isAggregateFunc(x) || isUserAggregateFunc(x, agg.cat) {
			if r, err := resolveOuterAgg(x, agg.input); r != nil || err != nil {
				return r, err
			}
			k := aggregateCallKey(x)
			b, ok := agg.aggregateByKey[k]
			// M0125-0045: a contested key names no slot in particular —
			// several distinct calls share it and the blind map holds only
			// the last one written. The qualified key is what tells
			// count(d1.y) from count(d2.y); on a miss keep the blind
			// binding rather than failing.
			if agg.aggregateAmbiguous[k] {
				if qb, qok := agg.aggregateByKeyQual[qualifiedAggregateCallKey(x)]; qok {
					b, ok = qb, true
				}
			}
			if !ok {
				return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "aggregate call could not be resolved"}
			}
			// pg_typeof(agg(...)) after aggregate stage: fold to compile-time type
			// of the aggregate's output column. Keep FuncCall wrapper for column label.
			// M0097-0035.
			if strings.ToLower(x.Name.String()) == "pg_typeof" {
				typName := pgTypeofDisplayName(b.typ)
				return &FuncCall{pos: x.Pos(), Name: "pg_typeof", Args: []Expr{&StringConst{Value: typName}}}, nil
			}
			return &ColumnRef{pos: x.Pos(), Index: b.index, Name: agg.output.schema[b.index].Name, Type: b.typ}, nil
		}
		if e, ok, err := resolveRoutineCall(agg.cat, x, func(a parser.Expr) (Expr, error) { return resolveExprAfterAggregate(a, agg) }); ok || err != nil {
			return e, err
		}
		x = systemCall(x)
		// pg_typeof(non-agg-expr) in post-aggregate context: resolve arg and fold.
		if strings.ToLower(x.Name.String()) == "pg_typeof" && len(x.Args) == 1 {
			arg, err := resolveExprAfterAggregate(x.Args[0], agg)
			if err != nil {
				return nil, err
			}
			// A grouped whole-row reference keeps the relation's rowtype:
			// only the type is read, so take it from the pre-aggregation
			// resolution (M0149-0001h1a36).
			// Likewise a grouped column declared over a domain keeps the
			// domain type (M0149-0001h1a41).
			_, isCol := x.Args[0].(*parser.ColumnRef)
			_, isSub := x.Args[0].(*parser.ArraySubscriptExpr)
			if (isCol || isSub) && agg.input != nil {
				if pre, perr := resolveExpr(x.Args[0], agg.input); perr == nil {
					if row, ok := pre.(*RowExpr); ok && row.RowTypeOID != 0 {
						return foldPgTypeof(x.Pos(), pre), nil
					}
					if declaredDomainTypeOID(pre) != 0 {
						return foldPgTypeof(x.Pos(), pre), nil
					}
				}
			}
			return foldPgTypeof(x.Pos(), arg), nil
		}
		// pg_collation_for(ordered-set-agg(...) WITHIN GROUP (...)): the same
		// structural problem pg_typeof solves just above -- a compile-time
		// function wrapping an aggregate loses its argument to the aggregate
		// surface (isAggregateFunc branch above rewrites it to a bare,
		// collation-less ColumnRef before any fold could see the WITHIN GROUP
		// clause). Intercept on the RAW argument, mirroring resolveExpr's
		// aggregate-free sibling (planner.go:12787-ish). A decline here means
		// there was no pre-S20 fold in this post-aggregate resolver at all
		// (pg_collation_for went unhandled and fell to the generic FuncCall
		// case below, letting the executor's runtime approximation at
		// internal/executor/expr.go:8294-8320 evaluate it per-row) -- so
		// falling through unchanged IS the pre-S20 path here. M0134-0001 S20;
		// see docs/design/0134-0001-p8-ordered-set-agg-collation.md.
		if strings.ToLower(x.Name.String()) == "pg_collation_for" && len(x.Args) == 1 {
			if result, ok := foldPgCollationForWithinGroup(x.Args[0], agg.cat, agg.input, x.Pos()); ok {
				return &FuncCall{pos: x.Pos(), Name: "pg_collation_for", Args: []Expr{result}}, nil
			}
		}
		args := make([]Expr, 0, len(x.Args))
		for _, a := range x.Args {
			pa, err := resolveExprAfterAggregate(a, agg)
			if err != nil {
				return nil, err
			}
			args = append(args, pa)
		}
		varExp := false
		for _, v := range x.Variadic {
			if v {
				varExp = true
				break
			}
		}
		if x.Operator != nil {
			return resolveNamedOperator(agg.cat, x.Pos(), *x.Operator, args)
		}
		fc := &FuncCall{pos: x.Pos(), Name: x.Name.String(), Args: args, Star: x.Star, Variadic: varExp}
		rangeBoundCall(fc, agg.cat)
		if err := resolveMathCall(fc, x, agg.cat); err != nil {
			return nil, err
		}
		if err := coerceCommonArgs(agg.cat, fc); err != nil {
			return nil, err
		}
		regconfigArg(fc)
		if err := jsonFunctionArgs(fc, x, func(e parser.Expr) (Expr, error) { return resolveExprAfterAggregate(e, agg) }); err != nil {
			return nil, err
		}
		return fc, nil
	case *parser.ArraySubscriptExpr:
		return subscriptExpr(x, agg.cat, func(e parser.Expr) (Expr, error) { return resolveExprAfterAggregate(e, agg) })
	case *parser.ArrayConstructorExpr:
		// ARRAY[e1, e2, ...] after GROUP BY — resolve each element
		// through the post-aggregate surface (so group-by columns
		// resolve correctly) and emit as array_construct. M0097-0060.
		args := make([]Expr, len(x.Elements))
		for i, el := range x.Elements {
			r, err := resolveExprAfterAggregate(el, agg)
			if err != nil {
				return nil, err
			}
			args[i] = r
		}
		fc := &FuncCall{pos: x.Pos(), Name: "array_construct", Args: args}
		return fc, coerceCommonArgs(agg.cat, fc)
	case *parser.StarExpr:
		if x.Table == "" && x.Schema == "" {
			return nil, &PlanError{Pos: x.Pos(), Code: "42601", Message: "'*' is not allowed here"}
		}
		row, err := wholeRowOfStar(x, agg.input)
		if err != nil || !readsOwnRow(row) {
			return row, err
		}
		if _, ok := row.(*ColumnRef); ok {
			return resolveExprAfterAggregate(parser.NewColumnRef(x.Pos(), []string{x.Table}), agg)
		}
		return agg.groupedWholeRow(x.Pos(), row, x.Table)
	}
	if _, ok := e.(*parser.DefaultMarker); ok {
		return nil, &PlanError{Pos: e.Pos(), Code: "42601", Message: "DEFAULT is not allowed in this context"}
	}
	return nil, &PlanError{Pos: e.Pos(), Code: "0A000", Message: fmt.Sprintf("unsupported expression %T", e)}
}

func resolveTargetsAfterAggregate(targets []parser.ResTarget, agg *aggregateSurface) ([]Expr, Schema, error) {
	out := make([]Expr, 0, len(targets))
	schema := make(Schema, 0, len(targets))
	for _, t := range targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			// Expand * into concrete column refs using the aggregate input context,
			// then validate each column against the aggregate surface (GROUP BY or
			// functional dependency). This mirrors PostgreSQL's expandRTE + GROUP BY
			// column check. M0097-0099.
			expanded, expandedSchema, err := expandStarTarget(star, agg.input)
			if err != nil {
				return nil, nil, err
			}
			for i, colExpr := range expanded {
				cr := colExpr.(*ColumnRef)
				var outExpr Expr
				if outIdx, ok2 := agg.groupByInputCol[cr.Index]; ok2 {
					outExpr = &ColumnRef{pos: cr.pos, Index: outIdx, Name: agg.output.schema[outIdx].Name, Type: agg.output.schema[outIdx].Type}
				} else if outIdx, already := agg.funcDepCols[cr.Index]; already {
					outExpr = &ColumnRef{pos: cr.pos, Index: outIdx, Name: agg.output.schema[outIdx].Name, Type: agg.output.schema[outIdx].Type}
				} else if agg.prunedInputCols[cr.Index] || isColumnFunctionallyDetermined(cr, agg) {
					outIdx := len(agg.node.schema)
					sc := SchemaColumn{Name: cr.Name, Type: cr.Type, SourceTableIdx: cr.SourceTableIdx}
					agg.node.schema = append(agg.node.schema, sc)
					agg.output.schema = append(agg.output.schema, sc)
					agg.node.Passthrough = append(agg.node.Passthrough, cr)
					// B-01c second cut: passthrough presence declines the
					// group-input target (walkPlanExprs omits it) — re-stamp
					// flips the payload to unknown. Payload-only, no plan change.
					stampAggregateInputTarget(agg.node, nil)
					agg.funcDepCols[cr.Index] = outIdx
					outExpr = &ColumnRef{pos: cr.pos, Index: outIdx, Name: sc.Name, Type: sc.Type}
				} else {
					colName := cr.Name
					for _, b := range agg.input.bindings {
						if b.sourceIdx == cr.SourceTableIdx {
							tbl := b.alias
							if tbl == "" {
								tbl = b.table.Name
							}
							if tbl != "" {
								colName = tbl + "." + cr.Name
							}
							break
						}
					}
					return nil, nil, &PlanError{
						Pos:     cr.pos,
						Code:    "42803",
						Message: fmt.Sprintf("column %q must appear in the GROUP BY clause or be used in an aggregate function", colName),
					}
				}
				out = append(out, outExpr)
				schema = append(schema, SchemaColumn{Name: expandedSchema[i].Name, Type: expandedSchema[i].Type})
			}
			continue
		}
		e, err := resolveExprAfterAggregate(t.Expr, agg)
		if err != nil {
			return nil, nil, err
		}
		name, typ := targetMeta(e, t)
		out = append(out, e)
		schema = append(schema, SchemaColumn{Name: name, Type: typ})
	}
	return out, schema, nil
}

func resolveExprForWindowInput(e parser.Expr, inputCtx *resolveContext, agg *aggregateSurface) (Expr, error) {
	if agg == nil {
		return resolveExpr(e, inputCtx)
	}
	return resolveExprAfterAggregate(e, agg)
}

func resolveExprAfterWindow(e parser.Expr, win *windowSurface) (Expr, error) {
	n, err := resolveExprAfterWindowNode(e, win)
	if err != nil {
		return nil, err
	}
	return castNode(win.input.cat, n)
}

func resolveExprAfterWindowNode(e parser.Expr, win *windowSurface) (Expr, error) {
	if !parserExprHasWindowFunc(e) {
		return resolveExprForWindowInput(e, win.input, win.agg)
	}
	e, err := expandRowStars(e, win.input)
	if err != nil {
		return nil, err
	}
	switch x := e.(type) {
	case *parser.BinaryOp:
		if tree, err := rowComparisonAsBooleanTree(x); err != nil {
			return nil, err
		} else if tree != nil {
			return resolveExprAfterWindow(tree, win)
		}
		l, err := resolveExprAfterWindow(x.Left, win)
		if err != nil {
			return nil, err
		}
		r, err := resolveExprAfterWindow(x.Right, win)
		if err != nil {
			return nil, err
		}
		if e, ok, err := resolveOverloadedOperator(win.input.cat, x.Pos(), x.Op, l, r); ok || err != nil {
			return e, err
		}
		if ok, err := markRowCompareSublink(win.input.cat, x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			// No operand coercion: the row is compared element by element.
			return &BinaryOp{pos: x.Pos(), Op: x.Op, Left: l, Right: r}, nil
		}
		l, r = overBaseType(win.input.cat, l), overBaseType(win.input.cat, r)
		if err := coerceLiterals(win.input.cat, x.Pos(), operatorName(x.Op), &l, &r); err != nil {
			return nil, err
		}
		if isDateTimeComparison(x.Op) {
			l, r = coerceComparisonOperands(l, r)
		}
		if fc, ok := bitStringOpCall(x.Pos(), x.Op, l, r); ok {
			return fc, nil
		}
		if fc, ok := moneyArithCall(x.Pos(), x.Op, l, r); ok {
			return fc, nil
		}
		if e, ok, err := timeArithCall(x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			return e, nil
		}
		if e, ok, err := dateTimeLiteralCall(x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			return e, nil
		}
		if e, ok := rangeOpCall(win.input.cat, x.Pos(), x.Op, l, r); ok {
			return e, nil
		}
		if x.Op == parser.OpConcat {
			l, r = coerceArrayLiterals(moneyConcatOperand(l), moneyConcatOperand(r))
		}
		l, r = coerceArithmeticOperands(x.Op, l, r)
		node := &BinaryOp{pos: x.Pos(), Op: x.Op, Left: l, Right: r}
		switch x.Op {
		case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
			node.ResultType = exprType(node).Name
		}
		return node, nil
	case *parser.UnaryOp:
		op, err := resolveExprAfterWindow(x.Operand, win)
		if err != nil {
			return nil, err
		}
		if e, ok, err := resolveOverloadedOperator(win.input.cat, x.Pos(), x.Op, op); ok || err != nil {
			return e, err
		}
		op = overBaseType(win.input.cat, op)
		if x.Op == parser.OpBitNot && isBitStringType(exprType(op)) {
			return &FuncCall{pos: x.Pos(), Name: "bitnot", Args: []Expr{op}, ReturnType: "bit", Operator: "~"}, nil
		}
		return &UnaryOp{pos: x.Pos(), Op: x.Op, Operand: op}, nil
	case *parser.CastExpr:
		if e, err := castArrayConstructor(win.input.cat, x, func(e parser.Expr) (Expr, error) { return resolveExprAfterWindow(e, win) }); e != nil || err != nil {
			return e, err
		}
		// M0097-0003: emit CastExpr so the executor can coerce at runtime.
		operand, err := resolveExprAfterWindow(x.Operand, win)
		if err != nil {
			return nil, err
		}
		typeName := castTypeName(win.input.cat, x.Type)
		typmod := encodeTypmod(typeName, x.Typmods)
		return resolveCast(win.input.cat, x.Pos(), operand, typeName, typmod)
	case *parser.ExtractExpr:
		src, err := resolveExprAfterWindow(x.Source, win)
		if err != nil {
			return nil, err
		}
		e := &ExtractExpr{pos: x.Pos(), Field: x.Field, Source: src, SourceTypeName: exprType(src).Name}
		return e, checkExtract(e, win.input.cat)
	case *parser.CaseExpr:
		out := &CaseExpr{pos: x.Pos(), PlaceHolder: x.PlaceHolder}
		if x.Operand != nil {
			op, err := resolveExprAfterWindow(x.Operand, win)
			if err != nil {
				return nil, err
			}
			out.Operand = op
		}
		for _, w := range x.Whens {
			when, err := resolveExprAfterWindow(w.When, win)
			if err != nil {
				return nil, err
			}
			if x.Operand == nil {
				if err := coerceToBoolean(win.input.cat, &when, "CASE/WHEN"); err != nil {
					return nil, err
				}
			}
			then, err := resolveExprAfterWindow(w.Then, win)
			if err != nil {
				return nil, err
			}
			out.Whens = append(out.Whens, CaseWhen{When: when, Then: then})
		}
		if x.Else != nil {
			els, err := resolveExprAfterWindow(x.Else, win)
			if err != nil {
				return nil, err
			}
			out.Else = els
		}
		if err := coerceCaseLiterals(win.input.cat, out); err != nil {
			return nil, err
		}
		coerceCaseOperands(out)
		return out, coerceCaseResults(win.input.cat, out)
	case *parser.FuncCall:
		if x.Over != nil {
			k := windowCallKey(x)
			b, ok := win.windowByKey[k]
			if !ok {
				return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "window call could not be resolved"}
			}
			return &ColumnRef{pos: x.Pos(), Index: b.index, Name: win.output.schema[b.index].Name, Type: b.typ}, nil
		}
		if e, ok, err := resolveRoutineCall(win.input.cat, x, func(a parser.Expr) (Expr, error) { return resolveExprAfterWindow(a, win) }); ok || err != nil {
			return e, err
		}
		x = systemCall(x)
		args := make([]Expr, 0, len(x.Args))
		for _, a := range x.Args {
			pa, err := resolveExprAfterWindow(a, win)
			if err != nil {
				return nil, err
			}
			args = append(args, pa)
		}
		if x.Operator != nil {
			return resolveNamedOperator(win.input.cat, x.Pos(), *x.Operator, args)
		}
		if x.Name.String() == "pg_typeof" && len(args) == 1 {
			return foldPgTypeof(x.Pos(), args[0]), nil
		}
		fc := &FuncCall{pos: x.Pos(), Name: x.Name.String(), Args: args, Star: x.Star}
		rangeBoundCall(fc, win.input.cat)
		if err := resolveMathCall(fc, x, win.input.cat); err != nil {
			return nil, err
		}
		if err := coerceCommonArgs(win.input.cat, fc); err != nil {
			return nil, err
		}
		regconfigArg(fc)
		if err := jsonFunctionArgs(fc, x, func(e parser.Expr) (Expr, error) { return resolveExprAfterWindow(e, win) }); err != nil {
			return nil, err
		}
		return fc, nil
	case *parser.InExpr:
		if cmp, ok := oneElementInAsComparison(x); ok {
			return resolveExprAfterWindow(cmp, win)
		}
		op, err := resolveExprAfterWindow(x.Operand, win)
		if err != nil {
			return nil, err
		}
		list := make([]Expr, 0, len(x.List))
		for _, item := range x.List {
			r, err := resolveExprAfterWindow(item, win)
			if err != nil {
				return nil, err
			}
			list = append(list, r)
		}
		if x.Subquery != nil {
			return planInExpr(x, win.input)
		}
		out := &InExpr{pos: x.Pos(), Operand: op, Negated: x.Negated, NotEqualAny: x.NotEqualAny, AnyOp: x.AnyOp, AllOp: x.AllOp, List: list, Quantified: x.Quantified, SplicedArray: x.SplicedArray}
		spliceCastArray(x, out)
		if err := coerceListLiterals(win.input.cat, out); err != nil {
			return nil, err
		}
		return coerceInList(out), nil
	case *parser.IsNullExpr:
		operand, err := resolveExprAfterWindow(x.Operand, win)
		if err != nil {
			return nil, err
		}
		return &IsNullExpr{pos: x.Pos(), Operand: operand, Negated: x.Negated}, nil
	case *parser.IsBoolExpr:
		operand, err := resolveExprAfterWindow(x.Operand, win)
		if err != nil {
			return nil, err
		}
		return &IsBoolExpr{pos: x.Pos(), Operand: operand, TestTrue: x.TestTrue, TestFalse: x.TestFalse, Negated: x.Negated}, nil
	case *parser.IsDistinctFromExpr:
		if tree, err := rowComparisonAsBooleanTree(x); err != nil {
			return nil, err
		} else if tree != nil {
			return resolveExprAfterWindow(tree, win)
		}
		lv, err := resolveExprAfterWindow(x.Left, win)
		if err != nil {
			return nil, err
		}
		rv, err := resolveExprAfterWindow(x.Right, win)
		if err != nil {
			return nil, err
		}
		if err := coerceDistinct(win.input.cat, x.Pos(), &lv, &rv); err != nil {
			return nil, err
		}
		lv, rv = coerceComparisonOperands(lv, rv)
		return newIsDistinct(x.Pos(), lv, rv, x.Negated), nil
	}
	if c, err := resolvedOperands(e, func(a parser.Expr) (Expr, error) { return resolveExprAfterWindow(a, win) }); c != nil || err != nil {
		if err != nil {
			return nil, err
		}
		return resolveExpr(c, win.input)
	}
	return resolveExprForWindowInput(e, win.input, win.agg)
}

// resolvedOperands copies e with its operands resolved, for the expressions that
// need nothing else from the surface they are read from. It is nil for others.
func resolvedOperands(e parser.Expr, resolve func(parser.Expr) (Expr, error)) (parser.Expr, error) {
	var err error
	operand := func(a parser.Expr) parser.Expr {
		if a == nil || err != nil {
			return a
		}
		v, verr := resolve(a)
		if verr != nil {
			err = verr
			return a
		}
		return &starItem{Expr: a, value: v}
	}
	all := func(in []parser.Expr) []parser.Expr {
		out := make([]parser.Expr, len(in))
		for i, a := range in {
			out[i] = operand(a)
		}
		return out
	}
	switch x := e.(type) {
	case *parser.ArrayConstructorExpr:
		c := *x
		c.Elements = all(x.Elements)
		return &c, err
	case *parser.RowExpr:
		c := *x
		c.Elems = all(x.Elems)
		return &c, err
	case *parser.CollateExpr:
		c := *x
		c.Operand = operand(x.Operand)
		return &c, err
	case *parser.LikeEscapePattern:
		c := *x
		c.Pattern, c.Escape = operand(x.Pattern), operand(x.Escape)
		return &c, err
	case *parser.FieldSelect:
		c := *x
		c.Arg = operand(x.Arg)
		return &c, err
	case *parser.ArraySubscriptExpr:
		c := *x
		c.Index, c.Upper = operand(x.Index), operand(x.Upper)
		if inner, ok := x.Base.(*parser.ArraySubscriptExpr); ok && err == nil { // all subscripts are one call
			c.Base, err = resolvedOperands(inner, resolve)
		} else {
			c.Base = operand(x.Base)
		}
		return &c, err
	}
	return nil, nil
}

func resolveTargetsAfterWindow(targets []parser.ResTarget, win *windowSurface) ([]Expr, Schema, error) {
	out := make([]Expr, 0, len(targets))
	schema := make(Schema, 0, len(targets))
	for _, t := range targets {
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			exprList, cols, err := expandStarTarget(star, win.input)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, exprList...)
			schema = append(schema, cols...)
			continue
		}
		e, err := resolveExprAfterWindow(t.Expr, win)
		if err != nil {
			return nil, nil, err
		}
		name, typ := targetMeta(e, t)
		out = append(out, e)
		schema = append(schema, SchemaColumn{Name: name, Type: typ})
	}
	return out, schema, nil
}

// resolveInListAfterAggregate is planInExpr's list form over the aggregate
// output (M0146-0143): `sum(b) IN (3, 4)` after GROUP BY resolves its
// operand and items through the aggregate surface, as every other
// post-aggregate expression does. The subquery form keeps planInExpr with the
// HAVING-parent context. The one-element rewrite is planInExpr's own
// (transformAExprIn: `x IN (c)` is `x = c`).
func resolveInListAfterAggregate(x *parser.InExpr, agg *aggregateSurface) (Expr, error) {
	if cmp, ok := oneElementInAsComparison(x); ok {
		return resolveExprAfterAggregate(cmp, agg)
	}
	op, err := resolveExprAfterAggregate(x.Operand, agg)
	if err != nil {
		return nil, err
	}
	out := &InExpr{pos: x.Pos(), Operand: op, Negated: x.Negated, NotEqualAny: x.NotEqualAny, AnyOp: x.AnyOp, AllOp: x.AllOp,
		Quantified: x.Quantified, SplicedArray: x.SplicedArray}
	out.List = make([]Expr, len(x.List))
	for i, e := range x.List {
		r, err := resolveExprAfterAggregate(e, agg)
		if err != nil {
			return nil, err
		}
		out.List[i] = r
	}
	if err := checkAnyAllArrayOperand(x, out.List); err != nil {
		return nil, err
	}
	if err := checkArrayList(agg.cat, x, op, out.List); err != nil {
		return nil, err
	}
	spliceCastArray(x, out)
	if err := coerceListLiterals(agg.cat, out); err != nil {
		return nil, err
	}
	return coerceInList(out), nil
}

// resolveInSubqueryAfterAggregate is planInExpr's subquery form over the
// aggregate output (M0146-0143). The left operand belongs to THIS query level,
// so it resolves through the aggregate surface (`sum(b) IN (SELECT ...)`,
// regress subselect's `(1 = any(array_agg(f1))) = any (select false)`); only
// the subquery body is planned in the HAVING-parent context, where this
// level's grouped columns and aggregates are outer references. planInExpr
// resolved the operand in that parent context as well, which names a level
// that does not exist from here ("outer column ref ... out of range").
func resolveInSubqueryAfterAggregate(x *parser.InExpr, agg *aggregateSurface) (Expr, error) {
	ctx := buildHavingParentCtx(agg)
	if ctx == nil || ctx.cat == nil {
		return planInExpr(x, ctx)
	}
	op, err := resolveExprAfterAggregate(x.Operand, agg)
	if err != nil {
		return nil, err
	}
	inner, err := planSelectWithParent(x.Subquery, ctx.cat, ctx, ctx.settings, rtableScopeFrom(ctx))
	if err != nil {
		return nil, err
	}
	if op, err = checkAnySublink(x, ctx.cat, op, inner); err != nil {
		return nil, err
	}
	op, inner = coerceAnySublink(op, inner)
	return &InExpr{pos: x.Pos(), Operand: op, Negated: x.Negated, NotEqualAny: x.NotEqualAny, AnyOp: x.AnyOp, AllOp: x.AllOp,
		Plan: inner, Subquery: x.Subquery, IsNonCorrelated: !planHasOuterRef(inner)}, nil
}

// walkExpr visits every function call of ONE query level in e: it descends
// every expression node that can hold one, but never a subquery (SubqueryExpr,
// ExistsExpr, an IN's subquery, ARRAY(SELECT ...)), whose calls belong to
// the inner query level.
//
// M0146-0143: the walk used to stop at CASE, IN lists, EXTRACT, COLLATE,
// row/array/subscript/field expressions and the window spec, so an
// aggregate written only there (`case when sum(b) > 2 then 1 end`, `rank()
// over (order by sum(b))` — TPC-DS Q70) was never collected and the
// aggregate stage failed "aggregate call could not be resolved". PG's
// transformAggregateCall registers every Aggref at its query level wherever
// it is written (parse_agg.c). A FuncCall's FILTER and its own ORDER BY stay
// unwalked: an aggregate there is an error PG raises separately
// ("aggregate functions are not allowed in FILTER", nested aggregates).
func walkExpr(e parser.Expr, fn func(*parser.FuncCall) error) error {
	walkAll := func(es []parser.Expr) error {
		for _, c := range es {
			if err := walkExpr(c, fn); err != nil {
				return err
			}
		}
		return nil
	}
	switch x := e.(type) {
	case *parser.CaseExpr:
		if err := walkExpr(x.Operand, fn); err != nil {
			return err
		}
		for _, w := range x.Whens {
			if err := walkExpr(w.When, fn); err != nil {
				return err
			}
			if err := walkExpr(w.Then, fn); err != nil {
				return err
			}
		}
		return walkExpr(x.Else, fn)
	case *parser.InExpr:
		if err := walkExpr(x.Operand, fn); err != nil {
			return err
		}
		return walkAll(x.List)
	case *parser.ExtractExpr:
		return walkExpr(x.Source, fn)
	case *parser.CollateExpr:
		return walkExpr(x.Operand, fn)
	case *parser.LikeEscapePattern:
		if err := walkExpr(x.Pattern, fn); err != nil {
			return err
		}
		return walkExpr(x.Escape, fn)
	case *parser.SimilarToPattern:
		if err := walkExpr(x.Left, fn); err != nil {
			return err
		}
		return walkExpr(x.Pattern, fn)
	case *parser.FieldSelect:
		return walkExpr(x.Arg, fn)
	case *parser.RowExpr:
		return walkAll(x.Elems)
	case *parser.ArraySubscriptExpr:
		if err := walkExpr(x.Base, fn); err != nil {
			return err
		}
		if err := walkExpr(x.Index, fn); err != nil {
			return err
		}
		return walkExpr(x.Upper, fn)
	case *parser.ArrayConstructorExpr:
		return walkAll(x.Elements)
	case *parser.BinaryOp:
		if err := walkExpr(x.Left, fn); err != nil {
			return err
		}
		return walkExpr(x.Right, fn)
	case *parser.UnaryOp:
		return walkExpr(x.Operand, fn)
	case *parser.CastExpr:
		return walkExpr(x.Operand, fn)
	case *parser.IsNullExpr:
		return walkExpr(x.Operand, fn)
	case *parser.IsBoolExpr:
		return walkExpr(x.Operand, fn)
	case *parser.IsDistinctFromExpr:
		if err := walkExpr(x.Left, fn); err != nil {
			return err
		}
		return walkExpr(x.Right, fn)
	case *parser.FuncCall:
		if err := fn(x); err != nil {
			return err
		}
		for _, a := range x.Args {
			if err := walkExpr(a, fn); err != nil {
				return err
			}
		}
		if x.Over != nil {
			return walkWindowDef(x.Over, fn)
		}
	case *parser.IndirectionStar:
		return walkExpr(x.Source, fn)
	}
	return nil
}

// walkWindowDef walks a window definition's PARTITION BY and ORDER BY — part
// of the query level that owns the window (transformWindowDefinitions runs
// in the query's own parse state, so an aggregate there is the query's).
func walkWindowDef(w *parser.WindowDef, fn func(*parser.FuncCall) error) error {
	if w == nil {
		return nil
	}
	for _, p := range w.PartitionBy {
		if err := walkExpr(p, fn); err != nil {
			return err
		}
	}
	for _, o := range w.OrderBy {
		if err := walkExpr(o.Expr, fn); err != nil {
			return err
		}
	}
	return nil
}

func isAggregateFunc(fc *parser.FuncCall) bool {
	// Window functions (with OVER clause) are NOT aggregates.
	if fc.Over != nil {
		return false
	}
	return isAggregateFuncName(fc)
}

// isAggregateFuncName is isAggregateFunc's standard-aggregate name
// classification, factored out so buildWindowFunc's default arm
// (M0134-0022b) can reuse the exact same "complete" name set without a
// 7th stale copy (docs/design/m0134-0022-window-aggregate-gates.md).
// A window aggregate call necessarily has fc.Over != nil, which
// isAggregateFunc's guard above treats as "not an aggregate" for its
// own callers (GROUP BY/HAVING collection, where a window function must
// never be mistaken for a plain aggregate) — this helper skips that
// guard so it can also answer "is name an aggregate at all" for the
// window-function gate.
func isAggregateFuncName(fc *parser.FuncCall) bool {
	name := strings.ToLower(fc.Name.Name)
	// Ordered-set / hypothetical-set aggregates: rank, dense_rank, cume_dist,
	// percent_rank are aggregate functions ONLY when WITHIN GROUP is present;
	// otherwise they are window functions. M0097-0035.
	if len(fc.WithinGroup) > 0 {
		switch name {
		case "rank", "dense_rank", "cume_dist", "percent_rank":
			return true
		}
	}
	switch name {
	case "count", "sum", "avg", "min", "max",
		// Statistical aggregates (M0097-0007)
		"var_pop", "var_samp", "variance",
		"stddev_pop", "stddev_samp", "stddev",
		"corr", "covar_pop", "covar_samp",
		"regr_count", "regr_sxx", "regr_syy", "regr_sxy",
		"regr_avgx", "regr_avgy", "regr_r2",
		"regr_slope", "regr_intercept",
		// Boolean aggregates
		"bool_and", "bool_or", "every",
		// Bitwise aggregates
		"bit_and", "bit_or", "bit_xor",
		// Miscellaneous aggregates
		"string_agg", "array_agg", "json_agg", "jsonb_agg",
		"json_agg_strict", "jsonb_agg_strict",
		"json_object_agg", "json_object_agg_strict", "json_object_agg_unique", "json_object_agg_unique_strict",
		"jsonb_object_agg", "jsonb_object_agg_strict", "jsonb_object_agg_unique", "jsonb_object_agg_unique_strict",
		"xmlagg", "any_value",
		// Ordered-set aggregates (only aggregate form, not window)
		"percentile_cont", "percentile_disc", "mode":
		return true
	}
	return false
}

func exprHasAggregate(e parser.Expr) bool {
	found := false
	_ = walkExpr(e, func(fc *parser.FuncCall) error {
		if isAggregateFunc(fc) {
			found = true
		}
		return nil
	})
	return found
}

// firstAggregatePos returns the Pos (0-based byte offset) of the first
// aggregate function call found in e via pre-order walkExpr traversal, or -1
// if none. Mirrors PG's check_agglevels_walker
// (postgres/src/backend/parser/parse_agg.c), which reports the first Aggref at
// an illegal level via parser_errposition(pstate, agg->location) — the caret
// points at the offending aggregate, not the clause root that contains it.
func firstAggregatePos(e parser.Expr) int {
	pos := -1
	_ = walkExpr(e, func(fc *parser.FuncCall) error {
		if pos < 0 && isAggregateFunc(fc) {
			pos = fc.Pos()
		}
		return nil
	})
	return pos
}

// exprLocationPos returns the leftmost token location of a raw parse
// expression, mirroring PG's exprLocation (postgres/src/backend/nodes/
// nodeFuncs.c:1384). For a binary op PG returns the leftmost of the operator
// location and the left operand's location; for a cast the leftmost of the
// operand and the cast separator; in practice that is the leftmost leaf token
// (the left operand, which always precedes the operator/separator). Used where
// the caret must point at the expression's start, e.g. "in an aggregate with
// DISTINCT, ORDER BY expressions must appear in argument list" (parse_clause.c:
// parser_errposition(pstate, exprLocation(tle->expr))). M0134-0001 P3b.
// ExprLocation is exprLocationPos for other packages.
func ExprLocation(e parser.Expr) int { return exprLocationPos(e) }

func exprLocationPos(e parser.Expr) int {
	switch x := e.(type) {
	case *parser.BinaryOp:
		if lp := exprLocationPos(x.Left); lp >= 0 {
			return lp
		}
		return x.Pos()
	case *parser.UnaryOp:
		if lp := exprLocationPos(x.Operand); lp >= 0 && (x.Pos() < 0 || lp < x.Pos()) {
			return lp
		}
		return x.Pos()
	case *parser.CastExpr:
		if lp := exprLocationPos(x.Operand); lp >= 0 {
			return lp
		}
		return x.Pos()
	case *parser.CollateExpr:
		if lp := exprLocationPos(x.Operand); lp >= 0 {
			return lp
		}
		return x.Pos()
	default:
		return e.Pos()
	}
}

// exprHasUserAggregate returns true if the expression contains a call to a
// user-defined aggregate registered in cat.
func exprHasUserAggregate(e parser.Expr, cat catalog.Catalog) bool {
	if cat == nil {
		return false
	}
	found := false
	_ = walkExpr(e, func(fc *parser.FuncCall) error {
		if isUserAggregateFunc(fc, cat) {
			found = true
		}
		return nil
	})
	return found
}

func parserExprHasWindowFunc(e parser.Expr) bool {
	found := false
	_ = walkExpr(e, func(fc *parser.FuncCall) error {
		if fc.Over != nil {
			found = true
		}
		return nil
	})
	return found
}

// planExprContentKey returns a content-based string key for a planner Expr,
// used to compare resolved expressions for aggregate state-sharing equality. M0097-0035.
//
// Two calls that key equal are given one SharedStateSlot, and the executor
// then runs sfunc ONCE for the group and copies the leader's finished state to
// every follower (operators_join_agg.go:1699-1760). A key collision is
// therefore a wrong answer, not a lost optimisation — the M0097-0032 shape,
// where a dropped FILTER made a filtered count report the unfiltered total.
//
// M0125-0024 replaced this function's own 4-of-32-arm type switch with
// exprwalk.go's identity driver. Its `default:` returned `fmt.Sprintf("%T", e)`
// — the type name alone — so any two distinct expressions of one unenumerated
// type collided: `ua(a + b)` and `ua(a - b)` shared a slot, as did any two
// *CaseExpr or *CastExpr arguments.
//
// FAIL-CLOSED DIRECTION: an undecidable expression (an inner plan, or a type
// the primitive has never been taught) must NEVER share. Keying it by pointer
// keeps the one legitimate case — the same node reached twice — while making
// two distinct nodes distinct. See docs/design/0125-0024-*.md §3.1.
func planExprContentKey(e Expr) string {
	if e == nil {
		return "<nil>"
	}
	if k, ok := exprIdentityKey(e, scopeVeto); ok {
		return k
	}
	return fmt.Sprintf("opaque:%T:%p", e, e)
}

func aggregateCallKey(fc *parser.FuncCall) string {
	b := strings.Builder{}
	b.WriteString(fc.Name.String())
	b.WriteString("|")
	if fc.Star {
		b.WriteString("*")
	}
	if fc.Distinct {
		b.WriteString("distinct|")
	}
	for _, a := range fc.Args {
		b.WriteString(parserExprKey(a))
		b.WriteString("|")
	}
	// FILTER (WHERE ...) must be part of the dedup key: `count(*)` and
	// `count(*) FILTER (WHERE p)` are distinct aggregates. Omitting it
	// collapsed them onto one slot, so the filtered count silently
	// reported the unfiltered total (e.g. sysviews pg_hba_file_rules
	// `count(*) FILTER (WHERE error IS NOT NULL)`). M0097-0032.
	//
	// M0125-0009 generalised that one-off fix: funcCallTailKey folds in FILTER
	// *and* the other content this key used to drop (OVER, the in-argument
	// ORDER BY, WITHIN GROUP, VARIADIC), which collapsed e.g.
	// `string_agg(x, ',' ORDER BY a)` with `string_agg(x, ',' ORDER BY b)`.
	b.WriteString(funcCallTailKey(fc))
	return b.String()
}

func buildAggregateCall(fc *parser.FuncCall, inputCtx *resolveContext, cat catalog.Catalog) (AggregateCall, error) {
	if fc.ArgNames != nil && len(fc.WithinGroup) == 0 {
		if _, err := bindRoutineCall(cat, funcCallAsWritten(fc), func(a parser.Expr) (Expr, error) { return resolveExpr(a, inputCtx) }); err != nil {
			return AggregateCall{}, err
		}
		return AggregateCall{}, &PlanError{Pos: fc.Pos(), Code: "0A000", Message: "aggregates cannot use named arguments"}
	}
	name := strings.ToLower(fc.Name.Name)
	// Resolve the FILTER (WHERE ...) predicate up front so every return path
	// below carries it — including count(*) and zero-arg aggregates, which
	// otherwise silently dropped the filter (e.g. `count(*) FILTER (WHERE c)`
	// counted every row). M0097-0007 / M0097-0032.
	var filterExpr Expr
	if fc.Filter != nil {
		// Check for aggregates in FILTER before resolveExpr to produce the correct PG
		// error message. PG distinguishes two cases (M0097-0124 / M0097-0125):
		//   • top-level aggregate with agg in FILTER → "not allowed in FILTER"
		//   • agg inside a scalar subquery whose FILTER contains another agg →
		//     "aggregate function calls cannot be nested"
		// The distinction maps to whether the current resolve context is a subquery
		// (inputCtx.parent != nil).
		if exprHasAggregate(fc.Filter) {
			msg := "aggregate functions are not allowed in FILTER"
			if inputCtx != nil && inputCtx.parent != nil {
				msg = "aggregate function calls cannot be nested"
			}
			return AggregateCall{}, &PlanError{Pos: firstAggregatePos(fc.Filter), Code: "42803", Message: msg}
		}
		var ferr error
		filterExpr, ferr = resolveExpr(fc.Filter, inputCtx)
		if ferr == nil {
			ferr = coerceToBoolean(cat, &filterExpr, "FILTER")
		}
		if ferr != nil {
			return AggregateCall{}, ferr
		}
	}
	// An aggregate of a user is found by the argument types; ua is nil for a
	// built-in one. userArgs and userSorted are its resolved arguments.
	var ua *catalog.UserAggregate
	var userType catalog.Type
	var userArgs, userSorted []Expr
	if cat != nil && len(cat.UserAggregatesNamed(fc.Name)) > 0 {
		for _, a := range fc.Args {
			e, err := resolveExpr(a, inputCtx)
			if err != nil {
				return AggregateCall{}, err
			}
			userArgs = append(userArgs, e)
		}
		for _, sb := range fc.WithinGroup {
			e, err := resolveExpr(sb.Expr, inputCtx)
			if err != nil {
				return AggregateCall{}, err
			}
			userSorted = append(userSorted, e)
		}
		var err error
		if ua, userType, err = resolveUserAggregate(cat, fc, userArgs, userSorted); err != nil {
			return AggregateCall{}, err
		}
		if ua != nil && isAggregateFuncName(fc) {
			// What goes by the name must not take it for the built-in one.
			name = cmp.Or(fc.Name.Schema, "public") + "." + name
		}
	}
	resolveArg := func(i int) (Expr, error) {
		if ua != nil {
			return userArgs[i], nil
		}
		return resolveExpr(fc.Args[i], inputCtx)
	}
	// Validate WITHIN GROUP for non-ordered-set aggregates early (before arg checks).
	// This fires before the zero-arg early return so sum() WITHIN GROUP gives the right error. M0097-0035.
	if len(fc.WithinGroup) > 0 {
		switch name {
		case "percentile_cont", "percentile_disc", "mode",
			"rank", "dense_rank", "cume_dist", "percent_rank":
			// OK — ordered-set aggregates; validation continues below.
		default:
			if ua == nil {
				return AggregateCall{}, &PlanError{Pos: fc.Pos(), Code: "42809",
					Message: fmt.Sprintf("%s is not an ordered-set aggregate, so it cannot have WITHIN GROUP", name)}
			}
		}
	}

	// DISTINCT ORDER BY validation: for agg(DISTINCT args ORDER BY cols),
	// every ORDER BY expression must appear in the argument list. M0097-0035.
	if fc.Distinct && len(fc.OrderBy) > 0 && len(fc.Args) > 0 {
		argKeys := make(map[string]bool, len(fc.Args))
		for _, arg := range fc.Args {
			argKeys[boundGroupKey(arg, inputCtx)] = true
		}
		for _, ob := range fc.OrderBy {
			if !argKeys[boundGroupKey(ob.Expr, inputCtx)] {
				// PG points at the ORDER BY expression's START (exprLocation),
				// not the operator/separator of a compound expr (`b+1` → `b`,
				// `f1::text` → `f1`). M0134-0001 P3b.
				return AggregateCall{}, &PlanError{Pos: exprLocationPos(ob.Expr), Code: "42P10",
					Message: "in an aggregate with DISTINCT, ORDER BY expressions must appear in argument list"}
			}
		}
	}

	if fc.Star {
		// User-defined star aggregates (e.g. newcnt(*)).
		if name != "count" {
			if ua != nil {
				transOps, finalOps := userAggOps(ua, cat)
				return AggregateCall{
					userTransOps: transOps,
					userFinalOps: finalOps,
					pos:          fc.Pos(),
					Name:         name,
					Star:         true,
					Distinct:     fc.Distinct,
					Type:         userType,
					Filter:       filterExpr,
					UserAgg:      ua,
				}, nil
			}
			return AggregateCall{}, &PlanError{Pos: fc.Pos(), Code: "42601", Message: "only count(*) is supported with * aggregate arguments"}
		}
		return AggregateCall{
			pos:      fc.Pos(),
			Name:     name,
			Star:     true,
			Distinct: fc.Distinct,
			Type:     catalog.Type{Name: "int8"},
			Filter:   filterExpr,
		}, nil
	}
	// Many aggregates accept 0 or more args; only enforce 1-arg for the
	// core ones. Extended aggregates (M0097-0007) may have 2+ args.
	if len(fc.Args) == 0 {
		// mode() is a zero-arg ordered-set aggregate whose ordering comes
		// entirely from WITHIN GROUP — skip the early return and fall through
		// to WITHIN GROUP processing below. M0097-0035.
		if j, ok := JSONAggregate(name); ok {
			return AggregateCall{}, j.args(name, nil, false, fc.Pos())
		}
		if name != "mode" || len(fc.WithinGroup) == 0 {
			return AggregateCall{
				pos: fc.Pos(), Name: name, Distinct: fc.Distinct,
				Type:   catalog.Type{Name: "numeric"},
				Filter: filterExpr,
			}, nil
		}
	}
	// Resolve the primary argument. Zero-arg ordered-set aggregates (mode)
	// have no Arg and skip this block. M0097-0035.
	var argExpr Expr
	var err error
	if len(fc.Args) > 0 {
		argExpr, err = resolveArg(0)
		if err != nil {
			return AggregateCall{}, err
		}
	}
	// Resolve optional second argument (two-argument aggregates: regr_*, covar_*, corr).
	var argExpr2 Expr
	if len(fc.Args) >= 2 {
		argExpr2, err = resolveArg(1)
		if err != nil {
			return AggregateCall{}, err
		}
	}
	if ua == nil && len(fc.Args) < 3 && len(fc.WithinGroup) == 0 {
		if err := castAggregateArgs(cat, fc.Pos(), fc.Name, &argExpr, &argExpr2); err != nil {
			return AggregateCall{}, err
		}
	}
	// Resolve WITHIN GROUP (ORDER BY ...) sort keys — ordered-set aggregates.
	// M0097-0035: percentile_cont/disc, rank, dense_rank, mode.
	var withinGroupKeys []SortKey
	if len(fc.WithinGroup) > 0 {
		// Validate: non-ordered-set aggregates reject WITHIN GROUP.
		switch name {
		case "percentile_cont", "percentile_disc", "mode",
			"rank", "dense_rank", "cume_dist", "percent_rank":
			// OK — these are built-in ordered-set / hypothetical-set aggregates.
		default:
			// The executor's finishWithinGroupAgg goes by UserAgg.FinalFunc.
			if ua == nil {
				return AggregateCall{}, &PlanError{Pos: fc.Pos(), Code: "42809",
					Message: fmt.Sprintf("%s is not an ordered-set aggregate, so it cannot have WITHIN GROUP", name)}
			}
		}
		// Validate: WITHIN GROUP conflicts with ORDER BY inside the call args.
		// PG's caret points at the `within` keyword (gram.y func_expr:
		// parser_errposition(@2)), not the funcall head. M0134-0001 P3b.
		if len(fc.OrderBy) > 0 {
			pos := fc.Pos()
			if fc.WithinGroupPos > 0 {
				pos = fc.WithinGroupPos
			}
			return AggregateCall{}, &PlanError{Pos: pos, Code: "42P13",
				Message: "cannot use multiple ORDER BY clauses with WITHIN GROUP"}
		}
		for i, sb := range fc.WithinGroup {
			var e Expr
			var serr error
			if ua != nil {
				e = userSorted[i]
			} else if e, serr = resolveExpr(sb.Expr, inputCtx); serr != nil {
				return AggregateCall{}, serr
			}
			// Validate: WITHIN GROUP ORDER BY cannot reference outer-scope columns.
			// PostgreSQL error: "outer-level aggregate cannot contain a lower-level variable
			// in its direct arguments". M0097-0127.
			// PG points at the offending direct-arg Var (locate_var_of_level on the
			// direct args), not the funcall head. M0134-0001 P3b.
			directPos := -1
			if argExpr != nil {
				directPos = argExpr.Pos()
			}
			walkExprTree(e, func(inner Expr) {
				if _, isOuter := inner.(*OuterColumnRef); isOuter {
					pos := directPos
					if pos < 0 {
						pos = fc.Pos()
					}
					serr = &PlanError{Pos: pos, Code: "0A000",
						Message: "outer-level aggregate cannot contain a lower-level variable in its direct arguments"}
				}
			})
			if serr != nil {
				return AggregateCall{}, serr
			}
			k, err := sortKey(inputCtx.cat, sb, e)
			if err != nil {
				return AggregateCall{}, err
			}
			withinGroupKeys = append(withinGroupKeys, k)
		}
		if (name == "percentile_cont" || name == "percentile_disc") && argExpr != nil && argExpr2 == nil && len(withinGroupKeys) == 1 {
			call := &FuncCall{pos: fc.Pos(), Args: []Expr{argExpr, withinGroupKeys[0].Expr}}
			if err := checkBuiltinCall(call, fc.Name, false, cat); err != nil {
				return AggregateCall{}, err
			}
		}
		// Validate: collation mismatch between direct arg and WITHIN GROUP ORDER BY key.
		// PostgreSQL rejects "rank('adam'::text collate "C") within group (order by x collate "POSIX")".
		// M0097-0127.
		if ac, ok := argExpr.(*CollateExpr); ok {
			for _, wk := range withinGroupKeys {
				if wc, ok2 := wk.Expr.(*CollateExpr); ok2 {
					if ac.CollationName != wc.CollationName {
						// PG's caret points at the offending WITHIN GROUP ORDER BY
						// key's CollateExpr (x collate "POSIX"), not the funcall head.
						return AggregateCall{}, &PlanError{
							Pos:  wc.Pos(),
							Code: "42P21",
							Message: fmt.Sprintf(
								"collation mismatch between explicit collations %q and %q",
								ac.CollationName, wc.CollationName),
						}
					}
				}
			}
		}
		// Hypothetical-set aggregates require exactly one direct arg per ordering column.
		// This includes built-in (rank, etc.) and user-defined hypothetical-set aggregates.
		isHypotheticalSet := false
		switch name {
		case "rank", "dense_rank", "cume_dist", "percent_rank":
			isHypotheticalSet = true
		default:
			if ua != nil {
				switch ua.BuiltinFinalFunc() {
				case "rank_final", "dense_rank_final", "percent_rank_final", "cume_dist_final":
					isHypotheticalSet = true
				}
			}
		}
		if isHypotheticalSet {
			nDirect := len(fc.Args)
			nOrder := len(withinGroupKeys)
			if nDirect != nOrder {
				// Build "function rank(type1, type2, ...) does not exist" message matching PG.
				var sigParts []string
				for i, arg := range fc.Args {
					ra, _ := resolveExpr(arg, inputCtx)
					t := exprType(ra).Name
					if t == "" || t == "unknown" {
						t = "text"
					}
					// format_type_be's display spelling (`integer`, not
					// `int4`): integer literals are int4 since M0146-0062.
					_ = i
					sigParts = append(sigParts, catalog.ArgTypeDisplayAlias(t))
				}
				for _, sk := range withinGroupKeys {
					t := exprType(sk.Expr).Name
					if t == "" || t == "unknown" {
						t = "text"
					}
					sigParts = append(sigParts, catalog.ArgTypeDisplayAlias(t))
				}
				return AggregateCall{}, &PlanError{Pos: fc.Pos(), Code: "42809",
					Message: fmt.Sprintf("function %s(%s) does not exist", name, strings.Join(sigParts, ", ")),
					Hint: fmt.Sprintf("To use the hypothetical-set aggregate %s, the number of hypothetical direct arguments (here %d) must match the number of ordering columns (here %d).",
						name, nDirect, nOrder),
				}
			}
			// Validate that direct arg types are compatible with ordering column types.
			for i, argE := range fc.Args {
				resolvedArg, aerr := resolveExpr(argE, inputCtx)
				if aerr != nil {
					return AggregateCall{}, aerr
				}
				argT := exprType(resolvedArg).Name
				orderT := exprType(withinGroupKeys[i].Expr).Name
				// If the direct arg is a text/unknown literal and the ORDER BY column is
				// numeric, wrap the main argExpr in an explicit cast so it coerces at
				// runtime (e.g. rank('3') within group (order by int_col)).
				// Invalid strings ('fred') will then fail at runtime with a type error,
				// matching PostgreSQL's behavior.
				aLow := strings.ToLower(argT)
				oLow := strings.ToLower(orderT)
				isNumericOrderT := func(t string) bool {
					switch t {
					case "int2", "int4", "int8", "int", "integer", "smallint", "bigint",
						"float4", "float8", "real", "double precision", "numeric", "decimal":
						return true
					}
					return false
				}
				if (aLow == "text" || aLow == "unknown") && isNumericOrderT(oLow) {
					if i == 0 {
						// Set pos from the original (pre-wrap) direct-arg expression so a
						// runtime coercion failure (e.g. rank('fred') within group (order
						// by int_col)) renders LINE 1:/^ like PG's parse_coerce.c:coerce_type
						// (:294-298), which keeps the original literal's location when
						// folding a Const through its input function. Pos==0 is goopg's
						// convention for "suppress LINE 1" (operators_ddl.go:3207,10043),
						// so this must be nonzero. M0134-0001 S21.
						argExpr = &CastExpr{pos: argE.Pos(), Operand: argExpr, TargetType: orderT}
					}
					argT = orderT
				}
				if !isTypeCompatibleForHypothetical(argT, orderT) {
					// Integer literals display as "integer" (int4) in PG error messages. M0097-0122.
					displayArgT := argT
					if _, isInt := argE.(*parser.IntegerConst); isInt && (argT == "int8" || argT == "bigint") {
						displayArgT = "integer"
					}
					return AggregateCall{}, &PlanError{Pos: argE.Pos(), Code: "42P13",
						Message: fmt.Sprintf("WITHIN GROUP types %s and %s cannot be matched",
							withinGroupTypeName(orderT), withinGroupTypeName(displayArgT))}
				}
			}
		}
	} else {
		// Validate: ordered-set aggregates require WITHIN GROUP (unless window func).
		switch name {
		case "percentile_cont", "percentile_disc":
			if fc.Over == nil {
				return AggregateCall{}, &PlanError{Pos: fc.Pos(), Code: "42809",
					Message: fmt.Sprintf("WITHIN GROUP is required for ordered-set aggregate %s", name)}
			}
		}
	}
	outType := catalog.Type{Name: "unknown"}
	switch name {
	case "count":
		outType = catalog.Type{Name: "int8"}
	case "array_agg":
		// array_agg(expr) returns the element type with [] suffix. M0097-0035.
		if argExpr != nil {
			et := exprType(argExpr)
			if strings.HasSuffix(et.Name, "[]") {
				// array_agg(anyarray) returns the input's own array type
				// — one dimension deeper, same type. M0146-0033.
				outType = et
			} else if et.Name != "" && et.Name != "unknown" {
				outType = catalog.Type{Name: arrayNameOf(et)}
			} else {
				outType = catalog.Type{Name: "text[]"}
			}
		} else {
			outType = catalog.Type{Name: "text[]"}
		}
	case "sum":
		outType = sumResultType(exprType(argExpr))
	case "avg":
		// avg(float4/float8) returns float8; avg(integer types) returns numeric. M0097-0020.
		argType := exprType(argExpr)
		if argType.Name == "interval" && !argType.IsArray {
			outType = catalog.Type{Name: "interval"} // interval_avg. M0149-0001h1a79.
		} else if isFloatTypeName(argType.Name) {
			outType = catalog.Type{Name: "float8"}
		} else {
			outType = catalog.Type{Name: "numeric"}
		}
	case "string_agg":
		// string_agg(expr, delimiter) returns the same type as its first arg
		// (text for text input, bytea for bytea input). M0097-0115.
		argExpr, argExpr2 = unpadded(argExpr), unpadded(argExpr2)
		outType = typeWithoutTypmod(exprType(argExpr))
		if outType.Name == "" || outType.Name == "unknown" {
			outType = catalog.Type{Name: "text"}
		}
	case "min", "max":
		outType = minMaxType(exprType(argExpr))
	case "bool_and", "bool_or", "every":
		outType = catalog.Type{Name: "bool"}
	case "bit_and", "bit_or", "bit_xor", "any_value":
		outType = typeWithoutTypmod(exprType(argExpr))
		if outType.Name == "" || outType.Name == "unknown" {
			outType = catalog.Type{Name: "text"}
		}
	case "variance", "var_pop", "var_samp", "stddev", "stddev_pop", "stddev_samp":
		outType = catalog.Type{Name: "numeric"}
		if isFloatTypeName(exprType(argExpr).Name) {
			outType = catalog.Type{Name: "float8"}
		}
	case "xmlagg":
		outType = catalog.Type{Name: "xml"}
	case "regr_count":
		outType = catalog.Type{Name: "int8"}
	case "regr_avgx", "regr_avgy", "regr_sxx", "regr_syy", "regr_sxy",
		"regr_r2", "regr_slope", "regr_intercept",
		"covar_pop", "covar_samp", "corr":
		outType = catalog.Type{Name: "float8"}
	// Ordered-set aggregates (M0097-0035).
	case "percentile_cont":
		// (float8, float8) or (float8, interval), or an array of fractions.
		outType = catalog.Type{Name: "float8"}
		if len(withinGroupKeys) > 0 && exprType(withinGroupKeys[0].Expr).Name == "interval" {
			outType = catalog.Type{Name: "interval"}
		}
		if directArgIsArray(argExpr) {
			outType.Name += "[]"
		}
	case "percentile_disc":
		if len(withinGroupKeys) > 0 {
			wgType := exprType(withinGroupKeys[0].Expr)
			if wgType.Name != "" && wgType.Name != "unknown" {
				outType = wgType
			} else {
				outType = catalog.Type{Name: "numeric"}
			}
		} else {
			outType = catalog.Type{Name: "numeric"}
		}
		if directArgIsArray(argExpr) && !outType.IsArray {
			outType = catalog.Type{Name: outType.Name + "[]"}
		}
	case "rank", "dense_rank":
		outType = catalog.Type{Name: "int8"}
	case "cume_dist", "percent_rank":
		outType = catalog.Type{Name: "float8"}
	case "mode":
		if len(withinGroupKeys) > 0 {
			wgType := exprType(withinGroupKeys[0].Expr)
			if wgType.Name != "" && wgType.Name != "unknown" {
				outType = wgType
			} else {
				outType = catalog.Type{Name: "numeric"}
			}
		} else {
			outType = catalog.Type{Name: "numeric"}
		}
	default:
		if ua != nil {
			outType = userType
			// Resolve ORDER BY inside the aggregate call.
			var orderByKeys []SortKey
			for _, sb := range fc.OrderBy {
				e, serr := resolveExpr(sb.Expr, inputCtx)
				if serr != nil {
					return AggregateCall{}, serr
				}
				k, err := sortKey(inputCtx.cat, sb, e)
				if err != nil {
					return AggregateCall{}, err
				}
				if fc.Distinct {
					if err := checkOwnEquality(sb, k); err != nil {
						return AggregateCall{}, err
					}
				}
				orderByKeys = append(orderByKeys, k)
			}
			// Resolve extra args beyond the second (e.g. aggfns(a,b,c) has c as ExtraArgs[0]).
			var extraArgs []Expr
			for i := 2; i < len(fc.Args); i++ {
				ea, earr := resolveArg(i)
				if earr != nil {
					return AggregateCall{}, earr
				}
				extraArgs = append(extraArgs, ea)
			}
			collected := false
			if len(withinGroupKeys) == 0 {
				args := make([]Expr, 0, len(fc.Args))
				for _, a := range append([]Expr{argExpr, argExpr2}, extraArgs...) {
					if a != nil {
						args = append(args, a)
					}
				}
				if args, collected, err = collectVariadic(ua, args, fc.ExplicitArray(), fc.Pos()); err != nil {
					return AggregateCall{}, err
				}
				if collected {
					argExpr, argExpr2, extraArgs = args[0], nil, nil
					if len(args) > 1 {
						argExpr2, extraArgs = args[1], args[2:]
					}
				}
			}
			transOps, finalOps := userAggOps(ua, cat)
			return AggregateCall{
				userTransOps:       transOps,
				userFinalOps:       finalOps,
				pos:                fc.Pos(),
				Name:               name,
				Arg:                argExpr,
				Arg2:               argExpr2,
				ExtraArgs:          extraArgs,
				ExplicitArray:      collected || fc.ExplicitArray(),
				Distinct:           fc.Distinct,
				Type:               outType,
				Filter:             filterExpr,
				OrderBy:            orderByKeys,
				WithinGroup:        len(withinGroupKeys) > 0,
				WithinGroupOrderBy: withinGroupKeys,
				UserAgg:            ua,
			}, nil
		}
		// Extended aggregates (M0097-0007): accept but return null/stub type.
		outType = catalog.Type{Name: "numeric"}
	}
	if j, ok := JSONAggregate(name); ok {
		args := []Expr{argExpr}
		if argExpr2 != nil {
			args = append(args, argExpr2)
		}
		for i := 2; i < len(fc.Args); i++ {
			extra, err := resolveExpr(fc.Args[i], inputCtx)
			if err != nil {
				return AggregateCall{}, err
			}
			args = append(args, extra)
		}
		if err := j.args(name, args, fc.Distinct, fc.Pos()); err != nil {
			return AggregateCall{}, err
		}
		if argExpr = args[0]; j.Object {
			argExpr2 = args[1]
		}
		outType = j.resultType()
	}
	// Resolve ORDER BY inside the aggregate call (e.g. array_agg(x ORDER BY y)).
	var orderByKeys []SortKey
	for _, sb := range fc.OrderBy {
		e, serr := resolveExpr(sb.Expr, inputCtx)
		if serr != nil {
			return AggregateCall{}, serr
		}
		k, err := sortKey(inputCtx.cat, sb, e)
		if err != nil {
			return AggregateCall{}, err
		}
		if fc.Distinct {
			if err := checkOwnEquality(sb, k); err != nil {
				return AggregateCall{}, err
			}
		}
		orderByKeys = append(orderByKeys, k)
	}
	// Capture input type for precision-sensitive aggregates (float4 sum/variance).
	var inputType catalog.Type
	if argExpr != nil {
		inputType = exprType(argExpr)
	}
	// Capture ORDER BY column type for ordered-set aggregates (percentile_cont float4 rounding).
	var withinGroupKeyType catalog.Type
	if len(withinGroupKeys) > 0 {
		withinGroupKeyType = exprType(withinGroupKeys[0].Expr)
	}
	// For hypothetical-set aggregates with multiple direct args (e.g. rank(5,'AZZZZ',50)),
	// store the extra direct args in ExtraArgs for multi-key tuple comparison at runtime.
	var hypotheticalExtraArgs []Expr
	if len(withinGroupKeys) > 0 && len(fc.Args) > 1 {
		for _, extraArgE := range fc.Args[1:] {
			ea, eerr := resolveExpr(extraArgE, inputCtx)
			if eerr != nil {
				return AggregateCall{}, eerr
			}
			hypotheticalExtraArgs = append(hypotheticalExtraArgs, ea)
		}
	}
	return AggregateCall{
		pos:                fc.Pos(),
		Name:               name,
		Arg:                argExpr,
		Arg2:               argExpr2,
		ExtraArgs:          hypotheticalExtraArgs,
		Distinct:           fc.Distinct,
		Type:               outType,
		InputType:          inputType,
		WithinGroupKeyType: withinGroupKeyType,
		Filter:             filterExpr,
		OrderBy:            orderByKeys,
		WithinGroup:        len(withinGroupKeys) > 0,
		WithinGroupOrderBy: withinGroupKeys,
	}, nil
}

// directArgIsArray tells the forms of percentile_cont and percentile_disc apart.
func directArgIsArray(e Expr) bool {
	if e == nil {
		return false
	}
	t := exprType(e)
	return t.IsArray || strings.HasSuffix(t.Name, "[]")
}

func parserExprKey(e parser.Expr) string {
	switch x := e.(type) {
	case *parser.IntegerConst:
		return fmt.Sprintf("i:%d", x.Value)
	case *parser.NumericConst:
		return "n:" + x.Value
	case *parser.StringConst:
		if x.BitString {
			return "b:" + x.Value // B'101' is bit, '101' unknown: distinct slots
		}
		return "s:" + x.Value
	case *parser.NullConst:
		return "null"
	case *parser.BooleanConst:
		if x.Value {
			return "bool:true"
		}
		return "bool:false"
	case *parser.ParamRef:
		return fmt.Sprintf("p:%d", x.Number)
	case *parser.ColumnRef:
		// Use only the column name (not the table/schema qualifier) so that
		// `lower(c)` and `lower(t.c)` resolve to the same GROUP BY key. M0097-0003.
		return "c:" + x.Column
	case *parser.UnaryOp:
		return "u:" + x.Op.String() + ":" + parserExprKey(x.Operand)
	case *parser.IsNullExpr:
		// Distinguish IS NULL from IS NOT NULL so two FILTER predicates that
		// differ only by negation get different aggregate dedup keys.
		if x.Negated {
			return "isnotnull:(" + parserExprKey(x.Operand) + ")"
		}
		return "isnull:(" + parserExprKey(x.Operand) + ")"
	case *parser.IsDistinctFromExpr:
		pfx := "isdistinct"
		if x.Negated {
			pfx = "isnotdistinct"
		}
		return pfx + ":(" + parserExprKey(x.Left) + "):(" + parserExprKey(x.Right) + ")"
	case *parser.BinaryOp:
		return "b:" + x.Op.String() + ":(" + parserExprKey(x.Left) + "):(" + parserExprKey(x.Right) + ")"
	case *parser.FuncCall:
		k := strings.Builder{}
		k.WriteString("f:")
		k.WriteString(strings.ToLower(x.Name.String()))
		if x.Operator != nil {
			fmt.Fprintf(&k, "%s %s", x.Operator, x.Operator.Quantifier)
		}
		k.WriteString("|")
		if x.Star {
			k.WriteString("*")
		}
		if x.Distinct {
			k.WriteString("distinct|")
		}
		for _, a := range x.Args {
			k.WriteString(parserExprKey(a))
			k.WriteString("|")
		}
		// FILTER / OVER / ORDER BY / WITHIN GROUP / VARIADIC are content too:
		// two calls differing only there are different calls. Empty tail →
		// empty string, so a plain call's key is unchanged. M0125-0009.
		k.WriteString(funcCallTailKey(x))
		return k.String()
	case *parser.StarExpr:
		return "star:" + x.Schema + "." + x.Table
	case *parser.CastExpr:
		// Typmods belong in the key: `x::numeric(10,2)` and `x::numeric(20,4)`
		// are different expressions and ObjectName.String() does not render
		// the parenthesised arguments. M0125-0009.
		tm := ""
		for _, m := range x.Typmods {
			tm += ":" + strconv.FormatInt(m, 10)
		}
		return "cast:" + strings.ToLower(x.Type.String()) + tm + ":(" + parserExprKey(x.Operand) + ")"
	}
	// Every other expression type falls through to a STRUCTURAL key over the
	// node's exported fields (internal/planner/exprkey.go). It must never be
	// keyed by type name alone: that made all 17 unenumerated types — CaseExpr
	// above all — compare equal to any other instance of themselves, so
	// sibling `sum(CASE …)` aggregates collapsed onto one slot and pivot
	// queries returned the first column's value in every column with the row
	// count intact (M0125-0009; TPC-DS Q2 Q21 Q40 Q43 Q50 Q59 Q62 Q66 Q97 Q99).
	return structuralExprKey(e)
}

// enforceInheritanceFanout, when true, additionally refuses IndexScan when
// tbl has accessible plain-INHERITS children (mirroring the PartitionKey
// check below): an IndexScan opens exactly one B-tree scoped to tbl's own
// storage, so a row living only in a child would be silently missed unless
// execution falls through to the Filter+UNION ALL fan-out planScanRangeVar
// already builds (root-0026 SELECT-side twin, M0119-0004). The caller passes
// false to preserve pre-existing behavior where a different layer already
// handles (or is unaffected by) the child fan-out — see call sites.
// indexLeadsRegIdentifierArray reports whether the index's leading
// column is a reg*-identifier ARRAY (regclass[] etc.). See the R46
// carve-out in seqWinsEqualityProbe (K100).
func indexLeadsRegIdentifierArray(tbl *catalog.Table, idx *catalog.Index) bool {
	if tbl == nil || idx == nil || len(idx.Columns) == 0 {
		return false
	}
	for i := range tbl.Columns {
		if tbl.Columns[i].Name != idx.Columns[0] {
			continue
		}
		t := tbl.Columns[i].Type
		if !t.IsArray {
			return false
		}
		switch t.Name {
		case "regproc", "regprocedure", "regclass", "regtype", "regrole", "regcollation",
			"regnamespace", "regdictionary":
			return true
		}
		return false
	}
	return false
}

// seqWinsEqualityProbe is R46 (K98): the `add_paths_to_base_rel`
// competition for the one site the legacy planner still owns. The
// equality arm below hands back an IndexScan unconditionally on
// shape match; on a 1-page table like TPC-DS `reason` that loses to
// a sequential scan the way PG's own costing decides it
// (cost_seqscan ≈ 1 page vs index descent + random heap fetch).
//
// Both candidates are priced by the SAME cost functions the join
// search uses (`costIndexScan` / `costSeqscan`), mirroring the
// M0134-0185 bitmap-vs-index precedent directly above. true means
// "decline the index": the caller falls back to its Seq Scan, which
// is the shape PG lands on. Anything unmeasurable (no stats,
// non-positive selectivity) returns false — today's behavior —
// never a fabricated seq win.
func seqWinsEqualityProbe(cat catalog.Catalog, tbl *catalog.Table, idx *catalog.Index, queryClause Expr, ps PlannerSettings) bool {
	if tbl == nil || tbl.Stats == nil || tbl.Stats.RowCount <= 0 {
		return false
	}
	// R46 carve-out (K100): sequential comparison of reg*-identifier
	// arrays is broken in the executor — an unknown literal is
	// coerced to the SCALAR reg type (resolveExpr drops IsArray, so
	// `{pg_class}` resolves whole and misses with 42P01), and even
	// explicitly-cast arrays compare by display text (OID vs name
	// rendering) instead of element OIDs; compareDatum carries no
	// catalog to canonicalise either side. Declining here would ship
	// ERRORs/empty answers where the index path is values-correct.
	// PG seq-scans these shapes, so the carve-out is a workaround,
	// not the goal state: it dies with K100's executor fix, at which
	// point the 3 reg* array unit sub-cases return to SeqScan
	// expectations. Scalar reg* probes are unaffected (their
	// per-row resolution works — covered by passing tests).
	if indexLeadsRegIdentifierArray(tbl, idx) {
		return false
	}
	cp := ps.costParams()
	relTuples := float64(tableRows(tbl))
	relPages := baseRelPages(tbl, relTuples)
	// The equality qual against a synthetic scan: the same
	// selectivity the search would price this probe at
	// (costindex.go:512 precedent). 1.0 here would be the
	// ordering-only collapse the inputs struct warns about and
	// would flip every legacy probe corpus-wide.
	//
	// The synthetic scan carries the probe index's own uniqueness, so
	// eqsel's isunique branch applies (1/reltuples) exactly as it does on a
	// real scan whose UniqueKeys the planner stamped. Without it a unique
	// point probe was priced at 1/200 of the table and lost to the seq scan
	// once CREATE INDEX published the heap size (M0145-0029 follow-up; the
	// multiple-row-versions isolation spec).
	probeScan := &SeqScan{Table: tbl}
	if idx != nil && idx.Unique && !idx.HasPredicate && len(idx.Columns) > 0 {
		probeScan.UniqueKeys = [][]string{append([]string(nil), idx.Columns...)}
	}
	sel := clauseSelectivity(queryClause, probeScan)
	if !(sel > 0) {
		return false
	}
	if sel > 1 {
		sel = 1
	}
	indexPages, indexTuples, treeHeight := estimateIndexGeometry(cat, idx, tbl, relTuples)
	T := float64(relPages)
	if T < 1 {
		T = 1
	}
	in := indexScanInputs{
		relPages:    relPages,
		relTuples:   relTuples,
		indexPages:  indexPages,
		indexTuples: indexTuples,
		treeHeight:  treeHeight,
		selectivity: sel,
		// Single-column equality probe on a UNIQUE single-column
		// index matches at most one tuple (btcostestimate clamp,
		// costindex.go:336-338). This arm builds only `Key`
		// (single-column) probes, so a multi-column index never
		// has all keys bound here.
		uniqueEqualityOnAllKeys: idx != nil && idx.Unique && len(idx.Columns) == 1,
		correlation:             indexCorrelationFor(idx, leadingKeyStats(idx, tbl)),
		totalTablePages:         T,
		loopCount:               1,
		// numQualOps 0: the single equality IS the index qual, so
		// no restriction conjunct is left for the heap fetch
		// (costsize.c:822-830). numSAScans 1: plain equality, no
		// ScalarArrayOp product.
		numIndexQuals: 1,
	}
	idxCost := costIndexScan(cp, in)
	// The seq rival evaluates the one equality per tuple scanned.
	seqCost := costSeqscan(cp, relPages, relTuples, 1)
	// Strict <: ties keep the index — today's behavior, minimal
	// Strict <: ties keep the index — today's behavior, minimal
	// blast radius. A tie is never the 1-page-vs-descent shape
	// this round exists for.
	return seqCost.Total < idxCost.Total
}

// planIsBareSeqScanTree reports whether `n` is a single-relation scan tree
// that reached no index path at all — a `*SeqScan` under nothing but
// recognised, index-neutral wrappers.
//
// It is deliberately FAIL-CLOSED: any node this function does not recognise
// makes it return false, so its one caller (the M0145-0008 one-relation index
// producer above) does nothing rather than overriding a tree it cannot read.
// The caller's contract is "fill the hole where this route produced no index
// path", never "replace a path someone else chose", and that contract is only
// safe if an unrecognised shape counts as "not a hole".
func planIsBareSeqScanTree(n Node) bool {
	switch x := n.(type) {
	case *SeqScan:
		return true
	case *Filter:
		return planIsBareSeqScanTree(x.Child)
	case *Project:
		return planIsBareSeqScanTree(x.Child)
	}
	return false
}

// planIndexScanFromWhere is the rule-based WHERE -> index producer; it wraps
// planIndexScanFromWhereShape so that EVERY shape the inner function can hand
// back passes the session's scan toggles (review/260831-2 X-8). Filtering the
// RESULT rather than gating the entry keeps the three toggles independent: the
// inner function returns an IndexScan on one arm and a BitmapHeapScan on
// another (bitmapOverCorrelatedProbe), and `enable_indexscan = off` must drop
// only the first. Declining here returns the caller to its non-index fallback,
// which is the Seq Scan (or bitmap path) PG lands on.
func planIndexScanFromWhere(where parser.Expr, ctx *resolveContext, cat catalog.Catalog, enforceInheritanceFanout bool) (Node, bool, error) {
	if base := ctx.bindings[0].base; len(ctx.bindings) == 1 && base != nil {
		// The target of a view: plans have the table's names.
		c := *ctx
		c.alias, c.schema = "", tableSchemaWithSource(base, ctx.bindings[0].sourceIdx)
		ctx = &c
	}
	if where != nil && paramTyper(cat) != nil {
		// The shapes below resolve only the values of the condition.
		_, _ = resolveExpr(where, ctx)
	}
	n, ok, err := planIndexScanFromWhereShape(where, ctx, cat, enforceInheritanceFanout)
	if err != nil || !ok {
		return n, ok, err
	}
	if scanShapeDisabled(n, cat) {
		return nil, false, nil
	}
	return n, ok, nil
}

// scanShapeDisabled reports whether n's scan shape is one the session turned
// off. Only the node itself is inspected — these producers return a bare scan
// (or a bitmap heap scan over its index scan), never a deep tree, and a plan
// that merely CONTAINS an index scan somewhere below is not this predicate's
// business. review/260831-2 X-8.
func scanShapeDisabled(n Node, cat catalog.Catalog) bool {
	switch n.(type) {
	case *IndexScan:
		return currentIndexScanDisabled(cat)
	case *IndexOnlyScan:
		return indexOnlyScanRejected(cat)
	case *BitmapHeapScan, *BitmapIndexScan:
		return currentBitmapScanDisabled(cat)
	}
	return false
}

func planIndexScanFromWhereShape(where parser.Expr, ctx *resolveContext, cat catalog.Catalog, enforceInheritanceFanout bool) (Node, bool, error) {
	if len(ctx.bindings) != 1 {
		return nil, false, nil
	}
	tbl := ctx.bindings[0].table
	if base := ctx.bindings[0].base; base != nil {
		tbl = base
	}
	// Partitioned parent tables store no rows themselves; all data is in
	// partition children. Skip IndexScan and fall through to Filter+UNION ALL
	// which correctly scans the children via planScanRangeVar. M0100-0005.
	if len(tbl.PartitionKey) > 0 {
		return nil, false, nil
	}
	if enforceInheritanceFanout {
		if im := inMemoryCat(cat); im != nil {
			if len(catalog.AccessibleInheritanceChildren(im.InheritanceChildren(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid)), currentTempOwner(cat))) > 0 {
				return nil, false, nil
			}
		}
	}
	// B-14 (P2-09a): ScalarArrayOp (`col IN (consts)`, `col = ANY (...)`) —
	// PG's `match_saopclause_to_indexcol` shape (indxpath.c:3136) at the
	// pipeline's coordinates. Handled before the equality arm because an
	// IN-list is not a BinaryOp and would otherwise fall into the range
	// path, which declines it back to a SeqScan.
	if ix, isIn := where.(*parser.InExpr); isIn {
		return trySAOPIndexScan(ix, tbl, ctx, cat)
	}
	b, ok := where.(*parser.BinaryOp)
	if !ok || b.Op != parser.OpEq {
		// Not an equality predicate — try range index scan.
		return tryRangeIndexScan(where, tbl, ctx, cat)
	}
	leftCol, lIsCol := b.Left.(*parser.ColumnRef)
	rightCol, rIsCol := b.Right.(*parser.ColumnRef)

	// A column-to-column equality is never this rule's probe. Its correlated
	// form (`WHERE inner.col = outer.col` in a correlated subquery) used to
	// build an IndexScan keyed on the OuterColumnRef — kept after the
	// cutover only for an outer key goopg typed int8 against an int4 index
	// column, which the search's restrictionKeyUsable refuses uncast. Since
	// M0146-0062 such keys are int4 and the search's parameterised base-rel
	// paths (M0146-0015a) build every correlated probe, priced against the
	// Seq Scan and bitmap alternatives as PG's create_index_paths does; the
	// arm and its bitmap pricing twin are retired (M0146-0073).
	if lIsCol == rIsCol {
		return nil, false, nil
	}

	var colRef *parser.ColumnRef
	var keyExpr parser.Expr
	if lIsCol {
		colRef = leftCol
		keyExpr = b.Right
	} else {
		colRef = rightCol
		keyExpr = b.Left
	}

	resolvedCol, err := resolveColumnRef(colRef, ctx)
	if err != nil {
		return nil, false, nil
	}
	col, ok := resolvedCol.(*ColumnRef)
	if !ok {
		return nil, false, nil
	}

	resolvedKey, err := resolveExpr(keyExpr, ctx)
	if err != nil {
		return nil, false, nil
	}
	switch resolvedKey.(type) {
	case *IntegerConst, *NumericConst, *ParamRef:
		// NumericConst landed alongside M0011-0002: a NUMERIC
		// b-tree index can be probed by either an integer or a
		// numeric literal on the rhs of `=`. The executor's
		// encodeBTreeKeyForColumn picks the right encoding from
		// the column type.
		//
		// M0146-0061: not a numeric literal against an INTEGER
		// column — PG compares `(col)::numeric = 198.5` there, which
		// integer_ops cannot index; encoded into the int key the
		// literal rounded and `a = 198.5` matched a = 199.
		if _, isNum := resolvedKey.(*NumericConst); isNum && isIntegerLikeType(col.Type.Name) {
			return nil, false, nil
		}
	case *StringConst:
		// M0044-0005: varchar/char column indexes — probe key is
		// a plain string literal; evaluates to KindString at
		// runtime and routes through EncodeVarchar/EncodeChar.
		// For user-defined enum columns, wrap in CastExpr so the
		// executor converts the string to KindEnum (sort order). M0097-0022.
		if col.Type.IsArray {
			// An array column's key literal takes the array type
			// (array_in), as the comparison coercion does
			// (coerceArrayLiterals): '{1, 2, 3}' must probe and
			// recheck as {1,2,3}. M0149-0046k.
			resolvedKey = &CastExpr{pos: keyExpr.Pos(), Operand: resolvedKey,
				TargetType: col.Type.Name + "[]", SourceType: "unknown"}
		} else if col2 := inMemoryCat(cat); col2 != nil {
			if _, isEnum := col2.LookupEnum(col.Type.Name); isEnum {
				resolvedKey = &CastExpr{pos: keyExpr.Pos(), Operand: resolvedKey, TargetType: col.Type.Name}
			}
		}
	case *TypedStringLit:
		// M0044-0005: timestamp column indexes — probe key is a
		// typed literal like `timestamp '1995-01-01'`; evaluates
		// to KindTime and routes through EncodeTimestamp.
	case *CastExpr:
		// Enum literal already wrapped by resolveExpr BinaryOp. M0097-0022.
	default:
		return nil, false, nil
	}

	// b.Op is OpEq here (checked above), so this is `col = resolvedKey` —
	// exactly the Var-op-Const shape provePartialIndexPredicate proves
	// against a partial index's predicate. resolvedKey is not always a
	// literal Const (ParamRef, CastExpr, TypedStringLit) — the helper's
	// toLiteralValue-based recognizer refuses those by shape, as it should.
	queryClause := Expr(&BinaryOp{pos: where.Pos(), Op: b.Op, Left: col, Right: resolvedKey})
	idx := findBTreeIndexForColumn(cat, tbl, col.Name, queryClause, queryClause)
	if idx == nil {
		return nil, false, nil
	}
	// R46 (K98): cost the legacy funnel's index-vs-seq choice with the
	// same cost functions the search uses. A 1-page table loses to a
	// sequential scan; declining returns the caller to its Seq Scan
	// fallback — the shape PG lands on.
	if seqWinsEqualityProbe(cat, tbl, idx, queryClause, ctx.settings) {
		return nil, false, nil
	}
	return &IndexScan{
		pos:        where.Pos(),
		Table:      tbl,
		Alias:      ctx.alias,
		RTID:       ctx.bindings[0].rtid,
		Index:      idx,
		Key:        resolvedKey,
		schema:     ctx.schema,
		SmallDim:   smallDimensionTag(cat, tbl),
		UniqueKeys: uniqueKeyColumnSets(cat, tbl), exprKeys: exprKeysOf(cat, tbl),
	}, true, nil
}

// isSAOPProbeElement reports whether e is a pseudo-constant ScalarArrayOp
// element goopg can bind as one descent of an index probe. This is
// `match_saopclause_to_indexcol`'s rightop gate
// (postgres/src/backend/optimizer/path/indxpath.c:3136: pseudo-constant
// array, no Vars of the indexed rel, no volatile functions): `isConstantPlanExpr`
// accepts exactly the row-independent, non-volatile shapes (literals, NULL,
// and const-foldable wrappers like a cast of a literal — a volatile call
// such as `random()` is not in its list, so it declines), and a top-level
// ParamRef joins them (a bind value is constant per execution, as the
// `col = const` arm already treats it). Columns, outer refs, subqueries and
// array constructors all decline.
//
// Deliberately composed rather than a new hand-written type switch (the
// RC-1a census in exprwalk_inventory_test.go pins every new one): the gate
// is a superset of the `=` arm's leaf set (const expressions like `1+2`
// probe fine — they evaluate once per Rescan), never a subset, so nothing
// the sibling accepts is refused here.
func isSAOPProbeElement(e Expr) bool {
	if isConstantPlanExpr(e) {
		return true
	}
	_, ok := e.(*ParamRef)
	return ok
}

// trySAOPIndexScan builds a bare multi-descent `*IndexScan` for a
// single-table `col = ANY (consts)` / `col IN (consts)` WHERE — the
// pipeline's `match_saopclause_to_indexcol`
// (postgres/src/backend/optimizer/path/indxpath.c:3136) arm.
//
// The gates reproduce the oracle's, in pipeline coordinates:
//
//   - useOr-only: `NOT IN` is ALL-of-`!=`, `!= ANY` is OR-of-`!=`, and ALL is
//     AND — none is a union of equality descents, so all decline. Only ANY
//     (OR) of equality remains, which is also what the opfamily gate says:
//     AnyOp must be unset (plain IN) or `=`; every other operator (`< ANY`,
//     `~ ANY`, …) is not a btree equality probe.
//   - left indexkey: the operand must be a bare `*ColumnRef` resolving to
//     this table's column. An expression (`substr(...) IN (...)`) has no
//     single index column to descend (goopg has no expression indexes —
//     see indexableJoinClausesFor), so it declines.
//   - const array: no subquery (that is the semi-join/unnest path, not a
//     probe), non-empty, every element a probe Const per isSAOPProbeElement.
//     Per-element enum wrapping mirrors the equality arm (M0097-0022).
//   - opfamily: `findBTreeIndexForColumn` admits only btree indexes leading
//     with the column, which is the equality-opfamily membership this path
//     can express. Partial indexes are never taken (nil queryClause):
//     proving `col = ANY (...)` against a partial predicate is P2-09b's
//     prover work, and an unproven partial probe silently drops rows.
//
// A bare scan is returned with no Filter — each descent is an exact equality
// probe, so the probe implements the qual fully (same drop the equality arm
// performs). Only a bare IN is matched: `IN AND ...` stays on the SeqScan
// path, the same single-conjunct limit the equality arm has.
func trySAOPIndexScan(ix *parser.InExpr, tbl *catalog.Table, ctx *resolveContext, cat catalog.Catalog) (Node, bool, error) {
	if ix == nil || ix.Subquery != nil || len(ix.List) == 0 {
		return nil, false, nil
	}
	if ix.Negated || ix.NotEqualAny || ix.AllOp {
		return nil, false, nil
	}
	if ix.AnyOp != parser.OpUnknown && ix.AnyOp != parser.OpEq {
		return nil, false, nil
	}
	operand, ok := ix.Operand.(*parser.ColumnRef)
	if !ok {
		return nil, false, nil
	}
	resolvedCol, err := resolveColumnRef(operand, ctx)
	if err != nil {
		return nil, false, nil
	}
	col, ok := resolvedCol.(*ColumnRef)
	if !ok {
		return nil, false, nil
	}
	keys := make([]Expr, 0, len(ix.List))
	for _, e := range ix.List {
		rk, err := resolveExpr(e, ctx)
		if err != nil {
			return nil, false, nil
		}
		if runtimeArrayOperand(&InExpr{Quantified: ix.Quantified, SplicedArray: ix.SplicedArray, List: []Expr{rk}}) && len(ix.List) == 1 {
			if keys, ok = saopArrayKey(catalog.Column{Type: col.Type}, rk); !ok {
				return nil, false, nil
			}
			break
		}
		if !isSAOPProbeElement(rk) {
			return nil, false, nil
		}
		if _, isStr := rk.(*StringConst); isStr {
			if col2 := inMemoryCat(cat); col2 != nil {
				if _, isEnum := col2.LookupEnum(col.Type.Name); isEnum {
					rk = &CastExpr{pos: e.Pos(), Operand: rk, TargetType: col.Type.Name}
				}
			}
		}
		keys = append(keys, rk)
	}
	// The IN list is the whole restriction here, and it binds only the
	// leading column.
	idx := findBTreeIndexForColumn(cat, tbl, col.Name, nil, nil)
	if idx == nil {
		return nil, false, nil
	}
	return &IndexScan{
		pos:        ix.Pos(),
		Table:      tbl,
		Alias:      ctx.alias,
		RTID:       ctx.bindings[0].rtid,
		Index:      idx,
		SAOPKeys:   keys,
		schema:     ctx.schema,
		SmallDim:   smallDimensionTag(cat, tbl),
		UniqueKeys: uniqueKeyColumnSets(cat, tbl), exprKeys: exprKeysOf(cat, tbl),
	}, true, nil
}

// rewriteMinMaxAggregates ports the FORWARD half of PostgreSQL's
// preprocess_minmax_aggregates (postgres/src/backend/optimizer/plan/planagg.c:73)
// into goopg: a bare `min(<col>)` aggregate — one target, single plain-column
// argument, no GROUP BY / HAVING / window / DISTINCT / ORDER BY / LIMIT, single
// relation FROM — is rewritten into PG's plan shape
//
//	Result
//	  InitPlan 1            (a non-correlated SubqueryExpr, once-per-statement)
//	    ->  Limit
//	          ->  Index Only Scan | Seq Scan
//	                Index Cond / Filter: (<col> IS NOT NULL [AND <where>])
//
// The subquery is `SELECT <col> FROM t WHERE <col> IS NOT NULL [AND <where>]
// ORDER BY <col> ASC NULLS LAST LIMIT 1` (build_minmax_path, planagg.c:362-420:
// single-TLE tlist, the `target IS NOT NULL` NullTest prepended to the jointree
// quals, ORDER BY from fetch_agg_sort_op — `<` for min, nulls_first=false — and
// LIMIT 1). The InitPlan supplies the min value to the childless Result's single
// target. Empty table / all-NULL column → the InitPlan yields NULL → Result
// emits NULL, identical to the Aggregate path: the rewrite is shape-only.
//
// Returns (nil, false, nil) on any rejection — the conservative gate
// ("when unsure, do NOT rewrite", brief invariant) — leaving the ordinary
// Aggregate path byte-identical. Only min() (ASC sortop) is rewritten; max()
// (the DESC/Backward half) is Slice 2 and explicitly rejected.
func rewriteMinMaxAggregates(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog) (node Node, byCost, ok bool, err error) {
	// Gating, mirroring planagg.c:87-137. Also reject LIMIT / OFFSET because
	// planSelect applies those ABOVE the point this hook early-returns; a
	// rewritten Result would silently skip them. ORDER BY and SELECT DISTINCT
	// are NOT gated here (M0134-0001 S19): planagg.c never inspects
	// sortClause/distinctClause — they run in the SAME generic
	// grouping_planner tail regardless of aggregation strategy
	// (planner.c:1611-1618 vs ~1670-1855) — so the call site
	// (wrapMinMaxOrderByDistinct, below planSelect's rewrite call) re-attaches
	// the equivalent Sort/Distinct wrap around the rewritten Result instead.
	if s.With != nil || len(s.GroupBy) > 0 || s.GroupingSets != nil ||
		s.Having != nil || len(s.WindowClause) > 0 ||
		s.Limit != nil || s.Offset != nil {
		return nil, false, false, nil
	}
	// M0148-0001c slices (b)/(c): the tlist length is NOT a planagg.c gate. It
	// loops the min/max aggs of root->agginfos (planagg.c:160-183, one InitPlan
	// per agg) and create_minmaxagg_plan's tlist keeps EVERY non-aggregate
	// entry beside the InitPlan Params (createplan.c:2588-2612:
	// `make_result(tlist, quals, NULL)` over the surviving tlist). aggregates.sql's
	// `select max(unique2), generate_series(1,3) as g from tenk1 order by g desc`
	// (expected block postgres/src/test/regress/expected/aggregates.out:1169-1180)
	// is the one-agg form; the minmaxtest block (aggregates.out:1069-1092) is the
	// two-agg form (`select min(f1), max(f1) from minmaxtest`, InitPlan 1 +
	// InitPlan 2 over one childless Result). Every min/max target must be a
	// STRICT per-agg shape (can_minmax_aggs, planagg.c:236-306 via
	// strictMinMaxTarget); a tlist carrying a min/max-named call that is not the
	// built-in shape (DISTINCT, FILTER, window, …) declines the whole rewrite.
	var aggIdx []int
	for i, t := range s.Targets {
		if mm, isMM := strictMinMaxTarget(t.Expr); isMM {
			if own, err := ownAggCall(mm, ctx, cat); err != nil || own != parser.Expr(mm) {
				return nil, false, false, err // an outer query's aggregate
			}
			aggIdx = append(aggIdx, i)
		} else if fc, isCall := t.Expr.(*parser.FuncCall); isCall &&
			(strings.EqualFold(fc.Name.Name, "min") || strings.EqualFold(fc.Name.Name, "max")) {
			return nil, false, false, nil
		}
	}
	if len(aggIdx) == 0 {
		return nil, false, false, nil
	}
	// planagg.c:121-137: the jointree must collapse to ONE RTE_RELATION. The
	// FROM must therefore be a single plain relation — NOT a subquery, table
	// function, CTE, VALUES, view or inheritance/partition parent. The rewrite
	// builds a FRESH inner scan over the catalog table, so a derived/CTE source
	// (whose binding's catalog.Table is synthetic — e.g. planSubqueryRangeVar's
	// `catalog.Table{Name: rv.Alias}`) would be mislabelled as a heap relation
	// and scanned as an empty/incorrect table.
	if len(s.From) != 1 || s.From[0].Subquery != nil || s.From[0].TableFunc != nil {
		return nil, false, false, nil
	}
	rv := s.From[0]
	if rv.Schema == "" {
		if ce := lookupPlannedCTE(cat, rv.Name); ce != nil {
			return nil, false, false, nil
		}
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: rv.Schema, Name: rv.Name})
	if !ok || tbl.View != nil || tbl.IsMatView {
		return nil, false, false, nil
	}
	// Partitioned parents store no rows (planIndexScanFromWhere:8316), so
	// the rule arms' fresh scans over tbl would be wrong. The subquery
	// planned by the path search expands the appendrel itself
	// (M0148-0001c3a5 (a)): a partitioned parent takes only that route
	// (searchOnly).
	searchOnly := len(tbl.PartitionKey) > 0
	// M0148-0001c slice (c2): a plain `FROM parent` over an inheritance tree
	// is an appendrel (expand_inherited_rtentry). planagg.c:121-137 accepts
	// it — the RTE is still one RTE_RELATION — and build_minmax_path's
	// presorted path over it is the Merge Append of the members' ordered
	// index paths (generate_orderedappend_paths). `FROM ONLY parent`
	// (rte->inh = false) stays the plain single-relation shape.
	var members []*catalog.Table
	if im := inMemoryCat(cat); im != nil && !rv.Only && !searchOnly {
		members = im.AllInheritors(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid), currentTempOwner(cat))
	}
	// The rewrite's own scans read local storage.
	for _, m := range append([]*catalog.Table{tbl}, members...) {
		searchOnly = searchOnly || m.ForeignServerName != ""
	}
	byCost = searchOnly
	refname := rv.Alias
	if refname == "" {
		refname = tbl.Name
	}

	// Slice (b): every non-agg target must survive the rewrite's emptied
	// main jointree. build_minmax_path moves the relation RTE into the
	// InitPlan subquery (planagg.c:362-420 builds a fresh single-column RTE)
	// and PG plans the main query over the jointree-less Query, so a relation
	// Var in the main tlist has no range table left to resolve against;
	// create_minmaxagg_plan keeps only entries that compute without one
	// (createplan.c:2588-2612). Mirror that here: each non-agg target must
	// resolve to a constant expression, or to a bare generate_series over
	// constants — the tlist SRF createplan.c leaves in the Result's targets
	// for the ProjectSet above to expand. Column refs, sublinks, other
	// aggregates and other SRF kinds (unnest, regexp_matches, user SRFs)
	// decline to the ordinary Aggregate path.
	survivors := make([]Expr, len(s.Targets))
	for i, t := range s.Targets {
		if intHas(aggIdx, i) {
			continue
		}
		e, ok := minmaxTListSurvivor(t.Expr, ctx)
		if !ok {
			return nil, false, false, nil
		}
		survivors[i] = e
	}

	// One InitPlan per strict min/max target, in tlist order (planagg.c:160-183
	// walks root->agginfos in the order preprocessing_minmax_aggregates
	// collected them, i.e. the tlist order: InitPlan 1 = the FIRST agg). Each
	// build re-resolves the WHERE inside the builder: the IOS cond remap below
	// rewrites ColumnRef coordinates into covered-index space, so the resolved
	// predicate Expr must not be shared across InitPlans.
	pos := s.Pos()
	initExprs := make([]Expr, 0, len(aggIdx))
	aggCols := make([]SchemaColumn, 0, len(aggIdx))
	for _, ai := range aggIdx {
		t := s.Targets[ai]
		fc, isCall := t.Expr.(*parser.FuncCall)
		if !isCall {
			return nil, false, false, nil
		}
		init, sc, ok, berr := buildMinMaxInitPlan(s, cat, ctx, tbl, members, refname, fc, &t, searchOnly)
		if berr != nil {
			return nil, false, false, berr
		}
		if !ok {
			return nil, false, false, nil
		}
		initExprs = append(initExprs, init)
		aggCols = append(aggCols, sc)
		// Without an index for the order the aggregation is usually cheaper, and
		// the index of an expression has to be read with its table.
		arg, _ := resolveExpr(fc.Args[0], ctx)
		_, isCol := arg.(*ColumnRef)
		if sq, isSub := init.(*SubqueryExpr); isSub && (sq.ParamInitPlan || !minmaxPlanPresorted(sq.Plan) || !isCol && !isConstantExpr(arg)) {
			byCost = true
		}
	}
	// ---- gate tail: assemble the rewritten top node (createplan.c:2546-2612
	// create_minmaxagg_plan) ----
	if len(s.Targets) == 1 {
		res := &Result{pos: pos, Targets: []Expr{initExprs[0]},
			schema: Schema{{Name: aggCols[0].Name, Type: aggCols[0].Type}}}
		chargeMinMaxResult(res, initExprs)
		return res, byCost, true, nil
	}
	resTargets := make([]Expr, 0, len(s.Targets))
	resSchema := make(Schema, 0, len(s.Targets))
	// The ProjectSet's OtherExprs (its non-SRF target expressions): the agg
	// slots and the const slots read the Result's row by position; an SRF slot
	// is nil, which is the executor's marker for "filled from SrfCols"
	// (operators_project_set.go, as buildSelectSrfProjectSet builds it).
	other := make([]Expr, len(s.Targets))
	psSchema := make(Schema, len(s.Targets))
	var srfCols []SrfCol
	nextAgg := 0
	for i, t := range s.Targets {
		if nextAgg < len(aggIdx) && aggIdx[nextAgg] == i {
			sc := aggCols[nextAgg]
			other[i] = &ColumnRef{pos: pos, Index: len(resTargets), Name: sc.Name, Type: sc.Type}
			resTargets = append(resTargets, initExprs[nextAgg])
			resSchema = append(resSchema, sc)
			psSchema[i] = sc
			nextAgg++
			continue
		}
		name := t.Alias
		if name == "" {
			if fc, ok := t.Expr.(*parser.FuncCall); ok && fc.Name.Schema == "" {
				name = strings.ToLower(fc.Name.Name)
			} else {
				name = exprOutputName(t.Expr)
			}
		}
		e := survivors[i]
		if fc, isGS := e.(*FuncCall); isGS && len(fc.Args) >= 2 {
			// A tlist SRF is NOT a Result target to evaluate: PG leaves the
			// funcexpr in the Result's tlist and sets a ProjectSet ABOVE it
			// (createplan.c's MinMaxAggPath tlist keeps the funcexpr; the
			// ProjectSet expands it against the childless Result's single
			// row). goopg's SrfCol carries the resolved args instead.
			sc := newGenerateSeriesCol(i, fc.Args)
			srfCols = append(srfCols, sc)
			psSchema[i] = SchemaColumn{Name: name, Type: catalog.Type{Name: sc.Type}}
			continue
		}
		other[i] = &ColumnRef{pos: pos, Index: len(resTargets), Name: name, Type: exprType(e)}
		resTargets = append(resTargets, e)
		resSchema = append(resSchema, SchemaColumn{Name: name, Type: exprType(e)})
		psSchema[i] = SchemaColumn{Name: name, Type: exprType(e)}
	}
	res := &Result{pos: pos, Targets: resTargets, schema: resSchema}
	chargeMinMaxResult(res, initExprs)
	if len(srfCols) == 0 {
		// Const-only extras: the childless Result emits them in its one row.
		// PG adds the ProjectSet only when the tlist holds a set-returning
		// expr (createplan.c's tlist SRF split), so no ProjectSet here.
		return res, byCost, true, nil
	}
	return &ProjectSet{pos: pos, Child: res, SrfCols: srfCols,
		OtherExprs: other, schema: psSchema}, byCost, true, nil
}

// buildMinMaxInitPlan implements build_minmax_path (planagg.c:316-448) for ONE
// strict min/max target of rewriteMinMaxAggregates: the InitPlan subquery
// `SELECT <arg> FROM t WHERE <arg> IS NOT NULL [AND <where>] ORDER BY <arg>
// <ASC NULLS LAST | DESC NULLS FIRST> LIMIT 1` — the IOS / composite-prefix /
// SeqScan / const-Result shapes below — returned as the non-correlated scalar
// SubqueryExpr plus its output column. PG names the minmaxagg TLE after the
// aggregate (`min`/`max`) unless the tlist supplied an alias. ok=false mirrors
// build_minmax_path returning false (no MinMaxAggPath): the gate then keeps
// the ordinary Aggregate path; resolve errors propagate.
//
// The WHERE qual is resolved INSIDE this builder (not threaded from the gate):
// the IOS cond remap rewrites ColumnRef Index values into covered-index
// coordinates, so one resolved Expr shared across two InitPlans (slice (c):
// `min(f1), max(f1)` over one table) would be remapped twice.
//
// members non-empty marks tbl as an inheritance parent whose appendrel the
// subquery scans (slice (c2)); refname is the parent RTE's alias name the
// member scans print under (`minmaxtest minmaxtest_1`).
func buildMinMaxInitPlan(s *parser.SelectStmt, cat catalog.Catalog, ctx *resolveContext, tbl *catalog.Table, members []*catalog.Table, refname string, fc *parser.FuncCall, t *parser.ResTarget, searchOnly bool) (Expr, SchemaColumn, bool, error) {
	// min → forward IOS (isMax=false); max → Backward IOS (isMax=true).
	if fc.Name.Schema != "" {
		return nil, SchemaColumn{}, false, nil
	}
	isMax := false
	if strings.EqualFold(fc.Name.Name, "max") {
		isMax = true
	} else if !strings.EqualFold(fc.Name.Name, "min") {
		return nil, SchemaColumn{}, false, nil
	}
	// Per-agg reject (can_minmax_aggs, planagg.c:236-306): arg count,
	// DISTINCT, ORDER BY, FILTER, window, WITHIN GROUP, star.
	if len(fc.Args) != 1 || fc.Star || fc.Distinct || fc.Over != nil ||
		fc.Filter != nil || len(fc.OrderBy) > 0 || len(fc.WithinGroup) > 0 {
		return nil, SchemaColumn{}, false, nil
	}
	pos := s.Pos()

	// Resolve the agg arg against the ORIGINAL context. For a column arg the
	// resolved Index is in table-column order — exactly the coordinate space of
	// the fresh inner scan schemas below. For a constant arg (S6 Slice 3d) the
	// resolved value IS the target (`SELECT 100 …`, planagg.c build_minmax_path).
	argExpr, err := resolveExpr(fc.Args[0], ctx)
	if err != nil {
		return nil, SchemaColumn{}, false, err
	}
	// S6 Slice 3d: the arg may be a plain column Var or a constant expression
	// (`max(100)`, aggregates.sql block 14). Anything else — e.g. an expression
	// over a column like min(x + 1) — keeps the ordinary Aggregate path.
	argCR, isColumn := argExpr.(*ColumnRef)
	if !isColumn && !isConstantExpr(argExpr) {
		// An expression can be read in order from an index on it, which the path
		// search finds.
		if !slices.ContainsFunc(plannerIndexes(cat, tbl), func(idx *catalog.Index) bool { return slices.Contains(idx.Columns, "") }) {
			return nil, SchemaColumn{}, false, nil
		}
		searchOnly = true
	}
	// Hoisted so the column and constant branches (below) can both assign them
	// and the shared top-level wrap can read them.
	var inner Node
	var colType catalog.Type
	label := "min"
	if isMax {
		label = "max"
	}
	if t.Alias != "" {
		label = t.Alias
	}

	// Resolve the WHERE qual once, up-front, and reject correlation before
	// choosing the scan shape. Hoisted above the branch: a correlated qual
	// (block 8's `unique1 > f1` — a class-8 outer-subplan rendering gap) must
	// reject the whole rewrite regardless of index availability, because the
	// non-correlated SubqueryExpr cannot carry a parameterised inner plan.
	var wherePred Expr
	correlated := false
	if s.Where != nil {
		wherePred, err = resolveExpr(s.Where, ctx)
		if err != nil {
			return nil, SchemaColumn{}, false, err
		}
		if err = coerceToBoolean(cat, &wherePred, "WHERE"); err != nil {
			return nil, SchemaColumn{}, false, err
		}
		walkExprTree(wherePred, func(e Expr) {
			if _, ok := e.(*OuterColumnRef); ok {
				correlated = true
			}
		})
		if correlated {
			// M0146-0114: PG still builds the min/max InitPlan when the WHERE
			// reads an enclosing query level (build_minmax_path inside a
			// correlated SubPlan; regress aggregates' `select f1, (select
			// min(unique1) from tenk1 where unique1 > f1)`): the InitPlan
			// takes the outer value as a param and re-runs when it changes.
			// The inner query sits one sublink deeper than this level, so its
			// outer references move one level up the scope stack. A sublink
			// inside the WHERE keeps the old decline: the shift does not
			// descend into nested plans.
			deeper, ok := deepenOuterRefs(wherePred)
			if !ok {
				return nil, SchemaColumn{}, false, nil
			}
			wherePred = deeper
		}
	}

	if searchOnly {
		// A partitioned parent (M0148-0001c3a5 (a)) or a foreign table: only the subquery the
		// path search plans over the appendrel, presorted, or no rewrite.
		if isColumn {
			colType = argCR.Type
			if col, ok := cat.LookupColumn(tbl, argCR.Name); ok {
				colType = col.Type
			}
		} else if colType = exprType(argExpr); colType.Name == "" || isConstantExpr(argExpr) {
			return nil, SchemaColumn{}, false, nil
		}
		planned, ok := planPresortedMinMaxSubquery(s, ctx, cat, fc.Args[0], isMax)
		if !ok {
			return nil, SchemaColumn{}, false, nil
		}
		inner = planned
	} else if isColumn {
		// Column-arg branch (min/max over a column): the index-driven scan
		// shapes. The const-arg else-branch below needs no index at all.
		colType = argCR.Type
		if col, ok := cat.LookupColumn(tbl, argCR.Name); ok {
			colType = col.Type
		}

		// `<col> IS NOT NULL`, prepended to the subquery's quals (build_minmax_path).
		// The executor treats it as a residual filter; functionally redundant at
		// runtime (ASC NULLS LAST reads the first non-null first) but required for
		// the EXPLAIN Index Cond / Filter line to match PG. TWO instances are built
		// because the two scan shapes expose different row widths, and the executor
		// resolves *ColumnRef by Index only (internal/executor/expr.go): the IOS
		// output is 1-wide (Covered: [agg col] at Index 0), while the SeqScan decodes
		// the FULL table row (agg col at argCR.Index). Sharing one instance across
		// both would be the S6 filtered-cond latent bug: an IOS Cond ref at the table
		// position is out-of-range on the 1-wide row unless the agg column happens to
		// be table index 0.
		//
		// isNotNull: full-table position — for the SeqScan fallback's Filter.
		isNotNull := &IsNullExpr{pos: pos, Operand: &ColumnRef{
			// SourceTableIdx 1: the fresh inner scan is a new single-relation plan
			// whose own source is source index 1 (tableSchemaWithSource(tbl, 1)),
			// NOT the outer query's binding.
			pos: pos, Index: argCR.Index, Name: argCR.Name, Type: argCR.Type,
			SourceTableIdx: 1,
		}, Negated: true}
		// isNotNullIOS: covered-row position (Index 0) — for the IOS Cond.
		isNotNullIOS := &IsNullExpr{pos: pos, Operand: &ColumnRef{
			pos: pos, Index: 0, Name: argCR.Name, Type: argCR.Type,
			SourceTableIdx: 1,
		}, Negated: true}

		if len(members) > 0 {
			// Slice (c2): the appendrel's presorted path is a Merge Append of
			// one ordered index path per member. A WHERE qual would have to be
			// pushed into every member (set_append_rel_size's per-child
			// restriction translation) — not built here; it declines.
			if wherePred != nil || indexOnlyScanRejected(cat) {
				return nil, SchemaColumn{}, false, nil
			}
			merge, ok := buildMinMaxAppendRelMerge(cat, ctx, tbl, members, refname, argCR, colType, isMax, pos)
			if !ok {
				return nil, SchemaColumn{}, false, nil
			}
			inner = &Limit{pos: pos, Child: merge, Limit: &IntegerConst{pos: pos, Value: 1}}
		}

		// A btree index whose leading column is the agg column supplies the sorted
		// path for free (build_minmax_path's cheapest-path-for-pathkeys; the index's
		// natural ASC order IS min's pathkey). findBTreeIndexForColumn declines
		// partial indexes — correct, their predicate is unproven here. A WHERE qual
		// may ride on the IOS Cond ONLY when it references no column other than the
		// agg column (the IOS decodes just the covered column; any other ref would be
		// out-of-range on the 1-wide row — e.g. `min(unique1) WHERE ten = 3` stays on
		// the SeqScan fallback, as PG would leave it a heap-fetch residual).
		// The index-only shape is off the table when the session disabled it
		// (review/260831-2 X-8) — the SeqScan+Agg fallback below is what PG
		// falls back to as well.
		if idx := findBTreeIndexForColumn(cat, tbl, argCR.Name, nil, wherePred); inner == nil && idx != nil &&
			!indexOnlyScanRejected(cat) &&
			(wherePred == nil || wherePredSafeForIOS(wherePred, argCR)) {
			covered, ok := cat.LookupColumn(tbl, argCR.Name)
			if !ok {
				return nil, SchemaColumn{}, false, nil
			}
			cond := Expr(isNotNullIOS)
			if wherePred != nil {
				// The safe-push check above guarantees every ColumnRef in wherePred is
				// the agg column, so remapping agg refs argCR.Index -> 0 against the
				// resolver schema is exact (remapColumnRefsToSchema silently maps a
				// name missing from newIndex to 0 — the reason the check must run
				// first). Copy-on-write is fine: wherePred is freshly resolved and not
				// shared with any other plan fragment.
				wherePredIOS := remapColumnRefsToSchema(wherePred, ctx.schema,
					map[string]int{argCR.Name: 0})
				// andExpr(isNotNullIOS, wherePredIOS): IS NOT NULL is the LEFT
				// conjunct (planagg.c:385-396 lcons-prepends it; indxpath.c:2764 makes
				// it a real btree index qual), so formatExprQual renders it in strict
				// left-then-right tree order as
				// `((unique1 IS NOT NULL) AND (unique1 < 42))`. The reverse order —
				// used by the SeqScan Filter's andExpr(pos, wherePred, isNotNull) — is
				// wrong for the Index Cond line.
				cond = andExpr(pos, isNotNullIOS, wherePredIOS)
			}
			ios := &IndexOnlyScan{
				pos:      pos,
				Table:    tbl,
				Index:    idx,
				Covered:  []catalog.Column{*covered},
				Cond:     cond,
				Backward: minmaxScanBackward(idx, 0, isMax),
				schema: Schema{{Name: argCR.Name, Type: colType,
					SourceTableIdx: 1}},
			}
			// M0148-0001c1: price the path build_minmax_path takes
			// (cost_index, index-only), its restriction the NullTest plus
			// the pushed WHERE, all of it index quals.
			selExpr := Expr(isNotNull)
			if wherePred != nil {
				selExpr = andExpr(pos, isNotNull, wherePred)
			}
			stampMinMaxIndexOnlyCost(ios, cat, ctx.settings.costParams(), tbl, idx,
				clauseSelectivity(selExpr, &SeqScan{Table: tbl, schema: ctx.schema}),
				len(splitConjuncts(cond, nil)), 0)
			inner = &Limit{pos: pos, Child: ios, Limit: &IntegerConst{pos: pos, Value: 1}}
		}

		// Composite-prefix branch (S6 Slice 3c, ledger row 1371): a btree index
		// whose FIRST columns are bound by WHERE `col = const` equalities and whose
		// NEXT column is the agg column supplies the sorted path for free —
		// `min(tenthous) WHERE thousand = 33` over tenk1_thous_tenthous (block 6).
		// build_minmax_path (planagg.c:316) is generic: the prefix equality makes
		// the leading pathkey EC_MUST_BE_REDUNDANT (pathkeys.c:158-178,
		// pathnodes.h:1473), so the ORDER BY pathkeys begin at the agg column — a
		// non-leading agg column works exactly when a WHERE equality binds the
		// leading prefix.
		if inner == nil {
			if idx, prefixQuals, k, ok := findCompositePrefixIndexForColumn(cat, tbl, argCR.Name, wherePred); ok &&
				!indexOnlyScanRejected(cat) { // review/260831-2 X-8, as the single-column arm above
				// Covered + ios.schema in index-column order idx.Columns[0..k] —
				// the prefix columns then the agg column, each at SourceTableIdx 1
				// (the fresh inner scan's own single source). The agg column's type
				// is the already-computed colType; prefix types come from the catalog.
				coveredCols := make([]catalog.Column, 0, k+1)
				iosSchema := make(Schema, 0, k+1)
				remap := make(map[string]int, k+1)
				for i := 0; i <= k; i++ {
					name := idx.Columns[i]
					colTypeForName := colType
					if name != argCR.Name {
						col, ok := cat.LookupColumn(tbl, name)
						if !ok {
							return nil, SchemaColumn{}, false, nil
						}
						colTypeForName = col.Type
					}
					coveredCols = append(coveredCols, catalog.Column{Name: name, Type: colTypeForName})
					iosSchema = append(iosSchema, SchemaColumn{Name: name, Type: colTypeForName, SourceTableIdx: 1})
					remap[name] = i
				}
				// isNotNullIOSAtK: the agg col's `IS NOT NULL` at its covered
				// position k — NOT the Slice 3b Index-0 isNotNullIOS (the prefix
				// columns now occupy covered positions 0..k-1).
				isNotNullIOSAtK := &IsNullExpr{pos: pos, Operand: &ColumnRef{
					pos: pos, Index: k, Name: argCR.Name, Type: argCR.Type,
					SourceTableIdx: 1,
				}, Negated: true}
				// Remap each prefix qual's ColumnRefs from the resolver-schema
				// (table-column) positions to the covered-row positions 0..k-1.
				// findCompositePrefixIndexForColumn's allEq + len(eqs)==k gates
				// prove every ref is a prefix column, so remapColumnRefsToSchema's
				// silent-Index-0 fallback (a name missing from the remap) is never
				// hit.
				remapped := make([]Expr, len(prefixQuals))
				for i, q := range prefixQuals {
					remapped[i] = remapColumnRefsToSchema(q, ctx.schema, remap)
				}
				// Conjunct order: prefix quals LEFT, `IS NOT NULL` RIGHT — the
				// reverse of Slice 3b's single-col order (isNotNull LEFT), matching
				// the oracle's `Index Cond: ((thousand = 33) AND (tenthous IS NOT
				// NULL))` (aggregates.out:1052-1057).
				var cond Expr
				if k == 1 {
					cond = andExpr(pos, remapped[0], isNotNullIOSAtK)
				} else {
					combined := remapped[0]
					for _, q := range remapped[1:] {
						combined = andExpr(pos, combined, q)
					}
					cond = andExpr(pos, combined, isNotNullIOSAtK)
				}
				ios := &IndexOnlyScan{
					pos:      pos,
					Table:    tbl,
					Index:    idx,
					Covered:  coveredCols,
					Cond:     cond,
					Backward: minmaxScanBackward(idx, k, isMax),
					schema:   iosSchema,
				}
				// M0148-0001c2 arm (3): cost_index over the prefix equalities and
				// the NullTest, all k+1 of them index quals; the path's tlist is the
				// agg column alone (the Project above slices it), so that is the width.
				selExpr := Expr(isNotNull)
				for _, q := range prefixQuals {
					selExpr = andExpr(pos, q, selExpr)
				}
				stampMinMaxIndexOnlyCost(ios, cat, ctx.settings.costParams(), tbl, idx,
					clauseSelectivity(selExpr, &SeqScan{Table: tbl, schema: ctx.schema}), k+1, 0)
				if pc, ok := ios.PlanCostInfo(); ok {
					pc.PlanWidth = TupleWidth(Schema{{Name: argCR.Name, Type: colType}})
					ios.setPlanCost(pc)
				}
				// The k+1-wide covered row must be sliced down to the agg column so
				// the InitPlan emits exactly one column. The Project sits ABOVE the
				// IOS and BELOW the Limit, mirroring the SeqScan fallback's
				// invisible Project (walkPlanFiltered skips Project wrappers), so
				// the rendered shape stays `Limit -> Index Only Scan` as upstream.
				proj := &Project{pos: pos, Child: ios,
					Targets: []Expr{&ColumnRef{pos: pos, Index: k, Name: argCR.Name,
						Type: argCR.Type, SourceTableIdx: 1}},
					schema: Schema{{Name: argCR.Name, Type: colType, SourceTableIdx: 1}}}
				inner = &Limit{pos: pos, Child: proj, Limit: &IntegerConst{pos: pos, Value: 1}}
			}
		}

		if inner == nil && !minmaxPresortedIndexExists(cat, tbl, argCR.Name, wherePred) {
			// M0146-0005du: no index can order the column. PG's
			// build_minmax_path only takes a PRESORTED path —
			// get_cheapest_fractional_path_for_pathkeys over the final rel's
			// pathlist, with no explicit Sort added (planagg.c:443-448) — and
			// returns false without one, so preprocess_minmax_aggregates adds
			// no MinMaxAgg path and the plain Aggregate stands. Declining here
			// keeps the Aggregate; the Sort fallback below is reached only when
			// such an index exists but the index-only probe declined (PG would
			// take that index path — ledgered).
			//
			// M0148-0001c slice (d): unless a WHERE conjunct pins the agg
			// column to a pseudo-constant (`f1 = 5`, or a correlated
			// `t1.f1 = t0.f1` — an outer Var is a Param in the subquery).
			// The equality puts the column in an EquivalenceClass with a
			// constant, so its pathkey is redundant (pathkeys.c
			// make_pathkey_from_sortinfo / EC_MUST_BE_REDUNDANT) and
			// query_pathkeys come out empty: every path is "presorted", and
			// the cheapest — the plain filtered seq scan — is taken with no
			// Sort (aggregates.out:1308-1316, `Limit → Seq Scan on int4_tbl
			// t1 / Filter: ((f1 IS NOT NULL) AND (f1 = t0.f1))`).
			if !minmaxArgPinnedByEquality(wherePred, argCR) {
				return nil, SchemaColumn{}, false, nil
			}
			alias := refname
			if alias == tbl.Name {
				alias = ""
			}
			seq := &SeqScan{pos: pos, Table: tbl, Alias: alias, schema: tableSchemaWithSource(tbl, 1)}
			// The scan's restriction list: build_minmax_path's NullTest is
			// lcons'd first; the EC equalities come back after every other
			// qual (generate_base_implied_equalities), and order_qual_clauses
			// keeps cost ties in that order.
			conj := equivalenceClausesLast(append([]Expr{isNotNull}, splitConjuncts(wherePred, nil)...), nil)
			pred := conj[0]
			for _, c := range conj[1:] {
				pred = andExpr(pos, pred, c)
			}
			filt := &Filter{pos: pos, Child: seq, Predicate: pred}
			// M0148-0001c2 arm (3): the Filter carries the scan's quals, so
			// it takes cost_seqscan's price — EXPLAIN prints the pair as one
			// `Seq Scan` line.
			stampMinMaxSeqScanCost(filt, cat, ctx.settings.costParams(), tbl, pred,
				clauseSelectivity(andExpr(pos, isNotNull, wherePred), &SeqScan{Table: tbl, schema: ctx.schema}),
				TupleWidth(Schema{{Name: argCR.Name, Type: colType}}))
			proj := &Project{pos: pos, Child: filt,
				Targets: []Expr{&ColumnRef{pos: pos, Index: argCR.Index, Name: argCR.Name,
					Type: argCR.Type, SourceTableIdx: 1}},
				schema: Schema{{Name: argCR.Name, Type: colType, SourceTableIdx: 1}}}
			inner = &Limit{pos: pos, Child: proj, Limit: &IntegerConst{pos: pos, Value: 1}}
		}
		if inner == nil && correlated && len(members) == 0 {
			// The aggregation, which reads the rows of one outer row, is often
			// cheaper: rewriteMinMaxAggregates has them compared.
			planned, ok := planPresortedMinMaxSubquery(s, ctx, cat, fc.Args[0], isMax)
			if !ok {
				return nil, SchemaColumn{}, false, nil
			}
			inner = planned
		}
		if inner == nil && !correlated && len(members) == 0 {
			// M0148-0001c3a5 (a): build_minmax_path plans the subquery
			// through query_planner — every index path the search knows,
			// not only the rule arms above (whose IOS arm admits a WHERE
			// over the agg column alone). `min(a) … WHERE b = 5` over
			// (a, b) is then PG's `Index Only Scan … Index Cond: ((a IS
			// NOT NULL) AND (b = 5))`. The Sort fallback below stays for
			// a body the search declines.
			planned, presorted, ok := planMinMaxSubqueryViaSearch(s, ctx, cat, fc.Args[0], isMax)
			if ok && !presorted {
				// No presorted path: build_minmax_path returns false and
				// the plain Aggregate stands (planagg.c:443-448).
				return nil, SchemaColumn{}, false, nil
			}
			if ok {
				inner = planned
			}
		}
		if inner == nil {
			// SeqScan fallback: no qualifying index — neither the leading-column
			// findBTreeIndexForColumn (which matches only when idx.Columns[0] is the
			// agg column) nor the composite findCompositePrefixIndexForColumn
			// matched — or a WHERE qual referencing a non-covered column. Build the
			// full sorted plan.
			seqSchema := tableSchemaWithSource(tbl, 1)
			seq := &SeqScan{pos: pos, Table: tbl, schema: seqSchema}
			f := &Filter{pos: pos, Child: seq, Predicate: andExpr(pos, wherePred, isNotNull)}
			sortKey := &ColumnRef{pos: pos, Index: argCR.Index, Name: argCR.Name,
				Type: argCR.Type, SourceTableIdx: 1}
			// sortClause: min is ASC NULLS LAST, max is DESC NULLS FIRST
			// (fetch_agg_sort_op `<` / `>`, nulls_first=false / true —
			// planagg.c:163-179).
			sort := &Sort{pos: pos, Child: f,
				Keys: []SortKey{{Expr: sortKey, Desc: isMax, NullsFirst: isMax}}}
			// PG's build_minmax_path subquery targetlist is JUST the min column
			// (single-TLE tlist), so the InitPlan must emit exactly one column. The
			// IOS path achieves that by decoding only the covered column; goopg's
			// SeqScan always decodes the FULL table row (cols = table.Columns), so a
			// Project slices it down to the target column. The Project sits ABOVE the
			// Sort (whose key indexes the full row, untouched). It is invisible in
			// EXPLAIN — walkPlanFiltered skips Project wrappers ("PG has no
			// Projection plan node", operators_explain.go) — so the rendered shape
			// stays `Limit -> Sort -> SeqScan` exactly as upstream produces.
			proj := &Project{pos: pos, Child: sort,
				Targets: []Expr{&ColumnRef{pos: pos, Index: argCR.Index, Name: argCR.Name,
					Type: argCR.Type, SourceTableIdx: 1}},
				schema: Schema{{Name: argCR.Name, Type: colType, SourceTableIdx: 1}}}
			inner = &Limit{pos: pos, Child: proj, Limit: &IntegerConst{pos: pos, Value: 1}}
		}
	} else {
		// Constant-arg branch (S6 Slice 3d): max(100) has no column to index.
		// build_minmax_path builds `SELECT 100 … WHERE 100 IS NOT NULL LIMIT 1`;
		// the const qual becomes a one-time filter on a Result node (nodeResult.c
		// resconstantqual), no Sort (ORDER BY a const is dropped) and no per-row
		// Filter. Fail-closed: only when there is no WHERE (a WHERE with a const
		// arg would need a Filter above the scan — out of scope, stays on the
		// Aggregate path) and the constant has a resolvable type.
		if wherePred != nil {
			return nil, SchemaColumn{}, false, nil
		}
		ct, ok := ExprResultType(argExpr)
		if !ok {
			return nil, SchemaColumn{}, false, nil // untyped constant (e.g. NULL literal)
		}
		colType = ct
		otf := &IsNullExpr{pos: pos, Operand: argExpr, Negated: true}
		seq := &SeqScan{pos: pos, Table: tbl, schema: tableSchemaWithSource(tbl, 1)}
		// M0148-0001c2 arm (3): a plain cost_seqscan, its tlist the constant.
		stampMinMaxSeqScanCost(seq, cat, ctx.settings.costParams(), tbl, nil, 1,
			TupleWidth(Schema{{Name: label, Type: colType}}))
		innerRes := &Result{pos: pos, Targets: []Expr{argExpr},
			OneTimeFilter: otf, Child: seq,
			schema: Schema{{Name: label, Type: colType, SourceTableIdx: 1}}}
		inner = &Limit{pos: pos, Child: innerRes,
			Limit: &IntegerConst{pos: pos, Value: 1}}
	}

	// The InitPlan: a non-correlated scalar SubqueryExpr whose inner plan emits
	// exactly one column (the min) and at most one row. evalSubquery's
	// constant-key cache IS upstream's InitPlan-once-per-statement semantics
	// (executor/expr.go evalSubquery; subplan.go header).
	init := &SubqueryExpr{pos: pos, Plan: inner, IsNonCorrelated: !correlated, ParamInitPlan: correlated}

	return init, SchemaColumn{Name: label, Type: colType}, true, nil
}

// minmaxScanBackward is the scan direction build_minmax_path's ordered index
// path takes for the agg column at index key position k: min wants ASC, max
// DESC (fetch_agg_sort_op), and build_index_pathkeys reads a DESC key column
// backward for ASC (indxpath.c ForwardScanDirection vs BackwardScanDirection
// per the index's indoption). The IndexOnlyScan reads its index in natural
// order and Backward reverses it, so a DESC column flips the flag: `max(x)`
// over `(x desc)` is a FORWARD scan. (Before M0148-0001c (c2) the flag was
// isMax alone, and `max(x)` over a DESC index returned the minimum.)
// planPresortedMinMaxSubquery is the cheapest presorted plan of the search, which
// build_minmax_path takes also where a sort is cheaper; add_path compares it with
// the aggregation.
func planPresortedMinMaxSubquery(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog, arg parser.Expr, isMax bool) (Node, bool) {
	planned, presorted, ok := planMinMaxSubqueryViaSearch(s, ctx, cat, arg, isMax)
	if ok && !presorted && ctx.settings.EnableSort {
		unsorted := *ctx
		unsorted.settings.EnableSort = false
		planned, presorted, ok = planMinMaxSubqueryViaSearch(s, &unsorted, cat, arg, isMax)
	}
	return planned, ok && presorted
}

// planMinMaxSubqueryViaSearch is build_minmax_path's subquery planned by the
// path search: `SELECT <arg> FROM <from> WHERE <arg> IS NOT NULL [AND
// <where>] ORDER BY <arg> [DESC] LIMIT 1` (planagg.c:362-420: the NullTest
// lcons'd ahead of the jointree quals; fetch_agg_sort_op's `<` for min
// with NULLS LAST, `>` for max with NULLS FIRST), as a scalar sublink body
// under the min/max query's own scope. presorted reports a Limit over a
// presorted path (minmaxPlanPresorted); ok is false when planning fails —
// the caller's rule-built fallback then stands.
func planMinMaxSubqueryViaSearch(s *parser.SelectStmt, ctx *resolveContext, cat catalog.Catalog, arg parser.Expr, isMax bool) (plan Node, presorted, ok bool) {
	if s == nil || ctx == nil || cat == nil || arg == nil {
		return nil, false, false
	}
	where := parser.Expr(&parser.IsNullExpr{Operand: arg, Negated: true})
	if s.Where != nil {
		where = &parser.BinaryOp{Op: parser.OpAnd, Left: where, Right: s.Where}
	}
	sub := &parser.SelectStmt{
		With:      s.With,
		Targets:   []parser.ResTarget{{Expr: arg}},
		From:      s.From,
		FromExprs: s.FromExprs,
		Where:     where,
		OrderBy:   []parser.SortBy{{Expr: arg, Desc: isMax}},
		Limit:     &parser.IntegerConst{Value: 1},
	}
	if st := planStateOf(cat); st != nil {
		st.localFinal = sub
	}
	n, err := planSelectWithParent(sub, cat, ctx, ctx.settings, rtableScopeFrom(ctx))
	if err != nil || n == nil || len(n.Output()) != 1 {
		return nil, false, false
	}
	return n, minmaxPlanPresorted(n), true
}

// minmaxPlanPresorted reports whether the planned min/max subquery reads a
// presorted path under its Limit: build_minmax_path takes only
// get_cheapest_fractional_path_for_pathkeys over the final rel's pathlist,
// with no explicit Sort (planagg.c:443-448). A body whose Limit sits on a
// Sort is not one PG would build: the min/max rewrite declines.
func minmaxPlanPresorted(n Node) bool {
	for depth := 0; depth < 8; depth++ {
		switch x := n.(type) {
		case *Project:
			n = x.Child
		case *Limit:
			c := x.Child
			for {
				pr, ok := c.(*Project)
				if !ok {
					break
				}
				c = pr.Child
			}
			_, sorted := c.(*Sort)
			_, incr := c.(*IncrementalSort)
			return !sorted && !incr
		default:
			return false
		}
	}
	return false
}

func minmaxScanBackward(idx *catalog.Index, k int, isMax bool) bool {
	desc := k < len(idx.ColDescending) && idx.ColDescending[k]
	return isMax != desc
}

// buildMinMaxAppendRelMerge builds slice (c2)'s presorted appendrel path for
// one min/max aggregate over an inheritance parent: generate_orderedappend_paths
// (allpaths.c) over the members' ordered index paths, merged by a Merge Append
// on the agg column — ASC NULLS LAST for min, DESC NULLS FIRST for max
// (planagg.c:163-179's sortop). Members are the parent itself (its own rows,
// the appendrel's first child) then every descendant in
// AllInheritors order, the order the inheritance scan fans
// out in (expand_inherited_rtentry's find_all_inheritors order).
//
// Each member is an Index Only Scan over a btree index led by the agg column,
// read in the direction minmaxScanBackward picks, with the `col IS NOT NULL`
// NullTest as its Index Cond — except a partial index whose predicate is that
// very NullTest: check_index_predicates drops a restriction the predicate
// implies from indrestrictinfo, so the scan prints no Index Cond (the
// regress `minmaxtest3i ... where f1 is not null` child). A member with no
// such index declines the whole rewrite: PG would merge a Sort over its
// cheapest path there instead, which goopg does not build here (ledgered).
//
// Naming: every member scan carries the parent's refname as its alias and a
// fresh RTID, and the chain's top link carries the parent RTE's RTID
// (allocated FIRST) — so set_rtable_names hands the parent the bare name and
// the members `_1`…`_N`, continuing across InitPlans (aggregates.out:1225-1246).
func buildMinMaxAppendRelMerge(cat catalog.Catalog, ctx *resolveContext, parent *catalog.Table, members []*catalog.Table, refname string, argCR *ColumnRef, colType catalog.Type, isMax bool, pos int) (Node, bool) {
	scope := rtableScopeFrom(ctx)
	parentRTID := scope.Alloc()
	mergeKey := SortKey{Expr: &ColumnRef{pos: pos, Index: 0, Name: argCR.Name, Type: colType, SourceTableIdx: 1},
		Desc: isMax, NullsFirst: isMax}
	all := append([]*catalog.Table{parent}, members...)
	// M0148-0001c1: root->total_table_pages over the subquery's relations —
	// every appendrel member (cost_index's index_pages_fetched input).
	totalPages := 0.0
	for _, m := range all {
		totalPages += float64(baseRelPages(m, minmaxRelTuples(cat, m)))
	}
	cp := ctx.settings.costParams()
	var sumStartup, sumTotal, sumRows float64
	var chain Node
	for _, m := range all {
		col, ok := cat.LookupColumn(m, argCR.Name)
		if !ok {
			return nil, false
		}
		idx, predNotNull := minmaxMemberIndex(cat, m, argCR.Name)
		if idx == nil {
			return nil, false
		}
		var cond Expr
		if !predNotNull {
			cond = &IsNullExpr{pos: pos, Operand: &ColumnRef{pos: pos, Index: 0, Name: argCR.Name,
				Type: colType, SourceTableIdx: 1}, Negated: true}
		}
		ios := &IndexOnlyScan{
			pos:      pos,
			Table:    m,
			Alias:    refname,
			Index:    idx,
			Covered:  []catalog.Column{*col},
			Cond:     cond,
			Backward: minmaxScanBackward(idx, 0, isMax),
			RTID:     scope.Alloc(),
			schema:   Schema{{Name: argCR.Name, Type: colType, SourceTableIdx: 1}},
		}
		// The member's restriction is the translated NullTest; a partial
		// index whose predicate is that NullTest carries it as its
		// predicate, not an index qual (genericcostestimate's
		// add_predicate_to_index_quals keeps it in the selectivity).
		nq := 1
		if predNotNull {
			nq = 0
		}
		probe := &SeqScan{Table: m, schema: tableSchemaWithSource(m, 1)}
		notNull := &IsNullExpr{pos: pos, Operand: &ColumnRef{pos: pos, Index: columnIndexOf(m, argCR.Name),
			Name: argCR.Name, Type: colType, SourceTableIdx: 1}, Negated: true}
		stampMinMaxIndexOnlyCost(ios, cat, cp, m, idx, clauseSelectivity(notNull, probe), nq, totalPages)
		pc, _ := ios.PlanCostInfo()
		sumStartup += pc.StartupCost
		sumTotal += pc.TotalCost
		sumRows += pc.PlanRows
		if chain == nil {
			chain = ios
			continue
		}
		chain = &SetOp{pos: pos, Left: chain, Right: ios, Op: parser.SetOpUnion, All: true,
			MergeKeys: []SortKey{mergeKey}}
	}
	top, ok := chain.(*SetOp)
	if !ok {
		return nil, false
	}
	top.RTID = parentRTID
	top.AppendRelName = refname
	// create_merge_append_path over the members' presorted paths: no Sort
	// is added, so the inputs' costs are summed as they stand
	// (cost_merge_append, costsize.c).
	mc := mergeAppendCost(cp, len(all), sumRows, sumStartup, sumTotal)
	top.setPlanCost(PlanCost{StartupCost: mc.Startup, TotalCost: mc.Total, PlanRows: sumRows,
		PlanWidth: TupleWidth(top.Output())})
	return top, true
}

// minmaxArgPinnedByEquality reports whether a top-level conjunct of where
// equates the agg column with a pseudo-constant — a plain constant or bind
// parameter (isPlainConstantBound), or an outer-level column, which the
// subquery sees as a Param. Such an equality makes the column's pathkey
// redundant (M0148-0001c slice (d)), so build_minmax_path needs no ordered
// path at all.
func minmaxArgPinnedByEquality(where Expr, arg *ColumnRef) bool {
	if where == nil || arg == nil {
		return false
	}
	for _, c := range splitConjuncts(where, nil) {
		b, ok := c.(*BinaryOp)
		if !ok || b.Op != parser.OpEq {
			continue
		}
		for _, side := range [][2]Expr{{b.Left, b.Right}, {b.Right, b.Left}} {
			cr, ok := side[0].(*ColumnRef)
			if !ok || cr.Name != arg.Name || cr.Index != arg.Index {
				continue
			}
			if isPlainConstantBound(side[1]) {
				return true
			}
			if _, outer := side[1].(*OuterColumnRef); outer {
				return true
			}
		}
	}
	return false
}

// stampMinMaxSeqScanCost prices a min/max InitPlan's sequential scan with
// cost_seqscan (M0148-0001c2 arm (3)): every page at seq_page_cost, every
// tuple at cpu_tuple_cost plus its restriction's per-tuple operator cost
// (cost_qual_eval: a NullTest is free, an operator is one cpu_operator_cost),
// rows the restricted relation's (clamp_row_est), width the subquery tlist's.
// node is the SeqScan itself, or the Filter that carries its quals — the pair
// EXPLAIN prints as one `Seq Scan` line.
func stampMinMaxSeqScanCost(node planCostSetter, cat catalog.Catalog, cp costParams, tbl *catalog.Table, quals Expr, sel float64, width int) {
	relTuples := minmaxRelTuples(cat, tbl)
	relPages := baseRelPages(tbl, relTuples)
	ops := 0.0
	if quals != nil {
		_, ops = qualEvalOps(quals)
	}
	c := costSeqscan(cp, relPages, relTuples, ops)
	if !(sel > 0) || sel > 1 {
		sel = 1
	}
	rows := math.RoundToEven(relTuples * sel)
	if rows < 1 {
		rows = 1
	}
	node.setPlanCost(PlanCost{StartupCost: c.Startup, TotalCost: c.Total, PlanRows: rows, PlanWidth: width})
}

// minmaxRelTuples is baserel->tuples for a min/max subquery relation:
// ANALYZE's count when there is one, else estimate_rel_size's block-derived
// fallback (relSizeFallbackRows), as the search seeds a base rel.
func minmaxRelTuples(cat catalog.Catalog, tbl *catalog.Table) float64 {
	r := tableRows(tbl)
	if r <= 0 {
		r = relSizeFallbackRows(cat, tbl)
	}
	if r < 1 {
		r = 1
	}
	return float64(r)
}

// columnIndexOf is col's position in tbl's column list (0 when absent — the
// callers pass a column they already looked up).
func columnIndexOf(tbl *catalog.Table, col string) int {
	for i, c := range tbl.Columns {
		if c.Name == col {
			return i
		}
	}
	return 0
}

// stampMinMaxIndexOnlyCost prices one build_minmax_path index-only scan with
// goopg's cost_index port (costIndexScan, index-only arm) and records it on
// the node (M0148-0001c1). sel is the relation's restriction selectivity —
// the `col IS NOT NULL` NullTest and any pushed WHERE — every clause of
// which is an index qual (nIndexQuals of them; no qpquals remain). The
// node's rows are the restricted relation's (clamp_row_est), the input
// build_minmax_path's path_fraction = 1 / final_rel->rows divides, which the
// Limit above derives (adjust_limit_rows_costs). totalPages 0 means the
// relation alone (root->total_table_pages of a one-relation subquery).
func stampMinMaxIndexOnlyCost(ios *IndexOnlyScan, cat catalog.Catalog, cp costParams, tbl *catalog.Table, idx *catalog.Index, sel float64, nIndexQuals int, totalPages float64) {
	relTuples := minmaxRelTuples(cat, tbl)
	relPages := baseRelPages(tbl, relTuples)
	if totalPages <= 0 {
		totalPages = float64(relPages)
	}
	if !(sel > 0) || sel > 1 {
		sel = 1
	}
	indexPages, indexTuples, treeHeight := estimateIndexGeometry(cat, idx, tbl, relTuples)
	in := indexScanInputs{
		relPages:        relPages,
		relTuples:       relTuples,
		indexPages:      indexPages,
		indexTuples:     indexTuples,
		treeHeight:      treeHeight,
		selectivity:     sel,
		correlation:     indexCorrelationFor(idx, leadingKeyStats(idx, tbl)),
		totalTablePages: totalPages,
		loopCount:       1,
		indexOnly:       true,
		allVisFrac:      relAllVisibleFraction(cat, tbl, relPages),
		numIndexQuals:   float64(nIndexQuals),
	}
	c := costIndexScan(cp, in)
	rows := math.RoundToEven(relTuples * sel)
	if rows < 1 {
		rows = 1
	}
	ios.setPlanCost(PlanCost{StartupCost: c.Startup, TotalCost: c.Total, PlanRows: rows,
		PlanWidth: TupleWidth(ios.Output())})
}

// chargeMinMaxResult is create_minmaxagg_path's cost (pathnode.c): the
// Result's startup is the sum of its InitPlans' path costs (each
// build_minmax_path pathcost = the Limit's cost over the presorted path —
// startup + path_fraction × run cost — which initPlanCost reads off the
// InitPlan's top node), so a DISTINCT / ORDER BY elected above the rewrite
// sees them (create_final_distinct_paths' add_path fuzz). The tail charge
// walk leaves a minmaxCharged Result's InitPlans alone below another level
// top, so they are charged once, as in PG.
func chargeMinMaxResult(res *Result, inits []Expr) {
	charge := 0.0
	for _, e := range inits {
		if sq, ok := e.(*SubqueryExpr); ok && sq.Plan != nil && SublinkIsInitPlan(sq) {
			charge += initPlanCost(sq, sq.Plan)
		}
	}
	res.setInitPlanCharge(charge)
	res.minmaxCharged = true
}

// minmaxMemberIndex finds an appendrel member's ordered index for
// buildMinMaxAppendRelMerge: a btree index led by col that
// findBTreeIndexForColumn accepts, else a single-column partial btree index
// on col whose predicate is exactly `col IS NOT NULL` — the restriction
// build_minmax_path adds, so predicate_implied_by proves it (equal clauses)
// and predNotNull reports that the scan needs no Index Cond.
func minmaxMemberIndex(cat catalog.Catalog, tbl *catalog.Table, col string) (idx *catalog.Index, predNotNull bool) {
	if idx := findBTreeIndexForColumn(cat, tbl, col, nil, nil); idx != nil {
		return idx, false
	}
	for _, ix := range plannerIndexes(cat, tbl) {
		if strings.ToLower(ix.Method) != "btree" || !ix.HasPredicate ||
			len(ix.Columns) != 1 || ix.Columns[0] != col {
			continue
		}
		pred, err := ResolveIndexPredicateOf(cat, ix, tbl)
		if err != nil {
			continue
		}
		nt, ok := pred.(*IsNullExpr)
		if !ok || !nt.Negated {
			continue
		}
		if cr, ok := nt.Operand.(*ColumnRef); ok && cr.Name == col {
			return ix, true
		}
	}
	return nil, false
}

// intHas reports whether i appears in the sorted index list xs.
func intHas(xs []int, i int) bool {
	for _, x := range xs {
		if x == i {
			return true
		}
	}
	return false
}

// strictMinMaxTarget reports whether a SELECT target expression is a bare,
// per-agg-valid min() / max() call: the tlist entry preprocess_minmax_aggregates
// recognises (can_minmax_aggs, planagg.c:236-306 — single argument, no DISTINCT,
// no ORDER BY, no FILTER, no window, no WITHIN GROUP, no star; the unqualified
// name is goopg's existing reject, as catalog-resolved min/max in another
// schema is not the built-in pair). The FuncCall is returned so callers can
// reuse it (wrapMinMaxOrderByDistinct's structural ORDER BY matching).
func strictMinMaxTarget(e parser.Expr) (*parser.FuncCall, bool) {
	fc, ok := e.(*parser.FuncCall)
	if !ok || fc.Name.Schema != "" {
		return nil, false
	}
	if !strings.EqualFold(fc.Name.Name, "min") && !strings.EqualFold(fc.Name.Name, "max") {
		return nil, false
	}
	if len(fc.Args) != 1 || fc.Star || fc.Distinct || fc.Over != nil ||
		fc.Filter != nil || len(fc.OrderBy) > 0 || len(fc.WithinGroup) > 0 {
		return nil, false
	}
	return fc, true
}

// minmaxTListSurvivor resolves a NON-aggregate SELECT target of the min/max
// rewrite and reports whether it can live in the rewritten main tlist. See the
// gate in rewriteMinMaxAggregates: the main jointree is emptied, so the entry
// must compute without any relation column — a constant expression, or a bare
// generate_series over constants (the tlist SRF createplan.c hands to the
// ProjectSet above). The resolved Expr is returned for the assembly.
func minmaxTListSurvivor(e parser.Expr, ctx *resolveContext) (Expr, bool) {
	r, err := resolveExpr(e, ctx)
	if err != nil || r == nil {
		return nil, false
	}
	if fc, isCall := r.(*FuncCall); isCall {
		// The ONLY call form the rewrite may carry is the tlist SRF it plans
		// as a ProjectSet slot. isConstantExpr cannot be the gate for a
		// FuncCall: it recurses on the args only, so a 0-arg call —
		// `count(*)`, an aggregate the rewrite must never swallow — reads
		// "constant".
		if !strings.EqualFold(fc.Name, "generate_series") || len(fc.Args) < 2 || len(fc.Args) > 4 {
			return nil, false
		}
		for _, a := range fc.Args {
			if !isConstantExpr(a) {
				return nil, false
			}
		}
		return r, true
	}
	if isConstantExpr(r) {
		return r, true
	}
	return nil, false
}

// wrapMinMaxOrderByDistinct re-attaches ORDER BY / SELECT DISTINCT around a
// successful min/max InitPlan rewrite (M0134-0001 S19). PostgreSQL's
// preprocess_minmax_aggregates never inspects sortClause/distinctClause
// (postgres/src/backend/optimizer/plan/planagg.c:73-224) — they are consumed
// by the SAME generic grouping_planner tail regardless of which aggregation
// strategy was chosen (postgres/src/backend/optimizer/plan/planner.c
// ~1670-1855), so ORDER BY / DISTINCT are agnostic to the rewrite in
// PostgreSQL. Mirrors this file's shared ORDER BY sort build (~1428-1518)
// and the plain-DISTINCT Unique wrap (~1824-1855) — same Sort{pos, Child,
// Keys} / Distinct{pos, Child, schema} idiom, not a new construction
// pattern.
//
// Escape hatch (mandatory): returns (nil, false) whenever the query cannot
// be safely wrapped — DISTINCT ON (distinctClause with an ON-list has no
// equivalent here; it stays on the Aggregate path), or any ORDER BY item
// that does not resolve to one of the three supported forms (see
// substituteMinMaxOrderByExpr). The caller then falls through to today's
// exact (pre-S19) behavior — a declined rewrite is always correct, a wrong
// wrap is not.
// C-17 (P4-08): `upper` and `tupleFraction` are the statement's registry and
// `root->tuple_fraction`, threaded so this escape hatch's ORDER BY / DISTINCT
// build the same upper rels — under the same fraction — as the ordinary
// grouping tail. It was the last site handing a producer a literal 0.
// The rewrite's output is a single InitPlan row, so no selection can turn on
// the number here; threading it is what makes "every upper rel sees the
// fraction" a property of the planner rather than of the shapes tested.
func wrapMinMaxOrderByDistinct(s *parser.SelectStmt, rewritten Node, cat catalog.Catalog, ps PlannerSettings, upper *upperRels, tupleFraction float64) (Node, bool) {
	if len(s.DistinctOn) > 0 {
		return nil, false
	}
	if len(s.OrderBy) == 0 && !s.Distinct {
		return rewritten, true
	}
	// The gate (rewriteMinMaxAggregates) already proved every min/max target
	// is a strict one — M0148-0001c slices (b)/(c) generalized the old
	// single-agg gate (planagg.c:160-183 builds one InitPlan per agg) — so
	// re-scan the tlist for the (FuncCall, output-label) pairs here rather
	// than threading them through the function's return signature.
	var aggFcs []*parser.FuncCall
	var aggLabels []string
	for _, t := range s.Targets {
		if f, isMM := strictMinMaxTarget(t.Expr); isMM {
			aggFcs = append(aggFcs, f)
			aggLabels = append(aggLabels, "") // filled from outSchema below
		}
	}
	if len(aggFcs) == 0 {
		return nil, false
	}
	outSchema := rewritten.Output()
	if len(outSchema) != len(s.Targets) {
		return nil, false
	}
	{
		k := 0
		for i, t := range s.Targets {
			if f, isMM := strictMinMaxTarget(t.Expr); isMM && k < len(aggFcs) && aggFcs[k] == f {
				aggLabels[k] = outSchema[i].Name
				k++
			}
		}
	}

	out := rewritten
	if len(s.OrderBy) > 0 {
		// ORDER BY expression resolution runs under ps: no cost decision is
		// taken from this context itself, but a scalar subquery hiding in an
		// ORDER BY item prices under it (EX3-03 cut 1).
		orderCtx := newResolveContext(nil, outSchema, ps)
		orderCtx.cat = cat
		keys := make([]SortKey, 0, len(s.OrderBy))
		for _, sb := range s.OrderBy {
			if len(s.Targets) > 1 {
				// Slice (b) scope bound (ledgered): an ordinal over a
				// MULTI-target tlist names the ordinal-th output column
				// (transformSortClause's ORDER_BY_ATTNOM maps to the resno),
				// which the single-label substitution below cannot express;
				// decline to the Aggregate path rather than sort by the
				// aggregate.
				if _, isIC := sb.Expr.(*parser.IntegerConst); isIC {
					return nil, false
				}
			}
			var substituted parser.Expr
			var matched bool
			for k, fc := range aggFcs {
				if sub, ok := substituteMinMaxOrderByExpr(sb.Expr, fc, aggLabels[k]); ok {
					substituted = sub
					matched = true
					break
				}
			}
			if !matched {
				// M0148-0001c slice (b): ORDER BY over a NON-agg target —
				// aggregates.sql's `order by g desc` for
				// `generate_series(1,3) as g`. transformSortClause resolves
				// that name against the tlist's output names, and the
				// rewritten output publishes every target's name, so the
				// raw expression resolves against outSchema directly.
				substituted = sb.Expr
			}
			e, err := resolveExpr(substituted, orderCtx)
			if err != nil {
				return nil, false
			}
			k, err := sortKey(cat, sb, e)
			if err != nil {
				return nil, false
			}
			keys = append(keys, k)
		}
		// C-17: the ORDERED upper rel, as the ordinary ORDER BY site builds
		// it. `limitTuples` is -1: this arm re-attaches ORDER BY / DISTINCT
		// only, and the statement's LIMIT (if any) is applied above it by the
		// caller, exactly as on the un-rewritten Aggregate path.
		// M0141-S2a-fix1-sweep-a: outSchema above is already the min/max
		// rewrite's own single-column final row — nothing to narrow.
		out = createOrderedPaths(upper, out, keys, s.Pos(), ps.costParams(), tupleFraction, -1, nil)
	}
	if s.Distinct {
		// C-16: same DISTINCT upper-rel producer as the normal arm.
		// DISTINCT ON cannot reach here (declined at entry above). C-17
		// replaced the nil registry and the literal 0 fraction with the
		// statement's own, so this rel is filed and priced like every other.
		spec := &Distinct{pos: s.Pos(), Child: out, schema: out.Output()}
		dnode, derr := createDistinctPaths(upper, spec, cat, ps, tupleFraction)
		if derr != nil {
			return nil, false
		}
		out = dnode
	}
	return out, true
}

// substituteMinMaxOrderByExpr resolves one ORDER BY item against the output
// of a min/max InitPlan rewrite. The rewritten plan's output is the InitPlan
// result column, not the original min/max FuncCall, so each item must be
// rewritten to reference that output column (an unqualified ColumnRef named
// `label`). Supports exactly three forms:
//  1. an ordinal referencing the sole target (`ORDER BY 1`);
//  2. an expression that IS the target's min/max FuncCall
//     (`ORDER BY max(unique2)`), matched structurally via parserExprKey —
//     the same key aggregateSurface uses to bind GROUP BY / aggregate exprs;
//  3. an expression that CONTAINS the FuncCall as a strict sub-expression
//     (`ORDER BY max(unique2)+1`), which is substituted in place, keeping
//     the rest of the expression (and any COLLATE wrapper) intact.
//
// Any other shape returns (nil, false) — the escape hatch.
func substituteMinMaxOrderByExpr(e parser.Expr, fc *parser.FuncCall, label string) (parser.Expr, bool) {
	if ic, ok := e.(*parser.IntegerConst); ok {
		if ic.Value == 1 {
			return &parser.ColumnRef{Column: label}, true
		}
		return nil, false
	}
	return substituteMinMaxFuncCallSubexpr(e, fc, label)
}

// substituteMinMaxFuncCallSubexpr recurses through the handful of wrapper
// node shapes ORDER BY commonly uses over an aggregate call (arithmetic,
// unary sign, explicit COLLATE), replacing the first structural match of fc
// with a ColumnRef into the rewritten output. Any node type not explicitly
// handled here declines rather than guess — the escape hatch in
// substituteMinMaxOrderByExpr's caller then keeps the ordinary Aggregate
// path, which is always correct.
func substituteMinMaxFuncCallSubexpr(e parser.Expr, fc *parser.FuncCall, label string) (parser.Expr, bool) {
	if parserExprKey(e) == parserExprKey(fc) {
		return &parser.ColumnRef{Column: label}, true
	}
	switch x := e.(type) {
	case *parser.BinaryOp:
		if l, ok := substituteMinMaxFuncCallSubexpr(x.Left, fc, label); ok {
			return &parser.BinaryOp{Op: x.Op, Left: l, Right: x.Right}, true
		}
		if r, ok := substituteMinMaxFuncCallSubexpr(x.Right, fc, label); ok {
			return &parser.BinaryOp{Op: x.Op, Left: x.Left, Right: r}, true
		}
		return nil, false
	case *parser.UnaryOp:
		if o, ok := substituteMinMaxFuncCallSubexpr(x.Operand, fc, label); ok {
			return &parser.UnaryOp{Op: x.Op, Operand: o}, true
		}
		return nil, false
	case *parser.CollateExpr:
		if o, ok := substituteMinMaxFuncCallSubexpr(x.Operand, fc, label); ok {
			return &parser.CollateExpr{Operand: o, CollationName: x.CollationName}, true
		}
		return nil, false
	default:
		return nil, false
	}
}

// wherePredSafeForIOS reports whether the resolved WHERE qual can be pushed into
// the IOS Cond. The IOS output row is 1-wide (Covered: [agg col] at Index 0) and
// the executor resolves *ColumnRef by Index only, so a pushed qual must be a
// pure expression over the agg column:
//
//   - every same-scope *ColumnRef must reference the agg column — same Index,
//     same SourceTableIdx, same Name — so that after remapping to Index 0 it
//     reads the covered column and nothing else (the IOS decodes ONLY the
//     Covered columns; any other ref is out-of-range XX000 or silently reads the
//     wrong column);
//   - no *OuterColumnRef (correlation — hasOuter already rejects these before
//     this check runs, but stay fail-closed);
//   - no subquery construct (any slotInnerPlan / slotSubqRow child, e.g.
//     *SubqueryExpr.Plan / *ExistsExpr.Plan / *InExpr.Plan /
//     *ArraySubqueryExpr.Plan / *MultiAssignSubqRow.Plan). A subplan's inner
//     refs live in a DIFFERENT coordinate space (its own schema), and a
//     correlated subplan that references the agg query's own row — e.g. the
//     subselect.sql `max(unique1) WHERE exists (select 1 ... where
//     b.thousand = a.unique2)` — would be out-of-range on the 1-wide IOS row.
//     walkExprTree does NOT descend into subqueries, so a walkExprTree-based
//     check silently misses these;
//   - no node type unknown to exprChildSlots (ok == false) — fail-closed, so an
//     unenumerated 33rd Expr type cannot slip through.
//
// Built on exprChildSlots (exprwalk.go:109), the one enumerator that covers
// every Expr child — including InExpr's Operand/List, which walkExprTree skips
// (the silent-wrong-index class for `WHERE col IN (other_col)`).
func wherePredSafeForIOS(wherePred Expr, argCR *ColumnRef) bool {
	var check func(e Expr) bool
	check = func(e Expr) bool {
		// Leaf classification via type ASSERTION (not a switch) — the
		// exprwalk-inventory census counts `case *T:` arms, and this dispatch is
		// the surviving-two-arm pattern the converted walkers use.
		if cr, ok := e.(*ColumnRef); ok {
			return cr.Name == argCR.Name && cr.Index == argCR.Index &&
				cr.SourceTableIdx == argCR.SourceTableIdx
		}
		if _, ok := e.(*OuterColumnRef); ok {
			// M0146-0114: an enclosing level's value is a param of the
			// min/max InitPlan, read from the scope stack or a PARAM_EXEC
			// slot, never from the 1-wide index row.
			return true
		}
		slots, ok := exprChildSlots(e)
		if !ok {
			return false
		}
		for _, s := range slots {
			switch s.kind {
			case slotSameScope:
				if !check(*s.expr) {
					return false
				}
			default: // slotInnerPlan / slotSubqRow — a subquery's own row
				return false
			}
		}
		return true
	}
	return check(wherePred)
}

// findBTreeIndexForColumn locates a B-tree index whose leading column
// matches `col`. M0053-0001: composite indexes are accepted when their
// FIRST key column matches; the resulting IndexScan probes only the
// leading-column value. This is correct because B-tree key encoding is
// a byte-wise concatenation of column encodings — any leaf key whose
// leading-column bytes equal the probe value is a candidate. The
// executor (`indexScanOp.lookupKey`) widens the upper bound with 0xFF
// padding so the inclusive RangeScan range covers all suffix values.
//
// A single-column-only index is preferred when both shapes match the
// column (cheaper probe — exact equality vs. prefix range) so the
// search returns a single-column index first when one exists.
//
// queryClause is the resolved (planner.Expr) restriction clause the caller
// has in hand for this scan, or nil when no literal clause is available
// (e.g. the min/max IOS rewrite, the range-scan and conjunct-absorption
// callers below). For a partial index (`idx.HasPredicate`), the index is
// only accepted when `provePartialIndexPredicate` proves queryClause implies
// the index's predicate — the M0134-0017b narrow `operator_predicate_proof`
// specialization (both clauses are `Var op Const` over the same column, same
// operator, equal constant). A nil queryClause can never prove anything, so
// callers that pass nil keep today's blanket decline exactly as before.
//
// quals is the resolved restriction the scan will apply (nil when none is
// known). It only widens which composite index is complete for the probe:
// see the NULL-key rule below.
// minmaxPresortedIndexExists reports whether some index yields a path
// presorted on col — what build_minmax_path's
// get_cheapest_fractional_path_for_pathkeys needs (planagg.c:443) for
// `ORDER BY col LIMIT 1` under the statement's WHERE. A non-partial btree
// index does when col is at position k and every column before it is bound
// by an equality conjunct `column = constant` (PG's pathkeys drop the
// equality-bound EC members, so the index order is col's order). Other
// conjuncts may sit beside the equalities; they only filter.
func minmaxPresortedIndexExists(cat catalog.Catalog, tbl *catalog.Table, col string, where Expr) bool {
	if cat == nil || tbl == nil {
		return false
	}
	bound := map[string]bool{}
	var walk func(e Expr)
	walk = func(e Expr) {
		b, ok := e.(*BinaryOp)
		if !ok {
			return
		}
		if b.Op == parser.OpAnd {
			walk(b.Left)
			walk(b.Right)
			return
		}
		if b.Op != parser.OpEq {
			return
		}
		if c, isCol := b.Left.(*ColumnRef); isCol && isConstantExpr(b.Right) {
			bound[c.Name] = true
		} else if c, isCol := b.Right.(*ColumnRef); isCol && isConstantExpr(b.Left) {
			bound[c.Name] = true
		}
	}
	walk(where)
	for _, idx := range plannerIndexes(cat, tbl) {
		if strings.ToLower(idx.Method) != "btree" || idx.HasPredicate {
			continue
		}
		for _, ic := range idx.Columns {
			if ic == col {
				return true
			}
			if !bound[ic] {
				break
			}
		}
	}
	return false
}

func findBTreeIndexForColumn(cat catalog.Catalog, tbl *catalog.Table, col string, queryClause, quals Expr) *catalog.Index {
	var composite *catalog.Index
	for _, idx := range plannerIndexes(cat, tbl) {
		if strings.ToLower(idx.Method) != "btree" {
			continue
		}
		// A partial index. PG only reaches `build_index_paths` for an index
		// whose predicate was PROVEN from the query's restriction clauses
		// (`check_index_predicates` sets `index->predOK`; an unproven partial
		// index is skipped in `create_index_paths`). goopg has no general
		// predicate-implication prover, but M0134-0017b ports the narrow leaf
		// case: when queryClause and the index predicate are both `Var op
		// Const` over the same column with the same operator and an equal
		// constant, the index predicate IS the query's own qual, so the index
		// provably contains every row the scan may return. Anything else
		// still declines — using an unproven partial index silently drops
		// the rows its predicate excludes. This mirrors the identical guard
		// on the ordered path (`pathindexordered.go`
		// `addOneOrderedIndexPath`), which was left un-mirrored here — the
		// gap returned 0 rows for `onek2 WHERE unique1 = 50` against
		// `onek2_u1_prtl (WHERE unique1 < 20 OR unique1 > 980)` in the
		// regress cases `portals_p2`/`select` (deferral ledger, 2026-08-07,
		// `M0127 S7 gate / AI-20260806-232940-001,-002`).
		if idx.HasPredicate {
			if queryClause == nil {
				continue
			}
			resolvedPred, err := ResolveIndexPredicateOf(cat, idx, tbl)
			if err != nil || resolvedPred == nil {
				continue
			}
			if !predicateImpliedBy(queryClause, resolvedPred) {
				continue
			}
		}
		if len(idx.Columns) == 0 || idx.Columns[0] != col {
			continue
		}
		if len(idx.Columns) == 1 {
			return idx
		}
		// A composite index is probed on its leading column only, so every
		// later key column is unbound: a row with a NULL there has no entry
		// (goopg stores no NULL-keyed index entries) and the probe would
		// silently miss it — `WHERE a = 10` on (a, b) lost (10, NULL). An
		// index is complete for the probe only when each unbound key column
		// is NOT NULL or strictly restricted by quals (a NULL there fails the
		// qual anyway) — the path-search producers' rule, widened by quals.
		if composite == nil && indexUnboundKeysNullSafe(tbl, idx, 1, quals) {
			composite = idx
		}
	}
	return composite
}

// collectEqualityConjuncts AND-walks a RESOLVED (planner.Expr) WHERE qual and
// returns, per bound column NAME, the `col = const` (or `const = col`) BinaryOp
// conjunct. allEq is true only when EVERY conjunct in the AND-chain has that
// shape — the S6 Slice 3c safety gate: a non-equality conjunct (a range, an
// `IS NOT NULL`, a multi-column compare) would reference a column the composite
// Index Only Scan does not decode, so the rewrite must decline rather than
// silently drop it. A nil qual is vacuously all-equal (an empty map) — the
// caller then sees k=0 and declines anyway (the leading-column branch already
// handled the no-WHERE case).
func collectEqualityConjuncts(e Expr) (map[string]Expr, bool) {
	eqs := make(map[string]Expr)
	if e == nil {
		return eqs, true
	}
	var walk func(e Expr) bool
	walk = func(e Expr) bool {
		if b, ok := e.(*BinaryOp); ok && b.Op == parser.OpAnd {
			return walk(b.Left) && walk(b.Right)
		}
		b, ok := e.(*BinaryOp)
		if !ok || b.Op != parser.OpEq {
			return false
		}
		var cr *ColumnRef
		var constSide Expr
		if c, ok := b.Left.(*ColumnRef); ok {
			cr, constSide = c, b.Right
		} else if c, ok := b.Right.(*ColumnRef); ok {
			cr, constSide = c, b.Left
		} else {
			return false
		}
		if !isConstantExpr(constSide) {
			return false
		}
		// A second `col = const` on the same column (`x = 33 AND x = 44`) would
		// silently collapse under last-write-wins map semantics and drop one
		// conjunct — the rewrite would then return the min over the surviving
		// bound where PG's full-qual evaluation returns NULL (contradiction).
		// Declining (allEq=false) sends the query to the SeqScan fallback, which
		// evaluates the full qual verbatim. Conservatively declines the harmless
		// `x = 33 AND x = 33` duplicate too.
		if _, dup := eqs[cr.Name]; dup {
			return false
		}
		eqs[cr.Name] = b
		return true
	}
	return eqs, walk(e)
}

// findCompositePrefixIndexForColumn accepts a btree index whose FIRST k columns
// are each equality-bound by the WHERE qual and whose NEXT column is the agg
// column — `min(tenthous) WHERE thousand = 33` over tenk1_thous_tenthous. This
// is build_minmax_path's non-leading agg column case: the prefix equality makes
// the leading pathkey EC_MUST_BE_REDUNDANT (pathkeys.c:158-178,
// pathnodes.h:1473), so the index's sort order begins at the agg column. The
// agg column must be the LAST column (k+1 == len(idx.Columns)); trailing-column
// indexes are out of scope and fall back to the SeqScan, safe. Mirrors
// findBTreeIndexForColumn's declensions: non-btree and partial (unproven
// predicate) indexes are skipped. Returns the index, the prefix quals in
// index-column order, the prefix length k, and ok.
func findCompositePrefixIndexForColumn(cat catalog.Catalog, tbl *catalog.Table, aggCol string, wherePred Expr) (*catalog.Index, []Expr, int, bool) {
	if wherePred == nil {
		return nil, nil, 0, false
	}
	eqs, allEq := collectEqualityConjuncts(wherePred)
	// allEq=false: a non-equality conjunct references a column the IOS does not
	// decode. len(eqs)!=k (checked per-index below): an equality on a column
	// OUTSIDE the bound prefix would be silently dropped from the Cond. Both
	// decline to the SeqScan fallback (safe).
	if !allEq {
		return nil, nil, 0, false
	}
	for _, idx := range plannerIndexes(cat, tbl) {
		if strings.ToLower(idx.Method) != "btree" {
			continue
		}
		if idx.HasPredicate {
			continue
		}
		k := 0
		for k < len(idx.Columns) && eqs[idx.Columns[k]] != nil {
			k++
		}
		if k < 1 || k >= len(idx.Columns) || idx.Columns[k] != aggCol {
			continue
		}
		// The agg column must be the LAST index column (k+1 == len); a
		// trailing-column index would decode a column the plan never reads.
		if k+1 != len(idx.Columns) {
			continue
		}
		// Every conjunct must be a prefix-col = const equality: len(eqs) > k
		// means an equality on a column outside the bound prefix (a non-index
		// column or the agg column) whose rows the Cond would not filter.
		if len(eqs) != k {
			continue
		}
		prefixQuals := make([]Expr, 0, k)
		for j := 0; j < k; j++ {
			prefixQuals = append(prefixQuals, eqs[idx.Columns[j]])
		}
		return idx, prefixQuals, k, true
	}
	return nil, nil, 0, false
}

// collectAndConjuncts walks an AND chain and returns the leaf conjuncts.
// A non-AND node returns a single-element slice containing itself.
func collectAndConjuncts(e parser.Expr) []parser.Expr {
	b, ok := e.(*parser.BinaryOp)
	if !ok || b.Op != parser.OpAnd {
		return []parser.Expr{e}
	}
	result := collectAndConjuncts(b.Left)
	result = append(result, collectAndConjuncts(b.Right)...)
	return result
}

// isConstantExpr reports whether the RESOLVED (planner.Expr) expression
// contains no column references or subqueries — i.e., its value does not
// depend on the current row.
func isConstantExpr(e Expr) bool {
	switch x := e.(type) {
	case *ColumnRef, *OuterColumnRef:
		return false
	case *SubqueryExpr, *ArraySubqueryExpr, *ExistsExpr, *InExpr, *IsNullExpr, *IsBoolExpr, *IsDistinctFromExpr,
		*MultiAssignSubqElem, *MultiAssignSubqRow:
		return false
	case *BinaryOp:
		return isConstantExpr(x.Left) && isConstantExpr(x.Right)
	case *UnaryOp:
		return isConstantExpr(x.Operand)
	case *CastExpr:
		return isConstantExpr(x.Operand)
	case *IntegerConst, *StringConst, *NumericConst,
		*TypedStringLit, *IntervalLit,
		*NullConst, *BooleanConst, *ParamRef:
		return true
	case *ExtractExpr:
		return isConstantExpr(x.Source)
	case *CaseExpr:
		if x.Operand != nil && !isConstantExpr(x.Operand) {
			return false
		}
		for _, w := range x.Whens {
			if !isConstantExpr(w.When) || !isConstantExpr(w.Then) {
				return false
			}
		}
		if x.Else != nil && !isConstantExpr(x.Else) {
			return false
		}
		return true
	case *FuncCall:
		for _, a := range x.Args {
			if !isConstantExpr(a) {
				return false
			}
		}
		return true
	default:
		return false // conservative
	}
}

// isPlainConstantBound reports whether e is a plain constant literal or a
// parameter reference — i.e. it contains NO function call and NO other
// composite expression. Used by tryRangeIndexScan's single-conjunct Filter
// drop (M0134-0001 S4, reviewer finding 1): the range scan evaluates its
// bound ONCE, so a volatile bound like `c2 < random()` must keep the per-row
// Filter (random() re-evaluated per row, pre-S4 behavior). goopg has no
// contain_volatile_functions walker (postgres/src/backend/optimizer/util/
// clauses.c), so gate conservatively: literal ConstantExpr / ParamRef only,
// NOT a FuncCall. NullConst is excluded too (a NULL bound is degenerate and
// the old Filter path handled it). Returns false for anything else.
func isPlainConstantBound(e Expr) bool {
	switch e.(type) {
	case *IntegerConst, *StringConst, *NumericConst,
		*TypedStringLit, *IntervalLit, *BooleanConst, *ParamRef:
		return true
	default:
		return false // FuncCall, CastExpr, BinaryOp, NullConst, ... keep the Filter
	}
}

// flipRangeOp flips a comparison operator for the "key op col" → "col flippedOp key"
// canonical form (column on the left).
func flipRangeOp(op parser.OpCode) parser.OpCode {
	switch op {
	case parser.OpLt:
		return parser.OpGt
	case parser.OpLe:
		return parser.OpGe
	case parser.OpGt:
		return parser.OpLt
	case parser.OpGe:
		return parser.OpLe
	}
	return op
}

// tryRangeIndexScan attempts to build a Filter(IndexScan{LowKey,HighKey})
// from a WHERE expression containing one or more range predicates (< <= > >=)
// on a single B-tree-indexed column. Returns (nil, false, nil) when no range
// index is applicable.
func tryRangeIndexScan(where parser.Expr, tbl *catalog.Table, ctx *resolveContext, cat catalog.Catalog) (Node, bool, error) {
	// Partitioned parent tables store no rows; skip index scan. M0100-0005.
	if len(tbl.PartitionKey) > 0 {
		return nil, false, nil
	}
	// The whole restriction, resolved, for the index finder's NULL-key rule
	// (a nil result only makes that rule stricter).
	rangeQuals, _ := resolveExpr(where, ctx)
	conjuncts := collectAndConjuncts(where)

	var chosenColName string
	var chosenIdx *catalog.Index
	var loKey Expr // inclusive lower bound
	var hiKey Expr // inclusive upper bound
	// Original low/high bound operator in canonical col-op-key form
	// (zero OpCode = inclusive). M0134-0001 S4.
	var loOp parser.OpCode
	var hiOp parser.OpCode

	for _, conj := range conjuncts {
		b, ok := conj.(*parser.BinaryOp)
		if !ok {
			continue
		}
		op := b.Op
		if op != parser.OpLt && op != parser.OpLe && op != parser.OpGt && op != parser.OpGe {
			continue
		}

		var colRef *parser.ColumnRef
		var keyExpr parser.Expr
		colOnLeft := false

		if lc, ok := b.Left.(*parser.ColumnRef); ok {
			colRef = lc
			keyExpr = b.Right
			colOnLeft = true
		} else if rc, ok := b.Right.(*parser.ColumnRef); ok {
			colRef = rc
			keyExpr = b.Left
			colOnLeft = false
		} else {
			continue
		}

		// Make sure the other side is NOT also a column ref
		if colOnLeft {
			if _, ok := b.Right.(*parser.ColumnRef); ok {
				continue
			}
		} else {
			if _, ok := b.Left.(*parser.ColumnRef); ok {
				continue
			}
		}

		// Flip op to canonical "col op key" form
		canonOp := op
		if !colOnLeft {
			canonOp = flipRangeOp(op)
		}

		// Resolve column
		resolvedCol, err := resolveColumnRef(colRef, ctx)
		if err != nil {
			continue
		}
		col, ok := resolvedCol.(*ColumnRef)
		if !ok {
			continue
		}

		// Ensure column is from the target table (not outer ref)
		if chosenColName == "" {
			// First indexed column: look up a B-tree index for it
			idx := findBTreeIndexForColumn(cat, tbl, col.Name, nil, rangeQuals)
			if idx == nil {
				continue
			}
			chosenColName = col.Name
			chosenIdx = idx
		} else if col.Name != chosenColName {
			// Different column — ignore this conjunct (keep first column)
			continue
		}

		// Resolve the key expression
		resolvedKey, err := resolveExpr(keyExpr, ctx)
		if err != nil {
			continue
		}
		if !isConstantExpr(resolvedKey) {
			continue
		}
		// M0146-0061: a numeric bound on an integer column is not
		// indexable in PG (`(col)::numeric > 198.5`); encoded into the int
		// key it rounded, `a > 198.5` probing `a > 199`. restrictionKeyUsable
		// is the search's twin of this rule.
		if _, isNum := resolvedKey.(*NumericConst); isNum && isIntegerLikeType(col.Type.Name) {
			continue
		}
		// For user-defined enum columns, wrap string literals in CastExpr
		// so the executor converts them to KindEnum (sort order). M0097-0022.
		if _, ok2 := resolvedKey.(*StringConst); ok2 {
			if col2 := inMemoryCat(cat); col2 != nil {
				if _, isEnum := col2.LookupEnum(col.Type.Name); isEnum {
					resolvedKey = &CastExpr{pos: keyExpr.Pos(), Operand: resolvedKey, TargetType: col.Type.Name}
				}
			}
		}

		// Assign bounds based on canonical operator. Record the ORIGINAL op so
		// the executor can stop at an EXCLUSIVE bound for strict ops
		// (M0134-0001 S4 class 8) and the EXPLAIN renderer can print it.
		switch canonOp {
		case parser.OpGt, parser.OpGe:
			if loKey == nil {
				loKey = resolvedKey
				loOp = canonOp
			}
		case parser.OpLt, parser.OpLe:
			if hiKey == nil {
				hiKey = resolvedKey
				hiOp = canonOp
			}
		}
	}

	if chosenIdx == nil {
		return nil, false, nil
	}

	// Resolve the full WHERE predicate for the Filter node
	fullPred, err := resolveExpr(where, ctx)
	if err != nil {
		return nil, false, err
	}

	scan := &IndexScan{
		pos:        where.Pos(),
		Table:      tbl,
		Alias:      ctx.alias,
		RTID:       ctx.bindings[0].rtid,
		Index:      chosenIdx,
		LowKey:     loKey,
		HighKey:    hiKey,
		LowOp:      loOp,
		HighOp:     hiOp,
		schema:     ctx.schema,
		SmallDim:   smallDimensionTag(cat, tbl),
		UniqueKeys: uniqueKeyColumnSets(cat, tbl), exprKeys: exprKeysOf(cat, tbl),
	}
	// M0134-0001 S4 (class 8): the range scan now implements its bound with the
	// ORIGINAL operator — strict bounds stop EXCLUSIVELY (see btree
	// rangeScanPos) — so when the whole WHERE is exactly this single range
	// conjunct the scan fully and exactly implements it and the Filter is
	// redundant. Drop it, mirroring PG's create_indexscan_plan qpqual =
	// scan_clauses minus is_redundant_with_indexclauses
	// (postgres/src/backend/optimizer/plan/createplan.c:3068-3088,
	// postgres/src/backend/optimizer/path/equivclass.c:3577-3605). Every
	// multi-conjunct WHERE, and any non-range conjunct that remains, keeps the
	// Filter unchanged (it may still drop the strict boundary / NULL rows).
	//
	// The drop is additionally gated on reviewer findings (M0134-0001 S4,
	// 2026-08-15):
	//  1. The bound must be a plain non-volatile literal/param — a volatile
	//     bound like `c2 < random()` keeps the Filter so random() is still
	//     re-evaluated per row (the scan evaluates its bound once).
	//  2. The index must be single-column — a composite index's trailing
	//     columns can leak on an exclusive-lo blob-padded bound, so its
	//     Filter is kept as the second guard.
	if len(conjuncts) == 1 && len(chosenIdx.Columns) == 1 {
		bound := loKey
		if bound == nil {
			bound = hiKey
		}
		if isPlainConstantBound(bound) {
			return scan, true, nil
		}
	}
	return &Filter{pos: where.Pos(), Child: scan, Predicate: fullPred}, true, nil
}

// defaultMarkerReplacement returns the expression a `*parser.DefaultMarker`
// cell targeting tbl.Columns[ordinal] should be rewritten to: the column's
// catalog DefaultExpr when present, else a synthesized nextval('<tbl>_<col>_seq')
// call for SERIAL / BIGSERIAL / SMALLSERIAL and GENERATED AS IDENTITY columns,
// else a NULL literal. goopg leaves catalog.Column.DefaultExpr nil for serial/
// identity columns — the executor's auto-generation loop is authoritative for
// OMITTED columns — so an explicit DEFAULT keyword (e.g.
// `INSERT INTO t VALUES (1, DEFAULT)` / `UPDATE t SET data = DEFAULT`) would
// otherwise collapse to NULL and trip the NOT NULL constraint. Mirroring
// PostgreSQL, where SERIAL's column default literally IS nextval(...), we emit
// that call so the value path produces the next sequence value.
func defaultMarkerReplacement(cat catalog.Catalog, tbl *catalog.Table, ordinal int) parser.Expr {
	if ordinal >= 0 && ordinal < len(tbl.Columns) {
		col := tbl.Columns[ordinal]
		if def := ColumnDefault(cat, tbl, ordinal); def != nil {
			return def
		}
		if catalog.IsSerialTypeName(col.Type.Name) || col.IdentityColumn {
			im := inMemoryCat(cat)
			if im == nil || catalog.ColumnSequenceFunc == nil {
				return &parser.NullConst{}
			}
			seq := catalog.ColumnSequenceFunc(im, tbl, col.Name, tbl.DBOid)
			if seq == nil {
				return &parser.NullConst{}
			}
			return &parser.FuncCall{
				Name: parser.ObjectName{Name: "nextval"},
				Args: []parser.Expr{&parser.IntegerConst{Value: int64(seq.OID)}},
				// tells a NextValueExpr from the default of a serial column
				SQLSyntax: col.IdentityColumn,
			}
		}
	}
	return &parser.NullConst{}
}

// defaultAppendableColumns returns, in table-column order, the ordinals of
// tbl's columns that are eligible to receive an appended DEFAULT-expression
// value for an INSERT that omits them: not already supplied (per the
// `present` map), not GENERATED ALWAYS AS (computed later by
// computeStoredGenerated), and carrying a real catalog DefaultExpr.
// Serial/identity columns are deliberately excluded — catalog.Column.
// DefaultExpr is left nil for them by convention (see
// defaultMarkerReplacement's doc comment above) so autoGenerateSerialValues
// remains the sole nextval-caller for them, avoiding a double sequence
// advance (§17.3 decision 3). Shared (Rule #2 twin pair) by the VALUES-shape
// marker rewriter (rewriteInsertDefaultMarkers, M0134-0005j) and the
// SELECT-shape Project-append path in planInsert (M0134-0005m) so the two
// sibling paths cannot drift on eligibility.
func defaultAppendableColumns(cat catalog.Catalog, tbl *catalog.Table, present map[int]bool) []int {
	var out []int
	for i, col := range tbl.Columns {
		if present[i] || col.GeneratedAlways || ColumnDefault(cat, tbl, i) == nil {
			continue
		}
		out = append(out, i)
	}
	return out
}

// rewriteInsertDefaultMarkers substitutes `*parser.DefaultMarker` cells
// in an INSERT's VALUES rows with the target column's catalog
// `DefaultExpr` (or `*parser.NullConst` when the column has no
// DEFAULT). Runs in Plan() BEFORE the analyzer so the analyzer never
// observes the marker — mirrors upstream's rewriteValuesRTE pass.
// Silently no-ops for INSERT…SELECT (s.Select != nil) and when the
// target table can't be resolved (planInsert raises the canonical
// 42P01 error later).
func rewriteInsertDefaultMarkers(s *parser.InsertStmt, cat catalog.Catalog) error {
	if s.Select != nil {
		return nil
	}
	if !s.DefaultValues && len(s.Rows) == 0 {
		return nil
	}
	for _, r := range s.Rows {
		if len(r) != len(s.Rows[0]) {
			return nil // the analyzer raises the error
		}
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})
	if !ok {
		return nil
	}
	if tbl.View != nil && !tbl.IsMatView {
		if done, err := rewriteViewInsertDefaults(s, tbl, cat); done || err != nil {
			return err
		}
	}
	// Per-cell target column ordinal: mirrors planInsert's colIndex
	// derivation so DEFAULT substitution sees the same mapping the
	// planner will use.
	var colIndex []int
	// explicitColCount tracks how many cells the user's own VALUES rows are
	// expected to supply BEFORE any M0134-0005j column-list extension below.
	// A row whose length doesn't match this is a genuine user arity error
	// (e.g. `INSERT INTO t(a,b) VALUES(1)`) and must fall through to
	// planInsert's 42601 diagnostic rather than be silently DEFAULT-padded.
	explicitColCount := 0
	if len(s.Rows) > 0 && s.Written == 0 {
		s.Written = len(s.Rows[0])
	}
	if len(s.Columns) == 0 {
		// M0134-0187: the implicit column list includes GENERATED ALWAYS AS
		// … STORED columns too, matching PostgreSQL's checkInsertTargets
		// (postgres/src/backend/parser/parse_target.c), which does not
		// filter attgenerated columns out of the default target list at
		// all. A generated column's cell may still only be DEFAULT (or
		// simply omitted, when the row is shorter than the column count) —
		// enforced by the "cannot insert a non-DEFAULT value" check in the
		// row loop below; the value itself is always recomputed by
		// computeStoredGenerated regardless of what lands in the slot.
		colIndex = make([]int, 0, len(tbl.Columns))
		for i := range tbl.Columns {
			colIndex = append(colIndex, i)
		}
	} else {
		colIndex = make([]int, 0, len(s.Columns))
		for _, name := range s.Columns {
			col, ok := cat.LookupColumn(tbl, name)
			if !ok {
				// planInsert raises 42703; let it own the error.
				return nil
			}
			colIndex = append(colIndex, col.Ordinal)
		}
		explicitColCount = len(colIndex)
		if len(s.Rows) > 0 && len(s.Rows[0]) != explicitColCount {
			return nil // the analyzer raises the error
		}
		// M0134-0005j: a column omitted from an EXPLICIT column list must
		// still get its DEFAULT evaluated through the normal planner/
		// executor path, exactly like the no-column-list padding above
		// already does for trailing columns. Mirrors PostgreSQL's
		// transformInsertStmt, which fills omitted columns from pg_attrdef
		// at parse-analysis time (postgres/src/backend/parser/analyze.c).
		// Append such columns to both the column list and colIndex here;
		// the row-padding step below then adds a DefaultMarker cell per
		// appended column and the substitution loop fills it with
		// col.DefaultExpr, same as any other DEFAULT cell.
		//
		// Serial/identity columns are deliberately NOT appended here:
		// catalog.Column.DefaultExpr is left nil for them by convention
		// (see defaultMarkerReplacement's doc comment) — the executor's
		// autoGenerateSerialValues remains authoritative for OMITTED
		// serial/identity columns, so keying strictly on DefaultExpr != nil
		// avoids a double sequence advance (§17.3 decision 3). GENERATED
		// ALWAYS AS columns are excluded too — they are computed by
		// computeStoredGenerated, not substituted here (§17.3 decision 5).
		present := make(map[int]bool, len(colIndex))
		for _, ord := range colIndex {
			present[ord] = true
		}
		for _, i := range defaultAppendableColumns(cat, tbl, present) {
			s.Columns = append(s.Columns, tbl.Columns[i].Name)
			colIndex = append(colIndex, i)
		}
	}
	limit := len(colIndex)
	if len(s.Columns) > 0 {
		limit = explicitColCount
	}
	for _, r := range s.Rows {
		if len(r) > limit {
			return &PlanError{Pos: r[limit].Pos(), Code: "42601", Message: "INSERT has more expressions than target columns"}
		}
	}
	// M0103-0007 rung 17: expand `INSERT … DEFAULT VALUES` into a
	// single row of DefaultMarkers sized to colIndex so the existing
	// substitution loop below handles it uniformly with the explicit
	// VALUES (DEFAULT, …, DEFAULT) shape.
	if s.DefaultValues {
		row := make([]parser.Expr, len(colIndex))
		for i := range row {
			row[i] = &parser.DefaultMarker{}
		}
		s.Rows = [][]parser.Expr{row}
		s.DefaultValues = false
	}
	// Whether the column takes its default whatever the rows have.
	override := make([]bool, len(colIndex))
	refused := make([]error, len(colIndex))
	for i, ord := range colIndex {
		override[i], refused[i] = insertsDefault(&tbl.Columns[ord], s.Overriding)
	}
	for ri, r := range s.Rows {
		copied := false
		// When no explicit column list and the row is shorter than the
		// column count, pad with DefaultMarkers so substitution handles
		// them (PostgreSQL behaviour: trailing missing columns get DEFAULT).
		if len(s.Columns) == 0 && len(r) < len(colIndex) {
			padded := make([]parser.Expr, len(colIndex))
			copy(padded, r)
			for i := len(r); i < len(colIndex); i++ {
				padded[i] = &parser.DefaultMarker{}
			}
			s.Rows[ri] = padded
			r, copied = padded, true
		}
		// M0134-0005j: explicit column list extended above with omitted
		// DEFAULT-bearing columns — pad each row (whose length still
		// matches the user's ORIGINAL explicit list) with a DefaultMarker
		// per appended column. A row that does NOT match explicitColCount
		// is a genuine user arity error and must NOT be padded here; it
		// falls through to the len(r) != len(colIndex) check below and
		// planInsert's 42601 diagnostic.
		if explicitColCount > 0 && len(r) == explicitColCount && len(colIndex) > explicitColCount {
			padded := make([]parser.Expr, len(colIndex))
			copy(padded, r)
			for i := explicitColCount; i < len(colIndex); i++ {
				padded[i] = &parser.DefaultMarker{}
			}
			s.Rows[ri] = padded
			r, copied = padded, true
		}
		if len(r) != len(colIndex) {
			// planInsert raises the arity error; skip rewriting and let
			// it surface uniformly.
			return nil
		}
		for i, e := range r {
			tgt := colIndex[i]
			if _, ok := e.(*parser.DefaultMarker); !ok && !override[i] {
				if refused[i] != nil {
					return refused[i]
				}
				continue
			}
			if !copied {
				r, copied = slices.Clone(r), true
				s.Rows[ri] = r
			}
			if p := pathAt(s.ColumnPaths, i); p != nil {
				return defaultInPart(p, posOf(s.ColumnPos, i, s.Pos()))
			}
			r[i] = defaultMarkerReplacement(cat, tbl, tgt)
		}
	}
	return nil
}

// insertValuesCost is the estimate for the VALUES of an INSERT: they have all columns
// of the table, a dropped one as an int4.
func insertValuesCost(n *Values, tbl *catalog.Table, ps PlannerSettings) PlanCost {
	schema := make(Schema, len(tbl.Columns))
	for i, c := range tbl.Columns {
		if schema[i].Type = c.Type; c.Dropped {
			schema[i].Type = catalog.Type{Name: "int4"}
		}
	}
	cost := DeriveLegacyDisplayCost(n, int64(len(n.Rows)))
	cp := ps.costParams()
	// The defaults are in the target list, and all values if there is only one row.
	from := n.defaultsFrom
	if len(n.Rows) == 1 {
		from = 0
	} else if from == 0 {
		from = math.MaxInt
	}
	for _, r := range n.Rows {
		for i := from; i < len(r); i++ {
			s, p := targetExprOps(r[i])
			cost.StartupCost += s * cp.cpuOperatorCost
			cost.TotalCost += (s + p) * cp.cpuOperatorCost
		}
	}
	cost.PlanWidth, cost.CostSet = TupleWidth(schema), true
	return cost
}

func planInsert(s *parser.InsertStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	// A-01(ii) cut 2: the WITH list, the SELECT source, and every VALUES
	// cell sublink allocate from the statement scope.
	restore, dmlPlans, err := preplanWithClause(s.With, s, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	defer restore()
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})
	if !ok {
		return nil, &PlanError{
			Pos:     s.Target.Pos(),
			Code:    "42P01",
			Message: fmt.Sprintf("relation %q does not exist", parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name}),
		}
	}
	// INSERT into a view changes the table below it, or fires its INSTEAD OF
	// triggers. From here on tbl is what is changed.
	view := tbl
	assigned := insertedColumns(s.Columns, s.ColumnPaths)
	if len(assigned) == 0 && len(s.Rows) > 0 {
		assigned = firstColumns(view, len(s.Rows[0]))
	}
	for i, name := range s.Columns {
		if _, ok := cat.LookupColumn(view, name); !ok {
			break // reported below
		}
		if err := checkInsertColumns(s.Columns[:i+1], s.ColumnPos, s.ColumnPaths); err != nil {
			return nil, err
		}
	}
	d, err := planDMLTarget(tbl, s.Target, cat, viewCmdInsert, ps, s.Pos(), assigned)
	if err != nil {
		return nil, err
	}
	tbl = d.tbl
	resolveTbl, viewCheckQual, viewCheckNames := d.proxy, d.check, d.checkNames
	var viewDefaults map[int]parser.Expr
	if resolveTbl != nil {
		viewDefaults = d.view.defaults()
	}
	foreign, err := newForeignTarget(cat, tbl, true, ForeignInsert)
	if err != nil {
		return nil, err
	}
	targetRTID := scope.Alloc()
	// Map source-row column index -> target table column ordinal.
	// Generated columns are in it: a source with a value for one is an error,
	// and for a VALUES row rewriteInsertDefaultMarkers, whose colIndex is made
	// the same way, has put a DEFAULT stand-in there.
	// For a view target, the source-row order is the VIEW's own column
	// order (outerColMap), not base's physical order — root-0025 deferred
	// item 1 (a view may subset/reorder/rename base's columns).
	var colIndex []int
	if len(s.Columns) == 0 {
		if resolveTbl != nil {
			colIndex = slices.Clone(d.star)
			if s.Select == nil {
				colIndex = colIndex[:len(assigned)]
			}
		} else {
			colIndex = make([]int, 0, len(tbl.Columns))
			for i := range tbl.Columns {
				colIndex = append(colIndex, i)
			}
		}
	} else {
		lookupTbl := tbl
		if resolveTbl != nil {
			lookupTbl = resolveTbl
		}
		colIndex = make([]int, 0, len(s.Columns))
		for i, name := range s.Columns {
			col, ok := cat.LookupColumn(lookupTbl, name)
			if !ok {
				return nil, &PlanError{
					Pos:     posOf(s.ColumnPos, i, s.Target.Pos()),
					Code:    "42703",
					Message: fmt.Sprintf("column %q of relation %q does not exist", name, tbl.Name),
				}
			}
			colIndex = append(colIndex, col.Ordinal)
		}
	}
	assignTbl := tbl
	if resolveTbl != nil {
		assignTbl = resolveTbl
	}
	values := newAssigner(cat, assignTbl)
	hidden := d.binding()
	hidden.qualifiedOnly, hidden.notReferenceable = true, true
	rowCtx := &resolveContext{cat: cat, settings: ps, rtScope: scope, bindings: []rangeBinding{hidden}}
	parts, err := values.insertTargets(colIndex, s.ColumnPos, s.ColumnPaths, rowCtx)
	if err != nil {
		return nil, err
	}
	// INSERT … SELECT: plan the SELECT and use it as the source.
	// EX3-03 cut 1: under the statement's settings — this is a join search.
	var source Node
	if s.Select != nil {
		// A-01(ii) cut 2: the SELECT source shares the statement scope.
		if scope != nil {
			scope.insertSelect = s.Select
		}
		sel, err := planSelectWithSettings(s.Select, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		// Reconcile the source arity with the target column list, mirroring
		// PostgreSQL transformInsertStmt:
		//   * more source expressions than target columns is an error;
		//   * with NO explicit column list, fewer source expressions is legal —
		//     the leading columns are filled and the trailing target columns
		//     fall back to their DEFAULT (or NULL). PG: "if there are only N
		//     columns supplied … the first N column names".
		srcWidth := len(sel.Output())
		if srcWidth > len(colIndex) {
			pos := s.Pos()
			if t := s.Select.Targets; len(t) == srcWidth {
				pos = t[len(colIndex)].Expr.Pos()
			}
			return nil, &PlanError{
				Pos:     pos,
				Code:    "42601",
				Message: "INSERT has more expressions than target columns",
			}
		}
		if len(s.Columns) > 0 && srcWidth < len(colIndex) {
			return nil, &PlanError{
				Pos:     posOf(s.ColumnPos, srcWidth, s.Pos()),
				Code:    "42601",
				Message: "INSERT has more target columns than expressions",
			}
		}
		// mapped is the prefix of colIndex actually filled by the SELECT's own
		// output columns (all of colIndex for an explicit column list, since
		// the arity checks above force srcWidth == len(colIndex) there; the
		// leading srcWidth columns for a no-column-list SELECT narrower than
		// the table).
		mapped := colIndex
		if srcWidth < len(colIndex) {
			mapped = colIndex[:srcWidth]
		}
		// M0134-0005m: any target column in tbl NOT covered by `mapped` —
		// omitted from an explicit column list, or past a no-column-list
		// SELECT's narrower width — still needs its DEFAULT evaluated through
		// the FULL expression evaluator (currval, volatile functions, etc.),
		// exactly like INSERT … VALUES since M0134-0005j. Route it by wrapping
		// `sel` in a Project that passes its own columns through and appends
		// one resolved DEFAULT expression per eligible omitted column; extend
		// colIndex in lockstep so the executor's existing ColumnIndex-width-
		// generic Insert.Next needs no change. PG oracle: rewriteTargetListIU
		// (rewriteHandler.c ~:775) appends the same defaults as ordinary
		// targetlist entries regardless of INSERT source shape (§20.3/§20.4).
		if resolveTbl != nil && len(s.Columns) == 0 {
			// Only now is it known which columns of the view get a value.
			if err := d.view.checkAssigned(firstColumns(view, srcWidth)); err != nil {
				return nil, err
			}
		}
		// transformInsertRow coerces all columns; what OVERRIDING drops is dropped by
		// the rewriter.
		if sel, err = values.assignSource(sel, mapped, parts, s.Select); err != nil {
			return nil, err
		}
		if sel, mapped, err = values.joinSourceParts(sel, mapped, parts, s.Pos()); err != nil {
			return nil, err
		}
		present := make(map[int]bool, len(mapped))
		used := make([]int, 0, len(mapped)) // the source's columns that are not overridden
		for i, ord := range mapped {
			override, err := insertsDefault(&tbl.Columns[ord], s.Overriding)
			if err != nil {
				return nil, err
			}
			if !override {
				present[ord] = true
				used = append(used, i)
			}
		}
		appended := defaultAppendableColumns(cat, tbl, present)
		if keepsSelectScan(s.Select, sel, tbl, used, mapped, cat) {
			sel = selectScan(sel)
		}
		for ord := range tbl.Columns {
			if present[ord] || slices.Contains(appended, ord) {
				continue
			}
			if def, err := viewDefault(viewDefaults, tbl, ord, s.Overriding); err != nil {
				return nil, err
			} else if def != nil {
				appended = append(appended, ord)
			}
		}
		colIndex = make([]int, len(used), len(used)+len(appended))
		for i, from := range used {
			colIndex[i] = mapped[from]
		}
		if len(appended) > 0 || len(used) < len(mapped) {
			selOut := sel.Output()
			targets := make([]Expr, len(used), len(used)+len(appended))
			outSchema := make(Schema, len(used), len(used)+len(appended))
			for i, from := range used {
				c := selOut[from]
				targets[i] = &ColumnRef{pos: s.Pos(), Index: from, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
				outSchema[i] = c
			}
			ctx := &resolveContext{cat: cat, settings: ps}
			// A-01(ii) cut 2: DEFAULT expressions may hang scalar
			// subqueries; they allocate from the statement scope.
			ctx.rtScope = scope
			for _, ord := range appended {
				col := tbl.Columns[ord]
				def := viewDefaults[ord]
				if def == nil {
					def = ColumnDefault(cat, tbl, ord)
				}
				pe, perr := resolveExpr(def, ctx)
				if perr == nil {
					pe, perr = values.assign(ord, pe)
				}
				if perr != nil {
					return nil, perr
				}
				targets = append(targets, pe)
				outSchema = append(outSchema, SchemaColumn{Name: col.Name, Type: col.Type})
				colIndex = append(colIndex, ord)
			}
			sel = &Project{pos: s.Pos(), Child: sel, Targets: targets, schema: outSchema}
		}
		source = sel
	} else {
		written := s.Written
		if written == 0 && len(s.Rows) > 0 {
			written = len(s.Rows[0])
		}
		// Validate row arity and build planner expressions.
		if len(s.Rows) == 0 {
			return nil, &PlanError{Pos: s.Pos(), Code: "42601", Message: "INSERT requires at least one row"}
		}
		// The analyzer has refused such rows, except in WITH, where it does not run.
		for _, r := range s.Rows {
			if len(r) != len(s.Rows[0]) && len(r) > 0 {
				return nil, &PlanError{Pos: r[0].Pos(), Code: "42601", Message: "VALUES lists must all be the same length"}
			}
		}
		rows := make([][]Expr, 0, len(s.Rows))
		joined := colIndex
		for _, r := range s.Rows {
			// Short rows padded with DefaultMarker in rewriteInsertDefaultMarkers.
			switch n := len(colIndex); {
			case len(r) > n:
				return nil, &PlanError{Pos: r[n].Pos(), Code: "42601", Message: "INSERT has more expressions than target columns"}
			case len(r) < n:
				return nil, &PlanError{Pos: posOf(s.ColumnPos, len(r), s.Pos()), Code: "42601", Message: "INSERT has more target columns than expressions"}
			}
			row := make([]Expr, 0, len(r))
			for i, e := range r {
				pe, err := resolveExpr(e, rowCtx)
				if err != nil {
					return nil, err
				}
				if pe, err = values.assignInsert(colIndex, parts, i, pe, 0, true); err != nil {
					return nil, err
				}
				row = append(row, pe)
			}
			if joined, row, err = values.joinParts(colIndex, parts, row); err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
		colIndex = joined
		for ord := range tbl.Columns {
			if slices.Contains(colIndex, ord) {
				continue
			}
			def, err := viewDefault(viewDefaults, tbl, ord, s.Overriding)
			if err != nil {
				return nil, err
			}
			if def == nil {
				continue
			}
			colIndex = append(colIndex, ord)
			for i := range rows {
				ctx := &resolveContext{cat: cat, settings: ps, rtScope: scope}
				pe, err := resolveExpr(def, ctx)
				if err != nil {
					return nil, err
				}
				if pe, err = values.assign(ord, pe); err != nil {
					return nil, err
				}
				rows[i] = append(rows[i], pe)
			}
		}
		values := &Values{pos: s.Pos(), Rows: rows, schema: insertValuesSchema(tbl, colIndex), defaultsFrom: written}
		values.PlanCost = insertValuesCost(values, tbl, ps)
		source = values
	}
	insert := &Insert{pos: s.Pos(), Table: tbl, RTID: targetRTID, Source: source, ColumnIndex: colIndex, ViewCheckQual: viewCheckQual, ViewCheckNames: viewCheckNames, Foreign: foreign, Uncertain: values.uncertain}
	insert.CheckRole, insert.CheckRoleSet = viewCheckRole(d.chain)
	if d.view == nil {
		insert.Alias = s.Target.Alias
	}
	if ps.Verbose {
		for i, c := range tbl.Columns {
			if !slices.Contains(colIndex, i) && !c.GeneratedAlways {
				e, err := resolveExpr(defaultMarkerReplacement(cat, tbl, i), &resolveContext{cat: cat, settings: ps})
				if err != nil {
					return nil, err
				}
				if insert.omitted == nil {
					insert.omitted = map[int]Expr{}
				}
				insert.omitted[i] = e
			}
		}
	}
	if s.OnConflict != nil && tbl.View != nil {
		// A view has no indexes, so there are no conflicts.
		if s.OnConflict.Target != nil {
			return nil, &PlanError{Code: "42P10", Message: "there is no unique or exclusion constraint matching the ON CONFLICT specification"}
		}
	} else if s.OnConflict != nil {
		oc, err := planOnConflict(s.OnConflict, tbl, &d, s.Target.Alias, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		insert.OnConflict = oc
	}
	if len(s.Returning) > 0 {
		// RETURNING can hold scalar subqueries, so it resolves under ps —
		// expression resolution only otherwise; see the note in planSelect.
		retTbl := d.scope()
		retCtx := singleBindingContext(retTbl, d.alias, ps)
		d.bind(&retCtx.bindings[0])
		if foreign != nil {
			addTargetCtid(retCtx)
		}
		retCtx.cat = cat
		// A-01(ii) cut 2: RETURNING may hang a scalar sublink; keep the scope.
		retCtx.rtScope = scope
		// When this INSERT has ON CONFLICT DO UPDATE, add `excluded` to the
		// RETURNING scope as notReferenceable. This lets resolveColumnRefAt
		// detect the reference and produce PG's specific "cannot be
		// referenced from this part of the query" diagnostic instead of a
		// generic "missing FROM-clause entry" error.
		if insert.OnConflict != nil && insert.OnConflict.Action == OnConflictActionUpdate {
			retCtx.bindings = append(retCtx.bindings, rangeBinding{
				table:            retTbl,
				alias:            "excluded",
				qualifiedOnly:    true,
				notReferenceable: true,
			})
		}
		retExprs, retSchema, at, err := resolveReturning(s.Returning, s.ReturningOptions, retCtx)
		if err != nil {
			return nil, err
		}
		insert.OldNewAt = at
		if insert.OldNewNames, err = returningNames(s.ReturningOptions, nil); err != nil {
			return nil, err
		}
		insert.Returning = retExprs
		insert.ReturningSchema = retSchema
	}
	if foreign != nil {
		foreign.Alias = s.Target.Alias
		foreign.setViewChain(d.chain)
		foreign.setAllColumns()
		foreign.OldNewAt = insert.OldNewAt
		foreign.setReturned(insert.Returning, viewCheckQual)
		foreign.DoNothing = insert.OnConflict != nil
		foreign.ReadsView = len(s.Returning) > 0 && slices.Contains(foreign.Returned, true)
	}
	return wrapDMLCTEPrefix(insert, dmlPlans), nil
}

// planOnConflict resolves the parser-level ON CONFLICT clause into
// the planner-side OnConflictPlan: arbiter-index selection from
// the conflict target columns, plus expression resolution for the
// DO UPDATE branch under a target+excluded scope. M0017-0002.
//
// If the statement names a view, the ON CONFLICT target-column list,
// DO UPDATE SET/WHERE, and the `excluded` pseudo-relation are all
// written in the view's names, which d resolves to columns of tbl.
func planOnConflict(oc *parser.OnConflictClause, tbl *catalog.Table, d *dmlTarget, targetAlias string, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (*OnConflictPlan, error) {
	out := &OnConflictPlan{}

	switch oc.Action {
	case parser.OnConflictNothing:
		out.Action = OnConflictActionNothing
	case parser.OnConflictUpdate:
		out.Action = OnConflictActionUpdate
	default:
		return nil, &PlanError{Pos: oc.Pos(), Code: "XX000", Message: fmt.Sprintf("unexpected ON CONFLICT action %d", oc.Action)}
	}

	resolveTbl, scopeTbl, scopeAlias := d.proxy, d.scope(), d.alias
	if d.view != nil {
		if err := d.view.checkAssigned(assignedColumns(oc.UpdateSet)); err != nil {
			return nil, err
		}
		if err := d.checkAssignedBelow(oc.UpdateSet, cat); err != nil {
			return nil, err
		}
	}

	// Arbiter-index selection. With a target, resolve explicitly.
	// For the bare DO NOTHING form (no target), fall back to the
	// primary key index so probeArbiterWaiting can detect
	// in-progress conflicts (M0100-0002).
	if oc.Target != nil {
		idx, ords, err := resolveArbiterIndex(oc.Target, tbl, resolveTbl, cat)
		if err != nil {
			return nil, err
		}
		if idx.IsExclusion && out.Action == OnConflictActionUpdate {
			return nil, &PlanError{Code: "42809", Message: "ON CONFLICT DO UPDATE not supported with exclusion constraints"}
		}
		if idx.IsExclusion && idx.ExclusionOp != "=" {
			out.ExclusionArbiter = idx
			return out, nil
		}
		out.ArbiterIndex = idx
		out.ArbiterColumns = ords
		// Build ArbiterExprs for expression-based arbiter columns
		// (where ords[i] == -1 and oc.Target.Exprs[i] != nil).
		if len(oc.Target.Exprs) > 0 {
			hasExpr := false
			for _, o2 := range ords {
				if o2 == -1 {
					hasExpr = true
					break
				}
			}
			if hasExpr {
				// Build a single-binding resolve context for the target table
				// so expression ColumnRefs resolve against the insert row.
				// ON CONFLICT expression resolution only; see the note in planSelect.
				// EX3-03 cut 1: under ps — arbiter exprs can hide subqueries.
				// The index's expressions name the columns of the table, not of a view.
				exprCtx := singleBindingContext(tbl, "", ps)
				exprCtx.cat = cat
				// A-01(ii) cut 2: keep the statement scope (arbiter index
				// expressions cannot hang sublinks in practice, but the
				// context is cheap to thread and closes the chain).
				exprCtx.rtScope = scope
				out.ArbiterExprs = make([]Expr, len(ords))
				for i, o2 := range ords {
					if o2 != -1 {
						continue
					}
					// ords follows the arbiter index's key order, the
					// inference target need not (`ON CONFLICT (lower(f),
					// key)` infers an index on (key, lower(f))): evaluate
					// the index's own key expression, as
					// ExecCheckIndexConstraints does through FormIndexDatum.
					// M0148-0001c3a8.
					if i >= len(idx.ColExprs) || idx.ColExprs[i] == nil {
						return nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("index %q is missing expression metadata for ON CONFLICT", idx.Name)}
					}
					resolved, rerr := resolveExpr(*idx.ColExprs[i], exprCtx)
					if rerr != nil {
						return nil, rerr
					}
					out.ArbiterExprs[i] = resolved
				}
			}
		}
	} else if out.Action == OnConflictActionNothing && cat != nil {
		idx, ords, exprs, err := resolveDefaultDoNothingArbiter(tbl, targetAlias, cat, ps)
		if err != nil {
			return nil, err
		}
		out.ArbiterIndex = idx
		out.ArbiterColumns = ords
		out.ArbiterExprs = exprs
		out.AllArbiters = true
	}

	if out.Action != OnConflictActionUpdate {
		return out, nil
	}

	// DO UPDATE expression resolution.
	//
	// Build a 2-binding scope: the target table at offset 0 (bare
	// refs and `<target>.col` resolve here) and the same table
	// re-bound as `excluded` at offset N with qualifiedOnly so
	// `excluded.col` resolves only via the alias path. Schema is
	// 2N wide — the executor will arrange a merged tuple at
	// runtime.
	primaryAlias := scopeAlias
	if primaryAlias == "" {
		primaryAlias = scopeTbl.Name
	}
	n := len(tbl.Columns)
	// Primary at sourceIdx=1, excluded at sourceIdx=2 — both refer
	// to the same catalog table but disambiguate by source so
	// `excluded.col` and `<target>.col` rebind helpers don't
	// collapse into the same Index.
	primaryBinding := rangeBinding{table: scopeTbl, alias: primaryAlias, offset: 0, sourceIdx: 1}
	if targetAlias != "" {
		// When the INSERT target has an alias, the original table name must
		// not resolve the primary binding — only the alias is valid.
		// blockOriginalName is deferred (not an immediate error) so that a
		// qualifiedOnly binding like `excluded` can still match.
		primaryBinding.blockOriginalName = true
	}
	bindings := []rangeBinding{
		primaryBinding,
		{table: scopeTbl, alias: "excluded", offset: n, qualifiedOnly: true, sourceIdx: 2},
	}
	d.bind(&bindings[0])
	d.bind(&bindings[1])
	mergedSchema := make(Schema, 0, 2*n)
	mergedSchema = append(mergedSchema, tableSchemaWithSource(scopeTbl, 1)...)
	mergedSchema = append(mergedSchema, tableSchemaWithSource(scopeTbl, 2)...)
	ctx := newResolveContext(bindings, mergedSchema, ps)
	ctx.cat = cat
	// A-01(ii) cut 2: DO UPDATE SET/WHERE may hang scalar sublinks; keep
	// the statement scope.
	ctx.rtScope = scope

	out.UpdateSet = make([]Expr, n)
	values := newAssigner(cat, scopeTbl)
	for _, a := range oc.UpdateSet {
		if err := applyUpdateAssign(a, values, out.UpdateSet, ctx, cat, scope); err != nil {
			return nil, err
		}
	}
	out.Uncertain = values.uncertain
	if oc.UpdateWhere != nil {
		pred, err := resolveExpr(oc.UpdateWhere, ctx)
		if err != nil {
			return nil, err
		}
		out.UpdateWhere = pred
	}
	return out, nil
}

func resolveDefaultDoNothingArbiter(tbl *catalog.Table, targetAlias string, cat catalog.Catalog, ps PlannerSettings) (*catalog.Index, []int, []Expr, error) {
	if cat == nil {
		return nil, nil, nil, nil
	}
	var chosen *catalog.Index
	for _, idx := range plannerIndexes(cat, tbl) {
		if !idx.Unique {
			continue
		}
		if chosen == nil || idx.Primary {
			chosen = idx
			if idx.Primary {
				break
			}
		}
	}
	if chosen == nil {
		return nil, nil, nil, nil
	}
	ords := make([]int, 0, len(chosen.Columns))
	var exprs []Expr
	var exprCtx *resolveContext
	for i, colName := range chosen.Columns {
		if colName == "" {
			ords = append(ords, -1)
			if exprCtx == nil {
				// EX3-03 cut 1: arbiter index expressions resolve under ps.
				exprCtx = singleBindingContext(tbl, targetAlias, ps)
				exprCtx.cat = cat
				exprs = make([]Expr, len(chosen.Columns))
			}
			if chosen.ColExprs == nil || i >= len(chosen.ColExprs) || chosen.ColExprs[i] == nil {
				return nil, nil, nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("index %q is missing expression metadata for ON CONFLICT DO NOTHING", chosen.Name)}
			}
			resolved, err := resolveExpr(*chosen.ColExprs[i], exprCtx)
			if err != nil {
				return nil, nil, nil, err
			}
			exprs[i] = resolved
			continue
		}
		col, ok := cat.LookupColumn(tbl, colName)
		if !ok {
			return nil, nil, nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("index %q column %q not found on table %q", chosen.Name, colName, tbl.Name)}
		}
		ords = append(ords, col.Ordinal)
	}
	return chosen, ords, exprs, nil
}

// resolveArbiterIndex matches the parsed conflict-target columns
// against tbl's catalog indexes. A unique index whose column set
// equals the target column set (case-insensitive, order-insensitive)
// arbitrates the conflict. Mirrors upstream's "inference
// specification" rule: the user's columns must canonically match
// some unique constraint.
//
// resolveTbl is non-nil only for a view target (see planOnConflict):
// target.Columns are written in the view's own vocabulary, so each
// plain column name is first translated to tbl's (the base
// relation's) own column name via resolveTbl before being matched
// against idx.Columns, which are always base names.
//
// Returns (idx, ordinals, nil) on a single match — ordinals are
// `tbl.Columns` ordinals matching idx.Columns in catalog order so
// the executor can extract the conflict key from a row tuple
// without a name lookup. SQLSTATE 42P10 ("invalid_column_reference"
// — upstream's "no unique or exclusion constraint matching the ON
// CONFLICT specification") on no match.
func resolveArbiterIndex(target *parser.OnConflictTarget, tbl *catalog.Table, resolveTbl *catalog.Table, cat catalog.Catalog) (*catalog.Index, []int, error) {
	// Constraint-name target form (M0017 Stage B). The named index
	// must exist, must be a unique index, and must belong to the
	// target table. The analyzer already enforces these but the
	// planner stays self-contained for paths that bypass it.
	if target.Constraint != "" {
		idx := catalog.ConstraintIndex(cat, tbl, target.Constraint)
		if idx == nil {
			return nil, nil, &PlanError{Code: "42704", Message: fmt.Sprintf("constraint %q for table %q does not exist", target.Constraint, tbl.Name)}
		}
		ords := make([]int, 0, len(idx.Columns))
		for _, ic := range idx.Columns {
			col, ok := cat.LookupColumn(tbl, ic)
			if !ok {
				return nil, nil, &PlanError{Pos: target.Pos(), Code: "XX000", Message: fmt.Sprintf("index %q column %q not found on table %q", idx.Name, ic, tbl.Name)}
			}
			ords = append(ords, col.Ordinal)
		}
		return idx, ords, nil
	}
	if len(target.Columns) == 0 {
		return nil, nil, &PlanError{Pos: target.Pos(), Code: "42601", Message: "ON CONFLICT target requires at least one column"}
	}
	// Build the set of plain column names and collect the expression-column
	// ASTs named in the target. PostgreSQL's infer_arbiter_indexes requires
	// EXACT set equality between the index's plain columns and the target's
	// named plain columns (plancat.c:883-885, bms_equal — not "every index
	// column covered, target may have extras"), plus each index expression
	// slot must structurally match some target expression slot
	// (plancat.c:892-950, equal()). M0134-0034: the prior "liberal/subset"
	// comment here misquoted upstream — the "liberal in accepting inference
	// specifications" doc comment is about tolerating duplicate entries
	// within one inference clause (e.g. `ON CONFLICT (a, a)`), not about
	// accepting an index that doesn't exactly match the named columns.
	plainWanted := make(map[string]struct{}, len(target.Columns))
	var exprWanted []Expr
	for i, c := range target.Columns {
		if c == "" {
			if i >= len(target.Exprs) || target.Exprs[i] == nil {
				return nil, nil, &PlanError{Pos: target.Pos(), Code: "XX000", Message: "ON CONFLICT target without an expression"}
			}
			scope := tbl
			if resolveTbl != nil {
				scope = resolveTbl
			}
			e, err := arbiterExpr(target.Exprs[i], scope, cat)
			if err != nil {
				return nil, nil, err
			}
			exprWanted = append(exprWanted, e)
		} else if resolveTbl != nil {
			// Translate the view's own column name to the base
			// relation's real column name before it enters the
			// wanted-set, since idx.Columns below are always base
			// names.
			col, ok := cat.LookupColumn(resolveTbl, c)
			if !ok {
				return nil, nil, &PlanError{Pos: target.Pos(), Code: "42703", Message: fmt.Sprintf("column %q does not exist", c)}
			}
			plainWanted[tbl.Columns[col.Ordinal].Name] = struct{}{}
		} else {
			plainWanted[c] = struct{}{}
		}
	}
	for _, idx := range plannerIndexes(cat, tbl) {
		if !idx.Unique {
			continue
		}
		// Partial indexes require an inference predicate in the ON CONFLICT
		// target. Without one, the index does not cover all rows and cannot
		// be used as a conflict arbiter. Mirrors PostgreSQL's behaviour.
		if idx.HasPredicate && target.Where == nil {
			continue
		}
		// Exact-set matching (plancat.c:883-960): the index's plain-column
		// set must equal the target's plain-column set exactly (bms_equal).
		// The index's expression columns and the target's named
		// expressions must match as SETS (bidirectional membership via
		// list_member/list_difference at plancat.c:892-936) — NOT
		// multiset/count equality: PG explicitly tolerates the same
		// expression (or plain column) appearing redundantly more than
		// once within one ON CONFLICT clause or within the index
		// definition ("This does the right thing when unique indexes
		// redundantly repeat the same attribute, or if attributes
		// redundantly appear multiple times within an inference clause",
		// plancat.c:928-933) — so no len()-count check here, only
		// membership in both directions.
		indexedAttrs := make(map[string]struct{}, len(idx.Columns))
		var idxExprs []Expr
		for i, ic := range idx.Columns {
			if ic == "" {
				// idx.ColExprs is parallel to idx.Columns (same index i,
				// not a compacted expr-only list) — see catalog.go's
				// Index.ColExprs doc comment.
				var e Expr
				if len(exprWanted) > 0 && i < len(idx.ColExprs) && idx.ColExprs[i] != nil && *idx.ColExprs[i] != nil {
					var err error
					if e, err = arbiterExpr(*idx.ColExprs[i], tbl, cat); err != nil {
						return nil, nil, err
					}
				}
				idxExprs = append(idxExprs, e)
			} else {
				indexedAttrs[ic] = struct{}{}
			}
		}
		if len(indexedAttrs) != len(plainWanted) {
			continue
		}
		match := true
		for ic := range indexedAttrs {
			if _, ok := plainWanted[ic]; !ok {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		// Every index expression column must be named in the target...
		for _, ie := range idxExprs {
			found := false
			for _, we := range exprWanted {
				if exprEqual(ie, we) {
					found = true
					break
				}
			}
			if !found {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		// ...and every target expression must correspond to a cataloged
		// index expression (list_difference(idxExprs, inferElems) == NIL).
		for _, we := range exprWanted {
			found := false
			for _, ie := range idxExprs {
				if exprEqual(ie, we) {
					found = true
					break
				}
			}
			if !found {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		// A deferrable index is matched like any other, the executor refuses it
		// (infer_arbiter_indexes, ExecCheckIndexConstraints).
		ords := make([]int, 0, len(idx.Columns))
		for _, ic := range idx.Columns {
			if ic == "" {
				// Expression index column — use sentinel -1.
				ords = append(ords, -1)
				continue
			}
			col, ok := cat.LookupColumn(tbl, ic)
			if !ok {
				// Catalog inconsistency — index references a
				// column that isn't on the table. Surface
				// loudly so we don't silently produce a
				// wrong arbiter.
				return nil, nil, &PlanError{Pos: target.Pos(), Code: "XX000", Message: fmt.Sprintf("index %q column %q not found on table %q", idx.Name, ic, tbl.Name)}
			}
			ords = append(ords, col.Ordinal)
		}
		return idx, ords, nil
	}
	// Pos: 0 — PG's ereport for this case (plancat.c:957-960) carries no
	// errposition(), same convention as the sibling InitiallyDeferred branch
	// above (M0134-0034).
	return nil, nil, &PlanError{Pos: 0, Code: "42P10", Message: "there is no unique or exclusion constraint matching the ON CONFLICT specification"}
}

// arbiterExpr resolves an expression of an index or of a conflict target.
// infer_arbiter_indexes compares transformed expressions. The collation of an
// index column is no part of its expression.
func arbiterExpr(e parser.Expr, tbl *catalog.Table, cat catalog.Catalog) (Expr, error) {
	for {
		ce, ok := e.(*parser.CollateExpr)
		if !ok {
			break
		}
		e = ce.Operand
	}
	rc := singleBindingContext(tbl, "", DefaultPlannerSettings())
	rc.cat = cat
	return resolveExpr(e, rc)
}

func insertValuesSchema(tbl *catalog.Table, colIndex []int) Schema {
	out := make(Schema, len(colIndex))
	for i, ord := range colIndex {
		col := tbl.Columns[ord]
		out[i] = SchemaColumn{Name: col.Name, Type: col.Type}
	}
	return out
}

// applyUpdateAssign resolves one SET assignment (single- or multi-column form)
// and stores the resulting expression(s) into the set slice indexed by column ordinal.
//
// scope is the statement's rtableScope (A-01(ii) cut 2): the multi-assign
// subquery form plans its inner SELECT from the same scope (F4).
func applyUpdateAssign(a parser.UpdateAssign, values *assigner, set []Expr, ctx *resolveContext, cat catalog.Catalog, scope *rtableScope) (err error) {
	tbl := values.tbl
	// assign stores e as the value of the i-th column.
	assign := func(i int, e Expr) error {
		t := a.Targets()[i]
		col, ok := cat.LookupColumn(tbl, t.Column)
		if !ok {
			return &PlanError{Pos: t.Pos, Code: "42703", Message: fmt.Sprintf("column %q of relation %q does not exist", t.Column, tbl.Name)}
		}
		return values.assignTarget(set, col.Ordinal, t.Pos, t.Path, e, ctx)
	}
	if len(a.Columns) > 0 {
		// Multi-column tuple form: (c1, c2, ...) = (e1, e2, ...) or subquery.
		switch rhs := a.Expr.(type) {
		case *parser.RowExpr:
			// Row-constructor form: (c1,c2,c3) = (e1,e2,e3).
			// defaultAssignments has replaced the DefaultMarkers.
			if len(rhs.Elems) != len(a.Columns) {
				return &PlanError{Pos: a.Pos(), Code: "42601", Message: "number of columns does not match number of values"}
			}
			for i, elem := range rhs.Elems {
				expr, err := resolveExpr(elem, ctx)
				if err != nil {
					return err
				}
				if err := assign(i, expr); err != nil {
					return err
				}
			}
			return nil
		case *parser.SubqueryExpr:
			// Subquery form: (c1, c2) = (SELECT x, y FROM ...).
			// Build the inner plan once and create MultiAssignSubqElem per column.
			// A-01(ii) cut 2: the inner SELECT shares the statement scope
			// (explicit param first, outer-context chain as fallback).
			innerScope := scope
			if innerScope == nil {
				innerScope = rtableScopeFrom(ctx)
			}
			// B-12f: and the statement's settings, read off the explicit
			// outer context (ctx.settings) — never the package-global
			// planParent channel — so the inner join search prices under
			// the session's GUCs. Unstamped hosts (struct-literal contexts
			// that predate P2-01) carry the zero value, which
			// planSelectWithParent folds back to the defaults.
			innerPlan, err := planSelectWithParent(rhs.Inner, cat, ctx, ctx.settings, innerScope)
			if err != nil {
				return err
			}
			sharedRow := &MultiAssignSubqRow{
				pos:             a.Pos(),
				Plan:            innerPlan,
				NCols:           len(a.Columns),
				IsNonCorrelated: !planHasOuterRef(innerPlan),
			}
			for i := range a.Columns {
				pos := a.Pos()
				if t := rhs.Inner.Targets; i < len(t) && len(t) == len(a.Columns) {
					pos = t[i].Expr.Pos()
				}
				elem := &MultiAssignSubqElem{
					pos:    pos,
					Row:    sharedRow,
					ColIdx: i,
				}
				if err := assign(i, elem); err != nil {
					return err
				}
			}
			return nil
		default:
			return &PlanError{Pos: a.Pos(), Code: "0A000", Message: "unsupported RHS for multi-column SET assignment"}
		}
	}
	expr, err := resolveExpr(a.Expr, ctx)
	if err != nil {
		return err
	}
	return assign(0, expr)
}

func planUpdate(s *parser.UpdateStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	// M0148-0001c3a9: modifying plans keep appendrels whole (see
	// planSelectWithSettings' row-lock guard).
	ps.KeepAppendRelsWhole = true
	// A-01(ii) cut 2 (F5): the WITH list, the FROM list, the target
	// scan, and every SET / WHERE / RETURNING sublink allocate from
	// the statement scope.
	restore, dmlPlans, err := preplanWithClause(s.With, s, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	defer restore()
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})
	if !ok {
		return nil, &PlanError{Pos: s.Target.Pos(), Code: "42P01", Message: fmt.Sprintf("relation %q does not exist", parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})}
	}
	// UPDATE of a view changes the table below it, or fires its INSTEAD OF
	// triggers. From here on tbl is what is changed.
	assigned := assignedColumns(s.Set)
	d, err := planDMLTarget(tbl, s.Target, cat, viewCmdUpdate, ps, s.Pos(), assigned)
	if err == nil {
		err = d.checkAssignedBelow(s.Set, cat)
	}
	if err != nil {
		return nil, err
	}
	tbl = d.tbl
	viewQual, viewCheckQual, viewCheckNames := d.qual, d.check, d.checkNames
	change := foreignChangeInput{pos: s.Pos(), target: s.Target, from: s.From, where: s.Where, set: s.Set, returning: s.Returning, options: s.ReturningOptions,
		cursor: s.CurrentOf, dmlTarget: d}
	if foreign, err := newForeignTarget(cat, tbl, d.only, ForeignUpdate); err != nil {
		return nil, err
	} else if foreign != nil {
		child, ch, err := planForeignChange(foreign, change, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		names, err := returningNames(s.ReturningOptions, nil)
		if err != nil {
			return nil, err
		}
		return wrapDMLCTEPrefix(&Update{pos: s.Pos(), Table: tbl, Child: child, Only: d.only, Returning: ch.outExprs, ReturningSchema: ch.outSchema, OldNewAt: foreign.OldNewAt, OldNewNames: names,
			ViewCheckQual: viewCheckQual, ViewCheckNames: viewCheckNames, Foreign: foreign}, dmlPlans), nil
	}
	if modifyTreeOf(cat, tbl, d.only) != nil {
		tree, child, ch, err := planTreeChange(ForeignUpdate, change, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		names, err := returningNames(s.ReturningOptions, nil)
		if err != nil {
			return nil, err
		}
		return wrapDMLCTEPrefix(&Update{pos: s.Pos(), Table: tbl, Child: child, Only: d.only, Set: tree.assigned(ch), Returning: ch.outExprs, ReturningSchema: ch.outSchema, OldNewAt: ch.target.OldNewAt, OldNewNames: names,
			ViewCheckQual: viewCheckQual, ViewCheckNames: viewCheckNames,
			Tree: tree}, dmlPlans), nil
	}
	resolveScope, targetAlias := d.scope(), d.alias
	defer scope.setCtidStmt(s)()
	// A-01(ii) cut 2 (F5): the target is the statement's first RTE (PG
	// rtindex 1), so it allocates before the FROM list below. The stamp
	// is invisible until cut 3 re-keys explain_names by RTID; value,
	// cost, and executor paths never read it.
	targetRTID := scope.Alloc()

	// Build resolve context.  When UPDATE … FROM is present, the FROM tables
	// are appended as additional bindings so that SET and WHERE expressions can
	// reference their columns.  M0097-0065.
	if len(s.From) > 0 {
		bindings := []rangeBinding{d.binding()}
		sch := tableSchemaWithSource(resolveScope, 1)
		bindings, scans, joined, err := planJoinedItems(s.From, bindings, len(tbl.Columns), cat, ps, scope)
		if err != nil {
			return nil, err
		}
		sch = append(sch, joined...)
		ctx := newResolveContext(bindings, sch, ps)
		ctx.cat = cat
		// A-01(ii) cut 2: SET / WHERE sublinks over UPDATE…FROM allocate
		// from the statement scope.
		ctx.rtScope = scope
		// Apply the WHERE predicate (no index optimization for UPDATE FROM). M0097-0065.
		var pred Expr
		if s.Where != nil {
			pred, err = resolveExpr(s.Where, ctx)
			if err != nil {
				return nil, err
			}
			if err = coerceToBoolean(cat, &pred, "WHERE"); err != nil {
				return nil, err
			}
			if pred, err = foldQualConstants(pred, cat); err != nil {
				return nil, err
			}
			if pred, err = expandVirtual(pred, ctx.bindings, neverNullRow, cat); err != nil {
				return nil, err
			}
		}
		set := make([]Expr, len(tbl.Columns))
		values := newAssigner(cat, resolveScope)
		for _, a := range s.Set {
			if err := applyUpdateAssign(a, values, set, ctx, cat, scope); err != nil {
				return nil, err
			}
		}
		// The target scan has NO filter; the executor does the nested-loop
		// cross-product and applies FromPred against the combined row. M0097-0065.
		// FromPred also carries the view's own qual (viewQual) when the
		// target is a view, restricting the cross-product to rows the view
		// itself would expose (root-0025 deferred item 3).
		var tgtScan Node = &SeqScan{pos: s.Pos(), Table: tbl, schema: tableSchemaWithSource(resolveScope, 1), CurrentOf: s.CurrentOf, RTID: targetRTID}
		if tbl.View != nil {
			if tgtScan, err = d.rows(s.Pos(), nil, cat, ps, scope); err != nil {
				return nil, err
			}
		}
		upd := &Update{
			pos: s.Pos(), Table: tbl, Child: tgtScan, Only: d.only, CurrentOf: s.CurrentOf, Set: set, Uncertain: values.uncertain,
			FromScans: scans, FromSchema: joined,
			FromPred:      andExpr(s.Pos(), viewQual, pred),
			ViewCheckQual: viewCheckQual, ViewCheckNames: viewCheckNames,
		}
		if len(s.Returning) > 0 {
			retExprs, retSchema, at, err := resolveReturning(s.Returning, s.ReturningOptions, ctx)
			if err != nil {
				return nil, err
			}
			upd.OldNewAt = at
			if upd.OldNewNames, err = returningNames(s.ReturningOptions, nil); err != nil {
				return nil, err
			}
			upd.Returning = retExprs
			upd.ReturningSchema = retSchema
		}
		return wrapDMLCTEPrefix(upd, dmlPlans), nil
	}

	ctx := singleBindingContext(resolveScope, targetAlias, ps)
	d.bind(&ctx.bindings[0])
	ctx.cat = cat
	// A-01(ii) cut 2: SET / WHERE sublinks allocate from the statement scope.
	ctx.rtScope = scope
	var node Node = &SeqScan{pos: s.Pos(), Table: tbl, schema: ctx.schema, CurrentOf: s.CurrentOf, RTID: targetRTID}
	if tbl.View != nil {
		if node, err = d.condRows(s.Pos(), s.Where, ctx, cat, ps, scope); err != nil {
			return nil, err
		}
	} else if s.Where != nil {
		// M0021-0009 step 2d: try the index-driven probe first
		// for `WHERE indexed_col = key` shapes. Mirrors planSelect's
		// `if idxNode, ok, err := planIndexScanFromWhere(...)` arm.
		// Falls through to Filter(SeqScan) on no index match.
		// enforceInheritanceFanout=false: updateOp.Next (operators_storage.go)
		// already gates its own index fast path on the target having no
		// partition/inheritance children (root-0025 item 5 follow-up,
		// M0119-0004), so this plan-time check would be redundant here.
		if idxNode, ok, err := planIndexScanFromWhere(s.Where, ctx, cat, false); err != nil {
			return nil, err
		} else if ok {
			node = idxNode
			// See planDelete's identical comment: merge into a single
			// Filter layer, extractScan only unwraps one.
			if viewQual != nil {
				node = withQual(node, viewQual)
			}
		} else {
			pred, err := resolveExpr(s.Where, ctx)
			if err != nil {
				return nil, err
			}
			if err = coerceToBoolean(cat, &pred, "WHERE"); err != nil {
				return nil, err
			}
			if pred, err = foldQualConstants(pred, cat); err != nil {
				return nil, err
			}
			if pred, err = expandVirtual(pred, ctx.bindings, nil, cat); err != nil {
				return nil, err
			}
			node = &Filter{pos: s.Where.Pos(), Child: node, Predicate: andExpr(s.Where.Pos(), viewQual, pred)}
		}
	} else if viewQual != nil {
		// Restrict candidate rows to those visible through the view — PG
		// only lets UPDATE [through a view] touch rows its own WHERE
		// qual would include.
		node = &Filter{pos: s.Pos(), Child: node, Predicate: viewQual}
	}
	set := make([]Expr, len(tbl.Columns))
	values := newAssigner(cat, resolveScope)
	for _, a := range s.Set {
		if err := applyUpdateAssign(a, values, set, ctx, cat, scope); err != nil {
			return nil, err
		}
	}
	alias := d.nameTarget(node)
	upd := &Update{pos: s.Pos(), Table: tbl, Child: node, Only: d.only, CurrentOf: s.CurrentOf, Alias: alias, Set: set, Uncertain: values.uncertain, ViewCheckQual: viewCheckQual, ViewCheckNames: viewCheckNames}
	if len(s.Returning) > 0 {
		retExprs, retSchema, at, err := resolveReturning(s.Returning, s.ReturningOptions, ctx)
		if err != nil {
			return nil, err
		}
		upd.OldNewAt = at
		if upd.OldNewNames, err = returningNames(s.ReturningOptions, nil); err != nil {
			return nil, err
		}
		upd.Returning = retExprs
		upd.ReturningSchema = retSchema
	}
	return wrapDMLCTEPrefix(upd, dmlPlans), nil
}

func planDelete(s *parser.DeleteStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	// M0148-0001c3a9: modifying plans keep appendrels whole (see
	// planSelectWithSettings' row-lock guard).
	ps.KeepAppendRelsWhole = true
	// A-01(ii) cut 2 (F5): same scope treatment as planUpdate (see it for
	// the target-scan note).
	restore, dmlPlans, err := preplanWithClause(s.With, s, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	defer restore()
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})
	if !ok {
		return nil, &PlanError{Pos: s.Target.Pos(), Code: "42P01", Message: fmt.Sprintf("relation %q does not exist", parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})}
	}
	// DELETE from a view changes the table below it, or fires its INSTEAD OF
	// triggers. WITH CHECK OPTION is for new rows.
	d, err := planDMLTarget(tbl, s.Target, cat, viewCmdDelete, ps, s.Pos())
	if err != nil {
		return nil, err
	}
	tbl, d.check = d.tbl, nil
	viewQual := d.qual
	change := foreignChangeInput{pos: s.Pos(), target: s.Target, from: s.Using, where: s.Where, returning: s.Returning, options: s.ReturningOptions,
		cursor: s.CurrentOf, dmlTarget: d}
	if foreign, err := newForeignTarget(cat, tbl, d.only, ForeignDelete); err != nil {
		return nil, err
	} else if foreign != nil {
		child, ch, err := planForeignChange(foreign, change, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		names, err := returningNames(s.ReturningOptions, nil)
		if err != nil {
			return nil, err
		}
		return wrapDMLCTEPrefix(&Delete{pos: s.Pos(), Table: tbl, Child: child, Only: d.only, Returning: ch.outExprs, ReturningSchema: ch.outSchema, OldNewAt: foreign.OldNewAt, OldNewNames: names,
			Foreign: foreign}, dmlPlans), nil
	}
	if modifyTreeOf(cat, tbl, d.only) != nil {
		tree, child, ch, err := planTreeChange(ForeignDelete, change, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		names, err := returningNames(s.ReturningOptions, nil)
		if err != nil {
			return nil, err
		}
		return wrapDMLCTEPrefix(&Delete{pos: s.Pos(), Table: tbl, Child: child, Only: d.only, Returning: ch.outExprs, ReturningSchema: ch.outSchema, OldNewAt: ch.target.OldNewAt, OldNewNames: names,
			Tree: tree}, dmlPlans), nil
	}
	resolveScope, targetAlias := d.scope(), d.alias
	// A-01(ii) cut 2 (F5): the target allocates before the USING list
	// (see planUpdate's targetRTID).
	defer scope.setCtidStmt(s)()
	targetRTID := scope.Alloc()

	// DELETE … USING (M0097-0076): build a combined resolve context
	// over the target plus all USING tables so that WHERE and
	// RETURNING can reference USING-table columns. Mirrors the
	// UPDATE … FROM path in planUpdate.
	if len(s.Using) > 0 {
		bindings := []rangeBinding{d.binding()}
		sch := tableSchemaWithSource(resolveScope, 1)
		bindings, scans, joined, err := planJoinedItems(s.Using, bindings, len(tbl.Columns), cat, ps, scope)
		if err != nil {
			return nil, err
		}
		sch = append(sch, joined...)
		ctx := newResolveContext(bindings, sch, ps)
		ctx.cat = cat
		// A-01(ii) cut 2: WHERE / RETURNING sublinks over DELETE…USING
		// allocate from the statement scope.
		ctx.rtScope = scope
		var pred Expr
		if s.Where != nil {
			pred, err = resolveExpr(s.Where, ctx)
			if err != nil {
				return nil, err
			}
			if err = coerceToBoolean(cat, &pred, "WHERE"); err != nil {
				return nil, err
			}
			if pred, err = foldQualConstants(pred, cat); err != nil {
				return nil, err
			}
			if pred, err = expandVirtual(pred, ctx.bindings, neverNullRow, cat); err != nil {
				return nil, err
			}
		}
		// The target scan has NO filter; the executor does the nested-loop
		// cross-product and applies UsingPred against the combined row.
		// UsingPred also carries the view's own qual (viewQual) when the
		// target is a view (root-0025 deferred item 3).
		var tgtScan Node = &SeqScan{pos: s.Pos(), Table: tbl, schema: tableSchemaWithSource(resolveScope, 1), CurrentOf: s.CurrentOf, RTID: targetRTID}
		if tbl.View != nil {
			if tgtScan, err = d.rows(s.Pos(), nil, cat, ps, scope); err != nil {
				return nil, err
			}
		}
		del := &Delete{
			pos: s.Pos(), Table: tbl, Child: tgtScan, Only: d.only, CurrentOf: s.CurrentOf,
			UsingScans: scans, UsingSchema: joined,
			UsingPred: andExpr(s.Pos(), viewQual, pred),
		}
		if len(s.Returning) > 0 {
			retExprs, retSchema, at, err := resolveReturning(s.Returning, s.ReturningOptions, ctx)
			if err != nil {
				return nil, err
			}
			del.OldNewAt = at
			if del.OldNewNames, err = returningNames(s.ReturningOptions, nil); err != nil {
				return nil, err
			}
			del.Returning = retExprs
			del.ReturningSchema = retSchema
		}
		return wrapDMLCTEPrefix(del, dmlPlans), nil
	}

	ctx := singleBindingContext(resolveScope, targetAlias, ps)
	d.bind(&ctx.bindings[0])
	// When an explicit alias is set, using the original table name in WHERE
	// must produce the PostgreSQL-specific error. M0097-0003.
	if s.Target.Alias != "" {
		ctx.bindings[0].blockOriginalName = true
	}
	ctx.cat = cat
	// A-01(ii) cut 2: WHERE / RETURNING sublinks allocate from the statement scope.
	ctx.rtScope = scope
	var node Node = &SeqScan{pos: s.Pos(), Table: tbl, schema: ctx.schema, CurrentOf: s.CurrentOf, RTID: targetRTID}
	if tbl.View != nil {
		if node, err = d.condRows(s.Pos(), s.Where, ctx, cat, ps, scope); err != nil {
			return nil, err
		}
	} else if s.Where != nil {
		// M0021-0009 step 2d: index-driven probe for
		// `WHERE indexed_col = key` shapes; falls through to
		// Filter(SeqScan).
		// enforceInheritanceFanout=false: deleteOp.Next (operators_storage.go)
		// never uses this plan node's index fast path for the fan-out
		// decision at all — it always recomputes scanTables (parent +
		// partition/inheritance children) itself, so this plan-time check
		// would have no effect on DELETE's correctness either way.
		if idxNode, ok, err := planIndexScanFromWhere(s.Where, ctx, cat, false); err != nil {
			return nil, err
		} else if ok {
			node = idxNode
			// See planUpdate's identical comment: merge into a single
			// Filter layer, extractScan only unwraps one.
			if viewQual != nil {
				node = withQual(node, viewQual)
			}
		} else {
			pred, err := resolveExpr(s.Where, ctx)
			if err != nil {
				return nil, err
			}
			if err = coerceToBoolean(cat, &pred, "WHERE"); err != nil {
				return nil, err
			}
			if pred, err = foldQualConstants(pred, cat); err != nil {
				return nil, err
			}
			if pred, err = expandVirtual(pred, ctx.bindings, nil, cat); err != nil {
				return nil, err
			}
			node = &Filter{pos: s.Where.Pos(), Child: node, Predicate: andExpr(s.Where.Pos(), viewQual, pred)}
		}
	} else if viewQual != nil {
		node = &Filter{pos: s.Pos(), Child: node, Predicate: viewQual}
	}
	alias := d.nameTarget(node)
	del := &Delete{pos: s.Pos(), Table: tbl, Child: node, Only: d.only, CurrentOf: s.CurrentOf, Alias: alias}
	if len(s.Returning) > 0 {
		retExprs, retSchema, at, err := resolveReturning(s.Returning, s.ReturningOptions, ctx)
		if err != nil {
			return nil, err
		}
		del.OldNewAt = at
		if del.OldNewNames, err = returningNames(s.ReturningOptions, nil); err != nil {
			return nil, err
		}
		del.Returning = retExprs
		del.ReturningSchema = retSchema
	}
	return wrapDMLCTEPrefix(del, dmlPlans), nil
}

// planMerge converts a MERGE INTO statement into a Merge plan node.
// M0096-0010.
func planMerge(s *parser.MergeStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	// M0148-0001c3a9: modifying plans keep appendrels whole (see
	// planSelectWithSettings' row-lock guard).
	ps.KeepAppendRelsWhole = true
	// A leading WITH (M0146-0085): its CTEs are visible to the USING source,
	// ON and WHEN clauses; data-modifying ones run first, as for DELETE.
	restore, dmlPlans, err := preplanWithClause(s.With, s, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	defer restore()
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})
	if !ok {
		return nil, &PlanError{Pos: s.Target.Pos(), Code: "42P01",
			Message: fmt.Sprintf("relation %q does not exist", parser.ObjectName{Schema: s.Target.Schema, Name: s.Target.Name})}
	}
	// MERGE into a view changes the table below it, or fires its INSTEAD OF
	// triggers. From here on tbl is what is changed.
	view := tbl
	cmds, lists := viewCmdMerge, [][]string(nil)
	for _, wc := range s.Clauses {
		switch wc.Action {
		case parser.MergeActionInsert:
			cmds |= viewCmdInsert
			if len(wc.InsertColumns) > 0 {
				lists = append(lists, insertedColumns(wc.InsertColumns, wc.InsertColumnPaths))
			} else {
				lists = append(lists, firstColumns(view, len(wc.InsertValues)))
			}
		case parser.MergeActionUpdate:
			cmds |= viewCmdUpdate
			lists = append(lists, assignedColumns(wc.UpdateAssigns))
		case parser.MergeActionDelete:
			cmds |= viewCmdDelete
		}
	}
	d, err := planDMLTarget(tbl, s.Target, cat, cmds, ps, s.Pos(), lists...)
	if err != nil {
		return nil, err
	}
	tbl = d.tbl
	scopeTbl := d.scope()
	var viewDefaults map[int]parser.Expr
	if d.proxy != nil {
		viewDefaults = d.view.defaults()
	}
	if err := mergeTargetError(cat, tbl); err != nil {
		return nil, err
	}

	defer scope.setCtidStmt(s)()

	targetAlias := d.alias
	if targetAlias == "" {
		targetAlias = tbl.Name
	}
	n := len(tbl.Columns)
	targetBinding := d.binding()
	targetBinding.alias = targetAlias
	// The rows of the target and the source together: the target's columns first.
	bindings, sources, sourceSchema, err := planJoinedItems([]parser.RangeVar{s.Source}, []rangeBinding{targetBinding}, n, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	sourceNode := sources[0]
	mergedSchema := make(Schema, 0, n+len(sourceSchema))
	mergedSchema = append(mergedSchema, tableSchemaWithSource(scopeTbl, 1)...)
	mergedSchema = append(mergedSchema, sourceSchema...)
	mergedCtx := newResolveContext(bindings, mergedSchema, ps)
	mergedCtx.cat = cat
	// A-01(ii) cut 2: ON / WHEN sublinks allocate from the statement scope.
	mergedCtx.rtScope = scope

	// Source-only context for NOT MATCHED INSERT VALUES.
	var only []rangeBinding
	for _, b := range bindings[1:] {
		b.offset -= n
		only = append(only, b)
	}
	hidden := targetBinding
	hidden.qualifiedOnly, hidden.notReferenceable = true, true
	sourceOnly := newResolveContext(append(only, hidden), sourceSchema, ps)
	sourceOnly.cat = cat
	// A-01(ii) cut 2: keep the statement scope (see mergedCtx above).
	sourceOnly.rtScope = scope

	onExpr, err := resolveExpr(s.On, mergedCtx)
	if err != nil {
		return nil, err
	}
	if err = coerceToBoolean(cat, &onExpr, "JOIN/ON"); err != nil {
		return nil, err
	}

	clauses := make([]*MergeWhenClause, 0, len(s.Clauses))
	for _, wc := range s.Clauses {
		pc := &MergeWhenClause{
			Matched:  wc.Matched,
			BySource: wc.BySource,
			Action:   MergeActionKind(wc.Action),
		}
		if wc.Condition != nil {
			// The condition of NOT MATCHED [BY TARGET] sees the source only.
			condCtx := mergedCtx
			if !wc.Matched && !wc.BySource {
				condCtx = sourceOnly
			}
			cond, err := resolveExpr(wc.Condition, condCtx)
			if err != nil {
				return nil, err
			}
			if at, name := readsRowHeader(cond, condCtx); at != nil {
				return nil, &PlanError{Pos: at.Pos(), Code: "42P10", Message: fmt.Sprintf("cannot use system column %q in MERGE WHEN condition", name)}
			}
			pc.Condition = cond
		}
		values := newAssigner(cat, scopeTbl)
		switch wc.Action {
		case parser.MergeActionUpdate:
			set := make([]Expr, n)
			if err := d.checkAssignedBelow(wc.UpdateAssigns, cat); err != nil {
				return nil, err
			}
			assigns, err := defaultAssignments(wc.UpdateAssigns, view, cat)
			if err != nil {
				return nil, err
			}
			for _, a := range assigns {
				for _, t := range a.Targets() {
					if _, ok := cat.LookupColumn(scopeTbl, t.Column); !ok {
						e := &PlanError{Pos: t.Pos, Code: "42703",
							Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", t.Column, view.Name)}
						if t.Path != nil && t.Column == targetAlias {
							e.Hint = "SET target columns cannot be qualified with the relation name."
						}
						return nil, e
					}
				}
				if err := applyUpdateAssign(a, values, set, mergedCtx, cat, scope); err != nil {
					return nil, err
				}
			}
			pc.UpdateSet, pc.Uncertain = set, values.uncertain
		case parser.MergeActionDelete:
			// nothing extra
		case parser.MergeActionInsert:
			ordinals, err := buildInsertColIdx(scopeTbl, wc, cat)
			if len(wc.InsertColumns) == 0 && d.proxy != nil {
				ordinals = slices.Clone(d.star)
			}
			if err != nil {
				return nil, err
			}
			if err := checkInsertColumns(wc.InsertColumns, wc.InsertColumnPos, wc.InsertColumnPaths); err != nil {
				return nil, err
			}
			// transformInsertRow's arity rules (parse_target.c via
			// transformMergeStmt): more expressions than target columns is
			// an error; fewer is an error only with an explicit column list,
			// and without one the leading columns are filled.
			if n := len(wc.InsertValues); wc.InsertValues != nil && n != len(ordinals) {
				if n > len(ordinals) {
					return nil, &PlanError{Pos: wc.InsertValues[len(ordinals)].Pos(), Code: "42601",
						Message: "INSERT has more expressions than target columns"}
				}
				if len(wc.InsertColumns) > 0 {
					return nil, &PlanError{Pos: posOf(wc.InsertColumnPos, n, wc.Pos()), Code: "42601",
						Message: "INSERT has more target columns than expressions"}
				}
				ordinals = ordinals[:n]
			}
			// Every column gets an expression the way planInsert builds
			// one (rewriteTargetListIU, rewriteHandler.c): a value, a
			// DEFAULT marker's or an omitted column's resolved DEFAULT
			// expression. A column whose DEFAULT is not an expression here
			// — no default, serial/identity, generated — stays out of
			// InsertColIdx, and the executor fills it as omitted (NULL,
			// nextval, the generation expression). M0146-0075.
			exprs := make([]Expr, 0, len(tbl.Columns))
			colIdx := make([]int, 0, len(tbl.Columns))
			parts, err := values.insertTargets(ordinals, wc.InsertColumnPos, wc.InsertColumnPaths, sourceOnly)
			if err != nil {
				return nil, err
			}
			var kept []*pathTarget // those of colIdx
			present := make(map[int]bool, len(tbl.Columns))
			defaultCtx := &resolveContext{cat: cat, settings: ps}
			defaultCtx.rtScope = scope
			resolveDefault := func(ord int) (Expr, bool, error) {
				col := tbl.Columns[ord]
				def, err := viewDefault(viewDefaults, tbl, ord, wc.Overriding)
				if err != nil {
					return nil, false, err
				}
				if def == nil {
					def = ColumnDefault(cat, tbl, ord)
				}
				if col.GeneratedAlways || def == nil {
					return nil, false, nil
				}
				pe, err := resolveExpr(def, defaultCtx)
				if err != nil {
					return nil, false, err
				}
				return pe, true, nil
			}
			for i, ve := range wc.InsertValues {
				ord := ordinals[i]
				present[ord] = true
				_, isDefault := ve.(*parser.DefaultMarker)
				if !isDefault {
					override, err := insertsDefault(&tbl.Columns[ord], wc.Overriding)
					if err != nil {
						return nil, err
					}
					isDefault = override
				}
				if isDefault {
					if p := pathAt(wc.InsertColumnPaths, i); p != nil {
						return nil, defaultInPart(p, posOf(wc.InsertColumnPos, i, wc.Pos()))
					}
					pe, ok, err := resolveDefault(ord)
					if err == nil && ok {
						pe, err = values.assign(ord, pe)
					}
					if err != nil {
						return nil, err
					}
					if ok {
						kept = append(kept, nil)
						exprs = append(exprs, pe)
						colIdx = append(colIdx, ord)
					}
					continue
				}
				expr, err := resolveExpr(ve, sourceOnly)
				if err == nil {
					expr, err = values.assignInsert(ordinals, parts, i, expr, 0, true)
				}
				if err != nil {
					return nil, err
				}
				exprs = append(exprs, expr)
				colIdx = append(colIdx, ord)
				if parts != nil {
					kept = append(kept, parts[i])
				}
			}
			if parts != nil {
				if colIdx, exprs, err = values.joinParts(colIdx, kept, exprs); err != nil {
					return nil, err
				}
			}
			for ord := range tbl.Columns {
				if present[ord] {
					continue
				}
				pe, ok, err := resolveDefault(ord)
				if err == nil && ok {
					pe, err = values.assign(ord, pe)
				}
				if err != nil {
					return nil, err
				}
				if ok {
					exprs = append(exprs, pe)
					colIdx = append(colIdx, ord)
				}
			}
			pc.InsertExprs, pc.InsertColIdx, pc.Uncertain = exprs, colIdx, values.uncertain
		case parser.MergeActionDoNothing:
			// DO NOTHING — no extra fields needed. M0097-0016.
		}
		clauses = append(clauses, pc)
	}
	m := &Merge{pos: s.Pos(), Target: tbl, Only: d.only, Source: sourceNode, On: onExpr, Clauses: clauses,
		TargetQual: d.qual, ViewCheckQual: d.check, ViewCheckNames: d.checkNames}
	if tbl.View != nil {
		if m.TargetRows, err = d.rows(s.Pos(), nil, cat, ps, scope); err != nil {
			return nil, err
		}
	}

	if len(s.Returning) > 0 {
		// transformMergeStmt: the source stands before the target for `*`.
		retCtx := newResolveContext(append(slices.Clone(bindings[1:]), targetBinding), mergedSchema, ps)
		retCtx.cat = cat
		retCtx.rtScope = scope
		retCtx.allowMergeAction = true
		m.Returning, m.ReturningSchema, m.OldNewAt, err = resolveReturningOf(s.Returning, s.ReturningOptions, retCtx, targetBinding)
		if err != nil {
			return nil, err
		}
	}
	return wrapDMLCTEPrefix(m, dmlPlans), nil
}

// buildInsertColIdx returns column ordinals for a MERGE NOT MATCHED INSERT.
// When names is empty, every live column is returned in declaration order,
// generated ones included: PG's default target list is all attributes
// (checkInsertTargets), and a generated column then accepts only DEFAULT.
// M0146-0075 (generated columns used to be left out, shifting every later
// value one column left).
func buildInsertColIdx(tbl *catalog.Table, wc *parser.MergeWhenClause, cat catalog.Catalog) ([]int, error) {
	names := wc.InsertColumns
	if len(names) == 0 {
		out := make([]int, 0, len(tbl.Columns))
		for i, c := range tbl.Columns {
			if !c.Dropped {
				out = append(out, i)
			}
		}
		return out, nil
	}
	out := make([]int, 0, len(names))
	for i, name := range names {
		col, ok := cat.LookupColumn(tbl, name)
		if !ok {
			return nil, &PlanError{Pos: posOf(wc.InsertColumnPos, i, wc.Pos()), Code: "42703", Message: fmt.Sprintf("column %q of relation %q does not exist", name, tbl.Name)}
		}
		out = append(out, col.Ordinal)
	}
	return out, nil
}

// resolveTargets expands a parser target list into planner Expr's
// plus the resulting Schema. `*` and qualified `t.*` expand into one
// ColumnRef per source column.
func resolveTargets(targets []parser.ResTarget, ctx *resolveContext) ([]Expr, Schema, error) {
	out := make([]Expr, 0, len(targets))
	schema := make(Schema, 0, len(targets))
	for n, t := range targets {
		if is, ok := t.Expr.(*parser.IndirectionStar); ok && isStarTarget(t) {
			items, err := fieldTargets(is, n, ctx)
			if err != nil {
				return nil, nil, err
			}
			fields, cols, err := resolveTargets(items, ctx)
			if err != nil {
				return nil, nil, err
			}
			out, schema = append(out, fields...), append(schema, cols...)
			continue
		}
		if star, ok := t.Expr.(*parser.StarExpr); ok {
			exprList, cols, err := expandStarTarget(star, ctx)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, exprList...)
			schema = append(schema, cols...)
			continue
		}
		expr, err := ctx.resolved[t.Expr], error(nil)
		if expr != nil {
			delete(ctx.resolved, t.Expr)
		} else if expr, err = resolveExpr(t.Expr, ctx); err != nil {
			return nil, nil, err
		}
		name, typ := targetMeta(expr, t)
		out = append(out, expr)
		// Pure ColumnRef pass-through preserves the source
		// identity so downstream rebinds can disambiguate
		// self-join Names. Computed expressions (BinaryOp,
		// FuncCall, etc.) leave SourceTableIdx at 0 = unknown.
		var srcIdx int16
		if cr, ok := expr.(*ColumnRef); ok {
			srcIdx = cr.SourceTableIdx
		}
		schema = append(schema, SchemaColumn{Name: name, Type: typ, SourceTableIdx: srcIdx})
	}
	return out, schema, nil
}

// wholeRowOfStar is `rel.*` where it is one value: like the bare name, a
// whole-row Var (transformWholeRowRef).
func wholeRowOfStar(star *parser.StarExpr, ctx *resolveContext) (Expr, error) {
	level := 0
	for cur := ctx; cur != nil; cur = cur.parent {
		var found *rangeBinding
		for i := range cur.bindings {
			b := &cur.bindings[i]
			if b.notReferenceable || b.pulledHidden || !bindingMatchesRelation(*b, star.Table, star.Schema) {
				continue
			}
			if found != nil {
				return nil, &PlanError{Pos: star.Pos(), Code: "42702", Message: fmt.Sprintf("table reference %q is ambiguous", star.Table)}
			}
			found = b
		}
		if found != nil && pulledDerivedAliasMatches(cur, star.Table, star.Schema) == nil {
			return found.wholeRow(star.Pos(), cur, level)
		}
		if found != nil {
			break // ambiguous, as expandStarTarget says
		}
		if star.Schema == "" {
			row, ok, err := resolveWholeRowAt(parser.NewColumnRef(star.Pos(), []string{star.Table}), cur, level)
			if ok || err != nil {
				return row, err
			}
		}
		level++
	}
	elems, colSchema, err := expandStarTarget(star, ctx)
	if err != nil {
		return nil, err
	}
	types := make([]catalog.Type, len(colSchema))
	for i, sc := range colSchema {
		types[i] = sc.Type
	}
	return &RowExpr{pos: star.Pos(), Elems: elems, Types: types}, nil
}

// wholeRow is the row of b seen from level queries below ctx, or the value of a
// scalar function in FROM.
func (b *rangeBinding) wholeRow(pos int, ctx *resolveContext, level int) (Expr, error) {
	// MERGE RETURNING old/new: return a MergeWholeRowRef so absent rows
	// produce a true NULL composite rather than a non-null (,). M0100-0007.
	if b.mergeRowKind > 0 {
		w := &MergeWholeRowRef{pos: pos, IsOld: b.mergeRowKind == 1, Columns: b.table.Columns, star: b.star}
		for i := range b.viewCols {
			e, err := b.viewColumnAt(-1-i, ctx, level)
			if err != nil {
				return nil, err
			}
			w.Computed = append(w.Computed, e)
		}
		return w, nil
	}
	column := func(i int) Expr {
		c := b.table.Columns[i]
		if level == 0 {
			return &ColumnRef{pos: pos, Index: b.offset + i, Name: b.columnName(i), Type: c.Type, SourceTableIdx: b.sourceIdx}
		}
		return &OuterColumnRef{pos: pos, Level: level, Index: b.offset + i, Name: b.columnName(i), Type: c.Type, SourceTableIdx: b.sourceIdx}
	}
	if b.scalar {
		return column(0), nil
	}
	row := &RowExpr{pos: pos}
	row.RowTypeOID, row.RowTypeName = b.rowTypeOf()
	if b.star != nil {
		for _, i := range b.star {
			var e Expr
			if i >= 0 {
				e = column(i)
			} else {
				var err error
				if e, err = b.viewColumnAt(i, ctx, level); err != nil {
					return nil, err
				}
			}
			name := ""
			if i >= 0 {
				name = b.table.Columns[i].Name
			} else {
				name = b.viewCols[-1-i].name
			}
			row.FieldNames = append(row.FieldNames, name)
			row.Elems, row.Types = append(row.Elems, e), append(row.Types, exprType(e))
		}
		return row, nil
	}
	for i, c := range b.table.Columns {
		row.Elems, row.Types = append(row.Elems, column(i)), append(row.Types, c.Type)
		if row.NotNullElem == 0 && c.NotNull {
			row.NotNullElem = i + 1
		}
		name := c.Name
		if b.base != nil {
			row.Aliases = append(row.Aliases, c.Name)
			name = b.base.Columns[i].Name // a composite type keeps its names
		}
		row.FieldNames = append(row.FieldNames, name)
	}
	if b.neverNull {
		row.NotNullElem = -1
	}
	return row, nil
}

// rowTypeOf is the type of a whole row of b, its name as in the type of a column:
// a relation's row type or the composite type that a function returns. The row of
// a derived table is a record (0), and the name is empty if it means another type.
func (b *rangeBinding) rowTypeOf() (uint32, string) {
	oid, name := b.table.RowTypeOID, b.table.Name
	if b.returns != "" {
		oid, name = b.returnsOID, b.returns
	}
	if oid == 0 || catalog.TypeNameToOID(name) != catalog.OIDText || commonTypeCanonical(name) == "text" {
		return oid, ""
	}
	if _, builtin := catalog.BuiltinTypeOIDByFormatName(name); builtin {
		return oid, ""
	}
	return oid, name
}

// expandOuterStar expands `t.*` where t is a relation of an enclosing query, or
// one left of this LATERAL subquery (refnameNamespaceItem looks at all levels).
func expandOuterStar(star *parser.StarExpr, ctx *resolveContext) ([]Expr, Schema, bool, error) {
	has := func(c *resolveContext) (rangeBinding, bool) {
		for _, b := range c.bindings {
			if !b.notReferenceable && !b.pulledHidden && bindingMatchesRelation(b, star.Table, star.Schema) {
				return b, true
			}
		}
		return rangeBinding{}, false
	}
	level := 0
	for cur := ctx; cur != nil; cur, level = cur.parent, level+1 {
		var names []string
		b, found := has(cur)
		if found && cur != ctx && b.star != nil && b.mergeRowKind == 0 {
			row, err := b.wholeRow(star.Pos(), cur, level)
			if err != nil {
				return nil, nil, false, err
			}
			exprs := row.(*RowExpr).Elems
			var cols Schema
			for k, i := range b.star {
				name := ""
				if i >= 0 {
					name = b.table.Columns[i].Name
				} else {
					name = b.viewCols[-1-i].name
				}
				cols = append(cols, SchemaColumn{Name: name, Type: exprType(exprs[k])})
			}
			return exprs, cols, true, nil
		}
		if found {
			for _, c := range b.table.Columns {
				names = append(names, c.Name)
			}
		} else if u, _ := usingAliasOf(cur, star.Table, star.Schema); u != nil {
			for _, c := range u.table.Columns {
				names = append(names, c.Name)
			}
		} else if r := pulledDerivedAliasMatches(cur, star.Table, star.Schema); r != nil {
			names = r.names
		} else {
			continue
		}
		if cur == ctx {
			return nil, nil, false, nil
		}
		qualifier := []string{star.Table}
		if star.Schema != "" {
			qualifier = []string{star.Schema, star.Table}
		}
		var exprs []Expr
		var cols Schema
		for _, name := range names {
			e, err := resolveColumnRef(parser.NewColumnRef(star.Pos(), append(qualifier[:len(qualifier):len(qualifier)], name)), ctx)
			if err != nil {
				return nil, nil, false, err
			}
			exprs = append(exprs, e)
			cols = append(cols, SchemaColumn{Name: name, Type: exprType(e)})
		}
		return exprs, cols, true, nil
	}
	return nil, nil, false, nil
}

func expandStarTarget(star *parser.StarExpr, ctx *resolveContext) ([]Expr, Schema, error) {
	if star.Table != "" || star.Schema != "" {
		if exprs, cols, ok, err := expandOuterStar(star, ctx); ok || err != nil {
			return exprs, cols, err
		}
	}
	if len(ctx.bindings) == 0 {
		return nil, nil, &PlanError{Pos: star.Pos(), Code: "42601", Message: "SELECT * with no FROM clause"}
	}
	// Unqualified `*` skips qualifiedOnly and notReferenceable bindings
	// (e.g. the `excluded` pseudo-table in ON CONFLICT DO UPDATE and the
	// diagnostic-only `excluded` added to the RETURNING scope).
	var bset []rangeBinding
	// M0146-0028: a pulled-up derived table's columns expand where the
	// derived item stood in FROM — before the first of its body's (hidden)
	// leaf bindings. bsetPulled[k] lists the derived tables emitted before
	// bset[k]; the entry at len(bset) catches a table whose body leaves are
	// the last bindings.
	bsetPulled := map[int][]*pulledDerivedRel{}
	for i, b := range ctx.bindings {
		for _, r := range ctx.pulledDerived {
			if r.firstBinding == i {
				bsetPulled[len(bset)] = append(bsetPulled[len(bset)], r)
			}
		}
		if !b.qualifiedOnly && !b.notReferenceable && !b.pulledHidden {
			bset = append(bset, b)
		}
	}
	if len(bset) == 0 && len(ctx.pulledDerived) == 0 {
		bset = ctx.bindings // fallback: shouldn't happen, but avoid empty expansion
	}
	// A table-qualified star (`t.*`) expands to ALL of that table's
	// columns, including any JOIN USING / NATURAL join columns — only an
	// unqualified `*` merges (hides the right-side copy of) USING columns.
	// PostgreSQL's expandRTE applies the join's merged column list only for
	// the whole-row case, not for a per-relation `rel.*`. M0097-0036.
	qualified := star.Table != "" || star.Schema != ""
	if qualified {
		matches := make([]rangeBinding, 0, 1)
		for _, b := range ctx.bindings {
			if b.notReferenceable || b.pulledHidden {
				continue // diagnostic-only binding — not a real FROM-clause entry
			}
			if bindingMatchesRelation(b, star.Table, star.Schema) {
				matches = append(matches, b)
			}
		}
		if r := pulledDerivedAliasMatches(ctx, star.Table, star.Schema); r != nil {
			if len(matches) > 0 {
				return nil, nil, &PlanError{Pos: star.Pos(), Code: "42702", Message: fmt.Sprintf("table reference %q is ambiguous", star.Table)}
			}
			outExpr := make([]Expr, 0, len(r.cols))
			outSchema := make(Schema, 0, len(r.cols))
			for i, e := range r.cols {
				outExpr = append(outExpr, pulledDerivedRef(e, star.Pos(), 0))
				outSchema = append(outSchema, pulledDerivedSchemaColumn(r.names[i], e))
			}
			return outExpr, outSchema, nil
		}
		if u, at := usingAliasOf(ctx, star.Table, star.Schema); u != nil && len(matches) == 0 {
			var exprs []Expr
			var cols Schema
			for i, c := range u.table.Columns {
				exprs = append(exprs, shiftMergedColumn(u.cols[i], at, 0))
				cols = append(cols, SchemaColumn{Name: c.Name, Type: c.Type})
			}
			return exprs, cols, nil
		}
		if len(matches) == 0 {
			return nil, nil, errorMissingRTEPlan(star.Pos(), star.Schema, star.Table, ctx)
		}
		if len(matches) > 1 {
			return nil, nil, &PlanError{Pos: star.Pos(), Code: "42702", Message: fmt.Sprintf("table reference %q is ambiguous", star.Table)}
		}
		bset = matches
	}
	outExpr := make([]Expr, 0)
	outSchema := make(Schema, 0)
	emitPulled := func(k int) {
		if qualified {
			return
		}
		for _, r := range bsetPulled[k] {
			for i, e := range r.cols {
				outExpr = append(outExpr, pulledDerivedRef(e, star.Pos(), 0))
				outSchema = append(outSchema, pulledDerivedSchemaColumn(r.names[i], e))
			}
		}
	}
	column := func(b *rangeBinding, i int) {
		c := b.table.Columns[i]
		if m := b.mergedAt(i, 0); m != nil && !qualified {
			outExpr = append(outExpr, m)
			outSchema = append(outSchema, SchemaColumn{Name: c.Name, Type: exprType(m)})
			return
		}
		outExpr = append(outExpr, &ColumnRef{pos: star.Pos(), Index: b.offset + i, Name: b.columnName(i), Type: c.Type, SourceTableIdx: b.sourceIdx})
		outSchema = append(outSchema, SchemaColumn{Name: c.Name, Type: c.Type, SourceTableIdx: b.sourceIdx})
	}
	for k := 0; k < len(bset); k++ {
		b := bset[k]
		emitPulled(k)
		if b.joined != nil && !qualified && !star.OldJoinOrder() {
			for _, c := range b.joined.cols {
				column(&bset[k+c.Rel], c.Col)
			}
			k += b.joined.n - 1
			continue
		}
		if b.star != nil {
			for _, i := range b.star {
				if i >= 0 {
					column(&b, i)
					continue
				}
				e, err := b.viewColumnAt(i, ctx, 0)
				if err != nil {
					return nil, nil, err
				}
				outExpr = append(outExpr, e)
				outSchema = append(outSchema, SchemaColumn{Name: b.viewCols[-1-i].name, Type: exprType(e)})
			}
			continue
		}
		for i := range b.table.Columns {
			if qualified || !b.hidesColumn(b.table.Columns[i].Name) {
				column(&b, i)
			}
		}
	}
	emitPulled(len(bset))
	if star.OldJoinOrder() {
		oldJoinOrder(bset, outExpr, outSchema)
	}
	return outExpr, outSchema, nil
}

// targetMeta picks the output name and type for a target. The alias
// wins; otherwise we use the underlying ColumnRef's name; for function
// calls we use the function name (matching upstream behaviour); for
// TypedStringLit `type 'value'` uses the type name as the column label
// (matching PostgreSQL's FigureColname() for typed literals); otherwise
// a synthetic "?column?" matching upstream.
func targetMeta(e Expr, t parser.ResTarget) (string, catalog.Type) {
	name, typ := targetNameType(e, t)
	if _, ok := t.Expr.(*parser.FuncCall); ok && callsRoutine(t.Expr) {
		typ.Args = nil // e may be its body, which has a length
	}
	return name, typ
}

func targetNameType(e Expr, t parser.ResTarget) (string, catalog.Type) {
	if t.Alias != "" {
		return t.Alias, exprType(e)
	}
	// FigureColname names `(expr).field` by its last indirection step, the
	// field name (parse_target.c FigureColnameInternal, A_Indirection) —
	// whatever the selection resolved to (M0146-0047b).
	if fs, ok := t.Expr.(*parser.FieldSelect); ok {
		return fs.Field, exprType(e)
	}
	if _, ok := t.Expr.(*parser.ExistsExpr); ok {
		return "exists", exprType(e)
	}
	if _, ok := t.Expr.(*parser.ParamRef); ok { // whatever constant it is in a custom plan
		return "?column?", exprType(e)
	}
	if _, ok := t.Expr.(*parser.RowExpr); ok {
		return "row", exprType(e)
	}
	if c, ok := e.(*CastExpr); ok {
		if _, isRow := c.Operand.(*RowExpr); isRow {
			return cmp.Or(parser.FigureIndexColname(t.Expr), "?column?"), exprType(e)
		}
	}
	// FigureColnameInternal's CASE and COLLATE arms read the parsed
	// expression, not what it folds to: `case when true then vc end` is
	// `case` (a CASE without a strong ELSE name), `vc collate "C"` is its
	// operand's name. M0149-0001h1a41.
	_, called := t.Expr.(*parser.CastExpr) // by a user's cast
	if called {
		_, cast := e.(*CastExpr)
		_, typed := e.(*TypedStringLit)
		_, interval := e.(*IntervalLit)
		called = !cast && !typed && !interval
	}
	if called || callsRoutine(t.Expr) { // e may be its body
		return cmp.Or(parser.FigureIndexColname(t.Expr), "?column?"), exprType(e)
	}
	switch t.Expr.(type) {
	case *parser.ParamRef: // e is its value in a custom plan
		return "?column?", exprType(e)
	case *parser.CaseExpr, *parser.CollateExpr:
		if name := parser.FigureIndexColname(t.Expr); name != "" {
			return name, exprType(e)
		}
		return "?column?", exprType(e)
	}
	// A subscript has no field name, so FigureColname names it by the
	// subscripted expression: `(array[1,2])[1]` is array, `(regexp_match(s,
	// p))[1]` is regexp_match (M0149-0001h1a78).
	if _, ok := t.Expr.(*parser.ArraySubscriptExpr); ok {
		if name := parser.FigureIndexColname(t.Expr); name != "" {
			return name, exprType(e)
		}
		return "?column?", exprType(e)
	}
	// FigureColname (parse_target.c) names a bare column reference by the
	// name as WRITTEN. The resolved ref carries the column it reads, which is
	// the same name except through a pulled-up derived table
	// (derivedpullup.go, M0146-0028): `y.s_store_name1` reads the body's
	// `s_store_name`, and the output is still `s_store_name1`.
	if w, ok := t.Expr.(*parser.ColumnRef); ok && w.Column != "" && w.Column != "*" {
		if r, ok := e.(*ColumnRef); ok && r.Name != w.Column {
			return w.Column, r.Type
		}
		if r, ok := e.(*OuterColumnRef); ok && r.Name != w.Column {
			return w.Column, r.Type
		}
		// A bare column that resolved to an expression — an expression
		// output of a pulled-up derived table — is still named as
		// written. (Whole-row, ctid and tableoid references keep their
		// own arms below; they are named as written too.)
		_, isCol := e.(*ColumnRef)
		_, isOuter := e.(*OuterColumnRef)
		_, isRow := e.(*RowExpr)
		_, isCtid := e.(*CTIDExpr)
		_, isOid := e.(*TableOidExpr)
		if !isCol && !isOuter && !isRow && !isCtid && !isOid {
			return w.Column, exprType(e)
		}
	}
	if cr, ok := e.(*ColumnRef); ok {
		return cr.Name, cr.Type
	}
	// A bare correlated reference to an outer-query column (e.g. `t.a` inside
	// a LATERAL derived table `(SELECT t.a) AS sub`) resolves to an
	// OuterColumnRef rather than a local ColumnRef. PostgreSQL's
	// FigureColname() has nothing special for correlated Vars — it names the
	// target from the underlying attribute, same as any other bare column
	// reference (postgres/src/backend/parser/parse_target.c: FigureColname).
	// Without this arm, the derived table's synthetic schema column falls
	// through to "?column?" and the outer query cannot resolve `sub.a` by
	// name. M0134-0030.
	if ocr, ok := e.(*OuterColumnRef); ok {
		return ocr.Name, ocr.Type
	}
	// Whole-row variable: resolveExpr converts *parser.ColumnRef → *RowExpr.
	// Name comes from the original column reference. M0097-0020.
	if _, ok := e.(*RowExpr); ok {
		if cr, ok := t.Expr.(*parser.ColumnRef); ok {
			return cr.Column, exprType(e)
		}
	}
	if _, ok := e.(*CTIDExpr); ok {
		return "ctid", catalog.Type{Name: "tid"}
	}
	// Bare `tableoid` on a non-partitioned base relation resolves to a
	// constant TableOidExpr (resolveColumnRefAt). Preserve the system-column
	// label so `SELECT tableoid FROM t` reports the field name as `tableoid`
	// rather than `?column?` — pg_dump's getNamespaces does
	// PQfnumber(res,"tableoid") and segfaults on a -1 (column not found).
	// The cast-wrapped form (`tableoid::regclass`) is handled in the CastExpr
	// arm below. (DU-002 slice 3)
	if _, ok := e.(*TableOidExpr); ok {
		return "tableoid", catalog.Type{Name: "oid"}
	}
	// merge_action() uses the function name as the column label. M0100-0007.
	if _, ok := e.(*MergeActionExpr); ok {
		return "merge_action", catalog.Type{Name: "text"}
	}
	// MERGE old/new whole-row refs use the original alias name. M0100-0007.
	if _, ok := e.(*MergeWholeRowRef); ok {
		if cr, ok := t.Expr.(*parser.ColumnRef); ok {
			return cr.Column, catalog.Type{Name: "text"}
		}
	}
	// TypedStringLit `int2 'value'`: column name is the type name.
	// Matches PostgreSQL's FigureColname() for `type 'string'` syntax. M0097-0003.
	if tsl, ok := e.(*TypedStringLit); ok {
		if strings.EqualFold(tsl.Type, "decimal") {
			return "numeric", exprType(e)
		}
		return tsl.Type, exprType(e)
	}
	// IntervalLit `interval '1 day'` (SQL-standard `interval 'N' unit` syntax,
	// resolved from parser.IntervalLit by resolveExpr above): column name is
	// the type name "interval", same rule PostgreSQL's FigureColname()
	// applies to any T_TypeCast whose arg is a bare Const (parse_target.c:
	// FigureColnameInternal, case T_TypeCast). M0134-0035.
	if _, ok := e.(*IntervalLit); ok {
		return "interval", exprType(e)
	}
	// CastExpr `expr::type` or `CAST(expr AS type)`: use the type name as the
	// column label for literal→type casts (e.g. 0::boolean → "bool").
	// For column-ref casts (e.g. f1::int2), propagate the column's name.
	// Matches PostgreSQL's FigureColname() logic. M0097-0003.
	if cast, ok := e.(*CastExpr); ok {
		// Planning can add and drop casts and expands rows, so what was
		// written as a cast is named by the parse tree.
		if _, ok := t.Expr.(*parser.CastExpr); ok {
			return parser.OutputName(t), exprType(e)
		}
		// FigureColnameInternal's T_TypeCast keeps a strong (column or
		// function) name from its argument through any number of casts and
		// only falls back to the type name when the argument has none, so
		// `member::regrole::text` is labelled `member`. Look through the
		// whole cast chain for that base. M0149-0001h1a12.
		base := cast.Operand
		for inner, ok := base.(*CastExpr); ok; inner, ok = base.(*CastExpr) {
			base = inner.Operand
		}
		if base != cast.Operand {
			if cr, ok := base.(*ColumnRef); ok {
				innerName, _ := targetMeta(cr, t)
				return innerName, exprType(e)
			}
			if _, ok := base.(*TableOidExpr); ok {
				return "tableoid", exprType(e)
			}
			if fc, ok := base.(*FuncCall); ok && fc.Operator == "" {
				innerName, _ := targetMeta(fc, t)
				return innerName, exprType(e)
			}
		}
		if _, isCol := cast.Operand.(*ColumnRef); isCol {
			innerName, _ := targetMeta(cast.Operand, t)
			return innerName, exprType(e)
		}
		// `tableoid::regclass` from a non-partitioned base relation
		// resolves to TableOidExpr; preserve the system-column label so
		// `SELECT tableoid::regclass FROM t` reports the column name as
		// `tableoid` (matches PG `FigureColname` for system columns).
		// M0100-0005y.
		if _, isTOID := cast.Operand.(*TableOidExpr); isTOID {
			return "tableoid", exprType(e)
		}
		// For function-call casts (e.g. parse_ident(...)::name[]), propagate the
		// function name as the column label (matches PostgreSQL's FigureColname). M0097-0003.
		// An operator implemented as a call (money / bit-string operators)
		// is an OpExpr upstream and has no name, so the type label wins.
		if fc, isFuncCall := cast.Operand.(*FuncCall); isFuncCall && fc.Operator == "" {
			innerName, _ := targetMeta(cast.Operand, t)
			return innerName, exprType(e)
		}
		if cast.TargetType != "" {
			// Quoted "char" (OID 18) carries no typmod; bare CHAR always
			// does (parser-synthesised length 1) and is named bpchar.
			// Sibling of parser.figureColnameInternal's CastExpr case.
			if elem, _ := strings.CutSuffix(cast.TargetType, "[]"); elem == "char" && cast.Typmod == 0 {
				return "char", exprType(e)
			}
			// Use PostgreSQL's canonical short type names for column labels.
			label := castTargetLabel(cast.TargetType)
			return label, exprType(e)
		}
		innerName, _ := targetMeta(cast.Operand, t)
		return innerName, exprType(e)
	}
	// Function call: use function name as the implicit column label.
	// Matches PostgreSQL's FigureColname() logic for FuncCall nodes.
	if fc, ok := e.(*FuncCall); ok && fc.Operator != "" {
		// An operator implemented as a call (money arithmetic) is an OpExpr
		// upstream: FigureColname gives "?column?". M0149-0001k1.
		return "?column?", exprType(e)
	}
	if fc, ok := e.(*FuncCall); ok && fc.SQLName != "" {
		return fc.SQLName, exprType(e)
	}
	if fc, ok := e.(*FuncCall); ok && fc.Name != "" {
		// array_construct is the lowered form of ARRAY[...]; PostgreSQL
		// FigureColname returns "array" for ArrayExpr nodes. M0097-0065.
		if fc.Name == "array_construct" {
			return "array", exprType(e)
		}
		// array_subscript and array_slice are arr[idx] and arr[lower:upper]. PG's
		// FigureColnameInternal (parse_target.c T_A_Indirection) skips pure
		// subscripts/slices entirely (no field-name String in the
		// indirection list) and recurses into the base expression's own
		// name — e.g. `(array_agg(x))[1:2]` labels as "array_agg", not a
		// name derived from the slice itself. M0134-0079.
		if (fc.Name == "array_subscript" || fc.Name == "array_slice") && len(fc.Args) > 0 {
			name, _ := targetMeta(fc.Args[0], t)
			return name, exprType(e)
		}
		// PostgreSQL's FigureColnameInternal uses only the function's own
		// name (parse_target.c: strVal(llast(fc->funcname))), never any
		// schema qualifier — e.g. pg_catalog.set_config(...) labels as
		// "set_config", not "pg_catalog.set_config". M0134-0144.
		label := fc.Name
		if idx := strings.LastIndexByte(label, '.'); idx >= 0 {
			label = label[idx+1:]
		}
		return label, exprType(e)
	}
	// CASE expression: PostgreSQL's FigureColname() tries ELSE first, then
	// each WHEN result, then falls back to "case". M0097-0065.
	if ce, ok := e.(*CaseExpr); ok {
		if ce.Else != nil {
			if name, _ := targetMeta(ce.Else, t); name != "?column?" {
				return name, exprType(e)
			}
		}
		for _, w := range ce.Whens {
			if name, _ := targetMeta(w.Then, t); name != "?column?" {
				return name, exprType(e)
			}
		}
		return "case", exprType(e)
	}
	// EXTRACT expression: PostgreSQL uses "extract" as the implicit column label.
	// Matches FigureColname() for ExtractExpr nodes. M0097-0004.
	if _, ok := e.(*ExtractExpr); ok {
		return "extract", exprType(e)
	}
	// Propagate the inner query's first output column name so that
	// `(SELECT min(x) FROM t)` renders as "min" not "?column?". M0097-0035.
	if sq, ok := e.(*SubqueryExpr); ok && sq.Plan != nil {
		if sch := sq.Plan.Output(); len(sch) > 0 && sch[0].Name != "" && sch[0].Name != "?column?" {
			return sch[0].Name, sch[0].Type
		}
	}
	// ARRAY(SELECT ...) always renders as column name "array". M0097-0127.
	if _, ok := e.(*ArraySubqueryExpr); ok {
		return "array", exprType(e)
	}
	return "?column?", exprType(e)
}

// castTargetLabel maps a cast target type name to the PostgreSQL column label
// used for that type when the cast result has no explicit alias. M0097-0003.
// castTypmodZeroPrecision is CastExpr.Typmod for `time(0)` and `timestamp(0)`.
// Typmod 0 means "no modifier", and precision 0 is a real one that rounds to
// whole seconds.
const castTypmodZeroPrecision = -1

// isFractionalSecondsType reports the types whose typmod is a fractional-second
// precision.
func isFractionalSecondsType(typeName string) bool {
	switch typeName {
	case "time", "timetz", "timestamp", "timestamptz",
		"time without time zone", "time with time zone",
		"timestamp without time zone", "timestamp with time zone":
		return true
	}
	return false
}

// FractionalPrecision is the declared precision of a cast to a time or timestamp
// type, if it has one.
func (c *CastExpr) FractionalPrecision() (int64, bool) {
	if !isFractionalSecondsType(c.TargetType) {
		return 0, false
	}
	switch {
	case c.Typmod == castTypmodZeroPrecision:
		return 0, true
	case c.Typmod > 0:
		return c.Typmod, true
	}
	return 0, false
}

// EncodeCastTypmod is CastExpr.Typmod for a cast to typeName with the declared
// type arguments.
func EncodeCastTypmod(typeName string, args []int64) int64 {
	return encodeTypmod(typeName, args)
}

// encodeTypmod encodes the typmod for a cast target type.
// For numeric(P,S), returns (P<<16)|S so the executor can decode both.
// For other types, returns Typmods[0] if present (existing behaviour).
func encodeTypmod(typeName string, typmods []int64) int64 {
	typeName = strings.TrimRight(typeName, "[]")
	if len(typmods) > 0 && typmods[0] == 0 && isFractionalSecondsType(typeName) {
		return castTypmodZeroPrecision
	}
	switch typeName {
	case "numeric", "decimal":
		if len(typmods) >= 2 {
			return (typmods[0] << 16) | typmods[1]
		} else if len(typmods) == 1 {
			// numeric(p) is scale 0 (numerictypmodin): pack (p<<16)|0, the
			// layout every reader decodes. A bare p read back as the
			// scale, so 1.5::numeric(3) printed 1.500 (M0149-0001l).
			return typmods[0] << 16
		}
	default:
		if len(typmods) > 0 {
			return typmods[0]
		}
	}
	return 0
}

func castTargetLabel(t string) string {
	// Strip array brackets: PostgreSQL FigureColname uses the element type name
	// as the column label (e.g. ::rainbow[] → "rainbow"), however many
	// dimensions the cast spells (::int[][] → "int4"). M0097-enum-fix,
	// M0149-0001h1a85b.
	for strings.HasSuffix(t, "[]") {
		t = strings.TrimSpace(t[:len(t)-2])
	}
	switch t {
	case "boolean":
		return "bool"
	case "integer", "int":
		// gram.y's SystemTypeName: INT / INTEGER are int4, DECIMAL / DEC
		// numeric, CHAR / CHARACTER bpchar. M0149-0001h1a1.
		return "int4"
	case "decimal", "dec":
		return "numeric"
	case "char", "character":
		return "bpchar"
	case "bigint":
		return "int8"
	case "smallint":
		return "int2"
	case "real":
		return "float4"
	case "double precision":
		return "float8"
	}
	return t
}

// TypeofName is the name of the type for a message.
func TypeofName(t catalog.Type) string { return pgTypeofDisplayName(t) }

// pgTypeofDisplayName maps a planner type name to the display name pg_typeof returns.
// Mirrors PostgreSQL's format_type_be for common types. M0097-0035.
func pgTypeofDisplayName(t catalog.Type) string {
	// An array column keeps its element type in Name with IsArray set: its
	// type is the element's array type, which format_type_be prints as
	// `element[]`. M0149-0001h1a41.
	if t.IsArray && !strings.HasSuffix(t.Name, "[]") {
		elem := t
		elem.IsArray = false
		return pgTypeofDisplayName(elem) + "[]"
	}
	switch t.Name {
	case "int4", "int", "integer", "serial":
		return "integer"
	case "int2", "smallint", "smallserial":
		return "smallint"
	case "int8", "bigint", "bigserial":
		return "bigint"
	case "float4", "real":
		return "real"
	case "float8", "double precision", "float":
		return "double precision"
	case "bool", "boolean":
		return "boolean"
	case "text":
		return "text"
	case "varchar", "character varying":
		return "character varying"
	case "char":
		// Quoted `"char"` (pg_type OID 18) never carries a typmod; the bare
		// CHAR keyword always does (parser-synthesized length 1 if none was
		// written). See exprType's *CastExpr case. format_type_be quotes
		// OID 18's name since "char" collides with the reserved keyword.
		if len(t.Args) == 0 {
			return `"char"`
		}
		return "character"
	case "character", "bpchar":
		return "character"
	case "numeric", "decimal":
		return "numeric"
	case "timestamp", "timestamp without time zone":
		return "timestamp without time zone"
	case "timestamptz", "timestamp with time zone":
		return "timestamp with time zone"
	case "date":
		return "date"
	case "time", "time without time zone":
		return "time without time zone"
	case "timetz", "time with time zone":
		return "time with time zone"
	case "interval":
		return "interval"
	case "bytea":
		return "bytea"
	case "uuid":
		return "uuid"
	case "json":
		return "json"
	case "jsonb":
		return "jsonb"
	case "oid":
		return "oid"
	default:
		return t.Name
	}
}

// foldPgCollationFor computes the plan-time-constant result of
// pg_collation_for(arg), mirroring postgres/src/backend/utils/adt/misc.c's
// pg_collation_for: typeid via the static argument type, collid via the
// collation actually assigned to the argument. goopg has no per-expression
// collation-derivation pass (parse_collate.c's assign_expr_collations is not
// implemented — see M0122-0005 deferral ledger), so this only resolves the
// two cases goopg CAN determine precisely — an explicit `expr COLLATE name`
// and a bare untyped literal (no collation) — and otherwise falls back to
// the database default collation for collatable types. A column with an
// explicit COLLATE clause that isn't restated inline still reports "default"
// rather than its true declared collation (deferred: catalog.Column.Collation
// is dropped during planning, never reaching ColumnRef).
// Returns (result-expr, nil) on success, or (nil, *PlanError) for the
// ERRCODE_DATATYPE_MISMATCH (42804) case PG raises for non-collatable types.
func foldPgCollationFor(arg Expr, cat catalog.Catalog, ctx *resolveContext, pos int) (Expr, *PlanError) {
	// `expr COLLATE name` states its own collation unambiguously — no need to
	// approximate.
	if ce, ok := arg.(*CollateExpr); ok {
		return &StringConst{Value: catalog.QuoteCollationIdent(ce.CollationName)}, nil
	}
	// A bare column reference whose base-table column carries an explicit
	// column-level COLLATE clause (`c text COLLATE "en_US"`) reports that
	// collation, not the type's default (postgres/src/backend/utils/adt/misc.c
	// pg_collation_for reads the collation exprCollation() assigned to the Var,
	// which parse_collate.c derives from the column's attcollation). goopg has
	// no per-expression assign_expr_collations pass, so this resolves the
	// collation directly from the in-scope base-table column. Computed
	// expressions over such a column still fall through to the type default
	// below (deferred — see the M0122-0005 deferral-ledger row).
	if cr, ok := arg.(*ColumnRef); ok && ctx != nil {
		if coll := ctx.explicitColumnCollationName(cr); coll != "" {
			return &StringConst{Value: catalog.QuoteCollationIdent(coll)}, nil
		}
	}
	// A bare untyped string literal (no cast, no COLLATE) carries PostgreSQL's
	// UNKNOWNOID pseudo-type, which has no collation. PG returns NULL here
	// (verified against postgres/src/test/regress/expected/collate.out), not
	// an error — UNKNOWNOID is explicitly exempted from the type-mismatch
	// check in pg_collation_for's C implementation.
	if _, ok := arg.(*StringConst); ok {
		return &NullConst{pos: pos}, nil
	}
	baseName := exprType(arg).Name
	// A domain over a collatable base type is exactly as collatable as its
	// base type (PostgreSQL's type_is_collatable follows typbasetype).
	if cat != nil {
		if dom, ok := cat.LookupDomain(exprType(arg).Name); ok {
			baseName = dom.Base.Name
		}
	}
	// An array type is exactly as collatable as its element type
	// (type_is_collatable follows the array's typcollation, which
	// PostgreSQL derives from the element type at CREATE TYPE time).
	// Cast-expression array types carry the "[]" suffix directly in the
	// name (see castTargetLabel); real table-column arrays instead set
	// Type.IsArray with an unsuffixed element Name, which already falls
	// through the switch below unchanged.
	for strings.HasSuffix(baseName, "[]") {
		baseName = baseName[:len(baseName)-2]
	}
	switch baseName {
	case "text", "varchar", "character varying", "bpchar", "character":
		// Every collatable base type goopg models seeds pg_type.typcollation
		// as "default" (postgres/src/include/catalog/pg_type.dat).
		return &StringConst{Value: `"default"`}, nil
	case "name":
		// pg_type.dat pins name's typcollation to "C" specifically.
		return &StringConst{Value: "C"}, nil
	case "unknown", "":
		return &NullConst{pos: pos}, nil
	}
	return nil, &PlanError{Pos: pos, Code: "42804", Message: fmt.Sprintf(
		"collations are not supported by type %s", pgTypeofDisplayName(catalog.Type{Name: baseName}))}
}

// foldPgCollationForWithinGroup attempts PostgreSQL's ordered-set-aggregate
// collation merge rule (assign_ordered_set_collations, parse_collate.c:918-943,
// merge condition :926-927) on a RAW, unresolved pg_collation_for argument. It
// returns (foldedResult, true) when rawArg is a WITHIN GROUP aggregate call
// (`*parser.FuncCall` with exactly one WithinGroup sort key) and
// foldPgCollationFor can resolve that key's collation; otherwise (nil, false)
// and the caller must fall through to its own pre-S20 behaviour unchanged —
// two or more WITHIN GROUP keys deliberately do NOT merge (PG's rationale
// comment at parse_collate.c:901-916: this is what lets
// `agg(...) WITHIN GROUP (ORDER BY x COLLATE a, y COLLATE b)` avoid erroring),
// and any other shape declines rather than guessing.
//
// Shared by the aggregate-free and post-aggregate halves of this one rule —
// resolveExpr's pg_collation_for interception (:12787-ish, for queries with no
// aggregate in the target list) and resolveExprAfterAggregate's pg_collation_for
// branch (:7356-ish, for queries where percentile_disc/mode/rank's own
// WITHIN GROUP call makes it an aggregate itself, routing target-list
// resolution through the post-aggregate resolver — planner.go:4241-4247).
// These two call sites are a genuine sibling pair (this milestone's fourth:
// S11/S17/S18) and must keep agreeing on rules 1-3 here. See
// docs/design/0134-0001-p8-ordered-set-agg-collation.md ("Design" +
// "Sibling-pair analysis" — round 1 of this slice implemented only the
// resolveExpr half and found it unreachable for the acceptance query; this
// helper is the round-2 fix, factored once to keep the pair from silently
// diverging). M0134-0001 S20.
func foldPgCollationForWithinGroup(rawArg parser.Expr, cat catalog.Catalog, ctx *resolveContext, pos int) (Expr, bool) {
	inner, ok := rawArg.(*parser.FuncCall)
	if !ok || len(inner.WithinGroup) != 1 {
		return nil, false
	}
	sortArg, err := resolveExpr(inner.WithinGroup[0].Expr, ctx)
	if err != nil {
		return nil, false
	}
	result, perr := foldPgCollationFor(sortArg, cat, ctx, pos)
	if perr != nil {
		return nil, false
	}
	return result, true
}

// explicitColumnCollationName resolves the DDL-declared column-level COLLATE
// name (catalog.Column.Collation) for a resolved column reference, or "" when
// the column has no explicit collation or the reference can't be mapped to a
// base-table column in the current FROM scope. Used only by foldPgCollationFor
// — a best-effort stand-in for parse_collate.c's collation derivation that
// covers the plain-column case without a general per-expression collation pass.
func (ctx *resolveContext) explicitColumnCollationName(cr *ColumnRef) string {
	for i := range ctx.bindings {
		b := &ctx.bindings[i]
		if b.table == nil {
			continue
		}
		// Match by the self-join-safe (sourceIdx) identity when one was
		// assigned; otherwise fall back to the output-column-index range so
		// single-table queries (sourceIdx == 0) still resolve.
		identMatch := b.sourceIdx != 0 && b.sourceIdx == cr.SourceTableIdx
		rangeMatch := cr.Index >= b.offset && cr.Index < b.offset+len(b.table.Columns)
		if !identMatch && !rangeMatch {
			continue
		}
		for _, c := range b.relation().Columns {
			if c.Name == cr.Name {
				return c.Collation
			}
		}
	}
	return ""
}

// compatibleTypeRank returns a numeric rank for anycompatible type resolution.
// Higher rank wins (numeric > float8 > float4 > int8 > int4 > int2 > text).
func compatibleTypeRank(name string) int {
	switch name {
	case "numeric", "decimal":
		return 10
	case "float8", "double precision", "float":
		return 8
	case "float4", "real":
		return 7
	case "int8", "bigint":
		return 6
	case "int4", "integer", "int", "serial":
		return 5
	case "int2", "smallint", "smallserial":
		return 4
	case "text", "varchar", "character varying":
		return 2
	default:
		return 1
	}
}

// commonCompatibleType returns the common anycompatible type for a slice of expressions,
// picking the highest-ranked type. Used for polymorphic aggregate output type resolution.
func commonCompatibleType(exprs []Expr) catalog.Type {
	var best catalog.Type
	for _, e := range exprs {
		t := exprType(e)
		if t.Name == "" || t.Name == "unknown" {
			continue
		}
		if best.Name == "" || compatibleTypeRank(t.Name) > compatibleTypeRank(best.Name) {
			best = t
		}
	}
	if best.Name == "" {
		return catalog.Type{Name: "numeric"}
	}
	return best
}

// exprType returns the planner-level type tag for an expression. v0
// only knows what ColumnRef carries; everything else gets the
// "unknown" tag the executor coerces at runtime.
// sumResultType is sum()'s result type for an argument of type t (both the
// aggregate and the window sum). PG's int2_sum / int4_sum return int8
// (pg_aggregate: sum(int2), sum(int4) -> bigint), so `sum(n)` over an int4
// column or literal is bigint (M0146-0062: with int literals now int4, the
// old "the argument's own type" rule made regress with.sql's
// `CREATE TABLE sums_1_100 AS ... sum(n)` an integer column). sum(int8)
// keeps int8 here, where PG returns numeric (ledgered).
func sumResultType(t catalog.Type) catalog.Type {
	switch t.Name {
	case "", "unknown":
		return catalog.Type{Name: "int8"}
	case "int2", "smallint", "int4", "integer", "int":
		if !t.IsArray {
			return catalog.Type{Name: "int8"}
		}
	}
	return typeWithoutTypmod(t)
}

// castTypmodArgs turns a cast's encoded typmod (encodeTypmod) back into the
// declared arguments, so a cast's result column keeps its typmod as PG's
// exprTypmod reports it for a length-coercion. Types with no typmod get none.
func castTypmodArgs(typeName string, typmod int64) []int64 {
	typeName = strings.TrimRight(typeName, "[]")
	if typmod == castTypmodZeroPrecision && isFractionalSecondsType(typeName) {
		return []int64{0}
	}
	if typmod <= 0 {
		return nil
	}
	if isFractionalSecondsType(typeName) {
		return []int64{typmod}
	}
	switch typeName {
	case "numeric", "decimal":
		if typmod >= 1<<16 {
			return []int64{typmod >> 16, typmod & 0xffff}
		}
		return []int64{typmod}
	case "interval":
		// A bare precision is packed as INTERVAL_TYPMOD(p, INTERVAL_FULL_RANGE),
		// the form a declared column's Args carry.
		if typmod <= 6 {
			return []int64{0x7fff<<16 | typmod}
		}
		return []int64{typmod}
	case "varchar", "character varying", "bpchar", "character", "bit", "varbit", "bit varying":
		return []int64{typmod}
	}
	return nil
}

// typeWithoutTypmod is t as the result of an expression that has no typmod of
// its own. Bare `char(n)` is spelled "char" with Args, so without them it must
// be named bpchar or it would read as the one-byte "char" type.
func typeWithoutTypmod(t catalog.Type) catalog.Type {
	if len(t.Args) == 0 {
		return t
	}
	if strings.EqualFold(t.Name, "char") {
		t.Name = "bpchar"
	}
	t.Args = nil
	return t
}

// minMaxType: the reg* types have no min and max of their own, they use those of oid.
func minMaxType(arg catalog.Type) catalog.Type {
	switch t := arg.Name; {
	case arg.IsArray, !strings.HasPrefix(t, "reg"):
	case catalog.TypeNameToOID(t) != catalog.OIDText:
		return catalog.Type{Name: "oid"}
	}
	return typeWithoutTypmod(arg)
}

// typeWithCommonTypmod keeps t's typmod only when every expression has the same
// one, as exprTypmod does for CASE, COALESCE and GREATEST / LEAST.
func typeWithCommonTypmod(t catalog.Type, exprs []Expr) catalog.Type {
	for _, e := range exprs {
		if !slices.Equal(exprType(e).Args, t.Args) {
			return typeWithoutTypmod(t)
		}
	}
	return t
}

func isTimestampResultName(name string) bool {
	return strings.EqualFold(name, "timestamp") || strings.EqualFold(name, "timestamptz")
}

// ExprType is the SQL type of a planned expression, for executor functions whose
// behaviour depends on the argument type PG resolved.
func ExprType(e Expr) catalog.Type { return exprType(e) }

func exprType(e Expr) catalog.Type {
	switch x := e.(type) {
	case *CaseTestExpr:
		return x.Type
	case *ColumnRef:
		return x.Type
	case *ParamRef:
		// A routine whose polymorphic types nobody resolved has parameters of
		// type anyelement and the like.
		if x.Type.Name != "" && !strings.HasPrefix(x.Type.Name, "any") {
			return x.Type
		}
		return catalog.Type{Name: "unknown"}
	case *OuterColumnRef:
		// A correlated reference has its column's type (M0146-0062): it
		// fell to "unknown", so `(SELECT pg_typeof(v.x))` printed unknown
		// where PG prints integer, and arithmetic on it lost its int4
		// overflow check.
		if x.Type.Name != "" {
			return x.Type
		}
		return catalog.Type{Name: "unknown"}
	case *ExecParamRef:
		if x.Type.Name != "" {
			return x.Type
		}
		return catalog.Type{Name: "unknown"}
	case *NumericConst:
		return catalog.Type{Name: "numeric"}
	case *IntegerConst:
		// M0146-0062: PG's make_const (parse_node.c) types an integer
		// literal that fits in 32 bits as int4, anything wider as int8 —
		// the rule ExprResultType already follows. int8 here made `int4 +
		// literal` an int8 operation, so int4 overflow never raised
		// `integer out of range` and pg_typeof(9998) said bigint.
		if !IntegerConstIsInt8(x) {
			return catalog.Type{Name: "int4"}
		}
		return catalog.Type{Name: "int8"}
	case *TableOidExpr:
		return catalog.Type{Name: "oid"}
	case *CTIDExpr:
		return catalog.Type{Name: "tid"}
	case *StringConst:
		if x.BitString {
			return catalog.Type{Name: "bit"} // B'...' / X'...', M0149-0001h1a1
		}
		return catalog.Type{Name: "text"}
	case *BooleanConst:
		return catalog.Type{Name: "bool"}
	case *NullConst:
		if x.Type.Name != "" {
			return x.Type
		}
		return catalog.Type{Name: "unknown"}
	case *RowExpr:
		if x.RowTypeName != "" {
			return catalog.Type{Name: x.RowTypeName, RowTypeOID: x.RowTypeOID}
		}
		return catalog.Type{Name: "record"} // PG: ROW(...) is an anonymous record (M0146-0053)
	case *MergeActionExpr:
		return catalog.Type{Name: "text"}
	case *MergeWholeRowRef:
		return catalog.Type{Name: "text"} // composite displayed as text
	case *ReturningExpr:
		return exprType(x.Arg)
	case *IntervalLit:
		return x.resultType()
	case *TypedStringLit:
		// Typed string literals carry their explicit type (e.g. int2 '2').
		// Return it so downstream type inference (BinaryOp etc.) can use it.
		// M0097-0003.
		return catalog.Type{Name: x.Type}
	case *CastExpr:
		// CastExpr carries the declared target type. M0097-0003.
		if x.TargetType != "" {
			t := catalog.Type{Name: x.TargetType}
			// "char" is ambiguous: PostgreSQL's grammar maps the bare CHAR
			// keyword to bpchar with an implicit length, but the quoted
			// identifier "char" names a distinct type (pg_type OID 18, a
			// 1-byte internal type) that never carries a typmod. The parser
			// (select.go's synthesizeBareCharTypmod) synthesizes Typmod=1 for
			// the bare form and leaves it 0 for the quoted form, so Typmod's
			// presence is the signal for disambiguating downstream (wire
			// TypeOID in typeOIDFor, pg_typeof's pgTypeofDisplayName).
			if x.TargetType == "char" && x.Typmod > 0 {
				t.Args = []int64{x.Typmod}
			} else {
				t.Args = castTypmodArgs(x.TargetType, x.Typmod)
			}
			return t
		}
		return exprType(x.Operand)
	case *BinaryOp:
		// Arithmetic on numeric promotes to numeric. Comparison /
		// boolean ops return bool. String concat returns text. The
		// rule mirrors the executor's actual behaviour so the wire
		// layer advertises a TypeOID consistent with the formatted
		// cell text — without this, sum(numeric * numeric) lands as
		// int8 and libpq's Go driver fails ParseInt on `20667.0000`.
		switch x.Op {
		case parser.OpPow:
			// PG has no int^int operator: both operands implicitly cast to
			// float8 and the resolution lands on dpow (float.c). M0134-0019b.
			if NumericMath("power", []Expr{x.Left, x.Right}) {
				return catalog.Type{Name: "numeric"}
			}
			return catalog.Type{Name: "float8"}
		case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
			lt := exprType(x.Left)
			rt := exprType(x.Right)
			// Float types dominate: float8 > float4 > numeric > int*. M0097-0003.
			isFloat := func(n string) bool {
				s := n
				return s == "float8" || s == "double precision" || s == "double" ||
					s == "float4" || s == "real" || s == "float"
			}
			// pg_lsn arithmetic: pg_lsn - pg_lsn → int8; pg_lsn +/- numeric → pg_lsn. M0097-pg_lsn.
			isPgLSN := func(n string) bool { return strings.EqualFold(n, "pg_lsn") }
			if isPgLSN(lt.Name) && isPgLSN(rt.Name) && x.Op == parser.OpSub {
				return catalog.Type{Name: "int8"}
			}
			if isPgLSN(lt.Name) && (x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return catalog.Type{Name: "pg_lsn"}
			}
			if isPgLSN(rt.Name) && x.Op == parser.OpAdd {
				return catalog.Type{Name: "pg_lsn"}
			}
			// interval * numeric/int/float and interval / numeric/int/float →
			// interval (interval_mul / interval_div, timestamp.c). Must run
			// before the numeric-dominance check below, which would otherwise
			// misreport the wire TypeOID as numeric (right-aligning the
			// interval text in psql instead of left-aligning it). M0134-0035.
			if lt.Name == "interval" && rt.Name == "interval" &&
				(x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return catalog.Type{Name: "interval"}
			}
			// timestamp - timestamp and timestamptz - timestamptz (timestamp_mi).
			if x.Op == parser.OpSub && lt.Name != "" && !lt.IsArray && !rt.IsArray &&
				commonTypeCanonical(lt.Name) == commonTypeCanonical(rt.Name) &&
				(commonTypeCanonical(lt.Name) == "timestamp" || commonTypeCanonical(lt.Name) == "timestamptz") {
				return catalog.Type{Name: "interval"}
			}
			if lt.Name == "interval" && (x.Op == parser.OpMul || x.Op == parser.OpDiv) {
				return catalog.Type{Name: "interval"}
			}
			// date ± integer → date (date_pli / date_mii), integer + date →
			// date (integer_pl_date), date - date → int4 (date_mi). Twin of
			// the analyzer's arithmetic arm; without it the result column
			// was advertised as "unknown" and printed as a timestamp.
			// M0146-0040.
			if isDateTypeName(lt.Name) && isIntegerLikeType(rt.Name) && (x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return catalog.Type{Name: "date"}
			}
			if isIntegerLikeType(lt.Name) && isDateTypeName(rt.Name) && x.Op == parser.OpAdd {
				return catalog.Type{Name: "date"}
			}
			if isDateTypeName(lt.Name) && isDateTypeName(rt.Name) && x.Op == parser.OpSub {
				return catalog.Type{Name: "int4"}
			}
			// timestamp[tz] ± interval / interval + timestamp[tz] keep the
			// timestamp type (timestamp_pl_interval, timestamptz_pl_interval).
			if isTimestampResultName(lt.Name) && rt.Name == "interval" && (x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return catalog.Type{Name: lt.Name}
			}
			if lt.Name == "interval" && isTimestampResultName(rt.Name) && x.Op == parser.OpAdd {
				return catalog.Type{Name: rt.Name}
			}
			// date ± interval / interval + date → timestamp
			// (date_pl_interval / date_mi_interval / interval_pl_date),
			// the analyzer arm's twin.
			if isDateTypeName(lt.Name) && rt.Name == "interval" && (x.Op == parser.OpAdd || x.Op == parser.OpSub) {
				return catalog.Type{Name: "timestamp"}
			}
			if lt.Name == "interval" && isDateTypeName(rt.Name) && x.Op == parser.OpAdd {
				return catalog.Type{Name: "timestamp"}
			}
			if isFloat(lt.Name) || isFloat(rt.Name) {
				// Wider float type wins.
				if lt.Name == "float8" || lt.Name == "double precision" || lt.Name == "double" ||
					rt.Name == "float8" || rt.Name == "double precision" || rt.Name == "double" {
					return catalog.Type{Name: "float8"}
				}
				return catalog.Type{Name: "float4"}
			}
			if isNumericTypeName(lt.Name) || isNumericTypeName(rt.Name) {
				return catalog.Type{Name: "numeric"}
			}
			if (lt.Name == "int8" || lt.Name == "bigint") && (rt.Name == "int8" || rt.Name == "bigint") {
				return catalog.Type{Name: "int8"}
			}
			if isIntegerLikeType(lt.Name) && isIntegerLikeType(rt.Name) {
				// int2/int4 arithmetic: follow PostgreSQL promotion rules.
				// int2 op int2 → int2, int4 op int4 → int4, int2 op int4 → int4.
				return promoteIntType(lt.Name, rt.Name)
			}
			return catalog.Type{Name: "unknown"}
		case parser.OpConcat:
			lt := exprType(x.Left)
			rt := exprType(x.Right)
			// Array operands: `||` over arrays is array_cat / array_append /
			// array_prepend and the result keeps the array side's type, so the
			// wire layer advertises a text[] TypeOID (psql \d+ reloptions).
			// Twin of analyzer analyzeExpr's OpConcat arm — both must detect
			// arrays the same way and return the same result type. M0134-0002 C1.
			if lt.IsArray || strings.HasSuffix(lt.Name, "[]") {
				return lt
			}
			if rt.IsArray || strings.HasSuffix(rt.Name, "[]") {
				return rt
			}
			// byteacat: bytea || bytea is bytea. The executor's OpConcat arm
			// returns a KindBytes datum for that shape, so advertising text
			// here would make the wire layer print the raw payload instead of
			// the `\x…` hex form. M0125-0021.
			if lt.Name == "bytea" || rt.Name == "bytea" {
				return catalog.Type{Name: "bytea"}
			}
			if lt.Name == "tsvector" && !typedText(x.Right) || rt.Name == "tsvector" && !typedText(x.Left) {
				return catalog.Type{Name: "tsvector"}
			}
			return catalog.Type{Name: "text"}
		case parser.OpAnd, parser.OpOr, parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe, parser.OpLike, parser.OpNotLike,
			parser.OpILike, parser.OpNotILike, parser.OpRegexMatch, parser.OpRegexIMatch, parser.OpRegexNoMatch, parser.OpRegexINoMatch,
			parser.OpContains, parser.OpContainedBy, parser.OpOverLeft, parser.OpOverRight, parser.OpAdjacent:
			// Pattern, containment and position operators are boolean for
			// every operand type (pg_operator oprresult = bool).
			return catalog.Type{Name: "bool"}
		case parser.OpOverlap:
			// && is boolean overlap except tsquery && tsquery, which builds a
			// tsquery (tsquery_and).
			if exprType(x.Left).Name == "tsquery" {
				return catalog.Type{Name: "tsquery"}
			}
			return catalog.Type{Name: "bool"}
		case parser.OpBitAnd, parser.OpBitOr, parser.OpBitXor:
			// Bitwise ops return the promoted integer type of both operands.
			lt := exprType(x.Left)
			rt := exprType(x.Right)
			if lt.Name == "int8" || lt.Name == "bigint" || rt.Name == "int8" || rt.Name == "bigint" {
				return catalog.Type{Name: "int8"}
			}
			if isIntegerLikeType(lt.Name) {
				return lt
			}
			return catalog.Type{Name: "int8"}
		case parser.OpBitShiftLeft, parser.OpBitShiftRight:
			// Shift ops return the type of the left operand.
			return exprType(x.Left)
		}
		return catalog.Type{Name: "unknown"}
	case *UnaryOp:
		if x.Op == parser.OpNot {
			return catalog.Type{Name: "bool"}
		}
		return typeWithoutTypmod(exprType(x.Operand))
	case *CaseExpr:
		// All Whens unify to a single result type during analysis;
		// take the first branch's type as the representative.
		if len(x.Whens) > 0 {
			t := exprType(x.Whens[0].Then)
			if x.PlaceHolder {
				return t
			}
			if t.Name != "unknown" && t.Name != "" {
				results := make([]Expr, 0, len(x.Whens)+1)
				for _, w := range x.Whens {
					results = append(results, w.Then)
				}
				if x.Else == nil {
					// The implicit ELSE NULL has no typmod.
					return typeWithoutTypmod(t)
				}
				return typeWithCommonTypmod(t, append(results, x.Else))
			}
		}
		if x.Else != nil {
			return exprType(x.Else)
		}
		return catalog.Type{Name: "unknown"}
	case *ExtractExpr:
		return catalog.Type{Name: "numeric"}
	case *InExpr, *ExistsExpr, *IsNullExpr, *IsBoolExpr, *IsDistinctFromExpr:
		// IN / ANY / ALL, EXISTS, IS [NOT] NULL, IS [NOT] TRUE/FALSE/UNKNOWN
		// and IS [NOT] DISTINCT FROM are boolean predicates (ScalarArrayOpExpr,
		// SubLink, NullTest, BooleanTest, DistinctExpr all have type bool in
		// nodeFuncs.c exprType). Without these arms the column was advertised
		// as text. ExprResultType has the same arm.
		return catalog.Type{Name: "bool"}
	case *FuncCall:
		// Aggregates carry their own Type field (set by
		// buildAggregateCall) on the AggregateCall path, but free
		// FuncCalls reach here with no type carried. Match the
		// known-typed builtins; everything else stays unknown.
		// If ReturnType was populated at plan time (e.g. for user-defined
		// functions), use it directly so psql receives the correct OID.
		// A subscript or slice is typed from its container instead: the
		// ReturnType string carries neither the typmod nor the array flag,
		// so `f[1]` of a varchar(3)[] lost the (3) and the slice `f[1:1]`
		// typed as its element (SubscriptingRef: refrestype is the element
		// for a fetch and the container for a slice, reftypmod the
		// container's typmod). M0149-0001h1a41.
		if x.Math != nil {
			return catalog.Type{Name: x.Math.Result}
		}
		if x.ResultType != "" {
			return catalog.Type{Name: x.ResultType}
		}
		if x.ReturnType != "" && x.Name != "array_subscript" && x.Name != "array_slice" {
			return catalog.Type{Name: x.ReturnType}
		}
		// A pg_catalog-qualified call names the same builtin (the executor
		// strips the qualifier too); without this every
		// `pg_catalog.f(...)` typed as the text fallback below.
		switch strings.TrimPrefix(strings.ToLower(x.Name), "pg_catalog.") {
		case "cash_pl", "cash_mi", "cashlarger", "cashsmaller",
			"cash_mul_flt8", "cash_mul_flt4", "cash_mul_int8", "cash_mul_int4", "cash_mul_int2",
			"flt8_mul_cash", "flt4_mul_cash", "int8_mul_cash", "int4_mul_cash", "int2_mul_cash",
			"cash_div_flt8", "cash_div_flt4", "cash_div_int8", "cash_div_int4", "cash_div_int2":
			// pg_proc prorettype money (cash.c builtins). M0149-0001k1.
			return catalog.Type{Name: "money"}
		case "cash_div_cash":
			return catalog.Type{Name: "float8"}
		case "bitand", "bitor", "bitxor", "bitnot", "bitshiftleft", "bitshiftright":
			return catalog.Type{Name: "bit"} // varbit.c, M0149-0001h1a1
		case "bitcat":
			return catalog.Type{Name: "varbit"}
		case "bitoctetlength", "bitlength", "bitgetbit":
			return catalog.Type{Name: "int4"}
		case "bit_bit_count":
			return catalog.Type{Name: "int8"}
		case "bitsetbit":
			return catalog.Type{Name: "bit"}
		case "has_database_privilege", "has_table_privilege", "has_schema_privilege",
			"has_column_privilege", "has_any_column_privilege", "has_sequence_privilege",
			"has_function_privilege", "has_type_privilege", "has_largeobject_privilege",
			"has_foreign_data_wrapper_privilege", "has_server_privilege":
			return catalog.Type{Name: "bool"} // M0149-0001h / h1 / h1a
		case "is_normalized":
			return catalog.Type{Name: "bool"} // IS [NOT] NORMALIZED (varlena.c unicode_is_normalized)
		case "normalize":
			return catalog.Type{Name: "text"}
		case "bitcmp", "bpcharcmp", "btarraycmp", "btboolcmp", "btcharcmp", "btfloat48cmp", "btfloat4cmp", "btfloat84cmp", "btfloat8cmp",
			"btint24cmp", "btint28cmp", "btint2cmp", "btint42cmp", "btint48cmp", "btint4cmp", "btint82cmp", "btint84cmp", "btint8cmp",
			"btnamecmp", "btoidcmp", "bttextcmp", "bttext_pattern_cmp", "byteacmp", "cash_cmp", "date_cmp", "enum_cmp", "interval_cmp",
			"macaddr8_cmp", "macaddr_cmp", "network_cmp", "numeric_cmp", "pg_lsn_cmp", "time_cmp", "timestamp_cmp", "timestamptz_cmp",
			"timetz_cmp", "uuid_cmp", "varbitcmp", "xid8cmp", "btrecordcmp", "btrecordimagecmp":
			return catalog.Type{Name: "int4"}
		case "to_regtypemod":
			return catalog.Type{Name: "int4"} // M0149-0001h1a13
		case "pg_get_replica_identity_index":
			return catalog.Type{Name: "regclass"} // M0149-0041c
		case "regproc", "regprocedure", "regclass", "regtype", "regnamespace", "regrole", "regcollation", "regoper", "regoperator", "regconfig", "regdictionary":
			// a one-argument call named after a type is that cast
			return catalog.Type{Name: strings.TrimPrefix(strings.ToLower(x.Name), "pg_catalog.")}
		case "to_regclass", "to_regtype", "to_regrole", "to_regcollation", "to_regproc", "to_regprocedure", "to_regnamespace", "to_regoper", "to_regoperator":
			return catalog.Type{Name: strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(x.Name), "pg_catalog."), "to_")} // M0149-0001h1a12
		case "lo_create", "lo_creat", "lo_from_bytea", "lo_import":
			return catalog.Type{Name: "oid"} // M0149-0001h1a
		case "lo_unlink", "lo_open", "lo_close", "lowrite", "lo_lseek", "lo_tell",
			"lo_truncate", "lo_truncate64", "lo_export":
			return catalog.Type{Name: "int4"}
		case "lo_lseek64", "lo_tell64":
			return catalog.Type{Name: "int8"}
		case "loread", "lo_get":
			return catalog.Type{Name: "bytea"}
		case "lo_put":
			return catalog.Type{Name: "void"}
		case "row":
			// `row(a, b)` reaches the planner as a call named row; PG's
			// RowExpr is an anonymous record (M0146-0053) — a VALUES column
			// of them is record, not the all-unknown fallback text.
			return catalog.Type{Name: "record"}
		// pg_typeof(expr) declares SQL return type regtype, whose wire/
		// binary representation is the type's OID (executor/expr.go's
		// "pg_typeof" case now returns a KindInt OID Datum, not display
		// text) — advertise the real TypeOID so a further `::oid` cast is a
		// binary-compatible reinterpretation, and dispatch.go's
		// typeOIDFor/appendTypedCellText render the OID back to the display
		// name for a plain `SELECT pg_typeof(...)`. M0122-0005 pg_typeof()::oid
		// follow-up.
		case "pg_typeof":
			return catalog.Type{Name: "regtype"}
		// The six built-in range constructors (range_constructor2 /
		// range_constructor3, rangetypes.c) each return their OWN range type —
		// pg_proc.dat gives int4range prorettype int4range, and so on. Without
		// this arm `pg_typeof(int4range(1,4))` answered `unknown`. M0134-0173.
		case "int4range", "int8range", "numrange", "daterange", "tsrange", "tstzrange":
			if len(x.Args) == 2 || len(x.Args) == 3 {
				return catalog.Type{Name: x.Name}
			}
		// Type-cast functions: single-arg calls like float8(expr) act as explicit casts.
		// Return the target type so downstream type inference (BinaryOp, wire) is correct.
		case "float8", "double precision", "double", "float":
			if len(x.Args) == 1 {
				return catalog.Type{Name: "float8"}
			}
		case "float4", "real":
			if len(x.Args) == 1 {
				return catalog.Type{Name: "float4"}
			}
		case "date":
			// date(timestamptz | timestamp | date) → date (pg_proc 1178/2029).
			// M0149-0001h1a75.
			if len(x.Args) == 1 {
				return catalog.Type{Name: "date"}
			}
		case "count":
			return catalog.Type{Name: "int8"}
		case "current_timestamp", "now", "transaction_timestamp", "statement_timestamp":
			// pg_proc: all four return timestamptz. Typing them timestamp sent
			// the instant as a UTC wall clock and made AT TIME ZONE rotate the
			// wrong way. M0149-0001h1a75.
			return catalog.Type{Name: "timestamptz"}
		case "scale", "min_scale":
			return catalog.Type{Name: "int4"}
		case "trim_scale":
			return catalog.Type{Name: "numeric"}
		case "current_time":
			return catalog.Type{Name: "timetz"}
		case "localtime":
			return catalog.Type{Name: "time"}
		case "current_date", "to_date":
			return catalog.Type{Name: "date"}
		case "to_timestamp":
			return catalog.Type{Name: "timestamptz"}
		case "substr", "substring":
			// bytea_substr returns bytea; text_substring returns text. The
			// executor keys off the argument's Kind, so the advertised type
			// must key off the argument's type or the wire layer prints a
			// bytea slice as raw bytes. M0125-0021.
			if len(x.Args) > 0 && exprType(x.Args[0]).Name == "bytea" {
				return catalog.Type{Name: "bytea"}
			}
			return catalog.Type{Name: "text"}
		case "overlay":
			// text_overlay/bytea_overlay (varlena.c): same argument-typed
			// dispatch as substr/substring above. M0134-0070.
			if len(x.Args) > 0 && exprType(x.Args[0]).Name == "bytea" {
				return catalog.Type{Name: "bytea"}
			}
			return catalog.Type{Name: "text"}
		case "btrim", "ltrim", "rtrim":
			// byteatrim/bytealtrim/byteartrim (oracle_compat.c) vs the text
			// overloads: same argument-typed dispatch as substr/substring and
			// overlay above — the executor keys off the first argument's
			// Kind, so the advertised type must match or the wire layer
			// renders a raw (unescaped) byte slice instead of `\x…`/escape
			// form and truncates at an embedded 0x00. M0134-0070.
			if len(x.Args) > 0 && exprType(x.Args[0]).Name == "bytea" {
				return catalog.Type{Name: "bytea"}
			}
			return catalog.Type{Name: "text"}
		case "reverse":
			// bytea_reverse vs text_reverse (varlena.c): same argument-typed
			// dispatch as substr/overlay/btrim above — the executor keys off
			// the argument's Kind, so the advertised type must match or the
			// wire layer renders the byte-reversed bytea as raw UTF-8 text
			// instead of `\x…`/escape form. M0134-0070.
			if len(x.Args) > 0 && exprType(x.Args[0]).Name == "bytea" {
				return catalog.Type{Name: "bytea"}
			}
			return catalog.Type{Name: "text"}
		case "to_hex":
			// to_hex(int) -> text (varlena.c to_hex32/to_hex64). M0134-0070.
			return catalog.Type{Name: "text"}
		case "decode":
			// decode(text, format) -> bytea (encode.c). Untyped before
			// M0125-0021, so `SELECT decode('aabb','hex')` reached the wire as
			// "unknown" and printed the two raw bytes instead of `\xaabb`.
			return catalog.Type{Name: "bytea"}
		case "encode":
			return catalog.Type{Name: "text"}
		case "set_byte", "set_bit":
			// byteaSetByte/byteaSetBit (varlena.c) -> bytea. Untyped falls
			// through to appendTypedCellText's default AppendValueText,
			// which prints KindBytes raw instead of `\x…`/escape form (same
			// M0125-0021 class of bug as decode above). M0134-0070.
			return catalog.Type{Name: "bytea"}
		case "sha224", "sha256", "sha384", "sha512":
			// sha{224,256,384,512}(bytea) -> bytea (cryptohashfuncs.c, all four
			// PG_RETURN_BYTEA_P). Untyped falls through to appendTypedCellText's
			// default AppendValueText, which prints KindBytes raw instead of
			// `\x…`/escape form (same M0125-0021 class of bug as decode above).
			// The builtin pg_proc seed does not feed ReturnType, so this is the
			// only stamp of the wire TypeOID. M0134-0070.
			return catalog.Type{Name: "bytea"}
		case "get_byte", "get_bit":
			// byteaGetByte/byteaGetBit (varlena.c) -> int4. M0134-0070.
			return catalog.Type{Name: "int4"}
		case "ascii":
			// ascii(text) -> int4 (pg_proc.dat:3610, varlena.c ascii). M0134-0070.
			return catalog.Type{Name: "int4"}
		case "pg_trigger_depth":
			// pg_trigger_depth() -> int4 (pg_proc.dat oid 3163). M0146-0080.
			return catalog.Type{Name: "int4"}
		case "pg_create_restore_point":
			// pg_create_restore_point(text) -> pg_lsn (pg_proc.dat oid 3098). M0149-0023a.
			return catalog.Type{Name: "pg_lsn"}
		case "pg_current_wal_lsn", "pg_current_wal_insert_lsn", "pg_current_wal_flush_lsn":
			// xlogfuncs.c; pg_proc.dat oids 2849/2852/3330: prorettype pg_lsn.
			// M0122-0009 S7.
			return catalog.Type{Name: "pg_lsn"}
		case "pg_replication_origin_progress":
			// origin.c; pg_proc.dat oid 6013: prorettype pg_lsn. M0095-0004b6.
			return catalog.Type{Name: "pg_lsn"}
		case "pg_replication_origin_oid":
			// origin.c; pg_proc.dat oid 6005: prorettype oid. M0095-0004b6.
			return catalog.Type{Name: "oid"}
		case "pg_current_snapshot":
			// xid8funcs.c; pg_proc.dat oid 5061: prorettype pg_snapshot. M0149-0039.
			return catalog.Type{Name: "pg_snapshot"}
		case "pg_snapshot_xmin", "pg_snapshot_xmax":
			// pg_proc.dat oids 5062/5063: prorettype xid8. M0149-0039.
			return catalog.Type{Name: "xid8"}
		case "pg_log_standby_snapshot":
			// xlogfuncs.c; pg_proc.dat oid 6305: prorettype pg_lsn. M0149-0039.
			return catalog.Type{Name: "pg_lsn"}
		case "pg_sequence_last_value":
			// pg_sequence_last_value(regclass) -> int8 (pg_proc.dat oid 4032). M0149-0077.
			return catalog.Type{Name: "int8"}
		case "pg_walfile_name":
			// pg_walfile_name(pg_lsn) -> text (pg_proc.dat oid 2851). M0149-0017.
			return catalog.Type{Name: "text"}
		case "array_cat", "array_append", "array_prepend", "array_remove", "array_replace", "array_larger",
			"array_smaller", "trim_array", "array_sample", "array_shuffle", "array_reverse", "array_sort", "array_fill":
			return arrayFuncType(x)
		case "get_current_ts_config":
			return catalog.Type{Name: "regconfig"}
		case "to_tsvector", "strip", "setweight", "array_to_tsvector", "tsvector_concat", "ts_delete", "ts_filter":
			return catalog.Type{Name: "tsvector"}
		case "to_tsquery", "plainto_tsquery", "phraseto_tsquery", "websearch_to_tsquery",
			"tsquery_and", "tsquery_or", "tsquery_not", "tsquery_phrase":
			return catalog.Type{Name: "tsquery"}
		case "numnode", "tsquery_cmp", "tsvector_cmp":
			return catalog.Type{Name: "int4"}
		case "tsvector_to_array":
			return catalog.Type{Name: "text[]"}
		case "tsq_mcontains", "tsq_mcontained", "ts_match_vq", "ts_match_qv", "ts_match_tq", "ts_match_tt",
			"tsquery_lt", "tsquery_le", "tsquery_eq", "tsquery_ne", "tsquery_ge", "tsquery_gt",
			"tsvector_lt", "tsvector_le", "tsvector_eq", "tsvector_ne", "tsvector_ge", "tsvector_gt":
			return catalog.Type{Name: "bool"}
		case "array_position":
			// array_position(anycompatiblearray, anycompatible [, int4]) -> int4
			// (pg_proc.dat oids 3277/3278). M0095-0004i3.
			return catalog.Type{Name: "int4"}
		case "array_positions":
			// array_positions(anycompatiblearray, anycompatible) -> int4[]
			// (pg_proc.dat oid 3279). M0095-0004i3.
			return catalog.Type{Name: "int4[]"}
		case "pg_current_logfile":
			// pg_current_logfile([text]) -> text (pg_proc.dat oids 3800/3801).
			// M0095-0004h4.
			return catalog.Type{Name: "text"}
		case "pg_wal_lsn_diff":
			// pg_wal_lsn_diff(pg_lsn, pg_lsn) -> numeric (pg_proc.dat oid 3165). M0149-0019a.
			return catalog.Type{Name: "numeric"}
		case "crc32", "crc32c", "bit_count":
			// crc32/crc32c(bytea) -> int8 (pg_proc.dat:7954/7957); bit_count(bytea|bit)
			// -> int8 (pg_proc.dat:1534/4201). Untyped these fall through to TypeOID 25,
			// so psql's column_type_alignment left-aligns the numeric column (print.c).
			// M0134-0070.
			return catalog.Type{Name: "int8"}
		case "date_part":
			return catalog.Type{Name: "float8"}
		case "date_trunc":
			// pg_proc: date_trunc(text, timestamp) → timestamp, (text, interval)
			// → interval, and (text, timestamptz [, text]) → timestamptz, which a
			// date or an untyped literal resolves to. M0149-0001h1a75.
			if len(x.Args) == 2 {
				switch exprType(x.Args[1]).Name {
				case "timestamp", "timestamp without time zone":
					return catalog.Type{Name: "timestamp"}
				case "interval":
					return catalog.Type{Name: "interval"}
				}
			}
			return catalog.Type{Name: "timestamptz"}
		case "make_timestamp":
			return catalog.Type{Name: "timestamp"}
		case "make_timestamptz":
			return catalog.Type{Name: "timestamptz"}
		case "mod":
			// M0146-0044: pg_proc's mod overloads — int2, int4, int8 and
			// numeric — resolved as func_select_candidate does: a numeric
			// argument wins, then the widest integer.
			return modResultType(x.Args)
		case "abs":
			// pg_proc: abs(int2 / int4 / int8 / float4 / float8 / numeric)
			// returns its argument's type. M0149-0001h1a41.
			return absResultType(x.Args)
		case "gcd", "lcm":
			// gcd / lcm (int4, int8, numeric): func_select_candidate as for
			// mod, with no int2 overload. M0149-0001h1a41.
			if t := modResultType(x.Args); t.Name != "int2" {
				return t
			}
			return catalog.Type{Name: "int4"}
		case "div":
			// div(numeric, numeric) is the only overload. M0149-0001h1a41.
			return catalog.Type{Name: "numeric"}
		case "current_user", "session_user", "user", "current_role", "current_schema",
			"current_catalog", "current_database", "getpgusername":
			// pg_proc prorettype name (19). M0149-0001h1a41.
			if len(x.Args) == 0 {
				return catalog.Type{Name: "name"}
			}
		case "char_length", "character_length", "length", "octet_length",
			"bit_length", "array_length", "array_upper", "array_lower",
			"array_ndims", "cardinality", "strpos", "position":
			// String/array length functions return int4. M0097-0003.
			return catalog.Type{Name: "int4"}
		case "regexp_instr", "regexp_count":
			// pg_proc.dat oids 6254-6262: both prorettype int4. M0134-0070.
			return catalog.Type{Name: "int4"}
		case "regexp_like":
			// pg_proc.dat oids 6263-6264: prorettype bool. M0134-0070.
			return catalog.Type{Name: "bool"}
		case "regexp_substr":
			// pg_proc.dat oids 6265-6269: prorettype text. M0134-0070.
			return catalog.Type{Name: "text"}
		case "regexp_replace":
			// pg_proc.dat oids 2284/2285/6251/6252/6253: prorettype text in
			// all 5 overloads (3/4/5/6-arg). M0134-0070 Round F.
			return catalog.Type{Name: "text"}
		case "array_agg":
			// array_agg(expr) returns the element type with [] suffix. M0097-0035.
			if len(x.Args) > 0 {
				et := exprType(x.Args[0])
				if strings.HasSuffix(et.Name, "[]") {
					// array_agg(anyarray): the input's array type. M0146-0033.
					return et
				}
				if et.Name != "" && et.Name != "unknown" {
					return catalog.Type{Name: arrayNameOf(et)}
				}
			}
			return catalog.Type{Name: "text[]"}
		case "string_to_table":
			// text_to_table returns setof text.
			return catalog.Type{Name: "text"}
		case "string_to_array", "regexp_split_to_array":
			// text_to_array / text_to_array_null (pg_proc 394, 376) and
			// regexp_split_to_array return text[].
			return catalog.Type{Name: "text[]"}
		case "array_construct":
			// ARRAY[e1,...] constructor: return element type with [] suffix.
			// Elements that are arrays themselves (ARRAY[[1,2],[3,4]],
			// ARRAY[ARRAY[1]], ARRAY[int[] column]) build a multidimensional
			// array of the SAME array type: PG arrays carry no dimension
			// count in their type (transformArrayExpr's multidims case).
			// M0149-0001h1a41.
			if len(x.Args) > 0 {
				et := exprType(typedElement(x.Args))
				if et.IsArray || strings.HasSuffix(et.Name, "[]") {
					return et
				}
				if et.Name != "" {
					// The element typmod survives when every element has it
					// (transformArrayExpr: exprTypmod of an ArrayExpr is
					// the elements' common typmod). M0149-0001h1a41.
					et = typeWithCommonTypmod(et, x.Args)
					return catalog.Type{Name: et.Name + "[]", Args: et.Args}
				}
			}
			return catalog.Type{Name: "text[]"}
		case "array_slice":
			if len(x.Args) > 0 {
				if t := exprType(x.Args[0]); t.Name != "" && t.Name != "unknown" {
					return t
				}
			}
			if x.ReturnType != "" {
				return catalog.Type{Name: x.ReturnType}
			}
		case "array_subscript":
			// Return element type: check array_construct args, subquery schema, or array type name.
			if len(x.Args) > 0 {
				if fc, ok := x.Args[0].(*FuncCall); ok && fc.Name == "array_construct" && len(fc.Args) > 0 {
					// The element of a multidimensional constructor is the
					// scalar, however many subscripts (refrestype).
					et := exprType(typedElement(fc.Args))
					if et.IsArray {
						et.IsArray = false
						return et
					}
					if base, ok := strings.CutSuffix(et.Name, "[]"); ok {
						return catalog.Type{Name: base}
					}
					return et
				}
				// Subquery base: infer element type from subquery output schema.
				if sq, ok := x.Args[0].(*SubqueryExpr); ok && sq.Plan != nil {
					if schema := sq.Plan.Output(); len(schema) > 0 {
						arrT := schema[0].Type
						if strings.HasSuffix(arrT.Name, "[]") {
							return catalog.Type{Name: arrT.Name[:len(arrT.Name)-2]}
						}
					}
				}
				arrT := exprType(x.Args[0])
				if strings.HasPrefix(arrT.Name, "_") {
					return catalog.Type{Name: arrT.Name[1:]}
				}
				// A user array column is catalog.Type{Name:<ELEMENT>, IsArray:true}
				// (not "_elem"), so the underscore probe above never saw it and
				// `c[1]` over an `interval[]` column reported text — which is what
				// made the subscript's Datum text too. M0119-0006.
				if arrT.IsArray && arrT.Name != "" {
					return catalog.Type{Name: arrT.Name, Args: append([]int64(nil), arrT.Args...), RowTypeOID: arrT.RowTypeOID}
				}
				if strings.HasSuffix(arrT.Name, "[]") {
					return catalog.Type{Name: arrT.Name[:len(arrT.Name)-2]}
				}
				// oidvector / int2vector subscripts are 0-based arrays of
				// oid / int2 (pg_proc.proargtypes[0], pg_index.indkey[0]).
				// M0149-0001h1a22.
				if strings.EqualFold(arrT.Name, "oidvector") {
					return catalog.Type{Name: "oid"}
				}
				if strings.EqualFold(arrT.Name, "int2vector") {
					return catalog.Type{Name: "int2"}
				}
				if strings.EqualFold(arrT.Name, "box") || strings.EqualFold(arrT.Name, "lseg") {
					return catalog.Type{Name: "point"}
				}
				// point[i] (0-based) yields the i-th coordinate as float8.
				if strings.EqualFold(arrT.Name, "point") {
					return catalog.Type{Name: "float8"}
				}
				// When base type is unknown (e.g. $N parameter or unresolved expr),
				// return "unknown" so arithmetic on the subscript can proceed at runtime.
				if arrT.Name == "" || arrT.Name == "unknown" {
					return catalog.Type{Name: "unknown"}
				}
			}
			if x.ReturnType != "" {
				return catalog.Type{Name: x.ReturnType}
			}
			return catalog.Type{Name: "text"}
		case "timezone":
			// AT LOCAL / AT TIME ZONE: return type depends on the input (last arg).
			if len(x.Args) > 0 {
				inputArg := x.Args[len(x.Args)-1]
				t := exprType(inputArg)
				// A time resolves to the timetz form; a date or an untyped
				// literal to the timestamptz one, PG's preferred type.
				switch t.Name {
				case "timetz", "time with time zone", "time", "time without time zone":
					return catalog.Type{Name: "timetz"}
				case "timestamptz", "timestamp with time zone", "date", "unknown", "text":
					return catalog.Type{Name: "timestamp"}
				case "timestamp", "timestamp without time zone":
					return catalog.Type{Name: "timestamptz"}
				}
			}
		case "coalesce", "greatest", "least":
			// Return the type of the first non-unknown argument (widest wins
			// in practice since args are resolved before exprType is called).
			for _, a := range x.Args {
				t := exprType(a)
				if t.Name != "unknown" && t.Name != "" {
					return typeWithCommonTypmod(t, x.Args)
				}
			}
		case "nullif":
			// NULLIF returns its first argument as coerced to the `=`
			// operator's left input (transformAExprNullIf), with that
			// argument's typmod (exprTypmod's NullIfExpr arm). varchar has no
			// `=` of its own, so texteq relabels it to text; cidr likewise
			// uses inet's. M0149-0001h1a41.
			if len(x.Args) > 0 {
				t := exprType(x.Args[0])
				if !t.IsArray {
					switch t.Name {
					case "varchar", "character varying":
						return catalog.Type{Name: "text"}
					case "cidr":
						return catalog.Type{Name: "inet"}
					}
				}
				return t
			}
		case "pg_size_bytes",
			"pg_database_size", "pg_relation_size", "pg_total_relation_size",
			"pg_indexes_size", "pg_table_size":
			return catalog.Type{Name: "int8"}
		case "bt_index_check", "bt_index_parent_check":
			// amcheck verification functions RETURN void (slice S4 of 0110-0008).
			return catalog.Type{Name: "void"}
		case "injection_points_attach", "injection_points_detach", "injection_points_wakeup":
			// src/test/modules/injection_points: RETURNS void (M0149-0079a).
			return catalog.Type{Name: "void"}
		case "pg_sleep", "pg_sleep_for", "pg_sleep_until",
			"pg_advisory_lock", "pg_advisory_lock_shared", "pg_advisory_unlock_all",
			"pg_advisory_xact_lock", "pg_advisory_xact_lock_shared",
			"pg_notify", "setseed", "brin_desummarize_range",
			"pg_stat_clear_snapshot", "pg_stat_force_next_flush", "pg_stat_reset",
			"pg_stat_reset_backend_stats", "pg_stat_reset_replication_slot",
			"pg_stat_reset_shared", "pg_stat_reset_single_function_counters",
			"pg_stat_reset_single_table_counters", "pg_stat_reset_slru",
			"pg_stat_reset_subscription_stats",
			"pg_drop_replication_slot", "pg_sync_replication_slots",
			"pg_replication_origin_advance", "pg_replication_origin_drop",
			"pg_replication_origin_session_reset", "pg_replication_origin_session_setup",
			"pg_replication_origin_xact_reset", "pg_replication_origin_xact_setup",
			"pg_wal_replay_pause", "pg_wal_replay_resume",
			"pg_clear_attribute_stats", "pg_clear_relation_stats",
			"pg_extension_config_dump":
			// Every pg_proc overload of these returns void, so RowDescription
			// reports void (M0149-0001h1a3).
			return catalog.Type{Name: "void"}
		case "pg_my_temp_schema":
			// Returns the OID of the session's temporary namespace (0 if none).
			// M0118-0009 (temp-schema-cleanup).
			return catalog.Type{Name: "oid"}
		case "round", "ceil", "ceiling", "floor", "trunc", "sign":
			// Preserve input numeric type; default to numeric when unknown.
			// The form with a scale exists for numeric only.
			if len(x.Args) == 1 {
				t := exprType(x.Args[0])
				if t.Name != "unknown" && t.Name != "" {
					return typeWithoutTypmod(t)
				}
			}
			return catalog.Type{Name: "numeric"}
		case "power", "pow", "exp", "ln", "log", "sqrt", "pi":
			if NumericMath(x.Name, x.Args) {
				return catalog.Type{Name: "numeric"}
			}
			return catalog.Type{Name: "float8"}
		case "radius", "diameter":
			// radius(circle)/diameter(circle) → float8 (circle_radius /
			// circle_diameter, geo_ops.c). Without this arm the FuncCall
			// falls through to "unknown", which psql renders left-justified
			// (text-like, no right-justify padding) instead of numeric —
			// same category of gap as pg_notification_queue_usage above
			// (M0134-0091). M0134-0098.
			return catalog.Type{Name: "float8"}
		case "point":
			return catalog.Type{Name: "point"}
		case "center":
			// center(circle)/center(box) → point (circle_center /
			// box_center, geo_ops.c). M0134-0098.
			return catalog.Type{Name: "point"}
		case "uuid_extract_version":
			return catalog.Type{Name: "int2"}
		case "uuid_extract_timestamp", "date_add", "date_subtract":
			return catalog.Type{Name: "timestamptz"}
		case "date_bin":
			// A timestamp argument selects the timestamp form unless the other
			// is a timestamptz; otherwise the preferred type timestamptz wins.
			plain, zoned := false, false
			for _, a := range x.Args[min(1, len(x.Args)):] {
				switch exprType(a).Name {
				case "timestamp", "timestamp without time zone":
					plain = true
				case "timestamptz", "timestamp with time zone":
					zoned = true
				}
			}
			if plain && !zoned {
				return catalog.Type{Name: "timestamp"}
			}
			return catalog.Type{Name: "timestamptz"}
		case "gen_random_uuid", "uuidv4", "uuidv7":
			return catalog.Type{Name: "uuid"}
		case "nextval", "currval", "lastval", "setval":
			// Sequence functions return int8 (bigint). M0097-0042.
			return catalog.Type{Name: "int8"}
		case "random", "random_normal", "drandom":
			// random() → float8 in [0,1). M0097-0042.
			return catalog.Type{Name: "float8"}
		case "pg_notification_queue_usage":
			// pg_notification_queue_usage() → float8 in [0,1] (async.c). Without
			// this arm the FuncCall falls through to "unknown", which psql
			// renders left-justified (text-like) instead of right-justified
			// numeric — diverges from the PG oracle's `async.sql` expected
			// output even though the runtime value is correct. M0134-0091.
			return catalog.Type{Name: "float8"}
		case "generate_series":
			return catalog.Type{Name: generateSeriesType(x.Args)}
		case "unnest":
			// unnest(array) returns the element type. M0097-0106.
			// Strip ALL [] suffixes to handle 2D arrays (e.g. int[][] → int). M0097-0125.
			if len(x.Args) == 1 {
				return unnestElemType(x.Args[0])
			}
			return catalog.Type{Name: "text"}
		}
		return catalog.Type{Name: "unknown"}
	case *SubqueryExpr:
		// Return the type of the first output column of the subquery plan so
		// the wire layer advertises the correct TypeOID (e.g. int8 instead of
		// text) and psql right-aligns numeric results. M0097-0066.
		if x.Plan != nil {
			if sch := x.Plan.Output(); len(sch) > 0 {
				return sch[0].Type
			}
		}
		return catalog.Type{Name: "unknown"}
	case *CollateExpr:
		// CollateExpr is a pass-through; delegate type to the inner expression. M0097-0127.
		return exprType(x.Operand)
	case *SortUsing:
		return exprType(x.Operand)
	case *ArraySubqueryExpr:
		// An array of the inner column's type; one of arrays gets a dimension
		// more (get_promoted_array_type).
		if x.Plan != nil {
			if sch := x.Plan.Output(); len(sch) > 0 && sch[0].Type.Name != "" && sch[0].Type.Name != UnknownTypeName {
				return catalog.Type{Name: strings.TrimSuffix(sch[0].Type.Name, "[]") + "[]", IsArray: true}
			}
		}
		return catalog.Type{Name: "text[]", IsArray: true}
	case *MultiAssignSubqElem:
		if x.Row != nil && x.Row.Plan != nil {
			if sch := x.Row.Plan.Output(); x.ColIdx < len(sch) {
				return sch[x.ColIdx].Type
			}
		}
		return catalog.Type{Name: "unknown"}
	}
	return catalog.Type{Name: "unknown"}
}

// isFloatTypeName reports whether name is a floating-point type (float4/float8).
func isFloatTypeName(name string) bool {
	switch name {
	case "float4", "float8", "real", "double precision", "double", "float":
		return true
	}
	return false
}

// isFloat4TypeName returns true for float4/real (single-precision) types.
func isFloat4TypeName(name string) bool {
	switch name {
	case "float4", "real":
		return true
	}
	return false
}

// isNumericTypeName reports whether name refers to a numeric type
// (NUMERIC / DECIMAL family). Used by exprType to promote arithmetic
// to numeric whenever any operand is numeric.
// isTypeCompatibleForHypothetical returns true if a direct arg type is compatible
// with an ordering column type for hypothetical-set aggregates (rank etc.).
// Compatible means same type family or one is unknown/text that can coerce.
func isTypeCompatibleForHypothetical(orderT, argT string) bool {
	oLow := strings.ToLower(orderT)
	aLow := strings.ToLower(argT)
	if oLow == aLow || aLow == "unknown" || oLow == "unknown" {
		return true
	}
	// Text-like types coerce freely.
	textLike := func(t string) bool {
		return t == "text" || t == "varchar" || t == "bpchar" || t == "name" || t == "char"
	}
	if textLike(oLow) && textLike(aLow) {
		return true
	}
	// Numeric families coerce.
	numericLike := func(t string) bool {
		switch t {
		case "int2", "int4", "int8", "int", "integer", "smallint", "bigint",
			"float4", "float8", "real", "double precision", "numeric", "decimal":
			return true
		}
		return false
	}
	if numericLike(oLow) && numericLike(aLow) {
		return true
	}
	// varchar coerces to/from text-like.
	if textLike(oLow) && (aLow == "text" || aLow == "unknown") {
		return true
	}
	return false
}

// withinGroupDirectArgColumnName extracts a display name from a non-constant
// WITHIN GROUP direct arg expression for error messages.
func withinGroupDirectArgColumnName(e Expr) string {
	switch x := e.(type) {
	case *ColumnRef:
		return x.Name
	case *CastExpr:
		return withinGroupDirectArgColumnName(x.Operand)
	}
	return "expression"
}

// isHypotheticalSetAggName returns true for built-in hypothetical-set aggregates
// whose direct args must be constants or GROUP BY cols. M0097-0122.
func isHypotheticalSetAggName(name string) bool {
	switch strings.ToLower(name) {
	case "rank", "dense_rank", "cume_dist", "percent_rank":
		return true
	}
	return false
}

// withinGroupTypeName converts internal type names to PG-compatible display names
// for WITHIN GROUP type mismatch error messages.
func withinGroupTypeName(t string) string {
	switch t {
	case "int4", "int", "serial":
		return "integer"
	case "int8", "bigint", "bigserial":
		return "bigint"
	case "int2", "smallint", "smallserial":
		return "smallint"
	case "float4", "real":
		return "real"
	case "float8", "double precision":
		return "double precision"
	}
	return t
}

// isOrderedSetFinalFunc returns true if the finalfunc name corresponds to a
// built-in ordered-set aggregate executor implementation.
func isOrderedSetFinalFunc(finalFunc string) bool {
	switch strings.ToLower(finalFunc) {
	case "rank_final", "dense_rank_final", "percent_rank_final", "cume_dist_final",
		"percentile_disc_final", "percentile_cont_final", "mode_final":
		return true
	}
	return false
}

func isNumericTypeName(name string) bool {
	switch name {
	case "numeric", "decimal":
		return true
	}
	return false
}

// valuesCandidateType reports the type an expression contributes to VALUES
// column type resolution.
//
// PostgreSQL runs select_common_type (parse_coerce.c:1342) over the parse tree,
// where an unadorned string literal still carries UNKNOWNOID and is therefore
// *skipped* — any row supplying a real type wins, and the literals are coerced
// to it afterwards. goopg's exprType has already resolved *StringConst to
// "text", which would instead dominate the real type (text is the sink of
// unifyValueTypes). Report bare string literals as "unknown" so they behave
// like PG's unknown-type literals. M0134-0156.
func valuesCandidateType(e Expr) catalog.Type {
	if _, ok := e.(*StringConst); ok {
		return catalog.Type{Name: "unknown"}
	}
	return exprType(e)
}

// resolveValuesColumnType applies PostgreSQL's select_common_type to one VALUES
// column: unify across *every* row (not just the first), ignoring unknown-type
// literals, and fall back to text when every row is unknown
// (parse_coerce.c:1451 "If all the inputs were UNKNOWN ... resolve as type
// TEXT"). Shared by the standalone-VALUES and VALUES-subquery planners so the
// two sibling paths cannot drift. M0134-0156.
func resolveValuesColumnType(planRows [][]Expr, col int) catalog.Type {
	typ := catalog.Type{Name: "unknown"}
	for r := range planRows {
		if col >= len(planRows[r]) {
			continue
		}
		typ = unifyValueTypes(typ, valuesCandidateType(planRows[r][col]))
	}
	if n := typ.Name; n == "" || n == "unknown" {
		return catalog.Type{Name: "text"}
	}
	return typ
}

// valuesNumericRank orders the numeric types as unifyValueTypes does; 0 means the
// type is not numeric.
func valuesNumericRank(name string) int {
	switch name {
	case "int2", "smallint", "smallserial":
		return 1
	case "int4", "integer", "int", "serial":
		return 2
	case "int8", "bigint", "bigserial":
		return 3
	case "numeric", "decimal":
		return 4
	case "float4", "real":
		return 5
	case "float8", "double precision", "double", "float":
		return 6
	}
	return 0
}

// coerceValuesColumn is the select_common_type and coerce_to_common_type step of
// transformValuesClause for one column, and returns the column's type. Every cell
// takes that type: a string literal goes through the type's input function and a
// value of another type is cast. Integer widths are left alone, because they share
// one representation. Types select_common_type does not model keep typ.
func coerceValuesColumn(planRows [][]Expr, col int, typ catalog.Type) (catalog.Type, error) {
	cells := make([]Expr, len(planRows))
	for r := range planRows {
		cells[r] = planRows[r][col]
	}
	common, types, modelled, err := selectCommonType("VALUES", cells)
	if err != nil {
		return typ, err
	}
	if modelled && common != "" {
		for i, cell := range cells {
			if err := checkCommonTypeCoercion("VALUES", cell, types[i], common); err != nil {
				return typ, err
			}
		}
		if commonTypeCanonical(typ.Name) != common {
			typ = catalog.Type{Name: common}
		}
	}
	target := typ.Name
	if typ.IsArray && !strings.HasSuffix(target, "[]") {
		target += "[]"
	}
	for r, cell := range cells {
		if lit, ok := cell.(*StringConst); ok {
			switch {
			case target == "text" || target == "unknown" || target == "":
			case castTargetTakesStringLiteral(target):
				planRows[r][col] = &TypedStringLit{pos: lit.Pos(), Type: target, Value: lit.Value}
			default:
				planRows[r][col] = &CastExpr{pos: lit.Pos(), Operand: lit, TargetType: target, SourceType: "unknown"}
			}
			continue
		}
		if !modelled || types[r] == "" || types[r] == common {
			continue
		}
		if isIntegerLikeType(types[r]) && isIntegerLikeType(common) {
			continue
		}
		planRows[r][col] = &CastExpr{pos: cell.Pos(), Operand: cell, TargetType: target, SourceType: types[r]}
	}
	return typ, nil
}

// unifyValueTypes returns the "wider" of two types for VALUES column type inference.
// Follows PostgreSQL's type unification rules for VALUES: integer types promote
// to numeric when a non-integer numeric appears, and numeric/float types dominate.
// M0097-0049.
func unifyValueTypes(a, b catalog.Type) catalog.Type {
	an := a.Name
	bn := b.Name
	if an == bn {
		return a
	}
	// "unknown" is the bottom type — any concrete type wins.
	if an == "unknown" || an == "" {
		return b
	}
	if bn == "unknown" || bn == "" {
		return a
	}
	// Numeric type hierarchy: int2 < int4 < int8 < numeric < float4 < float8
	ra, rb := valuesNumericRank(an), valuesNumericRank(bn)
	if ra > 0 && rb > 0 {
		if ra >= rb {
			return a
		}
		return b
	}
	// Non-numeric: if either is text, use text.
	if an == "text" || bn == "text" {
		return catalog.Type{Name: "text"}
	}
	// Fallback: keep the first type (unknown columns stay as first-row type).
	return a
}

// isIntegerLikeType reports whether name is a fixed-width integer type
// (int2, int4, int8) for the purpose of arithmetic type promotion.
// isDateTypeName reports whether name spells the date type.
func isDateTypeName(name string) bool {
	return strings.EqualFold(name, "date")
}

func isIntegerLikeType(name string) bool {
	switch name {
	case "int2", "smallint", "int4", "integer", "int", "int8", "bigint",
		// SERIAL family resolve to int2/int4/int8 (see analyzer.isNumericTypeName).
		"smallserial", "serial2", "serial", "serial4", "bigserial", "serial8":
		return true
	}
	return false
}

// promoteIntType returns the result type of an arithmetic operation between
// two integer types, following PostgreSQL's promotion rules:
// int2 op int2 → int2, int4 op int4 → int4, int2 op int4 → int4.
// M0097-0003.
func promoteIntType(a, b string) catalog.Type {
	// SERIAL family promote as their integer base (serial→int4, etc.).
	aIsSmall := a == "int2" || a == "smallint" || a == "smallserial" || a == "serial2"
	bIsSmall := b == "int2" || b == "smallint" || b == "smallserial" || b == "serial2"
	aIsInt4 := a == "int4" || a == "integer" || a == "int" || a == "serial" || a == "serial4"
	bIsInt4 := b == "int4" || b == "integer" || b == "int" || b == "serial" || b == "serial4"
	aIsInt8 := a == "int8" || a == "bigint" || a == "bigserial" || a == "serial8"
	bIsInt8 := b == "int8" || b == "bigint" || b == "bigserial" || b == "serial8"
	switch {
	case aIsInt8 || bIsInt8:
		return catalog.Type{Name: "int8"}
	case aIsInt4 || bIsInt4:
		return catalog.Type{Name: "int4"}
	case aIsSmall && bIsSmall:
		return catalog.Type{Name: "int2"}
	}
	return catalog.Type{Name: "int4"}
}

// planSubqueryExpr plans the SELECT inside a parser
// SubqueryExpr against the supplied catalog and wraps the
// resulting Node in a planner.SubqueryExpr. The outer
// resolveContext is passed in as the inner SELECT's parent
// so column references in the subquery can resolve up the
// lexical scope (correlated subqueries).
func planSubqueryExpr(x *parser.SubqueryExpr, parent *resolveContext) (Expr, error) {
	if parent == nil || parent.cat == nil {
		return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "subqueries are not supported in this context"}
	}
	// A-01(ii) cut 2 (F4): the inner SELECT shares the statement scope
	// read off the outer context — threaded, never created (F1).
	// B-12f: and the statement's settings, read off the explicit outer
	// context (parent.settings) — never the package-global planParent
	// channel — so the inner join search prices under the session's
	// GUCs. Unstamped hosts carry the zero value, which
	// planSelectWithParent folds back to the defaults.
	inner, err := planSelectWithParent(x.Inner, parent.cat, parent, parent.settings, rtableScopeFrom(parent))
	if err != nil {
		return nil, err
	}
	return &SubqueryExpr{pos: x.Pos(), Plan: inner, IsNonCorrelated: !planHasOuterRef(inner)}, nil
}

// planArraySubqueryExpr plans ARRAY(SELECT ...) into an ArraySubqueryExpr node.
// The inner query must project exactly one column; results are collected into
// a PostgreSQL text-array at execution time. M0097-0127.
func planArraySubqueryExpr(x *parser.ArraySubqueryExpr, parent *resolveContext) (Expr, error) {
	if parent == nil || parent.cat == nil {
		return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "subqueries are not supported in this context"}
	}
	// A-01(ii) cut 2 (F4): shares the statement scope (see planSubqueryExpr).
	// B-12f: and the statement's settings (parent.settings) — same
	// hand-threading as planSubqueryExpr.
	inner, err := planSelectWithParent(x.Inner, parent.cat, parent, parent.settings, rtableScopeFrom(parent))
	if err != nil {
		return nil, err
	}
	return &ArraySubqueryExpr{pos: x.Pos(), Plan: inner, IsNonCorrelated: !planHasOuterRef(inner)}, nil
}

// planRowExprIn expands `(a,b) [NOT] IN (VALUES (v1a,v1b),(v2a,v2b),...)` into
// nested AND/OR comparisons at plan time, avoiding a multi-column subquery
// in the executor. M0097-0020.
func planRowExprIn(row *parser.RowExpr, valuesRows [][]parser.Expr, negated bool, pos int, ctx *resolveContext) (Expr, error) {
	nCols := len(row.Elems)
	var orTerms []Expr
	for _, vrow := range valuesRows {
		if len(vrow) != nCols {
			return nil, &PlanError{Pos: pos, Code: "42601",
				Message: fmt.Sprintf("row value has %d columns but IN list has %d columns", nCols, len(vrow))}
		}
		// Build AND(a=v1, b=v2, ...) for this values row.
		var andTerms []Expr
		for j, lhsExpr := range row.Elems {
			lhs, err := resolveExpr(lhsExpr, ctx)
			if err != nil {
				return nil, err
			}
			rhs, err := resolveExpr(vrow[j], ctx)
			if err != nil {
				return nil, err
			}
			if err := coerceLiterals(ctx.cat, pos, "=", &lhs, &rhs); err != nil {
				return nil, err
			}
			lhs, rhs = coerceComparisonOperands(lhs, rhs)
			cmp := &BinaryOp{pos: pos, Op: parser.OpEq, Left: lhs, Right: rhs}
			andTerms = append(andTerms, cmp)
		}
		var andExpr Expr
		if len(andTerms) == 1 {
			andExpr = andTerms[0]
		} else {
			andExpr = andTerms[0]
			for _, t := range andTerms[1:] {
				andExpr = &BinaryOp{pos: pos, Op: parser.OpAnd, Left: andExpr, Right: t}
			}
		}
		orTerms = append(orTerms, andExpr)
	}
	if len(orTerms) == 0 {
		return &BooleanConst{pos: pos, Value: negated}, nil
	}
	var orExpr Expr
	if len(orTerms) == 1 {
		orExpr = orTerms[0]
	} else {
		orExpr = orTerms[0]
		for _, t := range orTerms[1:] {
			orExpr = &BinaryOp{pos: pos, Op: parser.OpOr, Left: orExpr, Right: t}
		}
	}
	if negated {
		return &UnaryOp{pos: pos, Op: parser.OpNot, Operand: orExpr}, nil
	}
	return orExpr, nil
}

// planInExpr resolves the operand and either plans the inner
// subquery (passing the outer ctx as parent for correlated
// references) or recursively resolves the value list,
// depending on which the parser produced.
func planInExpr(x *parser.InExpr, ctx *resolveContext) (Expr, error) {
	if cmp, ok := oneElementInAsComparison(x); ok {
		return resolveExpr(cmp, ctx)
	}
	if tree, ok, err := rowInListAsBooleanTree(x); err != nil {
		return nil, err
	} else if ok {
		return resolveExpr(tree, ctx)
	}
	// Row constructor IN (VALUES ...): expand to OR(AND(a=v1,b=v1b), ...) at plan time.
	// M0097-0020.
	if rowExpr, ok := x.Operand.(*parser.RowExpr); ok && x.Subquery != nil && len(x.Subquery.ValuesRows) > 0 &&
		x.AnyOp == 0 && !x.NotEqualAny {
		return planRowExprIn(rowExpr, x.Subquery.ValuesRows, x.Negated, x.Pos(), ctx)
	}
	op, err := resolveExpr(x.Operand, ctx)
	if err != nil {
		return nil, err
	}
	out := &InExpr{pos: x.Pos(), Operand: op, Negated: x.Negated, NotEqualAny: x.NotEqualAny, AnyOp: x.AnyOp, AllOp: x.AllOp,
		Quantified: x.Quantified, SplicedArray: x.SplicedArray}
	if x.Subquery != nil {
		if ctx == nil || ctx.cat == nil {
			return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "IN (subquery) not supported in this context"}
		}
		// A-01(ii) cut 2 (F4): shares the statement scope (see planSubqueryExpr).
		// B-12f: and the statement's settings (ctx.settings) — same
		// hand-threading as planSubqueryExpr.
		inner, err := planSelectWithParent(x.Subquery, ctx.cat, ctx, ctx.settings, rtableScopeFrom(ctx))
		if err != nil {
			return nil, err
		}
		if out.Operand, err = checkAnySublink(x, ctx.cat, op, inner); err != nil {
			return nil, err
		}
		out.Operand, inner = coerceAnySublink(out.Operand, inner)
		out.Plan = inner
		// Subquery: see ExistsExpr.Subquery (M0142-0008a-3i-route-a step 1).
		out.Subquery = x.Subquery
		out.IsNonCorrelated = !planHasOuterRef(inner)
	} else {
		out.List = make([]Expr, len(x.List))
		for i, e := range x.List {
			r, err := resolveExpr(e, ctx)
			if err != nil {
				return nil, err
			}
			if t := timestampLiteralType(op); t != "" {
				switch lit, isLit := r.(*StringConst); {
				case !x.Quantified:
					r = typedTimestampLiteral(r, t)
				case isLit && !x.SplicedArray:
					r = &CastExpr{pos: lit.Pos(), Operand: lit, TargetType: t + "[]", SourceType: "unknown"}
				}
			}
			out.List[i] = r
		}
		if err := checkAnyAllArrayOperand(x, out.List); err != nil {
			return nil, err
		}
		if ctx != nil {
			if err := checkArrayList(ctx.cat, x, op, out.List); err != nil {
				return nil, err
			}
			spliceCastArray(x, out)
			if err := coerceListLiterals(ctx.cat, out); err != nil {
				return nil, err
			}
		}
		return coerceInList(out), nil
	}
	return out, nil
}

// checkAnyAllArrayOperand enforces PG's make_scalar_array_op (parse_oper.c)
// rule for the list form of `x op ANY (...)` / `x op ALL (...)`: the right
// operand must be an array. The subquery form is PG's AEXPR_OP_ANY_SUBLINK
// and never reaches here; a direct `ANY (ARRAY[...])` splice is legal by
// construction (parser.InExpr.SplicedArray — the elements ARE the array);
// `((ARRAY[1]))` resolves to an array_construct FuncCall, a cast literal
// carries its `[]` target type, and an array column carries IsArray — all
// accepted. A resolved SCALAR operand is the 42809 PG 18.3 reports for
// `SELECT 1 = ANY (1);`: "op ANY/ALL (array) requires array on right
// side". M0122-0015f. A bare string literal is exempt: PG coerces the
// UNKNOWN literal to an array type and parses the literal as an array
// (malformed input is 22P02); that evaluation path diverges today as well
// and is ledgered, so this change leaves it exactly as it was. An operand
// whose type cannot be resolved statically (e.g. a scalar sublink planned
// without output typing) is left to the existing runtime behavior.
func checkAnyAllArrayOperand(x *parser.InExpr, list []Expr) error {
	if !x.Quantified || x.Subquery != nil || x.SplicedArray || len(list) != 1 {
		return nil
	}
	if _, isLit := list[0].(*StringConst); isLit {
		return nil
	}
	if _, resolvable := ExprResultType(list[0]); !resolvable {
		return nil
	}
	if exprIsArrayTyped(list[0]) {
		return nil
	}
	return &PlanError{Pos: x.Pos(), Code: "42809", Message: "op ANY/ALL (array) requires array on right side"}
}

// oneElementInAsComparison is transformAExprIn's (parse_expr.c) one-element
// case: a ScalarArrayOpExpr is built only for two or more non-Var list items,
// and any other item is compared on its own with the IN's operator — `=` for
// IN, `<>` for NOT IN — so `x IN (c)` is exactly `x = c`. TPC-DS Q89's
// `d_year IN (2001)` prints `Filter: (d_year = 2001)` in PG 18.3 and is
// estimated by eqsel, not scalararraysel (M0146-0005by).
//
// Only the IN (val_list) syntax qualifies: `= ANY (ARRAY[c])` desugars to the
// same parser shape but is PG's AEXPR_OP_ANY, which stays an array
// comparison (parser.InExpr.Quantified). A row operand or row item is left
// to rowInListAsBooleanTree: PG builds make_row_comparison_op there, which
// goopg's `=` on rows does not reproduce.
func oneElementInAsComparison(x *parser.InExpr) (parser.Expr, bool) {
	if x == nil || x.Subquery != nil || x.Quantified || x.AnyOp != 0 || x.AllOp ||
		x.NotEqualAny || len(x.List) != 1 {
		return nil, false
	}
	if _, row := rowConstructorElems(x.Operand); row {
		return nil, false
	}
	if _, row := rowConstructorElems(x.List[0]); row {
		return nil, false
	}
	op := parser.OpEq
	if x.Negated {
		op = parser.OpNe
	}
	return parser.NewBinaryOp(x.Pos(), op, x.Operand, x.List[0]), true
}

// rowInListAsBooleanTree is transformAExprIn's (parse_expr.c) "hard way"
// for a row operand: `ROW(a, b) IN (ROW(1, 2), ROW(3, 4))`. The common type
// of row items is RECORD, for which transformAExprIn never builds a
// ScalarArrayOpExpr, so every list item becomes make_row_comparison_op of
// the IN's operator and the items are combined with OR (`=`, IN) or AND
// (`<>`, NOT IN), in list order:
//
//	(a, b) IN ((1, 2), (3, 4))      →  (a = 1 AND b = 2) OR (a = 3 AND b = 4)
//	(a, b) NOT IN ((1, 2), (3, 4))  →  (a <> 1 OR b <> 2) AND (a <> 3 OR b <> 4)
//
// make_row_comparison_op (parse_expr.c) ANDs the per-column `=` and ORs the
// per-column `<>`; one column is the bare comparison. The expansion is what
// gives a NULL item PG's three-valued result — `(1, 3) IN ((1, 2), (NULL,
// NULL))` is NULL, not false — and what lets FoldConstants and
// reduceQualConstArms drop a constant-NULL item from a qual
// (find_duplicate_ors), so `(thousand, tenthous) IN ((1, 1001), (NULL,
// NULL))` is the index qual `thousand = 1 AND tenthous = 1001`
// (M0148-0001c3a13).
//
// Only the IN (val_list) syntax qualifies (AEXPR_IN); every item must be a
// row constructor, else the IN keeps its existing form. A nested row
// element keeps the existing form too (make_op over rows is not
// reproduced). A width mismatch is PG's 42601.
func rowInListAsBooleanTree(x *parser.InExpr) (parser.Expr, bool, error) {
	if x == nil || x.Subquery != nil || x.Quantified || x.AnyOp != 0 || x.AllOp ||
		x.NotEqualAny || len(x.List) == 0 {
		return nil, false, nil
	}
	lelems, ok := rowConstructorElems(x.Operand)
	if !ok || len(lelems) == 0 {
		return nil, false, nil
	}
	nested := func(es []parser.Expr) bool {
		for _, e := range es {
			if _, r := rowConstructorElems(e); r {
				return true
			}
		}
		return false
	}
	if nested(lelems) {
		return nil, false, nil
	}
	items := make([][]parser.Expr, len(x.List))
	for i, it := range x.List {
		r, ok := rowConstructorElems(it)
		if !ok || nested(r) {
			return nil, false, nil
		}
		items[i] = r
	}
	colOp, combine := parser.OpEq, parser.OpAnd
	itemOp := parser.OpOr
	if x.Negated {
		colOp, combine, itemOp = parser.OpNe, parser.OpOr, parser.OpAnd
	}
	pos := x.Pos()
	var out parser.Expr
	for _, r := range items {
		if len(r) != len(lelems) {
			return nil, false, &PlanError{Pos: pos, Code: "42601",
				Message: "unequal number of entries in row expressions"}
		}
		var cmp parser.Expr
		for j, l := range lelems {
			c := parser.NewBinaryOp(pos, colOp, l, r[j])
			if cmp == nil {
				cmp = c
			} else {
				cmp = parser.NewBinaryOp(pos, combine, cmp, c)
			}
		}
		if out == nil {
			out = cmp
		} else {
			out = parser.NewBinaryOp(pos, itemOp, out, cmp)
		}
	}
	return out, true, nil
}

// rowComparisonAsBooleanTree is make_row_comparison_op (parse_expr.c) for `=` and
// `<>`: ROW(a, b) = ROW(1, 2) is a = 1 AND b = 2, so that each part can use an
// index, prune partitions or be sent to a foreign server. A row in a row is
// compared as a record. IS DISTINCT FROM is make_row_distinct_op. nil means that
// x is no such comparison.
func rowComparisonAsBooleanTree(x parser.Expr) (parser.Expr, error) {
	var left, right parser.Expr
	var pair func(l, r parser.Expr) parser.Expr
	combine, distinct := parser.OpAnd, false
	switch x := x.(type) {
	case *parser.BinaryOp:
		switch x.Op {
		case parser.OpNe:
			combine = parser.OpOr
		case parser.OpEq, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		default:
			return nil, nil
		}
		left, right = x.Left, x.Right
		pair = func(l, r parser.Expr) parser.Expr { return parser.NewBinaryOp(x.Pos(), x.Op, l, r) }
	case *parser.IsDistinctFromExpr:
		if distinct = true; !x.Negated {
			combine = parser.OpOr
		}
		left, right = x.Left, x.Right
		pair = func(l, r parser.Expr) parser.Expr { return parser.NewIsDistinctFromExpr(x.Pos(), l, r, x.Negated) }
	default:
		return nil, nil
	}
	l, ok := rowConstructorElems(left)
	r, okR := rowConstructorElems(right)
	if !ok || !okR {
		return nil, nil
	}
	nested := false
	for _, e := range slices.Concat(l, r) {
		switch e.(type) {
		case *parser.StarExpr, *parser.IndirectionStar:
			return nil, nil // the number of elements is not known
		}
		_, row := rowConstructorElems(e)
		nested = nested || row
	}
	if len(l) != len(r) {
		return nil, &PlanError{Pos: x.Pos(), Code: "42601", Message: "unequal number of entries in row expressions"}
	}
	if len(l) == 0 {
		if distinct {
			return nil, nil
		}
		return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "cannot compare rows of zero length"}
	}
	if b, ok := x.(*parser.BinaryOp); nested || ok && len(l) > 1 && b.Op != parser.OpEq && b.Op != parser.OpNe {
		return nil, nil
	}
	var out parser.Expr
	for i := range l {
		c := pair(l[i], r[i])
		if out != nil {
			c = parser.NewBinaryOp(x.Pos(), combine, out, c)
		}
		out = c
	}
	return out, nil
}

// rowConstructorElems returns the fields of a row constructor: the implicit
// `(a, b)` (parser.RowExpr) or the explicit `ROW(a, b)`, which the grammar
// builds as a plain call named row (pg_grammar.y implicit_row note).
func rowConstructorElems(e parser.Expr) ([]parser.Expr, bool) {
	switch x := e.(type) {
	case *parser.RowExpr:
		return x.Elems, true
	case *parser.FuncCall:
		if x.Name.Schema == "" && strings.EqualFold(x.Name.Name, "row") && !x.Star &&
			!x.Distinct && x.Over == nil && x.Filter == nil && len(x.OrderBy) == 0 &&
			len(x.WithinGroup) == 0 {
			return x.Args, true
		}
	}
	return nil, false
}

// planExistsExpr plans the inner subquery and wraps in an
// ExistsExpr. The outer ctx becomes the inner SELECT's
// parent for column-reference walk-up.
func planExistsExpr(x *parser.ExistsExpr, parent *resolveContext) (Expr, error) {
	if parent == nil || parent.cat == nil {
		return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "EXISTS not supported in this context"}
	}
	// A-01(ii) cut 2 (F4): shares the statement scope (see planSubqueryExpr).
	// B-12f: and the statement's settings (parent.settings) — same
	// hand-threading as planSubqueryExpr.
	sub, err := simplifyExists(x.Subquery, parent)
	if err != nil {
		return nil, err
	}
	ps := parent.settings
	ps.existsSublinkBody = true
	draft := false
	if st := planStateOf(parent.cat); st != nil && st.draft == nil && slices.Contains(parent.draftExists, x) {
		st.draft = &draft
		defer func() { st.draft = nil }()
	}
	inner, err := planSelectWithParent(sub, parent.cat, parent, ps, rtableScopeFrom(parent))
	if err != nil {
		return nil, err
	}
	// Subquery: retain the unplanned body alongside the plan built from it
	// (M0142-0008a-3i-route-a step 1) — see ExistsExpr.Subquery.
	ex := &ExistsExpr{pos: x.Pos(), Negated: x.Negated, Plan: inner,
		Subquery: sub, IsNonCorrelated: !planHasOuterRef(inner), draft: draft}
	// What may become a join waits for planDraftsAgain.
	if st := planStateOf(parent.cat); st != nil && st.draft == nil && !ex.IsNonCorrelated && !slices.Contains(parent.draftExists, x) {
		ex.hashed = planHashedExists(sub, x.Negated, parent)
	}
	return ex, nil
}

// existsConjuncts are the conditions of a WHERE clause that existsPullupConjunct knows.
func existsConjuncts(where parser.Expr) (list []*parser.ExistsExpr) {
	for _, c := range splitParserAnd(where) {
		if u, ok := c.(*parser.UnaryOp); ok && u.Op == parser.OpNot {
			c = u.Operand
		}
		if ex, ok := c.(*parser.ExistsExpr); ok {
			list = append(list, ex)
		}
	}
	return list
}

// planDraftsAgain replaces the drafts (FdwEnv.Draft) of the sublinks that were not
// pulled up.
func (ctx *resolveContext) planDraftsAgain(pred Expr) error {
	if pred == nil {
		return nil
	}
	for _, c := range splitAnd(pred) {
		ex, _, ok := existsPullupConjunct(c)
		if !ok || ctx.jtPullup != nil && ctx.jtPullup.pulled[c] {
			continue
		}
		if ex.hashed == nil && !ex.IsNonCorrelated {
			ex.hashed = planHashedExists(ex.Subquery, ex.Negated, ctx)
		}
		if !ex.draft {
			continue
		}
		ps := ctx.settings
		ps.existsSublinkBody = true
		inner, err := planSelectWithParent(ex.Subquery, ctx.cat, ctx, ps, rtableScopeFrom(ctx))
		if err != nil {
			return err
		}
		ex.Plan, ex.IsNonCorrelated, ex.draft = inner, !planHasOuterRef(inner), false
	}
	return nil
}

// planHasOuterRef reports whether any expression anywhere in the
// plan tree is an OuterColumnRef that ESCAPES the plan itself —
// i.e. resolves to some ancestor scope beyond node's own immediate
// parent. It descends into nested SubqueryExpr/InExpr/ExistsExpr so
// that a reference which skips past node (e.g. a level-2
// OuterColumnRef inside a once-nested subquery, referring to node's
// own parent rather than node) is not mistaken for non-correlated.
//
// OuterColumnRef.Level is a hop count from where the reference was
// created (1 = its own immediate parent scope, 2 = grandparent, ...;
// see resolveColumnRefAt). A reference found DIRECTLY in node's own
// expressions with Level>=1 always escapes node (node has no scopes
// of its own to absorb it). A reference found one subquery level
// deeper only escapes node if Level>=2 — Level==1 there resolves
// within node's OWN scope (e.g. TPC-H Q20's `ps_availqty > (SELECT
// ... WHERE l_partkey=ps_partkey)` scalar subquery nested inside the
// partsupp IN-subquery: ps_partkey/ps_suppkey are Level=1 relative to
// the scalar subquery, i.e. partsupp-local, NOT a reference to
// whatever encloses the partsupp subquery). The pre-fix version
// treated ANY OuterColumnRef at ANY nesting depth as escaping,
// wrongly marking the partsupp IN-subquery "correlated" and blocking
// M0069-0005's non-correlated-IN → SemiJoin fast path — the
// outermost `s_suppkey IN (...)` was then left as a raw per-row
// correlated Filter, re-executing the entire partsupp+lineitem
// subtree once per supplier row (M-NIGHTLY tpch/Q20-timeout).
//
// Used by M0058-0001: a subquery with no escaping OuterColumnRef
// yields the same result for every outer row, so the executor
// SubqueryCache can use a constant key instead of one keyed on the
// full outer row.
func planHasOuterRef(node Node) bool {
	return planHasEscapingOuterRef(node, 1)
}

// PlanHasOuterRef is planHasOuterRef for the executor: whether node's subtree
// reads an outer value nothing inside it binds — PG's "this plan has
// parameters from outside", whose changes make a rescan re-execute it.
func PlanHasOuterRef(node Node) bool {
	return planHasOuterRef(node)
}

// PlanReadsPastParent reports whether node's subtree reads an outer value
// from above its immediate parent scope: a sublink plan whose correlation
// reaches an enclosing query's row (Level >= 2 at the sublink's top), with
// binders inside the subtree honoured. The executor's sublink result caches
// key such a sublink on the enclosing rows as well (M0146-0079).
func PlanReadsPastParent(node Node) bool {
	return planHasEscapingOuterRef(node, 2)
}

// planHasEscapingOuterRef is planHasOuterRef's depth-aware worker.
// depth is the Level value that would refer to node's own immediate
// parent scope at the current nesting point (1 at the top call,
// incrementing by one for each subquery level recursed into — the
// same convention joinlayout.go's remapOuterRefsInSubplan already uses).
// planHasEscapingOuterRef reports whether `node`'s subtree demands an
// outer value that nothing INSIDE the subtree supplies — i.e. a genuinely
// escaping reference — walking the plan STRUCTURALLY so that a binder
// standing between a reference and this scope is actually seen.
//
// R29. The binder-blind predecessor (now `planHasEscapingOuterRefFlat`)
// flattened the subtree with `walkPlanExprs` and reported ANY
// `OuterColumnRef` at `depth` or beyond. That over-reports whenever the
// subtree contains its own `Join{Lateral:true}`: the join pushes the left
// row onto `ctx.OuterRows` before re-evaluating its right side, so a
// level-`depth` reference on that right side is bound BY IT and never
// reaches this scope. R25 slice 1 made that shape common — a decomposed
// NLI probe carries `OuterColumnRef` keys (`outerParamKey`, level 1)
// under exactly such a join — so the guard began reporting bound probe
// keys as escaping. `chainCarriesLateral` then declined the enclosing
// join search, which fell to the legacy planner: measured as
// `seam-decline reason=lateral` on TPC-DS Q30 (a CROSS PRODUCT where PG
// index-scans both inner sides, 3 s -> >300 s) and Q68.
//
// Q30 was first patched by returning false for a `*CTEScan` outright, on
// the reasoning that a `WITH` body cannot reference the enclosing query.
// The PG 18.3 oracle refutes that reasoning: `LATERAL` governs visibility
// of SIBLING FROM items only, and an enclosing QUERY LEVEL is visible
// from a CTE body (and from a non-lateral derived table) by ordinary
// correlation --
//
//	SELECT 1 FROM store s WHERE EXISTS (            -- accepted by PG
//	  WITH c AS (SELECT s.s_store_sk AS k) SELECT 1 FROM c)
//	WITH c AS (SELECT s.s_store_sk AS k)            -- rejected by PG:
//	SELECT 1 FROM store s, c                        -- "missing FROM-clause
//	                                                --  entry for table s"
//
// so that early-return could hide a real escaping reference. Counting
// binders subsumes it: the CTE body's probe keys are bound by the lateral
// join inside the body, and a reference that truly reaches out still
// escapes. The special case is therefore gone, not merely supplemented.
//
// `depth` keeps its meaning — the Level value that refers to this scope's
// immediate parent — and grows by one whenever the walk descends through
// something that BINDS that level.
//
// Node kinds not enumerated here fall through to the flat fallback, so an
// unrecognised node declines exactly as it did before this change; the
// change can only ever REMOVE false declines, never add one.
func planHasEscapingOuterRef(node Node, depth int) bool {
	return planEscapesBy(node, depth, outerRefReachesPast)
}

// planEscapesBy is planHasEscapingOuterRef with the escape rule for one
// reference supplied: esc judges an OuterColumnRef met where `depth` is the
// Level naming the walk root's parent scope (outerRefReachesPast is the
// historical rule; correlatedScalarSublinkLeaf also rejects a reference to
// this scope outside one binding, M0146-0005bu).
func planEscapesBy(node Node, depth int, esc outerRefPred) bool {
	if node == nil {
		return false
	}
	// The BINDERS are the only node kinds named explicitly: they are the
	// only ones whose children are not all evaluated in this same scope.
	switch n := node.(type) {
	case *Join:
		// A lateral join binds level `depth` for its right side only: the
		// executor pushes the LEFT row (`openLateral`), so the left side is
		// evaluated in this scope, unbound.
		right := depth
		if n.Lateral {
			right++
		}
		return planEscapesBy(n.Left, depth, esc) ||
			planEscapesBy(n.Right, right, esc) ||
			exprsHaveEscapingOuterRef(depth, esc, n.Predicate, n.LeftKey, n.RightKey)
	case *NestedLoopIndexJoin:
		// The fused NLI hands the outer row to its probe as a slot, which
		// the keys read as plain columns. It pushes no level, so an outer
		// reference in the probe is the enclosing query's.
		return planEscapesBy(n.Outer, depth, esc) ||
			planEscapesBy(n.Inner, depth, esc) ||
			exprsHaveEscapingOuterRef(depth, esc, n.Predicate)
	}
	// Everything else is a pass-through for scoping purposes: its children
	// are evaluated in this scope, so they are walked at `depth` unchanged.
	// Children are discovered by REFLECTION rather than by an 18-arm switch
	// over the single-child containers (Aggregate, Sort, Limit, Distinct,
	// CTEScan, ...). A hand-written switch here would have to be kept in
	// step with `walkPlanExprs`, and the first version of this function got
	// exactly that wrong: it enumerated six kinds and fell through to the
	// flat fallback for `*Aggregate`, which is precisely the shape of every
	// TPC-DS CTE body -- so the fallback flattened past the binder inside
	// the body and re-reported bound probe keys as escaping (measured: the
	// TPC-DS `lateral` decline count went 1 -> 4).
	kids, ok := planChildNodes(node)
	if !ok {
		return planHasEscapingOuterRefFlat(node, depth, esc)
	}
	for _, k := range kids {
		if planEscapesBy(k, depth, esc) {
			return true
		}
	}
	return nodeOwnExprsHaveEscapingOuterRef(node, depth, esc)
}

// emptyPlanStub stands in for a child link while a node's OWN expressions
// are being walked. A nil child would make `walkPlanExprs` (or an
// `Output()` call underneath it) dereference nothing; an empty `Values`
// carries no expressions of its own and a nil schema, so it contributes
// nothing to the walk.
var emptyPlanStub Node = &Values{}

// childField is a field of a node type that has its children, one or a list.
type childField struct {
	at   int
	list bool
}

var childFields sync.Map // of reflect.Type

// childFieldsOf are the exported fields of the node type t with children. The
// others are planner bookkeeping, not plan structure.
func childFieldsOf(t reflect.Type) []childField {
	if known, ok := childFields.Load(t); ok {
		return known.([]childField)
	}
	var out []childField
	for i := range t.NumField() {
		if f := t.Field(i); f.IsExported() && (f.Type == nodeIfaceType || f.Type == nodeSliceType) {
			out = append(out, childField{i, f.Type == nodeSliceType})
		}
	}
	childFields.Store(t, out)
	return out
}

// planChildNodes returns the plan children reachable from `node` through
// its exported `Node` and `[]Node` fields. ok is false when `node` is not
// a pointer to a struct, in which case the caller keeps the conservative
// flat behaviour rather than guessing.
func planChildNodes(node Node) ([]Node, bool) {
	v := reflect.ValueOf(node)
	if v.Kind() != reflect.Ptr || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return nil, false
	}
	e := v.Elem()
	var kids []Node
	for _, c := range childFieldsOf(e.Type()) {
		f := e.Field(c.at)
		if !c.list {
			if !f.IsNil() {
				kids = append(kids, f.Interface().(Node))
			}
		} else {
			for j := 0; j < f.Len(); j++ {
				if el := f.Index(j); !el.IsNil() {
					kids = append(kids, el.Interface().(Node))
				}
			}
		}
	}
	return kids, true
}

var (
	nodeIfaceType = reflect.TypeOf((*Node)(nil)).Elem()
	nodeSliceType = reflect.TypeOf([]Node(nil))
)

// nodeOwnExprsHaveEscapingOuterRef judges the expressions `node` carries
// itself, excluding its children's. It does that by flat-walking a shallow
// COPY whose child links are stubbed out, so the expression inventory comes
// from `walkPlanExprs` -- the same switch every other reader uses -- instead
// of a second hand-written list that could drift from it.
func nodeOwnExprsHaveEscapingOuterRef(node Node, depth int, esc outerRefPred) bool {
	v := reflect.ValueOf(node)
	cp := reflect.New(v.Elem().Type())
	cp.Elem().Set(v.Elem())
	e := cp.Elem()
	for i := 0; i < e.NumField(); i++ {
		f := e.Field(i)
		if !f.CanSet() {
			continue
		}
		switch f.Type() {
		case nodeIfaceType:
			if !f.IsNil() {
				f.Set(reflect.ValueOf(emptyPlanStub))
			}
		case nodeSliceType:
			f.Set(reflect.Zero(f.Type()))
		}
	}
	stub, ok := cp.Interface().(Node)
	if !ok {
		return planHasEscapingOuterRefFlat(node, depth, esc)
	}
	return planHasEscapingOuterRefFlat(stub, depth, esc)
}

// exprsHaveEscapingOuterRef is the expression half of the structural walk:
// the references a node carries in its OWN expressions, which are evaluated
// in that node's scope and so are judged at `depth` directly.
func exprsHaveEscapingOuterRef(depth int, esc outerRefPred, exprs ...Expr) bool {
	found := false
	for _, e := range exprs {
		if e == nil || found {
			continue
		}
		// walkSameScopeExprs: walkExprTree never visits an IN list or a
		// `= ANY (…)` operand, so `mi.id IN (mo.k, 99)` read as having no
		// outer reference and its sublink was marked uncorrelated — an
		// uncorrelated ARRAY sublink is computed once per statement, so
		// every row got the first row's array (M0122-0021).
		walkSameScopeExprs(e, func(inner Expr) {
			if found {
				return
			}
			if outerRefEscapes(inner, depth, esc) {
				found = true
			}
		})
	}
	return found
}

// outerRefEscapes judges ONE expression node, and is the single place the
// level rule and the sublink recursion live so the structural walk and the
// flat fallback cannot drift apart (the sibling-paths hazard).
func outerRefEscapes(inner Expr, depth int, esc outerRefPred) bool {
	switch x := inner.(type) {
	case *OuterColumnRef:
		return esc(x, depth)
	case *MergeActionExpr, *MergeWholeRowRef, *ReturningExpr:
		return true // of the statement around
	case *SubqueryExpr:
		return x.Plan != nil && planEscapesBy(x.Plan, depth+1, esc)
	case *ArraySubqueryExpr:
		return x.Plan != nil && planEscapesBy(x.Plan, depth+1, esc)
	case *MultiAssignSubqRow:
		return x.Plan != nil && planEscapesBy(x.Plan, depth+1, esc)
	case *InExpr:
		return x.Plan != nil && planEscapesBy(x.Plan, depth+1, esc)
	case *ExistsExpr:
		return x.Plan != nil && planEscapesBy(x.Plan, depth+1, esc)
	}
	return false
}

// planHasEscapingOuterRefFlat is the conservative, binder-BLIND fallback:
// it flattens the whole subtree and reports any `OuterColumnRef` at
// `depth` or beyond, regardless of whether something inside the subtree
// binds it. It is what every node kind `planHasEscapingOuterRef` does
// not enumerate still gets, so an unknown node declines exactly as it
// did before R29 (fail-closed).
func planHasEscapingOuterRefFlat(node Node, depth int, esc outerRefPred) bool {
	found := false
	walkPlanExprs(node, func(e Expr) {
		if found {
			return
		}
		walkSameScopeExprs(e, func(inner Expr) {
			if !found && outerRefEscapes(inner, depth, esc) {
				found = true
			}
		})
	})
	return found
}

// outerRefPred judges one OuterColumnRef met at `depth` (see planEscapesBy).
type outerRefPred func(o *OuterColumnRef, depth int) bool

// outerRefReachesPast is the historical escape rule: the reference names the
// walk root's parent scope or one above it.
func outerRefReachesPast(o *OuterColumnRef, depth int) bool { return o.Level >= depth }

// planSelectWithParent plans an inner SELECT with the supplied
// resolveContext as the lexical-scope parent. Used by
// SubqueryExpr / InExpr / ExistsExpr to enable correlated
// references. The resulting plan tree may contain
// OuterColumnRef nodes that the executor resolves against its
// outer-row stack at runtime.
//
// Three channels are wired: planParent (planner-side, so
// resolveColumnRef can walk up the resolveContext chain), the
// analyzer's outer-scope channel (so the recursive
// planSelectWithParent plans an inner SELECT with the supplied
// resolveContext as the lexical-scope parent. Used by
// SubqueryExpr / InExpr / ExistsExpr / MultiAssignSubqRow to enable
// correlated subqueries.
//
// The parent is injected via the package-level planParent channel (so
// resolveColumnRef can walk up the resolveContext chain) and
// the analyzer's outer-scope channel (so the recursive
// Analyze pass that Plan() invokes also sees the outer
// scope). Both are restored on return.
//
// scope is the statement's rtableScope (A-01(ii) cut 2): the inner
// SELECT allocates its RTIDs from the SAME scope as the outer
// statement, which is what makes the ids globally unique. Threaded,
// never created here (review F1) — a nil scope falls back to the
// scope reachable from parent (the Expr-level planners pass
// rtableScopeFrom(parent)) and ultimately to RTID 0, today's
// rendering. It is NOT hung off PlannerSettings (a by-value struct
// copied at every call site — a counter there would fork), and NOT a
// package global.
//
// ps is the statement's PlannerSettings, threaded explicitly like scope.
// B-12d (take3 08 §5.1): derived-table FROM items inherit the OUTER
// statement's settings — the value arriving on planScanRangeVar's own ps
// parameter via the FROM-clause chain — so the inner join search prices
// under the session's work_mem/cost GUCs. It is resolved DIRECTLY from
// this parameter, never by reading parent (or the lateral context): `parent`
// is assigned from the package-global planParent, whose own comment records
// that it is goroutine-thread-unsafe, so a parent walk could price the inner
// query with a concurrently-planning session's GUCs — the threaded-from-wrong-
// scope bug the reverted mechanical attempt shipped (take3 08 §10.1, 04 §12.3;
// same rule as resolveContext.settings). Scalar subqueries thread the
// statement's settings by hand too (B-12f: planSubqueryExpr,
// planArraySubqueryExpr, planInExpr and planExistsExpr pass the explicit
// outer context's stamped settings; the multi-assign UPDATE site reads
// ctx.settings, stamped from the UPDATE statement's own settings).
// Set-operation operands already thread the statement's settings by hand
// (B-12e: planSelectWithSettings passes its own plannerSet to the leftmost
// branch, planSegment and SetOpOperand sites).
//
// A zero ps means the caller hosted the sublink on an unstamped
// struct-literal context (VALUES lists, SRF args, HAVING — all predate P2-01
// stamping) and folds back to the defaults: exactly today's behaviour at
// those hosts, never a zero-priced search. Same unstamped-means-default
// rule as newResolveContext and the PlannerSettings zero-value rule.
func planSelectWithParent(stmt *parser.SelectStmt, cat catalog.Catalog, parent *resolveContext, ps PlannerSettings, scope *rtableScope) (Node, error) {
	cat = withPlanState(cat) // P0-E8: idempotent; a direct caller still gets one scope below
	if ps == (PlannerSettings{}) {
		ps = DefaultPlannerSettings()
	}
	// C-19g's remainder: a NESTED planning scope forfeits the parallel
	// candidate. Not conservatism for its own sake — `parallelChildren`
	// (parallel.go) has no arm for a subquery node, so a Gather built inside a
	// subquery is invisible to the post-pass's `subtreeHasGather` stand-down,
	// and a later Gather placed above a join over that subquery would nest one
	// inside the other: N workers each launching N. The post-pass cannot see
	// into a subquery to place one either, so nothing is lost that the engine
	// could otherwise have had.
	ps.ParallelStatementOK = false
	// P0-E8: the outer context lives on the statement's planState, not a
	// package-level variable a concurrent session could swap.
	st := mustPlanState(cat)
	prevParent := st.parent
	st.parent = parent
	defer func() { st.parent = prevParent }()

	// Build the analyzer-side OuterScope chain mirroring the
	// resolveContext chain.
	if outerScope := buildAnalyzerOuterScope(parent); outerScope != nil {
		restore := analyzer.SetOuterScope(cat, outerScope)
		defer restore()
	}

	// Skip the analyzer re-pass and plan via planSelectWithSettings directly.
	// The outer statement's Plan() already analyzed the full tree
	// (including this sub-SELECT) under the correct scope (with
	// CTE names, outer relations, etc.). Re-running the analyzer
	// here would fail for CTE references (e.g. DO UPDATE SET
	// (b,a)=(SELECT ... FROM cte) where cte lives in the WITH-list scope
	// but not in the catalog). Mirrors preplanWithClause's CTE-body
	// planning pattern.
	if scope == nil {
		scope = rtableScopeFrom(parent)
	}
	return planSelectWithSettings(stmt, cat, ps, scope)
}

// buildAnalyzerOuterScope walks a resolveContext chain and
// produces the analyzer's parallel OuterScope chain so the
// recursive Analyze call sees the same outer FROM-clause
// relations the planner sees. The inner-most scope is
// returned; analyzer.SetOuterScope is the consumer.
func buildAnalyzerOuterScope(ctx *resolveContext) *analyzer.OuterScope {
	if ctx == nil || ctx.cat == nil {
		return nil
	}
	parent := buildAnalyzerOuterScope(ctx.parent)
	rels := make([]analyzer.OuterRelation, 0, len(ctx.bindings))
	for _, b := range ctx.bindings {
		if b.pulledHidden {
			continue
		}
		rels = append(rels, analyzer.OuterRelation{Table: b.table, Alias: b.alias, Scalar: b.scalar})
		for _, u := range b.usingAs {
			rels = append(rels, analyzer.OuterRelation{Table: u.table, Alias: u.table.Name, QualifiedOnly: true})
		}
	}
	// M0146-0028: a pulled-up derived table is still an outer relation by
	// name for the sublinks below this scope.
	for _, r := range ctx.pulledDerived {
		rels = append(rels, analyzer.OuterRelation{Table: pulledDerivedTable(r), Alias: r.alias})
	}
	return analyzer.NewOuterScope(ctx.cat, rels, parent)
}

// The "current outer resolveContext" planSelect seeds its top-level
// resolveContext's parent field with is the statement's planState.parent
// (planstate.go), read through planParentOf(cat). It was the package-level
// planParent, which concurrent sessions swapped under each other (P0-E8).

// isByteaColumn says that a column of the query has the type bytea.
func (ctx *resolveContext) isByteaColumn(c *parser.ColumnRef) bool {
	e, err := resolveExpr(c, ctx)
	return err == nil && strings.EqualFold(exprType(e).Name, "bytea")
}

// resolveCaseExpr translates a parser CaseExpr into a planner
// CaseExpr, recursively resolving each Operand / When / Then /
// Else expression in `ctx`.
func resolveCaseExpr(x *parser.CaseExpr, ctx *resolveContext) (Expr, error) {
	out := &CaseExpr{pos: x.Pos(), PlaceHolder: x.PlaceHolder}
	if x.Operand != nil {
		operand, err := resolveExpr(x.Operand, ctx)
		if err != nil {
			return nil, err
		}
		out.Operand = operand
	}
	for _, w := range x.Whens {
		when, err := resolveExpr(w.When, ctx)
		if err != nil {
			return nil, err
		}
		if x.Operand == nil {
			if err := coerceToBoolean(ctx.cat, &when, "CASE/WHEN"); err != nil {
				return nil, err
			}
		}
		if out.Operand != nil {
			when = typedTimestampLiteral(when, timestampLiteralType(out.Operand))
		}
		then, err := resolveExpr(w.Then, ctx)
		if err != nil {
			return nil, err
		}
		out.Whens = append(out.Whens, CaseWhen{When: when, Then: then})
	}
	if x.Else != nil {
		els, err := resolveExpr(x.Else, ctx)
		if err != nil {
			return nil, err
		}
		out.Else = els
	}
	if err := coerceCaseLiterals(ctx.cat, out); err != nil {
		return nil, err
	}
	coerceCaseOperands(out)
	return out, coerceCaseResults(ctx.cat, out)
}

// resolveExpr walks a parser.Expr and replaces ColumnRef nodes with
// indexed planner ColumnRefs. Other node types are translated 1:1.
// resolveCaseExprAfterAggregate resolves a CASE expression in the post-aggregate
// context. Each sub-expression is resolved through the aggregate surface so that
// GROUP BY key expressions inside the CASE are remapped to aggregate output
// ColumnRefs, not re-evaluated against the input schema. M0097-0035.
func resolveCaseExprAfterAggregate(x *parser.CaseExpr, agg *aggregateSurface) (Expr, error) {
	out := &CaseExpr{pos: x.Pos(), PlaceHolder: x.PlaceHolder}
	if x.Operand != nil {
		operand, err := resolveExprAfterAggregate(x.Operand, agg)
		if err != nil {
			return nil, err
		}
		out.Operand = operand
	}
	for _, w := range x.Whens {
		when, err := resolveExprAfterAggregate(w.When, agg)
		if err != nil {
			return nil, err
		}
		if x.Operand == nil {
			if err := coerceToBoolean(agg.cat, &when, "CASE/WHEN"); err != nil {
				return nil, err
			}
		}
		then, err := resolveExprAfterAggregate(w.Then, agg)
		if err != nil {
			return nil, err
		}
		out.Whens = append(out.Whens, CaseWhen{When: when, Then: then})
	}
	if x.Else != nil {
		els, err := resolveExprAfterAggregate(x.Else, agg)
		if err != nil {
			return nil, err
		}
		out.Else = els
	}
	if err := coerceCaseLiterals(agg.cat, out); err != nil {
		return nil, err
	}
	coerceCaseOperands(out)
	return out, coerceCaseResults(agg.cat, out)
}

// castTargetTakesStringLiteral says whether `cast('<string>' as T)` may be
// resolved straight to a `TypedStringLit` of type T (R34 / K45), i.e. whether
// T is one of the types for which the literal's own text IS the value's
// canonical form.
//
// Deliberately narrow: the DATE/TIME family only. That is where the estimate
// defect lives (every TPC-DS and TPC-H date bound) and where the conversion is
// plainly information-preserving — `formatExprConstant` renders
// `TypedStringLit.Value` verbatim and ANALYZE stamped the histogram from the
// same text.
//
// The numeric and integer targets are excluded ON PURPOSE even though
// `evalTypedStringLit` accepts them. Upstream flags the trap in the very
// comment this change transliterates (parse_coerce.c:238-243): a type's INPUT
// function does not behave like its CONVERSION function — "int4's typinput
// function will reject '1.2', whereas float-to-int type conversion will round
// to integer". Routing `cast('1.2' as int4)` through the literal path would
// change which of those two behaviours a query gets, so it keeps the runtime
// cast. Widening this set is a separate change with its own oracle cases.
func castTargetTakesStringLiteral(typeName string) bool {
	switch typeName {
	case "date", "time", "timetz", "timestamp", "timestamptz":
		return true
	}
	return false
}

func resolveExpr(e parser.Expr, ctx *resolveContext) (Expr, error) {
	if HasUserCasts(ctx.cat) {
		noteCatalogs(ctx)
	}
	n, err := resolveExprNode(e, ctx)
	if err == nil {
		n, err = castNode(ctx.cat, n)
	}
	if err == nil {
		deduceParams(ctx.cat, e, n)
	}
	return n, err
}

func resolveExprNode(e parser.Expr, ctx *resolveContext) (Expr, error) {
	e, err := expandRowStars(e, ctx)
	if err != nil {
		return nil, err
	}
	if rel, col, _, ok := catalog.UnreadableDefaultOf(e); ok {
		return nil, &PlanError{Code: "0A000", Message: fmt.Sprintf("the default of column \"%s\" of table %s cannot be read", col, rel),
			Hint: "Give a value for the column, or set the default again with ALTER TABLE ... ALTER COLUMN ... SET DEFAULT."}
	}
	switch x := e.(type) {
	case *starItem:
		return withPos(x.value, x.Pos()), nil
	case *parser.FieldSelect:
		r, err := resolveFieldSelect(x, ctx)
		if err != nil {
			if call := fieldFunctionOf(x, err, ctx.cat, func(a parser.Expr) (Expr, error) { return resolveExpr(a, ctx) }); call != nil {
				return resolveExpr(call, ctx)
			}
		}
		return r, err
	case *parser.IntegerConst:
		return &IntegerConst{pos: x.Pos(), Value: x.Value}, nil
	case *parser.NumericConst:
		return &NumericConst{pos: x.Pos(), Value: x.Value}, nil
	case *parser.StringConst:
		return &StringConst{pos: x.Pos(), Value: x.Value, BitString: x.BitString, Type: literalType(x.BitString)}, nil
	case *parser.TypedStringLit:
		return &TypedStringLit{pos: x.Pos(), Type: x.Type, Value: x.Value}, nil
	case *parser.IntervalLit:
		return &IntervalLit{pos: x.Pos(), Value: x.Value, Unit: x.Unit, Qualified: x.Qualified, HasPrec: x.HasPrec, Prec: x.Prec, Typmod: x.Typmod, PreComputed: x.PreComputed, PreMonths: x.PreMonths, PreDays: x.PreDays, PreMicros: x.PreMicros}, nil
	case *parser.SubqueryExpr:
		return planSubqueryExpr(x, ctx)
	case *parser.ArraySubqueryExpr:
		return planArraySubqueryExpr(x, ctx)
	case *parser.CollateExpr:
		// Pass-through: collation is preserved for mismatch detection but
		// goopg has no runtime collation enforcement. M0097-0127.
		inner, err := resolveExpr(x.Operand, ctx)
		if err != nil {
			return nil, err
		}
		return &CollateExpr{pos: x.Pos(), Operand: inner, CollationName: x.CollationName}, nil
	case *parser.InExpr:
		return planInExpr(x, ctx)
	case *parser.ExistsExpr:
		return planExistsExpr(x, ctx)
	case *parser.LikeEscapePattern:
		// Only ever appears as the Right operand of a LIKE/ILIKE BinaryOp
		// (see parser.LikeEscapePattern doc). M0134-0070.
		pat, err := resolveExpr(x.Pattern, ctx)
		if err != nil {
			return nil, err
		}
		esc, err := resolveExpr(x.Escape, ctx)
		if err != nil {
			return nil, err
		}
		return &LikeEscapePattern{pos: x.Pos(), Pattern: pat, Escape: esc}, nil
	case *parser.RowExpr:
		elems := make([]Expr, len(x.Elems))
		types := make([]catalog.Type, len(x.Elems))
		for i, elem := range x.Elems {
			re, err := resolveExpr(elem, ctx)
			if err != nil {
				return nil, err
			}
			elems[i] = re
			types[i] = exprType(re)
		}
		return &RowExpr{pos: x.Pos(), Elems: elems, Types: types, Constructor: true}, nil
	case *parser.ExtractExpr:
		src, err := resolveExpr(x.Source, ctx)
		if err != nil {
			return nil, err
		}
		e := &ExtractExpr{pos: x.Pos(), Field: x.Field, Source: src, SourceTypeName: exprType(src).Name}
		return e, checkExtract(e, ctx.cat)
	case *parser.NullConst:
		return &NullConst{pos: x.Pos(), Type: unknownType()}, nil
	case *parser.BooleanConst:
		return &BooleanConst{pos: x.Pos(), Value: x.Value}, nil
	case *parser.ParamRef:
		return newParam(x, ctx.cat), nil
	case *parser.CaseExpr:
		return resolveCaseExpr(x, ctx)
	case *parser.ColumnRef:
		r, err := resolveColumnRef(x, ctx)
		if err != nil && x.Table != "" {
			if call := rowFunctionOf(x, err, ctx); call != nil {
				return resolveExpr(call, ctx)
			}
		}
		return r, err
	case *parser.BinaryOp:
		if tree, err := rowComparisonAsBooleanTree(x); err != nil {
			return nil, err
		} else if tree != nil {
			return resolveExpr(tree, ctx)
		}
		l, err := resolveExpr(x.Left, ctx)
		if err != nil {
			return nil, err
		}
		r, err := resolveExpr(x.Right, ctx)
		if err != nil {
			return nil, err
		}
		if e, ok, err := resolveOverloadedOperator(ctx.cat, x.Pos(), x.Op, l, r); ok || err != nil {
			return e, err
		}
		if err := checkArrayOperator(ctx.cat, x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		}
		if ok, err := markRowCompareSublink(ctx.cat, x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			// No operand coercion: the row is compared element by element.
			return &BinaryOp{pos: x.Pos(), Op: x.Op, Left: l, Right: r}, nil
		}
		l, r = overBaseType(ctx.cat, l), overBaseType(ctx.cat, r)
		if err := coerceLiterals(ctx.cat, x.Pos(), operatorName(x.Op), &l, &r); err != nil {
			return nil, err
		}
		// For comparisons involving a `name` type, coerce the non-name side
		// to "name" so the executor truncates it to 63 chars (NAMEDATALEN-1),
		// matching PostgreSQL's namecmp() semantics. M0097-0003.
		//
		// For comparisons involving a user-defined type (enum, domain) on one
		// side and a string literal on the other, coerce the string to the
		// user-defined type so the executor's evalCast converts it to KindEnum
		// (with correct sort order) before comparison. Without this, enum
		// comparisons like col > 'yellow' compare labels alphabetically instead
		// of by declaration order. M0097-enum-cmp.
		switch x.Op {
		case parser.OpContains, parser.OpContainedBy, parser.OpOverlap:
			l, r = coerceArrayLiterals(l, r)
		case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
			l, r = coerceComparisonOperands(l, r)
			lt, rt := exprType(l), exprType(r)
			if isArrayType(lt) || isArrayType(rt) {
				// The analyzer has converted the literal; its type is not text and
				// not a user's, and a cast of the column would hide its indexes.
			} else if lt.Name == "name" && rt.Name != "name" && isTextLikePlannerType(rt.Name) && commonTypeCanonical(rt.Name) != "bpchar" {
				r = &CastExpr{pos: x.Pos(), Operand: r, TargetType: "name"}
			} else if rt.Name == "name" && lt.Name != "name" && isTextLikePlannerType(lt.Name) && commonTypeCanonical(lt.Name) != "bpchar" {
				l = &CastExpr{pos: x.Pos(), Operand: l, TargetType: "name"}
			} else if lt.Name == "money" && rt.Name != "money" && isTextLikePlannerType(rt.Name) {
				// A literal compared with a money column is cash_in'd, as PG
				// resolves the unknown literal to money. M0149-0001k1.
				r = &CastExpr{pos: x.Pos(), Operand: r, TargetType: "money"}
			} else if rt.Name == "money" && lt.Name != "money" && isTextLikePlannerType(lt.Name) {
				l = &CastExpr{pos: x.Pos(), Operand: l, TargetType: "money"}
			} else if isUserDefinedPlannerType(lt.Name) && isTextLikePlannerType(rt.Name) {
				r = &CastExpr{pos: x.Pos(), Operand: r, TargetType: lt.Name}
			} else if isTextLikePlannerType(lt.Name) && isUserDefinedPlannerType(rt.Name) {
				l = &CastExpr{pos: x.Pos(), Operand: l, TargetType: rt.Name}
			}
		}
		if fc, ok := bitStringOpCall(x.Pos(), x.Op, l, r); ok {
			return fc, nil
		}
		if fc, ok := moneyArithCall(x.Pos(), x.Op, l, r); ok {
			return fc, nil
		}
		if e, ok, err := timeArithCall(x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			return e, nil
		}
		if e, ok, err := dateTimeLiteralCall(x.Pos(), x.Op, l, r); err != nil {
			return nil, err
		} else if ok {
			return e, nil
		}
		if e, ok := rangeOpCall(ctx.cat, x.Pos(), x.Op, l, r); ok {
			return e, nil
		}
		if x.Op == parser.OpConcat {
			l, r = coerceArrayLiterals(moneyConcatOperand(l), moneyConcatOperand(r))
		}
		l, r = coerceArithmeticOperands(x.Op, l, r)
		node := &BinaryOp{pos: x.Pos(), Op: x.Op, Left: l, Right: r}
		switch x.Op {
		case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod,
			parser.OpBitAnd, parser.OpBitOr, parser.OpBitXor, parser.OpBitShiftLeft, parser.OpBitShiftRight:
			// Set ResultType for overflow checking in the executor. M0097-0003.
			node.ResultType = exprType(node).Name
		}
		return node, nil
	case *parser.UnaryOp:
		op, err := resolveExpr(x.Operand, ctx)
		if err != nil {
			return nil, err
		}
		if e, ok, err := resolveOverloadedOperator(ctx.cat, x.Pos(), x.Op, op); ok || err != nil {
			return e, err
		}
		if op, err = unaryOperand(ctx.cat, x.Pos(), x.Op, op); err != nil {
			return nil, err
		}
		op = overBaseType(ctx.cat, op)
		if x.Op == parser.OpBitNot && isBitStringType(exprType(op)) {
			return &FuncCall{pos: x.Pos(), Name: "bitnot", Args: []Expr{op}, ReturnType: "bit", Operator: "~"}, nil
		}
		return &UnaryOp{pos: x.Pos(), Op: x.Op, Operand: op}, nil
	case *parser.FuncCall:
		if x.SQLSyntax && x.Name.Name == "nextval" {
			call := *x
			call.SQLSyntax = false
			n, err := resolveExprNode(&call, ctx)
			if next, ok := n.(*FuncCall); ok {
				next.Identity = true
			}
			return n, err
		}
		// merge_action() is only valid in MERGE RETURNING context. M0100-0007.
		if strings.EqualFold(x.Name.String(), "merge_action") && len(x.Args) == 0 && !x.Star && ctx.inMergeReturning() {
			return &MergeActionExpr{pos: x.Pos()}, nil
		}
		if x.Over != nil {
			return nil, &PlanError{Pos: x.Pos(), Code: "0A000", Message: "window functions must be planned via WindowAgg"}
		}
		if isAggCall(x, ctx.cat) {
			if r, err := resolveOuterAgg(x, ctx); r != nil || err != nil {
				return r, err
			}
		}
		if e, ok, err := resolveRoutineCall(ctx.cat, x, func(a parser.Expr) (Expr, error) { return resolveExpr(a, ctx) }); ok || err != nil {
			return e, err
		}
		x = systemCall(x)
		// pg_typeof(expr) returns the static type of its argument. Fold it at
		// plan time by replacing the arg with a StringConst holding the type name,
		// while keeping the FuncCall wrapper so the column label stays "pg_typeof".
		// This ensures pg_typeof(user_agg(...)) returns the aggregate's declared
		// return type rather than the runtime datum kind. M0097-0035.
		if strings.ToLower(x.Name.String()) == "pg_typeof" && len(x.Args) == 1 {
			arg, err := resolveExpr(x.Args[0], ctx)
			if err != nil {
				return nil, err
			}
			return foldPgTypeof(x.Pos(), arg), nil
		}
		// pg_collation_for(expr): PostgreSQL resolves the collation OID during
		// parse analysis (exprCollation), so the result is a static property of
		// the argument's declared type/collation, never row data. Fold it here
		// for the same reason as pg_typeof above — goopg's executor has no
		// per-row expression-collation model to consult. Oracle:
		// postgres/src/backend/utils/adt/misc.c pg_collation_for. M0122-0005.
		if strings.ToLower(x.Name.String()) == "pg_collation_for" && len(x.Args) == 1 {
			// Ordered-set aggregate (WITHIN GROUP) collation merge, on the RAW
			// argument, ahead of the generic resolveExpr(x.Args[0], ctx) below --
			// this is the aggregate-free sibling of resolveExprAfterAggregate's
			// pg_collation_for branch (post-aggregate queries, where the
			// WITHIN GROUP call itself makes the target an aggregate and routes
			// resolution there instead of here). Keep both in agreement on
			// foldPgCollationForWithinGroup's rules. M0134-0001 S20; see
			// docs/design/0134-0001-p8-ordered-set-agg-collation.md.
			if result, ok := foldPgCollationForWithinGroup(x.Args[0], ctx.cat, ctx, x.Pos()); ok {
				return &FuncCall{pos: x.Pos(), Name: "pg_collation_for", Args: []Expr{result}}, nil
			}
			arg, err := resolveExpr(x.Args[0], ctx)
			if err != nil {
				return nil, err
			}
			result, perr := foldPgCollationFor(arg, ctx.cat, ctx, x.Pos())
			if perr != nil {
				return nil, perr
			}
			return &FuncCall{pos: x.Pos(), Name: "pg_collation_for", Args: []Expr{result}}, nil
		}
		// to_hex(int)/to_bin(int)/to_oct(int): PG dispatches each to distinct
		// 32-bit/64-bit overloads (varlena.c:5190-5267) whose two's-complement
		// zero-extension width differs for negative arguments. Resolve the
		// arg's static type here (plan time) and stamp the chosen width onto
		// ArgWidth so the executor can pick uint32 vs uint64 zero-extension.
		// Bare integer literals default to the int4/32-bit overload,
		// mirroring the generate_series literal carve-out above: exprType
		// always types an untyped integer literal as int8, which would
		// otherwise mis-resolve to_hex(-1234)/to_bin(-1234)/to_oct(-1234)
		// (no cast) into the int8/64-bit path.
		if (strings.EqualFold(x.Name.String(), "to_hex") || strings.EqualFold(x.Name.String(), "to_bin") || strings.EqualFold(x.Name.String(), "to_oct")) && len(x.Args) == 1 {
			fname := strings.ToLower(x.Name.String())
			resolvedArg, err := resolveExpr(x.Args[0], ctx)
			if err != nil {
				return nil, err
			}
			at := exprType(resolvedArg).Name
			isLit := false
			if _, ok := resolvedArg.(*IntegerConst); ok {
				isLit = true
			} else if negArg, ok := resolvedArg.(*UnaryOp); ok && negArg.Op == parser.OpUnaryNeg {
				// Negation of a bare literal (e.g. `-1234`) is still an untyped
				// literal in PG's typing rules — parse analysis folds unary
				// minus over a numeric constant rather than typing it via the
				// int8 default. Without unwrapping this, `to_hex(-1234)`
				// (Op=OpUnaryNeg wrapping IntegerConst) would fall through to
				// the int8/16-hex-char path instead of int4/8-hex-char.
				if _, ok := negArg.Operand.(*IntegerConst); ok {
					isLit = true
				}
			}
			width := "int4"
			if !isLit {
				if strings.EqualFold(at, "int8") || strings.EqualFold(at, "bigint") {
					width = "int8"
				}
			}
			return &FuncCall{pos: x.Pos(), Name: fname, Args: []Expr{resolvedArg}, ArgWidth: width}, nil
		}
		args := make([]Expr, 0, len(x.Args))
		for _, a := range x.Args {
			pa, err := resolveExpr(a, ctx)
			if err != nil {
				return nil, err
			}
			args = append(args, pa)
		}
		varExp := false
		for _, v := range x.Variadic {
			if v {
				varExp = true
				break
			}
		}
		if x.Operator != nil {
			return resolveNamedOperator(ctx.cat, x.Pos(), *x.Operator, args)
		}
		fc := &FuncCall{pos: x.Pos(), Name: x.Name.String(), Args: args, Star: x.Star, Variadic: varExp}
		bitStringFuncOverload(fc)
		rangeBoundCall(fc, ctx.cat)
		if err := resolveMathCall(fc, x, ctx.cat); err != nil {
			return nil, err
		}
		if err := coerceCommonArgs(ctx.cat, fc); err != nil {
			return nil, err
		}
		regconfigArg(fc)
		if err := jsonFunctionArgs(fc, x, func(e parser.Expr) (Expr, error) { return resolveExpr(e, ctx) }); err != nil {
			return nil, err
		}
		return fc, nil
	case *parser.StarExpr:
		// Unqualified * is not valid in expression context. A qualified t.* is a
		// whole-row variable reference (e.g. `WHERE i.* != excluded.*`) — expand
		// it to a RowExpr so the executor can evaluate row comparisons.
		if x.Table == "" && x.Schema == "" {
			return nil, &PlanError{Pos: x.Pos(), Code: "42601", Message: "'*' is not allowed here"}
		}
		return wholeRowOfStar(x, ctx)
	case *parser.CastExpr:
		if e, err := castArrayConstructor(ctx.cat, x, func(e parser.Expr) (Expr, error) { return resolveExpr(e, ctx) }); e != nil || err != nil {
			return e, err
		}
		// M0097-0003: emit CastExpr so the executor can coerce at runtime.
		operand, err := resolveExpr(x.Operand, ctx)
		if err != nil {
			return nil, err
		}
		typeName := castTypeName(ctx.cat, x.Type)
		typmod := encodeTypmod(typeName, x.Typmods)
		// R34 / K45: a cast whose operand is an UNTYPED string literal is
		// resolved to a typed literal here, not left as a runtime cast.
		//
		// This is `coerce_type`'s unknown-Const arm (parse_coerce.c:232-250):
		// "Input is a string constant with previously undetermined type.
		// Apply the target type's typinput function to it to produce a
		// constant of the target type." PG therefore never presents a cast
		// node to its planner for this shape, and its EXPLAIN prints
		// `'2000-08-19'::date` — a Const.
		//
		// goopg did leave a `*CastExpr`, and `selectivity.go`'s
		// `isConstExpr` admits five literal kinds but NOT `*CastExpr`, so a
		// cast bound silently skipped the histogram and took the DEFAULT
		// range selectivity. Measured on the TPC-DS SF0.5 clone,
		// `d_date between cast(..) and cast(..)`: 8116 rows estimated
		// against PG's 14 (15 actual); TPC-H's `l_shipdate <= cast(..)`
		// gave 2,000,418 = 6,001,215/3 exactly — the 0.3333 default.
		//
		// `TypedStringLit` is the node the `DATE 'x'` spelling already
		// produces, and it is what makes this safe rather than a new
		// evaluation: nothing is computed at plan time (PG's own comment
		// notes typinput may be non-immutable — `date_in` is STABLE — and
		// that it would rather defer, but cannot represent the call), the
		// value string is carried through unchanged, and
		// `formatExprConstant` renders it byte-equal to what ANALYZE
		// stamped into the histogram.
		//
		// Restricted to a BARE string literal operand: a cast over anything
		// else (including an already-typed literal, where the target type's
		// input function is NOT the right conversion — upstream's note that
		// int4's typinput rejects "1.2" while float->int rounds) keeps the
		// runtime cast.
		if lit, isStr := operand.(*StringConst); isStr && typmod == 0 {
			if castTargetTakesStringLiteral(typeName) {
				// coerce_type reports a bad literal at the literal, not at the
				// "::" that follows it.
				return &TypedStringLit{pos: lit.Pos(), Type: typeName, Value: lit.Value}, nil
			}
		}
		return resolveCast(ctx.cat, x.Pos(), operand, typeName, typmod)
	case *parser.IsNullExpr:
		operand, err := resolveExpr(x.Operand, ctx)
		if err != nil {
			return nil, err
		}
		return &IsNullExpr{pos: x.Pos(), Operand: operand, Negated: x.Negated}, nil
	case *parser.IsBoolExpr:
		// IS [NOT] TRUE/FALSE/UNKNOWN. M0097-0003.
		operand, err := resolveExpr(x.Operand, ctx)
		if err != nil {
			return nil, err
		}
		return &IsBoolExpr{pos: x.Pos(), Operand: operand, TestTrue: x.TestTrue, TestFalse: x.TestFalse, Negated: x.Negated}, nil
	case *parser.IsDistinctFromExpr:
		if tree, err := rowComparisonAsBooleanTree(x); err != nil {
			return nil, err
		} else if tree != nil {
			return resolveExpr(tree, ctx)
		}
		lv, err := resolveExpr(x.Left, ctx)
		if err != nil {
			return nil, err
		}
		rv, err := resolveExpr(x.Right, ctx)
		if err != nil {
			return nil, err
		}
		if err := checkArrayOperator(ctx.cat, x.Pos(), parser.OpEq, lv, rv); err != nil {
			return nil, err
		}
		if err := coerceDistinct(ctx.cat, x.Pos(), &lv, &rv); err != nil {
			return nil, err
		}
		lv, rv = coerceComparisonOperands(lv, rv)
		return newIsDistinct(x.Pos(), lv, rv, x.Negated), nil
	case *parser.ArraySubscriptExpr:
		return subscriptExpr(x, ctx.cat, func(e parser.Expr) (Expr, error) { return resolveExpr(e, ctx) })
	case *parser.ArrayConstructorExpr:
		// ARRAY[e1, e2, ...] constructor — resolve each element and convert to
		// array_construct so the executor formats the result as {v1,v2,...}. M0097-0042.
		args := make([]Expr, len(x.Elements))
		for i, e := range x.Elements {
			r, err := resolveExpr(e, ctx)
			if err != nil {
				return nil, err
			}
			args[i] = r
		}
		fc := &FuncCall{pos: x.Pos(), Name: "array_construct", Args: args}
		return fc, coerceCommonArgs(ctx.cat, fc)
	case *parser.GroupingCall:
		if r, err := resolveOuterAgg(x, ctx); r != nil || err != nil {
			return r, err
		}
		return nil, &PlanError{Pos: x.Pos(), Code: "42803", Message: "arguments to GROUPING must be grouping expressions of the associated query level"}
	}
	if _, ok := e.(*parser.DefaultMarker); ok {
		return nil, &PlanError{Pos: e.Pos(), Code: "42601", Message: "DEFAULT is not allowed in this context"}
	}
	return nil, &PlanError{Pos: e.Pos(), Code: "0A000", Message: fmt.Sprintf("unsupported expression %T", e)}
}

func resolveColumnRef(x *parser.ColumnRef, ctx *resolveContext) (Expr, error) {
	// Walk the lexical scope chain. level=0 is the local
	// resolveContext; level=N is N parents up — matches
	// upstream's Var.varlevelsup. Found-but-ambiguous in the
	// local scope is an error; ambiguity at a parent level
	// shadows the further parents (no error). Found at parent
	// level produces an OuterColumnRef.
	//
	// lateralSibling contexts (horizontal FROM-clause scope extensions)
	// do NOT increment the level because they correspond to the same
	// outer-row push as their parent — only real correlated-subquery
	// boundaries (planSelectWithParent calls) push to OuterRows. M0097-0065.
	level := 0
	for cur := ctx; cur != nil; cur = cur.parent {
		ref, ok, err := resolveColumnRefAt(x, cur, level)
		if err != nil {
			return nil, err
		}
		if ok {
			return groupedOuterRef(ref, x, cur, level)
		}
		if !cur.lateralSibling {
			level++
		}
	}
	// A bare name that is no column at any level may name a relation: a
	// whole-row reference, innermost level first (transformColumnRef's
	// refnameNamespaceItem fallback, after colNameToVar). M0146-0047c.
	if x.Table == "" && x.Schema == "" {
		level = 0
		for cur := ctx; cur != nil; cur = cur.parent {
			if len(cur.bindings) > 0 {
				ref, ok, err := resolveWholeRowAt(x, cur, level)
				if err != nil {
					return nil, err
				}
				if ok {
					return groupedOuterRef(ref, x, cur, level)
				}
			}
			if !cur.lateralSibling {
				level++
			}
		}
	}
	if x.Table != "" {
		known := false
		for cur := ctx; cur != nil; cur = cur.parent {
			known = known || slices.ContainsFunc(cur.bindings, func(b rangeBinding) bool { return bindingMatchesRelation(b, x.Table, x.Schema) })
		}
		if !known {
			return nil, errorMissingRTEPlan(x.Pos(), x.Schema, x.Table, ctx)
		}
	}
	pe := &PlanError{Pos: x.Pos(), Code: "42703", Message: fmt.Sprintf("column %q does not exist", x.Column)}
	// Unqualified miss: PG's errorMissingColumn (parse_relation.c) still
	// scans the local FROM-clause namespace for a near-miss and hints with
	// the RTE-qualified name of the match, even though the original
	// reference carried no qualifier — e.g. `SELECT real_nam` against
	// `FROM t AS x(real_name)` hints `"x.real_name"`. M0134-0120.
	if x.Table == "" && x.Schema == "" {
		if hint := suggestColumnHintAllBindings(ctx, x.Column); hint != "" {
			pe.Hint = hint
		}
	}
	return nil, pe
}

// suggestColumnHintAllBindings scans the local (non-qualifiedOnly) FROM-clause
// bindings of ctx for a column whose name is within edit distance 1 of want,
// returning the first match's suggestColumnHint text (qualified with the
// binding's alias, or its underlying table name when unaliased). Returns ""
// when nothing close enough is found. M0134-0120.
func suggestColumnHintAllBindings(ctx *resolveContext, want string) string {
	for _, b := range ctx.bindings {
		if b.qualifiedOnly || b.pulledHidden {
			continue
		}
		qualifier := b.alias
		if qualifier == "" {
			qualifier = b.table.Name
		}
		if hint := suggestColumnHint(b.table.Columns, qualifier, want); hint != "" {
			return hint
		}
	}
	return ""
}

// resolveColumnRefAt tries to resolve x against a single
// resolveContext level. Returns (nil, false, nil) on miss so
// the caller walks up; (expr, true, nil) on hit; or an error
// for in-scope ambiguity / missing-FROM diagnostics.
// columnDomainTypeOID is the pg_type OID a table column is declared as when
// that type is a domain: the domain itself, or the domain's array type for a
// `d[]` column. 0 for any other column. PG's Var carries the attribute's
// atttypid, which for such a column is the domain (or its array type); goopg
// resolves the column's Type to the base and keeps the domain spelling in
// DeclaredTypeName. M0149-0001h1a41.
func columnDomainTypeOID(cat catalog.Catalog, tbl *catalog.Table, c catalog.Column) (typ, elem uint32) {
	d, array := columnDomain(cat, tbl, c)
	switch {
	case d == nil:
		return 0, 0
	case array:
		return d.ArrayOID, d.OID
	}
	return d.OID, 0
}

// columnDomain is the domain that c is of, or, if array, an array of.
func columnDomain(cat catalog.Catalog, tbl *catalog.Table, c catalog.Column) (d *catalog.Domain, array bool) {
	if c.DeclaredTypeName == "" || tbl == nil {
		return nil, false
	}
	im := inMemoryCat(cat)
	if im == nil {
		return nil, false
	}
	name := strings.TrimSpace(c.DeclaredTypeName)
	isArray := c.Type.IsArray
	if i := strings.IndexByte(name, '['); i >= 0 {
		name, isArray = strings.TrimSpace(name[:i]), true
	}
	if i := strings.IndexByte(name, '('); i >= 0 {
		name = strings.TrimSpace(name[:i])
	}
	name = strings.Trim(name, `"`)
	// With the database: a lookup without one does not know qualified names.
	d, ok := im.LookupDomain(name, tbl.DBOid)
	if !ok || d == nil {
		return nil, false
	}
	return d, isArray && !(c.Type.IsArray && !im.IsArrayOfDomain(c.Type, d, tbl.DBOid))
}

// declaredDomainTypeOID is the domain type pg_typeof reports for e: a
// reference to a column declared over a domain, or one element or a slice
// of a domain-array column (SubscriptingRef's refrestype is the element
// type, its refcontainertype for a slice). 0 when e's type is not a domain.
// M0149-0001h1a41.
func declaredDomainTypeOID(e Expr) uint32 {
	if typ, _ := refDomainOIDs(e); typ != 0 {
		return typ
	}
	fc, ok := e.(*FuncCall)
	if !ok || len(fc.Args) == 0 {
		return 0
	}
	typ, elem := refDomainOIDs(fc.Args[0])
	if elem == 0 {
		return 0
	}
	if fc.Name == "array_subscript" {
		return elem
	}
	if fc.Name == "array_slice" {
		return typ
	}
	return 0
}

// refDomainOIDs reads DomainTypeOID / DomainElemOID off a column reference
// (local or outer); zeros for any other expression. It inspects only the
// node itself, not a tree. M0149-0001h1a41.
func refDomainOIDs(e Expr) (typ, elem uint32) {
	if c, ok := e.(*ColumnRef); ok {
		return c.DomainTypeOID, c.DomainElemOID
	}
	if c, ok := e.(*OuterColumnRef); ok {
		return c.DomainTypeOID, c.DomainElemOID
	}
	return 0, 0
}

func resolveColumnRefAt(x *parser.ColumnRef, ctx *resolveContext, level int) (Expr, bool, error) {
	if len(ctx.bindings) == 0 {
		// No table bindings — the only resolvable references are unqualified
		// column names that appear in ctx.schema. This case arises in
		// wrapSetOpSortLimit, where ORDER BY references the set-op's output
		// columns by name (e.g. `SELECT q1,q2 … EXCEPT … ORDER BY q2,q1`).
		// Qualified references (x.Table != "") cannot be resolved without a
		// binding, so we return not-found. M0097-0042.
		if x.Table == "" && x.Schema == "" {
			for i, col := range ctx.schema {
				if col.Name == x.Column {
					if level == 0 {
						return &ColumnRef{pos: x.Pos(), Index: i, Name: col.Name, Type: col.Type}, true, nil
					}
					return &OuterColumnRef{pos: x.Pos(), Level: level, Index: i, Name: col.Name, Type: col.Type}, true, nil
				}
			}
		}
		return nil, false, nil
	}

	if x.Table != "" || x.Schema != "" {
		matches := make([]rangeBinding, 0, 1)
		var deferredBlockErr *PlanError
		for _, b := range ctx.bindings {
			if b.pulledHidden {
				continue
			}
			if b.qualifiedOnly {
				// Pseudo-tables (e.g. ON CONFLICT's `excluded`) reach name
				// resolution only via their alias.
				if b.alias != "" && x.Table == b.alias &&
					(x.Schema == "" || b.table.InSchema(x.Schema)) {
					matches = append(matches, b)
				}
				continue
			}
			// When blockOriginalName is set (DELETE FROM t AS a), using the
			// original table name produces the PostgreSQL-compatible error with
			// a hint. M0097-0003.
			// Defer the error so that a qualifiedOnly binding (e.g. the ON
			// CONFLICT `excluded` pseudo-table) can still match first.
			if b.blockOriginalName && b.alias != "" &&
				x.Table == b.table.Name {
				deferredBlockErr = &PlanError{
					Pos: x.Pos(),
					// 42P01, not 42712: upstream raises this from
					// errorMissingRTE() with ERRCODE_UNDEFINED_TABLE.
					Code: "42P01",
					Message: fmt.Sprintf("invalid reference to FROM-clause entry for table %q",
						b.table.Name),
					Hint: fmt.Sprintf("Perhaps you meant to reference the table alias %q.", b.alias),
				}
				continue
			}
			if bindingMatchesRelation(b, x.Table, x.Schema) {
				matches = append(matches, b)
			}
		}
		// M0146-0028: a pulled-up derived table answers to its alias.
		if r := pulledDerivedAliasMatches(ctx, x.Table, x.Schema); r != nil {
			if len(matches) > 0 {
				return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("table reference %q is ambiguous", x.Table)}
			}
			if refs := resolvePulledDerivedColumn(x, ctx, level); len(refs) == 1 {
				return refs[0], true, nil
			} else if len(refs) > 1 {
				return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", x.Column)}
			}
			pe := &PlanError{Pos: x.Pos(), Code: "42703", Message: fmt.Sprintf("column %s.%s does not exist", r.alias, x.Column)}
			if hint := suggestColumnHint(pulledDerivedTable(r).Columns, r.alias, x.Column); hint != "" {
				pe.Hint = hint
			}
			return nil, false, pe
		}
		if u, at := usingAliasOf(ctx, x.Table, x.Schema); u != nil && len(matches) == 0 {
			for i, c := range u.table.Columns {
				if c.Name == x.Column {
					return shiftMergedColumn(u.cols[i], at, level), true, nil
				}
			}
			return nil, false, &PlanError{Pos: x.Pos(), Code: "42703", Message: fmt.Sprintf("column %s.%s does not exist", u.table.Name, x.Column)}
		}
		if len(matches) == 0 {
			if deferredBlockErr != nil {
				return nil, false, deferredBlockErr
			}
			// Not in this level — caller walks up.
			return nil, false, nil
		}
		if len(matches) > 1 {
			return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("table reference %q is ambiguous", x.Table)}
		}
		b := matches[0]
		// notReferenceable bindings are in scope only to provide a
		// better error — any actual reference must be rejected.
		if b.notReferenceable {
			qualifier := b.alias
			if qualifier == "" {
				qualifier = b.table.Name
			}
			return nil, false, &PlanError{
				Pos:     x.Pos(),
				Code:    "42P01",
				Message: fmt.Sprintf("invalid reference to FROM-clause entry for table %q", qualifier),
				Detail:  fmt.Sprintf("There is an entry for table %q, but it cannot be referenced from this part of the query.", qualifier),
			}
		}
		for i, c := range b.table.Columns {
			if c.Name == x.Column {
				if slices.ContainsFunc(b.table.Columns[i+1:], func(o catalog.Column) bool { return o.Name == c.Name }) {
					return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", x.Column)}
				}
				idx := b.offset + i
				if level == 0 {
					dom, elem := columnDomainTypeOID(ctx.cat, b.table, c)
					return &ColumnRef{pos: x.Pos(), Index: idx, Name: b.columnName(i), Type: c.Type, SourceTableIdx: b.sourceIdx, DomainTypeOID: dom, DomainElemOID: elem}, true, nil
				}
				dom, elem := columnDomainTypeOID(ctx.cat, b.table, c)
				return &OuterColumnRef{pos: x.Pos(), Level: level, Index: idx, Name: b.columnName(i), Type: c.Type, SourceTableIdx: b.sourceIdx, Column: b.storedColumn(i), DomainTypeOID: dom, DomainElemOID: elem}, true, nil
			}
		}
		if e, err := b.viewColumnNamed(x.Column, ctx, level); e != nil || err != nil {
			return e, e != nil, err
		}
		if _, is := catalog.SystemColumnType(x.Column); is && bindingIsRelation(b) {
			e, err := resolveSystemColumn(x.Column, b, level, x.Pos())
			return e, err == nil, err
		}
		// The qualifier matched a binding at this level but the
		// column didn't — that's a hard error (no point walking
		// up; an outer-scope `t.c` for a different `t` would be
		// caught by the qualifier mismatch instead).
		// Use the qualified "table.col" format to match PG's output.
		qualifier := b.alias
		if qualifier == "" {
			qualifier = b.table.Name
		}
		pe := &PlanError{
			Pos:     x.Pos(),
			Code:    "42703",
			Message: fmt.Sprintf("column %s.%s does not exist", qualifier, x.Column),
		}
		if hint := suggestColumnHint(b.table.Columns, qualifier, x.Column); hint != "" {
			pe.Hint = hint
		}
		return nil, false, pe
	}

	var found Expr
	for _, b := range ctx.bindings {
		if b.qualifiedOnly || b.pulledHidden {
			continue
		}
		for i, c := range b.table.Columns {

			if c.Name != x.Column {
				continue
			}
			// Skip USING-hidden columns: the other side's column is the
			// canonical one. M0097-0003.
			hidden := false
			for _, uh := range b.usingHidden {
				if uh == c.Name {
					hidden = true
					break
				}
			}
			if hidden {
				continue
			}
			idx := b.offset + i
			if found != nil {
				return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", x.Column)}
			}
			if found = b.mergedAt(i, level); found != nil {
				continue
			}
			dom, elem := columnDomainTypeOID(ctx.cat, b.table, c)
			if level == 0 {
				found = &ColumnRef{pos: x.Pos(), Index: idx, Name: b.columnName(i), Type: c.Type, SourceTableIdx: b.sourceIdx, DomainTypeOID: dom, DomainElemOID: elem}
			} else {
				found = &OuterColumnRef{pos: x.Pos(), Level: level, Index: idx, Name: b.columnName(i), Type: c.Type, SourceTableIdx: b.sourceIdx, Column: b.storedColumn(i), DomainTypeOID: dom, DomainElemOID: elem}
			}
		}
		e, err := b.viewColumnNamed(x.Column, ctx, level)
		if err != nil {
			return nil, false, err
		}
		if e != nil && found != nil {
			return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", x.Column)}
		}
		if e != nil {
			found = e
		}
	}
	// M0146-0028: the outputs of pulled-up derived tables are unqualified
	// names of this level too, ambiguous with each other and with the
	// bindings' own columns exactly as the derived leaves were.
	if refs := resolvePulledDerivedColumn(x, ctx, level); len(refs) > 0 {
		if found != nil || len(refs) > 1 {
			return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", x.Column)}
		}
		found = refs[0]
	}
	// An unqualified system column is ambiguous if more than one relation could
	// supply it.
	if _, is := catalog.SystemColumnType(x.Column); found == nil && is {
		var matchB *rangeBinding
		for i := range ctx.bindings {
			if ctx.bindings[i].qualifiedOnly || ctx.bindings[i].pulledHidden || !bindingIsRelation(ctx.bindings[i]) {
				continue
			}
			if matchB != nil {
				return nil, false, &PlanError{Pos: x.Pos(), Code: "42702", Message: fmt.Sprintf("column reference %q is ambiguous", x.Column)}
			}
			matchB = &ctx.bindings[i]
		}
		if matchB != nil {
			e, err := resolveSystemColumn(x.Column, *matchB, level, x.Pos())
			return e, err == nil, err
		}
	}
	if found != nil {
		return found, true, nil
	}
	return nil, false, nil
}

// resolveWholeRowAt resolves an unqualified name as a whole-row reference to
// a relation of one resolveContext level — PG's refnameNamespaceItem fallback
// in transformColumnRef. resolveColumnRef calls it only after the name has
// failed to resolve as a COLUMN at every level (colNameToVar searches all of
// them first), so a column of an outer query wins over a local relation of
// the same name (M0146-0047c).
func resolveWholeRowAt(x *parser.ColumnRef, ctx *resolveContext, level int) (Expr, bool, error) {
	// Whole-row variable: unqualified column name matches a binding alias → composite row.
	// E.g. `select foo from (select 1) as foo` returns `(1)`. M0097-0020.
	// qualifiedOnly bindings (e.g. MERGE RETURNING `old`/`new`) also match here
	// by alias so that bare `old`/`new` produce a composite row value. M0100-0007.
	for _, b := range ctx.bindings {
		if b.notReferenceable || b.pulledHidden {
			continue
		}
		name := b.alias
		if name == "" {
			if b.qualifiedOnly {
				continue // qualifiedOnly with no alias cannot be a whole-row ref
			}
			name = b.table.Name
		}
		if x.Column != name {
			continue
		}
		row, err := b.wholeRow(x.Pos(), ctx, level)
		return row, err == nil, err
	}
	if u, at := usingAliasOf(ctx, x.Column, ""); u != nil {
		// The alias of a join is a row of its columns, no relation's (flatten_join_alias_vars).
		row := &RowExpr{pos: x.Pos(), NotNullElem: -1, Pulled: true}
		for i, c := range u.table.Columns {
			row.FieldNames = append(row.FieldNames, c.Name)
			row.Elems = append(row.Elems, shiftMergedColumn(u.cols[i], at, level))
			row.Types = append(row.Types, c.Type)
		}
		return row, true, nil
	}
	// M0146-0028: whole-row reference to a pulled-up derived table.
	if r := pulledDerivedAliasMatches(ctx, x.Column, ""); r != nil {
		return pulledDerivedWholeRow(r, x.Pos(), level), true, nil
	}
	return nil, false, nil
}

// resolveTableoidForBinding builds the planner expression for a
// `tableoid` reference against a single binding. When the binding
// carries a per-leaf `tableoid` slot (set by the partition / inheritance
// union wrapper in planFromTable), the result is an ordinary
// (Outer)ColumnRef into that slot — so partitioned-table queries report
// the actual leaf relname (e.g. `foo2`) rather than the parent. For a
// non-partitioned base relation the binding's table OID is fixed at
// plan time, so the result is a constant TableOidExpr; the executor
// (evalExprSlot) emits an `oid` Datum and a downstream
// `tableoid::regclass` cast (evalCast → "regclass" arm) renders it as
// the table's relname. M0100-0005y.
func resolveTableoidForBinding(b rangeBinding, level, pos int) Expr {
	if b.mergeRowKind > 0 {
		b.sourceIdx = 1 // OLD and NEW are the target
	}
	if b.tableOidColIdx > 0 {
		idx := b.offset + b.tableOidColIdx
		if level == 0 {
			return &ColumnRef{pos: pos, Index: idx, Name: "tableoid", Type: catalog.Type{Name: "oid"}, SourceTableIdx: b.sourceIdx}
		}
		return &OuterColumnRef{pos: pos, Level: level, Index: idx, Name: "tableoid", Type: catalog.Type{Name: "oid"}, SourceTableIdx: b.sourceIdx}
	}
	if b.singleLeafOID != 0 {
		return &TableOidExpr{pos: pos, TableOID: b.singleLeafOID, SourceTableIdx: b.sourceIdx}
	}
	return &TableOidExpr{pos: pos, TableOID: b.table.OID, SourceTableIdx: b.sourceIdx, Old: b.mergeRowKind == 1}
}

// errorMissingRTEPlan is the planner-side twin of the analyzer's
// errorMissingRTE (internal/analyzer/analyzer.go), which ports
// postgres/src/backend/parser/parse_relation.c:errorMissingRTE(). Both must
// change together: the analyzer runs first for statements it covers, but the
// planner is the only error source for the paths it does not (rewritten
// sub-plans, RETURNING scopes built after analysis).
//
// A refname that names a FROM entry the user renamed with an alias gets the
// "invalid reference" message plus a HINT naming the alias; anything else gets
// the bald "missing FROM-clause entry". Both are 42P01, per upstream's
// ERRCODE_UNDEFINED_TABLE.
func errorMissingRTEPlan(pos int, schema, table string, ctx *resolveContext) *PlanError {
	for cur := ctx; cur != nil; cur = cur.parent {
		for _, b := range cur.bindings {
			// qualifiedOnly = the ON CONFLICT `excluded` pseudo-table
			// (a keyword, not a user-chosen rename); notReferenceable =
			// present for diagnostics only, never a real FROM entry.
			if b.qualifiedOnly || b.notReferenceable || b.pulledHidden || b.alias == "" || b.table == nil {
				continue
			}
			if schema != "" && !b.table.InSchema(schema) {
				continue
			}
			if b.alias == b.table.Name {
				continue
			}
			if table == b.table.Name {
				return &PlanError{
					Pos:     pos,
					Code:    "42P01",
					Message: fmt.Sprintf("invalid reference to FROM-clause entry for table %q", table),
					Hint:    fmt.Sprintf("Perhaps you meant to reference the table alias %q.", b.alias),
				}
			}
		}
	}
	return &PlanError{Pos: pos, Code: "42P01", Message: fmt.Sprintf("missing FROM-clause entry for table %q", table)}
}

func bindingMatchesRelation(b rangeBinding, table, schema string) bool {
	if schema != "" && !b.table.InSchema(schema) {
		return false
	}
	if table == "" {
		return schema != ""
	}
	// A relation with an explicit alias is referenceable ONLY by that alias —
	// PostgreSQL hides the original table name once a FROM entry is aliased
	// (`SELECT t.x FROM tbl t` is fine, `SELECT tbl.x FROM tbl t` is a 42712
	// error). Matching the original name of an aliased binding is what made a
	// correlated reference to an unaliased OUTER table (e.g. pg_dump's
	// `… WHERE oid = pg_type.typelem` over `FROM pg_type`) wrongly bind to an
	// inner same-named relation aliased as `te`, breaking the correlation.
	// DU-002 slice 89.
	if b.alias != "" {
		return table == b.alias
	}
	return table == b.table.Name
}

// tryPromoteIndexOnlyScan examines a freshly-built Project node and promotes
// it to an IndexOnlyScan (M0046-0004) when all of the following hold:
//  1. The Project's direct child (ignoring Filter wrappers) is an IndexScan.
//  2. All target expressions are ColumnRefs whose names appear in the index key.
//
// Returns the original proj unchanged if the conditions are not met.
func tryPromoteIndexOnlyScan(proj *Project) Node {
	if proj == nil {
		return proj
	}
	// Strip a single Filter wrapper if present (e.g. range predicates).
	child := proj.Child
	var filter *Filter
	if f, ok := child.(*Filter); ok {
		filter = f
		child = f.Child
	}
	idxScan, ok := child.(*IndexScan)
	if !ok {
		return proj
	}
	// B-14 (P2-09a): a SAOP probe is never promoted. IndexOnlyScan carries
	// no SAOPKeys and its operator has no multi-descent, so promotion would
	// silently widen the probe to a full index scan — right rows only while
	// a Filter above re-checks, and there is none (the probe consumed the
	// qual). Declining forgoes the optimisation for this shape, safe.
	if len(idxScan.SAOPKeys) > 0 {
		return proj
	}
	// M0145-0029 slice 2b: likewise a RangePrefix probe. IndexOnlyScan has no
	// RangePrefix, so copying LowKey/HighKey would re-aim the bound at the
	// LEADING column and return wrong rows (measured: 9476 rows for PG's 2).
	if len(idxScan.RangePrefix) > 0 {
		return proj
	}
	// M0146-0005dg: likewise a skip probe. Copying Keys without SkipPrefix
	// re-aims `inv_item_sk = 100` at the leading `inv_date_sk` (measured),
	// and the promotion's re-costing has no num_sa_scans. PG 18 does make
	// this an Index Only Scan — ledgered; declining is the safe half.
	if idxScan.SkipPrefix > 0 {
		return proj
	}
	// M0148-0001c3a3: likewise a backward scan. IndexOnlyScan.Backward is
	// the S6 max rewrite's materialised reverse, not a reverse leaf walk;
	// promoting would trade a lazy backward scan for a full materialisation.
	if idxScan.Backward {
		return proj
	}
	// check_index_only: a condition on an expression key reads the columns of the
	// expression, which the index does not have.
	if boundExprKey(idxScan) {
		return proj
	}
	// M0134-0001 S4 (class 8): an EXCLUSIVE bound used to block promotion,
	// because indexOnlyScanOp called the inclusive RangeScan and copied no
	// LowOp/HighOp, so with the part-5 Filter drop the boundary value leaked
	// (c2 < 100 returned the c2=100 row). The operator now carries the
	// strictness through (Option A), so the bound ops are simply copied onto
	// the IndexOnlyScan below and strict ranges promote like inclusive ones.
	// Check that every projected column is in the index key.
	idxColSet := make(map[string]bool, len(idxScan.Index.Columns))
	for _, c := range idxScan.Index.Columns {
		idxColSet[c] = true
	}
	colByName := make(map[string]catalog.Column, len(idxScan.Table.Columns))
	for _, c := range idxScan.Table.Columns {
		colByName[c.Name] = c
	}
	covered := make([]catalog.Column, 0, len(proj.Targets))
	coveredIdx := make(map[string]int, len(proj.Targets))
	for _, t := range proj.Targets {
		cr, isCR := t.(*ColumnRef)
		if !isCR || !idxColSet[cr.Name] {
			return proj // target not in index — cannot use index-only
		}
		col, found := colByName[cr.Name]
		if !found {
			return proj
		}
		if _, exists := coveredIdx[cr.Name]; !exists {
			coveredIdx[cr.Name] = len(covered)
		}
		covered = append(covered, col)
	}
	if len(covered) == 0 {
		return proj
	}

	// A surviving Filter's Predicate still carries ColumnRef.Index values
	// resolved against idxScan's full (pre-promotion) output schema. Any
	// column it references that isn't already in `covered` (e.g. a residual
	// conjunct on a column outside the SELECT list) must be appended so the
	// predicate keeps a valid slot to read once the scan narrows to
	// `covered` — otherwise it panics `Slot.Get` at evaluation time
	// (M0121-0002: WordPress `wp_set_object_terms`'s `SELECT
	// term_taxonomy_id FROM wp_term_relationships WHERE object_id = ? AND
	// term_taxonomy_id = ?` crashed the connection this way — the residual
	// `term_taxonomy_id = ?` conjunct's ColumnRef still pointed at its
	// pre-promotion index (1) after Covered narrowed to a single column).
	// Bail to the unpromoted plan when the filter needs a column the index
	// doesn't carry at all, or references something walkColumnRefs treats
	// as out of scope (outer/subquery refs) — safe, just forgoes the
	// IndexOnlyScan optimization for that shape.
	oldSchema := idxScan.Output()
	if filter != nil {
		ok := true
		walkColumnRefs(filter.Predicate, func(oldIdx int) {
			if !ok || oldIdx < 0 || oldIdx >= len(oldSchema) {
				ok = false
				return
			}
			name := oldSchema[oldIdx].Name
			if _, exists := coveredIdx[name]; exists {
				return
			}
			if !idxColSet[name] {
				ok = false
				return
			}
			col, found := colByName[name]
			if !found {
				ok = false
				return
			}
			coveredIdx[name] = len(covered)
			covered = append(covered, col)
		}, func() { ok = false })
		if !ok {
			return proj
		}
	}

	// needsProject is true only when the filter pulled in a column beyond
	// the original SELECT list — the common case (no filter, or the filter
	// only touches already-selected columns) keeps the existing
	// direct-passthrough shape (no Project) with `covered` in exactly
	// proj.Targets' order, unchanged from before this fix.
	needsProject := len(covered) > len(proj.Targets)
	iosSchema := proj.schema
	if needsProject {
		iosSchema = make(Schema, len(covered))
		for i, c := range covered {
			sc := SchemaColumn{Name: c.Name, Type: c.Type}
			for _, old := range oldSchema {
				if old.Name == c.Name {
					sc = old
					break
				}
			}
			iosSchema[i] = sc
		}
	}
	iosSchema = withAliases(iosSchema, covered, oldSchema)
	if filter != nil {
		filter.Predicate = remapColumnRefsToSchema(filter.Predicate, oldSchema, coveredIdx)
	}

	ios := &IndexOnlyScan{
		pos:           idxScan.pos,
		Table:         idxScan.Table,
		Alias:         idxScan.Alias,
		RTID:          idxScan.RTID,
		LockParentOID: idxScan.LockParentOID,
		Index:         idxScan.Index,
		Key:           idxScan.Key,
		Keys:          idxScan.Keys,
		LowKey:        idxScan.LowKey,
		HighKey:       idxScan.HighKey,
		LowOp:         idxScan.LowOp,
		HighOp:        idxScan.HighOp,
		// M0148-0001c3a: the NullTest index qual moves with the bounds (its
		// Filter is already gone).
		LeadingNullTest:     idxScan.LeadingNullTest,
		NullTestAfterBounds: idxScan.NullTestAfterBounds,
		ExtraNullTests:      idxScan.ExtraNullTests,
		IndexCondOrder:      idxScan.IndexCondOrder,
		Covered:             covered,
		schema:              iosSchema,
	}

	var out Node = ios
	if filter != nil {
		// Keep the Filter but replace its child with IndexOnlyScan.
		filter.Child = ios
		out = filter
	}
	if !needsProject {
		return out
	}
	// The filter needed a column outside the SELECT list, so `covered`
	// (and thus ios' output schema) is wider than proj.Targets — reinstate
	// an explicit Project to narrow back down to the requested columns,
	// with each target's ColumnRef re-pointed at its position in `covered`.
	newTargets := make([]Expr, len(proj.Targets))
	for i, t := range proj.Targets {
		cr := t.(*ColumnRef)
		nc := *cr
		nc.Index = coveredIdx[cr.Name]
		newTargets[i] = &nc
	}
	return &Project{pos: proj.pos, Child: out, Targets: newTargets, schema: proj.schema}
}

// remapColumnRefsToSchema rewrites every ColumnRef in e — indexed against
// oldSchema — to its position in newIndex (column name -> new index).
// Mirrors shiftColumnRefsBy's traversal (kept in lockstep with it and with
// walkColumnRefs); used when a Filter predicate survives an IndexOnlyScan
// promotion that narrows or reorders the child scan's output columns
// (M0121-0002).
func remapColumnRefsToSchema(e Expr, oldSchema Schema, newIndex map[string]int) Expr {
	if e == nil {
		return nil
	}
	switch x := e.(type) {
	case *ColumnRef:
		cl := *x
		cl.Index = newIndex[oldSchema[x.Index].Name]
		return &cl
	case *BinaryOp:
		return &BinaryOp{
			pos:        x.Pos(),
			Op:         x.Op,
			Left:       remapColumnRefsToSchema(x.Left, oldSchema, newIndex),
			Right:      remapColumnRefsToSchema(x.Right, oldSchema, newIndex),
			ResultType: x.ResultType,
		}
	case *CastExpr:
		return x.withOperand(remapColumnRefsToSchema(x.Operand, oldSchema, newIndex))
	case *UnaryOp:
		return &UnaryOp{pos: x.Pos(), Op: x.Op, Operand: remapColumnRefsToSchema(x.Operand, oldSchema, newIndex)}
	case *FuncCall:
		args := make([]Expr, len(x.Args))
		for i, a := range x.Args {
			args[i] = remapColumnRefsToSchema(a, oldSchema, newIndex)
		}
		return x.withArgs(args)
	case *InExpr:
		list := make([]Expr, len(x.List))
		for i, item := range x.List {
			list[i] = remapColumnRefsToSchema(item, oldSchema, newIndex)
		}
		return &InExpr{
			pos:         x.Pos(),
			Operand:     remapColumnRefsToSchema(x.Operand, oldSchema, newIndex),
			Negated:     x.Negated,
			NotEqualAny: x.NotEqualAny,
			AnyOp:       x.AnyOp,
			AllOp:       x.AllOp,
			Plan:        x.Plan,
			// Subquery: a remap copies the SAME sublink, so the retained
			// body still describes its Plan (M0142-0008a-3i-route-a).
			Subquery:        x.Subquery,
			List:            list,
			Quantified:      x.Quantified,
			SplicedArray:    x.SplicedArray,
			IsNonCorrelated: x.IsNonCorrelated,
		}
	case *CaseExpr:
		whens := make([]CaseWhen, len(x.Whens))
		for i, w := range x.Whens {
			whens[i] = CaseWhen{
				When: remapColumnRefsToSchema(w.When, oldSchema, newIndex),
				Then: remapColumnRefsToSchema(w.Then, oldSchema, newIndex),
			}
		}
		return &CaseExpr{
			pos:     x.Pos(),
			Operand: remapColumnRefsToSchema(x.Operand, oldSchema, newIndex),
			Whens:   whens,
			Else:    remapColumnRefsToSchema(x.Else, oldSchema, newIndex),

			PlaceHolder: x.PlaceHolder,
		}
	case *ExtractExpr:
		return &ExtractExpr{pos: x.Pos(), Field: x.Field, Source: remapColumnRefsToSchema(x.Source, oldSchema, newIndex), SourceTypeName: x.SourceTypeName}
	case *IsNullExpr:
		return &IsNullExpr{pos: x.Pos(), Operand: remapColumnRefsToSchema(x.Operand, oldSchema, newIndex), Negated: x.Negated}
	case *IsBoolExpr:
		return &IsBoolExpr{pos: x.Pos(), Operand: remapColumnRefsToSchema(x.Operand, oldSchema, newIndex), TestTrue: x.TestTrue, TestFalse: x.TestFalse, Negated: x.Negated}
	case *IsDistinctFromExpr:
		return &IsDistinctFromExpr{pos: x.Pos(), Left: remapColumnRefsToSchema(x.Left, oldSchema, newIndex), Right: remapColumnRefsToSchema(x.Right, oldSchema, newIndex), Negated: x.Negated}
	case *CollateExpr:
		return &CollateExpr{pos: x.Pos(), Operand: remapColumnRefsToSchema(x.Operand, oldSchema, newIndex), CollationName: x.CollationName}
	case *SortUsing:
		return x.withOperand(remapColumnRefsToSchema(x.Operand, oldSchema, newIndex))
	case *RowExpr:
		elems := make([]Expr, len(x.Elems))
		for i, el := range x.Elems {
			elems[i] = remapColumnRefsToSchema(el, oldSchema, newIndex)
		}
		return &RowExpr{pos: x.Pos(), Elems: elems, Types: x.Types, NotNullElem: x.NotNullElem, RowTypeOID: x.RowTypeOID, RowTypeName: x.RowTypeName, Constructor: x.Constructor, ImplicitCast: x.ImplicitCast, Pulled: x.Pulled}
	default:
		return e
	}
}

// tryPromoteOrderedIndexOnlyScan promotes a `Project(Sort(SeqScan))` plan to an
// ordered IndexOnlyScan when a covering B-tree index already provides the
// requested ORDER BY ordering — eliminating the Sort. This mirrors PostgreSQL,
// which once a SeqScan is disabled (`enable_seqscan = off`) prefers an
// index-only scan that satisfies the ORDER BY for free over a Sort. goopg's
// planner is otherwise rule-based and ignores the planner-toggle GUCs, so this
// promotion is GATED on the session's `enable_seqscan = off` (currentSeqScanDisabled)
// to keep the blast radius to sessions that explicitly disabled seqscan — the
// default-toggle case (TPC-H, pgbench, ordinary queries) is untouched.
//
// Conditions (conservative — only the shape the horizons spec needs):
//  1. The session set enable_seqscan = off.
//  2. proj.Child is a *Sort directly over a bare *SeqScan (no WHERE/Filter).
//  3. Every projected target is a ColumnRef.
//  4. Every ORDER BY key is a ColumnRef, ascending, NULLS LAST (the B-tree
//     default ordering goopg's RangeScan produces).
//  5. There is a non-partial B-tree index on the table whose leading key
//     columns match the ORDER BY keys (same names, default ASC NULLS LAST) and
//     whose key/INCLUDE columns cover every projected column.
//
// Returns the original proj unchanged if any condition fails. Design 0118-0103
// (M0118-0009 horizons enabler).
func tryPromoteOrderedIndexOnlyScan(proj *Project, cat catalog.Catalog) Node {
	if proj == nil || cat == nil {
		return proj
	}
	if !currentSeqScanDisabled(cat) {
		return proj
	}
	// ... and not when the session ALSO turned the index-only shape off — with
	// enable_seqscan and enable_indexonlyscan (or enable_indexscan) both off PG
	// keeps the Sort rather than promoting. review/260831-2 X-8.
	if indexOnlyScanRejected(cat) {
		return proj
	}
	sort, ok := proj.Child.(*Sort)
	if !ok || len(sort.Keys) == 0 {
		return proj
	}
	seqScan, ok := sort.Child.(*SeqScan)
	if !ok || seqScan.Table == nil {
		return proj
	}
	// Every ORDER BY key must be a plain column reference, ascending, NULLS LAST.
	sortCols := make([]string, 0, len(sort.Keys))
	for _, k := range sort.Keys {
		cr, isCR := k.Expr.(*ColumnRef)
		if !isCR || k.Desc || k.NullsFirst {
			return proj
		}
		sortCols = append(sortCols, cr.Name)
	}
	// Every projected target must be a plain column reference.
	projCols := make([]string, 0, len(proj.Targets))
	for _, t := range proj.Targets {
		cr, isCR := t.(*ColumnRef)
		if !isCR {
			return proj
		}
		projCols = append(projCols, cr.Name)
	}
	// Find a covering, ordering-providing index.
	for _, idx := range plannerIndexes(cat, seqScan.Table) {
		if idx == nil || idx.DeclaredHash || idx.HasPredicate {
			continue
		}
		// A full-range scan binds no key column; goopg stores no index entry
		// whose key has a NULL column, so a nullable key column would lose
		// rows (indexUnboundKeysNotNull).
		if !indexUnboundKeysNotNull(seqScan.Table, idx, 0) {
			continue
		}
		if idx.Method != "" && idx.Method != "btree" {
			continue
		}
		if len(idx.Columns) < len(sortCols) {
			continue
		}
		// Leading key columns must match the ORDER BY keys in order, each
		// ascending NULLS LAST (default index ordering). A non-default per-column
		// ordering (ColDescending/ColNullsFirst set) disqualifies the index — the
		// full-range RangeScan returns ascending NULLS-LAST order only.
		ordered := true
		for i, sc := range sortCols {
			if idx.Columns[i] != sc {
				ordered = false
				break
			}
			if i < len(idx.ColDescending) && idx.ColDescending[i] {
				ordered = false
				break
			}
			if i < len(idx.ColNullsFirst) && idx.ColNullsFirst[i] {
				ordered = false
				break
			}
		}
		if !ordered {
			continue
		}
		// Index (key + INCLUDE columns) must cover every projected column.
		idxColSet := make(map[string]bool, len(idx.Columns)+len(idx.IncludeColumns))
		for _, c := range idx.Columns {
			idxColSet[c] = true
		}
		for _, c := range idx.IncludeColumns {
			idxColSet[c] = true
		}
		covered := make([]catalog.Column, 0, len(projCols))
		ok := true
		for _, pc := range projCols {
			if !idxColSet[pc] {
				ok = false
				break
			}
			col, found := func() (catalog.Column, bool) {
				for _, c := range seqScan.Table.Columns {
					if c.Name == pc {
						return c, true
					}
				}
				return catalog.Column{}, false
			}()
			if !found {
				ok = false
				break
			}
			covered = append(covered, col)
		}
		if !ok || len(covered) == 0 {
			continue
		}
		// Build the ordered full-range IOS. Nil Key/Keys/LowKey/HighKey ⇒ the
		// executor RangeScans the whole index in ascending key order, so the
		// Sort is unnecessary and is dropped along with the Project.
		return &IndexOnlyScan{
			pos:           seqScan.pos,
			Table:         seqScan.Table,
			Alias:         seqScan.Alias,
			RTID:          seqScan.RTID,
			LockParentOID: seqScan.LockParentOID,
			Index:         idx,
			Covered:       covered,
			schema:        withAliases(proj.schema, covered, seqScan.schema),
		}
	}
	return proj
}

// withAliases is out, the schema of a scan of the columns covered, with the
// aliases that they have in from.
func withAliases(out Schema, covered []catalog.Column, from Schema) Schema {
	cloned := false
	for i, c := range covered {
		for _, f := range from {
			if f.Alias == "" || f.Name != c.Name || i >= len(out) || out[i].Alias == f.Alias {
				continue
			}
			if !cloned {
				out, cloned = slices.Clone(out), true
			}
			out[i].Alias = f.Alias
		}
	}
	return out
}

// shiftColumnRefsBy walks an expression tree and adds `delta` to
// every ColumnRef's Index. OuterColumnRefs are left alone (they
// reference an enclosing scope). Used by M0063-0005 to translate
// outer-cumulative-indexed conjuncts back to inner-scope when
// they're pushed below a LEFT JOIN.
func shiftColumnRefsBy(e Expr, delta int) Expr {
	if e == nil {
		return nil
	}
	switch x := e.(type) {
	case *ColumnRef:
		cl := *x
		cl.Index += delta
		return &cl
	case *BinaryOp:
		return &BinaryOp{
			pos:        x.Pos(),
			Op:         x.Op,
			Left:       shiftColumnRefsBy(x.Left, delta),
			Right:      shiftColumnRefsBy(x.Right, delta),
			ResultType: x.ResultType,
		}
	case *CastExpr:
		return x.withOperand(shiftColumnRefsBy(x.Operand, delta))
	case *UnaryOp:
		return &UnaryOp{pos: x.Pos(), Op: x.Op, Operand: shiftColumnRefsBy(x.Operand, delta)}
	case *FuncCall:
		args := make([]Expr, len(x.Args))
		for i, a := range x.Args {
			args[i] = shiftColumnRefsBy(a, delta)
		}
		return x.withArgs(args)
	case *InExpr:
		// Mirror walkColumnRefs' InExpr handling so this rewriter stays in
		// sync with the side-classifier (classifyConjunctSide). A literal-list
		// `col IN (a, b, ...)` conjunct that classifyConjunctSide tags as
		// inner-only is pushed to a Filter on the inner plan; its ColumnRef
		// indices MUST be shifted by -leftWidth just like every other node
		// kind. Omitting this case left the operand/list refs at their
		// outer-cumulative index, so e.g. psql `\d`'s
		// `con.contype IN ('p','u','x')` (over pg_index LEFT JOIN
		// pg_constraint) indexed past the inner row width and panicked
		// "index out of range" in Slot.Get. The subquery form (Plan != nil)
		// is never pushed down (walkColumnRefs reports it out-of-scope), and
		// its Plan lives in a separate column scope, so Plan is preserved
		// as-is without shifting.
		list := make([]Expr, len(x.List))
		for i, item := range x.List {
			list[i] = shiftColumnRefsBy(item, delta)
		}
		return &InExpr{
			pos:         x.Pos(),
			Operand:     shiftColumnRefsBy(x.Operand, delta),
			Negated:     x.Negated,
			NotEqualAny: x.NotEqualAny,
			AnyOp:       x.AnyOp,
			AllOp:       x.AllOp,
			Plan:        x.Plan,
			// Subquery: a remap copies the SAME sublink, so the retained
			// body still describes its Plan (M0142-0008a-3i-route-a).
			Subquery:        x.Subquery,
			List:            list,
			Quantified:      x.Quantified,
			SplicedArray:    x.SplicedArray,
			IsNonCorrelated: x.IsNonCorrelated,
		}
	case *CaseExpr:
		whens := make([]CaseWhen, len(x.Whens))
		for i, w := range x.Whens {
			whens[i] = CaseWhen{
				When: shiftColumnRefsBy(w.When, delta),
				Then: shiftColumnRefsBy(w.Then, delta),
			}
		}
		return &CaseExpr{
			pos:     x.Pos(),
			Operand: shiftColumnRefsBy(x.Operand, delta),
			Whens:   whens,
			Else:    shiftColumnRefsBy(x.Else, delta),

			PlaceHolder: x.PlaceHolder,
		}
	case *ExtractExpr:
		return &ExtractExpr{pos: x.Pos(), Field: x.Field, Source: shiftColumnRefsBy(x.Source, delta), SourceTypeName: x.SourceTypeName}
	case *IsNullExpr:
		// `expr IS [NOT] NULL`. The operand can hold inner-side ColumnRefs
		// (e.g. pg_amcheck's `ep.nsp_regex IS NULL` in the exclude-pattern
		// anti-join). It MUST be shifted in lockstep with walkColumnRefs'
		// IsNullExpr case — omitting it left the operand ref at its
		// outer-cumulative index after the conjunct was pushed below a LEFT
		// JOIN, panicking "index out of range" in Slot.Get (same failure
		// mode as the InExpr gap above).
		return &IsNullExpr{pos: x.Pos(), Operand: shiftColumnRefsBy(x.Operand, delta), Negated: x.Negated}
	case *IsBoolExpr:
		return &IsBoolExpr{pos: x.Pos(), Operand: shiftColumnRefsBy(x.Operand, delta), TestTrue: x.TestTrue, TestFalse: x.TestFalse, Negated: x.Negated}
	case *IsDistinctFromExpr:
		return &IsDistinctFromExpr{pos: x.Pos(), Left: shiftColumnRefsBy(x.Left, delta), Right: shiftColumnRefsBy(x.Right, delta), Negated: x.Negated}
	case *CollateExpr:
		return &CollateExpr{pos: x.Pos(), Operand: shiftColumnRefsBy(x.Operand, delta), CollationName: x.CollationName}
	case *SortUsing:
		return x.withOperand(shiftColumnRefsBy(x.Operand, delta))
	case *RowExpr:
		elems := make([]Expr, len(x.Elems))
		for i, el := range x.Elems {
			elems[i] = shiftColumnRefsBy(el, delta)
		}
		return &RowExpr{pos: x.Pos(), Elems: elems, Types: x.Types, NotNullElem: x.NotNullElem, RowTypeOID: x.RowTypeOID, RowTypeName: x.RowTypeName, Constructor: x.Constructor, ImplicitCast: x.ImplicitCast, Pulled: x.Pulled}
	default:
		return e
	}
}

// isColumnFunctionallyDetermined reports whether col is functionally determined
// by the aggregate's GROUP BY key via a primary key or unique-not-null index.
//
// PostgreSQL SQL92 extension: if all columns of a PK/unique-not-null index on
// col's source table appear in the GROUP BY clause, then every other column of
// that table is uniquely determined within each group and may appear in SELECT
// without being in GROUP BY or an aggregate function. M0097-0003.
func isColumnFunctionallyDetermined(col *ColumnRef, agg *aggregateSurface) bool {
	if agg.input.cat == nil || col.SourceTableIdx == 0 {
		return false
	}
	// Find the source table for this column.
	var srcTable *catalog.Table
	for _, b := range agg.input.bindings {
		if b.sourceIdx == col.SourceTableIdx {
			srcTable = b.table
			break
		}
	}
	if srcTable == nil {
		return false
	}
	// Get all indexes on the source table.
	idxs := plannerIndexes(agg.input.cat, srcTable)
	// Build a map from column name → input schema index for this table.
	colByName := map[string]int{}
	for i, sc := range agg.input.schema {
		if sc.SourceTableIdx == col.SourceTableIdx {
			colByName[sc.Name] = i
		}
	}
	// Check each primary key. PostgreSQL's check_functional_grouping
	// (src/backend/catalog/pg_constraint.c) recognises only PRIMARY KEY
	// constraints for functional dependency — NOT unique constraints,
	// since a unique constraint may be deferrable and (when nullable)
	// permits multiple NULL rows that would not collapse under GROUP BY.
	// The functional_deps regress test pins this: `GROUP BY title` on a
	// UNIQUE NOT NULL column and `GROUP BY body` on a UNIQUE column both
	// must fail, while `GROUP BY id` on the primary key succeeds.
	for _, idx := range idxs {
		if !idx.Primary {
			continue
		}
		// Verify that all index columns are in the GROUP BY. Coverage is judged
		// against originalGroupInputCols — the FULL pre-prune clause — because
		// remove_useless_groupby_columns (initsplan.c:412) may have dropped some
		// of this index's key columns from the group keys: PG's
		// check_functional_grouping validates the target list against the group
		// clause BEFORE pruning runs, so a key column that pruning dropped still
		// proves the dependency. M0134-0001 S7.
		allCovered := true
		for _, idxCol := range idx.Columns {
			inputIdx, found := colByName[idxCol]
			if !found {
				allCovered = false
				break
			}
			if agg.originalGroupInputCols != nil {
				if !agg.originalGroupInputCols[inputIdx] {
					allCovered = false
					break
				}
			} else {
				// Surface built without pruning tracking (defensive): fall back
				// to the groupByInputCol membership test.
				if _, inGroupBy := agg.groupByInputCol[inputIdx]; !inGroupBy {
					allCovered = false
					break
				}
			}
			// M0125-0048: under grouping sets only the columns present in
			// EVERY set can prove a functional dependency. PostgreSQL builds
			// groupClauseCommonVars from the intersection of the expanded sets
			// (gset_common) and check_functional_grouping is handed that list,
			// not the whole GROUP BY (src/backend/parser/parse_agg.c
			// parseCheckAggregates). So `SELECT id, name FROM t GROUP BY
			// ROLLUP(id)` is an error even with id a primary key: the
			// grand-total level groups by nothing, and one grand-total row
			// cannot carry one name.
			if agg.groupCommonSlots != nil {
				// Pruning never runs alongside grouping sets (initsplan.c:426),
				// so groupByInputCol still holds the original slot mapping here.
				slot, inGroupBy := agg.groupByInputCol[inputIdx]
				if !inGroupBy || !agg.groupCommonSlots[slot] {
					allCovered = false
					break
				}
			}
		}
		if allCovered {
			return true
		}
	}
	return false
}

// exprEqual reports whether two resolved planner Exprs are structurally equal
// for the purpose of DISTINCT ON / ORDER BY matching (planner.go:1623's 42P10
// check, distinctSortKeyOutputIndex, and pathKeyEqual).
//
// M0125-0024 replaced this function's own 5-of-32-arm type switch, and with it
// a fallback that compared `fmt.Sprintf("%T%v", …)`. That fallback was wrong in
// BOTH directions depending only on whether a struct happened to hold a
// pointer: `%v` prints a nested pointer as a hex address, so two structurally
// identical expressions read UNEQUAL, while it also printed `pos`, so even a
// childless literal at a different source offset read unequal — the opposite of
// PG, whose equal() excludes location outright.
//
// FAIL-CLOSED DIRECTION — the inverse of planExprContentKey's, which is why the
// shared driver returns a decidability flag rather than a bool: an undecidable
// expression must read NOT equal. Claiming equality wrongly would make the
// planner treat one expression as another; a false negative is at worst a
// spurious 42P10, which is diagnosable. The pointer short-circuit keeps a node
// equal to itself, which the old `%T%v` fallback happened to give for free.
// See docs/design/0125-0024-expression-identity-collisions.md.
func exprEqual(a, b Expr) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a == b {
		return true
	}
	ka, okA := exprIdentityKey(a, scopeVeto)
	if !okA {
		return false
	}
	kb, okB := exprIdentityKey(b, scopeVeto)
	if !okB {
		return false
	}
	return ka == kb
}

// spliceOrderSortBelowDistinct removes the ORDER BY stage's Sort from under
// a SELECT DISTINCT's input (M0141-S2b-4d). It walks down from the DISTINCT
// input through Project/Filter wrappers only — anything else between them
// (a Limit that could not be deferred, a LockRows, a ProjectSet) means the
// Sort's order is consumed below the DISTINCT, and the splice declines. The
// wrapper directly above the Sort is re-pointed at the Sort's child; the
// returned node is the (possibly unchanged) DISTINCT input.
func spliceOrderSortBelowDistinct(in Node, orderSort *Sort) (Node, bool) {
	if in == nil || orderSort == nil {
		return in, false
	}
	if in == Node(orderSort) {
		return orderSort.Child, true
	}
	for cur := in; ; {
		switch n := cur.(type) {
		case *Project:
			if n.Child == Node(orderSort) {
				n.Child = orderSort.Child
				return in, true
			}
			cur = n.Child
		case *Filter:
			if n.Child == Node(orderSort) {
				n.Child = orderSort.Child
				return in, true
			}
			cur = n.Child
		default:
			return in, false
		}
	}
}

// suggestColumnHint returns a HINT string when there is a column in cols that
// looks similar to want (within edit distance 1). The qualifier is prepended in
// the suggestion so the hint reads `Perhaps you meant to reference the column
// "qualifier.X".`. Returns "" when no close match is found.
func suggestColumnHint(cols []catalog.Column, qualifier, want string) string {
	if len(want) < 2 {
		return "" // more than half of it would be different (updateFuzzyAttrMatchState)
	}
	wl := want
	for _, c := range cols {
		cl := c.Name
		if cl == wl {
			return "" // exact match means we shouldn't be here
		}
		if columnEditDistance1(cl, wl) {
			return fmt.Sprintf("Perhaps you meant to reference the column %q.", qualifier+"."+c.Name)
		}
	}
	return ""
}

// columnEditDistance1 returns true when a and b differ by at most one
// insertion, deletion, or substitution (single edit distance ≤ 1).
func columnEditDistance1(a, b string) bool {
	// Compare by rune, not byte: PG's varstr_levenshtein (fuzzystrmatch's
	// engine, reused by errorMissingColumn's ruleutils suggestion) measures
	// CHARACTER distance, so a single non-ASCII character inserted/removed
	// (e.g. "real_name" vs "real§_name", § = 2 UTF-8 bytes) must still count
	// as edit distance 1, not 2. M0134-0120.
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == lb {
		diff := 0
		for i := range ra {
			if ra[i] != rb[i] {
				diff++
			}
		}
		return diff == 1
	}
	if la > lb {
		ra, rb, la, lb = rb, ra, lb, la
	}
	// la < lb; if lb-la > 1 can't be edit-1
	if lb-la > 1 {
		return false
	}
	// deletion from b gives a
	for i := range rb {
		candidate := append(append([]rune{}, rb[:i]...), rb[i+1:]...)
		if string(candidate) == string(ra) {
			return true
		}
	}
	return false
}

// modResultType is mod()'s result type over its argument types (pg_proc
// mod(int2,int2) int2 / mod(int4,int4) int4 / mod(int8,int8) int8 /
// mod(numeric,numeric) numeric). M0146-0044.
// absResultType is abs's overload resolution: the argument's own type for
// int2 / int4 / int8 / float4 / float8 / numeric (an integer literal is int4
// when it fits, a decimal literal numeric); anything else keeps the int8
// the planner used before. M0149-0001h1a41.
func absResultType(args []Expr) catalog.Type {
	if len(args) != 1 {
		return catalog.Type{Name: "int8"}
	}
	if ic, isInt := args[0].(*IntegerConst); isInt {
		if ic.Value >= -2147483648 && ic.Value <= 2147483647 && !ic.Wide {
			return catalog.Type{Name: "int4"}
		}
		return catalog.Type{Name: "int8"}
	}
	switch t := exprType(args[0]); t.Name {
	case "int2", "smallint":
		return catalog.Type{Name: "int2"}
	case "int4", "int", "integer":
		return catalog.Type{Name: "int4"}
	case "int8", "bigint":
		return catalog.Type{Name: "int8"}
	case "float4", "real":
		return catalog.Type{Name: "float4"}
	case "float8", "double precision":
		return catalog.Type{Name: "float8"}
	case "numeric", "decimal":
		return catalog.Type{Name: "numeric"}
	}
	return catalog.Type{Name: "int8"}
}

func modResultType(args []Expr) catalog.Type {
	rank := map[string]int{"int2": 1, "int4": 2, "int8": 3, "numeric": 4}
	best := 0
	for _, a := range args {
		var r int
		if ic, isInt := a.(*IntegerConst); isInt {
			// make_const: an integer literal is int4 when it fits, int8
			// otherwise.
			r = 3
			if ic.Value >= -2147483648 && ic.Value <= 2147483647 {
				r = 2
			}
		} else if rr, ok := rank[exprType(a).Name]; ok {
			r = rr
		} else {
			// Anything else (a decimal literal included) resolves to the
			// numeric overload.
			r = 4
		}
		if r > best {
			best = r
		}
	}
	switch best {
	case 1:
		return catalog.Type{Name: "int2"}
	case 2:
		return catalog.Type{Name: "int4"}
	case 3:
		return catalog.Type{Name: "int8"}
	}
	return catalog.Type{Name: "numeric"}
}

// moneyArithCall rewrites an arithmetic operator with a money operand into
// the PG builtin its pg_operator row names (pg_operator.dat: cash_pl,
// cash_mi, cash_mul_flt8/flt4/int8/int4/int2, flt8/flt4/int8/int4/int2_mul_cash,
// cash_div_flt8/flt4/int8/int4/int2, cash_div_cash). goopg's money Datum is a
// scale-2 numeric, so generic numeric arithmetic would type the result as
// numeric (printed without cash_out) and round division wrongly; the builtins
// carry PG's own semantics (rint for float operands, truncating integer
// division, 22012 on a zero divisor) and their result type. A numeric operand
// takes the float8 operator, as PG's implicit numeric→float8 cast resolves
// it; a bare literal beside + / - is cast to money. All three BinaryOp
// resolvers (resolveExpr, resolveExprAfterAggregate, resolveExprAfterWindow)
// call it. M0149-0001k1.
func moneyArithCall(pos int, op parser.OpCode, l, r Expr) (*FuncCall, bool) {
	lt, rt := exprType(l), exprType(r)
	lm := lt.Name == "money" && !lt.IsArray
	rm := rt.Name == "money" && !rt.IsArray
	if !lm && !rm {
		return nil, false
	}
	suffix := func(t catalog.Type) string {
		switch t.Name {
		case "int2", "smallint":
			return "int2"
		case "int4", "integer", "int":
			return "int4"
		case "int8", "bigint":
			return "int8"
		case "float4", "real":
			return "flt4"
		case "float8", "double precision", "numeric", "decimal":
			return "flt8"
		}
		return ""
	}
	call := func(name, ret string, args ...Expr) (*FuncCall, bool) {
		return &FuncCall{pos: pos, Name: name, Args: args, ReturnType: ret, Operator: op.String()}, true
	}
	asMoney := func(e Expr, t catalog.Type, isMoney bool) (Expr, bool) {
		if isMoney {
			return e, true
		}
		if isTextLikePlannerType(t.Name) || t.Name == "" || t.Name == "unknown" {
			return &CastExpr{pos: pos, Operand: e, TargetType: "money"}, true
		}
		return nil, false
	}
	switch op {
	case parser.OpAdd, parser.OpSub:
		a, okA := asMoney(l, lt, lm)
		b, okB := asMoney(r, rt, rm)
		if !okA || !okB {
			return nil, false
		}
		if op == parser.OpAdd {
			return call("cash_pl", "money", a, b)
		}
		return call("cash_mi", "money", a, b)
	case parser.OpMul:
		if lm && !rm {
			if sfx := suffix(rt); sfx != "" {
				return call("cash_mul_"+sfx, "money", l, r)
			}
		}
		if rm && !lm {
			if sfx := suffix(lt); sfx != "" {
				return call(sfx+"_mul_cash", "money", l, r)
			}
		}
	case parser.OpDiv:
		if lm && rm {
			return call("cash_div_cash", "float8", l, r)
		}
		if lm {
			if sfx := suffix(rt); sfx != "" {
				return call("cash_div_"+sfx, "money", l, r)
			}
		}
	}
	return nil, false
}

// moneyConcatOperand renders a money operand of || as text: PG's anytextcat /
// textanycat call the operand's output function (cash_out), so `m || 'x'`
// is "$1.00x". goopg's money Datum is a scale-2 numeric, which a generic
// concat would print bare; the implicit text cast carries SourceType money
// to the executor's cash_out arm. M0149-0001k5.
func moneyConcatOperand(e Expr) Expr {
	t := exprType(e)
	if !strings.EqualFold(t.Name, "money") || t.IsArray {
		return e
	}
	return &CastExpr{pos: e.Pos(), Operand: e, TargetType: "text", SourceType: "money"}
}

// isBitStringType reports bit / bit varying (not their arrays).
func isBitStringType(t catalog.Type) bool {
	if t.IsArray {
		return false
	}
	switch t.Name {
	case "bit", "varbit", "bit varying":
		return true
	}
	return false
}

// bitStringOpCall resolves the bit-string operators (pg_operator.dat over
// varbit.c) into their functions: & | # → bitand / bitor / bitxor and
// << >> → bitshiftleft / bitshiftright, all returning bit; || on two bit
// strings → bitcat, returning bit varying. A plain string literal next to a
// bit operand is an unknown-type constant and resolves to bit, as PG's
// operator resolution does. M0149-0001h1a1.
func bitStringOpCall(pos int, op parser.OpCode, l, r Expr) (*FuncCall, bool) {
	lt, rt := exprType(l), exprType(r)
	lb, rb := isBitStringType(lt), isBitStringType(rt)
	if !lb && !rb {
		return nil, false
	}
	unknownLit := func(e Expr) bool {
		sc, ok := e.(*StringConst)
		return ok && !sc.BitString
	}
	bothBit := (lb || unknownLit(l)) && (rb || unknownLit(r))
	if bothBit {
		// The unknown literal is read by bit_in, so `B'1' | '12'` is 22P02.
		if !lb {
			l = &CastExpr{pos: l.Pos(), Operand: l, TargetType: "varbit"}
		}
		if !rb {
			r = &CastExpr{pos: r.Pos(), Operand: r, TargetType: "varbit"}
		}
	}
	call := func(name, ret string, args ...Expr) (*FuncCall, bool) {
		return &FuncCall{pos: pos, Name: name, Args: args, ReturnType: ret, Operator: op.String()}, true
	}
	switch op {
	case parser.OpBitAnd:
		if bothBit {
			return call("bitand", "bit", l, r)
		}
	case parser.OpBitOr:
		if bothBit {
			return call("bitor", "bit", l, r)
		}
	case parser.OpBitXor:
		if bothBit {
			return call("bitxor", "bit", l, r)
		}
	case parser.OpBitShiftLeft, parser.OpBitShiftRight:
		if lb && isIntegerLikeType(rt.Name) {
			if op == parser.OpBitShiftLeft {
				return call("bitshiftleft", "bit", l, r)
			}
			return call("bitshiftright", "bit", l, r)
		}
	case parser.OpConcat:
		if bothBit {
			return call("bitcat", "varbit", l, r)
		}
	}
	return nil, false
}

// bitStringFuncOverload resolves the functions overloaded on bytea / text
// and bit (pg_proc.dat) to their bit variants when the first argument is a
// bit string: octet_length → bitoctetlength, bit_length → bitlength (the
// bit count, not 8 × octets), bit_count → bit_bit_count, get_bit →
// bitgetbit, set_bit → bitsetbit. M0149-0001h1a1.
func bitStringFuncOverload(fc *FuncCall) {
	if len(fc.Args) == 0 || !isBitStringType(exprType(fc.Args[0])) || strings.Contains(fc.Name, ".") {
		return
	}
	orig := strings.ToLower(fc.Name)
	defer func() {
		if fc.Name != orig {
			fc.SQLName = orig
		}
	}()
	switch orig {
	case "octet_length":
		fc.Name, fc.ReturnType = "bitoctetlength", "int4"
	case "bit_length":
		fc.Name, fc.ReturnType = "bitlength", "int4"
	case "bit_count":
		fc.Name, fc.ReturnType = "bit_bit_count", "int8"
	case "get_bit":
		fc.Name, fc.ReturnType = "bitgetbit", "int4"
	case "set_bit":
		fc.Name, fc.ReturnType = "bitsetbit", "bit"
	}
}
