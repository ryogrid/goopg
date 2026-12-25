package executor

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/tsearch"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/executor/kvcache"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/storage/lmgr/lockwait"
	"github.com/goopg/goopg/internal/utils/mmgr"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// Context carries per-statement runtime state into every operator's
// Open / Next call. It is constructed by the wire-protocol path at
// statement start and torn down at statement end.
type Context struct {
	// creating is the table that CREATE TABLE makes. The constraints and the partition
	// key may already use its row type.
	creating parser.ObjectName
	// portal marks the context of a cursor's plan (NewPortalContext).
	portal bool
	// caseTest is the value of a CaseTestExpr.
	caseTest Datum
	// permsChecked says that checkPlanPermissions accepted the running
	// statement; a plan that did not pass there is checked by its scans.
	permsChecked bool
	// Ctx, when non-nil, is the per-query cancellable context. Operators
	// poll Ctx.Err() periodically to detect query cancellation
	// (CancelRequest / psql Ctrl-C → SQLSTATE 57014).
	Ctx context.Context

	// Params holds bind values for $1, $2, ... — Params[i-1] is $i.
	Params []Datum
	// PreparedLiterals, when set, is the TimeZone and DateStyle of the
	// PREPARE whose statement is being executed: PG reads its literals at
	// PREPARE, so planning at EXECUTE must read them the same way.
	PreparedLiterals *PreparedLiteralSettings
	// Now is the start of the transaction, the value of `current_timestamp` and
	// friends. A transaction starts at the time of the message that begins it.
	Now time.Time
	// StatementNow is when the client's message came.
	StatementNow time.Time
	// MaxRows caps the number of rows the executor produces. Zero
	// means unlimited. The extended-query protocol's Execute message
	// passes through here.
	MaxRows int

	// RoutineDepth counts nested stored-routine invocations currently on
	// the Go call stack (executeStoredRoutine increments/decrements it
	// around each call). A self-recursive SQL/PL/pgSQL function such as
	// `create function infinite_recurse() ... as 'select infinite_recurse()'`
	// would otherwise recurse through evalStoredRoutineFuncCall →
	// executeSQLRoutine → optimizer.Plan/Build → evalFuncCall → ... forever,
	// smashing the goroutine stack — a Go runtime "stack overflow" is a
	// fatal, unrecoverable process crash, not a catchable panic, so it takes
	// the whole server down with the client's connection. PostgreSQL instead
	// polls the C stack pointer against max_stack_depth on every function
	// call (check_stack_depth, postgres/src/backend/utils/misc/stack_depth.c)
	// and raises 54001 "stack depth limit exceeded" once the runaway depth
	// is detected — goopg has no C-stack-pointer equivalent to poll, so this
	// counts logical call depth instead and raises the same SQLSTATE. Because
	// executeSQLRoutine/executePLpgSQLRoutine each build their child Context
	// via `*child = *ctx`, the running count is carried forward by value at
	// every recursion level, exactly like a real stack depth would be.
	// M0134-0131 (infinite_recurse.sql).
	RoutineDepth int

	// recordResult is set for the call of a function that returns record. The
	// function takes it and puts its rows there.
	recordResult *recordResult
	// recordArgs are the fields of the arguments that the parameters of type record
	// of the called function take.
	recordArgs []recordArg

	// Mctx is the statement-level memory context (M0107-0001).
	// Operators acquire child ExprContexts from it for per-row
	// scratch; nil disables mctx-backed arena Datums (tests that
	// don't wire a full server still work via GC-heap fallback).
	Mctx *mmgr.Context

	// Storage handles. Heap-touching operators (SeqScan/Insert/
	// Update/Delete) require all four to be set; pure-compute
	// statements (SELECT 1, …) don't.
	Pool    *storage.Pool
	Catalog catalog.Catalog
	// PlanCatalog is a search-path-aware wrapper around Catalog used when
	// calling planner.Plan so that unqualified table names resolve via the
	// session's search_path. Falls back to Catalog when nil. M0097-0022.
	PlanCatalog catalog.Catalog
	// callerPlanCatalog is PlanCatalog of the session while PlanCatalog has the
	// search path of a function body (Routine.BodyPath).
	callerPlanCatalog catalog.Catalog
	aggRoutines       map[aggRoutineKey]aggFunc

	TxnMgr      *transam.Manager
	Tx          transam.Transaction
	Snap        transam.Snapshot

	// MultiXact is the process-shared MultiXact member store (the SLRU
	// analog). It is consulted by the row-locking path (lockVersion) to
	// (a) combine a new lock holder with an existing active lock holder into a
	// MultiXactId rather than overwriting it, and (b) resolve a tuple's
	// MultiXactId xmax back to its member transactions when checking lock
	// conflicts. nil disables the multixact path entirely — the single-holder
	// xmax behaviour (one TransactionID per tuple) is preserved, so tests and
	// deployments that don't wire a store keep working unchanged. M0118-0003.
	MultiXact *multixact.Store

	// Session, if set, is consulted by the Transaction operator to
	// drive BEGIN/COMMIT/ROLLBACK. It also tracks whether the current
	// statement is running inside an explicit transaction block. The
	// wire-protocol path provides a per-connection implementation;
	// tests can leave it nil when the operator under test doesn't
	// need it.
	Session Session

	// AdvisorySessionIdentity is a stable per-connection token used by
	// advisory-lock functions when Session is nil (e.g. auto-commit
	// statements outside an explicit BEGIN/COMMIT block).
	AdvisorySessionIdentity any

	// Checkpointer, when set, is invoked by the Checkpoint operator
	// to drive a synchronous checkpoint (see milestone 0002). nil
	// means the SQL CHECKPOINT verb fails with feature_not_supported
	// — that's the v0 behaviour for a server started without a WAL
	// writer.
	Checkpointer Checkpointer
	// WalSummarizerState, when set, reads the WAL summarizer's state for
	// pg_get_wal_summarizer_state(). nil reports a summarizer that never ran.
	// M0122-0009 S4b.
	WalSummarizerState func() WalSummarizerStatus

	// OuterRows is the lexical-scope row stack used by correlated
	// subqueries. evalSubquery / evalInExpr / evalExistsExpr push
	// the current outer row before opening the inner plan and
	// pop on close. evalOuterColumnRef reads
	// `OuterRows[len(OuterRows)-Level]` — Level 1 is the
	// innermost outer scope.
	OuterRows []Row
	// outerTIDs are the ctids of those rows that have one (pushOuterRow).
	outerTIDs []outerTID

	// Sublink result caches (Stage 10, D4.4/D4.5). Two stores over one
	// shared byte budget (subqBudget, capped at WorkMem/4 per ch.06
	// D6.4; WorkMem == 0 means unlimited — never a silent fallback
	// constant):
	//
	//   - subqCacheSafe holds entries whose keys are provably
	//     scope-independent: param-lowered sublinks (key = expr pointer
	//     + bound param VALUES, which — thanks to Level-forwarding —
	//     reflect every outer row the sublink truly depends on). These
	//     survive OuterRows depth changes.
	//   - subqCacheScoped holds every other key family (full-outer-row
	//     keys and constant IsNonCorrelated keys on unlowered paths)
	//     and keeps the historical guard: cleared whenever the
	//     OuterRows depth changes (subqCacheScope). The guard stays
	//     because an unlowered sublink's IsNonCorrelated flag can be
	//     wrong when its only correlation hides inside a nested
	//     sublink (the flag's walker does not descend .Plan; lowering
	//     corrects the flag, but only where lowering ran).
	//
	// Access goes through subqCacheGet/subqCachePut in subq_cache.go.
	subqBudget      *kvcache.Budget
	subqCacheSafe   *kvcache.Cache
	subqCacheScoped *kvcache.Cache
	subqCacheScope  int // OuterRows len for subqCacheScoped's entries

	// begunScans are the foreign scans that BeginForeignScans has begun.
	begunScans map[*optimizer.ForeignScan]ForeignScanState

	// inListConsts holds each literal value-list IN's evaluated items for
	// the statement (inListItems, expr.go).
	inListConsts map[*optimizer.InExpr]*inListConst
	// lastInText is the list that was probed last, with its items: a scan has
	// most often only one.
	lastInText      *optimizer.InExpr
	lastInTextItems *inListText

	// inImageTypes holds the results of inOperandImageType.
	inImageTypes map[*optimizer.InExpr]inImage

	// concatOps holds the results of concatOpOf.
	concatOps map[*optimizer.BinaryOp]*concatOp

	// inListPlanMeta holds each subquery IN's per-item comparison metadata
	// (inListItemsEval): uniform across the items, so it is built once and
	// resliced per row instead of allocated at the subquery's result size
	// for every row (M0122-0012 slice 65).
	inListPlanMeta map[*optimizer.InExpr]*inListMeta

	// TriggerDepth is pg_trigger_depth(): the number of trigger invocations
	// on the stack. executePLpgSQLTriggerBody gives its child context one
	// more than its caller's (M0146-0080).
	TriggerDepth int

	// ParamExec is the PARAM_EXEC analog (D4.1): one slot per
	// plan-assigned ExecParamRef ID, filled by a lowered sublink's eval
	// site just before its inner plan runs, and read by the inner plan
	// via planner.ExecParamRef instead of the ctx.OuterRows stack walk.
	// Sized lazily on first write (SetParamExec) — slot IDs come from a
	// per-statement counter, so growth is bounded by the statement's
	// sublink correlation count. ParamSet distinguishes a written slot
	// from a zero Datum; reading an unset slot is a lowering bug and
	// errors loudly. ParamDirty mirrors upstream's chgParam: set
	// unconditionally on every write (PG performs no value comparison,
	// nodeSubplan.c:236-244); the value-compare rescan shortcut is
	// Stage 9's business, gated on cacheability.
	ParamExec  []Datum
	ParamSet   []bool
	ParamDirty []bool

	// InitPlanValues holds, for a parallel worker, the value of every
	// initplan the leader evaluated before launching it (M0146-0192): PG's
	// ExecInitParallelPlan evaluates a Gather's initParam once and ships it
	// to the workers. evalSubquery serves these instead of running the body,
	// which may hold its own Gather and must never run inside a worker.
	// Built by prepareWorkerInitPlans per launch and never mutated after,
	// so workers read it without locking. Nil on a leader Context.
	InitPlanValues map[*optimizer.SubqueryExpr]Datum

	// CorrSubqHashMaps caches hash maps built for correlated scalar subqueries
	// matching Project(Filter(SeqScan, inner_col = OuterColumnRef)). The hash
	// map is built once by scanning the entire inner table (O(N)) and provides
	// O(1) lookups per outer row, avoiding O(N²) correlated SeqScan patterns
	// even when no btree index exists. Keys are datumKey(inner_col_value);
	// values are the projected result datum.
	CorrSubqHashMaps map[*optimizer.SubqueryExpr]map[string]corrSubqValue
	// partKeyExprs caches each partition key expression resolved against
	// its partitioned table, so tuple routing resolves it once per
	// statement, not once per row (P0-E31).
	partKeyExprs map[parser.Expr]optimizer.Expr

	// generatedCols and columnDefaults hold compiled generation expressions, by
	// the column list they are for, and DEFAULTs of the statement's targets.
	generatedCols  map[*catalog.Column]generatedCols
	enumCols       map[columnList][]*catalog.EnumType // see enumColumns
	columnDefaults map[parser.Expr]optimizer.Expr
	// parentVirtual holds the virtual columns of a table for rows of another one
	// that is below it, by their column lists.
	parentVirtual map[[2]*catalog.Column][]optimizer.VirtualColumn
	// domainCheckers holds the compiled constraints of each domain by its name.
	domainCheckers map[string]*domainChecker
	// tableChecks holds the compiled CHECK constraints of each table written.
	tableChecks map[*catalog.Table]tableChecks
	// domainColumns are the columns with such constraints.
	domainColumns map[columnList][]domainColumn

	// SubPlanHandles keeps each sublink's inner operator tree built
	// (and, where safe, open) across outer rows — the Stage-9 (D4.2)
	// rescan-not-rebuild engine. Keyed by the sublink expression's
	// pointer, like SubPlanStats. Torn down by CloseSubPlans at the
	// statement-dispatch seam. Nil until a sublink executes with the
	// engine enabled (GOOPG_SUBPLAN_RESCAN, default on).
	SubPlanHandles map[optimizer.Expr]*subPlanHandle

	// SubPlanStats records, per sublink expression, what its
	// evaluation actually cost during this statement. It exists
	// because the interesting question about a correlated subquery
	// — "did the executor re-instantiate the inner plan once per
	// outer row, or reuse it?" — is invisible in EXPLAIN output
	// otherwise, and was previously answered only by Fermi
	// estimates (see the correlated-subquery-planning design
	// bundle, gate V6). Tests and diagnostics read it here; EXPLAIN
	// ANALYZE no longer prints it on the SubPlan line, which PG prints
	// bare (M0122-0021).
	//
	// Written on the single statement-executing goroutine, in the
	// same style as the sublink result caches above; no synchronisation.
	SubPlanStats map[optimizer.Expr]*SubPlanSiteStats

	// MemoizeStats carries the per-Memoize-node ANALYZE counters
	// (Hits/Misses/Evictions/Overflows), keyed by plan node like
	// SubPlanStats. Lazily allocated by memoizeStat. S7.
	MemoizeStats map[*optimizer.Memoize]*MemoizeStats

	// MemoizeWorkerStats carries one entry per parallel worker per
	// executed Memoize node, tagged with the worker's fan-out slot and
	// folded post-join by MergeWorkerContext — PG's
	// MemoizeState.shared_info, rendered as `Worker N:  Hits: …` lines
	// (explain.c show_memoize_info). The leader's own counters stay in
	// MemoizeStats and render the main line, as PG's mstate->stats do.
	// M0122-0021 residual 3.
	MemoizeWorkerStats map[*optimizer.Memoize][]MemoizeStats

	// HashJoinStats carries the per-hash-join ANALYZE counters
	// (buckets / batches / peak memory), keyed by plan node like the two
	// maps above. Lazily allocated by hashJoinStat. M0127-P3.5.
	HashJoinStats map[*optimizer.Join]*HashJoinStats

	// GatherLaunched carries the per-Gather/GatherMerge worker count EXPLAIN
	// ANALYZE renders as PG's `Workers Launched:` line, keyed by plan node
	// like HashJoinStats. Recorded in gatherOp/gatherMergeOp.Open via
	// recordGatherLaunched; only entries for executed nodes exist, so plain
	// EXPLAIN renders nothing. EX0-03 (b).
	GatherLaunched gatherLaunchedTable

	// GatherWorkerStats carries the per-worker (plus leader) per-node
	// rows/loops/time EXPLAIN ANALYZE renders as `Worker N:` lines, keyed
	// by inner plan node like GatherLaunched. Folded post-join in
	// gatherOp/gatherMergeOp.Close via foldGatherWorkerStats; only entries
	// for executed sites exist, so plans without a Gather render nothing.
	// EX0-03b (new).
	GatherWorkerStats workerNodeStatsTable

	// explainScope is the EXPLAIN ANALYZE instrumenter for the statement
	// being executed, set by explainOp for the duration of its run (nil
	// otherwise). Subtrees built lazily during execution — a SubPlan's or
	// InitPlan's inner plan (acquireSubPlanOp) — build under it, so they
	// report actuals as PG's ExplainNode prints for every subplan
	// (M0122-0021 slice 3). NewWorkerContext copies fields explicitly and
	// leaves it nil: a worker never writes the leader's stats table.
	explainScope *instrumenter

	// SortStats carries the per-Sort ANALYZE counters (method / space),
	// keyed by plan node like HashJoinStats. Published at the end of a
	// successful sortOp.Open; failed Opens publish nothing, so their nodes
	// render no `Sort Method:` line. The leader's own entry renders the
	// main line; worker entries render the per-worker lines via
	// SortWorkerStats below. EX0-03c.
	SortStats map[*optimizer.Sort]SortStat

	// SortWorkerStats carries one entry per worker per executed Sort node,
	// folded post-join in MergeWorkerContext with each worker's explicit
	// fan-out slot (never bare call order). Rendered as
	// `Worker N:  Sort Method: …` lines, sorted by slot at render time —
	// the same discipline as GatherWorkerStats. The leader's own SortStats
	// entry is NEVER merged into this list. EX0-03c.
	SortWorkerStats map[*optimizer.Sort][]SortStat

	// workerSlot is this worker Context's fan-out slot (0..n-1), stamped by
	// the leader when the worker is created (gatherOp/gatherMergeOp/Open,
	// parallel_hash_build.go). MergeWorkerContext tags the worker's sort
	// entries with it — the EX0-03b slot discipline (foldGatherWorkerStats'
	// explicit index), applied to a per-worker merge call that otherwise
	// carries no index. A Context that never fanned out reads as slot 0.
	// EX0-03c.
	workerSlot int

	// MultiAssignSubqCache caches the result row of a MultiAssignSubqRow
	// evaluation (tuple SET subquery). Keyed by *planner.MultiAssignSubqRow
	// pointer (as uintptr). Cleared by the update executor at the start of
	// each row's SET evaluation. Only for correlated subqueries.
	MultiAssignSubqCache map[uintptr][]Datum

	// directTargets are the scans below the statement that change a foreign table.
	directTargets map[*optimizer.ForeignScan]*foreignChangeOp

	// StatsTarget is the effective `default_statistics_target`
	// GUC value for the current statement. ANALYZE uses
	// `targrows = StatsTarget * 300` for sample sizing, mirrors
	// upstream's analyze.c. Zero means "use the upstream default
	// of 100" — the wire path populates this from the session
	// registry; tests leave it zero unless they care about
	// sample-size behaviour.
	StatsTarget int

	// VacuumDelay paces the running VACUUM or ANALYZE. Autovacuum says that
	// it is that of an autovacuum worker.
	VacuumDelay *vacuum.Delay
	Autovacuum  bool

	// ── parallel-query settings (docs/design/parallel-query, P1) ──────────
	//
	// These carry the effective per-session parallel GUCs for the current
	// statement. They exist separately from the planning-time reads because
	// the two needs are genuinely distinct: the planner decides a worker
	// COUNT (and on the extended protocol it runs before this context even
	// exists — dispatch_extended.go plans at :92/:103, ectx is built at
	// :141), whereas the executor needs the same values at RUN time to size
	// the fan-out and honour leader participation.
	//
	// Every zero value means "no parallelism", which is the safe direction:
	// the several NewContext() sites that never populate these (COPY, DDL)
	// then simply behave serially rather than reading a sentinel.

	// MaxParallelWorkersPerGather is the effective
	// `max_parallel_workers_per_gather`. Zero — whether set by the user or
	// left unpopulated — means no Gather fan-out.
	MaxParallelWorkersPerGather int

	// MaxParallelWorkers is the effective cluster-wide `max_parallel_workers`
	// cap. It bounds workers launched across all concurrent Gathers, which is
	// what makes EXPLAIN's `Workers Launched:` differ from `Workers Planned:`.
	// Unlike PG, where worker slots are a pre-allocated scarce resource,
	// goroutines have no natural scarcity — so this cap is the only thing
	// preventing oversubscription. Zero means no parallelism.
	MaxParallelWorkers int

	// MinParallelTableScanBlocks is the effective
	// `min_parallel_table_scan_size` in BLOCKS (the GUC's native unit).
	// Relations smaller than this get no parallel path, mirroring
	// upstream's compute_parallel_worker. Zero means "unpopulated"; the
	// planner treats that as PG's 1024-block default rather than as
	// "every relation qualifies".
	MinParallelTableScanBlocks int64

	// ParallelLeaderParticipation is the effective
	// `parallel_leader_participation`. When false the leader only drains
	// worker output instead of also executing a share. Note the zero value
	// (false) is NOT upstream's default (on) — it is only ever read when a
	// Gather exists, and a Gather is only built by the wire path, which
	// populates this.
	ParallelLeaderParticipation bool

	// DebugParallelQuery is the effective `debug_parallel_query`
	// ("off" / "on" / "regress") — upstream's lever for forcing parallel
	// plans in testing. Empty is equivalent to "off".
	DebugParallelQuery string

	// SharedHashBuilds carries hash-join build tables that a Gather built ONCE
	// in the leader and published before fanning out (P8, chapter 07). A
	// joinOp finding its own plan node here adopts the table instead of
	// building one, and opens only its probe side.
	//
	// Read-only for the entire lifetime of the fan-out. Every worker holds the
	// same map and the same tables, unlocked, which is safe for exactly one
	// reason: nothing writes to them after publication. Any future code that
	// inserted into lazyHash during probing would turn this into a data race.
	//
	// Nil outside a Gather, which is the serial case.
	SharedHashBuilds map[*optimizer.Join]*sharedHashBuild

	// ParallelHashBuilds carries the shared build state of every
	// `Parallel Hash` join (optimizer.Join.ParallelHash) under a Gather. Unlike
	// SharedHashBuilds the tables are WRITTEN by every participant, under the
	// state's lock and only until its build barrier completes; after that they
	// are frozen and read unlocked, like SharedHashBuilds. The map itself is
	// built by the Gather before any worker exists. Nil outside a Gather.
	// M0146-0002.
	ParallelHashBuilds map[*optimizer.Join]*parallelHashBuild
	// parallelHashObserver, when set (tests only), is called with the build
	// state each Parallel Hash participant attaches to.
	parallelHashObserver func(*parallelHashBuild)

	// PartialAggStates carries per-group aggregate transition states from the
	// Partial nodes running in workers up to the Finalize node in the leader
	// (P9, chapter 06), keyed by the Partial node.
	//
	// Registered by the Finalize node before it opens its child, so it is in
	// place by the time any worker exists. Unlike SharedHashBuilds this is
	// WRITTEN by workers — each accumulator carries its own mutex, and the
	// combine happens on insert.
	//
	// Nil outside a split aggregate, which is the serial case.
	PartialAggStates map[*optimizer.Aggregate]*aggPartialAccum

	// pgKeyDescCache memoises buildPGIndexKeyDesc per index OID for this
	// statement (M0130-S11.4 slice 3b-2c-ii-A). A present-but-nil entry is
	// the memoised "this layer cannot describe that index" answer, so the
	// refusal costs one derivation, not one per row. Populated lazily by
	// (*Context).pgIndexKeyDesc; nil until the first index btree is opened.
	pgKeyDescCache map[uint32]*nbtree.PGIndexKeyDesc

	// tsConfigs has the text search configurations that the statement uses.
	tsConfigs map[uint32]*tsearch.Config
	// keyEncoders are the key images of the types that the statement compares
	// (key_image.go).
	keyEncoders *keyEncoderCache

	// replacedClassFlags has, between deleteCatalogRowsForOID and
	// syncTableToCatalogHeap, what the ended pg_class rows said that goopg does
	// not keep in memory.
	replacedClassFlags map[uint32]*pgClassFlags
	// replacedPrimaryKeys has, over the same time, the pg_constraint row of the
	// table's primary key, if PostgreSQL wrote one: goopg itself writes none.
	replacedPrimaryKeys map[uint32]Row

	// uniqueProbes are the passed unique checks of the row whose first datum
	// is uniqueProbeRow, until its index entries are inserted
	// (unique_insert.go). M0149-0124.
	uniqueProbes   []uniqueProbe
	uniqueProbeRow *Datum
	exprKeys       []exprKey // likewise the keys that the checks evaluated
	// uniqueHolder is an open transaction that decides a conflict the last
	// check found (noteKeyHolder).
	uniqueHolder storage.TransactionID
	// exclusionWait is what to report if the wait for it fails.
	exclusionWait *lockWait

	// heapFillfactorCache memoises the `fillfactor` reloption per relation
	// OID for this session — goopg's stand-in for the rd_options PG reads off
	// an already-open Relation. Populated lazily by (*Context).heapFillfactor
	// and dropped per-OID by invalidateHeapFillfactor; nil until the first
	// heap insert. M0134-0175a.
	heapFillfactorCache map[uint32]int

	// bulkInsert is the BulkInsertState of the COPY FROM writing right now:
	// set by the COPY executor around each heap write it makes and cleared
	// after, so placeHeapTuple chooses pages and extends the relation the way
	// PG's RelationGetBufferForTuple does with a bistate (hio.c). Only writes
	// to bulkInsert.rel consult it. M0146-0009h.
	bulkInsert *bulkInsertState

	// AnalyzeRandSeed, when non-zero, makes ANALYZE's reservoir
	// sampler reproducible. Tests set it; production leaves it
	// zero so the sampler reseeds from the wall clock.
	AnalyzeRandSeed int64

	// PubSub is the M0008 publication / subscription registry.
	// CREATE PUBLICATION / DROP PUBLICATION / CREATE SUBSCRIPTION
	// / DROP SUBSCRIPTION mutate it. nil means the runtime
	// hasn't wired logical-replication DDL — those statements
	// fail with feature_not_supported.
	PubSub *catalog.PubSub

	// Activity is the M0022 backend-activity registry for
	// pg_catalog.pg_stat_activity. nil disables tracking.
	Activity *activity.Registry

	// ActivityPID is kept for backward compat but unused; use ProcNum + Activity instead.
	// Deprecated: will be removed in a future cleanup pass.
	ActivityPID string

	// LockMgr, when set, is consulted by SQL-touching operators
	// to acquire relation-level locks per
	// docs/design/0012-0003-lock-wait-integration-and-test-matrix.md.
	// nil makes acquireRelLock a no-op so existing tests and
	// non-storage code paths keep working unchanged.
	LockMgr *lmgr.LockManager

	// BackendID identifies this session/transaction to the lock
	// manager. The wire layer assigns one per connection from a
	// monotonic atomic counter — the youngest-backend victim
	// policy from M0012-0002 relies on the monotonic shape.
	BackendID lmgr.BackendID

	// TxnLockBackendID identifies the *transaction* (rather than the
	// single statement) to the lock manager. It is stable for the life
	// of an explicit transaction block, so heavyweight locks acquired
	// under it survive the per-statement ReleaseAll(BackendID) in
	// dispatch.go and are only dropped at COMMIT/ROLLBACK. LOCK TABLE
	// uses it to hold its relation lock until end-of-transaction, the
	// way upstream's lockmgr does. Zero means "not inside an explicit
	// transaction" — execLockTable then falls back to display-only
	// registration (no real blocking lock). M0118-0003 (lock-nowait).
	TxnLockBackendID lmgr.BackendID

	// FastLocks holds the weak relation locks of a statement outside a
	// transaction block. The server releases them, with BackendID's locks, once
	// the statement's transaction has ended; nil when nobody does, and then such
	// a lock is only waited for.
	FastLocks *lmgr.FastPathLocks

	// TxnFastLocks is the same for the locks of a transaction block
	// (TxnLockBackendID).
	TxnFastLocks *lmgr.FastPathLocks

	// LockEpoch is ExclusiveLockEpoch from before the statement's snapshot was
	// taken and its plan was made; see LockPlan.
	LockEpoch uint64
	// lockedTables are the tables that the statement LockPlan was last called for
	// opens; the statement's root takes them when it starts.
	lockedTables []TableUse
	// CursorUses says whether an open cursor of the session reads the table.
	CursorUses func(oid uint32) bool
	// PlanRels are the relations of the cached plan about to run.
	PlanRels []optimizer.PlanRelation

	// ProcNum is the backend's slot index in the Manager's ProcArray.
	// Set once per connection in serveConn and carried on every ectx so
	// operators that call TxnMgr.Begin (e.g. execBegin) can supply it.
	ProcNum int32

	// workTables are those of the recursive queries whose recursive term is running.
	workTables map[*optimizer.WorkTable]*workTable
	// recursiveCTEs are the recursive WITH queries that the statement has started, by
	// DeclKey. CloseSubPlans closes them.
	recursiveCTEs map[string]*recursiveCTE

	// WorkMem is the per-operator memory budget in bytes for
	// spill-to-disk. Zero means unlimited (no spill). Defaults to
	// 512 MiB when the GUC is active. See milestone 0037.
	WorkMem int64

	// tempFiles owns every spill file WorkMem's budget forces to disk, so
	// the statement's end unlinks them whether or not the operator that
	// created them ever reached Close (M0127-P3.3; see tempfiles.go). It is
	// a POINTER on purpose: this struct is copied by value in a few places
	// (`synthCtx := *ctx` in the FK and partition-DDL paths) and shared by
	// reference with every parallel worker, and all of those must land in
	// ONE registry — a per-copy registry is a leak with extra steps.
	// NewContext installs it; a bare &Context{} literal (unit tests) has
	// none and every registry call degrades to a no-op.
	tempFiles *tempFileRegistry

	// GetSetting returns the effective session GUC value for the given
	// name. Wired by the server from the per-connection SessionRegistry;
	// nil means SQL built-ins like current_setting() cannot resolve
	// session state in this context.
	GetSetting func(name string) (string, bool)

	// PlannerSettings returns the planner settings of the session, for the
	// statements in functions; nil means the defaults.
	PlannerSettings func() optimizer.PlannerSettings

	// SetSetting applies a session or transaction-local GUC mutation.
	// Wired by the server so SQL built-ins like set_config() can mutate
	// the same SessionRegistry as SET / SET LOCAL.
	SetSetting func(name, value string, isLocal bool) error

	// PushFunctionConfig opens a GUC nest level and applies a routine's
	// proconfig ("name=value" entries) for the length of the call, as
	// fmgr_security_definer does; the returned pop closes the level. Wired to
	// SessionRegistry.PushSaveLevel / PopSaveLevel; nil means the SET clauses
	// cannot be applied in this context (see enterRoutineConfig).
	PushFunctionConfig func(config []string) (pop func(), err error)

	// BeginSubxact and EndSubxacts keep the connection's state in step with the
	// subtransactions (AtEOXact_GUC, AtEOSubXact_Notify): the first is called
	// when one starts, the second when those above depth end. Nil where there
	// is no connection.
	BeginSubxact func()
	EndSubxacts  func(depth int, committed bool)

	// PushSessionRole makes role ("" = superuser) the effective role for the
	// session registry's PGC_SUSET privilege check while a SECURITY DEFINER
	// routine runs; the returned func pops it. CheckSetPrivilege reports the
	// error SET name would raise for lack of privilege (CREATE / ALTER
	// FUNCTION ... SET validates its clauses with it). Wired to
	// SessionRegistry.PushRole / PopRole / CheckSetPrivilege; nil means no
	// privilege check in this context. M0146-0158.
	PushSessionRole   func(role string) (pop func())
	CheckSetPrivilege func(name string) error

	// AllSettings returns the effective SHOW ALL view for this session.
	AllSettings func() []SettingValue

	// ExplainSettings returns the EXPLAIN (SETTINGS) list: GUCs flagged
	// FlagExplain whose effective value differs from their built-in
	// default. Wired by the server from SessionRegistry.ExplainVariables;
	// nil means EXPLAIN (SETTINGS) always reports no modified GUCs (the
	// TEXT format then omits the "Settings:" line entirely, matching
	// upstream's behaviour with zero modified GUCs).
	ExplainSettings func() []SettingValue

	// SettingsRows returns this session's pg_settings rows (17 columns,
	// misc.SessionRegistry.PGSettingsRows); nil falls back to the catalog's
	// boot-value rows. M0095-0004b3.
	SettingsRows func() [][]string

	// GetSettingDisplay and AllSettingsDisplay are the client-visible-display
	// counterparts of GetSetting/AllSettings — unit-flagged GUCs come back
	// formatted like real PG's SHOW/current_setting() (e.g. "77MB" rather
	// than the bare "78848" GetSetting returns for internal consumers).
	// Wired by the server alongside GetSetting/AllSettings; nil falls back
	// to the raw GetSetting/AllSettings so callers that predate this field
	// (tests, embedded contexts) keep working unformatted. Used by SHOW /
	// SHOW ALL execution and the current_setting() SQL builtin — never by
	// internal GUC consumers that parse the raw numeric value themselves.
	GetSettingDisplay  func(name string) (string, bool)
	AllSettingsDisplay func() []SettingValue

	// ResetSetting and ResetAllSettings expose RESET name / RESET ALL to
	// executor-run utility statements.
	ResetSetting     func(name string) error
	ResetAllSettings func()

	// AlterSystem rewrites postgresql.auto.conf for ALTER SYSTEM (guc.c
	// AlterSystemSetConfigFile): set=false removes name's entry (SET TO
	// DEFAULT / RESET name), resetAll empties the file. Wired by the server
	// from SessionRegistry.AlterSystem with the cluster's data directory;
	// nil means ALTER SYSTEM is unsupported in this context. M0122-0008.
	AlterSystem func(name, value string, set, resetAll bool) error

	// LoadModule, LoadedModules and CheckSettingName are
	// misc.SessionRegistry's LoadModule, LoadedModules and
	// CheckAssignableName. nil without a session.
	LoadModule       func(module string) []*misc.ValidationError
	LoadedModules    func() []string
	CheckSettingName func(name string) error
	plpgsqlLoaded    bool

	// ReloadConfig re-reads the configuration files into the running server
	// (pg_reload_conf(); upstream SIGHUPs the postmaster). Wired by the
	// server to the same path as SIGHUP / `goopg reload`; nil makes
	// pg_reload_conf() return false. M0122-0008.
	ReloadConfig func()

	// BeginLocalTransaction and EndLocalTransaction bracket an explicit
	// transaction so that SET LOCAL changes are discarded on COMMIT/ROLLBACK,
	// and plain SET changes are reverted on ROLLBACK. EndLocalTransaction's
	// committed flag mirrors PostgreSQL's AtEOXact_GUC(bool isCommit, int
	// nestLevel) (guc.c) — every call site must pass the verb it actually
	// dispatched. Wired to SessionRegistry.BeginTransaction / EndTransaction.
	// M0097-0023; committed flag added 0134-0001 P6/S15.
	BeginLocalTransaction func()
	EndLocalTransaction   func(committed bool)
	// InTransactionBlock reports IsTransactionBlock(): an explicit BEGIN or
	// a multi-statement message's implicit block. SET LOCAL outside one
	// warns (WarnNoTransactionBlock). nil = assume inside.
	InTransactionBlock func() bool

	// PLpgSQLCommitChain commits (rollback=false) or rolls back (rollback=true)
	// the current transaction and immediately begins a fresh one (with the
	// same characteristics if keepModes), updating
	// Tx and Snap of ctx, the context the statement runs in, and of the
	// client's statement. It backs PL/pgSQL `COMMIT;` / `ROLLBACK;`
	// transaction-control statements in a non-atomic execution context (a
	// top-level DO block / procedure run outside an explicit transaction). It is
	// installed by the dispatch ONLY when the statement runs in auto-commit
	// mode; inside an explicit BEGIN block and in a routine that a query calls
	// it is nil, so the runtime raises SQLSTATE 2D000 (invalid transaction termination). M0118-0008.
	PLpgSQLCommitChain func(ctx *Context, rollback, keepModes bool) error

	// IsolationChanged tells the owner of the transaction its new level.
	IsolationChanged func(transam.IsolationLevel)

	// CommitBetweenRelations commits and begins the next transaction, for a
	// VACUUM or ANALYZE outside a transaction block, which handles each
	// relation in a transaction of its own (vacuum.c). nil for others.
	CommitBetweenRelations func(ctx *Context) error

	// XactCallbacks is the session's transaction callbacks (RegisterXactCallback).
	// Nil where there is no client session, and in parallel workers.
	XactCallbacks *XactCallbacks

	// SessionModules holds what loadable modules keep for the client session.
	// Nil where there is no client session, and in parallel workers.
	SessionModules *SessionModules

	// EnableOpportunisticPrune mirrors the enable_opportunistic_prune
	// GUC (M0046-0002). When true, the HOT-update path calls
	// PagePruneOpt before falling back to a relation extension.
	EnableOpportunisticPrune bool

	// FSM is the Free Space Map (M0046-0003). When non-nil, writeHeapRow
	// consults it before extending the relation, and VACUUM updates it
	// after reclaiming dead tuples so freed pages can be reused.
	FSM *storage.FSM

	// VM is the Visibility Map (M0046-0004). When non-nil, index-only scans
	// check it to skip heap fetches for ALL_VISIBLE pages; VACUUM sets bits
	// after verifying all tuples are universally visible.
	VM *storage.VisibilityMap

	// Notices accumulates NOTICE messages emitted during statement execution
	// (e.g. "table X does not exist, skipping" from DROP IF EXISTS).
	// The server reads this after each statement and emits NoticeResponse
	// messages to the client. M0097-0008.
	Notices []string

	// NoticesWithDetail accumulates NOTICE messages that include a multi-line
	// DETAIL field (e.g. DROP SCHEMA CASCADE cascade list). The Detail string
	// contains newline-separated continuation lines; the protocol layer sends
	// the first continuation as the DETAIL field and psql formats the rest as
	// plain continuation lines in its output. M0097-0020.
	NoticesWithDetail []NoticeWithDetail

	// QueryText is what the client sent, to which the positions of errors refer.
	QueryText string

	// errContexts is error_context_stack.
	errContexts *errContextEntry

	// SendNotice, when non-nil, sends a NOTICE or WARNING to the client at once,
	// as ereport does, so that it arrives before anything that may block and
	// keeps its place among the others. Without it they are queued. detail,
	// hint and where (CONTEXT) may be empty. M0100-0005.
	SendNotice func(severity, code, msg, detail, hint, where string)

	// Warnings accumulates WARNING-severity messages emitted during statement
	// execution (e.g. "you don't own a lock of type ExclusiveLock" from
	// pg_advisory_unlock* called without a matching held lock). The server
	// emits these as NoticeResponse with WARNING severity before CommandComplete.
	// M0097-0021.
	Warnings []string
	// WarningsWithHint are WARNINGs that carry their own SQLSTATE and a HINT
	// (errcode + errhint in an upstream ereport(WARNING, ...)); Warnings above
	// always go out as 01000 with no hint.
	WarningsWithHint []WarningWithHint

	// Sequence session state — maps sequence key → last nextval result
	// for currval(); LastSeqVal/LastSeqSet track the lastval() return. M0097-0009.
	CurrSeqVals map[string]int64

	// Cursor gives the position of an open cursor of the session, for WHERE
	// CURRENT OF; nil if there is no such cursor.
	Cursor func(name string) (*CursorPosition, error)

	// Portals are the cursors of the session, nil if it has none.
	Portals Portals

	// CursorRows returns the rows of pg_cursors.
	CursorRows func() [][]string
	LastSeqVal  int64
	LastSeqSet  bool
	LastSeqName string // name of sequence that produced LastSeqVal (for drop-detection)

	// PendingEnumValues tracks enum labels added via ALTER TYPE … ADD VALUE inside
	// the current explicit transaction.  They must not be used until COMMIT.
	// map[enumTypeName][label]=true.  Nil when not in an explicit transaction.
	PendingEnumValues map[string]map[string]bool
	// PendingCreatedEnums tracks enum types created via CREATE TYPE … AS ENUM
	// within the current explicit transaction, whose later ADD VALUE labels are
	// usable at once.  map[enumTypeName(lowercase)]=true.  M0097-0022.
	PendingCreatedEnums map[string]bool

	// WAL exposes the cluster's WAL writer so execCommit can read the
	// WrittenLSN after a local flush to bound the SyncRep wait. nil
	// disables the bound and the wait reverts to async behaviour
	// (commit returns immediately). M0102-0005.
	WAL *xlog.Writer
	// loggedAELocks: relations whose AccessExclusiveLock this statement
	// already logged as XLOG_STANDBY_LOCK (logAccessExclusiveLock).
	loggedAELocks map[[2]uint32]bool

	// ReplSlots exposes the cluster's replication-slot registry to the
	// SQL-callable slot functions (pg_create_physical_replication_slot,
	// pg_drop_replication_slot). It is the SAME *wal.Slots the walsender
	// path uses for CREATE_REPLICATION_SLOT / DROP_REPLICATION_SLOT, so
	// the SQL and replication-protocol entry points cannot diverge — the
	// recurring sibling-path trap. nil means the server was started
	// without slot support, and the functions raise 0A000 exactly as the
	// wire commands do. M-NIGHTLY AI-20260810-011258-003.
	ReplSlots *xlog.Slots

	// SyncRep is the synchronous-replication wait primitive. execCommit
	// calls SyncRep.WaitForLSN(commitLSN, mode) after local flush when
	// SyncCommitMode is anything other than SyncRepOff and the configured
	// `synchronous_standby_names` rule is non-empty. nil disables
	// sync replication (async — upstream default). M0102-0005.
	SyncRep *xlog.SyncRep

	// SyncCommitMode is the session-effective `synchronous_commit` GUC
	// level. SyncRepOff means commit returns immediately after local
	// flush; remote_* levels block until configured standbys ack.
	// M0102-0005.
	SyncCommitMode xlog.SyncRepMode

	// AsyncCommit is true only when the session-effective
	// `synchronous_commit` GUC is literally "off" — the one level that also
	// skips waiting for the LOCAL WAL flush (SyncCommitMode/SyncRepOff above
	// collapses "off" and "local" together, since both skip the *remote*
	// wait; "local" still requires the local flush, so it is NOT distinct
	// here). CommitTransaction below is the single call site that reads
	// this. M0117-0007 Part B.
	AsyncCommit bool

	// OnSubscriptionChange is invoked after a successful
	// CREATE / DROP SUBSCRIPTION (and, when it lands, ALTER
	// SUBSCRIPTION). The server wires this to ApplyLauncher.Wake so
	// the launcher rescans within milliseconds rather than waiting
	// for its periodic poll. nil disables the wakeup (the launcher
	// still converges via the timer). M0103-0002.
	OnSubscriptionChange func()
	// LogicalSlotChanges runs SQL logical decoding over a slot
	// (pg_logical_slot_{get,peek}_binary_changes): peek leaves the slot
	// where it is, options are the VARIADIC name/value list. physDBOid is
	// the connection's pg_database.oid, nsDBOid its catalog namespace. Nil
	// when the server has no walsender handler.
	LogicalSlotChanges func(slot string, peek, binary bool, options []string, physDBOid, nsDBOid uint32) ([]LogicalSlotChange, error)
	// LogicalSlotAdvance is pg_logical_replication_slot_advance: a
	// fast-forward decoding pass moving a logical slot to moveto; it
	// returns the slot's confirmed_flush afterwards. Nil outside a server
	// with a replication handler. M0149-0035a.
	LogicalSlotAdvance func(slot string, moveto uint64, physDBOid uint32) (uint64, error)
	// CreateSubscriptionSlot / DropSubscriptionSlot create and drop a
	// subscription's slot on its publisher (CreateSubscription's
	// walrcv_create_slot, DropSubscription's ReplicationSlotDropAtPubNode).
	// They return a ready *ExecError (PG's message and SQLSTATE) on
	// failure. nil — tests without a server — skips the publisher side.
	// failover is the subscription's failover option, the slot's FAILOVER
	// (walrcv_create_slot). M0149-0072a.
	CreateSubscriptionSlot func(subName, conninfo, slotName string, failover bool) error
	// StopSubscriptionWorker stops a subscription's apply worker and waits for
	// it to exit (logicalrep_worker_stop). nil without a server. M0149-0117.
	StopSubscriptionWorker func(subOID uint32)
	// DropSubscriptionSlot also drops the slots of the table syncs of
	// syncRels, the tables not synchronized yet, and returns the names of
	// all slots it dropped. slotName is empty for slot_name = NONE.
	DropSubscriptionSlot func(subOID uint32, conninfo, slotName string, syncRels []uint32) (dropped []string, err error)
	// AlterSubscriptionSlot changes a subscription slot's two_phase /
	// failover on its publisher (walrcv_alter_slot → ALTER_REPLICATION_SLOT);
	// a nil option is left as it is. nil skips the publisher side.
	// M0149-0068b.
	AlterSubscriptionSlot func(subName, conninfo, slotName string, twoPhase, failover *bool) error
	// CheckPublicationsOnPublisher dials subName's publisher and reports
	// which of pubs the publisher lacks — AlterSubscription_refresh's
	// check_publications (subscriptioncmds.c:443, its SELECT over
	// pg_publication), with pubs empty for the connect-only dial (PG's
	// DROP PUBLICATION refresh validates no names). It returns a ready
	// *ExecError (PG's message and SQLSTATE) on connect/query failure. nil
	// — tests without a server — skips the publisher side. M0122-0014.
	CheckPublicationsOnPublisher func(subName, conninfo string, pubs []string) (missing []string, err error)
	// CheckPublicationsOriginOnPublisher runs check_publications_origin's
	// publisher query: which of pubs publish a table the publisher itself
	// subscribes to, skipping the (schema, table) pairs in exclude. It
	// returns a ready *ExecError on failure; nil skips the check.
	// M0149-0062a.
	CheckPublicationsOriginOnPublisher func(subName, conninfo string, pubs []string, exclude [][2]string) ([]string, error)
	// RefreshSubscriptionOnPublisher runs AlterSubscription_refresh's
	// data half after the publication-list write: fetch_table_list, the
	// pg_subscription_rel row swap (drop rows of tables that left the
	// list, seed 'i' rows for tables that entered), the tablesync COPY
	// (skipped for WITH (copy_data = false), where rows go straight to
	// READY), and the apply-worker restart so the new list streams. It
	// returns a ready *ExecError (PG's message and SQLSTATE). nil —
	// tests without a server — skips the data half. M0122-0014.
	RefreshSubscriptionOnPublisher func(subName, conninfo string, dbOid uint32, pubs []string, copyData bool) error

	// DataDir is the cluster's data directory, used by DDL operators that
	// write to nailed catalog relations (pg_class, pg_attribute, pg_proc,
	// pg_type) to call catalog.RelcacheInitFileUnlink at commit time via
	// TxnMgr.SetRelcacheInvalPending. Empty means the DDL runs without
	// relcache-init-file invalidation (tests that don't set up a full
	// cluster). M0106-0010 batched-31.
	DataDir string

	// OnRoleDropped, when non-nil, notifies the server layer that DROP
	// ROLE/USER/GROUP removed a role, so the connection-time role set and
	// the auth UserStore stay in sync with the catalog registry. DROP ROLE
	// parses as a generic DropStmt and lands in execDropCompat's role arm —
	// unlike CREATE/ALTER ROLE, which only the server-side intercept sees —
	// so without this hook the two role-DDL paths silently diverge
	// (root-0021; the recurring sibling-path trap). Set by dispatch.
	OnRoleDropped func(name string)

	// RoleDDL runs CREATE / ALTER ROLE in the statement's transaction.
	RoleDDL func(c *Context, s *parser.RoleStmt) error
	// CompatDDL runs the statements the grammar does not have and the server
	// layer handles from their text: CREATE / ALTER ROLE, ALTER DATABASE and
	// CREATE SCHEMA. PL/pgSQL offers it what the parser refuses. handled is
	// false for any other text.
	CompatDDL func(c *Context, sql string) (handled bool, err error)

	// OnCommitDDL, when non-nil, notifies the server layer that the COMMIT
	// transaction pass ran a catalog-changing DDL (an ON COMMIT DROP). The
	// plan cache holds plans referencing the dropped temp relation (e.g. a
	// SELECT cached before the commit), and without invalidation the cached
	// plan keeps scanning the gone relation (0 rows) instead of the fresh
	// plan erroring "relation does not exist" — PG drops via PreCommit_
	// on_commit_actions (tablecmds.c:19394) issue relcache invalidation the
	// same way a DROP TABLE statement does. The postmaster wires this to the
	// plan cache's Invalidate(). M0134-0072.
	OnCommitDDL func()

	// Promote, when non-nil, is invoked by pg_promote() to trigger the
	// standby-to-primary promotion sequence. nil means the server is not
	// a standby (or pg_promote is not yet wired) — pg_promote() returns
	// false without error. M0106-0010 batched-34.
	Promote func() error

	// IsStandby reflects whether the server is currently acting as a hot
	// standby. pg_is_in_recovery() returns this value. M0106-0010 batched-34.
	IsStandby bool

	// RecoveryLSNs, when non-nil, reports the standby's WAL positions for
	// pg_last_wal_receive_lsn (received from the primary) and
	// pg_last_wal_replay_lsn (end of the last replayed record); 0 means none,
	// which the functions return as NULL (xlogfuncs.c).
	RecoveryLSNs func() (receive, replay uint64)

	// RecoveryPause, when non-nil, is the standby's replay pause control for
	// pg_wal_replay_pause / pg_wal_replay_resume ("pause", "resume") and
	// pg_get_wal_replay_pause_state ("state"), returning the pause state text
	// or a non-empty refusal (promotion triggered). M0149-0013.
	RecoveryPause func(action string) (state string, promoteTriggered bool)

	// CTERowCache holds rows materialized from regular (SELECT) CTEs when the same
	// CTE is referenced more than once in a query. The first CTEScan for a given
	// declaration buffers all rows here; subsequent scans replay from the buffer.
	//
	// Key is planner.CTEScan.DeclKey — the DECLARATION (declaring
	// CommonTableExpr's source offset plus its name), not the name alone. It
	// was the bare name until M0125-0050, which made two unrelated `WITH x`
	// declarations in disjoint scopes share one buffer so the second replayed
	// the first's rows (goopg answered 1,1 where PG answers 1,2). Value is the
	// materialized row set (nil = not yet filled).
	CTERowCache map[string][]Row

	// CTEStableCache is CTERowCache for a CTE whose body reads no outer
	// value (optimizer.PlanHasOuterRef false). A LATERAL join swaps
	// CTERowCache per outer tuple, so that a body reading the outer row is
	// re-materialised; a body that reads none would be recomputed for
	// nothing. PG clears a CTE's tuplestore on rescan only when its plan
	// has changed parameters (ExecReScanCteScan, nodeCtescan.c), so an
	// uncorrelated body is materialised once per statement, wherever it is
	// scanned. M0146-0049d2.
	CTEStableCache map[string][]Row

	// afterTrigQuery is the current query level's AFTER trigger queue
	// (after_trigger.go, M0146-0076); nil when no statement root opened one.
	afterTrigQuery *afterTriggerQuery

	// riCrosscheck is the transaction's snapshot while a foreign key query runs
	// with a newer one (beginRIQuery).
	riCrosscheck *transam.Snapshot

	// CmdID is this context's command id RELATIVE to the enclosing statement's
	// `estate->es_output_cid`: 0 while the statement's own plan (its CTEs and
	// its body alike) runs, and one higher per nested VOLATILE routine body.
	//
	// It is goopg's stand-in for PostgreSQL's transaction command counter. PG
	// runs each statement of a VOLATILE (non-`readonly_func`) SQL or PL routine
	// after a `CommandCounterIncrement()`, with the active snapshot's command id
	// bumped to match — postgres/src/backend/executor/functions.c
	// `postquel_getnext`: "If not read-only, be sure to advance the command
	// counter for each command, so that all work to date in this transaction is
	// visible." A STABLE/IMMUTABLE routine gets no increment and so keeps the
	// caller's command id.
	//
	// That difference is observable and was a wrong answer in goopg until
	// M-NIGHTLY AI-20260806-191958-001: in
	//
	//	WITH doup AS (UPDATE accounts SET balance = balance + 1100
	//	              WHERE accountid = 'checking' RETURNING *, update_checking(999))
	//	UPDATE accounts a SET balance = doup.balance + 100 FROM doup RETURNING *;
	//
	// the volatile `update_checking` must SEE and modify the row the CTE just
	// wrote (live PG 18.3 leaves balance 1701); a command-blind fence hid it and
	// goopg left 1700 — the function's UPDATE was a silent no-op.
	//
	// M0129-S8.2: CmdID is now the pinned es_output_cid for this statement,
	// backed by cmdCounter which owns the authoritative transaction-wide state.
	// See command_counter.go.
	CmdID         storage.CommandId
	cmdCounter    CommandCounter
	cmdCounterExt *CommandCounter // external (session-owned) pointer; used when set
	// comboCIDStore is the per-connection combo CID store, mirroring
	// PostgreSQL's comboCids hash+array. It maps (cmin, cmax) pairs to
	// synthetic combo CID numbers for tuples both inserted and deleted
	// within this transaction at different command ids. Initialized
	// lazily on first access; cleared per transaction. M0129-S8.3.
	comboCIDStore transam.ComboCIDStore
	// comboCIDs is the store in use: the transaction's (SetComboCIDStore), or
	// the own one above. A child context copies the pointer, so a function
	// body and its caller agree on what a combo id means.
	comboCIDs *transam.ComboCIDStore

	// pendingDMLCTEs is the cteDMLPrefixOp currently driving this statement,
	// or nil. It is how a MaterializedCTEScan demands the DML CTE it reads:
	// PostgreSQL does not run data-modifying CTEs up front, it runs them when
	// a CteScan pulls from them and, for those nothing pulled from, only after
	// the main plan has finished (ExecPostprocessPlan,
	// postgres/src/backend/executor/execMain.c). Demand-driving the CTEs off
	// this pointer reproduces both halves and is fail-safe: an unreferenced
	// CTE that turns out to be read anyway still runs before its first row is
	// needed. M0125-0054.
	pendingDMLCTEs *cteDMLPrefixOp

	// DeadlockVictim is set by the pg_class in-place lock waits
	// (waitPgClassInplaceXID) when this statement is chosen as a deadlock
	// victim and raises SQLSTATE 40P01. The wire dispatch layer reads it on the
	// failure path to abort this transaction's MVCC state in place — clearing
	// its proc-array slot and waking any WaitForXID waiter — while keeping the
	// transaction block open, mirroring PostgreSQL's AbortTransaction releasing
	// the XID the moment the deadlock is reported (the winner blocked on the
	// victim's catalog-tuple xmax must unblock at the abort, not at the victim's
	// later explicit ROLLBACK). Reset per statement. Design 0118-0115
	// (intra-grant-inplace perm 8).
	DeadlockVictim bool

	// heldTupleLocks are the tuple locks of the statement (acquireTupleLock).
	heldTupleLocks []heldTupleLock

	// PrepStmtsRows, when non-nil, is called by the valuesOp that backs
	// pg_prepared_statements to return the session's current prepared
	// statement rows (name, statement, parameter_types, result_types).
	// Wired by the server from the per-connection preparedStatements store.
	PrepStmtsRows func() [][]string

	// CurrentDatabase is the name of the database this connection is bound to
	// (from the startup packet). Used to scope per-database catalogs such as
	// pg_extension. Empty in embedded/test contexts. M0110-0003 (AC-002 gap #7c).
	CurrentDatabase string

	// CurrentDatabaseOid is the REAL, physical pg_database.oid resolved for
	// CurrentDatabase via catalog.(*InMemory).ResolveDatabaseOid — the same
	// oid that keys on-disk storage/ACLs, NOT pg_database's displayed oid
	// column (the two differ only for template1, see ResolveDatabaseOid's
	// doc comment). Zero if CurrentDatabase
	// is empty or unresolvable (embedded/test contexts, or a database name
	// the catalog doesn't recognize). This is plumbing only today — no
	// lookup site yet keys off it, since catalog.InMemory's table/index
	// namespace is still one shared, process-wide map regardless of which
	// database a connection is bound to (M0122-0007 physical-storage-
	// isolation slice 4; see docs/design/0122-0018-per-database-catalog-namespace.md).
	CurrentDatabaseOid uint32

	// ExtensionRows, when non-nil, is called by the valuesOp that backs
	// pg_extension to return the rows visible in CurrentDatabase. pg_extension is
	// per-database in PostgreSQL but goopg shares one in-memory catalog, so the
	// server wires this to catalog.ExtensionRowsForDB(CurrentDatabase) to filter
	// the global registry per connecting database. M0110-0003 (AC-002 gap #7c).
	ExtensionRows func() [][]string

	// PgClassRows, when non-nil, is called by the valuesOp that backs pg_class
	// to return the rows visible to this connection: CurrentDatabaseOid's own
	// tables/indexes rather than always DefaultDBOid's (catalog.InMemory's
	// PGClassRowsForDBOid, mirroring ExtensionRows above). Wired by the server
	// to close over CurrentDatabaseOid. M0122-0007 4e.
	PgClassRows func() [][]string

	// PgIndexesRows / PgTablesRows mirror PgClassRows above for the pg_indexes
	// and pg_tables views: each lists CurrentDatabaseOid's own tables/indexes
	// rather than always DefaultDBOid's (catalog.InMemory's
	// PGIndexesRowsForDBOid / PGTablesRowsForDBOid). Wired by the server to
	// close over CurrentDatabaseOid. M0122-0007 4e follow-up 24.
	PgIndexesRows func() [][]string
	PgTablesRows  func() [][]string

	// PgConstraintRows mirrors PgClassRows above for the pg_constraint table:
	// it lists CurrentDatabaseOid's own tables'/indexes' constraints rather
	// than always DefaultDBOid's (catalog.InMemory's
	// PGConstraintRowsForDBOid). Wired by the server to close over
	// CurrentDatabaseOid. M0122-0007 4e follow-up 25.
	PgConstraintRows func() [][]string

	// PgIndexRows mirrors PgConstraintRows above for the pg_index catalog
	// table: it lists CurrentDatabaseOid's own indexes rather than always
	// DefaultDBOid's (catalog.InMemory's PGIndexRowsForDBOid). Wired by the
	// server to close over CurrentDatabaseOid. M0122-0007 4e follow-up 26.
	PgIndexRows func() [][]string

	// PgAttrdefRows / PgDependRows mirror PgIndexRows above for the pg_attrdef
	// and pg_depend catalog tables: each lists CurrentDatabaseOid's own column
	// defaults / dependency rows rather than always DefaultDBOid's
	// (catalog.InMemory's PGAttrdefRowsForDBOid / PGDependRowsForDBOid). Both
	// must be wired with the SAME dbOid so their oid numbering stays in
	// lockstep (see PGAttrdefRowsForDBOid's doc comment). Wired by the server
	// to close over CurrentDatabaseOid. M0122-0007 4e follow-up 27.
	PgAttrdefRows func() [][]string
	PgDependRows  func() [][]string

	// PgInheritsRows mirrors PgIndexRows above for the pg_inherits catalog
	// table: it lists CurrentDatabaseOid's own inheritance/partition
	// parent-child rows rather than always DefaultDBOid's (catalog.InMemory's
	// PGInheritsRowsForDBOid). Wired by the server to close over
	// CurrentDatabaseOid. M0122-0007 4e follow-up 28.
	PgInheritsRows func() [][]string

	// PgPolicyRows mirrors PgInheritsRows above for the pg_policy catalog
	// table: it lists CurrentDatabaseOid's own tables' row-level-security
	// policies rather than always DefaultDBOid's (catalog.InMemory's
	// PGPolicyRowsForDBOid). Wired by the server to close over
	// CurrentDatabaseOid. M0122-0007 4e follow-up 29.
	PgPolicyRows func() [][]string

	// PgTriggerRows mirrors PgPolicyRows above for the pg_trigger catalog
	// table: it lists CurrentDatabaseOid's own tables' triggers rather than
	// always DefaultDBOid's (catalog.InMemory's PGTriggerRowsForDBOid). Wired
	// by the server to close over CurrentDatabaseOid. M0122-0007 4e
	// follow-up 30.
	PgTriggerRows func() [][]string

	// PgRewriteRows mirrors PgTriggerRows above for the pg_rewrite catalog
	// table: it lists CurrentDatabaseOid's own tables' CREATE RULE DO-NOTHING
	// rules rather than always DefaultDBOid's (catalog.InMemory's
	// PGRewriteRowsForDBOid). Wired by the server to close over
	// CurrentDatabaseOid. M0122-0007 4e follow-up 31.
	PgRewriteRows func() [][]string

	// PgForeignTableRows mirrors PgRewriteRows above for the pg_foreign_table
	// catalog table: it lists CurrentDatabaseOid's own foreign tables rather
	// than always DefaultDBOid's (catalog.InMemory's
	// PGForeignTableRowsForDBOid). Wired by the server to close over
	// CurrentDatabaseOid. M0122-0007 4e follow-up 32.
	PgForeignTableRows func() [][]string

	// PgSequenceRows mirrors PgForeignTableRows above for the pg_sequence
	// catalog table: it lists CurrentDatabaseOid's own sequences rather than
	// always DefaultDBOid's (catalog.InMemory's PGSequenceRowsForDBOid).
	// Wired by the server to close over CurrentDatabaseOid. M0122-0007 4e
	// follow-up 34.
	PgSequenceRows func() [][]string

	// PgForeignServerRows mirrors PgForeignTableRows above for the
	// pg_foreign_server catalog table: it lists CurrentDatabaseOid's own
	// CREATE SERVER'd servers rather than always DefaultDBOid's
	// (catalog.InMemory's PGForeignServerRowsForDBOid). Wired by the server
	// to close over CurrentDatabaseOid. M0122-0007 4e follow-up 36.
	PgForeignServerRows func() [][]string

	// PgCollationRows mirrors PgForeignServerRows above for the pg_collation
	// catalog table: it lists CurrentDatabaseOid's own CREATE COLLATION'd
	// collations (plus the shared BKI-pinned builtins) rather than always
	// DefaultDBOid's (catalog.InMemory's PGCollationRowsForDBOid). Wired by
	// the server to close over CurrentDatabaseOid. M0122-0007 4e follow-up
	// (DU-002 round-trip probe unblock).
	PgCollationRows func() [][]string

	// PgConversionRows mirrors PgCollationRows above for the pg_conversion
	// catalog table: it lists CurrentDatabaseOid's own CREATE [DEFAULT]
	// CONVERSION'd conversions rather than always DefaultDBOid's
	// (catalog.InMemory's PGConversionRowsForDBOid). Wired by the server to
	// close over CurrentDatabaseOid. M0122-0007 4e follow-up (DU-002
	// round-trip probe unblock).
	PgConversionRows func() [][]string

	// PgTSDictRows mirrors PgConversionRows above for the pg_ts_dict catalog
	// table: it lists CurrentDatabaseOid's own CREATE TEXT SEARCH
	// DICTIONARY'd dictionaries (plus the shared BKI-pinned "simple" builtin)
	// rather than always DefaultDBOid's (catalog.InMemory's
	// PGTSDictRowsForDBOid). Wired by the server to close over
	// CurrentDatabaseOid. M0122-0007 4e follow-up (DU-002 round-trip probe
	// unblock).
	PgTSDictRows func() [][]string

	// PgTSConfigRows mirrors PgTSDictRows above for the pg_ts_config catalog
	// table: it lists CurrentDatabaseOid's own CREATE TEXT SEARCH
	// CONFIGURATION'd configurations rather than always DefaultDBOid's
	// (catalog.InMemory's PGTSConfigRowsForDBOid). Wired by the server to
	// close over CurrentDatabaseOid. M0122-0007 4e follow-up (DU-002
	// round-trip probe unblock).
	PgTSConfigRows func() [][]string

	// PgTSConfigMapRows is the same for pg_ts_config_map.
	PgTSConfigMapRows func() [][]string

	// PgPublicationRows mirrors PgTSDictRows above for the pg_publication
	// catalog table: it lists CurrentDatabaseOid's own CREATE PUBLICATION'd
	// publications rather than always DefaultDBOid's (catalog.PubSub's
	// PublicationsForDBOid). Wired by the server to close over
	// CurrentDatabaseOid. M0119-0004 (DU-002 per-DB publication scoping).
	PgPublicationRows func() [][]string

	// PgSubscriptionRows mirrors PgPublicationRows above for the
	// pg_subscription catalog table: it lists CurrentDatabaseOid's own CREATE
	// SUBSCRIPTION'd subscriptions rather than always DefaultDBOid's
	// (catalog.PubSub's SubscriptionsForDBOid). Wired by the server to close
	// over CurrentDatabaseOid. M0119-0004 (DU-002 per-DB subscription scoping).
	PgSubscriptionRows func() [][]string

	// NonSuperuserRole, when non-empty, means the session is currently running
	// under a non-superuser role (set via SET SESSION AUTHORIZATION or SET
	// ROLE). Privilege checks that require superuser (e.g. LEAKPROOF function
	// attribute) must reject when this is set. When SetRoleIsActive is true,
	// this field holds the SET ROLE target (the effective role); otherwise it
	// holds the SET SESSION AUTHORIZATION target (which is also the session
	// user in that case). See EffectiveUserName/SessionUserName below.
	NonSuperuserRole string
	// allSchemas lifts the check of USAGE on schemas; see withAllSchemas.
	allSchemas bool

	// SetRoleIsActive mirrors PostgreSQL's SetRoleIsActive flag
	// (miscinit.c): true while a SET ROLE (as opposed to a plain SET SESSION
	// AUTHORIZATION) is in effect. It is what lets EffectiveUserName tell
	// "no SET ROLE" apart from "SET ROLE to the session user" — both leave
	// NonSuperuserRole set to a name, but only the former should NOT be
	// cleared by a subsequent SET SESSION AUTHORIZATION. M0134-0009.
	SetRoleIsActive bool

	// ActiveRole is the SET ROLE target while SetRoleIsActive. It also names
	// a superuser target, for which NonSuperuserRole is empty. M0146-0162.
	ActiveRole string

	// SessionUser is the authenticated login role for this connection (the
	// StartupMessage "user" field), threaded in once by the postmaster
	// (server.go, alongside the session_authorization GUC seed) so the two
	// cannot drift. SET SESSION AUTHORIZATION updates it; SET ROLE does not.
	// Empty in Contexts built outside the postmaster (unit tests, internal
	// callers) — SessionUserName/EffectiveUserName fall back to "postgres"
	// in that case, preserving pre-M0134-0009 behaviour. M0134-0009.
	SessionUser string

	// SecurityDefinerUser is the owner a SECURITY DEFINER routine runs as
	// while its body executes (fmgr_security_definer's
	// SetUserIdAndSecContext(proowner, SECURITY_LOCAL_USERID_CHANGE)); empty
	// outside one. It wins over SET ROLE / the session user in
	// EffectiveUserName, and its presence is InLocalUserIdChange(): SET ROLE
	// and SET SESSION AUTHORIZATION are refused. NonSuperuserRole carries the
	// owner's privileges for the same span. M0146-0157.
	SecurityDefinerUser string

	// CurrentExtension is the extension whose script is running
	// (extension.c CurrentExtensionObject), 0 outside one.
	CurrentExtension uint32

	// SetSessionAuthorization, when non-nil, updates the per-connection
	// NonSuperuserRole when SET SESSION AUTHORIZATION is executed via the
	// parser path (multi-statement batches). The caller (operators_utility_settings)
	// passes the role name (or "" to restore superuser status) and whether the
	// statement was SET LOCAL — the server snapshots the pre-change role so a
	// LOCAL change reverts at COMMIT/ROLLBACK (mirrors PostgreSQL's
	// GUC_ACTION_LOCAL stack, guc.c). M0119-0004.
	SetSessionAuthorization func(role string, local bool) error

	// SetRole, when non-nil, updates the per-connection NonSuperuserRole when
	// SET ROLE / RESET ROLE is executed via the parser path (multi-statement
	// simple-query batches and the extended-query protocol). Same contract
	// as SetSessionAuthorization: the role name (or "" to restore superuser
	// status) plus the LOCAL flag. Wired to the same closure as
	// SetSessionAuthorization by the server (SET ROLE and SET SESSION
	// AUTHORIZATION both flip connTx.NonSuperuserRole identically). M0119-0004.
	SetRole func(role string, local bool) error

	// CancelBackend, when non-nil, signals the backend identified by pid to
	// cancel its currently-executing query (the engine behind the
	// pg_cancel_backend(pid) SQL function). Returns true if a backend with that
	// pid is connected (signal sent — true even when the target is idle, as in
	// PG), false if the pid is unknown. The server wires this to its
	// process-wide cancel registry; nil in unit/embedded contexts where no peer
	// backends exist. M0118-0008 (detach-partition-concurrently-3/4 s1cancel).
	CancelBackend func(pid int32) bool

	// TerminateBackend, when non-nil, signals the backend identified by pid to
	// terminate (close its connection) — the engine behind the
	// pg_terminate_backend(pid) SQL function (the SQL analog of SIGTERM).
	// Returns true if a backend with that pid is connected, false if the pid is
	// unknown. The server wires this to its process-wide cancel registry, whose
	// entries carry the connection's root-context cancel func; nil in
	// unit/embedded contexts. Self-termination does NOT go through this callback
	// (the expr layer returns ErrSelfTerminate instead, so the server can emit
	// the FATAL and tear down its own connection cleanly). M0118-0009
	// (temp-schema-cleanup process-exit permutation).
	TerminateBackend func(pid int32) bool

	// BackendRunning reports whether a backend with that pid still exists. It is
	// set wherever TerminateBackend is.
	BackendRunning func(pid int32) bool

	// QueueNotify, when non-nil, buffers a notification (the engine behind the
	// pg_notify(channel, payload) SQL function) into the connection's
	// transaction so it is published to LISTENers at commit — exactly as the
	// NOTIFY statement does. The server wires this to connTxState.bufferNotify;
	// nil in unit/embedded contexts. M0118-0009 (async-notify).
	QueueNotify func(channel, payload string)

	// NotifyQueueUsage, when non-nil, returns the fraction (in [0, 1]) of the
	// async-notification queue currently occupied by undelivered notifications —
	// the engine behind the pg_notification_queue_usage() SQL function. The
	// server wires this to notifyHub.QueueUsage; nil in unit/embedded contexts
	// (treated as 0.0). M0118-0009 (async-notify).
	NotifyQueueUsage func() float64

	// MergeAction holds the current MERGE action for MergeActionExpr evaluation
	// in a MERGE RETURNING clause. Set by mergeOp.collectReturningRow. M0100-0007.
	MergeAction optimizer.MergeActionKind
	// MergeOldRow/MergeNewRow hold the pre/post action rows for MergeWholeRowRef
	// evaluation in a MERGE RETURNING clause. nil = absent (INSERT has no old;
	// DELETE has no new). M0100-0007.
	MergeOldRow Row
	MergeNewRow Row
	// indexReadSets is the executing statement's index-scan read sets
	// (computeIndexReadSets, M0122-0012 C34), published by OpIterator.Open
	// and copied into worker contexts. Read-only once published.
	indexReadSets indexReadSets
}

// SubPlanSiteStats counts what one sublink expression (a
// SubqueryExpr / InExpr / ExistsExpr carrying an inner plan) did
// during a statement.
//
// The distinction that matters is Rebuilds vs Rescans: a rebuild
// tears down and re-instantiates the inner plan's operator tree
// for one outer row, which is the cost that makes un-decorrelated
// correlated subqueries quadratic; a rescan reuses an already-open
// operator and only re-probes it. Upstream PostgreSQL only ever
// rescans (ExecReScan in nodeSubplan.c), so a plan showing
// Calls == Rebuilds is running the shape upstream never runs.
type SubPlanSiteStats struct {
	// Calls is the number of times a result was requested from
	// this sublink — one per outer row that reached it.
	Calls int64
	// Rebuilds is the number of Calls that had to Build + Open
	// (and later Close) the inner plan's operator tree.
	Rebuilds int64
	// Rescans is the number of Calls served by re-Opening an
	// operator tree that was already built (the Stage-9 handle path).
	Rescans int64
	// CacheHits / CacheMisses count Calls answered from, or
	// missing in, a result cache (the kvcache-backed sublink stores or the correlated
	// hash-map path). A miss is normally followed by a Rebuild.
	CacheHits   int64
	CacheMisses int64

	// readsPastParent caches optimizer.PlanReadsPastParent for the site's
	// plan; scopeKnown marks it computed (scopedSublinkKey, M0146-0079).
	readsPastParent bool
	scopeKnown      bool
}

// SessionUserName returns the authenticated login role for this connection
// (PostgreSQL's session_user()/GetSessionUserId(), miscinit.c). It is
// unaffected by SET ROLE and only changes via SET/RESET SESSION
// AUTHORIZATION. Falls back to "postgres" when SessionUser is unset (a
// Context built outside the postmaster), matching pre-M0134-0009 behaviour.
func (c *Context) SessionUserName() string {
	if c == nil || c.SessionUser == "" {
		return "postgres"
	}
	return c.SessionUser
}

// EffectiveUserName returns the currently-effective role (PostgreSQL's
// current_user()/current_role/GetUserId(), miscinit.c GetCurrentRoleId): the
// currently-active non-superuser role override (c.NonSuperuserRole, which
// the postmaster's SET ROLE/SET SESSION AUTHORIZATION closures keep in sync
// with whichever is active — see SetRoleIsActive's doc comment for why
// RESET ROLE does not blindly clear it) when non-empty, otherwise the
// session user. Falls back to "postgres" when nothing is set, matching
// pre-M0134-0009 behaviour. This is also the pre-existing convention many
// hand-built test Contexts already rely on (set NonSuperuserRole directly
// to simulate "acting under this role").
//
// Invariant this relies on (round-2 review, R6/R7/R11/R1 are exactly the
// states where it broke before being fixed): whenever SetRoleIsActive is
// false, NonSuperuserRole must be either "" or equal to SessionUser — i.e.
// the postmaster's SetSessionAuthorization closures must never leave
// NonSuperuserRole pointing at a role that ISN'T also the current
// SessionUser once SetRoleIsActive is false. SetSessionAuthorization
// upholds this by construction (it always writes SessionUser and
// NonSuperuserRole together, see dispatch.go). The one legitimate exception
// is `SET ROLE postgres`: NonSuperuserRole stays "" (preserving the
// is_superuser/"" privilege-check convention) while SetRoleIsActive=true
// records that a role assignment IS active — handled by the branch below
// rather than by breaking the invariant above.
func (c *Context) EffectiveUserName() string {
	if c == nil {
		return "postgres"
	}
	if c.SecurityDefinerUser != "" {
		return c.SecurityDefinerUser
	}
	if c.NonSuperuserRole != "" {
		return c.NonSuperuserRole
	}
	if c.SetRoleIsActive {
		// SET ROLE postgres: see the invariant note above — NonSuperuserRole
		// is "" (postgres is the bootstrap superuser) but a role really is
		// active: ActiveRole, or literally "postgres".
		if c.ActiveRole != "" {
			return c.ActiveRole
		}
		return "postgres"
	}
	return c.SessionUserName()
}

// ActingRole is the effective role to record as an object's owner or an
// ACL's grantor, where "" stands for the bootstrap superuser (Table.Owner's
// convention). Unlike NonSuperuserRole it also names any other superuser.
// M0146-0162.
func (c *Context) ActingRole() string {
	if name := c.EffectiveUserName(); !strings.EqualFold(name, "postgres") {
		return name
	}
	return ""
}

// subPlanStat returns the counter block for sublink e, allocating
// it (and the map) on first use. Safe on a nil Context so the many
// code paths that evaluate expressions with a bare or absent
// Context in tests keep working; the returned block is then
// discarded.
// SetParamExec writes a PARAM_EXEC slot, growing the slot arrays on
// demand, and marks it dirty (chgParam-style, unconditionally — see the
// field comment). Nil-Context safe like subPlanStat: some expression
// paths evaluate with a bare Context in tests.
func (c *Context) SetParamExec(id int, v Datum) {
	if c == nil || id < 0 {
		return
	}
	for id >= len(c.ParamExec) {
		c.ParamExec = append(c.ParamExec, Datum{})
		c.ParamSet = append(c.ParamSet, false)
		c.ParamDirty = append(c.ParamDirty, false)
	}
	c.ParamExec[id] = v
	c.ParamSet[id] = true
	c.ParamDirty[id] = true
}

func (c *Context) subPlanStat(e optimizer.Expr) *SubPlanSiteStats {
	if c == nil {
		return &SubPlanSiteStats{}
	}
	if c.SubPlanStats == nil {
		c.SubPlanStats = make(map[optimizer.Expr]*SubPlanSiteStats)
	}
	s, ok := c.SubPlanStats[e]
	if !ok {
		s = &SubPlanSiteStats{}
		c.SubPlanStats[e] = s
	}
	return s
}

// backendPID resolves the owning backend's PID string for synthetic pg_locks
// rows (spectoken / transactionid) that must join pg_stat_activity USING (pid).
// ActivityPID is deprecated and always empty; the live PID lives in the activity
// registry keyed by ProcNum. Falls back to ActivityPID when no registry is wired
// (unit tests). Returns "" when unresolvable — such rows simply won't join.
func (c *Context) backendPID() string {
	if c.Activity != nil {
		if pid := c.Activity.PIDForProcNum(c.ProcNum); pid != "" {
			return pid
		}
	}
	return c.ActivityPID
}

// SetCmdCounter replaces the context's command counter with an external
// (session-owned) pointer so that a fresh per-message Context shares the
// transaction's counter state. When set, GetCurrentCommandId,
// CommandCounterIncrement, and ResetCommandCounter operate on the external
// counter directly, keeping the session in sync. M0129-S8.3.
func (c *Context) SetCmdCounter(ext *CommandCounter) {
	c.cmdCounterExt = ext
}

// CommandCounterIncrement advances this context's command counter, matching
// PostgreSQL's CommandCounterIncrement() in xact.c. The counter only advances
// when GetCurrentCommandId(true) has been called, so read-only statements do
// not consume command ids. M0129-S8.2.
func (c *Context) CommandCounterIncrement() {
	if c.cmdCounterExt != nil {
		c.cmdCounterExt.CommandCounterIncrement()
		return
	}
	c.cmdCounter.CommandCounterIncrement()
}

// GetCurrentCommandId returns the current command id for this context.
// When used is true, it marks the counter so the NEXT
// CommandCounterIncrement actually advances. M0129-S8.2.
func (c *Context) GetCurrentCommandId(used bool) storage.CommandId {
	if c.cmdCounterExt != nil {
		return c.cmdCounterExt.GetCurrentCommandId(used)
	}
	return c.cmdCounter.GetCurrentCommandId(used)
}

// ResetCommandCounter resets the command counter to FirstCommandId (0).
// Used in tests and when a new transaction begins on a recycled Context.
func (c *Context) ResetCommandCounter() {
	if c.cmdCounterExt != nil {
		c.cmdCounterExt.Reset()
	} else {
		c.cmdCounter.Reset()
	}
	c.CmdID = storage.FirstCommandId
}

// comboStore returns a pointer to this context's per-connection combo CID
// store, initializing it lazily on first access. The store maps (cmin, cmax)
// pairs to synthetic combo CID numbers for tuples both inserted and deleted
// within this transaction at different command ids. Mirrors PostgreSQL's
// comboCids (combocid.c). M0129-S8.3.
func (c *Context) comboStore() *transam.ComboCIDStore {
	if c.comboCIDs == nil {
		c.comboCIDs = &c.comboCIDStore
	}
	return c.comboCIDs
}

// SetComboCIDStore gives the context the store of the open transaction: the
// combo ids on the pages outlive the statement that made them.
func (c *Context) SetComboCIDStore(ext *transam.ComboCIDStore) { c.comboCIDs = ext }

// outputCommandID is es_output_cid: the command id a statement writes into the
// rows it changes. A function that the statement calls advances the counter,
// but not this.
func (c *Context) outputCommandID() storage.CommandId {
	cid := c.GetCurrentCommandId(true)
	if c.CmdID != storage.InvalidCommandId {
		return c.CmdID
	}
	return cid
}

// ResetComboCIDStore clears the combo CID store for a new transaction.
func (c *Context) ResetComboCIDStore() {
	c.comboStore().Reset()
}

// CommitTransaction commits tx through TxnMgr, choosing the synchronous or
// async-commit path per AsyncCommit (the session-effective
// `synchronous_commit` GUC). Every live commit call site should route
// through this method rather than calling TxnMgr.Commit directly, so a
// session's synchronous_commit setting is honoured consistently.
// M0117-0007 Part B.
func (c *Context) CommitTransaction(tx transam.Transaction) error {
	if c.AsyncCommit {
		return c.TxnMgr.CommitAsync(tx)
	}
	return c.TxnMgr.Commit(tx)
}

// SettingValue is one effective session setting exposed to SHOW ALL.
type SettingValue struct {
	Name  string
	Value string
}

// AddNotice appends a NOTICE-severity message to the context's notice queue.
// With SendNotice it goes to the client immediately instead (matching
// PostgreSQL's real-time notice delivery). M0100-0005.
func (c *Context) AddNotice(msg string) {
	if c.SendNotice != nil {
		c.SendNotice("NOTICE", "00000", msg, "", "", c.noticeContext(""))
		return
	}
	c.Notices = append(c.Notices, msg)
}

// AddNoticeFields delivers a NOTICE carrying its own SQLSTATE, DETAIL and
// HINT (RAISE NOTICE ... USING), like AddNotice.
func (c *Context) AddNoticeFields(code, msg, detail, hint string) {
	if code == "" {
		code = "00000"
	}
	switch {
	case c.SendNotice != nil:
		c.SendNotice("NOTICE", code, msg, detail, hint, c.noticeContext(""))
	case code == "00000" && detail == "" && hint == "":
		c.AddNotice(msg)
	default:
		c.AddNoticeWithDetail(msg, detail)
	}
}

// TakeNotices returns and clears the accumulated notices.
func (c *Context) TakeNotices() []string {
	n := c.Notices
	c.Notices = nil
	return n
}

// NoticeWithDetail is a NOTICE that carries a multi-line DETAIL field.
// Used for DROP CASCADE output where the detail lists all cascaded objects.
type NoticeWithDetail struct {
	Message string
	Detail  string // newline-separated lines; each becomes one psql output line
}

// AddNoticeWithDetail appends a NOTICE with a DETAIL field to the queue.
// The detail lines are formatted by the wire layer so psql emits the first
// line with "DETAIL:" prefix and the rest as plain continuation lines.
func (c *Context) AddNoticeWithDetail(msg, detail string) {
	c.NoticesWithDetail = append(c.NoticesWithDetail, NoticeWithDetail{Message: msg, Detail: detail})
}

// TakeNoticesWithDetail returns and clears the detail-carrying notice queue.
func (c *Context) TakeNoticesWithDetail() []NoticeWithDetail {
	n := c.NoticesWithDetail
	c.NoticesWithDetail = nil
	return n
}

// AddWarning appends a WARNING-severity message to the context's warning queue.
// M0097-0021.
func (c *Context) AddWarning(msg string) {
	c.Warnings = append(c.Warnings, msg)
}

// WarningWithHint is one WARNING with its own SQLSTATE, HINT and
// (optional) DETAIL.
type WarningWithHint struct {
	Code    string
	Message string
	Hint    string
	Detail  string
}

// AddWarningWithHint queues a WARNING carrying SQLSTATE code and a HINT.
func (c *Context) AddWarningWithHint(code, msg, hint string) {
	c.WarningsWithHint = append(c.WarningsWithHint, WarningWithHint{Code: code, Message: msg, Hint: hint})
}

// AddWarningWithHintInline is AddWarningWithHint sent at once when possible,
// for a WARNING an inline NOTICE of the same statement must follow, as in
// REINDEX TABLE CONCURRENTLY's skipped-invalid-index WARNING before its
// no-indexes NOTICE. M0148-0001c3a8a.
func (c *Context) AddWarningWithHintInline(code, msg, hint string) {
	c.AddWarningFields(code, msg, "", hint, "")
}

// AddWarningFields delivers a WARNING with all its fields, at once when
// possible; where is its CONTEXT, which the queue does not keep.
func (c *Context) AddWarningFields(code, msg, detail, hint, where string) {
	if c.SendNotice != nil {
		c.SendNotice("WARNING", code, msg, detail, hint, c.noticeContext(where))
		return
	}
	c.WarningsWithHint = append(c.WarningsWithHint, WarningWithHint{Code: code, Message: msg, Hint: hint, Detail: detail})
}

// TakeWarningsWithHint returns and clears the hint-carrying warnings.
func (c *Context) TakeWarningsWithHint() []WarningWithHint {
	w := c.WarningsWithHint
	c.WarningsWithHint = nil
	return w
}

// TakeWarnings returns and clears the accumulated warnings.
// M0097-0021.
func (c *Context) TakeWarnings() []string {
	w := c.Warnings
	c.Warnings = nil
	return w
}

// acquireRelLock funnels every operator's relation-level lock
// acquisition through one place so the SQLSTATE 40P01 mapping for
// `lockmgr.ErrDeadlockDetected` and the 57014 mapping for context
// cancellation are consistent. nil-LockMgr is a no-op: tests and
// the legacy COPY-only server path don't have a lock manager
// configured and must keep working.
//
// Locks taken here are transaction-scoped — released at the
// dispatch.go commit/rollback call to LockMgr.ReleaseAll —
// so they survive across statements within a multi-statement
// txn, which is required for any real SQL deadlock to form.
func (c *Context) acquireRelLock(rel storage.RelFileNode, mode lmgr.Mode) error {
	if c.LockMgr == nil {
		return nil
	}
	// Record wait event for lock waits using the atomic hot path (M0107-0005).
	if c.Activity != nil {
		c.Activity.WaitEventStart(c.ProcNum, activity.WaitTypeLock, activity.WaitRelationLock)
	}
	lockCtx := context.Background()
	if c.Ctx != nil {
		lockCtx = c.Ctx
	}
	tag := c.relLockTag(rel)
	err := c.LockMgr.Acquire(lockCtx, c.BackendID, tag, mode)
	if c.Activity != nil {
		c.Activity.WaitEventEnd(c.ProcNum)
	}
	if err == nil {
		return nil
	}
	if err == lmgr.ErrDeadlockDetected {
		return &ExecError{Code: "40P01", Message: "deadlock detected"}
	}
	if ee := lockWaitCancelError(err); ee != nil {
		return ee
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// acquireTupleLock acquires a tuple-level lock on the given
// (rel, ItemPointer) tag (M0021 tuple-level locking step 2b).
// Used by SELECT FOR UPDATE to record per-row holders, and by
// UPDATE / DELETE to block on a foreign lock holder. Lock-tag
// granularity reuses lockmgr.LockTag with Block/Offset set —
// the (DB, Rel) relation tag and the (DB, Rel, Block, Offset)
// tuple tag are independent map keys, so relation-level
// locking and tuple-level locking don't accidentally block
// each other. Same SQLSTATE mappings as acquireRelLock.
//
// The lock lasts until the statement ends or goes on to another row
// (releaseTupleLock).
func (c *Context) acquireTupleLock(rel storage.RelFileNode, ptr storage.ItemPointer, mode lmgr.Mode) error {
	lm, backend, timeout := c.tupleLockManager()
	if lm == nil {
		return nil
	}
	lockCtx := context.Background()
	if c.Ctx != nil {
		lockCtx = c.Ctx
	}
	tag := c.tupleLockTag(rel, ptr)
	// LockTuple's ProcSleep shows as Lock:tuple in pg_stat_activity; report
	// it only for an actual wait, so an uncontended row lock (the common case
	// on this hot path) touches no wait-event state. TryAcquire keeps
	// Acquire's FIFO rule, so trying first changes no grant order
	// (M-NIGHTLY AI-20261020-013101-002, tuplelock-upgrade-no-deadlock).
	if c.Tx.XID != storage.InvalidTransactionID {
		tupleLockXIDs.Store(backend, c.Tx.XID)
	}
	held := heldTupleLock{tag: tag, mode: mode, ptr: ptr, rel: rel}
	if lm.TryAcquire(backend, tag, mode) == nil {
		c.heldTupleLocks = append(c.heldTupleLocks, held)
		return nil
	}
	// Who has the lock may wait for a transaction that waits for this one. The
	// lock manager sees no transactions.
	if xid := c.Tx.XID; xid != storage.InvalidTransactionID {
		blockers := func() (out []storage.TransactionID) {
			for _, b := range lm.Blockers(backend, tag, mode) {
				if v, ok := tupleLockXIDs.Load(b); ok {
					out = append(out, v.(storage.TransactionID))
				}
			}
			return out
		}
		defer c.noteLockWaiter(xid)()
		if registerTupleLockWait(xid, blockers) {
			return errDeadlock()
		}
		defer deregisterTupleLockWait(xid)
	}
	if c.Activity != nil {
		c.Activity.WaitEventStart(c.ProcNum, activity.WaitTypeLock, activity.WaitTupleLock)
	}
	err := lm.AcquireWithTimeout(lockCtx, backend, tag, mode, timeout)
	if c.Activity != nil {
		c.Activity.WaitEventEnd(c.ProcNum)
	}
	if err == nil {
		c.heldTupleLocks = append(c.heldTupleLocks, held)
		return nil
	}
	if err == lmgr.ErrDeadlockDetected {
		return errDeadlock()
	}
	if ee := lockWaitCancelError(err); ee != nil {
		return ee
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// heldTupleLock is a tuple lock that acquireTupleLock got.
type heldTupleLock struct {
	tag  lmgr.LockTag
	mode lmgr.Mode
	rel  storage.RelFileNode
	ptr  storage.ItemPointer
}

// tupleLockXIDs has the transaction of each backend that took a tuple lock.
var tupleLockXIDs sync.Map

// releaseTupleLock gives the tuple locks back, except that of the row at ptr
// (UnlockTupleTuplock). The statement has got the other rows, or has given them
// up; if it kept their locks, those behind it would wait for its other rows too.
func (c *Context) releaseTupleLock(rel storage.RelFileNode, ptr storage.ItemPointer) {
	if len(c.heldTupleLocks) == 0 {
		return
	}
	lm, backend, _ := c.tupleLockManager()
	var kept []heldTupleLock // new, since copies of the context share the old one
	for _, h := range c.heldTupleLocks {
		if h.rel == rel && h.ptr == ptr {
			kept = append(kept, h)
		} else {
			lm.Release(backend, h.tag, h.mode)
		}
	}
	c.heldTupleLocks = kept
}

// tupleLockManager selects the lock manager and backend identity that
// tuple-level (row) locks acquire on, plus whether tuple locking is active
// at all (returns a nil manager when it should be a no-op).
//
//   - In tests, Context.LockMgr is a real per-context manager; use it under
//     the per-statement BackendID exactly as before.
//   - In the production server Context.LockMgr is nil by design (relation
//     locking stays off the hot path — see the tableLockMgr comment). Route
//     *tuple* locks to the always-on tableLockMgr under the per-statement
//     BackendID so concurrent FOR UPDATE / FOR SHARE waiters on the same row
//     acquire in FIFO arrival order (design 0021-0012). dispatch.go's
//     per-statement ReleaseTupleLocks(backendID) drops them at Query-message
//     end; the "wait until the holder's (sub)txn ends" half is still enforced
//     by the persisted xmax via mvcc.WaitForXID, not this lock. A zero
//     BackendID (e.g. the extended-protocol path, which never sets it) keeps
//     tuple locking a no-op there, preserving the pre-existing
//     xmax/WaitForXID-only behaviour with no lock leak.
func (c *Context) tupleLockManager() (*lmgr.LockManager, lmgr.BackendID, time.Duration) {
	if c.LockMgr != nil {
		// Preserve the historical test-path timeout: the manager's own
		// configured deadlock_timeout (lockmgr.useConfiguredTimeout sentinel).
		return c.LockMgr, c.BackendID, lmgr.UseConfiguredTimeout
	}
	if c.BackendID == 0 {
		return nil, 0, 0
	}
	return tableLockMgr, c.BackendID, c.deadlockTimeout()
}

// tupleLockTag synthesises a tuple-level LockTag from a
// (rel, ItemPointer). The encoding (block in Block, line slot in
// Offset) is private to the executor; lockmgr only uses the tag
// as an opaque comparable key. The tuple tag and the matching
// relation tag (Block=0, Offset=0) are independent so
// AccessShareLock / RowExclusiveLock at the relation never
// blocks tuple-level acquirers.
func (c *Context) tupleLockTag(rel storage.RelFileNode, ptr storage.ItemPointer) lmgr.LockTag {
	return lmgr.LockTag{
		DB:     rel.DBOid,
		Rel:    c.relidOf(rel),
		Block:  uint32(ptr.Block) + 1, // shift so Block=0 isn't an alias for "relation tag"
		Offset: uint32(ptr.Offset) + 1,
	}
}

// tryAcquireRelLock is the NOWAIT variant of acquireRelLock —
// returns SQLSTATE 55P03 immediately when the lock isn't
// instantly grantable. Used by `SELECT … FOR UPDATE NOWAIT`.
// Mirrors upstream's "could not obtain lock on row in relation"
// diagnostic; goopg's row-locking is relation-coarse for now so
// the message says "relation" instead of "row" but the SQLSTATE
// is the canonical one tooling greps for.
func (c *Context) tryAcquireRelLock(rel storage.RelFileNode, mode lmgr.Mode) error {
	if c.LockMgr == nil {
		return nil
	}
	tag := c.relLockTag(rel)
	err := c.LockMgr.TryAcquire(c.BackendID, tag, mode)
	if err == nil {
		return nil
	}
	if err == lmgr.ErrLockNotAvailable {
		return &ExecError{Code: "55P03", Message: "could not obtain lock on relation"}
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// tableLockMgr is the dedicated, always-on heavyweight lock manager
// that backs `LOCK TABLE` (M0118-0003 lock-nowait). It is deliberately
// SEPARATE from Context.LockMgr (which is nil in the production server,
// so the relation/tuple acquireRelLock helpers are no-ops there and
// cross-statement row blocking instead rides xmax/WaitForXID). Keeping
// LOCK TABLE on its own manager confines the blast radius of real
// heavyweight locking to explicit LOCK statements: ordinary scans,
// DML and DDL never touch it, so enabling it can't introduce new
// blocking on the pgbench/TPC-H hot paths.
var tableLockMgr = lmgr.New()

// ReleaseTableLocks drops every LOCK TABLE heavyweight lock held by the
// given transaction backend identity. The wire layer calls it from
// connTxState.End() at COMMIT/ROLLBACK (and on connection teardown), so
// LOCK TABLE locks live exactly as long as the transaction that took
// them. M0118-0003 (lock-nowait).
func ReleaseTableLocks(b lmgr.BackendID) {
	if b == 0 {
		return
	}
	tableLockMgr.ReleaseAll(b)
}

// ReleaseTupleLocks drops every tuple-level (row) lock the given
// PER-STATEMENT backend identity took on the always-on tableLockMgr
// (design 0021-0012). dispatch.go calls it from the Query-message defer,
// alongside the per-statement Context.LockMgr.ReleaseAll, so a FOR UPDATE /
// FOR SHARE tuple lock lives exactly as long as the statement that took it —
// long enough to sequence concurrent waiters in FIFO arrival order, after
// which the persisted xmax takes over the "wait until the holder's txn ends"
// duty. It shares tableLockMgr with LOCK TABLE, but LOCK TABLE holds under the
// disjoint TxnLockBackendID, so releasing the statement backend id here never
// touches a LOCK TABLE holding.
func ReleaseTupleLocks(b lmgr.BackendID) {
	if b == 0 {
		return
	}
	tableLockMgr.ReleaseAll(b)
	tupleLockXIDs.Delete(b)
	statementLockPIDs.Delete(b)
}

// acquireRelLockTxn acquires a LOCK TABLE relation lock on the dedicated
// tableLockMgr under the *transaction* backend identity
// (TxnLockBackendID) rather than the per-statement BackendID, so the
// lock is held until COMMIT/ROLLBACK instead of being dropped by
// dispatch.go's per-statement ReleaseAll. A LOCK acquired in one
// statement therefore still blocks a conflicting session two statements
// later, the way upstream's transaction-scoped lockmgr does.
//
// nowait selects the non-blocking path (LOCK … NOWAIT): on contention
// it returns SQLSTATE 55P03 immediately instead of waiting. The
// lockmgr early-grant rule lets a session that already holds a
// self-compatible mode jump ahead of a conflicting parked waiter, so
// NOWAIT can still succeed when the requester already holds a stronger
// lock (the lock-nowait spec's s1b step).
//
// A zero TxnLockBackendID (statement run outside an explicit
// transaction block) makes this a no-op so autocommit LOCK keeps its
// historical display-only behaviour and never leaks a lock that nothing
// would release.
func (c *Context) acquireRelLockTxn(rel storage.RelFileNode, mode lmgr.Mode, nowait bool) error {
	if mode == lmgr.AccessExclusiveLock {
		c.logAccessExclusiveLock(rel)
	}
	if c.TxnLockBackendID == 0 {
		return nil
	}
	tag := c.relLockTag(rel)
	if c.TxnFastLocks.Acquire(c.TxnLockBackendID, tag, mode) {
		return nil
	}
	if nowait {
		err := tableLockMgr.TryAcquire(c.TxnLockBackendID, tag, mode)
		if err == nil {
			return nil
		}
		if err == lmgr.ErrLockNotAvailable {
			return &ExecError{Code: "55P03", Message: "could not obtain lock on relation"}
		}
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if c.Activity != nil {
		c.Activity.WaitEventStart(c.ProcNum, activity.WaitTypeLock, activity.WaitRelationLock)
	}
	lockCtx := context.Background()
	if c.Ctx != nil {
		lockCtx = c.Ctx
	}
	err := c.waitRelLock(lockCtx, c.TxnLockBackendID, tag, mode)
	if c.Activity != nil {
		c.Activity.WaitEventEnd(c.ProcNum)
	}
	if err == nil {
		return nil
	}
	if err == lmgr.ErrDeadlockDetected {
		return &ExecError{Code: "40P01", Message: "deadlock detected"}
	}
	if ee := lockWaitCancelError(err); ee != nil {
		return ee
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// firstNormalObjectOID is the first OID assigned to user-created objects
// (mirrors upstream FirstNormalObjectId). Relations below it are system
// catalogs, which goopg serves from virtual/in-memory builders and never
// AccessExclusive-locks, so scan-read locking skips them.
const firstNormalObjectOID = 16384

// acquireScanReadLockTxn takes a transaction-scoped ACCESS SHARE heavyweight
// lock on the relation a scan is about to read, so a concurrent LOCK TABLE (or
// any other AccessExclusive acquirer) in another session blocks until this
// transaction ends — matching PostgreSQL, where every relation a query reads is
// locked in ACCESS SHARE mode for the lifetime of the transaction.
//
// It is deliberately confined to keep the heavyweight manager off the hot path:
//   - inside an explicit transaction block (TxnLockBackendID != 0) the ACCESS
//     SHARE lock is held to end-of-transaction (acquireRelLockTxn);
//   - in autocommit it is acquired and immediately released (transient), so a
//     single-statement read still blocks while a conflicting ACCESS EXCLUSIVE
//     (TRUNCATE / DDL / LOCK TABLE) is held by another backend, then proceeds
//     once the holder commits — but holds nothing itself (acquireRelLockMaybeTransient);
//   - system catalogs (OID < firstNormalObjectOID) are skipped.
//
// ACCESS SHARE is self-compatible and conflicts only with ACCESS EXCLUSIVE, so
// in the common case (no concurrent LOCK TABLE / DDL) the acquire is granted
// instantly, and lockmgr is idempotent so re-scanning the same relation within a
// transaction is a cheap mask check. When it does wait, the lock_timeout /
// statement_timeout budget carried on the statement context governs the wait
// exactly like LOCK TABLE does. This is the table-level half of the timeouts
// isolation spec (M0118-0009) and the scan-side of inherit-temp's
// TRUNCATE-blocks-parent-scan permutations (design 0118-0037).
func (c *Context) acquireScanReadLockTxn(rel storage.RelFileNode) error {
	if rel.RelOid < firstNormalObjectOID {
		return nil
	}
	return c.acquireRelLockMaybeTransient(rel, lmgr.AccessShareLock)
}

// acquireScanIndexReadLocksTxn takes a transaction-scoped ACCESS SHARE lock on
// every index of tbl, mirroring PostgreSQL where the planner opens — and, for a
// read, locks in AccessShare — ALL of a scanned relation's indexes regardless of
// which scan method is finally chosen (get_relation_info → index_open with
// AccessShareLock). A bare SELECT against a leaf partition therefore holds
// AccessShare on the partition's own indexes too, so a concurrent DROP INDEX
// (which AccessExclusive-locks the index relation tree, design 0118-0071) blocks
// behind the still-open reader. This is the index-side companion to the
// table-level acquireScanReadLockTxn and shares its confinement exactly: held to
// end-of-transaction inside an explicit transaction block, acquired+released
// transiently in autocommit, and system catalogs skipped (both via the
// acquireScanReadLockTxn hook). AccessShare is self-compatible and conflicts
// only with AccessExclusive, so concurrent reads never block on each other.
// M0118-0008 (partition-drop-index-locking, blocker 2).
func (c *Context) acquireScanIndexReadLocksTxn(tbl *catalog.Table) error {
	if tbl == nil || c.Catalog == nil {
		return nil
	}
	for _, idx := range c.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(c.CurrentDatabaseOid)) {
		if idx == nil {
			continue
		}
		if err := c.acquireScanReadLockTxn(c.Catalog.IndexRelFileNode(idx)); err != nil {
			return err
		}
	}
	return nil
}

// acquireWriteLockTxn takes a transaction-scoped ROW EXCLUSIVE heavyweight lock
// on a relation a DML write (INSERT/UPDATE/DELETE) is about to modify, so a
// concurrent CREATE TRIGGER / CREATE INDEX / ALTER TABLE (any acquirer of
// ShareLock / ShareRowExclusiveLock / ExclusiveLock / AccessExclusiveLock) in
// another session blocks until this transaction ends — matching PostgreSQL,
// where the target of a write is locked in ROW EXCLUSIVE mode for the lifetime
// of the transaction.
//
// Same confinement as acquireScanReadLockTxn (the read-side sibling): a no-op
// outside an explicit transaction block and for system catalogs. ROW EXCLUSIVE
// is self-compatible and compatible with ACCESS SHARE / ROW SHARE / ROW
// EXCLUSIVE, so concurrent DML on the same relation never blocks at the table
// level (it only conflicts with DDL-grade lock modes), keeping the common path
// — including pgbench's UPDATE-heavy TPC-B — free of new cross-session blocking.
// This is the write half of the table-level DDL/DML conflict machinery used by
// the create-trigger isolation spec. M0118-0008.
func (c *Context) acquireWriteLockTxn(rel storage.RelFileNode) error {
	// Symmetric with the read-side acquireScanReadLockTxn: held to
	// end-of-transaction inside an explicit block, and acquired+released
	// transiently in autocommit so the acquisition still WAITS behind a
	// conflicting holder (e.g. an AccessExclusiveLock from DETACH … FINALIZE on
	// the partition). RowExclusive is self-compatible and compatible with
	// AccessShare/RowShare/RowExclusive, so concurrent DML/reads never block at
	// the table level — only a DDL-grade lock (Share/ShareRowExclusive/
	// Exclusive/AccessExclusive) does, matching PostgreSQL. M0118-0008
	// (detach-partition-concurrently-3, autocommit INSERT behind FINALIZE).
	if err := c.acquireRelLockMaybeTransient(rel, lmgr.RowExclusiveLock); err != nil {
		return err
	}
	// A write to a toast-bearing table also locks that table's TOAST relation
	// (PG opens the toast rel with RowExclusiveLock when it stores a toasted
	// value). goopg stores toast inline, but the lock is observable: REINDEX …
	// CONCURRENTLY pg_toast.<name> waits for toast-relation lockers, so a
	// concurrent DML write must register one — whereas a bare LOCK TABLE on the
	// parent must not (it never touches the toast rel). M0118-0008
	// (reindex-concurrently-toast, design 0118-0088).
	if im, ok := underlyingInMemory(c.Catalog); ok {
		if toastRel, has := im.ToastRelFileNode(rel); has {
			if err := c.acquireRelLockMaybeTransient(toastRel, lmgr.RowExclusiveLock); err != nil {
				return err
			}
		}
	}
	return nil
}

// acquireDDLLockTxn takes the lock of a DDL statement on a relation to the end
// of the transaction, outside a transaction block too: goopg changes the
// catalog in place, so a table dropped or indexed under an open writer loses
// the writer's rows. System catalogs are not locked.
func (c *Context) acquireDDLLockTxn(rel storage.RelFileNode, mode lmgr.Mode) error {
	if mode == lmgr.AccessExclusiveLock {
		c.logAccessExclusiveLock(rel)
	}
	if rel.RelOid < firstNormalObjectOID {
		return nil
	}
	return c.acquireRelLockHeld(rel, mode)
}

// acquireSequenceLockTxn takes the heavyweight ROW EXCLUSIVE lock that nextval()
// holds on a sequence relation, mirroring PostgreSQL's lock_and_open_sequence
// (sequence.c, RowExclusiveLock). It conflicts with the AccessExclusiveLock that
// ALTER SEQUENCE takes (acquireDDLLockTxn), so:
//
//   - inside an explicit transaction the lock is held until COMMIT/ROLLBACK
//     under the transaction backend identity (TxnLockBackendID), so a later
//     ALTER SEQUENCE in another session waits for this transaction to end; and
//   - in autocommit the same lock is taken transiently under the per-statement
//     backend identity and released as soon as it is granted — the WAIT still
//     happens during acquisition (so an autocommit nextval blocks while another
//     session holds a conflicting ALTER SEQUENCE lock from its open
//     transaction), matching PostgreSQL's single-statement implicit transaction.
//
// RowExclusiveLock is self-compatible, so concurrent nextval()s (including
// SERIAL/IDENTITY inserts) never block each other at the table level. System
// catalogs (OID < firstNormalObjectOID) are skipped. M0118-0008 (sequence-ddl).
func (c *Context) acquireSequenceLockTxn(rel storage.RelFileNode) error {
	return c.acquireRelLockMaybeTransient(rel, lmgr.RowExclusiveLock)
}

// acquireRelLockMaybeTransient acquires the heavyweight lock `mode` on rel.
// Inside an explicit transaction (TxnLockBackendID != 0) the lock is held to
// end-of-transaction (via acquireRelLockTxn); in autocommit it is acquired
// transiently under the per-statement BackendID and released the instant it is
// granted, so the WAIT on a conflicting holder still happens during acquisition
// but no lock lingers past the statement — matching PostgreSQL's single-
// statement implicit transaction. The per-statement BackendID is globally
// unique (minted from the same counter as LockBackendID) and never touches
// tableLockMgr elsewhere, so the targeted Release drops exactly this lock with
// no risk to other backends. System catalogs (OID < firstNormalObjectOID) are
// skipped. Used by nextval() (RowExclusiveLock, sequence-ddl) and by REINDEX
// SCHEMA (ShareLock per relation, reindex-schema). M0118-0008.
func (c *Context) acquireRelLockMaybeTransient(rel storage.RelFileNode, mode lmgr.Mode) error {
	if rel.RelOid < firstNormalObjectOID {
		return nil
	}
	if mode == lmgr.AccessExclusiveLock {
		c.logAccessExclusiveLock(rel)
	}
	if c.TxnLockBackendID != 0 {
		// Explicit transaction: held until end-of-transaction.
		return c.acquireRelLockTxn(rel, mode, false)
	}
	if c.BackendID == 0 {
		return nil
	}
	tag := c.relLockTag(rel)
	// perf-optimize-take3 candidate A. This whole function is
	// acquire-then-immediately-release, so its only observable contract is
	// "block if something conflicting is held right now". When no strong lock
	// exists on the tag, a weak request provably cannot conflict, and upstream
	// would not have touched the shared lock table at all
	// (EligibleForRelationFastPath / FastPathGrantRelationLock,
	// postgres/src/backend/storage/lmgr/lock.c:267,2750). Taking the global
	// LockManager mutex twice — insert then delete — to record a lock that is
	// dropped microseconds later was 90.8% of read-path mutex delay at c=50.
	//
	// Note this also removes the Lock:relation wait-event window, which was
	// being reported around every acquire whether or not it blocked; upstream
	// reports no wait for an uncontended fast-path grant either.
	//
	// With slots to keep it in, the lock is held to the end of the statement
	// instead (fastpath_held.go): what the statement scans or writes must not
	// lose its file to a concurrent TRUNCATE or ALTER TABLE.
	hold := c.FastLocks != nil && lmgr.EligibleForFastPath(mode)
	if hold {
		if c.FastLocks.Acquire(c.BackendID, tag, mode) {
			return nil
		}
	} else if tableLockMgr.NoConflictFastPath(tag, mode) {
		return nil
	}
	return c.acquireStatementRelLock(tag, mode, hold)
}

// acquireStatementRelLock takes a lock in the lock table under the statement's
// BackendID, and releases it at once unless hold.
func (c *Context) acquireStatementRelLock(tag lmgr.LockTag, mode lmgr.Mode, hold bool) error {
	if c.Activity != nil {
		c.Activity.WaitEventStart(c.ProcNum, activity.WaitTypeLock, activity.WaitRelationLock)
	}
	lockCtx := context.Background()
	if c.Ctx != nil {
		lockCtx = c.Ctx
	}
	if pid := c.backendPID(); pid != "" {
		statementLockPIDs.Store(c.BackendID, pid)
	}
	err := c.waitRelLock(lockCtx, c.BackendID, tag, mode)
	if c.Activity != nil {
		c.Activity.WaitEventEnd(c.ProcNum)
	}
	if err == nil {
		if !hold {
			tableLockMgr.Release(c.BackendID, tag, mode)
		}
		return nil
	}
	if err == lmgr.ErrDeadlockDetected {
		return &ExecError{Code: "40P01", Message: "deadlock detected"}
	}
	if ee := lockWaitCancelError(err); ee != nil {
		return ee
	}
	return &ExecError{Code: "XX000", Message: err.Error()}
}

// lockRelationExclusive takes AccessExclusiveLock on rel until the end of the
// transaction, outside a transaction block too: a statement that gives a
// relation a new file keeps readers out until its commit or rollback has
// settled which file is the relation's.
func (c *Context) lockRelationExclusive(rel storage.RelFileNode) error {
	if rel.RelOid < firstNormalObjectOID {
		return nil
	}
	c.logAccessExclusiveLock(rel)
	return c.acquireRelLockHeld(rel, lmgr.AccessExclusiveLock)
}

// acquireRelLockHeld takes a lock to the end of the transaction, outside a
// transaction block too, where the end of the statement releases it.
func (c *Context) acquireRelLockHeld(rel storage.RelFileNode, mode lmgr.Mode) error {
	if c.TxnLockBackendID != 0 {
		return c.acquireRelLockTxn(rel, mode, false)
	}
	if c.BackendID == 0 {
		return nil
	}
	return c.acquireStatementRelLock(c.relLockTag(rel), mode, c.FastLocks != nil)
}

// releaseStatementRelLock gives a lock of acquireRelLockHeld back before the
// end of a statement that runs outside a transaction block.
func (c *Context) releaseStatementRelLock(rel storage.RelFileNode, mode lmgr.Mode) {
	if c.TxnLockBackendID == 0 && c.BackendID != 0 && c.FastLocks != nil {
		tableLockMgr.Release(c.BackendID, c.relLockTag(rel), mode)
	}
}

// relidOf is the OID of the relation whose file is rel. Everything that
// outlives a change of the file — locks, predicate locks, caches — is keyed by
// it.
func (c *Context) relidOf(rel storage.RelFileNode) uint32 {
	if im, ok := underlyingInMemory(c.Catalog); ok {
		return im.RelidByRelfilenumber(rel)
	}
	return rel.RelOid
}

// relLockTag is SET_LOCKTAG_RELATION for the relation whose file is rel.
func (c *Context) relLockTag(rel storage.RelFileNode) lmgr.LockTag {
	return lmgr.LockTag{DB: rel.DBOid, Rel: c.relidOf(rel)}
}

// ExclusiveLockEpoch moves whenever an AccessExclusiveLock on a relation is
// granted or released; see lmgr.LockManager.ExclusiveEpoch.
func ExclusiveLockEpoch() uint64 { return tableLockMgr.ExclusiveEpoch() }

// PlansOutdated moves ExclusiveLockEpoch (catalog.InMemory.SetPlansOutdated).
func PlansOutdated() { tableLockMgr.CatalogChanged() }

// NewFastPathLocks returns the fast-path lock slots for one connection.
func NewFastPathLocks() *lmgr.FastPathLocks { return tableLockMgr.NewFastPathLocks() }

// tryAcquireMaintenanceLock is the conditional (non-blocking) lock acquire that
// backs VACUUM/ANALYZE (SKIP_LOCKED): it mirrors PostgreSQL's
// ConditionalLockRelationOid, returning true when `mode` is free to take on rel
// and false the instant a conflicting lock is held by any other backend (the
// caller then skips the relation rather than waiting). The lock is released
// immediately on success — goopg's VACUUM/ANALYZE is a self-contained statement
// that needs the lock only to detect contention, not to hold off concurrent
// access for its duration. System catalogs (OID < firstNormalObjectOID) are
// never contended this way, so they always report available.
//
// The acquire runs under whichever backend identity is active — the transaction
// backend inside an explicit block, else the per-statement backend — both of
// which are minted from the same counter and unique, so the targeted Release
// drops exactly this probe. A zero backend (no identity at all) reports
// available. M0118-0008 (vacuum-skip-locked).
func (c *Context) tryAcquireMaintenanceLock(rel storage.RelFileNode, mode lmgr.Mode) bool {
	if rel.RelOid < firstNormalObjectOID {
		return true
	}
	backend := c.BackendID
	if c.TxnLockBackendID != 0 {
		backend = c.TxnLockBackendID
	}
	if backend == 0 {
		return true
	}
	tag := c.relLockTag(rel)
	if err := tableLockMgr.TryAcquire(backend, tag, mode); err != nil {
		return false
	}
	tableLockMgr.Release(backend, tag, mode)
	return true
}

// waitForRelationLockers blocks until no OTHER backend holds a transaction-
// scoped table lock on rel, mirroring PostgreSQL's WaitForLockers, which
// REINDEX … CONCURRENTLY and CREATE INDEX CONCURRENTLY invoke at each phase
// boundary. Unlike a lock acquisition it takes NO conflicting lock of its own,
// so concurrent DML (ROW EXCLUSIVE) and reads (ACCESS SHARE) proceed unimpeded
// while it waits — that is the CONCURRENTLY contract (a ShareUpdateExclusive
// holder must not block ordinary readers/writers). It returns once every other
// transaction that held the relation locked during the wait has committed or
// rolled back (its locks dropped by ReleaseTableLocks at end-of-transaction).
//
// Because the heavyweight table locks it observes are only registered inside an
// explicit transaction (acquireScanReadLockTxn / acquireWriteLockTxn under
// TxnLockBackendID), a bare BEGIN with no table access registers nothing, so a
// CONCURRENTLY operation started before any concurrent session has touched the
// relation returns immediately — matching PostgreSQL, where REINDEX CONCURRENTLY
// only waits for transactions that actually hold a lock on the table.
//
// System catalogs (OID < firstNormalObjectOID) are skipped, and a context
// cancellation/timeout (statement_timeout / client cancel) aborts the wait with
// the matching SQLSTATE-57014 error exactly like the lock-wait helpers.
// M0118-0008 (reindex-concurrently isolation spec).
func (c *Context) waitForRelationLockers(rel storage.RelFileNode) error {
	if rel.RelOid < firstNormalObjectOID {
		return nil
	}
	tag := c.relLockTag(rel)
	lockCtx := context.Background()
	if c.Ctx != nil {
		lockCtx = c.Ctx
	}
	const pollInterval = 10 * time.Millisecond
	waiting := false
	for {
		hasOther := false
		for b := range tableLockMgr.Holders(tag) {
			if b == c.TxnLockBackendID || b == c.BackendID {
				continue
			}
			hasOther = true
			break
		}
		if !hasOther {
			if waiting && c.Activity != nil {
				c.Activity.WaitEventEnd(c.ProcNum)
			}
			return nil
		}
		if !waiting {
			waiting = true
			if c.Activity != nil {
				c.Activity.WaitEventStart(c.ProcNum, activity.WaitTypeLock, activity.WaitRelationLock)
			}
		}
		select {
		case <-lockCtx.Done():
			if c.Activity != nil {
				c.Activity.WaitEventEnd(c.ProcNum)
			}
			return statementCanceled(lockCtx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// lockWaitCancelError maps the cancellation/timeout error returned by a
// lock-wait primitive (lockmgr.Acquire* or mvcc.WaitForXID) to the matching
// ExecError, or nil when err is not a recognised cancellation.
// The three message variants mirror PostgreSQL exactly:
//   - lock_timeout      → 55P03 "canceling statement due to lock timeout"
//   - statement_timeout → 57014 "canceling statement due to statement timeout"
//   - client cancel     → 57014 "canceling statement due to user request"
//
// statement_timeout is the only source of a context *deadline* in goopg, so
// context.DeadlineExceeded is reported as a statement timeout; a plain
// context.Canceled is a CancelRequest / connection teardown. M0118-0009.
func lockWaitCancelError(err error) *ExecError {
	if ee := lockWaitTimeoutError(err); ee != nil {
		return ee
	}
	if errors.Is(err, context.Canceled) {
		return &ExecError{Code: "57014", Message: "canceling statement due to user request"}
	}
	return nil
}

// StatementCanceled is statementCanceled for modules that wait themselves.
func StatementCanceled(err error) error { return statementCanceled(err) }

// statementCanceled is the error of a statement whose context has ended with
// err, as ProcessInterrupts words it.
func statementCanceled(err error) *ExecError {
	if ee := lockWaitTimeoutError(err); ee != nil {
		return ee
	}
	return &ExecError{Code: "57014", Message: "canceling statement due to user request"}
}

// NoteStatementFailed is called before the plan of a failed statement is closed.
func (c *Context) NoteStatementFailed() {
	if c != nil && c.afterTrigQuery != nil {
		c.afterTrigQuery.failed = true
	}
}

// StatementFailed says to an operator that is being closed that the transaction
// or subtransaction aborts next. PostgreSQL does not shut the plan down then, so
// work that the abort makes unnecessary is to be left out.
func (c *Context) StatementFailed() bool {
	return c.afterTrigQuery != nil && c.afterTrigQuery.failed
}

// checkInterrupts is CHECK_FOR_INTERRUPTS.
func checkInterrupts(ctx *Context) error {
	if ctx != nil && ctx.Ctx != nil {
		if err := ctx.Ctx.Err(); err != nil {
			return statementCanceled(err)
		}
	}
	return nil
}

// lockWaitTimeoutError is the subset of lockWaitCancelError that recognises
// only the two *timeout* causes — lock_timeout and statement_timeout — and
// returns nil for a plain client cancellation. A wait must not end on it alone:
// after a cancel the lock is not held either. M0118-0009.
func lockWaitTimeoutError(err error) *ExecError {
	switch {
	case errors.Is(err, lockwait.ErrLockTimeout):
		return &ExecError{Code: "55P03", Message: "canceling statement due to lock timeout"}
	case errors.Is(err, context.DeadlineExceeded):
		return &ExecError{Code: "57014", Message: "canceling statement due to statement timeout"}
	default:
		return nil
	}
}

// deadlockTimeout returns the session-effective `deadlock_timeout` GUC as
// a duration, governing how long a LOCK TABLE wait parks before the
// deadlock detector runs. Falls back to lockmgr.DefaultDeadlockTimeout
// when the GUC is unset or unparseable. The effective GUC value is a bare
// integer in milliseconds (UnitMs canonicalises away the unit suffix).
// M0118-0004.
func (c *Context) deadlockTimeout() time.Duration {
	if c.GetSetting == nil {
		return lmgr.DefaultDeadlockTimeout
	}
	v, ok := c.GetSetting("deadlock_timeout")
	if !ok {
		return lmgr.DefaultDeadlockTimeout
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || ms <= 0 {
		return lmgr.DefaultDeadlockTimeout
	}
	return time.Duration(ms) * time.Millisecond
}

// WalSummarizerStatus is the WAL summarizer's published state as
// pg_get_wal_summarizer_state reports it (GetWalSummarizerState,
// walsummarizer.c). Initialized is false until the summarizer has run;
// Running is false once it has exited.
type WalSummarizerStatus struct {
	Initialized   bool
	Running       bool
	TLI           uint32
	SummarizedLSN uint64
	PendingLSN    uint64
	PID           int
	// WALReads / WALReadBytes are the WAL pages the summarizer has read,
	// pg_stat_io's (walsummarizer, wal, normal) reads and read_bytes.
	WALReads     int64
	WALReadBytes int64
}

// Checkpointer is the contract the SQL `CHECKPOINT` verb uses to
// drive a synchronous checkpoint. The wire layer fills it from
// server.Config; production servers use a *wal.Checkpointer.
type Checkpointer interface {
	CheckpointNow() error
	CheckpointRedoLSN() uint64
	// LastCheckpointRecordLSN returns the start LSN (1-based) of the most
	// recent checkpoint RECORD — distinct from the redo point since
	// A9-checkpoint-opcode (an ONLINE checkpoint's record is preceded by
	// XLOG_RUNNING_XACTS). BASE_BACKUP stamps it into backup_label's
	// CHECKPOINT LOCATION and pg_control's CheckPoint. 0 when no
	// checkpoint has completed yet.
	LastCheckpointRecordLSN() uint64
}

// NewContext builds a Context with sensible defaults: a fresh
// timestamp and no bind parameters. Tests use this directly.
//
// M0129-S8.3: CmdID defaults to InvalidCommandId so callers that bypass
// the dispatch-layer per-statement CommandCounterIncrement (raw
// Build+Open+Next in tests, internal utility contexts) get pass-through
// cmin/cmax visibility — cmin >= InvalidCommandId is never true for any
// real command id. Callers that DO manage the command counter (dispatch,
// advanceStmtCounter in test helpers) override CmdID on the first
// GetCurrentCommandId(true) call.
func NewContext() *Context {
	// M0127-P3.3: every context that can run a query owns a spill-file
	// registry from birth. Allocating here rather than lazily is what makes
	// it safe to share with parallel workers — a lazily-installed registry
	// would be a write to a field those workers read concurrently.
	now := time.Now()
	c := &Context{Now: now, StatementNow: now, tempFiles: newTempFileRegistry(), CmdID: storage.InvalidCommandId}
	c.comboCIDs = &c.comboCIDStore
	// Child contexts are copies; the pointer makes the counter one for the
	// statement and the functions it calls, as currentCommandId is.
	c.cmdCounterExt = &c.cmdCounter
	return c
}

// MaterializeWriterXID ensures the context's transaction has a real
// XID assigned. M0093 (PG-parity lazy XID allocation): the manager
// no longer allocates an XID at Begin time; the first write site
// must materialise one. Subsequent calls within the same transaction
// short-circuit because c.Tx.XID is already non-zero.
//
// CRITICAL invariant — call this BEFORE any of:
//
//   - heapTupleUpdateStatus (M0090 concurrent-xmax race check). Calling
//     after the check would silently feed it XID=0, producing false
//     negatives that let orphan visible tuples slip through.
//   - storage.NewHeapTuple(ctx.Tx.XID, ...) — would stamp xmin = 0
//     (InvalidTransactionID), making the row invisible to every
//     reader (treated as "no creator").
//   - storage.PageSetHeapTupleXmax(p, slot, ctx.Tx.XID) — would
//     stamp xmax = 0, leaving the old version visible forever.
//   - storage.PageSetHeapTupleLockOnly(p, slot, ctx.Tx.XID, ...)
//
// Read-only paths (scans, snapshot construction, HOT-chain self-
// visibility) tolerate XID=0 — they consult the snapshot's
// InProgress list and never match `h.Xmin == 0`.
//
// When a *BasicSession is wired and we're at the top level (no
// open savepoint), the session's cached tx.XID is updated too so
// later savepoint AllocateSubXid calls see the real parent XID.
func (c *Context) MaterializeWriterXID() error {
	sess, _ := c.Session.(*BasicSession)
	needSub := sess != nil && sess.subXidPending
	if c.Tx.XID != storage.InvalidTransactionID && !needSub {
		// Already materialized (or pre-stamped, e.g. the frozen-xid compat
		// paths) — no manager needed. B1.1 moved this check ahead of the
		// TxnMgr guard so pre-stamped contexts work without one.
		return nil
	}
	if c.TxnMgr == nil {
		return &ExecError{Code: "XX000", Message: "executor: no TxnMgr in context"}
	}
	// GetNewTransactionId (access/transam/varsup.c): a standby never
	// assigns an xid — every write path is refused before reaching here, and
	// this is the backstop. M0149-0009a.
	if c.IsStandby {
		return &ExecError{Code: "XX000", Message: "cannot assign TransactionIds during recovery"}
	}
	xid, err := c.TxnMgr.AssignXID(c.Tx)
	if err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	c.Tx.XID = xid
	if sess != nil {
		sess.OnTopLevelXIDAssigned(xid)
	}
	if needSub {
		if err := sess.assignSubXids(c.TxnMgr, xid); err != nil {
			return &ExecError{Code: "XX000", Message: err.Error()}
		}
	}
	return nil
}

// sessionUniqueIDer is satisfied by *config.SessionRegistry (and test doubles).
// It exposes the stable per-connection identity without the executor importing
// the config package's concrete type into this signature.
type sessionUniqueIDer interface{ UniqueID() uint64 }

// sessionTempOwner returns the owning-session token for temporary relations
// created by, or visible to, this Context. It is derived from the stable
// per-connection SessionRegistry carried in AdvisorySessionIdentity. The empty
// string means "no session identity" (internal/test contexts): such temp
// relations are owned by nobody and stay visible to all sessions, preserving
// legacy single-session behaviour. Design 0118-0036 (M0118-0008 inherit-temp).
func sessionTempOwner(ctx *Context) string {
	if ctx == nil {
		return ""
	}
	if s, ok := ctx.AdvisorySessionIdentity.(sessionUniqueIDer); ok && s != nil {
		if id := s.UniqueID(); id != 0 {
			return "s" + strconv.FormatUint(id, 10)
		}
	}
	return ""
}

// PreparedLiteralSettings are the settings and the time a prepared statement was
// parsed under.
type PreparedLiteralSettings struct {
	TimeZone  string
	DateStyle string
	// TimezoneAbbreviations is timezone_abbreviations at PREPARE (M0149-0001h1a82).
	TimezoneAbbreviations string
	IntervalStyle         string
	Now                   time.Time
}

// LogicalSlotChange is one row of pg_logical_slot_{get,peek}_binary_changes:
// the message's LSN, its transaction id (0 outside a transaction) and its
// output-plugin bytes.
type LogicalSlotChange struct {
	LSN  uint64
	XID  uint32
	Data []byte
}

// logAccessExclusiveLock is LockAcquireExtended's log_lock step
// (LogAccessExclusiveLockPrepare + LogAccessExclusiveLock, lock.c /
// standby.c): an AccessExclusiveLock on a relation, taken outside recovery at
// wal_level >= replica, assigns the transaction an xid and writes
// XLOG_STANDBY_LOCK, so a hot standby replays the lock and resolves any
// standby session holding a conflicting one (recovery/t/031's lock
// conflict). goopg's lock bookkeeping is a no-op in autocommit, so the log
// is taken at the request, not at the grant; each relation is logged once
// per statement context. System catalogs are skipped, as the lock helpers
// skip them. M0149-0031a.
func (c *Context) logAccessExclusiveLock(rel storage.RelFileNode) {
	if c == nil || c.WAL == nil || c.IsStandby || rel.RelOid < firstNormalObjectOID {
		return
	}
	if c.GetSetting != nil {
		if lvl, ok := c.GetSetting("wal_level"); ok && strings.EqualFold(lvl, "minimal") {
			return
		}
	}
	key := [2]uint32{rel.DBOid, rel.RelOid}
	if c.loggedAELocks == nil {
		c.loggedAELocks = map[[2]uint32]bool{}
	}
	if c.loggedAELocks[key] {
		return
	}
	if c.TxnMgr == nil || c.MaterializeWriterXID() != nil {
		return
	}
	xid := uint32(effectiveWriterXID(c))
	// The lock tag's database is MyDatabaseId (SET_LOCKTAG_RELATION in
	// LockRelationOid); some goopg callers (LOCK TABLE) build their lock
	// RelFileNode with the catalog's default database, so the session's
	// database is used for every non-shared relation.
	dbOid := storage.StorageDBOid(rel.DBOid)
	if rel.DBOid != 0 && c.CurrentDatabaseOid != 0 {
		dbOid = storage.StorageDBOid(c.CurrentDatabaseOid)
	}
	payload, err := xlog.EncodeStandbyLockPG(xid, []xlog.StandbyLock{{
		Xid: xid, DbOid: dbOid, RelOid: c.relidOf(rel),
	}})
	if err != nil {
		return
	}
	if _, _, err := c.WAL.Append(payload); err == nil {
		c.loggedAELocks[key] = true
		// The commit / abort record must then carry
		// XACT_XINFO_HAS_AE_LOCKS, or a standby never releases the lock.
		c.TxnMgr.MarkAccessExclusiveLocked(c.TxnMgr.TopLevelXid(storage.TransactionID(xid)))
	}
}
