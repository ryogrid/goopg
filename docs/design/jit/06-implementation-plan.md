# 06 Implementation plan

Each phase ends with a state that can be merged: the default build unchanged, all gates green. Tasks and their state: `TODO-JIT.md`. A commit and push after each
task, or after two or three small ones.

| Phase | Content | Exit criterion |
|---|---|---|
| P0 | documents, review, benchmark script, baseline: goopg, and PG with JIT off and on | review findings settled; baseline tables in `TODO-JIT.md` |
| P1 | `internal/jit`: flags, provider interface, context, instrumentation; settings; `pg_jit_available()`; EXPLAIN block | with a stub provider EXPLAIN prints PG's block; default build shows nothing |
| P2 | programs, ABI, reference interpreter, builder from the slab | differential tests against the Go executor |
| P3 | K1 in `seqScanOp` with the `interp` provider | regress and SF0.25 unchanged with `interp` forced on |
| P4 | nested module, `goopgmain`, LLVM setup and build scripts, provider: session, deform, expressions, K1 | provider equals interpreter, fuzzing clean, forced-JIT SF0.25 green, **first benchmark** |
| P5 | K2 plain aggregates | digests equal, benchmark |
| P6 | K3 grouped aggregates | digests equal, benchmark (Q1 is the target) |
| P7 | K4 nested loop filter; K5 bitmap heap scan | digests equal, benchmark (Q74 is the target) |
| P8 | code cache | short queries no slower with JIT on |
| P9 | forced-JIT regress, leak and crash tests, decision on the default of `jit`, findings of `TODO-JIT.md` moved here | full gates |

Order: P2 and P3 come before LLVM, so the executor's side is tested with a provider that cannot crash. P1 and the module part of P4 do not depend on P2 and can be done at the same time.

**Checkpoint after P4.** K1 alone is bounded by about 1.3x for most queries, since Go still builds `Datum`s. If K1 is slower than the present page qual on some query, the kernel is
limited to the cases where it wins before P5 begins.

**Checkpoint after P7.** The default of `jit` becomes `on` only if no TPC-H or TPC-DS query is slower than 1.05x with the default thresholds.

## Out of scope, recorded in `.ralph/deferral_ledger.md` when P1 lands

- float4 and float8, functions, casts and LIKE in programs;
- projections above other operators, hash join keys, index scans, sorting (needs batches between operators);
- `jit_debugging_support`, `jit_profiling_support`, run-time choice of `jit_provider`, inlining;
- flags fixed at planning time for generic plans (02 §2);
- improvements without JIT found by the survey: stable functions evaluated per row in Q15, IN lists of strings through the interpreter (Q16, Q22), the line pointer loop of all-visible
  pages (Q6, Q12, Q14).
