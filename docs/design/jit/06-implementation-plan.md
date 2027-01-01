# 06 How it was built

Tasks, results and benchmark tables: `TODO-JIT.md`. Each phase ended with a state that could be merged: the default build unchanged, all gates green.

| Phase | Content | Outcome |
|---|---|---|
| P0 | documents, review, benchmark script, baseline | 40 findings worked in |
| P1 | Go 1.27 shims, `goopgmain`, nested module, LLVM setup, one helper for the test binary, hooks | the JIT build with `jit = off` is as fast as the default build |
| P2 | `internal/jit`: flags, provider interface, context, instrumentation; settings, `pg_jit_available()`, EXPLAIN | |
| P3 | programs, state block, reference interpreter, builder | |
| P4 | K1 in `seqScanOp`, with the interpreter as provider | the executor's side was tested before there was native code that could crash |
| P5 | the LLVM provider | first benchmark: single queries up to 2.4 times slower, by compile time. So compilation went to the background and became three times shorter |
| P6 | nested loop filter | a hash filter in Go had most of the gain; K4 is for the filters without an equality |
| P7 | K2 | |
| P8 | grouping in Go, K3, a kernel for batches | an analysis came first: most of the distance to PG was not interpretation |
| P9 | cache of kernels | K5, the bitmap heap scan, was measured and not built (03 §5.5) |
| P10 | regress suite with JIT forced, default of `jit` | see `TODO-JIT.md` |

Two rules were set as checkpoints: after P5, to limit a kernel to the cases where it wins; after P8, that `jit = on` can become the default only if no query of TPC-H or TPC-DS is slower than 1.05x with the default thresholds. The second is met (T8.6);
the decision is the owner's (T10.3).

## Out of scope

Recorded in `.ralph/deferral_ledger.md`, rows `JIT-*`. The larger ones:

- float4 and float8, functions, most casts, LIKE, division and InitPlan values in programs;
- projections above other operators, hash join keys, index scans, sorting: they need batches between operators;
- `jit_debugging_support`, `jit_profiling_support`, run-time choice of `jit_provider`, inlining;
- flags fixed at planning time for generic plans (02 §2).
