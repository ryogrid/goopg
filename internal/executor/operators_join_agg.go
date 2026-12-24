package executor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor/hashsize"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// joinRowCTID carries the heap tuple identifier captured for one left-side row
// during the eager nested-loop drain. Used by lockRowsOp when the scan has
// been closed before drainAndStamp runs (M0100-0010).
type joinRowCTID struct {
	rel     storage.RelFileNode
	ptr     storage.ItemPointer
	hasCTID bool
}

// joinOp is a join operator that dispatches on plan.Algo.
//
// Every algorithm now yields on demand. Hash was first (M0036's lazy
// materialization), then M0127's P4 slice converted the rest: merge (P4.1),
// the hash outer fill (P4.2), the nested loop (P4.3) and LATERAL (P4.4). With
// the last of them the `rows []Row` / `idx int` output buffer that used to
// back Next left the struct entirely — see the four `*Stream` fields below,
// exactly one of which is non-nil between Open and Close.
type joinOp struct {
	plan   *optimizer.Join
	left   Operator
	right  Operator
	schema optimizer.Schema

	// slot is reused across emissions (review/260831 EO2-24); the returned
	// pointer is stable and its row field is overwritten each Next, exactly
	// as indexScanOp's is.
	slot MaterializedSlot

	ctx *Context

	// nlOuterBorrowed is set by markScanBorrowChain when this nested loop's
	// outer chain hands up reused rows (M0122-0012 slice 28). The streaming
	// loops then keep the current outer row by a shallow copy: they pull the
	// next outer row only after the inner side is done with this one, so its
	// values stay valid without the deep clone.
	nlOuterBorrowed bool
	// nlEmitBorrowed is set by markScanBorrowChain on the same descent: the
	// consumer above this nested loop passes each row up (or copies what it
	// keeps) before pulling the next one, so the streaming loops emit their
	// reused joined-pair buffer instead of a clone per row — PG's NestLoop
	// returns its projected result slot the same way (M0122-0012 slice 37).
	nlEmitBorrowed bool

	// M0036 lazy-output state (hash join only)
	lazyHash     map[string][]Row // build-side hash table
	// int64 fast-path (cost-model ch.14): when the build-side keys are
	// int64-representable, lazyIntHash replaces lazyHash so the probe hot
	// path (e.g. Q9's ~6M lineitem rows) hashes an int64 instead of
	// allocating a datumKey string per row — the GC-heavy cost that made
	// the binary hash cascade slow where the packed MultiHashJoin's int64
	// keys were fast (M0043-0003; the packed node went at M0127-P6.2, the
	// fast path it motivated is this one).
	//
	// M0127-P0.3 (05 §4, stage E3): exactly ONE of the two maps is built.
	// lazyHashIsInt is decided BEFORE the build from the plan's key types
	// (planner.Join.HashKeysAreInt64) instead of being discovered by
	// populating both maps and dropping the loser at the end — which used
	// to double peak build memory for every int-keyed join. Semi/Anti
	// builds now opt in too; the CTID-preserving build is the one exception
	// and stays on the string map, because lazyHashCTID is keyed alongside
	// it. demoteIntHash covers the residual case where an integer-typed
	// column yields a datum that is not int64-representable.
	lazyIntHash   map[int64][]Row
	lazyHashIsInt bool
	// intProbe is the flat probe index over lazyIntHash (C59,
	// int_probe_index.go), rebuilt whenever the map changes.
	intProbe intProbeIndex

	// EX3-02 Cut 1 (stratum B): per-joinOp build arena for variable-width
	// payloads (dense_build.go). Parented to the statement context, released
	// at Close in the serial case; a shared-adopted arena (applySharedBuild)
	// is owned by sharedHashBuild until statement end (buildBytesShared).
	// Row headers stay per-row — this covers payloads only.
	buildBytes       *mmgr.Context
	buildBytesShared bool
	// buildCellsShared is buildBytesShared's stratum-D twin: set by a Parallel
	// Hash participant that published rows backed by its cell arena into the
	// shared table (M0146-0002), so Close only dereferences the arena.
	buildCellsShared bool

	// EX3-02 Cut 2 (stratum D): per-joinOp build arena for Datum cells.
	// The struct copy lands in buildCells.AllocAligned(w*48, 8) and the
	// retained Row is a view over the chunk. Same statement-parenting and
	// serial teardown as stratum B; no shared flag — workers never retain
	// (single leader build loop by construction), so shared-adopted cells
	// cannot exist (see ensureBuildCells). Buf-carrying rows never enter
	// this arena (F1 whole-row heap rule); dense rows bypass rowPool and
	// must never reach releaseRow.
	buildCells *mmgr.Context

	// M0127-P2.2 (05 §5, stage E4): the executor's key plan, resolved once
	// per Open from planner.Join.ExecHashKeyPlan. execKeys holds EVERY
	// equi-pair the hash table is keyed on — goopg carried one since M0003 —
	// and execResidual is what is left of Predicate once those pairs are
	// enforced by the hash itself, which on an all-equijoin join is nothing
	// at all. buildKeyExprs/probeKeyExprs are the same list already split by
	// side, so the two loops cannot disagree about orientation.
	//
	// execKeyPackInt selects the fixed-width int64 lane of the composite
	// encoding (join_composite_key.go); execKeyBuf is its per-row scratch,
	// reused so the probe side allocates nothing.
	execKeys       []optimizer.JoinKeyPair
	execResidual   optimizer.Expr
	buildKeyExprs  []optimizer.Expr
	probeKeyExprs  []optimizer.Expr
	execKeyPackInt bool
	execKeyBuf     []byte

	// predExprs / predIdx are plan.Predicate compiled for joinPredicateMatch,
	// the per-pair check of the nested-loop and lateral streams (M0122-0012
	// slice 45); predSlot is the reused view over the pair buffer it reads.
	// Built once, without constant folding, on the first pair: the plan is
	// fixed for the joinOp's life and the slab holds no Context state.
	predExprs    exprTreeSlab
	predIdx      int32
	predCompiled bool
	predSlot     MaterializedSlot

	// M0127-PS6.1 (05 §6, stage E5): the COMPILED twin of the three
	// expression slots above. Join keys and residuals were the last
	// 100%-interpreted hot expressions in the executor — the compiled
	// ExprNode evaluator (exprnode.go, M0107-0003 Phase C) served only
	// filter/project/limit. buildKeyNodes[i]/probeKeyNodes[i] are the
	// exprTreeSlab indices of buildKeyExprs[i]/probeKeyExprs[i], and
	// execResidualNode is execResidual's; all are compiled once per Open by
	// initExecKeys and evaluated with evalFastExpr, which dispatches on an
	// integer kind instead of a type switch — and reads a bare ColumnRef
	// key, the overwhelmingly common shape, as a direct slot.Get.
	//
	// This is a DISPATCH change, never a semantic one: any expression kind
	// the compiler does not recognise becomes an ExprAdapter node that still
	// calls evalExprSlot. The sibling rule (09 §1) is what makes that safe,
	// and PS6.2 is its release gate.
	//
	// execCompiled distinguishes "compiled, and the residual genuinely has
	// no node" from "never compiled": execResidualNode's zero value is a
	// VALID slab index, so it must not be trusted on a joinOp that only ran
	// the constructor (newJoinOp fills execResidual directly).
	execExprs        exprTreeSlab
	buildKeyNodes    []int32
	probeKeyNodes    []int32
	// probeKeyCol / probeKeyColSet: the probe-side column the single probe
	// key reads in place when it compiles to a bare ColumnRef (C45), or -1.
	probeKeyCol    int
	probeKeyColSet bool
	execResidualNode int32
	execCompiled     bool

	// buildKeyForm/probeKeyForm flag a bpchar-typed key expression on each
	// side: PostgreSQL's bpchar hash opclass (hashbpchar, varchar.c) hashes
	// the bcTruelen image, so 'ab' and 'ab   ' must land on the same bucket
	// or the hash join misses pairs the scalar `=` calls equal. Computed
	// once in compileExecExprs from the same expression split the loops
	// index, mirroring how the node lists are derived. An untyped literal
	// key trims only when the OTHER side is bpchar (PG coerces the unknown
	// to the typed side). M0146 bpchar-join sibling of the scalar
	// comparisonOperandsAsBpchar rule.
	buildKeyForm keyForms
	probeKeyForm keyForms

	// M0127-P2.3 (07 §2): the same split for the MERGE algorithm, taken
	// from planner.Join.ExecMergeKeyPlan by initMergeKeys. Deliberately
	// NOT the execKeys/execResidual slots above: those are filled on the
	// lazy-hash path only, and a joinOp runs one algorithm, so keeping the
	// two apart makes a cross-read a compile error rather than a silent
	// wrong-key join. See join_merge_key.go.
	mergeKeys     []optimizer.JoinKeyPair
	mergeResidual optimizer.Expr
	// mergeConstFalse is mj_ConstFalseJoin: a condition is FALSE or NULL.
	mergeConstFalse bool

	// E-05 (EX4-02): the merge twin of the execExprs slab above —
	// compiled merge-side key accessors + residual, evaluated with
	// evalFastExpr. Separate slab by discipline (single algo per Open;
	// both slabs rebuild unconditionally, so neither can go stale).
	// mergeResidSlot is the DEDICATED reusable residual slot (never
	// o.slot — nextMerge reuses that for output); rebound per pair.
	mergeExprs        exprTreeSlab
	mergeKeyNodesL    []int32
	mergeKeyNodesR    []int32
	mergeResidualNode int32
	mergeResidSlot    *MaterializedSlot
	mergeCompiled     bool
	// mergeKeyText flags key pairs whose two sides are both character
	// strings: they order as plain text whatever the values look like
	// (M0146-0053). Filled by compileMergeExprs.
	mergeKeyText []bool
	// mergeKeyDesc marks the merge keys compared descending
	// (JoinExecKeys.Desc, M0148-0001c3a3 slice 4); nil is all ascending.
	mergeKeyDesc []bool

	// M0127-P4.1 (07 §2): the streaming merge join. Non-nil for the whole
	// life of a JoinAlgoMerge Open, and the reason Next has a third arm:
	// merge output is pulled from this state machine instead of being
	// pre-computed into an array. See join_merge_stream.go.
	mergeStream *mergeJoinStream
	lazyProbe    Operator         // probe side (streaming)
	lazyMatches  []Row            // matches for current probe row (borrowed from lazyHash)
	lazyMatchIdx int
	lazyActive   bool // true between probeRow and last match
	// lazyProbeMatched tracks whether the current probe row has already
	// emitted at least one hash-match that also passed the residual
	// Predicate (see nextLazy). A hash-key match alone isn't sufficient
	// for LEFT JOIN null-padding purposes: every entry in lazyMatches can
	// fail the residual filter, which must still be treated as "no match"
	// for the outer row.
	lazyProbeMatched bool
	lazyLW       int  // left schema width
	lazyRW       int  // right schema width

	// M0054-0005b: per-Open() reusable buffers for nullRow / hash
	// key evaluation. The pre-fix path called `nullRow(width)` and
	// `concatRows(...)` on every probe row, allocating fresh slices.
	// These buffers stay constant for a given (leftWidth, rightWidth)
	// pair, so a single allocation per side is enough.
	lazyNullLeft  Row
	lazyNullRight Row

	// M0071-0014 Stage D-2: VirtualSlot composition replaces the
	// nextLazy concatRows allocations. lazyBuildSlot's .row holds
	// the matched build row (for INNER / LEFT-no-match-fallback);
	// lazyProbeSlot's .row holds the current probe row;
	// lazyVirtualOut composes them in plan.Output() order
	// (BuildLeft swaps the source order). lazyOuterOnlySlot is the
	// emit slot for Semi / Anti, which return the probe row alone.
	// Allocated lazily on first nextLazy invocation (Open path is
	// shared with non-hash joinOp algorithms which don't need the
	// virtual composition).
	//
	// M0127-P1.1 (leftdeep-joins/05 §2, stage E1) demoted both
	// MaterializedSlots to the COPY FALLBACK: in steady state the probe
	// child's own slot is bound directly as the probe source, and these
	// two carry a row only when chaining is off or the child's slot
	// cannot serve the composed shape.
	lazyBuildSlot     *MaterializedSlot
	lazyProbeSlot     *MaterializedSlot
	lazyVirtualOut    *VirtualSlot
	lazyOuterOnlySlot *MaterializedSlot
	// lazyBuildOnlySlot carries a right semi/anti join's emitted build row
	// (buildOnlyEmit, M0146-0005dj).
	lazyBuildOnlySlot *MaterializedSlot

	// M0127-P1.1 (design leftdeep-joins/05 §2, stage E1; the un-deferred
	// 0126-0004): probe-side slot chaining. nextLazy used to flatten the
	// probe child's slot with `r := slotRow(probeSlot)` — for a
	// VirtualSlot child that is a pooled acquireRow plus a width-wide
	// 48-byte-Datum copy per probe row, and the pooled row was never
	// released. Every aggregate-topped query runs its whole join subtree
	// on this legacy path, so it, not the slab, governs the analytic
	// workload. The child's slot is now bound straight into
	// lazyVirtualOut.sources (and lazyOuterOnlyOut for Semi/Anti), so an
	// emitted tuple reads through to the child's storage with no copy.
	//
	// The F7 contract (0126-0004 §2): a child does NOT return a stable
	// slot object — the same child may hand back its own lazyVirtualOut,
	// its lazyOuterOnlySlot, a fresh Materialize() (FOR UPDATE), or a
	// fresh asSlot per call (rowsOp/spillOp, spill.go). bindProbe
	// therefore rebinds on EVERY pull instead of caching, and falls back
	// to one copy when the slot cannot serve the composed shape.
	//
	// Lifetime is safe by control flow, not by construction: nextLazy
	// pulls a new probe row only after every match of the current one has
	// been drained (lazyActive false). bindProbe asserts exactly that.
	lazyProbeSrc     TupleSlot    // probe slot bound for the current row (nil = none)
	lazyProbeSrcIdx  int          // its position inside lazyVirtualOut.sources
	lazyProbeWidth   int          // columns lazyVirtualOut reads from it
	lazyOuterOnlyOut *VirtualSlot // Semi/Anti emit slot, chained to the probe

	// M0127-P0.1 (design leftdeep-joins/05 §3, stage E2): hoisted
	// merged-key slots. mergedKeySlot allocated five objects per BUILD
	// row and per PROBE row (the null Row, its MaterializedSlot, the
	// []virtualCol, the sources slice, the VirtualSlot). That composed
	// shape is invariant for a given (realWidth, nullWidth, realOnLeft)
	// triple, and the child schemas fix those at Open — so each side
	// builds its slot once and rebinds the real source per pull.
	lazyBuildKeySlot mergedKeySlotCache
	lazyProbeKeySlot mergedKeySlotCache

	// M0127-P3.2 (06 §2.2-2.4): hybrid-hash batching state. nil means the
	// build was projected to fit work_mem, or batching was declined for this
	// join shape (joinBatchEligible) — either way every path below behaves as
	// it did before batching existed. noBatch is a caller-side decline that
	// nothing sets today (E-09a publishes a spilling shared build; each
	// participant then holds a PRIVATE state over the shared inner files —
	// join_batch.go newParticipantBatchState).
	//
	// E-14 removed batchKeySlot along with buildKeyOfRow: a reloaded inner
	// row now carries its canonical hash-table key in the spill frame, so
	// nothing re-presents it to the build key expression.
	batches *hashBatchState
	noBatch bool

	// M0122-0011: NullAware (NOT IN) anti-join build-side state,
	// computed once in openLazyHashJoin's build loop. Real NOT IN
	// three-valued-NULL semantics only depend on whether the
	// subquery produced ANY row and whether ANY of its keys was
	// NULL — not on the row values themselves — so a single pair of
	// flags (checked before the per-probe-row hash lookup in
	// nextLazy) is enough; see the Join.NullAware doc comment.
	antiBuildRows     int  // total right-side rows seen during build
	antiBuildHasNull  bool // any right-side row's join key was NULL

	// M0146-0049d1: PG's `hashtable->totalTuples` for the empty-inner exit
	// (ExecHashJoin's HJ_BUILD_HASHTABLE state, nodeHashjoin.c). buildRows
	// counts every row the build loops drained (the serial build's and the
	// cooperative build's, which share them); buildRowsCounted says the
	// count is complete — the CTID and shared builds leave it false, so
	// those builds never take the exit.
	buildRows        int64
	buildRowsCounted bool
	// The outer-prefetch half of the same state (HJ_BUILD_HASHTABLE's
	// empty-outer test). firstProbe is the probe tuple fetched before the
	// build, handed back by pullProbe's first call. outerNotEmpty is PG's
	// hj_OuterNotEmpty: it survives a re-Open (a rescan) on purpose, so a
	// rescan whose previous scan found the outer non-empty skips the
	// prefetch. prefetchCost caches the cost half of the test (0 unknown,
	// 1 prefetch, 2 do not).
	firstProbe    TupleSlot
	outerNotEmpty bool
	prefetchCost  int8

	// M0118-0009 (eval-plan-qual): when a downstream LockRows (FOR UPDATE OF
	// <rel>) needs to lock a relation that ends up on the BUILD side of a lazy
	// hash join, the build scan is drained + closed at Open so its currentTID
	// is gone by the time lockRowsOp.drainAndStamp runs. preserveCTIDRel is set
	// by lockRowsOp.Open (before child Open) to that relation; when the build
	// side contains it, the build loop captures each build row's heap ctid into
	// lazyHashCTID (parallel to lazyHash) and nextLazy stamps it onto the
	// emitted slot so lockRowsOp's ms.hasCTID fallback recovers the TID. nil /
	// off for every normal query, so the hot hash-join path is unaffected.
	preserveCTIDRel   *storage.RelFileNode
	preserveBuildSide bool
	lazyHashCTID      map[string][]joinRowCTID
	lazyMatchCTIDs    []joinRowCTID

	// M0127-P4.2 (07 §3): outer-join fill — PG's HJ_FILL_INNER half. See
	// join_outer_fill.go for the whole mechanism; these are its state.
	//
	// lazyMatched{S,I} are the per-batch matched bitmaps, parallel to
	// lazyHash / lazyIntHash and created per bucket on its first probe;
	// lazyMatchedCur is the bucket the current probe row is draining, so the
	// emit loop marks a match with one indexed store and no map lookup.
	// fillNullBuild holds the build rows whose key was NULL (they never enter
	// a bucket). sweep* is the cursor fillSweepNext walks after each batch's
	// probe replay ends; probeEOF latches that end so the sweep can return
	// row by row without re-pulling an exhausted probe.
	lazyMatchedS   map[string][]bool
	lazyMatchedI   map[int64][]bool
	lazyMatchedCur []bool
	// parallelFill is the shared build state of a Parallel Hash join that
	// fills its build side; parallelProbing is this participant's probe
	// attachment to it, and parallelSkipProbe marks a participant that
	// arrived after the sweep was claimed (parallel_hash_shared.go,
	// M0146-0005dj).
	parallelFill      *parallelHashBuild
	// probeFinish completes a probe row whose non-key columns the probe scan
	// deferred (M0122-0012 C32, armProbeDefer); nil when not armed.
	probeFinish func() error
	parallelProbing   bool
	parallelSkipProbe bool
	parallelSweeps    bool
	fillNullBuild  []Row
	fillNullIdx    int
	sweepInit      bool
	sweepKeysS     []string
	sweepKeysI     []int64
	sweepKeyIdx    int
	sweepRowIdx    int
	sweepRows      []Row
	sweepMatched   []bool
	probeEOF       bool

	// M0127-P4.3 (07 §4): the streaming nested loop. Non-nil for every
	// non-lateral NL join; see join_nl_stream.go. Its presence is what routes
	// Next away from the eager path, exactly as mergeStream does for merge.
	nlStream *nlJoinStream

	// M0127-P4.4 (07 §4): the streaming LATERAL join. Non-nil for every
	// `Join.Lateral` join; see join_lateral_stream.go. It was the last operator
	// holding the output in an array, and its removal is what let the
	// `rows`/`idx` pair (and the never-repopulated `leftCTIDs`/`rowSourceLeft`
	// side-channel that rode along with it) leave joinOp entirely.
	latStream *lateralJoinStream

	// joinFilterRemoved is the stats.joinFilterRejected pointer handed by
	// maybeInstrument; nil when EXPLAIN ANALYZE is not active. Incremented
	// each time joinPredicateMatchSlot returns false (residual reject).
	joinFilterRemoved *int64

	// probeQual / probeFilterRemoved: see nestedLoopIndexJoinOp — the
	// Lateral nested-loop form over a parameterized probe splits the same way.
	probeQual          optimizer.Expr
	probeFilterRemoved *int64

	// deformLeftBound / deformRightBound are the EX1-02 per-side deform
	// bounds the tree builder used for THIS join's two children
	// (deformJoinBounds, scan_deform.go). They are stamped by the Join arms
	// of buildNode and buildRec purely so the cooperative parallel hash
	// build can REBUILD the build-side subtree with the identical bound.
	//
	// It has to be recorded rather than re-derived because the bound depends
	// on the `incoming` bound from everything ABOVE the join, which the
	// build phase cannot see. parallelBuildLazyHashTable used to rebuild the
	// build subtree through BuildWorker, i.e. at the ROOT bound
	// (deformBoundNone) — so a build side of the shape `Filter(dk > 3) ->
	// SeqScan` was rebuilt as if `dk` were the only column anyone reads, the
	// scan deformed [0,1) and every later column came back NULL. The join
	// then returned the right number of rows with a NULL payload, silently.
	// See TestCoopParallelHashBuildValuesAcrossWorkMem.
	//
	// Fail-closed: newJoinOp initialises both to deformBoundFull, so a
	// joinOp built by any path that does NOT stamp them deforms full rows
	// (slower, never wrong).
	deformLeftBound  int
	deformRightBound int
}

func newJoinOp(plan *optimizer.Join, left, right Operator) *joinOp {
	schema := plan.Output()
	if len(schema) == 0 {
		schema = append(schema, left.Schema()...)
		schema = append(schema, right.Schema()...)
	}
	// M0127-P2.2: the residual defaults to the full Predicate, which is what
	// every non-hash algorithm evaluates. openLazyHashJoin narrows it to the
	// conjuncts the hash key does NOT already enforce.
	var residual optimizer.Expr
	if plan != nil {
		residual = plan.Predicate
	}
	return &joinOp{
		plan: plan, left: left, right: right, schema: schema, execResidual: residual,
		// Fail-closed default: full deform. Only the tree builders know the
		// real per-side bounds, and they stamp them right after this call.
		deformLeftBound:  deformBoundFull,
		deformRightBound: deformBoundFull,
	}
}

func (o *joinOp) setJoinFilterRemoveCounter(p *int64) { o.joinFilterRemoved = p }

func (o *joinOp) setProbeFilterAttribution(probe optimizer.Expr, counter *int64) {
	o.probeQual, o.probeFilterRemoved = probe, counter
}

func (o *joinOp) Open(ctx *Context) error {
	o.ctx = ctx
	// M0061-0001: keyed Semi / Anti joins run through the lazy hash
	// path. S4a (D3.2, matrix M14) adds a KEYLESS form: a sublink
	// whose correlation is entirely non-equi residuals decorrelates
	// to Algo=JoinAlgoNestedLoop with the residuals as Predicate —
	// runNestedLoop implements its emit-once semantics (semi: left
	// row on first qualifying inner row; anti: left row iff none).
	// Any other algo (Merge, or an unset zero value that is NOT the
	// planner's explicit NestedLoop choice with a predicate) stays
	// an internal error.
	// Lateral joins must always use the per-row driver path so the right-side
	// plan can evaluate OuterColumnRef nodes against the current left row.
	// Check Lateral BEFORE the join-type and Algo switches: even when the
	// planner chose hash-join for the equi-predicate, the equality predicate
	// just means JOIN ON col=col, not that the right side is independent of
	// the outer row (M0097-0106). A `Join{Lateral, Semi/Anti}` — the searched
	// NLI over a parameterised probe R25 emits, first exercised by
	// M0145-0005's pulled-sublink scopes — is a lateral join first: the
	// lateral stream carries its emit-once semantics, while the semi/anti
	// switch below would either refuse it outright (a clause the probe
	// enforces leaves Predicate nil) or route it to the materialise-once
	// nested loop, which cannot re-bind the probe's parameter per outer row.
	if o.plan.Lateral {
		return o.openLateral(ctx)
	}
	if o.plan.Type.IsRightSemiAnti() {
		// M0146-0005dj: PG plans JOIN_RIGHT_SEMI / JOIN_RIGHT_ANTI only as a
		// hash join (the build side carries the match marks).
		if o.plan.Algo != optimizer.JoinAlgoHash {
			return fmt.Errorf("internal error: right semi/anti join requires the hash algorithm, got %d", o.plan.Algo)
		}
		return o.openLazyHashJoin(ctx)
	}
	if o.plan.Type == optimizer.JoinTypeSemi || o.plan.Type == optimizer.JoinTypeAnti {
		switch o.plan.Algo {
		case optimizer.JoinAlgoHash:
			return o.openLazyHashJoin(ctx)
		case optimizer.JoinAlgoNestedLoop:
			// M0127-P4.3: streams, like every other nested loop. The old
			// drain of BOTH sides is gone; the keyless early-out is what the
			// Materialize's lazy fill exists for (07 §4). No ctid capture —
			// the array path never captured one here either.
			return o.openNestedLoop(ctx, false)
		case optimizer.JoinAlgoMerge:
			return o.openMergeJoin(ctx)
		default:
			return fmt.Errorf("internal error: semi/anti join with the algorithm %d", o.plan.Algo)
		}
	}
	if o.plan.Algo == optimizer.JoinAlgoHash {
		return o.openLazyHashJoin(ctx)
	}
	// M0127-P4.1 (07 §2): merge join no longer shares the eager both-sides
	// drain below. It opens its children and streams them through
	// work_mem-bounded sorted sources instead; the CTID side-channel the
	// drain captures is nested-loop-only anyway (rowSourceLeft, which
	// runMergeJoin never populated, is what Next needs to use it).
	if o.plan.Algo == optimizer.JoinAlgoMerge {
		return o.openMergeJoin(ctx)
	}
	// M0127-P4.3 (07 §4): the universal fallback streams too. The outer side
	// is pulled one tuple at a time and the inner side sits under a
	// Materialize that replays it per outer tuple; nothing is drained into an
	// array and nothing accumulates in the operator.
	return o.openNestedLoop(ctx, true)
}

// openMergeJoin builds the streaming merge join (M0127-P4.1; design
// leftdeep-joins/07 §2). Both children are opened, keyed and sorted into
// work_mem-bounded streams; nothing is joined until Next asks.
//
// The one thing that has to happen here rather than inside the sources is
// resolving the two widths: the key expressions index the MERGED left++right
// column space, so keying either side needs the OTHER side's width, and a
// child with an empty Schema() (a Values node, a subplan built without one)
// only reveals its width when its first row arrives. Priming one row per side
// is the streaming form of the array path's `width == 0 && len(rows) > 0`
// fallback.
func (o *joinOp) openMergeJoin(ctx *Context) error {
	o.closeMergeStream()
	if err := o.left.Open(ctx); err != nil {
		return err
	}
	if err := o.right.Open(ctx); err != nil {
		_ = o.left.Close()
		return err
	}
	// The key list and residual are resolved before either side is keyed:
	// the two sides must produce the same key arity in the same order.
	o.initMergeKeys()
	left, err := newMergeSortedSource(o, o.left, true)
	if err != nil {
		return err
	}
	right, err := newMergeSortedSource(o, o.right, false)
	if err != nil {
		return err
	}
	leftWidth := len(o.left.Schema())
	rightWidth := len(o.right.Schema())
	firstLeft, err := left.prime()
	if err != nil {
		return err
	}
	firstRight, err := right.prime()
	if err != nil {
		return err
	}
	if leftWidth == 0 && firstLeft != nil {
		leftWidth = len(firstLeft)
	}
	if rightWidth == 0 && firstRight != nil {
		rightWidth = len(firstRight)
	}
	left.selfWidth, left.otherWidth = leftWidth, rightWidth
	right.selfWidth, right.otherWidth = rightWidth, leftWidth
	m := newMergeJoinStream(o, leftWidth, rightWidth, left, right)
	o.mergeStream = m
	if err := left.fill(ctx); err != nil {
		return err
	}
	return right.fill(ctx)
}

func (o *joinOp) closeMergeStream() {
	if o.mergeStream != nil {
		o.mergeStream.close()
		o.mergeStream = nil
	}
}

// nextMerge yields the streaming merge join's next row.
func (o *joinOp) nextMerge() (TupleSlot, error) {
	row, err := o.mergeStream.next()
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	// review/260831 EO2-24: emit through the operator's own slot instead of
	// allocating a MaterializedSlot per row. Same idiom, and same
	// "valid until the next Next()" contract, as indexScanOp (M0092-0007).
	o.slot.schema = o.schema
	o.slot.row = row
	return &o.slot, nil
}

// lateralBindable is implemented by FROM-clause SRFs that can have
// their argument expressions resolved against an outer row supplied
// by a parent Join.Lateral. M0103-0008.
type lateralBindable interface {
	BindLateralOuter(slot SlotView)
}

// asLateralBindable finds the operator that binds the row, which EXPLAIN ANALYZE
// wraps in another.
func asLateralBindable(op Operator) (lateralBindable, bool) {
	if w, ok := op.(*instrumentedOp); ok {
		op = w.inner
	}
	b, ok := op.(lateralBindable)
	return b, ok
}

// openLazyHashJoin builds a hash table from the build side and sets
// up lazy output. The build side is consumed in a single pass — the
// rows land in the hash table as they arrive (M0127-P0.2; see
// buildLazyHashTable).
// openLazyHashJoin builds the hash table (or adopts a shared one) and opens
// the probe side.
//
// P8 split this into two halves. Under parallelism the build must happen ONCE,
// in the leader, before any worker starts, while each worker opens only its own
// (partial) probe side — so "drain the build, then open the probe" could no
// longer be a single indivisible step.
func (o *joinOp) openLazyHashJoin(ctx *Context) error {
	// A Gather pre-builds the shared table in the leader and publishes it
	// before fan-out. It is frozen at that point and never written again,
	// which is the whole reason workers can read it with no lock.
	// M0127-P2.2: resolve the key plan before either branch. The shared-build
	// branch skips buildLazyHashTable entirely, and the probe half needs the
	// same key list the leader built with — deriving it from the plan (rather
	// than shipping it in sharedHashBuild) makes that agreement structural.
	o.initExecKeys()
	// M0146-0002: a Parallel Hash join is built by the participants
	// themselves, behind the Gather's barrier, never by the leader prebuild.
	if ph := lookupParallelHashBuild(ctx, o.plan); ph != nil {
		return o.openParallelHashJoin(ctx, ph)
	}
	if o.plan.ParallelHash {
		// A Parallel Hash join with no registered build state would build
		// only this participant's claimed share of the inner and probe it as
		// if complete. Every producer registers one (the Gather, before
		// fan-out; StripGather clears the flag), so reaching here is a planner
		// or executor bug — fail loudly rather than drop matches.
		return errParallelHashUnregistered
	}
	if sb := lookupSharedHashBuild(ctx, o.plan); sb != nil {
		o.applySharedBuild(ctx, sb)
		// PG's workers each build the table privately and take the
		// empty-inner exit on it; the shared table is that same table,
		// so a participant leaves its share of the outer side unscanned
		// too (M0122-0012 slice 72: TPC-DS Q61's store join is empty at
		// SF0.25, and every worker still scanned all of store_sales).
		if o.emptyBuildEndsJoin() {
			o.firstProbe = nil
			o.lazyProbe = nil
			return nil
		}
		return o.openProbeSide(ctx, sb.probeIsLeft)
	}
	o.firstProbe = nil
	probeOpened := false
	if o.wantOuterPrefetch() {
		probe := o.right
		if !o.hashBuildIsLeft() {
			probe = o.left
		}
		if err := probe.Open(ctx); err != nil {
			return err
		}
		probeOpened = true
		slot, err := probe.Next()
		if err == EOF {
			// An empty outer ends the join before the hash table is
			// built. Next finds no stream and answers EOF; Close closes
			// the opened probe and the never-Opened build side alike.
			o.outerNotEmpty = false
			o.lazyProbe = nil
			return nil
		}
		if err != nil {
			return err
		}
		o.outerNotEmpty = true
		o.firstProbe = slot
	}
	probeIsLeft, err := o.buildLazyHashTable(ctx)
	if err != nil {
		return err
	}
	// "Reset OuterNotEmpty for scan" (nodeHashjoin.c): the probe loop sets
	// it again from the first tuple it reads, the prefetched one included.
	o.outerNotEmpty = false
	if o.emptyBuildEndsJoin() {
		// Without a prefetch the probe side is never opened: Next finds no
		// stream and answers EOF, and Close on a never-Opened operator is a
		// no-op.
		o.firstProbe = nil
		o.lazyProbe = nil
		return nil
	}
	if probeOpened {
		return o.adoptProbeSide(probeIsLeft)
	}
	return o.openProbeSide(ctx, probeIsLeft)
}

// wantOuterPrefetch is ExecHashJoin's decision to fetch the first outer tuple
// before building the hash table (nodeHashjoin.c, HJ_BUILD_HASHTABLE): never
// for a join that fills the inner side (the table is needed whatever the
// outer holds); always for one that fills the outer side; otherwise when the
// outer's startup cost is below the Hash node's total cost and the previous
// scan did not find the outer non-empty. An empty outer then skips the build.
//
// Only the serial build takes it, as only PG's serial build does: the shared
// and Parallel Hash builds return before this point, and the CTID-preserving
// build (a downstream FOR UPDATE on the build relation) keeps its order.
func (o *joinOp) wantOuterPrefetch() bool {
	if o.preserveCTIDRel != nil || o.fillBuildSide() {
		return false
	}
	if o.probeFillsUnmatched() {
		return true
	}
	if o.outerNotEmpty {
		return false
	}
	if o.prefetchCost == 0 {
		o.prefetchCost = 2
		probeNode, buildNode := o.plan.Left, o.plan.Right
		if o.hashBuildIsLeft() {
			probeNode, buildNode = buildNode, probeNode
		}
		if probeNode != nil && buildNode != nil {
			// The Hash node's total cost is its child's
			// (create_hashjoin_plan copies the inner path's costs).
			_, probeStartup, _, _ := explainCostFields(probeNode, 0)
			_, _, buildTotal, _ := explainCostFields(buildNode, 0)
			if probeStartup < buildTotal {
				o.prefetchCost = 1
			}
		}
	}
	return o.prefetchCost == 1
}

// adoptProbeSide is openProbeSide for a probe the outer prefetch already
// opened: the build left it untouched, and pullProbe hands back the
// prefetched tuple first.
func (o *joinOp) adoptProbeSide(probeIsLeft bool) error {
	probe := o.right
	if probeIsLeft {
		probe = o.left
	}
	o.lazyProbe = probe
	o.probeEOF = false
	o.fillSweepReset()
	if o.batches != nil {
		o.batches.nbatchOutstart = o.batches.nbatch
	}
	o.armProbeDefer()
	return nil
}

// pullProbe reads the next probe tuple: the prefetched one first, then the
// probe operator. A tuple read sets outerNotEmpty, as
// ExecHashJoinOuterGetTuple sets hj_OuterNotEmpty.
func (o *joinOp) pullProbe() (TupleSlot, error) {
	if s := o.firstProbe; s != nil {
		o.firstProbe = nil
		o.outerNotEmpty = true
		return s, nil
	}
	s, err := o.lazyProbe.Next()
	if err == nil {
		o.outerNotEmpty = true
	}
	return s, err
}

// emptyBuildEndsJoin is ExecHashJoin's empty-inner exit (nodeHashjoin.c,
// HJ_BUILD_HASHTABLE): when the hash table came out empty and the join does
// not emit unmatched outer tuples (`!HJ_FILL_OUTER`), no probe row can
// produce output, so PG returns without scanning the outer relation. A
// nested loop that rescans a hash join per outer row — the parameterised
// inner of TPC-DS Q95, whose build is an index probe that usually finds
// nothing — then pays for the probe, not for the whole outer side.
//
// The build-fill joins need no case of their own: an empty build has no
// unmatched build row to sweep.
func (o *joinOp) emptyBuildEndsJoin() bool {
	return o.buildRowsCounted && o.buildRows == 0 && !o.probeFillsUnmatched()
}

// openProbeSide opens whichever side the build did not consume.
func (o *joinOp) openProbeSide(ctx *Context, probeIsLeft bool) error {
	probe := o.right
	if probeIsLeft {
		probe = o.left
	}
	if err := probe.Open(ctx); err != nil {
		return err
	}
	o.lazyProbe = probe
	o.probeEOF = false
	o.fillSweepReset()
	// M0127-P3.2: the build is finished, so nbatch is now the count the outer
	// scan starts from. nextBatch compares against it to tell a genuinely
	// empty batch from one whose saved rows a later doubling has re-assigned
	// (PG's nbatch_outstart, nodeHashjoin.c rule 3).
	if o.batches != nil {
		o.batches.nbatchOutstart = o.batches.nbatch
	}
	o.armProbeDefer()
	return nil
}

// buildLazyHashTable drains the build side into o.lazyHash and reports which
// side is left for probing. It does NOT open the probe side.
//
// M0127-P0.2 (design leftdeep-joins/05 §4, stage E3): the build is a SINGLE
// pass. It used to be drain-to-`[]Row` (drainRowsBounded) and then re-iterate
// the drained operator, which cost a `MaterializedSlot` allocation per row on
// the way back out (spill.go rowsOp.Next) plus a second traversal of the whole
// build side. Rows are now keyed and inserted as they arrive from the child.
//
// The drain's `ctx.WorkMem` budget went with it, and deliberately so: that
// budget bounded only the intermediate `[]Row`, never the hash table it was
// feeding — every spilled row was read straight back in and inserted, so peak
// memory was the finished table either way. Real work_mem enforcement for hash
// join is the batched hybrid-hash spill (06 / P3.2), which partitions rows at
// insert time and therefore *requires* this single-pass shape. Until it lands,
// this path is unbounded (deferral ledger 2026-08-03 M0127-P0.2).
func (o *joinOp) buildLazyHashTable(ctx *Context) (bool, error) {
	// M0127-P2.2: idempotent, and needed here as well as in openLazyHashJoin
	// because prebuildSharedHashJoins (parallel_hash_build.go) runs the build
	// phase alone, without ever opening the operator.
	o.initExecKeys()
	// A second build on the same operator (a re-Open that skipped Close)
	// must not inherit the previous run's batch files or its curBatch.
	o.releaseBatches()
	leftWidth := len(o.left.Schema())
	rightWidth := len(o.right.Schema())
	o.lazyLW = leftWidth
	o.lazyRW = rightWidth
	o.antiBuildRows = 0
	o.antiBuildHasNull = false
	o.buildRows = 0
	o.buildRowsCounted = false
	// M0127-P4.2: a re-Open that skipped Close must not inherit the previous
	// run's matched bitmaps or its retained NULL-key build rows.
	o.lazyMatchedS = nil
	o.lazyMatchedI = nil
	o.lazyMatchedCur = nil
	o.fillNullBuild = nil
	o.fillNullIdx = 0
	o.probeEOF = false
	o.fillSweepReset()
	// EX3-02 Cut 1: a re-Open that skipped Close must not inherit the
	// previous run's stratum-B arena (nor keep a stale shared adoption).
	// Cut 2: same for the stratum-D cell arena (never shared-adopted).
	o.releaseBuildBytes()
	o.releaseBuildCells()
	// M0054-0005b: hoist the per-iteration `nullRow(...)` allocation
	// out of the build loop. The hash-key evaluation only needs the
	// other-side columns to be present so column-index resolution
	// works; the values are not read. We also reuse a single
	// `keyRow` buffer per side to avoid `concatRows`'s per-row
	// `make(Row, leftW+rightW)` churn (M0054-0004 cumulative
	// `concatRows` 56 GB on Q9, 7,980 GB on Q20).
	// M0061-0001: Semi / Anti join semantics require the OUTER
	// (left) side to drive the probe loop and the INNER (right)
	// side to be hashed. BuildLeft is INNER-only by contract; we
	// also defend here so a stray flag doesn't silently break the
	// emit-once-per-probe-row invariant.
	buildLeft := o.plan.BuildLeft
	if o.plan.Type == optimizer.JoinTypeSemi || o.plan.Type == optimizer.JoinTypeAnti ||
		o.plan.Type.IsRightSemiAnti() {
		buildLeft = false
	}
	// M0127-P0.3 (05 §4, stage E3): pick the key representation ONCE, here,
	// from the plan's key types. Everything downstream of this line inserts
	// into exactly one map.
	//
	// M0127-P2.2: the int64 MAP lane is the single-key representation. A
	// multi-column key is packed into the string map instead (its own
	// fixed-width int64 lane lives in join_composite_key.go), so a
	// map[int64] table can never be built for a join that probes with a
	// composite key.
	o.lazyHashIsInt = !o.multiKey() && o.plan.HashKeysTakeInt64Lane()

	// EX3-02 Cut 1: stratum-B arena for this build, parented to the
	// statement context. Covers the serial loops below and the cooperative
	// parallel consumer (single leader loop by construction, §3.7).
	// Cut 2: stratum-D cell arena alongside it — the dense path requires
	// both, and retainBuildRow degrades to legacy unless both are set.
	o.ensureBuildBytes(ctx)
	o.ensureBuildCells(ctx)

	// M0129-S4.1: cooperative parallel hash build — N goroutines scan+filter
	// the build table while one goroutine owns the hash map
	// (producer/consumer split). When eligible this replaces the serial
	// build loops entirely; when not it falls through to them.
	// Design: docs/design/parallel-query/13-cooperative-parallel-hash-build.md.
	if o.parallelBuildEligible(ctx, buildLeft) {
		return o.parallelBuildLazyHashTable(ctx, buildLeft)
	}

	buildStart := time.Now()
	if buildLeft {
		if err := o.left.Open(ctx); err != nil {
			return false, err
		}
		o.presizeLazyHash(ctx, o.plan.Left, leftWidth, true)
		o.buildRowsCounted = true
		err := o.buildLoopLeft(ctx, rightWidth)
		_ = o.left.Close()
		if err != nil {
			o.releaseBatches()
			return false, err
		}
		o.recordBuildTime(ctx, buildStart)
		return false, nil
	}
	if o.preserveCTIDRel != nil {
		// The build drain reads currentTID after each inner row.
		disableFilterReadAhead(o.right)
	}
	if err := o.right.Open(ctx); err != nil {
		return false, err
	}
	// M0118-0009 (eval-plan-qual): preserve build-side heap ctids when a
	// downstream FOR UPDATE locks a relation on this (right) build side.
	if o.preserveCTIDRel != nil {
			sl, ferr := findScanLeafForRel(o.right, *o.preserveCTIDRel, ctx)
			if ferr != nil {
				return false, ferr
			}
			if sl != nil {
			// The CTID exception: lazyHashCTID is a map[string] keyed in
			// lockstep with lazyHash, so this build stays on the string map
			// whatever the key types say (M0127-P0.3).
			o.lazyHashIsInt = false
			if err := o.buildHashRightWithCTID(ctx, sl, leftWidth, rightWidth); err != nil {
				return false, err
			}
			o.recordBuildTime(ctx, buildStart)
			return true, nil
		}
	}
	o.presizeLazyHash(ctx, o.plan.Right, rightWidth, false)
	o.buildRowsCounted = true
	err := o.buildLoopRight(ctx, leftWidth)
	_ = o.right.Close()
	if err != nil {
		o.releaseBatches()
		return false, err
	}
		o.recordBuildTime(ctx, buildStart)
	return true, nil
}

// recordBuildTime records the wall-clock build time in the per-plan-node
// hash-join instrumentation. Merged by MAXIMUM across re-Opens (PG rule).
// M0128-P2.1.
func (o *joinOp) recordBuildTime(ctx *Context, start time.Time) {
	st := ctx.hashJoinStat(o.plan)
	if ns := time.Since(start).Nanoseconds(); ns > st.BuildTimeNs {
		st.BuildTimeNs = ns
	}
}

// releaseBatches drops the batch files a failed or finished join still owns.
// M0127-P3.2: this is the join's half of the temp-file hygiene obligation;
// the per-query registry that makes it unconditional (including the paths
// where the operator is never Closed at all) is P3.3.
func (o *joinOp) releaseBatches() {
	if o.batches != nil {
		// E-09b: clear this operator's pointer to the shared batch table
		// before the reference is dropped, so the freeing refcount cannot
		// leave the operator aliasing a table it no longer holds.
		o.batches.releaseHeldBatch(o)
		o.batches.close()
		o.batches = nil
	}
}

// maxPresizeBuckets caps how many buckets presizeLazyHash will pre-allocate.
//
// The cap exists because the bucket count comes from planner.EstimateRows,
// and an estimate is not a measurement: a 100× over-estimate on a join that
// really holds a thousand rows would otherwise reserve a map big enough for
// the imagined build and hold it for the query's life. Go maps grow by
// doubling with incremental rehash, so past roughly a million buckets the
// presize buys progressively less anyway — the allocation it saves is the one
// the table would have grown into regardless. 1<<20 slots is about 48 MB of
// map metadata worst case, which is a bounded loss if the estimate is wrong.
//
// The cap is presize policy, deliberately NOT part of hashsize.Choose: the
// sizing function must keep returning PG's geometry so the planner and the
// executor agree on it.
//
// M0127-P3.2 was expected to retire it — nbatch now bounds the ROWS that stay
// resident — and it does not, because the bucket ARRAY is not what nbatch
// bounds. Once the geometry goes multi-batch, hashsize.Choose re-derives
// nbuckets from the full budget (PG's own rule), so a build over-estimated by
// 100x would allocate a map sized for a memory-full table and hold it for a
// hundred rows. Retiring the cap needs the presize to be revisable downward,
// not just the row set to be bounded. Deferral ledger 2026-08-03 M0127-P3.2.
const maxPresizeBuckets = 1 << 20

// buildGeometry is the ONE derivation of a hash join's (nbuckets, nbatch)
// geometry. Three callers read it and must not disagree about whether a build
// fits: presizeLazyHash sizes the bucket array from it, newHashBatchState takes
// its memory budget from it, and prebuildSharedHashJoins decides from it
// whether a shared build would spill (M0127-P3.4). Three separate
// hashsize.Choose calls would be three chances to drift.
//
// M0128-P3.1: avgVarBytes is read from the plan's AvgVarBytes, fed from ANALYZE
// column-width stats via RelOptInfo. Zero means "unknown" (no ANALYZE stats, or
// a fixed-width relation), which prices the geometry by column count alone —
// exactly the old behaviour, so no query changes unless it has text-heavy columns
// that have been ANALYZEd.
func (o *joinOp) buildGeometry(ctx *Context, buildNode optimizer.Node, buildWidth int, buildIsLeft bool) hashsize.Sizing {
	var workMem int64
	if ctx != nil {
		workMem = ctx.WorkMem
	}
	// M0128-P3.2: read the post-qual row estimate from the plan — the join
	// search's RelOptInfo.Rows already has baserestrictinfo selectivity applied,
	// while EstimateRows(buildNode) dispatches to seqScanRows which ignores
	// on-scan quals (09 §3.23). When the stored value is zero the plan came
	// through the legacy path and EstimateRows is the fallback.
	buildRows := o.plan.InnerRows
	if buildIsLeft {
		buildRows = o.plan.OuterRows
	}
	if buildRows <= 0 {
		buildRows = float64(optimizer.EstimateRows(buildNode))
	}
	avgVarBytes := o.plan.AvgVarBytes
	// take2 P2-03: the budget is work_mem * hash_mem_multiplier
	// (get_hash_memory_limit), not work_mem alone — and it must be the SAME
	// expression the planner's costParams.workMem uses, or the executor builds
	// a geometry the planner did not price.
	return hashsize.Choose(buildRows, buildWidth, avgVarBytes,
		hashsize.HashMemLimit(workMem, ctxHashMemMultiplier(ctx)))
}

// presizeLazyHash allocates the build-side table with its bucket count already
// chosen, instead of letting an empty map grow by rehashing.
//
// M0127-P3.1 (design leftdeep-joins/06 §2.1): PG picks (nbuckets, nbatch) once
// via ExecChooseHashTableSize and ExecHashTableCreate allocates the bucket
// array up front (nodeHash.c:446). goopg built every hash table from a nil map
// and let it double its way up — for a multi-million-row build that is a
// couple of dozen rehashes of the whole table. hashsize.Choose is the shared
// planner↔executor sizing rule; this is its first caller, and it uses only the
// NBuckets half. NBatch is computed and currently ignored: honouring it means
// partitioning rows at insert time, which is P3.2.
//
// buildNode is the plan node feeding the build side — the row estimate has to
// come from the plan because the executor cannot know the count before it has
// drained the side it is about to build.
//
// Not called for the FOR-UPDATE ctid build (buildHashRightWithCTID): that path
// materialises its rows first and its result sets are small by construction.
func (o *joinOp) presizeLazyHash(ctx *Context, buildNode optimizer.Node, buildWidth int, buildIsLeft bool) {
	if buildNode == nil || o.lazyHash != nil || o.lazyIntHash != nil {
		return
	}
	sizing := o.buildGeometry(ctx, buildNode, buildWidth, buildIsLeft)
	// M0127-P3.2: the geometry's NBatch half is honoured now instead of
	// ignored — and the state is installed even when it comes out as ONE.
	//
	// That is not over-eagerness, it is the only way the bound is real here.
	// goopg's row estimates are absent far more often than PG's (stats are
	// per-connection, so an unANALYZEd relation estimates at the floor), and
	// an under-estimate is precisely the case where the build overruns memory.
	// PG has the same shape: ExecHashTableCreate may choose nbatch = 1 and
	// ExecHashTableInsert still grows it when spaceUsed passes spaceAllowed.
	// A single-batch state costs one add and one compare per build row.
	if o.joinBatchEligible() {
		o.batches = newHashBatchState(ctx, o.plan, sizing, buildIsLeft)
	}
	n := sizing.NBuckets
	if n > maxPresizeBuckets {
		n = maxPresizeBuckets
	}
	if n <= hashsize.MinBuckets {
		// hashsize floors nbuckets at 1024 even for a three-row build, and
		// that floor is also what an unestimated relation returns. Both mean
		// "no useful information", so allocate nothing and let the map grow.
		return
	}
	if o.lazyHashIsInt {
		o.lazyIntHash = make(map[int64][]Row, n)
		return
	}
	o.lazyHash = make(map[string][]Row, n)
}

// buildLoopLeft is the single-pass build loop for the BuildLeft orientation
// (M0127-P0.2; 05 §4 stage E3). o.left is already Open and is closed by the
// caller. rightWidth is the null-side width of the merged key column space.
func (o *joinOp) buildLoopLeft(ctx *Context, rightWidth int) error {
	o.ensureExecKeys()
	leftWidth := o.lazyLW
	for buildCount := 0; ; buildCount++ {
		// M0062-followup: ctx check inside the build loop. With
		// 6M-row build inputs (Q21's anti-join lineitem) the
		// build alone runs minutes; without this check the
		// cancel-after deadline can be exceeded by 100+ s
		// while build keeps draining.
		if buildCount&0xFFF == 0 && ctx != nil && ctx.Ctx != nil {
			if err := ctx.Ctx.Err(); err != nil {
				return statementCanceled(err)
			}
		}
		lSlot, err := o.left.Next()
		if err == EOF {
			return nil
		}
		if err != nil {
			return err
		}
		o.buildRows++
		l := slotRow(lSlot)
		if leftWidth == 0 && len(l) > 0 {
			leftWidth = len(l)
			o.lazyLW = leftWidth
		}
		// M0126-0003 0b: evaluate the key against a VirtualSlot
		// over {lSlot, nullRight} instead of copying into a
		// merged keyRow.
		keySlot := o.lazyBuildKeySlot.rebind(lSlot, leftWidth, rightWidth, true)
		// M0127-P2.2: a multi-column key is encoded and filed as one
		// composite; the single-key lanes are untouched.
		if o.multiKey() {
			ok, err := o.encodeBuildCompositeKey(keySlot)
			if err != nil {
				return err
			}
			if ok {
				o.fileCompositeBuildRow(o.retainBuildRow(l))
			} else {
				o.recordBuildNullKey(o.retainBuildRow(l))
			}
			continue
		}
		kd, ok, err := o.evalHashKeyDatumSlot(o.buildKeyNodes[0], o.buildKeyForm[0], keySlot)
		if err != nil {
			return err
		}
		if !ok {
			// M0127-P4.2: a NULL key matches nothing, which under RIGHT/FULL
			// is precisely why the row has to be kept.
			o.recordBuildNullKey(o.retainBuildRow(l))
			continue
		}
		if err := o.insertBuildRow(kd, o.retainBuildRow(l)); err != nil {
			return err
		}
	}
}

// insertBuildRow files one build row: straight into the hash table when the
// join is not batching, through the batch router when it is (M0127-P3.2).
func (o *joinOp) insertBuildRow(kd Datum, row Row) error {
	if o.batches != nil {
		return o.batches.insertBuildRow(o, kd, row)
	}
	o.lazyHashInsertDatum(kd, row)
	return nil
}

// buildLoopRight is the single-pass build loop for the (default) BuildRight
// orientation, including the Semi/Anti string-map lane and the NullAware
// bookkeeping. o.right is already Open and is closed by the caller.
func (o *joinOp) buildLoopRight(ctx *Context, leftWidth int) error {
	o.ensureExecKeys()
	rightWidth := o.lazyRW
	for buildCount := 0; ; buildCount++ {
		// M0062-followup: same ctx check on the build-right path.
		if buildCount&0xFFF == 0 && ctx != nil && ctx.Ctx != nil {
			if err := ctx.Ctx.Err(); err != nil {
				return statementCanceled(err)
			}
		}
		rSlot, err := o.right.Next()
		if err == EOF {
			return nil
		}
		if err != nil {
			return err
		}
		o.buildRows++
		r := slotRow(rSlot)
		if rightWidth == 0 && len(r) > 0 {
			rightWidth = len(r)
			o.lazyRW = rightWidth
		}
		// M0126-0003 0b: evaluate the key against a VirtualSlot
		// over {nullLeft, rSlot} instead of copying into a
		// merged keyRow.
		keySlot := o.lazyBuildKeySlot.rebind(rSlot, rightWidth, leftWidth, false)
		// M0127-P2.2: composite lane. NullAware joins are forced single-key
		// by ExecHashKeyPlan (their antiBuildHasNull rule is defined over one
		// key column), so this branch never has to maintain those counters.
		if o.multiKey() {
			ok, err := o.encodeBuildCompositeKey(keySlot)
			if err != nil {
				return err
			}
			if ok {
				o.fileCompositeBuildRow(o.retainBuildRow(r))
			} else {
				o.recordBuildNullKey(o.retainBuildRow(r))
			}
			continue
		}
		kd, ok, err := o.evalHashKeyDatumSlot(o.buildKeyNodes[0], o.buildKeyForm[0], keySlot)
		if err != nil {
			return err
		}
		if o.plan.NullAware {
			o.antiBuildRows++
		}
		if !ok {
			if o.plan.NullAware {
				o.antiBuildHasNull = true
			}
			// M0127-P4.2: see buildLoopLeft — under RIGHT/FULL the NULL-key
			// row is unmatched by construction, not absent.
			o.recordBuildNullKey(o.retainBuildRow(r))
			continue
		}
		// M0127-P0.3 (05 §4, stage E3): Semi/Anti go through the same
		// insert as INNER now. The old INNER-only gate existed because the
		// representation was DISCOVERED during the build and semi/anti
		// never ran the finalize step that committed it; with the choice
		// made up front there is nothing left for them to opt out of.
		// Their NullAware / emit-once invariants live in the counters above
		// and in nextLazy, neither of which reads the key representation.
		if err := o.insertBuildRow(kd, o.retainBuildRow(r)); err != nil {
			return err
		}
	}
}

// ownedBuildRow copies a build-side row into storage the hash table can hold
// for the life of the join. This is the copy drainRowsBounded used to perform
// (spill.go, M0073-0004 retention boundary) before M0127-P0.2 folded the drain
// into the build loop: arena-backed Datums must be promoted to owned []byte
// because the producer's next Next may Reset the arena, while the non-arena
// case keeps the cheap O(width) struct copy. Dropping either half re-opens the
// M0097-0058 aliasing class — build rows must never alias a scan buffer.
// EX3-02 Cut 1: the build loops now retain through retainBuildRow (stratum-B
// payloads); Cut 2 adds the stratum-D cell packing there. This stays as the
// no-arena-context fallback and the cross-path primitive — semantics
// bit-identical by pin. It is also the whole-row heap path for rows stratum
// D cannot take (F1 Buf-carriers, non-arena rows): retainBuildRowHeap shares
// this header discipline, differing only in payload destination.
func ownedBuildRow(row Row) Row {
	if rowHasArena(row) {
		return cloneRowOwned(row)
	}
	dup := make(Row, len(row))
	copy(dup, row)
	return dup
}

// buildHashRightWithCTID is the ctid-preserving variant of the !BuildLeft build
// loop: it drains the right (build) side capturing each row's heap ctid via
// scanLeaf, then builds lazyHash + the parallel lazyHashCTID map so nextLazy can
// stamp the build row's TID onto the emitted slot. Used only when a downstream
// FOR UPDATE locks a relation that landed on the build side of this hash join
// (M0118-0009, eval-plan-qual selectresultforupdate). o.right is already Open;
// drainRowsCtxCTID consumes it to EOF without an extra Close. The materialising
// drain (no spill) is acceptable because FOR UPDATE result sets are small.
func (o *joinOp) buildHashRightWithCTID(ctx *Context, scanLeaf currentTIDProvider, leftWidth, rightWidth int) error {
	o.ensureExecKeys()
	rows, ctids, err := drainRowsCtxCTID(o.right, ctx, scanLeaf)
	if err != nil {
		return err
	}
	o.preserveBuildSide = true
	o.lazyHashCTID = make(map[string][]joinRowCTID)
	for i, r := range rows {
		if rightWidth == 0 && len(r) > 0 {
			rightWidth = len(r)
			o.lazyRW = rightWidth
		}
		// M0126-0003 0b: slot-based key evaluation — skip the
		// merged keyRow copy.
		rSlot := SlotFromRow(nil, r)
		keySlot := o.lazyBuildKeySlot.rebind(rSlot, rightWidth, leftWidth, false)
		// M0127-P2.2: this path keys lazyHashCTID in lockstep with lazyHash,
		// so it must use the SAME encoding the probe will — composite when
		// the join has more than one key pair.
		var key string
		var ok bool
		if o.multiKey() {
			var kerr error
			ok, kerr = o.encodeBuildCompositeKey(keySlot)
			if kerr != nil {
				return kerr
			}
			key = string(o.execKeyBuf)
		} else {
			var kerr error
			key, ok, kerr = o.evalHashKeySlot(o.buildKeyNodes[0], o.buildKeyForm[0], keySlot)
			if kerr != nil {
				return kerr
			}
		}
		if !ok {
			continue
		}
		if o.lazyHash == nil {
			o.lazyHash = make(map[string][]Row)
		}
		o.lazyHash[key] = append(o.lazyHash[key], r)
		o.lazyHashCTID[key] = append(o.lazyHashCTID[key], ctids[i])
	}
	// P8: the probe side is opened by the caller, not here — the build and
	// probe halves of Open are separable now.
	return nil
}

// evalHashKey evaluates one side of the hash-join key against a
// padded row and returns its canonical key string. The boolean
// is false when the key evaluated to NULL (never matches).
func (o *joinOp) evalHashKey(keyExpr optimizer.Expr, row Row) (string, bool, error) {
	v, err := evalExpr(keyExpr, row, o.ctx)
	if err != nil {
		return "", false, err
	}
	if v.IsNull() {
		return "", false, nil
	}
	return datumKey(v), true, nil
}

// evalHashKeyDatum is evalHashKey but returns the key Datum instead of its
// string form, so the int64 fast-path can try datumToInt64Key before
// falling back to datumKey. ok is false for a NULL key.
func (o *joinOp) evalHashKeyDatum(keyExpr optimizer.Expr, row Row) (Datum, bool, error) {
	v, err := evalExpr(keyExpr, row, o.ctx)
	if err != nil {
		return Datum{}, false, err
	}
	if v.IsNull() {
		return Datum{}, false, nil
	}
	return v, true, nil
}

// evalHashKeyDatumSlot is the SlotView variant of evalHashKeyDatum.
// M0126-0003 Stage 0b: evaluates the key expression against a slot
// instead of a merged Row, so callers can pass a VirtualSlot over
// {realSide, nullOtherSide} and skip the per-row merged-Row copy.
//
// M0127-PS6.1 (05 §6, stage E5): `node` is an index into o.execExprs, the
// compiled twin of buildKeyExprs/probeKeyExprs, not a planner.Expr. The
// build/probe split still happens once in initExecKeys, so the two loops
// still cannot disagree about orientation — they now index the same two
// node lists instead of the same two expression lists.
func (o *joinOp) evalHashKeyDatumSlot(node int32, form keyForm, slot SlotView) (Datum, bool, error) {
	if node == noExpr {
		return Datum{}, false, errNilHashKey
	}
	v, err := evalFastExpr(o.execExprs, node, slot, o.ctx)
	if err != nil {
		return Datum{}, false, err
	}
	if v.IsNull() {
		return Datum{}, false, nil
	}
	v = form.of(o.ctx, v)
	return v, true, nil
}

// evalHashKeySlot is the SlotView variant of evalHashKey, on the same
// compiled node index as evalHashKeyDatumSlot.
func (o *joinOp) evalHashKeySlot(node int32, form keyForm, slot SlotView) (string, bool, error) {
	if node == noExpr {
		return "", false, errNilHashKey
	}
	v, err := evalFastExpr(o.execExprs, node, slot, o.ctx)
	if err != nil {
		return "", false, err
	}
	if v.IsNull() {
		return "", false, nil
	}
	v = form.of(o.ctx, v)
	return datumKey(v), true, nil
}

// errNilHashKey is raised when a key slot compiled to noExpr, i.e. the plan
// handed the hash path a nil key expression. Before PS6.1 this reached
// evalExprSlot(nil, …), whose fall-through calls e.Pos() on a nil interface
// and panics in the build-side drain. A loud statement-scoped error is both
// the PG contract and strictly safer than turning it into a silent NULL key,
// which would make the join emit no matches instead of failing.
var errNilHashKey = &ExecError{Code: "XX000", Message: "executor: hash join key expression is nil"}

// mergedKeySlot builds a VirtualSlot that presents the merged
// (left+right) column space for hash-key evaluation. realSlot
// contributes realWidth columns; the other nullWidth columns are NULL.
// realOnLeft=true means realSlot occupies indices [0, realWidth).
// The returned slot satisfies SlotView and is valid until the next
// probe/build pull (the realSlot source must outlive it).
func mergedKeySlot(realSlot TupleSlot, realWidth, nullWidth int, realOnLeft bool) *VirtualSlot {
	total := realWidth + nullWidth
	nullRow := make(Row, nullWidth)
	nullSlot := SlotFromRow(nil, nullRow)
	var sources []TupleSlot
	cols := make([]virtualCol, total)
	if realOnLeft {
		sources = []TupleSlot{realSlot, nullSlot}
		for i := 0; i < realWidth; i++ {
			cols[i] = virtualCol{sourceIdx: 0, sourceCol: int16(i)}
		}
		for i := 0; i < nullWidth; i++ {
			cols[realWidth+i] = virtualCol{sourceIdx: 1, sourceCol: int16(i)}
		}
	} else {
		sources = []TupleSlot{nullSlot, realSlot}
		for i := 0; i < nullWidth; i++ {
			cols[i] = virtualCol{sourceIdx: 0, sourceCol: int16(i)}
		}
		for i := 0; i < realWidth; i++ {
			cols[nullWidth+i] = virtualCol{sourceIdx: 1, sourceCol: int16(i)}
		}
	}
	return &VirtualSlot{sources: sources, cols: cols}
}

// mergedKeySlotCache holds one hoisted merged-key VirtualSlot together
// with the shape it was built for (M0127-P0.1; design
// leftdeep-joins/05 §3, stage E2). The build and probe loops call
// rebind once per row; in steady state that swaps a single interface
// word inside slot.sources and allocates nothing, where the previous
// per-row mergedKeySlot call allocated five objects.
type mergedKeySlotCache struct {
	slot       *VirtualSlot
	realWidth  int
	nullWidth  int
	realOnLeft bool
	realIdx    int // position of the real source inside slot.sources
}

// rebind returns the cached slot presenting realSlot in the merged
// (left+right) column space. It rebuilds only when the requested shape
// differs from the cached one. Child schemas fix the widths at Open, so
// the rebuild fires at most once per operator in practice — the build
// loops' `width == 0 && len(row) > 0` first-row fallback (an empty child
// schema) is the only case that can change the shape mid-loop, and it
// can fire only once.
//
// The returned slot is valid until the next rebind on the same cache;
// like the slot mergedKeySlot returned before, it must not be retained
// past the key evaluation it was built for.
func (c *mergedKeySlotCache) rebind(realSlot TupleSlot, realWidth, nullWidth int, realOnLeft bool) *VirtualSlot {
	if c.slot == nil || c.realWidth != realWidth || c.nullWidth != nullWidth || c.realOnLeft != realOnLeft {
		c.slot = mergedKeySlot(realSlot, realWidth, nullWidth, realOnLeft)
		c.realWidth, c.nullWidth, c.realOnLeft = realWidth, nullWidth, realOnLeft
		c.realIdx = 1
		if realOnLeft {
			c.realIdx = 0
		}
		return c.slot
	}
	c.slot.sources[c.realIdx] = realSlot
	return c.slot
}

// lazyHashInsertDatum inserts a build row keyed by keyDatum into whichever of
// the two tables buildLazyHashTable selected (M0127-P0.3, 05 §4 stage E3).
//
// keyDatum is never NULL here: both build loops skip a NULL key before calling
// (that is what the `ok` return of evalHashKeyDatumSlot means), so a
// datumToInt64Key miss really does mean "an integer-typed key produced a
// non-integer datum" and not "this row has no key".
func (o *joinOp) lazyHashInsertDatum(keyDatum Datum, row Row) {
	if o.lazyHashIsInt {
		if ik, ok := datumToInt64Key(keyDatum); ok {
			if o.lazyIntHash == nil {
				o.lazyIntHash = make(map[int64][]Row)
			}
			o.lazyIntHash[ik] = append(o.lazyIntHash[ik], row)
			return
		}
		o.demoteIntHash()
	}
	if o.lazyHash == nil {
		o.lazyHash = make(map[string][]Row)
	}
	sk := datumKey(keyDatum)
	o.lazyHash[sk] = append(o.lazyHash[sk], row)
}

// spillKeyOfDatum canonicalises a build key Datum into the form the hash
// table is keyed by, so a spilled inner row can be re-filed on reload without
// re-evaluating the build key expression (E-14; spill.go's keyed-frame
// header). It mirrors lazyHashInsertDatum's lane choice EXACTLY, including
// the int-lane fallback: a datum the int64 lane cannot represent is filed
// under datumKey, which is the same string demoteIntHash would have produced
// for it. The two must agree — a disagreement files a reloaded row in a
// bucket no probe visits, which is a silent lost-rows bug, not a slow one.
func (o *joinOp) spillKeyOfDatum(keyDatum Datum) spillRowKey {
	if o.lazyHashIsInt {
		if ik, ok := datumToInt64Key(keyDatum); ok {
			return spillIntKey(ik)
		}
	}
	return spillStrKey(datumKey(keyDatum))
}

// lazyHashInsertKeyed files a reloaded row under a canonical key recovered
// from its spill frame, rather than from a key Datum.
//
// The lane the key was WRITTEN in and the lane the table is in NOW can differ:
// a build that demoted mid-flight (demoteIntHash) spilled int-lane keys before
// the demotion and is a string table afterwards. That case is handled by the
// same conversion demoteIntHash performs — canonicalNumericKey(ik, 0) — which
// its own comment establishes is exact.
//
// The reverse (a string key arriving at an int table) cannot happen: the table
// only ever leaves the int lane, never returns to it. It is still handled,
// by demoting, because "cannot happen" is how rows get lost silently.
func (o *joinOp) lazyHashInsertKeyed(k spillRowKey, row Row) {
	switch k.tag {
	case spillKeyInt:
		if o.lazyHashIsInt {
			if o.lazyIntHash == nil {
				o.lazyIntHash = make(map[int64][]Row)
			}
			o.lazyIntHash[k.i] = append(o.lazyIntHash[k.i], row)
			return
		}
		if o.lazyHash == nil {
			o.lazyHash = make(map[string][]Row)
		}
		sk := canonicalNumericKey(k.i, 0)
		o.lazyHash[sk] = append(o.lazyHash[sk], row)
	case spillKeyStr:
		if o.lazyHashIsInt {
			o.demoteIntHash()
		}
		if o.lazyHash == nil {
			o.lazyHash = make(map[string][]Row)
		}
		o.lazyHash[k.s] = append(o.lazyHash[k.s], row)
	}
}

// demoteIntHash abandons the int64 representation mid-build and re-keys
// everything inserted so far into the general string table.
//
// This is the safety net under the planner's static type decision: the plan
// says both key columns are machine integers, so every key datum should be
// int64-representable, but a type is a promise about a column and the executor
// deals in datums. Rather than have a broken promise silently drop rows (an
// int64-only table cannot hold a key it cannot represent), the build degrades
// to the always-correct representation and continues.
//
// The re-key is exact rather than approximate: datumKey(KindInt(v)) is
// canonicalNumericKey(v, 0) by construction, which is the same canonical form
// this rebuild produces, so a row inserted before the demotion lands under the
// identical string key as one inserted after it.
func (o *joinOp) demoteIntHash() {
	o.lazyHashIsInt = false
	if o.lazyIntHash == nil {
		return
	}
	if o.lazyHash == nil {
		o.lazyHash = make(map[string][]Row, len(o.lazyIntHash))
	}
	for ik, rows := range o.lazyIntHash {
		sk := canonicalNumericKey(ik, 0)
		o.lazyHash[sk] = append(o.lazyHash[sk], rows...)
	}
	o.lazyIntHash = nil
}

func (o *joinOp) joinPredicateMatch(row Row) (bool, error) {
	if o.plan.Predicate == nil {
		return true, nil
	}
	// Compiled, as joinPredicateMatchSlot evaluates the hash residual
	// (M0127-PS6.1): the interpreted evalExpr boxed the row into a fresh
	// interface and walked the tree for every candidate pair — a third of
	// TPC-DS Q35, whose nested loop filters 5.7 M pairs (slice 45).
	if !o.predCompiled {
		o.predExprs = o.predExprs[:0]
		o.predIdx = o.predExprs.buildExpr(o.plan.Predicate)
		o.predCompiled = true
	}
	o.predSlot.row = row
	v, err := evalFastExpr(o.predExprs, o.predIdx, &o.predSlot, o.ctx)
	o.predSlot.row = nil
	if err != nil {
		return false, err
	}
	ok := !v.IsNull() && v.Kind == KindBool && v.BoolValue()
	if !ok && o.joinFilterRemoved != nil {
		*o.joinFilterRemoved++
		if o.probeQual != nil && o.probeFilterRemoved != nil {
			pv, err := evalExpr(o.probeQual, row, o.ctx)
			if err != nil {
				return false, err
			}
			if pv.IsNull() || pv.Kind != KindBool || !pv.BoolValue() {
				*o.probeFilterRemoved++
			}
		}
	}
	return ok, nil
}

// joinPredicateMatchSlot evaluates plan.Predicate against a slot
// (typically o.lazyVirtualOut). Caller must update the source-slot
// .row fields before invocation.
// M0127-P2.2 narrowed the expression from `plan.Predicate` to `execResidual`:
// a conjunct the hash key already enforces must not be re-evaluated per match.
// The narrowing is exactly the set of pairs the key encoding folded in
// (planner.Join.ExecHashKeyPlan), so a pair the planner declined as not
// hash-safe still gets its per-match check — which is why this is a pure
// saving and not a semantic change.
// M0127-PS6.1 (05 §6, stage E5) evaluates it through the compiled slab. The
// !execCompiled arm is not defensive noise: newJoinOp fills execResidual
// directly, so a joinOp that reached a residual check without an Open-time
// initExecKeys would otherwise read execResidualNode's zero value — a valid
// slab index into an empty slab.
func (o *joinOp) joinPredicateMatchSlot(slot SlotView) (bool, error) {
	if o.execResidual == nil {
		return true, nil
	}
	if !o.execCompiled {
		o.compileExecExprs()
	}
	v, err := evalFastExpr(o.execExprs, o.execResidualNode, slot, o.ctx)
	if err != nil {
		return false, err
	}
	ok := !v.IsNull() && v.Kind == KindBool && v.BoolValue()
	if !ok && o.joinFilterRemoved != nil {
		*o.joinFilterRemoved++
		if err := attributeProbeReject(o.probeQual, o.probeFilterRemoved, slot, o.ctx); err != nil {
			return false, err
		}
	}
	return ok, nil
}

// M0127-P1.1's probe-side slot chaining is unconditional. It shipped behind
// GOOPG_JOIN_SLOT_CHAIN (default on; `=off` forced the pre-P1.1 seam that
// flattened the probe child's slot into a Row on every pull). M0147-0035
// retired the switch: no gate, CI or bench script ever set it, and the copy
// path stays reachable as the fallback for probe children whose slot cannot
// be chained (TestProbeChainOuterOnlyWidthFallback).

// ensureLazyVirtual lazily builds the persistent VirtualSlot used
// by nextLazy to emit joined rows without per-match concat. Source
// order depends on BuildLeft so plan.Output()'s left++right column
// layout is preserved.
func (o *joinOp) ensureLazyVirtual() {
	if o.lazyVirtualOut != nil {
		return
	}
	leftSchema := o.left.Schema()
	rightSchema := o.right.Schema()
	o.lazyBuildSlot = SlotFromRow(nil, nil)
	o.lazyProbeSlot = SlotFromRow(nil, nil)
	o.lazyOuterOnlySlot = SlotFromRow(o.schema, nil)
	// M0127-P1.1: the Semi/Anti emit slot has the probe as its only
	// source, so its column map is the identity over o.schema (which
	// Join.Output() derives from Left for those two types — the probe
	// side, by the buildLazyHashTable contract).
	outerCols := make([]virtualCol, len(o.schema))
	for i := range outerCols {
		outerCols[i] = virtualCol{sourceIdx: 0, sourceCol: int16(i)}
	}
	o.lazyOuterOnlyOut = NewVirtualSlot(o.schema,
		[]TupleSlot{o.lazyProbeSlot}, outerCols)
	cols := make([]virtualCol, 0, o.lazyLW+o.lazyRW)
	if o.plan.BuildLeft {
		// Output is left ++ right; build side is left → sources
		// [build, probe], cols (0,*) ++ (1,*).
		_ = leftSchema
		_ = rightSchema
		for i := 0; i < o.lazyLW; i++ {
			cols = append(cols, virtualCol{sourceIdx: 0, sourceCol: int16(i)})
		}
		for i := 0; i < o.lazyRW; i++ {
			cols = append(cols, virtualCol{sourceIdx: 1, sourceCol: int16(i)})
		}
		o.lazyVirtualOut = NewVirtualSlot(o.schema,
			[]TupleSlot{o.lazyBuildSlot, o.lazyProbeSlot}, cols)
		// BuildLeft → the probe is the RIGHT side, at sources[1].
		o.lazyProbeSrcIdx, o.lazyProbeWidth = 1, o.lazyRW
		return
	}
	// !BuildLeft: probe is left, build is right → sources
	// [probe, build].
	for i := 0; i < o.lazyLW; i++ {
		cols = append(cols, virtualCol{sourceIdx: 0, sourceCol: int16(i)})
	}
	for i := 0; i < o.lazyRW; i++ {
		cols = append(cols, virtualCol{sourceIdx: 1, sourceCol: int16(i)})
	}
	o.lazyVirtualOut = NewVirtualSlot(o.schema,
		[]TupleSlot{o.lazyProbeSlot, o.lazyBuildSlot}, cols)
	o.lazyProbeSrcIdx, o.lazyProbeWidth = 0, o.lazyLW
}

// bindProbe points the join's output composition at the probe child's
// current slot (M0127-P1.1; design leftdeep-joins/05 §2, stage E1).
//
// Steady state writes one interface word into lazyVirtualOut.sources and
// copies nothing. One condition falls back to the pre-P1.1 copy through
// lazyProbeSlot, so the seam can never be the reason a row is wrong (the
// other, the GOOPG_JOIN_SLOT_CHAIN=off kill switch, was retired by
// M0147-0035):
//
//   - the child's slot is narrower than the columns lazyVirtualOut reads
//     from it. That is the F7 type-change fallback in its observable
//     form: what matters about "the child returned a different slot" is
//     only whether the new slot can still serve the composed shape.
//     (A WIDER slot needs no fallback — the extra columns are simply
//     never addressed, exactly as the flattened Row's were not.)
//
// The returned bool reports whether chaining took effect; Semi/Anti uses
// it to pick between the chained and the copied outer-only emit slot.
//
// Aliasing the child's storage is safe only because nextLazy pulls a new
// probe row after draining every match of the previous one. Nothing in
// the type system enforces that, so assert it here rather than trust it
// (bundle 02 §2.4's honesty note).
func (o *joinOp) bindProbe(probeSlot TupleSlot) (bool, error) {
	if o.lazyActive {
		return false, &ExecError{Code: "XX000", Message: "join probe rebound while matches were still draining"}
	}
	if probeSlot != nil && probeSlot.Width() >= o.lazyProbeWidth {
		o.lazyVirtualOut.sources[o.lazyProbeSrcIdx] = probeSlot
		o.lazyProbeSrc = probeSlot
		return true, nil
	}
	o.lazyProbeSlot.row = slotRow(probeSlot)
	o.lazyVirtualOut.sources[o.lazyProbeSrcIdx] = o.lazyProbeSlot
	o.lazyProbeSrc = o.lazyProbeSlot
	return false, nil
}

// rowWithMarks is what a semi join returns for LockRows: the outer row and the
// junk columns of the inner row that it was found with.
func rowWithMarks(outer, inner Row, marks []int) Row {
	out := make(Row, 0, len(outer)+len(marks))
	out = append(out, outer...)
	for _, at := range marks {
		out = append(out, inner[at])
	}
	return cloneRowOwned(out)
}

// outerOnlyEmit returns the Semi/Anti emit slot for the probe row bound
// by bindProbe. chained reports bindProbe's verdict for the INNER
// composition; the outer-only slot needs the STRICTER width test because
// here the probe slot is the whole emitted tuple, so its width is the
// tuple's width. Pre-P1.1 an over-wide probe child emitted all of its
// columns (slotRow handed the full Row to lazyOuterOnlySlot) — chaining
// would silently narrow that to len(o.schema). P1.1 rewrites the seam, not
// the semantics, so a width mismatch takes the copy and keeps the old
// shape; a later stage may narrow it deliberately.
func (o *joinOp) outerOnlyEmit(probeSlot TupleSlot, chained bool) TupleSlot { //nolint:ireturn
	if chained {
		if probeSlot.Width() == len(o.schema) {
			o.lazyOuterOnlyOut.sources[0] = probeSlot
			return o.lazyOuterOnlyOut
		}
		o.lazyOuterOnlySlot.row = slotRow(probeSlot)
		return o.lazyOuterOnlySlot
	}
	// bindProbe already flattened the child's slot into lazyProbeSlot —
	// reuse that Row rather than materialise the child a second time.
	o.lazyOuterOnlySlot.row = o.lazyProbeSlot.row
	return o.lazyOuterOnlySlot
}

func (o *joinOp) Next() (TupleSlot, error) {
	// M0036 lazy output: yield joined rows on demand.
	if o.lazyProbe != nil {
		return o.nextLazy()
	}
	// M0127-P4.1: so does the merge join, from its own state machine.
	if o.mergeStream != nil {
		return o.nextMerge()
	}
	// M0127-P4.3: and so does the nested loop.
	if o.nlStream != nil {
		return o.nextNL()
	}
	// M0127-P4.4: and so does LATERAL, which was the last one left. Every arm
	// of this switch now streams, so there is no array tail below it — a
	// joinOp that reached Next with no stream at all never opened, and EOF is
	// the only honest answer.
	if o.latStream != nil {
		return o.nextLateral()
	}
	return nil, EOF
}

// nextLazy yields one joined row at a time for lazy hash joins.
//
// M0071-0014 Stage D-2: per-match concatRows is replaced by
// VirtualSlot composition. lazyBuildSlot.row / lazyProbeSlot.row
// are overwritten in place; predicate eval reads via
// joinPredicateMatchSlot. The plan-emit Schema is preserved by
// the cols mapping in ensureLazyVirtual (BuildLeft swaps source
// order).
func (o *joinOp) nextLazy() (TupleSlot, error) {
	// M0054-0005b: reuse the operator's per-Open null padding rows
	// instead of allocating per call.
	if o.lazyNullLeft == nil || len(o.lazyNullLeft) != o.lazyLW {
		o.lazyNullLeft = nullRow(o.lazyLW)
	}
	if o.lazyNullRight == nil || len(o.lazyNullRight) != o.lazyRW {
		o.lazyNullRight = nullRow(o.lazyRW)
	}
	// M0127-P4.2 (07 §3): the null padding an unmatched PROBE row is emitted
	// against is the BUILD side's, which is the right side only in the default
	// orientation. Naming it after its role rather than its side is what lets
	// RIGHT (build on the left, probe the preserved right) reuse the LEFT fill
	// path unchanged.
	nullBuild := o.lazyNullRight
	if o.hashBuildIsLeft() {
		nullBuild = o.lazyNullLeft
	}
	o.ensureLazyVirtual()
	// M0127-P2.2: same lazy guard the build loops use — a probe-only unit
	// test reaches nextLazy without ever running Open's key resolution.
	o.ensureExecKeys()
	// Cancellation: cheap ctx check per Next() call so a long
	// probe-only join responds promptly to CancelRequest.
	// (M0058-0005.)
	if o.ctx != nil && o.ctx.Ctx != nil {
		if err := o.ctx.Ctx.Err(); err != nil {
			return nil, statementCanceled(err)
		}
	}
	// M0122-0011: `x NOT IN (subquery)` three-valued-NULL semantics
	// collapse to one of two constants, independent of x, whenever
	// the subquery side is empty or contains a NULL — real per-row
	// hash probing would give the wrong answer in both cases (see
	// the Join.NullAware doc comment), so short-circuit instead:
	//   - subquery produced zero rows: `x NOT IN ()` is TRUE for
	//     every x (even NULL x) — emit every probe row unconditionally.
	//   - subquery produced a NULL key: `x NOT IN (...)` is
	//     NULL/false for every x — emit nothing.
	if o.plan.Type == optimizer.JoinTypeAnti && o.plan.NullAware {
		if o.antiBuildHasNull {
			return nil, EOF
		}
		if o.antiBuildRows == 0 {
			probeSlot, err := o.pullProbe()
			if err == EOF {
				return nil, EOF
			}
			if err != nil {
				return nil, err
			}
			// M0127-P1.1: same chained seam as the main loop — this
			// branch emits the probe row untouched, which is exactly
			// what outerOnlyEmit composes.
			chained, err := o.bindProbe(probeSlot)
			if err != nil {
				return nil, err
			}
			if err := o.finishProbe(); err != nil {
				return nil, err
			}
			o.lazyProbeSrc = nil
			return o.outerOnlyEmit(probeSlot, chained), nil
		}
	}
	for {
		// Continue serving matches from current probe row. Apply
		// the full join Predicate per emitted row — hash matching
		// only checks LeftKey=RightKey, but the planner may have
		// ANDed extra residual conjuncts onto the Predicate via
		// pushOneConjunct (e.g. TPC-H Q9's `ps_partkey=l_partkey`
		// pushed onto the part-join). Without the post-hash filter
		// those extras are silently dropped and the join over-emits.
		for o.lazyActive && o.lazyMatchIdx < len(o.lazyMatches) {
			mi := o.lazyMatchIdx
			m := o.lazyMatches[mi]
			o.lazyMatchIdx++
			o.lazyBuildSlot.row = m
			// M0127-P1.1: the probe source stays bound from bindProbe
			// for the whole drain of this probe row — no per-match
			// re-binding, and no flattened Row to re-bind from.
			ok, err := o.joinPredicateMatchSlot(o.lazyVirtualOut)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			// M0146-0005dj: PG's JOIN_RIGHT_SEMI / JOIN_RIGHT_ANTI arms of
			// HJ_SCAN_BUCKET. A build row already matched is skipped; a new
			// match is marked, and RIGHT SEMI emits the build row alone while
			// RIGHT ANTI emits nothing (its sweep emits the unmarked rows).
			if o.plan.InnerUnique {
				o.lazyMatchIdx = len(o.lazyMatches) // single_match
			}
			if o.plan.Type.IsRightSemiAnti() {
				if mi < len(o.lazyMatchedCur) {
					if o.lazyMatchedCur[mi] {
						continue
					}
					o.lazyMatchedCur[mi] = true
				}
				if o.plan.Type == optimizer.JoinTypeRightAnti {
					continue
				}
				if marks := o.plan.InnerMarks(); len(marks) > 0 {
					if err := o.finishProbe(); err != nil {
						return nil, err
					}
					return SlotFromRow(o.schema, rowWithMarks(m, slotRow(o.lazyProbeSrc), marks)), nil
				}
				return o.buildOnlyEmit(m), nil
			}
			o.lazyProbeMatched = true
			// M0127-P4.2 (07 §3): PG's HeapTupleHeaderSetMatch — the build
			// tuple is marked here, AFTER the residual predicate, because a
			// hash-key hit that the residual rejects is not a match and must
			// not suppress the row from the RIGHT/FULL sweep.
			if mi < len(o.lazyMatchedCur) {
				o.lazyMatchedCur[mi] = true
			}
			// M0118-0009 (eval-plan-qual): stamp the matched build row's heap
			// ctid onto the emitted slot so a downstream LockRows can recover
			// the TID of a locked relation on the build side (whose scan was
			// drained + closed at Open). Materialises the composed row only in
			// this rare FOR-UPDATE path; the hot path returns the shared
			// VirtualSlot untouched.
			if o.preserveBuildSide && mi < len(o.lazyMatchCTIDs) && o.lazyMatchCTIDs[mi].hasCTID {
				ms := o.lazyVirtualOut.Materialize()
				ms.hasCTID = true
				ms.ctidBlock = uint32(o.lazyMatchCTIDs[mi].ptr.Block)
				ms.ctidOff = o.lazyMatchCTIDs[mi].ptr.Offset
				return ms, nil
			}
			return o.lazyVirtualOut, nil
		}
		if o.lazyActive {
			// Exhausted every hash-bucket candidate for this probe row
			// without any of them passing the residual Predicate (the
			// hash key matched, but a residual conjunct like
			// `attnum = conkey[1]` didn't). The len(matches)==0 branch
			// below only covers the hash-level miss, not this
			// predicate-level one, so without this check the outer row
			// is silently dropped instead of null-padded.
			o.lazyActive = false
			if o.fillProbeSide() && !o.lazyProbeMatched {
				// The probe source is still bound to this row; only
				// the build side changes to the NULL padding.
				o.lazyBuildSlot.row = nullBuild
				o.lazyProbeSrc = nil
				return o.lazyVirtualOut, nil
			}
		}
		// Pull next probe row. M0127-P4.2: once the probe has reported EOF the
		// sweep returns one row per Next() call, and each of those calls
		// re-enters here — the latch is what keeps it from pulling an
		// exhausted operator again (an Operator's post-EOF behaviour is not
		// part of its contract).
		var probeSlot TupleSlot
		var err error
		if o.probeEOF || o.parallelSkipProbe {
			err = EOF
		} else {
			probeSlot, err = o.pullProbe()
		}
		if err == EOF {
			if !o.probeEOF {
				// A Parallel Hash fill-build join sweeps the shared table once,
				// in the last participant to finish probing.
				o.parallelSweeps = o.parallelFillDetach()
			}
			o.probeEOF = true
			// M0127-P4.2 (07 §3): PG's HJ_FILL_INNER_TUPLES. This batch's
			// build side is still resident, so sweep its unmatched rows
			// BEFORE the next batch overwrites the table (06 §2.5).
			if o.fillBuildSide() && o.parallelSweeps {
				if s := o.fillSweepNext(); s != nil {
					return s, nil
				}
			}
			// M0127-P3.2 (06 §2.3): PG's HJ_NEED_NEW_BATCH. The probe stream
			// ending means this batch is done, not that the join is — load
			// the next batch's build side and replay its saved probe rows.
			if o.batches != nil && o.parallelFill != nil && !o.parallelSweeps {
				// M0146-0095: a Parallel Hash join that fills its build
				// side runs its later batches in the participant that
				// claimed the sweep, over every participant's probe rows
				// (handed over at detach). This one has nothing left to do.
				o.batches.close()
			} else if o.batches != nil {
				more, berr := o.batches.nextBatch(o)
				if berr != nil {
					return nil, berr
				}
				if more {
					o.probeEOF = false
					o.fillSweepReset()
					continue
				}
				// Release the files as soon as the last batch drains, but
				// keep the state itself: Close() is what retires it, and the
				// counters are what EXPLAIN reads (P3.5). E-09b: nextBatch
				// already dropped the hold on the last batch's shared table
				// when it found nothing left, so nothing is still resident
				// here — the NULL-key sweep below reads fillNullBuild only.
				o.batches.close()
			}
			// The NULL-keyed build rows belong to no batch, so they are swept
			// exactly once, after the last one.
			if o.fillBuildSide() {
				if s := o.fillNullKeyNext(); s != nil {
					return s, nil
				}
			}
			return nil, EOF
		}
		if err != nil {
			return nil, err
		}
		// A replayed outer row re-checks its batch (PG rule 3,
		// nodeHashjoin.c:1172-1202): a doubling since it was saved may have
		// pushed it past the current batch. The stored hash settles it
		// without evaluating a key expression.
		if bs := o.batches; bs != nil && bs.replaying {
			routed, rerr := bs.routeProbeRow(bs.replayHash, slotRow(probeSlot))
			if rerr != nil {
				return nil, rerr
			}
			if routed {
				continue
			}
		}
		// M0127-P1.1 (05 §2, stage E1): bind the child's slot as the
		// probe source instead of flattening it with slotRow.
		chained, err := o.bindProbe(probeSlot)
		if err != nil {
			return nil, err
		}
		// M0126-0003 0b: evaluate the probe key against a
		// VirtualSlot over {probeSlot, nullOtherSide} instead
		// of copying into a merged key Row.
		//
		// realWidth must match the probe side's width:
		//   BuildLeft=true  → probe is right side → realWidth=lazyRW
		//   BuildLeft=false → probe is left side  → realWidth=lazyLW
		var keySlot *VirtualSlot
		if o.plan.BuildLeft {
			keySlot = o.lazyProbeKeySlot.rebind(probeSlot, o.lazyRW, o.lazyLW, false)
		} else {
			keySlot = o.lazyProbeKeySlot.rebind(probeSlot, o.lazyLW, o.lazyRW, true)
		}
		// M0127-PS6.1: the compiled node index, not the planner.Expr.
		probeKeyNode := o.probeKeyNodes[0]
		var key string // used only by the string path + the CTID lookup
		var ok bool
		var matches []Row
		// M0127-P4.2: the int lane never materialises `key`, so the matched
		// bitmap needs the int64 it looked up under.
		var matchIntKey int64
		var haveIntKey bool
		if o.multiKey() {
			// M0127-P2.2 (05 §5, stage E4): every equi-pair is in the key, so
			// a column the qual placement pinned to a constant no longer
			// collapses the bucket space — and the conjuncts folded into the
			// key are gone from execResidual, which is what makes the
			// all-equijoin join do zero interpreted work per match.
			// M0127-P4.2: a fill-build join needs the key materialised for
			// the same reason FOR UPDATE does — its parallel map is keyed
			// alongside lazyHash.
			matches, key, ok, err = o.compositeProbeMatches(keySlot, o.preserveBuildSide || o.buildMatchTracked())
			if err != nil {
				return nil, err
			}
		} else if o.lazyHashIsInt {
			// int64 fast-path: hash the probe key as an int64 (no per-row
			// string alloc). A probe key that isn't int64-representable
			// cannot equal any (all-int64) build key → no match.
			kd, kok, kerr := o.probeIntKeyDatum(probeKeyNode, probeSlot, keySlot)
			if kerr != nil {
				return nil, kerr
			}
			ok = kok
			if kok {
				// M0127-P3.2: route before looking up. A probe row belonging
				// to a later batch can never match the resident one (equal
				// keys hash equal, so they batch together), and the lookup
				// would be a wasted map probe on the majority of rows while
				// batch 0 is being probed.
				if bs := o.batches; bs != nil && bs.nbatch > 1 {
					if err := o.finishProbe(); err != nil {
						return nil, err
					}
					routed, rerr := bs.routeProbeRow(joinBatchHash(kd), slotRow(probeSlot))
					if rerr != nil {
						return nil, rerr
					}
					if routed {
						continue
					}
				}
				if ik, iok := datumToInt64Key(kd); iok {
					matches = o.intProbeRows(ik)
					matchIntKey, haveIntKey = ik, true
				}
			}
		} else {
			// Assign the OUTER key: the preserveBuildSide CTID lookup
			// below reads o.lazyHashCTID[key], so a shadowing inner
			// declaration would leave it empty for FOR UPDATE joins.
			key, ok, err = o.evalHashKeySlot(probeKeyNode, o.probeKeyForm[0], keySlot)
			if err != nil {
				return nil, err
			}
			// M0127-P3.2: `key` IS the canonical form joinBatchHash hashes,
			// so the string lane routes without re-deriving anything.
			if bs := o.batches; ok && bs != nil && bs.nbatch > 1 {
				if err := o.finishProbe(); err != nil {
					return nil, err
				}
				routed, rerr := bs.routeProbeRow(hashKeyString(key), slotRow(probeSlot))
				if rerr != nil {
					return nil, rerr
				}
				if routed {
					continue
				}
			}
			matches = o.lazyHash[key]
		}
		if !ok {
			matches = nil
		}
		// M0061-0001: Semi / Anti emit just the probe row at most
		// once. NULL probe key never matches (`ok == false`):
		//   - Semi: skip the probe row (no match).
		//   - Anti: keep the probe row (matches PostgreSQL
		//     `NOT EXISTS` semantics — equality cannot be true).
		//
		// M0122-0011: NullAware Anti (NOT IN) is the one exception —
		// a NULL outer/probe value means `x IN (non-empty subquery)`
		// evaluates to NULL, so `NOT IN` is NULL too and the row is
		// excluded, not kept. The build-empty/build-has-NULL cases
		// were already short-circuited above this loop, so reaching
		// here means the subquery is non-empty and NULL-free.
		if !ok && o.plan.Type == optimizer.JoinTypeAnti && o.plan.NullAware {
			continue
		}
		//
		// M0071-0009: hash matches are necessary but not
		// sufficient — the planner may have lifted residual
		// non-equi conjuncts (e.g. Q21's
		// `l3.l_suppkey <> l1.l_suppkey`) onto the join Predicate
		// (M0062-0005). Without
		// re-evaluating the Predicate per match, Anti silently
		// over-excludes (every l1 self-matches a late l3 hash
		// entry where l3=l1, so the residual is essential to
		// distinguish self-match from a different-supplier
		// match). This was Q21's silent-FN root cause: 0 rows vs
		// canonical ~411.
		//
		// Walk matches and apply Predicate; treat a "match" as
		// hash match AND Predicate=TRUE. The slot composition
		// already covers both Semi/Anti and INNER predicate eval
		// — re-bind the build slot per candidate match.
		if o.plan.Type == optimizer.JoinTypeSemi || o.plan.Type == optimizer.JoinTypeAnti {
			anyMatch := false
			if ok && len(matches) > 0 {
				// C32: the residual reads the probe row beyond its keys.
				if err := o.finishProbe(); err != nil {
					return nil, err
				}
				// Probe source already bound by bindProbe.
				for _, m := range matches {
					o.lazyBuildSlot.row = m
					pok, err := o.joinPredicateMatchSlot(o.lazyVirtualOut)
					if err != nil {
						return nil, err
					}
					if pok {
						anyMatch = true
						break
					}
				}
			}
			if o.plan.Type == optimizer.JoinTypeSemi {
				if !anyMatch {
					continue
				}
				if marks := o.plan.InnerMarks(); len(marks) > 0 {
					row := rowWithMarks(slotRow(o.lazyProbeSrc), o.lazyBuildSlot.row, marks)
					o.lazyProbeSrc = nil
					return SlotFromRow(o.schema, row), nil
				}
				o.lazyProbeSrc = nil
				return o.outerOnlyEmit(probeSlot, chained), nil
			}
			// Anti: keep iff no match passed the predicate.
			if anyMatch {
				continue
			}
			// C32: the emitted row must be complete.
			if err := o.finishProbe(); err != nil {
				return nil, err
			}
			o.lazyProbeSrc = nil
			return o.outerOnlyEmit(probeSlot, chained), nil
		}
		if len(matches) == 0 {
			if o.fillProbeSide() {
				// The preserved side is the PROBE side: emit the row with
				// the build side null-padded. The probe source is already
				// bound; virtualOut composes the two in plan order.
				if err := o.finishProbe(); err != nil {
					return nil, err
				}
				o.lazyProbeSrc = nil
				o.lazyBuildSlot.row = nullBuild
				return o.lazyVirtualOut, nil
			}
			// No matches and nothing to preserve — skip this probe row.
			// C32: the one exit that never finishes a deferred probe row —
			// PG never fetches past the hash key for it either.
			continue
		}
		// C32: the residual and the emitted row read the probe row beyond
		// its keys (PG's HJ_SCAN_BUCKET).
		if err := o.finishProbe(); err != nil {
			return nil, err
		}
		o.lazyMatches = matches
		// M0127-P4.2: hand the emit loop this bucket's matched bitmap so a
		// successful match is one indexed store. A join that fills neither
		// build side keeps lazyMatchedCur nil and pays nothing.
		if o.buildMatchTracked() {
			if haveIntKey {
				o.lazyMatchedCur = o.matchedIntBucket(matchIntKey, len(matches))
			} else {
				o.lazyMatchedCur = o.matchedStrBucket(key, len(matches))
			}
		}
		if o.preserveBuildSide {
			o.lazyMatchCTIDs = o.lazyHashCTID[key]
		}
		o.lazyMatchIdx = 0
		o.lazyProbeMatched = false
		o.lazyActive = true
		// Continue loop to yield first match.
	}
}

func (o *joinOp) Close() error {
	o.releaseBatches()
	o.closeMergeStream()
	o.closeNLStream()
	o.closeLateralStream()
	o.lazyHash = nil
	o.lazyIntHash = nil
	o.intProbe = intProbeIndex{}
	// EX3-02 Cut 1: drop the stratum-B arena with the table. A
	// shared-adopted arena is only dereferenced here (statement end
	// reclaims it); the serial arena is Released eagerly.
	// Cut 2: drop the stratum-D cell arena alongside it (always owned —
	// shared-adopted cells cannot exist, so this is unconditionally eager).
	o.releaseBuildBytes()
	o.releaseBuildCells()
	o.lazyProbe = nil
	o.firstProbe = nil
	o.lazyProbeSrc = nil
	o.lazyMatches = nil
	o.lazyMatchIdx = 0
	o.lazyActive = false
	// M0127-P4.2: the fill state is per-run, exactly like the hash table.
	o.lazyMatchedS = nil
	o.lazyMatchedI = nil
	o.lazyMatchedCur = nil
	o.fillNullBuild = nil
	o.fillNullIdx = 0
	o.probeEOF = false
	o.parallelFill = nil
	o.parallelProbing = false
	o.parallelSkipProbe = false
	o.parallelSweeps = false
	o.fillSweepReset()
	o.ctx = nil
	errL := o.left.Close()
	errR := o.right.Close()
	if errL != nil {
		return errL
	}
	return errR
}

func (o *joinOp) Schema() optimizer.Schema { return o.schema }

// BindLateralOuter forwards an enclosing lateral join's outer row to the
// leaves that reference it — both children, except the right side of a
// lateral join, which binds to its own left sibling (the planner's
// nodeReferencesOuter makes the same split). M0149-0062a.
func (o *joinOp) BindLateralOuter(slot SlotView) {
	if b, ok := asLateralBindable(o.left); ok {
		b.BindLateralOuter(slot)
	}
	if !o.plan.Lateral {
		if b, ok := asLateralBindable(o.right); ok {
			b.BindLateralOuter(slot)
		}
	}
}

// aggregateOp performs grouped aggregation in memory.
type aggregateOp struct {
	// retainOwned is set when the aggregate borrows its input scan's rows
	// (aggregateBorrowsScanRows): a value computed from a borrowed cell —
	// substr over an arena-backed text — can point into the scan's page
	// arena with ArenaID 0, which MaterializeArena cannot see, so retain
	// copies every string and bytes value it keeps. P0-E12.
	retainOwned bool

	plan   *optimizer.Aggregate
	child  Operator
	schema optimizer.Schema
	// gkVals is the hashed grouping loop's per-row scratch (M0145-0008f):
	// the group-key values are rebuilt for every input row but retained only
	// when the row founds a new group, so they live in a reused buffer
	// instead of a fresh slice per row. The sorted path keeps its own allocations: it holds the
	// previous row's key parts across rows (curParts).
	gkVals Row
	// aggLower / aggLowerSrc cache each aggregate's lower-cased name by
	// aggregate index (aggLowerName).
	aggLower    []string
	aggLowerSrc []string
	// gkBuf is the per-row group key, built in place by appendGroupKey so
	// the map lookup allocates nothing for a row of an existing group
	// (M0122-0012). It holds exactly setGroupKey's bytes.
	gkBuf []byte
	// gkForms are those of the grouping expressions in the group key: char(20)
	// 'x' and char(5) 'x' are one group. M0146.
	gkForms keyForms
	// slot is reused across emissions (review/260831 EO2-24).
	slot MaterializedSlot

	ctx  *Context
	rows []Row
	idx  int

	// Sorted aggregation streams (M0122-0012 slice 44): sorted is set by Open
	// when the AGG_SORTED path applies, and Next then reads the child only up
	// to the end of the next group (nextSorted). sCur is the group being
	// accumulated; its per-column key parts are sCurKey[sCurEnds[i-1]:
	// sCurEnds[i]]. sEOF records the child's EOF.
	sorted   bool
	sCur     *groupRuntime
	sCurKey  []byte
	sCurEnds []int
	sEOF     bool
	// sFree is the last group's runtime, kept once it is finalized so the
	// next stream (a rescan) reuses it (M0122-0012 slice 87).
	sFree *groupRuntime
	// sKeyBuf is nextSorted's reused per-column key buffer (M0122-0012
	// slice 58): a row's group key is compared without allocating.
	sKeyBuf []byte

	// sharedUserStates supports PG aggregate state sharing: when multiple user-defined
	// aggregates have the same sfunc/stype and the same input, sfunc is called only
	// once per row and the state is shared. SharedStateSlot=-1 means no sharing. M0097-0035.
	sharedUserStates       []Datum
	sharedUserStateSet     []bool
	sharedUserStateVersion []int64 // which currentRowVersion last updated this slot
	currentRowVersion      int64   // incremented per input row

	// M0122-0012 C27: a multi-set aggregate evaluates each aggregate's
	// argument once per input row, not once per grouping set. aggArgRow is
	// the drain's current input row (1-based); aggArgSeen[i] == aggArgRow
	// means aggArgVal[i] is aggregate i's argument for that row.
	aggArgShare bool
	aggArgRow   int64
	aggArgSeen  []int64
	aggArgVal   []Datum

	// E-06 (EX4-03): compiled per-call transition expressions. Node
	// lists run parallel to plan.Aggs; extraNodes/orderNodes are
	// per-call lists. aggDeclined marks whole-call UserAgg declines
	// (shared transition machinery stays interpreted). Compiled once
	// per Open; the window helper (bare struct, never Opened) runs
	// interpreted via the idx<0 path.
	aggExprs       exprTreeSlab
	aggArgNodes    []int32
	aggFilterNodes []int32
	aggArg2Nodes   []int32
	aggExtraNodes  [][]int32
	aggOrderNodes  [][]int32
	aggWGOrderNodes [][]int32
	aggDeclined    []bool
	aggCompiled    bool
}

// rollupCloseOrder puts a sorted single rollup's groups in the order PG's
// one-pass AGG_SORTED emits them (nodeAgg.c agg_retrieve_direct): when the
// next input row changes a grouping column, every group whose set includes
// that column ends, the most detailed first, and the empty set's group ends
// with the input. closedAt[i] is the row that ended rows[i]'s group (0:
// still open at end of input, so it ends after row lastSeq); sets[setOf[i]]
// is its grouping set, whose length is its depth in the rollup.
//
// This is the order the column comparator in Open rebuilds — groups of one
// set close in input order, which for input sorted along the rollup is key
// order, and the groups that close together share their prefix, the longer
// set's group first — computed from two integers instead of key compares
// (M0122-0012 C23; it was ~9 % of TPC-DS Q67). The caller uses it only when
// no group was fed again after it closed, i.e. when the input really was
// grouped along the rollup.
func rollupCloseOrder(rows []Row, setOf, closedAt []int, sets [][]int, lastSeq int) []Row {
	end := func(i int) int {
		if closedAt[i] == 0 {
			return lastSeq + 1
		}
		return closedAt[i]
	}
	idxOf := make([]int, len(rows))
	for i := range idxOf {
		idxOf[i] = i
	}
	sort.SliceStable(idxOf, func(a, b int) bool {
		i, j := idxOf[a], idxOf[b]
		if ei, ej := end(i), end(j); ei != ej {
			return ei < ej
		}
		return len(sets[setOf[i]]) > len(sets[setOf[j]])
	})
	sorted := make([]Row, len(rows))
	for pos, i := range idxOf {
		sorted[pos] = rows[i]
	}
	return sorted
}

// groupRuntime is one accumulated output group: the GROUP BY key values, the
// functionally-determined passthrough columns, and one aggRuntime per
// AggregateCall. It used to be declared inside Open; it is package-level now
// (M0134-0001 S8) so the hash path and the sorted path can share the
// finalizeGroup emit step. groupValues[i] holds the value of GroupExprs[i] for
// this group (NULL for a column rolled up away at this grouping set level);
// setIdx identifies the grouping set that produced it.
type groupRuntime struct {
	setIdx          int // which grouping set produced this group
	groupValues     Row
	passthroughVals Row // values of functionally-determined passthrough columns
	aggs            []aggRuntime
	// closeSeq is the input row (1-based) whose key left this group behind
	// in a sorted rollup's drain; 0 while it is still the current group of
	// its set. Only a sorted single-rollup aggregate stamps it (see
	// rollupCloseOrder).
	closeSeq int
}

// floatSpecialKind encodes the IEEE 754 special-value state for
// sum/avg when float4/float8 inputs contain NaN or Infinity.
type floatSpecialKind int8

const (
	floatSpecialNone     floatSpecialKind = 0
	floatSpecialNaN      floatSpecialKind = 1 // NaN dominates all
	floatSpecialPosInf   floatSpecialKind = 2 // +Infinity
	floatSpecialNegInf   floatSpecialKind = 3 // -Infinity
)

// groupChunkGroups is how many groups a hash aggregate carves from one
// allocation of runtimes, states and key rows.
const groupChunkGroups = 32

type aggRuntime struct {
	json *jsonAggState // of json_agg and its relatives
	hasValue bool
	value    Datum
	// sum tracks INT-only running sums; numericSum tracks the
	// NUMERIC accumulator. Each aggregate-call uses exactly one
	// of them based on the first non-NULL argument's kind. The
	// two are not mixed within a single aggregate.
	sum        int64
	numericSum Datum
	count      int64
	// floatSpecial tracks NaN/Infinity state for sum/avg when float
	// inputs contain special IEEE 754 values (stored as KindString).
	// M0097-0053.
	floatSpecial floatSpecialKind
	distinct     map[string]struct{}
	// Extended aggregate accumulators (M0097-0007).
	boolResult bool   // for bool_and / bool_or / every
	intResult  int64  // for bit_and / bit_or / bit_xor
	strResult  string // for bit_and/bit_or/bit_xor's BIT(n) width tag
	// strAccum is string_agg's unordered accumulator. review/260831 EO2-1:
	// this used to be `strResult += delim + piece`, which reallocates and
	// recopies the whole accumulator per input row — O(n^2) bytes copied for
	// one group. Appending to a byte slice amortises the growth, and it holds
	// bytea mode's RAW bytes just as well as text mode's UTF-8 (finishAgg
	// renders bytea through byteaOutMode at the end either way).
	strAccum []byte
	// strFirstDelim is the delimiter that came with string_agg's first
	// unordered piece. PG's state keeps every piece's leading delimiter and
	// skips the first only when finishing (string_agg_finalfn's cursor), so
	// string_agg_combine joins two partial states with the SECOND state's
	// first delimiter; strAccum drops it, so it is kept here for the
	// combine phase (M0148-0001i).
	strFirstDelim string
	// arrayElems holds the accumulated element format-strings for
	// array_agg(expr); arrayElemNull[i] marks element i as NULL
	// (reserved — current applyAgg skips NULL inputs, so this is
	// always all-false in practice). finishAgg emits the standard
	// `{e1,e2}` text-array literal via formatTextArray, which the
	// libpqrcv `fetch_table_list` probe pipes back into
	// pg_get_publication_tables. M0103-0008 probe-survival.
	arrayElems    []string
	arrayElemNull []bool
	// arrayOfArrays marks array_agg over an ARRAY input
	// (array_agg_array_transfn): each arrayElems entry is a whole input
	// array's text and the result stacks them one dimension deeper;
	// arrayShape is the first input's dimension lengths, which every later
	// input must match. M0146-0033.
	arrayOfArrays bool
	arrayShape    []int
	// arrayElemKeys stores ORDER BY key values for array_agg(x ORDER BY y).
	// Each entry corresponds to arrayElems[i]; nil when no ORDER BY.
	arrayElemKeys [][]Datum
	// strElems/strDelims/strElemKeys are string_agg's deferred-concatenation
	// mode, used ONLY when the call carries its own ORDER BY (M0125-0019).
	// PostgreSQL sorts the transition inputs before running the transition
	// function (nodeAgg.c process_ordered_aggregate_single), so the delimiter
	// that separates two adjacent pieces is the *right-hand* row's own second
	// argument — which is only knowable after the sort. strAccum stays the
	// accumulator for the far more common unordered case.
	strElems    []string
	strDelims   []string
	strElemKeys [][]Datum
	// Variance accumulators (var_pop/var_samp/stddev_pop/stddev_samp).
	// Uses Youngs-Cramer algorithm for float inputs.
	floatSx float64 // running sum of values (Youngs-Cramer Sx)
	floatM2 float64 // running sum of squared deviations (Youngs-Cramer Sxx)
	// Exact integer accumulators for var_pop/var_samp/stddev on integer inputs.
	// When intExact is true, these hold exact values and finishAgg uses them
	// instead of the float Youngs-Cramer values. Matches PG's int4_accum/int8_accum.
	intExact bool
	intSx    *big.Int // Σx
	intSxx   *big.Int // Σx²
	// int2 / int4 input accumulates in 128-bit integers first, as PG's
	// int2_accum / int4_accum do (do_int128_accum, Int128AggState): x² < 2^62,
	// so neither sum can overflow. intSums folds them into intSx / intSxx for
	// every reader (M0122-0012 slice 67: two big.Int per group and a big.Int
	// multiply per row were most of TPC-DS Q39's stddev_samp accumulation).
	int128On bool
	sx128    int128
	sxx128   int128
	// Exact rational accumulators for var_pop/var_samp/stddev on numeric inputs.
	// When numericExact is true, these hold exact rational values matching PG's
	// numeric_accum path (which uses exact arithmetic, not floating point). M0097-0125.
	numericExact bool
	numericSx    *big.Rat // Σx (exact)
	numericSxx   *big.Rat // Σx² (exact)
	numericScale int      // largest input display scale
	// Regression accumulators for regr_*/covar_*/corr. M0097-0020.
	// Follows PostgreSQL's float8_regr_accum signature: first arg is y, second is x.
	regrN     int64   // count of non-NULL (x,y) pairs
	regrSumX  float64 // Σx
	regrSumY  float64 // Σy
	regrSumXX float64 // Σx²
	regrSumXY float64 // Σx*y
	regrSumYY float64 // Σy²
	// userState holds the running state for user-defined aggregates (CREATE AGGREGATE).
	// Initialized from initcond; updated by sfunc on each row.
	userState    Datum
	userStateSet bool // true once userState has been initialized
	// userNoTrans is nodeAgg's noTransValue for the combine phase: the
	// state came from a NULL INITCOND and no partial has been combined yet.
	userNoTrans bool
	// withinGroupElems accumulates per-row values for WITHIN GROUP (ORDER BY ...)
	// ordered-set aggregates (percentile_cont, percentile_disc, rank, dense_rank, mode).
	// Each entry is [sortKey0, sortKey1, ..., valueExpr]. M0097-0035.
	withinGroupElems [][]Datum
	// withinGroupDirectArg stores the "direct argument" (e.g. the fraction p in
	// percentile_cont(p)) evaluated from the first row of the group. M0097-0035.
	withinGroupDirectArg    Datum
	withinGroupDirectArgSet bool
	// withinGroupDirectArgs stores ALL direct args for multi-arg hypothetical-set aggregates
	// like rank(5,'AZZZZ',50) WITHIN GROUP (ORDER BY col1, col2, col3). Set alongside
	// withinGroupDirectArg; used for tuple comparison in rank/dense_rank/cume_dist/percent_rank.
	withinGroupDirectArgs []Datum
	// distinctUserAggRows holds per-row arg vectors for user-defined aggregates
	// with DISTINCT (and optional ORDER BY). Deferred to finishAgg for correct
	// multi-arg dedup and ORDER BY sort before sfunc calls. M0097-0035.
	distinctUserAggRows [][]Datum // inner: [sortKey0..., arg0, arg1, ...]
	// presortedSeen holds the argument keys a presorted DISTINCT user
	// aggregate has already transitioned in this group (M0148-0001j).
	presortedSeen map[string]struct{}
}

func newAggregateOp(plan *optimizer.Aggregate, child Operator) *aggregateOp {
	return &aggregateOp{plan: plan, child: child, schema: plan.Output(), gkForms: exprsKeyForms(plan.GroupExprs)}
}

// aggPlanUsesCTID reports whether an Aggregate plan evaluates any expression
// against its child slots that can observe the TID side-channel — i.e.
// whether any group key, aggregate argument, FILTER, ORDER BY / WITHIN GROUP
// key, or passthrough expression contains a *optimizer.CTIDExpr. Only the
// node's OWN expressions are scanned (never the child's): a ctid buried in
// the subtree below the sort is some other operator's concern. EX3-05 Cut A.
func aggPlanUsesCTID(p *optimizer.Aggregate) bool {
	if p == nil {
		return false
	}
	if exprTreeUsesCTID(p.GroupExprs...) || exprTreeUsesCTID(p.Passthrough...) {
		return true
	}
	for i := range p.Aggs {
		call := &p.Aggs[i]
		if exprTreeUsesCTID(call.Arg, call.Arg2, call.Filter) ||
			exprTreeUsesCTID(call.ExtraArgs...) {
			return true
		}
		for _, sk := range call.OrderBy {
			if exprTreeUsesCTID(sk.Expr) {
				return true
			}
		}
		for _, sk := range call.WithinGroupOrderBy {
			if exprTreeUsesCTID(sk.Expr) {
				return true
			}
		}
	}
	return false
}

func (o *aggregateOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.aggArgShare = false
	o.idx = 0 // reset read cursor — o.rows is rebuilt below, so always start at 0

	// P9 Finalize: publish the accumulator BEFORE opening the child, because
	// the child is a Gather and opening it launches the workers that write to
	// it. Registering afterwards would be a race with the first worker.
	var accum *aggPartialAccum
	if o.plan.Mode == optimizer.AggModeFinal && o.plan.PartialSource != nil {
		accum = newAggPartialAccum()
		if ctx.PartialAggStates == nil {
			ctx.PartialAggStates = map[*optimizer.Aggregate]*aggPartialAccum{}
		}
		ctx.PartialAggStates[o.plan.PartialSource] = accum
		defer delete(ctx.PartialAggStates, o.plan.PartialSource)
	}

	// EX3-05 Cut A: aggregate args/group keys/passthrough are evaluated
	// against the child slots (evalExprSlot), so a ctid reference there
	// (`SELECT max(ctid::text) ...` over a sorted grouping) reads the sort's
	// TID side-channel. Enable it on the spine below before the child
	// drains; otherwise leave sorts disabled.
	if aggPlanUsesCTID(o.plan) {
		markSortWantCTIDs(o.child)
	}
	if err := o.child.Open(ctx); err != nil {
		return err
	}

	// Compute the number of shared state slots needed for this aggregate. M0097-0035.
	maxSlot := -1
	for _, call := range o.plan.Aggs {
		if call.SharedStateSlot > maxSlot {
			maxSlot = call.SharedStateSlot
		}
	}
	nSlots := maxSlot + 1
	o.sharedUserStates = make([]Datum, nSlots)
	o.sharedUserStateSet = make([]bool, nSlots)
	o.sharedUserStateVersion = make([]int64, nSlots)
	o.currentRowVersion = 0

	// E-06: compile the transition expressions once per Open (same-split
	// discipline: nodes derive from the plan.Aggs calls the loops
	// evaluate). Rebuilt unconditionally. Direct-driven ops (window
	// helper, tests) never run this: every eval site falls back to
	// interpreted unless aggCompiled with matching node lists (same
	// trust root as the same-length plan: plan.Aggs mutates only at
	// build, pre-Open).
	o.compileAggExprs()

	// Sorted aggregation (M0134-0001 S8): when the node is marked
	// AggStrategySorted the child is expected to deliver rows already ordered
	// by the GROUP BY keys, so openSorted collapses runs of equal keys instead
	// of building the groups hash map. Grouping sets, ungrouped
	// (len(GroupExprs)==0) and parallel split nodes always keep the hash path.
	o.sorted, o.sCur, o.sCurEnds, o.sEOF = false, nil, nil, false
	if o.plan.Strategy == optimizer.AggStrategySorted && o.plan.GroupingSets == nil && len(o.plan.GroupExprs) > 0 && o.plan.Mode == optimizer.AggModeSimple {
		o.sorted = true
		o.rows = nil
		return nil
	}

	// M0146-0003 S5: a sorted-armed row-transport finalize consumes a
	// merge-ordered serialized-state stream (PG's Finalize GroupAggregate
	// over Gather Merge). Same pairing contract as the hash absorb: the
	// flag must sit on both nodes of the pair.
	if o.plan.Mode == optimizer.AggModeFinal && o.plan.PartialEmit && o.plan.Strategy == optimizer.AggStrategySorted {
		if o.plan.GroupingSets != nil {
			return &ExecError{
				Code:    "XX000",
				Message: "internal error: row-transport finalize does not support grouping sets",
			}
		}
		return o.openSortedPartialTransport(ctx)
	}

	// M0146-0027 slice 3: the sorted-INPUT partial — `Partial
	// GroupAggregate` over a per-worker Sort (upstream's
	// `create_agg_path(… AGG_SORTED, AGGSPLIT_INITIAL_SERIAL …)` arm,
	// planner.c:7518-7560). Streams the worker's already-ordered
	// partition like openSorted and emits the transport row at each
	// group boundary; a Partial/Sorted node whose producer gate dropped
	// (grouping sets or no keys) falls through to the hash drain, which
	// emits the same wire shape sorted at the end — the safe direction.
	if o.plan.Mode == optimizer.AggModePartial && o.plan.PartialEmit &&
		o.plan.Strategy == optimizer.AggStrategySorted &&
		o.plan.GroupingSets == nil && len(o.plan.GroupExprs) > 0 {
		return o.openSortedPartialEmit(ctx)
	}

	groups := map[string]*groupRuntime{}
	order := make([]string, 0)
	// M0122-0012 C29: founded lists every group in founding order — the
	// order `order` lists their keys in — so the Simple-mode emit walks the
	// groups themselves, as PG's agg_retrieve_hash_table iterates the hash
	// table's entries (ScanTupleHashTable), instead of looking every group up
	// again by key. With it the int64 lane need not be re-keyed into the
	// string map at the end of the drain. Partial / Final / row-transport
	// aggregates publish or rebuild by key and keep `order`.
	var founded []*groupRuntime
	emitFounded := o.plan.Mode == optimizer.AggModeSimple && !aggEmitFoundedDisabled

	nGroupCols := len(o.plan.GroupExprs)

	// M0125-0048: `sets` is the list of grouping sets this node computes, each
	// an ascending list of indices into plan.GroupExprs. An ordinary aggregate
	// has exactly ONE implicit set holding every grouping column, so the loops
	// below serve both cases unmodified — the same unification nodeAgg.c makes
	// by giving a plain Agg numsets == 1.
	sets := o.plan.GroupingSets
	if sets == nil {
		all := make([]int, nGroupCols)
		for i := range all {
			all[i] = i
		}
		sets = [][]int{all}
	}
	multiSet := len(sets) > 1
	// M0122-0012 C27: PG's ExecBuildAggTrans (execExpr.c) evaluates a
	// transition's arguments once and then calls the transition for each
	// concurrently evaluated grouping set; applyAgg runs once per set, so
	// the argument is cached for the current input row.
	if multiSet && !aggArgShareDisabled {
		o.aggArgShare, o.aggArgRow = true, 0
		o.aggArgSeen = make([]int64, len(o.plan.Aggs))
		o.aggArgVal = make([]Datum, len(o.plan.Aggs))
	}

	// A set with no active columns — an ungrouped aggregate, or the
	// grand-total level of a ROLLUP — produces exactly one output row even
	// over zero input rows, so its group is created before the drain.
	for si, set := range sets {
		// M0146-0102: a keyless GROUPED aggregate (every GROUP BY key pruned
		// as constant-pinned) is PG's AGG_SORTED with zero columns, not
		// AGG_PLAIN: it forms its single group only from input rows and
		// returns nothing over empty input.
		if len(set) > 0 || o.plan.GroupedNoKeys {
			continue
		}
		var ptVals Row
		if len(o.plan.Passthrough) > 0 {
			ptVals = make(Row, len(o.plan.Passthrough))
		}
		var gv Row
		if nGroupCols > 0 {
			gv = make(Row, nGroupCols)
			for i := range gv {
				gv[i] = NullDatum
			}
		}
		key := o.setGroupKey(si, nil, nil, multiSet)
		groups[key] = &groupRuntime{setIdx: si, groupValues: gv, passthroughVals: ptVals, aggs: make([]aggRuntime, len(o.plan.Aggs))}
		order = append(order, key)
		founded = append(founded, groups[key])
	}

	// A group lives until the aggregate finishes, so its runtime, its
	// aggregate states and its key row are carved from chunks: one
	// allocation per groupChunkGroups groups instead of three per group
	// (M0122-0012 slice 68; TPC-DS Q39 founds 540 K groups per statement,
	// each with two 664-byte aggregate states). Every piece is fresh and
	// zeroed, and the states' capacity is capped so no append reaches a
	// neighbour.
	var grChunk []groupRuntime
	var aggChunk []aggRuntime
	var gvChunk rowChunk
	nAggs := len(o.plan.Aggs)
	newGroupRuntime := func() *groupRuntime {
		if len(grChunk) == 0 {
			grChunk = make([]groupRuntime, groupChunkGroups)
		}
		g := &grChunk[0]
		grChunk = grChunk[1:]
		if nAggs == 0 {
			g.aggs = make([]aggRuntime, 0)
			return g
		}
		if len(aggChunk) < nAggs {
			aggChunk = make([]aggRuntime, nAggs*groupChunkGroups)
		}
		g.aggs = aggChunk[:nAggs:nAggs]
		aggChunk = aggChunk[nAggs:]
		return g
	}

	// newGroup founds a group from its first input row.
	newGroup := func(si int, set []int, allVals Row, slot TupleSlot) (*groupRuntime, error) {
		// Evaluate passthrough (functionally-determined) columns from the first row.
		var ptVals Row
		if len(o.plan.Passthrough) > 0 {
			ptVals = make(Row, len(o.plan.Passthrough))
			for i, expr := range o.plan.Passthrough {
				v, err := evalExprSlot(expr, slot, ctx)
				if err != nil {
					return nil, err
				}
				ptVals[i] = o.retain(v)
			}
		}
		var gv Row
		if nGroupCols > 0 {
			// A column rolled up away at this level is NULL — the SQL
			// standard's value for it, and what makes GROUPING(...)
			// necessary to tell it from a real one. A fresh chunk row
			// is already NULL throughout (NullDatum is the zero Datum).
			gv = gvChunk.take(nGroupCols)
			for _, ci := range set {
				// M0073-0004 retention boundary, moved here from
				// evalGroupExprs (M0145-0008f): only a group-founding
				// row's key values are retained, so only they are
				// detached from the input arena.
				gv[ci] = o.retain(allVals[ci])
			}
		}
		g := newGroupRuntime()
		g.setIdx, g.groupValues, g.passthroughVals = si, gv, ptVals
		return g, nil
	}

	// M0122-0012 slice 24: the int64 group lane. A single grouping set over a
	// single key files each group under datumToInt64Key(value) in igroups
	// instead of hashing the key's canonical string — HammerDB declares every
	// TPC-H key numeric, so TPC-H Q13's GROUP BY c_custkey hashed a string per
	// input row (about 5 % of the query). datumToInt64Key is exact — every integral in-range value of
	// every numeric representation maps, and appendGroupKey's canonical key for
	// such a value is canonicalNumericKey(v, 0) — so a group's identity does
	// not depend on the lane. The first key the lane cannot represent (NULL, a
	// fraction, any other kind) demotes it: every int group moves to the string
	// map under that canonical key, in founding order, so groups and order end
	// up exactly as the string path alone would have built them.
	intLane := !aggIntLaneDisabled && !multiSet && len(sets) == 1 && len(sets[0]) == 1 &&
		!(o.plan.Mode == optimizer.AggModeFinal && o.plan.PartialEmit)
	// M0122-0012 C60: the lane's groups live in an intGroupTable (PG's
	// simplehash TupleHashTable), not a Go map.
	var igroups *intGroupTable
	var iorder []int64
	if intLane {
		igroups = newIntGroupTable()
	}
	demoteIntGroups := func() {
		for _, ik := range iorder {
			key := canonicalNumericKey(ik, 0)
			groups[key] = igroups.get(ik)
			order = append(order, key)
		}
		igroups, iorder = nil, nil
	}

	// M0122-0012 C23: a sorted single-rollup aggregate records when each
	// group closes, so the emit below can put the groups in PG's one-pass
	// order without a comparator (see rollupCloseOrder). curGroup[si] is
	// the group the previous input row fed in set si; a row that feeds a
	// different one closes it at rowSeq. A group fed again after it closed
	// means the input is not grouped along the rollup, and closeOrderOK
	// drops back to the comparator sort.
	closeOrderOK := !rollupCloseOrderDisabled && o.plan.Strategy == optimizer.AggStrategySorted && o.plan.GroupingSets != nil &&
		o.plan.Mode == optimizer.AggModeSimple && len(o.plan.Rollups) <= 1 && len(o.plan.HashedRollups) == 0
	var curGroup []*groupRuntime
	if closeOrderOK {
		curGroup = make([]*groupRuntime, len(sets))
	}
	rowSeq := 0

	for {
		slot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		if ctx.Ctx != nil {
			if cerr := ctx.Ctx.Err(); cerr != nil {
				return statementCanceled(cerr)
			}
		}
		// M0146-0003b: a row-transport finalize's child delivers
		// serialized-state rows, not aggregate inputs — absorb each one
		// into the group map instead of running transitions on it.
		if o.plan.Mode == optimizer.AggModeFinal && o.plan.PartialEmit {
			if err := o.absorbPartialStateRow(slot, groups, &order); err != nil {
				return err
			}
			continue
		}
		// Every grouping column is evaluated ONCE per input row; the per-set
		// keys below are cut out of that one vector. This is the whole point
		// of the single-pass shape — the source is read once and each row is
		// routed into every set's hash table.
		allVals, err := o.evalGroupValsScratch(slot)
		if err != nil {
			return err
		}
		rowSeq++
		o.aggArgRow++
		for si, set := range sets {
			var gr *groupRuntime
			// M0122-0012 slice 24: the int64 group lane (see intLane above).
			if intLane {
				if ik, ok := datumToInt64Key(allVals[set[0]]); ok {
					gr = igroups.get(ik)
					if gr == nil {
						if gr, err = newGroup(si, set, allVals, slot); err != nil {
							return err
						}
						igroups.put(ik, gr)
						iorder = append(iorder, ik)
						founded = append(founded, gr)
					}
				} else {
					intLane = false
					demoteIntGroups()
				}
			}
			if gr == nil {
				// M0122-0012: the key is built into gkBuf and looked up as
				// string(gkBuf), which Go does not allocate for; the key string
				// is materialised only when this row founds a group.
				o.gkBuf = o.appendGroupKey(o.gkBuf[:0], si, set, allVals, multiSet)
				var ok bool
				gr, ok = groups[string(o.gkBuf)]
				if !ok {
					key := string(o.gkBuf)
					if gr, err = newGroup(si, set, allVals, slot); err != nil {
						return err
					}
					groups[key] = gr
					order = append(order, key)
					founded = append(founded, gr)
				}
			}
			if closeOrderOK {
				if prev := curGroup[si]; prev != gr {
					if gr.closeSeq != 0 {
						closeOrderOK = false
					}
					if prev != nil {
						prev.closeSeq = rowSeq
					}
					curGroup[si] = gr
				}
			}

			o.currentRowVersion++
			for i := range o.plan.Aggs {
				call := &o.plan.Aggs[i]
				// For user-defined aggregates with shared transition state, only the
				// "leader" (first call with this SharedStateSlot) calls sfunc. Followers
				// skip applyAgg — they will be synced from the leader's final state just
				// before finishAgg. M0097-0035.
				if call.SharedStateSlot >= 0 && call.UserAgg != nil && i > 0 {
					isFollower := false
					for j := 0; j < i; j++ {
						if o.plan.Aggs[j].SharedStateSlot == call.SharedStateSlot {
							isFollower = true
							break
						}
					}
					if isFollower {
						continue
					}
				}
				if err := o.applyAgg(&gr.aggs[i], call, slot, i); err != nil {
					return err
				}
			}
		}
	}

	if intLane && !emitFounded {
		demoteIntGroups()
	}

	switch o.plan.Mode {
	case optimizer.AggModePartial:
		if o.plan.PartialEmit {
			return o.emitPartialStateRows(groups, order)
		}
		// Publish this worker's groups and emit NOTHING. The Finalize node
		// supplies every output row from the accumulator, so a Partial node
		// returning zero rows is by construction, not a failure — see the
		// loud refusal on the Finalize side if the accumulator is missing.
		pub := lookupAggPartialAccum(ctx, o.plan)
		if pub == nil {
			return &ExecError{
				Code: "XX000",
				Message: "internal error: partial aggregate has no accumulator; " +
					"a Partial node was built without the Finalize node that reads it",
			}
		}
		for _, key := range order {
			gr := groups[key]
			if gr == nil {
				continue
			}
			if err := pub.merge(key, gr.groupValues, gr.passthroughVals, gr.aggs, o.plan.Aggs, o.ctx); err != nil {
				return err
			}
		}
		o.rows = nil
		return nil

	case optimizer.AggModeFinal:
		if o.plan.PartialEmit {
			if o.plan.GroupingSets != nil {
				return &ExecError{
					Code:    "XX000",
					Message: "internal error: row-transport finalize does not support grouping sets",
				}
			}
			// groups/order were absorbed from the state rows in the drain
			// above; nothing to adopt — fall through to the shared emit.
			break
		}
		if accum == nil {
			return &ExecError{
				Code:    "XX000",
				Message: "internal error: finalize aggregate has no partial source",
			}
		}
		// The child (a Gather) has been drained to EOF, so every worker has
		// returned from its Open and every merge is complete. Replace the
		// locally-collected groups — which are empty, the Partial nodes having
		// emitted no rows — with the combined ones, and fall through to the
		// ordinary emit path so finishAgg, passthrough and the output sort are
		// the SAME code serial execution uses.
		accum.mu.Lock()
		groups = make(map[string]*groupRuntime, len(accum.groups))
		order = order[:0]
		for _, key := range accum.order {
			g := accum.groups[key]
			groups[key] = &groupRuntime{
				groupValues:     g.groupValues,
				passthroughVals: g.passthrough,
				aggs:            g.states,
			}
			order = append(order, key)
		}
		accum.mu.Unlock()
	}

	nEmit := len(order)
	if emitFounded {
		nEmit = len(founded)
	}
	o.rows = make([]Row, 0, nEmit)
	// emitted[i] is the grouping set that produced o.rows[i]; consumed by the
	// output sort below. M0125-0048.
	emitted := make([]int, 0, nEmit)
	// closedAt[i] is o.rows[i]'s group closeSeq (M0122-0012 C23).
	var closedAt []int
	if closeOrderOK {
		closedAt = make([]int, 0, nEmit)
	}
	for idx := 0; idx < nEmit; idx++ {
		// M0062-followup: mirror the input-drain ctx check (line ~629)
		// on the output-materialisation loop. A 1 M-group aggregate's
		// rebuild can otherwise take seconds without a cancel
		// opportunity.
		if idx&0xFFF == 0 && ctx != nil && ctx.Ctx != nil {
			if err := ctx.Ctx.Err(); err != nil {
				return statementCanceled(err)
			}
		}
		var gr *groupRuntime
		if emitFounded {
			gr = founded[idx]
		} else {
			gr = groups[order[idx]]
		}
		if gr == nil {
			continue
		}
		out, ferr := o.finalizeGroup(gr)
		if ferr != nil {
			return ferr
		}
		o.rows = append(o.rows, out)
		emitted = append(emitted, gr.setIdx)
		if closeOrderOK {
			closedAt = append(closedAt, gr.closeSeq)
		}
	}
	// Sort output rows by GROUP BY key columns for deterministic ordering
	// matching PostgreSQL's sort-based aggregate behavior. Without an explicit
	// ORDER BY the planner wraps with a Sort node; here we pre-sort by key
	// so hash-aggregate output is stable and GROUP BY queries without ORDER BY
	// match PG's sort-aggregate output order. M0097-0117.
	//
	// M0125-0048: with grouping sets the sort is per SET first, then by key
	// within the set. That reproduces exactly what the retired UNION ALL
	// expansion emitted — one sorted block per branch, in declaration order —
	// so the row ORDER of every grouping-sets query is unchanged by the
	// rewrite. rowSets[i] is the set index of o.rows[i]; it is carried
	// alongside rather than in the row because the set index is not an output
	// column.
	// M0146-0020a: a SORTED single rollup emits as PG's one-pass AGG_SORTED
	// does: along the rollup order, each group closes when its prefix
	// changes, so within a prefix the detail groups come first and the
	// rolled-up group after them; the grand total is last.
	//
	// M0146-0020b: with several rollups (o.plan.Rollups) AGG_SORTED runs one
	// phase per rollup — the first over the input, each later one over its
	// own sort — so the rows come rollup by rollup, each along its own order.
	var rollupOf []int       // set index -> rollup index
	var rollupOrders [][]int // rollup index -> its column order
	rollup := false
	if o.plan.Strategy == optimizer.AggStrategySorted && o.plan.GroupingSets != nil {
		if len(o.plan.Rollups) > 0 {
			rollupOf = make([]int, len(o.plan.GroupingSets))
			// AGG_MIXED emits the sorted phases first and the hash
			// tables after them (nodeAgg's agg_retrieve_direct switches
			// to agg_retrieve_hash_table once the last sorted phase ends).
			all := append(append([]optimizer.GroupingRollup(nil), o.plan.Rollups...), o.plan.HashedRollups...)
			for ri, r := range all {
				rollupOrders = append(rollupOrders, r.Order)
				for _, si := range r.Sets {
					if si >= 0 && si < len(rollupOf) {
						rollupOf[si] = ri
					}
				}
			}
			rollup = true
		} else if order, ok := optimizer.RollupChainOrder(o.plan.GroupingSets); ok {
			rollupOf = make([]int, len(o.plan.GroupingSets))
			rollupOrders = [][]int{order}
			rollup = true
		}
	}
	if nGroupCols > 0 && rollup && closeOrderOK && len(rollupOrders) == 1 {
		o.rows = rollupCloseOrder(o.rows, emitted, closedAt, o.plan.GroupingSets, rowSeq)
	} else if nGroupCols > 0 && rollup {
		rowSets := emitted
		inSet := make([]map[int]bool, len(o.plan.GroupingSets))
		for si, set := range o.plan.GroupingSets {
			inSet[si] = map[int]bool{}
			for _, c := range set {
				inSet[si][c] = true
			}
		}
		idxOf := make([]int, len(o.rows))
		for i := range idxOf {
			idxOf[i] = i
		}
		sort.SliceStable(idxOf, func(a, b int) bool {
			i, j := idxOf[a], idxOf[b]
			ra, rb := o.rows[i], o.rows[j]
			if rollupOf[rowSets[i]] != rollupOf[rowSets[j]] {
				return rollupOf[rowSets[i]] < rollupOf[rowSets[j]]
			}
			for _, c := range rollupOrders[rollupOf[rowSets[i]]] {
				aIn, bIn := inSet[rowSets[i]][c], inSet[rowSets[j]][c]
				switch {
				case !aIn && !bIn:
					continue
				case aIn && !bIn:
					return true // detail group before its rolled-up group
				case !aIn && bIn:
					return false
				}
				av, bv := ra[c], rb[c]
				if av.IsNull() || bv.IsNull() {
					if av.IsNull() == bv.IsNull() {
						continue
					}
					return !av.IsNull() // NULLS LAST
				}
				cmp, _ := compareValues(ctx, av, bv, 0, groupExprAt(o.plan, c))
				if cmp != 0 {
					return cmp < 0
				}
			}
			return false
		})
		sorted := make([]Row, len(o.rows))
		for pos, i := range idxOf {
			sorted[pos] = o.rows[i]
		}
		o.rows = sorted
	} else if nGroupCols > 0 && !(o.plan.Strategy == optimizer.AggStrategyHashed && o.plan.GroupingSets == nil) {
		// A plain hash aggregate emits its groups in hash-table order and
		// promises no other (nodeAgg.c agg_retrieve_hash_table): the planner
		// puts a Sort above it whenever an order is needed, so the pre-sort
		// here is skipped for it. It cost TPC-DS Q23's 404 000-group
		// frequent_ss_items CTE ~2.1 s of a ~3.5 s scan (M0122-0012 slice 34).
		rowSets := emitted
		idxOf := make([]int, len(o.rows))
		for i := range idxOf {
			idxOf[i] = i
		}
		sort.SliceStable(idxOf, func(a, b int) bool {
			i, j := idxOf[a], idxOf[b]
			if rowSets[i] != rowSets[j] {
				return rowSets[i] < rowSets[j]
			}
			ra, rb := o.rows[i], o.rows[j]
			for k := 0; k < nGroupCols && k < len(ra) && k < len(rb); k++ {
				c, _ := compareValues(ctx, ra[k], rb[k], 0, groupExprAt(o.plan, k))
				if c < 0 {
					return true
				}
				if c > 0 {
					return false
				}
			}
			return false
		})
		sorted := make([]Row, len(o.rows))
		for pos, i := range idxOf {
			sorted[pos] = o.rows[i]
		}
		o.rows = sorted
	}
	return nil
}

// evalGroupExprs evaluates every grouping column of one input row once,
// returning the values and their per-column key strings. Grouping sets cut
// their keys out of this one vector (setGroupKey), so a ROLLUP over N levels
// still evaluates each grouping expression exactly once per row — the whole
// point of the single-pass shape. M0125-0048.
func (o *aggregateOp) evalGroupExprs(slot TupleSlot) (Row, []string, error) {
	n := len(o.plan.GroupExprs)
	if n == 0 {
		return nil, nil, nil
	}
	vals := make(Row, 0, n)
	parts := make([]string, 0, n)
	for i, g := range o.plan.GroupExprs {
		v, err := evalExprSlot(g, slot, o.ctx)
		if err != nil {
			return nil, nil, err
		}
		// M0073-0004 retention boundary: arena-backed Datums
		// (varchar / char / text / bytea group keys) must be
		// promoted to owned []byte before they enter
		// groupRuntime.groupValues — the next input page's
		// arena.Reset would invalidate them otherwise.
		// MaterializeArena is a no-op for non-arena Datums.
		v = o.retain(v)
		vals = append(vals, v)
		parts = append(parts, datumKey(o.gkForms.of(o.ctx, i, v)))
	}
	return vals, parts, nil
}

// aggLowerName is strings.ToLower(name) for aggregate idx, cached per
// operator (M0122-0012): applyAgg dispatches on the lower-cased name for every
// input row, and recomputing it was a per-row scan of each aggregate's name.
// The cache is keyed on the source name too, so an operator whose plan is
// swapped (tests) can never be served a stale entry.
func (o *aggregateOp) aggLowerName(idx int, name string) string {
	if idx >= 0 && idx < len(o.aggLowerSrc) && o.aggLowerSrc[idx] == name {
		return o.aggLower[idx]
	}
	lower := strings.ToLower(name)
	if idx >= 0 && idx < 1024 {
		for len(o.aggLowerSrc) <= idx {
			o.aggLowerSrc = append(o.aggLowerSrc, "")
			o.aggLower = append(o.aggLower, "")
		}
		// Mark the slot filled only after both halves are written.
		o.aggLower[idx] = lower
		o.aggLowerSrc[idx] = name
	}
	return lower
}

// evalGroupValsScratch evaluates the grouping columns for the hashed grouping
// loop into the operator's reused gkVals. The values are NOT detached from the
// input arena: the caller materializes the ones it retains (a new group's
// groupValues). The slice is valid only until the next call. appendGroupKey
// builds the row's key from it (M0122-0012; this replaced
// evalGroupKeysScratch, which also built a datumKey string per column).
func (o *aggregateOp) evalGroupValsScratch(slot TupleSlot) (Row, error) {
	if len(o.plan.GroupExprs) == 0 {
		return nil, nil
	}
	vals := o.gkVals[:0]
	for _, g := range o.plan.GroupExprs {
		v, err := evalExprSlot(g, slot, o.ctx)
		if err != nil {
			return nil, err
		}
		vals = append(vals, v)
	}
	o.gkVals = vals
	return vals, nil
}

// appendGroupKey appends setGroupKey(si, set, allKeys, multiSet)'s bytes to
// buf, where allKeys[i] would be datumKey of grouping value i, with the
// bpchar padding stripped where gkForms says so (evalGroupKeysScratch). It
// builds the same key without allocating a string per column or per set;
// TestAppendGroupKeyMatchesSetGroupKey pins the two together.
func (o *aggregateOp) appendGroupKey(buf []byte, si int, set []int, vals Row, multiSet bool) []byte {
	if len(set) == 0 && !multiSet {
		return append(buf, "__all__"...)
	}
	if multiSet {
		buf = strconv.AppendInt(buf, int64(si), 10)
		buf = append(buf, '\x00')
	}
	for i, ci := range set {
		if i > 0 {
			buf = append(buf, 0)
		}
		buf = o.appendGroupColKey(buf, ci, vals[ci])
	}
	return buf
}

// appendGroupColKey appends grouping column ci's key for value v — datumKey,
// with the bpchar padding stripped where gkForms says so — to buf. It is the
// per-column part both appendGroupKey and the sorted path's sameSortedGroup
// build.
func (o *aggregateOp) appendGroupColKey(buf []byte, ci int, v Datum) []byte {
	if ci < len(o.gkForms) && v.Kind == KindString {
		if o.gkForms[ci].trim {
			// trimStringDatum's result, without forming a new Datum.
			buf = append(buf, 's', ':')
			return append(buf, bcTrimRight(v.StringValue())...)
		}
		v = o.gkForms[ci].of(o.ctx, v)
	}
	return appendDatumKey(buf, v)
}

// aggIntLaneDisabled turns the hashed aggregate's int64 group lane off. Tests
// set it to compare the lane's output, order included, with the string path.
var aggIntLaneDisabled = false

// aggArgShareDisabled makes a multi-set aggregate evaluate each argument
// once per grouping set again. Tests set it to compare the two.
var aggArgShareDisabled = false

// aggEmitFoundedDisabled makes a Simple-mode hash aggregate emit by
// re-looking each group up by key (and re-key its int64 lane) again. Tests
// set it to compare the two.
var aggEmitFoundedDisabled = false

// rollupCloseOrderDisabled sends a sorted rollup's output through the column
// comparator instead of rollupCloseOrder. Tests set it to compare the two
// orders.
var rollupCloseOrderDisabled = false

// appendDatumKey appends datumKey(d)'s bytes to buf (M0122-0012). The common
// kinds are encoded in place; any other kind defers to datumKey itself, so
// the two cannot disagree.
func appendDatumKey(buf []byte, d Datum) []byte {
	switch d.Kind {
	case KindNull:
		return append(buf, 'n')
	case KindBool:
		if d.BoolValue() {
			return append(buf, "b:t"...)
		}
		return append(buf, "b:f"...)
	case KindInt:
		return appendCanonicalNumericKey(buf, d.Int, 0)
	case KindNumeric:
		if d.Flags&flagBigNumeric != 0 {
			return append(buf, datumKey(d)...)
		}
		return appendCanonicalNumericKey(buf, d.NumericMantissaValue(), int(d.Scale))
	case KindString:
		buf = append(buf, 's', ':')
		return append(buf, d.StringValue()...)
	}
	return append(buf, datumKey(d)...)
}

// setGroupKey builds the hash key for grouping set si over one input row's
// per-column keys. When there is only one set the set index is left out, so
// an ordinary aggregate keys exactly as it always did.
func (o *aggregateOp) setGroupKey(si int, set []int, allKeys []string, multiSet bool) string {
	if len(set) == 0 && !multiSet {
		return "__all__"
	}
	// M0145-0008f: one grouping column in one set is the common case, and its
	// key is exactly that column's datumKey (the builder below would copy it
	// unchanged). datumKey is always type-tagged ("m:", "s:", "n", ...), so it
	// cannot collide with "__all__", and a set's keys all take this one form.
	if len(set) == 1 && !multiSet {
		return allKeys[set[0]]
	}
	var b strings.Builder
	if multiSet {
		b.WriteString(strconv.Itoa(si))
		b.WriteByte('\x00')
	}
	for i, ci := range set {
		if i > 0 {
			b.WriteByte(0)
		}
		b.WriteString(allKeys[ci])
	}
	return b.String()
}

// emitPartialStateRows emits a PartialEmit partial's output: one row per
// group carrying [group key values | passthrough values | serialized
// transition state per aggregate] — the bytea-shaped transport PG's
// aggserialfn produces (M0146-0003b). Rows leave in group-key order, the
// same deterministic convention the shared emit tail uses; a Sort node
// above the partial (PG's `Sort -> Partial HashAggregate`) can only
// reorder, never change the set.
func (o *aggregateOp) emitPartialStateRows(groups map[string]*groupRuntime, order []string) error {
	o.rows = make([]Row, 0, len(order))
	for _, key := range order {
		gr := groups[key]
		if gr == nil {
			continue
		}
		row := make(Row, 0, len(gr.groupValues)+len(gr.passthroughVals)+len(gr.aggs))
		row = append(row, gr.groupValues...)
		row = append(row, gr.passthroughVals...)
		for i := range gr.aggs {
			d, err := serializeAggCall(o.plan.Aggs[i], &gr.aggs[i])
			if err != nil {
				return err
			}
			row = append(row, d)
		}
		o.rows = append(o.rows, row)
	}
	nGroupCols := len(o.plan.GroupExprs)
	if nGroupCols > 0 {
		sort.SliceStable(o.rows, func(a, b int) bool {
			ra, rb := o.rows[a], o.rows[b]
			for k := 0; k < nGroupCols && k < len(ra) && k < len(rb); k++ {
				c, _ := compareValues(o.ctx, ra[k], rb[k], 0, groupExprAt(o.plan, k))
				if c != 0 {
					return c < 0
				}
			}
			return false
		})
	}
	return nil
}

// openSortedPartialEmit is the SORTED-input PartialEmit partial —
// `Partial GroupAggregate -> Sort` per worker, upstream's
// `create_agg_path(… AGG_SORTED, AGGSPLIT_INITIAL_SERIAL …)` arm of
// create_partial_grouping_paths (planner.c:7518-7560), the shape PG
// elects on TPC-DS Q19/Q62/Q99 (M0146-0027 slice 3). It runs
// openSorted's streaming loop verbatim — the per-worker Sort under it
// delivers the partition in group-key order, so a key change is a group
// boundary — but flushes the emitPartialStateRows wire shape
// ([group values | passthrough | serialized transition state]) instead
// of a finished row. Input order IS group-key order, so unlike the hash
// drain it needs no emit-time sort: the rows reach the Gather Merge
// already ordered by the transport keys the merge was built with.
//
// The transition state is serialized exactly as emitPartialStateRows
// does — raw, unsynced follower states included; the Finalize side's
// own shared-state sync (the same code the hashed transport relies on)
// does the reconciliation after the combine. GroupRuntime construction
// (first row's passthrough, gv copy, SharedStateSlot follower skip) is
// identical to both siblings on purpose: the transport row for a group
// must not depend on which strategy discovered it.
func (o *aggregateOp) openSortedPartialEmit(ctx *Context) error {
	nGroupCols := len(o.plan.GroupExprs)

	var curParts []string
	var cur *groupRuntime

	flush := func() error {
		if cur == nil {
			return nil
		}
		row := make(Row, 0, len(cur.groupValues)+len(cur.passthroughVals)+len(cur.aggs))
		row = append(row, cur.groupValues...)
		row = append(row, cur.passthroughVals...)
		for i := range cur.aggs {
			d, err := serializeAggCall(o.plan.Aggs[i], &cur.aggs[i])
			if err != nil {
				return err
			}
			row = append(row, d)
		}
		o.rows = append(o.rows, row)
		cur = nil
		return nil
	}

	for {
		slot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		if ctx.Ctx != nil {
			if cerr := ctx.Ctx.Err(); cerr != nil {
				return statementCanceled(cerr)
			}
		}
		allVals, parts, err := o.evalGroupExprs(slot)
		if err != nil {
			return err
		}
		if cur == nil || !sameGroupKey(curParts, parts) {
			if err := flush(); err != nil {
				return err
			}
			var ptVals Row
			if len(o.plan.Passthrough) > 0 {
				ptVals = make(Row, len(o.plan.Passthrough))
				for i, expr := range o.plan.Passthrough {
					v, err := evalExprSlot(expr, slot, o.ctx)
					if err != nil {
						return err
					}
					ptVals[i] = o.retain(v)
				}
			}
			var gv Row
			if nGroupCols > 0 {
				gv = make(Row, nGroupCols)
				for i, v := range allVals {
					gv[i] = o.retain(v)
				}
			}
			cur = &groupRuntime{setIdx: 0, groupValues: gv, passthroughVals: ptVals, aggs: make([]aggRuntime, len(o.plan.Aggs))}
			curParts = parts
		}
		o.currentRowVersion++
		for i := range o.plan.Aggs {
			call := &o.plan.Aggs[i]
			// SharedStateSlot followers skip sfunc exactly as the hash
			// drain and openSorted do (M0097-0035): they are synced from
			// the leader's combined state on the FINALIZE side.
			if call.SharedStateSlot >= 0 && call.UserAgg != nil && i > 0 {
				isFollower := false
				for j := 0; j < i; j++ {
					if o.plan.Aggs[j].SharedStateSlot == call.SharedStateSlot {
						isFollower = true
						break
					}
				}
				if isFollower {
					continue
				}
			}
			if err := o.applyAgg(&cur.aggs[i], call, slot, i); err != nil {
				return err
			}
		}
	}
	return flush()
}

// partialStateRow is one decoded transport row — [group key values |
// passthrough values | deserialized transition state per aggregate].
// keyParts is the datumKey vector the hash absorb's map key is built
// from and the sorted fold's boundary test compares; gv/pt reference
// the transport row and are detached by whichever arm retains them.
type partialStateRow struct {
	keyParts []string
	gv       Row
	pt       Row
	states   []aggRuntime
}

// decodePartialStateRow validates and splits one transported partial
// row. Shared by the hash absorb (absorbPartialStateRow) and the sorted
// fold (openSortedPartialTransport): a malformed row — wrong width, a
// non-bytes state column, a truncated or overlong serialized frame —
// errors identically on both arms, so the two consumers can never
// disagree about what the wire shape is.
func (o *aggregateOp) decodePartialStateRow(row Row) (*partialStateRow, error) {
	nGroupCols := len(o.plan.GroupExprs)
	nPass := len(o.plan.Passthrough)
	nAggs := len(o.plan.Aggs)
	if len(row) != nGroupCols+nPass+nAggs {
		return nil, &ExecError{
			Code: "XX000",
			Message: fmt.Sprintf("internal error: partial-state row has %d columns, want %d "+
				"(group keys + passthrough + aggregates) — a PartialEmit partial must feed "+
				"a PartialEmit finalize", len(row), nGroupCols+nPass+nAggs),
		}
	}
	dr := &partialStateRow{
		keyParts: make([]string, nGroupCols),
		gv:       row[:nGroupCols],
		pt:       row[nGroupCols : nGroupCols+nPass],
		states:   make([]aggRuntime, nAggs),
	}
	for i, d := range dr.gv {
		dr.keyParts[i] = datumKey(o.gkForms.of(o.ctx, i, d))
	}
	for i := 0; i < nAggs; i++ {
		sd := row[nGroupCols+nPass+i]
		if sd.Kind != KindBytes {
			return nil, &ExecError{
				Code: "XX000",
				Message: fmt.Sprintf("internal error: partial-state column %d has datum kind %v, "+
					"want serialized bytes", i, sd.Kind),
			}
		}
		st, err := deserializeAggCall(o.plan.Aggs[i], sd.BytesValue())
		if err != nil {
			return nil, err
		}
		dr.states[i] = st
	}
	return dr, nil
}

// absorbPartialStateRow folds one transported partial row into the
// finalize's group map (M0146-0003b): deserialised states combine
// through the SAME combineAggRuntime rules the shared-accumulator
// transport uses, so the two transports can never disagree about what a
// combination means.
func (o *aggregateOp) absorbPartialStateRow(slot TupleSlot, groups map[string]*groupRuntime, order *[]string) error {
	dr, err := o.decodePartialStateRow(slot.Row())
	if err != nil {
		return err
	}
	nGroupCols := len(dr.gv)
	set := make([]int, nGroupCols)
	for i := range set {
		set[i] = i
	}
	key := o.setGroupKey(0, set, dr.keyParts, false)
	gr, ok := groups[key]
	if !ok {
		// Retain the founder's key and passthrough values detached from
		// the transport row, the same retention boundary the input drain
		// applies (M0073-0004).
		ngv := make(Row, nGroupCols)
		for i := range ngv {
			ngv[i] = o.retain(dr.gv[i])
		}
		var npt Row
		if len(dr.pt) > 0 {
			npt = make(Row, len(dr.pt))
			for i := range npt {
				npt[i] = o.retain(dr.pt[i])
			}
		}
		gr = &groupRuntime{setIdx: 0, groupValues: ngv, passthroughVals: npt, aggs: make([]aggRuntime, len(dr.states))}
		groups[key] = gr
		*order = append(*order, key)
	}
	for i := range dr.states {
		if err := combineAggRuntime(o.plan.Aggs[i], &gr.aggs[i], &dr.states[i], o.ctx); err != nil {
			return err
		}
	}
	return nil
}

// transportKeyOrder is one merge-order descriptor for the sorted
// transport-final's order belt: which group-value position to compare,
// and in which direction/null placement.
type transportKeyOrder struct {
	pos        int
	desc       bool
	nullsFirst bool
}

// partialTransportMergeOrder derives the order a sorted transport
// stream was merged by from the Final's own GroupClause — the same
// clause the producer built the worker Sort and Gather Merge keys
// from. The fallback replicates groupClauseKeys exactly (honour the
// clause only when it is a complete permutation of the group
// expressions, else written order ASC NULLS LAST): the belt and the
// producer must read the same order, because a belt that checks a
// different order than the Sort produced is a wrong-results tripwire
// rather than a guard.
func partialTransportMergeOrder(p *optimizer.Aggregate) []transportKeyOrder {
	n := len(p.GroupExprs)
	if len(p.GroupClause) == n {
		seen := make([]bool, n)
		ok := true
		for _, k := range p.GroupClause {
			if k.Pos < 0 || k.Pos >= n || seen[k.Pos] {
				ok = false
				break
			}
			seen[k.Pos] = true
		}
		if ok {
			out := make([]transportKeyOrder, n)
			for i, k := range p.GroupClause {
				out[i] = transportKeyOrder{pos: k.Pos, desc: k.Desc, nullsFirst: k.NullsFirst}
			}
			return out
		}
	}
	out := make([]transportKeyOrder, n)
	for i := range out {
		out[i] = transportKeyOrder{pos: i}
	}
	return out
}

// openSortedPartialTransport implements the GatherMerge-fed
// Finalize-Sorted arm (M0141-S5, adopted by M0146-0003): the child
// delivers serialized-state rows already ordered by group key — PG's
// `Finalize GroupAggregate` over `Gather Merge -> Sort -> Partial
// HashAggregate` (nodeAgg.c's sorted combine path). Runs of equal keys
// fold through combineAggRuntime into ONE live groupRuntime; a key
// change finalizes and emits. There is no group map: on a
// merge-ordered stream a key cannot recur once its run ends, which is
// the same memory contract nodeAgg.c's finalize makes.
//
// Order belt: a key comparing BELOW the just-emitted group means the
// stream is not sorted — a construction error. It must fail loudly
// rather than emit a group twice, since a duplicated group row is a
// silently wrong result with no user-visible explanation. The belt
// compares in the stream's declared merge order — the Final's
// GroupClause, with the same positional ASC / NULLS-LAST default
// groupClauseKeys falls back to — through compareDatumWithNullsFirst,
// so NULL keys and DESC clauses check against the order the worker
// Sort and Gather Merge actually used rather than a bare ascending
// compareDatum (which has no NULL arm at all).
func (o *aggregateOp) openSortedPartialTransport(ctx *Context) error {
	var curParts []string
	var cur *groupRuntime

	flush := func() error {
		if cur == nil {
			return nil
		}
		out, err := o.finalizeGroup(cur)
		if err != nil {
			return err
		}
		o.rows = append(o.rows, out)
		cur = nil
		return nil
	}

	mergeOrder := partialTransportMergeOrder(o.plan)
	for {
		slot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		if ctx.Ctx != nil {
			if cerr := ctx.Ctx.Err(); cerr != nil {
				return statementCanceled(cerr)
			}
		}
		dr, err := o.decodePartialStateRow(slot.Row())
		if err != nil {
			return err
		}
		if cur == nil || !sameGroupKey(curParts, dr.keyParts) {
			if cur != nil {
				// Belt: merge-ordered input must not go backwards in
				// the order the stream was merged by.
				for _, ko := range mergeOrder {
					if ko.pos >= len(dr.gv) || ko.pos >= len(cur.groupValues) {
						break
					}
					c, cerr := compareDatumWithNullsFirst(ctx, cur.groupValues[ko.pos], dr.gv[ko.pos], ko.nullsFirst, ko.desc, groupExprAt(o.plan, ko.pos))
					if cerr != nil {
						return cerr
					}
					if c > 0 {
						return &ExecError{
							Code: "XX000",
							Message: "internal error: partial-state stream is not ordered by group key — " +
								"a sorted row-transport finalize requires a merge-ordered child",
						}
					}
					if c != 0 {
						break
					}
				}
			}
			if err := flush(); err != nil {
				return err
			}
			// Retain the founder's key and passthrough values detached
			// from the transport row (M0073-0004 retention boundary,
			// same as the hash absorb and the input drain).
			var ngv Row
			if len(dr.gv) > 0 {
				ngv = make(Row, len(dr.gv))
				for i := range ngv {
					ngv[i] = o.retain(dr.gv[i])
				}
			}
			var npt Row
			if len(dr.pt) > 0 {
				npt = make(Row, len(dr.pt))
				for i := range npt {
					npt[i] = o.retain(dr.pt[i])
				}
			}
			cur = &groupRuntime{setIdx: 0, groupValues: ngv, passthroughVals: npt, aggs: make([]aggRuntime, len(dr.states))}
			curParts = dr.keyParts
		}
		for i := range dr.states {
			if err := combineAggRuntime(o.plan.Aggs[i], &cur.aggs[i], &dr.states[i], o.ctx); err != nil {
				return err
			}
		}
	}
	return flush()
}

// finalizeGroup finalizes one group's aggregates and builds its single output
// Row: GROUP BY key values, then per-aggregate finished values, then
// GROUPING(...) masks, then passthrough columns. Shared verbatim by the hash
// path (Open's emit loop) and the sorted path (openSorted), so the two
// strategies can never diverge on shared-state sync, finishAgg, GROUPING mask
// or passthrough semantics. M0134-0001 S8.
func (o *aggregateOp) finalizeGroup(gr *groupRuntime) (Row, error) {
	out := make(Row, 0, len(gr.groupValues)+len(o.plan.Aggs)+len(gr.passthroughVals))
	out = append(out, gr.groupValues...)
	// Sync follower aggregates from their leader before finishAgg. M0097-0035.
	// For DISTINCT aggregates with actual followers (multiple aggs sharing the
	// same slot), compute the leader's sfunc state once and inject it into
	// followers so they skip sfunc calls (avoiding duplicate NOTICE/side-
	// effects) and only apply their own finalfunc. M0097-0155.
	//
	// First, count how many aggregates exist per SharedStateSlot to detect
	// actual sharing (a slot with only one agg is not shared).
	slotCount := map[int]int{}
	for i := range o.plan.Aggs {
		call := &o.plan.Aggs[i]
		if call.SharedStateSlot >= 0 && call.UserAgg != nil {
			slotCount[call.SharedStateSlot]++
		}
	}
	type slotState struct {
		state    Datum
		computed bool
	}
	distinctSlotStates := map[int]slotState{}
	for i := range o.plan.Aggs {
		call := &o.plan.Aggs[i]
		if call.SharedStateSlot < 0 || call.UserAgg == nil {
			continue
		}
		if !(call.Distinct || len(call.OrderBy) > 0) || call.Presorted {
			// Non-DISTINCT sync: copy userState as before. A presorted
			// DISTINCT / ORDER BY leader ran its transitions per row too
			// (M0148-0001j), so its followers copy the same way.
			if i == 0 {
				continue
			}
			for j := 0; j < i; j++ {
				if o.plan.Aggs[j].SharedStateSlot == call.SharedStateSlot {
					gr.aggs[i].userState = gr.aggs[j].userState
					gr.aggs[i].userStateSet = gr.aggs[j].userStateSet
					gr.aggs[i].hasValue = gr.aggs[j].hasValue
					break
				}
			}
			continue
		}
		// DISTINCT path: pre-compute leader's sfunc state once only when
		// there are actual followers (slot count > 1). Solo aggregates run
		// finishAgg normally to preserve ORDER BY sort behaviour.
		if slotCount[call.SharedStateSlot] <= 1 {
			continue
		}
		ss, alreadyComputed := distinctSlotStates[call.SharedStateSlot]
		if !alreadyComputed {
			// This is the leader: compute dedup+sort+sfunc state.
			ua := call.UserAgg
			st := gr.aggs[i]
			nSortKeys := len(call.OrderBy)
			var deduped [][]Datum
			if call.Distinct && len(st.distinctUserAggRows) > 0 {
				seen := map[string]struct{}{}
				for _, row := range st.distinctUserAggRows {
					argSlice := row[nSortKeys:]
					k := distinctArgsKey(o.ctx, call, argSlice)
					if _, ok := seen[k]; ok {
						continue
					}
					seen[k] = struct{}{}
					deduped = append(deduped, row)
				}
			} else {
				deduped = st.distinctUserAggRows
			}
			state := userAggInitState(ua)
			for _, row := range deduped {
				argSlice := row[nSortKeys:]
				sfuncArgs := make([]Datum, 0, 1+len(argSlice))
				sfuncArgs = append(sfuncArgs, state)
				sfuncArgs = append(sfuncArgs, argSlice...)
				newState, serr := executeAggFunc(ua, aggTransition, sfuncArgs, o.ctx)
				if sfuncRaised(serr) {
					return nil, serr
				}
				if serr == nil {
					state = newState
				}
			}
			ss = slotState{state: state, computed: true}
			distinctSlotStates[call.SharedStateSlot] = ss
			// Replace leader's rows with the pre-computed state so finishAgg
			// skips sfunc and applies only the leader's finalfunc.
			gr.aggs[i].userState = state
			gr.aggs[i].userStateSet = true
			gr.aggs[i].hasValue = true
			gr.aggs[i].distinctUserAggRows = nil
		} else {
			// Follower: inject leader's sfunc state; clear rows so finishAgg
			// skips sfunc and applies only the follower's finalfunc.
			gr.aggs[i].userState = ss.state
			gr.aggs[i].userStateSet = true
			gr.aggs[i].hasValue = true
			gr.aggs[i].distinctUserAggRows = nil
		}
	}
	for i := range o.plan.Aggs {
		call := &o.plan.Aggs[i]
		d, ferr := o.finishAgg(&gr.aggs[i], call)
		if ferr != nil {
			return nil, ferr
		}
		out = append(out, d)
	}
	// GROUPING(...) columns: the bitmask depends only on which grouping
	// set produced this row, so it is materialised here rather than
	// evaluated per row above the node. Emitted between the aggregates
	// and the passthrough columns, matching the output schema
	// buildAggregateStage laid out. M0125-0048.
	for _, masks := range o.plan.GroupingMasks {
		if gr.setIdx < len(masks) {
			out = append(out, NewIntDatum(masks[gr.setIdx]))
		} else {
			out = append(out, NewIntDatum(0))
		}
	}
	out = append(out, gr.passthroughVals...)
	return out, nil
}

// nextSorted implements the sorted (AGG_SORTED) grouping strategy: the child
// is assumed to deliver rows in GROUP BY key order, so groups are collapsed by
// comparing each incoming key run against the current group's key rather than
// hashing (nodeAgg.c agg_retrieve_direct, postgres/src/backend/executor/
// nodeAgg.c:2280-2619). Like agg_retrieve_direct it streams: each call reads
// the child up to the first row of the next group and returns the group that
// row closed, so a LIMIT above stops the child after the group that completes
// it (M0122-0012 slice 44 — the path first drained the child in Open, which
// returned the same rows but always read all of the input). It emits one row
// per key RUN in input order and never runs the emit-time key sort (the child
// is already sorted, so input order IS key order). The finalize/emit step is
// shared with the hash path via finalizeGroup, so the two strategies can never
// diverge on shared-state sync, finishAgg, GROUPING mask or passthrough
// semantics. M0134-0001 S8.
//
// Invariant: the caller (Open) only routes here when GroupingSets == nil,
// len(GroupExprs) > 0 and Mode == AggModeSimple, so there is exactly one
// implicit grouping set holding every group column and setIdx is always 0.
func (o *aggregateOp) nextSorted() (TupleSlot, error) {
	nGroupCols := len(o.plan.GroupExprs)
	for !o.sEOF {
		slot, err := o.child.Next()
		if err == EOF {
			o.sEOF = true
			break
		}
		if err != nil {
			return nil, err
		}
		if o.ctx != nil && o.ctx.Ctx != nil {
			if cerr := o.ctx.Ctx.Err(); cerr != nil {
				return nil, statementCanceled(cerr)
			}
		}
		allVals, err := o.evalGroupValsScratch(slot)
		if err != nil {
			return nil, err
		}
		var out Row
		emit := false
		if o.sCur == nil || !o.sameSortedGroup(allVals) {
			// Group boundary: finalize the previous group, then start a fresh
			// one from this row. The previous group is returned once this
			// row has been absorbed, so the calls run in the order the
			// drained loop ran them.
			gr := o.sCur
			if gr != nil {
				if out, err = o.finalizeGroup(gr); err != nil {
					return nil, err
				}
				emit = true
			} else {
				gr = o.sFree
			}
			// The finalized group's runtime carries the new group
			// (M0122-0012 slice 87). finalizeGroup has copied everything the
			// emitted row holds into a fresh row, and nothing else refers to
			// the runtime, so clearing it is starting from the zero runtime
			// the allocation gave: each aggRuntime is 704 bytes, and TPC-DS
			// Q78's (item, customer) groups are mostly one row each, so the
			// three per group were allocated and cleared for nearly every
			// input row. Clearing drops the old values' references without
			// touching what they point to, which the emitted row may share.
			if gr == nil || len(gr.aggs) != len(o.plan.Aggs) {
				gr = &groupRuntime{aggs: make([]aggRuntime, len(o.plan.Aggs))}
			} else {
				clear(gr.aggs)
			}
			// Evaluate passthrough (functionally-determined) columns from the
			// first row of the group — identical to the hash path's group
			// creation.
			var ptVals Row
			if len(o.plan.Passthrough) > 0 {
				ptVals = reuseRowLen(gr.passthroughVals, len(o.plan.Passthrough))
				for i, expr := range o.plan.Passthrough {
					v, err := evalExprSlot(expr, slot, o.ctx)
					if err != nil {
						return nil, err
					}
					ptVals[i] = o.retain(v)
				}
			}
			// The group's values leave the scratch vector here, detached
			// from the input arena (the M0073-0004 retention boundary), and
			// its per-column keys are kept in sCurKey for sameSortedGroup.
			var gv Row
			o.sCurKey, o.sCurEnds = o.sCurKey[:0], o.sCurEnds[:0]
			if nGroupCols > 0 {
				gv = reuseRowLen(gr.groupValues, nGroupCols)
				for i, v := range allVals {
					gv[i] = o.retain(v)
					o.sCurKey = o.appendGroupColKey(o.sCurKey, i, gv[i])
					o.sCurEnds = append(o.sCurEnds, len(o.sCurKey))
				}
			}
			gr.setIdx, gr.groupValues, gr.passthroughVals = 0, gv, ptVals
			o.sCur = gr
		}
		o.currentRowVersion++
		for i := range o.plan.Aggs {
			call := &o.plan.Aggs[i]
			// For user-defined aggregates with shared transition state, only the
			// "leader" (first call with this SharedStateSlot) calls sfunc. Followers
			// skip applyAgg — they will be synced from the leader's final state just
			// before finishAgg. M0097-0035.
			if call.SharedStateSlot >= 0 && call.UserAgg != nil && i > 0 {
				isFollower := false
				for j := 0; j < i; j++ {
					if o.plan.Aggs[j].SharedStateSlot == call.SharedStateSlot {
						isFollower = true
						break
					}
				}
				if isFollower {
					continue
				}
			}
			if err := o.applyAgg(&o.sCur.aggs[i], call, slot, i); err != nil {
				return nil, err
			}
		}
		if emit {
			return o.emitSorted(out), nil
		}
	}
	if o.sCur == nil {
		return nil, EOF
	}
	out, err := o.finalizeGroup(o.sCur)
	o.sFree, o.sCur = o.sCur, nil
	if err != nil {
		return nil, err
	}
	return o.emitSorted(out), nil
}

// emitSorted returns one finalized group through the operator's reused slot,
// as Next does for the materialised paths.
func (o *aggregateOp) emitSorted(row Row) TupleSlot {
	o.slot.schema = o.schema
	o.slot.row = row
	return &o.slot
}

// sameSortedGroup reports whether a row's grouping values (the scratch vector
// evalGroupValsScratch fills) belong to the current sorted group: each
// column's key — datumKey of the value, bpchar padding stripped where gkForms
// says so, exactly the part evalGroupExprs built — equals the group's stored
// part. It is sameGroupKey(the group's parts, parts) without building parts: one
// reused buffer and an allocation-free string comparison per column, where
// the per-row values row, parts slice and key strings were allocated for
// every input row of a sorted Group (M0122-0012 slice 58, TPC-DS Q97).
func (o *aggregateOp) sameSortedGroup(vals Row) bool {
	if len(vals) != len(o.sCurEnds) {
		return false
	}
	start := 0
	for i, v := range vals {
		o.sKeyBuf = o.appendGroupColKey(o.sKeyBuf[:0], i, v)
		end := o.sCurEnds[i]
		if string(o.sKeyBuf) != string(o.sCurKey[start:end]) {
			return false
		}
		start = end
	}
	return true
}

// sameGroupKey reports whether two per-column key vectors denote the same
// group. The hash path builds its map key by joining these same parts with a
// literal separator (setGroupKey, single-set case), so element-wise equality
// makes the EXACT same grouping decision — including NULL keys, which
// datumKey renders identically for both paths. M0134-0001 S8.
func sameGroupKey(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// compileAggExprs compiles each aggregate call's transition expressions
// into this op's slab (E-06, the agg twin of compileExecExprs). Called
// once per Open from the plan.Aggs calls the loops evaluate
// (same-split discipline). Whole-call decline for UserAgg (their args
// stay interpreted — see aggEvalVal). Rebuilds unconditionally;
// direct-driven ops (window helper, tests) run interpreted via the
// idx<0 / uncompiled path in aggEvalVal. Mandates buildExpr (never
// buildExprCtx — volatile timing must not change).
func (o *aggregateOp) compileAggExprs() {
	o.aggExprs = o.aggExprs[:0]
	o.aggCompiled = false
	if o.plan == nil {
		return
	}
	n := len(o.plan.Aggs)
	o.aggArgNodes = make([]int32, n)
	o.aggFilterNodes = make([]int32, n)
	o.aggArg2Nodes = make([]int32, n)
	o.aggExtraNodes = make([][]int32, n)
	o.aggOrderNodes = make([][]int32, n)
	o.aggWGOrderNodes = make([][]int32, n)
	o.aggDeclined = make([]bool, n)
	for i := range o.plan.Aggs {
		call := &o.plan.Aggs[i]
		if call.UserAgg != nil {
			// Whole-call decline: Filter/Arg/Arg2/ExtraArgs/OrderBy
			// all stay interpreted (shared transition machinery).
			o.aggDeclined[i] = true
			o.aggArgNodes[i] = noExpr
			o.aggFilterNodes[i] = noExpr
			o.aggArg2Nodes[i] = noExpr
			continue
		}
		o.aggArgNodes[i] = o.aggExprs.buildExpr(call.Arg)
		o.aggFilterNodes[i] = o.aggExprs.buildExpr(call.Filter)
		o.aggArg2Nodes[i] = o.aggExprs.buildExpr(call.Arg2)
		o.aggExtraNodes[i] = make([]int32, len(call.ExtraArgs))
		for ei, ea := range call.ExtraArgs {
			o.aggExtraNodes[i][ei] = o.aggExprs.buildExpr(ea)
		}
		o.aggOrderNodes[i] = make([]int32, len(call.OrderBy))
		for ki, sk := range call.OrderBy {
			o.aggOrderNodes[i][ki] = o.aggExprs.buildExpr(sk.Expr)
		}
		o.aggWGOrderNodes[i] = make([]int32, len(call.WithinGroupOrderBy))
		for ki, sk := range call.WithinGroupOrderBy {
			o.aggWGOrderNodes[i][ki] = o.aggExprs.buildExpr(sk.Expr)
		}
	}
	o.aggCompiled = true
}

// aggEvalList evaluates one transition expression from a per-call node
// list: the compiled fast path when this call index is compiled and not
// declined, interpreted otherwise (window helper via idx<0, declined
// UserAgg calls, direct-driven test ops, length mismatch). Nil
// expressions yield NullDatum without evaluation on either path.
func (o *aggregateOp) aggEvalList(nodes []int32, idx int, e optimizer.Expr, slot TupleSlot) (Datum, error) {
	if e == nil {
		return NullDatum, nil
	}
	if idx >= 0 && idx < len(o.aggDeclined) && !o.aggDeclined[idx] && o.aggCompiled &&
		idx < len(nodes) {
		return evalFastExpr(o.aggExprs, nodes[idx], slot, o.ctx)
	}
	return evalExprSlot(e, slot, o.ctx)
}

// aggEvalList2 is aggEvalList for per-call element lists (ExtraArgs,
// OrderBy keys): sub selects the element. Same fallback contract.
func (o *aggregateOp) aggEvalList2(nodes [][]int32, idx, sub int, e optimizer.Expr, slot TupleSlot) (Datum, error) {
	if e == nil {
		return NullDatum, nil
	}
	if idx >= 0 && idx < len(o.aggDeclined) && !o.aggDeclined[idx] && o.aggCompiled &&
		idx < len(nodes) && sub >= 0 && sub < len(nodes[idx]) {
		return evalFastExpr(o.aggExprs, nodes[idx][sub], slot, o.ctx)
	}
	return evalExprSlot(e, slot, o.ctx)
}

// applyAgg folds one input row into one aggregate's transition state. call
// points into o.plan.Aggs: a 320-byte AggregateCall passed by value, and
// before that copied by the caller's range loop, was two copies per aggregate
// per row (M0122-0012 slice 16). applyAgg only reads it.
func (o *aggregateOp) applyAgg(st *aggRuntime, call *optimizer.AggregateCall, slot TupleSlot, idx int) error {
	// FILTER (WHERE condition): skip this row if the condition is false/null.
	// M0097-0007.
	if call.Filter != nil {
		fv, ferr := o.aggEvalList(o.aggFilterNodes, idx, call.Filter, slot)
		if ferr != nil {
			return ferr
		}
		if fv.IsNull() || fv.Kind != KindBool || !fv.BoolValue() {
			return nil // skip row — filter not satisfied
		}
	}

	name := o.aggLowerName(idx, call.Name)
	if call.Star {
		if call.UserAgg != nil {
			// User-defined star aggregate (e.g. newcnt(*)) — call sfunc with state only.
			ua := call.UserAgg
			if !st.userStateSet {
				st.userState = userAggInitState(ua)
				st.userStateSet = true
			}
			newState, serr := executeAggFunc(ua, aggTransition, []Datum{st.userState}, o.ctx)
			if sfuncRaised(serr) {
				return serr
			}
			if serr == nil {
				st.userState = o.retain(newState)
			}
			st.hasValue = true
			return nil
		}
		if name != "count" {
			return &ExecError{Code: "0A000", Pos: call.Pos(), Message: fmt.Sprintf("aggregate %s(*) is not supported", call.Name)}
		}
		if call.Distinct {
			return &ExecError{Code: "0A000", Pos: call.Pos(), Message: "count(distinct *) is not supported"}
		}
		st.count++
		st.hasValue = true
		return nil
	}

	// Ordered-set aggregates (WITHIN GROUP): accumulate sort-key values per row.
	// The direct arg (call.Arg, e.g. the fraction p in percentile_cont(p)) is
	// evaluated lazily in finishAgg from the first row's value. M0097-0035.
	if call.WithinGroup && len(call.WithinGroupOrderBy) > 0 {
		// Evaluate the direct argument (call.Arg) from the first row.
		// If evaluation fails (e.g. rank('fred') with int ORDER BY), propagate
		// the error so the caller sees "invalid input syntax" instead of NULL.
		if !st.withinGroupDirectArgSet && call.Arg != nil {
			v, verr := o.aggEvalList(o.aggArgNodes, idx, call.Arg, slot)
			if verr != nil {
				return verr
			}
			v = o.retain(v)
			st.withinGroupDirectArg = v
			st.withinGroupDirectArgSet = true
			// Evaluate additional direct args for multi-arg hypothetical-set aggregates.
			if len(call.ExtraArgs) > 0 {
				st.withinGroupDirectArgs = make([]Datum, 1+len(call.ExtraArgs))
				st.withinGroupDirectArgs[0] = v
				for ei, ea := range call.ExtraArgs {
					ev, eerr := o.aggEvalList2(o.aggExtraNodes, idx, ei, ea, slot)
					if eerr != nil {
						return eerr
					}
					st.withinGroupDirectArgs[ei+1] = o.retain(ev)
				}
			}
		}
		row := make([]Datum, len(call.WithinGroupOrderBy))
		allNull := true
		for i, sk := range call.WithinGroupOrderBy {
			v, verr := o.aggEvalList2(o.aggWGOrderNodes, idx, i, sk.Expr, slot)
			if verr != nil {
				return verr
			}
			row[i] = o.retain(v)
			if !v.IsNull() {
				allNull = false
			}
		}
		if !allNull {
			st.withinGroupElems = append(st.withinGroupElems, row)
			st.hasValue = true
		}
		return nil
	}

	if call.Arg == nil {
		// Zero-arg extended aggregate stub — just count rows.
		st.count++
		return nil
	}
	// M0122-0012 C27: the same input row's argument, already evaluated for
	// an earlier grouping set, is reused. Only inline scalars are kept: a
	// value whose bytes live in Buf or an arena may sit in scratch that the
	// next aggregate's evaluation reuses, so it is evaluated again.
	var arg Datum
	if o.aggArgShare && o.aggArgSeen[idx] == o.aggArgRow {
		arg = o.aggArgVal[idx]
	} else {
		var err error
		if arg, err = o.aggEvalList(o.aggArgNodes, idx, call.Arg, slot); err != nil {
			return err
		}
		if o.aggArgShare && arg.Buf == nil && arg.ArenaID == 0 {
			o.aggArgVal[idx], o.aggArgSeen[idx] = arg, o.aggArgRow
		}
	}
	// For user-defined aggregates with a strict sfunc: skip rows where any arg is NULL.
	// STRICT means "returns null on null input" — sfunc not called when any arg is NULL.
	// This includes the state (first sfunc arg): if state is NULL, skip all subsequent rows.
	if call.UserAgg != nil && call.UserAgg.SFuncStrict {
		if st.userStateSet && st.userState.IsNull() {
			return nil // state went NULL; sfunc cannot be called (state is first arg, strict)
		}
		if arg.IsNull() {
			return nil
		}
		if call.Arg2 != nil {
			a2, err := o.aggEvalList(o.aggArg2Nodes, idx, call.Arg2, slot)
			if err != nil {
				return err
			}
			if a2.IsNull() {
				return nil
			}
		}
		for ei, ea := range call.ExtraArgs {
			eav, err := o.aggEvalList2(o.aggExtraNodes, idx, ei, ea, slot)
			if err != nil {
				return err
			}
			if eav.IsNull() {
				return nil
			}
		}
	}
	// For built-in aggregates: NULL handling depends on the aggregate.
	// array_agg includes NULLs; all others skip NULLs.
	jsonAgg, isJSONAgg := optimizer.JSONAggregate(name)
	isJSONAgg = isJSONAgg && call.UserAgg == nil
	if arg.IsNull() && name != "array_agg" && !isJSONAgg && call.UserAgg == nil {
		return nil
	}

	// User-defined DISTINCT aggregates: defer dedup to finishAgg for correct multi-arg handling.
	// Only apply the single-arg outer dedup for built-in aggregates. M0097-0035.
	if call.Distinct && call.UserAgg == nil {
		if st.distinct == nil {
			st.distinct = map[string]struct{}{}
		}
		k := datumKey(exprKeyForm(call.Arg, nil).of(o.ctx, arg))
		if _, literal := call.Arg2.(*optimizer.StringConst); (name == "string_agg" || jsonAgg.Object) && call.Arg2 != nil && !literal {
			d, err := o.aggEvalList(o.aggArg2Nodes, idx, call.Arg2, slot)
			if err != nil {
				return err
			}
			k += "\x00" + datumKey(d)
		}
		if _, seen := st.distinct[k]; seen {
			return nil
		}
		st.distinct[k] = struct{}{}
	}

	if isJSONAgg {
		var value Datum
		if jsonAgg.Object {
			v, err := o.aggEvalList(o.aggArg2Nodes, idx, call.Arg2, slot)
			if err != nil {
				return err
			}
			value = v
		}
		if st.json == nil {
			st.json = &jsonAggState{}
		}
		st.hasValue = true
		added, err := st.json.add(o.ctx, call, arg, value)
		if err != nil || !added || !sortsAggInput(call) {
			return err
		}
		keys, err := o.aggInputKeys(call, arg, idx, slot)
		st.json.keys = append(st.json.keys, keys)
		return err
	}

	switch name {
	case "count":
		st.count++
		st.hasValue = true
	case "sum", "avg":
		switch arg.Kind {
		case KindInterval:
			// interval_accum (timestamp.c do_interval_accum): infinities are
			// counted apart from the finite sum — floatSpecial carries the
			// sign, and both signs together are interval_sum/interval_avg's
			// "interval out of range" — and the finite inputs add with
			// finite_interval_pl's overflow check. M0149-0001h1a79.
			if arg.IsIntervalNotFinite() {
				kind := floatSpecialNegInf
				if arg.IsIntervalNoEnd() {
					kind = floatSpecialPosInf
				}
				st.floatSpecial = combineFloatSpecial(st.floatSpecial, kind)
				if st.floatSpecial == floatSpecialNaN {
					return intervalOutOfRange(call.Pos())
				}
				if st.numericSum.Kind != KindInterval {
					// Mark the state as an interval one; the finite sum
					// starts at zero.
					st.numericSum = NewIntervalDatumFull(0, 0, 0)
				}
			} else if st.numericSum.Kind != KindInterval {
				st.numericSum = arg
			} else {
				s, err := addIntervalInterval(st.numericSum, arg, false, call.Pos())
				if err != nil {
					return err
				}
				st.numericSum = s
			}
		case KindInt:
			st.sum += arg.Int
		case KindNumeric:
			if !st.hasValue || st.numericSum.Kind != KindNumeric {
				st.numericSum = Datum{Kind: KindNumeric, Scale: arg.Scale}
			}
			// M0122-0012: numericAdd's int64 lane, in place. With both
			// operands outside the big-mantissa lane and at one scale,
			// numericAdd aligns nothing and returns
			// Datum{KindNumeric, Int: a+b, Scale} when the add does not
			// overflow, which is exactly this update (st.numericSum carries
			// no other field). Anything else takes numericAdd.
			if st.numericSum.Flags&flagBigNumeric == 0 && arg.Flags&flagBigNumeric == 0 && st.numericSum.Scale == arg.Scale {
				if r, ok := addInt64Overflow(st.numericSum.Int, arg.Int); ok {
					st.numericSum.Int = r
					break
				}
			}
			s, err := numericAdd(st.numericSum, arg)
			if err != nil {
				return &ExecError{Code: "22003", Pos: call.Pos(), Message: err.Error()}
			}
			st.numericSum = s
		case KindString:
			// IEEE 754 special values and regular float strings from evalCast.
			// NaN dominates; +Inf/-Inf obey IEEE addition rules. M0097-0053 / M0097-0020.
			// Use case-insensitive and alias-aware comparisons since evalCast for
			// float8 returns the raw KindString value without normalization.
			sv := strings.TrimSpace(arg.StringValue())
			svLow := strings.ToLower(sv)
			switch {
			case svLow == "nan":
				st.floatSpecial = floatSpecialNaN
			case svLow == "infinity" || svLow == "+infinity" || svLow == "inf" || svLow == "+inf":
				switch st.floatSpecial {
				case floatSpecialNegInf:
					st.floatSpecial = floatSpecialNaN // +Inf + (-Inf) = NaN
				case floatSpecialNone:
					st.floatSpecial = floatSpecialPosInf
				}
			case svLow == "-infinity" || svLow == "-inf":
				switch st.floatSpecial {
				case floatSpecialPosInf:
					st.floatSpecial = floatSpecialNaN // -Inf + (+Inf) = NaN
				case floatSpecialNone:
					st.floatSpecial = floatSpecialNegInf
				}
			default:
				// Regular numeric string (e.g. from evalCast on float8/float4 column).
				// Parse and accumulate as KindNumeric. M0097-0020.
				m, scale, perr := parseNumeric(sv)
				if perr != nil {
					return &ExecError{Code: "42804", Pos: call.Pos(), Message: fmt.Sprintf("aggregate %s requires numeric argument in v0", name)}
				}
				numArg := newNumeric(m, int(scale))
				if !st.hasValue || st.numericSum.Kind != KindNumeric {
					st.numericSum = Datum{Kind: KindNumeric, Scale: numArg.Scale}
				}
				s, serr := numericAdd(st.numericSum, numArg)
				if serr != nil {
					return &ExecError{Code: "22003", Pos: call.Pos(), Message: serr.Error()}
				}
				st.numericSum = s
			}
		default:
			return &ExecError{Code: "42804", Pos: call.Pos(), Message: fmt.Sprintf("aggregate %s requires numeric argument in v0", name)}
		}
		st.count++
		st.hasValue = true
	case "min":
		if !st.hasValue {
			// M0073-0004 retention boundary: arena-backed
			// Datums must be promoted before storage in
			// st.value (next input page's Reset would
			// invalidate the arena bytes otherwise).
			st.value = o.retain(arg)
			st.hasValue = true
			return nil
		}
		cmp, err := compareValues(o.ctx, arg, st.value, call.Pos(), call.Arg)
		if err != nil {
			return err
		}
		if cmp < 0 || cmp == 0 && !identicalDatum(arg, st.value) {
			st.value = o.retain(arg)
		}
	case "max":
		if !st.hasValue {
			st.value = o.retain(arg)
			st.hasValue = true
			return nil
		}
		cmp, err := compareValues(o.ctx, arg, st.value, call.Pos(), call.Arg)
		if err != nil {
			return err
		}
		if cmp > 0 || cmp == 0 && !identicalDatum(arg, st.value) {
			st.value = o.retain(arg)
		}
	case "bool_and", "every":
		bv, ok := arg.Kind == KindBool && arg.BoolValue(), arg.Kind == KindBool
		if !ok {
			return nil
		}
		if !st.hasValue {
			st.boolResult = bv
			st.hasValue = true
		} else {
			st.boolResult = st.boolResult && bv
		}
	case "bool_or":
		bv, ok := arg.BoolValue(), arg.Kind == KindBool
		if !ok {
			return nil
		}
		if !st.hasValue {
			st.boolResult = bv
			st.hasValue = true
		} else {
			st.boolResult = st.boolResult || bv
		}
	case "bit_and":
		if arg.Kind == KindInt {
			if !st.hasValue {
				st.intResult = arg.Int
				st.hasValue = true
			} else {
				st.intResult &= arg.Int
			}
		} else if arg.Kind == KindString {
			// BIT(n) type: parse binary string like "B0101" or "0101".
			bstr := arg.StringValue()
			bstr = strings.TrimPrefix(strings.TrimPrefix(bstr, "B"), "b")
			if v, err := strconv.ParseInt(bstr, 2, 64); err == nil {
				if !st.hasValue {
					st.intResult = v
					st.strResult = fmt.Sprintf("b%d", len(bstr))
					st.hasValue = true
				} else {
					st.intResult &= v
				}
			}
		}
	case "bit_or":
		if arg.Kind == KindInt {
			if !st.hasValue {
				st.intResult = arg.Int
				st.hasValue = true
			} else {
				st.intResult |= arg.Int
			}
		} else if arg.Kind == KindString {
			bstr := arg.StringValue()
			bstr = strings.TrimPrefix(strings.TrimPrefix(bstr, "B"), "b")
			if v, err := strconv.ParseInt(bstr, 2, 64); err == nil {
				if !st.hasValue {
					st.intResult = v
					st.strResult = fmt.Sprintf("b%d", len(bstr))
					st.hasValue = true
				} else {
					st.intResult |= v
				}
			}
		}
	case "bit_xor":
		if arg.Kind == KindInt {
			if !st.hasValue {
				st.intResult = arg.Int
				st.hasValue = true
			} else {
				st.intResult ^= arg.Int
			}
		} else if arg.Kind == KindString {
			bstr := arg.StringValue()
			bstr = strings.TrimPrefix(strings.TrimPrefix(bstr, "B"), "b")
			if v, err := strconv.ParseInt(bstr, 2, 64); err == nil {
				if !st.hasValue {
					st.intResult = v
					st.strResult = fmt.Sprintf("b%d", len(bstr))
					st.hasValue = true
				} else {
					st.intResult ^= v
				}
			}
		}
	case "string_agg":
		// string_agg(expr, delimiter) — accumulate in strAccum with delimiter.
		// For bytea values, st.boolResult=true signals bytea mode: the RAW
		// bytes are accumulated (a Go string is just a byte sequence — no hex
		// encoding here), and finishAgg's "string_agg" case renders the
		// concatenated bytes through byteaOutMode once, at the end, under the
		// session's `bytea_output` GUC. Before M0134-0001 S12 this hex-encoded
		// every piece INLINE during accumulation, which threw the raw bytes
		// away before the GUC could ever be consulted — `SET bytea_output =
		// 'escape'; select string_agg(x::text::bytea, ','::bytea) from ...`
		// stayed hex forever regardless of the GUC. That specific case is
		// fixed by this slice (verified: `1,2,3`, not `\x313233`).
		//
		// The delimiter itself is coerced through byteaOperand, which mirrors
		// PG's `parse_coerce.c coerce_type` UNKNOWNOID-Const branch: once
		// overload resolution locks in `string_agg(bytea,bytea)` (pg_proc oid
		// 3545), an untyped literal delimiter like `','` (no `::bytea` cast)
		// is run through the target type's typinput (`byteain`) rather than
		// dropped. goopg has no per-overload aggregate-arg dispatch to do this
		// at analyze time, so it happens here at accumulation time instead,
		// using the same `byteaOperand` helper already shared by other bytea
		// operator sites (M0125-0021). An invalid-bytea-input delimiter keeps
		// today's behaviour (empty separator, no error) per byteaOperand's
		// contract, matching how those sibling sites already handle it.
		if arg.Kind == KindBytes {
			raw := string(arg.BytesValue())
			delimRaw := ""
			if call.Arg2 != nil {
				dv, err := o.aggEvalList(o.aggArg2Nodes, idx, call.Arg2, slot)
				if err != nil {
					return err
				}
				if !dv.IsNull() {
					if b, ok := byteaOperand(dv); ok {
						delimRaw = string(b)
					}
				}
			}
			st.boolResult = true // bytea mode flag
			if sortsAggInput(call) {
				st.strElems = append(st.strElems, raw)
				st.strDelims = append(st.strDelims, delimRaw)
				keys, err := o.aggInputKeys(call, arg, idx, slot)
				if err != nil {
					return err
				}
				st.strElemKeys = append(st.strElemKeys, keys)
				st.hasValue = true
				break
			}
			if st.hasValue {
				st.strAccum = append(st.strAccum, delimRaw...)
			} else {
				st.strFirstDelim = delimRaw
			}
			st.strAccum = append(st.strAccum, raw...)
			st.hasValue = true
			break
		}
		// Text string_agg: evaluate the delimiter from Arg2.
		delim := ""
		if call.Arg2 != nil {
			dv, derr := o.aggEvalList(o.aggArg2Nodes, idx, call.Arg2, slot)
			if derr != nil {
				return derr
			}
			if !dv.IsNull() {
				delim = exprText(o.ctx, call.Arg2, dv)
			}
		}
		sv := OutputText(o.ctx, call.InputType, arg)
		// With the aggregate's own ORDER BY, concatenation must wait for the
		// sort (M0125-0019) — see the strElems comment on aggRuntime.
		if sortsAggInput(call) {
			st.strElems = append(st.strElems, sv)
			st.strDelims = append(st.strDelims, delim)
			keys, err := o.aggInputKeys(call, arg, idx, slot)
			if err != nil {
				return err
			}
			st.strElemKeys = append(st.strElemKeys, keys)
			st.hasValue = true
			break
		}
		if st.hasValue {
			st.strAccum = append(st.strAccum, delim...)
		} else {
			st.strFirstDelim = delim
		}
		st.strAccum = append(st.strAccum, sv...)
		st.hasValue = true
	case "array_agg":
		// array_agg(expr [ORDER BY sort_list]) — accumulate per-row elements.
		// NULLs are included as array elements (PostgreSQL semantics).
		// Elements are stored as their Format() string (DateStyle-aware for
		// KindTime); finishAgg wraps them in PG's text-array literal syntax.
		// Numeric kinds (int, numeric, oid) and string kinds (text, char,
		// varchar) all round-trip through Format() identically to how a
		// SELECT would print them.
		elemStr := ""
		isNull := arg.IsNull()
		if call.InputType.IsArray || strings.HasSuffix(call.InputType.Name, "[]") {
			// M0146-0033: array_agg(anyarray) is array_agg_array_transfn
			// (array_userfuncs.c): every input is a sub-array of the result,
			// one dimension deeper — `{{1},{2}}`, never the text array
			// `{"{1}","{2}"}` the element arm produces.
			text, shape, err := subArrayElement(arg, o.ctx)
			if err != nil {
				return err
			}
			// accumArrayResultArr's order: the first input may not be
			// empty; every later one (empty included) must match its dims.
			if st.arrayOfArrays {
				if !sameArrayShape(shape, st.arrayShape) {
					return &ExecError{Code: "2202E", Message: "cannot accumulate arrays of different dimensionality"}
				}
			} else if len(shape) == 0 {
				return &ExecError{Code: "2202E", Message: "cannot accumulate empty arrays"}
			}
			st.arrayOfArrays = true
			st.arrayShape = shape
			elemStr = text
		} else if !isNull {
			elemStr = fieldText(o.ctx, call.InputType, arg)
		}
		st.arrayElems = append(st.arrayElems, elemStr)
		st.arrayElemNull = append(st.arrayElemNull, isNull)
		// Evaluate ORDER BY expressions for later sorting in finishAgg.
		// E-06: compiled per-key eval (error→NULL preserved verbatim;
		// materialization inside the helper, as before).
		if sortsAggInput(call) {
			keys, err := o.aggInputKeys(call, arg, idx, slot)
			if err != nil {
				return err
			}
			st.arrayElemKeys = append(st.arrayElemKeys, keys)
		}
		st.hasValue = true
	case "any_value":
		// any_value(x) — return the first non-null value seen.
		if !st.hasValue && !arg.IsNull() {
			st.value = o.retain(arg)
			st.hasValue = true
		}
	default:
		// User-defined aggregates (CREATE AGGREGATE): call sfunc on each row.
		if call.UserAgg != nil {
			// For DISTINCT or ORDER BY aggregates, accumulate all arg vectors for
			// deduplication and/or sorting in finishAgg. M0097-0035.
			// Non-DISTINCT with ORDER BY also needs row accumulation so rows can
			// be sorted before sfunc calls (PostgreSQL semantics). M0097-0113.
			// M0148-0001j: a presorted aggregate (PG's aggpresorted) already
			// receives its group's inputs in sort-list order, so it takes the
			// per-row path below, dropping DISTINCT repeats there.
			if (call.Distinct || len(call.OrderBy) > 0) && !call.Presorted {
				// Build row: [sortKey0, ..., arg0, arg1, ...extraArgs].
				// Sort keys first (for ORDER BY), then arg values for sfunc. M0097-0035.
				nSortKeys := len(call.OrderBy)
				row := make([]Datum, 0, nSortKeys+1+1+len(call.ExtraArgs))
				// Evaluate sort keys first.
				for _, sk := range call.OrderBy {
					kv, err := evalExprSlot(sk.Expr, slot, o.ctx)
					if err != nil {
						return err
					}
					row = append(row, o.retain(kv))
				}
				// Then arg values.
				row = append(row, o.retain(arg))
				// Arg2
				if call.Arg2 != nil {
					a2, a2err := evalExprSlot(call.Arg2, slot, o.ctx)
					if a2err != nil {
						return a2err
					}
					row = append(row, o.retain(a2))
				}
				// ExtraArgs
				for _, ea := range call.ExtraArgs {
					ev, everr := evalExprSlot(ea, slot, o.ctx)
					if everr != nil {
						return everr
					}
					row = append(row, o.retain(ev))
				}
				st.distinctUserAggRows = append(st.distinctUserAggRows, row)
				st.hasValue = true
				return nil
			}
			ua := call.UserAgg
			// Initialize state from InitCond on first call.
			if !st.userStateSet {
				st.userState = userAggInitState(ua)
				st.userStateSet = true
			}
			// Build args: [state, arg1, arg2, ...extraArgs].
			sfuncArgs := []Datum{st.userState}
			if ua.Variadic && !call.Variadic {
				// For variadic aggregates, bundle all input args into a single array
				// (the sfunc expects state + VARIADIC anyarray). M0097-0117.
				var elems []string
				elems = append(elems, fieldText(o.ctx, call.InputType, arg))
				if call.Arg2 != nil {
					a2, a2err := evalExprSlot(call.Arg2, slot, o.ctx)
					if a2err != nil {
						return a2err
					}
					elems = append(elems, fieldText(o.ctx, optimizer.ExprType(call.Arg2), a2))
				}
				for _, ea := range call.ExtraArgs {
					ev, everr := evalExprSlot(ea, slot, o.ctx)
					if everr != nil {
						return everr
					}
					elems = append(elems, fieldText(o.ctx, optimizer.ExprType(ea), ev))
				}
				sfuncArgs = append(sfuncArgs, NewStringDatum(formatTextArray(elems)))
			} else {
				sfuncArgs = append(sfuncArgs, arg)
				// Evaluate optional second argument.
				if call.Arg2 != nil {
					arg2, a2err := evalExprSlot(call.Arg2, slot, o.ctx)
					if a2err != nil {
						return a2err
					}
					sfuncArgs = append(sfuncArgs, arg2)
				}
				// Evaluate any extra arguments beyond the second (3-arg+ user aggregates).
				for _, ea := range call.ExtraArgs {
					ev, everr := evalExprSlot(ea, slot, o.ctx)
					if everr != nil {
						return everr
					}
					sfuncArgs = append(sfuncArgs, ev)
				}
			}
			if call.Distinct && call.Presorted {
				// nodeAgg's EEOP_AGG_PRESORTED_DISTINCT_* step: an input equal
				// to one already seen in this group makes no transition call.
				// Keyed like the buffered path's dedupe (datumKey per
				// argument) and over the whole group, not just the previous
				// row, so a mis-ordered input can only reorder calls.
				k := distinctArgsKey(o.ctx, call, sfuncArgs[1:])
				if _, dup := st.presortedSeen[k]; dup {
					st.hasValue = true
					return nil
				}
				if st.presortedSeen == nil {
					st.presortedSeen = map[string]struct{}{}
				}
				st.presortedSeen[k] = struct{}{}
			}
			newState, serr := executeAggFunc(ua, aggTransition, sfuncArgs, o.ctx)
			if sfuncRaised(serr) {
				return serr
			}
			if serr == nil {
				st.userState = newState
			}
			st.hasValue = true
			return nil
		}
		// Variance/stddev aggregates: accumulate float sum and sum of squares.
		// M0097-0007.
		switch strings.ToLower(call.Name) {
		case "var_pop", "var_samp", "stddev_pop", "stddev_samp", "stddev", "variance":
			if !arg.IsNull() {
				// For integer inputs, use exact big.Int arithmetic (matching PG int4_accum/int8_accum).
				inputIsInt := func() bool {
					switch strings.ToLower(call.InputType.Name) {
					case "int2", "int4", "int8", "int", "integer", "smallint", "bigint",
						"serial", "bigserial", "smallserial":
						return true
					}
					return false
				}
				if arg.Kind == KindInt && arg.Int >= math.MinInt32 && arg.Int <= math.MaxInt32 && inputIsInt32(call.InputType.Name) {
					st.intExact, st.int128On = true, true
					st.sx128.addInt64(arg.Int)
					st.sxx128.addUint64(uint64(arg.Int * arg.Int))
					st.count++
					break
				}
				if arg.Kind == KindInt && inputIsInt() {
					if !st.intExact {
						st.intExact = true
						st.intSx = new(big.Int)
						st.intSxx = new(big.Int)
					}
					v := big.NewInt(arg.Int)
					st.intSx.Add(st.intSx, v)
					st.intSxx.Add(st.intSxx, new(big.Int).Mul(v, v))
					st.count++
					break
				}
				// For pure numeric inputs (not float4/float8 cast), use exact rational
				// arithmetic matching PG's numeric_accum path. M0097-0125.
				if arg.Kind == KindNumeric && !isFloat4TypeName(call.InputType.Name) &&
					strings.ToLower(call.InputType.Name) != "float4" &&
					strings.ToLower(call.InputType.Name) != "float8" &&
					strings.ToLower(call.InputType.Name) != "real" &&
					strings.ToLower(call.InputType.Name) != "double precision" {
					if st.numericSx == nil {
						st.numericExact = true
						st.numericSx = new(big.Rat)
						st.numericSxx = new(big.Rat)
					}
					numStr := numericText(arg)
					x := new(big.Rat)
					if _, ok := x.SetString(numStr); ok {
						st.numericSx.Add(st.numericSx, x)
						x2 := new(big.Rat).Mul(x, x)
						st.numericSxx.Add(st.numericSxx, x2)
						st.numericScale = max(st.numericScale, numericTextScale(numStr))
					}
					st.count++
					break
				}
				var f float64
				switch arg.Kind {
				case KindInt:
					f = float64(arg.Int)
				case KindNumeric:
					f, _ = strconv.ParseFloat(numericText(arg), 64)
				case KindString:
					f, _ = strconv.ParseFloat(arg.StringValue(), 64)
				}
				// For float4 input, round through float32 to match PG's float4_accum
				// semantics (PG stores float4 as 4-byte IEEE 754; accumulation uses the
				// float32-precision value, not the original decimal string). M0097-0115.
				if isFloat4TypeName(call.InputType.Name) {
					f = float64(float32(f))
				}
				// Youngs-Cramer algorithm: numerically stable for large-offset inputs.
				// tmp = x*N - Sx avoids subtracting two large nearly-equal values.
				// NaN/Inf propagates through the computation; we mark floatM2 = NaN
				// so the final result is NaN regardless of count (matches PG behavior).
				st.count++
				st.floatSx += f
				if math.IsNaN(f) || math.IsInf(f, 0) {
					st.floatM2 = math.NaN()
				} else if st.count > 1 && !math.IsNaN(st.floatM2) {
					tmp := f*float64(st.count) - st.floatSx
					st.floatM2 += tmp * tmp / (float64(st.count) * float64(st.count-1))
				}
			}
		case "regr_count", "regr_sxx", "regr_syy", "regr_sxy",
			"regr_avgx", "regr_avgy", "regr_r2", "regr_slope", "regr_intercept",
			"covar_pop", "covar_samp", "corr":
			// Two-argument regression aggregates. First arg is y (dependent),
			// second arg is x (independent). M0097-0020.
			if call.Arg2 == nil {
				break
			}
			arg2, a2err := o.aggEvalList(o.aggArg2Nodes, idx, call.Arg2, slot)
			if a2err != nil {
				return a2err
			}
			if arg2.IsNull() {
				break // skip row if either arg is NULL
			}
			y := aggDatumToFloat64(arg)
			x := aggDatumToFloat64(arg2)
			// For float4 input, round through float32 to match PG's float4_accum. M0097-0115.
			if isFloat4TypeName(call.InputType.Name) {
				y = float64(float32(y))
				x = float64(float32(x))
			}
			st.regrN++
			st.regrSumX += x
			st.regrSumY += y
			st.regrSumXX += x * x
			st.regrSumXY += x * y
			st.regrSumYY += y * y
		default:
			st.count++
			if arg.Kind == KindInt {
				st.sum += arg.Int
			}
		}
	}
	return nil
}

// evalAggOrderByKeys evaluates an aggregate call's own ORDER BY expressions
// against the current input row and materialises them, so finishAgg can sort
// the accumulated pieces later. E-06: per-key compiled eval via aggEvalList2.
func (o *aggregateOp) evalAggOrderByKeys(orderBy []optimizer.SortKey, idx int, slot TupleSlot) ([]Datum, error) {
	if len(orderBy) == 0 {
		return nil, nil
	}
	keys := make([]Datum, 0, len(orderBy))
	for ki, sk := range orderBy {
		kv, err := o.aggEvalList2(o.aggOrderNodes, idx, ki, sk.Expr, slot)
		if err != nil {
			return nil, err
		}
		keys = append(keys, o.retain(kv))
	}
	return keys, nil
}

// aggInputSort is the order in which array_agg and string_agg take their input:
// their ORDER BY, or the argument itself for DISTINCT, whose duplicates
// PostgreSQL finds by sorting. It is empty if the input is sorted already.
func aggInputSort(call *optimizer.AggregateCall) []optimizer.SortKey {
	if len(call.OrderBy) == 0 && call.Distinct && !call.Presorted {
		return []optimizer.SortKey{{Expr: call.Arg}}
	}
	return call.OrderBy
}

func sortsAggInput(call *optimizer.AggregateCall) bool {
	return len(call.OrderBy) > 0 || call.Distinct && !call.Presorted
}

func (o *aggregateOp) aggInputKeys(call *optimizer.AggregateCall, arg Datum, idx int, slot TupleSlot) ([]Datum, error) {
	if len(call.OrderBy) == 0 {
		keys := []Datum{o.retain(arg)}
		if call.Arg2 != nil { // string_agg or an aggregate of JSON objects
			d, err := o.aggEvalList(o.aggArg2Nodes, idx, call.Arg2, slot)
			if err != nil {
				return nil, err
			}
			keys = append(keys, o.retain(d))
		}
		return keys, nil
	}
	return o.evalAggOrderByKeys(call.OrderBy, idx, slot)
}

// aggOrderBySortedIdx returns the permutation that puts the accumulated
// per-row key tuples into the aggregate's ORDER BY order. PostgreSQL performs
// this sort inside the aggregate, before the transition function runs
// (postgres/src/backend/executor/nodeAgg.c, process_ordered_aggregate_single),
// so it decides the aggregate's value and not merely its presentation.
//
// The sort is STABLE: rows whose keys compare equal keep arrival order, which
// is what PG's tuplesort gives for an aggregate whose sort keys do not fully
// determine the order.
//
// Shared by array_agg and string_agg — the two ordering-sensitive built-ins in
// finishAgg's switch. They diverged once already (string_agg simply ignored
// ORDER BY, M0125-0019); one comparator keeps them from diverging again.
func aggOrderBySortedIdx(ctx *Context, keys [][]Datum, orderBy []optimizer.SortKey) []int {
	idx := make([]int, len(keys))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ka, kb := keys[idx[a]], keys[idx[b]]
		for ki := range ka {
			if ki >= len(kb) {
				break
			}
			akNull, bkNull := ka[ki].IsNull(), kb[ki].IsNull()
			if akNull && bkNull {
				continue
			}
			// NullsFirst is already resolved by the planner to PG's
			// defaults (ASC→NULLS LAST, DESC→NULLS FIRST) via
			// sortByNullsFirst, so it is read verbatim here.
			nullsFirst := false
			desc := false
			if ki < len(orderBy) {
				nullsFirst = orderBy[ki].NullsFirst
				desc = orderBy[ki].Desc
			}
			if akNull {
				return nullsFirst
			}
			if bkNull {
				return !nullsFirst
			}
			cmp, err := compareValues(ctx, ka[ki], kb[ki], 0, sortKeyExprAt(orderBy, ki))
			if err != nil || cmp == 0 {
				continue
			}
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return false
	})
	return idx
}

// aggDatumToFloat64 converts any numeric datum to float64 for aggregate computation.
// isFloat4TypeName returns true for float4/real (single-precision) types.
// Used to apply float32 rounding for PG-compatible float4 aggregate semantics.
// withinGroupTupleLT returns true if row < directArgs in the hypothetical-set ordering.
// It performs lexicographic comparison of the row's sort-key tuple against directArgs
// respecting each sort key's ASC/DESC direction and NULL handling.
func withinGroupTupleLT(ctx *Context, row []Datum, directArgs []Datum, sortKeys []optimizer.SortKey) bool {
	n := len(sortKeys)
	if n > len(row) {
		n = len(row)
	}
	if n > len(directArgs) {
		n = len(directArgs)
	}
	for i := 0; i < n; i++ {
		ri, di := row[i], directArgs[i]
		rNull, dNull := ri.IsNull(), di.IsNull()
		if rNull && dNull {
			continue // equal, move to next key
		}
		sk := sortKeys[i]
		nullsFirst := sk.NullsFirst
		// For DESC: default nulls FIRST; for ASC: default nulls LAST.
		if rNull {
			// row is NULL: comes before non-NULL if nullsFirst
			return nullsFirst
		}
		if dNull {
			// direct arg is NULL: row is non-NULL, comes after NULL if nullsFirst
			return !nullsFirst
		}
		cmp, err := compareValues(ctx, ri, di, 0, sk.Expr)
		if err != nil {
			return false
		}
		if cmp == 0 {
			continue // equal on this key, check next
		}
		if sk.Desc {
			return cmp > 0 // DESC: row > direct means row sorts BEFORE direct (is "less" in rank order)
		}
		return cmp < 0
	}
	return false // equal on all keys: not strictly less than
}

// compareDatumWithNullsFirst compares two Datums respecting nullsFirst and desc flags.
// Returns negative if a < b, zero if equal, positive if a > b in the sort order.
func compareDatumWithNullsFirst(ctx *Context, a, b Datum, nullsFirst bool, desc bool, e optimizer.Expr) (int, error) {
	aNull, bNull := a.IsNull(), b.IsNull()
	if aNull && bNull {
		return 0, nil
	}
	if aNull {
		if nullsFirst {
			return -1, nil
		}
		return 1, nil
	}
	if bNull {
		if nullsFirst {
			return 1, nil
		}
		return -1, nil
	}
	cmp, err := compareValues(ctx, a, b, 0, e)
	if err != nil {
		return 0, err
	}
	if desc {
		return -cmp, nil
	}
	return cmp, nil
}

func isFloat4TypeName(name string) bool {
	switch strings.ToLower(name) {
	case "float4", "real":
		return true
	default:
		return false
	}
}

// exactIntVariance computes variance/stddev for integer accumulators using exact big.Int arithmetic.
// Matching PostgreSQL's int4_accum / numeric_var_samp / numeric_var_pop path.
// isSample: true=var_samp/stddev_samp, false=var_pop/stddev_pop.
// isSqrt: true=stddev output, false=variance output.
// exactNumericVariance is numeric_stddev_internal (numeric.c) for numeric input.
// scale is the largest display scale among the inputs: sumX has that scale and
// sumX2 twice it, so N*sumX2 - sumX^2 is exact at 2*scale. The variance is that
// over N*(N-1) or N^2, divided at select_div_scale's rscale and rounded half away
// from zero; the stddev is sqrt_var of the rounded variance at the same rscale.
func exactNumericVariance(sx, sxx *big.Rat, n int64, scale int, isSample, isSqrt bool) Datum {
	if n == 0 || (isSample && n <= 1) {
		return NullDatum
	}
	bigN := new(big.Rat).SetInt64(n)
	numer := new(big.Rat).Mul(bigN, sxx)
	numer.Sub(numer, new(big.Rat).Mul(sx, sx))
	numScale := scale * 2
	numer.Mul(numer, new(big.Rat).SetInt(pow10Big(numScale)))
	num := new(big.Int).Quo(numer.Num(), numer.Denom())
	if num.Sign() <= 0 {
		// make_result(&const_zero), display scale 0.
		return Datum{Kind: KindNumeric}
	}
	den := big.NewInt(n)
	if isSample {
		den.Mul(den, big.NewInt(n-1))
	} else {
		den.Mul(den, big.NewInt(n))
	}
	rscale := pgSelectDivScale(num, numScale, den)
	// div_var(num / 10^numScale, den, rscale, round): half away from zero.
	divisor := new(big.Int).Mul(den, pow10Big(numScale))
	q := new(big.Int).Mul(num, pow10Big(rscale))
	q.Lsh(q, 1).Add(q, divisor)
	q.Quo(q, new(big.Int).Lsh(divisor, 1))
	if !isSqrt {
		return newNumeric(q, rscale)
	}
	return pgSqrtScaled(q, rscale)
}

// numericTextScale is the display scale of a numeric's text form.
func numericTextScale(s string) int {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return len(s) - i - 1
	}
	return 0
}

// int128 is a two's-complement 128-bit integer, value hi*2^64 + lo — the
// int128 of PG's Int128AggState, for int2 / int4 variance sums.
type int128 struct {
	hi int64
	lo uint64
}

func (a *int128) addInt64(v int64) {
	var c uint64
	a.lo, c = bits.Add64(a.lo, uint64(v), 0)
	a.hi += v>>63 + int64(c)
}

func (a *int128) addUint64(v uint64) {
	var c uint64
	a.lo, c = bits.Add64(a.lo, v, 0)
	a.hi += int64(c)
}

func (a int128) big() *big.Int {
	b := new(big.Int).SetInt64(a.hi)
	b.Lsh(b, 64)
	return b.Add(b, new(big.Int).SetUint64(a.lo))
}

// inputIsInt32 reports whether a variance aggregate's declared input type is
// int2 or int4, whose PG transition functions accumulate in int128.
func inputIsInt32(name string) bool {
	switch name {
	case "int2", "int4", "int", "integer", "smallint", "serial", "smallserial":
		return true
	}
	switch strings.ToLower(name) {
	case "int2", "int4", "int", "integer", "smallint", "serial", "smallserial":
		return true
	}
	return false
}

// intSums returns the exact Σx and Σx² of an integer variance state, the
// 128-bit lane folded into the big.Int one, or nils when the state saw no
// integer input. It never modifies the state: a copied state may share the
// big.Int pointers.
func (st *aggRuntime) intSums() (sx, sxx *big.Int) {
	if !st.int128On {
		return st.intSx, st.intSxx
	}
	sx, sxx = st.sx128.big(), st.sxx128.big()
	if st.intSx != nil {
		sx.Add(sx, st.intSx)
	}
	if st.intSxx != nil {
		sxx.Add(sxx, st.intSxx)
	}
	return sx, sxx
}

func exactIntVariance(sx, sxx *big.Int, n int64, isSample, isSqrt bool) Datum {
	// PG's numeric_stddev_internal (numeric.c) for integer inputs, which
	// int2/int4/int8_accum feed with sumX and sumX2 at display scale 0
	// (M0122-0012 slice 46). Everything is exact integer arithmetic, so the
	// digits are PG's: the variance is N*sumX2 - sumX^2 over N*(N-1) (or N^2),
	// divided at select_div_scale's rscale and rounded half away from zero
	// (div_var round=true, exact=true); the stddev is sqrt_var of that
	// rounded variance at the same rscale. The result is numeric, printed
	// with rscale decimals. This replaced a big.Rat quotient printed to 12
	// decimals and a 15-step big.Float Newton sqrt printed to 18 significant
	// digits — neither PG's digits (var_samp(1,2,4) printed 2.333333333333,
	// PG 2.3333333333333333) — and the Newton loop was a quarter of TPC-DS
	// Q39, which finalises ~90 000 stddev_samp groups.
	// Sample statistics are undefined for N <= 1 and population ones for
	// N == 0: NULL, checked before the numerator as PG does.
	if n == 0 || (isSample && n <= 1) {
		return NullDatum
	}
	bigN := big.NewInt(n)
	num := new(big.Int).Mul(bigN, sxx)
	num.Sub(num, new(big.Int).Mul(sx, sx))
	if num.Sign() <= 0 {
		// "Watch out for roundoff error producing a negative numerator":
		// make_result(&const_zero), display scale 0.
		return Datum{Kind: KindNumeric}
	}
	var den *big.Int
	if isSample {
		den = new(big.Int).Mul(bigN, big.NewInt(n-1))
	} else {
		den = new(big.Int).Mul(bigN, bigN)
	}
	if den.Sign() == 0 {
		return NullDatum
	}
	rscale := pgSelectDivScaleInt(num, den)
	// div_var(num, den, rscale, round): round half away from zero.
	q := new(big.Int).Mul(num, pow10Big(rscale))
	q.Lsh(q, 1).Add(q, den)
	q.Quo(q, new(big.Int).Lsh(den, 1))
	if !isSqrt {
		return newNumeric(q, rscale)
	}
	return pgSqrtScaled(q, rscale)
}

// pgSqrtScaled is sqrt_var (numeric.c) applied to q / 10^rscale at result
// scale rscale. sqrt_var computes res_ndigits NBASE (10^4) digits of the
// square root, truncated — the Karatsuba square root is an exact integer
// square root of the input extended to 2*F fractional NBASE digits — and
// rounds that to rscale with round_var. F, the number of fractional NBASE
// digits, is res_ndigits - res_weight - 1: ceil((rscale+1)/4) digits, or
// more when the result needs at least one NBASE digit below its weight.
func pgSqrtScaled(q *big.Int, rscale int) Datum {
	if q.Sign() == 0 {
		// zero_var with dscale = rscale.
		return Datum{Kind: KindNumeric, Scale: int16(min(rscale, numericMaxDisplayScale))}
	}
	weight, _ := pgNBaseWeightFirst(q, rscale)
	resWeight := weight / 2
	if weight < 0 {
		resWeight = -((-weight-1)/2 + 1)
	}
	resNdigits := resWeight + 1 + (rscale+4)/4
	if resNdigits < 1 {
		resNdigits = 1
	}
	f := resNdigits - resWeight - 1
	// floor(sqrt(q / 10^rscale * 10^(8f))) — 8f > rscale, so the scaled
	// argument is an integer.
	arg := new(big.Int).Mul(q, pow10Big(8*f-rscale))
	root := new(big.Int).Sqrt(arg)
	// round_var(root / 10^(4f), rscale): half away from zero.
	drop := pow10Big(4*f - rscale)
	root.Lsh(root, 1).Add(root, drop)
	root.Quo(root, new(big.Int).Lsh(drop, 1))
	return newNumeric(root, rscale)
}

// pgSelectDivScaleInt is select_div_scale (numeric.c) for two positive
// integers (display scale 0): enough decimals for NUMERIC_MIN_SIG_DIGITS (16)
// significant digits of the quotient, estimated from the operands' NBASE
// weights and leading NBASE digits, clamped to [0, NUMERIC_MAX_DISPLAY_SCALE].
func pgSelectDivScaleInt(num, den *big.Int) int {
	return pgSelectDivScale(num, 0, den)
}

// pgSelectDivScale is select_div_scale for num / 10^numScale over the integer den.
func pgSelectDivScale(num *big.Int, numScale int, den *big.Int) int {
	w1, f1 := pgNBaseWeightFirst(num, numScale)
	w2, f2 := pgNBaseWeightFirst(den, 0)
	qweight := w1 - w2
	if f1 <= f2 {
		qweight--
	}
	rscale := max(16-qweight*4, numScale, 0)
	return min(rscale, 1000)
}

// pgNBaseWeightFirst returns the NumericVar weight (index of the leading
// base-10^4 digit relative to the decimal point) and the leading base-10^4
// digit of the positive value d / 10^scale, as PG stores it: digit groups
// are aligned on the decimal point.
func pgNBaseWeightFirst(d *big.Int, scale int) (int, int64) {
	s4 := (scale + 3) / 4 * 4
	v := new(big.Int).Mul(d, pow10Big(s4-scale))
	if v.IsUint64() {
		u := v.Uint64()
		digits := decimalDigitsUint64(u)
		nd := (digits + 3) / 4
		return nd - 1 - s4/4, int64(u / pow10Uint64[4*(nd-1)])
	}
	nd := (decimalDigitsBig(v) + 3) / 4
	lead := new(big.Int).Quo(v, pow10Big(4*(nd-1)))
	return nd - 1 - s4/4, lead.Int64()
}

// pow10Uint64[k] is 10^k for every k whose power fits a uint64.
var pow10Uint64 = func() [20]uint64 {
	var t [20]uint64
	t[0] = 1
	for k := 1; k < len(t); k++ {
		t[k] = t[k-1] * 10
	}
	return t
}()

// decimalDigitsUint64 is the number of decimal digits of u (1 for 0).
func decimalDigitsUint64(u uint64) int {
	n := 1
	for n < len(pow10Uint64) && u >= pow10Uint64[n] {
		n++
	}
	return n
}

// decimalDigitsBig is the number of decimal digits of the positive v —
// len(v.String()) without formatting it (M0122-0012 slice 67: the string
// conversion was most of pgNBaseWeightFirst on TPC-DS Q39's stddev groups).
// The bit length gives an estimate within one digit; comparisons with exact
// powers of ten settle it.
func decimalDigitsBig(v *big.Int) int {
	n := int(float64(v.BitLen()-1)*math.Log10(2)) + 1
	for n > 1 && v.Cmp(pow10Big(n-1)) < 0 {
		n--
	}
	for v.Cmp(pow10Big(n)) >= 0 {
		n++
	}
	return n
}

// pow10BigTable[k] is 10^k, built once; pow10Big serves exponents in its
// range from it.
var pow10BigTable = func() [160]*big.Int {
	var t [160]*big.Int
	t[0] = big.NewInt(1)
	ten := big.NewInt(10)
	for k := 1; k < len(t); k++ {
		t[k] = new(big.Int).Mul(t[k-1], ten)
	}
	return t
}()

// pow10Big returns 10^k (k >= 0). The result may be shared: callers read it
// and never modify it. Exponents below 160 — every rscale-sized power the
// variance and square-root paths ask for at PG's default scales — come from
// a table instead of a big.Int.Exp per call (M0122-0012 slice 67).
func pow10Big(k int) *big.Int {
	if k >= 0 && k < len(pow10BigTable) {
		return pow10BigTable[k]
	}
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(k)), nil)
}

// formatBigRatDecimal formats a big.Rat as a decimal string with up to maxDecimals decimal
// places, stripping trailing zeros and unnecessary decimal point.
func formatBigRatDecimal(r *big.Rat, maxDecimals int) string {
	if r.Sign() == 0 {
		return "0"
	}
	neg := r.Sign() < 0
	num := new(big.Int).Abs(r.Num())
	den := new(big.Int).Set(r.Denom())

	// Integer part
	intPart := new(big.Int)
	rem := new(big.Int)
	intPart.DivMod(num, den, rem)

	var sb strings.Builder
	if neg {
		sb.WriteByte('-')
	}
	sb.WriteString(intPart.String())
	if rem.Sign() == 0 || maxDecimals == 0 {
		return sb.String()
	}

	sb.WriteByte('.')
	ten := big.NewInt(10)
	digits := make([]byte, maxDecimals)
	for i := 0; i < maxDecimals; i++ {
		rem.Mul(rem, ten)
		d := new(big.Int)
		d.DivMod(rem, den, rem) // d = digit, rem = new remainder
		digits[i] = byte('0' + d.Int64())
		if rem.Sign() == 0 {
			// Exact: trim trailing slice and write
			sb.Write(digits[:i+1])
			return sb.String()
		}
	}
	// Write all digits, trimming trailing zeros
	// Round-half-up: look at the next digit to decide whether to round up.
	rem.Mul(rem, ten)
	nextD := new(big.Int)
	nextD.Div(rem, den)
	if nextD.Int64() >= 5 {
		for i := maxDecimals - 1; i >= 0; i-- {
			digits[i]++
			if digits[i] <= '9' {
				break
			}
			digits[i] = '0'
			if i == 0 {
				// Carry into integer part
				newInt := new(big.Int).Add(intPart, big.NewInt(1))
				s := sb.String()
				// Find the '.' and rebuild
				dotPos := strings.LastIndex(s, ".")
				sb.Reset()
				if neg {
					sb.WriteByte('-')
				}
				sb.WriteString(newInt.String())
				sb.WriteByte('.')
				_ = dotPos
			}
		}
	}
	end := maxDecimals
	for end > 0 && digits[end-1] == '0' {
		end--
	}
	if end == 0 {
		s := sb.String()
		return strings.TrimRight(s, ".")
	}
	sb.Write(digits[:end])
	return sb.String()
}

func aggDatumToFloat64(d Datum) float64 {
	switch d.Kind {
	case KindInt:
		return float64(d.Int)
	case KindNumeric:
		f, _ := strconv.ParseFloat(numericText(d), 64)
		return f
	case KindString:
		f, _ := strconv.ParseFloat(d.StringValue(), 64)
		return f
	}
	return 0
}

// finishAgg finalizes one accumulated aggregate.
//
// It returns an error only for a user-defined aggregate whose state, combine or
// final function was invoked and RAISED (M0125-0025); PG aborts the statement in
// that case, so the error must reach the client rather than be turned into a
// stale state or a NULL. Built-in finalization cannot fail, which is why the
// bulk of the work lives in finishBuiltinAgg with no error channel at all.
// finishAgg and finishBuiltinAgg read the group's state and the call through
// pointers and never write them (M0122-0012 C46): aggRuntime is ~700 bytes and
// AggregateCall ~320, and copying both on every finalized group was most of the
// finalize path's work in a many-group hash aggregate (TPC-H Q18). PG's
// finalize_aggregate (nodeAgg.c) likewise works on AggStatePerAgg /
// AggStatePerGroup pointers.
func (o *aggregateOp) finishAgg(st *aggRuntime, call *optimizer.AggregateCall) (Datum, error) {
	// Handle ordered-set aggregates (WITHIN GROUP) before regular handling. M0097-0035.
	if call.WithinGroup {
		return finishWithinGroupAgg(*st, *call, o.ctx)
	}
	// Handle user-defined aggregates first.
	if call.UserAgg != nil {
		ua := call.UserAgg
		// For DISTINCT or ORDER BY user-defined aggregates: deduplicate and/or sort,
		// then call sfunc in the resulting order. M0097-0035 / M0097-0113.
		if (call.Distinct || len(call.OrderBy) > 0) && len(st.distinctUserAggRows) > 0 {
			nSortKeys := len(call.OrderBy)
			// Deduplicate by all arg values (rows[nSortKeys:]) when DISTINCT is requested.
			var deduped [][]Datum
			if call.Distinct {
				seen := map[string]struct{}{}
				for _, row := range st.distinctUserAggRows {
					argSlice := row[nSortKeys:]
					k := distinctArgsKey(o.ctx, call, argSlice)
					if _, ok := seen[k]; ok {
						continue
					}
					seen[k] = struct{}{}
					deduped = append(deduped, row)
				}
			} else {
				// No dedup: use all accumulated rows in order (ORDER BY only).
				deduped = st.distinctUserAggRows
			}
			// Sort by ORDER BY sort keys when present. When no ORDER BY is given,
			// sort by the argument values (PostgreSQL's default for DISTINCT
			// aggregates — ensures deterministic, reproducible order). M0097-0035.
			sort.SliceStable(deduped, func(i, j int) bool {
				if nSortKeys > 0 {
					// User-specified ORDER BY columns come first.
					for ki := 0; ki < nSortKeys; ki++ {
						ai, bi := deduped[i][ki], deduped[j][ki]
						aNull, bNull := ai.IsNull(), bi.IsNull()
						if aNull && bNull {
							continue
						}
						nullsFirst := call.OrderBy[ki].NullsFirst
						if aNull {
							return nullsFirst
						}
						if bNull {
							return !nullsFirst
						}
						cmp, err := compareValues(o.ctx, ai, bi, 0, call.OrderBy[ki].Expr)
						if err != nil || cmp == 0 {
							continue
						}
						if call.OrderBy[ki].Desc {
							return cmp > 0
						}
						return cmp < 0
					}
					return false
				}
				// No ORDER BY: sort by arg values for deterministic DISTINCT order.
				argI := deduped[i][nSortKeys:]
				argJ := deduped[j][nSortKeys:]
				for k := 0; k < len(argI) && k < len(argJ); k++ {
					ai, bj := argI[k], argJ[k]
					aNull, bNull := ai.IsNull(), bj.IsNull()
					if aNull && bNull {
						continue
					}
					if aNull {
						return false // NULLs last
					}
					if bNull {
						return true
					}
					cmp, err := compareDatum(ai, bj, 0)
					if err != nil || cmp == 0 {
						continue
					}
					return cmp < 0
				}
				return false
			})
			// Initialize state and call sfunc for each deduped+sorted row.
			state := userAggInitState(ua)
			for _, row := range deduped {
				argSlice := row[nSortKeys:]
				sfuncArgs := make([]Datum, 0, 1+len(argSlice))
				sfuncArgs = append(sfuncArgs, state)
				sfuncArgs = append(sfuncArgs, argSlice...)
				newState, serr := executeAggFunc(ua, aggTransition, sfuncArgs, o.ctx)
				if sfuncRaised(serr) {
					return NullDatum, serr
				}
				if serr == nil {
					state = newState
				}
			}
			if ua.FinalFunc == "" {
				return state, nil
			}
			result, ferr := executeAggFunc(ua, aggFinal, []Datum{state}, o.ctx)
			if sfuncRaised(ferr) {
				return NullDatum, ferr
			}
			if ferr != nil {
				return NullDatum, nil
			}
			return result, nil
		}
		if !st.hasValue {
			return NullDatum, nil
		}
		state := st.userState
		// No combine call here. PG runs the COMBINEFUNC only in the combine
		// phase of a split (Finalize) aggregate — combineUserAggState — never
		// in a serial plan. The former serial combinefunc(NULL, state) call
		// (M0097-0122) imitated the parallel balk() result and turned every
		// serial user aggregate with a strict COMBINEFUNC wrong (int8pl → 0
		// for a 495000 sum).
		if ua.FinalFunc == "" {
			return state, nil
		}
		// Call the final function.
		result, ferr := executeAggFunc(ua, aggFinal, []Datum{state}, o.ctx)
		if sfuncRaised(ferr) {
			return NullDatum, ferr
		}
		if ferr != nil {
			return NullDatum, nil
		}
		return result, nil
	}
	if j, ok := optimizer.JSONAggregate(strings.ToLower(call.Name)); ok {
		if !st.hasValue {
			return NullDatum, nil
		}
		return st.json.finish(o.ctx, j.JSONB, j.Object, call), nil
	}
	if strings.EqualFold(call.Name, "xmlagg") {
		return Datum{}, &ExecError{Code: "0A000", Pos: call.Pos(), Message: "xmlagg is not supported"}
	}
	return o.finishBuiltinAgg(st, call), nil
}

// foldIntLaneIntoNumeric merges the int-lane running sum into the numeric lane
// so a group that used BOTH lanes reports their total.
//
// aggRuntime carries two accumulators for sum/avg — `sum` for KindInt inputs
// and `numericSum` for KindNumeric ones — and the finalizers below return the
// numeric lane whenever it is live, which silently discarded whatever the int
// lane held. A group mixes the lanes whenever its argument's Kind varies per
// row (`sum(CASE WHEN a = 1 THEN 1 ELSE 1.5 END)` returned 4.5 where PG 18.3
// returns 5.5), and the parallel combine can mix them across workers too
// (parallel_agg_combine.go:combineNumericSum, review/260831-2 ES-1).
//
// An overflow in the fold leaves the state untouched: finishBuiltinAgg has no
// error channel, and reporting the numeric lane alone is the pre-existing
// behaviour for that (unreachable in practice) case.
//
// It returns the folded (numericSum, sum) pair and leaves st itself untouched,
// so the finalizers read the state through a pointer without copying it.
func foldIntLaneIntoNumeric(st *aggRuntime) (numericSum Datum, sum int64) {
	if st.numericSum.Kind != KindNumeric || st.sum == 0 {
		return st.numericSum, st.sum
	}
	total, err := numericAdd(st.numericSum, numericFromInt(st.sum))
	if err != nil {
		return st.numericSum, st.sum
	}
	return total, 0
}

// finishBuiltinAgg finalizes a built-in aggregate. Split out of finishAgg by
// M0125-0025 so that adding the error channel the user-defined path needs did
// not have to touch this body's ~100 returns, none of which can fail.
func (o *aggregateOp) finishBuiltinAgg(st *aggRuntime, call *optimizer.AggregateCall) Datum {
	switch strings.ToLower(call.Name) {
	case "count":
		return Datum{Kind: KindInt, Int: st.count}
	case "sum":
		if !st.hasValue {
			return NullDatum
		}
		if d, ok := finishIntervalSumAvg(st, false); ok {
			return d
		}
		// IEEE 754 special values from float4/float8 columns take precedence.
		// M0097-0053.
		switch st.floatSpecial {
		case floatSpecialNaN:
			return NewStringDatum("NaN")
		case floatSpecialPosInf:
			return NewStringDatum("Infinity")
		case floatSpecialNegInf:
			return NewStringDatum("-Infinity")
		}
		numericSum, _ := foldIntLaneIntoNumeric(st)
		if numericSum.Kind == KindNumeric {
			// For float4 input, PostgreSQL uses float4 as the transition type
			// (float4pl accumulation with intermediate float32 rounding). Simulate
			// this by casting the final sum through float32 and formatting with
			// float4 precision (6 significant digits). M0097-0115.
			if isFloat4TypeName(call.InputType.Name) {
				fsum := aggDatumToFloat64(numericSum)
				return floatTextDatum(strconv.FormatFloat(float64(float32(fsum)), 'g', 6, 32))
			}
			// For float8 input, format with 15 significant digits (PostgreSQL's
			// float8out format) to avoid spurious trailing-digit differences. M0097-0035.
			switch strings.ToLower(call.InputType.Name) {
			case "float8", "double precision", "double", "float":
				fsum := aggDatumToFloat64(numericSum)
				return floatAggDatum(fsum)
			}
			return numericSum
		}
		return Datum{Kind: KindInt, Int: st.sum}
	case "avg":
		if st.count == 0 {
			return NullDatum
		}
		if d, ok := finishIntervalSumAvg(st, true); ok {
			return d
		}
		// IEEE 754 special values from float4/float8 columns. M0097-0053.
		switch st.floatSpecial {
		case floatSpecialNaN:
			return NewStringDatum("NaN")
		case floatSpecialPosInf:
			return NewStringDatum("Infinity")
		case floatSpecialNegInf:
			return NewStringDatum("-Infinity")
		}
		numericSum, sum := foldIntLaneIntoNumeric(st)
		// avg(float4/float8) returns float8 — use float64 division and format
		// with %.15g to match PostgreSQL's float8out. M0097-0020.
		if strings.EqualFold(call.Type.Name, "float8") || strings.EqualFold(call.Type.Name, "float4") {
			var fsum float64
			if numericSum.Kind == KindNumeric {
				fsum = aggDatumToFloat64(numericSum)
			} else {
				fsum = float64(sum)
			}
			return floatAggDatum(fsum/float64(st.count))
		}
		if numericSum.Kind == KindNumeric {
			d, err := numericDiv(numericSum, numericFromInt(st.count), call.Pos())
			if err != nil {
				return NullDatum
			}
			return d
		}
		// avg(integer types) must return numeric, not integer (PostgreSQL
		// behaviour: avg(int2/int4/int8) → numeric). M0097-0053.
		numSum := numericFromInt(sum)
		d, err := numericDiv(numSum, numericFromInt(st.count), call.Pos())
		if err != nil {
			return NullDatum
		}
		return d
	case "min", "max":
		if !st.hasValue {
			return NullDatum
		}
		return st.value
	case "bool_and", "every", "bool_or":
		if !st.hasValue {
			return NullDatum
		}
		return NewBoolDatum(st.boolResult)
	case "bit_and", "bit_or", "bit_xor":
		if !st.hasValue {
			return NullDatum
		}
		// BIT(n) type: format as zero-padded binary string.
		if strings.HasPrefix(st.strResult, "b") {
			if width, err := strconv.Atoi(st.strResult[1:]); err == nil && width > 0 {
				return NewStringDatum(fmt.Sprintf("%0*b", width, uint64(st.intResult)))
			}
		}
		return Datum{Kind: KindInt, Int: st.intResult}
	case "string_agg":
		if !st.hasValue {
			return NullDatum
		}
		out := string(st.strAccum)
		// The aggregate's own ORDER BY deferred concatenation to here
		// (M0125-0019). Each piece carries the delimiter it was collected
		// with, and PG emits the delimiter of the RIGHT-hand piece between
		// two neighbours — so both travel through the permutation together
		// and the first piece's delimiter is dropped.
		if len(st.strElems) > 0 {
			idx := aggOrderBySortedIdx(o.ctx, st.strElemKeys, aggInputSort(call))
			var b strings.Builder
			for i, orig := range idx {
				if i > 0 && orig < len(st.strDelims) {
					b.WriteString(st.strDelims[orig])
				}
				b.WriteString(st.strElems[orig])
			}
			out = b.String()
		}
		if st.boolResult { // string_agg(bytea, bytea)
			return NewBytesDatum([]byte(out))
		}
		return NewStringDatum(out)
	case "array_agg":
		if !st.hasValue {
			return NullDatum
		}
		if st.arrayOfArrays {
			// array_agg_array_finalfn: the inputs, in ORDER BY order when
			// given, become the new outermost dimension.
			elems := st.arrayElems
			if len(st.arrayElemKeys) == len(elems) && len(st.arrayElemKeys) > 0 {
				idx := aggOrderBySortedIdx(o.ctx, st.arrayElemKeys, aggInputSort(call))
				sorted := make([]string, len(elems))
				for i, origIdx := range idx {
					sorted[i] = elems[origIdx]
				}
				elems = sorted
			}
			return NewStringDatum("{" + strings.Join(elems, ",") + "}")
		}
		// Sort elements by ORDER BY keys if present.
		if len(st.arrayElemKeys) == len(st.arrayElems) && len(st.arrayElemKeys) > 0 {
			idx := aggOrderBySortedIdx(o.ctx, st.arrayElemKeys, aggInputSort(call))
			sortedElems := make([]string, len(st.arrayElems))
			sortedNulls := make([]bool, len(st.arrayElems))
			for i, origIdx := range idx {
				sortedElems[i] = st.arrayElems[origIdx]
				if origIdx < len(st.arrayElemNull) {
					sortedNulls[i] = st.arrayElemNull[origIdx]
				}
			}
			return NewStringDatum(formatTextArrayWithNulls(sortedElems, sortedNulls))
		}
		return NewStringDatum(formatTextArrayWithNulls(st.arrayElems, st.arrayElemNull))
	case "any_value":
		if !st.hasValue {
			return NullDatum
		}
		return st.value
	}
	// Variance/stddev aggregates. M0097-0007.
	switch strings.ToLower(call.Name) {
	case "var_pop":
		if st.count == 0 {
			return NullDatum
		}
		if st.intExact {
			return st.intVariance(false, false)
		}
		if st.numericExact && !math.IsNaN(st.floatM2) { // NaN: an infinity or NaN was seen
			return exactNumericVariance(st.numericSx, st.numericSxx, st.count, st.numericScale, false, false)
		}
		varPop := st.floatM2 / float64(st.count)
		return floatAggDatum(varPop)
	case "variance", "var_samp":
		// In PostgreSQL, variance() = var_samp() (sample variance, divides by n-1).
		if st.count < 2 {
			return NullDatum
		}
		if st.intExact {
			return st.intVariance(true, false)
		}
		if st.numericExact && !math.IsNaN(st.floatM2) { // NaN: an infinity or NaN was seen
			return exactNumericVariance(st.numericSx, st.numericSxx, st.count, st.numericScale, true, false)
		}
		varSamp := st.floatM2 / float64(st.count-1)
		return floatAggDatum(varSamp)
	case "stddev_pop":
		if st.count == 0 {
			return NullDatum
		}
		if st.intExact {
			return st.intVariance(false, true)
		}
		if st.numericExact && !math.IsNaN(st.floatM2) { // NaN: an infinity or NaN was seen
			return exactNumericVariance(st.numericSx, st.numericSxx, st.count, st.numericScale, false, true)
		}
		varPop := st.floatM2 / float64(st.count)
		if varPop < 0 {
			varPop = 0
		}
		return floatAggDatum(math.Sqrt(varPop))
	case "stddev_samp", "stddev":
		if st.count < 2 {
			return NullDatum
		}
		if st.intExact {
			return st.intVariance(true, true)
		}
		if st.numericExact && !math.IsNaN(st.floatM2) { // NaN: an infinity or NaN was seen
			return exactNumericVariance(st.numericSx, st.numericSxx, st.count, st.numericScale, true, true)
		}
		varSamp := st.floatM2 / float64(st.count-1)
		if varSamp < 0 {
			varSamp = 0
		}
		return floatAggDatum(math.Sqrt(varSamp))
	}

	// Regression aggregates. M0097-0020.
	switch strings.ToLower(call.Name) {
	case "regr_count":
		return NewIntDatum(st.regrN)
	case "regr_avgx":
		if st.regrN < 1 {
			return NullDatum
		}
		return floatAggDatum(st.regrSumX/float64(st.regrN))
	case "regr_avgy":
		if st.regrN < 1 {
			return NullDatum
		}
		return floatAggDatum(st.regrSumY/float64(st.regrN))
	case "regr_sxx":
		if st.regrN < 1 {
			return NullDatum
		}
		sxx := st.regrSumXX - st.regrSumX*st.regrSumX/float64(st.regrN)
		return floatAggDatum(sxx)
	case "regr_syy":
		if st.regrN < 1 {
			return NullDatum
		}
		syy := st.regrSumYY - st.regrSumY*st.regrSumY/float64(st.regrN)
		return floatAggDatum(syy)
	case "regr_sxy":
		if st.regrN < 1 {
			return NullDatum
		}
		sxy := st.regrSumXY - st.regrSumX*st.regrSumY/float64(st.regrN)
		return floatAggDatum(sxy)
	case "covar_pop":
		if st.regrN < 1 {
			return NullDatum
		}
		sxy := st.regrSumXY - st.regrSumX*st.regrSumY/float64(st.regrN)
		return floatAggDatum(sxy/float64(st.regrN))
	case "covar_samp":
		if st.regrN < 2 {
			return NullDatum
		}
		sxy := st.regrSumXY - st.regrSumX*st.regrSumY/float64(st.regrN)
		return floatAggDatum(sxy/float64(st.regrN-1))
	case "regr_r2":
		if st.regrN < 1 {
			return NullDatum
		}
		sxx := st.regrSumXX - st.regrSumX*st.regrSumX/float64(st.regrN)
		syy := st.regrSumYY - st.regrSumY*st.regrSumY/float64(st.regrN)
		sxy := st.regrSumXY - st.regrSumX*st.regrSumY/float64(st.regrN)
		if sxx == 0 {
			return NullDatum
		}
		r2 := (sxy * sxy) / (sxx * syy)
		return floatAggDatum(r2)
	case "regr_slope":
		if st.regrN < 1 {
			return NullDatum
		}
		sxx := st.regrSumXX - st.regrSumX*st.regrSumX/float64(st.regrN)
		sxy := st.regrSumXY - st.regrSumX*st.regrSumY/float64(st.regrN)
		if sxx == 0 {
			return NullDatum
		}
		return floatAggDatum(sxy/sxx)
	case "regr_intercept":
		if st.regrN < 1 {
			return NullDatum
		}
		sxx := st.regrSumXX - st.regrSumX*st.regrSumX/float64(st.regrN)
		sxy := st.regrSumXY - st.regrSumX*st.regrSumY/float64(st.regrN)
		if sxx == 0 {
			return NullDatum
		}
		slope := sxy / sxx
		intercept := (st.regrSumY - slope*st.regrSumX) / float64(st.regrN)
		return floatAggDatum(intercept)
	case "corr":
		if st.regrN < 1 {
			return NullDatum
		}
		sxx := st.regrSumXX - st.regrSumX*st.regrSumX/float64(st.regrN)
		syy := st.regrSumYY - st.regrSumY*st.regrSumY/float64(st.regrN)
		sxy := st.regrSumXY - st.regrSumX*st.regrSumY/float64(st.regrN)
		if sxx <= 0 || syy <= 0 {
			return NullDatum
		}
		return floatAggDatum(sxy/math.Sqrt(sxx*syy))
	}
	return NullDatum
}

func (o *aggregateOp) Next() (TupleSlot, error) {
	if o.sorted {
		return o.nextSorted()
	}
	if o.idx >= len(o.rows) {
		return nil, EOF
	}
	row := o.rows[o.idx]
	o.idx++
	// review/260831 EO2-24: reuse the operator's slot (see joinOp.nextMerge).
	o.slot.schema = o.schema
	o.slot.row = row
	return &o.slot, nil
}

func (o *aggregateOp) Close() error {
	o.rows = nil
	o.sorted, o.sCur, o.sCurEnds, o.sEOF = false, nil, nil, false
	o.ctx = nil
	o.idx = 0
	return o.child.Close()
}

func (o *aggregateOp) Schema() optimizer.Schema { return o.schema }

func drainRows(op Operator) ([]Row, error) {
	return drainRowsCtx(op, nil)
}

// drainRowsCtx drains all rows from op, checking ctx.Err() every 1000
// rows so a CancelRequest can interrupt long hash-join build phases.
//
// M0073-0004 retention boundary: when slots carry arena-backed Datums
// (KindStringArena / KindBytesArena), the cloneRowOwned helper deep-
// copies the arena bytes into owned []byte. Without this, the build-
// side hash tables would alias the source operator's per-page arena
// pages — invalidated on the next arena.Reset() (typically per-page
// in seqScan, per-Rescan in indexScan).
//
// Always copies the row slice and materializes arena-backed Datums before
// appending.  Producers (SeqScan, CTEScan, etc.) may reuse the same slot
// and row buffer across Next() calls, so the row slice must be independently
// owned.  MaterializeArena detaches arena-backed Datums onto fresh Buf
// allocations; the slice copy ensures non-arena Datums are safely owned too.
// (M0097-0058 CTE-left cross join fix.)
func drainRowsCtx(op Operator, ctx *Context) ([]Row, error) {
	rows := make([]Row, 0)
	n := 0
	for {
		if ctx != nil && ctx.Ctx != nil && n%1000 == 0 {
			if err := ctx.Ctx.Err(); err != nil {
				return nil, statementCanceled(err)
			}
		}
		slot, err := op.Next()
		if err == EOF {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		row := slotRow(slot)
		// Always make an independent copy: cloneRowOwned clones the
		// slice AND materializes any arena-backed Datums so each entry
		// stays valid regardless of the producer's slot reuse or arena
		// reset. A single cloneRowOwned covers both: the slice copy
		// owns non-arena Datums, and MaterializeArena detaches
		// arena-backed ones (no-op per Datum otherwise), so no
		// separate make+copy is needed. (M0097-0058 CTE-left cross
		// join fix; EX2-02a fold of the arena-path double copy.)
		dup := cloneRowOwned(row)
		rows = append(rows, dup)
		n++
	}
}

func drainRowsCtxCTID(op Operator, ctx *Context, scanLeaf currentTIDProvider) ([]Row, []joinRowCTID, error) {
	rows := make([]Row, 0)
	var ctids []joinRowCTID
	if scanLeaf != nil {
		ctids = make([]joinRowCTID, 0)
	}
	n := 0
	for {
		if ctx != nil && ctx.Ctx != nil && n%1000 == 0 {
			if err := ctx.Ctx.Err(); err != nil {
				return nil, nil, statementCanceled(err)
			}
		}
		slot, err := op.Next()
		if err == EOF {
			return rows, ctids, nil
		}
		if err != nil {
			return nil, nil, err
		}
		row := slotRow(slot)
		// Always make an independent copy (see drainRowsCtx above:
		// single cloneRowOwned; EX2-02a fold). The TID sidecar below
		// comes from scanLeaf.currentTID() (scan-operator cursor
		// state), not from the row buffer, so it is unaffected by
		// the row-copy fold.
		dup := cloneRowOwned(row)
		rows = append(rows, dup)
		if scanLeaf != nil {
			rel, ptr, ok := scanLeaf.currentTID()
			ctids = append(ctids, joinRowCTID{rel: rel, ptr: ptr, hasCTID: ok})
		}
		n++
	}
}

// drainRowsCtxCTID drains op like drainRowsCtx and additionally captures the

func concatRows(a, b Row) Row {
	out := make(Row, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return out
}

// nullRow is the padding an outer join emits for its missing side. Its NULLs
// carry the null-extension mark (nullExtendedDatum, P0-E28).
func nullRow(n int) Row {
	out := make(Row, n)
	for i := range out {
		out[i] = nullExtendedDatum
	}
	return out
}

// datumToInt64Key converts d to an int64 hash key without any allocation.
// Returns (key, true) when d is KindInt or a KindNumeric that normalises
// to an integer (scale == 0 after stripping trailing zeros). Returns
// (0, false) for NULL, bool, string, time, interval, and fractional
// numerics. Used by the MHJ int64 fast path (M0043-0003).
//
// The int64 canonical form matches canonicalNumericKey: KindInt(v) and
// KindNumeric{mantissa=v*10^n, scale=n} both produce the same int64
// after normalisation, preserving cross-kind hash equality.
func datumToInt64Key(d Datum) (int64, bool) {
	switch d.Kind {
	case KindInt:
		return d.Int, true
	case KindNumeric:
		if isBigNumeric(d) {
			// The big lane holds any mantissa past int64, which includes an
			// integral value written with a long scale: 1.0000000000000000000000
			// is mantissa 10^22, scale 22. Such a value must map to its int64,
			// because an int64-lane probe treats "not representable" as "equals
			// no build key" (nextLazy) — a numeric join key now starts in the
			// int lane (HashKeysTakeInt64Lane).
			return bigNumericInt64Key(numericMant(d), int(d.Scale))
		}
		m, s := d.NumericMantissaValue(), int(d.Scale)
		for s > 0 && m%10 == 0 {
			m /= 10
			s--
		}
		if s == 0 {
			return m, true
		}
		return 0, false // fractional numeric
	}
	return 0, false
}

// bigNumericInt64Key is datumToInt64Key for a big-lane mantissa: the value
// m·10^-scale as an int64 when it is integral and in range.
func bigNumericInt64Key(m *big.Int, scale int) (int64, bool) {
	if scale > 0 {
		ten := big.NewInt(10)
		q, r := new(big.Int), new(big.Int)
		for scale > 0 {
			q.QuoRem(m, ten, r)
			if r.Sign() != 0 {
				return 0, false // fractional
			}
			m, q = q, m
			scale--
		}
	}
	if scale != 0 || !m.IsInt64() {
		return 0, false
	}
	return m.Int64(), true
}

// identicalDatum tells two equal values apart that print differently, such as 1.0
// and 1.00: min and max keep the last of them (numeric_larger).
func identicalDatum(a, b Datum) bool {
	switch a.Kind {
	case KindNumeric:
		return a.Scale == b.Scale
	case KindInterval:
		return a.Int == b.Int && a.Hi == b.Hi
	case KindString:
		return b.Kind == KindString && a.StringValue() == b.StringValue()
	}
	return true
}

// distinctArgsKey is the key of the arguments of an aggregate with DISTINCT.
func distinctArgsKey(ctx *Context, call *optimizer.AggregateCall, args []Datum) string {
	exprs := append([]optimizer.Expr{call.Arg, call.Arg2}, call.ExtraArgs...)
	if call.Arg2 == nil {
		exprs = append(exprs[:1], call.ExtraArgs...)
	}
	var b []byte
	for i, d := range args {
		if e := exprAt(exprs, i); e != nil {
			d = exprKeyForm(e, nil).of(ctx, d)
		}
		b = append(appendDatumKey(b, d), 0)
	}
	return string(b)
}

func datumKey(d Datum) string {
	switch d.Kind {
	case KindNull:
		return "n"
	case KindBool:
		if d.BoolValue() {
			return "b:t"
		}
		return "b:f"
	case KindInt:
		// Cross-kind hash compatibility: integers and numerics
		// must hash equal when they represent the same value, so
		// `aid = $1` matches whether $1 lands as KindInt or as a
		// scale-0 KindNumeric. Normalise both to the same shape.
		return canonicalNumericKey(d.Int, 0)
	case KindNumeric:
		// R3-3: the big-mantissa lane must not go through
		// NumericMantissaValue(). For a flagBigNumeric datum that
		// accessor returns d.Int, which in this lane holds the mctx
		// (offset<<32 | len) encoding rather than the value — so two
		// equal big numerics stored at different offsets produced
		// DIFFERENT keys and a hash join silently dropped the pair
		// (measured: a 3-row equi-join on numerics past int64
		// returned 1 row). numericMant reads the correct mantissa
		// from either lane.
		if d.Flags&flagBigNumeric != 0 {
			return canonicalBigNumericKey(numericMant(d), int(d.Scale))
		}
		return canonicalNumericKey(d.NumericMantissaValue(), int(d.Scale))
	case KindString:
		return "s:" + d.StringValue()
	case KindEnum: // as the label, which a row that no scan read has
		return "s:" + string(d.Buf)
	case KindBytes:
		b := d.BytesValue() // it can have the byte that separates keys
		return "x:" + strconv.Itoa(len(b)) + ":" + string(b)
	case KindTime:
		var buf [20]byte
		b := append(buf[:0], 't', ':')
		b = strconv.AppendInt(b, d.Int, 10)
		return string(b)
	case KindInterval:
		// interval_cmp_value: a month has 30 days and a day 24 hours.
		const day = 24 * 3600 * 1000000
		days := int64(d.IntervalMonthsValue())*30 + int64(d.IntervalDaysValue())
		rest := d.IntervalMicrosValue() % day
		days += d.IntervalMicrosValue() / day
		if rest < 0 {
			rest, days = rest+day, days-1
		}
		var buf [48]byte
		b := append(buf[:0], 'v', ':')
		b = strconv.AppendInt(b, days, 10)
		b = append(b, ':')
		b = strconv.AppendInt(b, rest, 10)
		return string(b)
	}
	return "k:" + strconv.Itoa(int(d.Kind)) + ":" + d.Format()
}

// canonicalNumericKey produces a string identifier that's identical
// for two numerics that compare equal. `1` (m=1,s=0), `1.0`
// (m=10,s=1), and `1.00` (m=100,s=2) all canonicalise to the same
// key. Trailing zero pairs (one digit + one scale step) are stripped
// until either the scale reaches 0 or the trailing digit is non-zero.
// Negative-scale results are flagged as `e<N>` so `100` (m=100,s=0)
// and `100` (m=1,s=-2) — should the latter ever arise — both map
// to the same canonical form. v0 never produces negative scales,
// but the helper is kept robust.
func canonicalNumericKey(mantissa int64, scale int) string {
	var buf [32]byte
	return string(appendCanonicalNumericKey(buf[:0], mantissa, scale))
}

// appendCanonicalNumericKey is canonicalNumericKey's allocation-free half.
//
// M0127-P3.2 split it out so the batch hash can hash the canonical key BYTES
// of an int64 key without materialising the string (join_batch.go,
// joinBatchHash). The split is what keeps the two consistent: routing a row to
// a batch by one canonical form while filing it in the map under another would
// send equal keys to different batches, which is a silently-lost match — and
// the string map is reachable from the int lane at any time via demoteIntHash.
func appendCanonicalNumericKey(b []byte, mantissa int64, scale int) []byte {
	// Special case: 0 at any scale collapses to a single value.
	if mantissa == 0 {
		return append(b, 'm', ':', '0', ':', '0')
	}
	for scale > 0 && mantissa%10 == 0 {
		mantissa /= 10
		scale--
	}
	// Use strconv.AppendInt instead of fmt.Sprintf to avoid format-string
	// parsing overhead on the string-key hot path.
	b = append(b, 'm', ':')
	b = strconv.AppendInt(b, mantissa, 10)
	b = append(b, ':')
	b = strconv.AppendInt(b, int64(scale), 10)
	return b
}

// canonicalBigNumericKey is canonicalNumericKey's big.Int lane. It
// applies the identical normalisation (strip trailing zero digit/scale
// pairs) so the two lanes AGREE: a value that fits int64 after
// stripping is handed back to canonicalNumericKey, which means
// `1.0000...` in the big lane and `1` in the fast lane produce one key.
// That convergence is what lets hashFamNumeric cover both lanes without
// splitting the family, and it mirrors numericCmp's aligned-mantissa
// equality — the relation compareEq actually uses.
//
// The big.Int allocations here are acceptable because this lane is cold:
// the int64 fast path above handles every normal-magnitude numeric.
func canonicalBigNumericKey(m *big.Int, scale int) string {
	if m.Sign() == 0 {
		return "m:0:0"
	}
	ten := big.NewInt(10)
	q, r := new(big.Int), new(big.Int)
	for scale > 0 {
		q.QuoRem(m, ten, r)
		if r.Sign() != 0 {
			break
		}
		m.Set(q)
		scale--
	}
	if m.IsInt64() {
		return canonicalNumericKey(m.Int64(), scale)
	}
	var b []byte
	b = append(b, 'm', ':')
	b = append(b, m.String()...)
	b = append(b, ':')
	b = strconv.AppendInt(b, int64(scale), 10)
	return string(b)
}

// userAggInitState returns the initial state Datum for a user-defined aggregate.
// An empty InitCond gives NullDatum; a numeric string like "0" gives NewIntDatum(0);
// an array literal like "{0,0}" or "{}" gives NewStringDatum(initcond).
func userAggInitState(ua *catalog.UserAggregate) Datum {
	ic := ua.InitCond
	if ic == "" {
		return NullDatum
	}
	// Try to parse as an integer.
	if n, err := strconv.ParseInt(ic, 10, 64); err == nil {
		return NewIntDatum(n)
	}
	// Otherwise treat as string (covers arrays, empty array, text, etc.).
	return NewStringDatum(ic)
}

// errSFuncNotFound is executeAggFunc's "there was no routine to call"
// outcome. It must stay distinguishable from "a routine ran and raised",
// because the aggregate paths propagate the two in OPPOSITE directions
// (M0125-0025): a raise aborts the statement, a missing routine keeps the
// historical fall-through that lets an aggregate with no FINALFUNC, or one
// whose state/final function goopg models inline, finish normally.
//
// It Unwraps to its *ExecError so errors.As still reaches the 42883, but it is
// never propagated to a client by design — every call site swallows it — so a
// bare `err.(*ExecError)` assertion elsewhere cannot see it.
type errSFuncNotFound struct{ inner *ExecError }

func (e *errSFuncNotFound) Error() string { return e.inner.Error() }
func (e *errSFuncNotFound) Unwrap() error { return e.inner }

// sfuncRaised reports whether err came from a user-defined state, final or
// combine function that WAS found, invoked, and failed — the only
// executeAggFunc failure that may reach the client.
//
// PG has no equivalent choice to make: advance_transition_function invokes the
// transition function through FunctionCallInvoke
// (postgres/src/backend/executor/nodeAgg.c), so an ereport(ERROR) inside it
// aborts the statement with the function's own SQLSTATE. goopg needs the
// distinction only because executeAggFunc doubles as the lookup for the
// built-in state functions it models inline above.
func sfuncRaised(err error) bool {
	if err == nil {
		return false
	}
	var nf *errSFuncNotFound
	return !errors.As(err, &nf)
}

// aggFuncKind is one of the functions of an aggregate.
type aggFuncKind byte

const (
	aggTransition aggFuncKind = iota
	aggFinal
	aggCombine
)

func (k aggFuncKind) of(ua *catalog.UserAggregate) string {
	switch k {
	case aggFinal:
		return ua.FinalFunc
	case aggCombine:
		return ua.CombineFunc
	}
	return ua.SFunc
}

type aggRoutineKey struct {
	agg  *catalog.UserAggregate
	kind aggFuncKind
}

// aggRoutine is the user's function that CREATE AGGREGATE meant
// (lookup_agg_function), or nil.
func aggRoutine(ua *catalog.UserAggregate, kind aggFuncKind, nargs int, ctx *Context) *catalog.Routine {
	key := aggRoutineKey{ua, kind}
	if r, ok := ctx.aggRoutines[key]; ok {
		return r
	}
	types := []string{ua.SType}
	switch kind {
	case aggTransition:
		types = append(types, ua.ArgTypes...)
	case aggCombine:
		types = append(types, ua.SType)
	}
	name := parser.ObjectName{Name: kind.of(ua)}
	if schema, f, ok := strings.Cut(name.Name, "."); ok {
		name = parser.ObjectName{Schema: schema, Name: f}
	}
	var found *catalog.Routine
	c := parsefunc.NewCatalog(ctxPlanCatalogBase(ctx))
	if len(types) == nargs {
		args := make([]parsefunc.Arg, nargs)
		for i, t := range types {
			args[i].Type = c.TypeOID(catalog.Type{Name: t})
		}
		if fn, err := c.ResolveFunction(parsefunc.FuncName{Schema: name.Schema, Name: name.Name}, args); err == nil && fn.ProcInfo != nil {
			found = c.Routine(fn.OID)
		}
	}
	if rs := routineRegistry(ctx); found == nil && rs != nil {
		for _, r := range rs.LookupByName(name) {
			if len(r.ArgTypes) == nargs {
				found = r
				break
			}
		}
	}
	if ctx.aggRoutines == nil {
		ctx.aggRoutines = map[aggRoutineKey]*catalog.Routine{}
	}
	ctx.aggRoutines[key] = found
	return found
}

// executeAggFunc invokes the state-transition, final or combine function of a
// user-defined aggregate.  Built-in SQL/PG functions are handled inline;
// user-defined SQL functions are executed via executeStoredRoutine.
//
// A non-nil error means one of two different things; use sfuncRaised to tell
// them apart before deciding whether to propagate.
func executeAggFunc(ua *catalog.UserAggregate, kind aggFuncKind, args []Datum, ctx *Context) (Datum, error) {
	funcName := kind.of(ua)
	switch strings.ToLower(funcName) {
	case "int8inc":
		// int8inc(int8) → int8+1: counts every row
		if len(args) >= 1 {
			n, _ := datumInt64(args[0])
			return NewIntDatum(n + 1), nil
		}
	case "int8inc_any":
		// int8inc_any(int8, any) → int8+1: counts rows ignoring second arg
		if len(args) >= 1 {
			n, _ := datumInt64(args[0])
			return NewIntDatum(n + 1), nil
		}
	case "int4pl", "int8pl":
		// int4pl/int8pl(int,int) → sum
		if len(args) == 2 {
			a, _ := datumInt64(args[0])
			b, _ := datumInt64(args[1])
			return NewIntDatum(a + b), nil
		}
	case "int2pl":
		if len(args) == 2 {
			a, _ := datumInt64(args[0])
			b, _ := datumInt64(args[1])
			return NewIntDatum(a + b), nil
		}
	case "int2_sum", "int4_sum":
		// int2_sum/int4_sum(int8, int2/int4) → int8 (numeric.c): NOT strict —
		// a NULL state takes the first non-NULL input; a NULL input keeps the
		// state. Missing from this table, a CREATE AGGREGATE … SFUNC =
		// int4_sum fell through as "not found" and returned INITCOND for every
		// input (0 for a 495000 sum; M0148-0001i).
		if len(args) == 2 {
			if args[0].IsNull() {
				if args[1].IsNull() {
					return NullDatum, nil
				}
				b, _ := datumInt64(args[1])
				return NewIntDatum(b), nil
			}
			if args[1].IsNull() {
				return args[0], nil
			}
			a, _ := datumInt64(args[0])
			b, _ := datumInt64(args[1])
			return NewIntDatum(a + b), nil
		}
	case "int4_avg_accum":
		// int4_avg_accum(int8[], int4) → int8[] as {count, sum}
		if len(args) == 2 {
			state := parseTextArray(args[0].StringValue())
			cnt, sum := int64(0), int64(0)
			if len(state) == 2 {
				cnt, _ = strconv.ParseInt(state[0], 10, 64)
				sum, _ = strconv.ParseInt(state[1], 10, 64)
			}
			val, _ := datumInt64(args[1])
			return NewStringDatum(fmt.Sprintf("{%d,%d}", cnt+1, sum+val)), nil
		}
	case "int8_avg":
		// int8_avg(int8[]) → numeric: sum/count
		if len(args) == 1 {
			state := parseTextArray(args[0].StringValue())
			if len(state) == 2 {
				cnt, _ := strconv.ParseInt(state[0], 10, 64)
				sum, _ := strconv.ParseInt(state[1], 10, 64)
				if cnt == 0 {
					return NullDatum, nil
				}
				return NewStringDatum(formatAvgInt8(sum, cnt)), nil
			}
		}
	case "least_accum":
		// least_accum(int8, int8) → least($1, $2), strict (skip NULLs).
		// Only handle the scalar form here; the variadic form passes an array
		// string as args[1] and is handled by the SQL function path below.
		if len(args) == 2 && (args[1].Kind == KindInt || (args[1].Kind == KindString && len(args[1].StringValue()) > 0 && args[1].StringValue()[0] != '{')) {
			if args[0].IsNull() {
				return args[1], nil
			}
			if args[1].IsNull() {
				return args[0], nil
			}
			a, _ := datumInt64(args[0])
			b, _ := datumInt64(args[1])
			if b < a {
				return NewIntDatum(b), nil
			}
			return NewIntDatum(a), nil
		}
	}
	if r := aggRoutine(ua, kind, len(args), ctx); r != nil {
		return executeStoredRoutine(r, args, ctx, 0)
	}
	return NullDatum, &errSFuncNotFound{&ExecError{Code: "42883", Message: fmt.Sprintf("aggregate state function %q does not exist", funcName)}}
}

// formatAvgInt8 formats sum/count as a PostgreSQL numeric with 16 decimal places.
func formatAvgInt8(sum, count int64) string {
	r := new(big.Rat).SetFrac(big.NewInt(sum), big.NewInt(count))
	return r.FloatString(16)
}

// finishWithinGroupAgg handles ordered-set aggregate finalization for
// WITHIN GROUP (ORDER BY ...) aggregate functions. M0097-0035.
//
// The st.withinGroupElems slice contains one []Datum per input row,
// where each entry holds the sort-key value(s) from WithinGroupOrderBy.
// For single-key cases (most common), each inner slice has one element.
func finishWithinGroupAgg(st aggRuntime, call optimizer.AggregateCall, ctx *Context) (Datum, error) {
	name := strings.ToLower(call.Name)
	elems := st.withinGroupElems
	if len(elems) == 0 {
		// Hypothetical-set aggregates return a defined value when there are 0 actual rows:
		// the hypothetical row is alone so rank=1, percent_rank=0, cume_dist=1.
		switch name {
		case "rank", "dense_rank":
			return NewIntDatum(1), nil
		case "percent_rank":
			return NewStringDatum("0"), nil
		case "cume_dist":
			return NewStringDatum("1"), nil
		}
		return NullDatum, nil
	}

	// Sort the elements according to WithinGroupOrderBy direction.
	// Each elem is []Datum with one Datum per sort key.
	sortKeys := call.WithinGroupOrderBy
	sort.SliceStable(elems, func(i, j int) bool {
		for ki, sk := range sortKeys {
			if ki >= len(elems[i]) || ki >= len(elems[j]) {
				break
			}
			ai, bi := elems[i][ki], elems[j][ki]
			// NULLs: by default NULLs LAST for ASC, FIRST for DESC.
			aNull, bNull := ai.IsNull(), bi.IsNull()
			if aNull && bNull {
				continue
			}
			nullsFirst := sk.NullsFirst
			if aNull {
				return nullsFirst
			}
			if bNull {
				return !nullsFirst
			}
			cmp, err := compareValues(ctx, ai, bi, 0, sk.Expr)
			if err != nil || cmp == 0 {
				continue
			}
			if sk.Desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return false
	})

	// Extract the first sort-key values (the "ordered values").
	// For most ordered-set aggregates, only the first key is used as the value.
	orderedVals := make([]Datum, len(elems))
	for i, row := range elems {
		if len(row) > 0 {
			orderedVals[i] = row[0]
		} else {
			orderedVals[i] = NullDatum
		}
	}

	// User-defined ordered-set aggregates: delegate to built-in implementations
	// based on their final function name (e.g. test_rank uses rank_final → rank).
	// This handles aggregates created via CREATE AGGREGATE and renamed with ALTER AGGREGATE.
	if call.UserAgg != nil {
		ff := strings.ToLower(call.UserAgg.FinalFunc)
		var builtinName string
		switch ff {
		case "rank_final":
			builtinName = "rank"
		case "dense_rank_final":
			builtinName = "dense_rank"
		case "percent_rank_final":
			builtinName = "percent_rank"
		case "cume_dist_final":
			builtinName = "cume_dist"
		case "percentile_disc_final":
			builtinName = "percentile_disc"
		case "percentile_cont_final":
			builtinName = "percentile_cont"
		case "mode_final":
			builtinName = "mode"
		}
		if builtinName != "" {
			bc := call
			bc.Name = builtinName
			bc.UserAgg = nil
			return finishWithinGroupAgg(st, bc, ctx)
		}
	}

	switch name {
	case "percentile_cont":
		// Use direct arg stored during applyAgg from the first row of the group.
		if call.Arg == nil || !st.withinGroupDirectArgSet {
			return NullDatum, nil
		}
		p := st.withinGroupDirectArg
		n := len(orderedVals)
		if n == 0 {
			return NullDatum, nil
		}
		float4Input := isFloat4TypeName(call.WithinGroupKeyType.Name)
		var lerpErr error
		one := func(pf float64) string { return percentileContOneFloat(orderedVals, n, pf, float4Input) }
		isInterval := strings.EqualFold(call.WithinGroupKeyType.Name, "interval")
		if isInterval {
			one = func(pf float64) string {
				d, err := percentileContInterval(orderedVals, pf, call.Pos())
				if lerpErr == nil {
					lerpErr = err
				}
				return fieldText(ctx, call.WithinGroupKeyType, d)
			}
		}
		// Array form: percentile_cont(array[p1,p2,...]) WITHIN GROUP (ORDER BY x)
		// returns an array of interpolated values. M0097-0035.
		if fracs, ok := tryParseFloatArray(p); ok {
			results := make([]string, len(fracs))
			for i, pf := range fracs {
				if math.IsNaN(pf) {
					results[i] = "NULL"
					continue
				}
				if pf < 0 || pf > 1 {
					results[i] = "NULL"
					continue
				}
				results[i] = one(pf)
			}
			return NewStringDatum(formatTextArray(results)), lerpErr
		}
		pf := aggDatumToFloat64(p)
		if math.IsNaN(pf) || pf < 0 || pf > 1 {
			return NullDatum, nil
		}
		if isInterval {
			return percentileContInterval(orderedVals, pf, call.Pos())
		}
		return floatTextDatum(one(pf)), nil

	case "percentile_disc":
		// Use direct arg stored during applyAgg from the first row of the group.
		if call.Arg == nil || !st.withinGroupDirectArgSet {
			return NullDatum, nil
		}
		p := st.withinGroupDirectArg
		n := len(orderedVals)
		if n == 0 {
			return NullDatum, nil
		}
		// Array form: percentile_disc(array[p1,p2,...]) WITHIN GROUP (ORDER BY x)
		// returns an array of discrete values. 2D arrays preserve structure. M0097-0125.
		if rows, ok := tryParseFloat2DArray(p); ok {
			result2D := make([][]string, len(rows))
			for r, row := range rows {
				result2D[r] = make([]string, len(row))
				for c, pf := range row {
					if math.IsNaN(pf) || pf < 0 || pf > 1 {
						result2D[r][c] = "NULL"
						continue
					}
					d := percentileDiscOneFloat(orderedVals, n, pf)
					if d.IsNull() {
						result2D[r][c] = "NULL"
					} else {
						result2D[r][c] = fieldText(ctx, call.WithinGroupKeyType, d)
					}
				}
			}
			return NewStringDatum(format2DTextArray(result2D)), nil
		}
		if fracs, ok := tryParseFloatArray(p); ok {
			results := make([]string, len(fracs))
			for i, pf := range fracs {
				if math.IsNaN(pf) {
					results[i] = "NULL"
					continue
				}
				if pf < 0 || pf > 1 {
					results[i] = "NULL"
					continue
				}
				d := percentileDiscOneFloat(orderedVals, n, pf)
				if d.IsNull() {
					results[i] = "NULL"
				} else {
					results[i] = fieldText(ctx, call.WithinGroupKeyType, d)
				}
			}
			return NewStringDatum(formatTextArray(results)), nil
		}
		pf := aggDatumToFloat64(p)
		if math.IsNaN(pf) || pf < 0 || pf > 1 {
			return NullDatum, nil
		}
		return percentileDiscOneFloat(orderedVals, n, pf), nil

	case "rank":
		// rank(v) WITHIN GROUP (ORDER BY x): count values strictly less than v, +1.
		if call.Arg == nil || !st.withinGroupDirectArgSet {
			return NullDatum, nil
		}
		rank := int64(1)
		if len(st.withinGroupDirectArgs) > 1 {
			// Multi-arg rank: tuple comparison against all direct args.
			for _, row := range elems {
				if withinGroupTupleLT(ctx, row, st.withinGroupDirectArgs, call.WithinGroupOrderBy) {
					rank++
				}
			}
		} else {
			v := st.withinGroupDirectArg
			for _, val := range orderedVals {
				if val.IsNull() {
					continue
				}
				cmp, cerr := compareDatumWithNullsFirst(ctx, val, v, call.WithinGroupOrderBy[0].NullsFirst, call.WithinGroupOrderBy[0].Desc, call.WithinGroupOrderBy[0].Expr)
				if cerr != nil {
					continue
				}
				if cmp < 0 {
					rank++
				}
			}
		}
		return NewIntDatum(rank), nil

	case "dense_rank":
		// dense_rank(v) WITHIN GROUP (ORDER BY x): count distinct values strictly less than v, +1.
		if call.Arg == nil || !st.withinGroupDirectArgSet {
			return NullDatum, nil
		}
		seen := map[string]struct{}{}
		if len(st.withinGroupDirectArgs) > 1 {
			// Multi-arg dense_rank: tuple comparison.
			for _, row := range elems {
				if withinGroupTupleLT(ctx, row, st.withinGroupDirectArgs, call.WithinGroupOrderBy) {
					key := ""
					for _, d := range row {
						key += datumKey(d) + "\x00"
					}
					seen[key] = struct{}{}
				}
			}
		} else {
			v := st.withinGroupDirectArg
			for _, val := range orderedVals {
				if val.IsNull() {
					continue
				}
				cmp, cerr := compareValues(ctx, val, v, 0, sortKeyExprAt(call.WithinGroupOrderBy, 0))
				if cerr != nil {
					continue
				}
				if cmp < 0 {
					seen[datumKey(exprKeyForm(sortKeyExprAt(call.WithinGroupOrderBy, 0), nil).of(ctx, val))] = struct{}{}
				}
			}
		}
		return NewIntDatum(int64(len(seen)) + 1), nil

	case "cume_dist":
		// cume_dist(v) WITHIN GROUP (ORDER BY x): fraction of rows <= v (including hypothetical row).
		if !st.withinGroupDirectArgSet {
			return NullDatum, nil
		}
		v := st.withinGroupDirectArg
		totalWithHypothetical := int64(len(orderedVals)) + 1
		lessOrEqual := int64(0)
		for _, val := range orderedVals {
			if val.IsNull() {
				continue
			}
			cmp, cerr := compareValues(ctx, val, v, 0, sortKeyExprAt(call.WithinGroupOrderBy, 0))
			if cerr != nil {
				continue
			}
			if cmp <= 0 {
				lessOrEqual++
			}
		}
		lessOrEqual++ // count the hypothetical row itself
		return floatTextDatum(PGFloatOut(float64(lessOrEqual) / float64(totalWithHypothetical), 64)), nil

	case "percent_rank":
		// percent_rank(v) WITHIN GROUP (ORDER BY x): (rank-1) / (total-1).
		if !st.withinGroupDirectArgSet {
			return NullDatum, nil
		}
		v := st.withinGroupDirectArg
		totalWithHypothetical := int64(len(orderedVals)) + 1
		if totalWithHypothetical <= 1 {
			return NewStringDatum("0"), nil
		}
		rank := int64(1)
		for _, val := range orderedVals {
			if val.IsNull() {
				continue
			}
			cmp, cerr := compareValues(ctx, val, v, 0, sortKeyExprAt(call.WithinGroupOrderBy, 0))
			if cerr != nil {
				continue
			}
			if cmp < 0 {
				rank++
			}
		}
		return floatTextDatum(PGFloatOut(float64(rank-1) / float64(totalWithHypothetical-1), 64)), nil

	case "mode":
		// mode() WITHIN GROUP (ORDER BY x): most frequent value (lowest if tie).
		freq := map[string]int{}
		order := []string{}
		vals := map[string]Datum{}
		for _, val := range orderedVals {
			if val.IsNull() {
				continue
			}
			k := datumKey(exprKeyForm(sortKeyExprAt(call.WithinGroupOrderBy, 0), nil).of(ctx, val))
			if _, seen := freq[k]; !seen {
				order = append(order, k)
				vals[k] = val
			}
			freq[k]++
		}
		if len(order) == 0 {
			return NullDatum, nil
		}
		maxFreq := 0
		best := order[0]
		for _, k := range order {
			if freq[k] > maxFreq {
				maxFreq = freq[k]
				best = k
			}
		}
		return vals[best], nil
	}

	return NullDatum, nil
}

// evalExprFromRow evaluates a planner expression against a fixed (possibly empty) row.
// Used by ordered-set aggregate finalizers to evaluate "direct arguments" like the
// percentile fraction p in `percentile_cont(p) WITHIN GROUP (ORDER BY x)`.
// tryParseFloatArray attempts to parse a Datum as a text-format float array
// like {0.25,0.5,0.75}. Returns the fractions and true on success. M0097-0035.
func tryParseFloatArray(d Datum) ([]float64, bool) {
	sv := ""
	switch d.Kind {
	case KindString:
		sv = d.StringValue()
	case KindBytes:
		sv = string(d.BytesValue())
	default:
		return nil, false
	}
	sv = strings.TrimSpace(sv)
	if !strings.HasPrefix(sv, "{") {
		return nil, false
	}
	// Flatten multi-dimensional arrays: {{NULL,1,0.5},{0.75,0.25,NULL}}
	// → [NULL, 1, 0.5, 0.75, 0.25, NULL]
	flat := strings.NewReplacer("{", "", "}", "").Replace(sv)
	parts := strings.Split(flat, ",")
	fracs := make([]float64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if strings.EqualFold(p, "null") || p == "" {
			fracs = append(fracs, math.NaN())
			continue
		}
		f, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return nil, false
		}
		fracs = append(fracs, f)
	}
	return fracs, true
}

// tryParseFloat2DArray parses a 2D array string like {{null,1,0.5},{0.75,0.25,null}}
// into a slice of rows, each row being a slice of float64 (NaN for NULL).
// Returns (rows, true) if input is a well-formed 2D array; otherwise (nil, false). M0097-0125.
func tryParseFloat2DArray(d Datum) ([][]float64, bool) {
	sv := ""
	switch d.Kind {
	case KindString:
		sv = d.StringValue()
	case KindBytes:
		sv = string(d.BytesValue())
	default:
		return nil, false
	}
	sv = strings.TrimSpace(sv)
	// Must start with {{ to be a 2D array.
	if !strings.HasPrefix(sv, "{{") {
		return nil, false
	}
	// Strip outer braces: {{a,b},{c,d}} → {a,b},{c,d}
	inner := sv[1 : len(sv)-1]
	// Split into rows: find each {...} sub-array.
	var rows [][]float64
	depth := 0
	start := -1
	for i, ch := range inner {
		switch ch {
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			depth--
			if depth == 0 && start >= 0 {
				rowStr := inner[start+1 : i] // strip { and }
				parts := strings.Split(rowStr, ",")
				row := make([]float64, len(parts))
				for j, p := range parts {
					p = strings.TrimSpace(p)
					if strings.EqualFold(p, "null") || p == "" {
						row[j] = math.NaN()
						continue
					}
					f, err := strconv.ParseFloat(p, 64)
					if err != nil {
						return nil, false
					}
					row[j] = f
				}
				rows = append(rows, row)
				start = -1
			}
		}
	}
	if len(rows) == 0 {
		return nil, false
	}
	return rows, true
}

// format2DTextArray formats a 2D slice of string values as {{a,b},{c,d}}. M0097-0125.
func format2DTextArray(rows [][]string) string {
	var sb strings.Builder
	sb.WriteByte('{')
	for i, row := range rows {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('{')
		for j, v := range row {
			if j > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(v)
		}
		sb.WriteByte('}')
	}
	sb.WriteByte('}')
	return sb.String()
}

// percentileContOneFloat computes percentile_cont for a single fraction pf
// over the sorted orderedVals. Returns the result as a string Datum. M0097-0035.
// If float4Input is true, ordered values are rounded through float32 to match
// PG's float4_accum semantics (float4 binary storage → float8 interpolation). M0097-0115.
func percentileContOneFloat(orderedVals []Datum, n int, pf float64, float4Input bool) string {
	pos := pf * float64(n-1)
	lower := int(math.Floor(pos))
	upper := int(math.Ceil(pos))
	if lower >= n {
		lower = n - 1
	}
	if upper >= n {
		upper = n - 1
	}
	if lower == upper {
		lo := aggDatumToFloat64(orderedVals[lower])
		if float4Input {
			lo = float64(float32(lo))
		}
		return PGFloatOut(lo, 64)
	}
	frac := pos - float64(lower)
	lo := aggDatumToFloat64(orderedVals[lower])
	hi := aggDatumToFloat64(orderedVals[upper])
	if float4Input {
		lo = float64(float32(lo))
		hi = float64(float32(hi))
	}
	result := lo + frac*(hi-lo)
	return PGFloatOut(result, 64)
}

// percentileContInterval is percentile_cont over intervals (interval_lerp).
func percentileContInterval(vals []Datum, pf float64, pos int) (Datum, error) {
	at := pf * float64(len(vals)-1)
	first := math.Floor(at)
	lo, hi := vals[int(first)], vals[int(math.Ceil(at))]
	if first == math.Ceil(at) {
		return lo, nil
	}
	d, err := addIntervalInterval(hi, lo, true, pos)
	if err != nil {
		return NullDatum, err
	}
	if d, err = intervalMul(d, at-first, pos); err != nil {
		return NullDatum, err
	}
	return addIntervalInterval(d, lo, false, pos)
}

// percentileDiscOneFloat computes percentile_disc for a single fraction pf
// over the sorted orderedVals. Returns the matching element Datum. M0097-0035.
func percentileDiscOneFloat(orderedVals []Datum, n int, pf float64) Datum {
	rowNum := int(math.Ceil(pf * float64(n)))
	if rowNum < 1 {
		rowNum = 1
	}
	if rowNum > n {
		rowNum = n
	}
	return orderedVals[rowNum-1]
}


func evalExprFromRow(expr optimizer.Expr, row Row, ctx *Context) (Datum, error) {
	slot := SlotFromRow(nil, row)
	return evalExprSlot(expr, slot, ctx)
}


// ctxHashMemMultiplier reads the session's `hash_mem_multiplier`, falling back
// to PG's default when the session does not carry one (a background worker, or
// a Context built outside the wire path).
func ctxHashMemMultiplier(ctx *Context) float64 {
	if ctx == nil || ctx.GetSetting == nil {
		return hashsize.DefaultHashMemMultiplier
	}
	v, ok := ctx.GetSetting("hash_mem_multiplier")
	if !ok {
		return hashsize.DefaultHashMemMultiplier
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || f <= 0 {
		return hashsize.DefaultHashMemMultiplier
	}
	return f
}

// arrayTextShape returns the dimension lengths of an array in its text form
// (`{{1,2},{3,4}}` → [2 2]; `{}` → []), following the first element down
// each level the way array_in's dims are rectangular. ok is false for a
// form with explicit lower bounds (`[2:3]={...}`), which carries dimension
// metadata this text-only representation does not decode here.
func arrayTextShape(s string) ([]int, bool) {
	s = strings.TrimSpace(s)
	if s == "" || s[0] != '{' {
		return nil, false
	}
	var shape []int
	// counts[d] is the element count of the first array seen at depth d.
	depth := 0
	done := map[int]bool{}
	count := map[int]int{}
	inQuote, escaped := false, false
	sawElem := map[int]bool{}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
			sawElem[depth] = true
		case '{':
			if depth > 0 {
				sawElem[depth] = true
			}
			depth++
		case '}':
			if sawElem[depth] && !done[depth] {
				count[depth]++
				done[depth] = true
			}
			depth--
		case ',':
			if !done[depth] {
				count[depth]++
			}
		default:
			if c != ' ' {
				sawElem[depth] = true
			}
		}
	}
	for d := 1; ; d++ {
		n, ok := count[d]
		if !ok || n == 0 {
			break
		}
		shape = append(shape, n)
	}
	return shape, true
}

// sameArrayShape reports whether two dimension lists are identical.
func sameArrayShape(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// reuseRowLen is r resliced to n cells when it has the capacity, otherwise a
// new row; every cell is the caller's to overwrite.
func reuseRowLen(r Row, n int) Row {
	if cap(r) >= n {
		return r[:n]
	}
	return make(Row, n)
}

// probeKeyColDisabled is the A/B and equivalence-test knob for C45.
var probeKeyColDisabled = false

// probeKeyColArmed is a test hook counting joins that read their probe key in
// place (once per operator).
var probeKeyColArmed = func() {}

// probeIntKeyDatum is evalHashKeyDatumSlot for the int lane's single probe
// key (M0122-0012 C45). When that key compiles to a bare ColumnRef that lands
// on the probe side of the merged key layout, the cell is read in place from
// the probe slot — PG's ExecJustOuterVar / ExecJustInnerVar
// (execExprInterp.c), the special case ExecHashGetHashValue's single-Var key
// takes — instead of a dispatch through evalFastExpr, the merged-key
// VirtualSlot and the slot's Get with a 48-byte Datum return. TPC-H Q17's
// l_partkey probe paid that for each of its 6 M lineitem rows. A trimmed key,
// a key landing on the null side, or a slot that is not a MaterializedSlot
// takes evalHashKeyDatumSlot exactly as before.
func (o *joinOp) probeIntKeyDatum(node int32, probeSlot TupleSlot, keySlot SlotView) (Datum, bool, error) {
	if !o.probeKeyColSet && o.lazyLW > 0 && o.lazyRW > 0 {
		// Both side widths are known by the first probe row; a width still
		// 0 (a child that reveals it only with its first row) is not cached.
		o.probeKeyColSet = true
		o.probeKeyCol = -1
		if !probeKeyColDisabled && o.probeKeyForm[0] == (keyForm{}) && node != noExpr && node >= 0 && int(node) < len(o.execExprs) &&
			o.execExprs[node].Kind == ExprColumnRef {
			idx := int(int32(binary.LittleEndian.Uint32(o.execExprs[node].payload[:])))
			if o.plan.BuildLeft {
				if idx >= o.lazyLW && idx-o.lazyLW < o.lazyRW {
					o.probeKeyCol = idx - o.lazyLW
				}
			} else if idx >= 0 && idx < o.lazyLW {
				o.probeKeyCol = idx
			}
			if o.probeKeyCol >= 0 {
				probeKeyColArmed()
			}
		}
	}
	if c := o.probeKeyCol; o.probeKeyColSet && c >= 0 {
		if ms, ok := probeSlot.(*MaterializedSlot); ok && c < len(ms.row) {
			d := &ms.row[c]
			if seqScanDeformPoison {
				checkDeformPoison(*d)
			}
			if d.IsNull() {
				return Datum{}, false, nil
			}
			return *d, true, nil
		}
	}
	return o.evalHashKeyDatumSlot(node, o.probeKeyForm[0], keySlot)
}

// finishIntervalSumAvg is interval_sum / interval_avg (timestamp.c) over the
// state the interval arm of the transition built: an infinity of one sign
// wins (both signs already raised "interval out of range"), else the finite
// sum, or for avg the finite sum divided by the finite count
// (interval_div). ok is false when the state is not an interval one.
// M0149-0001h1a79.
func finishIntervalSumAvg(st *aggRuntime, avg bool) (Datum, bool) {
	if st.numericSum.Kind != KindInterval {
		return Datum{}, false
	}
	switch st.floatSpecial {
	case floatSpecialPosInf:
		return NewIntervalInfinity(true), true
	case floatSpecialNegInf:
		return NewIntervalInfinity(false), true
	}
	if !avg {
		return st.numericSum, true
	}
	d, err := intervalDiv(st.numericSum, float64(st.count), 0)
	if err != nil {
		return NullDatum, true
	}
	return d, true
}

// retain detaches a value the aggregate keeps past the current input row (a
// group key, a min/max state, an ordered-aggregate row): MaterializeArena,
// and under a borrowed scan also a copy of any string or bytes value, which
// may alias the scan's page arena without carrying its ArenaID (P0-E12).
func (o *aggregateOp) retain(d Datum) Datum {
	if o.retainOwned {
		return ownComputedValue(d)
	}
	return d.MaterializeArena()
}
