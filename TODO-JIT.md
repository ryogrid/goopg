# TODO-JIT

LLVM JIT for goopg. Design: `docs/design/jit/README.md`. This file has the state of the work, and it is the first place for findings and changes of plan;
settled ones move into the design documents. Branch `jit`, from `after-embd-pfdw` (38f5aabe0).

States: `[ ]` open, `[~]` in work, `[x]` done.

## P0 Design and baseline

- [x] T0.1 Survey: PostgreSQL's JIT, goopg's executor with TPC-H and TPC-DS profiles, go-llvm spike
- [x] T0.2 Design documents
- [~] T0.3 Agent review of the design, findings settled
- [x] T0.4 PostgreSQL 18.3 with LLVM in a private prefix, as a reference for EXPLAIN and for the gain
- [ ] T0.5 `scripts/jit-bench.sh`
- [ ] T0.6 Baseline: TPC-H and TPC-DS, goopg; PG with JIT off and on

## P1 Provider-independent layer

- [ ] T1.1 `internal/jit`: flags, `Provider`, `Register`, `Context`, `Instrumentation`
- [ ] T1.2 Settings read at executor start (with -1), top-level cost, workers get the context
- [ ] T1.3 `pg_jit_available()`
- [ ] T1.4 EXPLAIN block: text, JSON, XML, YAML; plain EXPLAIN
- [ ] T1.5 Ledger rows for what is out of scope

## P2 Programs

- [ ] T2.1 `Program`, steps, validation, key, block layout
- [ ] T2.2 Reference interpreter
- [ ] T2.3 Builder from the slab
- [ ] T2.4 Differential tests against the Go executor

## P3 Scan kernel, Go side

- [ ] T3.1 K1 in `seqScanOp`
- [ ] T3.2 Server tests with the `interp` provider
- [ ] T3.3 Regress and TPC-DS SF0.25 with `interp` forced

## P4 LLVM provider

- [ ] T4.1 `internal/goopgmain`, nested module `jit/`, `scripts/setup-llvm23.sh`, `scripts/build-goopg-jit.sh`
- [ ] T4.2 Session, emission by object files, trampoline, release
- [ ] T4.3 Deform functions
- [ ] T4.4 Expression functions, K1 driver
- [ ] T4.5 Provider against interpreter, fuzzing, leaks, races
- [ ] T4.6 `scripts/jit-gate.sh`
- [ ] T4.7 Benchmark, checkpoint

## P5 Plain aggregates

- [ ] T5.1 Transition steps in program, interpreter and provider
- [ ] T5.2 K2 in the executor, instrumentation of fused nodes
- [ ] T5.3 Benchmark

## P6 Grouped aggregates

- [ ] T6.1 Group table in interpreter and provider
- [ ] T6.2 K3 in `hashAgg`
- [ ] T6.3 Benchmark

## P7 Joins and bitmap scans

- [ ] T7.1 K4 nested loop filter
- [ ] T7.2 K5 bitmap heap scan
- [ ] T7.3 Benchmark, checkpoint

## P8 Code cache

- [ ] T8.1 Cache, single compilation of equal programs, eviction
- [ ] T8.2 Benchmark of short queries

## P9 Completion

- [ ] T9.1 Whole regress suite with JIT forced
- [ ] T9.2 `jit_dump_bitcode`
- [ ] T9.3 Default of `jit`
- [ ] T9.4 Findings moved into the design documents, ledger complete

## Environment

- Worktree `/home/ryo/work/goopg/wt/jit`. `postgres` there is a symlink to the main tree's submodule directory (sources and `local_install`), and shows as `T postgres` in
  `git status`: **never stage it**. `tmp/pg183-inj` is a symlink too.
- Tests against PostgreSQL: `PATH=$PWD/postgres/local_install/bin:$PATH LD_LIBRARY_PATH=$PWD/postgres/local_install/lib`.
- LLVM 23.1.8: `~/.local/opt/llvm-23`, `source ~/.local/opt/llvm-23/env.sh`. Do not mix its `LD_LIBRARY_PATH` with other programs.
- PostgreSQL 18.3 with JIT (LLVM 20): `~/.local/opt/pg183-jit`. Run it without `LD_LIBRARY_PATH`, otherwise it takes the libpq of `local_install`.
- `postgres/local_install` was built without LLVM and with assertions: neither for JIT output nor for timing.

## Findings and changes of plan

| Date | Finding | Effect |
|---|---|---|
| 2026-12-31 | Owner: x86-64 Linux only | D8 |
| 2026-12-31 | Owner: judge the effect on OLAP workloads, TPC-H and TPC-DS | D9, 05 §6 |
| 2026-12-31 | `LLJIT.AddIRModule` crashes with concurrent use and leaks; the object route does not | D4 |
| 2026-12-31 | The default `jit_above_cost` is exceeded by 11 of 22 TPC-H and 12 of 99 TPC-DS SF0.25 queries | benchmarks run with default thresholds and with cost 0 |
| 2026-12-31 | A large part of the TPC-DS expression time is in nested loop filters | K4 |

## Benchmarks

(none yet)
