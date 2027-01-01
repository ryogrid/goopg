# 02 Control flow and visible behaviour

## 1. Overview

```
plan  ──► executor start ──► operator Open ──► pages in Go ──────────► pages with the kernel ──► statement end
          flags from cost     program built      │                      ▲                          context released
          and settings                           └─► compiled in the ───┘
                                                     background
```

PG creates IR at `ExecInitExpr` and emits at the first evaluation, so that all expressions of a query share one module.
goopg's operators know their final form at the **first page**: joins arm the deferral of probe columns after the scan's `Open`. A kernel refers to nothing but the library of the provider (04 §1), so there is one module per kernel.

**Nobody waits for the compiler.** In PG the backend compiles and the query stands still meanwhile. In the first benchmark of goopg that made many queries of 40 to 500 ms slower (TPC-DS Q35
2.4 times): they spent more time waiting for their kernels than the kernels saved. goopg has threads and an ordinary path that gives the same rows, so the operator starts in Go, a goroutine compiles, and the operator goes over to the
kernel at the next page or block after it is ready (§3). A kernel that an earlier statement has left in the cache (04 §6) is there as soon as the operator asks for it.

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
- PG stores the flags in the plan. goopg's plan cache is shared by all sessions, which have different settings, so the flags are decided at each start of the executor (`Context.StartJit`). **Difference:** changing a `jit*`
  setting after `PREPARE` affects an existing generic plan. PG re-checks `jit` itself at execution (`jit.c:73`); only the other settings differ (ledger, JIT-P2-generic-plan-flags).
- The settings are part of `ExecLimits` (cached per session until a setting changes), not of the planner's settings, which drop negative values: `-1` means "off" here.
- Utility statements have no flags of their own; a plan that they run, as EXPLAIN ANALYZE or CREATE TABLE AS do, is started by itself. So is the plan of a statement in a function.
- Workers get the flags and the shared context with their `Context`.

`INLINE` is accepted and shown by EXPLAIN, but has no effect: PG inlines the bitcode of C functions, which goopg does not have. PG also shows
the flag of the plan, not what was done.

## 3. Compile

The counterpart of `jit_compile_expr` (jit.c:151) is in three parts (`internal/jit/context.go`):

- `Context.Entry(node, role, program)`: the entry of the program in this statement, or nil if the operator has to use its ordinary path;
- `Entry.Start`: has it compiled in the background, once;
- `Entry.Kernel`: the kernel, or that it is not known yet. The operator asks at places where it can change over: a scan before each page, a nested loop after every 256 pairs, an aggregate over other input after every 256 rows.

There is no entry, or no kernel in the end, if

1. there is no provider, or it failed before in this process (PG: per session);
2. PERFORM or EXPR is not set. Without DEFORM the kernel locates the columns by a generic walk, see 03 §4.3;
3. the builder has no program for the operator's expressions (03 §3), or the provider does not support it.

Rule 3 has no counterpart in PG, whose provider can always call a C helper.

**When it is started.** `jit_above_cost` looks at the whole plan, and an expensive plan has small tables too: TPC-DS Q88 compiled 8 kernels for a table of 12 rows. So a scan starts the
compiler if its table has at least 256 pages (2 MB), or when the scans with the same program have read so many pages together, which counts rescans and partitions; a join after 65,536 pairs, an aggregate over other input after 16,384 rows (03 §5). The first tuples are known by then: if none of them has a null bitmap, the kernel
is compiled without the code for it (04 §3). They can mislead, for example if a column was added later. So a scan that had to evaluate 4096 tuples in Go for that reason has the full kernel compiled
(`Entry.Replace`) and changes over to it at a later page.

**What is shared.** An entry belongs to a program, not to a plan node: constants are in the state block, so the six scans of TPC-DS Q28 with other constants have one kernel, as have the partitions of a table and the workers of a
scan. The entry stores the canonical key, which determines the layout of the state block. An operator whose program has another key has another entry, so code never meets a block of another layout.

**How many at once.** `max(1, GOMAXPROCS/2)` compilations of the whole server; others wait for their turn. A compilation cannot be interrupted, as in PG. The limits of a program bound its length (03 §3.4).

`jit.Context` (port of `JitContext`) belongs to one execution of a plan: the statement, or a statement inside of a function. It holds the flags, the entries, from which EXPLAIN takes its counters and times, and the state blocks. Who
has a reference to it:

- **The statement**, from `StartJit` to `EndJit`. `EndJit` is deferred around the whole execution and first closes the subplans, which close later than the root.
- **Each parallel worker**, for as long as its goroutine runs (`ParallelGroup.Go`). After a panic of the leader the workers still run.
- **Nobody else.** An operator has none: its `Close` does not run after a panic, so a count kept by operators would never come back to zero. Its state block is registered with the context (`Own`); `Close` frees it, or else the end of
  the context does. A compilation has none either.

The last one to go frees the blocks and gives the kernels back to the cache, each of which counts the contexts that use it (04 §6). So neither is freed while a worker can still run.

A goroutine that starts plans of its own, for the statements in functions, keeps a list of their contexts (`jitContexts`), and releases what is left of it at its end, also after a panic: the connection in `EndJit`, a parallel worker when its
goroutine ends. The list is not shared between them, as the leader does not wait for its workers after a panic, and would release what they still use.

- The statement can end, fail or be cancelled at any time. A compilation that waits for its turn is given up if no other statement wants it, and one that runs goes on for the cache (04 §6).
- A failure or a panic in the compiler is logged, and the operator stays with its ordinary path.

**Tests** need to know what is compiled. With `GOOPG_JIT_WAIT=1` in the environment of a server, or `jit.SetWaiting`, operators start their compilations at the first page, pair or row, whatever the size, and wait for them; then cancel ends the wait.

## 4. Settings

| Setting | Effect |
|---|---|
| `jit` | as in PG, also the default, `on` (owner decision, 2027-01-01). Without a provider it has no effect |
| `jit_above_cost`, `jit_optimize_above_cost`, `jit_inline_above_cost` | §2, with PG's defaults |
| `jit_expressions`, `jit_tuple_deforming` | §2 |
| `jit_dump_bitcode` | writes `<pid>.<generation>.bc` and `.optimized.bc` into the data directory, as PG. The generation is counted for the server, not for the backend. The code cache is bypassed: a statement has its kernels compiled anew, and no other statement gets them |
| `jit_debugging_support`, `jit_profiling_support` | none: they need listeners that go-llvm does not offer (ledger, JIT-P2-gucs) |
| `jit_provider` | shown only; the provider is linked (JIT-P2-gucs) |

## 5. SQL and EXPLAIN

- `pg_jit_available()`: false if `jit` is off or no provider works; otherwise true (it initialises the provider, as in PG).
- EXPLAIN: the block and the formats of `reference-postgres-jit.md` §7.3, byte for byte, in text and structured output. It is shown if
  costs are on, PERFORM is set and at least one function was created. The timing line needs ANALYZE and TIMING.
- `Functions` counts what PG counts: names handed out for expressions and for deforming. The driver loop is not counted.
  Nodes that share a kernel count each, as they would in PG. EXPLAIN ANALYZE waits, after the execution time has been taken, for compilations that still run: otherwise number and times would depend on chance.
  The number still differs from PG's for the same query: goopg compiles fewer nodes, and PG adds the functions and times of all workers, each of which compiles.
- Plain EXPLAIN: PG has generated the functions at executor start. goopg builds the operators without opening them, those below a Gather and of sublinks too, and asks each for its programs (`jitPreparer`), which are counted without
  calling LLVM (`Entry.Prepare`). Times are not shown without ANALYZE, so the form of the output is the same. The count can differ from that of the execution:
  - It has only the kernels of sequential scans. Whether a join or an aggregate over other input will have enough rows for one is known only at run time (ledger, JIT-P6-join-explain, JIT-P8-batch-limits).
  - A scan of a small table has none; plain EXPLAIN takes the size that the planner has seen.
  - It can show two functions more for a scan without a qual. Such a scan compiles at its first page, and until then a hash join above it can ask it to defer columns, for which it has no kernel (JIT-P4-kernel-or-deferred-columns).
- Per worker: PG prints one block per worker with VERBOSE, because each compiles. In goopg the workers share the entries of the statement, so they have zero
  functions and print nothing, which is PG's rule for zero functions.
- EXPLAIN ANALYZE must show the same rows, loops and `Rows Removed by Filter` as without JIT. Where a kernel takes rows over a node boundary,
  they are counted for both nodes (03 §6).
- pg_stat_statements does not exist in goopg.

## 6. Instrumentation

Port of `JitInstrumentation`: created functions, and times for generation, deform (part of generation), inlining (always 0),
optimization, emission. Emission is code generation plus adding the object plus lookup. The times are those of the compiler's goroutines; the query has not waited for them, and they are not part of its execution time. Code taken from the cache (04 §6) counts as a created function with zero times.

## 7. Failures and messages

| Event | PG | goopg |
|---|---|---|
| provider missing | silent, DEBUG1 | silent |
| provider cannot initialise | ERROR once, then disabled | same, disabled for the process |
| code generation fails | ERROR | an error in the log, once per message; the operator keeps its ordinary path. A panic of the builder is recovered and treated the same |
| LLVM out of memory or fatal error | FATAL, one backend | the process ends. Prevented as far as possible, 05 §1 |

At `debug1` the log has a line for each kernel when its operator closes, with the numbers of rows that it passed, rejected and left to Go, and the reason when an aggregate has none ("no JIT kernel for ..."). The tests and `jit-bench.sh` count
kernels by these lines.
