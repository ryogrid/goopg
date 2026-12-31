# JIT compilation for goopg

Status: design, 2026-12-31, revised after two agent reviews (40 findings; [review-20261231.md](review-20261231.md)). Progress, open questions and new findings: `TODO-JIT.md` in the repository root. When a
finding there is settled, it moves into these files.

| File | Content |
|---|---|
| [01-architecture.md](01-architecture.md) | goals, scope, what is ported and what differs, packages, build |
| [02-control-flow.md](02-control-flow.md) | decision, compile, execute, release; GUCs, EXPLAIN, functions |
| [03-programs-and-kernels.md](03-programs-and-kernels.md) | the step program, the kernel ABI, the kernels, exact semantics |
| [04-provider-llvm.md](04-provider-llvm.md) | the LLVM provider: session, code generation, deforming, emission, cache |
| [05-safety-and-testing.md](05-safety-and-testing.md) | what may crash the server and how it is prevented, tests, gates, benchmarks |
| [06-implementation-plan.md](06-implementation-plan.md) | phases, exit criteria, order of work |
| [reference-postgres-jit.md](reference-postgres-jit.md) | survey: PostgreSQL 18.3's JIT |
| [reference-goopg-executor.md](reference-goopg-executor.md) | survey: goopg's executor, profiles of TPC-H and TPC-DS |
| [reference-go-llvm-spike.md](reference-go-llvm-spike.md) | survey: go-llvm, measured costs |

## Decisions

| # | Decision | Reason |
|---|---|---|
| D1 | The scope is PostgreSQL's: expressions (quals, projections, aggregate transitions, hash keys) and tuple deforming. Scans, visibility, hash tables, sorting and join control stay in Go. | It is a port. |
| D2 | The unit of a native call is a batch (a page, or a block of inner rows), not a tuple. | A cgo call costs 25 ns; with 8 rows or fewer per call native code loses to Go. |
| D3 | The structure of PG's JIT is kept: a provider-independent layer (`jit.c`), a list of expression steps (`ExprState`), and a provider that translates each step (`llvmjit_expr.c`) and generates deform functions (`llvmjit_deform.c`). A driver loop over the batch is added around them. | Reviewable against the C source. |
| D4 | Innermost layer: `github.com/kkkunny/go-llvm` with its `jit` package (`LLJIT`, `ResourceTracker.AddObjectFile`, `Lookup`). Machine code comes from `target.TargetMachine.Emit`. `LLJIT.AddIRModule` is not used. | `AddIRModule` corrupts memory if used concurrently, and leaks. |
| D5 | The JIT is a nested Go module `jit/` with its own `main`. The default build has no `import "C"` of ours, no LLVM and no new Go version. | Like PG with and without `--with-llvm`. |
| D6 | Native code never raises an error and never calls Go. A row that it cannot judge is given back ("redo"), and the Go executor evaluates it. | Error texts, order of errors and rare cases stay exact. |
| D7 | Every memory access to a tuple is bounds-checked in generated code. | A fault ends the server with all sessions. |
| D8 | Only x86-64 Linux. | Owner decision, 2026-12-31. |
| D9 | The effect is judged on TPC-H and TPC-DS, per query, JIT off against on. | Owner decision, 2026-12-31. |

## What to expect

With the native part made free, all that PG's JIT covers is 41 % of the TPC-H SF1 time (at most 1.7x in total) and 35 % of
the 16 slowest TPC-DS SF0.25 queries (at most 1.5x). Single queries can gain more: TPC-H Q1 5.2x, Q19 4.5x, Q22 2.9x; TPC-DS Q41
7.4x, Q74 2.5x, Q59 2.4x. These are bounds, not forecasts (`reference-goopg-executor.md` §9).

They also count work that this design does not reach, because only the leading supported conjuncts of a qual become native (03 §3.3):

| Query | Why it is not reached, or only in part |
|---|---|
| Q15 | both conjuncts call `to_date()`. Folding stable functions once per execution is a change of the Go path, not of the JIT; proposed separately |
| Q22 | the scan of `customer` starts with `substr(...) IN`; only the InitPlan's `c_acctbal > 0` is native |
| Q16 | `NOT LIKE` stops the program after the first conjunct; most of the expression time is in IN lists |
| Q41 (TPC-DS) | needs parameters of the outer query in programs; supported by the step `PARAM` |

Reached with full effect: Q1 (K3), Q6 (K2), Q19, Q12, Q14, Q10, Q21 (K1), Q41 (K2), Q74 and parts of Q4, Q11, Q95 (K4).
