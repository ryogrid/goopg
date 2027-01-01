# 02 Control flow and visible behaviour

## 1. Overview

```
plan  ──► executor start ──► operator Open ──► pages in Go ──────────► pages with the kernel ──► statement end
          flags from cost     program built      │                      ▲                          context released
          and settings                           └─► compiled in the ───┘
                                                     background
```

PG creates IR at `ExecInitExpr` and emits at the first evaluation, so that all expressions of a query share one module.
goopg's operators know their final form at the **first page**: joins arm the deferral of probe columns after the scan's `Open`. A kernel is self-contained, so there is one module per kernel.

**Nobody waits for the compiler.** In PG the backend compiles and the query stands still meanwhile. In the first benchmark of goopg that made many queries of 40 to 500 ms slower (TPC-DS Q35
2.4 times): they spent more time waiting for their kernels than the kernels saved. goopg has threads and an ordinary path that gives the same rows, so the operator starts in Go, a goroutine compiles, and the operator goes over to the
kernel at the next page after it is ready (§3).

## 2. Decision

Port of `standard_planner` (planner.c:586-608):

```
flags = 0
if jit && jit_above_cost >= 0 && total_cost > jit_above_cost {
    flags = PERFORM
    if jit_optimize_above_cost >= 0 && total_cost > jit_optimize_above_cost { flags |= OPT3 }
    if jit_inline_above_cost   >= 0 && total_cost > jit_inline_above_cost   { flags |= INLINE }
    if jit_expressions     { flags |= EXPR }
    if jit_tuple_deforming { flags |= DEFORM }
}
```

- `total_cost` is the cost EXPLAIN prints for the top node, including the charge for InitPlans (`explainCostFields`), read by one function that both use. It walks the tree for nodes without a
  stamped cost, so the value is kept with the plan; short queries must not pay for it at each execution.
- PG stores the flags in the plan. goopg's plan cache is shared by all sessions and has no `PlannedStmt`, so the flags are computed at
  executor start. **Difference:** changing a `jit*` setting after `PREPARE` affects an existing generic plan. PG already
  re-checks `jit` itself at execution (`jit.c:73`); only the other settings differ.
- The settings are part of `ExecLimits` (cached per session until a setting changes). `plannerSettingsFrom` must not be
  used: it drops negative values, and `-1` means "off" here.
- Workers get the flags and the shared context with their `Context`.

`INLINE` is accepted and shown by EXPLAIN, but has no effect: PG inlines the bitcode of C functions, which goopg does not have. PG also shows
the flag of the plan, not what was done.

## 3. Compile

The counterpart of `jit_compile_expr` (jit.c:151) is in three parts (`internal/jit/context.go`):

- `Context.Entry(node, role, program)`: the entry of the program in this statement, or nil if the operator has to use its ordinary path;
- `Entry.Start`: has it compiled in the background, once;
- `Entry.Kernel`: the kernel, or that it is not known yet. The operator asks at places where it can change over: a scan before each page, a nested loop after every 256 pairs.

There is no entry, or no kernel in the end, if

1. there is no provider, or it failed before in this process (PG: per session);
2. PERFORM or EXPR is not set. DEFORM not set: the program uses the generic, un-specialised column walk, see 03 §4.3;
3. the program contains something the provider does not support.

Rule 3 has no counterpart in PG, whose provider can always call a C helper.

**When it is started.** `jit_above_cost` looks at the whole plan, and an expensive plan has small tables too: TPC-DS Q88 compiled 8 kernels for a table of 12 rows. So a scan starts the
compiler if its table has at least 256 pages (2 MB), or when the scans with the same program have read so many pages together, which counts rescans and partitions; a join after 65536 pairs. The first tuples are known by then: if none of them has a null bitmap, the kernel
is compiled without the code for it (04 §3). They can mislead, for example if a column was added later. So a scan that had to evaluate 4096 tuples in Go for that reason has the full kernel compiled
(`Entry.Replace`) and changes over to it at a later page.

**What is shared.** An entry belongs to a program, not to a plan node: constants are in the state block, so the six scans of TPC-DS Q28 with other constants have one kernel, as have the partitions of a table and the workers of a
scan. The entry stores the canonical key, which determines the layout of the state block. An operator whose program has another key has another entry, so code never meets a block of another layout.

**How many at once.** `max(1, GOMAXPROCS/2)` compilations of the whole server; others wait for their turn. A compilation cannot be interrupted, as in PG. It is bounded by a limit on the size (03 §3.4).

`jit.Context` (port of `JitContext`) belongs to one execution of a statement. It holds the flags, the instrumentation, the entries and the state blocks. Lifetime:

- The statement and each parallel worker hold a reference to the context. The statement's is dropped by a `defer` around the whole execution, after `CloseSubPlans`; subplans close later than the root. The last one frees blocks and code.
- An operator has no reference of its own: its `Close` does not run after a panic. Its state block is registered with the context, so the same release frees it.
- The contexts that a goroutine has started for statements in functions are its own to release, also after a panic: each parallel worker has its own list. After a panic of the leader the workers still run, and nobody else holds those contexts.
- A compilation holds no reference. The statement can end, fail or be cancelled at any time. A compilation that waits for its turn is given up if no other statement wants it, and one that runs goes on for the cache (04 §6).
- A failure or a panic in the compiler is logged, and the operator stays with its ordinary path.

**Tests** need to know what is compiled. With `GOOPG_JIT_WAIT=1` in the environment of a server, or `jit.SetWaiting`, operators start their compilations at the first page, whatever the size, and wait for them; then cancel ends the wait.

## 4. Settings

| Setting | Now in goopg | Target |
|---|---|---|
| `jit` | boot value off, unused | read; the boot value becomes `on` as in PG in the last phase, if the evidence allows (06, P10) |
| `jit_above_cost`, `jit_optimize_above_cost`, `jit_inline_above_cost` | unused | read, §2 |
| `jit_expressions`, `jit_tuple_deforming` | unused | read, §2 |
| `jit_dump_bitcode` | read | writes `<pid>.<generation>.bc` and `.optimized.bc` into the data directory, as PG. The generation is counted for the server, not for the backend. The code cache is bypassed: a statement has its kernels compiled anew, and no other statement gets them |
| `jit_debugging_support`, `jit_profiling_support` | unused | need listeners that go-llvm does not offer; deferred, recorded in the ledger |
| `jit_provider` | unused | shown only; the provider is linked. Deferred, recorded |

## 5. SQL and EXPLAIN

- `pg_jit_available()`: false if `jit` is off or no provider works; otherwise true (it initialises the provider, as in PG).
- EXPLAIN: the block and the formats of `reference-postgres-jit.md` §7.3, byte for byte, in text and structured output. It is shown if
  costs are on, PERFORM is set and at least one function was created. The timing line needs ANALYZE and TIMING.
- `Functions` counts what PG counts: names handed out for expressions and for deforming. The driver loop is not counted.
  Nodes that share a kernel count each, as they would in PG. EXPLAIN ANALYZE waits, after the execution time has been taken, for compilations that still run: otherwise number and times would depend on chance.
  A scan of a small table has none, also in a plain EXPLAIN, which takes the size that the planner has seen.
  The number still differs from PG's for the same query: goopg compiles fewer nodes, and PG adds the functions and times of all workers, each of which compiles.
- Plain EXPLAIN: PG has generated the functions at executor start. goopg does not open operators for a plain EXPLAIN. It will build
  the operator tree without opening it and call a prepare method that builds the programs and counts, without calling LLVM. Generation time is not shown without ANALYZE, so the output is the same.
- Per worker: PG prints one block per worker with VERBOSE, because each compiles. In goopg only the statement compiles, so the workers have zero
  functions and print nothing, which is PG's rule for zero functions.
- EXPLAIN ANALYZE must show the same rows, loops and `Rows Removed by Filter` as without JIT. A kernel that fuses nodes reports the counts
  of each fused node; node times are attributed to the upper node (03 §6).
- pg_stat_statements does not exist in goopg.

## 6. Instrumentation

Port of `JitInstrumentation`: created functions, and times for generation, deform (part of generation), inlining (always 0),
optimization, emission. Emission is code generation plus adding the object plus lookup. The times are those of the compiler's goroutines; the query has not waited for them, and they are not part of its execution time. Code taken from the cache (04 §6) counts as a created function with zero times.

## 7. Failures

| Event | PG | goopg |
|---|---|---|
| provider missing | silent, DEBUG1 | same |
| provider cannot initialise | ERROR once, then disabled | same, disabled for the process |
| code generation fails | ERROR | LOG once per message, ordinary path. A panic of the builder is recovered and treated the same |
| LLVM out of memory or fatal error | FATAL, one backend | the process ends. Prevented as far as possible, 05 §1 |
