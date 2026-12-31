# 05 Safety and testing

## 1. What can end the server

| Risk | Prevention |
|---|---|
| fault in generated code | every tuple access bounds-checked (04 §3); output indexes are bounded, since pages with more than 291 visible tuples take the Go path and the call asserts the count; no pointer from a tuple is followed; fuzzing with damaged pages |
| endless loop in generated code | the only backward edges are the driver, the digit loop, string loops and the group table probe, all with a counter |
| LLVM fatal error | no target intrinsics, host CPU only, `Verify` before code generation, limits on program size |
| LLVM memory | not counted by `GOMEMLIMIT`; limited number of compilations at once, size limit, bounded cache |
| code freed while running | reference counts; a worker holds one until it ends, and releases the contexts of the functions that it runs itself |
| Go memory misuse | no Go pointers in C memory; `GOEXPERIMENT=cgocheck2` run of the tests |
| stack | generated code has only small allocas and runs on the system stack of cgo |

An emergency switch exists by nature: `jit = off` in `postgresql.conf`.

A damaged page that passes `PageHeapTupleAt` must not fault: the native reader has the same checks as `locate`.

## 2. Long calls

A native call blocks cancel and delays garbage collection only for its own length: one page, microseconds. The driver never loops over several pages.

## 3. Unit tests

1. `internal/jit`: flags against a table derived from planner.c; program validation; key stability; block layout.
2. Reference interpreter against the Go executor: for random schemas, rows and quals, `interp` and `evalFastExpr` agree, or `interp` says `redo`. Runs in the default build.
3. Provider against the interpreter: for the same random programs, the state block is byte-identical. Runs in `jit/`.
4. Fuzzing of 3 with damaged tuples (offsets, lengths, headers): no fault, the same verdicts.
5. Pages are placed against an `mmap` guard page, so that reading too far faults; more than 291 rows, unaligned tuples, strings ending at byte 8192, a block of another layout.
6. The generic CPU baseline as well as the host CPU.
7. A panic injected into an operator: no leak, no code freed while a worker runs.
8. The Go executor, interpreter and LLVM run on the same input: 2 and 3 alone miss an error of the program builder that both evaluators share.
9. The share of `redo` is reported, so that a test that only compares `redo` with `redo` is noticed; the tests assert minimum pass shares.
10. The kernel that comes late: a scan or join gets it before a random row and returns the same rows, with the same counters, as without it.
11. Leak test: 10,000 compile and release cycles with flat RSS; concurrent compile, run and release under `-race` (which does not see native accesses).

## 4. Server tests

- SQL tests in `internal/testport` with `jit_above_cost = 0`: each kernel, NULLs, overflow errors and their position, order of errors, LIMIT, rescans, cursors,
  prepared statements, parallel plans, cancel, ALTER TABLE between executions, fast defaults, TOAST. They run with the `interp` provider in the default build, and with LLVM
  in the JIT build. They run with `GOOPG_JIT_WAIT=1` (02 §3), so that what is compiled does not depend on time; `TestJitBackground` runs without it, in 8 sessions with cancels and errors. `GOOPG_TEST_BINARY` selects the server binary, but only `cluster.New` reads it; about ten tests and `tpcds-sf025-regression.sh` build `./cmd/goopg` themselves. One helper
  replaces these.
- EXPLAIN output against the PG build with JIT (`--with-llvm`, private prefix), numbers masked.
- The whole regress suite and the TPC-DS SF0.25 gate with JIT forced on (`jit = on`, all three costs 0), compared with the same run with JIT off. This is how
  PG's own CI covers its JIT.
- TPC-H: result digests of the 22 queries, JIT off against on.

Every such run asserts `pg_jit_available()` and that kernels were really used by the query itself, not only by its EXPLAIN ANALYZE (a counter in the log or EXPLAIN), otherwise it proves nothing.
The runs with JIT forced on need `GOOPG_JIT_WAIT=1` too, or many short queries end before their kernels are there. For the two TPC workloads that is `scripts/jit-bench.sh --arms off,force-wait`: it compares the
digests, counts the kernels that ran in the queries themselves by the messages in the server's log, and fails if there are fewer than expected.

## 5. Gates

`scripts/jit-gate.sh`: vet and test in `jit/`, forced-JIT SF0.25 sweep, TPC-H digests. If LLVM is missing it reports SKIP with a non-zero exit code, never success.
The gates of the root module stay as they are and must pass as before. The commit hooks count `jit/` as code and know the stamp of this gate; the nightly run has a stage for it.

## 6. Benchmarks

`scripts/jit-bench.sh`: the yardstick of the project (D9).

- TPC-H SF1 (22 queries) and TPC-DS SF0.25 (99 queries) on private clones, never on the reference clusters; no ANALYZE; removed afterwards. Free disk is checked first.
- For each query: `jit = off` and `jit = on`, with the default thresholds and with cost 0 (arms `on` and `force`; operators do not wait for the compiler in either), alternating in the same server so that server age and cache are equal. At least 5 runs, minimum and median.
  Execution time, JIT time and the number of functions are recorded. Kernels stay for later runs (04 §6), so only the first run of an arm compiles: the minimum is the time with a warm cache, and the first run is in `raw.tsv`.
- The default binary against the JIT binary with `jit = off`: a loss from Go 1.27 or from linking LLVM would not be seen inside one server.
- Parallelism: default, and serial as a second table.
- The same queries on the PG 18.3 build with LLVM, JIT off and on: what PG gains is the reference for the goal.
- Results are checked by digest in the same run.
- Reported: per query ratio, total, geometric mean, and the queries that got slower. Micro-benchmarks only explain results; they do not replace them.
- Improvements of the Go path (constant folding, IN lists, line pointers) are measured apart from the JIT.
