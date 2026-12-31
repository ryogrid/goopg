# TODO-JIT

LLVM JIT for goopg. Design: `docs/design/jit/README.md`. This file has the state of the work, and it is the first place for findings and changes of plan;
settled ones move into the design documents. Branch `jit`, from `after-embd-pfdw` (38f5aabe0).

States: `[ ]` open, `[~]` in work, `[x]` done.

## P0 Design and baseline

- [x] T0.1 Survey: PostgreSQL's JIT, goopg's executor with TPC-H and TPC-DS profiles, go-llvm spike
- [x] T0.2 Design documents
- [x] T0.3 Agent review of the design: 2 reviews, 40 findings, all worked in (`docs/design/jit/review-20261231.md`)
- [x] T0.4 PostgreSQL 18.3 with LLVM in a private prefix, as a reference for EXPLAIN and for the gain
- [x] T0.5 `scripts/jit-bench.sh` (goopg and PG, both workloads; report, digests)
- [ ] T0.6 Baseline: TPC-H and TPC-DS, goopg; PG with JIT off and on

## P1 Second build

- [x] T1.1 Shims `internal/port/gls` and `runtimeshim` for Go 1.27; tests under 1.27
- [x] T1.2 `cmd/goopg` body moved to `internal/goopgmain`
- [x] T1.3 Nested module `jit/`, `scripts/setup-llvm23.sh`, `scripts/build-goopg-jit.sh` (starts under `env -i`), licence notice
- [x] T1.4 One helper for the server binary in tests and scripts
- [x] T1.5 Hooks count `jit/` as code; `scripts/jit-gate.sh`; nightly stage
- [ ] T1.6 JIT binary with `jit = off` against the default binary: tests and speed

## P2 Provider-independent layer

- [x] T2.1 `internal/jit`: flags, `Provider`, `Register`, `Context`, lifetime, `Instrumentation`
- [x] T2.2 Settings read at executor start (with -1), top-level cost, workers get the context
- [x] T2.3 `pg_jit_available()`
- [x] T2.4 EXPLAIN block: text, JSON, XML, YAML; plain EXPLAIN
- [x] T2.5 Ledger rows for what is out of scope

## P3 Programs

- [x] T3.1 `Program`, steps, validation, key, state block layout
- [x] T3.2 Reference interpreter
- [x] T3.3 Builder from slab, plan expression and column types
- [x] T3.4 Differential tests against the Go executor

## P4 Scan kernel, Go side

- [~] T4.1 K1 in `seqScanOp`
- [~] T4.2 Server tests with the `interp` provider
- [~] T4.3 Regress and TPC-DS SF0.25 with `interp` forced

## P5 LLVM provider

Branch `jit-llvm`, at the same time as P4.

- [~] T5.1 Session, emission by object files, symbol check, trampoline, release
- [~] T5.2 Slice a: driver, deforming, int and time
- [~] T5.3 Slice b: numeric
- [~] T5.4 Slice c: strings and IN
- [~] T5.5 Slice d: CASE, boolean logic
- [~] T5.6 Fuzzing, guard pages, leaks, races, panics
- [ ] T5.7 Benchmark, checkpoint

## P6 Nested loop filter (K4)

- [ ] T6.1 Column blocks and a Go loop over them; benchmark
- [ ] T6.2 Native loop
- [ ] T6.3 Benchmark

## P7 Plain aggregates (K2)

- [ ] T7.1 Two-phase transition steps in program, interpreter and provider
- [ ] T7.2 K2 in the executor, parameters, instrumentation of fused nodes
- [ ] T7.3 Benchmark

## P8 Grouped aggregates (K3)

- [ ] T8.1 Group table in the interpreter
- [ ] T8.2 Group table in the provider
- [ ] T8.3 Flush into the generic loop (Partial) and `hashAgg` (Simple)
- [ ] T8.4 Benchmark, checkpoint

## P9 Bitmap scans, code cache

- [ ] T9.1 K5 bitmap heap scan
- [ ] T9.2 Cache, single compilation of equal programs, eviction
- [ ] T9.3 Benchmark of short queries

## P10 Completion

- [ ] T10.1 Whole regress suite with JIT forced
- [ ] T10.2 `jit_dump_bitcode`
- [ ] T10.3 Default of `jit`
- [ ] T10.4 Findings moved into the design documents, ledger complete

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
| 2026-12-31 | Go 1.27 switches off goopg's runtime shims: temporary enums of other sessions become visible, WAL insertion uses one stripe | P1 first |
| 2026-12-31 | `LLJIT` resolves process symbols by default, and LLVM creates `memcpy` and `__udivti3` calls | symbol check of the object, 04 §1 |
| 2026-12-31 | Compile time grows quickly with the number of columns (400 columns: up to 0.8 s) | limits, 03 §3.4 |
| 2026-12-31 | Grouped aggregates in default plans are Partial and do not use `hashAgg` | K3 has two receivers |
| 2026-12-31 | A context reference is held by the statement and by each worker goroutine, not by operators: `Close` does not run after a panic | 02 to be corrected in P10 |
| 2026-12-31 | goopg's plan cache does not know the `jit*` settings; the flags are decided at every execution | ledger, JIT-P2-generic-plan-flags |
| 2026-12-31 | `jit/go.mod` needs `godebug default=go1.25`, otherwise the two binaries run with different GODEBUG defaults | done in P1 |
| 2026-12-31 | apt.llvm.org deletes old builds, so the pinned URLs of `setup-llvm23.sh` can stop working | `GOOPG_LLVM_DEBS` takes local copies (`~/.local/opt/llvm-23-debs`) |
| 2026-12-31 | `jit-gate.sh` has no TPC runs with JIT forced yet | add when the provider generates code (T5.6) |
| 2026-12-31 | `gls` `TestBackendIDRoundTrip` fails with `-tags noLinkname` with both Go versions | check whether it is older than this branch |
| 2026-12-31 | `TestPort_PostgresFdwMixedShards`: the lost row is fixed by f68fcdc3e (0 of 8 runs, 4 of 8 without it); one run with the fix failed at the commit order check, cause unknown | examine apart from the JIT |
| 2026-12-31 | Coverage of the program builder, sequential scans. TPC-H: 24 quals fully, 2 in part, 8 not, 19 without a qual. TPC-DS: 216, 3, 6, 233. Refused: LIKE 6, `to_date` 4, `substr` 3, sublink values 8, `/` 2 | K1 covers nearly all scans of both workloads |
| 2026-12-31 | The programs ignore NOT NULL and always read the null bitmap (safer for damaged tuples); the state block has offsets instead of pointers | 03 §4.2, 04 §3 to be corrected |
| 2026-12-31 | Casts are refused, also those the planner adds to CASE and COALESCE | to be solved for K2 (P7) |
| 2026-12-31 | Older defect, not from the JIT: `char(n)` compared with a text that looks like a pg_lsn matches as a pg_lsn in the row path | ledger, JIT-P3-bpchar-lsn-compare |
| 2026-12-31 | Go fuzzing with 16 workers on a loaded host ends with "fuzzing process hung", the input passes alone | fuzz with `-parallel 4` |
| 2026-12-31 | Proposed outside the JIT: fold stable functions once per execution (Q15: 46 % of its time) | ledger, T2.5 |

## Benchmarks

(none yet)
