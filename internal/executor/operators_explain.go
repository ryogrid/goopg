package executor

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/adt/cash"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
	"github.com/goopg/goopg/internal/utils/misc"
)

// explainOp renders the inner plan tree as a single-column
// "QUERY PLAN" text result. v0 emits one row per plan node in
// pre-order with two-space indent per nesting level, matching
// upstream PG's text-format output well enough for
// debugging-by-eyeball during the M0003 planner work. EXPLAIN
// ANALYZE / VERBOSE / FORMAT JSON wait on later loops; see
// docs/design/0003-0007-explain.md.
type explainOp struct {
	plan *optimizer.Explain
	rows []Row
	idx  int
}

func newExplainOp(p *optimizer.Explain) *explainOp {
	return &explainOp{plan: p}
}

func (o *explainOp) Schema() optimizer.Schema {
	return o.plan.Output()
}

func (o *explainOp) Open(ctx *Context) error {
	o.rows = nil
	opts := o.plan.Options
	// PG 18: BUFFERS defaults to ANALYZE when not written
	// (explain_state.c ParseExplainOptionList: `es->buffers =
	// buffers_set ? es->buffers : es->analyze`), so a plain
	// EXPLAIN ANALYZE prints the Buffers lines; an explicit BUFFERS
	// OFF still wins (M0122-0021).
	if !opts.Set.Buffers {
		opts.Buffers = opts.Analyze
	}
	var stats nodeStatsTable
	var planNs, execNs int64

	// GENERIC_PLAN: PG 16+ option that forces EXPLAIN to show the
	// generic plan. Since goopg has no plan cache, emit a notice and
	// fall through to the custom plan (matching PG's behavior when
	// no generic plan is cached).
	if opts.GenericPlan && opts.Set.GenericPlan {
		ctx.AddNotice("generic plan is not available for this statement; using custom plan")
	}

	if opts.Analyze {
		// M0018-0003: build the inner plan with instrumentation,
		// drain it to completion so timers fire, then render.
		// M0018-0004: TIMING and SUMMARY default to ON under
		// ANALYZE matching upstream; explicit OFF wins. The
		// `Set` companion struct distinguishes "user said off"
		// (Set.Timing && !opts.Timing) from "user said nothing"
		// (!Set.Timing).
		timing := !opts.Set.Timing || opts.Timing
		summary := !opts.Set.Summary || opts.Summary

		// Top-level Planning / Execution wallclock is independent
		// of per-node TIMING — measure it unconditionally under
		// ANALYZE so SUMMARY=true with TIMING=false still has a
		// number to report. Per-node time= bracket is suppressed
		// when nodeStats.timing is false (the wrapper skips
		// time.Now() at row granularity).
		//
		// Planning Time is the planner's own duration, stamped on the
		// Explain node where the inner statement was planned (PG times
		// pg_plan_query alone, explain.c:350-356). Execution Time starts
		// before the operator tree is built: buildNode is goopg's
		// ExecInitNode, which PG counts inside ExecutorStart, i.e. in
		// Execution Time (explain.c:525-565) (M0122-0019).
		planNs = o.plan.PlanningNs
		execStart := time.Now()
		defer ctx.Pool.CountUsage()()
		ctx.StartJit(o.plan.Child)
		defer ctx.endPlanJit()
		var inner Operator
		var err error
		prevScope := ctx.explainScope
		defer func() { ctx.explainScope = prevScope }()
		inner, stats, err = withInstrumentation(timing, func(scope *instrumenter) (Operator, error) {
			ctx.explainScope = scope
			return buildNode(o.plan.Child, deformBoundNone, scope)
		})
		if err != nil {
			return err
		}
		ctx.StorageStats, ctx.CTEStorage = make(map[optimizer.Node]*[2]storageStat), make(map[string]*storageStat)
		ctx.HashAggStats = make(map[optimizer.Node]*hashAggStat)
		defer UseIndexReadSets(ctx, o.plan.Child)()
		if err := inner.Open(ctx); err != nil {
			return err
		}
		for {
			_, err := inner.Next()
			if errors.Is(err, EOF) {
				break
			}
			if err != nil {
				_ = inner.Close()
				return err
			}
		}
		if err := inner.Close(); err != nil {
			return err
		}
		execNs = time.Since(execStart).Nanoseconds()
		if err := ctx.waitJit(); err != nil {
			return err
		}
		// Nodes below a Gather report the sum over their execution sites
		// on their own line, as PG folds worker instrumentation into the
		// node's (InstrAggNode) before ExplainNode runs (M0122-0021).
		stats = aggregateWorkerInstrumentation(stats, ctx.GatherWorkerStats, timing)
		shown := explainPruned(o.plan.Child, ctx, stats)

		var b strings.Builder
		walkPlanAnalyze(&b, shown, 0, &o.rows, opts, stats, ctx.SubPlanStats, ctx.MemoizeStats, ctx.HashJoinStats, ctx.GatherLaunched, ctx.GatherWorkerStats, ctx.SortStats, ctx.SortWorkerStats, ctx.MemoizeWorkerStats, explainHashMem(ctx), o.plan.RtableSize, explainStatementEnv(shown, ctx))
		o.showNames(ctx)
		if explainStructuredFormat(opts.Format) {
			o.structure(ctx, opts, summary, planNs, execNs)
			return nil
		}
		appendExplainSettingsRow(ctx, opts, &o.rows)
		if summary {
			o.rows = append(o.rows, Row{NewStringDatum(fmt.Sprintf("Planning Time: %.3f ms", nsToMs(planNs)))})
		}
		if explainShowsCosts(opts) {
			o.rows = append(o.rows, explainJITLines(ctx.jit, timing)...)
		}
		if summary {
			o.rows = append(o.rows, Row{NewStringDatum(fmt.Sprintf("Execution Time: %.3f ms", nsToMs(execNs)))})
		}
		return nil
	}

	shown := o.plan.Child
	if !opts.GenericPlan {
		shown = explainPruned(shown, ctx, nil)
	}
	// Without ANALYZE, SUMMARY defaults to off and an explicit SUMMARY ON
	// prints the planner's time alone (ExplainQuery: es->summary =
	// summary_set ? summary : analyze; ExplainOnePlan, explain.c:624).
	plainSummary := opts.Set.Summary && opts.Summary
	if explainShowsCosts(opts) {
		ctx.StartJit(o.plan.Child)
		defer ctx.endPlanJit()
		if err := ctx.prepareJit(o.plan.Child); err != nil {
			return err
		}
	}
	var b strings.Builder
	walkPlan(&b, shown, 0, &o.rows, opts, explainHashMem(ctx), o.plan.RtableSize, explainStatementEnv(shown, ctx))
	o.showNames(ctx)
	if explainStructuredFormat(opts.Format) {
		o.structure(ctx, opts, plainSummary, o.plan.PlanningNs, 0)
		return nil
	}
	appendExplainSettingsRow(ctx, opts, &o.rows)
	if plainSummary {
		o.rows = append(o.rows,
			Row{NewStringDatum(fmt.Sprintf("Planning Time: %.3f ms", nsToMs(o.plan.PlanningNs)))})
	}
	if explainShowsCosts(opts) {
		o.rows = append(o.rows, explainJITLines(ctx.jit, false)...)
	}
	return nil
}

// explainShowsCosts says whether COSTS is on, which is the default.
func explainShowsCosts(opts parser.ExplainOptions) bool { return !opts.Set.Costs || opts.Costs }

// appendExplainSettingsRow adds the upstream `Settings: k = 'v', ...` TEXT
// line (ExplainPrintSettings in explain.c, non-JSON branch) when EXPLAIN
// (SETTINGS) was requested and at least one FlagExplain-tagged GUC differs
// from its built-in default. Unlike the structured formats, PG prints
// nothing at all — not even an empty "Settings:" label — when the
// modified-GUC list is empty.
func appendExplainSettingsRow(ctx *Context, opts parser.ExplainOptions, rows *[]Row) {
	if !opts.Settings || ctx == nil || ctx.ExplainSettings == nil {
		return
	}
	vals := ctx.ExplainSettings()
	if len(vals) == 0 {
		return
	}
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = fmt.Sprintf("%s = '%s'", v.Name, v.Value)
	}
	*rows = append(*rows, Row{NewStringDatum("Settings: " + strings.Join(parts, ", "))})
}

func nsToMs(ns int64) float64 { return float64(ns) / 1e6 }

// msPerLoop mirrors PG's `startup_ms = 1000.0 * instrument->startup / nloops`
// and `total_ms = 1000.0 * instrument->total / nloops` (explain.c:1833-1834,
// 1899-1900): EXPLAIN ANALYZE's `actual time=` is the PER-LOOP average, like
// `rows=` (M0122-0020). startupNs and totalNs accumulate across every loop
// (instrument.go), so a node re-Open'd once per outer row would otherwise
// print the sum of all its loops. loops<=0 returns the raw value, as
// rowsPerLoop does.
func msPerLoop(ns, loops int64) float64 {
	if loops <= 0 {
		return nsToMs(ns)
	}
	return nsToMs(ns) / float64(loops)
}

// rowsPerLoop mirrors PG's `rows = instrument->ntuples / nloops`
// (explain.c:1835,1901): EXPLAIN ANALYZE's `rows=` is the PER-LOOP
// average, not the cumulative total across every Open/Next cycle of a
// repeatedly-executed node (a correlated subplan or an NL inner side is
// re-Open'd once per outer row). `rowsOut` accumulates the cumulative
// total across loops (instrument.go), so callers must divide before
// rendering. loops<=0 (unexecuted node) returns the raw total to avoid
// a division by zero; that path's rowsOut is 0 in practice.
func rowsPerLoop(rowsOut, loops int64) float64 {
	if loops <= 0 {
		return float64(rowsOut)
	}
	return float64(rowsOut) / float64(loops)
}

// formatBuffersLine renders the upstream "Buffers: shared hit=N read=N
// dirtied=N written=N" text (show_buffer_usage's has_shared/shared-buffer
// branch in postgres/src/backend/commands/explain.c), omitting the whole
// line when all four counters are zero and omitting each individual
// hit=/read=/dirtied=/written= term when that counter is zero.
// formatHashJoinInfoLine renders PG's hash-table line verbatim from
// show_hash_info (explain.c): the two forms differ only in whether the
// originals are shown, and PG shows BOTH originals as soon as EITHER count
// moved. `nbatch > 0` is upstream's whole gate — a join whose build never ran
// (no batch state, so no geometry was chosen) prints nothing at all, which is
// also how goopg represents "this hash join declined batching".
//
// kB rounds UP, PG's BYTES_TO_KILOBYTES.
func formatHashJoinInfoLine(hs *HashJoinStats, timing bool) string {
	if hs == nil {
		return ""
	}
	timing = timing && hs.BuildTimeNs > 0
	if hs.NBatch <= 0 && !timing {
		return ""
	}
	var parts []string
	if hs.NBatch > 0 {
		kb := (hs.SpacePeak + 1023) / 1024
		if hs.NBatch != hs.OrigNBatch || hs.NBuckets != hs.OrigNBuckets {
			parts = append(parts, fmt.Sprintf("Buckets: %d (originally %d)  Batches: %d (originally %d)  Memory Usage: %dkB",
				hs.NBuckets, hs.OrigNBuckets, hs.NBatch, hs.OrigNBatch, kb))
		} else {
			parts = append(parts, fmt.Sprintf("Buckets: %d  Batches: %d  Memory Usage: %dkB",
				hs.NBuckets, hs.NBatch, kb))
		}
	}
	if timing {
		parts = append(parts, fmt.Sprintf("Build Time: %.3f ms", float64(hs.BuildTimeNs)/1e6))
	}
	return strings.Join(parts, "  ")
}

// formatSortStatLine renders one SortStat in PG's text form, verbatim
// from show_sort_info (postgres/src/backend/commands/explain.c:3105):
// `Sort Method: %s  %s: %dkB`. EX0-03c.
func formatSortStatLine(st SortStat) string {
	return fmt.Sprintf("Sort Method: %s  %s: %dkB", st.Method, st.SpaceType, st.SpaceKB)
}

func formatBuffersLine(s *nodeStats) string {
	type count struct {
		name string
		n    int64
	}
	// Only positive counters are shown.
	group := func(name string, counts ...count) string {
		text := ""
		for _, c := range counts {
			if c.n > 0 {
				text += fmt.Sprintf(" %s=%d", c.name, c.n)
			}
		}
		if text != "" {
			text = " " + name + text
		}
		return text
	}
	line := group("shared", count{"hit", s.bufHit}, count{"read", s.bufRead}, count{"dirtied", s.bufDirtied}, count{"written", s.bufWritten})
	temp := group("temp", count{"read", s.tempRead}, count{"written", s.tempWritten})
	if line != "" && temp != "" {
		line += ","
	}
	if line += temp; line == "" {
		return ""
	}
	return "Buffers:" + line
}

// formatIOTimingsLine renders the upstream "I/O Timings: shared read=X.XXX
// write=Y.YYY" text (show_buffer_usage's has_shared_timing branch in
// postgres/src/backend/commands/explain.c), omitting the whole line when
// both counters are zero and each individual read=/write= term when that
// counter is zero. bufWriteTimeNs already folds extend time in (see the
// nodeStats doc comment), matching upstream's single "write=" term — there
// is no separate "extend=" term in real PG's I/O Timings line either. The
// times are naturally zero whenever track_io_timing is off, so no extra
// gate is needed beyond the nonzero check here — unlike TEXT's "Buffers:"
// line this happens to also match the non-text (JSON/XML/YAML) property
// gate goopg uses below, though upstream's non-text branch actually gates
// on the track_io_timing GUC rather than on the values being nonzero
// (goopg's simplification is behaviorally identical in the tested case:
// GUC on and I/O occurred vs. GUC off, differing only when the GUC is on
// but a node touched zero blocks — deferred, ledger).
func formatIOTimingsLine(s *nodeStats) string {
	if s.bufReadTimeNs == 0 && s.bufWriteTimeNs == 0 {
		return ""
	}
	parts := make([]string, 0, 2)
	if s.bufReadTimeNs > 0 {
		parts = append(parts, fmt.Sprintf("read=%.3f", nsToMs(s.bufReadTimeNs)))
	}
	if s.bufWriteTimeNs > 0 {
		parts = append(parts, fmt.Sprintf("write=%.3f", nsToMs(s.bufWriteTimeNs)))
	}
	return "I/O Timings: shared " + strings.Join(parts, " ")
}

// formatWalLine renders the upstream "WAL: records=N bytes=K" text
// (show_wal_usage in postgres/src/backend/commands/explain.c),
// omitting the whole line when both counters are zero and each individual
// records=/bytes= term when that counter is zero. M0122-0003.
func formatWalLine(s *nodeStats) string {
	if s.walRecords == 0 && s.walBytes == 0 {
		return ""
	}
	parts := make([]string, 0, 2)
	if s.walRecords > 0 {
		parts = append(parts, fmt.Sprintf("records=%d", s.walRecords))
	}
	if s.walBytes > 0 {
		parts = append(parts, fmt.Sprintf("bytes=%d", s.walBytes))
	}
	return "WAL: " + strings.Join(parts, " ")
}

// formatMemoryLine renders the upstream "Memory: used=NkB  allocated=NkB"
// text (show_memory_counters in postgres/src/backend/commands/explain.c),
// omitting the whole line when memAllocated is zero. M0122-0003.
func formatMemoryLine(s *nodeStats) string {
	if s.memAllocated == 0 && s.memPeak == 0 {
		return ""
	}
	// used = peak bytes (the most in-use at any point), allocated = total ever allocated
	usedKB := s.memPeak / 1024
	allocatedKB := s.memAllocated / 1024
	return fmt.Sprintf("Memory: used=%dkB  allocated=%dkB", usedKB, allocatedKB)
}

func (o *explainOp) Next() (TupleSlot, error) {
	if o.idx >= len(o.rows) {
		return nil, EOF
	}
	r := o.rows[o.idx]
	o.idx++
	return asSlot(o.Schema(), r), nil
}

func (o *explainOp) showNames(ctx *Context) {
	for _, r := range o.rows {
		if r[0].Kind == KindString {
			r[0] = NewStringDatum(displayCalls(ctx, r[0].StringValue()))
		}
	}
}

func (o *explainOp) Close() error { return nil }

// walkPlan emits one row per node in n with the given indent
// level (0 = root, +1 per descend). Each row carries a single
// KindString datum already formatted as "<indent>->  <node
// label>" — upstream's render shape — except the root which
// has no leading "->".
//
// When opts.Verbose is set, an extra `Output: (col, ...)` line
// is emitted under each node listing its schema columns —
// mirrors upstream's `EXPLAIN VERBOSE` output (M0018-0002).
//
// M0100-0005i: wrapper nodes that PG does not surface as their
// own plan node are skipped:
//   - Project nodes always fold into the child (PG renders the
//     projection inline as part of the parent / scan label;
//     there is no "Projection" plan node in upstream EXPLAIN).
//   - Filter nodes fold into the child when the child is a scan
//     (the predicate surfaces as `Filter: (<pred>)` under the
//     scan label, matching upstream).
//
// PG-style detail lines are emitted under the rendered node:
//   - Sort → `Sort Key: <expr_csv>`
//   - IndexScan → `Index Cond: (<col> = <key>)` (single-col eq)
//   - SeqScan with attached Filter → `Filter: (<pred>)`
//
// `(rows=N)` is only appended when opts.Costs is true (the PG
// default). `EXPLAIN (COSTS OFF) ...` therefore renders bare
// node labels, matching upstream `COSTS OFF` output.
func walkPlan(b *strings.Builder, n optimizer.Node, depth int, rows *[]Row, opts parser.ExplainOptions, hashMem int64, rtableSize int, env ...explainEnv) {
	reg := &subPlanReg{cte: collectCTEHoist(n), hashMemLimit: hashMem}
	if len(env) > 0 {
		reg.explainEnv = env[0]
	}
	reg.reservePGPlanIDs(n)
	reg.rel = newExplainNamesOf(n, rtableSize, opts.Verbose, reg.planID)
	reg.root = n
	depth = emitRootSRFResult(n, depth, rows, opts, reg)
	walkPlanFiltered(n, depth, rows, opts, nil, nil, reg)
}

// walkPlanFiltered is the inner driver for walkPlan. attachedFilter
// is a Filter.Predicate carried down from a Filter wrapper that
// was skipped above us — it is rendered as `Filter:` detail under
// the next scan-like node we render. attachedFilterNode is that same
// wrapper's plan node, carried so the collapsed line can report the
// wrapper's POST-qual row estimate (see below).
func walkPlanFiltered(n optimizer.Node, indent int, rows *[]Row, opts parser.ExplainOptions, attachedFilter optimizer.Expr, attachedFilterNode optimizer.Node, reg *subPlanReg) {
	defer reg.enter(n)()
	if d, ok := n.(*optimizer.CTEDMLPrefix); ok { // no node of PG
		walkPlanFiltered(d.Body, indent, rows, opts, nil, nil, reg)
		return
	}
	// Skip Project wrappers: PG has no "Projection" plan node;
	// the projection is part of the parent / scan's render.
	if p, ok := n.(*optimizer.Project); ok {
		reg.noteResult(p)
		reg.noteTarget(p)
		// R32 (K42): a Project's targets can carry sublinks (Q9's
		// fifteen targetlist CASE subqueries) with no detail line to
		// visit them — the Result-arm precedent in
		// emitNodeDetailLines. Rendered text is discarded; only the
		// assignment side effect (subPlanName → assign) is wanted, so
		// emitSubPlanSubtrees prints them under the child node PG
		// attaches the targetlist to. assign dedupes, so targets
		// shared with lines rendered below cannot renumber.
		for _, t := range p.Targets {
			formatExprQual(t, reg, reg.names().qualify())
		}
		walkPlanFiltered(p.Child, indent, rows, opts, reg.filterBelow(attachedFilter, p), attachedFilterNode, reg)
		return
	}
	// Skip Filter wrappers and push their predicate down to be
	// rendered as `Filter:` detail under the next scan node.
	if f, ok := n.(*optimizer.Filter); ok {
		// R48 Half 1: a trivially-true predicate is what a rewrite left of
		// a condition it took. PG has no such node, so it must not render. Pass through carrying the INCOMING
		// attached filter unchanged, so a real outer filter above a
		// true-wrapper still renders below. ONLY Value:true fires;
		// nil predicates and Value:false take the normal path.
		if b, ok := f.Predicate.(*optimizer.BooleanConst); ok && b != nil && b.Value {
			walkPlanFiltered(f.Child, indent, rows, opts, attachedFilter, attachedFilterNode, reg)
			return
		}
		next := f.Predicate
		nextNode := optimizer.Node(f)
		// Stacked Filter wrappers collapse into ONE `Filter:` line
		// carrying their conjunction — PG prints a node's whole qual
		// list as one line (explain.c show_upper_qual over plan->qual).
		// The inner (closer to the scan) predicate leads: it is
		// evaluated first. Until M0145-0008j only the outermost
		// predicate printed, so a searched leaf's own `a > 1` under a
		// residual EXISTS Filter executed but never appeared.
		// The outermost wrapper stays the row source: its estimate
		// already scales through every inner wrapper below it.
		if attachedFilter != nil {
			next = &optimizer.BinaryOp{Op: parser.OpAnd, Left: f.Predicate, Right: attachedFilter}
			if reg != nil && reg.movedFilter == attachedFilter {
				reg.movedFilter = next // the rows of f have the same columns
			}
			nextNode = attachedFilterNode
		}
		walkPlanFiltered(f.Child, indent, rows, opts, next, nextNode, reg)
		return
	}
	// An inlined CTE is an ordinary subquery in PG, and setrefs removes a
	// subquery scan that carries no qual (trivial_subqueryscan), so the
	// body prints in its place. With a qual it stays a `Subquery Scan`
	// (describePlanVerbose). M0146-0007.
	if cs, ok := n.(*optimizer.CTEScan); ok && attachedFilter == nil && cs.Inlined() {
		walkPlanFiltered(cs.Child, indent, rows, opts, nil, nil, reg)
		return
	}

	indent, afterResult := reg.appendResult(n, indent, rows, opts, nil, func(at, detail int) {
		emitCTESections(rows, at, detail, reg, func(body optimizer.Node, bodyIndent int) {
			walkPlanFiltered(body, bodyIndent, rows, opts, nil, nil, reg)
		})
		reg.claimLevelInitPlans(n, attachedFilterNode)
		emitSubPlanSubtrees(rows, strings.Repeat(" ", detail*2), opts, reg, nil, func(sub optimizer.Node, subIndent int) {
			walkPlanFiltered(sub, subIndent, rows, opts, nil, nil, reg)
		})
	})
	defer afterResult()

	// PG-faithful cumulative indent (postgres/src/backend/commands/explain.c
	// ExplainNode, ~1616-1635): `indent` here is `es->indent` as seen on
	// entry. A node at nonzero incoming indent prints "->  " at `indent*2`
	// raw spaces and bumps the running indent by 2 for it; every node then
	// gets an UNCONDITIONAL +1 for its own name. `childIndent` is the
	// resulting value — what gets handed to this node's children, its
	// detail lines, and any InitPlan/SubPlan/CTE label hanging off it. This
	// is NOT a flat `2*depth`: the "->  " marker lands at raw columns
	// 0, 2, 8, 14, 20 … (deltas 2, 6, 6, 6) as nesting deepens, verified
	// against postgres/src/test/regress/expected/aggregates.out:3158-3165.
	prefix := ""
	arrowIndent := indent
	if indent != 0 {
		prefix = strings.Repeat(" ", indent*2) + "->  "
		arrowIndent = indent + 2
	}
	childIndent := arrowIndent + 1
	label := prefix + describePlanVerbose(n, opts.Verbose, reg.names())
	// COSTS defaults to ON in PostgreSQL (and goopg); only suppress when
	// the user explicitly wrote COSTS OFF (Set.Costs=true and Costs=false).
	showCosts := !opts.Set.Costs || opts.Costs
	if showCosts {
		// The row count belongs to the qual that is rendered ON this line.
		// When a `*Filter` wrapper was collapsed into us above, its
		// predicate prints here as `Filter:`, so its POST-qual estimate is
		// what this line must report — `EstimateRows(n)` is the child's
		// PRE-qual count and understates nothing, it overstates by exactly
		// the filter's selectivity.
		//
		// Upstream never has this gap because the qual and the rowcount
		// live on one struct: `set_baserel_size_estimates` (costsize.c)
		// stores `rel->rows` already multiplied by
		// `clauselist_selectivity(baserestrictinfo)`, and `cost_agg`
		// likewise sets `path->rows` only after scaling `output_tuples` by
		// the HAVING quals' selectivity. goopg splits the two across a
		// wrapper node, so the renderer has to put them back together.
		//
		// goopg's ESTIMATOR was always right here — a parent node reads
		// `EstimateRows(*Filter)` and sees the filtered count. Only the
		// collapsed line lied, which made EXPLAIN (the acceptance
		// instrument for the DS05 `plans` channel and estimate-audit)
		// disagree with PG by one selectivity factor on every filtered
		// scan and every HAVING.
		rowSrc := reg.costSource(n)
		if attachedFilterNode != nil {
			rowSrc = attachedFilterNode
		}
		est := optimizer.EstimateRows(rowSrc)
		if est <= 0 {
			est = 1
		}
		// PG's cost annotation, from the path the planner chose (take2 P0-02).
		// `rows=` comes from the SAME carrier since C-20a's successor, so the
		// line no longer states one estimator's costs beside another's rows.
		est, startup, total, width := explainNodeCostFields(rowSrc, est)
		width = reg.lineWidth(width)
		if v, ok := n.(*optimizer.Values); ok && attachedFilterNode != nil && reg.results[v] != nil {
			width = optimizer.TupleWidth(reg.results[v].Output())
		}
		label += fmt.Sprintf("  (cost=%.2f..%.2f rows=%d width=%d)", startup, total, est, width)
	}
	*rows = append(*rows, Row{NewStringDatum(label)})

	// Detail indent: the node's own post-increment `childIndent`, in raw
	// spaces — mirrors PG's `Sort Key:` / `Index Cond:` / `Filter:` /
	// `Output:` indent convention (explain.c's ExplainPropertyText et al.
	// all indent at the CURRENT es->indent, same column for every property
	// of a node).
	detailIndent := strings.Repeat(" ", childIndent*2)
	// explain.c ExplainNode: right after the node line, before Output and
	// every other property, TEXT format prints `Disabled: true` for a node
	// an enable_* GUC turned off (plan_is_disabled; M0148-0001f).
	if explainNodeDisabled(n) || (attachedFilterNode != nil && explainNodeDisabled(attachedFilterNode)) {
		*rows = append(*rows, Row{NewStringDatum(detailIndent + "Disabled: true")})
	}
	// explain.c ExplainNode: VERBOSE's show_plan_tlist runs next — before
	// Inner Unique and the node-type switch that prints every qual and key
	// (M0148-0001f).
	if opts.Verbose {
		if cols := explainOutputNames(n, reg); len(cols) > 0 {
			*rows = append(*rows, Row{NewStringDatum(detailIndent + "Output: " + strings.Join(cols, ", "))})
		}
	}
	if unique, join := explainInnerUnique(n); unique && opts.Verbose || join && explainStructuredFormat(opts.Format) {
		*rows = append(*rows, Row{NewStringDatum(fmt.Sprintf("%sInner Unique: %t", detailIndent, unique))})
	}
	reg.withFilterSrc(attachedFilterNode, func() {
		emitNodeDetailLines(n, detailIndent, opts.Verbose, rows, attachedFilter, reg)
	})
	if line := reg.hashAggLine(n, !opts.Set.Costs || opts.Costs); line != "" {
		*rows = append(*rows, Row{NewStringDatum(detailIndent + line)})
	}
	foreignExplainLines(n, detailIndent, opts.Verbose, rows, reg.names())
	conflictExplainLines(n, detailIndent, nil, rows, reg)

	if so, ok := n.(*optimizer.SetOp); ok && so.SubplansRemoved > 0 {
		*rows = append(*rows, Row{NewStringDatum(fmt.Sprintf("%sSubplans Removed: %d", detailIndent, so.SubplansRemoved))})
	}

	// The `CTE <name>` sections belong to the top plan node, before its
	// InitPlans and children — upstream prints them from the top node's
	// subplan list (M0125-0049; explain_cte.go carries the shape).
	emitCTESections(rows, indent, childIndent, reg, func(body optimizer.Node, bodyIndent int) {
		walkPlanFiltered(body, bodyIndent, rows, opts, nil, nil, reg)
	})

	// M0146-0104: a query level's initPlans print on its top node
	// (SS_attach_initplans), queued here before any node below references
	// them.
	reg.claimLevelInitPlans(n, attachedFilterNode)
	reg.takePassed(n)

	// Sublinks referenced by this node's detail lines print their
	// inner plan as an indented `SubPlan N` subtree, as upstream's
	// ExplainSubPlans does. n becomes the ancestor plan node for the
	// duration (upstream's push_ancestor_plan): a correlated reference
	// inside the sublink is deparsed against THIS node's namespace, not
	// the relation the sublink itself scans.
	leaveSublinks := reg.enterSublinks(n)
	deferred := reg.deferSubPlans()
	emitSubPlanSubtrees(rows, detailIndent, opts, reg, nil, func(sub optimizer.Node, subIndent int) {
		walkPlanFiltered(sub, subIndent, rows, opts, nil, nil, reg)
	})
	leaveSublinks()
	// The subPlan list prints after the children (deferSubPlans).
	defer func() {
		if len(deferred) == 0 {
			return
		}
		leaveSublinks := reg.enterSublinks(n)
		reg.requeueSubPlans(deferred)
		emitSubPlanSubtrees(rows, detailIndent, opts, reg, nil, func(sub optimizer.Node, subIndent int) {
			walkPlanFiltered(sub, subIndent, rows, opts, nil, nil, reg)
		})
		leaveSublinks()
	}()

	for _, c := range renderChildren(n, reg.cte) {
		if paramInnerChild(n, c) {
			if q, _, applies := renderedParamQual(n); applies && q != nil {
				restoreRow, restore := reg.enterParamRow(n), reg.enterParamInner(n, c)
				walkPlanFiltered(c, childIndent, rows, opts, q, c, reg)
				restore()
				restoreRow()
				continue
			}
		}
		ci := childIndent
		if lbl, ok := hashBuildChild(n, c); ok {
			ci = emitHashNodeLine(rows, lbl, childIndent, c, showCosts, nil)
			emitHashOutput(rows, c, ci, opts, reg)
		}
		if srfNeedsResultAbove(c) {
			ci = emitHashNodeLine(rows, "Result", ci, c, showCosts, nil)
			emitSRFResultOutput(rows, c, ci, opts, reg)
		}
		if out, ok := treeResultOutput(n, c, reg); ok {
			ci = emitHashNodeLine(rows, "Result", ci, c, showCosts, nil)
			if opts.Verbose {
				*rows = append(*rows, Row{NewStringDatum(strings.Repeat(" ", ci*2) + "Output: " + strings.Join(out, ", "))})
			}
		}
		restore := reg.enterParamInner(n, c)
		walkPlanFiltered(c, ci, rows, opts, nil, nil, reg)
		restore()
	}
}

// noteTarget remembers the width of the statement's target list, which the first line
// shows: the node that computes it for PostgreSQL has the columns of its relation here.
func (reg *subPlanReg) noteTarget(p *optimizer.Project) {
	if reg == nil || reg.root != optimizer.Node(p) || len(p.Output()) == 0 || srfNeedsResultAbove(p) {
		return
	}
	in := skipProjects(p)
	for f, ok := in.(*optimizer.Filter); ok; f, ok = in.(*optimizer.Filter) {
		in = skipProjects(f.Child)
	}
	if _, foreign := in.(*optimizer.ForeignScan); !foreign { // that has the remote width
		reg.rootWidth = optimizer.DisplayWidth(p)
	}
}

// lineWidth is the width for the line of a node, whose estimates have width.
func (reg *subPlanReg) lineWidth(width int) int {
	if reg == nil || reg.rootWidth == 0 {
		return width
	}
	width, reg.rootWidth = reg.rootWidth, 0
	return width
}

// noteResult remembers the target list of a Result without a FROM item, for costSource.
func (reg *subPlanReg) noteResult(p *optimizer.Project) {
	if v, ok := p.Child.(*optimizer.Values); ok && reg != nil && optimizer.Node(p) != reg.existsBody && v.VirtualSource == nil && len(v.Output()) == 0 {
		if reg.results == nil {
			reg.results = map[*optimizer.Values]*optimizer.Project{}
		}
		reg.results[v] = p
	}
}

// collatedKey is a column with a COLLATE clause as the key of a sort over input: the
// column itself if the target list has that first (find_ec_member_matching_expr).
func (reg *subPlanReg) collatedKey(c *optimizer.CollateExpr, input optimizer.Node) optimizer.Expr {
	col, ok := c.Operand.(*optimizer.ColumnRef)
	if !ok || reg == nil {
		return c
	}
	plain, ok := optimizer.EntryOfExpr(col, input)
	if _, known := reg.targetList(reg.currentNode(), false); !ok || !known {
		return c
	}
	for _, e := range reg.targets[reg.currentNode()] {
		if e == plain {
			return col
		}
		if in, ok := e.Expr.(*optimizer.CollateExpr); ok {
			if of, ok := in.Operand.(*optimizer.ColumnRef); ok && of.Name == col.Name {
				break
			}
		}
	}
	return c
}

// costSource is the node that has the estimates for the line of n.
func (reg *subPlanReg) costSource(n optimizer.Node) optimizer.Node {
	if v, ok := n.(*optimizer.Values); ok && reg != nil {
		if p := reg.results[v]; p != nil {
			return p
		}
	}
	return n
}

// srfNeedsResultAbove reports whether the node printed for c is a
// ProjectSet with an SRF inside an enclosing scalar expression — a cast of
// each unnest element (`unnest(...)::integer`) or a wrapper
// (`generate_series(1, n) % 4`). PG's split_pathtarget_at_srfs (tlist.c)
// evaluates the bare SRF in the ProjectSet and the expression over it in a
// Result above (aggregates.sql v_pagg_test: `Sort -> Result -> ProjectSet`);
// goopg's ProjectSet evaluates both, so EXPLAIN synthesises that Result, as
// it does the Hash node over a hash join's build side (M0148-0001i2).
func srfNeedsResultAbove(c optimizer.Node) bool {
	for c != nil {
		switch w := c.(type) {
		case *optimizer.Project:
			c = w.Child
			continue
		case *optimizer.Filter:
			c = w.Child
			continue
		case *optimizer.ProjectSet:
			return optimizer.ProjectSetNeedsResult(w)
		}
		return false
	}
	return false
}

// emitRootSRFResult prints the Result PG plans above a top-level ProjectSet
// whose SRFs feed enclosing expressions (`SELECT generate_series(1, 2) + 1`),
// and returns the indent the ProjectSet then renders at. Below a parent the
// Result is synthesised by the child loop instead (M0149-0001h1a78a).
func emitRootSRFResult(n optimizer.Node, depth int, rows *[]Row, opts parser.ExplainOptions, reg *subPlanReg) int {
	if depth != 0 || !srfNeedsResultAbove(n) {
		return depth
	}
	line := "Result"
	if !opts.Set.Costs || opts.Costs {
		ps := skipProjects(n)
		est := optimizer.EstimateRows(ps)
		if est <= 0 {
			est = 1
		}
		est, startup, total, width := explainCostFields(ps, est)
		line += fmt.Sprintf("  (cost=%.2f..%.2f rows=%d width=%d)", startup, total, est, width)
	}
	*rows = append(*rows, Row{NewStringDatum(line)})
	emitSRFResultOutput(rows, n, 1, opts, reg)
	return 1
}

// skipProjects steps down through Project wrappers, which EXPLAIN folds.
func skipProjects(n optimizer.Node) optimizer.Node {
	for {
		p, ok := n.(*optimizer.Project)
		if !ok || p.Child == nil {
			return n
		}
		n = p.Child
	}
}

// hashBuildChild reports whether c is the input a hash join n builds its
// table from, and the label of the node PG plans over it: create_hashjoin_plan
// always puts a Hash node (Parallel Hash for a parallel_hash join) on the
// build side. goopg's join operator builds the table itself, so EXPLAIN
// synthesises that node (M0146-0005ck).
func hashBuildChild(n, c optimizer.Node) (string, bool) {
	j, ok := n.(*optimizer.Join)
	if !ok || j.Algo != optimizer.JoinAlgoHash || c == nil {
		return "", false
	}
	build := j.Right
	if j.BuildLeft {
		build = j.Left
	}
	if c != build {
		return "", false
	}
	if j.ParallelHash {
		return "Parallel Hash", true
	}
	return "Hash", true
}

// hashNodeCost is the Hash node's estimate: create_hashjoin_plan copies the
// input's size and sets startup = total = the input's total cost.
func hashNodeCost(c optimizer.Node) (est int64, cost float64, width int) {
	// The input's printed line is the node a Project wrapper collapses into
	// (walkPlanFiltered skips Projects), so read the cost there too.
	for {
		p, ok := c.(*optimizer.Project)
		if !ok || p.Child == nil {
			break
		}
		c = p.Child
	}
	est = optimizer.EstimateRows(c)
	if est <= 0 {
		est = 1
	}
	est, _, cost, width = explainCostFields(c, est)
	return est, cost, width
}

// hashInputStats is the instrumentation of the Hash node's input: the
// child's own entry, or the node a Project / Filter wrapper collapses into
// (the text walker reads the same entry for the child's line).
func hashInputStats(c optimizer.Node, stats nodeStatsTable) *nodeStats {
	for c != nil {
		if s, ok := stats[c]; ok && s != nil {
			return s
		}
		switch w := c.(type) {
		case *optimizer.Filter:
			c = w.Child
		case *optimizer.Project:
			c = w.Child
		default:
			return nil
		}
	}
	return nil
}

// emitHashNodeLine prints the synthesised Hash node above a hash join's build
// input at the child's indent and returns the indent its own child takes.
// ANALYZE reports the input's actuals: the Hash node returns no tuples to its
// parent in PG, but its instrumentation counts the rows it consumed, and its
// time is when the table was complete (both ends of the input's total).
func emitHashNodeLine(rows *[]Row, label string, indent int, c optimizer.Node, showCosts bool, s *nodeStats) int {
	line := strings.Repeat(" ", indent*2) + "->  " + label
	if showCosts {
		est, cost, width := hashNodeCost(c)
		startup := cost
		if label == "Result" {
			// The Result PG plans above a ProjectSet streams: its startup
			// is the ProjectSet's, not its total (create_projection_path).
			_, startup, _, _ = explainCostFields(skipProjects(c), est)
		}
		line += fmt.Sprintf("  (cost=%.2f..%.2f rows=%d width=%d)", startup, cost, est, width)
	}
	if s != nil && s.loops == 0 {
		// explain.c ExplainNode: an instrumented node with nloops == 0.
		line += " (never executed)"
	} else if s != nil {
		rowsAvg := rowsPerLoop(s.rowsOut, s.loops)
		if s.timing {
			line += fmt.Sprintf(" (actual time=%.3f..%.3f rows=%.2f loops=%d)",
				msPerLoop(s.totalNs, s.loops), msPerLoop(s.totalNs, s.loops), rowsAvg, s.loops)
		} else {
			line += fmt.Sprintf(" (actual rows=%.2f loops=%d)", rowsAvg, s.loops)
		}
	}
	*rows = append(*rows, Row{NewStringDatum(line)})
	return indent + 3
}

// noteUsage keeps the counters of a projection or filter that is printed with the
// node below it, for takeUsage. The outermost one has counted for all of them.
func (r *subPlanReg) noteUsage(s *nodeStats) {
	if r != nil && r.usage == nil {
		r.usage = s
	}
}

// takeUsage returns the noted counters, or s if there are none.
func (r *subPlanReg) takeUsage(s *nodeStats) *nodeStats {
	if r != nil && r.usage != nil {
		s, r.usage = r.usage, nil
	}
	return s
}

// appendUsageLines prints what BUFFERS, WAL and MEMORY ask for (show_buffer_usage,
// show_wal_usage).
func appendUsageLines(rows *[]Row, indent string, opts parser.ExplainOptions, s *nodeStats) {
	if s == nil {
		return
	}
	add := func(line string) {
		if line != "" {
			*rows = append(*rows, Row{NewStringDatum(indent + line)})
		}
	}
	if opts.Buffers {
		add(formatBuffersLine(s))
		add(formatIOTimingsLine(s))
	}
	if opts.Wal {
		add(formatWalLine(s))
	}
	if opts.Memory {
		add(formatMemoryLine(s))
	}
}

// emitSubPlanSubtrees drains the sublinks assigned while rendering
// the current node and prints each as
//
//	SubPlan N
//	  ->  <inner plan tree>
//
// render walks one sublink's inner plan at the given indent. The
// queue is drained in a loop because a sublink's own plan can
// reference further sublinks, which assign higher numbers as they
// are rendered (matching upstream's nested-SubPlan output).
// spStats is unused for text since M0122-0021: PG prints the bare
// `SubPlan N` / `InitPlan N` label (explain.c ExplainSubPlans) and reports
// the subtree's work through each node's own (actual …), which goopg now
// prints too. The sublink counters stay in ctx.SubPlanStats for tests and
// diagnostics.
func emitSubPlanSubtrees(rows *[]Row, detailIndent string, opts parser.ExplainOptions, reg *subPlanReg, spStats map[optimizer.Expr]*SubPlanSiteStats, render func(optimizer.Node, int)) {
	for {
		pending := reg.takePending()
		if len(pending) == 0 {
			return
		}
		for _, sp := range pending {
			// A non-correlated scalar SubqueryExpr is an InitPlan (upstream
			// plan_name "InitPlan %d", rendered bare — see subPlanName); the
			// rest keep the `SubPlan N` label. Same discriminator as
			// subPlanName so the number and its subtree agree.
			kind := "SubPlan"
			if optimizer.SublinkIsInitPlan(sp.expr) {
				kind = "InitPlan"
			}
			line := detailIndent + fmt.Sprintf("%s %d", kind, sp.n)
			*rows = append(*rows, Row{NewStringDatum(line)})
			if sp.plan != nil {
				if _, ok := sp.expr.(*optimizer.ExistsExpr); ok {
					reg.existsBody = sp.plan
				}
				// A PARAM_EXEC inside this body is supplied by this exact
				// owning sublink. Keep the source map active only while the
				// body renders; nested sublinks install their own map and then
				// restore this one. Malformed or unsupported owners deliberately
				// install nil, so an inner body can never borrow an outer
				// owner's slot merely because the statement-wide IDs happen to
				// share a number.
				var prevParamSources map[int]*optimizer.ColumnRef
				var prevParamNames map[int]string
				var prevParamOwner, prevParamScope optimizer.Node
				if reg != nil {
					prevParamSources = reg.execParamSources
					prevParamNames = reg.execParamNames
					reg.execParamNames = forwardedParamNames(sp.expr, reg)
					reg.execParamSources = subPlanExecParamSources(sp.expr)
					prevParamOwner = reg.execParamOwner
					reg.execParamOwner = sp.paramOwner
					prevParamScope = reg.execParamScope
					reg.execParamScope = sp.paramScope
				}
				// A sublink body brings its own range-table entries
				// (Q30's `ctr2` lives only inside SubPlan 1), and they
				// must be named before any of its detail lines render.
				// Registering here rather than in one root-level pass
				// keeps the walk to the tree planChildren exposes —
				// sublink plans hang off expressions, not off it.
				reg.names().collect(sp.plan)
				// The `SubPlan N` / `InitPlan N` label was printed at
				// this owner's own childIndent (detailIndent = that
				// value in raw spaces), matching upstream's plan_name
				// branch printing at the CURRENT es->indent. Upstream
				// then does an UNCONDITIONAL `es->indent++` (only +1,
				// not +2 — the body's own "->  " arrow is what adds the
				// +2, once ExplainNode is entered for it) before
				// rendering the body, so the body's incoming indent is
				// childIndent+1 = len(detailIndent)/2 + 1. Verified
				// against postgres/src/test/regress/expected/
				// subselect.out:380-391 (nested SubPlan/InitPlan).
				render(sp.plan, len(detailIndent)/2+1)
				if reg != nil {
					reg.execParamSources = prevParamSources
					reg.execParamNames = prevParamNames
					reg.execParamOwner = prevParamOwner
					reg.execParamScope = prevParamScope
				}
			}
		}
	}
}

// childAggregateThroughFilters resolves the Aggregate whose output a Sort
// key (or upper qual) reads: the Sort arm's direct child modulo stacked
// Filter wrappers. Only Filter wrappers are skipped — they are
// coordinate-preserving (Filter.Output is its child's schema), while a
// Project between the Sort and the Aggregate would re-coordinate the key
// indices, so anything else fails closed to nil (today's rendering).
func childAggregateThroughFilters(n optimizer.Node) *optimizer.Aggregate {
	for {
		f, ok := n.(*optimizer.Filter)
		if !ok {
			break
		}
		if f.Child == nil {
			return nil
		}
		n = f.Child
	}
	agg, _ := n.(*optimizer.Aggregate)
	return agg
}

// expandAggOutputRef — R65 Arm A. PG's upper-qual/Sort-key deparse chases an
// OUTER_VAR through the child aggregate's targetlist and prints the
// underlying aggregate call (ruleutils.c get_variable), while goopg's
// ColumnRef renders the output alias (`Sort Key: sum`). Resolve col against
// agg's output positions — [group exprs..., agg calls..., grouping
// masks..., passthrough...] — and expand ONLY an Aggs-section hit, as a
// synthesised FuncCall over the call's own args rendered through the
// existing FuncCall arm (so qualification matches the child's own
// printing, e.g. `partsupp.ps_supplycost`). GroupExprs/Passthrough hits
// keep today's rendering: Q11's Group Key already pairs, and the
// BareVarKeysUnchanged pin (`Sort Key: a` over a scan) never reaches here
// with an Aggregate child.
//
// The S18 sibling pair is unaffected: group keys render from
// p.GroupExprs directly, never through this resolver, so the "computed
// Group Key" shape stays out of scope by construction.
//
// Fail-closed: any coordinate doubt (out-of-range Index, output-schema
// name mismatch — the same name-level robustness today's purely
// name-based ColumnRef rendering already relies on) or an
// un-synthesisable call (FILTER, ORDER BY, WITHIN GROUP, nil arg on a
// non-Star call, or the incoherent Star+Distinct combination) returns
// ok=false and the caller keeps today's text. Star and DISTINCT calls
// synthesise since R66 (Arms Star/Distinct); the list above is what
// remains declined.
func expandAggOutputRef(col *optimizer.ColumnRef, agg *optimizer.Aggregate) (optimizer.Expr, bool) {
	if col == nil || agg == nil || col.Name == "" {
		return nil, false
	}
	nGroup := len(agg.GroupExprs)
	idx := col.Index
	if idx < nGroup || idx >= agg.GroupingMaskColOffset() {
		return nil, false
	}
	sch := agg.Output()
	if idx < 0 || idx >= len(sch) || sch[idx].Name != col.Name {
		return nil, false
	}
	call := &agg.Aggs[idx-nGroup]
	// R66 Arms Star/Distinct: a Star call with no arg synthesises
	// `count(*)`; a Distinct call synthesises `count(DISTINCT x)`.
	// Anything else un-synthesisable (FILTER, ORDER BY, WITHIN GROUP,
	// nil arg on a non-Star call, or the incoherent Star+Distinct
	// combination, which no valid SQL produces) keeps today's text.
	if call.Filter != nil || len(call.OrderBy) > 0 || call.WithinGroup {
		return nil, false
	}
	if call.Star {
		if call.Distinct || call.Arg != nil || call.Arg2 != nil || len(call.ExtraArgs) > 0 {
			return nil, false
		}
		return &optimizer.FuncCall{Name: call.Name, Star: true}, true
	}
	if call.Arg == nil {
		return nil, false
	}
	return synthAggCall(call)
}

// synthAggCall builds the render-only FuncCall for an aggregate call the
// admission checks already passed. Shared by expandAggOutputRef
// (same-level: Sort key/HAVING qual naming a child-aggregate output) and
// resolveKeySource's cross-aggregate hop (transitive: Q13's `c_count` →
// inner `count(o_orderkey)`), where the caller's name guard cannot apply
// across scopes (probe-D positional rule) and only these structural
// checks decide.
func synthAggCall(call *optimizer.AggregateCall) (optimizer.Expr, bool) {
	if call.Filter != nil || len(call.OrderBy) > 0 || call.WithinGroup {
		return nil, false
	}
	// A no-table (table-0, alias/output-derived) operand would render a
	// half-chased call PG never prints (DS Q49's `((sum / sum))` vs PG's
	// `in_web.return_ratio`): the call is real, its arguments are not
	// source text. Decline the whole synthesis, not just the operand.
	for _, a := range append([]optimizer.Expr{call.Arg, call.Arg2}, call.ExtraArgs...) {
		if a == nil {
			continue
		}
		if exprHasTableZeroRef(a) {
			return nil, false
		}
	}
	if call.Star {
		if call.Distinct || call.Arg != nil || call.Arg2 != nil || len(call.ExtraArgs) > 0 {
			return nil, false
		}
		return &optimizer.FuncCall{Name: call.Name, Star: true}, true
	}
	if call.Arg == nil {
		return nil, false
	}
	args := make([]optimizer.Expr, 0, 2+len(call.ExtraArgs))
	args = append(args, call.Arg)
	if call.Arg2 != nil {
		args = append(args, call.Arg2)
	}
	args = append(args, call.ExtraArgs...)
	if call.Distinct {
		return &optimizer.FuncCall{Name: call.Name, Args: args, Distinct: true, Variadic: call.ExplicitArray}, true
	}
	return &optimizer.FuncCall{Name: call.Name, Args: args, Variadic: call.ExplicitArray}, true
}

// isArrayExpr reports a VARIADIC array that was not split into its elements.
func isArrayExpr(e optimizer.Expr) bool {
	if f, ok := e.(*optimizer.FuncCall); ok && f.Name == "array_construct" {
		return true
	}
	t := optimizer.ExprType(e)
	return t.IsArray || strings.HasSuffix(t.Name, "[]")
}

// groupingMaskCall rebuilds the GROUPING(...) call an Aggregate's grouping-
// mask output column at position j materialises, from the per-call argument
// slots (Aggregate.GroupingMaskSlots) and the group expressions they name —
// PG deparses such a key as `(GROUPING(unhashable_col, unsortable_col))`
// where goopg printed the output label `grouping` (M0146-0005cf). Declines
// on any position or slot that does not resolve.
func groupingMaskCall(agg *optimizer.Aggregate, j int) (optimizer.Expr, bool) {
	if agg == nil {
		return nil, false
	}
	i := j - agg.GroupingMaskColOffset()
	if i < 0 || i >= len(agg.GroupingMasks) || i >= len(agg.GroupingMaskSlots) {
		return nil, false
	}
	slots := agg.GroupingMaskSlots[i]
	if len(slots) == 0 {
		return nil, false
	}
	args := make([]optimizer.Expr, len(slots))
	for k, slot := range slots {
		if slot < 0 || slot >= len(agg.GroupExprs) || agg.GroupExprs[slot] == nil ||
			exprHasSubplanOrOuterRef(agg.GroupExprs[slot]) {
			return nil, false
		}
		args[k] = agg.GroupExprs[slot]
	}
	return &optimizer.FuncCall{Name: "GROUPING", Args: args}, true
}

// sortGroupKeySource — R66 Arm S. A Sort key naming a GROUP-BY output
// position (not a computed aggregate) is PG's OUTER_VAR into the child's
// grouping list, so render the grouping expression itself instead of the
// output alias (goopg `Sort Key: nation` vs PG `Sort Key: nation.n_name`).
// Only the same-level coordinate check from R65 is reused: the key must
// name the child aggregate's own output position idx
// (`Output()[idx].Name`), with an explicit non-negative bound. The
// grouping expression renders through the caller's pipeline, so the S18
// wrap behaves exactly as it does on the Group Key line's sibling
// (ExtractExpr parenthesised in Sort Key, bare in Group Key — PG's own
// split, verified on the Q9 live pair).
//
// Fail-closed: anything that is not a plain group position (masks,
// passthrough, grouping sets — whose output layout differs), or a
// grouping expression carrying sublinks / outer references (whose
// numbering belongs to the main plan walk, never to a key line),
// keeps today's text. Where GroupExprs is itself alias-named, the
// caller chases it further via resolveKeySource (Slice 2); a chase
// miss falls back to this direct render.
func sortGroupKeySource(col *optimizer.ColumnRef, agg *optimizer.Aggregate) (optimizer.Expr, bool) {
	if col == nil || agg == nil || col.Name == "" {
		return nil, false
	}
	// M0146-0005cd: grouping sets keep the group-prefix layout
	// ([groups|aggs|grouping masks|passthrough], GroupingMaskColOffset), so
	// output position idx < len(GroupExprs) is GroupExprs[idx] as for plain
	// grouping — PG's `Sort Key: ('store channel'::text), …` above a
	// MixedAggregate (TPC-DS Q5/Q77). The name check below still guards.
	idx := col.Index
	if idx < 0 || idx >= len(agg.GroupExprs) {
		return nil, false
	}
	sch := agg.Output()
	if idx >= len(sch) || sch[idx].Name != col.Name {
		return nil, false
	}
	src := agg.GroupExprs[idx]
	if src == nil || exprHasSubplanOrOuterRef(src) {
		return nil, false
	}
	return src, true
}

// resolveKeySource — R66 Slice 2 (families G/T). Chases a grouping key
// past goopg-internal republishing layers to the source expression PG
// prints: boundary/narrowing Projects (which rename outputs to SELECT
// aliases) are transparent to PG's OUTER_VAR deparse, so goopg must
// look through them instead of printing the alias.
//
// The chase stops where PG keeps a naming boundary, approximated by
// goopg-visible markers (never by guessing PG's plan): a CTE-output
// reference (Q54 `my_customers.*`, PG flattened per K31) and a Filter
// carrying a sublink predicate on the path (Q44's HAVING-shaped Filter
// above the avg agg; PG keeps SubqueryScan v1 with the InitPlan
// inside) both decline and keep today's alias text — nearer PG's
// boundary alias than half-chased internals.
//
// Chase (expr, node), depth-capped, fail-closed at every step:
//   - Sort, Gather, Gather Merge, or Filter whose Predicate carries no
//     sublink, with nout == ncout (definitional position preservation,
//     plan.go:1785/:1573):
//     step into the child.
//   - Project (!IsolatedScope — view-rename/unnest boundaries stop and
//     keep today's text): at chase position j, a bare-ColumnRef target
//     naming a no-table (table-0, aggregate-output-derived) position
//     with a child-output name match descends; a bare-ColumnRef target
//     naming a real BASE table with a name match at the pointed
//     position STOPS and renders (Q7/Q9 `n_name`) — but a qualifier
//     naming a statement CTE declines (Q54); a computed target STOPS
//     and renders (ExtractExpr) unless it carries derived inputs;
//     anything else declines.
//   - Aggregate (GroupingSets == nil carried over): a group position
//     naming a base-table column stops and renders (a CTE qualifier
//     declines); any other group position recurses into GroupExprs; an Aggs position synthesises via
//     synthAggCall — positionally, with NO name check (cross-scope
//     names never agree: probe-D `c` vs `count`, Q13 `c_count` vs
//     `count`; the pass-through rename maps already matched names).
//   - Anything else (joins, scans, CTE scans, Memoize): decline.
// A nil/false return keeps the caller's today's text; the caller
// applies its own S18 wrap to a hit.
func resolveKeySource(expr optimizer.Expr, node optimizer.Node, reg *subPlanReg) (optimizer.Expr, bool) {
	return resolveKeySourceAt(expr, node, reg, false)
}

// resolveKeySourceAt is resolveKeySource with the pinning decision preset:
// pinned starts the chase as if it had already crossed a join, so what it
// returns is named in the node that evaluates it (pinKeyExprNames). An
// aggregate argument chased into the aggregate's own input needs that: it is
// printed inside a call rendered far above the node it names.
func resolveKeySourceAt(expr optimizer.Expr, node optimizer.Node, reg *subPlanReg, pinned bool) (optimizer.Expr, bool) {
	return resolveKeySourceDepth(expr, node, reg, pinned, 4)
}

// resolveKeySourceDepth is resolveKeySourceAt with the republishing-layer
// bound as a parameter. A join's attached Filter starts above the search
// boundary's own Projects (a narrowing one and the binding-order one), so its
// chase needs more levels before it reaches a leaf's body (M0146-0224).
func resolveKeySourceDepth(expr optimizer.Expr, node optimizer.Node, reg *subPlanReg, pinned bool, maxDepth int) (optimizer.Expr, bool) {
	if expr == nil || node == nil || exprHasSubplanOrOuterRef(expr) {
		return nil, false
	}
	cteNames := cteNameSet(reg)
	cur := expr
	// steps bounds the free (depth-neutral) crossings below — joins and
	// labelling wrappers — so a malformed plan cannot loop.
	steps := 0
	// crossedJoin: past a join the source expression belongs to a query
	// level whose relation ids may collide with the printed node's, so what
	// the chase returns is rendered with its columns pinned to the node that
	// evaluates them (pinKeyExprNames) — PG's deparse resolves each Var in
	// the plan node that produces it (regress join.sql's
	// `(SELECT a c1, COALESCE(a) c2 FROM group_tbl t2)` under `t1`).
	crossedJoin := pinned
	// wantRel is the first relation the chase has seen the key name (its
	// own SourceTableIdx, or a target's on the way down). Where the walk
	// crosses a join or ends at a scan it must land on that same relation;
	// otherwise the published positions disagree with the key's own
	// naming (regress partition_join's `t2.b` over a narrowing scaffold
	// whose position holds t1.b) and the chase declines, keeping today's
	// text rather than printing another relation's column.
	//
	// The comparison is only meaningful while the column still carries the
	// key's own name: ids restart per query level, and a subquery column
	// reached through an alias (`s.c1` → `t2.a`, regress join.sql) has
	// another level's id by construction. So the check fires only when the
	// landing column keeps wantName — the same-named column of a different
	// relation, which is exactly the mislabel it guards against.
	var wantRel int16
	wantName := ""
	if c, ok := expr.(*optimizer.ColumnRef); ok && !pinned {
		// A pinned chase starts from an aggregate's argument, whose
		// relation id belongs to the aggregate's input numbering, not to
		// the nodes the walk crosses (TPC-DS Q71's `ext_price`: 2 at the
		// aggregate, 1 on the Project below). The identity check would
		// compare unrelated ids, so only the name checks apply there.
		wantRel, wantName = c.SourceTableIdx, c.Name
	}
	relMismatch := func(name string, rel int16) bool {
		return wantRel != 0 && rel != 0 && name == wantName && rel != wantRel
	}
	for depth := 0; depth < maxDepth; depth++ {
		if steps++; steps > 64 {
			return nil, false
		}
		switch n := node.(type) {
		case *optimizer.Join, *optimizer.NestedLoopIndexJoin:
			// M0146-0005bz: PG deparses an upper node's OUTER_VAR through
			// the join that produced it, down to the relation or grouping
			// node that computes the column (TPC-DS Q73's `Sort Key:
			// (count(*)) DESC, customer.c_last_name` over a join). A join
			// publishes left ++ right (semi/anti: left only) at the same
			// positions, so a column steps into the input that holds it,
			// renumbered there; a name mismatch declines. Free of chase
			// depth, like the labelling wrappers: a join tree is not a
			// republishing layer.
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok || col.Index < 0 {
				return nil, false
			}
			var left, right optimizer.Node
			leftOnly := false
			switch j := n.(type) {
			case *optimizer.Join:
				left, right = j.Left, j.Right
				leftOnly = j.Type == optimizer.JoinTypeSemi || j.Type == optimizer.JoinTypeAnti
			case *optimizer.NestedLoopIndexJoin:
				left, right = j.Outer, j.Inner
				leftOnly = j.Type == optimizer.JoinTypeSemi || j.Type == optimizer.JoinTypeAnti
			}
			if left == nil || right == nil || len(n.Output()) <= col.Index {
				return nil, false
			}
			lout := left.Output()
			// The position arithmetic is only as good as the layout: a
			// join whose published row is not literally left ++ right
			// (a swapped build side, a search-root republication) would
			// map a position onto the other input's same-named column
			// (regress partition_join: `t2.b` read as `t1.b`). Verify the
			// whole row, name and relation, before stepping.
			out := n.Output()
			if leftOnly {
				out = out[:min(len(out), len(lout))] // without the marks for LockRows
			}
			if !joinOutputIsConcat(out, lout, right.Output(), leftOnly) {
				return nil, false
			}
			next, idx := left, col.Index
			if idx >= len(lout) {
				if leftOnly {
					return nil, false
				}
				next, idx = right, idx-len(lout)
			}
			nout := next.Output()
			if idx >= len(nout) || nout[idx].Name != col.Name {
				return nil, false
			}
			// A reference that names its relation must land on that
			// relation's column: goopg can carry an Index that disagrees
			// with SourceTableIdx across a FULL join's merged columns
			// (regress partition_join's `t2.b`), and the relation id is the
			// rendering's truth, so a disagreement declines.
			// A table-0 output column (an aggregate's result, a computed
			// target) carries no relation to compare (TPC-DS Q61's
			// `promotions` over a cross join of two aggregate subqueries,
			// M0146-0005ce); relMismatch and the Project arm's own check
			// still keep a same-named column of another relation out.
			// M0146-0042: the comparison is meaningful only when the join's
			// own output numbers that position as the reference does. A
			// searched join can republish every column under one id (TPC-DS
			// Q71's join over a UNION ALL: all 1, the aggregate argument 2);
			// the ids then belong to different numberings and the name
			// check above is the only one that applies.
			jout := n.Output()
			idsComparable := col.Index < len(jout) && jout[col.Index].SourceTableIdx == col.SourceTableIdx
			if idsComparable && col.SourceTableIdx != 0 && nout[idx].SourceTableIdx != 0 &&
				nout[idx].SourceTableIdx != col.SourceTableIdx {
				return nil, false
			}
			if idsComparable && relMismatch(nout[idx].Name, nout[idx].SourceTableIdx) {
				return nil, false
			}
			moved := *col
			moved.Index = idx
			cur, node = &moved, next
			crossedJoin = true
			depth--
			continue
		case *optimizer.CTEScan:
			// M0146-0005cc: an INLINED CTE reference is PG's flattened
			// subquery — there is no CTE Scan in PG's plan, so an upper key
			// deparses into the body's own columns (TPC-DS Q33/Q60's
			// `item.i_manufact_id` where goopg stopped at `ss.i_manufact_id`).
			// The scan publishes the body's columns at the same positions.
			// A materialised CTE keeps its scan (and its name) in PG too,
			// and a recursive self-reference has no body to enter: both
			// keep today's text.
			col, ok := cur.(*optimizer.ColumnRef)
			if ok && !n.Inlined() && col.Index >= 0 && reg != nil {
				// M0146-0107: a kept CTE scan is a relation of its own in
				// PG's range table, and get_variable names its column with
				// the scan's set_rtable_names label, as for a base relation:
				// a semi join's NestLoop param over a unique-ified CTE
				// prints `cross_items.ss_item_sk` (TPC-DS Q14).
				out := n.Output()
				if col.Index >= len(out) || out[col.Index].Name != col.Name {
					return nil, false
				}
				lbl := reg.names().disambiguatedName(n)
				if lbl == "" {
					lbl, _ = explainRelBaseName(n)
				}
				if lbl == "" {
					return nil, false
				}
				at := &optimizer.ColumnRef{Index: col.Index, Name: out[col.Index].Name,
					Type: out[col.Index].Type, SourceTableIdx: out[col.Index].SourceTableIdx}
				if reg.boundaryKeyName == nil {
					reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
				}
				reg.boundaryKeyName[at] = pgQuoteIdent(lbl) + "." + pgQuoteIdent(at.Name)
				return at, true
			}
			if !ok || !n.Inlined() || n.Child == nil || col.Index < 0 {
				return nil, false
			}
			bout := n.Child.Output()
			if col.Index >= len(bout) || len(bout) != len(n.Output()) {
				return nil, false
			}
			moved := *col
			moved.Name = bout[col.Index].Name
			moved.SourceTableIdx = bout[col.Index].SourceTableIdx
			cur, node = &moved, n.Child
			crossedJoin = true
			if reg != nil {
				reg.chaseCrossedLevel = true
			}
			wantRel, wantName = 0, ""
			depth--
			continue
		case *optimizer.SetOp:
			// M0146-0005cb: set_deparse_plan (ruleutils.c) makes an
			// Append's FIRST child its outer plan, so a key over a UNION
			// deparses through the leftmost arm's target list — TPC-DS
			// Q5's `('store channel'::text)` where goopg printed the
			// output label `channel`. A UNION publishes each arm's columns
			// at the same positions, so the column steps into the left
			// arm unrenumbered (a left-deep chain reaches the leftmost
			// arm one link at a time). INTERSECT / EXCEPT decline: PG's
			// SetOp node deparses through its own flagged input. The arm
			// is another query level, so what the chase returns is pinned
			// to its evaluating node, as past a join.
			// An inheritance / partition appendrel is not a UNION of
			// query levels: its Vars belong to the parent RTE, which the
			// Append itself carries, and PG deparses them with the
			// parent's refname (`Group Key: t1.a` over `Seq Scan on t1
			// t1_1`). Decline, so the key is named at its own level where
			// the Append claims the source (M0148-0001k).
			// A partitionwise join's Append likewise: its Vars are the two
			// parent RTEs' (apprelids), named at this level (M0148-0001c3a9).
			if (n.RTID != 0 && n.AppendRelName != "" && !n.IsUnionAllAppendRel()) || len(n.PartitionwiseParents) > 0 {
				return nil, false
			}
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok || n.Op != parser.SetOpUnion || n.Left == nil || col.Index < 0 {
				return nil, false
			}
			lout := n.Left.Output()
			if col.Index >= len(lout) || col.Index >= len(n.Output()) {
				return nil, false
			}
			moved := *col
			moved.Name = lout[col.Index].Name
			moved.SourceTableIdx = lout[col.Index].SourceTableIdx
			cur, node = &moved, n.Left
			crossedJoin = true
			if reg != nil {
				reg.chaseCrossedLevel = true
			}
			// The arm names its own columns: the key's relation id and
			// name belong to the level above.
			wantRel, wantName = 0, ""
			depth--
			continue
		case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan, *optimizer.BitmapHeapScan, *optimizer.TidScan, *optimizer.ForeignScan:
			// M0146-0005bz: the chase ends at the relation: the column
			// renders as that relation's own, qualified the way the scan
			// names it (PG's `customer.c_last_name` where goopg printed the
			// bare output label).
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok {
				return nil, false
			}
			if fs, ok := node.(*optimizer.ForeignScan); ok {
				if u, agg := fs.Grouping(); u != nil {
					if crossedJoin || col.Index < 0 || col.Index >= len(u.Out) {
						return nil, false
					}
					return groupedExpr(u.Out[col.Index].Expr, agg, reg, true, false)
				}
			}
			out := n.Output()
			if col.Index < 0 || col.Index >= len(out) || out[col.Index].Name != col.Name ||
				out[col.Index].SourceTableIdx == 0 ||
				(col.SourceTableIdx != 0 && col.SourceTableIdx != out[col.Index].SourceTableIdx) ||
				relMismatch(out[col.Index].Name, out[col.Index].SourceTableIdx) {
				return nil, false
			}
			src := &optimizer.ColumnRef{Index: col.Index, Name: out[col.Index].Name,
				Type: out[col.Index].Type, SourceTableIdx: out[col.Index].SourceTableIdx}
			if qualifierNamesCTE(reg, src, cteNames) {
				return nil, false
			}
			// M0146-0005cb: a partition or inheritance child is scanned on
			// its parent's behalf, and PG names such a column by the parent
			// reference (`prt1.a`, regress partition_join), not the child
			// relation the scan reads; goopg's scan carries no parent alias,
			// so decline and keep today's text.
			if t := scanNodeTable(n); t != nil && (t.PartitionParentOID != 0 || len(t.InheritsParentOIDs) > 0) {
				return nil, false
			}
			if reg != nil && reg.names() != nil {
				if q := reg.names().columnIn(n, src.SourceTableIdx, src.Name, true); strings.Contains(q, ".") {
					if reg.pinnedKeyName == nil {
						reg.pinnedKeyName = map[*optimizer.ColumnRef]string{}
					}
					reg.pinnedKeyName[src] = q
				}
			}
			return src, true
		case *optimizer.Distinct, *optimizer.DistinctOn:
			// M0146-0042: a DISTINCT's dedupe (printed Unique / HashAggregate)
			// republishes its input's columns position for position; PG
			// deparses an upper Var through it to the relation (TPC-DS
			// Q54's inlined `my_customers` body: `customer.c_customer_sk`,
			// where goopg stopped at the CTE name).
			var c optimizer.Node
			if d, ok := n.(*optimizer.Distinct); ok {
				c = d.Child
			} else {
				c = n.(*optimizer.DistinctOn).Child
			}
			if c == nil || len(n.Output()) != len(c.Output()) {
				return nil, false
			}
			node = c
			continue
		case *optimizer.Sort, *optimizer.IncrementalSort, *optimizer.Gather, *optimizer.GatherMerge, *optimizer.Materialize:
			// Row-order and worker boundaries pass their child's columns
			// through unchanged (M0146-0021: Q77's sr body aggregates over
			// a Gather Merge; M0146-0005cg: TPC-DS Q89's window keys over
			// an Incremental Sort). A Materialize buffers its child row for
			// row (M0146-0042: TPC-DS Q65's materialized merge inner).
			c := childNodeOf(n)
			if m, ok := n.(*optimizer.Materialize); ok {
				c = m.Child
			}
			if c == nil || len(n.Output()) != len(c.Output()) {
				return nil, false
			}
			node = c
			continue
		case *optimizer.SubqueryScan:
			// M0146-0042: a Subquery Scan that survives into the printed
			// plan is one PG keeps (the strip pass removes the trivial
			// ones, as setrefs.c's trivial_subqueryscan does), and an upper
			// OUTER_VAR deparses to that scan's own column, qualified by its
			// alias (get_variable on the subquery RTE): TPC-DS Q71's
			// `sum("*SELECT* 3".ext_price)` over a UNION ALL member's
			// "*SELECT* n" wrapper. The chase stops here, as the kept-
			// Filter arm below does for a scan with quals.
			if col, ok := cur.(*optimizer.ColumnRef); ok && n.Alias != "" && reg != nil {
				out := n.Output()
				if col.Index < 0 || col.Index >= len(out) || out[col.Index].Name != col.Name {
					return nil, false
				}
				at := &optimizer.ColumnRef{Index: col.Index, Name: out[col.Index].Name,
					Type: out[col.Index].Type, SourceTableIdx: out[col.Index].SourceTableIdx}
				if reg.boundaryKeyName == nil {
					reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
				}
				reg.boundaryKeyName[at] = pgQuoteIdent(n.Alias) + "." + pgQuoteIdent(at.Name)
				return at, true
			}
			// M0146-0005w: the label publishes no republishing layer of
			// its own — same positions, alias-renamed names only — so it
			// steps through without consuming chase depth (a nested
			// derived table must not starve the tuned cap).
			c := childNodeOf(n)
			if c == nil || len(n.Output()) != len(c.Output()) {
				return nil, false
			}
			node = c
			depth--
			continue
		case *optimizer.Filter:
			// M0146-0005ca: a Subquery Scan with quals is non-trivial to
			// setrefs.c's trivial_subqueryscan, so PG keeps it, and an
			// upper OUTER_VAR deparses to the scan's own column —
			// `tmp1.sum_sales` (TPC-DS Q53/Q63), regress union's `ss.x` —
			// never to the subquery's internals. The chase stops there;
			// the alias qualifies the key unconditionally, since a plan
			// holding a subquery RTE always has rtable > 1 (useprefix).
			// A qual-less Subquery Scan stays transparent below: PG
			// removes it and prints the internals (regress aggregates'
			// q1). Every key site shares this function, so the Sort and
			// Group Key lines agree by construction.
			if sq, isSQ := n.Child.(*optimizer.SubqueryScan); isSQ && sq.Alias != "" {
				col, ok := cur.(*optimizer.ColumnRef)
				out := sq.Output()
				if !ok || col.Index < 0 || col.Index >= len(out) || out[col.Index].Name != col.Name || reg == nil {
					return nil, false
				}
				at := &optimizer.ColumnRef{Index: col.Index, Name: out[col.Index].Name,
					Type: out[col.Index].Type, SourceTableIdx: out[col.Index].SourceTableIdx}
				if reg.boundaryKeyName == nil {
					reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
				}
				reg.boundaryKeyName[at] = explainIdent(sq.Alias) + "." + explainIdent(at.Name)
				return at, true
			}
			// A sublink-bearing Filter on the path (Q44's HAVING-shaped
			// Filter above the avg agg) marks a level PG may wall off
			// (SubqueryScan v1 keeps the InitPlan inside): do not chase
			// an Aggs-synth out from under it.
			//
			// A plain GROUP BY key of the aggregate under that Filter is not
			// an Aggs-synth: PG keeps it as a Var in the Agg's target list
			// and deparses through the HAVING, InitPlan or not — TPC-DS
			// Q14's rollup Sort Key `item.i_brand_id` over a UNION ALL
			// member whose HAVING compares against an InitPlan
			// (M0146-0042).
			if filterBlocksChase(n) && !chaseOnGroupKeyOf(n.Child, cur) {
				return nil, false
			}
			c := childNodeOf(n)
			if c == nil || len(n.Output()) != len(c.Output()) {
				return nil, false
			}
			node = c
			continue
		case *optimizer.Result:
			// M0146-0129: a childless Result — a dummy rel (an outer join's
			// constant-false nullable side) or a FROM-less projection —
			// computes its outputs from its targets alone, so a computed
			// target is the source text, exactly as for a Project:
			// regress join.sql's `((1) IS NULL)` over `Result  One-Time
			// Filter: false`.
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok || n.Child != nil || col.Index < 0 || col.Index >= len(n.Targets) {
				return nil, false
			}
			t := n.Targets[col.Index]
			// M0148-0001c slice (a): the min/max-rewrite Result's target
			// (minmaxGrouping, minmaxagg.go) is a scalar InitPlan
			// sublink, and PG's targetlist entry there is the initplan
			// Param, which get_variable/get_special_variable prints
			// `(InitPlan N).col1`. Hand the sublink to the caller:
			// formatExprQual's SubqueryExpr arm (R65 arm B) renders the
			// label, and each key site's S18 wrap adds the outer pair for
			// a non-Var referent, giving aggregates.out's
			// `Sort Key: ((InitPlan 1).col1)` and
			// `Group Key: (InitPlan 1).col1`. Every other subplan target
			// keeps the M0146-0129 decline below.
			if sq, isSQ := t.(*optimizer.SubqueryExpr); isSQ && optimizer.SublinkIsInitPlan(sq) && sq.Plan != nil {
				out := n.Output()
				if col.Index < len(out) && out[col.Index].Name == col.Name {
					return sq, true
				}
			}
			if _, isCol := t.(*optimizer.ColumnRef); isCol || exprHasSubplanOrOuterRef(t) || exprHasTableZeroRef(t) {
				return nil, false
			}
			return t, true
		case *optimizer.Project:
			if n.IsolatedScope {
				return nil, false
			}
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok {
				return nil, false
			}
			j := col.Index
			if j < 0 || j >= len(n.Targets) {
				return nil, false
			}
			t := n.Targets[j]
			tc, ok := t.(*optimizer.ColumnRef)
			if !ok {
				// A computed target over derived (table-0) inputs is
				// scaffolding, not source text (DS Q51's unqualified
				// CASE arms vs PG's base-qualified ones): decline the
				// whole target rather than printing it half-chased.
				if exprHasSubplanOrOuterRef(t) || exprHasTableZeroRef(t) {
					return nil, false
				}
				if crossedJoin {
					return pinKeyExprNames(t, n, reg)
				}
				return t, true
			}
			c := n.Child
			if c == nil || tc.Index < 0 {
				return nil, false
			}
			cout := c.Output()
			if tc.Index >= len(cout) || cout[tc.Index].Name != tc.Name {
				return nil, false
			}
			if tc.SourceTableIdx == 0 {
				if fs, ok := c.(*optimizer.ForeignScan); ok {
					if u, _ := fs.Grouping(); u != nil {
						depth-- // together they are the Aggregate
					}
				}
				cur = tc
				node = c
				continue
			}
			if qualifierNamesCTE(reg, tc, cteNames) {
				return nil, false
			}
			if crossedJoin && relMismatch(tc.Name, tc.SourceTableIdx) {
				return nil, false
			}
			// M0146-0005bz: follow the column on down to the relation that
			// scans it when the path is a plain one (joins, row-order
			// wrappers), so it renders in that scan's naming context; any
			// other path keeps stopping here.
			prevLevel := reg != nil && reg.chaseCrossedLevel
			if reg != nil {
				reg.chaseCrossedLevel = false
			}
			at, ok := resolveKeySource(tc, c, reg)
			lvl := reg != nil && reg.chaseCrossedLevel
			if reg != nil {
				reg.chaseCrossedLevel = prevLevel || lvl
			}
			if ok {
				// Only when the scan reached is the relation tc names:
				// the target's relation id is the rendering's truth, and
				// a positional walk that lands elsewhere (a FULL join's
				// merged columns) keeps tc (regress partition_join).
				// Across a query-level boundary (an inlined CTE body, a
				// UNION arm) ids restart, so the comparison cannot apply
				// (M0146-0005cc: TPC-DS Q33's `ss.i_manufact_id` →
				// `item.i_manufact_id`).
				if ac, isCol := at.(*optimizer.ColumnRef); isCol && ac.Name == tc.Name &&
					(lvl || ac.SourceTableIdx == tc.SourceTableIdx) {
					return at, true
				}
				// M0146-0107: the walk stopped at a kept Subquery Scan
				// (boundaryKeyName) at the position the target names. That
				// scan's output is the target's own column under the
				// subquery's alias: PG's NestLoop param in TPC-DS Q44 prints
				// `v11.item_sk`. The scan numbers its columns at its own
				// query level, so the relation ids cannot be compared.
				if ac, isCol := at.(*optimizer.ColumnRef); isCol && ac.Name == tc.Name &&
					reg != nil && reg.boundaryKeyName[ac] != "" {
					return at, true
				}
				// M0146-0042: across a query-level boundary the column
				// may be COMPUTED below it — an inlined CTE body's own
				// aggregate under a UNION ALL arm, TPC-DS Q56's
				// `sum(store_sales.ss_ext_sales_price)` behind `ss.total_sales`.
				// PG deparses through to that expression; the chase
				// pinned it to the node that evaluates it.
				if _, isCol := at.(*optimizer.ColumnRef); !isCol && lvl {
					return at, true
				}
			}
			return tc, true
		case *optimizer.ProjectSet:
			// M0148-0001i2: a column that is an unnest whose elements are
			// cast lands on the Result PG plans above the ProjectSet
			// (split_pathtarget_at_srfs): its targetlist entry is the cast
			// over an OUTER_VAR into the ProjectSet's `unnest(...)`, so the
			// key deparses as `(((unnest(ARR)))::integer)` — each non-Var
			// referent parenthesised — with ARR's own columns chased into
			// the ProjectSet's input (aggregates.sql v_pagg_test).
			if ucol, ok := cur.(*optimizer.ColumnRef); ok && reg != nil {
				for _, u := range n.UnnestCols {
					if u.ColIdx != ucol.Index || !u.ExplicitCast || u.Wrapped || u.ArrExpr == nil {
						continue
					}
					qualify := reg.names().qualify()
					arr := u.ArrExpr
					if chased, hit := chaseKeyExprColumns(arr, n.Child, reg, qualify); hit {
						arr = chased
					}
					typ, tok := castTypeName(u.CastType, 0)
					if !tok {
						return nil, false
					}
					srf := "(unnest(" + formatExprQual(arr, reg, qualify) + "))"
					return displayColumn(ucol, "(("+srf+")::"+typ+")", reg), true
				}
			}
			// M0148-0001c slice (b): the SELECT-list SRF mode publishes one
			// output column per SELECT target. An SrfCol slot's source is
			// the SRF CALL ITSELF — PG's Sort Key over
			// `generate_series(1,3) as g` (aggregates.out:1173
			// `Sort Key: (generate_series(1, 3)) DESC`) deparses the
			// funcexpr out of the child's targetlist, so hand the caller a
			// synthesised generate_series call (a renderer-synthesised Expr,
			// the established idiom: chaseAggregateResultArgs, the R66
			// Star/Distinct FuncCall arm); its S18 wrap adds the outer pair.
			// A non-SRF slot (OtherExprs) is an expression over the child
			// row, so the chase steps down through it exactly as the Project
			// passthrough does — landing on the min/max Result's InitPlan
			// target for the agg slot (the slice (a) arm above).
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok {
				return nil, false
			}
			j := col.Index
			// M0149-0001h1a78d: a column computed over an SRF is the Result
			// PG plans above the ProjectSet — its targetlist entry, as a
			// non-Var referent, parenthesised (`(((generate_series(1, 2)) % 2))`).
			if reg != nil && projectSetSelectList(n) && optimizer.ProjectSetNeedsResult(n) {
				for _, w := range n.Wrappers {
					if w.OutCol != j {
						continue
					}
					_, res := projectSetVerboseLists(n, reg, reg.names().qualify())
					if j < len(res) {
						return displayColumn(col, "("+res[j]+")", reg), true
					}
				}
			}
			if columns, _ := n.SetCalls(); columns[j] != nil {
				if reg != nil {
					return nameSetsBelow(n, columns[j], reg, reg.names().qualify()), true
				}
				return columns[j], true
			}
			if j < 0 || j >= len(n.OtherExprs) {
				return nil, false
			}
			t := n.OtherExprs[j]
			if t == nil || exprHasSubplanOrOuterRef(t) {
				return nil, false
			}
			if tc, isCol := t.(*optimizer.ColumnRef); isCol {
				c := n.Child
				if c == nil || tc.Index < 0 {
					return nil, false
				}
				cout := c.Output()
				if tc.Index >= len(cout) || cout[tc.Index].Name != tc.Name {
					return nil, false
				}
				cur = tc
				node = c
				continue
			}
			if exprHasTableZeroRef(t) {
				return nil, false
			}
			return t, true
		case *optimizer.WindowAgg:
			// M0146-0005bc: a WindowAgg publishes its input's columns at
			// the same positions and appends the window results after
			// them (TPC-DS Q51's web_v1 / store_v1 bodies: the join keys
			// item_sk and d_date are the GroupAggregate's group keys under
			// the window). An input column steps through; a window result
			// has no source column to print.
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok || n.Child == nil || col.Index < 0 || col.Index >= len(n.Child.Output()) {
				return nil, false
			}
			node = n.Child
			continue
		case *optimizer.Aggregate:
			// Grouping sets keep the group-prefix layout too (see
			// sortGroupKeySource, M0146-0005cd); a mask position declines
			// below. A partial or finalize aggregate does not: its rows are
			// the transport layout, whose positions a key from above does not
			// address (a Finalize key read through the Partial below printed
			// `sum(CASE …)` for TPC-DS Q59's group key), so the split pair
			// declines (M0146-0005ce, now that Gather passes through).
			col, ok := cur.(*optimizer.ColumnRef)
			if !ok {
				return nil, false
			}
			j := col.Index
			if j < 0 {
				return nil, false
			}
			// M0146-0005cx: a Finalize aggregate's own aggregate result is
			// its final call (`count(*)`, TPC-DS Q90) — no descent into the
			// transport layout, so only its group positions decline.
			if n.Mode == optimizer.AggModeFinal && j >= len(n.GroupExprs) && j < n.GroupingMaskColOffset() &&
				j-len(n.GroupExprs) < len(n.Aggs) {
				call, ok := synthAggCall(&n.Aggs[j-len(n.GroupExprs)])
				if ok && crossedJoin {
					return pinKeyExprNames(call, n, reg)
				}
				return call, ok
			}
			// M0146-0042: a Finalize's group position names the Partial's
			// group key; PG deparses it through the Gather into the
			// Partial's target list, as the Group Key line does
			// (aggGroupKeyText). TPC-DS Q77's `store.s_store_sk` behind the
			// CTE `ss`, where goopg stopped at `ss.s_store_sk`.
			if n.Mode == optimizer.AggModeFinal && n.GroupingSets == nil && j < len(n.GroupExprs) {
				partial := partialAggregateBelow(n.Child)
				if !finalizeGroupPairs(n, partial, j) {
					return nil, false
				}
				g := partial.GroupExprs[j]
				if g == nil || exprHasSubplanOrOuterRef(g) {
					return nil, false
				}
				if gc, isCol := g.(*optimizer.ColumnRef); isCol && n.FinishesPartitions() {
					return reg.partitionKey(gc, j, n)
				}
				if gc, isCol := g.(*optimizer.ColumnRef); isCol && gc.SourceTableIdx != 0 {
					if qualifierNamesCTE(reg, gc, cteNames) {
						return nil, false
					}
					if crossedJoin && relMismatch(gc.Name, gc.SourceTableIdx) {
						return nil, false
					}
					if crossedJoin {
						return pinKeyExprNames(gc, partial, reg)
					}
					return gc, true
				}
				cur = g
				node = partial.Child
				continue
			}
			// M0146-0042: a GROUP BY key the planner pruned (constant-
			// pinned or functionally dependent) still reaches the output as
			// a Passthrough column at the row's tail. PG keeps it in the
			// Agg's target list as a plain Var and deparses through it
			// like a group key — TPC-DS Q66's `date_dim.d_year` behind
			// the subquery's `year`, where goopg printed `year`. A
			// Finalize / Partial pair carries it the same way: the
			// Finalize's passthrough reads the Partial's tail through the
			// Gather, and the Partial's reads its input (Q66's arms are
			// parallel), so the rule holds in every mode.
			var passthrough optimizer.Expr
			if np := len(n.Passthrough); np > 0 && n.GroupingSets == nil {
				if k := j - (len(n.Output()) - np); k >= 0 && k < np && j >= len(n.GroupExprs) &&
					(col.Name == "" || n.Output()[j].Name == col.Name) {
					passthrough = n.Passthrough[k]
				}
			}
			if passthrough == nil && n.Mode != optimizer.AggModeSimple {
				return nil, false
			}
			if j < len(n.GroupExprs) || passthrough != nil {
				g := passthrough
				if g == nil {
					g = n.GroupExprs[j]
				}
				if g == nil || exprHasSubplanOrOuterRef(g) {
					return nil, false
				}
				// A key naming a base table column is the text PG prints;
				// stop here as the Project arm does, rather than hunting
				// for a narrowing Project the parallel form lacks
				// (M0146-0021: Q77's sr body under a Gather Merge).
				if gc, isCol := g.(*optimizer.ColumnRef); isCol && gc.SourceTableIdx != 0 {
					if qualifierNamesCTE(reg, gc, cteNames) {
						return nil, false
					}
					if crossedJoin && relMismatch(gc.Name, gc.SourceTableIdx) {
						return nil, false
					}
					if crossedJoin {
						return pinKeyExprNames(gc, n, reg)
					}
					return gc, true
				}
				cur = g
				node = n.Child
				continue
			}
			if j >= n.GroupingMaskColOffset() {
				// M0146-0005cf: a grouping-mask column deparses as the
				// GROUPING call it materialises.
				if g, ok := groupingMaskCall(n, j); ok {
					if crossedJoin {
						return pinKeyExprNames(g, n, reg)
					}
					return g, true
				}
				return nil, false
			}
			agg := n.Aggs[j-len(n.GroupExprs)]
			if chasedAgg, ok := chaseAggregateResultArgs(agg, n.Child, reg); ok {
				agg = chasedAgg
			}
			call, ok := synthAggCall(&agg)
			if ok && crossedJoin {
				return pinKeyExprNames(call, n, reg)
			}
			return call, ok
		default:
			return nil, false
		}
	}
	return nil, false
}

// scanNodeTable returns the relation a scan node reads, or nil.
func scanNodeTable(n optimizer.Node) *catalog.Table {
	switch t := n.(type) {
	case *optimizer.SeqScan:
		return t.Table
	case *optimizer.IndexScan:
		return t.Table
	case *optimizer.IndexOnlyScan:
		return t.Table
	case *optimizer.BitmapHeapScan:
		return t.Table
	case *optimizer.TidScan:
		return t.Table
	case *optimizer.ForeignScan:
		return t.Table
	}
	return nil
}

// explainKeywordFuncs maps the call spellings of the expression nodes
// ruleutils.c deparses by keyword (T_CoalesceExpr, T_NullIfExpr,
// T_MinMaxExpr) to the keyword it prints.
var explainKeywordFuncs = map[string]string{
	"coalesce": "COALESCE",
	"nullif":   "NULLIF",
	"greatest": "GREATEST",
	"least":    "LEAST",
}

// pinKeyExprNames returns a copy of e whose columns render with the qualified
// name they carry in ctx — the node e is evaluated against — instead of being
// re-resolved from the node being printed (M0146-0005bz). A column ctx cannot
// name declines the whole expression: a half-pinned key would mix contexts.
func pinKeyExprNames(e optimizer.Expr, ctx optimizer.Node, reg *subPlanReg) (optimizer.Expr, bool) {
	if e == nil || ctx == nil || reg == nil || reg.names() == nil {
		return nil, false
	}
	failed := false
	out, ok := optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
		// A column already rendered as text (an aggregate argument chased
		// below, chaseAggregateResultArgs) keeps that text. The clone has
		// a new pointer, so the text is found again by the display
		// column's unique name.
		if c.SourceTableIdx == displayColumnSourceIdx {
			for k, txt := range reg.boundaryKeyName {
				if k.SourceTableIdx == displayColumnSourceIdx && k.Name == c.Name {
					cp := *c
					reg.boundaryKeyName[&cp] = txt
					return &cp
				}
			}
			failed = true
			return c
		}
		cp := *c
		q := reg.names().columnIn(ctx, c.SourceTableIdx, c.Name, true)
		if c.SourceTableIdx == 0 || !strings.Contains(q, ".") {
			failed = true
			return &cp
		}
		if reg.pinnedKeyName == nil {
			reg.pinnedKeyName = map[*optimizer.ColumnRef]string{}
		}
		reg.pinnedKeyName[&cp] = q
		return &cp
	})
	if !ok || failed {
		return nil, false
	}
	return out, true
}

// partitionKey is key, column i of the partial groups that final finishes, with the
// name of the first partition.
func (reg *subPlanReg) partitionKey(key *optimizer.ColumnRef, i int, final *optimizer.Aggregate) (optimizer.Expr, bool) {
	named := *key
	named.Index = i
	text, ok := reg.keyEntryText(&named, final.Child, true)
	if !ok {
		return nil, false
	}
	if reg.pinnedKeyName == nil {
		reg.pinnedKeyName = map[*optimizer.ColumnRef]string{}
	}
	reg.pinnedKeyName[&named] = text
	return &named, true
}

// chaseAggregateResultArgs deparses an aggregate call whose argument is
// another aggregate's RESULT (M0146-0042). PG prints the inner Var through
// the child Agg's target list, parenthesised as get_variable prints any
// non-Var target: TPC-DS Q65's `avg(revenue)` over the per-item `sum` reads
// `avg((sum(store_sales_1.ss_sales_price)))`. Each bare table-0 argument is
// chased into child — the aggregate's input — with its columns pinned to the
// node that evaluates them, and replaced by a display column carrying that
// text. synthAggCall would otherwise decline the call (a table-0 operand), and
// the whole key would print as the bare output name. Anything the chase cannot
// resolve declines (ok=false), keeping the caller's behaviour.
func chaseAggregateResultArgs(call optimizer.AggregateCall, child optimizer.Node, reg *subPlanReg) (optimizer.AggregateCall, bool) {
	if reg == nil || child == nil || call.Filter != nil || len(call.OrderBy) > 0 || call.WithinGroup || call.Star {
		return call, false
	}
	changed := false
	chase := func(a optimizer.Expr) (optimizer.Expr, bool) {
		c, isCol := a.(*optimizer.ColumnRef)
		if !isCol {
			return a, !exprHasTableZeroRef(a)
		}
		// The argument indexes the aggregate's input; one that input
		// COMPUTES (another aggregate's result) deparses as that
		// expression. A plain column keeps its own rendering — the caller
		// pins it — and only an unresolvable table-0 one declines.
		chased, hit := resolveKeySourceAt(c, child, reg, true)
		if !hit {
			return a, c.SourceTableIdx != 0
		}
		if cc, isCol := chased.(*optimizer.ColumnRef); isCol {
			// A column the chase stopped at a kept Subquery Scan carries
			// that scan's alias as its text (boundaryKeyName): TPC-DS Q71's
			// `sum("*SELECT* 3".ext_price)` (M0146-0042). Keep it, renamed
			// as a display column so synthAggCall accepts it.
			if txt, named := reg.boundaryKeyName[cc]; named {
				dn := *c
				dn.Name = fmt.Sprintf("%s\x00display%d", c.Name, len(reg.boundaryKeyName))
				dn.SourceTableIdx = displayColumnSourceIdx
				changed = true
				return displayColumn(&dn, txt, reg), true
			}
			return a, c.SourceTableIdx != 0
		}
		var txt string
		reg.withJoinRow(nil, func() { txt = "(" + formatExprQual(chased, reg, true) + ")" })
		// A display column names no relation of its own; a sentinel id
		// keeps synthAggCall's table-0 guard (an unresolved operand) apart
		// from it, and a unique name lets pinKeyExprNames find its text on
		// a clone. Only boundaryKeyName ever renders it.
		named := *c
		named.Name = fmt.Sprintf("%s\x00display%d", c.Name, len(reg.boundaryKeyName))
		named.SourceTableIdx = displayColumnSourceIdx
		d := displayColumn(&named, txt, reg).(*optimizer.ColumnRef)
		changed = true
		return d, true
	}
	var ok bool
	if call.Arg != nil {
		if call.Arg, ok = chase(call.Arg); !ok {
			return call, false
		}
	}
	if call.Arg2 != nil {
		if call.Arg2, ok = chase(call.Arg2); !ok {
			return call, false
		}
	}
	if len(call.ExtraArgs) > 0 {
		extra := make([]optimizer.Expr, len(call.ExtraArgs))
		for i, a := range call.ExtraArgs {
			if extra[i], ok = chase(a); !ok {
				return call, false
			}
		}
		call.ExtraArgs = extra
	}
	return call, changed
}

// aggGroupKeyText renders group key gi of agg as its Group Key line does
// (show_agg_keys): a ColumnRef key chased to the source PG prints, and a
// non-Var key parenthesised when the aggregate reads it through its input's
// target list (keyChildPassesThrough).
//
// A Finalize aggregate's keys index the Partial's transport row, which
// resolveKeySource refuses to read (M0146-0005ce). PG deparses them through
// the Gather into the Partial's own target list, so the two print the same
// text: TPC-DS Q76's `Group Key: ('store'::text), ('ss_customer_sk'::text),
// date_dim.d_year, …` on both, where goopg printed the Finalize's output
// names bare (M0146-0042). A group position of the Partial renders as the
// Partial's key there.
func aggGroupKeyText(p *optimizer.Aggregate, gi int, reg *subPlanReg, qualify bool) string {
	keyExpr := p.GroupExprs[gi]
	if p.Mode == optimizer.AggModeFinal {
		if partial := partialAggregateBelow(p.Child); finalizeGroupPairs(p, partial, gi) {
			if col, ok := partial.GroupExprs[gi].(*optimizer.ColumnRef); ok && p.FinishesPartitions() {
				if named, ok := reg.partitionKey(col, gi, p); ok {
					return collatedText(named, reg, qualify)
				}
			}
			s := aggGroupKeyText(partial, gi, reg, qualify)
			_, column := partial.GroupExprs[gi].(*optimizer.ColumnRef)
			if !column && keyChildPassesThrough(p.Child) && !keyChildPassesThrough(partial.Child) {
				s = forceParen(s) // the Partial computes it
			}
			return s
		}
	}
	if _, ok := keyExpr.(*optimizer.ColumnRef); ok {
		if chased, hit := resolveKeySource(keyExpr, p.Child, reg); hit {
			keyExpr = chased
		}
	} else if ch, ok := chaseKeyExprColumns(keyExpr, p.Child, reg, qualify); ok && keyExprReachesKeptScan(ch, reg) {
		// M0146-0042: a computed key's columns index the input; one that
		// reaches a kept Subquery Scan prints as that scan's column, not
		// through an inlined CTE's body (TPC-DS Q54's
		// `(my_revenue.revenue / 50)::int`, where goopg expanded `revenue`
		// into the CTE's `sum(...)`).
		keyExpr = ch
	}
	s := collatedText(keyExpr, reg, qualify)
	if text, ok := reg.unnamedKeyText(p.GroupExprs[gi], p.Child, s, qualify); ok {
		// A constant of the subquery is also one in the lists above it.
		e, _ := optimizer.EntryOfExpr(p.GroupExprs[gi], p.Child)
		e.Nullable = false
		if constant := reg.entryText(e, theHash, qualify); !strings.HasPrefix(constant, "(") {
			return constant
		}
		return text
	}
	if keyChildPassesThrough(p.Child) && !reg.hasResult(p.Child) {
		s = reg.keyParen(keyExpr, s)
	}
	return s
}

// finalizeGroupPairs reports whether group position j of a Finalize pairs
// with group position j of its Partial: the Partial publishes its group keys
// first, in the Finalize's order, so the positions correspond. The output
// names must agree at j (a check, not the mapping: a Finalize's own key
// expression may still index the pre-split input row).
func finalizeGroupPairs(final, partial *optimizer.Aggregate, j int) bool {
	if final == nil || partial == nil || partial.GroupingSets != nil || final.GroupingSets != nil ||
		j < 0 || j >= len(final.GroupExprs) || j >= len(partial.GroupExprs) ||
		len(final.GroupExprs) != len(partial.GroupExprs) {
		return false
	}
	fo, po := final.Output(), partial.Output()
	return j < len(fo) && j < len(po) && fo[j].Name == po[j].Name
}

// partialAggregateBelow finds the Partial aggregate a Finalize combines,
// looking through the Gather / Gather Merge and the Sort that feed it — the
// printed node, not the construction-time PartialSource copy.
func partialAggregateBelow(n optimizer.Node) *optimizer.Aggregate {
	for n != nil {
		switch x := n.(type) {
		case *optimizer.Aggregate:
			if x.Mode == optimizer.AggModePartial {
				return x
			}
			return nil
		case *optimizer.Gather:
			n = x.Child
		case *optimizer.GatherMerge:
			n = x.Child
		case *optimizer.Sort:
			n = x.Child
		case *optimizer.IncrementalSort:
			n = x.Child
		case *optimizer.SetOp: // the partitions, grouped partially
			n = x.Left
		default:
			return nil
		}
	}
	return nil
}

// inputIsSetOp reports whether n is a set operation, looking through the
// row-transport wrappers that publish their child's columns unchanged
// (Gather, Gather Merge, Sort, Materialize): TPC-DS Q75's UNION dedupe reads
// its Append through a Gather.
func inputIsSetOp(n optimizer.Node) bool {
	for n != nil {
		switch x := n.(type) {
		case *optimizer.SetOp:
			return true
		case *optimizer.Gather:
			n = x.Child
		case *optimizer.GatherMerge:
			n = x.Child
		case *optimizer.Sort:
			n = x.Child
		case *optimizer.Materialize:
			n = x.Child
		default:
			return false
		}
	}
	return false
}

// displayColumnSourceIdx marks a display column (chaseAggregateResultArgs):
// rendered only through reg.boundaryKeyName, never resolved by relation.
const displayColumnSourceIdx int16 = -32768

// joinOutputIsConcat reports whether out is exactly left ++ right (left only
// for a semi/anti join), position by position, by column name and relation. A column of
// a subquery has no relation, and the join can have the name that a view gives it.
func joinOutputIsConcat(out, left, right optimizer.Schema, leftOnly bool) bool {
	want := len(left)
	if !leftOnly {
		want += len(right)
	}
	if len(out) != want {
		return false
	}
	for i, c := range out {
		src := optimizer.SchemaColumn{}
		if i < len(left) {
			src = left[i]
		} else {
			src = right[i-len(left)]
		}
		if c.SourceTableIdx == 0 && c.Type.Name == src.Type.Name {
			continue
		}
		if c.SourceTableIdx != src.SourceTableIdx || c.Name != src.Name {
			return false
		}
	}
	return true
}

// cteNameSet returns the CTE names declared in this render (nil-safe:
// no CTEs, or no registry, means an empty set and the boundary rule is
// inert). Used to tell a base-table qualifier (chase-correct) from a
// CTE-output qualifier (PG may have flattened the CTE away per K31,
// so printing it asserts a boundary PG lacks).
func cteNameSet(reg *subPlanReg) map[string]bool {
	out := map[string]bool{}
	if reg == nil || reg.cte == nil {
		return out
	}
	for _, sec := range reg.cte.order {
		if sec != nil && sec.name != "" {
			out[sec.name] = true
		}
	}
	return out
}

// qualifierNamesCTE reports whether col would render with a qualifier
// naming one of the statement's CTEs. The qualifier is computed exactly
// as the renderer will print it (reg.names().column with prefix), so
// the test answers about the printed text — immune to per-level
// SourceTableIdx collisions — and consumer aliases fall through
// correctly (PG prints `m.col` too when the consumer aliases as `m`).
func qualifierNamesCTE(reg *subPlanReg, col *optimizer.ColumnRef, cteNames map[string]bool) bool {
	if reg == nil || reg.names() == nil || col == nil || len(cteNames) == 0 {
		return false
	}
	q := reg.names().columnIn(reg.currentNode(), col.SourceTableIdx, col.Name, true)
	i := strings.LastIndex(q, ".")
	if i < 0 {
		return false
	}
	return cteNames[q[:i]]
}

// childNodeOf returns the single child of a Sort/Filter/SubqueryScan
// node — the kinds resolveKeySource steps through directly.
func childNodeOf(n optimizer.Node) optimizer.Node {
	switch t := n.(type) {
	case *optimizer.Sort:
		return t.Child
	case *optimizer.IncrementalSort:
		return t.Child
	case *optimizer.Filter:
		return t.Child
	case *optimizer.SubqueryScan:
		return t.Child
	case *optimizer.Gather:
		return t.Child
	case *optimizer.GatherMerge:
		return t.Child
	}
	return nil
}

// childProjectThroughFilters resolves the Project below (modulo Filter
// wrappers, which are output-identical by definition) for a Sort whose
// child carries no aggregate — the grouping-input-sort entry (Q7's
// Sort, whose keys the pre-search aggregate never sees).
func childProjectThroughFilters(n optimizer.Node) *optimizer.Project {
	for {
		f, ok := n.(*optimizer.Filter)
		if !ok {
			break
		}
		if f.Child == nil {
			return nil
		}
		n = f.Child
	}
	p, _ := n.(*optimizer.Project)
	return p
}

// filterBlocksChase reports whether a Filter node walls off the levels
// below it for key chasing: a sublink in its Predicate (Q44's
// HAVING-shaped Filter, whose InitPlan PG keeps inside SubqueryScan
// v1) means an Aggs-synth from below would print internals of a level
// PG walls off. Plain-predicate Filters step through (position
// preservation is definitional).
// memoizeParentLoop is the nested loop whose inner side is m, when its
// outer input comes first in the loop's row (a Join's Left, an index join's
// Outer) — the row m's cache keys read. nil otherwise.
func memoizeParentLoop(reg *subPlanReg, m *optimizer.Memoize) optimizer.Node {
	nm := reg.names()
	if nm == nil || m == nil {
		return nil
	}
	parent := nm.parent[nodePtr(m)]
	switch j := parent.(type) {
	case *optimizer.Join:
		if j.Right == optimizer.Node(m) && j.Left != nil {
			return j
		}
	case *optimizer.NestedLoopIndexJoin:
		if j.InnerMemo == m && j.Outer != nil {
			return j
		}
	}
	return nil
}

// chaseOnGroupKeyOf reports whether cur names a plain GROUP BY position of
// the simple, non-grouping-sets Aggregate child — a column the Agg's target
// list carries as a Var, which a HAVING Filter above it cannot wall off.
func chaseOnGroupKeyOf(child optimizer.Node, cur optimizer.Expr) bool {
	agg, ok := child.(*optimizer.Aggregate)
	col, isCol := cur.(*optimizer.ColumnRef)
	if !ok || !isCol || agg.GroupingSets != nil || col.Index < 0 || col.Index >= len(agg.GroupExprs) {
		return false
	}
	out := agg.Output()
	if col.Index >= len(out) || out[col.Index].Name != col.Name {
		return false
	}
	g, isGroupCol := agg.GroupExprs[col.Index].(*optimizer.ColumnRef)
	return isGroupCol && g != nil && !exprHasSubplanOrOuterRef(g)
}

func filterBlocksChase(f *optimizer.Filter) bool {
	return f != nil && f.Predicate != nil && exprHasSubplanOrOuterRef(f.Predicate)
}

// exprHasTableZeroRef reports whether e carries a no-table (table-0,
// alias/output-derived rather than base-table) column reference. Such
// content inside a rendered key means the chase stopped halfway: the
// call/target is real but its inputs are not source text.
func exprHasTableZeroRef(e optimizer.Expr) bool {
	found := false
	optimizer.WalkExprTree(e, func(sub optimizer.Expr) {
		if found {
			return
		}
		if col, ok := sub.(*optimizer.ColumnRef); ok && col.SourceTableIdx == 0 {
			found = true
		}
	})
	return found
}

// exprHasSubplanOrOuterRef reports whether e carries a sublink or an
// outer-query reference. Such content rendered on a Sort/Group key line
// would be numbered outside the main plan walk that owns subplan
// numbering, so key-line expansion declines wherever it appears.
func exprHasSubplanOrOuterRef(e optimizer.Expr) bool {
	found := false
	optimizer.WalkExprTree(e, func(sub optimizer.Expr) {
		if found {
			return
		}
		switch sub.(type) {
		case *optimizer.SubqueryExpr, *optimizer.ExistsExpr, *optimizer.InExpr,
			*optimizer.ArraySubqueryExpr, *optimizer.OuterColumnRef,
			*optimizer.ExecParamRef:
			found = true
		}
	})
	return found
}

// expandAggOutputRefsInFilter applies expandAggOutputRef to every ColumnRef
// inside a HAVING/upper qual rendered under its own Aggregate node (R65 Arm
// A, Filter half: Q11's `(sum > (InitPlan 1))`). The rewrite clones — the
// live plan is never mutated — and is skipped entirely when a read-only
// pre-pass finds no expandable reference, so filters without aggregate
// references render pointer-identical to today (in particular their
// sublink numbering is untouched). Inner sublink plans are aliased, never
// descended into.
func expandAggOutputRefsInFilter(filt optimizer.Expr, agg *optimizer.Aggregate) optimizer.Expr {
	if filt == nil || agg == nil {
		return filt
	}
	expandable := false
	optimizer.WalkExprTree(filt, func(e optimizer.Expr) {
		if expandable {
			return
		}
		if col, ok := e.(*optimizer.ColumnRef); ok {
			if _, hit := expandAggOutputRef(col, agg); hit {
				expandable = true
			}
		}
	})
	if !expandable {
		return filt
	}
	if out, ok := optimizer.CloneExprReplacingColumnRefs(filt, func(col *optimizer.ColumnRef) optimizer.Expr {
		if e, hit := expandAggOutputRef(col, agg); hit {
			return e
		}
		return nil
	}); ok {
		return out
	}
	return filt
}

// sortInputAggregate is the Aggregate whose output a key list indexes: the
// child itself (through Filters), or — for a WindowAgg's PARTITION BY /
// ORDER BY, whose child is the Sort that orders the window's input — the
// aggregate under that Sort, which republishes the aggregate's columns
// position for position.
func sortInputAggregate(child optimizer.Node) *optimizer.Aggregate {
	if agg := childAggregateThroughFilters(child); agg != nil {
		return agg
	}
	switch s := child.(type) {
	case *optimizer.Sort:
		return childAggregateThroughFilters(s.Child)
	case *optimizer.IncrementalSort:
		return childAggregateThroughFilters(s.Child)
	}
	return nil
}

// aggOutputKeyExpr is Entry (i) of sortKeyParts for one column of a child
// Aggregate's output, factored out so a computed key's columns take it too
// (M0146-0042): a group key chases to its source, an aggregate result
// expands to its call, a grouping mask to its GROUPING(...) call. hit is
// false when col names none of them, and the caller keeps col.
func aggOutputKeyExpr(col *optimizer.ColumnRef, agg *optimizer.Aggregate, reg *subPlanReg, qualify bool) (keyExpr optimizer.Expr, hit bool) {
	keyExpr = col
	// Entry (i) — Sort above agg: Arm-S guard, then
	// the Slice-2 chase down past republishing
	// layers; a chase-miss falls back to the Arm-S
	// render (Slice-1 behaviour, byte-identical).
	// Aggs-section keys fall through to R65's call
	// expansion (now Star/Distinct-capable).
	if src, hit := sortGroupKeySource(col, agg); hit {
		if chased, ok := resolveKeySource(src, agg.Child, reg); ok {
			keyExpr = chased
		} else if _, isCol := src.(*optimizer.ColumnRef); !isCol {
			// M0146-0042: a computed group key (TPC-DS Q54's
			// `(revenue / 50)::int`) indexes the aggregate's
			// input; its columns deparse there, through a kept
			// Subquery Scan to `my_revenue.revenue`, as the
			// Group Key line itself prints them.
			keyExpr = src
			if chased, ok := chaseKeyExprColumns(src, agg.Child, reg, qualify); ok {
				keyExpr = chased
			}
		} else {
			keyExpr = src
		}
	} else if expanded, hit := expandAggOutputRef(col, agg); hit {
		keyExpr = expanded
		// M0146-0042: an argument the aggregate's input
		// computes — a UNION ALL member's own aggregate,
		// deparsed through the Append's first branch — nests
		// as PG prints it: TPC-DS Q56's
		// `(sum((sum(store_sales.ss_ext_sales_price))))`.
		if i := col.Index - len(agg.GroupExprs); i >= 0 && i < len(agg.Aggs) {
			if chasedAgg, ok := chaseAggregateResultArgs(agg.Aggs[i], agg.Child, reg); ok {
				if call, ok := synthAggCall(&chasedAgg); ok {
					keyExpr = call
				}
			}
		}
	} else if g, hit := groupingMaskCall(agg, col.Index); hit {
		// M0146-0005cf: PG's `(GROUPING(a, b))`.
		keyExpr = g
	}
	return keyExpr, keyExpr != optimizer.Expr(col)
}

// emitNodeDetailLines writes the PG-style detail lines that
// belong under n (Sort Key / Index Cond / Filter). attachedFilter
// is a Filter.Predicate from a Filter wrapper above n that was
// skipped — it surfaces as `Filter:` when n is a scan-like node.
// sortKeyParts renders each key of a Sort/IncrementalSort node the way PG's
// show_sort_group_keys does (explain.c:2768-2823): `full` is the decorated
// form (expression plus DESC/NULLS suffix) used for the `Sort Key:` line;
// `bare` is the same expression WITHOUT that suffix — PG feeds the
// undecorated `exprstr` (captured before show_sortorder_options appends the
// direction/NULLS text) into the `Presorted Key:` line's leading
// nPresortedCols slice. Shared by *optimizer.Sort and *optimizer.IncrementalSort
// (M0141-S7-exec-c) since both nodes carry the identical Child/Keys shape.
func sortKeyParts(child optimizer.Node, keys []optimizer.SortKey, reg *subPlanReg, qualify bool) (full, bare []string) {
	full = make([]string, 0, len(keys))
	bare = make([]string, 0, len(keys))
	child = optimizer.UnplacedInput(child)
	for _, k := range keys {
		// R65 Arm A: a key naming a child-aggregate output the
		// child computed (e.g. Q11's `sum`) is PG's OUTER_VAR
		// chased through the child's targetlist — render the
		// underlying call. The S18 wrap below then fires on the
		// EXPANDED form (a non-Var referent), yielding PG's
		// `(sum(...)) DESC`; unexpanded keys behave exactly as
		// before.
		keyExpr := k.Expr
		if e, ok := foreignGroupingExpr(k.Expr, child, reg, qualify); ok {
			keyExpr = e
		} else if agg := sortInputAggregate(child); agg != nil {
			if _, isCol := k.Expr.(*optimizer.ColumnRef); !isCol {
				// M0146-0042: a computed key over the aggregate's outputs —
				// a WindowAgg's PARTITION BY over a grouping-sets rollup —
				// deparses each output column through the Agg's target
				// list, as get_variable does for every OUTER_VAR it meets:
				// TPC-DS Q36/Q86's `((GROUPING(item.i_category) +
				// GROUPING(item.i_class)))` and `((sum(...) / sum(...)))`.
				changed := false
				if out, ok := optimizer.CloneExprReplacingColumnRefs(k.Expr, func(c *optimizer.ColumnRef) optimizer.Expr {
					if e, hit := aggOutputKeyExpr(c, agg, reg, qualify); hit {
						changed = true
						return e
					}
					return c
				}); ok && changed {
					keyExpr = out
				}
			}
		}
		resolved := false
		if col, ok := optimizer.SortOperand(k.Expr).(*optimizer.ColumnRef); ok {
			if agg := childAggregateThroughFilters(child); agg != nil && agg.FinishesPartitions() && col.Index >= len(agg.GroupExprs) {
				// keyEntryText: the aggregate has the names of the first partition.
			} else if agg != nil {
				// Entry (i) — Sort above agg (aggOutputKeyExpr).
				if e, hit := aggOutputKeyExpr(col, agg, reg, qualify); hit {
					keyExpr = e
				}
			} else if proj := childProjectThroughFilters(child); proj != nil {
				// Entry (ii) — grouping-input / order-by Sort
				// over a Project (Q7's Sort: Arm-S never sees
				// an agg): chase the key through the child's
				// targets with the re-anchored name guard.
				cout := proj.Output()
				if j := col.Index; j >= 0 && j < len(cout) && cout[j].Name == col.Name {
					if chased, ok := resolveKeySource(col, proj, reg); ok {
						keyExpr, resolved = chased, true
					}
				}
			} else if chased, ok := resolveKeySource(col, child, reg); ok {
				// Entry (iii) — M0146-0005bz: any other child (a join, a
				// scan): the same OUTER_VAR chase, which now crosses joins
				// down to the relation or aggregate that computes the key.
				keyExpr, resolved = chased, true
			}
		}
		if w, wkey, isWin := windowUnderNarrowing(child, k.Expr); isWin {
			// M0146-0005cj: a key computed over a WindowAgg's output.
			if txt, ok := windowKeyText(wkey, w, reg, qualify); ok {
				bare = append(bare, txt)
				full = append(full, txt+sortOrderSuffix(k))
				continue
			}
		}
		if txt, ok := reg.keyEntryText(k.Expr, child, qualify); ok && !resolved && keyExpr == k.Expr {
			bare = append(bare, txt)
			full = append(full, txt+sortOrderSuffix(k))
			continue
		}
		if _, isCol := keyExpr.(*optimizer.ColumnRef); !isCol {
			if chased, ok := chaseJoinKeyExprColumns(keyExpr, child, reg, qualify); ok {
				keyExpr = chased
			} else if _, isProj := child.(*optimizer.Project); isProj {
				// M0146-0042: a computed key over goopg's unprinted Project
				// whose columns reach a kept Subquery Scan (TPC-DS Q54's
				// inner `Sort Key: (((my_revenue.revenue / ...`).
				if ch, ok := chaseKeyExprColumns(keyExpr, child, reg, qualify); ok && keyExprReachesKeptScan(ch, reg) {
					keyExpr = ch
				}
			} else if ch, ok := chaseKeyExprToInitPlanRef(keyExpr, child, reg); ok {
				// M0148-0001c slice (a): a computed key over a min/max-rewritten
				// Result (aggregates.sql's `order by max(unique2)+1`): each
				// column deparse lands on the Result's initplan Param target,
				// printing `(((InitPlan 1).col1 + 1))`.
				keyExpr = ch
			}
			if _, collated := keyExpr.(*optimizer.CollateExpr); !collated && keyExpr == k.Expr {
				if txt, ok := reg.computedKeyText(keyExpr, child, qualify); ok {
					bare = append(bare, txt)
					full = append(full, txt+sortOrderSuffix(k))
					continue
				}
			}
		}
		using, _ := k.Expr.(*optimizer.SortUsing)
		keyExpr = optimizer.SortOperand(keyExpr)
		collation := ""
		if c, ok := keyExpr.(*optimizer.CollateExpr); ok {
			collation = " COLLATE " + pgQuoteIdent(c.CollationName)
			if k.Expr == keyExpr {
				keyExpr = reg.collatedKey(c, child)
			}
		}
		s := collatedText(keyExpr, reg, qualify)
		// S18: a Sort never evaluates expressions — its key is
		// always PG's OUTER_VAR reference into the child's target
		// list, so get_special_variable's "force parentheses for a
		// non-Var referent" rule applies unconditionally here.
		// Placed BEFORE the DESC/NULLS suffix: PG prints
		// `Sort Key: ((g % 10000)) DESC`, keeping the decoration
		// outside the added pair.
		s = reg.keyParen(keyExpr, s)
		bare = append(bare, s)
		s += collation
		if using != nil {
			s += " USING " + using.Name
		} else if k.Desc {
			s += " DESC"
		}
		// Emit NULLS FIRST/LAST only when it's non-default.
		// Default: ASC → NULLS LAST, DESC → NULLS FIRST.
		if k.NullsFirst && !k.Desc {
			s += " NULLS FIRST"
		} else if !k.NullsFirst && k.Desc {
			s += " NULLS LAST"
		}
		full = append(full, s)
	}
	return full, bare
}

// keyChildPassesThrough reports whether an Aggregate's child is a node that
// cannot project — its targetlist only references its own input — so a
// computed group key reaches the Agg as an OUTER_VAR and deparses in
// get_special_variable's parentheses. A scan or join computes the key in its
// own targetlist and prints it bare (`Group Key: (a % 10)` over a Seq Scan).
func keyChildPassesThrough(n optimizer.Node) bool {
	switch x := n.(type) {
	case *optimizer.Sort, *optimizer.IncrementalSort, *optimizer.Gather,
		*optimizer.GatherMerge, *optimizer.Materialize:
		return true
	case *optimizer.SetOp:
		// M0146-0005dc: an (Merge) Append cannot project either; its
		// OUTER_VAR resolves through the first child's targetlist
		// (set_deparse_plan), so a UNION ALL arm's literal or expression
		// prints parenthesized.
		return setOpRendersAsAppend(x)
	}
	return false
}

// formatKeyExprQual renders a Sort / Group / Hash key. A string literal
// there is a target-list entry, which parse analysis resolved from
// unknown to text (resolveTargetListUnknowns), so it prints as the text
// Const: `('store channel'::text)` (M0146-0005dc).
func formatKeyExprQual(e optimizer.Expr, reg *subPlanReg, qualify bool) string {
	if c, ok := e.(*optimizer.StringConst); ok {
		return quoteLiteral(c.Value) + "::text"
	}
	return formatExprQual(e, reg, qualify)
}

// collatedText is the text of an expression with a COLLATE clause that no operator or
// function converts further: a RelabelType to its own type. Other expressions are
// written as formatKeyExprQual does it.
func collatedText(e optimizer.Expr, reg *subPlanReg, qualify bool) string {
	c, ok := e.(*optimizer.CollateExpr)
	if !ok {
		return formatKeyExprQual(e, reg, qualify)
	}
	t, ok := optimizer.ExprResultType(c.Operand)
	if !ok || t.IsArray {
		return formatExprQual(c, reg, qualify)
	}
	typmod := int64(0)
	if len(t.Args) == 1 {
		typmod = t.Args[0]
	}
	typ, ok := castTypeName(t.Name, typmod)
	if !ok {
		return formatExprQual(c, reg, qualify)
	}
	return "(" + formatExprQual(c.Operand, reg, qualify) + ")::" + typ
}

// chaseJoinKeyExprColumns rewrites the column references inside an
// expression Sort key whose child is a join (M0146-0005cx). PG evaluates the
// key in the join's targetlist, where each column is an OUTER_VAR /
// INNER_VAR into the join's inputs; get_variable follows it to the input's
// expression and parenthesises a non-Var referent. Over TPC-DS Q90's cross
// join of two count(*) subqueries that is
// `((((count(*)))::numeric(15,4) / ((count(*)))::numeric(15,4)))`.
// ok is false when the child is not a join or nothing resolves.
func chaseJoinKeyExprColumns(key optimizer.Expr, child optimizer.Node, reg *subPlanReg, qualify bool) (optimizer.Expr, bool) {
	switch c := child.(type) {
	case *optimizer.Join, *optimizer.NestedLoopIndexJoin:
	case *optimizer.Filter:
		// M0146-0005dd: a kept Subquery Scan (one with quals). Its
		// columns are the scan's own (`tmp1.sum_sales`), which
		// resolveKeySource names through boundaryKeyName — the same
		// stop a bare column key makes, so `((tmp1.sum_sales -
		// tmp1.avg_monthly_sales)), tmp1.s_store_name` (TPC-DS Q89)
		// qualifies both keys alike.
		if sq, isSQ := c.Child.(*optimizer.SubqueryScan); !isSQ || sq.Alias == "" {
			return nil, false
		}
	default:
		return nil, false
	}
	return chaseKeyExprColumns(key, child, reg, qualify)
}

// keyExprReachesKeptScan reports whether e holds a column the chase named at
// a kept Subquery Scan (a boundaryKeyName entry). The Project arm takes the
// column-wise chase only then, so every other computed target keeps its
// established rendering.
func keyExprReachesKeptScan(e optimizer.Expr, reg *subPlanReg) bool {
	if reg == nil || len(reg.boundaryKeyName) == 0 {
		return false
	}
	found := false
	optimizer.WalkExprTree(e, func(sub optimizer.Expr) {
		if c, ok := sub.(*optimizer.ColumnRef); ok && !found {
			// A kept-scan stop names `alias.column`; a display column
			// for a computed referent carries `(expr)` and does not count.
			if txt, named := reg.boundaryKeyName[c]; named && !strings.HasPrefix(txt, "(") {
				found = true
			}
		}
	})
	return found
}

// chaseKeyExprColumns rewrites each column inside an expression key by
// chasing it into child (resolveKeySource): a column that reaches a relation
// or a kept Subquery Scan takes that name, and a computed referent prints
// parenthesised. ok is false when nothing resolves.
func chaseKeyExprColumns(key optimizer.Expr, child optimizer.Node, reg *subPlanReg, qualify bool) (optimizer.Expr, bool) {
	if reg == nil || key == nil || child == nil {
		return nil, false
	}
	changed := false
	out, ok := optimizer.CloneExprReplacingColumnRefs(key, func(c *optimizer.ColumnRef) optimizer.Expr {
		chased, hit := resolveKeySource(c, child, reg)
		if !hit {
			return c
		}
		changed = true
		if _, isCol := chased.(*optimizer.ColumnRef); isCol {
			return chased
		}
		return displayColumn(c, "("+formatExprQual(chased, reg, qualify)+")", reg)
	})
	if !ok || !changed {
		return nil, false
	}
	return out, true
}

// chaseKeyExprToInitPlanRef rewrites the columns of a computed Sort/Group
// key that resolve (through resolveKeySource) to a scalar InitPlan sublink
// in the child's targetlist — the min/max-rewrite Result's output label,
// which PG prints as the initplan param `(InitPlan N).col1`
// (M0148-0001c slice (a), aggregates.sql's
// `Sort Key: (((InitPlan 1).col1 + 1))`). Only columns that land on an
// InitPlan sublink are replaced; ok is false when nothing lands, so every
// other computed key keeps its established rendering.
func chaseKeyExprToInitPlanRef(key optimizer.Expr, child optimizer.Node, reg *subPlanReg) (optimizer.Expr, bool) {
	if reg == nil || key == nil || child == nil {
		return nil, false
	}
	hit := false
	out, ok := optimizer.CloneExprReplacingColumnRefs(key, func(c *optimizer.ColumnRef) optimizer.Expr {
		chased, ok := resolveKeySource(c, child, reg)
		if !ok {
			return c
		}
		if sq, isSQ := chased.(*optimizer.SubqueryExpr); isSQ && optimizer.SublinkIsInitPlan(sq) {
			hit = true
			return sq
		}
		return c
	})
	if !ok || !hit {
		return nil, false
	}
	return out, true
}

// sortOrderSuffix is a key's DESC / NULLS decoration, printed only when it
// differs from the direction's default (show_sortorder_options).
func sortOrderSuffix(k optimizer.SortKey) string {
	s := ""
	if u, ok := k.Expr.(*optimizer.SortUsing); ok {
		s += " USING " + u.Name
	} else if k.Desc {
		s += " DESC"
	}
	if k.NullsFirst && !k.Desc {
		s += " NULLS FIRST"
	} else if !k.NullsFirst && k.Desc {
		s += " NULLS LAST"
	}
	return s
}

// windowUnderNarrowing finds the WindowAgg a Sort key reads: the Sort's
// child itself, or the child of a Project that only selects columns (the
// narrowing goopg places where PG's WindowAgg emits the final targetlist).
// The key is returned in the WindowAgg's output coordinates.
func windowUnderNarrowing(child optimizer.Node, key optimizer.Expr) (*optimizer.WindowAgg, optimizer.Expr, bool) {
	if w, ok := child.(*optimizer.WindowAgg); ok {
		return w, key, true
	}
	p, ok := child.(*optimizer.Project)
	if !ok || p.IsolatedScope {
		return nil, nil, false
	}
	w, ok := p.Child.(*optimizer.WindowAgg)
	if !ok {
		return nil, nil, false
	}
	for _, t := range p.Targets {
		if _, isCol := t.(*optimizer.ColumnRef); !isCol {
			return nil, nil, false
		}
	}
	bad := false
	mapped, ok := optimizer.CloneExprReplacingColumnRefs(key, func(c *optimizer.ColumnRef) optimizer.Expr {
		if c.Index < 0 || c.Index >= len(p.Targets) {
			bad = true
			return c
		}
		return p.Targets[c.Index]
	})
	if !ok || bad {
		return nil, nil, false
	}
	return w, mapped, true
}

// windowKeyText deparses a Sort key over a WindowAgg the way PG does. The
// key's OUTER_VAR points into the WindowAgg's targetlist, where a window
// function is evaluated in place (`sum((…)) OVER w1`, bare) and an input
// column is itself an OUTER_VAR into the window's child, parenthesised when
// that referent is not a plain column (get_special_variable). The whole
// key is a non-Var referent, so it takes the outer pair too. ok is false
// for a key that is a plain input column (the generic chase prints it) or
// one this cannot rewrite.
func windowKeyText(key optimizer.Expr, w *optimizer.WindowAgg, reg *subPlanReg, qualify bool) (string, bool) {
	if w.Child == nil || reg == nil {
		return "", false
	}
	nIn := len(w.Child.Output())
	if col, ok := key.(*optimizer.ColumnRef); ok && col.Index < nIn {
		return "", false
	}
	failed := false
	disp, ok := optimizer.CloneExprReplacingColumnRefs(key, func(c *optimizer.ColumnRef) optimizer.Expr {
		if c.Index >= nIn {
			txt, ok := windowFuncText(w, c.Index-nIn, reg, qualify)
			if !ok {
				failed = true
				return c
			}
			return displayColumn(c, txt, reg)
		}
		chased, ok := resolveKeySource(c, w, reg)
		if !ok {
			return c
		}
		if _, isCol := chased.(*optimizer.ColumnRef); isCol {
			return chased
		}
		return displayColumn(c, "("+formatExprQual(chased, reg, qualify)+")", reg)
	})
	if !ok || failed {
		return "", false
	}
	if isPlaceHolder(disp) {
		return formatExprQual(disp, reg, qualify), true
	}
	return forceParen(formatExprQual(disp, reg, qualify)), true
}

// windowFuncText is a window function as the WindowAgg's targetlist
// deparses it: `name(args) OVER wname`, each argument an OUTER_VAR into the
// window's child (parenthesised over a non-Var referent).
func windowFuncText(w *optimizer.WindowAgg, j int, reg *subPlanReg, qualify bool) (string, bool) {
	if j < 0 || j >= len(w.Funcs) || w.Name == "" {
		return "", false
	}
	f := w.Funcs[j]
	if f.Filter != nil {
		return "", false
	}
	args := "*"
	if !f.Star {
		parts := make([]string, len(f.Args))
		for i, a := range f.Args {
			disp, ok := optimizer.CloneExprReplacingColumnRefs(a, func(c *optimizer.ColumnRef) optimizer.Expr {
				chased, ok := resolveKeySource(c, w.Child, reg)
				if !ok {
					return c
				}
				if _, isCol := chased.(*optimizer.ColumnRef); isCol {
					return chased
				}
				return displayColumn(c, "("+formatExprQual(chased, reg, qualify)+")", reg)
			})
			if !ok {
				return "", false
			}
			parts[i] = formatExprQual(disp, reg, qualify)
		}
		args = strings.Join(parts, ", ")
	}
	return strings.ToLower(f.Name) + "(" + args + ") OVER " + pgQuoteIdent(w.Name), true
}

// displayColumn is a stand-in ColumnRef that prints as txt (through the
// boundaryKeyName map formatExprQual consults first) and keeps c's type,
// so a literal beside it is still coerced as PG coerces it.
func displayColumn(c *optimizer.ColumnRef, txt string, reg *subPlanReg) optimizer.Expr {
	d := &optimizer.ColumnRef{Index: c.Index, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	if reg.boundaryKeyName == nil {
		reg.boundaryKeyName = map[*optimizer.ColumnRef]string{}
	}
	reg.boundaryKeyName[d] = txt
	return d
}

func emitNodeDetailLines(n optimizer.Node, indent string, verbose bool, rows *[]Row, attachedFilter optimizer.Expr, reg *subPlanReg) {
	// M0125-0039: whether this node's detail lines print qualified column
	// references. Upstream splits the decision by node kind — show_scan_qual
	// deparses a scan's `Filter:`/`Index Cond:` with varprefix=false, while
	// show_upper_qual and show_sort_group_keys use
	// `es->rtable_size > 1`. Reproducing that split is what keeps a
	// single-table plan's output byte-identical while a join's
	// `Filter: (cd_marital_status <> cd_marital_status)` becomes the
	// readable `(cd1.cd_marital_status <> cd2.cd_marital_status)`.
	// (VERBOSE does not force prefixing here yet — see the deferral row.)
	qualify := reg.names().qualify()
	if explainIsScanNode(n) {
		qualify = reg.names().qualifyScan()
	}
	switch p := n.(type) {
	case *optimizer.Result:
		// A childless Result's targets carry sublinks (the S6 min/max
		// InitPlan). Non-verbose EXPLAIN prints no Output line for Result,
		// but a target-only sublink must still be ASSIGNED here so
		// emitSubPlanSubtrees (run right after this walker in
		// walkPlanFiltered) prints its `InitPlan N` subtree under the
		// Result label — the targets are the one place a sublink can live
		// without a detail line, so nothing else would ever number it. The
		// rendered text is discarded; only the assignment side effect
		// (subPlanName → assign) is wanted. PG does the same structural
		// walk through SS_process_sublinks/ExplainSubPlans.
		for _, t := range p.Targets {
			formatExprQual(t, reg, qualify)
		}
		// S6 Slice 3d: the const-arg inner Result carries a resconstantqual
		// that PG prints as `One-Time Filter:` (explain.c:2234-2240
		// show_upper_qual, "One-Time Filter" label) — same indent/paren shape
		// as the scan `Filter:` line. formatExprQual's IsNullExpr arm renders
		// `(100 IS NOT NULL)` with its parens already built in, and wrapParen
		// does not double-wrap a single paren group.
		//
		// M0134-0010c round 2: a bare literal constant (goopg's always-false
		// NOT NULL reduction wraps the scan in
		// `Result{OneTimeFilter: BooleanConst{false}}`) must NOT be
		// parenthesized — PG's ruleutils never wraps a lone Const in this
		// position (`predicate.out`: `One-Time Filter: false`, no parens).
		// Every compound expression (NullTest, OpExpr, ...) already carries
		// its own parens from formatExprQual and is unaffected by this
		// literal-only exception.
		if p.OneTimeFilter != nil {
			otf := formatExprQual(p.OneTimeFilter, reg, qualify)
			if !isLiteralOneTimeFilterConst(p.OneTimeFilter) {
				otf = wrapParen(otf)
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "One-Time Filter: " + otf)})
		}
		if attachedFilter != nil {
			label, filter := "Filter: ", attachedFilter
			if p.ComputesMinMax() {
				label = "One-Time Filter: "
				if e, ok := optimizer.CloneExprReplacingColumnRefs(filter, func(cr *optimizer.ColumnRef) optimizer.Expr { return p.Targets[cr.Index] }); ok {
					filter = e
				}
			}
			*rows = append(*rows, Row{NewStringDatum(indent + label + qualText(filter, reg, qualify))})
		}
	case *optimizer.Gather:
		// M0146-0005ai: a Filter folded onto the Gather is the node's own
		// qual — explain.c's T_Gather arm prints `show_scan_qual(plan->qual,
		// "Filter")` BEFORE `Workers Planned`. Dropping it hid an executed
		// qual (TPC-H Q20's `ps_availqty > (SubPlan 1)`) that JSON showed.
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
		// PG emits `Workers Planned:` in PLAIN EXPLAIN — it is a plan-time
		// property. `Workers Launched:` is execution-time and belongs to the
		// ANALYZE walk instead.
		*rows = append(*rows, Row{NewStringDatum(
			indent + fmt.Sprintf("Workers Planned: %d", p.WorkersPlanned))})
	case *optimizer.GatherMerge:
		// The same qual line as Gather (explain.c's T_GatherMerge arm).
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
		// PG prints Workers Planned for Gather Merge and, unlike Sort, does NOT
		// print the merge keys (explain.c has no show_sort_keys call in the
		// T_GatherMerge arm) — the keys are the child Sort's, and it prints
		// them itself one line below.
		*rows = append(*rows, Row{NewStringDatum(
			indent + fmt.Sprintf("Workers Planned: %d", p.WorkersPlanned))})
	// SIBLING PAIR (M0134-0001 S18): this case and *optimizer.Aggregate's
	// group-key loop below must move together. Both derive from PG's single
	// show_sort_group_keys (explain.c:2767-2823) — a GroupAggregate/Sort
	// stack prints one line from each, two rows apart, so a change to one
	// without the other manufactures an internal inconsistency within a
	// single EXPLAIN output. See docs/design/0134-0001-p2-explain-format.md
	// § S18 for the "reference vs compute" rule this pair implements.
	// R66 Slice 2 feeds both arms from the same resolveKeySource chase,
	// so the pair still agrees position-by-position by construction.
	case *optimizer.Sort:
		if len(p.Keys) > 0 {
			queued := reg.queued()
			full, _ := sortKeyParts(p.Child, p.Keys, reg, qualify)
			reg.nameSortMembers(p, p.Keys, full, nil, qualify)
			reg.passOn(queued, p.Child)
			*rows = append(*rows, Row{NewStringDatum(indent + "Sort Key: " + strings.Join(full, ", "))})
		}
	case *optimizer.SubqueryScan:
		// M0146-0005cs: show_scan_qual prefixes a Subquery Scan's quals
		// (useprefix = IsA(plan, SubqueryScan)), naming each column by the
		// scan's own alias: `Filter: (y.web_cumulative > y.store_cumulative)`
		// (TPC-DS Q51), `(tmp1.avg_quarterly_sales > …)` (Q53/Q63).
		if attachedFilter != nil {
			f := attachedFilter
			if p.Alias != "" && reg != nil {
				out := p.Output()
				if r, ok := optimizer.CloneExprReplacingColumnRefs(f, func(c *optimizer.ColumnRef) optimizer.Expr {
					if c.Index < 0 || c.Index >= len(out) || out[c.Index].Name != c.Name {
						return c
					}
					return displayColumn(c, explainIdent(p.Alias)+"."+explainIdent(c.Name), reg)
				}); ok {
					f = r
				}
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(f, reg, qualify))})
		}
	case *optimizer.WindowAgg:
		// M0146-0005cg: PG 18's `Window: w1 AS (PARTITION BY … ORDER BY …
		// frame)` (explain.c show_window_def). The keys deparse against the
		// child's targetlist exactly as a Sort's do (show_window_keys makes
		// the same deparse_expression call as show_sort_group_keys), minus
		// the sort-order options.
		if p.Name != "" {
			queued := reg.queued()
			text := windowDefText(p, reg, qualify)
			reg.passOn(queued, p.Child)
			*rows = append(*rows, Row{NewStringDatum(indent + "Window: " + text)})
		}
		// M0146-0005dn: show_upper_qual(runConditionOrig, "Run Condition").
		if p.RunCondition != nil {
			if txt, ok := windowKeyText(p.RunCondition, p, reg, qualify); ok {
				// windowKeyText force-parenthesises a sort key; a qual is
				// already a parenthesised operator expression.
				if strings.HasPrefix(txt, "((") && strings.HasSuffix(txt, "))") && parenBalancedInside(txt[1:len(txt)-1]) {
					txt = txt[1 : len(txt)-1]
				}
				*rows = append(*rows, Row{NewStringDatum(indent + "Run Condition: " + txt)})
			}
		}
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.SetOp:
		// M0141-S2b-4c: PG's Merge Append prints its `Sort Key:` (explain.c
		// show_merge_append_keys). The keys deparse through the merge's
		// targetlist, which is its first branch's, so a sorted first branch
		// renders its own Sort's keys (`tenk1.unique1`, not the union
		// output's bare `unique1`).
		// A sorted INTERSECT / EXCEPT (`SetOp`, M0146-0005q) merges on its
		// keys too, but explain.c prints no key line for a SetOp node
		// (M0146-0005bg: TPC-DS Q38/Q87).
		if len(p.MergeKeys) > 0 && p.Op != parser.SetOpIntersect && p.Op != parser.SetOpExcept {
			full, ok := appendRelMergeKeyParts(p, reg, qualify)
			branches := setOpAppendBranches(p, nil)
			if of := branchKeysOf(p, branches); of != nil {
				full, _ = sortKeyParts(of, p.MergeKeys, reg, qualify)
				ok = true
			}
			if !ok && len(branches) > 0 {
				keyNode, keys := branches[0], p.MergeKeys
				if s, ok := keyNode.(*optimizer.Sort); ok && len(s.Keys) == len(keys) {
					keyNode, keys = s.Child, s.Keys
				}
				// An expression over the rows of a table's members is one over the
				// table.
				if reg != nil {
					reg.rowMerge = !p.IsUnionAllAppendRel() && !optimizer.GroupsMembers(p)
					defer func() { reg.rowMerge = false }()
				}
				full, _ = sortKeyParts(keyNode, keys, reg, qualify)
				ok = true
			}
			if ok { // or all the members were removed
				*rows = append(*rows, Row{NewStringDatum(indent + "Sort Key: " + strings.Join(full, ", "))})
			}
		}
		// Keep the default arm's attached-Filter line (a qual goopg leaves
		// above a set operation must not vanish from the plan text).
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.Distinct:
		// M0141-S2b-4d: the hashed DISTINCT's `Group Key:` (explain.c
		// show_agg_keys) lists the distinct clause in PG's order — the ORDER
		// BY items first (Distinct.SortKeys), else every output column.
		keys := p.Keys()
		// Rendered as the *optimizer.Aggregate arm renders a HashAggregate's
		// keys: a ColumnRef chases past republishing layers to the source PG
		// prints, and no OUTER_VAR wrap (the hash sits on its input). A
		// target listed twice is one distinct-clause item upstream
		// (transformDistinctClause skips targets already in the list), so a
		// repeated key prints once.
		if len(keys) > 0 {
			parts := make([]string, 0, len(keys))
			seen := make(map[string]bool, len(keys))
			input := optimizer.PrintedNode(p.Child)
			_, windowed := input.(*optimizer.WindowAgg)
			for _, k := range keys {
				keyExpr := k.Expr
				if reg.names() != nil && (windowed || foreignGroupingBelow(input) != nil) {
					if e, ok := optimizer.EntryOfExpr(k.Expr, p.Child); ok {
						if str := reg.entryText(e, input, qualify); !seen[str] {
							seen[str] = true
							parts = append(parts, str)
						}
						continue
					}
				}
				// M0146-0042: a UNION's dedupe groups on the Append's
				// output, whose target entries are Vars of its first
				// branch. show_agg_keys deparses that Var, and get_variable
				// wraps the branch's non-Var target in parentheses of its
				// own: TPC-DS Q75's `((store_sales.ss_quantity -
				// COALESCE(...)))`. A key computed below the hash's own
				// input (no set operation crossed) keeps one pair.
				crossedSetOp := false
				if _, ok := keyExpr.(*optimizer.ColumnRef); ok {
					prev := reg != nil && reg.chaseCrossedLevel
					if reg != nil {
						reg.chaseCrossedLevel = false
					}
					if chased, hit := resolveKeySource(keyExpr, p.Child, reg); hit {
						keyExpr = chased
						crossedSetOp = inputIsSetOp(p.Child) && reg != nil && reg.chaseCrossedLevel
					}
					if reg != nil {
						reg.chaseCrossedLevel = prev
					}
				}
				str := collatedText(keyExpr, reg, qualify)
				if _, isCol := keyExpr.(*optimizer.ColumnRef); crossedSetOp && !isCol {
					str = reg.keyParen(keyExpr, str)
				} else if isCol && childAggregateThroughFilters(p.Child) != nil || isCol && childProjectThroughFilters(p.Child) != nil {
					// The input computes it. A Sort on it has one more pair of parentheses.
					_, bare := sortKeyParts(p.Child, []optimizer.SortKey{k}, reg, qualify)
					str = strings.TrimPrefix(bare[0], "(")
					if len(str) < len(bare[0]) {
						str = strings.TrimSuffix(str, ")")
					}
				}
				if seen[str] {
					continue
				}
				seen[str] = true
				parts = append(parts, str)
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Group Key: " + strings.Join(parts, ", "))})
		}
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.DistinctOn:
		// M0146-0005dk: the hashed unique-ify Agg prints its uniq exprs as
		// show_agg_keys does — `Group Key:`, chased to the source column.
		if p.Hashed && len(p.KeyCols) > 0 {
			out := p.Output()
			parts := make([]string, 0, len(p.KeyCols))
			for _, i := range p.KeyCols {
				if i < 0 || i >= len(out) {
					continue
				}
				var keyExpr optimizer.Expr = &optimizer.ColumnRef{Index: i, Name: out[i].Name, Type: out[i].Type, SourceTableIdx: out[i].SourceTableIdx}
				if chased, hit := resolveKeySource(keyExpr, p.Child, reg); hit {
					keyExpr = chased
				}
				parts = append(parts, formatKeyExprQual(keyExpr, reg, qualify))
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Group Key: " + strings.Join(parts, ", "))})
		}
	case *optimizer.IncrementalSort:
		// M0141-S7-exec-c: mirrors the *optimizer.Sort arm above (same
		// show_sort_group_keys oracle, explain.c:2588-2593 calls it with
		// plan->nPresortedCols) plus PG's own `show_incremental_sort_keys`
		// addition — a `Presorted Key:` line listing the leading
		// PresortedCount keys WITHOUT their DESC/NULLS suffix (explain.c
		// appends resultPresorted from the pre-show_sortorder_options
		// exprstr). PresortedCount is always in (0, len(Keys)) —
		// createIncrementalSortPlan panics otherwise — so PG's
		// `if (nPresortedKeys > 0)` guard (explain.c:2821) always fires here.
		if len(p.Keys) > 0 {
			queued := reg.queued()
			full, bare := sortKeyParts(p.Child, p.Keys, reg, qualify)
			reg.nameSortMembers(p, p.Keys, full, bare, qualify)
			reg.passOn(queued, p.Child)
			*rows = append(*rows, Row{NewStringDatum(indent + "Sort Key: " + strings.Join(full, ", "))})
			*rows = append(*rows, Row{NewStringDatum(indent + "Presorted Key: " + strings.Join(bare[:p.PresortedCount], ", "))})
		}
	case *optimizer.IndexScan:
		if cond := formatIndexCondPrefixed(p, reg, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg)); cond != "" {
			*rows = append(*rows, Row{NewStringDatum(indent + "Index Cond: " + cond)})
		}
		// `Filter:` comes from either of two places, and upstream renders both
		// the same way because to PG they ARE the same thing — a scan-level
		// qual that is not an index qual (`show_scan_qual` on `scan.plan.qual`,
		// explain.c). goopg reaches it as a `*Filter` node above the scan in the
		// ordinary case, and as `IndexScan.Cond` when the scan is an NLI inner
		// and the quals had to move inside the node (plan.go, IndexScan.Cond).
		// Only one is ever set, but they are joined rather than sequenced so a
		// future third producer cannot make one silently shadow the other.
		filt := attachedFilter
		if p.Cond != nil {
			if filt == nil {
				filt = p.Cond
			} else {
				// The scan's own quals lead: PG appends a parameterized
				// path's ppi_clauses after the restriction quals.
				filt = &optimizer.BinaryOp{Op: parser.OpAnd, Left: p.Cond, Right: filt}
			}
		}
		if filt != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(filt, reg, qualify))})
		}
	case *optimizer.BitmapIndexScan:
		// R49 Slice A: the NLI-bitmap probe binds Key/Keys per outer row
		// (createplannl.go overwrites them with outer-layout translated
		// keys), but no arm rendered them — 0/40 TPC-DS Bitmap Index Scans
		// carried an Index Cond. Render from keys+columns via the shared
		// helper, the same mechanism as the NLI index probes (NOT from
		// Pred, which is in SEARCH coordinates and risks wrong
		// qualification). A range probe (M0146-0061) renders its
		// leading-column bounds as the index scan arm does. A key-less
		// bitmap renders nothing.
		if p != nil && p.Index != nil {
			cond := formatIndexCondPartsPrefixed(p.Table, p.Index, p.Keys, p.Key, p.LowKey, p.HighKey, p.LowOp, p.HighOp, reg, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg), p.IndexCondOrder...)
			if p.LeadingNullTest != optimizer.IndexNullTestNone {
				cond = formatBitmapNullTestIndexCond(p, reg, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg))
			}
			if s := p.SkipPrefix; s > 0 && s < len(p.Index.Columns) && (p.LowKey != nil || p.HighKey != nil) {
				// M0148-0001c3a4 (j): a skip scan's range, under its column.
				cond = indexCondAndText(rangeColumnCondParts(p.Table, p.Index, s, indexColumnShown(reg, p.Index, s, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg)),
					p.IndexCondOrder, p.LowKey, p.HighKey, p.LowOp, p.HighOp, optimizer.IndexNullTestNone, false, nil, reg))
			} else if len(p.SAOPKeys) > 0 {
				cond = formatBitmapSAOPIndexCond(p, reg, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg))
			} else if np := len(p.Keys); np > 0 && np < len(p.Index.Columns) && (p.LowKey != nil || p.HighKey != nil) {
				// M0148-0001c3a2: bounds behind the equality Keys.
				cond = formatPrefixRangeIndexCond(p.Table, p.Index, p.Keys, p.LeadingNullTest, p.NullTestAfterBounds, p.ExtraNullTests,
					p.LowKey, p.HighKey, p.LowOp, p.HighOp, reg, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg), p.IndexCondOrder)
			}
			if p.RowCompare != nil && len(p.Keys) == 0 && p.Key == nil && p.SkipPrefix == 0 {
				// M0148-0001c3a12: the row comparison whole.
				cond = rangeCondWithRowCompare(p.Table, p.Index, p.LowKey, p.HighKey, p.LowOp, p.HighOp, p.RowCompare, p.RowCompareLow,
					reg, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg), p.IndexCondOrder)
			}
			if cond != "" {
				*rows = append(*rows, Row{NewStringDatum(indent + "Index Cond: " + cond)})
			}
		}
	case *optimizer.BitmapHeapScan:
		// PG prints `Recheck Cond:` then `Filter:` on a Bitmap Heap Scan. The
		// two are different things and both belong here: BitmapQual is the
		// recheck list (lossy pages only), Cond is the per-tuple residual the
		// scan carries when it is an NLI inner (plan.go, BitmapHeapScan.Cond).
		recheck := p.BitmapQual
		cond := p.Cond
		// M0146-0187: a parameterised probe (bindParamProbe) keeps its recheck
		// on Cond; its leading ProbeRecheckN conjuncts are PG's bitmapqualorig.
		if len(recheck) == 0 && p.ProbeRecheckN > 0 && cond != nil {
			if parts := optimizer.SplitAnd(cond); len(parts) >= p.ProbeRecheckN {
				recheck = parts[:p.ProbeRecheckN]
				cond = nil
				for _, q := range parts[p.ProbeRecheckN:] {
					if cond == nil {
						cond = q
					} else {
						cond = &optimizer.BinaryOp{Op: parser.OpAnd, Left: cond, Right: q}
					}
				}
			}
		}
		if len(recheck) > 0 {
			var rc optimizer.Expr = recheck[0]
			for _, q := range recheck[1:] {
				rc = &optimizer.BinaryOp{Op: parser.OpAnd, Left: rc, Right: q}
			}
			rc = qualifyForeignColumns(rc, p, reg)
			*rows = append(*rows, Row{NewStringDatum(indent + "Recheck Cond: " + qualText(rc, reg, qualify))})
		}
		filt := attachedFilter
		if cond != nil {
			if filt == nil {
				filt = cond
			} else {
				// The scan's own quals lead: PG appends a parameterized
				// path's ppi_clauses after the restriction quals.
				filt = &optimizer.BinaryOp{Op: parser.OpAnd, Left: cond, Right: filt}
			}
		}
		if filt != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(filt, reg, qualify))})
		}
	case *optimizer.TidScan:
		if p.CurrentOf != "" {
			*rows = append(*rows, Row{NewStringDatum(indent + "TID Cond: CURRENT OF " + explainIdent(p.CurrentOf))})
		} else {
			cond := qualifyForeignColumns(p.TidQual(), p, reg)
			*rows = append(*rows, Row{NewStringDatum(indent + "TID Cond: " + qualText(cond, reg, qualify))})
		}
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.IndexOnlyScan:
		// S6 min/max rewrite: the IOS's residual `col IS NOT NULL` qual is
		// stored in Cond (it cannot be pushed into the btree probe) and
		// rendered as an Index Cond, matching upstream's build_minmax_path
		// which carries it as an index qual (planagg.c build_minmax_path).
		//
		// The btree bound itself (M0134-0001 S4 class 8: it may now be
		// EXCLUSIVE) renders on the same line, since PG prints one
		// `Index Cond:` holding every index qual.
		var condParts []string
		if bound := formatIndexOnlyCondPrefixed(p, reg, indexCondColumnPrefix(verbose, n, p.Table, p.Alias, reg)); bound != "" {
			condParts = append(condParts, bound)
		}
		if p.Cond != nil {
			condParts = append(condParts, qualText(p.Cond, reg, qualify))
		}
		if len(condParts) > 0 {
			cond := strings.Join(condParts, " AND ")
			if len(condParts) > 1 {
				cond = "(" + cond + ")"
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Index Cond: " + cond)})
		}
		// A residual qual above the IOS (the composite-index trailing-column
		// guard keeps one) is upstream's `show_scan_qual` line and was simply
		// missing here, so a Filter that DOES run went unrendered.
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.Join:
		// M0127-P2.1: render the join's equi-key list, upstream's
		// `Hash Cond:` / `Merge Cond:`. explain.c reaches these through
		// show_upper_qual (T_HashJoin → hashclauses, T_MergeJoin →
		// mergeclauses), which is why `qualify` — the rtable_size > 1
		// rule — is the right prefixing decision here and not the
		// scan-node one.
		//
		// goopg emitted NO condition line for joins at all before this,
		// so a plan's key choice was invisible in EXPLAIN — the very
		// property M0125-0035b's degeneracy bug turned on (a
		// constant-pinned key column produced a PG-identical-looking
		// plan that ran quadratically). The list now shows every pair
		// the planner found, so `Hash Cond: ((a = b) AND (c = d))` is
		// readable against PG's own output for the same query.
		if cond := formatJoinKeyCond(p, reg, qualify); cond != "" {
			label := "Hash Cond: "
			if p.Algo == optimizer.JoinAlgoMerge {
				label = "Merge Cond: "
			}
			*rows = append(*rows, Row{NewStringDatum(indent + label + cond)})
		}
		// M0127-P5.9-o: the join's RESIDUAL qual — upstream's
		// `join.joinqual`, printed as `Join Filter:` immediately after the
		// Cond line and before the node's own `Filter:`
		// (explain.c:ExplainNode, T_NestLoop / T_MergeJoin / T_HashJoin all
		// call show_upper_qual(joinqual, "Join Filter", …) in that slot).
		//
		// Before this, `… ON a.id = b.id AND a.st < b.st` printed its second
		// conjunct NOWHERE: the hash key showed up as `Hash Cond:` and the
		// conjunct the executor re-checks per match was invisible, so a plan
		// could not be read against PG's output for the same query — the
		// same class of blind spot `Hash Cond:` itself closed at P2.1.
		// M0146-0005aj: a parameterized nested loop's residual renders
		// under its inner scan (explain_nli_paramqual.go).
		reg.withJoinRow(p, func() {
			if _, join, applies := renderedParamQual(p); !applies {
				if jf := formatJoinFilter(p, reg, qualify); jf != "" {
					*rows = append(*rows, Row{NewStringDatum(indent + "Join Filter: " + jf)})
				}
			} else if join != nil {
				*rows = append(*rows, Row{NewStringDatum(indent + "Join Filter: " + qualText(join, reg, qualify))})
			}
		})
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + parenUnlessCall(formatAttachedJoinFilter(attachedFilter, reg, qualify)))})
		}
	case *optimizer.NestedLoopIndexJoin:
		// The NLI's residual predicate (conjuncts the index probe does not
		// enforce — hoisted inner filters, OR-factoring residuals,
		// decorrelated-EXISTS residuals like Q4's l_commitdate <
		// l_receiptdate) was previously invisible in EXPLAIN, which hid a
		// mis-resolution during the Q7 alias/residual fix (deferral ledger,
		// csq-S6). Render it as a Filter: line, house style.
		// M0146-0005aj: a residual that is the probe's ppi_clauses renders
		// under the inner scan instead (explain_nli_paramqual.go).
		residual := p.Predicate
		if _, join, applies := renderedParamQual(p); applies {
			residual = join
		}
		if residual != nil {
			reg.withJoinRow(p, func() {
				*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(residual, reg, qualify))})
			})
		}
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.Memoize:
		// Upstream shape: `Cache Key: t.a, t.b` under the Memoize node.
		if len(p.KeyExprs) > 0 {
			parts := make([]string, 0, len(p.KeyExprs))
			// M0146-0042: a cache key is the parameterising loop's OUTER
			// column, and PG deparses it there (show_memoize_info →
			// get_variable on the outer Var): through a kept Subquery Scan
			// it prints the scan's alias, TPC-DS Q44's `v11.item_sk`. The
			// keys index the loop's outer row, the left part of the join's
			// row, so they resolve positionally as the Join Filter does.
			loop := memoizeParentLoop(reg, p)
			for _, ke := range p.KeyExprs {
				if c, ok := ke.(*optimizer.CastExpr); ok && c.IsOperandCast() { // upstream the parameter is below it
					ke = c.Operand
				}
				var txt string
				if loop != nil {
					reg.withJoinRow(loop, func() { txt = formatExprQual(ke, reg, qualify) })
				} else {
					txt = formatExprQual(ke, reg, qualify)
				}
				parts = append(parts, txt)
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Cache Key: " + strings.Join(parts, ", "))})
			mode := "logical"
			if p.Binary {
				mode = "binary"
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Cache Mode: " + mode)})
		}
	case *optimizer.SeqScan:
		// TABLESAMPLE's `Sampling:` line (explain.c show_tablesample,
		// M0134-0175). Upstream prints it BEFORE any Filter, and prints
		// REPEATABLE only when the clause carried one.
		if p.TableSample != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Sampling: " + formatTableSample(p.TableSample, reg, qualify))})
		}
		if p.CurrentOf != "" {
			*rows = append(*rows, Row{NewStringDatum(indent + "TID Cond: CURRENT OF " + explainIdent(p.CurrentOf))})
		}
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.ForeignScan:
		// The wrapper's lines follow the filter's row count: foreignExplainLines.
		for _, e := range p.FdwExprs {
			formatExprQual(e, reg, qualify) // notes its InitPlans
		}
		if attachedFilter != nil {
			if e, ok := foreignGroupingExpr(attachedFilter, p, reg, qualify); ok {
				attachedFilter = e
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.GenerateSeries, *optimizer.GenerateSubscripts, *optimizer.FromUnnest, *optimizer.UserSrfScan, *optimizer.OrdinalityWrap:
		// M0134-0001 P2 S2: the verbose-only `Function Call:` deparse
		// (explain.c T_FunctionScan 2067-2083), emitted before any
		// Filter. Built from a synthetic FuncCall and rendered through
		// the existing FuncCall case so `generate_series(1, 3)` is
		// byte-identical to PG. Not emitted for ProjectSet (no case
		// here).
		if verbose {
			scan := n
			if o, ok := n.(*optimizer.OrdinalityWrap); ok {
				scan = functionWithOrdinality(o)
			}
			if name, args := srfFunctionCallArgs(scan); name != "" {
				fc := &optimizer.FuncCall{Name: name, Args: args}
				*rows = append(*rows, Row{NewStringDatum(indent + "Function Call: " + formatExprQual(fc, reg, qualify))})
			}
		}
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	case *optimizer.Aggregate:
		// The sublinks of the arguments and FILTERs, as for a Project's targets.
		for i := range p.Aggs {
			a := &p.Aggs[i]
			exprs := append([]optimizer.Expr{a.Arg, a.Arg2, a.Filter}, a.ExtraArgs...)
			for _, k := range a.OrderBy {
				exprs = append(exprs, k.Expr)
			}
			for _, e := range exprs {
				formatExprQual(e, reg, qualify)
			}
		}
		// S5 (0134-0001 P2): PG's show_agg_keys prints a `Group Key:` line
		// for ANY grouped aggregate, regardless of strategy — AGG_HASHED
		// included (explain.c:2616-2636); show_hashagg_info emits no key
		// line of its own (explain.c:3716-3830). The grouping-sets path is
		// out of S5 scope (its per-set lines are a separate M0125-0048
		// shape; the suffix on the label carries the set count).
		if p.GroupingSets != nil {
			// show_grouping_set_keys (explain.c): a hashed set prints
			// `Hash Key:`, and the empty set of a MixedAggregate prints
			// `Group Key: ()` after them. Keys reference the input's target
			// list, so a non-Var key prints parenthesized. M0146-0020.
			renderKey := func(gi int) string {
				keyExpr := p.GroupExprs[gi]
				if _, ok := keyExpr.(*optimizer.ColumnRef); ok {
					if chased, hit := resolveKeySource(keyExpr, p.Child, reg); hit {
						keyExpr = chased
					}
				}
				s := formatKeyExprQual(keyExpr, reg, qualify)
				if !printsAsVar(keyExpr) {
					s = forceParen(s)
				}
				return s
			}
			// PG lists the hashed sets in its rollup order
			// (extract_rollup_sets chains, largest set first along each
			// chain). Largest-first, otherwise in written order, reproduces
			// that for ROLLUP, flat GROUPING SETS and a two-column CUBE.
			sets := make([][]int, len(p.GroupingSets))
			copy(sets, p.GroupingSets)
			sort.SliceStable(sets, func(i, j int) bool { return len(sets[i]) > len(sets[j]) })
			// M0146-0020a: a sorted rollup prints `Group Key:` for every set,
			// largest first, its columns in the rollup's sort order, then
			// `Group Key: ()` (show_grouping_set_keys over an AGG_SORTED
			// rollup — TPC-DS Q27).
			// M0146-0020b: with preprocess_grouping_sets' rollups the keys
			// follow them. A sorted strategy prints the first rollup's sets
			// as `Group Key:` lines and each later rollup as its `Sort Key:`
			// with its sets' `Group Key:` lines indented under it
			// (show_grouping_set_keys over agg->chain); the hashed ones list
			// every set in rollup order, each set's columns a prefix of its
			// rollup's order, and the empty sets last as `Group Key: ()`.
			if len(p.Rollups) > 0 {
				prefixKeys := func(order []int, n int) string {
					parts := make([]string, 0, n)
					for _, gi := range order[:n] {
						if gi >= 0 && gi < len(p.GroupExprs) {
							parts = append(parts, renderKey(gi))
						}
					}
					return strings.Join(parts, ", ")
				}
				setLen := func(si int) int {
					if si < 0 || si >= len(p.GroupingSets) {
						return 0
					}
					return len(p.GroupingSets[si])
				}
				if p.Strategy == optimizer.AggStrategySorted {
					// AGG_MIXED: the hashed sets head the chain.
					for _, r := range p.HashedRollups {
						for _, si := range r.Sets {
							if n := setLen(si); n > 0 && n <= len(r.Order) {
								*rows = append(*rows, Row{NewStringDatum(indent + "Hash Key: " + prefixKeys(r.Order, n))})
							}
						}
					}
					for ri, r := range p.Rollups {
						in := indent
						if ri > 0 {
							*rows = append(*rows, Row{NewStringDatum(indent + "Sort Key: " + prefixKeys(r.Order, len(r.Order)))})
							in = indent + "  "
						}
						for _, si := range r.Sets {
							if n := setLen(si); n > 0 && n <= len(r.Order) {
								*rows = append(*rows, Row{NewStringDatum(in + "Group Key: " + prefixKeys(r.Order, n))})
							} else {
								*rows = append(*rows, Row{NewStringDatum(in + "Group Key: ()")})
							}
						}
					}
				} else {
					empty := 0
					for _, r := range p.Rollups {
						for _, si := range r.Sets {
							n := setLen(si)
							if n == 0 || n > len(r.Order) {
								empty++
								continue
							}
							*rows = append(*rows, Row{NewStringDatum(indent + "Hash Key: " + prefixKeys(r.Order, n))})
						}
					}
					for i := 0; i < empty; i++ {
						*rows = append(*rows, Row{NewStringDatum(indent + "Group Key: ()")})
					}
				}
				sets = nil
			} else if order, ok := optimizer.RollupChainOrder(p.GroupingSets); ok && p.Strategy == optimizer.AggStrategySorted {
				for _, set := range sets {
					in := map[int]bool{}
					for _, gi := range set {
						in[gi] = true
					}
					parts := make([]string, 0, len(set))
					for _, gi := range order {
						if in[gi] && gi >= 0 && gi < len(p.GroupExprs) {
							parts = append(parts, renderKey(gi))
						}
					}
					if len(parts) == 0 {
						*rows = append(*rows, Row{NewStringDatum(indent + "Group Key: ()")})
						continue
					}
					*rows = append(*rows, Row{NewStringDatum(indent + "Group Key: " + strings.Join(parts, ", "))})
				}
				sets = nil
			}
			empty := 0
			for _, set := range sets {
				if len(set) == 0 {
					empty++
					continue
				}
				parts := make([]string, 0, len(set))
				for _, gi := range set {
					if gi >= 0 && gi < len(p.GroupExprs) {
						parts = append(parts, renderKey(gi))
					}
				}
				*rows = append(*rows, Row{NewStringDatum(indent + "Hash Key: " + strings.Join(parts, ", "))})
			}
			for i := 0; i < empty; i++ {
				*rows = append(*rows, Row{NewStringDatum(indent + "Group Key: ()")})
			}
		}
		if len(p.GroupExprs) > 0 && p.GroupingSets == nil {
			// GroupKeyOrder (S8 Slice 2c-i, 0134-0001 P2) reorders only this
			// printed line — GroupExprs itself, and every output binding
			// fixed to its written position, is untouched. nil means the
			// written order (every pre-2c-i plan).
			order := p.GroupKeyOrder
			if order == nil && len(p.GroupClause) == len(p.GroupExprs) {
				// M0145-0008d: PG prints the processed group clause
				// (preprocess_groupclause: ORDER BY's prefix first) for every
				// strategy — `GROUP BY h, g ORDER BY g DESC, h` shows
				// `Group Key: g, h` under a HashAggregate too. An index-driven
				// GroupKeyOrder, set by the producer, still wins above.
				order = make([]int, 0, len(p.GroupClause))
				for _, k := range p.GroupClause {
					order = append(order, k.Pos)
				}
			}
			if order == nil {
				order = make([]int, len(p.GroupExprs))
				for i := range order {
					order[i] = i
				}
			}
			// SIBLING PAIR (M0134-0001 S18): see the *optimizer.Sort case
			// above. A GroupAggregate reads its already-sorted input
			// through a child Sort, so it inherits that Sort's OUTER_VAR
			// reference wrap; a HashAggregate sitting directly on a
			// scan/join computes the group key itself and keeps the
			// single (unwrapped) form. docs/design/0134-0001-p2-explain-format.md
			// § S18.
			// M0146-0005cr: the wrap applies whenever the child passes its
			// input's columns through instead of computing them — a Sort, and
			// equally a Gather Merge under a Finalize GroupAggregate (TPC-DS
			// Q62's `(substr(…))`): show_agg_keys deparses the key against the
			// child's targetlist, which there is an OUTER_VAR.
			parts := make([]string, 0, len(order))
			for _, gi := range order {
				// R66 Slice 2: a ColumnRef group key chases past
				// republishing layers to the source PG prints (Q7
				// `supp_nation` → `n1.n_name`); a miss keeps today's
				// text. aggGroupKeyText also renders a Finalize key
				// through its Partial (M0146-0042).
				queued := reg.queued()
				parts = append(parts, aggGroupKeyText(p, gi, reg, qualify))
				reg.passOn(queued, p.Child)
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "Group Key: " + strings.Join(parts, ", "))})
		}
		// PG order (explain.c:2196-2197): Group Key first, then the HAVING
		// qual as `Filter:` (show_upper_qual plan->qual).
		if attachedFilter != nil {
			// R65 Arm A, Filter half: the HAVING qual reads this
			// aggregate's own outputs, so expand computed references
			// (Q11's `sum`) the same way the Sort arm does — without
			// the S18 wrap (a qual is general-expression position, and
			// PG prints the FuncCall bare there).
			filt := expandAggOutputRefsInFilter(attachedFilter, p)
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(filt, reg, qualify))})
		}
	case *optimizer.Values:
		// M0146-0109: a WHERE over a one-row VALUES / FROM-less SELECT is a
		// pseudo-constant qual — PG's Result prints it as `One-Time Filter:`
		// (`select 1 where false` → `One-Time Filter: false`). A multi-row
		// Values Scan prints its scan qual as `Filter:`.
		if attachedFilter != nil {
			if len(p.Rows) <= 1 && !p.IsCatalogScan() {
				otf := formatExprQual(attachedFilter, reg, qualify)
				if !isLiteralOneTimeFilterConst(attachedFilter) {
					otf = wrapParen(otf)
				}
				*rows = append(*rows, Row{NewStringDatum(indent + "One-Time Filter: " + otf)})
			} else {
				*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
			}
		}
	default:
		// Non-scan nodes keep an attached Filter alive — render it
		// here so the predicate is not silently dropped when our
		// planner places a Filter above a non-scan (e.g. an
		// Aggregate). Matches PG's behaviour of rendering Filter on
		// the node it most directly applies to.
		if attachedFilter != nil {
			*rows = append(*rows, Row{NewStringDatum(indent + "Filter: " + qualText(attachedFilter, reg, qualify))})
		}
	}
}

// windowDefText is show_window_def's text: `name AS (PARTITION BY …
// ORDER BY … frame)`.
func windowDefText(w *optimizer.WindowAgg, reg *subPlanReg, qualify bool) string {
	var b strings.Builder
	b.WriteString(pgQuoteIdent(w.Name))
	b.WriteString(" AS (")
	space := false
	if len(w.PartitionBy) > 0 {
		keys := make([]optimizer.SortKey, len(w.PartitionBy))
		for i, e := range w.PartitionBy {
			keys[i] = optimizer.SortKey{Expr: e}
		}
		_, bare := sortKeyParts(w.Child, keys, reg, qualify)
		b.WriteString("PARTITION BY " + strings.Join(bare, ", "))
		space = true
	}
	if len(w.OrderBy) > 0 {
		if space {
			b.WriteByte(' ')
		}
		_, bare := sortKeyParts(w.Child, w.OrderBy, reg, qualify)
		b.WriteString("ORDER BY " + strings.Join(bare, ", "))
		space = true
	}
	if fr := windowFrameText(w, reg, qualify); fr != "" {
		if space {
			b.WriteByte(' ')
		}
		b.WriteString(fr)
	}
	b.WriteByte(')')
	return b.String()
}

// windowRowsFrameFuncs are the window functions whose prosupport answers
// SupportRequestOptimizeWindowClause with ROWS UNBOUNDED PRECEDING
// (windowfuncs.c: row_number, rank, dense_rank, percent_rank, cume_dist,
// ntile).
var windowRowsFrameFuncs = map[string]bool{
	"row_number": true, "rank": true, "dense_rank": true,
	"percent_rank": true, "cume_dist": true, "ntile": true,
}

// windowFrameText is get_window_frame_options for a non-default frame, ""
// for the default one. planner.c's optimize_window_clauses first rewrites
// a window whose every function is in windowRowsFrameFuncs to
// `ROWS UNBOUNDED PRECEDING` (no BETWEEN), whatever frame was written.
func windowFrameText(w *optimizer.WindowAgg, reg *subPlanReg, qualify bool) string {
	allRows := len(w.Funcs) > 0
	for _, f := range w.Funcs {
		if !windowRowsFrameFuncs[strings.ToLower(f.Name)] {
			allRows = false
			break
		}
	}
	if allRows {
		return "ROWS UNBOUNDED PRECEDING"
	}
	fr := w.Frame
	if fr == nil {
		return ""
	}
	var parts []string
	switch fr.Mode {
	case parser.FrameModeRange:
		parts = append(parts, "RANGE")
	case parser.FrameModeGroups:
		parts = append(parts, "GROUPS")
	default:
		parts = append(parts, "ROWS")
	}
	if fr.HasBetween {
		parts = append(parts, "BETWEEN")
	}
	// transformFrameOffset coerces a ROWS / GROUPS offset to int8, so a
	// literal deparses as get_const_expr's `'1'::bigint`. A RANGE offset
	// takes the in_range function's offset type: an integer literal stays
	// int4 unless the ORDER BY key is int8, whose integer_ops in_range
	// support takes only an int8 offset.
	int8Offset := fr.Mode != parser.FrameModeRange
	if !int8Offset && len(w.OrderBy) == 1 {
		if t, ok := optimizer.ExprResultType(w.OrderBy[0].Expr); ok && !t.IsArray && t.Name == "int8" {
			int8Offset = true
		}
	}
	offset := func(off optimizer.Expr) string {
		if ic, ok := off.(*optimizer.IntegerConst); ok && int8Offset {
			return fmt.Sprintf("'%d'::bigint", ic.Value)
		}
		return formatExprQual(off, reg, qualify)
	}
	bound := func(k parser.FrameBoundKind, off optimizer.Expr) string {
		switch k {
		case parser.FrameBoundUnboundedPreceding:
			return "UNBOUNDED PRECEDING"
		case parser.FrameBoundUnboundedFollowing:
			return "UNBOUNDED FOLLOWING"
		case parser.FrameBoundCurrentRow:
			return "CURRENT ROW"
		case parser.FrameBoundOffsetPreceding:
			return offset(off) + " PRECEDING"
		default:
			return offset(off) + " FOLLOWING"
		}
	}
	parts = append(parts, bound(fr.StartKind, fr.StartOffset))
	if fr.HasBetween {
		parts = append(parts, "AND", bound(fr.EndKind, fr.EndOffset))
	}
	switch fr.Exclusion {
	case parser.FrameExcludeCurrentRow:
		parts = append(parts, "EXCLUDE CURRENT ROW")
	case parser.FrameExcludeGroup:
		parts = append(parts, "EXCLUDE GROUP")
	case parser.FrameExcludeTies:
		parts = append(parts, "EXCLUDE TIES")
	}
	return strings.Join(parts, " ")
}

// formatJoinKeyCond renders a hash/merge join's key list the way
// upstream's show_qual does: each pair as its own parenthesised
// equality, and — when there is more than one — the whole list
// re-parenthesised as an explicit AND chain (make_ands_explicit).
// A single pair therefore reads `(a.x = b.x)` and two read
// `((a.x = b.x) AND (a.y = b.y))`, matching PG byte for byte.
//
// Falls back to the single (LeftKey, RightKey) pair when HashKeys is
// empty — a join built outside Plan()'s tail never gets the list, and an
// unrendered condition would be a silent regression against the pre-P2.1
// output for exactly those plans.
func formatJoinKeyCond(p *optimizer.Join, reg *subPlanReg, qualify bool) string {
	if p.Algo != optimizer.JoinAlgoHash && p.Algo != optimizer.JoinAlgoMerge {
		return ""
	}
	pairs := p.HashKeys
	if len(pairs) == 0 {
		if p.LeftKey == nil || p.RightKey == nil {
			return ""
		}
		pairs = []optimizer.JoinKeyPair{{Left: p.LeftKey, Right: p.RightKey}}
	}
	parts := make([]string, 0, len(pairs))
	for _, k := range pairs {
		if k.Left == nil || k.Right == nil {
			continue
		}
		l, r := formatExprQual(k.Left, reg, qualify), formatExprQual(k.Right, reg, qualify)
		// M0146-0042: a key column the name-based rendering leaves BARE is
		// resolved as the residual is, positionally through the child that
		// produced it (resolve_special_varno): a key over a
		// GroupAggregate'd subquery prints its grouped source column,
		// TPC-DS Q65's `store_sales.ss_store_sk = store_sales_1.ss_store_sk`.
		// Only a bare column takes the walk — a name the scopes already
		// qualified stays (TPC-DS Q97's FULL join keys print right by name,
		// and the positional walk misreads that join's merged columns).
		bareKey := func(e optimizer.Expr, txt string) string {
			if !qualify {
				return txt
			}
			out := txt
			reg.withJoinRow(p, func() { out = formatExprQual(e, reg, qualify) })
			return out
		}
		l, r = bareKey(k.Left, l), bareKey(k.Right, r)
		if p.Left != nil {
			if text, ok := reg.unnamedKeyText(k.Left, p.Left, l, qualify); ok {
				l = text
			}
			if c, ok := k.Right.(*optimizer.ColumnRef); ok && c.Index >= len(p.Left.Output()) {
				key := *c
				key.Index -= len(p.Left.Output())
				if text, ok := reg.unnamedKeyText(&key, p.Right, r, qualify); ok {
					r = text
				}
			}
		}
		// M0146-0005h: a key read from a set-operation input deparses
		// through the set operation's first branch, as PG's does.
		if qualify && p.Left != nil {
			leftWidth := len(p.Left.Output())
			if cr, ok := k.Left.(*optimizer.ColumnRef); ok && cr.Index < leftWidth {
				if s := reg.names().setOpResolvedColumn(p.Left, cr.Index); s != "" {
					l = s
				}
			}
			if cr, ok := k.Right.(*optimizer.ColumnRef); ok && cr.Index >= leftWidth {
				if s := reg.names().setOpResolvedColumn(p.Right, cr.Index-leftWidth); s != "" {
					r = s
				}
			}
		}
		// M0146-0042: the key is an equality like any other qual, so a
		// varchar side shows the RelabelType to text make_op gave it
		// (`((v1.s_store_name)::text = (v2.s_store_name)::text)`, TPC-DS
		// Q47/Q57's Merge Cond) — formatConvertedOperands' rule.
		lk, rk := stringTypeName(k.Left), stringTypeName(k.Right)
		if lk != "" && rk != "" && lk != "bpchar" && rk != "bpchar" && !(lk == "text" && rk == "text") {
			if lk == "varchar" {
				l = "(" + l + ")::text"
			}
			if rk == "varchar" {
				r = "(" + r + ")::text"
			}
		}
		if p.Algo == optimizer.JoinAlgoMerge {
			l, r = sortedKeyText(k.Left, p.Left, l), sortedKeyText(k.Right, p.Right, r)
		}
		parts = append(parts, "("+l+" = "+r+")")
	}
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, " AND ") + ")"
}

// sortedKeyText puts parentheses around a key that the Sort below a merge join has
// computed, as get_special_variable does.
func sortedKeyText(key optimizer.Expr, input optimizer.Node, text string) string {
	if m, ok := input.(*optimizer.Materialize); ok {
		input = m.Child
	}
	switch key.(type) {
	case *optimizer.ColumnRef, *optimizer.OuterColumnRef:
		return text
	}
	switch input.(type) {
	case *optimizer.Sort, *optimizer.IncrementalSort:
		if !isConstExpr(key) {
			return "(" + text + ")"
		}
	}
	return text
}

// formatJoinFilter renders the conjuncts of a join's Predicate that the
// Cond line above it does NOT already account for — upstream's
// `join.joinqual`, which `create_hashjoin_plan` builds as
// `list_difference(joinclauses, hashclauses)` (createplan.c) and
// `ExplainNode` prints as `Join Filter:`.
//
// The split is asked of the planner rather than recomputed here, and from the
// SAME method the executor uses to decide what it re-checks per match
// (`ExecHashKeyPlan` / `ExecMergeKeyPlan`, join_exec_keys.go). That is the
// point: a residual EXPLAIN derived independently could disagree with the one
// the executor evaluates, which is precisely the invisibility this line
// exists to remove. Every conjunct therefore prints exactly once — as part of
// the Cond line if a key enforces it, as Join Filter otherwise.
//
// Nested loop has no key list, so its whole Predicate is the residual; that
// matches upstream, where a NestLoop's joinqual is the full set of join
// clauses the inner index scan did not consume.
func formatJoinFilter(p *optimizer.Join, reg *subPlanReg, qualify bool) string {
	if p == nil || p.Predicate == nil {
		return ""
	}
	residual := p.Predicate
	switch p.Algo {
	case optimizer.JoinAlgoHash:
		residual = p.ExecHashKeyPlan().Residual
	case optimizer.JoinAlgoMerge:
		residual = p.ExecMergeKeyPlan().Residual
	}
	if residual == nil {
		return ""
	}
	// M0146-0129: a lone constant prints bare — show_qual deparses the
	// qual as written and ruleutils never parenthesizes a Const
	// (`Join Filter: false` over a dummy nullable side).
	if _, null := residual.(*optimizer.NullConst); null {
		return "NULL::boolean"
	}
	if isLiteralOneTimeFilterConst(residual) {
		return formatExprQual(residual, reg, qualify)
	}
	defer reg.nameComputed(residual, p.Left, p.Right, qualify)()
	return qualText(residual, reg, qualify)
}

// formatIndexCond renders the equality / range condition of an
// IndexScan node as a PG-style `(col = key)` (or range) expression.
// Empty when the scan has no bound (full-range probe).
func formatIndexCond(p *optimizer.IndexScan, reg *subPlanReg) string {
	return formatIndexCondPrefixed(p, reg, "")
}

// formatIndexCondPrefixed is formatIndexCond with each index-column name
// prefixed — `<refname>.` under EXPLAIN VERBOSE, where show_scan_qual
// deparses the index quals with useprefix (M0148-0001e1:
// `Index Cond: (btg.y < 0)`).
func formatIndexCondPrefixed(p *optimizer.IndexScan, reg *subPlanReg, prefix string) string {
	if p == nil || p.Index == nil {
		return ""
	}
	// B-14 (P2-09a): ScalarArrayOp probe — PG renders
	// `Index Cond: (col = ANY (...))`, and so does this. M0148-0001c3a4 (b):
	// behind an equality prefix (RangePrefix) the array binds
	// Columns[len(RangePrefix)], printed after the prefix's equalities
	// (`((thousand = 42) AND (tenthous = ANY (…)))`).
	if len(p.SAOPKeys) > 0 && len(p.RangePrefix) < len(p.Index.Columns) {
		clauses := saopCondParts(p, reg, prefix)
		if len(clauses) == 1 {
			return wrapParen(clauses[0])
		}
		// Each clause carries its own parens inside the AND list
		// (make_ands_explicit).
		return "((" + strings.Join(clauses, ") AND (") + "))"
	}
	// M0145-0029 slice 2b: an equality prefix followed by bounds on the next
	// column — PG's `Index Cond: ((a = 7) AND (b > 90))`, rendered in goopg's
	// multi-clause style.
	if np := len(p.RangePrefix); np > 0 && np < len(p.Index.Columns) {
		return formatPrefixRangeIndexCond(p.Table, p.Index, p.RangePrefix, p.LeadingNullTest, p.NullTestAfterBounds, p.ExtraNullTests,
			p.LowKey, p.HighKey, p.LowOp, p.HighOp, reg, prefix, p.IndexCondOrder)
	}
	// M0146-0005v: a skip probe binds Columns[SkipPrefix+i] — PG prints
	// only the bound quals (`Index Cond: (inv_item_sk = ...)`); the
	// procedurally generated skip array never appears in Index Cond.
	// Rendering it through the shared body would mislabel slot i with
	// column i's name.
	// M0148-0001c3a4 (j): a skip scan's range on a later column prints
	// only the bounds, under that column.
	if s := p.SkipPrefix; s > 0 && len(p.Keys) == 0 && s < len(p.Index.Columns) && (p.LowKey != nil || p.HighKey != nil) {
		return indexCondAndText(rangeColumnCondParts(p.Table, p.Index, s, indexColumnShown(reg, p.Index, s, prefix), p.IndexCondOrder,
			p.LowKey, p.HighKey, p.LowOp, p.HighOp, optimizer.IndexNullTestNone, false, nil, reg))
	}
	if s := p.SkipPrefix; s > 0 && len(p.Keys) > 0 && s+len(p.Keys) <= len(p.Index.Columns) {
		parts := make([]string, len(p.Keys))
		for i, k := range p.Keys {
			parts[i] = indexCondClause(indexColumnShown(reg, p.Index, s+i, prefix), "=", k, reg, indexKeyColumnType(reg, p.Table, p.Index, s+i))
		}
		return indexCondAndText(parts)
	}
	// M0148-0001c3a: a NullTest index qual on the leading column, alone or
	// beside its range bounds, in restriction-list order —
	// `Index Cond: ((x IS NOT NULL) AND (x < 5))`.
	if p.LeadingNullTest != optimizer.IndexNullTestNone && len(p.Index.Columns) > 0 {
		nt := formatNullTestIndexCond(p.Table, p.Index, p.LeadingNullTest, p.NullTestAfterBounds, p.ExtraNullTests, p.LowKey, p.HighKey, p.LowOp, p.HighOp, reg, prefix, p.IndexCondOrder)
		return withTrailingSAOPCond(nt, nullTestCondParts(p.ExtraNullTests, p.LowKey, p.HighKey), p.Table, p.Index, p.TrailingSAOP, reg, prefix)
	}
	if p.RowCompare != nil && len(p.Keys) == 0 && p.Key == nil {
		return rangeCondWithRowCompare(p.Table, p.Index, p.LowKey, p.HighKey, p.LowOp, p.HighOp, p.RowCompare, p.RowCompareLow, reg, prefix, p.IndexCondOrder)
	}
	rng, nRange := rangeCondWithExtraBounds(p.Table, p.Index, p.Keys, p.Key, p.LowKey, p.HighKey, p.LowOp, p.HighOp, p.ExtraBounds, reg, prefix, p.IndexCondOrder)
	return withTrailingSAOPCond(rng, nRange, p.Table, p.Index, p.TrailingSAOP, reg, prefix)
}

// saopCondParts are the clauses of the Index Cond of a scan with SAOPKeys, by the
// column of the index.
func saopCondParts(p *optimizer.IndexScan, reg *subPlanReg, prefix string) []string {
	np := len(p.RangePrefix)
	var clauses []string
	for i, k := range p.RangePrefix {
		clauses = append(clauses, indexCondClause(indexColumnShown(reg, p.Index, i, prefix), "=", k, reg, indexKeyColumnType(reg, p.Table, p.Index, i)))
	}
	parts := make([]string, 0, len(p.SAOPKeys))
	for _, k := range p.SAOPKeys {
		parts = append(parts, formatIndexCondKey(k, reg))
	}
	arrCol := indexColumnShown(reg, p.Index, np, prefix)
	anyOp := saopOpText(p.SAOPOp)
	list := strings.Join(parts, ", ")
	if !optimizer.SAOPArrayKey(p.SAOPKeys) {
		list = "ARRAY[" + list + "]"
	}
	cond := arrCol + " " + anyOp + " ANY (" + list + ")"
	// M0146-0005ch: the same folded array Const the Filter-side
	// formatInExprPG prints (sibling renderers of one SAOP).
	if t := indexKeyColumnType(reg, p.Table, p.Index, np); t != nil {
		if cast, lit, ok := inListArrayConst(*t, p.SAOPKeys); ok {
			col := arrCol
			if cast != "" {
				col = "(" + col + ")::" + cast
			}
			cond = col + " " + anyOp + " ANY (" + lit + ")"
		}
	}
	// M0148-0001c3a4 (i): the column quals merged into the array, in
	// restriction order around it.
	colQual := func(q optimizer.SAOPColQual) string {
		if q.ArrayText != "" {
			// M0148-0001c3a6 (i): a cross-type literal prints as its
			// own Const — `(unique1 = ANY ('{33,44}'::bigint[]))`.
			return arrCol + " = ANY (" + q.ArrayText + ")"
		}
		if q.Array != nil {
			keys := make([]string, 0, len(q.Array))
			for _, k := range q.Array {
				keys = append(keys, formatIndexCondKey(k, reg))
			}
			text := arrCol + " = ANY (" + strings.Join(keys, ", ") + ")"
			if t := indexKeyColumnType(reg, p.Table, p.Index, np); t != nil {
				if cast, lit, ok := inListArrayConst(*t, q.Array); ok {
					c := arrCol
					if cast != "" {
						c = "(" + c + ")::" + cast
					}
					text = c + " = ANY (" + lit + ")"
				}
			}
			return text
		}
		return indexCondClause(arrCol, saopOpText(q.Op), q.Key, reg, indexKeyColumnType(reg, p.Table, p.Index, np))
	}
	for _, q := range p.SAOPColQuals {
		if q.BeforeArray {
			clauses = append(clauses, colQual(q))
		}
	}
	clauses = append(clauses, cond)
	for _, q := range p.SAOPColQuals {
		if !q.BeforeArray {
			clauses = append(clauses, colQual(q))
		}
	}
	for _, t := range p.SAOPTail {
		if np++; np >= len(p.Index.Columns) {
			break
		}
		if !t.Array {
			clauses = append(clauses, indexCondClause(indexColumnShown(reg, p.Index, np, prefix), "=", t.Keys[0], reg, indexKeyColumnType(reg, p.Table, p.Index, np)))
			continue
		}
		shifted := *p.Index
		shiftIndexKeys(&shifted, np)
		clauses = append(clauses, saopCondParts(&optimizer.IndexScan{Table: p.Table, Index: &shifted, SAOPKeys: t.Keys, SAOPColQuals: t.ColQuals}, reg, prefix)...)
	}
	// M0145-0029: bounds on the column after these (PG
	// `Index Cond: ((a = ANY (...)) AND (b > 1))`).
	if (p.LowKey != nil || p.HighKey != nil) && len(p.Index.Columns) > np+1 {
		col := indexColumnShown(reg, p.Index, np+1, prefix)
		if p.LowKey != nil {
			op := ">="
			if p.LowOp == parser.OpGt {
				op = ">"
			}
			clauses = append(clauses, indexCondClause(col, op, p.LowKey, reg, indexKeyColumnType(reg, p.Table, p.Index, np+1)))
		}
		if p.HighKey != nil {
			op := "<="
			if p.HighOp == parser.OpLt {
				op = "<"
			}
			clauses = append(clauses, indexCondClause(col, op, p.HighKey, reg, indexKeyColumnType(reg, p.Table, p.Index, np+1)))
		}
	}
	return clauses
}

// formatIndexOnlyCond is formatIndexCond for an IndexOnlyScan. The two nodes
// carry the same probe fields (an IOS is a promoted IndexScan), and the
// promotion now copies LowOp/HighOp too (M0134-0001 S4 class 8), so the bound
// must render with the same strictness the executor scans with — a `>` bound
// printed as `>=` would misdescribe the plan.
func formatIndexOnlyCond(p *optimizer.IndexOnlyScan, reg *subPlanReg) string {
	return formatIndexOnlyCondPrefixed(p, reg, "")
}

// formatIndexOnlyCondPrefixed — see formatIndexCondPrefixed. An index-only
// scan's quals read the index tuple, whose key attributes carry the operator
// class's input type (a varchar key column is a text attribute of
// varchar's text_ops index), so PG prints the key column bare where an
// Index Scan prints the binary-compatible relabel: `(v = 'v42'::text)`
// against `((v)::text = 'v42'::text)` (M0148-0001c3a5 (a), the parted_minmax
// witness). indexOnlyCondDropRelabel removes the relabel the shared
// renderer adds.
func formatIndexOnlyCondPrefixed(p *optimizer.IndexOnlyScan, reg *subPlanReg, prefix string) string {
	if p == nil || p.Index == nil {
		return ""
	}
	return indexOnlyCondDropRelabel(formatIndexOnlyCondRelabeled(p, reg, prefix), p.Index, reg, prefix)
}

// indexOnlyCondDropRelabel rewrites `(<col>)::<type> ` to `<col> ` for each
// key column of idx in an Index Cond text.
func indexOnlyCondDropRelabel(cond string, idx *catalog.Index, reg *subPlanReg, prefix string) string {
	if !strings.Contains(cond, ")::") {
		return cond
	}
	for i, c := range idx.Columns {
		if c == "" {
			continue
		}
		col := indexColumnShown(reg, idx, i, prefix) // the renderer's own spelling (indexCondClause)
		open := "(" + col + ")::"
		for {
			at := strings.Index(cond, open)
			if at < 0 {
				break
			}
			rest := cond[at+len(open):]
			j := strings.IndexByte(rest, ' ')
			if j < 0 {
				break
			}
			cond = cond[:at] + col + rest[j:]
		}
	}
	return cond
}

// formatIndexOnlyCondRelabeled is the shared renderer's text for an
// IndexOnlyScan, relabels included.
func formatIndexOnlyCondRelabeled(p *optimizer.IndexOnlyScan, reg *subPlanReg, prefix string) string {
	// M0148-0001c3a4 (h): the index-only ScalarArrayOp probe renders exactly
	// as the index scan's (one renderer for the one probe shape).
	if len(p.SAOPKeys) > 0 {
		return formatIndexCondPrefixed(&optimizer.IndexScan{Table: p.Table, Index: p.Index, RangePrefix: p.Keys, SAOPKeys: p.SAOPKeys, SAOPOp: p.SAOPOp,
			SAOPColQuals: p.SAOPColQuals, SAOPTail: p.SAOPTail, LowKey: p.LowKey, HighKey: p.HighKey, LowOp: p.LowOp, HighOp: p.HighOp}, reg, prefix)
	}
	// M0148-0001c3a4 (j): a skip scan's range on a later column prints
	// only the bounds, under that column (`Index Cond: (tenthous < 2)`).
	if s := p.SkipPrefix; s > 0 && len(p.Keys) == 0 && s < len(p.Index.Columns) && (p.LowKey != nil || p.HighKey != nil) {
		return indexCondAndText(rangeColumnCondParts(p.Table, p.Index, s, indexColumnShown(reg, p.Index, s, prefix), p.IndexCondOrder,
			p.LowKey, p.HighKey, p.LowOp, p.HighOp, optimizer.IndexNullTestNone, false, nil, reg))
	}
	// M0146-0005bt: the index-only skip probe, rendered as the index scan's
	// (formatIndexCond) — only the bound quals, each under its own column.
	if s := p.SkipPrefix; s > 0 && len(p.Keys) > 0 && s+len(p.Keys) <= len(p.Index.Columns) {
		parts := make([]string, len(p.Keys))
		for i, k := range p.Keys {
			parts[i] = indexCondClause(indexColumnShown(reg, p.Index, s+i, prefix), "=", k, reg, indexKeyColumnType(reg, p.Table, p.Index, s+i))
		}
		return indexCondAndText(parts)
	}
	if np := len(p.Keys); np > 0 && np < len(p.Index.Columns) && (p.LowKey != nil || p.HighKey != nil || p.LeadingNullTest != optimizer.IndexNullTestNone) {
		return formatPrefixRangeIndexCond(p.Table, p.Index, p.Keys, p.LeadingNullTest, p.NullTestAfterBounds, p.ExtraNullTests,
			p.LowKey, p.HighKey, p.LowOp, p.HighOp, reg, prefix, p.IndexCondOrder)
	}
	if p.LeadingNullTest != optimizer.IndexNullTestNone {
		nt := formatNullTestIndexCond(p.Table, p.Index, p.LeadingNullTest, p.NullTestAfterBounds, p.ExtraNullTests, p.LowKey, p.HighKey, p.LowOp, p.HighOp, reg, prefix, p.IndexCondOrder)
		return withTrailingSAOPCond(nt, nullTestCondParts(p.ExtraNullTests, p.LowKey, p.HighKey), p.Table, p.Index, p.TrailingSAOP, reg, prefix)
	}
	if p.RowCompare != nil && len(p.Keys) == 0 && p.Key == nil {
		return rangeCondWithRowCompare(p.Table, p.Index, p.LowKey, p.HighKey, p.LowOp, p.HighOp, p.RowCompare, p.RowCompareLow, reg, prefix, p.IndexCondOrder)
	}
	rng, nRange := rangeCondWithExtraBounds(p.Table, p.Index, p.Keys, p.Key, p.LowKey, p.HighKey, p.LowOp, p.HighOp, p.ExtraBounds, reg, prefix, p.IndexCondOrder)
	return withTrailingSAOPCond(rng, nRange, p.Table, p.Index, p.TrailingSAOP, reg, prefix)
}

// withTrailingSAOPCond appends a scan's TrailingSAOP to its leading-range
// Index Cond text (M0148-0001c3a4 (i)) — PG's `((thousand < 2) AND
// (tenthous = ANY ('{1001,3000}'::integer[])))`. The array renders as the
// index scan's own ScalarArrayOp, over the index shifted to its column, and
// the two texts splice into one AND. Shared by IndexScan and IndexOnlyScan.
func withTrailingSAOPCond(rng string, nRange int, tbl *catalog.Table, idx *catalog.Index, ts *optimizer.TrailingSAOP,
	reg *subPlanReg, prefix string) string {
	if ts == nil || len(idx.Columns) < 2 || rng == "" {
		return rng
	}
	var arr string
	nArr := 1 + len(ts.ColQuals)
	if len(ts.Elems) == 0 {
		// M0148-0001c3a5 (a): plain comparisons on the column, no array —
		// `((a IS NOT NULL) AND (b = 5))`.
		parts := make([]string, 0, len(ts.ColQuals))
		for _, q := range ts.ColQuals {
			parts = append(parts, indexCondClause(indexColumnShown(reg, idx, 1, prefix), saopOpText(q.Op), q.Key, reg, indexKeyColumnType(reg, tbl, idx, 1)))
		}
		arr, nArr = indexCondAndText(parts), len(parts)
	} else {
		shifted := *idx
		shiftIndexKeys(&shifted, 1)
		arr = formatIndexCondPrefixed(&optimizer.IndexScan{Table: tbl, Index: &shifted, SAOPKeys: ts.Elems,
			SAOPColQuals: ts.ColQuals}, reg, prefix)
	}
	return "(" + indexCondInner(rng, nRange) + " AND " + indexCondInner(arr, nArr) + ")"
}

// boundCount is how many of a range's two bounds are set.
func boundCount(lowKey, highKey optimizer.Expr) int {
	n := 0
	if lowKey != nil {
		n++
	}
	if highKey != nil {
		n++
	}
	return n
}

// nullTestCondParts is how many clauses formatNullTestIndexCond prints: the
// leading NullTest, its extra NullTests and the column's bounds.
func nullTestCondParts(extras []optimizer.ExtraIndexNullTest, lowKey, highKey optimizer.Expr) int {
	return 1 + len(extras) + boundCount(lowKey, highKey)
}

// indexCondInner strips indexCondAndText's outer wrapping from a text of n
// parts, leaving `(a)` or `(a) AND (b)` for splicing into a longer AND.
func indexCondInner(text string, n int) string {
	if n > 1 && len(text) >= 2 {
		return text[1 : len(text)-1]
	}
	return text
}

// indexCondClause renders one index clause `col op key`. A literal key is
// printed as the Const PG's operator lookup makes of it (formatIndexCondKeyTyped);
// when that operator belongs to another type — varchar's comparisons are
// text's (texteq, via a binary-compatible RelabelType) — the column side
// carries the relabel too: `((v)::text = 'v42'::text)` (M0148-0001c3a2).
// A non-literal key keeps the plain rendering, its own type unknown here.
func indexCondClause(col, op string, k optimizer.Expr, reg *subPlanReg, t *catalog.Type) string {
	// M0148-0001c3a6 (i): a cross-type integer Const keeps its own type
	// (`(tenthous = '3'::bigint)`), as in a Filter.
	if t != nil && !t.IsArray {
		if _, r, ok := formatCrossIntLiteralOperands(&optimizer.BinaryOp{Op: parser.OpEq,
			Left: &optimizer.ColumnRef{Name: col, Type: *t}, Right: k}, reg, false); ok {
			return col + " " + op + " " + r
		}
	}
	if t != nil && !t.IsArray {
		if lit, ok := coercibleLiteral(k); ok {
			if otherCast, text, ok := coerceLiteralText(lit, *t); ok && otherCast != "" {
				return "(" + col + ")::" + otherCast + " " + op + " " + text
			}
		}
	}
	return col + " " + op + " " + formatIndexCondKeyTyped(k, reg, t)
}

// formatPrefixRangeIndexCond renders an equality prefix followed by bounds
// (and a NullTest) on the next column — PG's `Index Cond: ((a = 7) AND
// (b > 90))`. IndexScan's RangePrefix probe and BitmapIndexScan's Keys plus
// bounds (M0148-0001c3a2) share it, so the two print one text.
func formatPrefixRangeIndexCond(tbl *catalog.Table, index *catalog.Index, prefixKeys []optimizer.Expr,
	nullTest optimizer.IndexNullTest, nullTestAfterBounds bool, extras []optimizer.ExtraIndexNullTest, lowKey, highKey optimizer.Expr,
	lowOp, highOp parser.OpCode, reg *subPlanReg, prefix string, order []optimizer.IndexCondItem) string {
	np := len(prefixKeys)
	parts := make([]string, 0, np+2)
	for i, k := range prefixKeys {
		parts = append(parts, indexCondClause(indexColumnShown(reg, index, i, prefix), "=", k, reg, indexKeyColumnType(reg, tbl, index, i)))
	}
	// M0148-0001c3a slice 3 / c3a2: the range column's bounds and NullTests.
	parts = append(parts, rangeColumnCondParts(tbl, index, np, indexColumnShown(reg, index, np, prefix), order,
		lowKey, highKey, lowOp, highOp, nullTest, nullTestAfterBounds, extras, reg)...)
	return indexCondAndText(parts)
}

// formatBitmapSAOPIndexCond renders a BitmapIndexScan's ScalarArrayOp index
// qual behind its equality Keys (M0148-0001c3a2) —
// `((thousand = 42) AND (tenthous = ANY ('{1,3,42}'::integer[])))` — with
// the folded array Const formatIndexCondPrefixed prints for IndexScan's.
func formatBitmapSAOPIndexCond(p *optimizer.BitmapIndexScan, reg *subPlanReg, prefix string) string {
	return formatIndexCondPrefixed(&optimizer.IndexScan{Table: p.Table, Index: p.Index, RangePrefix: p.Keys, SAOPKeys: p.SAOPKeys, SAOPOp: p.SAOPOp,
		SAOPColQuals: p.SAOPColQuals, SAOPTail: p.SAOPTail, LowKey: p.LowKey, HighKey: p.HighKey, LowOp: p.LowOp, HighOp: p.HighOp}, reg, prefix)
}

// saopOpText is a ScalarArrayOp index qual's operator: `=` for the equality
// array, or the inequality an OR of one comparison became
// (M0148-0001c3a4 (a), `thousand < ANY (…)`).
func saopOpText(op parser.OpCode) string {
	switch op {
	case parser.OpLt:
		return "<"
	case parser.OpLe:
		return "<="
	case parser.OpGt:
		return ">"
	case parser.OpGe:
		return ">="
	}
	return "="
}

// formatBitmapNullTestIndexCond renders a BitmapIndexScan's NullTest index
// qual (M0148-0001c3a1): behind its equality Keys —
// `((a = 3) AND (b IS NULL))` — or on the leading column beside its bounds.
func formatBitmapNullTestIndexCond(p *optimizer.BitmapIndexScan, reg *subPlanReg, prefix string) string {
	if len(p.Keys) == 0 {
		return formatNullTestIndexCond(p.Table, p.Index, p.LeadingNullTest, p.NullTestAfterBounds, p.ExtraNullTests, p.LowKey, p.HighKey, p.LowOp, p.HighOp, reg, prefix, p.IndexCondOrder)
	}
	np := len(p.Keys)
	if np >= len(p.Index.Columns) {
		return ""
	}
	parts := make([]string, 0, np+1)
	for i, k := range p.Keys {
		parts = append(parts, indexCondClause(indexColumnShown(reg, p.Index, i, prefix), "=", k, reg, indexKeyColumnType(reg, p.Table, p.Index, i)))
	}
	before, after := nullTestIndexCondTexts(indexColumnShown(reg, p.Index, np, prefix), p.LeadingNullTest, p.NullTestAfterBounds, p.ExtraNullTests)
	return indexCondAndText(append(append(parts, before...), after...))
}

// formatNullTestIndexCond renders a leading-column NullTest index qual
// with its range bounds (IndexScan and IndexOnlyScan share it, M0148-0001c3a).
func formatNullTestIndexCond(tbl *catalog.Table, index *catalog.Index, nullTest optimizer.IndexNullTest, afterBounds bool,
	extras []optimizer.ExtraIndexNullTest, lowKey, highKey optimizer.Expr, lowOp, highOp parser.OpCode, reg *subPlanReg, prefix string,
	order []optimizer.IndexCondItem) string {
	if index == nil || len(index.Columns) == 0 {
		return ""
	}
	return indexCondAndText(rangeColumnCondParts(tbl, index, 0, indexColumnShown(reg, index, 0, prefix), order,
		lowKey, highKey, lowOp, highOp, nullTest, afterBounds, extras, reg))
}

// rangeColumnCondParts renders one scan's clauses on its range column — the
// bounds and the NullTests — in IndexCondOrder, the restriction-list order PG
// prints them in (`((a < 50) AND (a IS NOT NULL) AND (a > 10))`,
// M0148-0001c3a2); with no recorded order, the NullTests before the bounds,
// the lower bound, the upper bound, then the NullTests after.
func rangeColumnCondParts(tbl *catalog.Table, index *catalog.Index, colPos int, col string, order []optimizer.IndexCondItem,
	lowKey, highKey optimizer.Expr, lowOp, highOp parser.OpCode,
	lead optimizer.IndexNullTest, leadAfter bool, extras []optimizer.ExtraIndexNullTest, reg *subPlanReg) []string {
	low, high := "", ""
	if lowKey != nil {
		op := ">="
		if lowOp == parser.OpGt {
			op = ">"
		}
		op = patternOperator(index, colPos, op)
		low = indexCondClause(col, op, lowKey, reg, indexKeyColumnType(reg, tbl, index, colPos))
	}
	if highKey != nil {
		op := "<="
		if highOp == parser.OpLt {
			op = "<"
		}
		op = patternOperator(index, colPos, op)
		high = indexCondClause(col, op, highKey, reg, indexKeyColumnType(reg, tbl, index, colPos))
	}
	if len(order) == 0 {
		before, after := nullTestIndexCondTexts(col, lead, leadAfter, extras)
		parts := append([]string(nil), before...)
		if low != "" {
			parts = append(parts, low)
		}
		if high != "" {
			parts = append(parts, high)
		}
		return append(parts, after...)
	}
	var nts []string
	if lead != optimizer.IndexNullTestNone {
		all, _ := nullTestIndexCondTexts(col, lead, false, nil)
		nts = append(nts, all...)
		for _, x := range extras {
			t, _ := nullTestIndexCondTexts(col, x.Kind, false, nil)
			nts = append(nts, t...)
		}
	}
	var parts []string
	ni := 0
	for _, it := range order {
		switch it {
		case optimizer.IndexCondLow:
			if low != "" {
				parts = append(parts, low)
			}
		case optimizer.IndexCondHigh:
			if high != "" {
				parts = append(parts, high)
			}
		case optimizer.IndexCondNullTest:
			if ni < len(nts) {
				parts = append(parts, nts[ni])
				ni++
			}
		}
	}
	return parts
}

// patternOperator is the operator as the class of the index column has it.
func patternOperator(index *catalog.Index, col int, op string) string {
	if col < len(index.ColOpClasses) && strings.HasSuffix(index.ColOpClasses[col], "_pattern_ops") {
		return "~" + op + "~"
	}
	return op
}

// nullTestIndexCondTexts renders a column's NullTest index quals — the
// leading one and its ExtraNullTests (M0148-0001c3a2), in restriction-list
// order — split into those printed before the column's bounds and those
// after, as PG prints every NullTest clause of the column.
func nullTestIndexCondTexts(col string, lead optimizer.IndexNullTest, leadAfter bool, extras []optimizer.ExtraIndexNullTest) (before, after []string) {
	text := func(k optimizer.IndexNullTest) string {
		if k == optimizer.IndexNullTestIsNotNull {
			return col + " IS NOT NULL"
		}
		return col + " IS NULL"
	}
	if lead == optimizer.IndexNullTestNone {
		return nil, nil
	}
	if leadAfter {
		after = append(after, text(lead))
	} else {
		before = append(before, text(lead))
	}
	for _, x := range extras {
		if x.AfterBounds {
			after = append(after, text(x.Kind))
		} else {
			before = append(before, text(x.Kind))
		}
	}
	return before, after
}

// indexCondColumnPrefix is the `<refname>.` an index qual's column side
// takes under EXPLAIN VERBOSE (show_scan_qual's useprefix = es->verbose),
// the same refname the node label prints; "" otherwise.
func indexCondColumnPrefix(verbose bool, n optimizer.Node, tbl *catalog.Table, alias string, reg *subPlanReg) string {
	if !verbose {
		return ""
	}
	if dname := reg.names().disambiguatedName(n); dname != "" {
		return explainIdent(dname) + "."
	}
	if alias != "" {
		return explainIdent(alias) + "."
	}
	if tbl != nil {
		return pgQuoteIdent(tbl.Name) + "."
	}
	return ""
}

// shiftIndexKeys drops the first n key columns of a copy of an index.
func shiftIndexKeys(idx *catalog.Index, n int) {
	idx.Columns = idx.Columns[n:]
	if len(idx.ColExprs) > 0 {
		idx.ColExprs = idx.ColExprs[min(n, len(idx.ColExprs)):]
	}
}

func (reg *subPlanReg) inMemory() *catalog.InMemory {
	if reg == nil {
		return nil
	}
	return catalog.BaseInMemory(reg.catalog)
}

// indexKeyColumnType is the catalog type of idx's key column pos on tbl, or
// nil when it cannot be resolved.
func indexKeyColumnType(reg *subPlanReg, tbl *catalog.Table, idx *catalog.Index, pos int) *catalog.Type {
	if tbl == nil || idx == nil || pos < 0 || pos >= len(idx.Columns) {
		return nil
	}
	if col, _, ok := pgIndexExprKey(reg.inMemory(), idx, pos); ok {
		return &col.Type
	}
	for i := range tbl.Columns {
		if tbl.Columns[i].Name == idx.Columns[pos] {
			return &tbl.Columns[i].Type
		}
	}
	return nil
}

// formatIndexCondKeyTyped is formatIndexCondKey for a key bound to a column
// of type t: a literal key prints as the Const parse analysis coerced it to
// (get_const_expr — `(stringu1 = 'TVAAAA'::name)`, `(f1 >= 'foo'::bpchar)`,
// `(e = '5'::numeric)`), the label coerceLiteralText gives the Filter path.
// A coercion that would cast the column side instead (varchar compares as
// text) keeps the bare literal: the index operand is the index column
// itself. M0148-0001c3a1.
func formatIndexCondKeyTyped(e optimizer.Expr, reg *subPlanReg, t *catalog.Type) string {
	if t != nil && !t.IsArray {
		if lit, ok := coercibleLiteral(e); ok {
			if otherCast, text, ok := coerceLiteralText(lit, *t); ok && otherCast == "" {
				return text
			}
		}
	}
	return formatIndexCondKey(e, reg)
}

// formatIndexCondKey renders the key side of one Index Cond bound. The
// index-column side always prints bare (PG prints the catalog column name),
// but the KEY side is qualified when the query names more than one relation:
// PG's show_scan_qual names an outer Var with its relation, printing
// `(c_nationkey = c1.c_nationkey)` for a self-join probe. P0-04: without
// this, that probe renders `(c_nationkey = c_nationkey)` — a
// self-comparison that reads as unsatisfiable, the same defect class
// M0125-0039 removed from Filter lines. A single-relation scan stays bare
// (reg.names().qualify mirrors upstream's rtable_size > 1 rule), and an
// unresolvable binding declines to the bare name as before.
func formatIndexCondKey(e optimizer.Expr, reg *subPlanReg) string {
	qualify := false
	if reg != nil {
		qualify = reg.names().qualify()
	}
	if oc, ok := e.(*optimizer.OuterColumnRef); ok && qualify {
		at, restore := reg.atOuterLevel(oc)
		t, ok := nestLoopParamThroughOuter(at, reg, false)
		restore()
		if ok {
			return t
		}
	}
	s := formatExprQual(e, reg, qualify)
	// M0146-0107: a probe key built as a plain ColumnRef into the loop's
	// outer row (the unique-ified inner of a semi join over a kept CTE
	// scan) prints bare when its binding id belongs to the sublink's level;
	// it is the same NestLoop param, deparsed through the outer plan
	// (`(k = c.k)`, TPC-DS Q14's `cross_items.ss_item_sk`).
	if c, ok := e.(*optimizer.ColumnRef); ok && qualify && !strings.Contains(s, ".") {
		if t, ok := nestLoopParamThroughOuter(&optimizer.OuterColumnRef{Index: c.Index, Name: c.Name, Type: c.Type}, reg, true); ok {
			return t
		}
	}
	return s
}

// nestLoopParamThroughOuter deparses an index probe's outer key the way
// get_parameter does a NestLoop param: against the loop's outer plan, always
// prefixed (M0146-0106). It applies only where no relation of the outer
// plan exposes the name — a UNION ALL subquery's output column, or an
// aggregate's — which the label lookups of the OuterColumnRef arm cannot
// name: the column chases through the outer input with the Sort Key's key
// chase, through the Append's first member to its kept wrapper (TPC-DS
// Q71's `(i_item_sk = "*SELECT* 3".sold_item_sk)`), or to the aggregate
// that computes it (regress join's `(thousand = (sum(i4b.f1)))`, wrapped as
// PG wraps a non-Var referent). The key indexes the outer input's row, so
// the position must hold the key's own column. With useLabel (a ColumnRef
// key, which has no OuterColumnRef arm to print the label) a relation of the
// outer plan that exposes the name answers first.
func nestLoopParamThroughOuter(x *optimizer.OuterColumnRef, reg *subPlanReg, useLabel bool) (string, bool) {
	if reg == nil || !reg.paramInner || x.Index < 0 {
		return "", false
	}
	anc := reg.ancestorNode()
	if anc == nil {
		return "", false
	}
	// The chase, when the key's position holds its own column.
	var chased optimizer.Expr
	crossed := false
	// A view or a subquery gives its columns names of its own, and the row that they are
	// read from can have those of the tables. The position counts if no name is found.
	if out := anc.Output(); x.Index < len(out) {
		c := out[x.Index]
		col := &optimizer.ColumnRef{Index: x.Index, Name: c.Name, Type: x.Type, SourceTableIdx: c.SourceTableIdx}
		prev := reg.chaseCrossedLevel
		reg.chaseCrossedLevel = false
		// The numbers of relations start again in each query level, so the name is that
		// in the node that has the column.
		if c, ok := resolveKeySourceAt(col, anc, reg, true); ok {
			chased = c
		} else if c, ok := resolveKeySource(col, anc, reg); ok && col.Name == x.Name {
			chased = c
		}
		crossed = reg.chaseCrossedLevel && col.Name == x.Name
		reg.chaseCrossedLevel = prev
	}
	text := func() (string, bool) {
		if chased == nil {
			return "", false
		}
		t := formatKeyExprQual(chased, reg, true)
		if !strings.Contains(t, ".") {
			return "", false
		}
		if _, isCol := chased.(*optimizer.ColumnRef); !isCol {
			t = "(" + t + ")"
		}
		return t, true
	}
	// M0146-0108: a chase that crossed into an inlined CTE's body or a
	// UNION's first arm answers before the label lookups. PG flattens the
	// inlined CTE and strips its trivial Subquery Scan, so the param
	// deparses into the body (TPC-DS Q64's `catalog_sales.cs_item_sk`,
	// where the binding id named the inlined scan `cs_ui`).
	if crossed {
		if t, ok := text(); ok {
			return t, true
		}
	}
	if rel := reg.names().resolveLabelInAncestor(anc, x.Name); rel != "" {
		if useLabel {
			return explainIdent(rel) + "." + explainIdent(x.Name), true
		}
		return "", false
	}
	if x.SourceTableIdx != 0 && reg.names().resolveLabelInAncestorSrc(anc, x.Name, x.SourceTableIdx) != "" {
		return "", false
	}
	return text()
}

// formatIndexCondParts is the shared body of formatIndexCond /
// formatIndexOnlyCond: sibling paths that must not disagree.
func formatIndexCondParts(index *catalog.Index, keys []optimizer.Expr, key, lowKey, highKey optimizer.Expr, lowOp, highOp parser.OpCode, reg *subPlanReg) string {
	return formatIndexCondPartsPrefixed(nil, index, keys, key, lowKey, highKey, lowOp, highOp, reg, "")
}

// formatIndexCondPartsPrefixed — see formatIndexCondPrefixed.
func formatIndexCondPartsPrefixed(tbl *catalog.Table, index *catalog.Index, keys []optimizer.Expr, key, lowKey, highKey optimizer.Expr, lowOp, highOp parser.OpCode, reg *subPlanReg, prefix string, order ...optimizer.IndexCondItem) string {
	p := struct {
		Keys                 []optimizer.Expr
		Key, LowKey, HighKey optimizer.Expr
		LowOp, HighOp        parser.OpCode
	}{keys, key, lowKey, highKey, lowOp, highOp}
	cols := make([]string, len(index.Columns))
	for i := range index.Columns {
		cols[i] = indexColumnShown(reg, index, i, prefix)
	}
	// Multi-column equality probe.
	if len(p.Keys) > 0 && len(cols) >= len(p.Keys) {
		if len(p.Keys) == 1 {
			return wrapParen(indexCondClause(cols[0], "=", p.Keys[0], reg, indexKeyColumnType(reg, tbl, index, 0)))
		}
		parts := make([]string, len(p.Keys))
		for i, k := range p.Keys {
			parts[i] = indexCondClause(cols[i], "=", k, reg, indexKeyColumnType(reg, tbl, index, i))
		}
		return indexCondAndText(parts)
	}
	// Single-column equality.
	if p.Key != nil && len(cols) > 0 {
		return wrapParen(indexCondClause(cols[0], "=", p.Key, reg, indexKeyColumnType(reg, tbl, index, 0)))
	}
	// Range scan, its bounds in restriction-list order (M0148-0001c3a2).
	if (p.LowKey != nil || p.HighKey != nil) && len(cols) > 0 {
		if parts := rangeColumnCondParts(tbl, index, 0, cols[0], order, p.LowKey, p.HighKey, p.LowOp, p.HighOp,
			optimizer.IndexNullTestNone, false, nil, reg); len(parts) > 0 {
			return indexCondAndText(parts)
		}
	}
	return ""
}

// isLiteralOneTimeFilterConst reports whether e is a bare literal constant —
// the ONLY case PG's ruleutils leaves unparenthesised in a `One-Time Filter:`
// position (verified against `false` in predicate.out/case.out/join.out/
// inherit.out/groupingsets.out; every compound OneTimeFilter observed there
// — NullTest, OpExpr, function calls, InitPlan refs — already renders with
// its own parens via formatExprQual). Narrowly scoped to the literal-Const
// node kinds this pass can actually produce (BooleanConst) plus the other
// planner literal kinds for consistency; NOT extended to bare Var/FuncExpr
// (`"*VALUES*".column1`, `tattle(9, 8)`) since goopg does not yet build a
// One-Time Filter of those shapes — deferred with the rest of the join-qual
// slice (M0134-0010c round 2 report).
//
// M0145-0008o adds the other bare operand PG leaves unparenthesised there: an
// InitPlan param, `(InitPlan 1).col1` (a gating Result over an uncorrelated
// EXISTS, or a scalar InitPlan used as a boolean). A NOT over it, or an
// operator comparing it, is compound and keeps its parens:
// `(NOT (InitPlan 1).col1)`, `((InitPlan 1).col1 > 0)` (PG 18.3).
func isLiteralOneTimeFilterConst(e optimizer.Expr) bool {
	switch x := e.(type) {
	case *optimizer.BooleanConst, *optimizer.IntegerConst, *optimizer.NumericConst,
		*optimizer.StringConst, *optimizer.NullConst:
		return true
	case *optimizer.ExistsExpr:
		return !x.Negated && optimizer.SublinkIsInitPlan(x)
	case *optimizer.SubqueryExpr:
		return optimizer.SublinkIsInitPlan(x)
	case *optimizer.CastExpr:
		// M0146-0129: `NULL::boolean` is a NULL Const in PG (printed bare).
		_, isNull := x.Operand.(*optimizer.NullConst)
		return isNull && x.Explicit
	}
	return false
}

// qualText renders a plan qual as show_qual prints it: a bare column (a
// boolean Var qual, `Filter: a`), a function call, a CASE and a cast carry no
// parentheses; any other expression is wrapped (wrapParen). M0148-0001c3a5 (d).
func qualText(e optimizer.Expr, reg *subPlanReg, qualify bool) string {
	switch e.(type) {
	case *optimizer.ColumnRef, *optimizer.CaseExpr, *optimizer.CastExpr:
		return formatExprQual(e, reg, qualify)
	}
	return parenUnlessCall(formatExprQual(e, reg, qualify))
}

func parenUnlessCall(text string) string {
	if i := strings.IndexByte(text, '('); i > 0 && !strings.ContainsAny(text[:i], " :") && parenBalancedInside(text[i:]) {
		return text // a function call
	}
	return wrapParen(text)
}

// wrapParen wraps s in parentheses unless it already is parenthesised.
func wrapParen(s string) string {
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		// Heuristic: avoid double-wrap when the whole expression
		// is already a single parenthesised group.
		depth := 0
		literal := false // '[1,5)' has a bracket of its own
		for i, r := range s {
			if r == '\'' {
				literal = !literal
			}
			if literal {
				continue
			}
			switch r {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 && i < len(s)-1 {
					// Closing paren before end → not a single
					// wrapping group; needs outer parens.
					return "(" + s + ")"
				}
			}
		}
		return s
	}
	return "(" + s + ")"
}

// forceParen unconditionally wraps s in one more parenthesis pair — S18's
// `get_special_variable` "force parentheses for a non-Var referent" rule
// (ruleutils.c). Deliberately NOT `wrapParen`: wrapParen is idempotent
// ("skip if already parenthesised") for the Filter:/Index Cond: sites and
// would silently no-op on an already-parenthesised OpExpr like
// `(g % 10000)`, which S18's Sort Key:/Group Key: sites must still wrap to
// `((g % 10000))`.
func forceParen(s string) string {
	return "(" + s + ")"
}

// keyParen puts parentheses around text, a key of the input of a node, if the
// input computes it. The row of a relation brings its own.
func (reg *subPlanReg) keyParen(key optimizer.Expr, text string) string {
	if printsAsVar(key) {
		return text
	}
	if x, ok := key.(*optimizer.RowExpr); ok {
		if _, whole := reg.wholeRowText(x); whole {
			return text
		}
	}
	return forceParen(text)
}

// isPlaceHolder reports whether e is one; its text comes with parentheses.
func isPlaceHolder(e optimizer.Expr) bool {
	c, ok := e.(*optimizer.CaseExpr)
	return ok && c.PlaceHolder
}

// printsAsVar reports whether PostgreSQL has a Var for e above the node that computes
// it.
func printsAsVar(e optimizer.Expr) bool {
	_, isVar := e.(*optimizer.ColumnRef)
	return isVar || isPlaceHolder(e)
}

// explainEnv is what the rendering needs to know of the statement's session.
type explainEnv struct {
	// currentTimeText is the EXPLAIN text of each current-time literal
	// ('today', 'now', ...) as the instant it denotes under the statement's
	// clock (currentTimeLiteralTexts, M0149-0001h1a81). nil = print as written.
	currentTimeText map[optimizer.Expr]string
	isEnum          func(typ string) bool
	// regOID reads a literal of a reg* type.
	regOID func(typ, text string) (uint32, bool)
	// constant prints a constant that is coerced to a type.
	constant func(e optimizer.Expr, t catalog.Type) (string, bool)
	// regText is what the output function writes for such a literal.
	regText func(typ, text string) string
	catalog catalog.Catalog
	stored  catalog.Catalog // for expressions of an index
	storage    map[optimizer.Node]*[2]storageStat // Context.StorageStats
	cteStorage map[string]*storageStat            // Context.CTEStorage
	hashAggs   map[optimizer.Node]*hashAggStat    // Context.HashAggStats
}

func explainStatementEnv(n optimizer.Node, ctx *Context) explainEnv {
	return explainEnv{currentTimeLiteralTexts(n, ctx), func(typ string) bool {
		if ctx.Catalog == nil {
			return false
		}
		_, ok := ctx.Catalog.LookupEnum(typ, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
		return ok
	}, func(typ, text string) (uint32, bool) {
		if !isRegIdentifierTypeName(typ) {
			return 0, false
		}
		v, err := regIdentifierInput(NewStringDatum(text), typ, ctx, 0)
		if err != nil {
			return 0, false
		}
		oid, err := regIdentifierOIDFromDatum(v, typ)
		return oid, err == nil
	}, func(e optimizer.Expr, t catalog.Type) (string, bool) { return constText(ctx, e, t) }, func(typ, text string) string {
		v, err := regIdentifierInput(NewStringDatum(text), typ, ctx, 0)
		if err != nil {
			return text
		}
		return OutputText(ctx, catalog.Type{Name: typ}, v)
	}, ctx.Catalog, storedPlanCatalog(ctx), ctx.StorageStats, ctx.CTEStorage, ctx.HashAggStats}
}

// subPlanReg assigns PG-style "SubPlan N" numbers to the sublink
// expressions encountered while rendering one EXPLAIN result, and
// queues their inner plans so the owning node can print them as
// indented `SubPlan N` subtrees (upstream: ExplainSubPlans in
// postgres/src/backend/commands/explain.c).
//
// Numbers are allocated in render (pre-order) encounter order,
// which is deterministic for a given plan. goopg has no plan-time
// SubPlan node to carry upstream's `plan_id`, so the numbering is
// display-local; it becomes structural when param slots land
// (design 04-subplan-execution-engine.md, D4.1).
//
// A nil *subPlanReg is safe to use: assign reports 0 and queues
// nothing, so callers without a registry (JSON rendering, direct
// formatExprPG users) keep working unchanged.
type subPlanReg struct {
	// results has the Project over a node without columns, a Result in PostgreSQL.
	results map[*optimizer.Values]*optimizer.Project
	// existsBody is the plan of an EXISTS, whose target list is empty in PostgreSQL.
	existsBody optimizer.Node
	explainEnv

	num     map[optimizer.Expr]int
	pending []subPlanEntry
	// root is the plan that is printed, and targets its target lists
	// (targetList).
	root    optimizer.Node
	targets map[optimizer.Node][]optimizer.OutputEntry
	// rootWidth is that of root's target list, until the first line has shown it.
	rootWidth int
	// rowNames are the texts of references to whole rows.
	rowNames map[*optimizer.RowExpr]string
	// resultShown has the Appends whose Result is printed.
	resultShown map[optimizer.Node]bool
	// partitionedRows is optimizer.PartitionedRows of the root.
	partitionedRows map[int32]uint32
	// passed are sublinks in the Output line of a node that only passes them on
	// from the node below that computes them (lockRowsOutput).
	passed []subPlanEntry

	// planQueued holds the initPlans and SubPlans already queued for printing
	// (M0146-0104): one plan, one `InitPlan N` section.
	planQueued map[optimizer.Node]bool
	// rel is the render's range-table name table (M0125-0039). It lives
	// here rather than in its own parameter because subPlanReg is already
	// the one piece of per-EXPLAIN state threaded through every walker and
	// every expression-render site, and the two have the same lifetime.
	// nil is safe: explainNames' methods are nil-receiver tolerant, so a
	// registry-less caller renders bare column names as before.
	rel *explainNames
	// ancestor is the plan node whose detail lines are currently being
	// rendered — upstream's push_ancestor_plan target, used to name a
	// correlated reference whose binding id was erased on the way up
	// (an aggregate zeroes SourceTableIdx). Set by the walkers around
	// each node's render; nil outside one.
	ancestor optimizer.Node
	// paramInner is set while a parameterised nested loop's inner side
	// prints (enterParamInner): ancestor is then the loop's outer input and
	// an OuterColumnRef is that loop's NestLoop param (M0146-0005cq).
	paramInner bool
	// paramLevel: the loop of paramInner pushes its outer row as a level
	// (Join.Lateral; the fused NestedLoopIndexJoin does not). up is the
	// state before the last sublink or inner side was entered.
	paramLevel bool
	up         *outerScope
	// current is the plan node whose own lines are being rendered. A plain
	// column in its detail lines is resolved against that node's subtree
	// first (explainNames.columnIn), the way PG deparses a Var against the
	// node's own children. Set by both walkers for each node; nil outside.
	current optimizer.Node
	// joinRow is the join whose residual (Join Filter / an index join's
	// Filter) is being rendered, set only around that call: its columns
	// index the join's concatenated input row, so a column that would print
	// bare is resolved positionally through the child that produced it
	// (explainNames.joinResidualColumn, M0146-0005as).
	joinRow optimizer.Node
	// filterSrc is the collapsed Filter wrapper whose predicate this node's
	// line prints (walkPlanFiltered's attachedFilterNode), set around the
	// node's detail lines. filterRow is that Filter's child while a join's
	// attached `Filter:` is being rendered: its columns index the child's
	// output, so a column no scope can name is chased through it to the node
	// that computes it, as a join residual is (M0146-0224: TPC-DS Q78's
	// `COALESCE((sum(web_sales.ws_quantity)), ...)` over stripped CTE
	// subquery scans).
	filterSrc optimizer.Node
	filterRow optimizer.Node
	// movedFilter is a filter that filterBelow moved, and movedRow the node whose
	// row its columns index.
	movedFilter optimizer.Expr
	movedRow    optimizer.Node
	// rowMerge: the keys are those of a Merge Append of a table's members.
	rowMerge bool
	// inChase is set while an expression a chase returned is rendered: its
	// columns belong to the node the chase landed on and are never chased
	// again from the line's own row.
	inChase bool
	// paramRow is the parameterised nested loop whose inner side prints with
	// its param qual rendered (walkPlanFiltered's renderedParamQual arm). A
	// sublink in that inner's Filter evaluates its PARAM_EXEC Args against
	// the loop's merged row (M0146-0012a), so subPlanEntry.paramOwner takes
	// this node; nothing else reads it.
	paramRow optimizer.Node
	// hashMemLimit is the session's hash_mem in bytes (work_mem *
	// hash_mem_multiplier), for the partitions of a hashed aggregation. 0 means unknown.
	hashMemLimit int64
	// cte holds the CTE bodies lifted out of their reference sites for this
	// render, so a multiply-referenced CTE prints once as a `CTE <name>`
	// section instead of once per reference (M0125-0049). Shared with the
	// sublink walk, which is why it lives here: a reference inside a
	// `SubPlan N` subtree must render as a leaf too. nil when the plan has
	// no CTE, and nil-receiver tolerant either way.
	cte *cteHoist
	// planID / hashedPlanID are the SubPlan/InitPlan numbers reserved in
	// PG's plan_id order before rendering (reservePGPlanIDs, M0146-0005bv),
	// keyed by the sublink's inner plan root; lastID is the highest number
	// handed out, so an unreserved sublink continues the sequence.
	// pinnedKeyName holds a key the OUTER_VAR chase ended at a base-relation
	// scan, rendered qualified in THAT scan's own naming context
	// (resolveKeySource's scan arm, M0146-0005bz). Resolved from the node
	// being printed instead, a relation id reused at another query level in
	// the subtree (planner ids restart per level) would make the qualifier
	// ambiguous and print the bare name.
	// chaseCrossedLevel is set by resolveKeySource's arms that enter another
	// query level (an inlined CTE body, a UNION arm), where relation ids
	// restart; the Project arm's descent reads it to know the landing
	// column's id cannot be compared with its own target's (M0146-0005cc).
	chaseCrossedLevel bool
	pinnedKeyName map[*optimizer.ColumnRef]string
	// boundaryKeyName is a key the chase stopped at a Subquery Scan PG keeps
	// (one with quals), named `alias.col`: always qualified, since a plan
	// holding a subquery RTE has more than one range-table entry.
	boundaryKeyName map[*optimizer.ColumnRef]string
	// targetText are the texts of what RETURNING reads of the target beside its
	// columns.
	targetText map[optimizer.Expr]string
	// target is the first member of the target while a RETURNING list is printed.
	target       string
	planID       map[optimizer.Node]int
	hashedPlanID map[optimizer.Node]int
	lastID       int
	// sortStats / sortWorkers carry EX0-03c's per-Sort execution stats for
	// this render (the leader's main-line entries and the folded per-worker
	// carrier). They live here rather than in their own walker parameters
	// because subPlanReg is already the one piece of per-EXPLAIN state
	// threaded through every walker call — same reason as rel above — so
	// the Sort arm stays reachable without re-signaturing the walker. Nil
	// (or empty) renders no `Sort Method:` lines, so serial plans,
	// unexecuted nodes, and reg-less callers stay byte-identical.
	sortStats   map[*optimizer.Sort]SortStat
	sortWorkers map[*optimizer.Sort][]SortStat
	usage       *nodeStats // see noteUsage
	// memoWorkers is the per-worker Memoize carrier (Context.
	// MemoizeWorkerStats), held here for the same reason as sortWorkers.
	memoWorkers map[*optimizer.Memoize][]MemoizeStats
	// execParamSources is the owning sublink's validated PARAM_EXEC
	// input map while that sublink body renders. It is body-scoped (set /
	// restored by emitSubPlanSubtrees), not statement-global: PG resolves
	// PARAM_EXEC against the supplying ancestor SubPlan, and nested bodies
	// must not see their parent's slot sources. Only direct ColumnRef Args
	// enter the map.
	execParamSources map[int]*optimizer.ColumnRef
	// execParamNames are the slots of that sublink that forward a parameter of
	// the body around it, which have their name from there.
	execParamNames map[int]string
	// execParamOwner, when set, is where execParamSources resolve instead of
	// the ancestor (subPlanEntry.paramOwner); body-scoped like the map.
	execParamOwner optimizer.Node
	// execParamScope, when set, is the plan node that evaluates the sublink
	// (subPlanEntry.paramScope), tried before execParamOwner; body-scoped.
	execParamScope optimizer.Node
}

// subPlanExecParamSources gives the columns that fill the PARAM_EXEC slots of a
// sublink. A malformed length, a negative or duplicate slot or a nil Arg rejects
// the whole map; the slot of any other Arg is left out and prints as `$N`.
func subPlanExecParamSources(e optimizer.Expr) map[int]*optimizer.ColumnRef {
	parParam, args := sublinkParams(e)
	if len(parParam) == 0 || len(parParam) != len(args) {
		return nil
	}

	var out map[int]*optimizer.ColumnRef
	seen := make(map[int]bool, len(parParam))
	for i, id := range parParam {
		if id < 0 || seen[id] {
			return nil
		}
		seen[id] = true
		source, isCol := args[i].(*optimizer.ColumnRef)
		if isCol && source == nil {
			return nil
		}
		if oc, outer := args[i].(*optimizer.OuterColumnRef); outer && oc != nil && oc.Level == 1 {
			// A parameterised nested loop's inner carries an outer-side
			// Arg as its NestLoop param (M0146-0012a): the column is named
			// the same way, and resolves in the loop (paramOwner).
			source = &optimizer.ColumnRef{Index: oc.Index, Name: oc.Name, Type: oc.Type, SourceTableIdx: oc.SourceTableIdx}
		}
		if source == nil {
			continue
		}
		if out == nil {
			out = make(map[int]*optimizer.ColumnRef, len(parParam))
		}
		out[id] = source
	}
	return out
}

func sublinkParams(e optimizer.Expr) ([]int, []optimizer.Expr) {
	switch x := e.(type) {
	case *optimizer.SubqueryExpr:
		return x.ParParam, x.Args
	case *optimizer.ExistsExpr:
		return x.ParParam, x.Args
	case *optimizer.InExpr:
		return x.ParParam, x.Args
	case *optimizer.ArraySubqueryExpr:
		return x.ParParam, x.Args
	}
	return nil, nil
}

// forwardedParamNames names the slots a sublink fills from parameters of the
// sublink around it: a column of a query level further out, or from an aggregate
// of HAVING. reg is still that of
// the plan that evaluates e.
func forwardedParamNames(e optimizer.Expr, reg *subPlanReg) map[int]string {
	var out map[int]string
	_, restore := reg.atOuterLevel(&optimizer.OuterColumnRef{Level: 2})
	defer restore()
	parParam, args := sublinkParams(e)
	for i, a := range args {
		if i >= len(parParam) {
			continue
		}
		name := "$"
		switch a := a.(type) {
		case *optimizer.ExecParamRef:
			name = formatExecParamRef(a, reg)
		case *optimizer.FuncCall: // an aggregate, by expandAggOutputRefsInFilter
			name = formatExprQual(a, reg, true)
		case *optimizer.SubqueryExpr: // min or max of an index, in the same place
			name = formatExprQual(a, reg, true)
		}
		if !strings.HasPrefix(name, "$") {
			if out == nil {
				out = map[int]string{}
			}
			out[parParam[i]] = name
		}
	}
	return out
}

// execParamOwnerChildren is a query-scope-aware child allowlist for PARAM_EXEC
// source lookup. It deliberately does not use planChildren: that general
// EXPLAIN walker crosses isolated subquery, CTE-body, set-operation, and DML
// boundaries where SourceTableIdx numbering can restart. Unknown node kinds
// return recognized=false so future plan shapes fail closed to `$N`.
func execParamOwnerChildren(n optimizer.Node) (children []optimizer.Node, recognized bool) {
	switch p := n.(type) {
	case *optimizer.Project:
		if p.IsolatedScope {
			return nil, true
		}
		return []optimizer.Node{p.Child}, true
	case *optimizer.Result:
		if p.Child == nil {
			return nil, true
		}
		return []optimizer.Node{p.Child}, true
	case *optimizer.Filter:
		return []optimizer.Node{p.Child}, true
	case *optimizer.Sort:
		return []optimizer.Node{p.Child}, true
	case *optimizer.Limit:
		return []optimizer.Node{p.Child}, true
	case *optimizer.Gather:
		return []optimizer.Node{p.Child}, true
	case *optimizer.GatherMerge:
		return []optimizer.Node{p.Child}, true
	case *optimizer.Distinct:
		return []optimizer.Node{p.Child}, true
	case *optimizer.DistinctOn:
		return []optimizer.Node{p.Child}, true
	case *optimizer.Aggregate:
		return []optimizer.Node{p.Child}, true
	case *optimizer.WindowAgg:
		return []optimizer.Node{p.Child}, true
	case *optimizer.Join:
		return []optimizer.Node{p.Left, p.Right}, true
	case *optimizer.LockRows:
		return []optimizer.Node{p.Child}, true
	case *optimizer.OrdinalityWrap:
		return []optimizer.Node{p.Child}, true
	case *optimizer.NestedLoopIndexJoin:
		if p.InnerMemo != nil {
			return []optimizer.Node{p.Outer, p.InnerMemo}, true
		}
		return []optimizer.Node{p.Outer, p.Inner}, true
	case *optimizer.BitmapAnd:
		return p.Inputs, true
	case *optimizer.BitmapOr:
		return p.Inputs, true
	case *optimizer.Memoize:
		return []optimizer.Node{p.Child}, true
	case *optimizer.Materialize:
		return []optimizer.Node{p.Child}, true
	case *optimizer.RowsFrom:
		return p.Funcs, true
	case *optimizer.ProjectSet:
		return []optimizer.Node{p.Child}, true

	// Relation candidates are leaves for this lookup. In particular a
	// CTEScan's Child is a separately planned CTE scope and must not be
	// inspected even though the general EXPLAIN walker renders it. A
	// SubqueryScan is the same class: its Child is the derived table's
	// own planning scope, whose SourceTableIdx numbering restarts inside.
	case *optimizer.ForeignScan:
		return foreignJoinRels(p), true
	case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan,
		*optimizer.CTEScan, *optimizer.MaterializedCTEScan,
		*optimizer.SubqueryScan,
		*optimizer.BitmapHeapScan, *optimizer.TidScan:
		return nil, true

	// Audited explicit query / DML scope boundaries. They are recognized so
	// the boundary itself is not confused with an unknown future node, but
	// their children are intentionally invisible to source lookup.
	case *optimizer.SetOp, *optimizer.RecursiveUnion, *optimizer.CTEDMLPrefix,
		*optimizer.Copy, *optimizer.Insert, *optimizer.Update,
		*optimizer.Delete, *optimizer.Merge:
		return nil, true

	// Known non-relation leaves reachable from the safe container arms.
	case *optimizer.Values, *optimizer.GenerateSeries, *optimizer.UserSrfScan,
		*optimizer.GenerateSubscripts, *optimizer.FromUnnest,
		*optimizer.PgInputErrorInfo, *optimizer.PgGetPublicationTables,
		*optimizer.PgGetSequenceData, *optimizer.PgWalSummaryContents,
		*optimizer.TSTokenType,
		*optimizer.PgAvailableWalSummaries, *optimizer.PgGetCatalogForeignKeys,
		*optimizer.ScalarFuncScan, *optimizer.PgPartitionTree,
		*optimizer.PgOptionsToTable, *optimizer.FromRegexpMatches,
		*optimizer.FromRegexpSplitToTable, *optimizer.VerifyHeapam,
		*optimizer.WorkTableScan, *optimizer.BitmapIndexScan:
		return nil, true
	default:
		return nil, false
	}
}

// resolveExecParamSourceInOwner proves that source belongs to exactly one
// relation in the active sublink owner's query scope, and returns the forced-
// qualified name PG would deparse. Non-zero SourceTableIdx must match the
// candidate column. Zero (erased by an aggregate/derived boundary) uses a
// name-only match but still requires a unique candidate. Expression-hanging
// subplans are never traversed.
func resolveExecParamSourceInOwner(nm *explainNames, owner optimizer.Node, source *optimizer.ColumnRef) string {
	if nm == nil || owner == nil || source == nil || source.Name == "" {
		return ""
	}
	seen := make(map[optimizer.Node]bool)
	seenRTID := make(map[int32]bool)
	matches := make([]string, 0, 1)
	valid := true
	var walk func(optimizer.Node)
	walk = func(n optimizer.Node) {
		if n == nil || !valid || len(matches) > 1 || seen[n] {
			return
		}
		seen[n] = true
		if base, candidate := explainRelBaseName(n); candidate {
			for _, col := range n.Output() {
				if col.Name != source.Name || (source.SourceTableIdx != 0 && col.SourceTableIdx != source.SourceTableIdx) {
					continue
				}
				name := base
				if rtid, ok := explainNodeRTID(n); ok {
					if seenRTID[rtid] {
						break
					}
					seenRTID[rtid] = true
					registered := nm.bySource[rtid]
					if registered == "" {
						valid = false
						return
					}
					name = registered
				}
				matches = append(matches, explainIdent(name)+"."+explainIdent(source.Name))
				break
			}
		}
		children, recognized := execParamOwnerChildren(n)
		if !recognized {
			valid = false
			return
		}
		for _, child := range children {
			walk(child)
		}
	}
	walk(owner)
	if !valid || len(matches) != 1 {
		return ""
	}
	return matches[0]
}

// formatExecParamRef renders a PARAM_EXEC input as its supplying outer Var,
// following PG get_parameter's forced-varprefix rule. Substitution happens
// only after the active owner scope proves one source relation. Bare,
// ambiguous, cross-scope, or unknown source text retains `$N`.
func formatExecParamRef(x *optimizer.ExecParamRef, reg *subPlanReg) string {
	fallback := fmt.Sprintf("$%d", x.ID)
	if reg == nil || reg.rel == nil {
		return fallback
	}
	if name := reg.execParamNames[x.ID]; name != "" {
		return name
	}
	source := reg.execParamSources[x.ID]
	if source == nil {
		return fallback
	}
	// The evaluating node first: a relation scan resolves its own column
	// only when the source belongs to it, so a source from another relation
	// falls through to the owner scope unchanged. A source whose relation
	// index was erased (0) would match on the name alone and could take a
	// same-named column of the scan, so it skips this step.
	if scope := reg.execParamScope; scope != nil && source.SourceTableIdx != 0 {
		if _, candidate := explainRelBaseName(scope); candidate {
			if qualified := resolveExecParamSourceInOwner(reg.rel, scope, source); qualified != "" {
				return qualified
			}
		}
	}
	owner := reg.sublinkHost()
	if reg.execParamOwner != nil {
		owner = reg.execParamOwner
	}
	if qualified := resolveExecParamSourceInOwner(reg.rel, owner, source); qualified != "" {
		return qualified
	}
	for _, at := range []optimizer.Node{owner, reg.sublinkHost()} {
		switch x := at.(type) {
		case *optimizer.Filter:
			at = x.Child
		case *optimizer.ProjectSet:
			at = x.Child
		}
		for ; at != nil; at = passedRow(at) {
			if !namesRowColumn(at, source) {
				continue
			}
			if r, ok := at.(*optimizer.Result); ok && r.Child == nil && source.Index < len(r.Targets) {
				if init, ok := r.Targets[source.Index].(*optimizer.SubqueryExpr); ok && optimizer.SublinkIsInitPlan(init) {
					return formatExprQual(init, reg, true) // min or max of an index
				}
			}
			// An aggregate of the query around the sublink.
			if e, ok := optimizer.EntryOf(at, source.Index); ok && e.Agg != nil {
				text := reg.computedText(e, e.Home, true)
				if e.Home != optimizer.PrintedNode(at) || e.Remote {
					text = "(" + text + ")"
				}
				return text
			}
		}
	}
	return fallback
}

// passedRow is the input of a node that does not print, or nil.
func passedRow(n optimizer.Node) optimizer.Node {
	if p, ok := n.(*optimizer.Project); ok {
		return p.Child
	}
	return nil
}

// withFilterRow renders fn with filterRow set to n (nil-receiver safe).
func (r *subPlanReg) withFilterRow(n optimizer.Node, fn func()) {
	if r == nil {
		fn()
		return
	}
	prev := r.filterRow
	r.filterRow = n
	defer func() { r.filterRow = prev }()
	fn()
}

// withFilterSrc renders fn with filterSrc set to n (nil-receiver safe).
func (r *subPlanReg) withFilterSrc(n optimizer.Node, fn func()) {
	if r == nil {
		fn()
		return
	}
	prev := r.filterSrc
	r.filterSrc = n
	defer func() { r.filterSrc = prev }()
	fn()
}

// formatChased renders an expression a chase returned with inChase set.
func (r *subPlanReg) formatChased(e optimizer.Expr, qualify bool) string {
	prev := r.inChase
	r.inChase = true
	defer func() { r.inChase = prev }()
	return formatExprQual(e, r, qualify)
}

// namesRowColumn reports whether x is a reference into row's output: the
// column at x's position carries x's name. A column inside an aggregate's
// argument indexes the aggregate's input, not the row the enclosing line
// reads (TPC-DS Q71's `sum(ext_price)`), and must not be chased from it.
func namesRowColumn(row optimizer.Node, x *optimizer.ColumnRef) bool {
	if row == nil || x == nil || x.Index < 0 {
		return false
	}
	out := row.Output()
	return x.Index < len(out) && out[x.Index].Name == x.Name
}

// filterBelow is the condition filter on the rows of p in the columns of its child,
// as it is after the pull-up of the subquery that p was. It prints below p. One
// with a sublink stays as it is: those are known by their address.
func (r *subPlanReg) filterBelow(filter optimizer.Expr, p *optimizer.Project) optimizer.Expr {
	if filter == nil || r == nil {
		return filter
	}
	plain := optimizer.WalkExprHostScope(filter, func(optimizer.Expr) {}) && !exprHasSubplan(filter)
	if !plain {
		return filter
	}
	inside := true
	out, ok := optimizer.CloneExprReplacingColumnRefs(filter, func(c *optimizer.ColumnRef) optimizer.Expr {
		if c.Index < 0 || c.Index >= len(p.Targets) || exprHasSubplan(p.Targets[c.Index]) {
			inside = false
			return c
		}
		return p.Targets[c.Index]
	})
	if !ok || !inside {
		return filter
	}
	r.movedFilter, r.movedRow = out, p.Child
	return out
}

func exprHasSubplan(e optimizer.Expr) bool {
	found := false
	optimizer.WalkExprHostScope(e, func(x optimizer.Expr) { found = found || len(optimizer.ExprSubplans(x)) > 0 })
	return found
}

// formatAttachedJoinFilter renders a join's attached Filter with filterRow set
// to the collapsed Filter's child, the row its columns index.
func formatAttachedJoinFilter(e optimizer.Expr, reg *subPlanReg, qualify bool) string {
	var row optimizer.Node
	if reg != nil {
		if f, ok := reg.filterSrc.(*optimizer.Filter); ok {
			row = f.Child
		}
	}
	if reg != nil && reg.movedFilter == e {
		row = reg.movedRow
	}
	if row == nil {
		return formatExprQual(e, reg, qualify)
	}
	var out string
	reg.withFilterRow(row, func() { out = formatExprQual(e, reg, qualify) })
	return out
}

// withJoinRow renders fn with joinRow set to n (nil-receiver safe).
func (r *subPlanReg) withJoinRow(n optimizer.Node, fn func()) {
	if r == nil {
		fn()
		return
	}
	prev := r.joinRow
	r.joinRow = n
	defer func() { r.joinRow = prev }()
	fn()
}

// currentNode returns the plan node whose own lines are being rendered, or
// nil.
func (r *subPlanReg) currentNode() optimizer.Node {
	if r == nil {
		return nil
	}
	return r.current
}

// enter makes n the node being rendered and returns the restore func.
func (r *subPlanReg) enter(n optimizer.Node) func() {
	if r == nil {
		return func() {}
	}
	prev := r.current
	r.current = n
	return func() { r.current = prev }
}

// ancestorNode returns the plan node currently being rendered, or nil.
// enterParamRow sets paramRow to n for the duration of the returned restore
// (nil-receiver safe).
func (r *subPlanReg) enterParamRow(n optimizer.Node) func() {
	if r == nil {
		return func() {}
	}
	prev := r.paramRow
	r.paramRow = n
	return func() { r.paramRow = prev }
}

// enterParamInner makes a parameterised nested loop's outer input the
// ancestor while its inner side prints, and returns the restore. An outer
// reference in the inner scan's Index Cond is PG's NestLoop param, which
// get_parameter deparses against the NestLoop's outer plan with the
// relation prefix forced (`c_customer_sk = store_sales.ss_customer_sk`);
// resolveInAncestor finds that relation when the reference's own binding
// id cannot (M0146-0005cm). Other children leave the ancestor as is.
func (r *subPlanReg) enterParamInner(n, c optimizer.Node) func() {
	if r == nil {
		return func() {}
	}
	var outer optimizer.Node
	switch j := n.(type) {
	case *optimizer.NestedLoopIndexJoin:
		if c != j.Outer {
			outer = j.Outer
		}
	case *optimizer.Join:
		if paramInnerChild(n, c) {
			outer = j.Left
		}
	}
	if outer == nil {
		return func() {}
	}
	_, pushes := n.(*optimizer.Join)
	return r.enterScope(outerScope{ancestor: outer, paramInner: true, paramLevel: pushes})
}

// outerScope is what an OuterColumnRef of level 1 refers to while a sublink
// (its host node) or a nested loop's inner side (the loop's outer input)
// prints.
type outerScope struct {
	ancestor               optimizer.Node
	paramInner, paramLevel bool
	up                     *outerScope
}

func (r *subPlanReg) setScope(s outerScope) {
	r.ancestor, r.paramInner, r.paramLevel, r.up = s.ancestor, s.paramInner, s.paramLevel, s.up
}

func (r *subPlanReg) enterScope(s outerScope) (restore func()) {
	prev := outerScope{r.ancestor, r.paramInner, r.paramLevel, r.up}
	s.up = &prev
	r.setScope(s)
	return func() { r.setScope(prev) }
}

// enterSublinks makes n the ancestor while the sublinks of its lines print.
func (r *subPlanReg) enterSublinks(n optimizer.Node) (restore func()) {
	return r.enterScope(outerScope{ancestor: n})
}

// sublinkHost is the host node of the sublink being printed, also from the inner
// side of a nested loop in it.
func (r *subPlanReg) sublinkHost() optimizer.Node {
	s := &outerScope{r.ancestor, r.paramInner, r.paramLevel, r.up}
	for s.paramInner && s.up != nil {
		s = s.up
	}
	return s.ancestor
}

// atOuterLevel goes out to the scope x refers to and returns x as seen from
// there, at level 1: a column of the enclosing query below a nested loop is not
// a column of the loop's outer side, whatever its name.
func (r *subPlanReg) atOuterLevel(x *optimizer.OuterColumnRef) (*optimizer.OuterColumnRef, func()) {
	if r == nil {
		return x, func() {}
	}
	prev := outerScope{r.ancestor, r.paramInner, r.paramLevel, r.up}
	level := x.Level
	for r.up != nil {
		if !r.paramInner || r.paramLevel {
			if level <= 1 {
				break
			}
			level--
		}
		r.setScope(*r.up)
	}
	if level != x.Level {
		cp := *x
		cp.Level = level
		x = &cp
	}
	return x, func() { r.setScope(prev) }
}

// indexCondAndText joins an index qual's clauses the way PG prints its
// implicit-AND list: each clause in its own parentheses, the list in one
// more (`((a = 1) AND (b > 2))`); a single clause is just `(a = 1)`
// (M0146-0005cm).
func indexCondAndText(parts []string) string {
	if len(parts) == 1 {
		return "(" + parts[0] + ")"
	}
	return "((" + strings.Join(parts, ") AND (") + "))"
}

// qualifyForeignColumns pins every column of e that the scan n does not
// produce to its qualified name. A scan qual prints its own columns bare
// (show_scan_qual's varprefix=false), but a column of another relation in
// it is a NestLoop param, which get_parameter always prefixes
// (`Recheck Cond: (c_customer_sk = s.ss_customer_sk)`, M0146-0005cm).
func qualifyForeignColumns(e optimizer.Expr, n optimizer.Node, reg *subPlanReg) optimizer.Expr {
	if reg == nil || reg.names() == nil {
		return e
	}
	own := map[int16]bool{}
	for _, c := range n.Output() {
		own[c.SourceTableIdx] = true
	}
	out, ok := optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
		if c.SourceTableIdx == 0 || own[int16(c.SourceTableIdx)] {
			return c
		}
		// M0146-0042: render the param exactly as its sibling, the bitmap
		// index scan's Index Cond key (formatIndexCondKey), does — the
		// full column path, which deparses through an inlined CTE's body
		// (TPC-DS Q54's `customer.c_current_addr_sk`, where the name lookup
		// alone printed the CTE label `my_customers`). The bare name
		// lookup stays the fallback.
		q := formatExprQual(c, reg, true)
		if !strings.Contains(q, ".") {
			q = reg.names().columnIn(n, c.SourceTableIdx, c.Name, true)
		}
		if !strings.Contains(q, ".") {
			// M0146-0107: the Recheck's copy of the probe key, deparsed
			// through the loop's outer plan as its Index Cond sibling is
			// (formatIndexCondKey): `(k = c.k)` over a unique-ified CTE.
			if t, ok := nestLoopParamThroughOuter(&optimizer.OuterColumnRef{Index: c.Index, Name: c.Name, Type: c.Type}, reg, true); ok {
				q = t
			}
		}
		if !strings.Contains(q, ".") {
			return c
		}
		return displayColumn(c, q, reg)
	})
	if !ok {
		return e
	}
	return out
}

func (r *subPlanReg) ancestorNode() optimizer.Node {
	if r == nil {
		return nil
	}
	return r.ancestor
}

// names returns the render's range-table name table, or nil when the caller
// has no registry (formatExprPG's direct users). Both are safe to call
// methods on.
func (r *subPlanReg) names() *explainNames {
	if r == nil {
		return nil
	}
	return r.rel
}

// subPlanEntry is one assigned-but-not-yet-emitted sublink. expr
// is retained so ANALYZE can look the sublink's execution counters
// up in Context.SubPlanStats when rendering its `SubPlan N` line.
type subPlanEntry struct {
	n    int
	expr optimizer.Expr
	plan optimizer.Node
	// paramOwner is the row its PARAM_EXEC Args were evaluated against when
	// the sublink sits in a join's residual or a parameterised inner's
	// Filter (M0146-0012a): the join, or the loop's outer input. The body
	// renders after that context is gone, so it is captured at assignment.
	paramOwner optimizer.Node
	// paramScope is the plan node whose own expression holds the sublink —
	// the node being rendered at assignment. PG's find_param_referent prints
	// a SubPlan's PARAM_EXEC argument in the context of the plan node that
	// evaluates the SubPlan (ruleutils.c get_parameter), so an argument that
	// reads that node's own relation resolves there first: a parameterised
	// inner scan's Filter whose sublink correlates on the inner relation
	// itself (TPC-DS Q6's `j.i_category = i.i_category` on the item_pkey
	// probe) is not the loop's outer input that paramOwner names.
	paramScope optimizer.Node
}

// assign returns the SubPlan number already given to e, or
// allocates the next one and queues e's inner plan for emission.
func (r *subPlanReg) assign(e optimizer.Expr, plan optimizer.Node) int {
	return r.assignHashed(e, plan, false)
}

// assignHashed is assign for a sublink that renders `hashed`: an
// EXISTS→ANY conversion's hashed plan is the second of the two PG plans
// for it, so it prints the second reserved number.
func (r *subPlanReg) assignHashed(e optimizer.Expr, plan optimizer.Node, hashed bool) int {
	if r == nil {
		return 0
	}
	if n, ok := r.num[e]; ok {
		return n
	}
	if r.num == nil {
		r.num = make(map[optimizer.Expr]int)
	}
	n, ok := r.planID[plan]
	if h, alt := r.hashedPlanID[plan]; ok && alt && hashed {
		n = h
	}
	if !ok {
		r.lastID++
		n = r.lastID
	}
	r.num[e] = n
	// M0146-0104: an initPlan is one plan with one reserved number, however
	// many expression copies reach it — the level top queues it from the
	// node's own expressions (claimLevelInitPlans), and a rendered copy (a
	// HAVING qual) must not queue it a second time.
	// So is a SubPlan that a second node's list refers to (printed_subplans in
	// explain.c ExplainSubPlans).
	if ok {
		if r.planQueued[plan] {
			return n
		}
		if r.planQueued == nil {
			r.planQueued = map[optimizer.Node]bool{}
		}
		r.planQueued[plan] = true
	}
	var owner optimizer.Node
	switch {
	case r.paramInner:
		owner = r.ancestor
	case r.joinRow != nil:
		owner = r.joinRow
	case r.paramRow != nil:
		owner = r.paramRow
	}
	r.pending = append(r.pending, subPlanEntry{n: n, expr: e, plan: plan, paramOwner: owner, paramScope: r.current})
	return n
}

// queued is the number of sublinks whose plans are to print.
func (r *subPlanReg) queued() int {
	if r == nil {
		return 0
	}
	return len(r.pending)
}

// passOn leaves the SubPlans queued since from to the node below that computes
// them: a key of a node with the input child only names them.
func (r *subPlanReg) passOn(from int, child optimizer.Node) {
	if r == nil || from == len(r.pending) {
		return
	}
	added := slices.Clone(r.pending[from:])
	r.pending = r.pending[:from]
	for _, p := range added {
		if optimizer.SublinkIsInitPlan(p.expr) {
			r.pending = append(r.pending, p)
		} else {
			p.paramOwner = child
			r.passed = append(r.passed, p)
		}
	}
}

// takePassed queues what passOn left, if n computes it.
func (r *subPlanReg) takePassed(n optimizer.Node) {
	if r == nil || len(r.passed) == 0 {
		return
	}
	switch n.(type) {
	case *optimizer.Sort, *optimizer.IncrementalSort, *optimizer.Limit, *optimizer.LockRows, *optimizer.Materialize,
		*optimizer.Gather, *optimizer.GatherMerge, *optimizer.Distinct, *optimizer.WindowAgg:
		return
	}
	for _, p := range r.passed {
		p.paramScope = n
		r.pending = append(r.pending, p)
	}
	r.passed = nil
}

// takePending returns the sublinks assigned since the last call
// and clears the queue.
// deferSubPlans removes this node's pending `SubPlan N` entries from the
// queue and returns them, leaving its InitPlans queued (M0146-0042).
// ExplainNode prints a node's initPlan list before its children and its
// subPlan list after them (explain.c: initPlan, lefttree, righttree, special
// children, subPlan) — TPC-DS Q45's Join Filter SubPlan prints below the
// join's inputs. The caller re-queues the returned entries once the children
// are rendered; taking them out first keeps a child's own drain from
// emitting them early.
func (r *subPlanReg) deferSubPlans() []subPlanEntry {
	if r == nil || len(r.pending) == 0 {
		return nil
	}
	var keep, deferred []subPlanEntry
	for _, sp := range r.pending {
		if optimizer.SublinkIsInitPlan(sp.expr) {
			keep = append(keep, sp)
		} else {
			deferred = append(deferred, sp)
		}
	}
	r.pending = keep
	return deferred
}

// claimLevelInitPlans queues the initPlans of every query level whose top
// is one of nodes (the rendered node, and the Filter wrapper collapsed into
// it) — PG's SS_attach_initplans hangs a level's whole initPlan list on its
// top plan node, so TPC-DS Q58's `InitPlan 1` prints on the derived table's
// GroupAggregate, not on the date_dim scan under the Gather that reads it
// (M0146-0104). assign dedupes, so the reading node prints nothing again.
// The node's initPlan list prints in list order, which is plan_id order:
// the queued initPlans are re-sorted by number.
func (r *subPlanReg) claimLevelInitPlans(nodes ...optimizer.Node) {
	if r == nil {
		return
	}
	claimed := false
	for _, n := range nodes {
		if n == nil {
			continue
		}
		for _, sl := range optimizer.LevelInitPlansOf(n) {
			if sl.Plan == nil || !optimizer.SublinkIsInitPlan(sl.Expr) {
				continue
			}
			r.assign(sl.Expr, sl.Plan)
			claimed = true
		}
	}
	if !claimed {
		return
	}
	sort.SliceStable(r.pending, func(i, j int) bool {
		// InitPlans first, by number; SubPlans keep their order behind
		// them (deferSubPlans moves those after the children anyway).
		ii := optimizer.SublinkIsInitPlan(r.pending[i].expr)
		ij := optimizer.SublinkIsInitPlan(r.pending[j].expr)
		if ii != ij {
			return ii
		}
		return ii && r.pending[i].n < r.pending[j].n
	})
}

// requeueSubPlans puts deferred entries back on the queue.
func (r *subPlanReg) requeueSubPlans(deferred []subPlanEntry) {
	if r == nil || len(deferred) == 0 {
		return
	}
	r.pending = append(r.pending, deferred...)
}

func (r *subPlanReg) takePending() []subPlanEntry {
	if r == nil || len(r.pending) == 0 {
		return nil
	}
	out := r.pending
	r.pending = nil
	return out
}

// subPlanName renders the plan-name token for e, matching upstream's
// SubPlan.plan_name: a non-correlated scalar SubqueryExpr is an
// InitPlan (`InitPlan %d` — subselect.c:3154 psprintf("InitPlan %d",
// node->plan_id), rendered bare by ExplainSubPlans), everything else a
// SubPlan (`SubPlan %d`). PG 18.3 emits the bare `InitPlan 1` with NO
// `(returns $0)` suffix in every EXPLAIN mode; verified against the
// committed expected/aggregates.out and a live PG 18.3 on 2026-08-15.
// Without a registry the number is unknown, so the bare kind is
// printed instead of a wrong number.
func subPlanName(r *subPlanReg, e optimizer.Expr, plan optimizer.Node) string {
	return subPlanNameHashed(r, e, plan, false)
}

// subPlanNameHashed is subPlanName for a sublink whose hashed-ness is known
// (assignHashed).
func subPlanNameHashed(r *subPlanReg, e optimizer.Expr, plan optimizer.Node, hashed bool) string {
	if n := r.assignHashed(e, plan, hashed); n > 0 {
		kind := "SubPlan"
		if optimizer.SublinkIsInitPlan(e) {
			kind = "InitPlan"
		}
		return fmt.Sprintf("%s %d", kind, n)
	}
	return "SubPlan"
}

// formatExprPG renders a planner expression in upstream PG's
// EXPLAIN style with no SubPlan registry — sublinks render as
// `SubPlan` without a number. Prefer formatExprPGReg from the
// EXPLAIN walkers so sublinks are numbered and their subtrees
// emitted.
func formatExprPG(e optimizer.Expr) string {
	return formatExprPGReg(e, nil)
}

// formatExprPGReg renders e with bare (unqualified) column names — the
// rendering every EXPLAIN detail line used before M0125-0039, and still the
// right one for a scan-node qual, which upstream deparses with
// varprefix=false (explain.c show_scan_qual). Call formatExprQual directly
// with qualify=true for the upper-node quals PG prefixes.
func formatExprPGReg(e optimizer.Expr, reg *subPlanReg) string {
	return formatExprQual(e, reg, false)
}

// formatExprPGReg renders a planner expression in upstream PG's
// EXPLAIN style: column names, integer/string/numeric literals,
// and infix operators. Sublinks (EXISTS / IN / scalar subquery)
// render as PG-style SubPlan references via reg. Falls back to a
// compact `<type>` token for expression kinds we don't yet render
// (sufficient for the isolation specs that pass through
// `EXPLAIN (COSTS OFF)`; the detail line is informational).
func formatExprQual(e optimizer.Expr, reg *subPlanReg, qualify bool) string {
	if e == nil {
		return ""
	}
	switch x := e.(type) {
	case *optimizer.ColumnRef:
		// A key the OUTER_VAR chase ended at a relation scan is named in
		// that scan's context (pinnedKeyName, M0146-0005bz); one it stopped
		// at a kept Subquery Scan by the scan's alias (boundaryKeyName).
		if reg != nil {
			if q, ok := reg.boundaryKeyName[x]; ok {
				return q
			}
			if q, ok := reg.pinnedKeyName[x]; ok && qualify {
				return q
			}
		}
		// qualify is upstream's deparse_context.varprefix
		// (ruleutils.c get_variable's need_prefix): a plain Var is
		// printed bare on a scan qual and qualified everywhere else
		// once the query has more than one range-table entry.
		if qualify {
			if cs := reg.names().transparentCTEFor(reg.currentNode(), x.SourceTableIdx); cs != nil {
				if out, ok := formatThroughInlinedCTE(cs, x, reg, qualify); ok {
					return out
				}
			}
		}
		// A join residual indexes the join's input row, so the column is
		// resolved POSITIONALLY first — exact where name/binding-id
		// resolution is not: the planner's SourceTableIdx restarts per query
		// level, and regress join.sql printed `(t2.a = t2.a)` for
		// `q1.ax = q2.a` (t3's id collided with t2's). The name-based
		// rendering stays the fallback when the walk declines.
		if qualify && reg != nil && reg.joinRow != nil {
			if s := reg.names().joinResidualColumn(reg.joinRow, x.Index); s != "" {
				return s
			}
			// M0146-0042: a column the walk cannot name because a child
			// COMPUTES it — an aggregate result of a grouped subquery —
			// deparses as that expression, parenthesised as get_variable
			// prints a non-Var target (TPC-DS Q65's `(sum(...)) <= (0.1 *
			// (avg((sum(...)))))`, where goopg printed `revenue <= (0.1 *
			// ave)`). The chased expression indexes its own node's input,
			// not the join row, so it renders with joinRow cleared.
			join := reg.joinRow
			if chased, hit := resolveKeySource(x, join, reg); hit {
				if isConstExpr(chased) && optimizer.NestLoopConstant(join, x.Index) {
					return formatExprQual(chased, reg, qualify)
				}
				if _, isCol := chased.(*optimizer.ColumnRef); !isCol {
					var out string
					reg.withJoinRow(nil, func() {
						out = "(" + formatExprQual(chased, reg, qualify) + ")"
					})
					return out
				}
			}
			if text, ok := reg.computedInJoin(join, x.Index); ok {
				return text
			}
		}
		if !qualify || reg == nil || reg.names() == nil {
			return reg.names().columnIn(reg.currentNode(), x.SourceTableIdx, x.Name, qualify)
		}
		if q := reg.names().columnInScope(reg.currentNode(), x.SourceTableIdx, x.Name); q != "" {
			return q
		}
		// M0146-0224: a join's attached Filter indexes the Filter's child
		// output. A column no scope names — a stripped subquery scan's
		// output — deparses through that child to the node computing it, as
		// get_variable does for an upper Var (resolve_special_varno); a
		// computed target is parenthesised.
		if reg.joinRow == nil && reg.filterRow != nil && !reg.inChase && namesRowColumn(reg.filterRow, x) {
			row := reg.filterRow
			below := row
			for f, ok := below.(*optimizer.Filter); ok; f, ok = below.(*optimizer.Filter) {
				below = f.Child
			}
			if join, ok := below.(*optimizer.Join); ok {
				if s := reg.names().joinResidualColumn(join, x.Index); s != "" {
					return s
				}
			}
			if chased, hit := resolveKeySourceDepth(x, row, reg, false, 8); hit {
				var out string
				reg.withFilterRow(nil, func() { out = reg.formatChased(chased, qualify) })
				if _, isCol := chased.(*optimizer.ColumnRef); !isCol {
					out = "(" + out + ")"
				}
				return out
			}
		}
		// M0146-0042: a sort key or an aggregate's expression indexes the
		// node's input row, and PG deparses an OUTER_VAR there through the
		// child's target list down to the scan (resolve_special_varno). A
		// column its own level's scopes cannot name — an unpulled
		// subquery's output, its Subquery Scan elided — is resolved that
		// way before the statement-wide fallback, which can hand a CTE
		// body's column the consumer's alias: TPC-DS Q79's `substr(s_city,
		// 1, 30)` prints `(store.s_city)`, Q75's CTE group key
		// `date_dim.d_year` (not `curr_yr.d_year`). The walk's column must
		// carry the reference's own name: a column inside an aggregate's
		// argument indexes the aggregate's input, not the Sort's (TPC-DS
		// Q71's `sum(ext_price)` would otherwise read as
		// `sum(time_dim.t_hour)`).
		var input optimizer.Node
		switch n := reg.currentNode().(type) {
		case *optimizer.Sort, *optimizer.IncrementalSort:
			input = optimizer.UnplacedInput(childNodeOf(n))
		case *optimizer.Aggregate:
			input = n.Child
		}
		if input != nil {
			if s := reg.names().resolvedColumn(input, x.Index, false); strings.HasSuffix(s, "."+x.Name) {
				return s
			}
			// M0146-0224: a key or argument the scopes cannot name, over a
			// search boundary whose subquery scans setrefs removed, deparses
			// through the input to the node computing it — a grouped
			// subquery's aggregate `(sum(store_sales.ss_quantity))`, or the
			// base column an output alias renames (`s.cust` for `ss_cust`).
			// A chase that lands on a column it cannot qualify keeps today's
			// text.
			if reg.inChase || !namesRowColumn(input, x) {
				return reg.names().column(x.SourceTableIdx, x.Name, qualify)
			}
			if chased, hit := resolveKeySourceDepth(x, input, reg, false, 8); hit {
				var out string
				reg.withFilterRow(nil, func() { out = reg.formatChased(chased, qualify) })
				if _, isCol := chased.(*optimizer.ColumnRef); !isCol {
					return "(" + out + ")"
				}
				if strings.Contains(out, ".") {
					return out
				}
			}
		}
		return reg.names().column(x.SourceTableIdx, x.Name, qualify)
	case *optimizer.OuterColumnRef:
		// A correlated reference is always prefixed, even inside a
		// scan qual. Upstream reaches the same output through
		// get_parameter, which forces varprefix=true while deparsing
		// a Param's expansion "since they won't belong to the
		// relation being scanned in the original plan node" — which
		// is what makes PG print Q30's filter as
		// `(ctr1.ctr_state = ctr_state)` rather than the
		// self-comparison goopg used to print.
		// M0146-0005cq: inside a parameterised nested loop's inner side the
		// reference is the loop's NestLoop param, which get_parameter
		// deparses against the loop's outer plan. Resolve it there first,
		// with that relation's set_rtable_names label: binding ids restart
		// per query level, so `SourceTableIdx` names the first level's
		// `web_sales` where PG prints `web_sales_1` (TPC-DS Q88/Q90).
		x, restore := reg.atOuterLevel(x)
		defer restore()
		if reg != nil && reg.paramInner {
			if rel := reg.names().resolveLabelInAncestor(reg.ancestorNode(), x.Name); rel != "" {
				return explainIdent(rel) + "." + explainIdent(x.Name)
			}
			// M0146-0042: an ambiguous name (two relations of the outer
			// plan expose it) narrows by the reference's binding id before
			// the statement-wide fallback, which can name another level's
			// relation (TPC-DS Q56's second UNION branch printed the first
			// branch's `item`).
			if x.SourceTableIdx != 0 {
				if rel := reg.names().resolveLabelInAncestorSrc(reg.ancestorNode(), x.Name, x.SourceTableIdx); rel != "" {
					return explainIdent(rel) + "." + explainIdent(x.Name)
				}
			}
		}
		if s := reg.names().column(x.SourceTableIdx, x.Name, true); s != x.Name {
			return s
		}
		// SourceTableIdx could not name it — the common case when the
		// correlation runs through an aggregate, which zeroes the
		// binding id. Fall back to upstream's own mechanism and
		// resolve the name against the ancestor plan node
		// (push_ancestor_plan).
		if rel := reg.names().resolveInAncestor(reg.ancestorNode(), x.Name); rel != "" {
			return explainIdent(rel) + "." + explainIdent(x.Name)
		}
		return x.Name
	case *optimizer.IntegerConst:
		return integerConstText(x)
	case *optimizer.NumericConst:
		return numericConstText(x.Value)
	case *optimizer.StringConst:
		// PG renders string literals as single-quoted; escape
		// embedded single quotes per SQL convention.
		if reg != nil {
			if v, ok := reg.currentTimeText[x]; ok {
				return "'" + strings.ReplaceAll(v, "'", "''") + "'"
			}
		}
		if x.Type.Name == "text" {
			return quoteLiteral(x.Value) + "::text"
		}
		return quoteLiteral(x.Value)
	case *optimizer.BooleanConst:
		if x.Value {
			return "true"
		}
		return "false"
	case *optimizer.NullConst:
		if x.Type.Name != "" && x.Type.Name != optimizer.UnknownTypeName {
			return "NULL::" + typeLabel(x.Type)
		}
		return "NULL"
	case *optimizer.BinaryOp:
		if x.Op == parser.OpAnd || x.Op == parser.OpOr {
			// M0146-0005cl: PG's AND / OR is an N-ary BoolExpr, and
			// eval_const_expressions (simplify_and_arguments /
			// simplify_or_arguments) flattens nested same-kind arms, so a
			// planned qual prints `((a) AND (b) AND (c))`, never
			// `(((a) AND (b)) AND (c))`.
			var parts []string
			for _, arm := range flattenBoolArms(x, x.Op, nil) {
				// An AND / OR input is boolean, so a NULL arm is a
				// boolean Const: get_const_expr prints `NULL::boolean`
				// (`(a = 1) OR NULL::boolean`, M0148-0001c3a13).
				if _, isNull := arm.(*optimizer.NullConst); isNull {
					parts = append(parts, "NULL::boolean")
					continue
				}
				parts = append(parts, formatExprQual(arm, reg, qualify))
			}
			return "(" + strings.Join(parts, " "+x.Op.String()+" ") + ")"
		}
		if s, ok := formatRowCompareSublink(x, reg, qualify); ok {
			return s
		}
		if s, ok := formatLikeOpExpr(x, reg, qualify); ok {
			return s
		}
		if s, ok := formatTextConcatExpr(x, reg, qualify); ok {
			return s
		}
		if l, r, ok := formatCoercedLiteralOperands(x, reg, qualify); ok {
			return "(" + l + " " + x.Op.String() + " " + r + ")"
		}
		if l, r, ok := formatConvertedOperands(x, reg, qualify); ok {
			return "(" + l + " " + x.Op.String() + " " + r + ")"
		}
		right := formatExprQual(x.Right, reg, qualify)
		if _, ok := x.Right.(*optimizer.StringConst); ok {
			switch x.Op {
			case parser.OpJSONGet, parser.OpJSONGetText:
				right += "::text"
			case parser.OpJSONPathGet, parser.OpJSONPathGetText:
				right += "::text[]"
			}
		}
		return "(" + formatExprQual(x.Left, reg, qualify) + " " + x.Op.String() + " " + right + ")"
	case *optimizer.UnaryOp:
		if l, r, negated, ok := optimizer.UserDistinct(x); ok {
			text := "(" + formatExprQual(l, reg, qualify) + " IS DISTINCT FROM " + formatExprQual(r, reg, qualify) + ")"
			if negated {
				return "(NOT " + text + ")"
			}
			return text
		}
		// M0146-0005ch: negate_clause pushes NOT into a literal-list
		// ScalarArrayOpExpr (`NOT (b IN (3, 4))` plans as
		// `b <> ALL ('{3,4}'::bigint[])`), the same node NOT IN builds.
		if in, ok := x.Operand.(*optimizer.InExpr); ok && x.Op == parser.OpNot && in.Plan == nil &&
			!in.Negated && !in.NotEqualAny && in.AnyOp == 0 && !in.AllOp {
			neg := *in
			neg.Negated = true
			return formatExprQual(&neg, reg, qualify)
		}
		return "(" + x.Op.String() + " " + formatExprQual(x.Operand, reg, qualify) + ")"
	case *optimizer.CastExpr:
		// time to interval is a real conversion (time_interval), so it is shown
		// even when the operator resolution added it implicitly.
		if isTimeOfDaySource(x.SourceType) && x.TargetType == "interval" {
			return "(" + formatExprQual(x.Operand, reg, qualify) + ")::interval"
		}
		if lit, ok := x.Operand.(*optimizer.StringConst); ok && isRegIdentifierTypeName(x.TargetType) {
			text := lit.Value
			if reg != nil && reg.regText != nil {
				text = reg.regText(x.TargetType, text)
			}
			return quoteLiteral(text) + "::" + x.TargetType
		}
		if row, ok := x.Operand.(*optimizer.RowExpr); ok && row.Constructor && (reg == nil || reg.rowNames[row] == "") {
			if row.ImplicitCast {
				return formatExprQual(row, reg, qualify)
			}
			return formatExprQual(row, reg, qualify) + "::" + literalTypeName(x.TargetType)
		}
		if x.Explicit {
			if txt, ok := explicitCastText(x, reg, qualify); ok {
				return txt
			}
		}
		if txt, ok := constCastText(x); ok {
			return txt
		}
		// M0148-0001c3a1: an unknown literal coerced to name (namein at parse
		// analysis) is a name-typed Const, which get_const_expr labels:
		// `(stringu1 = 'TVAAAA'::name)`, regress create_index / select.
		if sc, isStr := x.Operand.(*optimizer.StringConst); isStr && !x.Explicit && reg != nil && reg.isEnum != nil && reg.isEnum(x.TargetType) {
			return quoteLiteral(sc.Value) + "::" + pgQuoteIdent(x.TargetType)
		}
		if sc, isStr := x.Operand.(*optimizer.StringConst); isStr {
			switch t := x.TargetType; t {
			case "name", "tid", "tid[]":
				return quoteLiteral(sc.Value) + "::" + t
			}
		}
		// A literal cast to money is a money Const upstream, printed through
		// cash_out: `(m = '$12.00'::money)`. M0149-0001k5.
		if sc, isStr := x.Operand.(*optimizer.StringConst); isStr && x.TargetType == "money" {
			if c, err := moneyCents(NewStringDatum(sc.Value)); err == nil {
				return quoteLiteral(cash.Out(c)) + "::money"
			}
		}
		if sc, isStr := x.Operand.(*optimizer.StringConst); isStr && x.Explicit && (mayBeRecord(nil, x) || x.Typmod == 0 && sc.IsUntyped()) {
			return quoteLiteral(sc.Value) + "::" + literalTypeName(x.TargetType)
		}
		if x.IsOperandCast() && !x.Compared {
			return "(" + formatExprQual(x.Operand, reg, qualify) + ")::double precision"
		}
		if !x.Explicit && x.SourceType == "cidr" && x.TargetType == "inet" || (x.SourceType == "time" || x.SourceType == "time without time zone") && x.TargetType == "timetz" {
			return "(" + formatExprQual(x.Operand, reg, qualify) + ")::" + literalTypeName(x.TargetType)
		}
		if x.Subtracted {
			return "(" + formatExprQual(x.Operand, reg, qualify) + ")::" + literalTypeName(x.TargetType)
		}
		if _, lit := x.Operand.(*optimizer.StringConst); !lit && !x.Explicit && strings.HasSuffix(x.SourceType, "[]") && strings.HasSuffix(x.TargetType, "[]") {
			return "(" + formatExprQual(x.Operand, reg, qualify) + ")::" + literalTypeName(x.TargetType) // coerceConcatOperands
		}
		if belowRelabel(x) != optimizer.Expr(x) {
			return "(" + formatExprQual(x.Operand, reg, qualify) + ")::bpchar"
		}
		return formatExprQual(x.Operand, reg, qualify)
	case *optimizer.CaseTestExpr:
		return "CASE_TEST_EXPR"
	case *optimizer.FuncCall:
		if x.Math != nil && x.Math.Coercion {
			return formatExprQual(x.CastForm(), reg, qualify)
		}
		if x.Cast != nil {
			// get_func_expr with showimplicit; see explainScanProjectionOutput.
			typ, ok := castTypeName(x.Cast.TargetType, 0)
			if !ok {
				typ = x.Cast.TargetType
			}
			return "(" + formatExprQual(x.Args[0], reg, qualify) + ")::" + typ
		}
		if x.Name == parser.JSONIsPredicateFunc && len(x.Args) == 2 {
			// T_JsonIsPredicate prints as the predicate (M0150-0085).
			suffix := ""
			if c, ok := x.Args[1].(*optimizer.StringConst); ok {
				suffix = c.Value
			}
			arg := x.Args[0]
			if c, ok := arg.(*optimizer.CastExpr); ok && !c.Explicit {
				arg = c.Operand
			}
			text := formatExprQual(arg, reg, qualify)
			if c, ok := arg.(*optimizer.StringConst); ok && c.Type.Name != "text" {
				text = quoteLiteral(c.Value) + "::text" // an unknown operand is coerced to text
			}
			return "(" + text + " IS JSON" + suffix + ")"
		}
		if x.Math != nil && x.Math.Name == "overlaps" && len(x.Args) == 4 {
			parts := make([]any, 4)
			for i, a := range x.Args {
				if c, ok := a.(*optimizer.CastExpr); ok && !c.Explicit {
					a = c.Operand
				}
				parts[i] = formatExprQual(a, reg, qualify)
			}
			return fmt.Sprintf("((%s, %s) OVERLAPS (%s, %s))", parts...)
		}
		// An operator implemented as a call (money arithmetic → cash_*) is an
		// OpExpr upstream and prints infix. M0149-0001k1.
		if x.Operator != "" && len(x.Args) == 2 {
			if x.Op != nil && x.Op.Quantifier != "" {
				return "(" + formatExprQual(x.Args[0], reg, qualify) + " " + x.Operator + " " + x.Op.Quantifier + " (" + formatExprQual(x.Args[1], reg, qualify) + "))"
			}
			return "(" + formatExprQual(x.Args[0], reg, qualify) + " " + x.Operator + " " + formatExprQual(x.Args[1], reg, qualify) + ")"
		}
		if x.Operator != "" && len(x.Args) == 1 {
			// A prefix operator (~ on a bit string, M0149-0001h1a1).
			return "(" + x.Operator + " " + formatExprQual(x.Args[0], reg, qualify) + ")"
		}
		if x.Name == "row" && x.RoutineOID == 0 && !x.Star {
			parts := make([]string, len(x.Args))
			for i, a := range x.Args {
				parts[i] = rowFieldText(a, reg, qualify)
			}
			return "ROW(" + strings.Join(parts, ", ") + ")"
		}
		if x.Name == "array_construct" {
			// An ARRAY[...] constructor is an ArrayExpr to PG, folded to an
			// array Const when every element is a constant
			// (eval_const_expressions): `'{1,2}'::integer[]`, else
			// `ARRAY[a, b]` (ruleutils T_ArrayExpr). M0149-0001h1a78d.
			if lit, ok := constArrayLiteral(x.Args); ok {
				return lit
			}
			if len(x.Args) > 0 {
				if t, ok := optimizer.ExprResultType(x.Args[0]); ok && !t.IsArray {
					if lit, ok := sameTypeArrayConst(t, x.Args); ok {
						return lit
					}
				}
			}
			parts := make([]string, len(x.Args))
			for i, a := range x.Args {
				parts[i] = formatExprQual(a, reg, qualify)
			}
			return "ARRAY[" + strings.Join(parts, ", ") + "]"
		}
		switch x.Name { // SQLValueFunction
		case "current_user", "session_user", "current_role", "current_catalog", "user":
			if len(x.Args) == 0 {
				return strings.ToUpper(x.Name)
			}
		case "current_date", "current_time", "current_timestamp", "localtime", "localtimestamp":
			if len(x.Args) == 0 {
				return strings.ToUpper(x.Name)
			}
			return strings.ToUpper(x.Name) + "(" + formatExprQual(x.Args[0], reg, qualify) + ")"
		}
		if text, ok := formatPartAssign(x, reg, qualify); ok {
			return text
		}
		if x.Name == "array_slice" && len(x.Args) >= 3 {
			base := formatExprQual(x.Args[0], reg, qualify)
			if _, isVar := x.Args[0].(*optimizer.ColumnRef); !isVar {
				base = "(" + base + ")"
			}
			return base + formatSubscripts(x.Args[1:], true, reg, qualify)
		}
		if len(x.Args) > 0 && reg != nil && reg.constant != nil {
			switch x.Name {
			case "nextval", "currval", "setval":
				if seq, ok := reg.constant(x.Args[0], catalog.Type{Name: "regclass"}); ok {
					if x.Identity {
						seq = strings.TrimSuffix(seq, "::regclass")
					}
					for _, a := range x.Args[1:] {
						seq += ", " + formatExprQual(a, reg, qualify)
					}
					return x.Name + "(" + seq + ")"
				}
			}
		}
		if (x.Name == "array_subscript" || x.Name == optimizer.HstoreFetchFunc || x.Name == optimizer.JSONBFetchFunc) && len(x.Args) >= 2 {
			// A SubscriptingRef: the container is parenthesised unless it is
			// a plain column reference (ruleutils printSubscripts).
			// M0149-0001h1a78d.
			base := formatExprQual(x.Args[0], reg, qualify)
			if _, isVar := x.Args[0].(*optimizer.ColumnRef); !isVar {
				base = "(" + base + ")"
			}
			return base + formatSubscripts(x.Args[1:], false, reg, qualify)
		}
		if name, ok := optimizer.HeaderColumn(x); ok {
			// Qualified as the ctid or tableoid is.
			for _, a := range x.Args {
				if ref, ok := a.(*optimizer.ColumnRef); ok {
					return strings.TrimSuffix(formatExprQual(ref, reg, qualify), ref.Name) + name
				}
			}
			return name
		}
		if x.SQLName != "" {
			// An overload resolved to its variant (bit_length(bit) →
			// bitlength) prints under its SQL name. M0149-0001h1a1.
			y := *x
			y.Name, y.SQLName = x.SQLName, ""
			return formatExprQual(&y, reg, qualify)
		}
		// Composite field selection's run-time form renders as the SQL it
		// came from: ruleutils' T_FieldSelect arm parenthesises the operand
		// (unless it is itself a field selection) and appends the quoted
		// field name (M0146-0047b).
		if x.Name == optimizer.FieldSelectFuncName && len(x.Args) == 3 {
			field := ""
			if sc, ok := x.Args[2].(*optimizer.StringConst); ok {
				field = sc.Value
			}
			arg := formatExprQual(x.Args[0], reg, qualify)
			if inner, ok := x.Args[0].(*optimizer.FuncCall); !ok || inner.Name != optimizer.FieldSelectFuncName {
				arg = "(" + arg + ")"
			}
			return arg + "." + pgQuoteIdent(field)
		}
		if x.Name == optimizer.JSONRowFuncName {
			var elems []string
			for i := 2; i < len(x.Args); i += 2 {
				elems = append(elems, formatExprQual(x.Args[i], reg, qualify))
			}
			return "ROW(" + strings.Join(elems, ", ") + ")"
		}
		// R66: renderer-synthesised Star/Distinct aggregate calls.
		// Star fires only on aggregate-derived objects: scalar Star
		// FuncCalls exist transiently in the planner but none survives
		// to a rendered plan for valid SQL (`foo(*)` is rejected,
		// `count()` is not valid SQL), so `count()` from valid SQL can
		// never take this branch.
		if x.Star && len(x.Args) == 0 && !x.Distinct {
			return x.Name + "(*)"
		}
		name := strings.ToLower(x.Name)
		if x.RoutineOID != 0 {
			name = "" // its arguments have the casts
		}
		args := reg.argTexts(name, x.Args, nil, func(a optimizer.Expr) string { return formatExprQual(a, reg, qualify) })
		for i, a := range x.Args {
			// M0148-0001f3: a string literal is an unknown-type Const that
			// parse analysis coerces to the parameter's type, and
			// get_const_expr labels a text Const: `string_agg((x)::text,
			// ','::text)`, `regexp_split_to_array(t, ','::text)`.
			if sc, isStr := a.(*optimizer.StringConst); isStr && literalArgIsText(x, i) {
				args[i] = quoteLiteral(sc.Value) + "::text"
			}
			if name == "nullif" && len(x.Args) == 2 {
				if text, ok := comparedLiteralText(a, x.Args[1-i]); ok {
					args[i] = text
				}
			}
		}
		if n := len(args); x.Variadic && n > 0 && isArrayExpr(x.Args[n-1]) {
			args[n-1] = "VARIADIC " + args[n-1]
		}
		if x.Distinct {
			return x.Name + "(DISTINCT " + strings.Join(args, ", ") + ")"
		}
		// M0146-0042: COALESCE, NULLIF, GREATEST and LEAST are grammar
		// keywords that parse to their own expression nodes, which
		// get_rule_expr prints in capitals (`COALESCE(a, 0)`), never as a
		// function call.
		if kw, ok := explainKeywordFuncs[strings.ToLower(x.Name)]; ok {
			return kw + "(" + strings.Join(args, ", ") + ")"
		}
		fn := x.Name
		if !strings.Contains(fn, ".") && fn != "GROUPING" {
			fn = pgQuoteIdent(fn) // "left"(...)
		}
		return fn + "(" + strings.Join(args, ", ") + ")"
	case *optimizer.ParamRef:
		return fmt.Sprintf("$%d", x.Number)
	case *optimizer.ExecParamRef:
		// PARAM_EXEC slot (D4.1). PG deparses a slot supplied by an
		// ancestor SubPlan as the source outer Var, forcing its relation
		// prefix. Unknown/unsafe sources keep the flat statement slot ID.
		return formatExecParamRef(x, reg)
	case *optimizer.TypedStringLit:
		// Upstream renders a typed literal as `'value'::type`
		// (ruleutils.c get_const_expr with showtype).
		if reg != nil {
			if v, ok := reg.currentTimeText[x]; ok {
				return "'" + strings.ReplaceAll(v, "'", "''") + "'::" + typedLiteralTypeName(x.Type)
			}
		}
		return "'" + strings.ReplaceAll(typedLiteralValueText(x.Type, x.Value), "'", "''") + "'::" + typedLiteralTypeName(x.Type)
	case *optimizer.IntervalLit:
		// A Const upstream: the value as interval_out prints it.
		y := *x
		if d, err := evalIntervalLit(&y); err == nil {
			mod := ""
			if x.Typmod != 0 {
				mod = datetime.IntervalTypmodSQL(x.Typmod)
			}
			return "'" + datetime.FormatInterval(d.IntervalMonthsValue(), d.IntervalDaysValue(), d.IntervalMicrosValue()) + "'::interval" + mod
		}
		lit := x.Value
		if x.Unit != "" {
			lit += " " + x.Unit
		}
		if d, err := evalIntervalLit(x); err == nil {
			lit = d.Format()
		}
		return "'" + strings.ReplaceAll(lit, "'", "''") + "'::interval"
	case *optimizer.ExistsExpr:
		// Upstream renders a correlated EXISTS as `EXISTS(SubPlan N)`
		// (ruleutils.c get_rule_expr, T_SubPlan / EXISTS_SUBLINK). An
		// uncorrelated one is an initplan param (make_subplan), read as
		// `(InitPlan N).col1` like a scalar InitPlan (M0145-0008o).
		name := subPlanName(reg, x, x.Plan)
		s := "EXISTS(" + name + ")"
		if strings.HasPrefix(name, "InitPlan") {
			s = "(" + name + ").col1"
		}
		if x.Negated {
			return "NOT " + s
		}
		return s
	case *optimizer.SubqueryExpr:
		// EXPR_SUBLINK: upstream decorates scalar subplan
		// references with nothing but parentheses — in TESTEXPR
		// position. In VALUE position (a scalar subquery read for its
		// value, planned as PARAM_EXEC) get_parameter deparses the
		// reference as `(plan_name).colN`; a scalar subquery returns
		// one column, so always `.col1` (R65 Arm B — Q11's
		// `(InitPlan 1).col1`). Keyed off the InitPlan branch ONLY:
		// correlated SubPlans keep bare parens (the
		// TestExplainSubPlanCorrelatedScalar pin), as do the
		// ExistsExpr/InExpr/array-subquery testexpr arms below, which
		// are untouched.
		name := subPlanName(reg, x, x.Plan)
		if (x.IsNonCorrelated || x.ParamInitPlan) && strings.HasPrefix(name, "InitPlan") {
			return "(" + name + ").col1"
		}
		return "(" + name + ")"
	case *optimizer.ArraySubqueryExpr:
		// ARRAY_SUBLINK: a correlated one is a SubPlan, printed
		// `ARRAY(SubPlan N)`; an uncorrelated one is an initplan whose
		// output Param deparses as `(InitPlan N).col1` (ruleutils.c
		// get_parameter), as the scalar InitPlan arm above.
		name := subPlanName(reg, x, x.Plan)
		if x.IsNonCorrelated && strings.HasPrefix(name, "InitPlan") {
			return "(" + name + ").col1"
		}
		return "ARRAY(" + name + ")"
	case *optimizer.InExpr:
		return formatInExprPG(x, reg, qualify)
	case *optimizer.IsNullExpr:
		// ruleutils.c get_rule_expr, T_NullTest.
		if row, ok := x.Operand.(*optimizer.RowExpr); ok && reg != nil {
			if text, ok := reg.wholeRowText(row); ok && strings.HasSuffix(text, ".*") {
				// It shows the implicit conversion of the row.
				if _, parent := reg.rowParent(strings.TrimSuffix(text, ".*")); parent != "" {
					text = "(" + text + ")::" + parent
				}
				if x.Negated {
					return "(" + text + " IS NOT NULL)"
				}
				return "(" + text + " IS NULL)"
			}
		}
		if x.Negated {
			return "(" + formatExprQual(x.Operand, reg, qualify) + " IS NOT NULL)"
		}
		return "(" + formatExprQual(x.Operand, reg, qualify) + " IS NULL)"
	case *optimizer.IsBoolExpr:
		// T_BooleanTest. TestTrue/TestFalse both false means IS UNKNOWN
		// (see evalExprSlot's IsBoolExpr arm).
		what := "UNKNOWN"
		if x.TestTrue {
			what = "TRUE"
		} else if x.TestFalse {
			what = "FALSE"
		}
		not := ""
		if x.Negated {
			not = "NOT "
		}
		return "(" + formatExprQual(x.Operand, reg, qualify) + " IS " + not + what + ")"
	case *optimizer.IsDistinctFromExpr:
		text := "(" + formatExprQual(x.Left, reg, qualify) + " IS DISTINCT FROM " + formatExprQual(x.Right, reg, qualify) + ")"
		if x.Negated {
			return "(NOT " + text + ")"
		}
		return text
	case *optimizer.CaseExpr:
		if x.PlaceHolder {
			return wrapParen(formatExprQual(x.Whens[0].Then, reg, qualify))
		}
		if l, r, ok := optimizer.UserNullIf(x); ok {
			return "NULLIF(" + formatExprQual(l, reg, qualify) + ", " + formatExprQual(r, reg, qualify) + ")"
		}
		// T_CaseExpr. Simple form keeps the operand after CASE.
		var b strings.Builder
		b.WriteString("CASE")
		if x.Operand != nil {
			b.WriteString(" ")
			b.WriteString(formatExprQual(belowRelabel(x.Operand), reg, qualify))
		}
		// M0146-0005ct: a NULL result is coerced to the CASE's type, and
		// get_const_expr labels a typed NULL Const (`ELSE NULL::numeric`);
		// an omitted ELSE is the parser's NULL defresult, which ruleutils
		// always prints.
		nullLabel := ""
		if t, ok := optimizer.ExprResultType(x); ok {
			nullLabel = nullConstTypeLabel(t)
		}
		result := func(e optimizer.Expr) string {
			if _, isNull := e.(*optimizer.NullConst); isNull && nullLabel != "" {
				return "NULL::" + nullLabel
			}
			if lit, ok := e.(*optimizer.StringConst); ok && !lit.BitString && nullLabel != "" {
				return quoteLiteral(lit.Value) + "::" + nullLabel
			}
			return formatExprQual(e, reg, qualify)
		}
		for _, w := range x.Whens {
			when := w.When
			if x.Tests {
				if v := optimizer.TestedValue(when); v != nil {
					when = v
				}
			}
			b.WriteString(" WHEN ")
			if text, ok := comparedLiteralText(when, x.Operand); ok {
				b.WriteString(text)
			} else {
				b.WriteString(formatExprQual(belowRelabel(when), reg, qualify))
			}
			b.WriteString(" THEN ")
			b.WriteString(result(w.Then))
		}
		if x.Else != nil {
			b.WriteString(" ELSE ")
			b.WriteString(result(x.Else))
		} else if nullLabel != "" {
			b.WriteString(" ELSE NULL::" + nullLabel)
		}
		b.WriteString(" END")
		return b.String()
	case *optimizer.ExtractExpr:
		return "EXTRACT(" + x.Field + " FROM " + formatExprQual(x.Source, reg, qualify) + ")"
	case *optimizer.SortUsing:
		return formatExprQual(x.Operand, reg, qualify)
	case *optimizer.CollateExpr:
		// eval_const_expressions makes it a RelabelType to the same type, or gives
		// a Const the collation.
		if lit, ok := x.Operand.(*optimizer.StringConst); ok && !lit.BitString {
			return quoteLiteral(lit.Value) + "::text" + constCollationText(x)
		}
		o := formatExprQual(x.Operand, reg, qualify)
		if t, ok := optimizer.ExprResultType(x.Operand); ok && !t.IsArray {
			switch typ, ok := castTypeName(t.Name, 0); {
			case typ == "character varying": // the coercion to text covers it
				return o
			case ok:
				return "(" + o + ")::" + typ
			}
		}
		return "(" + o + " COLLATE " + pgQuoteIdent(x.CollationName) + ")"
	case *optimizer.RowExpr:
		if reg != nil && reg.rowNames[x] != "" {
			return reg.rowNames[x]
		}
		if text, ok := reg.wholeRowText(x); ok {
			return text
		}
		elems := make([]string, len(x.Elems))
		for i, el := range x.Elems {
			elems[i] = rowFieldText(el, reg, qualify)
		}
		return "ROW(" + strings.Join(elems, ", ") + ")"
	case *optimizer.TableOidExpr:
		if reg != nil && reg.targetText[x] != "" {
			return reg.targetText[x]
		}
		if reg != nil && reg.target != "" && x.SourceTableIdx == 1 {
			return reg.target + ".tableoid"
		}
		return reg.names().columnIn(reg.currentNode(), x.SourceTableIdx, "tableoid", qualify)
	case *optimizer.CTIDExpr:
		if reg != nil && reg.targetText[x] != "" {
			return reg.targetText[x]
		}
		if reg != nil && reg.target != "" {
			return reg.target + ".ctid"
		}
		return "ctid"
	case *optimizer.MergeActionExpr:
		return "merge_action()"
	case *optimizer.ReturningExpr:
		return formatExprQual(x.Arg, reg, qualify)
	case *optimizer.MergeWholeRowRef:
		if reg != nil && reg.targetText[x] != "" {
			return reg.targetText[x]
		}
		if x.IsOld {
			return "old"
		}
		return "new"
	case *optimizer.MultiAssignSubqRow:
		// Multi-assignment sublink (`SET (a,b) = (SELECT …)`); the row
		// itself is the subplan reference.
		if name := subPlanName(reg, x, x.Plan); !x.IsNonCorrelated {
			return "(rescan " + name + ")"
		}
		return "NULL::record"
	case *optimizer.MultiAssignSubqElem:
		return fmt.Sprintf("(%s).col%d", subPlanName(reg, x, x.Row.Plan), x.ColIdx+1)
	}
	return fmt.Sprintf("<%T>", e)
}

// comparedLiteralText is the string literal e with the type that the = operator for
// other, of a string type, takes.
func comparedLiteralText(e, other optimizer.Expr) (string, bool) {
	lit, ok := e.(*optimizer.StringConst)
	if !ok || lit.BitString || other == nil {
		return "", false
	}
	t, ok := optimizer.ExprResultType(other)
	if !ok || t.IsArray {
		return "", false
	}
	switch label := nullConstTypeLabel(t); label {
	case "text", "character varying":
		return quoteLiteral(lit.Value) + "::text", true
	case "bpchar", "name":
		return quoteLiteral(lit.Value) + "::" + label, true
	}
	return "", false
}

// belowRelabel is e without the cast that a comparison of varchar with bpchar has
// added: CASE prints no implicit casts.
func belowRelabel(e optimizer.Expr) optimizer.Expr {
	if c, ok := e.(*optimizer.CastExpr); ok && !c.Explicit && c.Assigned == nil && c.SourceType == "varchar" && c.TargetType == "bpchar" {
		return c.Operand
	}
	return e
}

// formatSubPlanInExprPG renders an ANY / ALL sublink as get_rule_expr's
// T_SubPlan arm does: `(ANY <testexpr>)`, whose PARAM_EXEC references to
// the subplan's output print as `(SubPlan N).colK` — `(hashed SubPlan N)`
// when the subplan uses a hash table (get_parameter →
// find_param_generator, ruleutils.c). A row operand compares column by
// column, ANDed, as the testexpr does. NOT IN is the boolean NOT above it.
// M0146-0002g.
func formatSubPlanInExprPG(x *optimizer.InExpr, reg *subPlanReg, qualify bool, operand, op, quant string) string {
	hashed := subPlanUsesHashTable(x)
	ref := subPlanNameHashed(reg, x, x.Plan, hashed)
	if hashed {
		ref = "hashed " + ref
	}
	var test string
	if row, isRow := x.Operand.(*optimizer.RowExpr); isRow && len(row.Elems) > 1 {
		parts := make([]string, len(row.Elems))
		for i, el := range row.Elems {
			parts[i] = fmt.Sprintf("(%s %s (%s).col%d)", formatExprQual(el, reg, qualify), op, ref, i+1)
		}
		test = "(" + strings.Join(parts, " AND ") + ")"
	} else {
		test = fmt.Sprintf("(%s %s (%s).col1)", operand, op, ref)
	}
	s := "(" + quant + " " + test + ")"
	if x.Negated {
		return "(NOT " + s + ")"
	}
	return s
}

// subPlanUsesHashTable reports a `hashed SubPlan`.
func subPlanUsesHashTable(x *optimizer.InExpr) bool {
	return x != nil && x.Plan != nil && optimizer.SubPlanIsHashed(x) && hashedSubPlanEnabled()
}

// formatThroughInlinedCTE renders a column of a transparent inlined CTE
// reference as its source inside the body, as PG prints a Var of a removed
// subquery scan: `WITH x AS (SELECT id FROM va) … x.id` shows `va.id`. The
// column is matched by name (a duplicated name declines) and chased with
// resolveKeySource; the result renders in the body's own scope. ok=false
// keeps the alias-qualified rendering. M0146-0021.
func formatThroughInlinedCTE(cs *optimizer.CTEScan, col *optimizer.ColumnRef, reg *subPlanReg, qualify bool) (string, bool) {
	if cs == nil || cs.Child == nil || col == nil || col.Name == "" {
		return "", false
	}
	idx := -1
	for i, c := range cs.Output() {
		if c.Name == col.Name {
			if idx >= 0 {
				return "", false
			}
			idx = i
		}
	}
	if idx < 0 {
		return "", false
	}
	ref := &optimizer.ColumnRef{Index: idx, Name: col.Name, Type: col.Type}
	src, ok := resolveKeySource(ref, cs.Child, reg)
	if !ok {
		return "", false
	}
	restore := reg.enter(cs.Child)
	defer restore()
	// M0146-0181: the source indexes the body's own nodes, never the join
	// row the reference sat in. Left set, a join residual's positional
	// resolve read a narrowed aggregate's argument against that row: TPC-DS
	// Q58's `ws_items.ws_item_rev` printed `sum(ss_items.item_id)`.
	var out string
	reg.withJoinRow(nil, func() { out = formatExprQual(src, reg, qualify) })
	// A body PG keeps as a subquery (not is_simple_subquery: grouped,
	// windowed, DISTINCT or LIMITed) is read through an OUTER_VAR once its
	// Subquery Scan is removed, and get_variable parenthesises a non-Var
	// target: Q58's `(sum(web_sales.ws_ext_sales_price))`.
	if _, isCol := src.(*optimizer.ColumnRef); !isCol && cteBodyKeptAsSubquery(cs.Child) {
		out = "(" + out + ")"
	}
	return out, true
}

// cteBodyKeptAsSubquery reports whether the CTE body n is one PG's
// is_simple_subquery (prepjointree.c) refuses to pull up: its top spine,
// through the row-preserving wrappers, reaches an aggregate, a window
// function, a DISTINCT or a LIMIT before any scan or join.
func cteBodyKeptAsSubquery(n optimizer.Node) bool {
	for n != nil {
		switch t := n.(type) {
		case *optimizer.Aggregate, *optimizer.WindowAgg, *optimizer.Distinct, *optimizer.DistinctOn, *optimizer.Limit:
			return true
		case *optimizer.Project:
			n = t.Child
		case *optimizer.Materialize:
			n = t.Child
		default:
			if n = childNodeOf(n); n == nil {
				return false
			}
		}
	}
	return false
}

// explainHashMem is the session's hash_mem in bytes.
func explainHashMem(ctx *Context) int64 {
	if ctx == nil {
		return 0
	}
	return hashsize.HashMemLimit(ctx.limits().WorkMem, ctxHashMemMultiplier(ctx))
}

// formatInExprPG renders an InExpr — a sublink form through
// formatSubPlanInExprPG (`(ANY (x = (SubPlan N).col1))`, PG's T_SubPlan
// deparse) or a literal in-list (`x = ANY (...)`).
func formatInExprPG(x *optimizer.InExpr, reg *subPlanReg, qualify bool) string {
	operand := formatExprQual(x.Operand, reg, qualify)

	// Comparison spelling: default `=` for IN, or the explicit
	// operator when the parser recorded one (`col < ALL (...)`).
	op := "="
	if x.AnyOp != 0 {
		op = x.AnyOp.String()
	} else if x.NotEqualAny {
		op = "<>"
	}
	// Quantifier: ALL for `op ALL(...)`, ANY otherwise. A plain
	// NOT IN is `NOT (x = ANY (...))`, matching PG's deparse.
	quant := "ANY"
	if x.AllOp {
		quant = "ALL"
	}

	if x.Plan != nil {
		return formatSubPlanInExprPG(x, reg, qualify, operand, op, quant)
	}
	// M0146-0005ch: an all-constant IN list is transformAExprIn's
	// ScalarArrayOpExpr over an ArrayExpr, which eval_const_expressions
	// folds to one array Const: `(a = ANY ('{1,2}'::integer[]))`. NOT IN
	// is the `<> ALL` form of the same node (negate_clause turns an
	// explicit NOT (a IN …) into it too).
	oneArray := x.Quantified && !x.SplicedArray && len(x.List) == 1 // the array itself, not an element
	if x.AnyOp == 0 && !x.AllOp && !oneArray {
		lt, ok := optimizer.ExprResultType(x.Operand)
		// M0146-0005cz: a text-only function over a char/varchar argument
		// returns text through the argument's implicit coercion, which the
		// exact pg_proc lookup behind ExprResultType cannot resolve
		// (`substr((ca_zip)::text, 1, 5) = ANY ('{…}'::text[])`).
		if !ok && stringTypeName(x.Operand) == "text" {
			lt, ok = catalog.Type{Name: "text"}, true
		}
		if ok {
			if cast, lit, ok := inListArrayConst(lt, x.List); ok {
				if cast != "" {
					operand = "(" + operand + ")::" + cast
				}
				switch {
				case x.NotEqualAny && x.Negated:
					return "(NOT (" + operand + " <> ANY (" + lit + ")))"
				case x.NotEqualAny:
					return "(" + operand + " <> ANY (" + lit + "))"
				case x.Negated:
					return "(" + operand + " <> ALL (" + lit + "))"
				}
				return "(" + operand + " = ANY (" + lit + "))"
			}
		}
	}
	var rhs string
	{
		parts := make([]string, len(x.List))
		for i, v := range x.List {
			parts[i] = formatExprQual(v, reg, qualify)
		}
		if t, ok := optimizer.ExprResultType(x.Operand); ok && x.Quantified && !x.SplicedArray && len(parts) == 1 {
			t.IsArray = true
			if lit, ok := unknownLiteralText(x.List[0], t); ok {
				parts[0] = lit
			}
			// varchar is compared as text.
			lit := parts[0]
			for _, typ := range []string{"text", "character varying"} {
				if body, ok := strings.CutSuffix(lit, "'::"+typ+"[]"); ok && (t.Name == "varchar" || t.Name == "character varying") {
					operand, parts[0] = "("+operand+")::text", body+"'::text[]"
				}
			}
		}
		rhs = strings.Join(parts, ", ")
		if !x.Quantified || x.SplicedArray {
			rhs = "ARRAY[" + rhs + "]"
			if t, ok := optimizer.ExprResultType(x.Operand); ok {
				if cast, lit, ok := inListArrayConst(t, x.List); ok {
					if rhs = lit; cast != "" {
						operand = "(" + operand + ")::" + cast
					}
				}
			}
		}
	}

	s := "(" + operand + " " + op + " " + quant + " (" + rhs + "))"
	if x.Negated {
		return "(NOT " + s + ")"
	}
	return s
}

// flattenBoolArms lists the arms of a chain of op (AND or OR) nodes in
// order, descending into nested nodes of the same op.
func flattenBoolArms(e optimizer.Expr, op parser.OpCode, out []optimizer.Expr) []optimizer.Expr {
	if b, ok := e.(*optimizer.BinaryOp); ok && b.Op == op {
		out = flattenBoolArmChild(b.Left, op, out)
		return flattenBoolArmChild(b.Right, op, out)
	}
	return append(out, e)
}

// flattenBoolArmChild is flattenBoolArms for an arm: a Nested clause (a
// group_similar_or_args sub-OR, M0148-0001c3a2) is one argument of its
// parent and prints in its own parentheses.
func flattenBoolArmChild(e optimizer.Expr, op parser.OpCode, out []optimizer.Expr) []optimizer.Expr {
	if b, ok := e.(*optimizer.BinaryOp); ok && b.Nested {
		return append(out, e)
	}
	return flattenBoolArms(e, op, out)
}

// intConstText is get_const_expr's text for an integer literal: an int4
// Const prints bare unless negative (`'-6'::integer`), and a literal past
// int4's range is an int8 Const, which always carries its label.
func intConstText(v int64) string {
	if v > math.MaxInt32 || v < math.MinInt32 {
		return fmt.Sprintf("'%d'::bigint", v)
	}
	if v < 0 {
		return fmt.Sprintf("'%d'::integer", v)
	}
	return strconv.FormatInt(v, 10)
}

func integerConstText(c *optimizer.IntegerConst) string {
	if c.Wide {
		return fmt.Sprintf("'%d'::bigint", c.Value)
	}
	return intConstText(c.Value)
}

// literalTypeName is format_type_with_typemod for the type of a '...'::type literal.
func literalTypeName(typ string) string {
	if elem, isArray := strings.CutSuffix(typ, "[]"); isArray {
		return literalTypeName(elem) + "[]"
	}
	if name, ok := castTypeName(typ, 0); ok {
		return name
	}
	if name := typedLiteralTypeName(typ); name != typ || name == "interval" {
		return name
	}
	return pgQuoteIdent(typ)
}

// typedLiteralTypeName is format_type's spelling of a typed literal's type
// where goopg's short name differs (`'…'::timestamp without time zone`).
func typedLiteralTypeName(t string) string {
	switch t {
	case "timestamp":
		return "timestamp without time zone"
	case "timestamptz":
		return "timestamp with time zone"
	case "time":
		return "time without time zone"
	case "timetz":
		return "time with time zone"
	}
	return builtinTypeLabel(t)
}

// builtinTypeLabel is format_type for the name goopg gives a type. A type that is not
// built in keeps its name.
func builtinTypeLabel(t string) string {
	c := parsefunc.NewCatalog(nil)
	if oid := c.TypeOID(catalog.Type{Name: t}); oid != 0 {
		return c.FormatTypeWithTypemod(oid)
	}
	if elem, ok := strings.CutSuffix(t, "[]"); ok {
		return pgQuoteIdent(elem) + "[]"
	}
	return pgQuoteIdent(t)
}

func typeLabel(t catalog.Type) string {
	name := t.Name
	if t.IsArray {
		name += "[]"
	}
	return builtinTypeLabel(name)
}

// constCastText is the text of a constant that goopg keeps as a cast of a literal.
func constCastText(x *optimizer.CastExpr) (string, bool) {
	if x.Typmod != 0 {
		return "", false
	}
	switch c := x.Operand.(type) {
	case *optimizer.NullConst:
		return "NULL::" + builtinTypeLabel(x.TargetType), true
	case *optimizer.StringConst:
		if x.SourceType == optimizer.UnknownTypeName && c.IsUntyped() && x.TargetType != "money" {
			return quoteLiteral(c.Value) + "::" + builtinTypeLabel(x.TargetType), true
		}
	}
	return "", false
}

// typedLiteralValueText is the Const's output-function text: a timestamp
// literal is stored as a timestamp and printed by timestamp_out
// (`'2001-07-15'::timestamp` → `2001-07-15 00:00:00`). Only the ISO forms
// are normalised; anything else prints as written.
func typedLiteralValueText(typ, v string) string {
	if typ != "timestamp" {
		return v
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04:05", "2006-01-02 15:04:05.999999"} {
		if ts, err := time.Parse(layout, v); err == nil {
			out := ts.Format("2006-01-02 15:04:05")
			if ns := ts.Nanosecond(); ns != 0 {
				out += strings.TrimRight(fmt.Sprintf(".%06d", ns/1000), "0")
			}
			return out
		}
	}
	return v
}

// coercibleLiteral unwraps a literal operand: an integer, numeric or
// string constant, or a unary minus over a number (the grammar's doNegate
// folds `-6` into the constant itself).
func coercibleLiteral(e optimizer.Expr) (optimizer.Expr, bool) {
	switch x := e.(type) {
	case *optimizer.IntegerConst, *optimizer.NumericConst, *optimizer.StringConst:
		return e, true
	case *optimizer.TypedStringLit:
		if x.Type == "varchar" { // compared as text
			return &optimizer.StringConst{Value: x.Value, Type: catalog.Type{Name: "text"}}, true
		}
	case *optimizer.CastExpr:
		// An explicit cast of a literal without a modifier is folded to a
		// Const at parse time, and eval_const_expressions folds the
		// operator's own coercion of it too (`n > cast(7 as bigint)` prints
		// `'7'::numeric`), so it is coerced like the bare literal
		// (M0146-0005cw).
		if x.Explicit && x.Typmod == 0 || x.TargetType == "float8" {
			if inner, ok := coercibleLiteral(x.Operand); ok {
				return inner, true
			}
		}
	case *optimizer.UnaryOp:
		if x.Op != parser.OpUnaryNeg {
			return nil, false
		}
		switch c := x.Operand.(type) {
		case *optimizer.IntegerConst:
			return &optimizer.IntegerConst{Value: -c.Value}, true
		case *optimizer.NumericConst:
			if strings.HasPrefix(c.Value, "-") {
				return nil, false
			}
			return &optimizer.NumericConst{Value: "-" + c.Value}, true
		}
	}
	return nil, false
}

// formatCoercedLiteralOperands renders a comparison or arithmetic operator
// whose one side is a literal the way PG prints it after parse analysis
// coerced the literal to the other side's type (make_op): `n = '6'::numeric`,
// `c = 'TN'::bpchar`, `t = 's'::text`; a varchar operand compares as text,
// `((f)::text = 'x'::text)`, and an integer operand against a decimal
// literal is itself cast, `((a)::numeric > 2.5)`. ok is false when neither
// side is a literal over a modelled type; the caller prints as before.
func formatCoercedLiteralOperands(x *optimizer.BinaryOp, reg *subPlanReg, qualify bool) (string, string, bool) {
	switch x.Op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe,
		parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv:
	case parser.OpContains, parser.OpContainedBy, parser.OpOverlap:
		return sameTypeLiteralOperand(x, reg, qualify)
	default:
		return "", "", false
	}
	// M0148-0001c3a6 (i): an explicitly cast integer literal against an
	// integer-family operand meets a cross-type operator of integer_ops
	// (int48eq, int24lt, int48pl, …), so no coercion applies and the Const
	// keeps its own type: `(tenthous = '3'::bigint)`, `(a = '1'::smallint)`.
	if l, r, ok := formatCrossIntLiteralOperands(x, reg, qualify); ok {
		return l, r, true
	}
	for i, side := range []optimizer.Expr{x.Left, x.Right} {
		c, isCollate := side.(*optimizer.CollateExpr)
		if !isCollate {
			continue
		}
		if _, isLit := coercibleLiteral(c.Operand); !isLit {
			continue
		}
		// The literal is a Const with that collation.
		plain := *x
		if i == 0 {
			plain.Left = c.Operand
		} else {
			plain.Right = c.Operand
		}
		l, r, ok := formatCoercedLiteralOperands(&plain, reg, qualify)
		if ok && i == 0 {
			l += constCollationText(c)
		} else if ok {
			r += constCollationText(c)
		}
		return l, r, ok
	}
	lit, litLeft := coercibleLiteral(x.Left)
	other := x.Right
	if !litLeft {
		var ok bool
		if lit, ok = coercibleLiteral(x.Right); !ok {
			return "", "", false
		}
		other = x.Left
	} else if _, both := coercibleLiteral(x.Right); both {
		return "", "", false
	}
	t, ok := optimizer.ExprResultType(other)
	if !ok && stringTypeName(other) == "text" {
		// A text-only function over a char(n) / varchar argument, which
		// pg_proc lookup cannot type without the implicit cast.
		t, ok = catalog.Type{Name: "text"}, true
	}
	if !ok || t.IsArray {
		return sameTypeLiteralOperand(x, reg, qualify)
	}
	otherText, litText, ok := coerceLiteralText(lit, t)
	if !ok {
		return sameTypeLiteralOperand(x, reg, qualify)
	}
	o := formatExprQual(other, reg, qualify)
	if otherText != "" {
		o = "(" + o + ")::" + otherText
	}
	if litLeft {
		return litText, o, true
	}
	return o, litText, true
}

// constCollationText is get_const_collation.
func constCollationText(c *optimizer.CollateExpr) string {
	if strings.EqualFold(c.CollationName, "default") {
		return ""
	}
	return " COLLATE " + pgQuoteIdent(c.CollationName)
}

// sameTypeLiteralOperand renders an operator whose literal of unknown type takes the
// type of the other operand.
func sameTypeLiteralOperand(x *optimizer.BinaryOp, reg *subPlanReg, qualify bool) (string, string, bool) {
	typeOf := func(e optimizer.Expr) catalog.Type { t, _ := optimizer.ExprResultType(e); return t }
	if lit, ok := unknownLiteralText(x.Right, typeOf(x.Left)); ok {
		return formatExprQual(x.Left, reg, qualify), lit, true
	}
	if lit, ok := unknownLiteralText(x.Left, typeOf(x.Right)); ok {
		return lit, formatExprQual(x.Right, reg, qualify), true
	}
	return "", "", false
}

// unknownLiteralText is get_const_expr for a literal of unknown type that was coerced
// to t. ok is false where the text depends on settings or on the catalogs.
func unknownLiteralText(e optimizer.Expr, t catalog.Type) (string, bool) {
	lit, ok := e.(*optimizer.StringConst)
	if !ok || !lit.IsUntyped() || lit.BitString {
		return "", false
	}
	pc := parsefunc.NewCatalog(nil)
	oid := pc.TypeOID(t)
	if oid == 0 {
		return "", false
	}
	name := pc.GoopgTypeName(oid)
	switch strings.TrimSuffix(name, "[]") {
	case "interval", "jsonb", "json", "bytea", "uuid", "inet", "cidr", "macaddr", "macaddr8", "pg_lsn", "tid", "xid", "xid8", "oid",
		"point", "lseg", "path", "box", "polygon", "line", "circle", "int4range", "int8range", "numrange", "int4multirange", "int8multirange", "nummultirange",
		"int2", "int4", "int8", "float4", "float8", "numeric", "text", "name", "bpchar", "bool":
	default:
		return "", false
	}
	c, err := evalConst(nil, optimizer.NewTypedConst(lit.Pos(), name, lit.Value, false), catalog.Type{Name: name}, false)
	if c == nil || err != nil {
		return "", false
	}
	return formatExprQual(c, nil, false), true
}

// formatCrossIntLiteralOperands renders `operand op CAST(int literal AS
// T)` (either side) where T and the operand's type are both integer types
// and differ: the literal is a Const of T, printed as get_const_expr does.
func formatCrossIntLiteralOperands(x *optimizer.BinaryOp, reg *subPlanReg, qualify bool) (string, string, bool) {
	intFam := func(name string) string {
		switch name {
		case "int2", "smallint":
			return "int2"
		case "int4", "int", "integer":
			return "int4"
		case "int8", "bigint":
			return "int8"
		}
		return ""
	}
	castLit := func(e optimizer.Expr) (*optimizer.CastExpr, string, bool) {
		// `-3::int8` is -(3::int8), which eval_const_expressions folds to
		// the Const '-3'::bigint.
		if u, isNeg := e.(*optimizer.UnaryOp); isNeg && u.Op == parser.OpUnaryNeg {
			if c, ok := u.Operand.(*optimizer.CastExpr); ok {
				if ic, isInt := c.Operand.(*optimizer.IntegerConst); isInt {
					neg := *c
					neg.Operand = &optimizer.IntegerConst{Value: -ic.Value}
					e = &neg
				}
			}
		}
		c, ok := e.(*optimizer.CastExpr)
		if !ok || !c.Explicit || c.Typmod != 0 {
			return nil, "", false
		}
		if _, isInt := c.Operand.(*optimizer.IntegerConst); !isInt {
			return nil, "", false
		}
		f := intFam(c.TargetType)
		return c, f, f != ""
	}
	c, fam, litLeft := castLit(x.Left)
	other := x.Right
	if !litLeft {
		var ok bool
		if c, fam, ok = castLit(x.Right); !ok {
			return "", "", false
		}
		other = x.Left
	}
	t, ok := optimizer.ExprResultType(other)
	if !ok || t.IsArray {
		return "", "", false
	}
	if of := intFam(t.Name); of == "" || of == fam {
		return "", "", false
	}
	typ, ok := castTypeName(c.TargetType, 0)
	if !ok {
		return "", "", false
	}
	litText, ok := castLiteralConstText(c.Operand, c.TargetType, 0, typ)
	if !ok {
		return "", "", false
	}
	o := formatExprQual(other, reg, qualify)
	if litLeft {
		return litText, o, true
	}
	return o, litText, true
}

// coerceLiteralText is get_const_expr's text for lit once coerced to t, plus
// the cast the other operand takes when the operator's input type differs
// from t (otherCast; "" for none).
func coerceLiteralText(lit optimizer.Expr, t catalog.Type) (otherCast, text string, ok bool) {
	name := t.Name
	if c, isStr := lit.(*optimizer.StringConst); isStr && !c.IsUntyped() && !c.BitString {
		// A text constant is not coerced: the operator is text's, and a bpchar
		// or varchar operand is cast to it.
		switch name {
		case "char", "character", "bpchar":
			if name == "bpchar" || len(t.Args) > 0 {
				return "text", quoteLiteral(c.Value) + "::text", true
			}
			return "", "", false
		case "text", "varchar", "character varying":
		default:
			return "", "", false
		}
	}
	switch name {
	case "int", "integer", "int4", "smallint", "int2", "bigint", "int8":
		switch c := lit.(type) {
		case *optimizer.IntegerConst:
			// int2/int4/int8 all have int4 cross-type operators: the
			// literal stays int4.
			return "", integerConstText(c), true
		case *optimizer.NumericConst:
			return "numeric", numericConstText(c.Value), true
		}
	case "numeric", "decimal":
		switch c := lit.(type) {
		case *optimizer.IntegerConst:
			return "", "'" + strconv.FormatInt(c.Value, 10) + "'::numeric", true
		case *optimizer.NumericConst:
			return "", numericConstText(c.Value), true
		}
	case "char", "character", "bpchar":
		if c, isStr := lit.(*optimizer.StringConst); isStr && (name == "bpchar" || len(t.Args) > 0) {
			return "", quoteLiteral(c.Value) + "::bpchar", true
		}
	case "text":
		if c, isStr := lit.(*optimizer.StringConst); isStr {
			return "", quoteLiteral(c.Value) + "::text", true
		}
	case "bytea":
		if c, isStr := lit.(*optimizer.StringConst); isStr && strings.HasPrefix(c.Value, `\x`) {
			return "", quoteLiteral(strings.ToLower(c.Value)) + "::bytea", true
		}
	case "money":
		// The unknown literal resolves to money (cash_in), printed through
		// cash_out: `(m = '$12.00'::money)`. M0149-0001k5.
		if c, isStr := lit.(*optimizer.StringConst); isStr {
			if cents, err := moneyCents(NewStringDatum(c.Value)); err == nil {
				return "", quoteLiteral(cash.Out(cents)) + "::money", true
			}
		}
	case "name":
		// The unknown literal resolves to name (namein), the operator is
		// name's own (nameeq / namelt …): `(stringu1 = 'TVAAAA'::name)`,
		// regress create_index / select. M0148-0001c3a1.
		if c, isStr := lit.(*optimizer.StringConst); isStr {
			return "", quoteLiteral(c.Value) + "::name", true
		}
	case "date":
		// date_in's value prints as date_out's ISO text (M0146-0005cw,
		// M0146-0005da: '2002-5-01' -> '2002-05-01'::date).
		if c, isStr := lit.(*optimizer.StringConst); isStr {
			if d, ok := canonicalISODateText(c.Value); ok {
				return "", quoteLiteral(d) + "::date", true
			}
		}
	case "varchar", "character varying":
		if c, isStr := lit.(*optimizer.StringConst); isStr {
			return "text", quoteLiteral(c.Value) + "::text", true
		}
	case "float4", "real", "float8", "double precision":
		// float4 has operators with float8, the preferred type of numbers.
		switch c := lit.(type) {
		case *optimizer.IntegerConst:
			return "", "'" + PGFloatOut(float64(c.Value), 64) + "'::double precision", true
		case *optimizer.NumericConst:
			if f, err := strconv.ParseFloat(c.Value, 64); err == nil {
				return "", "'" + PGFloatOut(f, 64) + "'::double precision", true
			}
		}
	case "uuid":
		if c, isStr := lit.(*optimizer.StringConst); isStr {
			return "", quoteLiteral(strings.ToLower(c.Value)) + "::uuid", true
		}
	}
	return "", "", false
}

// formatTextConcatExpr renders `a || b` over character operands the way PG
// deparses textcat / textanycat / anytextcat (M0146-0005dc): both sides are
// text, so a literal prints as the text Const, a char(n) / varchar operand
// shows its implicit `(x)::text`, and a scalar of another type the
// textanycat SQL function casts explicitly — `('store'::text ||
// (ssr.store_id)::text)`. At least one side must be character-typed (or a
// literal, or a nested text concatenation); anything else (array, jsonb,
// bytea, tsvector concatenation) declines and keeps the generic rendering.
func formatTextConcatExpr(x *optimizer.BinaryOp, reg *subPlanReg, qualify bool) (string, bool) {
	lk, rk, ok := textConcatKinds(x)
	if !ok {
		return "", false
	}
	side := func(e optimizer.Expr, k string) string {
		if c, isStr := e.(*optimizer.StringConst); isStr {
			return quoteLiteral(c.Value) + "::text"
		}
		s := formatExprQual(e, reg, qualify)
		if k != "text" {
			s = relabeledText(e, s)
		}
		return s
	}
	return "(" + side(x.Left, lk) + " || " + side(x.Right, rk) + ")", true
}

// textConcatKinds classifies the operands of a `||` node for
// formatTextConcatExpr: "lit" (string literal), "text", "varchar",
// "bpchar" (character types) or "scalar" (a type textanycat casts). ok is
// false when the node is not a text concatenation.
func textConcatKinds(x *optimizer.BinaryOp) (lk, rk string, ok bool) {
	if x.Op != parser.OpConcat {
		return "", "", false
	}
	kind := func(e optimizer.Expr) string {
		switch y := e.(type) {
		case *optimizer.StringConst:
			return "lit"
		case *optimizer.BinaryOp:
			if _, _, nested := textConcatKinds(y); nested {
				return "text"
			}
			return ""
		}
		if st := stringTypeName(e); st != "" {
			return st
		}
		if t, ok := optimizer.ExprResultType(e); ok && !t.IsArray {
			switch t.Name {
			case "int2", "int4", "int8", "smallint", "int", "integer", "bigint",
				"numeric", "decimal", "date", "float4", "float8":
				return "scalar"
			}
		}
		return ""
	}
	lk, rk = kind(x.Left), kind(x.Right)
	if lk == "" || rk == "" || (lk == "scalar" && rk == "scalar") {
		return "", "", false
	}
	return lk, rk, true
}

// likeOperatorNames are the pg_operator spellings of the LIKE family
// (textlike / bpcharlike / namelike and their negated and ILIKE
// siblings), which ruleutils.c prints for the OpExpr the parser built.
var likeOperatorNames = map[parser.OpCode]string{
	parser.OpLike:     "~~",
	parser.OpNotLike:  "!~~",
	parser.OpILike:    "~~*",
	parser.OpNotILike: "!~~*",

	parser.OpRegexMatch:    "~",
	parser.OpRegexIMatch:   "~*",
	parser.OpRegexNoMatch:  "!~",
	parser.OpRegexINoMatch: "!~*",
}

// formatLikeOpExpr renders a LIKE-family comparison the way PG deparses
// its OpExpr (M0146-0005db): `(c ~~ 'Unknown%'::text)`. Every operator of
// the family takes its pattern as text, so a literal pattern prints as the
// text Const make_op coerced it to, and a varchar operand on either side
// shows its implicit cast to text (bpchar and name have their own
// bpcharlike / namelike left operands and print bare). like_escape() is
// folded into the Const.
func formatLikeOpExpr(x *optimizer.BinaryOp, reg *subPlanReg, qualify bool) (string, bool) {
	op, ok := likeOperatorNames[x.Op]
	if !ok {
		return "", false
	}
	pattern := x.Right
	if _, esc := pattern.(*optimizer.LikeEscapePattern); esc {
		text, ok := optimizer.PatternConst(pattern)
		if !ok {
			return "", false
		}
		pattern = &optimizer.StringConst{Value: text}
	}
	side := func(e optimizer.Expr) string {
		if c, isStr := e.(*optimizer.StringConst); isStr {
			return quoteLiteral(c.Value) + "::text"
		}
		s := formatExprQual(e, reg, qualify)
		if stringTypeName(e) == "varchar" {
			s = relabeledText(e, s)
		}
		return s
	}
	return "(" + side(x.Left) + " " + op + " " + side(pattern) + ")", true
}

// textOnlyFuncs take their first argument as text only (pg_proc has no
// bpchar or varchar overload), so a char(n) / varchar argument reaches them
// through an implicit cast that EXPLAIN shows.
var textOnlyFuncs = map[string]bool{
	"substr": true, "substring": true, "upper": true, "lower": true, "initcap": true,
}

// literalArgIsText reports whether argument i of fc, a string literal,
// resolves to a text parameter: every PG 18 built-in overload of fc's name
// with fc's arity whose parameters accept the other arguments' known types
// (polymorphic parameters accept anything; an argument of unknown static
// type or another literal constrains nothing) declares text at i — the
// candidate set func_select_candidate narrows to (parse_func.c). No
// candidate, or candidates that disagree, leaves the literal unlabelled.
func literalArgIsText(fc *optimizer.FuncCall, i int) bool {
	sigs := catalog.BuiltinProcSignatures(fc.Name)
	if len(sigs) == 0 {
		return false
	}
	found := false
	for _, sig := range sigs {
		if len(sig) != len(fc.Args) {
			continue
		}
		ok := true
		for j, a := range fc.Args {
			if j == i {
				continue
			}
			if _, lit := a.(*optimizer.StringConst); lit {
				continue
			}
			t, known := optimizer.ExprResultType(a)
			if !known || t.Name == "" {
				continue
			}
			if !procParamAccepts(sig[j], t) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if sig[i] != "text" {
			return false
		}
		found = true
	}
	return found
}

// procParamAccepts reports whether a pg_proc parameter typname accepts an
// argument of static type t (exact type, or a polymorphic parameter).
func procParamAccepts(param string, t catalog.Type) bool {
	if strings.HasPrefix(param, "any") || param == "record" {
		return true
	}
	want := param
	isArr := strings.HasPrefix(param, "_")
	if isArr {
		want = param[1:]
	}
	if isArr != t.IsArray {
		return false
	}
	return want == t.Name || catalog.SameBuiltinType(want, t.Name)
}

// stringTypeName classifies e's static type as "varchar", "bpchar" or
// "text" ("" for anything else or an unresolvable type).
func stringTypeName(e optimizer.Expr) string {
	if f, ok := e.(*optimizer.FuncCall); ok && textOnlyFuncs[strings.ToLower(f.Name)] {
		return "text"
	}
	if b, ok := e.(*optimizer.BinaryOp); ok {
		// A text concatenation (textcat / textanycat) yields text.
		if _, _, isCat := textConcatKinds(b); isCat {
			return "text"
		}
	}
	t, ok := optimizer.ExprResultType(e)
	if !ok || t.IsArray {
		return ""
	}
	switch t.Name {
	case "varchar", "character varying":
		return "varchar"
	case "text":
		return "text"
	case "bpchar":
		return "bpchar"
	case "char", "character":
		if len(t.Args) > 0 {
			return "bpchar"
		}
	}
	return ""
}

// formatConvertedOperands renders an operator the way make_op resolves it: an
// operand of another type than the operator's input type is converted, and
// get_oper_expr shows that (`((ss_quantity)::numeric * ss_sales_price)`,
// `((ss1.ca_county)::text = (ws2.ca_county)::text)`, `((c)::text = t)` of a
// char(n) and a text). Literals are formatCoercedLiteralOperands' case.
func formatConvertedOperands(x *optimizer.BinaryOp, reg *subPlanReg, qualify bool) (string, string, bool) {
	switch x.Op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe,
		parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
	default:
		return "", "", false
	}
	c := parsefunc.NewCatalog(nil)
	typeOf := func(e optimizer.Expr) uint32 {
		e = optimizer.BelowComparedCast(e)
		if lit, ok := e.(*optimizer.StringConst); ok && lit.IsUntyped() {
			return 0
		}
		switch stringTypeName(e) {
		case "text":
			return parsefunc.TextOID
		case "varchar":
			return parsefunc.VarcharOID
		case "bpchar":
			return parsefunc.BpcharOID
		}
		t, ok := optimizer.ExprResultType(e)
		if !ok || t.IsArray {
			return 0
		}
		return c.TypeOID(t)
	}
	lt, rt := typeOf(x.Left), typeOf(x.Right)
	if lt == 0 || rt == 0 || lt == parsefunc.UnknownOID || rt == parsefunc.UnknownOID {
		return "", "", false
	}
	li, ri, ok := c.InputTypes(x.Op.String(), lt, rt)
	if !ok || li == lt && ri == rt {
		return "", "", false
	}
	operand := func(e optimizer.Expr, from, to uint32) string {
		if from == to {
			return formatExprQual(e, reg, qualify)
		}
		if lit, ok := e.(*optimizer.IntegerConst); ok {
			return "'" + strconv.FormatInt(lit.Value, 10) + "'::" + c.FormatTypeWithTypemod(to)
		}
		if to == parsefunc.OIDOID && reg != nil && reg.regOID != nil {
			if cast, ok := e.(*optimizer.CastExpr); ok {
				if lit, ok := cast.Operand.(*optimizer.StringConst); ok {
					if oid, ok := reg.regOID(cast.TargetType, lit.Value); ok {
						return "'" + strconv.FormatUint(uint64(oid), 10) + "'::oid"
					}
				}
			}
		}
		return "(" + formatExprQual(e, reg, qualify) + ")::" + c.FormatTypeWithTypemod(to)
	}
	return operand(x.Left, lt, li), operand(x.Right, rt, ri), true
}

// relabeledText shows the cast of e, printed as s, to text. A constant is relabeled itself.
func relabeledText(e optimizer.Expr, s string) string {
	if lit, ok := e.(*optimizer.TypedStringLit); ok && lit.Type == "varchar" {
		return quoteLiteral(lit.Value) + "::text"
	}
	return "(" + s + ")::text"
}

// nullConstTypeLabel is format_type's name for a typed NULL Const of t, or
// "" for a type this does not model. A type modifier never shows: the
// CASE's results are coerced to the common type with typmod -1
// (coerce_to_common_type), so a `numeric(7,2)` THEN column still labels
// its NULL `NULL::numeric` (TPC-DS Q43, M0146-0042).
func nullConstTypeLabel(t catalog.Type) string {
	if t.IsArray {
		return literalTypeName(strings.TrimSuffix(t.Name, "[]") + "[]")
	}
	switch t.Name {
	case "", optimizer.UnknownTypeName:
		return ""
	case "numeric", "decimal":
		return "numeric"
	case "int", "int4", "integer":
		return "integer"
	case "int8", "bigint":
		return "bigint"
	case "int2", "smallint":
		return "smallint"
	case "text":
		return "text"
	case "bool", "boolean":
		return "boolean"
	case "float8", "double precision":
		return "double precision"
	case "date":
		return "date"
	// format_type(type, -1) spellings, checked against PG 18.3's
	// `CASE ... ELSE NULL::<type> END`: blank-padded char without a typmod
	// is the internal name bpchar (TPC-DS Q36/Q86/Q70's i_category CASE).
	case "char", "bpchar", "character":
		return "bpchar"
	case "varchar", "character varying":
		return "character varying"
	case "float4", "real":
		return "real"
	case "timestamp", "timestamp without time zone":
		return "timestamp without time zone"
	case "timestamptz", "timestamp with time zone":
		return "timestamp with time zone"
	}
	return literalTypeName(t.Name)
}

// explicitCastText is get_coercion_expr for a cast written in the query
// (M0146-0005cw): a literal operand was folded into a Const of the target
// type at parse time and prints as `'5'::numeric(15,4)`; any other operand
// prints as `(arg)::type`, with format_type_with_typemod's name. A cast to
// the operand's own type with no modifier is no node in PG (coerce_type
// returns the input), so it prints nothing. ok is false for a target this
// does not name, and the caller prints the operand as before.
// rowFieldText is the text of an element of ROW(...), whose constants show their types.
func rowFieldText(e optimizer.Expr, reg *subPlanReg, qualify bool) string {
	text := formatExprQual(e, reg, qualify)
	typ := ""
	switch x := e.(type) {
	case *optimizer.TypedStringLit:
		typ = x.Type
	case *optimizer.StringConst:
		typ = x.Type.Name
	case *optimizer.CastExpr:
		if _, ok := x.Operand.(*optimizer.StringConst); ok {
			typ = x.TargetType
		}
	}
	if typ == "text" && strings.HasSuffix(text, "'") {
		text += "::text"
	}
	return text
}

func explicitCastText(x *optimizer.CastExpr, reg *subPlanReg, qualify bool) (string, bool) {
	typ, ok := castTypeName(x.TargetType, x.Typmod)
	if !ok {
		return explicitExprCastText(x, reg, qualify)
	}
	if x.Typmod == 0 {
		if src, ok := optimizer.ExprResultType(x.Operand); ok && !src.IsArray && len(src.Args) == 0 {
			if same, ok2 := castTypeName(src.Name, 0); ok2 && same == typ {
				return formatExprQual(x.Operand, reg, qualify), true
			}
		}
	}
	if in, ok := x.Operand.(*optimizer.CastExpr); ok && x.IsArrayLength() {
		if _, isLit := coercibleLiteral(in.Operand); isLit {
			if v, err := evalExpr(x, nil, &Context{}); err == nil { // the planner has folded it
				return quoteLiteral(v.StringValue()) + "::" + typ, true
			}
		}
	}
	if lit, isLit := coercibleLiteral(x.Operand); isLit {
		return castLiteralConstText(lit, x.TargetType, x.Typmod, typ)
	}
	// M0146-0129: `NULL::boolean` is a NULL Const of the target type after
	// parse analysis; get_const_expr prints it `NULL::boolean`, unwrapped.
	if _, isNull := x.Operand.(*optimizer.NullConst); isNull {
		return "NULL::" + typ, true
	}
	return "(" + formatExprQual(x.Operand, reg, qualify) + ")::" + typ, true
}

// explicitExprCastText is get_coercion_expr for an explicit cast of a
// non-constant expression to a type castTypeName has no arm for:
// `(expr)::type` with format_type's name, e.g. the
// `(((i)::text || '/'::text))::pg_lsn` of regress pg_lsn (M0150-0145). A
// cast to the operand's own type is no node (coerce_type returns the input
// unchanged), and constants keep their own paths (ok false).
func explicitExprCastText(x *optimizer.CastExpr, reg *subPlanReg, qualify bool) (string, bool) {
	if x.Typmod != 0 || x.TargetType == "" || x.TargetType == optimizer.UnknownTypeName {
		return "", false
	}
	switch x.Operand.(type) {
	case *optimizer.StringConst, *optimizer.NullConst:
		return "", false
	}
	if _, isLit := coercibleLiteral(x.Operand); isLit {
		return "", false
	}
	src, ok := optimizer.ExprResultType(x.Operand)
	if !ok || src.Name == "" || src.Name == optimizer.UnknownTypeName || src.IsArray == strings.HasSuffix(x.TargetType, "[]") && strings.TrimSuffix(x.TargetType, "[]") == src.Name {
		return "", false
	}
	return "(" + formatExprQual(x.Operand, reg, qualify) + ")::" + literalTypeName(x.TargetType), true
}

// castLiteralConstText is get_const_expr for a literal parse analysis
// folded into a Const of the cast's target type: int4 bare unless negative,
// int8/int2 labelled, numeric rescaled to its typmod and printed bare when
// it has a decimal point (labelled when it carries a typmod: `5.00::
// numeric(10,2)`), anything else quoted and labelled.
func castLiteralConstText(lit optimizer.Expr, target string, typmod int64, typ string) (string, bool) {
	var v string
	switch c := lit.(type) {
	case *optimizer.IntegerConst:
		v = strconv.FormatInt(c.Value, 10)
	case *optimizer.NumericConst:
		v = c.Value
	case *optimizer.StringConst:
		v = c.Value
	}
	switch target {
	case "int", "int4", "integer":
		if ic, ok := lit.(*optimizer.IntegerConst); ok {
			return intConstText(ic.Value), true
		}
		return "", false
	case "numeric", "decimal":
		if _, isStr := lit.(*optimizer.StringConst); isStr {
			return "", false
		}
		if typmod >= 1<<16 {
			r, ok := new(big.Rat).SetString(v)
			if !ok {
				return "", false
			}
			v = r.FloatString(int(typmod & 0xffff))
		}
		if v != "" && v[0] >= '0' && v[0] <= '9' && strings.ContainsAny(v, ".eE") {
			if typmod > 0 {
				return v + "::" + typ, true
			}
			return v, true
		}
		return quoteLiteral(v) + "::" + typ, true
	case "date":
		d, ok := canonicalISODateText(v)
		if !ok {
			return "", false
		}
		v = d
	case "bool", "boolean":
		return "", false
	case "timestamp", "timestamp without time zone":
		// The literal is a Const of the target type, printed by timestamp_out
		// after its precision was applied.
		if ts, err := parseCopyTimestampZoneSession(v, tsZoneModeForType("timestamp"), ""); err == nil {
			d := NewTimeDatum(ts)
			prec := int64(-1)
			switch {
			case typmod == -1:
				prec = 0
			case typmod > 0:
				prec = typmod
			}
			v = misc.FormatTimestamp(roundTimestampDatumToPrecision(d, prec).TimeValue(), "ISO", "MDY")
		}
	}
	return quoteLiteral(v) + "::" + typ, true
}

// fractionalCastTypeName is format_type_with_typemod's spelling of a time or
// timestamp type with a precision: `timestamp(0) without time zone`. A typmod of
// -1 is the cast encoding of precision 0.
func fractionalCastTypeName(name string, typmod int64) (string, bool) {
	if typmod == -1 {
		typmod = 0
	}
	var base, zone string
	switch name {
	case "timestamp", "timestamp without time zone":
		base, zone = "timestamp", "without"
	case "timestamptz", "timestamp with time zone":
		base, zone = "timestamp", "with"
	case "time", "time without time zone":
		base, zone = "time", "without"
	case "timetz", "time with time zone":
		base, zone = "time", "with"
	default:
		return "", false
	}
	return fmt.Sprintf("%s(%d) %s time zone", base, typmod, zone), true
}

// castTypeName is format_type_with_typemod's spelling for the cast targets
// TPC-DS and the regress plans use. numeric's typmod is goopg's
// encodeTypmod packing: precision<<16|scale, or a bare precision.
func castTypeName(name string, typmod int64) (string, bool) {
	if elem, isArray := strings.CutSuffix(name, "[]"); isArray && typmod != 0 {
		t, ok := castTypeName(elem, typmod)
		return t + "[]", ok
	}
	switch name {
	case "numeric", "decimal":
		switch {
		case typmod >= 1<<16:
			return fmt.Sprintf("numeric(%d,%d)", typmod>>16, int16(typmod)), true
		case typmod > 0:
			return fmt.Sprintf("numeric(%d)", typmod), true
		}
		return "numeric", true
	case "varchar", "character varying":
		if typmod > 0 {
			return fmt.Sprintf("character varying(%d)", typmod), true
		}
		return "character varying", true
	case "bpchar", "char", "character":
		if typmod > 0 {
			return fmt.Sprintf("character(%d)", typmod), true
		}
		return "bpchar", true
	}
	if typmod != 0 {
		return fractionalCastTypeName(name, typmod)
	}
	switch name {
	case "int", "int4", "integer":
		return "integer", true
	case "int8", "bigint":
		return "bigint", true
	case "int2", "smallint":
		return "smallint", true
	case "float8", "double precision":
		return "double precision", true
	case "float4", "real":
		return "real", true
	case "text":
		return "text", true
	case "date":
		return "date", true
	case "int4range", "int8range", "numrange", "daterange", "tsrange", "tstzrange",
		"int4multirange", "int8multirange", "nummultirange", "datemultirange", "tsmultirange", "tstzmultirange":
		return name, true
	case "bool", "boolean":
		return "boolean", true
	case "timestamp":
		return "timestamp without time zone", true
	case "timestamptz":
		return "timestamp with time zone", true
	case "regclass", "regproc", "regprocedure", "regoper", "regoperator", "regtype", "regnamespace",
		"regrole", "regconfig", "regdictionary", "regcollation":
		return name, true
	}
	return "", false
}

// numericConstText is get_const_expr's numeric arm: a value that starts
// with a digit and holds a decimal point prints bare, anything else (an
// integer, a negative) is quoted and labelled. An exponent literal is
// normalised by numeric_out first, which this does not model.
func numericConstText(v string) string {
	if strings.ContainsAny(v, "eE") {
		return v
	}
	if v != "" && v[0] >= '0' && v[0] <= '9' && strings.Contains(v, ".") {
		return v
	}
	return "'" + v + "'::numeric"
}

func quoteLiteral(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// inListArrayConst renders an all-literal IN list as the array Const PG
// folds it to: `'{e1,e2}'::type[]`, the element type being the common
// type select_common_type picks for the column and the literals. cast is
// the column's coercion when the operator works on another type (a
// varchar column compares as text). ok is false for any list this does
// not model (a NULL or non-literal element, an unmodelled type), and the
// caller keeps its element-list rendering.
func inListArrayConst(lt catalog.Type, list []optimizer.Expr) (cast, lit string, ok bool) {
	// An empty list prints `'{}'::type[]` (M0148-0001c3a4 (i)).
	if lt.IsArray {
		return "", "", false
	}
	// M0148-0001c3a6 (i): an OR of `col = 3::int8` arms converted to an array
	// (match_orclause_to_indexcol) is an array of the Consts' own type,
	// `'{3,42}'::bigint[]`, compared by the cross-type operator.
	if t, vals, ok := sameTypeIntCastList(list); ok {
		return "", "'{" + strings.Join(vals, ",") + "}'::" + t + "[]", true
	}
	elems := make([]string, len(list))
	ints := func(wide bool) bool {
		for i, e := range list {
			// A NULL element is printed as NULL inside the array literal
			// (`'{9,3,NULL}'::integer[]`, M0148-0001c3a4 (i)).
			if _, isNull := e.(*optimizer.NullConst); isNull {
				elems[i] = "NULL"
				continue
			}
			ic, isInt := e.(*optimizer.IntegerConst)
			if !isInt {
				return false
			}
			if !wide && (ic.Value > math.MaxInt32 || ic.Value < math.MinInt32) {
				return false
			}
			elems[i] = strconv.FormatInt(ic.Value, 10)
		}
		return true
	}
	strs := func() bool {
		for i, e := range list {
			if _, isNull := e.(*optimizer.NullConst); isNull {
				elems[i] = "NULL"
				continue
			}
			sc, isStr := e.(*optimizer.StringConst)
			if !isStr {
				return false
			}
			elems[i] = arrayOutElem(sc.Value)
		}
		return true
	}
	// Catalog spellings vary with how the column was declared (`int`,
	// `char(5)`); a bare `char` is PG's internal "char" type, not bpchar.
	name := lt.Name
	switch name {
	case "int", "integer":
		name = "int4"
	case "smallint":
		name = "int2"
	case "bigint":
		name = "int8"
	case "decimal":
		name = "numeric"
	case "character varying":
		name = "varchar"
	case "char", "character":
		if len(lt.Args) == 0 {
			lit, ok = sameTypeArrayConst(lt, list)
			return "", lit, ok
		}
		name = "bpchar"
	}
	// An integer column against a decimal literal resolves to numeric
	// (select_common_type), and the column is cast: `(a)::numeric`.
	if name == "int2" || name == "int4" || name == "int8" {
		for _, e := range list {
			if _, isNum := e.(*optimizer.NumericConst); isNum {
				name, cast = "numeric", "numeric"
				break
			}
		}
	}
	if name == "varchar" || name == "bpchar" || name == "text" {
		if t, literals := castLiterals(list); t != "" {
			if name = t; t == "text" && lt.Name != "text" {
				cast = "text"
			}
			list = literals
		}
	}
	var typ string
	switch name {
	case "int2", "int4":
		if !ints(false) {
			return "", "", false
		}
		typ = "integer"
	case "int8":
		if !ints(true) {
			return "", "", false
		}
		typ = "bigint"
	case "numeric":
		for i, e := range list {
			switch c := e.(type) {
			case *optimizer.NullConst:
				elems[i] = "NULL"
			case *optimizer.IntegerConst:
				elems[i] = strconv.FormatInt(c.Value, 10)
			case *optimizer.NumericConst:
				elems[i] = c.Value
			default:
				return "", "", false
			}
		}
		typ = "numeric"
	case "float4", "float8", "real", "double precision":
		bits := 64
		if typ = "double precision"; name == "float4" || name == "real" {
			typ, bits = "real", 32
		}
		for i, e := range list {
			value := ""
			if lit, isLit := coercibleLiteral(e); isLit {
				switch c := lit.(type) {
				case *optimizer.IntegerConst:
					value = strconv.FormatInt(c.Value, 10)
				case *optimizer.NumericConst:
					value = c.Value
				}
			}
			if t, typed := e.(*optimizer.TypedStringLit); typed && (t.Type == "float8" || t.Type == "float4") {
				value = t.Value
			}
			f, err := strconv.ParseFloat(value, bits)
			if err != nil {
				lit, ok = sameTypeArrayConst(lt, list)
				return "", lit, ok
			}
			elems[i] = PGFloatOut(f, bits)
		}
	case "text":
		if !strs() {
			return "", "", false
		}
		typ = "text"
	case "varchar":
		if !strs() {
			return "", "", false
		}
		cast, typ = "text", "text"
	case "bpchar":
		if !strs() {
			return "", "", false
		}
		typ = "bpchar"
	case "date":
		for i, e := range list {
			var text string
			switch c := e.(type) {
			case *optimizer.StringConst:
				text = c.Value
			case *optimizer.TypedStringLit:
				text = c.Value
			default:
				return "", "", false
			}
			d, ok := canonicalISODateText(text)
			if !ok {
				return "", "", false
			}
			elems[i] = d
		}
		typ = "date"
	default:
		lit, ok = sameTypeArrayConst(lt, list)
		return "", lit, ok
	}
	if len(list) == 1 {
		if _, isNull := list[0].(*optimizer.NullConst); isNull {
			// `= ANY (NULL)` is a NULL array, not an array holding NULL.
			return cast, "NULL::" + typ + "[]", true
		}
	}
	body := "{" + strings.Join(elems, ",") + "}"
	return cast, "'" + strings.ReplaceAll(body, "'", "''") + "'::" + typ + "[]", true
}

// castLiterals are the literals of a list of 'x'::text or 'x'::bpchar, and that type.
func castLiterals(list []optimizer.Expr) (typ string, literals []optimizer.Expr) {
	for _, e := range list {
		if _, isNull := e.(*optimizer.NullConst); isNull {
			literals = append(literals, e)
			continue
		}
		t := ""
		lit, isCast := e.(*optimizer.TypedStringLit)
		if isCast {
			t = lit.Type
			literals = append(literals, &optimizer.StringConst{Value: lit.Value})
		} else if c, ok := e.(*optimizer.CastExpr); ok && c.Typmod == 0 {
			t = c.TargetType
			literals = append(literals, c.Operand)
		}
		if t != "text" && t != "bpchar" || typ != "" && typ != t {
			return "", nil
		}
		typ = t
	}
	return typ, literals
}

// sameTypeArrayConst renders constants of the type lt as one array Const. The text
// of an element and the name of the type are those of the single constant,
// `'1 day'::interval`.
func sameTypeArrayConst(lt catalog.Type, list []optimizer.Expr) (string, bool) {
	pc := parsefunc.NewCatalog(nil)
	oid := pc.TypeOID(lt)
	if len(list) == 0 || lt.Name == "" {
		return "", false
	}
	if oid == 0 {
		return userTypeArrayConst(lt, list)
	}
	typ := ""
	switch lt.Name {
	case "name", "oid":
		typ = lt.Name
	case "char":
		typ = `"char"`
	}
	own := typ
	elems := make([]string, len(list))
	for i, e := range list {
		if _, isNull := e.(*optimizer.NullConst); isNull {
			elems[i] = "NULL"
			continue
		}
		if own != "" {
			switch c := literalOf(e).(type) {
			case *optimizer.IntegerConst:
				if own != "oid" {
					return "", false
				}
				elems[i] = strconv.FormatInt(c.Value, 10)
				continue
			case *optimizer.StringConst:
				if own != "oid" {
					elems[i] = arrayOutElem(c.Value)
					continue
				}
			}
		}
		text, ok := unknownLiteralText(e, lt)
		if !ok {
			switch literalOf(e).(type) {
			case *optimizer.StringConst, *optimizer.TypedStringLit:
			default:
				return "", false
			}
			if t, known := optimizer.ExprResultType(e); !known || pc.TypeOID(t) != oid {
				return "", false
			}
			text = formatExprQual(e, nil, false)
		}
		at := strings.LastIndex(text, "'::")
		if at < 1 || text[0] != '\'' {
			return "", false
		}
		if t := text[at+3:]; typ == "" {
			typ = t
		} else if typ != t {
			return "", false
		}
		elems[i] = arrayOutElem(strings.ReplaceAll(text[1:at], "''", "'"))
	}
	if typ == "" {
		return "", false
	}
	return quoteLiteral("{"+strings.Join(elems, ",")+"}") + "::" + typ + "[]", true
}

// userTypeArrayConst is sameTypeArrayConst for constants of a user's type.
func userTypeArrayConst(lt catalog.Type, list []optimizer.Expr) (string, bool) {
	typ := ""
	elems := make([]string, len(list))
	for i, e := range list {
		if _, isNull := e.(*optimizer.NullConst); isNull {
			elems[i] = "NULL"
			continue
		}
		switch literalOf(e).(type) {
		case *optimizer.StringConst, *optimizer.TypedStringLit:
		default:
			return "", false
		}
		t, known := optimizer.ExprResultType(e)
		if !known || t.Name != lt.Name || t.IsArray {
			return "", false
		}
		text := formatExprQual(e, nil, false)
		at := strings.LastIndex(text, "'::")
		if at < 1 || text[0] != '\'' || typ != "" && typ != text[at+3:] {
			return "", false
		}
		typ = text[at+3:]
		elems[i] = arrayOutElem(strings.ReplaceAll(text[1:at], "''", "'"))
	}
	if typ == "" {
		return "", false
	}
	return quoteLiteral("{"+strings.Join(elems, ",")+"}") + "::" + typ + "[]", true
}

// literalOf is the literal below an implicit cast or that of a typed constant.
func literalOf(e optimizer.Expr) optimizer.Expr {
	if c, ok := e.(*optimizer.CastExpr); ok && (!c.Explicit || c.SourceType == optimizer.UnknownTypeName) {
		return c.Operand
	}
	return e
}

// arrayOutElem quotes one element the way array_out does: double quotes
// around an empty string, a case-insensitive NULL, or any element holding
// a quote, backslash, brace, comma or array_isspace character, with `"`
// and `\` backslash-escaped inside.
func arrayOutElem(v string) string {
	need := v == "" || strings.EqualFold(v, "NULL")
	for _, r := range v {
		switch r {
		case '"', '\\', '{', '}', ',', ' ', '\t', '\n', '\r', '\v', '\f':
			need = true
		}
	}
	if !need {
		return v
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range v {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// canonicalISODateText is date_out's ISO text for a date literal written
// year-first with a four-digit year and one- or two-digit month and day
// ('2002-5-01' -> '2002-05-01'). That form reads the same under every
// DateStyle field order, so the folded Const's text does not depend on the
// session; any other spelling declines and keeps the caller's text.
func canonicalISODateText(v string) (string, bool) {
	if isCanonicalISODate(v) {
		return v, true
	}
	if len(v) < 8 || len(v) > 10 || v[4] != '-' {
		return "", false
	}
	t, err := time.Parse("2006-1-2", v)
	if err != nil {
		return "", false
	}
	return t.Format("2006-01-02"), true
}

// isCanonicalISODate reports whether v is already date_out's ISO text
// (YYYY-MM-DD), so the array element prints unchanged.
func isCanonicalISODate(v string) bool {
	if len(v) != 10 || v[4] != '-' || v[7] != '-' {
		return false
	}
	_, err := time.Parse("2006-01-02", v)
	return err == nil
}

// schemaColumnNames returns the names of n's output columns,
// or nil when the node doesn't expose a schema (Insert/Update/
// Delete operators run for side effects and have empty Output).
// explainOutputNames is the VERBOSE `Output:` list: the node's output column
// names, each qualified by its relation when show_plan_tlist's rule says so —
// `useprefix = es->rtable_size > 1` (explain.c; VERBOSE itself does not force
// it, unlike quals and keys). Only a column that still carries its source
// binding (a plain relation column) is qualified; computed outputs keep their
// name. M0148-0001f.
func explainOutputNames(n optimizer.Node, reg *subPlanReg) []string {
	if scan, ok := n.(*optimizer.ForeignScan); ok && scan.Operation != optimizer.ForeignSelect {
		return nil // show_plan_tlist: a direct modification only passes RETURNING on
	}
	names := schemaColumnNames(n)
	if reg == nil {
		return names
	}
	qualify := reg.names().qualifyTlist()
	if txt, ok := reg.targetList(n, qualify); ok {
		return txt
	}
	if txt, ok := treeReturningOutput(n, reg, qualify); ok {
		return txt
	}
	if txt, ok := foreignGroupingOutput(n, reg, qualify); ok {
		return txt
	}
	if txt, ok := lockedOutput(n, reg, qualify); ok {
		if so, isSetOp := n.(*optimizer.SetOp); isSetOp && setOpRendersAsAppend(so) {
			return nil
		}
		return txt
	}
	if txt, ok := placedOutput(n, reg, qualify); ok {
		return txt
	}
	// show_plan_tlist (explain.c): "The tlist of an Append isn't real
	// helpful, so suppress it" — likewise MergeAppend (M0148-0001f1).
	if so, ok := n.(*optimizer.SetOp); ok && setOpRendersAsAppend(so) {
		return nil
	}
	// M0149-0001h1a78d: a SELECT-list ProjectSet's targetlist is its SRF
	// calls (plus, under a Result, the input columns the Result reads).
	if ps, ok := n.(*optimizer.ProjectSet); ok && projectSetSelectList(ps) {
		psOut, _ := projectSetVerboseLists(ps, reg, qualify)
		return psOut
	}
	// A Sort / Limit over that ProjectSet (or the Result above it) passes its
	// entries through as OUTER_VARs: each non-Var referent parenthesised.
	if child := explainPassThroughChild(n); child != nil {
		// Through further pass-through nodes (Limit over Sort): each
		// re-references the same entries.
		for c := explainPassThroughChild(skipProjectsAndFilters(child)); c != nil; c = explainPassThroughChild(skipProjectsAndFilters(child)) {
			child = c
		}
		if ps, ok := skipProjectsAndFilters(child).(*optimizer.ProjectSet); ok && projectSetSelectList(ps) && len(ps.Output()) == len(names) {
			if txt := projectSetPassThroughNames(ps, reg, qualify); len(txt) == len(names) {
				return txt
			}
		}
	}
	if txt, ok := explainScanProjectionOutput(n, reg, qualify); ok {
		return txt
	}
	if txt, ok := explainAppendMemberOutput(n, reg, qualify); ok {
		return txt
	}
	// A Sort / Incremental Sort / Limit evaluates nothing: each output column
	// is an OUTER_VAR into the child's targetlist, deparsed through it as
	// get_special_variable does. Over an Aggregate that is the Agg's own
	// targetlist entry — a grouping column prints as its Var, an aggregate as
	// `(sum((x.x + y.y)))`, parenthesised as any non-Var referent (the Sort
	// Key line resolves its keys the same way). Other children keep the
	// column names: goopg's narrowing placeholders and substituted tableoid
	// constants are not PG targetlist entries.
	// The Agg's targetlist is the SELECT list: create_plan folds the
	// projection into the projection-capable Agg, so its order and its
	// computed expressions are the select list's (`sum((x.x + y.y)), y.y`),
	// and every pass-through node above it references those entries
	// (`(sum((x.x + y.y))), y.y`). goopg keeps that projection in an
	// EXPLAIN-invisible Project above the Agg / Sort chain; render the chain
	// from it.
	if txt, ok := explainAggProjectionOutput(n, reg, qualify); ok {
		return txt
	}
	if child := explainPassThroughChild(n); child != nil {
		if agg := childAggregateThroughFilters(child); agg != nil && agg.GroupingSets == nil {
			out := child.Output()
			if len(out) == len(names) {
				for i, c := range out {
					col := &optimizer.ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
					e, hit := aggOutputKeyExpr(col, agg, reg, qualify)
					if !hit {
						continue
					}
					txt := partialAggPrefix(agg, i) + formatExprQual(e, reg, qualify)
					if _, isVar := e.(*optimizer.ColumnRef); !isVar {
						txt = "(" + txt + ")"
					}
					names[i] = txt
				}
			}
			return names
		}
	}
	// An Aggregate's targetlist is its grouping columns and aggregate calls:
	// show_plan_tlist deparses each (`s2.s2, sum((s1.s1 + s2.s2))`), where
	// the output schema only names them (`s2, sum`). aggOutputKeyExpr is the
	// same resolution the Sort Key above an aggregate already uses.
	if agg, ok := n.(*optimizer.Aggregate); ok && agg.GroupingSets == nil {
		out := n.Output()
		for i := range out {
			col := &optimizer.ColumnRef{Index: i, Name: out[i].Name, Type: out[i].Type}
			if e, hit := aggOutputKeyExpr(col, agg, reg, qualify); hit {
				names[i] = partialAggPrefix(agg, i) + formatExprQual(e, reg, qualify)
			}
		}
		return names
	}
	for i, c := range n.Output() {
		names[i] = reg.names().columnIn(n, c.SourceTableIdx, c.Name, false)
	}
	if !qualify {
		return foreignTarget(n, names)
	}
	for i, c := range n.Output() {
		if c.SourceTableIdx == 0 {
			// A subquery output (no relation of its own): ruleutils deparses
			// the OUTER/INNER Var through the child plan's targetlist down to
			// the expression that computes it (M0148-0001f2).
			if txt, ok := explainDeparseThroughChildren(n, i, reg, qualify); ok {
				names[i] = txt
			}
			continue
		}
		names[i] = reg.names().columnIn(n, c.SourceTableIdx, c.Name, true)
	}
	return foreignTarget(n, names)
}

// foreignTarget leaves the columns out that a foreign scan returns as NULL or
// reads for its own filter only.
func foreignTarget(n optimizer.Node, names []string) []string {
	scan, ok := n.(*optimizer.ForeignScan)
	if !ok || len(scan.Above) != len(names) {
		return names
	}
	var out []string
	for i, name := range names {
		if scan.Above[i] {
			out = append(out, name)
		}
	}
	return out
}

// explainDeparseThroughChildren is get_special_variable for an output
// column that names no relation — a column of a subquery PG's
// trivial_subqueryscan removed. It walks column idx of n down through joins
// (the side holding it), pass-through nodes and renaming Projects to the
// node that computes it; an Aggregate there yields its grouping expression or
// aggregate call, deparsed and parenthesised when not a plain Var, as PG
// prints `s2.s2, (sum((s1.s1 + s2.s2)))` above a lateral aggregate subquery
// (aggregates.sql). Any other shape — a kept Subquery Scan (PG prints the
// RTE alias there), an expression target, grouping sets — reports false.
func explainDeparseThroughChildren(n optimizer.Node, idx int, reg *subPlanReg, qualify bool) (string, bool) {
	for depth := 0; n != nil && idx >= 0 && depth < 64; depth++ {
		switch p := n.(type) {
		case *optimizer.Join:
			if p.Left == nil || p.Right == nil {
				return "", false
			}
			lw, rw := len(p.Left.Output()), len(p.Right.Output())
			if len(p.Output()) != lw+rw {
				return "", false
			}
			if idx < lw {
				n = p.Left
			} else {
				n, idx = p.Right, idx-lw
			}
		case *optimizer.Sort:
			n = p.Child
		case *optimizer.IncrementalSort:
			n = p.Child
		case *optimizer.Limit:
			n = p.Child
		case *optimizer.Filter:
			n = p.Child
		case *optimizer.Materialize:
			n = p.Child
		case *optimizer.Gather:
			n = p.Child
		case *optimizer.GatherMerge:
			n = p.Child
		case *optimizer.Project:
			if idx >= len(p.Targets) {
				return "", false
			}
			cr, ok := p.Targets[idx].(*optimizer.ColumnRef)
			if !ok {
				return "", false
			}
			n, idx = p.Child, cr.Index
		case *optimizer.Aggregate:
			if p.GroupingSets != nil {
				return "", false
			}
			out := p.Output()
			if idx >= len(out) {
				return "", false
			}
			col := &optimizer.ColumnRef{Index: idx, Name: out[idx].Name, Type: out[idx].Type, SourceTableIdx: out[idx].SourceTableIdx}
			// The expression's column references belong to the
			// Aggregate's own query level: resolve them there, not in the
			// scope of the node whose Output line is being printed.
			restore := reg.enter(p)
			e, hit := aggOutputKeyExpr(col, p, reg, qualify)
			txt := ""
			if hit {
				txt = partialAggPrefix(p, idx) + formatExprQual(e, reg, qualify)
			}
			restore()
			if !hit {
				return "", false
			}
			if _, isVar := e.(*optimizer.ColumnRef); !isVar {
				txt = "(" + txt + ")"
			}
			return txt, true
		default:
			return "", false
		}
	}
	return "", false
}

func schemaColumnNames(n optimizer.Node) []string {
	out := n.Output()
	if len(out) == 0 {
		return nil
	}
	names := make([]string, len(out))
	for i, c := range out {
		names[i] = c.Name
	}
	return names
}

// walkPlanAnalyze is the ANALYZE variant of walkPlan: same
// indented TEXT output, but each node line gains an
// `(actual time=startup..total rows=R loops=L)` suffix pulled
// from the instrumentation table. Loops > 0 means the operator
// ran at least once. Total time is in milliseconds.
func walkPlanAnalyze(b *strings.Builder, n optimizer.Node, depth int, rows *[]Row, opts parser.ExplainOptions, stats nodeStatsTable, spStats map[optimizer.Expr]*SubPlanSiteStats, memoStats map[*optimizer.Memoize]*MemoizeStats, hashStats map[*optimizer.Join]*HashJoinStats, gatherLaunched gatherLaunchedTable, workerStats workerNodeStatsTable, sortStats map[*optimizer.Sort]SortStat, sortWorkers map[*optimizer.Sort][]SortStat, memoWorkers map[*optimizer.Memoize][]MemoizeStats, hashMem int64, rtableSize int, env ...explainEnv) {
	reg := &subPlanReg{cte: collectCTEHoist(n), hashMemLimit: hashMem}
	reg.cte.markNeverExecuted(stats)
	if len(env) > 0 {
		reg.explainEnv = env[0]
	}
	reg.reservePGPlanIDs(n)
	reg.rel = newExplainNamesOf(n, rtableSize, opts.Verbose, reg.planID)
	reg.root = n
	reg.sortStats, reg.sortWorkers = sortStats, sortWorkers
	reg.memoWorkers = memoWorkers
	depth = emitRootSRFResult(n, depth, rows, opts, reg)
	walkPlanAnalyzeFiltered(n, depth, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
}

func walkPlanAnalyzeFiltered(n optimizer.Node, indent int, rows *[]Row, opts parser.ExplainOptions, stats nodeStatsTable, spStats map[optimizer.Expr]*SubPlanSiteStats, memoStats map[*optimizer.Memoize]*MemoizeStats, hashStats map[*optimizer.Join]*HashJoinStats, gatherLaunched gatherLaunchedTable, workerStats workerNodeStatsTable, attachedFilter optimizer.Expr, attachedFilterNode optimizer.Node, filterRowsRemoved int64, reg *subPlanReg) {
	defer reg.enter(n)()
	if d, ok := n.(*optimizer.CTEDMLPrefix); ok {
		walkPlanAnalyzeFiltered(d.Body, indent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
		return
	}
	if p, ok := n.(*optimizer.Project); ok {
		reg.noteResult(p)
		reg.noteTarget(p)
		// R32 (K42) twin of the walkPlanFiltered Project visit: target
		// sublinks must assign here or the ANALYZE text path silently
		// diverges from plain EXPLAIN. Both walkers must agree.
		for _, t := range p.Targets {
			formatExprQual(t, reg, reg.names().qualify())
		}
		reg.noteUsage(stats[p])
		walkPlanAnalyzeFiltered(p.Child, indent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, reg.filterBelow(attachedFilter, p), attachedFilterNode, filterRowsRemoved, reg)
		return
	}
	if f, ok := n.(*optimizer.Filter); ok {
		reg.noteUsage(stats[f])
		// R48 Half 1 twin of the plain walker's pass-through: a
		// trivially-true wrapper rejects no rows, so its own
		// instrumentation entry (when present) contributes nothing —
		// still accumulate it before passing through, mirroring the
		// normal path, so "Rows Removed by Filter" can never lose a
		// count to the skip. Both walkers must agree: a test pinning
		// one proves nothing about the other.
		if b, ok := f.Predicate.(*optimizer.BooleanConst); ok && b != nil && b.Value {
			fr := filterRowsRemoved
			if fs, ok := stats[f]; ok && fs != nil {
				fr += fs.filterRejected
			}
			walkPlanAnalyzeFiltered(f.Child, indent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, attachedFilter, attachedFilterNode, fr, reg)
			return
		}
		next := f.Predicate
		nextNode := optimizer.Node(f)
		if attachedFilter != nil {
			next = &optimizer.BinaryOp{Op: parser.OpAnd, Left: f.Predicate, Right: attachedFilter}
			if reg != nil && reg.movedFilter == attachedFilter {
				reg.movedFilter = next // the rows of f have the same columns
			}
			nextNode = attachedFilterNode
		}
		// A Filter node wraps a scan/join to apply qual(s). Its own
		// instrumentation entry (when ANALYZE) carries the number of
		// rows it rejected. Accumulate that count (chained Filters
		// each reject a subset) and carry it down to the scan/join
		// node so it can render "Rows Removed by Filter".
		fr := filterRowsRemoved
		if fs, ok := stats[f]; ok && fs != nil {
			fr += fs.filterRejected
		}
		walkPlanAnalyzeFiltered(f.Child, indent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, next, nextNode, fr, reg)
		return
	}
	// Twin of walkPlanFiltered's inlined-CTE pass-through (M0146-0007).
	if cs, ok := n.(*optimizer.CTEScan); ok && attachedFilter == nil && cs.Inlined() {
		walkPlanAnalyzeFiltered(cs.Child, indent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
		return
	}

	usage := stats[n]
	if usage == nil {
		usage = stats[attachedFilterNode]
	}
	indent, afterResult := reg.appendResult(n, indent, rows, opts, hashInputStats(n, stats), func(at, detail int) {
		emitCTESections(rows, at, detail, reg, func(body optimizer.Node, bodyIndent int) {
			walkPlanAnalyzeFiltered(body, bodyIndent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
		})
		reg.claimLevelInitPlans(n, attachedFilterNode)
		emitSubPlanSubtrees(rows, strings.Repeat(" ", detail*2), opts, reg, spStats, func(sub optimizer.Node, subIndent int) {
			walkPlanAnalyzeFiltered(sub, subIndent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
		})
	})
	defer afterResult()
	usage = reg.takeUsage(usage)

	// PG-faithful cumulative indent — see walkPlanFiltered's twin comment
	// (postgres/src/backend/commands/explain.c:1616-1635, ExplainNode) for
	// the derivation. Both walkers must agree: a test pinning one proves
	// nothing about the other.
	prefix := ""
	arrowIndent := indent
	if indent != 0 {
		prefix = strings.Repeat(" ", indent*2) + "->  "
		arrowIndent = indent + 2
	}
	childIndent := arrowIndent + 1
	label := prefix + describePlanVerbose(n, opts.Verbose, reg.names())
	showCostsA := !opts.Set.Costs || opts.Costs
	if showCostsA {
		// SIBLING PAIR with walkPlanFiltered's row-source block (take2
		// P0-04b). A Filter wrapper collapses into the scan/join line it
		// wraps, but the row ESTIMATE lives on the wrapper — upstream never
		// has this split because set_baserel_size_estimates stores rel->rows
		// already scaled by the restriction clauses' selectivity.
		//
		// This walker read the estimate off the collapsed-INTO node and so
		// printed the UNFILTERED count, while plain EXPLAIN printed the
		// filtered one. The two modes therefore disagreed on rows= for the
		// same scan, and every EXPLAIN ANALYZE artefact overstated the
		// planner's estimate on exactly the nodes where it matters most.
		rowSrc := reg.costSource(n)
		if attachedFilterNode != nil {
			rowSrc = attachedFilterNode
		}
		est := optimizer.EstimateRows(rowSrc)
		if est <= 0 {
			est = 1
		}
		est, startup, total, width := explainNodeCostFields(rowSrc, est)
		width = reg.lineWidth(width)
		if v, ok := n.(*optimizer.Values); ok && attachedFilterNode != nil && reg.results[v] != nil {
			width = optimizer.TupleWidth(reg.results[v].Output())
		}
		label += fmt.Sprintf("  (cost=%.2f..%.2f rows=%d width=%d)", startup, total, est, width)
	}
	// A collapsed Filter is rendered as part of THIS line, so the line's
	// actuals must come from the Filter, not from the child underneath it.
	// `rowSrc` above already does this for the ESTIMATE; doing it for only
	// one of the two produced a line that mixed two operators' numbers:
	// `rows` counted what the child returned (PRE-filter) while
	// `Rows Removed by Filter` counted what the filter rejected. A
	// HashAggregate with HAVING printed `rows=7` / `Rows Removed: 6` where
	// the true answer was 1, and an Index Scan printed all 6,001,255
	// lineitem rows beside `Rows Removed: 5,143,567`.
	//
	// PG has no such split: `rows` is `instrument->ntuples / nloops`
	// (explain.c:1835) counting only RETURNED tuples (execProcnode.c:487),
	// and `nfiltered1` lives on the same node (execScan.h:245).
	//
	// seqScanOp was the one correct case, and only by accident — E-17 cut 2
	// absorbed its qual into the operator, so no Filter wraps it and its own
	// rowsOut is already post-filter. Every other collapsible parent
	// (Aggregate, Sort, Materialize, SubqueryScan, bitmap and index-only
	// scans) was wrong. Joins are unaffected: a cross-table qual becomes a
	// Join Filter counted on the join node itself.
	// PREFER the Filter's stats, but FALL BACK to the child's when the Filter
	// has none. The fallback is load-bearing, not defensive: E-17 cut 2
	// absorbed the seq-scan qual into `seqScanOp` and deleted the `filterOp`
	// while KEEPING the `*optimizer.Filter` plan node (the renderer keys on
	// the plan node). So for a seq scan `attachedFilterNode` is non-nil but
	// has no stats entry, and the scan's own rowsOut is already post-filter
	// and correct. Substituting unconditionally silently dropped the whole
	// `(actual ...)` suffix and the `Rows Removed by Filter` line for every
	// seq scan — caught by TestExplainAnalyzeRowsRemovedByFilter.
	markLocalJoinUnused(n, stats)
	statSrc := n
	if attachedFilterNode != nil {
		if fs, ok := stats[attachedFilterNode]; ok && fs != nil {
			statSrc = attachedFilterNode
		}
	}
	// A Subquery Scan has no operator of its own; it returns the rows of its input.
	for sq, ok := statSrc.(*optimizer.SubqueryScan); ok && stats[sq] == nil; sq, ok = statSrc.(*optimizer.SubqueryScan) {
		statSrc = sq.Child
		for p, ok := statSrc.(*optimizer.Project); ok && stats[p] == nil; p, ok = statSrc.(*optimizer.Project) {
			statSrc = p.Child
		}
	}
	if s, ok := stats[statSrc]; ok && s != nil && s.loops == 0 {
		// explain.c ExplainNode: an instrumented node that never looped
		// prints ` (never executed)` instead of its actuals. Every path that
		// executes a node files into its record (M0122-0021 slices 1-3), so a
		// zero-loop record is a node that did not run: an untaken branch,
		// an inner the outer never reached.
		label += " (never executed)"
	} else if s, ok := stats[statSrc]; ok && s != nil {
		// PG's `rows=` is instrument->ntuples / nloops (explain.c:1835), a
		// PER-LOOP average, not the cumulative total — a node re-Open'd once
		// per outer row (correlated subplan / NL inner side) would otherwise
		// print a total inflated by up to `loops`x versus PG's own output
		// for the identical physical operation. See M0142-0004a.
		rowsOut := s.rowsOut
		// M0122-0017: a parameterized nested loop's inner probe is walked
		// with attachedFilterNode == n and filterRowsRemoved holding the
		// probe's share of the residual's rejections (M0146-0005aj moves
		// that part of the residual onto this scan's `Filter:` line). goopg
		// evaluates it at the join, so rowsOut counts every candidate the
		// probe returned; PG evaluates it in the scan (ExecScan's qual), and
		// its `rows=` counts only the tuples that pass (InstrStopNode after
		// the qual, execProcnode.c). Subtracting the attributed rejections
		// gives PG's number — TPC-DS Q17/Q25/Q29's catalog_sales_pkey probe
		// printed rows=25.63 beside `Rows Removed by Filter: 26` where PG
		// prints rows=0.00.
		if attachedFilterNode == n && filterRowsRemoved > 0 {
			rowsOut -= filterRowsRemoved
			if rowsOut < 0 {
				rowsOut = 0
			}
		}
		rowsAvg := rowsPerLoop(rowsOut, s.loops)
		if s.timing {
			// PG formats rows as float (e.g. "rows=5.00") for ANALYZE output.
			label += fmt.Sprintf(" (actual time=%.3f..%.3f rows=%.2f loops=%d)",
				msPerLoop(s.startupNs, s.loops), msPerLoop(s.totalNs, s.loops), rowsAvg, s.loops)
		} else {
			label += fmt.Sprintf(" (actual rows=%.2f loops=%d)", rowsAvg, s.loops)
		}
	}
	*rows = append(*rows, Row{NewStringDatum(label)})

	detailIndent := strings.Repeat(" ", childIndent*2)
	// explain.c ExplainNode: right after the node line, before Output and
	// every other property, TEXT format prints `Disabled: true` for a node
	// an enable_* GUC turned off (plan_is_disabled; M0148-0001f).
	if explainNodeDisabled(n) || (attachedFilterNode != nil && explainNodeDisabled(attachedFilterNode)) {
		*rows = append(*rows, Row{NewStringDatum(detailIndent + "Disabled: true")})
	}
	// explain.c ExplainNode: VERBOSE's show_plan_tlist runs next — before
	// Inner Unique and the node-type switch that prints every qual and key
	// (M0148-0001f).
	if opts.Verbose {
		if cols := explainOutputNames(n, reg); len(cols) > 0 {
			*rows = append(*rows, Row{NewStringDatum(detailIndent + "Output: " + strings.Join(cols, ", "))})
		}
	}
	if unique, join := explainInnerUnique(n); unique && opts.Verbose || join && explainStructuredFormat(opts.Format) {
		*rows = append(*rows, Row{NewStringDatum(fmt.Sprintf("%sInner Unique: %t", detailIndent, unique))})
	}
	reg.withFilterSrc(attachedFilterNode, func() {
		emitNodeDetailLines(n, detailIndent, opts.Verbose, rows, attachedFilter, reg)
	})

		// M0128-P5.2: "Rows Removed by Filter" — a scan/join node whose
		// Filter wrapper (collapsed above) rejected tuples. The count is
		// carried down from the collapsed Filter plan node's
		// stats.filterRejected. Mirrors PG's show_instrumentation_count
		// (nfiltered1 for scan qual rejects, per-loop average). Zero
		// suppressed in text mode (PG convention).
		// E-17 / EX3-08 cut 2: the count may live on EITHER node. A Filter
		// whose filterOp survives (any child that is not a SeqScan) counts on
		// the collapsed Filter node, carried down in filterRowsRemoved; a
		// Filter whose qual the SeqScan absorbed has no filterOp at all and
		// counts on the SCAN node — which is where PG keeps nfiltered1
		// (execScan.h:245) and where the JSON renderer below has always read
		// it. Summing both is what keeps the two renderers agreeing; reading
		// only one of them is how they diverged in the first place.
		// Parallel plans keep one stats table per EXECUTION SITE (workers
		// 0..n-1 plus the leader at slot n, gatherOp.workerTables), folded
		// into workerStats. When those entries exist they are the complete
		// population — summing them AND stats[n] would count the leader
		// twice. PG folds every site's nfiltered1 into one total the same
		// way (instrument.c:187) before dividing by nloops.
		// NOTE: this accumulator reads the CHILD's own counter (`n`), NOT
		// statSrc. The walker has ALREADY added the collapsed Filter's
		// rejects into `filterRowsRemoved` on the way down
		// (walkPlanAnalyzeFiltered, `fr += fs.filterRejected`). Reading the
		// Filter here as well double-counts: a HAVING that rejected 2 groups
		// printed "Rows Removed by Filter: 4". Only the child's own counter
		// belongs here — that is seqScanOp, which owns its counter because
		// E-17 cut 2 absorbed its qual.
		if ws, ok := workerStats[n]; ok && len(ws) > 0 {
			for _, w := range ws {
				filterRowsRemoved += w.FilterRejected
			}
		} else if s, ok := stats[n]; ok && s != nil {
			filterRowsRemoved += s.filterRejected
		}
		if line := reg.hashAggLine(n, showCostsA); line != "" {
			*rows = append(*rows, Row{NewStringDatum(detailIndent + line)})
		}
		if filterRowsRemoved > 0 {
			// Same source as the actuals above: dividing the filter's
			// reject count by the CHILD's loops mixed two operators again.
			if s, ok := stats[statSrc]; ok && s != nil && s.loops > 0 {
				avg := float64(filterRowsRemoved) / float64(s.loops)
				removed := Row{NewStringDatum(detailIndent + fmt.Sprintf("Rows Removed by Filter: %.0f", avg))}
				*rows = append(*rows, removed)
				// M0146-0005ai: explain.c's Gather / Gather Merge arms print
				// the qual's instrumentation count BEFORE `Workers Planned`,
				// which the plain-detail pass has already emitted.
				switch n.(type) {
				case *optimizer.Gather, *optimizer.GatherMerge:
					moveBeforeLastDetail(*rows, detailIndent+"Workers Planned: ")
				}
			}
		}

		// The counts of an index scan stand below its Rows Removed by Filter
		// (ExplainNode's arms, show_indexsearches_info).
		switch n.(type) {
		case *optimizer.IndexScan, *optimizer.IndexOnlyScan, *optimizer.BitmapIndexScan:
			var counts nodeStats
			if s := stats[n]; s != nil {
				counts = *s
			}
			if _, isIOS := n.(*optimizer.IndexOnlyScan); isIOS {
				*rows = append(*rows, Row{NewStringDatum(detailIndent + fmt.Sprintf("Heap Fetches: %d", counts.heapFetches))})
			}
			*rows = append(*rows, Row{NewStringDatum(detailIndent + fmt.Sprintf("Index Searches: %d", counts.indexSearches))})
		}

		foreignExplainLines(n, detailIndent, opts.Verbose, rows, reg.names())
		conflictExplainLines(n, detailIndent, stats, rows, reg)

		// M0122-0021: a Bitmap Heap Scan's `Heap Blocks:` line, after its
		// Recheck Cond / Filter / Rows Removed lines (explain.c
		// show_tidbitmap_info). Text mode prints only the non-zero counts,
		// and nothing when both are zero. Below a Gather the line is the
		// leader's own pages — aggregateWorkerInstrumentation sums only the
		// leader site's into the node entry — and the workers' follow as
		// `Worker N:` lines at the node's end.
		if _, isBHS := n.(*optimizer.BitmapHeapScan); isBHS {
			// `Rows Removed by Index Recheck` (nfiltered2 per loop, %.0f,
			// zero suppressed) prints directly under `Recheck Cond:`,
			// before the Filter lines (explain.c T_BitmapHeapScan arm).
			if s, ok := stats[n]; ok && s != nil && s.recheckRejected > 0 && s.loops > 0 {
				line := Row{NewStringDatum(detailIndent + fmt.Sprintf("Rows Removed by Index Recheck: %.0f",
					float64(s.recheckRejected)/float64(s.loops)))}
				insertAfterDetail(rows, detailIndent+"Recheck Cond: ", line)
			}
			if s, ok := stats[n]; ok && s != nil {
				if line := formatHeapBlocks(s.exactPages, s.lossyPages); line != "" {
					*rows = append(*rows, Row{NewStringDatum(detailIndent + line)})
				}
			}
		}

		// M0128-P5.2: "Rows Removed by Join Filter" — a join node
		// rejected candidate matches on its residual qual. The count is
		// from the join node's own stats.joinFilterRejected. Mirrors
		// PG's show_instrumentation_count (nfiltered1 for joinqual
		// rejects, per-loop average). Zero suppressed in text mode.
		// A parameterized nested loop's probe share is counted on its
		// inner scan instead (splitParamQualRejections).
		if s, ok := stats[n]; ok && s != nil && s.loops > 0 {
			if _, joinRejected := splitParamQualRejections(n, s); joinRejected > 0 {
				avg := float64(joinRejected) / float64(s.loops)
				*rows = append(*rows, Row{NewStringDatum(detailIndent + fmt.Sprintf("Rows Removed by Join Filter: %.0f", avg))})
			}
		}

		// Memoize emits its cache counters under ANALYZE, matching upstream's
	// show_memoize_info.
	if m, isMemo := n.(*optimizer.Memoize); isMemo {
		// show_memoize_info prints the counters only once the cache missed
		// at least once (explain.c, `cache_misses > 0`); a Memoize that
		// never ran prints none.
		if ms := memoStats[m]; ms != nil && ms.Misses > 0 {
			*rows = append(*rows, Row{NewStringDatum(detailIndent + ms.String())})
		}
	}

	// A Gather/GatherMerge emits PG's `Workers Launched:` line under ANALYZE,
	// from the Context-keyed carrier the operator recorded at Open (the
	// renderer sees plan nodes, never operators). No entry — plain EXPLAIN,
	// which never executes — renders nothing. EX0-03 (b).
	switch n.(type) {
	case *optimizer.Gather, *optimizer.GatherMerge:
		if launched, ok := gatherLaunched[n]; ok {
			*rows = append(*rows, Row{NewStringDatum(detailIndent + fmt.Sprintf("Workers Launched: %d", launched))})
		}
	}

	// EX0-03b (new): per-worker `Worker N:` lines from the Context-keyed
	// carrier folded post-join in gatherOp/gatherMergeOp.Close. Text
	// format only (no JSON twin, per design). Unreachable when the carrier
	// is empty — a nil/empty map, or a node with no entries, renders
	// nothing, so serial plans and unexecuted nodes stay byte-identical.
	// Nodes below a Gather have NO stats[n] entry at all — they exist only
	// in workerStats — so a main-line-only fix would leave the plan that
	// motivated this change (TPC-H Q12) printing byte-identical pre-filter
	// numbers. The same Filter substitution is therefore required here.
	// M0122-0021: PG prints these lines only under VERBOSE (explain.c
	// ExplainNode, `es->workers_state && es->verbose`) and only for
	// worker_instrument — the leader's share lives in the node line's
	// aggregate (aggregateWorkerInstrumentation), never on a line of its
	// own. A site that never looped prints nothing (`nloops <= 0`).
	// M0122-0021 residual 12: every per-worker line this node prints goes
	// into that worker's block, flushed once after the node's other
	// details (see workerBlocks).
	var wblocks workerBlocks
	if opts.Verbose && len(workerStats) > 0 {
		if ws, ok := workerStats[statSrc]; ok && len(ws) > 0 {
			ordered := make([]workerNodeStat, 0, len(ws))
			for _, w := range ws {
				if !w.Leader && w.Loops > 0 {
					ordered = append(ordered, w)
				}
			}
			sort.Slice(ordered, func(i, j int) bool { return ordered[i].Worker < ordered[j].Worker })
			timing := !opts.Set.Timing || opts.Timing
			for _, w := range ordered {
				rowsOut := w.RowsOut
				// The node line's M0122-0017 subtraction, per site: the
				// probe's share of the join residual's rejections counted
				// at this worker's own join.
				if attachedFilterNode == n && filterRowsRemoved > 0 {
					rowsOut -= paramProbeRejectedAtSite(reg, workerStats, w.Worker)
					if rowsOut < 0 {
						rowsOut = 0
					}
				}
				line := "actual "
				if timing {
					line += fmt.Sprintf("time=%.3f..%.3f ", msPerLoop(w.StartupNs, w.Loops), msPerLoop(w.TotalNs, w.Loops))
				}
				line += fmt.Sprintf("rows=%.2f loops=%d", rowsPerLoop(rowsOut, w.Loops), w.Loops)
				wblocks.add(w.Worker, line)
			}
		}
	}

	// A hash join's hash-table line (M0127-P3.5) prints under the Hash node
	// the child loop below synthesises, as PG's show_hash_info does
	// (M0146-0005ck).

	// EX0-03c: a Sort emits PG's `Sort Method:` line under ANALYZE, text
	// format only (no JSON twin, same escape clause as EX0-03/03b). The
	// main line comes from the leader's SortStats entry when present;
	// with leader non-participation the leader never Opens its Sort, so
	// worker 0's stats are promoted to the main line instead (PG's
	// explain.c:3116-3124 rule). Then one flat `Worker N:` line per
	// carrier entry, sorted by slot (EX0-03b's discipline). No entry
	// anywhere renders no lines; nil-map reads are safe, so a nil/empty
	// carrier is unreachable output-wise.
	if srt, isSort := n.(*optimizer.Sort); isSort && reg != nil {
		if st, ok := reg.sortStats[srt]; ok {
			*rows = append(*rows, Row{NewStringDatum(detailIndent + formatSortStatLine(st))})
		} else if ws := reg.sortWorkers[srt]; len(ws) > 0 {
			promoted := ws[0]
			for _, w := range ws[1:] {
				if w.Worker < promoted.Worker {
					promoted = w
				}
			}
			*rows = append(*rows, Row{NewStringDatum(detailIndent + formatSortStatLine(promoted))})
		}
		if ws := reg.sortWorkers[srt]; len(ws) > 0 {
			ordered := make([]SortStat, len(ws))
			copy(ordered, ws)
			sort.Slice(ordered, func(i, j int) bool { return ordered[i].Worker < ordered[j].Worker })
			for _, w := range ordered {
				wblocks.add(w.Worker, formatSortStatLine(w))
			}
		}
	}

	if line := storageLine(n, reg); line != "" {
		*rows = append(*rows, Row{NewStringDatum(detailIndent + line)})
	}

	appendUsageLines(rows, detailIndent, opts, usage)

	// M0122-0021: one `Worker N:  Heap Blocks: …` line per parallel worker
	// that fetched a page, sorted by slot — show_tidbitmap_info walks
	// sinstrument and skips workers with no pages; like the Memoize lines
	// below they land in the per-worker buffers flushed at the node's end
	// and print without VERBOSE.
	if _, isBHS := n.(*optimizer.BitmapHeapScan); isBHS {
		if ws := workerStats[n]; len(ws) > 0 {
			ordered := make([]workerNodeStat, 0, len(ws))
			for _, w := range ws {
				if !w.Leader && (w.ExactPages > 0 || w.LossyPages > 0) {
					ordered = append(ordered, w)
				}
			}
			sort.Slice(ordered, func(i, j int) bool { return ordered[i].Worker < ordered[j].Worker })
			for _, w := range ordered {
				wblocks.add(w.Worker, formatHeapBlocks(w.ExactPages, w.LossyPages))
			}
		}
	}

	// M0122-0021 residual 3: one `Worker N:  Hits: …` line per parallel
	// worker that missed at least once, sorted by slot. PG writes these into
	// the per-worker buffers (show_memoize_info → ExplainOpenWorker) and
	// flushes them at the end of the node's details, after Buffers
	// (ExplainFlushWorkersState); it prints them without VERBOSE. The
	// leader's counters are the main line above.
	if m, isMemo := n.(*optimizer.Memoize); isMemo && reg != nil {
		if ws := reg.memoWorkers[m]; len(ws) > 0 {
			ordered := make([]MemoizeStats, 0, len(ws))
			for _, w := range ws {
				if w.Misses > 0 {
					ordered = append(ordered, w)
				}
			}
			sort.Slice(ordered, func(i, j int) bool { return ordered[i].Worker < ordered[j].Worker })
			for _, w := range ordered {
				wblocks.add(w.Worker, w.String())
			}
		}
	}

	if opts.Verbose && opts.Buffers {
		for _, w := range workerStats[statSrc] {
			if line := formatBuffersLine(&w.Blocks); line != "" && !w.Leader && w.Loops > 0 {
				wblocks.add(w.Worker, line)
				if line := formatIOTimingsLine(&w.Blocks); line != "" {
					wblocks.add(w.Worker, line)
				}
			}
		}
	}
	wblocks.flush(rows, detailIndent)

	if so, ok := n.(*optimizer.SetOp); ok && so.SubplansRemoved > 0 {
		*rows = append(*rows, Row{NewStringDatum(fmt.Sprintf("%sSubplans Removed: %d", detailIndent, so.SubplansRemoved))})
	}

	// The CTE sections print with their instrumentation intact: every
	// reference shares one body Node, so the section IS the subtree that
	// ran (the later references replay from ctx.CTERowCache). M0125-0049.
	emitCTESections(rows, indent, childIndent, reg, func(body optimizer.Node, bodyIndent int) {
		walkPlanAnalyzeFiltered(body, bodyIndent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
	})

	// M0146-0104: the level's initPlans, as in walkPlanFiltered.
	reg.claimLevelInitPlans(n, attachedFilterNode)
	reg.takePassed(n)

	// Sublink subtrees keep their instrumentation: stats is passed
	// through so inner nodes still report actual rows / loops.
	leaveSublinks := reg.enterSublinks(n)
	deferred := reg.deferSubPlans()
	emitSubPlanSubtrees(rows, detailIndent, opts, reg, spStats, func(sub optimizer.Node, subIndent int) {
		walkPlanAnalyzeFiltered(sub, subIndent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
	})
	leaveSublinks()
	// The subPlan list prints after the children (deferSubPlans).
	defer func() {
		if len(deferred) == 0 {
			return
		}
		leaveSublinks := reg.enterSublinks(n)
		reg.requeueSubPlans(deferred)
		emitSubPlanSubtrees(rows, detailIndent, opts, reg, spStats, func(sub optimizer.Node, subIndent int) {
			walkPlanAnalyzeFiltered(sub, subIndent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
		})
		leaveSublinks()
	}()

	for _, c := range renderChildren(n, reg.cte) {
		if paramInnerChild(n, c) {
			if q, _, applies := renderedParamQual(n); applies && q != nil {
				// The moved part's rejections are the inner scan's
				// `Rows Removed by Filter` (M0146-0005aj).
				removed, _ := splitParamQualRejections(n, stats[n])
				restoreRow, restore := reg.enterParamRow(n), reg.enterParamInner(n, c)
				walkPlanAnalyzeFiltered(c, childIndent, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, q, c, removed, reg)
				restore()
				restoreRow()
				continue
			}
		}
		ci := childIndent
		if lbl, ok := hashBuildChild(n, c); ok {
			ci = emitHashNodeLine(rows, lbl, childIndent, c, showCostsA, hashInputStats(c, stats))
			emitHashOutput(rows, c, ci, opts, reg)
			// PG prints the hash table's `Buckets:` line under the Hash
			// node (show_hash_info), not under the join.
			if j, isJoin := n.(*optimizer.Join); isJoin {
				if line := formatHashJoinInfoLine(hashStats[j], !opts.Set.Timing || opts.Timing); line != "" {
					*rows = append(*rows, Row{NewStringDatum(strings.Repeat(" ", ci*2) + line)})
				}
			}
			if in := hashInputStats(c, stats); in != nil {
				built := *in
				if j, isJoin := n.(*optimizer.Join); isJoin && hashStats[j] != nil {
					built.tempWritten += hashStats[j].BuildTempWritten
				}
				appendUsageLines(rows, strings.Repeat(" ", ci*2), opts, &built)
			}
		}
		if srfNeedsResultAbove(c) {
			ci = emitHashNodeLine(rows, "Result", ci, c, showCostsA, hashInputStats(c, stats))
			emitSRFResultOutput(rows, c, ci, opts, reg)
			appendUsageLines(rows, strings.Repeat(" ", ci*2), opts, hashInputStats(c, stats))
		}
		if out, ok := treeResultOutput(n, c, reg); ok {
			ci = emitHashNodeLine(rows, "Result", ci, c, showCostsA, hashInputStats(c, stats))
			if opts.Verbose {
				*rows = append(*rows, Row{NewStringDatum(strings.Repeat(" ", ci*2) + "Output: " + strings.Join(out, ", "))})
			}
			appendUsageLines(rows, strings.Repeat(" ", ci*2), opts, hashInputStats(c, stats))
		}
		restore := reg.enterParamInner(n, c)
		walkPlanAnalyzeFiltered(c, ci, rows, opts, stats, spStats, memoStats, hashStats, gatherLaunched, workerStats, nil, nil, 0, reg)
		restore()
	}
}

// describePlan renders the v0 single-line label for a plan node.
// Format mirrors upstream's `<NodeType> [details]` pattern; the
// details portion captures algorithm hints (hash vs. nested-loop
// for Join), table names (SeqScan / IndexScan), and aggregate
// shapes that are useful for verifying planner choices without
// running the query.
// explainRelName renders a scanned relation the way PG's ExplainTargetRel does
// (postgres/src/backend/commands/explain.c:4384-4499).
//
// PG sets `objectname = get_rel_name(rte->relid)` — the BARE name — and sets
// `namespace` only when `es->verbose` (:4409-4411). The text branch then emits
// `on <ns>.<obj>` when a namespace was resolved and `on <obj>` otherwise
// (:4490-4497). So the schema appears in VERBOSE mode ONLY.
//
// goopg qualified in both modes, so every scan node of every plain plan carried
// a `public.` PostgreSQL does not print — measured against the :65432 reference
// cluster: `Seq Scan on nation` (PG) vs `Seq Scan on public.nation` (goopg).
// That is one guaranteed rendering divergence per scan node, corpus-wide, which
// would have swamped the plan-parity instrument P0-05/06 builds on top of this
// renderer (take2 P0-04d).
func explainRelName(t *catalog.Table, verbose bool) string {
	if t == nil {
		return ""
	}
	name := pgQuoteIdent(t.Name)
	if verbose && t.Schema != "" {
		schema := t.Schema
		if strings.HasPrefix(schema, "pg_temp_") {
			schema = "pg_temp" // get_namespace_name_or_temp
		}
		name = pgQuoteIdent(schema) + "." + name
	}
	return name
}

// explainIndexName renders an index the way PG's explain_get_index_name does
// (explain.c, `result = get_rel_name(indexId)`): the BARE name, in BOTH modes.
// PG never schema-qualifies an index in EXPLAIN — verified on the oracle, where
// `EXPLAIN (VERBOSE)` prints `Index Scan using orders_pk on public.orders`: the
// relation gains the schema, the index does not. goopg qualified the index in
// both modes.
func explainIndexName(i *catalog.Index) string {
	if i == nil {
		return ""
	}
	return pgQuoteIdent(i.Name)
}


// explainCostFields returns the (startup, total, width) EXPLAIN prints for a
// node, and whether they came from the path the planner actually chose.
//
// take2 P0-02. Before this, both text walkers printed the literal string
// `cost=0.00..0.00 ... width=0` on every node of every plan, so no artefact in
// the repository stated what the planner believed and no artefact could
// attribute a wrong plan to a wrong cost. The chosen Path carries real numbers;
// createPlan now stamps them onto the node (optimizer.PlanCost).
//
// Nodes the path search did not produce — everything the legacy rewriter builds
// above the seam — fall to optimizer.DeriveLegacyDisplayCost rather than
// printing zeros. A plan mixing real costs with 0.00 is WORSE than one where
// every cost is 0.00: with all-zero, a reader knows nothing is priced; with a
// mixture, a free node and an unpriced node look identical.
func explainCostFields(n optimizer.Node, rows int64) (est int64, startup, total float64, width int) {
	// M0146-0005dr: the top node of a query level also carries the cost of
	// the initPlans (sublinks, kept CTEs) it runs — SS_charge_for_initplans.
	ch := optimizer.InitPlanChargeOf(n)
	if c, ok := n.(optimizer.PlanCostCarrier); ok {
		if pc, set := c.PlanCostInfo(); set {
			return planCostRows(pc.PlanRows, rows), pc.StartupCost + ch, pc.TotalCost + ch, optimizer.ShownWidth(n, pc)
		}
	}
	d := optimizer.DeriveLegacyDisplayCost(n, rows)
	if optimizer.ModifiesWithoutRows(n) {
		return 0, d.StartupCost + ch, d.TotalCost + ch, 0
	}
	return planCostRows(d.PlanRows, rows), d.StartupCost + ch, d.TotalCost + ch, optimizer.ShownWidth(n, d)
}

// explainNodeCostFields is explainCostFields for a node's own line. A
// SELECT-list ProjectSet that PG splits into a ProjectSet under a Result
// prints the ProjectSet's own estimate here; explainCostFields (what a parent
// and the synthesised Result line read) reports the pair's top
// (M0149-0001h1a78a).
func explainNodeCostFields(n optimizer.Node, rows int64) (est int64, startup, total float64, width int) {
	if ps, ok := n.(*optimizer.ProjectSet); ok && optimizer.ProjectSetNeedsResult(ps) {
		pc := optimizer.ProjectSetOwnCost(ps)
		ch := optimizer.InitPlanChargeOf(n)
		return planCostRows(pc.PlanRows, rows), pc.StartupCost + ch, pc.TotalCost + ch, pc.PlanWidth
	}
	return explainCostFields(n, rows)
}

// planCostRows converts a carrier's `PlanRows` to the integer EXPLAIN prints,
// falling back to the caller's own estimate when the carrier has none.
//
// C-20a's successor (take3 08 §9, census
// `analysis/planner-refactor-take3/c20a-estimator-census-20260907`). The three
// deletions the original item asked for are all unavailable — `EstimateRows`
// has 28 live call sites in 15 files, three of them in `internal/executor`
// where no `RelOptInfo` exists or ever will — but the DEFECT under them is
// smaller and is closed here: the planner CHOSE with `calcJoinrelSize` while
// EXPLAIN REPORTED `estimateJoin`, because `explainCostFields` took
// StartupCost/TotalCost/PlanWidth from the carrier and then recomputed `rows=`
// with `EstimateRows`. One node, two estimators, and every estimate artefact
// in the tree — plan-gate `MODE=semantic-cost`, `estimate-audit`, the c13a
// census figures, the EA ratchet — read the reported one.
//
// `stampPlanCost` is a single funnel, so on a search-produced node this is the
// WINNING PATH's row count: the number the planner actually compared. Nodes the
// search did not produce keep the legacy derivation, which is the same
// asymmetry the three cost fields already carry.
//
// The clamp is PG's own (`clamp_row_est`, costsize.c:216): a plan row count is
// never below 1, and EXPLAIN has never printed `rows=0` for an estimate. A
// carrier with a zero/negative `PlanRows` predates the stamp for that node kind
// and falls back rather than printing a floor it did not earn.
func planCostRows(planRows float64, fallback int64) int64 {
	if planRows <= 0 {
		return fallback
	}
	if planRows < 1 {
		return 1
	}
	return int64(planRows + 0.5)
}

// schemaQualify prepends "public." to an unqualified table name for VERBOSE mode.
func schemaQualify(name string) string {
	if strings.Contains(name, ".") {
		return name
	}
	return "public." + name
}

// srfFunctionScanLabel builds the plain EXPLAIN label for a set-returning
// function scan node. PG prints the FROM-item alias (refname) only when it
// differs from the function name (explain.c:4498); the default alias — no
// AS clause — IS the function name, so it is omitted.
func srfFunctionScanLabel(funcName, alias string) string {
	if alias != "" && alias != funcName {
		return "Function Scan on " + funcName + " " + explainIdent(alias)
	}
	return "Function Scan on " + funcName
}

// srfFunctionScanLabelQualified is the verbose counterpart of
// srfFunctionScanLabel: the schema is qualified in the label (explain.c
// 4493-4495), but the alias is still omitted only when it equals the BARE
// function name — PG compares refname against get_func_name(objectname),
// never the namespace-qualified spelling (explain.c:4498).
func srfFunctionScanLabelQualified(qualified, bareFuncName, alias string) string {
	label := "Function Scan on " + qualified
	if alias != "" && alias != bareFuncName {
		label += " " + explainIdent(alias)
	}
	return label
}

// functionWithOrdinality is the function that o numbers, or nil if o numbers other rows.
// PostgreSQL has one Function Scan for both.
func functionWithOrdinality(o *optimizer.OrdinalityWrap) optimizer.Node {
	if name, _ := srfFunctionCallArgs(o.Child); name != "" {
		return o.Child
	}
	return nil
}

// srfFunctionCallArgs returns the synthetic FuncCall name and argument list
// for an SRF scan node's verbose-only `Function Call:` detail line (PG
// explain.c T_FunctionScan 2067-2083). Returns ("", nil) for node kinds that
// carry no function call (e.g. ProjectSet). UserSrfScan uses the BARE
// routine name: PG deparses rtfunc->funcexpr, whose FuncExpr name is
// unqualified — the schema is carried only by the label above.
func srfFunctionCallArgs(n optimizer.Node) (string, []optimizer.Expr) {
	switch p := n.(type) {
	case *optimizer.GenerateSeries:
		args := []optimizer.Expr{p.Start, p.Stop}
		if p.Step != nil {
			args = append(args, p.Step)
		}
		if p.Zone != nil {
			args = append(args, p.Zone)
		}
		return "generate_series", args
	case *optimizer.GenerateSubscripts:
		args := []optimizer.Expr{p.ArrExpr, p.Dim}
		if p.Reversed != nil {
			args = append(args, p.Reversed)
		}
		return "generate_subscripts", args
	case *optimizer.FromUnnest:
		if p.FuncName != "" {
			return p.FuncName, p.FuncArgs
		}
		if p.ArrExpr != nil {
			return "unnest", []optimizer.Expr{p.ArrExpr}
		}
		return "unnest", p.ArrExprs
	case *optimizer.UserSrfScan:
		return p.Routine.Name, p.Args
	}
	return "", nil
}

// describePlanVerbose returns the plan-node description; verbose=true adds schema qualification.
func describePlanVerbose(n optimizer.Node, verbose bool, nm *explainNames) string {
	if !verbose {
		return describePlan(n, nm)
	}
	if o, ok := n.(*optimizer.OrdinalityWrap); ok {
		if fn := functionWithOrdinality(o); fn != nil {
			n = fn
		}
	}
	switch p := n.(type) {
	case *optimizer.ForeignScan:
		return foreignScanLabel(p, true, nm)
	// SIBLING PAIR (M0134-0001 S17): this case and describePlan's
	// *optimizer.SeqScan case must move together. PG's "Parallel " prefix is
	// emitted in ExplainNode before the pname append and is entirely
	// independent of es->verbose (explain.c:1630-1631) — this case has its
	// own return statements rather than delegating to describePlan (except
	// when p.Table == nil), so the prefix has to be applied here too, or
	// EXPLAIN VERBOSE would silently diverge from plain EXPLAIN.
	case *optimizer.SeqScan:
		if p.Table == nil {
			return describePlan(n, nm)
		}
		parallelPrefix := ""
		if p.Parallel {
			parallelPrefix = "Parallel "
		}
		// When the range-table name table disambiguates a repeated
		// relation name (PG select_rtable_names_for_explain), use
		// the disambiguated name instead of the catalog name so a
		// relation scanned twice without an alias prints two
		// distinguishable labels (e.g. "nation" / "nation_1").
		if dname := nm.disambiguatedName(n); dname != "" {
			return parallelPrefix + seqScanLabel(p) + " on " + scanTargetRef(schemaQualify(explainRelName(p.Table, true)), dname)
		}
		tname := schemaQualify(explainRelName(p.Table, true))
		if p.Alias != "" && p.Alias != p.Table.Name {
			return fmt.Sprintf("%s%s on %s %s", parallelPrefix, seqScanLabel(p), tname, explainIdent(p.Alias))
		}
		return parallelPrefix + seqScanLabel(p) + " on " + tname
	case *optimizer.TidScan:
		dname := nm.disambiguatedName(n)
		if dname == "" {
			dname = p.Alias
		}
		if tname := schemaQualify(explainRelName(p.Table, true)); dname == "" || dname == p.Table.Name {
			return "Tid Scan on " + tname
		} else {
			return "Tid Scan on " + tname + " " + explainIdent(dname)
		}
	case *optimizer.IndexScan:
		// C-19c: "Parallel " prefix, same rule and same source as the SeqScan
		// and IndexOnlyScan arms — the flag stampParallelScan set, never
		// inferred from sitting under a Gather.
		parallelPrefix := ""
		if p.Parallel {
			parallelPrefix = "Parallel "
		}
		if dname := nm.disambiguatedName(n); dname != "" {
			return fmt.Sprintf("%sIndex Scan%s using %s on %s", parallelPrefix, indexScanDirection(p.Backward), explainIndexName(p.Index), scanTargetRef(schemaQualify(explainRelName(p.Table, true)), dname))
		}
		// P0-04: print the FROM-clause alias like the SeqScan arm does, so
		// a self-join's second scan renders `on customer c2` as PG's
		// select_rtable_names does, not a bare second `on customer`.
		if p.Alias != "" && p.Alias != p.Table.Name {
			return fmt.Sprintf("%sIndex Scan%s using %s on %s %s", parallelPrefix, indexScanDirection(p.Backward), explainIndexName(p.Index), schemaQualify(explainRelName(p.Table, true)), explainIdent(p.Alias))
		}
		return fmt.Sprintf("%sIndex Scan%s using %s on %s", parallelPrefix, indexScanDirection(p.Backward), explainIndexName(p.Index), schemaQualify(explainRelName(p.Table, true)))
	case *optimizer.IndexOnlyScan:
		// S6 max rewrite: PG's ExplainIndexScanDetails (explain.c:4330-4336)
		// puts " Backward" between the scan name and " using".
		dir := ""
		if p.Backward {
			dir = " Backward"
		}
		// M0134-0189: "Parallel " prefix, same rule and same source as the
		// SeqScan / BitmapHeapScan arms — plan->parallel_aware stamped once by
		// stampParallelScan, never inferred from sitting under a Gather. This
		// arm exists in BOTH describePlanVerbose and describePlan and the two
		// must agree: PG's prefix is verbose-independent (explain.c:1630).
		parallelPrefix := ""
		if p.Parallel {
			parallelPrefix = "Parallel "
		}
		if dname := nm.disambiguatedName(n); dname != "" {
			return fmt.Sprintf("%sIndex Only Scan%s using %s on %s", parallelPrefix, dir, explainIndexName(p.Index), scanTargetRef(indexOnlyRelName(p, schemaQualify), dname))
		}
		// A-01(i): print the FROM-clause alias like the IndexScan arm
		// does, so a self-join's IOS probe renders `on customer c2`
		// as PG's select_rtable_names does, not a bare second
		// `on customer`.
		if p.Alias != "" && p.Table != nil && p.Alias != p.Table.Name {
			return fmt.Sprintf("%sIndex Only Scan%s using %s on %s %s", parallelPrefix, dir, explainIndexName(p.Index), schemaQualify(explainRelName(p.Table, true)), explainIdent(p.Alias))
		}
		return fmt.Sprintf("%sIndex Only Scan%s using %s on %s", parallelPrefix, dir, explainIndexName(p.Index), schemaQualify(explainRelName(p.Table, true)))
	case *optimizer.Insert:
		return modifyTargetLabel("Insert on "+schemaQualify(explainRelName(p.Table, true)), p.Table, p.Alias)
	case *optimizer.Update:
		return modifyTargetLabel(foreignModifyLabel(p.Foreign, "Update on "+modifyTargetRef(schemaQualify(explainRelName(p.Table, true)), p.Tree)), p.Table, p.Alias)
	case *optimizer.Delete:
		return modifyTargetLabel(foreignModifyLabel(p.Foreign, "Delete on "+modifyTargetRef(schemaQualify(explainRelName(p.Table, true)), p.Tree)), p.Table, p.Alias)
	case *optimizer.Merge:
		return "Merge on " + modifyTargetRef(schemaQualify(explainRelName(p.Target, true)), p.Tree)
	case *optimizer.GenerateSeries:
		// M0134-0001 P2 S2: verbose Function Scan label qualifies the
		// schema (explain.c:4493-4495); builtin SRFs live in pg_catalog.
		return srfFunctionScanLabelQualified("pg_catalog.generate_series", "generate_series", cmp.Or(nm.disambiguatedName(n), p.Alias))
	case *optimizer.GenerateSubscripts:
		return srfFunctionScanLabelQualified("pg_catalog.generate_subscripts", "generate_subscripts", p.Alias)
	case *optimizer.FromUnnest:
		if p.FuncName != "" {
			return srfFunctionScanLabelQualified("pg_catalog."+p.FuncName, p.FuncName, p.Alias)
		}
		return srfFunctionScanLabelQualified("pg_catalog.unnest", "unnest", p.Alias)
	case *optimizer.UserSrfScan:
		return srfFunctionScanLabelQualified(p.Routine.QualifiedName(), p.Routine.Name, cmp.Or(nm.disambiguatedName(n), p.Alias))
	}
	// Every node type with no verbose-specific arm above lands here. It must
	// ask for the VERBOSE rendering, or the schema qualification PG emits in
	// this mode is dropped for exactly those types.
	return describePlanMode(n, nm, true)
}

// describePlan renders the PLAIN (non-verbose) label. It is a thin wrapper so
// that existing callers keep their meaning; the mode-carrying form below is
// what the verbose walker falls through to.
// indexScanDirection is the " Backward" ExplainIndexScanDetails puts
// between an index scan's name and " using" for a BackwardScanDirection
// scan (explain.c; M0148-0001c3a3).
func indexScanDirection(backward bool) string {
	if backward {
		return " Backward"
	}
	return ""
}

func describePlan(n optimizer.Node, nm *explainNames) string {
	return describePlanMode(n, nm, false)
}

// describePlanMode renders a node's label for the given verbosity.
//
// The mode has to be threaded because PG's schema qualification depends on it
// (explain.c:4409-4411 sets `namespace` only when `es->verbose`), and
// describePlanVerbose delegates HERE for every node type it has no arm of its
// own for — Bitmap Heap Scan, Insert/Update/Delete, Merge and the rest. Before
// the mode was threaded, those types rendered identically in both modes: which
// meant that whichever mode was made correct, the other one was wrong.
func describePlanMode(n optimizer.Node, nm *explainNames, verbose bool) string {
	switch p := n.(type) {
	case *optimizer.Project:
		return "Projection"
	case *optimizer.Filter:
		return "Filter"
	case *optimizer.Sort:
		return "Sort"
	case *optimizer.IncrementalSort:
		// M0141-S7-exec-a: label only (matches Sort's own arm). The node
		// has zero createPlanNode/Plan() callers today (M0141-S7-exec-b
		// wires that), so this arm cannot fire in production yet — it
		// exists solely to satisfy TestEveryPlanNodeTypeHasAnExplainArm,
		// which enumerates by Go type regardless of reachability. The
		// `Presorted Key:` detail line (PG's nodeIncrementalSort.c /
		// explain.c) is exec-c's own remaining scope, not added here.
		return "Incremental Sort"
	case *optimizer.Limit:
		return "Limit"
	case *optimizer.Result:
		// Childless projection (S6 min/max rewrite top node). PG's T_Result
		// emits a bare `Result` label (explain.c, T_Result arm).
		return "Result"
	case *optimizer.Values:
		// M0146-0109: PG plans a FROM-less SELECT and a one-row VALUES as a
		// Result (create_valuesscan_plan is reached only for a VALUES RTE
		// with several rows; a single row is a plain targetlist), and a
		// multi-row VALUES as `Values Scan on "*VALUES*"`, the RTE's name
		// as set_rtable_names numbers it (`"*VALUES*_1"` for the next).
		if p.IsCatalogScan() {
			return catalogScanLabel(p, verbose, nm)
		}
		if len(p.Rows) <= 1 {
			return "Result"
		}
		name := "*VALUES*"
		if d := nm.disambiguatedName(p); d != "" {
			name = d
		}
		return "Values Scan on " + pgQuoteIdent(name)
	case *optimizer.Join:
		// S3 (0134-0001 P2, class 7a): PG interpolates the join type
		// into the node name (explain.c jointype switch 1712-1763, text
		// rule 1754-1758). Base words are explain.c's pname: T_NestLoop
		// 1421 "Nested Loop", T_MergeJoin 1424 "Merge", T_HashJoin 1428
		// "Hash" — "Join" is appended by the jointype rule. NullAware and
		// BuildLeft remain planner fields the executor consumes; only the
		// label rendering changed (no more "(TYPE)", "NULL-AWARE" or
		// "build=left" annotations).
		algo := "Nested Loop"
		if p.Algo == optimizer.JoinAlgoHash {
			algo = "Hash"
		}
		if p.Algo == optimizer.JoinAlgoMerge {
			algo = "Merge"
		}
		// PG's prefix is the generic parallel_aware rule (explain.c:1630),
		// and for a join `parallel_aware` is set only by the
		// `parallel_hash = true` hash join (create_hashjoin_path:
		// parallel_aware = consider_parallel && parallel_hash; merge and
		// nested-loop joins are never parallel-aware). M0146-0002: goopg
		// now has that node — participants build a partial inner into one
		// shared table — so the prefix follows Join.ParallelHash. The
		// complete-inner partial hash join (leader-prebuilt table, R7's
		// earlier reason for the prefix) is PG's plain `Hash Join`.
		if p.ParallelHash && p.Algo == optimizer.JoinAlgoHash {
			return "Parallel " + outerJoinLabel(algo, p.Type, p.NoMatch)
		}
		return outerJoinLabel(algo, p.Type, p.NoMatch)
	case *optimizer.Gather:
		return "Gather"
	case *optimizer.GatherMerge:
		return "Gather Merge"
	case *optimizer.Distinct:
		// goopg's *Distinct is a HASHED dedup of the whole row: PG's
		// AGG_HASHED Agg for SELECT DISTINCT and for a hashed UNION alike,
		// labelled `HashAggregate` with a `Group Key:` line (M0141-S2b-4d;
		// the sorted candidate is a *DistinctOn, labelled `Unique`).
		return "HashAggregate"
	case *optimizer.Aggregate:
		// P9: PG prefixes a split aggregate's two halves with "Partial " and
		// "Finalize " (explain.c, from the Agg node's aggsplit). Without them
		// a parallel plan shows two identical HashAggregate lines stacked with
		// a Gather between, which reads as a bug rather than as the split it
		// is. This is the prefix P2's rename was sequenced to protect.
		prefix := ""
		switch p.Mode {
		case optimizer.AggModePartial:
			prefix = "Partial "
		case optimizer.AggModeFinal:
			prefix = "Finalize "
		}
		if p.GroupingSets != nil {
			// M0125-0048: one node, one hash table per non-empty grouping
			// set. PG's consider_groupingsets_paths (planner.c) hashes every
			// non-empty set and, when an empty set (a grand total) is present,
			// computes it in the sorted phase: AGG_MIXED, labelled
			// MixedAggregate (explain.c). Without an empty set it is
			// AGG_HASHED, a HashAggregate. The per-set keys are the
			// `Hash Key:` / `Group Key: ()` detail lines (emitNodeDetailLines).
			// M0146-0020.
			// M0146-0020a: a single rollup computed in one sorted pass is
			// AGG_SORTED, `GroupAggregate`.
			if p.Strategy == optimizer.AggStrategySorted {
				if len(p.HashedRollups) > 0 {
					return prefix + "MixedAggregate"
				}
				if len(p.Rollups) > 0 && len(p.Rollups[0].Order) > 0 {
					return prefix + "GroupAggregate"
				}
				if _, ok := optimizer.RollupChainOrder(p.GroupingSets); ok {
					return prefix + "GroupAggregate"
				}
			}
			if groupingSetsHaveEmpty(p.GroupingSets) {
				if len(p.GroupingSets) == 1 {
					return prefix + "Aggregate" // GROUP BY (): AGG_PLAIN
				}
				return prefix + "MixedAggregate"
			}
			return prefix + "HashAggregate"
		}
		if len(p.GroupExprs) == 0 {
			// M0146-0102: a keyless GROUPED aggregate is PG's AGG_SORTED
			// with zero columns — "GroupAggregate", or the Group node when
			// it computes no aggregate (create_group_path).
			if p.GroupedNoKeys && p.GroupingSets == nil {
				if len(p.Aggs) == 0 && !p.DroppedAggs {
					return "Group"
				}
				return prefix + "GroupAggregate"
			}
			// PG labels an ungrouped aggregate (AGG_PLAIN) "Aggregate"
			// regardless of strategy, so this one is already faithful.
			return prefix + "Aggregate"
		}
		// P2 (docs/design/parallel-query/06 §4.1): this used to say
		// "GroupAggregate", which in PG means specifically the SORTED,
		// streaming strategy (AGG_SORTED). goopg has exactly one grouped
		// implementation and it is a hash aggregate — aggregateOp.Open
		// builds `groups := map[string]*groupRuntime{}` for every case,
		// with no sorted/streaming variant and no hash-agg spill. The label
		// was therefore describing a strategy the engine does not have.
		//
		// Corrected here rather than later because P5 prefixes these labels
		// with "Partial "/"Finalize " for parallel aggregation, which would
		// otherwise cement "Partial GroupAggregate" onto a hash node.
		//
		// S5 (0134-0001 P2): the "(%d keys)" suffix is gone — PG's AGG_HASHED
		// label is a bare "HashAggregate" (explain.c:1549). The grouping
		// expressions render as a separate "Group Key: <exprs>" detail line
		// (emitNodeDetailLines; show_agg_keys, explain.c:2616-2636).
		//
		// S8 (M0134-0001): the Strategy field now discriminates. PG labels
		// AGG_SORTED "GroupAggregate" and AGG_HASHED "HashAggregate"
		// (explain.c:1531-1553). The planner does not set Strategy yet, so a
		// hand-built node is the only way this renders GroupAggregate today.
		if p.Strategy == optimizer.AggStrategySorted {
			// M0146-0023: a sorted grouping with no aggregate is PG's Group
			// node (create_group_path: GROUP BY without aggregates),
			// labelled bare "Group" in every split mode (explain.c T_Group).
			if len(p.Aggs) == 0 && !p.DroppedAggs {
				return "Group"
			}
			return prefix + "GroupAggregate"
		}
		return prefix + "HashAggregate"
	case *optimizer.WindowAgg:
		// PG labels this node bare "WindowAgg" (explain.c:1575,
		// `pname = sname = "WindowAgg"`) — the window-function count is not
		// part of the label at any verbosity. goopg printed
		// "WindowAgg (N funcs)", which is text vanilla PG never emits, so
		// every windowed plan differed from PG's in a way that had nothing
		// to do with the plan (plan-parity-fix-take2 R2, 22 occurrences over
		// TPC-DS). Fixed here rather than forgiven in the comparator: the
		// two engines' plan text should coincide because the plans do.
		//
		// No sibling to keep in sync — the other *optimizer.WindowAgg case
		// in this file is the children accessor, not a second renderer.
		return "WindowAgg"
	case *optimizer.ForeignScan:
		return foreignScanLabel(p, verbose, nm)
	case *optimizer.SeqScan:
		// S17 (0134-0001): "Parallel " prefix mirrors PG's plan->parallel_aware
		// (explain.c:1630-1631), stamped once at Gather-construction time by
		// parallel.go's stampParallelScan — see optimizer.SeqScan.Parallel.
		//
		// SIBLING PAIR: describePlanVerbose's *optimizer.SeqScan case (above,
		// verbose=true path) has its own independent return statements rather
		// than delegating here, so it applies the SAME prefix logic itself —
		// PG's prefix is verbose-independent (explain.c:1630-1631), so if
		// these two ever disagree, EXPLAIN VERBOSE silently drops the label
		// EXPLAIN (plain) shows.
		parallelPrefix := ""
		if p.Parallel {
			parallelPrefix = "Parallel "
		}
		if dname := nm.disambiguatedName(n); dname != "" {
			return parallelPrefix + seqScanLabel(p) + " on " + scanTargetRef(explainRelName(p.Table, verbose), dname)
		}
		if p.Alias != "" && p.Alias != p.Table.Name {
			return fmt.Sprintf("%s%s on %s %s", parallelPrefix, seqScanLabel(p), explainRelName(p.Table, verbose), explainIdent(p.Alias))
		}
		return fmt.Sprintf("%s%s on %s", parallelPrefix, seqScanLabel(p), explainRelName(p.Table, verbose))
	case *optimizer.IndexScan:
		// C-19c: verbose-independent prefix, same source as the plain arm.
		parallelPrefix := ""
		if p.Parallel {
			parallelPrefix = "Parallel "
		}
		if dname := nm.disambiguatedName(n); dname != "" {
			return fmt.Sprintf("%sIndex Scan%s using %s on %s", parallelPrefix, indexScanDirection(p.Backward), explainIndexName(p.Index), scanTargetRef(explainRelName(p.Table, verbose), dname))
		}
		// P0-04: same alias branch as the verbose arm above.
		if p.Alias != "" && p.Alias != p.Table.Name {
			return fmt.Sprintf("%sIndex Scan%s using %s on %s %s", parallelPrefix, indexScanDirection(p.Backward), explainIndexName(p.Index), explainRelName(p.Table, verbose), explainIdent(p.Alias))
		}
		return fmt.Sprintf("%sIndex Scan%s using %s on %s", parallelPrefix, indexScanDirection(p.Backward), explainIndexName(p.Index), explainRelName(p.Table, verbose))
	case *optimizer.IndexOnlyScan:
		// M0118-0009 (design 0118-0102): horizons.spec inspects the IOS
		// label via `EXPLAIN (COSTS OFF)` (pruner_query_plan) — mirror
		// upstream's "Index Only Scan using <idx> on <table>".
		// S6 max rewrite: PG puts " Backward" between the scan name and
		// " using" for a backward index scan (ExplainIndexScanDetails,
		// explain.c:4330-4336).
		dir := ""
		if p.Backward {
			dir = " Backward"
		}
		// M0134-0189: "Parallel " prefix, same rule and same source as the
		// SeqScan / BitmapHeapScan arms — plan->parallel_aware stamped once by
		// stampParallelScan, never inferred from sitting under a Gather. This
		// arm exists in BOTH describePlanVerbose and describePlan and the two
		// must agree: PG's prefix is verbose-independent (explain.c:1630).
		parallelPrefix := ""
		if p.Parallel {
			parallelPrefix = "Parallel "
		}
		if dname := nm.disambiguatedName(n); dname != "" {
			return fmt.Sprintf("%sIndex Only Scan%s using %s on %s", parallelPrefix, dir, explainIndexName(p.Index), scanTargetRef(indexOnlyRelName(p, func(q string) string { return explainRelName(p.Table, verbose) }), dname))
		}
		// A-01(i): same alias branch as the verbose arm above.
		if p.Alias != "" && p.Table != nil && p.Alias != p.Table.Name {
			return fmt.Sprintf("%sIndex Only Scan%s using %s on %s %s", parallelPrefix, dir, explainIndexName(p.Index), explainRelName(p.Table, verbose), explainIdent(p.Alias))
		}
		return fmt.Sprintf("%sIndex Only Scan%s using %s on %s", parallelPrefix, dir, explainIndexName(p.Index), explainRelName(p.Table, verbose))
	case *optimizer.Insert:
		return modifyTargetLabel("Insert on "+explainRelName(p.Table, verbose), p.Table, p.Alias)
	case *optimizer.Update:
		return modifyTargetLabel(foreignModifyLabel(p.Foreign, "Update on "+modifyTargetRef(explainRelName(p.Table, verbose), p.Tree)), p.Table, p.Alias)
	case *optimizer.Delete:
		return modifyTargetLabel(foreignModifyLabel(p.Foreign, "Delete on "+modifyTargetRef(explainRelName(p.Table, verbose), p.Tree)), p.Table, p.Alias)
	case *optimizer.DDL:
		return fmt.Sprintf("DDL %T", p.Stmt)
	case *optimizer.Transaction:
		return fmt.Sprintf("Transaction (%v)", p.Verb)
	case *optimizer.Checkpoint:
		return "Checkpoint"
	case *optimizer.Utility:
		return fmt.Sprintf("Utility %T", p.Stmt)
	case *optimizer.Copy:
		return fmt.Sprintf("Copy %s", p.Table.QualifiedName())
	case *optimizer.Explain:
		return "Explain"
	case *optimizer.CTEScan:
		// take2 P0-01: a CTEScan whose body is a bare WorkTableScan is the
		// RECURSIVE SELF-REFERENCE, not an ordinary CTE reference — with.go
		// registers the working table as the CTE's body while planning the
		// recursive term. PG renders it as a leaf `WorkTable Scan on <name>`
		// (oracle: `->  WorkTable Scan on t t_1`), never as a CTE Scan, and
		// gives it no `CTE <name>` section of its own.
		if isRecursiveSelfRef(p) {
			alias := p.Alias
			if name := nm.disambiguatedName(n); name != "" {
				alias = name
			}
			if p.Child.(*optimizer.WorkTableScan).Store != nil {
				return "Named Tuplestore Scan"
			}
			if alias != "" && alias != p.Name {
				return fmt.Sprintf("WorkTable Scan on %s %s", explainIdent(p.Name), explainIdent(alias))
			}
			return fmt.Sprintf("WorkTable Scan on %s", p.Name)
		}
		// An inlined CTE is PG's subquery RTE, named by its reference.
		if p.Inlined() {
			alias := p.Alias
			if alias == "" {
				alias = p.Name
			}
			if dname := nm.disambiguatedName(n); dname != "" {
				alias = dname
			}
			return "Subquery Scan on " + pgQuoteIdent(alias)
		}
		// M0146-0005cp: a CTE referenced twice without aliases is two
		// range-table entries named after the CTE, so set_rtable_names
		// suffixes the later one (`CTE Scan on ssales ssales_1`, TPC-DS
		// Q24), as it does for a table scanned twice.
		if dname := nm.disambiguatedName(n); dname != "" {
			return "CTE Scan on " + scanTargetRef(p.Name, dname)
		}
		// Mirrors upstream's "CTE Scan on <name>" label; the
		// alias is rendered separately when distinct so output
		// like `WITH a AS (SELECT 1) SELECT * FROM a x` shows
		// `CTE Scan on a x`.
		if p.Alias != "" && p.Alias != p.Name {
			return fmt.Sprintf("CTE Scan on %s %s", explainIdent(p.Name), explainIdent(p.Alias))
		}
		return fmt.Sprintf("CTE Scan on %s", p.Name)
	case *optimizer.SubqueryScan:
		// M0146-0005w: PG's "Subquery Scan on <alias>" (explain.c), the
		// alias through quote_identifier — `"*SELECT* 1"` (M0146-0093).
		return "Subquery Scan on " + pgQuoteIdent(p.Alias)
	case *optimizer.LockRows:
		// Mirrors upstream's "LockRows" label; per-relation
		// detail is too verbose for the single-line label and
		// is left to a future VERBOSE-only extension.
		return "LockRows"
	case *optimizer.OrdinalityWrap:
		// WITH ORDINALITY wrapper; also reused by the S4a scalar
		// residual rewrite to tag the outer side with a per-row
		// ordinal (preserving duplicate-row multiplicity through
		// the aggregate-above-join shape).
		if fn := functionWithOrdinality(p); fn != nil {
			return describePlanMode(fn, nm, verbose)
		}
		return "Ordinality"
	case *optimizer.BitmapHeapScan:
		// PG's "Bitmap Heap Scan on <table>" (explain.c). goopg had NO arm for
		// this node at all, so a bitmap scan printed its Go type
		// (`*optimizer.BitmapHeapScan`) — which is also why a plan census
		// grepping for the PG label read zero even once bitmap scans were being
		// chosen.
		if p.Table == nil {
			// A nil Table is a producer bug, not a rendering case. Printing
			// the Go type here was the SAME defect this arm's comment above
			// describes — and it would also defeat the node-type coverage
			// test (P0-01), which cannot distinguish a %T returned by a
			// covered arm from the switch's fallthrough. Render the node
			// name PG uses and let the missing relation be conspicuous.
			return "Bitmap Heap Scan"
		}
		// PG prefixes "Parallel " for a parallel-aware bitmap heap scan
		// (explain.c ExplainNode, plan->parallel_aware), as the SeqScan and
		// IndexScan arms do; the flag is stamped at Gather construction
		// (M0134-0001 S17) but this arm never read it.
		label := "Bitmap Heap Scan on "
		if p.Parallel {
			label = "Parallel " + label
		}
		rel := explainRelName(p.Table, verbose)
		if verbose {
			rel = schemaQualify(rel)
		}
		if dname := nm.disambiguatedName(n); dname != "" {
			return label + scanTargetRef(rel, dname)
		}
		// P0-04: alias branch, same rule as the SeqScan arm.
		if p.Alias != "" && p.Alias != p.Table.Name {
			return label + rel + " " + explainIdent(p.Alias)
		}
		return label + rel
	case *optimizer.TidScan:
		if dname := nm.disambiguatedName(n); dname != "" {
			return "Tid Scan on " + scanTargetRef(explainRelName(p.Table, verbose), dname)
		}
		if p.Alias != "" && p.Alias != p.Table.Name {
			return "Tid Scan on " + explainRelName(p.Table, verbose) + " " + explainIdent(p.Alias)
		}
		return "Tid Scan on " + explainRelName(p.Table, verbose)
	case *optimizer.BitmapIndexScan:
		// PG names the INDEX here, not the table.
		if p.Index == nil {
			// See the BitmapHeapScan arm above: a %T from a COVERED arm is
			// indistinguishable from the fallthrough, so P0-01's coverage
			// test cannot pin this node while it can return a Go type.
			return "Bitmap Index Scan"
		}
		return "Bitmap Index Scan on " + explainIndexName(p.Index)
	case *optimizer.BitmapAnd:
		return "BitmapAnd"
	case *optimizer.BitmapOr:
		return "BitmapOr"
	case *optimizer.NestedLoopIndexJoin:
		// M0054-0006: this node is always a nested loop; S3
		// (0134-0001 P2) applies the same PG label rule as the
		// parameterised Join above. The inner IndexScan node renders
		// its own label (`Index Scan using <idx> on <table>`) below.
		return outerJoinLabel("Nested Loop", p.Type, p.NoMatch)
	case *optimizer.Memoize:
		return "Memoize"
	case *optimizer.Materialize:
		return "Materialize"
	case *optimizer.Merge:
		return "Merge on " + modifyTargetRef(explainRelName(p.Target, verbose), p.Tree)
	case *optimizer.MaterializedCTEScan:
		if dname := nm.disambiguatedName(n); dname != "" {
			return "CTE Scan on " + scanTargetRef(p.Name, dname)
		}
		return "CTE Scan on " + scanTargetRef(p.Name, p.Alias)
	case *optimizer.SetOp:
		// M0125-0037(i): this node used to fall through to the `%T`
		// default and print the raw Go type name `*planner.SetOp` —
		// with no children, because planChildren had no case for it
		// either. TPC-DS Q5/Q18/Q67 therefore rendered as four-line
		// plans with the whole query body invisible, and M0125-0026
		// could not classify them at all.
		//
		// PG's vocabulary (explain.c ExplainNode, T_SetOp) is:
		//   UNION ALL          -> Append          (no SetOp node at all)
		//   UNION (distinct)   -> HashAggregate over Append
		//   INTERSECT / EXCEPT -> "HashSetOp <cmd>" (SETOP_HASHED),
		//                         cmd one of Intersect / Intersect All /
		//                         Except / Except All
		// goopg has ONE fused node for all of these (operators_setop.go:
		// `streaming` for UNION ALL, buffered multiset otherwise), so the
		// two exact mappings are used verbatim and the UNION-distinct case
		// prints `HashSetOp Union` — a spelling PG never emits, chosen
		// because it cannot be confused with a PG node that means
		// something else (PG's SetOpCmd has no Union member). The
		// two-node HashAggregate/Append shape PG uses there is a
		// deferral-ledger row, not a silent divergence.
		return setOpNodeName(p)
	case *optimizer.GenerateSeries:
		// M0134-0001 P2 S2: SRF FROM-clause scans render as PG's
		// `Function Scan on <func> [<alias>]` (explain.c T_FunctionScan
		// 1465-1466) instead of leaking the Go type via the %T fallback.
		return srfFunctionScanLabel("generate_series", cmp.Or(nm.disambiguatedName(n), p.Alias))
	case *optimizer.GenerateSubscripts:
		return srfFunctionScanLabel("generate_subscripts", p.Alias)
	case *optimizer.FromUnnest:
		if p.FuncName != "" {
			return srfFunctionScanLabel(p.FuncName, p.Alias)
		}
		return srfFunctionScanLabel("unnest", p.Alias)
	case *optimizer.UserSrfScan:
		// PG's get_func_name returns the BARE function name in both plain
		// and verbose modes; the schema is prepended only under VERBOSE
		// (explain.c:4490-4500: plain emits ` <objectname>`, verbose emits
		// ` <namespace>.<objectname>`). So plain output must not qualify.
		return srfFunctionScanLabel(p.Routine.Name, cmp.Or(nm.disambiguatedName(n), p.Alias))
	case *optimizer.ProjectSet:
		// PG renders a SELECT-list SRF as a bare `ProjectSet` label
		// (explain.c T_ProjectSet 1382-1384): no `on <funcname>`, no
		// Function Call detail. Its child renders beneath it.
		return "ProjectSet"

	// ---------------------------------------------------------------
	// take2 P0-01: the eighteen node types that had no arm and therefore
	// rendered their Go type name into user-visible EXPLAIN output. Verified
	// live before this change — `EXPLAIN SELECT * FROM regexp_matches(...)`
	// on goopg printed `*optimizer.FromRegexpMatches`, and a WITH RECURSIVE
	// query printed `*optimizer.RecursiveUnion`. Every label below was read
	// off PostgreSQL 18.3 (the :65432 reference cluster) rather than guessed;
	// where PG has no counterpart at all, the comment says so.
	// ---------------------------------------------------------------

	case *optimizer.RecursiveUnion:
		// PG: `Recursive Union` (explain.c T_RecursiveUnion). Confirmed on
		// the oracle with `WITH RECURSIVE t(n) AS (...) SELECT * FROM t`.
		return "Recursive Union"

	case *optimizer.WorkTableScan:
		// PG: `WorkTable Scan on <cte> <alias>` — the oracle prints
		// `WorkTable Scan on t t_1`. goopg's node carries NO name (the
		// struct is `{pos, schema}`), so the relation half cannot be
		// rendered and the bare node name is emitted. That missing name is a
		// real parity gap, not a rendering choice; it is recorded as such
		// rather than invented here.
		return "WorkTable Scan"

	case *optimizer.DistinctOn:
		// PG has no DistinctOn node: `SELECT DISTINCT ON (k) ...` plans as
		// `Unique` over a Sort, and the oracle confirms the top label is
		// `Unique`. goopg fuses the two into one node, so the sort is not
		// separately visible — a shape divergence the parity instrument
		// should COUNT, which it cannot do while the label is a Go type.
		// A hashed one is create_unique_plan's AGG_HASHED Agg for a
		// unique-ified semijoin RHS, which PG prints as HashAggregate.
		if p.Hashed {
			return "HashAggregate"
		}
		return "Unique"

	case *optimizer.RowsFrom:
		// PG plans `ROWS FROM (f(), g())` as a single FunctionScan and names
		// the FIRST function: the oracle prints `Function Scan on
		// generate_series` for `ROWS FROM (generate_series(1,3),
		// generate_series(1,2))`.
		if name, _ := srfFunctionCallArgs(firstRowsFromFunc(p)); name != "" {
			return srfFunctionScanLabel(name, "")
		}
		return "Function Scan"

	case *optimizer.ScalarFuncScan:
		// A non-set-returning function in FROM. PG renders
		// `Function Scan on <name> <alias>` — confirmed with
		// `FROM nation n, abs(n.n_nationkey) a`. (A constant-foldable call
		// such as `FROM abs(-1)` collapses to `Result` on PG before it ever
		// reaches a scan node, which is a planning difference, not a label.)
		if fc, ok := p.Func.(*optimizer.FuncCall); ok && fc.Name != "" {
			return srfFunctionScanLabel(fc.Name, "")
		}
		return "Function Scan"

	// The remaining twelve are built-in table functions. PG renders every one
	// as `Function Scan on <funcname>`; each label below was confirmed
	// individually against the oracle where the function exists there.
	case *optimizer.FromRegexpMatches:
		return srfFunctionScanLabel("regexp_matches", "")
	case *optimizer.FromRegexpSplitToTable:
		return srfFunctionScanLabel("regexp_split_to_table", "")
	case *optimizer.PgAvailableWalSummaries:
		if f := n.(*optimizer.PgAvailableWalSummaries).Func; f != "" {
			return srfFunctionScanLabel(f, "")
		}
		return srfFunctionScanLabel("pg_available_wal_summaries", "")
	case *optimizer.PgGetCatalogForeignKeys:
		return srfFunctionScanLabel("pg_get_catalog_foreign_keys", "")
	case *optimizer.PgGetPublicationTables:
		return srfFunctionScanLabel("pg_get_publication_tables", "")
	case *optimizer.PgGetSequenceData:
		return srfFunctionScanLabel("pg_get_sequence_data", "")
	case *optimizer.PgWalSummaryContents:
		return srfFunctionScanLabel("pg_wal_summary_contents", "")
	case *optimizer.PgInputErrorInfo:
		return srfFunctionScanLabel("pg_input_error_info", "")
	case *optimizer.PgOptionsToTable:
		return srfFunctionScanLabel("pg_options_to_table", "")
	case *optimizer.PgPartitionTree:
		// One node serves two functions; the label must follow the field or
		// half the plans would name the wrong one.
		if p.FuncName != "" {
			return srfFunctionScanLabel(p.FuncName, "")
		}
		return srfFunctionScanLabel("pg_partition_tree", "")
	case *optimizer.TSTokenType:
		return srfFunctionScanLabel("ts_token_type", "")
	case *optimizer.VerifyHeapam:
		// amcheck's function. Built in to goopg; an extension on PG, so the
		// reference cluster cannot render it — the label follows the same
		// `Function Scan on <name>` rule every other table function does.
		return srfFunctionScanLabel("verify_heapam", "")

	case *optimizer.Call:
		// PG has NO label for this: `EXPLAIN CALL p()` is a syntax error
		// upstream, because CALL is not in EXPLAIN's grammar. goopg accepts
		// it and reaches this renderer, which is itself a divergence — but
		// one to record, not to fix by printing a Go type name. The label is
		// goopg's own and is marked as such.
		return "Call"
	}
	return fmt.Sprintf("%T", n)
}

// isRecursiveSelfRef reports whether a CTEScan is the self-reference inside a
// WITH RECURSIVE term rather than an ordinary reference to a materialised CTE.
//
// internal/optimizer/with.go registers the CTE's body as a bare WorkTableScan
// while planning the recursive member, so every reference the recursive term
// makes to its own name resolves to a CTEScan wrapping that node. PG models the
// same thing as a distinct T_WorkTableScan plan node and renders it as a leaf,
// with no `CTE <name>` section — so goopg must not hoist a section for it
// either, or a WITH RECURSIVE plan prints the CTE header twice.
func isRecursiveSelfRef(p *optimizer.CTEScan) bool {
	if p == nil {
		return false
	}
	_, ok := p.Child.(*optimizer.WorkTableScan)
	return ok
}

// firstRowsFromFunc returns the first function node of a ROWS FROM list, or
// nil. PG names that function in the FunctionScan label (see the RowsFrom arm).
func firstRowsFromFunc(p *optimizer.RowsFrom) optimizer.Node {
	if len(p.Funcs) == 0 {
		return nil
	}
	return p.Funcs[0]
}

// setOpNodeName renders a SetOp's PG-style label — see the
// describePlan case above for the mapping rationale.
func setOpNodeName(p *optimizer.SetOp) string {
	if setOpRendersAsAppend(p) && len(p.MergeKeys) > 0 {
		// M0141-S2b-4c: an ordered-merge UNION ALL chain is PG's Merge Append.
		return "Merge Append"
	}
	if setOpRendersAsAppend(p) {
		// M0145-0004a: PG's prefix is the generic parallel_aware rule
		// (explain.c:1630), the same one the *SeqScan and *Join arms
		// already honour — a partial PathSetOp under a Gather is a
		// "Parallel Append", and the flag rides the node because the
		// plan-parity walk parses the label.
		if p.ParallelAware {
			return "Parallel Append"
		}
		return "Append"
	}
	if len(p.MergeKeys) > 0 {
		// M0146-0005q: SETOP_SORTED renders as plain "SetOp <cmd>".
		return "SetOp " + setOpCommandName(p)
	}
	return "HashSetOp " + setOpCommandName(p)
}

// setOpRendersAsAppend reports whether p is a UNION ALL, which PG
// plans as a plain Append with no SetOp node. This is also the shape
// the planner builds for partition / inheritance expansion
// (planner.go:2495 and :2545 construct `SetOp{All: true}` chains),
// so getting this branch right is what keeps a partitioned scan from
// printing as a set operation.
func setOpRendersAsAppend(p *optimizer.SetOp) bool {
	return p.All && p.Op == parser.SetOpUnion
}

// setOpCommandName mirrors explain.c's SETOPCMD_* text (the token PG
// appends after the node name, and its JSON "Command" property).
func setOpCommandName(p *optimizer.SetOp) string {
	var cmd string
	switch p.Op {
	case parser.SetOpIntersect:
		cmd = "Intersect"
	case parser.SetOpExcept:
		cmd = "Except"
	default:
		cmd = "Union"
	}
	if p.All {
		cmd += " All"
	}
	return cmd
}

// branchKeysOf is SetOp.KeysOf of p, or of its first branch.
func branchKeysOf(p *optimizer.SetOp, branches []optimizer.Node) optimizer.Node {
	if p.KeysOf != nil || len(branches) == 0 {
		return p.KeysOf
	}
	if pr, ok := branches[0].(*optimizer.Project); ok {
		if so, ok := pr.Child.(*optimizer.SetOp); ok {
			return so.KeysOf
		}
	}
	return nil
}

// setOpAppendBranches flattens a left-deep chain of UNION ALL SetOps
// into the flat child list PG's single Append carries. goopg builds
// `a UNION ALL b UNION ALL c` as SetOp(SetOp(a,b),c); without this,
// EXPLAIN would print nested Appends where PG prints one with three
// children, and TPC-DS Q5's five-branch union would render five levels
// deep. Only ALL-union links are absorbed — an INTERSECT or EXCEPT in
// the chain is a real node and keeps its own line.
//
// A Merge Append chain (MergeKeys set, M0141-S2b-4c) absorbs only merge links
// and a plain Append chain only plain links: an Append beneath a Merge
// Append, or the reverse, is a separate node in PG and keeps its own line.
// appendRelMergeKeyParts renders an inheritance appendrel's Merge Append keys
// (SetOp.RTID set, M0148-0001c). PG's MergeAppend sort columns are the
// parent rel's Vars (the appendrel's reltarget), so explain.c's
// show_merge_append_keys deparses them against the parent RTE's
// set_rtable_names name — `minmaxtest.f1` for the first InitPlan,
// `minmaxtest_5.f1 DESC` for the second — never a member scan's. ok=false
// for any other SetOp or a non-column key.
func appendRelMergeKeyParts(p *optimizer.SetOp, reg *subPlanReg, qualify bool) ([]string, bool) {
	rtid := p.RTID
	if len(p.PartitionwiseParents) == 1 {
		rtid = p.PartitionwiseParents[0].RTID
	}
	joined := len(p.PartitionwiseParents) > 1
	if rtid == 0 && !joined || p.SubpartitionMerge {
		return nil, false
	}
	name := ""
	nm := reg.names()
	if nm != nil {
		name = nm.bySource[rtid]
	}
	full := make([]string, 0, len(p.MergeKeys))
	for _, k := range p.MergeKeys {
		col, ok := k.Expr.(*optimizer.ColumnRef)
		if !ok {
			return nil, false
		}
		if joined { // each column is one of a parent
			s := nm.resolvedColumn(p, col.Index, false)
			if s == "" {
				return nil, false
			}
			full = append(full, s+sortOrderSuffix(k))
			continue
		}
		s := col.Name
		if qualify && name != "" {
			s = name + "." + col.Name
		}
		full = append(full, s+sortOrderSuffix(k))
	}
	return full, true
}

func setOpAppendBranches(p *optimizer.SetOp, out []optimizer.Node) []optimizer.Node {
	return append(out, optimizer.AppendMembers(p)...)
}

// joinLabel renders PG's EXPLAIN node name for a join, mirroring the
// jointype switch at postgres/src/backend/commands/explain.c:1712-1763
// (word: Left/Right/Full/Semi/Anti; Inner and Cross are never spelled)
// and the text-format rule at 1754-1758: a non-INNER jointype appends
// " <Type> Join"; an INNER appends " Join" unless the node is a
// NestLoop. CROSS JOIN is folded to JOIN_INNER during parse transform
// (parse_clause.c), so it renders through the Inner path — a bare
// "Nested Loop" for a nested-loop cross join. algo is the base node
// word ("Nested Loop" / "Hash" / "Merge").
func joinLabel(algo string, t optimizer.JoinType) string {
	switch t {
	case optimizer.JoinTypeInner, optimizer.JoinTypeCross:
		if algo == "Nested Loop" {
			return algo
		}
		return algo + " Join"
	case optimizer.JoinTypeLeft:
		return algo + " Left Join"
	case optimizer.JoinTypeRight:
		return algo + " Right Join"
	case optimizer.JoinTypeFull:
		return algo + " Full Join"
	case optimizer.JoinTypeSemi:
		return algo + " Semi Join"
	case optimizer.JoinTypeAnti:
		return algo + " Anti Join"
	case optimizer.JoinTypeRightSemi:
		return algo + " Right Semi Join"
	case optimizer.JoinTypeRightAnti:
		return algo + " Right Anti Join"
	}
	return "?"
}

// outerJoinLabel is joinLabel for a join that may be a NoMatch one.
func outerJoinLabel(algo string, t optimizer.JoinType, noMatch bool) string {
	switch {
	case noMatch && t == optimizer.JoinTypeRight:
		t = optimizer.JoinTypeRightAnti
	case noMatch:
		t = optimizer.JoinTypeAnti
	}
	return joinLabel(algo, t)
}

// planChildren returns the child plan nodes EXPLAIN should
// recurse into. Limited to the subset of node types whose
// children are public Node fields. Update/Delete additionally
// walk their FROM/USING scans (M0097-0065/-0076) alongside the
// target-table Child; note the executor extracts their Child's
// scan info directly (extractScan) rather than Build()-ing it as
// a nested instrumented Operator, so EXPLAIN ANALYZE won't have
// per-node actual-rows/time stats for it (falls back to the
// cost-estimate-only line — see walkPlanAnalyzeFiltered's
// `stats[n]` miss path). Returns nil for leaf nodes.
func planChildren(n optimizer.Node) []optimizer.Node {
	switch p := n.(type) {
	case *optimizer.Project:
		return []optimizer.Node{p.Child}
	case *optimizer.Result:
		// Childless Result (S6): the InitPlan hangs off the SubqueryExpr
		// target, not a child scan, so the node renders no children. A
		// Result-with-child (S6 Slice 3d const-arg rewrite) renders its inner
		// scan beneath it — the oracle's `-> Result / One-Time Filter: / ->
		// Seq Scan on tenk1` (aggregates.out:1198-1200).
		if p.Child != nil {
			return []optimizer.Node{p.Child}
		}
		return nil
	case *optimizer.Filter:
		return []optimizer.Node{p.Child}
	case *optimizer.Sort:
		return []optimizer.Node{p.Child}
	case *optimizer.IncrementalSort:
		// M0141-S7-exec-a: mirrors Sort's own arm, added to satisfy
		// TestEveryPlanNodeWithChildrenIsWalked (unreachable in production
		// until M0141-S7-exec-b wires createPlanNode).
		return []optimizer.Node{p.Child}
	case *optimizer.Limit:
		return []optimizer.Node{p.Child}
	case *optimizer.Gather:
		return []optimizer.Node{p.Child}
	case *optimizer.GatherMerge:
		return []optimizer.Node{p.Child}
	case *optimizer.Distinct:
		return []optimizer.Node{p.Child}
	case *optimizer.Aggregate:
		return []optimizer.Node{p.Child}
	case *optimizer.WindowAgg:
		return []optimizer.Node{p.Child}
	case *optimizer.Join:
		return []optimizer.Node{p.Left, p.Right}
	case *optimizer.Insert:
		return []optimizer.Node{p.Source}
	case *optimizer.Update:
		out := make([]optimizer.Node, 0, 1+len(p.FromScans))
		out = append(out, p.Child)
		out = append(out, p.FromScans...)
		return out
	case *optimizer.Delete:
		out := make([]optimizer.Node, 0, 1+len(p.UsingScans))
		out = append(out, p.Child)
		out = append(out, p.UsingScans...)
		return out
	case *optimizer.CTEScan:
		// The recursive self-reference renders as a LEAF `WorkTable Scan`,
		// matching PG: descending would print the working table's anchor
		// schema as a phantom subtree beneath it.
		if isRecursiveSelfRef(p) {
			return nil
		}
		return []optimizer.Node{p.Child}
	case *optimizer.SubqueryScan:
		// M0146-0005w: the wrapper renders `Subquery Scan on <alias>`
		// with the subplan beneath it, as in PG.
		return []optimizer.Node{p.Child}
	case *optimizer.LockRows:
		return []optimizer.Node{p.Child}
	case *optimizer.OrdinalityWrap:
		if functionWithOrdinality(p) != nil {
			return nil
		}
		return []optimizer.Node{p.Child}
	case *optimizer.NestedLoopIndexJoin:
		// M0054-0006: render outer driver and inner index probe. With an
		// S7 Memoize attached, the cache node renders between the join
		// and the probe (InnerMemo.Child aliases p.Inner).
		if p.InnerMemo != nil {
			return []optimizer.Node{p.Outer, p.InnerMemo}
		}
		return []optimizer.Node{p.Outer, p.Inner}
	case *optimizer.BitmapHeapScan:
		// The bitmap qual tree renders BENEATH the heap scan, as in PG.
		if p.Outer == nil {
			return nil
		}
		return []optimizer.Node{p.Outer}
	case *optimizer.BitmapAnd:
		return p.Inputs
	case *optimizer.BitmapOr:
		return p.Inputs
	case *optimizer.Memoize:
		return []optimizer.Node{p.Child}
	case *optimizer.Materialize:
		return []optimizer.Node{p.Child}
	case *optimizer.Merge:
		if p.TargetRows != nil {
			return []optimizer.Node{p.TargetRows, p.Source}
		}
		return []optimizer.Node{p.Source}

	// take2 P0-01: four node types carried children that this walker never
	// visited, so their ENTIRE SUBTREE was absent from EXPLAIN — the same
	// class of defect as M0125-0037(i)'s missing SetOp arm above, which
	// truncated Q5/Q18/Q67 to a four-line plan. Measured before the fix:
	//
	//   goopg   SELECT DISTINCT ON (k) ...  ->  "Unique"          (one line)
	//   PG 18.3 same query                  ->  Unique / Sort / Seq Scan
	//
	// A truncated plan is worse for a parity census than a mislabelled one:
	// the missing rows read as agreement on everything they do not show.
	case *optimizer.DistinctOn:
		if p.Child == nil {
			return nil
		}
		return []optimizer.Node{p.Child}
	case *optimizer.RecursiveUnion:
		// PG renders the non-recursive term first, then the recursive one
		// (explain.c walks lefttree then righttree): `-> Result` above
		// `-> WorkTable Scan on t t_1`.
		out := make([]optimizer.Node, 0, 2)
		if p.Anchor != nil {
			out = append(out, p.Anchor)
		}
		if p.Recursive != nil {
			out = append(out, p.Recursive)
		}
		return out
	case *optimizer.RowsFrom:
		// PG plans ROWS FROM as ONE FunctionScan with several function
		// expressions, so it has no children to render there. goopg models
		// each entry as its own node; walking them keeps the tree honest
		// rather than silently dropping every entry after the label.
		return p.Funcs
	case *optimizer.Copy:
		if p.Query == nil {
			return nil
		}
		return []optimizer.Node{p.Query}
	case *optimizer.CTEDMLPrefix:
		out := make([]optimizer.Node, 0, len(p.DMls)+1)
		out = append(out, p.DMls...)
		out = append(out, p.Body)
		return out
	case *optimizer.SetOp:
		// M0125-0037(i): the missing case that truncated Q5/Q18/Q67 to a
		// four-line plan. A UNION ALL chain collapses into one Append's
		// child list the way PG plans it; every other set operation is a
		// binary HashSetOp whose two inputs render directly beneath it
		// (verified against PG 18.3: `HashSetOp Intersect` carries two
		// Seq Scan children, not an Append).
		if setOpRendersAsAppend(p) {
			return setOpAppendBranches(p, nil)
		}
		return []optimizer.Node{p.Left, p.Right}
	case *optimizer.ProjectSet:
		// M0134-0001 P2 S2: a SELECT-list SRF's child plan renders
		// beneath the bare `ProjectSet` label (mirrors PG, which walks
		// ProjectSet's single child). Without this case the whole subtree
		// was invisible after the label.
		return []optimizer.Node{p.Child}
	}
	return nil
}

// seqScanLabel returns the node label for a SeqScan: "Sample Scan" when the
// scan carries a TABLESAMPLE clause, "Seq Scan" otherwise. Upstream reaches the
// same two strings from two different plan node tags (T_SampleScan /
// T_SeqScan, explain.c:1189-1195); goopg has one scan node, so the label is a
// property of the node rather than of its type. M0134-0175.
//
// Note the "Parallel " prefix composes with either — upstream prints
// "Parallel Seq Scan" and would print "Parallel Sample Scan" identically,
// since the prefix is applied to whichever label the tag selected.
func seqScanLabel(p *optimizer.SeqScan) string {
	if p.TableSample != nil {
		return "Sample Scan"
	}
	if p.CurrentOf != "" {
		return "Tid Scan"
	}
	return "Seq Scan"
}

// catalogScanLabel is the label of a scan of a catalog that goopg makes.
func catalogScanLabel(p *optimizer.Values, verbose bool, nm *explainNames) string {
	rel := explainRelName(p.VirtualSource, verbose)
	if name := nm.disambiguatedName(p); name != "" {
		return "Seq Scan on " + scanTargetRef(rel, name)
	}
	if p.Alias != "" && p.Alias != p.VirtualSource.Name {
		return "Seq Scan on " + rel + " " + explainIdent(p.Alias)
	}
	return "Seq Scan on " + rel
}

// formatTableSample renders the `Sampling:` line's payload —
// `<method> (<args>) [REPEATABLE (<seed>)]`, mirroring show_tablesample
// (explain.c:3021-3054). M0134-0175.
//
// The argument deparse is where this can drift from the oracle, and the reason
// is worth stating: upstream COERCES each argument to the method's declared
// parameter type (float4) during parse analysis, so a literal `50` reaches
// EXPLAIN as a float4 Const and deparses as `'50'::real`, and `10*2` reaches it
// already constant-folded as `'20'::real`. goopg does not coerce the argument,
// so the same deparse has to be synthesised here: a numeric constant is
// re-rendered in upstream's coerced form, and anything else falls through to
// the ordinary expression printer.
func formatTableSample(ts *optimizer.TableSampleSpec, reg *subPlanReg, qualify bool) string {
	args := make([]string, 0, len(ts.Args))
	for _, a := range ts.Args {
		args = append(args, formatSampleArg(a, reg, qualify, "real"))
	}
	out := ts.Method + " (" + strings.Join(args, ", ") + ")"
	if ts.Repeatable != nil {
		out += " REPEATABLE (" + formatSampleArg(ts.Repeatable, reg, qualify, "double precision") + ")"
	}
	return out
}

// formatSampleArg deparses one TABLESAMPLE argument in upstream's coerced
// form. A constant that evaluates to a number prints as `'<v>'::<typ>`, which
// is what a Const of that type deparses to in ruleutils.c; everything else
// (a Var from a LATERAL outer reference, say) prints through the ordinary
// expression printer, matching upstream's `Sampling: bernoulli
// ("*VALUES*".column1)`.
func formatSampleArg(e optimizer.Expr, reg *subPlanReg, qualify bool, typ string) string {
	if v, ok := constSampleValue(e); ok {
		return "'" + v + "'::" + typ
	}
	return formatExprQual(e, reg, qualify)
}

// constSampleValue folds a TABLESAMPLE argument to its numeric value when the
// expression is a constant one, returning it in PG's float4 output form.
//
// This exists because upstream folds these constants during parse analysis
// (eval_const_expressions, run before EXPLAIN ever sees the plan), so
// `TABLESAMPLE SYSTEM (10*2)` reaches show_tablesample as a single Const and
// prints `'20'::real`. goopg keeps the BinaryOp tree, so the fold has to happen
// at print time. Only the four arithmetic operators appear in the regress
// corpus and only they are folded here; anything else returns ok=false and
// falls back to the ordinary expression deparse, which is the safe direction —
// a wrong EXPLAIN string is worse than a differently-shaped one. M0134-0175.
func constSampleValue(e optimizer.Expr) (string, bool) {
	f, ok := constSampleFloat(e)
	if !ok {
		return "", false
	}
	return PGFloatOut(f, 32), true
}

func constSampleFloat(e optimizer.Expr) (float64, bool) {
	switch v := e.(type) {
	case *optimizer.IntegerConst:
		return float64(v.Value), true
	case *optimizer.NumericConst:
		f, err := strconv.ParseFloat(v.Value, 64)
		if err != nil {
			return 0, false
		}
		return f, true
	case *optimizer.BinaryOp:
		l, ok := constSampleFloat(v.Left)
		if !ok {
			return 0, false
		}
		r, ok := constSampleFloat(v.Right)
		if !ok {
			return 0, false
		}
		switch v.Op {
		case parser.OpAdd:
			return l + r, true
		case parser.OpSub:
			return l - r, true
		case parser.OpMul:
			return l * r, true
		case parser.OpDiv:
			if r == 0 {
				return 0, false
			}
			return l / r, true
		}
	}
	return 0, false
}

// scanTargetRef is ExplainTargetRel's (explain.c) " on <relname> <refname>":
// the relation's own name, then the range-table name when it differs, so a
// relation scanned twice without an alias prints `store_sales` and
// `store_sales store_sales_1`, not a bare `store_sales_1` (M0146-0005t).
func scanTargetRef(rel, ref string) string {
	ref = explainIdent(ref)
	if rel == "" || rel == ref {
		return ref
	}
	if strings.HasSuffix(rel, "."+ref) {
		return rel // refname and objectname are equal
	}
	return rel + " " + ref
}

// indexOnlyRelName is the relation name for an index-only scan's target, or
// "" when the node carries no table (the label then shows the ref alone).
func indexOnlyRelName(p *optimizer.IndexOnlyScan, name func(string) string) string {
	if p.Table == nil {
		return ""
	}
	return name(explainRelName(p.Table, true))
}

// groupingSetsHaveEmpty reports whether a grouping-sets aggregate has an
// empty set (a grand total), which makes PG's strategy AGG_MIXED.
func groupingSetsHaveEmpty(sets [][]int) bool {
	for _, set := range sets {
		if len(set) == 0 {
			return true
		}
	}
	return false
}

// moveBeforeLastDetail moves the final row of rows up to sit immediately
// before the last earlier row that starts with prefix (the node's own detail
// line), shifting the rows between down by one. No match leaves rows as is.
func moveBeforeLastDetail(rows []Row, prefix string) {
	last := len(rows) - 1
	if last < 1 {
		return
	}
	for i := last - 1; i >= 0; i-- {
		if len(rows[i]) == 0 {
			continue
		}
		if strings.HasPrefix(rows[i][0].StringValue(), prefix) {
			moved := rows[last]
			copy(rows[i+1:last+1], rows[i:last])
			rows[i] = moved
			return
		}
	}
}

// parenBalancedInside reports whether s is one parenthesised group whose
// opening paren closes at its last character — `(a < 5)`, not `(a) < (5)`.
func parenBalancedInside(s string) bool {
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return false
	}
	depth := 0
	for i, ch := range s {
		switch ch {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(s)-1 {
				return false
			}
		}
	}
	return depth == 0
}

// formatHeapBlocks renders PG's text `Heap Blocks:` detail
// (show_tidbitmap_info): each count only when non-zero, "" when both are.
func formatHeapBlocks(exact, lossy int64) string {
	if exact == 0 && lossy == 0 {
		return ""
	}
	line := "Heap Blocks:"
	if exact > 0 {
		line += fmt.Sprintf(" exact=%d", exact)
	}
	if lossy > 0 {
		line += fmt.Sprintf(" lossy=%d", lossy)
	}
	return line
}

// insertAfterDetail inserts line after the last row starting with prefix —
// the node's own detail line, since the node's details are the most recent
// rows — or appends it when no such row exists.
func insertAfterDetail(rows *[]Row, prefix string, line Row) {
	for i := len(*rows) - 1; i >= 0; i-- {
		r := (*rows)[i]
		if len(r) == 1 && strings.HasPrefix(r[0].StringValue(), prefix) {
			*rows = append((*rows)[:i+1], append([]Row{line}, (*rows)[i+1:]...)...)
			return
		}
	}
	*rows = append(*rows, line)
}

// workerBlocks collects one node's per-worker lines by fan-out slot. PG
// writes each worker's lines into its own buffer (explain.c
// ExplainOpenWorker) — the VERBOSE `actual …` line, then the node's
// Sort Method / Memoize Hits / Heap Blocks detail — and flushes the buffers
// in worker order once the node's other details, Buffers included, are out
// (ExplainFlushWorkersState). A block's first line carries the
// `Worker N:  ` prefix; its later lines indent one level deeper. Without
// VERBOSE each block is the single detail line, exactly as before
// (M0122-0021 residual 12).
type workerBlocks map[int][]string

func (b *workerBlocks) add(worker int, line string) {
	if *b == nil {
		*b = make(workerBlocks)
	}
	(*b)[worker] = append((*b)[worker], line)
}

func (b workerBlocks) flush(rows *[]Row, indent string) {
	if len(b) == 0 {
		return
	}
	slots := make([]int, 0, len(b))
	for w := range b {
		slots = append(slots, w)
	}
	sort.Ints(slots)
	for _, w := range slots {
		for i, line := range b[w] {
			if i == 0 {
				*rows = append(*rows, Row{NewStringDatum(indent + fmt.Sprintf("Worker %d:  %s", w, line))})
				continue
			}
			*rows = append(*rows, Row{NewStringDatum(indent + "  " + line)})
		}
	}
}

// explainNodeDisabled reports PG's plan_is_disabled for a rendered node: the
// search stamped it from the node's path (PlanCost.Disabled). Nodes the
// search did not build carry no count and are never disabled.
func explainNodeDisabled(n optimizer.Node) bool {
	c, ok := n.(optimizer.PlanCostCarrier)
	if !ok {
		return false
	}
	pc, set := c.PlanCostInfo()
	return set && pc.Disabled
}

// explainPassThroughChild is the child of a node whose targetlist is purely
// OUTER_VAR references to its child's (Sort, Incremental Sort, Limit), or nil.
func explainPassThroughChild(n optimizer.Node) optimizer.Node {
	switch p := n.(type) {
	case *optimizer.Sort:
		return p.Child
	case *optimizer.IncrementalSort:
		return p.Child
	case *optimizer.Limit:
		return p.Child
	case *optimizer.Gather:
		return p.Child
	case *optimizer.GatherMerge:
		return p.Child
	}
	return nil
}

// partialAggPrefix is ruleutils' get_agg_expr marking for a split aggregate's
// lower half: an Aggref that skips its final function (DO_AGGSPLIT_SKIPFINAL)
// deparses as `PARTIAL variance(...)`. Output column i of agg is an aggregate
// call when it follows the grouping columns.
func partialAggPrefix(agg *optimizer.Aggregate, i int) string {
	if agg == nil || agg.Mode != optimizer.AggModePartial {
		return ""
	}
	if j := i - len(agg.GroupExprs); j >= 0 && j < len(agg.Aggs) {
		return "PARTIAL "
	}
	return ""
}

// explainScanProjectionOutput renders a scan's Output: from the statement's
// projection when goopg keeps it in an EXPLAIN-invisible Project directly
// above the scan (through the Filters that collapse into the scan's line).
// PG folds that projection into the projection-capable scan — create_plan
// hands the final targetlist to the scan (CP_EXACT_TLIST at the top level) —
// so `select a from t` prints `Output: a`, not the table's every column, and
// a sublink in the select list prints `(SubPlan 1)` there (M0148-0001f1).
// Only the statement projection qualifies: a Project that is the plan root
// or reaches it through pass-through nodes (Sort, Limit, Gather). goopg's
// other Projects (appendrel tableoid / remap wrappers, narrowing) are not PG
// targetlists, so ok is false for them and the schema names stand.
func explainScanProjectionOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	switch n.(type) {
	case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan, *optimizer.BitmapHeapScan, *optimizer.TidScan, *optimizer.ForeignScan,
		*optimizer.GenerateSeries, *optimizer.GenerateSubscripts, *optimizer.FromUnnest, *optimizer.UserSrfScan:
	default:
		return nil, false
	}
	nm := reg.names()
	if nm == nil {
		return nil, false
	}
	// Between the scan and the Project: the Filters that collapse into the
	// scan's line, and Sort / Limit nodes, below which PG computes the same
	// targetlist (plus each sort key the list lacks, as a resjunk entry).
	var proj *optimizer.Project
	var sortKeys []optimizer.Expr
	var moved *optimizer.Project // above a foreign join
	for cur := n; proj == nil; {
		p := nm.parent[nodePtr(cur)]
		switch w := p.(type) {
		case *optimizer.Filter:
			cur = w
			continue
		case *optimizer.Limit:
			cur = w
			continue
		case *optimizer.Sort:
			for _, k := range w.Keys {
				sortKeys = append(sortKeys, k.Expr)
			}
			cur = w
			continue
		case *optimizer.Project:
			if fs, ok := n.(*optimizer.ForeignScan); ok && moved == nil && fs.IsColumnProject(w) {
				moved, cur = w, w
				continue
			}
			proj = w
			continue
		}
		if moved == nil {
			return nil, false
		}
		proj = moved
	}
	if len(proj.Targets) == 0 {
		return nil, false
	}
	for up := optimizer.Node(proj); ; {
		p, ok := nm.parent[nodePtr(up)]
		if !ok || p == nil {
			break
		}
		// The sort-input projection (make_sort_input_target) sits below
		// the statement projection; both are PG targetlists.
		_, isProj := p.(*optimizer.Project)
		_, isFilter := p.(*optimizer.Filter)
		if !isProj && !isFilter && explainPassThroughChild(p) == nil {
			return nil, false
		}
		up = p
	}
	out := make([]string, len(proj.Targets))
	for i, t := range proj.Targets {
		if c, ok := t.(*optimizer.FuncCall); ok && c.Cast != nil && !c.Cast.Explicit {
			t = c.Args[0] // deparse_expression without showimplicit
		}
		out[i] = formatExprQual(t, reg, qualify)
	}
	for _, k := range sortKeys {
		txt := formatExprQual(k, reg, qualify)
		dup := false
		for _, o := range out {
			if o == txt {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, txt)
		}
	}
	return out, true
}

// explainAppendMemberOutput renders the Output: of a scan that is a member
// of a UNION ALL appendrel: only the columns the Append's consumer reads, as
// create_append_plan builds each child with CP_EXACT_TLIST over the parent
// rel's reltarget (`Parallel Seq Scan on public.tenk1 tenk1_1  Output:
// tenk1_1.unique1` under `variance(unique1)`) — goopg's member scans keep
// their whole schema, and the restriction pushed into a member is evaluated
// on the scan, so its columns are not in the list (M0148-0001f1). The
// consumer is the node above the outermost Append (through Filters, whose
// columns it also needs): an Aggregate (grouping and aggregate expressions)
// or the statement Project. Each needed Append column is translated down
// through the member's wrapper Projects to the scan. ok is false for any
// other shape, keeping the schema names.
func explainAppendMemberOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	switch n.(type) {
	case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan, *optimizer.BitmapHeapScan, *optimizer.TidScan, *optimizer.ForeignScan:
	default:
		return nil, false
	}
	nm := reg.names()
	if nm == nil {
		return nil, false
	}
	// Up from the scan: member Filters, then the member's wrapper Projects
	// (whose targets map Append columns to scan columns), then the Append
	// chain.
	var path []*optimizer.Project
	cur := n
	for {
		p := nm.parent[nodePtr(cur)]
		if f, ok := p.(*optimizer.Filter); ok {
			cur = f
			continue
		}
		if pr, ok := p.(*optimizer.Project); ok {
			path = append(path, pr)
			cur = pr
			continue
		}
		break
	}
	so, ok := nm.parent[nodePtr(cur)].(*optimizer.SetOp)
	if !ok || !setOpRendersAsAppend(so) {
		return nil, false
	}
	top := so
	for {
		p, isSetOp := nm.parent[nodePtr(top)].(*optimizer.SetOp)
		if !isSetOp || !setOpRendersAsAppend(p) {
			break
		}
		top = p
	}
	width := len(top.Output())
	var needed []int
	seen := map[int]bool{}
	note := func(e optimizer.Expr) {
		if e == nil {
			return
		}
		optimizer.WalkExprTree(e, func(x optimizer.Expr) {
			if c, isCol := x.(*optimizer.ColumnRef); isCol && c.Index >= 0 && c.Index < width && !seen[c.Index] {
				seen[c.Index] = true
				needed = append(needed, c.Index)
			}
		})
	}
	consumer := nm.parent[nodePtr(top)]
	for {
		f, isFilter := consumer.(*optimizer.Filter)
		if !isFilter {
			break
		}
		note(f.Predicate)
		consumer = nm.parent[nodePtr(f)]
	}
	switch c := consumer.(type) {
	case *optimizer.Aggregate:
		if c.GroupingSets != nil {
			return nil, false
		}
		for _, g := range c.GroupExprs {
			note(g)
		}
		for i := range c.Aggs {
			a := &c.Aggs[i]
			note(a.Arg)
			note(a.Arg2)
			for _, e := range a.ExtraArgs {
				note(e)
			}
			note(a.Filter)
			for _, k := range a.OrderBy {
				note(k.Expr)
			}
			for _, k := range a.WithinGroupOrderBy {
				note(k.Expr)
			}
		}
		for _, e := range c.Passthrough {
			note(e)
		}
	case *optimizer.Project:
		for _, t := range c.Targets {
			note(t)
		}
	case nil:
		// The Append is the plan root: its whole output is the result.
		for k := 0; k < width; k++ {
			note(&optimizer.ColumnRef{Index: k})
		}
	default:
		return nil, false
	}
	if len(needed) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(needed))
	for _, k := range needed {
		var e optimizer.Expr = &optimizer.ColumnRef{Index: k}
		// Outermost member Project first (path was collected bottom-up):
		// each level's targets replace the references into its output.
		for i := len(path) - 1; i >= 0; i-- {
			targets := path[i].Targets
			bad := false
			e2, cok := optimizer.CloneExprReplacingColumnRefs(e, func(c *optimizer.ColumnRef) optimizer.Expr {
				if c.Index < 0 || c.Index >= len(targets) {
					bad = true
					return c
				}
				return targets[c.Index]
			})
			if !cok || bad {
				return nil, false
			}
			e = e2
		}
		// goopg's UNION type unification can wrap a branch column in a cast
		// to its own type; PG adds no such node.
		if c, isCast := e.(*optimizer.CastExpr); isCast {
			if col, isCol := c.Operand.(*optimizer.ColumnRef); isCol && col.Type.Name == c.TargetType && !col.Type.IsArray {
				e = col
			}
		}
		col, isCol := e.(*optimizer.ColumnRef)
		if !isCol {
			// A member's own select-list expression (`select a + 1 from
			// t1 union all …`) is computed by the member scan.
			if len(path) == 0 || exprIsConstLike(e) {
				return nil, false
			}
			out = append(out, formatExprQual(e, reg, qualify))
			continue
		}
		if len(path) == 0 {
			sch := n.Output()
			if col.Index >= len(sch) {
				return nil, false
			}
			col = &optimizer.ColumnRef{Index: col.Index, Name: sch[col.Index].Name, Type: sch[col.Index].Type, SourceTableIdx: sch[col.Index].SourceTableIdx}
		}
		out = append(out, formatExprQual(col, reg, qualify))
	}
	return out, true
}

// exprIsConstLike reports a constant target — goopg's substituted tableoid
// and narrowing placeholders, which are not PG targetlist entries.
func exprIsConstLike(e optimizer.Expr) bool {
	switch e.(type) {
	case *optimizer.IntegerConst, *optimizer.StringConst, *optimizer.NullConst, *optimizer.BooleanConst, *optimizer.NumericConst:
		return true
	}
	return false
}

// explainAggProjectionOutput renders the Output: of an Aggregate, or of a
// pass-through node over one, from the invisible Project that holds the
// statement's projection above the chain: each Project target deparsed with
// the aggregate's outputs substituted (aggOutputKeyExpr), parenthesised on
// the pass-through nodes when not a plain Var. ok is false when the chain has
// no such Project or a target cannot be rewritten.
func explainAggProjectionOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	agg, isAgg := n.(*optimizer.Aggregate)
	var proj *optimizer.Project
	if !isAgg {
		child := explainPassThroughChild(n)
		if child == nil {
			return nil, false
		}
		agg, _ = child.(*optimizer.Aggregate)
		// The projection may sit between the pass-through node and the Agg
		// (Sort -> Project -> Agg): that Project is the Agg's targetlist.
		if pr, ok := child.(*optimizer.Project); ok && agg == nil {
			if a, ok := pr.Child.(*optimizer.Aggregate); ok {
				agg, proj = a, pr
			}
		}
	}
	if agg == nil || agg.GroupingSets != nil || reg == nil {
		return nil, false
	}
	// Walk up through pass-through nodes to the Project.
	cur := n
	for proj == nil {
		p, ok := reg.names().parent[nodePtr(cur)]
		if !ok || p == nil {
			return nil, false
		}
		if pr, ok := p.(*optimizer.Project); ok {
			proj = pr
			break
		}
		if explainPassThroughChild(p) == nil {
			return nil, false
		}
		cur = p
	}
	if len(proj.Targets) == 0 || len(proj.Targets) > len(agg.Output()) {
		return nil, false
	}
	out := make([]string, 0, len(proj.Targets)+len(agg.GroupExprs))
	render := func(e optimizer.Expr) string {
		txt := formatExprQual(e, reg, qualify)
		if _, isVar := e.(*optimizer.ColumnRef); !isVar && !isAgg {
			txt = "(" + txt + ")"
		}
		return txt
	}
	// A grouping column the select list does not name as a plain column stays
	// in the targetlist as a resjunk entry after it (the GROUP BY clause
	// references a tlist entry), so PG prints `(sum((x.x + y.y))), y.y`.
	plain := map[int]bool{}
	for _, t := range proj.Targets {
		if c, ok := t.(*optimizer.ColumnRef); ok {
			plain[c.Index] = true
		}
	}
	for _, t := range proj.Targets {
		e, ok := optimizer.CloneExprReplacingColumnRefs(t, func(c *optimizer.ColumnRef) optimizer.Expr {
			if r, hit := aggOutputKeyExpr(c, agg, reg, qualify); hit {
				return r
			}
			return c
		})
		if !ok {
			return nil, false
		}
		out = append(out, render(e))
	}
	aggOut := agg.Output()
	for gi := 0; gi < len(agg.GroupExprs) && gi < len(aggOut); gi++ {
		if plain[gi] {
			continue
		}
		col := &optimizer.ColumnRef{Index: gi, Name: aggOut[gi].Name, Type: aggOut[gi].Type, SourceTableIdx: aggOut[gi].SourceTableIdx}
		if e, hit := aggOutputKeyExpr(col, agg, reg, qualify); hit {
			out = append(out, render(e))
		}
	}
	return out, true
}

// sameTypeIntCastList reports a list of explicit casts of integer literals,
// all to one integer type, with the type's display name and the values.
func sameTypeIntCastList(list []optimizer.Expr) (string, []string, bool) {
	if len(list) == 0 {
		return "", nil, false
	}
	display := map[string]string{"int2": "smallint", "smallint": "smallint", "int4": "integer", "int": "integer",
		"integer": "integer", "int8": "bigint", "bigint": "bigint"}
	typ := ""
	vals := make([]string, 0, len(list))
	for _, e := range list {
		if ic, ok := e.(*optimizer.IntegerConst); ok && ic.Wide {
			e = &optimizer.CastExpr{Operand: ic, TargetType: "int8", Explicit: true}
		}
		c, ok := e.(*optimizer.CastExpr)
		if !ok || !c.Explicit || c.Typmod != 0 {
			return "", nil, false
		}
		ic, isInt := c.Operand.(*optimizer.IntegerConst)
		if !isInt {
			return "", nil, false
		}
		t, known := display[c.TargetType]
		if !known || (typ != "" && t != typ) {
			return "", nil, false
		}
		typ = t
		vals = append(vals, strconv.FormatInt(ic.Value, 10))
	}
	return typ, vals, true
}

// rangeCondWithExtraBounds is formatIndexCondPartsPrefixed for a leading-
// column range scan that also carries ExtraBounds (M0148-0001c3a6 (i)): every
// bound in restriction order — `((unique1 < 3) AND (unique1 < '-1'::bigint))`.
// It returns the text and its clause count.
func rangeCondWithExtraBounds(tbl *catalog.Table, idx *catalog.Index, keys []optimizer.Expr, key, lowKey, highKey optimizer.Expr,
	lowOp, highOp parser.OpCode, extras []optimizer.ExtraIndexBound, reg *subPlanReg, prefix string, order []optimizer.IndexCondItem) (string, int) {
	if len(extras) == 0 || len(keys) > 0 || key != nil || len(idx.Columns) == 0 {
		return formatIndexCondPartsPrefixed(tbl, idx, keys, key, lowKey, highKey, lowOp, highOp, reg, prefix, order...), boundCount(lowKey, highKey)
	}
	col := indexColumnShown(reg, idx, 0, prefix)
	var base []optimizer.IndexCondItem
	for _, it := range order {
		if it != optimizer.IndexCondExtraBound {
			base = append(base, it)
		}
	}
	baseParts := rangeColumnCondParts(tbl, idx, 0, col, base, lowKey, highKey, lowOp, highOp,
		optimizer.IndexNullTestNone, false, nil, reg)
	var parts []string
	bi, ei := 0, 0
	for _, it := range order {
		if it == optimizer.IndexCondExtraBound {
			if ei < len(extras) {
				x := extras[ei]
				parts = append(parts, indexCondClause(col, saopOpText(x.Op), x.Key, reg, indexKeyColumnType(reg, tbl, idx, 0)))
				ei++
			}
			continue
		}
		if bi < len(baseParts) {
			parts = append(parts, baseParts[bi])
			bi++
		}
	}
	parts = append(parts, baseParts[bi:]...)
	return indexCondAndText(parts), len(parts)
}

// rangeCondWithRowCompare renders a range scan carrying a row comparison
// (M0148-0001c3a12): the comparison whole — `ROW(thousand, tenthous) >
// ROW(NULL::integer, 5)`, index columns on the left as
// expand_indexqual_rowcompare commutes it, a NULL labelled with its
// column's type — beside the column's other bound, in restriction order.
func rangeCondWithRowCompare(tbl *catalog.Table, idx *catalog.Index, lowKey, highKey optimizer.Expr, lowOp, highOp parser.OpCode,
	rc *optimizer.BinaryOp, rowLow bool, reg *subPlanReg, prefix string, order []optimizer.IndexCondItem) string {
	rowText := rowCompareCondText(tbl, idx, rc, reg, prefix)
	if rowLow {
		lowKey = nil
	} else {
		highKey = nil
	}
	var base []optimizer.IndexCondItem
	for _, it := range order {
		if it != optimizer.IndexCondRowCompare {
			base = append(base, it)
		}
	}
	var baseParts []string
	if lowKey != nil || highKey != nil {
		baseParts = rangeColumnCondParts(tbl, idx, 0, indexColumnShown(reg, idx, 0, prefix), base, lowKey, highKey, lowOp, highOp,
			optimizer.IndexNullTestNone, false, nil, reg)
	}
	if len(order) == 0 {
		return indexCondAndText(append([]string{rowText}, baseParts...))
	}
	var parts []string
	bi := 0
	for _, it := range order {
		if it == optimizer.IndexCondRowCompare {
			parts = append(parts, rowText)
			continue
		}
		if bi < len(baseParts) {
			parts = append(parts, baseParts[bi])
			bi++
		}
	}
	parts = append(parts, baseParts[bi:]...)
	return indexCondAndText(parts)
}

// rowCompareCondText is a row comparison as an index qual's text.
func rowCompareCondText(tbl *catalog.Table, idx *catalog.Index, rc *optimizer.BinaryOp, reg *subPlanReg, prefix string) string {
	lr, _ := rc.Left.(*optimizer.RowExpr)
	rr, _ := rc.Right.(*optimizer.RowExpr)
	op := rc.Op
	if lr == nil || rr == nil {
		return formatExprQual(rc, reg, false)
	}
	if _, colsRight := rr.Elems[0].(*optimizer.ColumnRef); colsRight {
		lr, rr = rr, lr
		switch op {
		case parser.OpLt:
			op = parser.OpGt
		case parser.OpLe:
			op = parser.OpGe
		case parser.OpGt:
			op = parser.OpLt
		case parser.OpGe:
			op = parser.OpLe
		}
	}
	cols := make([]string, len(lr.Elems))
	vals := make([]string, len(rr.Elems))
	for i := range lr.Elems {
		cols[i] = indexColumnShown(reg, idx, i, prefix)
		t := indexKeyColumnType(reg, tbl, idx, i)
		if _, isNull := rr.Elems[i].(*optimizer.NullConst); isNull && t != nil {
			if name, ok := castTypeName(t.Name, 0); ok {
				vals[i] = "NULL::" + name
				continue
			}
		}
		vals[i] = formatIndexCondKeyTyped(rr.Elems[i], reg, t)
	}
	return "ROW(" + strings.Join(cols, ", ") + ") " + saopOpText(op) + " ROW(" + strings.Join(vals, ", ") + ")"
}

// constArrayLiteral renders an ARRAY[...] of constants the way PG prints the
// array Const eval_const_expressions folds it to: the array_out text, quoted,
// with the array type (`'{1,2}'::integer[]`, `'{a,b}'::text[]`). It reports
// false unless every element is a non-NULL constant of one kind.
func constArrayLiteral(args []optimizer.Expr) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	elems := make([]string, len(args))
	typ := ""
	for i, a := range args {
		var t, v string
		switch c := a.(type) {
		case *optimizer.IntegerConst:
			t, v = "integer", strconv.FormatInt(c.Value, 10)
			if c.Value > math.MaxInt32 || c.Value < math.MinInt32 {
				t = "bigint"
			}
		case *optimizer.NumericConst:
			t, v = "numeric", c.Value
		case *optimizer.StringConst:
			if c.BitString {
				return "", false
			}
			t, v = "text", c.Value
		default:
			return "", false
		}
		if typ != "" && typ != t {
			return "", false
		}
		typ, elems[i] = t, v
	}
	lit := formatTextArray(elems)
	return "'" + strings.ReplaceAll(lit, "'", "''") + "'::" + typ + "[]", true
}

// placedOutput is the Output of a node that passes on the rows of a projection
// that the planner placed below it (optimizer placeTargets): the entries of
// that target list, in parentheses if computed.
func placedOutput(n optimizer.Node, reg *subPlanReg, qualify bool) ([]string, bool) {
	below := func(n optimizer.Node) optimizer.Node {
		if d, ok := n.(*optimizer.DistinctOn); ok {
			return d.Child
		}
		return explainPassThroughChild(n)
	}
	child := below(n)
	for child != nil && below(child) != nil {
		child = below(child)
	}
	top, ok := child.(*optimizer.Project)
	if !ok || !top.Placed() {
		return nil, false
	}
	out := make([]string, len(top.Targets))
	for i := range top.Targets {
		e, over := optimizer.PlacedTarget(top, i)
		if cr, ok := e.(*optimizer.ColumnRef); ok && over != nil {
			if cols := over.Output(); cr.Index >= 0 && cr.Index < len(cols) && sortInputAggregate(over) == nil {
				if out[i] = explainIdent(cr.Name); qualify && cols[cr.Index].SourceTableIdx != 0 {
					out[i] = reg.names().columnIn(over, cols[cr.Index].SourceTableIdx, cols[cr.Index].Name, true)
				}
				continue
			}
		}
		text, _ := sortKeyParts(over, []optimizer.SortKey{{Expr: e}}, reg, qualify)
		out[i] = text[0]
	}
	// A key that the list does not have is in PostgreSQL's as well.
	srt := top.Child
	if d, ok := srt.(*optimizer.DistinctOn); ok {
		srt = d.Child
	}
	if s, ok := srt.(*optimizer.Sort); ok {
		for _, k := range s.Keys {
			_, text := sortKeyParts(s.Child, []optimizer.SortKey{{Expr: k.Expr}}, reg, qualify)
			if !slices.Contains(out, text[0]) {
				out = append(out, text[0])
			}
		}
	}
	return out, true
}
