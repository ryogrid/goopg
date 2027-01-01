# Reference: what a JIT would replace in goopg's executor

Read-only survey at commit `38f5aabe0` (go1.26.8, `go 1.25.0` in go.mod), made for the port of
PostgreSQL's LLVM JIT (expressions and tuple deforming, x86-64 Linux, cgo). Paths are relative to
`internal/` unless they start with `postgres/`. "Measured" means the profiles of section 9.

## 0. Summary

1. goopg has no per-tuple function pointers to swap, unlike PG's `ExecEvalExpr`/`slot_getsomeattrs`.
   Expressions are a flat slab walked by `evalFastExpr`; deforming is one generic loop,
   `decodeRowRangeInfo`. Both run once per row. A cgo call per row or per expression would cost
   22 ns (measured here), so the native unit has to be a **page or batch**.
2. The batch already exists: `seqScanOp.preparePage` lists the visible tuples of a page as
   pointer-free 12-byte structs of offsets, and the tuple bodies are then read under the pin alone.
   That list plus the page is a complete, legal cgo argument.
3. The semantics for judging raw page bytes without a Datum also exist: `scan_page_qual.go`
   (three-valued: reject / pass / "let Go decide"). Native code should keep that contract.
4. Ceilings (Amdahl, section 9): everything that PG's JIT covers is 41 % of TPC-H SF1 time (1.7x) and 35 % of the 16 slowest
   TPC-DS SF0.25 queries (1.5x). What can be batched with today's operators is 36 % (1.6x) and **8 % (1.1x)**. Best single
   queries: TPC-H Q1 5.2x, Q19 4.5x, Q22 2.9x, Q16 2.2x; TPC-DS Q41 7.4x, Q74 2.5x, Q59 2.4x.
5. Native output must be columnar and pointer-free. `Datum` contains a Go slice, so C must not
   write Datum arrays.
6. float4/float8 have no float64 Datum. They are numerics or strings: a float query took 40-50
   times as long per row as the Q6-like one. That is the largest possible win on one type, and the largest
   compatibility risk, but none of the benchmark queries profiled here depends on it.

## 1. Expression evaluation

### 1.1 Plan representation

Planner expressions are Go interfaces, `optimizer.Expr` (optimizer/plan.go:79):

| node | line | fields that matter to code generation |
|---|---|---|
| IntegerConst / NumericConst | plan.go:85 / :227 | literal value |
| InExpr | :335 | IN list or sublink |
| CaseExpr | :613 | searched and simple CASE |
| ColumnRef | :664 | `Index` into the input row, `Type` |
| BinaryOp | :821 | `Op`, `ResultType` (a type **name**), `Collation`, `Concat` |
| CastExpr | :868 | `TargetType`, `SourceType` (names), `Typmod` |
| UnaryOp / FuncCall | :1005 / :1016 | FuncCall is by `Name` string, there is no function OID to emit |

There are no `opfuncid`s. A code generator must derive the operator from (`Op`, operand column types,
`ResultType`), as `buildExprCtx` does.

`internal/rexpr` is not an evaluator: it builds PG-analysed trees for FDW shipping. `internal/nodes`
is the PG node-tree IR and the numeric storage decoder (`nodes/numeric_storage.go:269`).

### 1.2 The interpreter

`evalExprSlot` (executor/expr.go:415) is a recursive type switch and is the fallback for everything.
Binary operators go to `evalBinary` / `evalBinaryCollated` (:1346, :1351), casts to `evalCast` (:5618),
functions to `evalFuncCall` (:11452), comparison to `compareDatum` (:4178). Its operator semantics
partly depend on the *value* (strings that look like pg_lsn, uuid, rows or arrays;
`plainCompareString` exprnode.go:1070 lists when that cannot happen).

### 1.3 The "compiled" form: a slab, not closures

- `ExprNode` (executor/exprnode.go:119): `Kind`, child indexes, a 40-byte payload, the original `Expr`.
- Kinds (:84): ColumnRef, IntConst, BoolConst, NullConst, BinaryOp, UnaryOp, Adapter, ConstVal, Case,
  NullTest, Coalesce, OuterColumnRef, ExecParamRef, TextOutput.
- Payload of BinaryOp: [0] operator, [1] int2/int4 overflow check, [4:8] error position, [8:12] and [12:16]
  bpchar typmods, [16] literal/concat flags, [17] coercion of an unknown literal.
- Builders: `buildExpr` (:146), `buildQual` (:152, ExecInitQual rule: NULL is false),
  `buildExprCtx` (:203; folds stable constants with `foldConstant` :1273).
- Evaluator: `evalFastExpr` (:577), returning a 48-byte Datum by value per node.

Fast arms inside it:

| arm | where | covers |
|---|---|---|
| in-place comparison | `fastComparisonBool` :1373, `fastCompareDatum` :1104 | int/int, timestamps and dates, int64-lane numeric, numeric/int, plain strings |
| numeric arithmetic | `fastNumericArith` :1352 | `+ - *` where at least one side is numeric |
| in-place operand | `fastOperandPtr` :988 | avoids the Datum copy for a column or constant |
| CASE | `evalFastCase` :1422 | comparison WHEN arms as bool |
| the rest | `evalFastBinaryApply` :857 → `evalBinary` | **including int + int**, then `fastIntOverflow` :1171 |

Integer arithmetic therefore still goes through the generic `evalBinary` (8 % of `W2`, section 9). A
pure-Go integer arm is a cheap improvement and also the fair baseline for a JIT.

What `buildExprCtx` hands to `ExprAdapter`, and so to `evalExprSlot`: float arithmetic, every FuncCall
except coalesce, every CastExpr, InExpr, sublinks, any BinaryOp with a Collation, row comparison,
array elements, jsonb containment, numeric power, special LIKE forms, record NULL tests, float negation.

### 1.4 Who uses which

| consumer | evaluator | file |
|---|---|---|
| scan filter pushed into seqscan | page qual, then slab | operators_storage.go:1720 ff., scan_prefilter.go:92/:123 |
| filterOp | slab | operators.go:647, :670 |
| projection | slab; plain columns are copied | operators.go:403, :414 |
| index / index-only / bitmap conditions | `compiledCond` (slab) | compiled_cond.go:23; operators_index.go:296; operators_indexonly.go:24; operators_bitmap.go:471 |
| qual above an index scan | slab, before the rest is deformed | index_early_qual.go |
| bitmap recheck | **interpreter** | operators_bitmap.go:974 |
| hash and merge keys, join residual | slab | join_composite_key.go:126, join_merge_key.go:109, operators_join_agg.go:1452, :1704 |
| aggregate arguments, FILTER | slab (`compileAggExprs`) | operators_join_agg.go:4254 |
| GROUP BY expressions | **interpreter**, fast for a ColumnRef | operators_join_agg.go:3357 |
| sort keys | **interpreter** | operators.go:1348 |

### 1.5 Page qual: the model to copy

`planPageQual` (executor/scan_page_qual.go:118) takes the *leading* conjuncts of the scan's qual that
compare a column with a constant or another column, and evaluates them on the tuple bytes.

- Steps (:44): integer (also date and timestamp), numeric and text compare; text IN; int IN; NULL test.
- Loads: int2/4/8, timestamp, date, numeric, text. No floats, arrays or user types (`pageLoadOf`).
- `locate` (:275) walks the offsets up to the last column needed; `judge` (:331) runs the steps.
- Verdicts: `pageReject`, `pagePass`, `pageUnknown`. TOAST pointers, compressed values and truncated
  tuples give `pageUnknown`, and the ordinary path decides (or raises the error).
- `whole` says that the steps are the whole qual, so a pass needs no re-evaluation.
- It switches itself off when fewer than 25 % of the first 4096 rows are rejected, because passing rows
  are walked twice. This is why Q1 and W2 below do not show it. A JIT that filters and extracts in one
  walk does not need that rule.

### 1.6 Batch execution and SIMD

- `evalFastExprBatch` (exprnode_batch.go:42) evaluates a node over many rows with a selection vector.
  Only tests call it now. Its rule is worth keeping: a batch with an error is re-evaluated row by row, so
  that the first error is raised by the right row.
- The repository has no `.s` files, no SIMD packages and no cgo. **The JIT would be the first cgo
  dependency.** `CGO_ENABLED` is 1 by default on this host, but the only compiler is gcc: `clang`, `llc` and
  `llvm-config` are not on PATH.

### 1.7 Aggregate lanes

In `applyAgg` (operators_join_agg.go:4352), chosen per value:

- int: `st.sum += arg`, overflow spills to numeric (`spillIntSum`).
- numeric: in-place int64 mantissa add when neither side is big and the scales are equal (around :4575);
  otherwise `numericAdd`, which aligns scales and may move to big.Int.
- float: `floatAggValue` (float_agg.go:44) converts the Datum to float64, then `addFloatSum`/`accumFloat`.
- min/max: `compareValues`, always generic.

Tests that fix these semantics: `agg_int_lane_test`, `agg_mixed_lane_test`, `agg_numeric_sum_test`,
`exprnode_batch_test`, `compiled_cond_test` and the `*_compiled_test.go` files. They are ready-made
differential tests for a third evaluator.

## 2. Datum and rows

`Datum` (executor/datum.go) is 48 bytes, pinned by a compile-time assertion:

| offset | field | use |
|---|---|---|
| 0 | Kind u8 | Null=0, Bool, Int, String, Bytes, Time, Interval, Numeric, ToastPointer, Stored, Enum |
| 1 | Flags u8 | big numeric 1, null-extended 4, negative zero 8, float exponent 16 |
| 2 | ArenaID u16 | mmgr context of a text value, 0 = `Buf` |
| 4 | Scale i16 | numeric scale, or zone offset of timetz |
| 6 | TimeSub u8 | date / timestamp / timestamptz / time / timetz |
| 8 | Int i64 | integer, numeric mantissa, µs since 2000-01-01, or arena offset<<32 &#124; length |
| 16 | Buf []byte | **Go pointer** at 16, len, cap |
| 40 | Hi u64 | interval microseconds and similar |

- NULL is the zero Datum.
- Numeric = `Int * 10^-Scale`; a mantissa beyond int64 is a big value (flag). On disk it is PG's base-10000
  format, so a native deform must port `NumericInt64FromStoredPayload`.
- A **date** is held in microseconds, not days. Far dates are special. Native comparison of a date with a
  timestamp constant is a multiplication plus those checks.
- **float4/float8**: the decoder prints the double with `PGFloatOut` and parses the text back into a numeric
  (`floatTextDatum`, float_agg.go). NaN and infinities are KindString. There is no float64 kind.
- Text points into an `mmgr.Context` by ID and offset (`Lookup` utils/mmgr/mctx.go:189). Chunks are Go-heap
  `[]byte`, so C may fill a chunk during a call but not keep its address.

Rows: `Row` is `[]Datum`. Slots: `TupleSlot` / `SlotView` (slot.go:18, :52), `MaterializedSlot` (:68),
`VirtualSlot` (:135, joins), `Slot` (opnode.go:64), `PackedSlot`. `PackedTuple` (packedtuple.go:277) is
a MinimalTuple-like form whose `TupleDesc.fixedOffset` (:243) already computes constant offsets; the heap
deform does not use it.

Borrowing: a scan's row is valid until its next `Next`. `aggregateBorrowsScanRows` (scan_borrow.go:31)
and `BorrowRows` allow consumers to skip the clone; it requires count/sum/avg/min/max/variance, not
DISTINCT, ordered, user-defined, sorted strategy or Finalize. **The same predicate marks the aggregates that
a native kernel could absorb.** Decoded Datums never point into the page: varlenas are copied to a per-page
arena that is reset at each block.

## 3. Tuple deforming and scans

### 3.1 Deform

`decodeRowRangeInfo` (executor/codec.go:1597) for columns `from..to`:

1. runs of unread columns are stepped over by `skipColumnRun` (coltypeinfo.go:191) and cleared;
2. columns past the stored natts take `Column.MissingValue` (fast default) or NULL;
3. null bitmap test, then `AttAlignPointer` (catalog/physical_align.go:184);
4. inline arms for int2/4/8 and numeric; stored and user types;
5. everything else calls `decodePhysicalPGValueLowered` (codec.go:1944), a **switch on the type name per
   value**: dates, timestamps, bool, text, char, floats.

`colTypeInfo` (coltypeinfo.go:31) carries `align`, `isVarlena`, `attLen`, `attByVal`, `attStorage`, `intWidth`,
`isNumeric`, `skip`, i.e. what PG's `slot_compile_deform` reads from the tuple descriptor. Two cautions:

- use `isVarlena` as it is: it disagrees on purpose with `attLen == -1` for tid, money and macaddr;
- it must be resolved at Open, never cached across DDL. A cached native function needs the column layout in
  its key.

Unlike PG (`attcacheoff`) no offset is cached for fixed-width leading columns. The walk to a late column is
44 % of `W1`. This is what PG's deform JIT removes (known alignment, `attnotnull`, constant offsets).

### 3.2 How many columns

The planner's and builder's analysis is in scan_deform.go: a bound (`deformBoundBelow` :309) plus a read set
(`deformScanReadSet` :212), through projects (`projectLiveSet` :479), aggregates (`aggConsumerExprs` :565)
and joins (`deformJoinBounds` :778). Unread columns are NULL in the row; in tests they are poisoned
(`seqScanDeformPoison`). Probe sides may defer the tail until a match (probe_defer.go:42). A native deform must
take the same (bound, read set) and leave the same cells NULL.

### 3.3 Sequential scan loop

`seqScanOp` (operators_storage.go:629). Open :1186 resolves types, builds the quals and picks a ring.
`Next` (:1628) returns **one row per call**:

```
per block:  claim block, cancel check, Pin, opportunistic prune, preparePage
per tuple:  pageQual -> (lead) -> deform prefix + qual -> deform tail -> detoast
            -> SSI bookkeeping -> clone unless borrowed -> ACL text / ctid column -> late qual -> &o.slot
```

`preparePage` / `collectVisible` (scan_pagemode.go:43, :69) follow `heap_prepare_pagescan`: under one share
lock they fill `o.vis []visibleTuple`:

```go
type visibleTuple struct {
	slot, natts       uint16
	bitmap, data, end uint16 // offsets in the page
	external, hint    bool
}
```

After the unlock the scan reads bodies under the pin only. Other backends may still set hint bits in the
tuple *headers*; the bodies cannot change. This is the natural seam: **everything after it is a pure function
of (page bytes, vis list, constants)**.

Page memory: the buffer pool arena is one Go-heap `[]byte` aligned to 4 KiB (storage/arena.go, `newArena`);
ring buffers are `[]byte` too (scan_ring.go). No Go pointers inside, so passing `&page[0]` for the duration
of a call is legal and cheap for cgocheck.

### 3.4 Visibility

`collectVisible` → `storage.PageHeapTupleAt` (storage/heap.go:968) → `transam.TupleVisibleSubxactPtr`
(access/transam/subxact_visibility.go:397, fast exit :404 for committed xmin and no xmax). An all-visible page
skips the snapshot test but **still parses every line pointer and header** through generic accessors. In the
measured (all-visible) tables that parsing is the entire visibility cost; it is 24-40 % of cheap scans.
A Go rewrite of this loop would help every scan without any JIT.

### 3.5 Other scans

| scan | loop | batch size for native code |
|---|---|---|
| bitmap heap | `nextPage` operators_bitmap.go:827 uses the same `preparePage`; `finishTuple` :871 | page, good; recheck uses the interpreter |
| index | `Next` operators_index.go:1265, one heap fetch per TID under the buffer lock | 1 tuple, bad |
| index-only | `Next` operators_indexonly.go:770, `decodeRowFromKey` :841 | leaf batch, possible later |
| TABLESAMPLE, TID, catalogs | own paths | leave alone |

## 4. Inner loops above the scan

**Hash aggregate.** `hashAgg.fill` (agg_hash.go:153), per row: child `Next`, `ctx.Err()`, group values,
key, table lookup, state load, `advanceGroup` (:530) → `applyAgg` per aggregate, state store.

- One integer key uses `intGroupTable` (int_group_table.go:18). Everything else, such as Q1's two
  bpchar columns, builds a text key and looks it up in `map[string]*groupRuntime`.
- `applyAgg` finds the aggregate by a string switch on the lowered name, per row and aggregate.
- `aggRuntime` (operators_join_agg.go:2591) is a large struct with maps, slices and big ints. The compact
  `plainAggState` (agg_hash.go:421) is copied in and out per row (6.6 % of Q1). Native code needs its own
  pointer-free state (count, i64 or i128 sum, scale, min, max) merged into `aggRuntime` at the end of a batch.
- Ungrouped aggregates run in `aggregateOp.Open` (:2754), the simplest target; sorted ones in `nextSorted` (:4065).
- Spilling (`h.full()`) can happen on any new group, so a native grouping loop must be able to stop at a row.

**Hash join.** `nextLazy` (operators_join_agg.go:1890). Tables are `map[int64][]Row` or
`map[string][]Row`; probe through `probeIntKeyDatum` (:7040) and `intProbeRows` (int_probe_index.go:47). Maps of
Go rows are closed to C. Only key extraction and a Bloom-like prefilter could be native without a new table.

**Sort.** `sortInput` (operators.go:1133) computes key Datums, `sortChunk` (:1443) runs `sort.SliceStable`
over a permutation of `[][]Datum` with `lessKeyVals` (:1388). A comparator called from Go cannot be native.
The remedy is normalised keys sorted as bytes or integers, which needs no JIT.

**Projection.** `projectOp.Next` (:403): copies columns, evaluates the rest with `evalFastExpr`, one row at a time.

## 5. Parallel workers

- Workers are goroutines in one process (operators_gather.go; 256-row batches over channels). Each builds **its
  own operator tree from the same shared, immutable plan**, and blocks are claimed from
  `parallelScanState.nextBlock` (parallel_scan.go:247).
- PG compiles once per worker process. goopg can compile **once per statement** and share the code address,
  provided the code is reentrant and all mutable state is passed in. Several workers will ask at the same time, so
  use a once-guard keyed by plan node. The module must outlive every worker (`ParallelGroup` waits in Close).
- `NewWorkerContext` (parallel_worker_ctx.go:60) passes only the settings in `workerSettingNames` (:307). No
  `jit*` name is there. Hand the resolved flags over in the Context, not as GUCs.
- The parallel hash build (parallel_hash_build.go) opens further trees the same way.
- Instrumentation: `instrumentedOp` wrappers and per-worker tables merged by `aggregateWorkerInstrumentation`
  (call in operators_explain.go; ctx fields context.go:328, :348). EXPLAIN ANALYZE builds the legacy tree
  (`buildNode`), normal execution `BuildFastIterator`. A kernel that fuses nodes must either be disabled under
  EXPLAIN ANALYZE or report rows, `Rows Removed by Filter` and loops for each fused node. Attaching the JIT
  inside `seqScanOp` serves both builders.

## 6. EXPLAIN, costs, plan cache

**Text.** PG's order (postgres/src/backend/commands/explain.c, ExplainOnePlan): Planning Time, triggers, JIT,
serialization, Execution Time. In goopg "Planning Time" and "Execution Time" are appended together in
`explainOp.Open` (executor/operators_explain.go:142-143); the `JIT:` lines go between them. PG prints them when
`es->costs` is set, the plan has PGJIT_PERFORM and at least one function was created. Plain EXPLAIN prints them too, because
ExecutorStart generates the functions. goopg's plain EXPLAIN opens no operators (second half of the same function), so
that case needs a decision.

**Structured.** `structure()` (executor/explain_structured.go): add a `JIT` group after `Triggers` and before
`Execution Time` (:822). Per-worker JIT groups appear in PG with VERBOSE only (explain.c:2265 ff.).

**Top-level cost.** There is no PlannedStmt: a plan is a bare `optimizer.Node`. The total cost is available from
`optimizer.CachedPlanCost` (optimizer/plancached.go:7), `legacyDisplayCostOf` (plancost.go:388) and, as EXPLAIN shows
it, `explainCostFields` (operators_explain.go:9437). Use the last definition's value, or `jit_above_cost` will
not agree with the printed cost.

**Where to keep the flags.** PG computes `jitFlags` in `standard_planner` (planner.c:586-608) and keeps them in
the plan, so a cached generic plan keeps the flags of its planning time. In goopg:

- `cachedPlan` (postmaster/plancache.go:66) is shared by all sessions, keyed by SQL plus
  `plannerCacheFingerprint` (postmaster/dispatch.go:1779); generic/custom choice is in customplan.go:68.
- *Option A (recommended)*: keep the total cost with the plan and compute the flags at executor start from that
  cost and the session's GUCs. The cache key stays as it is. Difference from PG: `SET jit = off` after PREPARE
  also affects an existing generic plan.
- *Option B*: exact PG behaviour, which adds six GUCs to the key and splits cache entries.

## 7. GUCs and SQL surface

All ten GUCs are registered in utils/misc/defaults.go and **nothing reads them** (live check: `SET jit = on` with
`jit_above_cost = 0` only changes the Settings line).

| GUC | line | boot | context |
|---|---|---|---|
| jit | :571 | **off** (PG: on) | user, FlagExplain |
| jit_debugging_support | :603 | off | superuser-backend |
| jit_dump_bitcode | :608 | off | superuser |
| jit_expressions | :613 | on | user |
| jit_profiling_support | :618 | off | superuser-backend |
| jit_tuple_deforming | :623 | on | user |
| jit_provider | :628 | llvmjit | postmaster |
| jit_above_cost | :1035 | 100000 | user, FlagExplain |
| jit_optimize_above_cost | :1042 | 500000 | user, FlagExplain |
| jit_inline_above_cost | :1049 | 500000 | user, FlagExplain |

Reading them:

- Planner side: `plannerSettingsFrom` (postmaster/dispatch.go:1579). **Trap**: its `readFloat` ignores values below 0,
  so `jit_above_cost = -1` (disabled) would silently become the default. Read these with their own function.
- Executor side: `execInputs` / `readExecInputs` (postmaster/exec_inputs.go:29), cached per session until a setting
  changes, delivered as `ExecLimits` (executor/context.go:2731); or `ctx.GetSetting` (:630). `ExecLimits` is the
  right home.

To change when the JIT lands:

- utils/misc/pg_settings_test.go:18 ("goopg has no JIT"), jit_guc_stubs_test.go, guc_registry_pg_parity_test.go:164
  (default of `jit` is an owner decision), the comment at defaults.go:593, postgresql.conf.sample (`#jit = off`).
- `pg_jit_available()` has a pg_proc row (OID 315) but no implementation. Live: `ERROR: function pg_jit_available
  does not exist`.
- pg_stat_statements does not exist in goopg, so there are no `jit_*` columns to fill.
- Tests that already touch it: testport/target_costs_test.go:123 (`set jit = off`), and PG's regress files explain.sql
  (`set jit = off`) and misc_functions.sql (`SET LOCAL jit = 0`).

## 8. Resources, errors, cancellation

- **Errors are return values** (`*ExecError`). Native code cannot raise: it returns a status and a row number, and Go
  re-evaluates that row to produce PG's message, SQLSTATE and position.
- **Error order.** With `WHERE a > 0 AND 1/b > 1` the first failing row must win, and rows before it may already have
  been returned. A batch must deliver the rows before the failing one, then let Go run that row.
- **Cancel** is a context polled per block in scans, per row in aggregates. A C call cannot be interrupted, so the
  call length is the cancel latency. One page is microseconds.
- **Panics**: `serveConn` recovers (postmaster/server.go:1408) and `ParallelGroup.Go` turns a worker panic into
  XX000 (executor/parallel_runtime.go). A SIGSEGV in native code is **not** recoverable: it ends the server with all
  sessions, whereas PG loses one backend and then restarts. Therefore bounds-check every offset against `end` in the
  generated code, as `locate` does. LLVM's own `report_fatal_error` also aborts the process.
- **Lifetime.** There is no ResourceOwner. `op.Close()` runs on every path of the dispatch loop
  (postmaster/dispatch.go:3168-3240), extended protocol and portals close likewise. Session closers are the defers at
  postmaster/server.go:2344 ff. Suggested owners: a per-statement JIT context released after the root's Close, or a
  server-wide code cache with reference counts. A server-wide cache suits goopg better than PG, since all sessions
  share the address space and compile time is otherwise paid per execution.
- LLVM contexts are not thread-safe and goroutines move between threads: one context per compilation, guarded by a
  mutex. Memory of LLVM is outside `GOMEMLIMIT` and has to fit under the test cgroup cap.

## 9. Profiles

### 9.1 TPC-H and TPC-DS: method

- Private clones on port 5533, removed afterwards. TPC-H: `pg_basebackup` of the SF1 corpus through
  scripts/lib/tpch-private-clone.sh. TPC-DS: file copy of the stopped SF0.25 corpus without `postmaster.pid`. No ANALYZE,
  autovacuum off, corpus settings (`shared_buffers` 2 GB for TPC-H, the 128 MB default for TPC-DS), `GOGC=off`,
  `GOMEMLIMIT=12GiB` as the benchmark lanes use.
- Each query ran twice to warm up, then in a loop under a CPU profile of 4-25 s. "Default" is
  `max_parallel_workers_per_gather = 4`, "serial" is 0. Each sample is counted once, in the bucket of the first
  matching frame from the leaf. Shares are of server CPU. `s` is the wall time of one run on a shared machine (load 5-6),
  only good for orders of magnitude.
- TPC-DS: all 99 queries were timed (56 s in total) and the 16 slowest profiled.
- **The TPC-H corpus (HammerDB) declares every key, quantity and price NUMERIC and every date TIMESTAMP.** Its deforming and
  comparing is mostly numeric. The TPC-DS corpus has integer keys.

Buckets: *deform* = tuple bytes to Datums, on any scan; *page qual* = judging a qual on the page (offsets and compare);
*expr* = expressions, join predicates, hash/sort/group key evaluation; *func* = expressions inside a function call, LIKE or cast
(native code would have to call back, as PG's does); *trans* = aggregate transition; *hash* = build, probe and group
lookup; *index* = btree descent, comparison, heap fetch; *visib.* = line pointers and visibility; *rest* = operator plumbing, buffer
manager, GC.

Two Amdahl bounds, with the native part made free:

- **N** = deform + page qual + expr + trans: everything PG's JIT could address.
- **B** = the part of N that can run as a batch with today's operators: work inside a sequential or bitmap heap scan, plus the
  aggregate directly above such a scan (`a`; it counts all aggregate work of the query, so it is generous for Q17, Q18 and Q22).

### 9.2 TPC-H SF1, default parallelism, ranked by N

| # | query | s | deform | page qual | expr | func | trans | hash | sort | index | visib. | rest | N % | N bound | B % | B bound |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | Q1 | 1.48 | 27 | 0 | 42 | 0 | 12 | 3 | 0 | 0 | 4 | 13 | 81 | **5.2x** | 81 | 5.2x a |
| 2 | Q19 | 0.06 | 28 | 1 | 49 | 0 | 0 | 0 | 0 | 11 | 7 | 4 | 78 | **4.5x** | 71 | 3.5x |
| 3 | Q22 | 0.10 | 29 | 0 | 36 | 12 | 0 | 0 | 0 | 9 | 5 | 7 | 66 | **2.9x** | 64 | 2.8x a |
| 4 | Q16 | 0.41 | 11 | 0 | 42 | 1 | 1 | 8 | 11 | 11 | 1 | 13 | 55 | **2.2x** | 21 | 1.3x |
| 5 | Q18 | 2.24 | 27 | 0 | 11 | 0 | 6 | 18 | 0 | 0 | 12 | 25 | 45 | **1.8x** | 43 | 1.7x a |
| 6 | Q15 | 5.84 | 30 | 0 | 14 | 46 | 1 | 0 | 0 | 0 | 4 | 5 | 45 | **1.8x** | 45 | 1.8x a |
| 7 | Q6 | 0.13 | 3 | 34 | 2 | 0 | 1 | 0 | 0 | 0 | 47 | 13 | 40 | **1.7x** | 40 | 1.7x a |
| 8 | Q12 | 0.20 | 2 | 36 | 2 | 0 | 0 | 0 | 2 | 16 | 30 | 12 | 39 | **1.6x** | 37 | 1.6x |
| 9 | Q13 | 2.26 | 15 | 0 | 14 | 4 | 10 | 19 | 0 | 0 | 2 | 35 | 39 | **1.6x** | 24 | 1.3x |
| 10 | Q21 | 0.60 | 27 | 11 | 1 | 0 | 0 | 11 | 0 | 17 | 13 | 21 | 38 | **1.6x** | 36 | 1.6x |
| 11 | Q10 | 0.50 | 18 | 15 | 2 | 0 | 0 | 11 | 1 | 0 | 23 | 30 | 36 | **1.6x** | 33 | 1.5x |
| 12 | Q20 | 0.20 | 11 | 0 | 21 | 2 | 0 | 0 | 0 | 48 | 9 | 10 | 31 | **1.5x** | 24 | 1.3x |
| 13 | Q17 | 1.40 | 26 | 0 | 4 | 0 | 0 | 6 | 0 | 5 | 25 | 33 | 31 | **1.4x** | 30 | 1.4x a |
| 14 | Q11 | 0.09 | 11 | 0 | 14 | 0 | 3 | 4 | 0 | 39 | 10 | 19 | 28 | **1.4x** | 1 | 1.0x |
| 15 | Q14 | 0.20 | 5 | 12 | 6 | 0 | 1 | 22 | 0 | 0 | 33 | 20 | 23 | **1.3x** | 17 | 1.2x |
| 16 | Q9 | 0.61 | 9 | 0 | 11 | 0 | 1 | 26 | 0 | 18 | 6 | 29 | 21 | **1.3x** | 8 | 1.1x |
| 17 | Q2 | 0.69 | 7 | 0 | 9 | 2 | 0 | 8 | 0 | 26 | 6 | 41 | 17 | **1.2x** | 12 | 1.1x |
| 18 | Q3 | 0.38 | 11 | 2 | 2 | 0 | 1 | 8 | 0 | 54 | 7 | 14 | 16 | **1.2x** | 9 | 1.1x |
| 19 | Q7 | 0.44 | 11 | 0 | 4 | 0 | 0 | 1 | 0 | 71 | 6 | 7 | 15 | **1.2x** | 1 | 1.0x |
| 20 | Q4 | 0.19 | 7 | 4 | 2 | 0 | 0 | 0 | 15 | 47 | 11 | 14 | 14 | **1.2x** | 6 | 1.1x |
| 21 | Q5 | 0.41 | 9 | 0 | 4 | 0 | 0 | 2 | 1 | 66 | 8 | 11 | 12 | **1.1x** | 1 | 1.0x |
| 22 | Q8 | 0.14 | 6 | 1 | 2 | 0 | 0 | 0 | 0 | 80 | 4 | 6 | 9 | **1.1x** | 2 | 1.0x |

### 9.3 TPC-H SF1, serial, ranked by N

| # | query | s | deform | page qual | expr | func | trans | hash | sort | index | visib. | rest | N % | N bound | B % | B bound |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | Q1 | 6.92 | 21 | 0 | 45 | 0 | 17 | 2 | 0 | 0 | 5 | 10 | 84 | **6.1x** | 84 | 6.1x a |
| 2 | Q19 | 0.15 | 20 | 0 | 52 | 0 | 0 | 0 | 0 | 17 | 8 | 3 | 73 | **3.6x** | 70 | 3.3x |
| 3 | Q22 | 0.31 | 26 | 0 | 41 | 11 | 0 | 1 | 1 | 12 | 5 | 4 | 67 | **3.0x** | 65 | 2.9x a |
| 4 | Q16 | 0.78 | 11 | 0 | 42 | 1 | 1 | 6 | 14 | 7 | 0 | 18 | 54 | **2.2x** | 22 | 1.3x |
| 5 | Q21 | 3.27 | 32 | 16 | 2 | 0 | 0 | 8 | 0 | 3 | 15 | 24 | 49 | **2.0x** | 47 | 1.9x |
| 6 | Q15 | 24.79 | 31 | 0 | 15 | 46 | 1 | 0 | 0 | 0 | 4 | 4 | 46 | **1.9x** | 46 | 1.9x a |
| 7 | Q6 | 0.56 | 3 | 38 | 2 | 0 | 1 | 0 | 0 | 0 | 48 | 10 | 43 | **1.7x** | 43 | 1.7x a |
| 8 | Q18 | 2.53 | 23 | 0 | 11 | 0 | 7 | 21 | 0 | 0 | 13 | 24 | 41 | **1.7x** | 39 | 1.6x a |
| 9 | Q13 | 2.04 | 12 | 0 | 16 | 6 | 10 | 18 | 0 | 1 | 2 | 36 | 38 | **1.6x** | 23 | 1.3x |
| 10 | Q3 | 1.24 | 26 | 7 | 2 | 0 | 0 | 17 | 0 | 0 | 21 | 25 | 36 | **1.6x** | 34 | 1.5x |
| 11 | Q10 | 1.26 | 17 | 15 | 2 | 0 | 0 | 11 | 1 | 0 | 21 | 32 | 35 | **1.5x** | 32 | 1.5x |
| 12 | Q17 | 1.45 | 29 | 0 | 4 | 0 | 0 | 6 | 0 | 4 | 22 | 36 | 33 | **1.5x** | 32 | 1.5x a |
| 13 | Q20 | 0.20 | 11 | 0 | 20 | 2 | 1 | 2 | 0 | 49 | 8 | 8 | 32 | **1.5x** | 23 | 1.3x |
| 14 | Q12 | 1.28 | 10 | 19 | 2 | 0 | 0 | 24 | 1 | 0 | 17 | 27 | 31 | **1.4x** | 29 | 1.4x |
| 15 | Q11 | 0.09 | 6 | 0 | 16 | 0 | 3 | 5 | 1 | 30 | 9 | 30 | 25 | **1.3x** | 1 | 1.0x |
| 16 | Q14 | 0.60 | 4 | 14 | 4 | 0 | 2 | 9 | 0 | 0 | 42 | 26 | 24 | **1.3x** | 18 | 1.2x |
| 17 | Q9 | 1.82 | 10 | 0 | 12 | 0 | 1 | 13 | 0 | 27 | 6 | 31 | 24 | **1.3x** | 9 | 1.1x |
| 18 | Q2 | 0.42 | 11 | 0 | 12 | 1 | 0 | 8 | 0 | 25 | 8 | 35 | 23 | **1.3x** | 15 | 1.2x |
| 19 | Q4 | 0.61 | 7 | 9 | 3 | 0 | 0 | 0 | 5 | 51 | 15 | 10 | 19 | **1.2x** | 11 | 1.1x |
| 20 | Q7 | 1.28 | 11 | 0 | 4 | 0 | 0 | 0 | 1 | 72 | 7 | 7 | 14 | **1.2x** | 1 | 1.0x |
| 21 | Q5 | 0.91 | 8 | 0 | 4 | 0 | 0 | 2 | 0 | 67 | 10 | 10 | 12 | **1.1x** | 2 | 1.0x |
| 22 | Q8 | 0.36 | 6 | 1 | 2 | 0 | 1 | 3 | 0 | 65 | 6 | 17 | 9 | **1.1x** | 4 | 1.0x |

### 9.4 TPC-DS SF0.25, 16 slowest queries, default parallelism, ranked by N

| # | query | s | deform | page qual | expr | func | trans | hash | sort | index | visib. | rest | N % | N bound | B % | B bound |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | Q41 | 1.23 | 60 | 0 | 26 | 1 | 0 | 0 | 0 | 0 | 9 | 4 | 86 | **7.4x** | 86 | 7.4x a |
| 2 | Q74 | 8.92 | 2 | 0 | 57 | 0 | 0 | 0 | 1 | 5 | 1 | 34 | 60 | **2.5x** | 1 | 1.0x |
| 3 | Q59 | 0.88 | 10 | 0 | 35 | 0 | 12 | 6 | 0 | 0 | 4 | 32 | 58 | **2.4x** | 10 | 1.1x |
| 4 | Q4 | 3.94 | 9 | 0 | 27 | 0 | 11 | 8 | 0 | 0 | 2 | 43 | 47 | **1.9x** | 9 | 1.1x |
| 5 | Q11 | 1.92 | 12 | 0 | 22 | 0 | 2 | 9 | 1 | 0 | 2 | 52 | 36 | **1.6x** | 12 | 1.1x |
| 6 | Q95 | 1.29 | 3 | 0 | 30 | 0 | 0 | 8 | 1 | 4 | 2 | 52 | 33 | **1.5x** | 3 | 1.0x |
| 7 | Q31 | 0.85 | 12 | 0 | 15 | 0 | 3 | 11 | 0 | 0 | 6 | 54 | 29 | **1.4x** | 12 | 1.1x |
| 8 | Q64 | 0.22 | 16 | 0 | 7 | 0 | 0 | 5 | 9 | 25 | 7 | 29 | 24 | **1.3x** | 9 | 1.1x |
| 9 | Q39 | 0.81 | 7 | 0 | 12 | 0 | 4 | 12 | 0 | 0 | 9 | 55 | 24 | **1.3x** | 7 | 1.1x |
| 10 | Q35 | 0.74 | 5 | 0 | 17 | 0 | 0 | 3 | 3 | 3 | 6 | 63 | 22 | **1.3x** | 5 | 1.1x |
| 11 | Q67 | 1.59 | 7 | 0 | 13 | 0 | 2 | 12 | 35 | 10 | 1 | 20 | 22 | **1.3x** | 2 | 1.0x |
| 12 | Q47 | 0.96 | 7 | 0 | 13 | 0 | 0 | 1 | 28 | 13 | 2 | 35 | 21 | **1.3x** | 3 | 1.0x |
| 13 | Q23 | 2.58 | 12 | 0 | 6 | 2 | 2 | 9 | 0 | 37 | 3 | 29 | 19 | **1.2x** | 9 | 1.1x |
| 14 | Q14 | 9.59 | 9 | 0 | 6 | 0 | 0 | 2 | 1 | 47 | 6 | 30 | 15 | **1.2x** | 5 | 1.1x a |
| 15 | Q78 | 0.75 | 8 | 0 | 7 | 0 | 0 | 1 | 11 | 24 | 3 | 46 | 15 | **1.2x** | 8 | 1.1x |
| 16 | Q72 | 1.88 | 1 | 0 | 1 | 0 | 0 | 1 | 0 | 85 | 2 | 11 | 2 | **1.0x** | 1 | 1.0x |

### 9.5 TPC-DS SF0.25, serial, ranked by N

| # | query | s | deform | page qual | expr | func | trans | hash | sort | index | visib. | rest | N % | N bound | B % | B bound |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | Q41 | 1.52 | 55 | 0 | 28 | 2 | 0 | 0 | 0 | 0 | 9 | 6 | 83 | **5.8x** | 83 | 5.8x a |
| 2 | Q74 | 10.94 | 2 | 0 | 58 | 0 | 1 | 0 | 0 | 5 | 0 | 32 | 61 | **2.6x** | 1 | 1.0x |
| 3 | Q59 | 1.80 | 12 | 0 | 34 | 0 | 11 | 6 | 0 | 0 | 3 | 34 | 56 | **2.3x** | 12 | 1.1x |
| 4 | Q4 | 4.20 | 10 | 0 | 31 | 0 | 10 | 7 | 1 | 0 | 2 | 39 | 51 | **2.1x** | 10 | 1.1x |
| 5 | Q11 | 2.09 | 11 | 0 | 25 | 0 | 2 | 9 | 0 | 0 | 2 | 50 | 38 | **1.6x** | 11 | 1.1x |
| 6 | Q95 | 2.47 | 4 | 0 | 27 | 0 | 0 | 7 | 0 | 4 | 2 | 56 | 30 | **1.4x** | 4 | 1.0x |
| 7 | Q31 | 1.08 | 14 | 0 | 11 | 0 | 4 | 11 | 0 | 0 | 3 | 58 | 28 | **1.4x** | 14 | 1.2x |
| 8 | Q23 | 4.15 | 12 | 0 | 10 | 2 | 3 | 13 | 16 | 0 | 3 | 41 | 24 | **1.3x** | 11 | 1.1x |
| 9 | Q35 | 0.36 | 14 | 3 | 6 | 0 | 0 | 7 | 0 | 6 | 12 | 51 | 24 | **1.3x** | 17 | 1.2x |
| 10 | Q39 | 2.60 | 7 | 0 | 12 | 0 | 4 | 13 | 0 | 0 | 6 | 57 | 23 | **1.3x** | 7 | 1.1x |
| 11 | Q64 | 1.05 | 16 | 0 | 6 | 0 | 1 | 12 | 11 | 6 | 6 | 42 | 23 | **1.3x** | 13 | 1.2x |
| 12 | Q47 | 2.22 | 9 | 0 | 12 | 1 | 1 | 1 | 32 | 13 | 2 | 29 | 22 | **1.3x** | 4 | 1.0x |
| 13 | Q14 | 10.06 | 11 | 0 | 8 | 0 | 0 | 2 | 1 | 50 | 7 | 21 | 19 | **1.2x** | 6 | 1.1x a |
| 14 | Q78 | 1.94 | 7 | 0 | 6 | 0 | 0 | 1 | 26 | 26 | 2 | 31 | 14 | **1.2x** | 8 | 1.1x |
| 15 | Q72 | 0.22 | 13 | 0 | 1 | 0 | 0 | 4 | 0 | 29 | 6 | 47 | 14 | **1.2x** | 12 | 1.1x |
| 16 | Q67 | 4.22 | 6 | 0 | 6 | 0 | 1 | 9 | 37 | 10 | 2 | 29 | 14 | **1.2x** | 2 | 1.0x |

Q72 changes plan and runs much faster serially (0.2 s against 1.9 s); Q35 also runs faster serially.

### 9.6 What the benchmarks say

Shares weighted by the wall time of each query:

| set | deform | page qual | expr | func | trans | hash | sort | index | visib. | rest | N | B |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| TPC-H, default (18.6 s) | 22 | 2 | 14 | 15 | 3 | 8 | 1 | 9 | 8 | 18 | 41 = 1.7x | 36 = 1.6x |
| TPC-H, default, without Q1 and Q15 | 17 | 3 | 10 | 1 | 3 | 12 | 1 | 15 | 11 | 26 | 34 = 1.5x | 26 = 1.4x |
| TPC-H, serial (52.9 s) | 24 | 3 | 16 | 22 | 3 | 5 | 0 | 6 | 8 | 13 | 47 = 1.9x | 44 = 1.8x |
| TPC-DS top 16, default (38.1 s) | 9 | 0 | 24 | 0 | 2 | 4 | 3 | 21 | 3 | 34 | 35 = 1.5x | 8 = 1.1x |
| the same without Q14 and Q74 | 11 | 0 | 17 | 0 | 4 | 7 | 5 | 16 | 3 | 36 | 33 = 1.5x | 12 = 1.1x |
| TPC-DS top 16, serial (50.9 s) | 9 | 0 | 24 | 0 | 2 | 5 | 7 | 14 | 4 | 34 | 36 = 1.6x | 8 = 1.1x |

1. **TPC-H gains, TPC-DS hardly does.** A perfect scan-level JIT is worth at most 1.6x on the TPC-H total and 1.1x on the slow
   TPC-DS queries. Q1 is the only TPC-H query above 3x, apart from the 0.1 s queries Q19 and Q22.
2. In TPC-DS, expression time sits in **join predicates**, not in scans. Q74 spends 77 % in `nlJoinStream.pairMatches`: a nested loop
   over a CTE store comparing `customer_id` strings. Q4, Q11 and Q95 have similar loops. A scan kernel does not touch
   them; a kernel for "one outer row against a block of materialised inner rows" would (section 10, row 11).
3. TPC-DS time is otherwise index work (Q14, Q72, Q23), sorting (Q67, Q47) and row plumbing: `projectOp.Next`,
   `joinOp.nextLazy`, `ownComputedValue`, `rowChunk.take`.
4. TPC-H Q3, Q4, Q5, Q7 and Q8 are 47-80 % index work with default parallelism. The hot part is comparing numeric keys in the btree
   (`PGCompareNumeric`), which the JIT does not address.
5. Q15 is 46 % *func*: `to_date('1996-01-01', ...)` is evaluated for every row of lineitem, because it is a stable function and not
   folded in the scan qual. Folding it once per execution would nearly halve the largest TPC-H query, without a JIT.
   `exprFoldable` (executor/exprnode.go:1222) has no FuncCall arm. PG does not fold a stable function in a scan filter either, so
   this would go beyond PG; its rules for errors and settings are in the comment of `foldConstant`.
6. IN lists over strings are most of the expression time in Q16 (34 %) and Q22 (32 %) and go through the interpreter (`evalInExpr`).
   A hashed or slab-level IN is a pure-Go gain.
7. Visibility and line pointers are 47 % of Q6, 33 % of Q14, 30 % of Q12 and 23-25 % of Q10 and Q17: as much as or more than what the JIT can
   save there. A direct Go loop for all-visible pages is the best companion to the JIT.

**Would the JIT trigger at all?** By goopg's estimates and the default `jit_above_cost = 100000`: 11 TPC-H queries exceed it (Q1, Q3, Q6, Q9, Q10,
Q12, Q14, Q15, Q17, Q18, Q21); Q19, Q22, Q16 and Q13, which rank high above, do not. Only 12 of 99 TPC-DS SF0.25
queries do (Q4, Q6, Q9, Q10, Q11, Q23, Q28, Q31, Q35, Q41, Q88, Q95); Q74 (30511) and Q59 (62384) do not. Most of these
queries run for 0.1-2 s, so compile time (tens of milliseconds per module is usual for LLVM; not measured here) is a real cost.
One shared compilation per statement, and a cache across executions, matter more than in PG.

### 9.7 Synthetic queries (secondary)

Setup: worktree build, port 5533 under the cgroup cap, default settings. `li`: 2 M rows shaped like
lineitem, 38462 pages (52 rows/page), numeric money columns. `wide`: 2 M rows, 33 columns (integers, one text at
position 11, bigint, two float8), 48781 pages (41 rows/page). Everything cached and all-visible. 8 s CPU profile per
query, `max_parallel_workers_per_gather = 0` unless noted. The machine was busy (load 5-14): trust the shares, not
the times. Each sample is counted once, by the first matching frame from the leaf.

| query | shape |
|---|---|
| Q1 | TPC-H Q1: 8 aggregates, group by two char(1), 96 % of rows pass |
| Q6 | TPC-H Q6: 5 conjuncts, 1.8 % pass |
| W1 | `count(*) where c30 = 7 and c29 < 10 and c28 <> 3` (late columns), 0.3 % pass |
| W2 | `sum(c1), sum(c5+c6), sum(c30*2), max(c29) where c21 > 3`, 83 % pass |
| F1 | `sum(f1*f2), avg(f1+1.5)` on float8 |
| G1 | `sum(int), count(*)` group by an integer, 10000 groups |
| J1 | hash join with a filtered 200 k table, sum(numeric) |
| ST | full sort by numeric, integer |
| C0 | `count(*)` |

Shares of CPU in %:

| | Q1 | Q1, 4 workers | Q6 | W1 | W2 | F1 | G1 | J1 | ST | C0 |
|---|---|---|---|---|---|---|---|---|---|---|
| deform into Datums | 25.0 | 30.8 | 3.1 | 0.4 | 35.7 | 38.8 | 15.5 | 14.0 | 2.6 | 8.1 |
| page qual (deform + compare on the page) | 0 | 0 | 49.7 | 61.4 | 0 | 0 | 0 | 0.5 | 0 | 0 |
| expressions | 45.4 | 42.5 | 1.4 | 0 | 33.6 | 51.2 | 15.4 | 22.4 | 0.2 | 1.2 |
| aggregate transition | 16.6 | 13.1 | 0.5 | 0 | 15.9 | 5.1 | 18.3 | 1.4 | 0 | 11.0 |
| group key + lookup / hash probe | 5.6 | 5.1 | 0 | 0 | 0 | 0 | 4.6 | 11.0 | 0 | 0 |
| visibility + line pointers | 2.4 | 2.8 | 35.2 | 28.3 | 7.8 | 0.4 | 12.0 | 16.5 | 1.6 | 40.2 |
| sort comparison | 0 | 0 | 0 | 0 | 0 | 0 | 4.1 | 0 | 73.3 | 0 |
| everything else | 5.0 | 5.7 | 10.1 | 9.9 | 7.0 | 4.5 | 30.1 | 34.2 | 22.3 | 39.5 |
| wall time, ns per input row (approx.) | 1140 | 220 | 94 | 120 | 475 | 4650 | 210 | 205 | 2750 | 70 |

Details:

- Page qual splits into walking offsets (`locate`: 19 % of Q6, **44 % of W1**) and load + compare (`step`: 25 % and
  12.5 %).
- Deforming in Q1: numeric decode 4 %, name-switched types (date, char) 5 %, skipped runs 3 %, the loop itself 12 %.
  In W2 skipping unread columns is 15 % and clearing Datums 5 %.
- Expressions in Q1: 13 % is `fastNumericArith`, i.e. real arithmetic with scale alignment; most of the rest is
  dispatch and copying of 48-byte Datums.
- F1: `floatTextDatum` + `PGFloatOut` + `parseNumeric`, `math/big` and allocation dominate both deform and expressions.
- "Everything else" in G1, J1 and C0 is mostly `Next` plumbing between operators, plus sort and GC in G1.

cgo cost, measured with a small benchmark in the scratch directory (Ryzen 7 5700X, go1.26): empty call **22 ns**; a
call through a function pointer, with page + offset slice + output slice arguments, that loads, stores and sums one
int64 from each of 60 tuples: **52 ns** in total, so under 1 ns per row.

Upper bounds (Amdahl, native part made free):

| what is native | Q1 | Q6 | W1 | W2 |
|---|---|---|---|---|
| deform only, as in `jit_tuple_deforming` | 1.3x | 1.03x | 1.0x | 1.6x |
| page qual + deform | 1.3x | 2.1x | 2.6x | 1.6x |
| the same + expressions | 3.4x | 2.2x | 2.6x | 3.3x |
| the same + transitions and grouping | 13x | 2.2x | 2.6x | 6.8x |
| the same + line pointer / visibility loop | 20x | 9.9x | 10x | 14x |

These are ceilings, not forecasts: they ignore compile time, native run time and the cost of building Datums for what
remains in Go. They show that only the *fused* forms pay.

## 10. Judgement: what can move as a whole batch

Rules for any kernel:

- One call per page (40-60 tuples here) or per larger batch; never per row.
- Arguments: page pointer, `vis` pointer and count, a pointer-free constants block, pointer-free output (selection
  vector, `int64` columns, null bytes, scales, status). Reuse the buffers; allocate them in Go or C, but keep no Go
  address in C after return. The constants block must not contain Go pointers (text constants go inline).
- No Datum arrays: `Buf` is a Go pointer field. Go fills Datums from the columns, only for rows that survive.
- Unknown cases are a per-row status `redo in Go`, with exactly the meaning of `pageUnknown`.
- Assert the layout of `visibleTuple` at compile time.

| # | loop | verdict | what stops or limits it |
|---|---|---|---|
| 1 | page qual over a page (`pageQualJudges`) | **first step** | small and self-contained: replace by one call after `preparePage` that yields a selection. Numeric compare needs the base-10000 decoder; text needs C collation and bpchar padding rules |
| 2 | filter + extraction of the read set into columns | **second step** | the row interface: Go still builds a Datum row per `Next`. Pays where columns are skipped, few rows pass, or the consumer is native. Missing values, TOAST, compressed, user types: redo in Go |
| 3 | scan + filter + expressions + ungrouped aggregate | **largest gain** (W2, Q6, F1) | needs plan-shape detection (aggregate directly over the scan, perhaps with a Project) and a compact native state; overflow of the int64 lane and scale changes leave to Go; instrumentation of fused nodes |
| 4 | the same with GROUP BY | good (Q1, G1) | Go maps and `groupRuntime`. Let native code return group *numbers* from its own table of pointer-free keys and keep the state in arrays; stop at a full table so that Go can spill |
| 5 | visibility and line pointers | useful, but not JIT | nothing is query-specific. First make the Go loop direct for all-visible pages. Non-trivial xmin/xmax must stay in Go (CLOG, subtransactions, SSI) |
| 6 | bitmap heap scan | follows from 1-2 | same `preparePage`; recheck and lossy pages; smaller batches |
| 7 | hash join probe | later | hash table of Go rows; only key extraction and hashing batch well, which needs a batched probe side |
| 8 | projection above other operators | no | input arrives one row at a time as Datums with Go pointers. Needs a batch interface between operators |
| 9 | sort comparison | no | per-call callback. Use normalised keys in Go |
| 10 | index scan, parameterised nested loop inner, filterOp over a join | no | batches of one |
| 11 | join filter of a plain nested loop over a materialised inner side (`nlJoinStream.pairMatches`) | **the TPC-DS kernel** (Q74, parts of Q4, Q11, Q95) | the inner rows are Datums with Go pointers. Copy the key columns once into a pointer-free column block at build time, then one call per outer row and block returns the matches. Equality on strings (bpchar rules, deterministic collation) and integers first; the rest of the filter stays in Go. A Go loop over the same block would already gain much of this |

Differences from PG that the design has to accept or solve:

- PG's unit is a function per expression and per deform, called per tuple. The same decomposition cannot win here.
  "Functions" in EXPLAIN will count kernels.
- PG falls back to C functions for any operator (it calls `fcinfo`). goopg cannot call back into Go cheaply, so a
  kernel either covers an expression completely or its conjunct stays in Go. Splitting a qual is allowed only at the
  *leading* conjuncts (section 1.5), since errors and evaluation order are visible.
- Numeric is the common type in TPC-H and TPC-DS. PG's JIT leaves it to `numeric_mul`; goopg's int64 lane makes it
  inline integer arithmetic with overflow checks. Most of the Q1 gain depends on reproducing `numericMul`, `numericAdd` and
  their result scales exactly.
- Floats: computing in `double` is what PG does. goopg's text round trip is exact for a stored value, but its arithmetic
  runs through its own conversion. Native results have to be compared with PG, not only with today's goopg.
- Part of the gain is available in plain Go: cached offsets for leading fixed-width columns, an integer arithmetic arm,
  aggregates resolved to an opcode at build time, a direct loop over line pointers. Do these first or at least
  measure the JIT against them, or the JIT gets credit for removing avoidable overhead.

Recommended order: (a) the GUC and EXPLAIN plumbing with flags computed at executor start; (b) kernel 1+2 inside
`seqScanOp`, behind `jit_expressions` and `jit_tuple_deforming`; (c) kernel 3, then 4, chosen where
`aggregateBorrowsScanRows` holds; (d) the nested loop filter kernel (row 11), without which TPC-DS will not move; (e) bitmap heap
scans. For a judgement on TPC-H and TPC-DS, the pure-Go items of section 9.6 (stable functions folded once, IN lists, line pointer
loop) are worth about as much as the kernels and should be reported separately from the JIT. Each kernel has the existing Go path as its oracle for differential
tests, with a switch like `pageQualDisabled`.
