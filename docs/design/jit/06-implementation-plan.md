# 06 Implementation plan

Each phase ends with a state that can be merged: the default build unchanged, all gates green. Tasks and their state: `TODO-JIT.md`. A commit and push after each
task, or after two or three small ones.

| Phase | Content | Exit criterion |
|---|---|---|
| P0 | documents, review, benchmark script, baseline: goopg, and PG with JIT off and on | review findings settled; baseline tables in `TODO-JIT.md` |
| P1 | Go 1.27 shims; `goopgmain`; nested module; LLVM setup and build scripts; helper for the test binary; hooks | the JIT binary (without a provider) passes units and testport under 1.27, starts under `env -i`, and is as fast as the default binary |
| P2 | `internal/jit`: flags, provider interface, context, lifetime, instrumentation; settings; `pg_jit_available()`; EXPLAIN block | with a stub provider EXPLAIN prints PG's block; default build shows nothing |
| P3 | programs, state block, reference interpreter, builder | differential tests against the Go executor |
| P4 | K1 in `seqScanOp` with the `interp` provider | regress and SF0.25 unchanged with `interp` forced on |
| P5 | LLVM provider in slices: (a) session, driver, int and time; (b) numeric; (c) strings and IN; (d) CASE and boolean logic | after each slice provider equals interpreter and fuzzing is clean; at the end forced-JIT SF0.25 green, **first benchmark** |
| P6 | K4 nested loop filter: blocks and Go loop first, then native | digests equal, benchmark (Q74, Q4, Q11, Q95) |
| P7 | K2 plain aggregates, with parameters | digests equal, benchmark (Q6, Q41) |
| P8 | K3 grouped aggregates, Partial and Simple | digests equal, benchmark (Q1 with the default parallel plan) |
| P9 | K5 bitmap heap scan; code cache | short queries no slower with JIT on |
| P10 | forced-JIT regress, leak and crash tests, decision on the default of `jit`, findings of `TODO-JIT.md` moved here | full gates |

Order: P1 comes first because it can change the design (another Go version, the loader, the harness). P3 and P4 come before LLVM, so the executor's side is tested with a provider that cannot crash.
P1 and P2 can be done at the same time. K4 comes before the aggregates, since Q74 alone takes 9 s of the TPC-DS time and K3 serves mostly one query of 1.5 s.

**Checkpoint after P5.** K1 alone is bounded by about 1.3x for most queries, since Go still builds `Datum`s. If K1 is slower than the present page qual on some query, the kernel is
limited to the cases where it wins before P6 begins.

**Checkpoint after P8.** The default of `jit` becomes `on` only if no TPC-H or TPC-DS query is slower than 1.05x with the default thresholds.

## Out of scope, recorded in `.ralph/deferral_ledger.md` when P2 lands

- float4 and float8, functions, casts and LIKE in programs;
- projections above other operators, hash join keys, index scans, sorting (needs batches between operators);
- `jit_debugging_support`, `jit_profiling_support`, run-time choice of `jit_provider`, inlining;
- flags fixed at planning time for generic plans (02 §2);
- improvements without JIT found by the survey: stable functions evaluated per row in Q15, IN lists of strings through the interpreter (Q16, Q22), the line pointer loop of all-visible
  pages (Q6, Q12, Q14).
