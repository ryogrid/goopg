# Reference: how PostgreSQL 18.3 JIT works

Source of truth: the read-only tree at `postgres/` (PG 18.3). This note only describes what PostgreSQL does; it
proposes nothing for goopg. Target of interest is x86-64 Linux; code for other platforms is mentioned only when it
explains something that is *absent* on x86-64.

Citations use short names:

| Short name | Path under `postgres/` |
|---|---|
| `jit.c`, `jit.h` | `src/backend/jit/jit.c`, `src/include/jit/jit.h` |
| `README` | `src/backend/jit/README` |
| `llvmjit.c`, `llvmjit_expr.c`, `llvmjit_deform.c`, `llvmjit_types.c`, `llvmjit_inline.cpp`, `llvmjit_error.cpp`, `llvmjit_wrap.cpp` | `src/backend/jit/llvm/…` |
| `llvmjit.h`, `llvmjit_emit.h`, `llvmjit_backport.h` | `src/include/jit/…` |
| `interp.c` | `src/backend/executor/execExprInterp.c` |
| `execExpr.c`, `execExpr.h` | `src/backend/executor/execExpr.c`, `src/include/executor/execExpr.h` |
| `execMain.c`, `execUtils.c`, `execParallel.c`, `execTuples.c`, `execGrouping.c`, `nodeValuesscan.c` | `src/backend/executor/…` |
| `planner.c` | `src/backend/optimizer/plan/planner.c` |
| `explain.c` | `src/backend/commands/explain.c` |
| `guc_tables.c` | `src/backend/utils/misc/guc_tables.c` |
| `pgss.c` | `contrib/pg_stat_statements/pg_stat_statements.c` |

Statements marked **(inference)** are conclusions from the code, not something the source says.

**Oracle caveat.** The PG 18.3 build in this repository was configured with `--enable-cassert --enable-tap-tests` and
*without* `--with-llvm` (`postgres/config.log:7`; `USE_LLVM` is undefined in `src/include/pg_config.h:714`). It has no
`llvmjit.so`. On it `pg_jit_available()` is false and no `JIT:` block is ever printed. `EXPLAIN` output with JIT
cannot be checked against that oracle; it needs a separate `--with-llvm` build (LLVM >= 14 plus clang,
`config/llvm.m4:28,36`).

---

## 1. Control flow

### 1.1 Overview

```
standard_planner      cost vs. GUCs -> PlannedStmt.jitFlags        planner.c:586-609
InitPlan (execMain)   estate->es_jit_flags = plannedstmt->jitFlags execMain.c:249
ExecInitNode ...      build ExprState steps, then ExecReadyExpr()  execExpr.c:902
  jit_compile_expr    gates + lazy provider load                   jit.c:151
    llvm_compile_expr IR for this expression appended to the
                      context's open module                        llvmjit_expr.c:78
                      evalfunc = ExecRunCompiledExpr               llvmjit_expr.c:2964
  else                ExecReadyInterpretedExpr()                   interp.c:242
first ExecEvalExpr    ExecRunCompiledExpr                          llvmjit_expr.c:2986
    llvm_get_function llvm_compile_module: inline, optimise, add
                      to ORC; symbol lookup emits machine code     llvmjit.c:362,709
    evalfunc = func   later calls go straight to machine code      llvmjit_expr.c:3000
FreeExecutorState     jit_release_context(es_jit)                  execUtils.c:212-216
or resowner release   ResOwnerReleaseJitContext                    llvmjit.c:1279
```

### 1.2 Planning

The decision is taken once, at the end of `standard_planner`, from the total cost of the *top plan node*
(`planner.c:586-609`):

| Condition | Flag |
|---|---|
| `jit_enabled && jit_above_cost >= 0 && total_cost > jit_above_cost` | `PGJIT_PERFORM` |
| (only then) `jit_optimize_above_cost >= 0 && total_cost > jit_optimize_above_cost` | `PGJIT_OPT3` |
| (only then) `jit_inline_above_cost >= 0 && total_cost > jit_inline_above_cost` | `PGJIT_INLINE` |
| (only then) `jit_expressions` | `PGJIT_EXPR` |
| (only then) `jit_tuple_deforming` | `PGJIT_DEFORM` |

Facts that follow:

- Comparison is strict `>`. With `jit_above_cost = 0` a plan of cost exactly 0 is not JITed. `-1` disables.
- Provider availability is **not** consulted at plan time. A server without the library still sets the flags.
- The flags are stored in `PlannedStmt.jitFlags` (`plannodes.h:79-80`) and are a serialised node field
  (out/read/copyfuncs). Cached and generic plans keep the plan-time decision (`doc/src/sgml/jit.sgml:125-130`).
- Granularity is the whole query. There is no per-node or per-expression cost decision and no execution-count trigger.
  The README explains why (`README:284-295`).

Flag values (`jit.h:19-24`): `NONE 0`, `PERFORM 1<<0`, `OPT3 1<<1`, `INLINE 1<<2`, `EXPR 1<<3`, `DEFORM 1<<4`.

### 1.3 Executor start: which expressions reach the JIT

Every `ExprState` is finished by the static `ExecReadyExpr` (`execExpr.c:902`):

```c
if (jit_compile_expr(state)) return;
ExecReadyInterpretedExpr(state);
```

Its callers are all builders of step programs:

| Line in `execExpr.c` | Builder |
|---|---|
| 168 | `ExecInitExpr` (also behind `ExecInitCheck`) |
| 205 | `ExecInitExprWithParams` (parent is always NULL, so never JITed) |
| 297 | `ExecInitQual` |
| 509 | `ExecBuildProjectionInfo` |
| 748 | `ExecBuildUpdateProjection` |
| 1720 | per-element sub-expression of `ArrayCoerceExpr` (a separate function) |
| 4010 | `ExecBuildAggTrans` |
| 4277 | `ExecBuildHash32FromAttrs` |
| 4450 | `ExecBuildHash32Expr` |
| 4605 | `ExecBuildGroupingEqual` |
| 4741 | `ExecBuildParamSetEqual` (Memoize) |

`jit_compile_expr` (`jit.c:151-178`) returns false, in this order, when:

1. `state->parent == NULL`. Without a PlanState there is no EState to own the context; one-off contexts would live to
   end of transaction (`jit.c:153-161`).
2. `es_jit_flags` lacks `PGJIT_PERFORM`.
3. `es_jit_flags` lacks `PGJIT_EXPR`.
4. `provider_init()` is false (this also covers `jit = off` at run time).

Otherwise it returns the provider's answer. `llvm_compile_expr` always returns true (`llvmjit_expr.c:2974`): **no step
type and no expression is refused**. Fallback to the interpreter is only ever decided by the four gates above.

Because of gate 3, `jit_tuple_deforming` has no effect without `jit_expressions`: a deform function is only generated
from inside an expression's `EEOP_*_FETCHSOME` step (`llvmjit_expr.c:402-412`).

Expressions with a NULL parent, hence interpreted always: PL/pgSQL simple expressions and casts
(`src/pl/plpgsql/src/pl_exec.c:6176,8112`), COPY defaults (`commands/copyfrom.c:1791`), `ALTER TABLE` rewrite
expressions (`commands/tablecmds.c:6216`), constant folding (`optimizer/util/clauses.c:5001`), partition bound tests,
domain checks from the type cache (`typcache.c:1381`), logical replication defaults, and everything using
`ExecPrepareExpr/Qual/Check` (e.g. `execExpr.c:793-802`).

Two deliberate exclusions inside plans:

- **ValuesScan.** Rows without subplans are built with parent NULL at run time (`nodeValuesscan.c:118-128`). Rows with
  subplans keep the parent but have `es_jit_flags` temporarily set to `PGJIT_NONE` (`nodeValuesscan.c:300-313`); the
  subplans themselves can still be JITed.
- **Tuple hash tables.** `BuildTupleHashTable` passes the parent only if `metacxt != tablecxt`, otherwise functions
  would outlive or be regenerated with each table reset (`execGrouping.c:233-250`).

Interpreter preparation is skipped entirely for JITed expressions: `ExecReadyInterpretedExpr` is not called, so
opcodes stay enum values (not computed-goto addresses) and the `ExecJust*` fast paths (`interp.c:278-428`) are not
selected. `ExecEvalStepOp` hides the difference (`interp.c:2960-2979`) and is what the JIT uses
(`llvmjit_expr.c:317`). The interpreter's fast paths for trivial 2-5 step programs therefore never compete with JIT
code: with JIT on, even a lone `CONST; DONE` program becomes a compiled function.

### 1.4 Compile, emission, execution

- `llvm_compile_expr` runs inside `ExecInitNode`, i.e. in `ExecutorStart`. It creates the JIT context on first use and
  stores it in `es_jit` (`llvmjit_expr.c:143-150`). It only builds IR.
- All expressions initialised before the first evaluation share one LLVM module; the first evaluation of *any* of them
  optimises and emits the whole module (`README:121-124`). An expression initialised after that opens a new module
  (`llvmjit.c:323-330`).
- `ExecRunCompiledExpr` (`llvmjit_expr.c:2985-3003`) does the schema check `CheckExprStillValid` (`interp.c:2307`),
  fetches the function pointer, overwrites `state->evalfunc`, and calls it. The schema check is thus performed exactly
  once, as in the interpreter (`interp.c:2287-2300`).
- Plain `EXPLAIN` runs `ExecutorStart`, so IR **is** generated and functions are counted, but nothing is evaluated, so
  no optimisation or emission takes place (inference from the above; the block appears without a `Timing` line).

### 1.5 Release

- Normal end: `FreeExecutorState` calls `jit_release_context` *after* shutting down ExprContexts and *before* deleting
  the query memory context (`execUtils.c:200-229`).
- Error/abort: the context was registered with `CurrentResourceOwner` when it was created (`llvmjit.c:239-241`).
  Release phase is `RESOURCE_RELEASE_BEFORE_LOCKS`, priority `RELEASE_PRIO_JIT_CONTEXTS` = 500, after buffer pins
  (200), relcache refs (300) and DSMs (400) (`llvmjit.c:120-127`, `resowner.h:62-68`). The callback clears
  `context->resowner` and calls `jit_release_context` (`llvmjit.c:1279-1285`).
- `jit_release_context` calls the provider's `release_context` and then `pfree`s the context (`jit.c:136-143`), which
  lives in `TopMemoryContext` (`llvmjit.c:235`).

`CopyErrorData` copies even constant strings (file, function, domain) because they may point into inlined JIT code
that is unloaded at transaction cleanup (`src/backend/utils/error/elog.c:1768-1780`).

### 1.6 Parallel query

- The leader passes `es_jit_flags` in the fixed DSM state (`execParallel.c:79,758`); the worker overwrites
  `plannedstmt->jitFlags` before `ExecutorStart` (`execParallel.c:1466`). Each worker is a process: it loads the
  provider, builds IR, optimises and emits **its own copy**. Nothing compiled is shared.
- Instrumentation: a `SharedJitInstrumentation` array (`jit.h:51-55`) is placed in the DSM (key
  `PARALLEL_KEY_JIT_INSTRUMENTATION`, `execParallel.c:66`) only when `es_instrument` is set **and** `es_jit_flags !=
  PGJIT_NONE` (`execParallel.c:707,721,799,816`).
- A worker writes its slot after `ExecutorFinish` and before `ExecutorEnd`, and only if it created a context
  (`execParallel.c:1516-1525`); unused slots stay zero.
- At `ExecParallelCleanup` the leader adds all slots into `estate->es_jit_worker_instr` and keeps the per-worker copy
  in `planstate->worker_jit_instrument` (`execParallel.c:1115-1149,1216-1219`). That planstate is the child of Gather
  / Gather Merge (`nodeGather.c:166`, `nodeGatherMerge.c:210`).

---

## 2. Provider interface and load/failure semantics

### 2.1 Interface

A provider is a shared library exporting `_PG_jit_provider_init`, which fills three callbacks (`jit.h:65-79`,
`llvmjit.c:150-156`):

| Callback | LLVM implementation | Called from |
|---|---|---|
| `void reset_after_error(void)` | `llvm_reset_after_error` | `jit_reset_after_error`, called in PostgresMain's error recovery after `AbortCurrentTransaction` (`src/backend/tcop/postgres.c:4469`) |
| `void release_context(JitContext *)` | `llvm_release_context` | `jit_release_context` |
| `bool compile_expr(ExprState *)` | `llvm_compile_expr` | `jit_compile_expr` |

Context *creation* is not part of the interface; providers create it on demand (`README:98-104`). `JitContext` holds
only `flags` and `instr` (`jit.h:57-63`); providers embed it as first member.

### 2.2 `provider_init` (`jit.c:66-120`)

Per-backend state: `provider_successfully_loaded`, `provider_failed_loading`.

| Step | Result |
|---|---|
| `!jit_enabled` | false, **no state cached**; turning `jit` on later still works |
| `provider_failed_loading` | false, no retry for the session |
| `provider_successfully_loaded` | true |
| file `<pkglibdir>/<jit_provider>.so` does not exist | `DEBUG1`, set failed flag, false. **No error or warning** |
| file exists | set failed flag *first*, then `load_external_function(path, "_PG_jit_provider_init", true, NULL)` |
| load fails (missing dependency, bad magic, missing symbol) | **ERROR** raised to the user once; the failed flag stays set, so later queries silently run interpreted |
| load works | init called, success flag set, failed flag cleared, `DEBUG1` |

So a missing library equals silent interpretation; a broken library is one ERROR per session, then silent
interpretation. The error comes in the middle of `ExecutorStart` of whichever query first tried (or from
`pg_jit_available()`). The path is built directly from `pkglib_path`; the documentation's "normal library search path"
(`jit.sgml:266`) is not what the code does.

`jit_reset_after_error` and `jit_release_context` call the provider only if it was successfully loaded
(`jit.c:129,139`).

### 2.3 Failures after the provider is loaded

There is no "compile failed, use the interpreter" path:

- `ERROR` from session setup, type loading, optimisation, module addition or symbol lookup aborts the query
  (`llvmjit.c:396,412,699,794,1006,1013,…`). `llvm_session_initialized` is set only at the end (`llvmjit.c:909`), so
  initialisation is retried by the next query.
- LLVM out-of-memory and LLVM "fatal errors" are `FATAL`: the session ends (section 3.7).
- Inliner infrastructure failures are `FATAL` (section 6.5), except a missing `postgres.index.bc`, which quietly
  disables inlining.

---

## 3. LLVM session, contexts, modules

### 3.1 Objects and lifetimes

| Object | Lifetime | Where |
|---|---|---|
| `llvm_context` (`LLVMContextRef`) | shared by all JIT contexts, periodically replaced | `llvmjit.c:94` |
| `llvm_types_module` (parsed `llvmjit_types.bc`) and the `Type*`/`Struct*` globals | tied to `llvm_context` | `llvmjit.c:56-82,995` |
| `llvm_ts_context` (ORC thread-safe context) | process | `llvmjit.c:98,898` |
| `llvm_opt0_orc`, `llvm_opt3_orc` (two LLJIT instances) | process | `llvmjit.c:99-100` |
| `LLVMJitContext` | one per EState | `llvmjit.h:43-71` |
| `LLVMModuleRef` "pg" | open until first evaluation, then owned by LLJIT | `llvmjit.c:327,788` |
| `LLVMJitHandle` {lljit, resource tracker} | one per emitted module | `llvmjit.c:48-52` |

`LLVMJitContext.llvm_context` (`llvmjit.h:58`) is declared but never assigned or read in the tree. Modules are created
in `llvm_context`, while the thread-safe module wrapper is created with the separate `llvm_ts_context`
(`llvmjit.c:327,777,898`).

### 3.2 Session initialisation (`llvmjit.c:824-912`)

Runs once per backend, on the first context creation:

1. Initialise native target, asm printer, asm parser.
2. Create `llvm_context`; `llvm_create_types()` parses `<pkglibdir>/llvmjit_types.bc` eagerly.
3. Take triple and data layout from that clang-produced module (`llvm_set_target`, `:976`), so they match the C
   compiler.
4. Host CPU name and feature string (`:873-876`) go into both target machines: generated code uses every feature of
   the running CPU.
5. Two target machines: `LLVMCodeGenLevelNone` (opt0) and `LLVMCodeGenLevelAggressive` (opt3), default relocation,
   JIT-default code model.
6. `LLVMLoadLibraryPermanently(NULL)` makes the main binary's symbols visible.
7. One LLJIT per target machine; `on_proc_exit(llvm_shutdown)`.

Each LLJIT (`:1212-1262`) has an RTDyld object layer with the stock section memory manager on x86-64 (the backported
one is aarch64-only, `llvmjit_backport.h`), optional GDB and perf listeners (3.8), a WARNING-level error reporter
(`:1164-1169`), and two symbol generators on the main JITDylib: the process's dynamic symbols, then a custom generator
that understands `pgextern.<module>.<function>` (`:1048-1153`).

### 3.3 LLVMContext reuse (`LLVMJIT_LLVM_CONTEXT_REUSE_MAX` = 100)

Inlining leaks types into the LLVMContext, so it is replaced now and then (`llvmjit.c:159-171`).
`llvm_recreate_llvm_context`, called at each JIT context creation (`:231`):

- if any `LLVMJitContext` is in use: only increment the counter;
- else if counter <= 100: increment;
- else: reset the inliner's module/summary caches (they hold modules of the old context), dispose, create a new
  LLVMContext, set counter to 0, and re-parse the types module.

Replacement therefore happens at roughly every 102nd query that uses JIT, and is postponed without limit while some
JIT context is alive (e.g. an open cursor). `:45,173-212`.

### 3.4 Module and function naming

- `llvm_mutable_module` opens a module and assigns `module_generation = llvm_generation++` (backend-wide counter)
  (`llvmjit.c:315-333`).
- `llvm_expand_funcname` returns `"%s_%zu_%d"` = basename, module generation, per-context counter (`:351-354`), e.g.
  `evalexpr_0_1`, `deform_0_2`. Underscores are used because GDB truncates names at dots.
- It also increments `created_functions` (`:345`). Hence EXPLAIN's `Functions` counts `evalexpr` **and** `deform`
  functions, not inlined ones.
- `evalexpr` functions have external linkage (they must be found by lookup); `deform` functions are internal so they
  can be inlined into their only caller (`llvmjit_expr.c:164`, `llvmjit_deform.c:142`).
- Deform functions are not deduplicated: each FETCHSOME step gets its own.

### 3.5 `llvm_compile_module` (`llvmjit.c:708-819`)

1. Choose LLJIT: opt3 if `PGJIT_OPT3`, else opt0.
2. If `PGJIT_INLINE`: `llvm_inline(module)`; time goes to `inlining_counter`.
3. `jit_dump_bitcode`: write `<pid>.<generation>.bc` to the current directory (the data directory).
4. `llvm_optimize_module`; time goes to `optimization_counter`.
5. `jit_dump_bitcode`: write `<pid>.<generation>.optimized.bc`.
6. Create a resource tracker, wrap the module, add it to LLJIT. This does not emit code. Time goes to
   `emission_counter`.
7. Append the handle in `TopMemoryContext`; mark `compiled = true`.
8. `DEBUG1`: `time to inline: %.3fs, opt: %.3fs, emit: %.3fs`.

Passes used (`:602-703`):

| Flags | LLVM >= 17 (new pass manager) | LLVM 14-16 (legacy) |
|---|---|---|
| neither | `default<O0>,mem2reg` | level 0: function pass mem2reg; module pass always-inliner |
| `INLINE` only | `default<O0>,mem2reg,inline` | as above plus function-inlining pass |
| `OPT3` | `default<O3>` | level 3, function + module pipelines, inliner threshold 512 |

Common to LLVM >= 17: inliner threshold 512 is set for all three (`:694`), and in assert builds the verifier runs
after each pass (`:690-692`). `mem2reg` is kept even at O0 because the generators rely on allocas (`:633`).
`default<O0>` contains the always-inline pass (`:680`).

"Not optimised" therefore means O0 IR passes *and* codegen level None. Note that INLINE without OPT3 is possible (the
thresholds are independent) but gets only the inliner and no scalar clean-up.

### 3.6 Lazy emission and lookup

`llvm_get_function` (`llvmjit.c:361-415`) compiles the pending module if any, then looks the symbol up through every
handle of the context. The first lookup in a module makes LLJIT generate code for the **whole** module, so lookup time
is added to `emission_counter` (`:398-406`). A lookup error is an ERROR; not found in any handle is `failed to JIT:
%s`.

One detail: the loop searches handles in creation order, and a lookup error on an early handle raises at once instead
of trying the next (`:393-396`). It works because all handles of one context share one LLJIT and one main JITDylib.

### 3.7 Fatal-on-OOM sections and errors

LLVM code is entered only between `llvm_enter_fatal_on_oom()` and `llvm_leave_fatal_on_oom()`
(`llvmjit_error.cpp:54-79`), a depth counter that installs three handlers at depth 0->1: C++ `std::new_handler`, LLVM
bad-alloc handler, LLVM fatal-error handler. All raise **FATAL**, SQLSTATE `ERRCODE_OUT_OF_MEMORY`, since an `ERROR`
longjmp through LLVM would corrupt its state:

| Handler | Message | Detail |
|---|---|---|
| system new | `out of memory` | `while in LLVM` |
| LLVM bad alloc | `out of memory` | `While in LLVM: %s` |
| LLVM fatal | `fatal llvm error: %s` | — |

- Sections: `llvm_compile_expr` (whole body, `llvmjit_expr.c:135,2968`), the first-call lookup (`:2993-2996`), and
  `llvm_release_context` (`llvmjit.c:271,306`). They do **not** cover running generated code.
- An ordinary `ereport(ERROR)` in a section (for instance a syscache failure in `fmgr_symbol`) longjmps out; the depth
  counter is reset only at the top level (`llvm_reset_after_error`, `llvmjit_error.cpp:95-105`), not in subtransaction
  handlers.
- Process exit: `llvm_release_context` does nothing beyond the use count if `proc_exit_inprogress`
  (`llvmjit.c:268-269`). `llvm_shutdown` returns at once when the exit began inside a fatal section; otherwise it
  PANICs if any context is still in use and disposes both LLJITs so that profiling data is written (`:914-952`).

### 3.8 Resource release, debugging, signals

- Release: dispose an un-emitted module; for each handle remove and release the resource tracker (this unmaps the
  code) and clear dead entries of the ORC string pool, otherwise memory leaks (`llvmjit.c:273-304`).
- `jit_debugging_support` / `jit_profiling_support` are read when the object layer is created, i.e. once per session
  (`:1186-1203`), which is why they are backend-start GUCs. If LLVM lacks the listener they are silently ignored.
- **Cancel/timeouts.** There is no `CHECK_FOR_INTERRUPTS`, `HOLD_INTERRUPTS` or `PG_TRY` in `src/backend/jit` or
  `src/include/jit`. Signal handlers only set flags, so a cancel, `statement_timeout` or terminate that arrives during
  IR generation, optimisation or emission takes effect only at the next interrupt check in ordinary executor code
  (inference). Generated code has no checks of its own either; it relies on checks in executor nodes and called C
  functions, as the interpreter does.
- Compilation is synchronous in the backend. There is no background compilation and no cache across executions,
  because the code embeds absolute pointers to per-execution memory (`README:225-243`).

---

## 4. Tuple deforming

`slot_compile_deform(context, desc, ops, natts)` (`llvmjit_deform.c:33-764`) generates `void deform_G_N(TupleTableSlot
*slot)`.

### 4.1 When it is used

In a FETCHSOME step (`llvmjit_expr.c:342-440`):

1. Load `slot->tts_nvalid`; if `nvalid >= last_var` (unsigned 16-bit compare) go to the next step.
2. If the slot type is fixed and known, the descriptor is known, and `PGJIT_DEFORM` is set: generate a deform function
   and call it.
3. If not, or if the generator returned NULL: call the C function `slot_getsomeattrs_int(slot, last_var)`.

`fixed`, `kind`, `known_desc` come from `ExecComputeSlotInfo` (`execExpr.c:3063-3159`): the parent's scan/inner/outer
slot ops must be declared fixed. A known virtual slot produces no FETCHSOME step at all (`:3154-3156`).

The generator returns NULL for `TTSOpsVirtual` and any unknown slot type; supported are `TTSOpsHeapTuple`,
`TTSOpsBufferHeapTuple`, `TTSOpsMinimalTuple` (`llvmjit_deform.c:93-100`). Heap and buffer-heap share one path.

### 4.2 Compile-time analysis

**Guaranteed columns** (`:107-130`). `guaranteed_column_number` is the highest attribute, over the *whole* descriptor
and not just the first `natts`, with

`attnullability == ATTNULLABLE_VALID && !atthasmissing && !attisdropped`.

Such a column must be physically present in every tuple, so all columns before it are too. `ATTNULLABLE_VALID` means a
*validated* NOT NULL constraint; `UNKNOWN` ('u') and `INVALID` ('i', i.e. `NOT VALID`) do not count
(`src/include/access/tupdesc.h:83-87`). Transient descriptors (join outputs etc.) normally carry no constraint
information, so there every column is treated as nullable.

**Alignment tracking**, two variables updated as columns are generated:

- `known_alignment`: < 0 unknown; otherwise either the exact offset or a value the offset is known to be a multiple
  of.
- `attguaranteedalign`: true while `known_alignment` is the *exact constant offset* of the current column. Starts true
  with offset 0.

`attcacheoff` is neither read nor written by generated code. The constant offsets are its compile-time replacement,
and need no run-time "slow" flag.

### 4.3 Generated control flow

Blocks: `entry`, `adjust_unavail_cols`, `find_startblock`, `outblock`, `deadblock`, and for each attribute N
`block.attr.N.{attcheckattno, start, attisnull, attcheckalign, align, store}` (`:146-155,300-315`).

**entry** (`:168-298`): load `tts_values`, `tts_isnull`, addresses of `tts_flags`, `tts_nvalid`, slot `off`; load
`tuple->t_data`, `t_infomask`, `t_infomask2`; `hasnulls = infomask & HEAP_HASNULL`; `maxatt = infomask2 &
HEAP_NATTS_MASK`; `t_hoff` is **zero**-extended (as a signed byte an offset > 127 would be negative); `tupdata_base =
tuple + hoff`; running offset `v_offp` (an alloca) starts from the slot's saved `off`. A minimal tuple works
identically because the slot's `minhdr.t_data` points `MINIMAL_TUPLE_OFFSET` before the tuple
(`src/include/executor/tuptable.h:292-298`).

**Missing attributes** (`:317-357`). If `natts-1 <= guaranteed_column_number` nothing is generated. Otherwise, if
`maxatt < natts`, call `slot_getmissingattrs(slot, maxatt, natts)`, which fills columns `[maxatt, natts)` from the
descriptor's missing values, or NULL (`execTuples.c:2057-2085`). This happens *before* physical deforming, the
opposite of the interpreter's order (`execTuples.c:2100-2111`); the result is the same as the physical part stops at
`maxatt`.

**nvalid jump** (`:359-388`). A `switch` on `tts_nvalid` (0..natts-1) enters at `attcheckattno` of the first column
not yet deformed; default is `unreachable` (the caller already tested `nvalid < last_var`). Each function thus
supports resuming at any column, with compile-time knowledge valid for each entry point.

**Per attribute** (`:394-742`):

1. *attcheckattno*: attribute 0 resets the offset to 0 (the slot's `off` may be stale). If `attnum >
   guaranteed_column_number`, test `attnum >= maxatt` and leave to `outblock`; else no test.
2. *start*: if the column is not `ATTNULLABLE_VALID`, compute `hasnulls && !(t_bits[attnum>>3] & (1 << (attnum &
   7)))`. The bitmap byte is loaded even when the tuple has no bitmap; its value is then ignored. If null: store
   isnull=1, value=0 and go to the next column's *attcheckattno* (or out). After a nullable column `attguaranteedalign
   = false`.
3. *attcheckalign / align*: alignment code is generated only if `attalignby > 1` and (`known_alignment < 0` or
   `known_alignment != TYPEALIGN(alignto, known_alignment)`).
   - varlena (`attlen == -1`): peek at the byte at the current offset. Zero means pad byte or the first byte of an
     aligned 4-byte header: align. Non-zero means a 1-byte header or an already aligned 4-byte header: do not align.
     Clears `attguaranteedalign`.
   - others: always align, `(off + a-1) & ~(a-1)`.
   - if `known_alignment >= 0` it is rounded up at compile time.
4. *store*: if `attguaranteedalign`, store the constant offset into `v_offp` so that LLVM can fold it despite the many
   entry edges (`:588-598`).
5. Knowledge for the *next* column (`:600-635`):

   | Current column | `known_alignment` | `attguaranteedalign` |
   |---|---|---|
   | `attlen < 0` | -1 | false |
   | NOT NULL, exact offset known | `+= attlen` | stays true |
   | NOT NULL, `attlen % alignto == 0` | `alignto` | false |
   | otherwise (nullable, or odd-sized) | -1 | false |

6. Store isnull = 0, then the value (`:649-681`):
   - by value: load `attlen*8` bits, **sign-extend** to 64 bits, store. Sign extension matters: it was zero extension
     until commit `ceb51d09b`, which made Datums differ from interpreted deforming and caused "could not find
     memoization table entry" errors (`doc/src/sgml/release-18.sgml:2356-2368`). It matches `fetch_att`
     (`src/include/access/tupmacs.h:53-76`).
   - by reference: store the address inside the tuple (no copy).
7. Advance (`:683-727`): fixed length adds the constant; varlena calls `varsize_any` (marked read-only and
   always-inline); cstring (`attlen == -2`) calls `strlen` + 1. If the offset is still exactly known, store the
   constant instead.

**outblock** (`:745-759`): `tts_nvalid = natts` (even if the tuple had fewer columns; the missing ones were filled
above), save the offset truncated to 32 bits, set `TTS_FLAG_SLOW`, return. The slow flag is **always** set, so an
interpreted deform that resumes this slot does not use or set `attcacheoff` (rationale is inference). In
`slot_deform_heap_tuple` it is set only when needed (`execTuples.c:1199-1207`).

### 4.4 What the gain consists of

Removed relative to the interpreter: the loop and per-column descriptor loads; null tests for NOT NULL columns; natts
tests for guaranteed columns; alignment where provable; `attlen`/`attbyval` dispatch; offset arithmetic for the
leading run of NOT NULL fixed-width columns. The `natts` limit is the exact `last_var` of the step. Not removed: work for unneeded columns
before `last_var` (they are still deformed and stored), and the `nvalid` switch.

---

## 5. Expression steps

### 5.1 Function shape

`Datum evalexpr_G_N(ExprState *state, ExprContext *econtext, bool *isnull)`, type taken from
`ExecInterpExprStillValid` (`llvmjit_expr.c:162-166`), i.e. the `ExprStateEvalFunc` signature, so callers cannot tell
compiled from interpreted.

Entry block (`:170-297`): addresses of `state->resvalue/resnull`, load `state->parent`; load the six slot pointers
(scan, inner, outer, old, new, result); for each slot load `tts_values` and `tts_isnull`; load
`econtext->ecxt_aggvalues/aggnulls`.

**These loads are unconditional in the IR although slots are often NULL.** For example an outer-only expression has
NULL inner, old and new slots. The code is safe only because unused loads are dropped by LLVM's instruction selection
or optimiser (inference; the source has no comment). A generator that emits each load literally would dereference
NULL.

Then there is one basic block `b.op.N.start` per step (`:299-305`), each ending with a branch to the next step or its
jump target. Steps communicate through memory exactly as in the interpreter: `op->resvalue` / `op->resnull` are
absolute addresses embedded as constants (`l_ptr_const`, `:319-320`), as are `fcinfo`, `op`, `anynull`, memory
contexts and callback pointers. Values are **not** kept in SSA registers across steps by the generator; at O3 LLVM may
forward stores to loads within the function.

### 5.2 Calling SQL functions (`BuildV1Call`, `:3005-3051`)

1. Target from `llvm_function_reference` (`llvmjit.c:539-597`) using `fmgr_symbol(fn_oid)`
   (`src/backend/utils/fmgr/fmgr.c:281`):

   | Function kind | Reference |
   |---|---|
   | internal language | symbol `<prosrc>`: direct call, inlinable |
   | C language | symbol `pgextern.<probin>.<prosrc>`: direct call, inlinable |
   | SECURITY DEFINER, has `proconfig`, or fmgr hook wants it | symbol `fmgr_security_definer` |
   | SQL language | symbol `fmgr_sql` |
   | anything else (PLs) | no name: a private constant global `pgoidextern.<oid>` holding `fn_addr` (indirect call) |

2. `fcinfo->isnull = false`.
3. Call with the single `fcinfo` argument (V1 convention).
4. Load `fcinfo->isnull`.
5. Two `llvm.lifetime.end` calls, for `fcinfo->args` and `fcinfo->isnull`. They tell LLVM those stores need not
   survive, which lets argument passing through memory disappear after inlining.

Arguments were written into `fcinfo->args[i]` by preceding steps, whose `resvalue`/`resnull` point there.

### 5.3 Complete step table

O = open-coded in IR. O+F = open-coded control flow around a call to the SQL function. O+H = open-coded plus a call to
a C helper. H = the whole step is one call to a C helper `f(state, op[, econtext])` via `build_EvalXFunc`
(`:3057-3084`), which checks the parameter count. P = call through a function pointer constant taken from the step.
Order follows `execExpr.h:66-297`; lines are in `llvmjit_expr.c`.

| Step(s) `EEOP_…` | Kind | Line | Notes |
|---|---|---|---|
| `DONE_RETURN` | O | 324 | load state resvalue/resnull, store `*isnull`, return |
| `DONE_NO_RETURN` | O | 338 | return 0; `*isnull` not written |
| `INNER/OUTER/SCAN/OLD/NEW_FETCHSOME` | O+H | 342 | nvalid test; JIT deform or `slot_getsomeattrs_int` |
| `INNER/OUTER/SCAN/OLD/NEW_VAR` | O | 442 | copy from slot arrays |
| `INNER/OUTER/SCAN/OLD/NEW_SYSVAR` | H | 490 | `ExecEvalSysVar(…, econtext, slot)` |
| `WHOLEROW` | H | 516 | `ExecEvalWholeRowVar` |
| `ASSIGN_INNER/OUTER/SCAN/OLD/NEW_VAR` | O | 522 | slot array to result slot array |
| `ASSIGN_TMP` | O | 587 | state resvalue to result slot |
| `ASSIGN_TMP_MAKE_RO` | O+H | 588 | if not null, `MakeExpandedObjectReadOnlyInternal`; when null the value is not stored (interpreter stores it) |
| `CONST` | O | 648 | Datum embedded as an immediate |
| `FUNCEXPR` | O+F | 663 | |
| `FUNCEXPR_STRICT`, `_STRICT_1`, `_STRICT_2` | O+F | 664 | resnull=1 first, then unrolled null checks, one block per argument |
| `FUNCEXPR_FUSAGE` | H | 751 | `ExecEvalFuncExprFusage` |
| `FUNCEXPR_STRICT_FUSAGE` | H | 758 | `ExecEvalFuncExprStrictFusage` |
| `BOOL_AND_STEP_FIRST`, `_STEP`, `_STEP_LAST` | O | 769 | one shared implementation (5.4) |
| `BOOL_OR_STEP_FIRST`, `_STEP`, `_STEP_LAST` | O | 860 | true test is `value == 1` |
| `BOOL_NOT_STEP` | O | 945 | `value == 0`; resnull untouched |
| `QUAL` | O | 970 | null or false: result (0, not null), jump |
| `JUMP` | O | 1007 | |
| `JUMP_IF_NULL`, `JUMP_IF_NOT_NULL`, `JUMP_IF_NOT_TRUE` | O | 1013, 1029, 1046 | |
| `NULLTEST_ISNULL`, `NULLTEST_ISNOTNULL` | O | 1072, 1091 | `select` |
| `NULLTEST_ROWISNULL`, `NULLTEST_ROWISNOTNULL` | H | 1110, 1116 | `ExecEvalRowNull`, `ExecEvalRowNotNull` |
| `BOOLTEST_IS_TRUE`, `_IS_NOT_TRUE`, `_IS_FALSE`, `_IS_NOT_FALSE` | O | 1122 | |
| `PARAM_EXEC` | H | 1187 | `ExecEvalParamExec` (may run an initplan) |
| `PARAM_EXTERN` | H | 1193 | `ExecEvalParamExtern` |
| `PARAM_CALLBACK` | P | 1199 | `op->d.cparam.paramfunc` |
| `PARAM_SET` | H | 1219 | `ExecEvalParamSet` |
| `CASE_TESTVAL` | O | 1274 | through constant pointers |
| `CASE_TESTVAL_EXT` | O | 1295 | from econtext |
| `MAKE_READONLY` | O+H | 1317 | `MakeExpandedObjectReadOnlyInternal` if not null |
| `IOCOERCE` | O+F | 1364 | output function, phi, input function; skips a strict input function on NULL |
| `IOCOERCE_SAFE` | H | 1500 | `ExecEvalCoerceViaIOSafe` |
| `DISTINCT`, `NOT_DISTINCT` | O+F | 1506 | both null / one null / compare; `DISTINCT` inverts the equality result |
| `NULLIF` | O+F | 1606 | optional make-read-only of arg 0; equality test is `== 1` |
| `SQLVALUEFUNCTION` | H | 1708 | `ExecEvalSQLValueFunction` |
| `CURRENTOFEXPR` | H | 1714 | `ExecEvalCurrentOfExpr` (always errors) |
| `NEXTVALUEEXPR` | H | 1720 | `ExecEvalNextValueExpr` |
| `RETURNINGEXPR` | O | 1726 | tests a `state->flags` bit (OLD/NEW row absent): NULL and jump |
| `ARRAYEXPR` | H | 1765 | `ExecEvalArrayExpr` |
| `ARRAYCOERCE` | H | 1771 | `ExecEvalArrayCoerce`; its element expression is a separate ExprState |
| `ROW` | H | 1777 | `ExecEvalRow` |
| `ROWCOMPARE_STEP` | O+F | 1783 | null check only if the function is strict; NULL goes to `jumpnull`, non-zero to `jumpdone` |
| `ROWCOMPARE_FINAL` | O | 1879 | truncates to signed 32 bits before comparing with 0 |
| `MINMAX` | H | 1932 | `ExecEvalMinMax` |
| `FIELDSELECT` | H | 1938 | `ExecEvalFieldSelect` |
| `FIELDSTORE_DEFORM`, `FIELDSTORE_FORM` | H | 1944, 1950 | `ExecEvalFieldStoreDeForm`, `ExecEvalFieldStoreForm` |
| `SBSREF_SUBSCRIPTS` | P | 1225 | bool result: next step or `jumpdone` |
| `SBSREF_OLD`, `SBSREF_ASSIGN`, `SBSREF_FETCH` | P | 1252 | `op->d.sbsref.subscriptfunc` |
| `DOMAIN_TESTVAL`, `DOMAIN_TESTVAL_EXT` | O | 1956, 1977 | like the CASE variants |
| `DOMAIN_NOTNULL`, `DOMAIN_CHECK` | H | 2001, 2007 | `ExecEvalConstraintNotNull`, `ExecEvalConstraintCheck` |
| `HASHDATUM_SET_INITVAL` | O | 2013 | |
| `HASHDATUM_FIRST`, `_FIRST_STRICT`, `_NEXT32`, `_NEXT32_STRICT` | O+F | 2025 | section 5.6 |
| `CONVERT_ROWTYPE` | H | 2223 | `ExecEvalConvertRowtype` |
| `SCALARARRAYOP` | H | 2229 | `ExecEvalScalarArrayOp` |
| `HASHED_SCALARARRAYOP` | H | 2235 | `ExecEvalHashedScalarArrayOp` |
| `XMLEXPR` | H | 2241 | `ExecEvalXmlExpr` |
| `JSON_CONSTRUCTOR`, `IS_JSON` | H | 2247, 2253 | `ExecEvalJsonConstructor`, `ExecEvalJsonIsPredicate` |
| `JSONEXPR_PATH` | O+H | 2259 | `ExecEvalJsonExprPath` returns a step number; a `switch` maps it to empty / error / coercion, default `jump_end` |
| `JSONEXPR_COERCION`, `JSONEXPR_COERCION_FINISH` | H | 2353, 2360 | `ExecEvalJsonCoercion`, `ExecEvalJsonCoercionFinish` |
| `AGGREF` | O | 2367 | from `ecxt_aggvalues[aggno]` |
| `GROUPING_FUNC` | H | 2387 | `ExecEvalGroupingFunc` |
| `WINDOW_FUNC` | O | 2393 | `wfuncno` is loaded from memory at run time: it is assigned after the expression is compiled |
| `MERGE_SUPPORT_FUNC` | H | 2423 | `ExecEvalMergeSupportFunc` |
| `SUBPLAN` | H | 2429 | `ExecEvalSubPlan` |
| `AGG_STRICT_DESERIALIZE`, `AGG_DESERIALIZE` | O+F | 2435 | in the per-tuple context; strict NULL goes to `jumpnull` |
| `AGG_STRICT_INPUT_CHECK_ARGS`, `_ARGS_1`, `_NULLS` | O | 2488 | unrolled null checks over `NullableDatum[]` or `bool[]` |
| `AGG_PLAIN_PERGROUP_NULLCHECK` | O | 2558 | `all_pergroups[setoff] == NULL` jumps (group spilled) |
| `AGG_PLAIN_TRANS_{INIT_STRICT,STRICT,}_{BYVAL,BYREF}` (6 steps) | O+F+H | 2595 | section 5.5 |
| `AGG_PRESORTED_DISTINCT_SINGLE`, `_MULTI` | O+H | 2883, 2907 | `ExecEvalPreOrderedDistinctSingle/Multi`; false goes to `jumpdistinct` |
| `AGG_ORDERED_TRANS_DATUM`, `_TUPLE` | H | 2931, 2937 | `ExecEvalAggOrderedTransDatum/Tuple` |
| `LAST` | — | 2943 | not a real step; asserts |

The C helpers are the *same* functions the interpreter calls; that is why they are exported from `interp.c`
(`interp.c:40-46`). Every one must be listed in `referenced_functions[]` (`llvmjit_types.c:136-184`), from which the
JIT takes its LLVM type and attributes; a missing name is `function %s not in llvmjit_types.c`.

### 5.4 NULL and strictness

- `isnull` is stored as an i8 bool; tests are `== 1` or `== 0`. Function-return bools are i1 and are converted
  (`TypeStorageBool` vs `TypeParamBool`, `llvmjit_types.c:119-129`).
- Strict function: `resnull` is set true up front, each argument is checked in order, any NULL skips to the next step
  with `resvalue` unchanged (`llvmjit_expr.c:694-737`). `nargs == 0` is `ERROR: argumentless strict functions are
  pointless`.
- AND/OR: FIRST clears `anynull`; a NULL input sets `anynull`; a deciding input jumps to `jumpdone`; at the end of
  **every** step (not only LAST, unlike the interpreter) `anynull` is tested, and if set the result becomes NULL with
  value 0. The next step overwrites it, so only the last matters (`:764-943`).
- "Unchanged resvalue on NULL" holds in several steps, so the Datum of a NULL result is not always 0, as in the
  interpreter.

### 5.5 Aggregate transition (`:2595-2881`)

`pergroup = &aggstate->all_pergroups[setoff][transno]`; `all_pergroups` is loaded at run time from the AggState,
setoff and transno are constants.

1. `INIT_STRICT`: if `pergroup->noTransValue`, call `ExecAggInitGroup(aggstate, pertrans, pergroup, aggcontext)`,
   which copies argument 1 as the first transition value (`interp.c:5616`), then next step.
2. `INIT_STRICT` and `STRICT`: if `transValueIsNull`, next step (no call).
3. Set `aggstate->curaggcontext`, `current_set`, `curpertrans`, needed by `AggCheckCallContext`/`AggGetAggref` in
   transition functions.
4. Switch `CurrentMemoryContext` to the per-tuple context (an open-coded load and store of the global variable,
   `llvmjit_emit.h:235-247`).
5. Copy `transValue/transValueIsNull` to `fcinfo->args[0]`; call.
6. BYREF only: compare the returned Datum with the *current* `transValue`. If equal (transfn updated in place), just
   store. Otherwise call `ExecAggCopyTransValue` (`interp.c:5669`), which copies the new value to `curaggcontext`, or
   adopts an expanded object already there, and frees the old one. The comparison ignores nullness, which is safe
   because NULL is stored as value 0 (`interp.c:5897-5904`).
7. Store the new value and null flag; restore the memory context.

Argument evaluation, FILTER, strict input checks and DESERIALIZE are ordinary earlier steps built by
`ExecBuildAggTrans`. The loop over grouping sets is unrolled in the step program itself, one TRANS step per set.

If a transition function raises ERROR in step 5, `CurrentMemoryContext` is not restored by generated code; error
recovery resets it, as in C.

### 5.6 Hash steps (`:2013-2221`)

32-bit hashes in a 64-bit Datum:

| Step | NULL input | Non-NULL input |
|---|---|---|
| `SET_INITVAL` | — | result = constant |
| `FIRST` | 0 | `h(x)` |
| `FIRST_STRICT` | result NULL (value 0), jump `jumpdone` | `h(x)` |
| `NEXT32` | `rotl32(prev,1)` | `rotl32(prev,1) ^ h(x)` |
| `NEXT32_STRICT` | result NULL (value 0), jump `jumpdone` | `rotl32(prev,1) ^ h(x)` |

`prev` is read from `op->d.hashdatum.iresult->value`. Rotation is done in 64 bits: `((p << 1) & 0xffffffff) | (p >>
31)`, correct only while the upper 32 bits of `p` are zero. Non-strict NEXT32 rotates before the null check, strict
after it, only to avoid wasted work. The hash function must have exactly one argument (`ERROR: incorrect number of
function arguments`). In the NEXT32 steps the interpreter truncates `h(x)` to uint32, whereas the JIT XORs the full
Datum; it relies on hash functions returning `UInt32GetDatum`.

---

## 6. Inlining (`llvmjit_inline.cpp`)

"Inlining" here means importing the *definitions* of called functions from installed bitcode into the module; the
actual inline decision is then LLVM's inline pass.

### 6.1 Build-time artefacts

- Every backend `.c` file is also compiled by clang to bitcode (`-flto=thin -emit-llvm`) and installed in
  `$pkglibdir/bitcode/postgres/…`; a ThinLTO index over them is `$pkglibdir/bitcode/postgres.index.bc`
  (`src/Makefile.global.in:1096,1119-1125`, `README:203-219`).
- Extensions do the same via PGXS: `bitcode/<ext>/` and `<ext>.index.bc`.
- `llvmjit_types.bc` is installed directly in `$pkglibdir`, as it is not an inlining source.

### 6.2 Plan (`llvm_build_inline_plan`, `:182-374`)

- Search path starts with `$libdir/postgres`; if its index is absent, return with no inlining.
- Worklist = all declarations without body in the module, except intrinsics, each with cost limit `inline_initial_cost
  = 150` instructions.
- For each symbol: split `pgextern.mod.fn`; add the module's index to its search path (only `$libdir/` modules,
  `:803`); find candidates by GUID; skip if not importable or if the summary's instruction count exceeds the limit;
  load the module lazily; check `function_inlinable`; check the summed instruction count against the limit; record the
  function and its dependencies for import.
- A symbol rejected for size may be reconsidered later with a higher limit (`allowReconsidering`).

### 6.3 `function_inlinable` (`:571-761`) rejects a function if

- it is interposable, available-externally, or `noinline`;
- it references a thread-local variable;
- it references a file-local variable that is not constant (it would get out of sync). Constant static variables are
  cloned at a cost of 5 instructions each. Externally visible variables are only referenced;
- a static function it calls is itself not inlinable (recursive, with limit `threshold * 0.5`).

External functions it calls go to the worklist with half the limit (`inline_cost_decay_factor = 0.5`), unless that is
< 5.

### 6.4 Execution (`:380-463`)

Definitions are moved with `llvm::IRMover`; imported external functions get `available_externally` linkage (usable for
inlining, never emitted, the call otherwise resolves to the real function). For `pgextern.…` names a small forwarding
function with an always-inline call is made (`:850-873`). Debug info is stripped. The cached module is *moved out* of
the cache when used (`:392-393`), so it is read from disk again by the next query that inlines from it; summaries stay
cached until the LLVMContext is replaced.

### 6.5 Errors

`FATAL` for unreadable or unparsable bitcode, metadata that cannot be materialised, a value not found again, IRMover
failure, or a corrupt index (`:286,298,409,461,495,498,599,613,667,786`). A missing index is silent.

### 6.6 Attribute compatibility

LLVM only inlines a callee whose target features are compatible with the caller, so generated functions copy the
attributes of `AttributeTemplate`, a function compiled by clang with the server's flags (`llvmjit_types.c:74-86`,
`llvmjit.c:516-534`). 18.3 includes a fix for inlining having silently failed with LLVM >= 17
(`doc/src/sgml/release-18.sgml:1586-1590`).

---

## 7. Observable behaviour

### 7.1 GUCs (`guc_tables.c:2022-2098, 3959-3990, 4916-4925`)

| Name | Type | Default | Range | Context | Group | Flags |
|---|---|---|---|---|---|---|
| `jit` | bool | `on` | | `PGC_USERSET` | `QUERY_TUNING_OTHER` | `GUC_EXPLAIN` |
| `jit_above_cost` | real | 100000 | -1 .. DBL_MAX | `PGC_USERSET` | `QUERY_TUNING_COST` | `GUC_EXPLAIN` |
| `jit_optimize_above_cost` | real | 500000 | -1 .. DBL_MAX | `PGC_USERSET` | `QUERY_TUNING_COST` | `GUC_EXPLAIN` |
| `jit_inline_above_cost` | real | 500000 | -1 .. DBL_MAX | `PGC_USERSET` | `QUERY_TUNING_COST` | `GUC_EXPLAIN` |
| `jit_expressions` | bool | `on` | | `PGC_USERSET` | `DEVELOPER_OPTIONS` | `GUC_NOT_IN_SAMPLE` |
| `jit_tuple_deforming` | bool | `on` | | `PGC_USERSET` | `DEVELOPER_OPTIONS` | `GUC_NOT_IN_SAMPLE` |
| `jit_dump_bitcode` | bool | `off` | | `PGC_SUSET` | `DEVELOPER_OPTIONS` | `GUC_NOT_IN_SAMPLE` |
| `jit_debugging_support` | bool | `off` | | `PGC_SU_BACKEND` | `DEVELOPER_OPTIONS` | `GUC_NOT_IN_SAMPLE` |
| `jit_profiling_support` | bool | `off` | | `PGC_SU_BACKEND` | `DEVELOPER_OPTIONS` | `GUC_NOT_IN_SAMPLE` |
| `jit_provider` | string | `llvmjit` | | `PGC_POSTMASTER` | `CLIENT_CONN_PRELOAD` | `GUC_SUPERUSER_ONLY` |

Descriptions (`pg_settings.short_desc` / `extra_desc`):

| Name | short_desc | extra_desc |
|---|---|---|
| `jit` | Allow JIT compilation. | |
| `jit_above_cost` | Perform JIT compilation if query is more expensive. | -1 disables JIT compilation. |
| `jit_optimize_above_cost` | Optimize JIT-compiled functions if query is more expensive. | -1 disables optimization. |
| `jit_inline_above_cost` | Perform JIT inlining if query is more expensive. | -1 disables inlining. |
| `jit_expressions` | Allow JIT compilation of expressions. | |
| `jit_tuple_deforming` | Allow JIT compilation of tuple deforming. | |
| `jit_dump_bitcode` | Write out LLVM bitcode to facilitate JIT debugging. | |
| `jit_debugging_support` | Register JIT-compiled functions with debugger. | |
| `jit_profiling_support` | Register JIT-compiled functions with perf profiler. | |
| `jit_provider` | JIT provider to use. | |

All exist, with these values, also in builds without LLVM: the table entries have no `#ifdef`, and no check hook tests
for the provider.

Expected errors (`src/test/modules/unsafe_tests/expected/guc_privs.out:49-54,452-455`): `parameter
"jit_debugging_support" cannot be set after connection start`, `parameter "jit_provider" cannot be changed without
restarting the server`. The documentation says the debugging and profiling GUCs "can only be set at server start"
(`config.sgml:12743,12794`); by context they can also be set at connection start by privileged users.

`postgresql.conf.sample` lines: 449-456 (the three costs), 474 (`#jit = on`), 814 (`#jit_provider = 'llvmjit'`).

What each GUC affects and when: `jit` at plan time *and* at execution (`jit.c:73`); the three costs,
`jit_expressions`, `jit_tuple_deforming` only at plan time; the provider GUC at first load; debugging/profiling at
session initialisation; dump at each module compile.

### 7.2 `pg_jit_available()`

OID 315, volatile, returns bool, no arguments (`pg_proc.dat:6876-6878`). Returns `provider_init()`: false when `jit =
off`, otherwise tries to load the provider as a side effect, and may raise the load ERROR of 2.2.

### 7.3 EXPLAIN

**When shown.** `ExplainOnePlan` calls `ExplainPrintJITSummary` only if `es->costs` (`explain.c:641-642`); regression
tests with `COSTS OFF` therefore never show it. It prints nothing unless `PGJIT_PERFORM` is set (`:879`) and
`created_functions != 0` (`:906`). So no block appears if the provider is missing or `jit` was switched off after
planning. It works without `ANALYZE`, but without a timing line.

**Position.** After `Planning`, `Planning Time` and triggers; before `Serialization`, plug-in output and `Execution
Time` (`:600-660`).

**Values** sum the leader and all workers (`:886-891`). Flags shown are the plan's flags, not what the provider
achieved.

**Text format** (`:920-949`), exact strings at the current indent:

```
JIT:
  Functions: %d
  Options: Inlining %s, Optimization %s, Expressions %s, Deforming %s
  Timing: Generation %.3f ms (Deform %.3f ms), Inlining %.3f ms, Optimization %.3f ms, Emission %.3f ms, Total %.3f ms
```

- `%s` is `true` or `false`.
- The `Timing` line only if `es->analyze && es->timing`.
- Total = generation + inlining + optimization + emission. Deform is a part of generation and is not added
  (`:909-915`).

**Structured formats** (`:950-989`). Group `JIT`; JSON form:

```json
"JIT": {
  "Functions": 3,
  "Options": {
    "Inlining": false,
    "Optimization": false,
    "Expressions": true,
    "Deforming": true
  },
  "Timing": {
    "Generation": {
      "Deform": 0.000,
      "Total": 1.259
    },
    "Inlining": 0.000,
    "Optimization": 0.797,
    "Emission": 5.048,
    "Total": 7.104
  }
}
```

`Timing` under the same condition as in text; numbers have 3 decimals and no unit; `Generation` is a group with
`Deform` first. YAML and XML have the same nesting (`<JIT><Functions>…</Functions><Options>…`).

**Per worker.** With `ANALYZE`, `VERBOSE` and `COSTS`, the child of each Gather prints one block per worker
(`:2264-2282`), inside the worker's group, using `ExplainPrintJIT` with that worker's numbers; workers with zero
functions print nothing. In text it follows the `Worker N:  ` prefix: on the same line if the worker has no earlier
output, otherwise indented one more level on its own line (`:4902-4911`).

**SETTINGS option.** The four `GUC_EXPLAIN` GUCs appear when they differ from their boot value; the developer GUCs do
not.

`auto_explain` prints the same block when `es->costs` is set (`contrib/auto_explain/auto_explain.c:413-414`).

**Documentation example** (`jit.sgml:163-177`), `SELECT SUM(relpages) FROM pg_class` with `jit_above_cost = 10`:
`Functions: 3`, `Options: Inlining false, Optimization false, Expressions true, Deforming true`.

### 7.4 Instrumentation meaning (`jit.h:27-46`)

| Counter | Measured around |
|---|---|
| `created_functions` | number of names handed out: evalexpr + deform |
| `generation_counter` | `llvm_compile_expr` after context creation (`llvmjit_expr.c:152,2970`); first-use session initialisation is **not** included |
| `deform_counter` | `slot_compile_deform`, i.e. *generating* deform IR, not deforming tuples |
| `inlining_counter` | `llvm_inline` |
| `optimization_counter` | `llvm_optimize_module` |
| `emission_counter` | adding the module, plus every symbol lookup |

These are always collected; no instrumentation option is needed in the leader.

### 7.5 pg_stat_statements

Columns, in this order after `wal_buffers_full` (`pgss.c:1962-1981`): `jit_functions bigint`, `jit_generation_time
float8`, `jit_inlining_count bigint`, `jit_inlining_time float8`, `jit_optimization_count bigint`,
`jit_optimization_time float8`, `jit_emission_count bigint`, `jit_emission_time float8`, `jit_deform_count bigint`,
`jit_deform_time float8`. The first eight exist since extension version 1.10, the deform pair since 1.11. Times are in
milliseconds.

- Each `_count` increases by 1 per execution whose corresponding time is non-zero (`:1472-1492`). It does not count
  functions; the documentation of `jit_deform_count` ("Total number of tuple deform functions JIT-compiled",
  `pgstatstatements.sgml:525`) does not match the code.
- Only `estate->es_jit` is passed (`:1091`): **worker JIT activity is not included**, in contrast to EXPLAIN.
- Without JIT all are 0, not NULL.

### 7.6 Messages

| Level | Text | Source |
|---|---|---|
| DEBUG1 | `probing availability of JIT provider at %s` | `jit.c:91` |
| DEBUG1 | `provider not available, disabling JIT for current session` | `jit.c:94` |
| DEBUG1 | `successfully loaded JIT provider in current session` | `jit.c:117` |
| DEBUG1 | `time to inline: %.3fs, opt: %.3fs, emit: %.3fs` | `llvmjit.c:813` |
| DEBUG2 | `LLVMJIT detected CPU "%s", with features "%s"` | `llvmjit.c:875` |
| WARNING | `failed to resolve name %s` | `llvmjit.c:1116` |
| WARNING | `error during JITing: %s` | `llvmjit.c:1167` |
| ERROR | `failed to look up symbol "%s": %s` | `llvmjit.c:395` |
| ERROR | `failed to JIT: %s` | `llvmjit.c:412` |
| ERROR | `failed to JIT module: %s` | `llvmjit.c:699,794` |
| ERROR | `variable %s not in llvmjit_types.c`, `function %s not in llvmjit_types.c`, `function %s is unknown` | `llvmjit.c:430,449,477,964` |
| ERROR | `LLVMCreateMemoryBufferWithContentsOfFile(%s) failed: %s`, `LLVMParseBitcodeInContext2 of %s failed` | `llvmjit.c:1006,1013` |
| ERROR | `failed to create lljit instance: %s`, `failed to create generator: %s` | `llvmjit.c:1232,1246` |
| ERROR | `Trying to recreate a non-existing context`, `failed to extract target information, llvmjit_types.c not loaded` | `llvmjit.c:176,979` |
| ERROR | `argumentless strict functions are pointless`, `incorrect number of function arguments`, `parameter mismatch: %s expects %d passed %d` | `llvmjit_expr.c:689,2088,3068` |
| ERROR | `could not load library "%s": %s` (provider exists but cannot be loaded) | `src/backend/utils/fmgr/dfmgr.c:252` |
| FATAL | `failed to query triple %s` | `llvmjit.c:864` |
| FATAL | OOM and LLVM errors | section 3.7 |
| FATAL | inliner errors | section 6.5 |
| PANIC | `LLVMJitContext in use count not 0 at exit (is %zu)` | `llvmjit.c:932` |

All but the library-load and the three OOM/LLVM reports use `elog` or `errmsg_internal`, so they are not translated
and carry SQLSTATE `XX000` at ERROR and above.

### 7.7 Tests

- No regression or TAP test asserts that JIT code is generated or prints a `JIT:` block. No TAP script under
  `src/test` mentions a jit setting.
- Tests that switch JIT *off* for stable output: `explain.sql:54-56`, `misc_functions.sql:23-24` (`SET LOCAL jit =
  0`), `contrib/pg_overexplain/sql/pg_overexplain.sql:5-7`.
- Tests that *force* it (`jit_above_cost = 0`), only to compare results with `COSTS OFF`: `select_distinct.sql:59,86`,
  `aggregates.sql:1542,1578`, `groupingsets.sql:601`, `updatable_views.sql:179` (MERGE with `RETURNING merge_action(),
  old, new`).
- `guc_privs` covers the GUC contexts (7.1); `oldextversions.out` the pg_stat_statements columns.
- Broad correctness coverage comes from running the ordinary suite on a build with LLVM (upstream CI uses
  `--with-llvm`, `.cirrus.tasks.yml:365,378`) with JIT forced on by configuration (`explain.sql:54` refers to this
  practice).

---

## 8. Dependencies on the C ABI, PG memory layout and process model

Facts about what the PG implementation assumes. "Go" remarks state only where the assumption does not hold in a Go
server.

### 8.1 Data representation

1. **Datum is one 8-byte integer** (`uintptr_t`, `src/include/postgres.h:69`), holding a value or an untyped pointer;
   pointer and integer are converted freely (`ptrtoint` in deform, equality of Datums as pointer identity in the BYREF
   transition). In goopg a Datum is a multi-word Go struct containing pointers, and nullness may be represented
   differently.
2. **Values and nulls are parallel flat arrays** `Datum[]`, `bool[]` (`tuptable.h:125-127`); arguments are
   `NullableDatum[]` of 16-byte elements. Code indexes them by constants.
3. **By-reference Datums point into the page or tuple.** Validity is guaranteed by the buffer pin the slot holds
   (`tuptable.h:277-283`), not by the deform code. No copy, no reference counting.
4. **Tuple layout** (header fields, null bitmap polarity, MAXALIGN'd `t_hoff`, varlena headers, native little-endian
   integers) is read with raw loads. This on-disk format is the part that is independent of the C structs.
5. **Struct fields are addressed by index** (`FIELDNO_*` defines, `README:181-189`) and turned into offsets by LLVM
   from clang's layout of `llvmjit_types.bc`. Go struct layout is chosen by the Go compiler and not visible to clang.

Structures touched directly by generated code, with x86-64 byte offsets computed from the definitions:

| Struct | Fields (index @ offset) |
|---|---|
| `ExprState` | flags 1@4, resnull 2@5, resvalue 3@8, resultslot 4@16, parent (index 11) |
| `ExprContext` | scantuple 1, innertuple 2, outertuple 3, aggvalues 8, aggnulls 9, caseValue datum/null 10/11, domainValue datum/null 12/13, oldtuple 14, newtuple 15 |
| `TupleTableSlot` | flags 1@4 (u16), nvalid 2@6 (i16), values 5@24, isnull 6@32 |
| `HeapTupleTableSlot` | tuple 1, off 2 (u32) |
| `MinimalTupleTableSlot` | tuple 1, off 4 (u32) |
| `HeapTupleData` | t_data 3@16 |
| `HeapTupleHeaderData` | infomask2 2@18, infomask 3@20, hoff 4@22, bits 5@23 |
| `FunctionCallInfoBaseData` | isnull 4@28, args 6@32 |
| `NullableDatum` | value 0@0, isnull 1@8, size 16 |
| `AggState` | curaggcontext 14, curpertrans 16, current_set 20, all_pergroups 54 |
| `AggStatePerGroupData` | transValue 0@0, transValueIsNull 1@8, noTransValue 2@9 |

### 8.2 Memory management

6. **Absolute addresses are embedded in code**: `resvalue`, `resnull`, `op`, `fcinfo`, contexts, `anynull`, constants,
   by-reference constant Datums. They stay valid because palloc'd memory never moves and lives until the query context
   is deleted, after the code is released. Go's collector does not see pointers in machine code or in non-Go memory,
   so such references neither keep objects alive nor are updated; Go heap objects do not move at present, but
   goroutine *stacks* do.
7. **Generated code stores pointers into heap structures** (values arrays, transition values, `curpertrans`). In Go,
   pointer stores into the heap need write barriers while marking is active; machine code from LLVM emits none.
8. **Memory contexts** are switched by writing the C global `CurrentMemoryContext`; functions allocate from it
   implicitly. Bulk reset of the per-tuple context frees everything they allocated. There is no Go equivalent of
   either convention.

### 8.3 Calls and control flow

9. **System V C calling convention** for all calls in both directions: executor to `evalexpr`, generated code to SQL
   functions, helpers, libc (`strlen`). Go functions use Go's internal ABI, which is not stable, passes the current
   `g` in a register and needs stack-growth checks; C-ABI code cannot call them directly, nor can Go call C-ABI code
   without a transition.
10. **SQL functions share one V1 signature** and are found by name in the dynamic symbol table (`fmgr_symbol`, dlsym).
    A Go binary has no such C-ABI symbol per SQL function, and methods or closures have no name to resolve.
11. **Inlining depends on LLVM bitcode of the server's own functions**, produced by compiling PG's C with clang. The
    standard Go compiler does not produce LLVM bitcode, so there is no body to import.
12. **Errors leave through generated frames by `siglongjmp`** (`ereport(ERROR)` in any helper or SQL function).
    Generated functions need no cleanup or unwind data, since resources belong to contexts and resource owners. Go
    `panic` unwinds with the runtime's own tables and cannot cross frames it has no metadata for.
13. **Stack.** Generated code uses the ordinary process stack (megabytes, fixed address) and never checks its depth.
    Goroutine stacks start small, grow by copying, and are scanned by the garbage collector using per-function maps;
    foreign frames have none.
14. **Preemption and profiling.** A PG backend is interrupted only by signal handlers that set flags. The Go runtime
    sends preemption signals and inspects the PC of running goroutines; a PC in unknown code is not a safe point, so a
    goroutine there cannot be stopped until it returns, which delays stop-the-world.

### 8.4 Process model

15. **One process per session.** All LLVM state is in unsynchronised static variables (`llvmjit.c:82-100`); the
    provider is loaded, initialised and failed per backend, and its memory is returned at exit. In a one-process
    server the state is shared by all sessions.
16. **`FATAL` ends one session** on LLVM OOM, corrupt bitcode and similar. In a one-process server the same condition,
    or an `abort()` or segfault inside LLVM, affects every session.
17. **Parallel workers compile separately** because they are processes. With goroutines that premise does not apply,
    but item 6 (addresses of per-execution memory inside the code) is an independent obstacle to sharing: each worker
    has its own ExprState.
18. **LLVM is C++** with its own allocator use, `std::new_handler` and process-global handlers; PG installs them only
    inside sections (3.7), which works because the backend is single-threaded.

### 8.5 What is not C-specific

For completeness, these parts depend only on SQL semantics or the on-disk format: the cost gates (1.2), the four
eligibility gates (1.3), the deform analysis and its rules (4.2, 4.3), the step semantics (5.3-5.6), the unit of
compilation (everything initialised before first evaluation), and all of the user-visible surface of section 7.
