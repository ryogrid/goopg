# JIT compilation for goopg

Status: built, 1 January 2027; `jit` is on by default, as in PostgreSQL, and has an effect only in the JIT build. These files describe what is there. Tasks that are still open, benchmark tables and the environment: `TODO-JIT.md` in the repository root. What is postponed: `.ralph/deferral_ledger.md`, rows `JIT-*`.
[review-20261231.md](review-20261231.md) and the three `reference` files were written before it was built; they are records of that time and not kept up to date.

| File | Content |
|---|---|
| [01-architecture.md](01-architecture.md) | goals, scope, what is ported and what differs, packages, build |
| [02-control-flow.md](02-control-flow.md) | decision, compile, execute, release; GUCs, EXPLAIN, functions |
| [03-programs-and-kernels.md](03-programs-and-kernels.md) | the step program, the kernel ABI, the kernels, exact semantics |
| [04-provider-llvm.md](04-provider-llvm.md) | the LLVM provider: session, code generation, deforming, emission, cache |
| [05-safety-and-testing.md](05-safety-and-testing.md) | what may crash the server and how it is prevented, tests, gates, benchmarks |
| [06-implementation-plan.md](06-implementation-plan.md) | the phases and what came out of them, what is out of scope |
| [reference-postgres-jit.md](reference-postgres-jit.md) | survey: PostgreSQL 18.3's JIT |
| [reference-goopg-executor.md](reference-goopg-executor.md) | survey: goopg's executor, profiles of TPC-H and TPC-DS |
| [reference-go-llvm-spike.md](reference-go-llvm-spike.md) | survey: go-llvm, measured costs |

## Decisions

| # | Decision | Reason |
|---|---|---|
| D1 | The scope is PostgreSQL's: expressions (quals, output columns of scans, aggregate arguments and transitions, grouping columns) and tuple deforming. Scans, visibility, hash tables of joins, sorting and join control stay in Go. | It is a port. |
| D2 | The unit of a native call is a batch (a page, or a block of 1024 rows), not a tuple. | A cgo call costs 25 ns; with 8 rows or fewer per call native code loses to Go. |
| D3 | The structure of PG's JIT is kept: a provider-independent layer (`jit.c`), a list of expression steps (`ExprState`), and a provider that translates each step (`llvmjit_expr.c`) and generates deform functions (`llvmjit_deform.c`). A driver loop over the batch is added around them. | Reviewable against the C source. |
| D4 | Innermost layer: `github.com/kkkunny/go-llvm` with its `jit` package (`LLJIT`, `ResourceTracker.AddObjectFile`, `Lookup`). Machine code comes from `target.TargetMachine.Emit`. `LLJIT.AddIRModule` is not used. | `AddIRModule` corrupts memory if used concurrently, and leaks. |
| D5 | The JIT is a nested Go module `jit/` with its own `main`. The default build has no `import "C"` of ours, and no LLVM. | Like PG with and without `--with-llvm`. |
| D6 | Native code never raises an error and never calls Go. A row that it cannot judge is given back ("redo"), and the Go executor evaluates it. | Error texts, order of errors and rare cases stay exact. |
| D7 | Every memory access to a tuple is bounds-checked in generated code. | A fault ends the server with all sessions. |
| D8 | Only x86-64 Linux. | Owner decision, 2026-12-31. |
| D9 | The effect is judged on TPC-H and TPC-DS, per query, JIT off against on. | Owner decision, 2026-12-31. |
| D10 | No query waits for the compiler: it runs in the background, and operators take the kernel when it is there. Kernels are kept for all sessions. | Compile time made short queries up to 2.4 times slower. goopg has threads and an ordinary path with the same results. |
| D11 | What helps without native code is done in Go, in every build: hash filter of nested loops, grouping. | It was the larger part of the gain in some queries, and the default build has it too. |

## What it gives

Sums in seconds, minimum of 5 runs, quiet machine (`TODO-JIT.md`, T8.6). `on` has PG's default thresholds, `force` cost 0:

| Workload | off | on | force |
|---|---|---|---|
| TPC-H SF1 | 13.01 | 8.85 | 8.58 |
| TPC-DS SF0.25 | 27.00 | 25.54 | 24.93 |

- No query is slower than 1.05x with `on`. With `force` two of TPC-DS are, 1.07 each.
- Largest gains with `on`, as part of the time without: TPC-H Q15 0.10, Q1 0.13, Q6 0.66, Q21 0.79; TPC-DS Q41 0.14, Q6 0.42, Q9 0.46, Q28 0.59. That of Q15 comes from `to_date` of literals, which a program has as a constant and the ordinary path
  computes for each row (ledger, JIT-P2-q15-stable-functions).
- On TPC-DS the gain is small because only 12 of the 99 queries cost more than `jit_above_cost`, and because most of the time is in joins, sorting and grouping.
- The changes in Go help with `jit = off` too: the default build takes 28.56 s for TPC-DS, before this work it was 40.23.

Where a query has less than it could, it is mostly because only the leading conjuncts of a qual become native (03 §3.3): `NOT LIKE` in Q16, `substr(...) IN` in Q22.
