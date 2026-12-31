# 02 Control flow and visible behaviour

## 1. Overview

```
plan  ──► executor start ──► operator Open ──► first batch ──► … ──► statement end
          flags from cost     program built,     (code ready)          context released
          and settings        compiled once
```

PG creates IR at `ExecInitExpr` and emits at the first evaluation, so that all expressions of a query share one module.
goopg's operators know their final form in `Open` (column types are resolved again there), and a kernel is self-contained. So one module per
kernel is built and emitted at `Open`. The cost of an own module is small: 1-3 ms with the object route, most of it code generation
that is needed anyway.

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

- `total_cost` is the cost EXPLAIN prints for the top node, read by one function that both use.
- PG stores the flags in the plan. goopg's plan cache is shared by all sessions and has no `PlannedStmt`, so the flags are computed at
  executor start. **Difference:** changing a `jit*` setting after `PREPARE` affects an existing generic plan. PG already
  re-checks `jit` itself at execution (`jit.c:73`); only the other settings differ.
- The settings are part of `ExecLimits` (cached per session until a setting changes). `plannerSettingsFrom` must not be
  used: it drops negative values, and `-1` means "off" here.
- Workers get the flags and the shared context with their `Context`.

`INLINE` is accepted and shown by EXPLAIN, but has no effect: PG inlines the bitcode of C functions, which goopg does not have. PG also shows
the flag of the plan, not what was done.

## 3. Compile

`jit.CompileKernel(ctx, program) (*Kernel, error)` is the counterpart of `jit_compile_expr` (jit.c:151). It returns nil without
an error, and the operator uses its ordinary path, if

1. there is no provider, or it failed before in this process (PG: per session);
2. PERFORM or EXPR is not set. DEFORM not set: the program uses the generic, un-specialised column walk, see 03 §4.3;
3. the program contains something the provider does not support.

Rule 3 has no counterpart in PG, whose provider can always call a C helper.

`jit.Context` (port of `JitContext`) belongs to one execution of a statement. It holds the flags, the instrumentation, and one entry per
(plan node, kernel role), compiled under a `sync.Once`. Parallel workers therefore share the code. It is released after the root
operator is closed, on success, error and cancel alike, when all workers have ended.

Compilation is not interruptible, as in PG. It is bounded by a limit on the program size (03 §3.4).

## 4. Settings

| Setting | Now in goopg | Target |
|---|---|---|
| `jit` | boot value off, unused | read; the boot value becomes `on` as in PG in the last phase, if the evidence allows (06, P9) |
| `jit_above_cost`, `jit_optimize_above_cost`, `jit_inline_above_cost` | unused | read, §2 |
| `jit_expressions`, `jit_tuple_deforming` | unused | read, §2 |
| `jit_dump_bitcode` | unused | writes `<pid>.<generation>.bc` and `.optimized.bc` into the data directory, as PG |
| `jit_debugging_support`, `jit_profiling_support` | unused | need listeners that go-llvm does not offer; deferred, recorded in the ledger |
| `jit_provider` | unused | shown only; the provider is linked. Deferred, recorded |

## 5. SQL and EXPLAIN

- `pg_jit_available()`: false if `jit` is off or no provider works; otherwise true (it initialises the provider, as in PG).
- EXPLAIN: the block and the formats of `reference-postgres-jit.md` §7.3, byte for byte, in text and structured output. It is shown if
  costs are on, PERFORM is set and at least one function was created. The timing line needs ANALYZE and TIMING.
- `Functions` counts what PG counts: names handed out for expressions and for deforming. The driver loop is not counted.
  The number can still differ from PG's for the same query, because goopg compiles fewer nodes.
- Plain EXPLAIN: PG has generated the functions at executor start. goopg does not open operators for a plain EXPLAIN. It will walk
  the plan with the same builders that `Open` uses and count, without calling LLVM. Generation time is not shown without ANALYZE, so the output is the same.
- Per worker: PG prints one block per worker with VERBOSE, because each compiles. In goopg only the statement compiles, so the workers have zero
  functions and print nothing, which is PG's rule for zero functions.
- EXPLAIN ANALYZE must show the same rows, loops and `Rows Removed by Filter` as without JIT. A kernel that fuses nodes reports the counts
  of each fused node; node times are attributed to the upper node (03 §6).
- pg_stat_statements does not exist in goopg.

## 6. Instrumentation

Port of `JitInstrumentation`: created functions, and times for generation, deform (part of generation), inlining (always 0),
optimization, emission. Emission is code generation plus adding the object plus lookup. Code taken from the cache (04 §6) counts as a created function with zero times.

## 7. Failures

| Event | PG | goopg |
|---|---|---|
| provider missing | silent, DEBUG1 | same |
| provider cannot initialise | ERROR once, then disabled | same, disabled for the process |
| code generation fails | ERROR | LOG once per message, ordinary path. A panic of the builder is recovered and treated the same |
| LLVM out of memory or fatal error | FATAL, one backend | the process ends. Prevented as far as possible, 05 §1 |
