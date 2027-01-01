# 05 Safety and testing

## 1. What can end the server

| Risk | Prevention |
|---|---|
| fault in generated code | every access to a tuple is bounds-checked (04 §3), as in the Go path; no pointer from a tuple is followed; a page with more than 291 visible tuples takes the Go path, and `State.Run` checks the row numbers before the call and what the kernel returns after it |
| endless loop in generated code | the only backward edges are those of the driver, of digits, strings and list searches, and of the probe of the group table, all with a counter |
| LLVM fatal error | no target intrinsics, host CPU only, `Verify` before code generation, limits on program size (03 §3.4) |
| symbol that is not there | the object may refer to a fixed list only (04 §1) |
| LLVM memory | not counted by `GOMEMLIMIT`; a limited number of compilations at once, the limits on size, the bounded cache (04 §6) |
| code or state block freed while it is used | references of the statement and of each worker (02 §3) |
| Go memory misuse | no pointers in state blocks, no Go pointers in C memory; page and rows are passed for the length of the call |
| stack | generated code has no stack variables of its own, and runs on the system stack of cgo |

A failed `calloc` of a state block is a panic, which ends the query and not the server. The emergency switch is `jit = off` in `postgresql.conf`.

## 2. Long calls

A native call blocks cancel and delays garbage collection only for its own length: one page or one block of 1024 rows, microseconds. The driver never loops over several.

## 3. Unit tests

The same input goes through three evaluators: the ordinary Go path, the reference interpreter of `internal/jit`, and LLVM. Comparing only the last two would miss an error of the program builder, which both share.

**`internal/jit`** (default build): flags against a table derived from planner.c (`TestFlags`); validation, keys and layout of programs; life cycle of contexts and entries; the cache; the interpreter on cases with known results; `FuzzInterpreterDamage`.

**`internal/executor`** (default build, with the interpreter as provider; `jit-gate.sh` runs the same tests with LLVM):

| Test | Compares with the ordinary path |
|---|---|
| `TestJitProgramsAgreeWithGo`, `FuzzJitPrograms` | verdicts and output of random quals over random rows, also over damaged pages |
| `TestJitScanAgreesWithGo` | rows and counters of random scans, where the kernel can come before a random row |
| `TestJitAggAgreesWithGo`, `TestJitGroupsAgreeWithGo`, `TestJitAggBatchesAgreeWithGo` | the same for K2, K3 and batches |
| `TestJitJoinAgreesWithGo` | the same for K4, with all join types |
| `TestJitWorkers`, `TestJitWorkerFunctions`, `TestJitPanic` | no context is left, and none freed early, with workers, functions and a panic in an operator |

Others pin when kernels are compiled, replaced and given up, rescans, spilled groups, and which expressions have a program.

**`jit/llvmjit`**: `TestRandomPrograms`, `-Aggregates`, `-Groups`, `-Joins`, `-Batches` compare the provider with the interpreter; `FuzzKernel` and `FuzzBatch` do so for damaged input.

- The whole state block has to be the same byte for byte, also what is not to be written.
- Each program runs in up to six variants: with and without the code for null bitmaps, OPT3, deforming off, and for a generic x86-64 as well as for the host's processor.
- Pages and state blocks are placed against an `mmap` guard page, so that one byte too far faults; `TestPageEnd` and `TestRowBounds` have the borders.
- The shares of `pass` and `redo` are asserted (at least 25 % pass, at most 35 % `redo` for sound pages), as a test that only compares `redo` with `redo` proves nothing.
- `TestNoLeak`: 1000 compilations and releases add at most 16 MB (`GOOPG_JIT_LEAK_CYCLES` for more). `TestConcurrentUse` and `TestWorkersShareKernel` also run under `-race`, which does not see native accesses.

Fuzzing by hand needs `-parallel 4`: with 16 workers on a loaded host Go reports "fuzzing process hung or terminated" for inputs that pass alone.

## 4. Server tests

`internal/testport`: `TestJitScan`, `TestJitScanExtended` and `TestJitJoin` compare results, errors with all their fields, and counters with `jit` off and forced; `TestJitBackground` runs 8 sessions with cancels and errors.

- They take the interpreter, or the provider of the server that `GOOPG_TEST_BINARY` names. All tests take that binary from one helper, `internal/testutil/serverbin`; `tpcds-sf025-regression.sh` knows the variable too.
- `GOOPG_JIT_WAIT=1` (02 §3) makes what is compiled independent of time. `TestJitBackground` runs without it.
- The regress suite, or any other test, can run with JIT forced by `jit = on` and the three costs 0 in `postgresql.conf`. It needs `GOOPG_JIT_WAIT=1` too, or many short queries end before their kernels are there. So PG's own CI covers its JIT.
- EXPLAIN output is compared with that of a PG 18.3 with LLVM (`TestExplainJIT`), numbers masked.
- The two TPC workloads: `scripts/jit-bench.sh --arms off,force-wait` compares the digests of all queries, counts the kernels that ran in the queries themselves by the messages in the server's log, and fails if there are fewer than expected.
  A run that does not know that kernels were used proves nothing.

## 5. Gates

`scripts/jit-gate.sh`: vet of `jit/`, its tests with the checks of the bindings, the same under `-race` with the release build of the bindings, the JIT tests of `internal/executor` with LLVM, and the build of the server, which is started once. If LLVM is
missing it reports SKIP-BLOCKED with exit code 3, never success. It has no TPC run; that is `jit-bench.sh`, by hand (ledger, JIT-P10-gate-without-tpc).

The commit hooks count `jit/` as code, and ask for the stamp of this gate when `jit/` or `internal/jit/` changes. The nightly run has a stage for it (`ci/batch/stages/stage-jit.sh`). The gates of the root module do not need LLVM.

## 6. Benchmarks

`scripts/jit-bench.sh`: the yardstick of the project (D9).

- TPC-H SF1 (22 queries) and TPC-DS SF0.25 (99 queries) on private clones, never on the reference clusters; no ANALYZE. Free disk is checked first.
- Arms: `off`, `on` with the default thresholds, `force` with cost 0; operators do not wait for the compiler in any of them. They alternate in one session of one server, so that server age and cache are equal. The report has minimum and median of 5 runs,
  JIT time and number of functions. Kernels stay for later runs (04 §6), so only the first run of an arm compiles: the minimum is the time with a warm cache, and the first run is in `raw.tsv`.
- The default build is compared with the JIT build, and with the state before this work, in runs with `jit = off`, as a loss from another Go version or from linking LLVM would not be seen inside one server.
- The same queries on PG 18.3 with LLVM, JIT off and on: what PG gains is the reference for the goal.
- Results are checked by digest in the same run.
- Reported: ratio per query, total, geometric mean, and the queries that got slower. Micro-benchmarks only explain results; they do not replace them.

The results are in `TODO-JIT.md`.
