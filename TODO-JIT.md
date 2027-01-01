# TODO-JIT

LLVM JIT for goopg. How it works, and why: `docs/design/jit/README.md`. This file has the list of tasks, the benchmark tables and the environment. What is postponed is in `.ralph/deferral_ledger.md`, rows `JIT-*`.
Branch `jit`, from `after-embd-pfdw` (38f5aabe0).

States: `[ ]` open, `[~]` in work, `[x]` done.

## P0 Design and baseline

- [x] T0.1 Survey: PostgreSQL's JIT, goopg's executor with TPC-H and TPC-DS profiles, go-llvm spike
- [x] T0.2 Design documents
- [x] T0.3 Agent review of the design: 2 reviews, 40 findings, all worked in (`docs/design/jit/review-20261231.md`)
- [x] T0.4 PostgreSQL 18.3 with LLVM in a private prefix, as a reference for EXPLAIN and for the gain
- [x] T0.5 `scripts/jit-bench.sh` (goopg and PG, both workloads; report, digests)
- [x] T0.6 Baseline; PG on TPC-DS measured completely with T8.6

## P1 Second build

- [x] T1.1 Shims `internal/port/gls` and `runtimeshim` for Go 1.27; tests under 1.27
- [x] T1.2 `cmd/goopg` body moved to `internal/goopgmain`
- [x] T1.3 Nested module `jit/`, `scripts/setup-llvm23.sh`, `scripts/build-goopg-jit.sh` (starts under `env -i`), licence notice
- [x] T1.4 One helper for the server binary in tests and scripts
- [x] T1.5 Hooks count `jit/` as code; `scripts/jit-gate.sh`; nightly stage
- [x] T1.6 JIT binary with `jit = off` against the default binary: not slower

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

- [x] T4.1 K1 in `seqScanOp`
- [x] T4.2 Server tests with the `interp` provider
- [x] T4.3 Regress and TPC-DS SF0.25 with `interp` forced

## P5 LLVM provider

Done on branch `jit-llvm`, merged into `jit`.

- [x] T5.1 Session, emission by object files, symbol check, trampoline, release
- [x] T5.2 Slice a: driver, deforming, int and time
- [x] T5.3 Slice b: numeric
- [x] T5.4 Slice c: strings and IN
- [x] T5.5 Slice d: CASE, boolean logic
- [x] T5.6 Fuzzing, guard pages, leaks, races, panics
- [x] T5.7 Benchmark, checkpoint: `jit` stays off; compile cost first (T5.9)
- [x] T5.8 Independent review of the code: 4 defects, all fixed (129b48623, e029fa5b1, 8e74026b8, 4d9d3da9a); second review, of the fixes and of T5.9: ledger, JIT-R2-*
- [x] T5.9 Compile cost: compilation in the background, a third of the compile time (654d2c826, 36fca1d41); all queries to be checked in the benchmark after P7

## P6 Nested loop filter (K4)

- [x] T6.1 Instead of a Go loop over column blocks: a hash filter for join filters with an equality, in every build (`join_nl_filter.go`)
- [x] T6.2 Native kernel for the other join filters, after 65,536 pairs (`join_nl_jit.go`)
- [x] T6.3 Benchmark

## P7 Plain aggregates (K2)

- [x] T7.1 Two-phase transition steps in program, interpreter and provider
- [x] T7.2 K2 in the executor, parameters, instrumentation of fused nodes (227c226c6)
- [x] T7.3 Benchmark of the affected queries; the full one follows

## P8 Grouped aggregates

Design: 03 §5.3. The analysis is under "Benchmarks", P8.

- [x] T8.1 Analysis: where the time goes, compared with PG 18.3; prototype of the Go part (not committed)
- [x] T8.2 Go: transitions chosen once, compiled grouping expressions, states in place (16c534835)
- [x] T8.3 Go: binary keys and an own hash table for `hashAgg` and the generic loop (16c534835, 6c7f5c459)
- [x] T8.4 `jitDatum` without the extra call per cell (Q1 lost 4 % with K2) (f943b3d2b)
- [x] T8.5 K3, up to 32,768 groups: interpreter, provider, executor (ee36a867c); shorter compilation of large programs
- [x] T8.6 Benchmark, checkpoint: with the default thresholds no query of TPC-H or TPC-DS is slower than 1.05x
- [x] T8.7 A kernel for batches of rows from Go: aggregates over joins, index scans, appends, subqueries (03 §5.3 (c))
- [x] T8.8 Third independent review, of P8: no wrong rows, crash, race or leak from P8; one speed defect, integer keys with some strides were up to 4 times slower in the hash table, fixed together with an older defect, the zone of timetz keys; the other older differences are in the ledger (JIT-R3-*)

- [x] T8.9 TPC-H Q2 with `jit = off`: 466 ms in the JIT build, 350 in the default build, same plan. Page faults of fresh memory, in every build; no defect of goopg, see "T8.6"
- [x] T8.10 The probe index of hash joins had the same defect as the table of groups with some strides, and is older than the JIT; it uses the same function now ("T8.10" below)

## P9 Bitmap scans, code cache

- [-] T9.1 K5 bitmap heap scan: measured, not worth building (03 §5.5; ledger, JIT-P9-bitmap-scan)
- [x] T9.2 Cache, single compilation of equal programs, eviction (`internal/jit/cache.go`, 04 §6)
- [x] T9.3 Benchmark of short queries

T9.1, own time of bitmap heap scans (EXPLAIN ANALYZE, `jit = off`). None has a filter, is lossy, or removes rows on recheck; 1 to 2 rows per page.

| Workload | Of all operator time | By query: ms (share of the query) |
|---|---|---|
| TPC-H SF1 | 333 of 50,016 ms, 0.7 % | Q17 323 (11 %), Q2 5.0 (0.8 %), Q21 3.4 (0.1 %), Q11 1.6 (0.9 %), Q20 0.5 (0.2 %) |
| TPC-DS SF0.25 | 167 of 108,571 ms, 0.15 % | Q53 67 (35 %), Q63 63 (37 %), Q54 23 (6.9 %), Q55 14 (40 %), Q3 1.2 (17 %), Q92 and Q32 0.2 |

With the default thresholds only Q17 and Q21 cost enough for the JIT. CPU profile of Q53: scan 48 % of the query, of that deforming 7 % of the query, copying of rows in Go 13 %, pages 24 %, qual 0; Q55: deforming 4.6 %. The profiles of Q17 and
Q54 had too few samples.

T9.2, before it was built (prototype without a limit, best of 5 runs, default thresholds, other work on the machine):

- One session, all queries: no difference beyond noise (TPC-H 0.711 and 0.709 of `off`, TPC-DS 0.942 and 0.956), but single queries: TPC-DS Q41 218 to 105 ms, Q6 93 to 80, Q28 94 to 83, Q9 109 to 99; TPC-H Q3 273 to 249, Q14 183 to 170.
- With cost 0: TPC-DS 0.954 to 0.919, TPC-H 0.706 to 0.699; Q13 52 to 22 ms, Q19 of TPC-H 46 to 28.
- CPU time of the compilations in one run of all queries: TPC-H 174 ms (18 kernels), TPC-DS 529 (39); with cost 0 315 (29) and 1980 (170).
- Several sessions with the same query, transactions per second, best of 3 runs of 5 s:

| Query | 1 session: off | JIT | JIT, cache | 16 sessions: off | JIT | JIT, cache |
|---|---|---|---|---|---|---|
| Q9 | 5.0 | 8.8 | 9.4 | 12.9 | 20.5 | 25.3 |
| Q10 | 4.13 | 4.14 | 4.16 | 24.1 | 23.4 | 25.0 |
| Q28 | 6.9 | 10.4 | 11.7 | 19.5 | 28.0 | 37.3 |
| Q35 | 9.1 | 9.4 | 9.6 | 30.1 | 27.8 | 32.0 |
| Q41 | 1.1 | 4.9 | 9.5 | 10.7 | 23.3 | 95.0 |
| Q88 | 3.32 | 3.36 | 3.44 | 7.80 | 7.79 | 7.87 |

T9.3, `scripts/jit-bench.sh`, best of 5 runs in ms (e8bd3b0e3, and the same with a limit of 0; default thresholds, Q19 with cost 0). The first run with JIT compiles, the others have the kernels of the cache:

| Query | off | no cache | cache | cache, first run |
|---|---|---|---|---|
| TPC-DS Q6 | 214 | 98 | 91 | 107 |
| TPC-DS Q9 | 176 | 94 | 81 | 112 |
| TPC-DS Q10 | 232 | 228 | 231 | 235 |
| TPC-DS Q28 | 148 | 107 | 94 | 121 |
| TPC-DS Q35 | 122 | 131 | 119 | 123 |
| TPC-DS Q41 | 1093 | 221 | 101 | 245 |
| TPC-DS Q88 | 316 | 321 | 311 | 330 |
| TPC-H Q3 | 283 | 258 | 277 | 291 |
| TPC-H Q6 | 122 | 85 | 81 | 87 |
| TPC-H Q14 | 218 | 183 | 197 | 209 |
| TPC-H Q19 | 37.3 | 25.2 | 13.0 | |

`off` is that of the run with the cache; Q3 and Q14 vary by more than the difference.

## P10 Completion

- [x] T10.1 Whole regress suite and isolation suite with JIT forced: no difference to `jit = off`, see below
- [x] T10.2 `jit_dump_bitcode`
- [x] T10.3 Default of `jit`: `on`, as in PostgreSQL. Owner decision, 2027-01-01, after T8.6 (no query slower than 1.05x) and T10.1
- [x] T10.5 Both builds use Go 1.27.5, `make build-jit`, `README.md` (owner's request, 2027-01-01)
- [x] T10.4 Findings moved into the design documents, ledger complete

### T10.5, default build with Go 1.26.8 and 1.27.5

Same source, GOAMD64=v3, `jit = off`, sum of the minimum of 2 x 3 runs, s:

| Go | TPC-H | TPC-DS |
|---|---|---|
| 1.26.8 | 14.13 | 28.90 |
| 1.27.5 | 14.47 | 28.35 |

The difference is as large as that between two servers of one build. Slower than 1.05x: TPC-H Q13 (1815 to 1908 ms), TPC-DS Q40 (21 to 25), Q86 (54 to 57), Q97 (238 to 252); faster than 0.95: three queries of TPC-H and seven of TPC-DS.

### T10.1, 6f5d24fd0 and c5e319cc7, LLVM, all thresholds 0, every statement waits for its kernels

| Suite | Compared | With `jit = off` | Forced | Kernels of the forced run |
|---|---|---|---|---|
| regress, twice | count and diff of 231 cases | 59 pass, 172 differ from PostgreSQL | the same | 6787 of scans (379 of them aggregate), 1224 of aggregates, 2 of nested loops; in 147 cases |
| isolation | result of 122 specs and of 126 test functions | 246 pass, 3 skipped | the same | 11081 of scans, 292 of aggregates; in 53 of 126 servers |

- Repeated for regress on 418ea42a9 (Go 1.27.5, with the hash join of T8.10 merged): the same counts; 6787 kernels of scans (374 aggregate), 1229 of aggregates, 2 of nested loops.
- Seven regress cases differ between the runs, and also between two runs with `jit = off`: xid (transaction ids), random, foreign_key (order of constraints), stats (times), oidjoins (ctids), publication (order of a column list that the query does
  not sort; no kernel runs in this case),
  type_sanity (order of rows that follows their place in pg_attribute, which depends on when vacuum runs). No compilation failed.
- The cases run one after the other in four servers, not in the parallel groups of PostgreSQL's schedule.
- 84 regress cases ran no kernel. Of the nested loops there were only 2, so the kernels of joins rest on TestJitJoin, the random tests and the digests.
- The runner ignores empty lines and the amount of white space.
- Not covered: the other tests of internal/testport (recovery, replication, contrib) with the JIT forced, and the change from Go to the kernel in the middle of a scan, which only happens without waiting; the digests of the benchmarks have that.

## Environment

- Worktree `/home/ryo/work/goopg/wt/jit`. `postgres` there is a symlink to the main tree's submodule directory (sources and `local_install`), and shows as `T postgres` in
  `git status`: **never stage it**. `tmp/pg183-inj` is a symlink too.
- Tests against PostgreSQL: `PATH=$PWD/postgres/local_install/bin:$PATH LD_LIBRARY_PATH=$PWD/postgres/local_install/lib`.
- LLVM 23.1.8: `~/.local/opt/llvm-23`, `source ~/.local/opt/llvm-23/env.sh`. Do not mix its `LD_LIBRARY_PATH` with other programs.
- PostgreSQL 18.3 with JIT (LLVM 20): `~/.local/opt/pg183-jit`. Run it without `LD_LIBRARY_PATH`, otherwise it takes the libpq of `local_install`.
- `postgres/local_install` was built without LLVM and with assertions: neither for JIT output nor for timing.
- The test servers of all worktrees share one memory limit of 22 GB. Heavy runs that overlap are throttled, and their times are worthless.

## Benchmarks

### P8 analysis, 39a56d87c, JIT off if not said otherwise

Aggregate nodes, self time from EXPLAIN ANALYZE with timing, ns per input row. Both engines have the same plans and rows in these nodes, except Q18, which PG runs in 5 processes.
The time of the instrumentation is in all numbers.

| Node | rows | goopg | PG 18.3 | PG, JIT forced |
|---|---|---|---|---|
| TPC-DS Q4, 3 nodes, 8 keys | 1.21 M | 1860 | 720 | 640 |
| TPC-DS Q59, 2 keys, 7 sums of CASE | 0.69 M | 990 | 268 | 228 |
| TPC-DS Q39, 3 keys, avg and stddev | 0.39 M | 965 | 351 | 317 |
| TPC-DS Q2, 1 key, 7 sums of CASE | 0.54 M | 862 | 245 | 233 |
| TPC-DS Q23, customer | 0.69 M | 861 | 449 | 523 |
| TPC-DS Q31, 3 keys | 0.67 M | 567 | 215 | 179 |
| TPC-H Q13, 150,000 groups | 1.53 M | 836 | 280 | 256 |
| TPC-H Q1, 4 groups, 8 aggregates | 5.92 M | 744 | 541 | 537 |
| TPC-H Q9, 2 keys | 0.32 M | 1520 | 452 | 420 |
| TPC-H Q18, 1.5 M groups | 6.00 M | 253 | 429 | 378 |

All grouped nodes of the 74 TPC-DS queries that PG has been measured with: goopg 9.2 s, PG 3.9 s; those over hash joins 6.0 and 2.3 s.

Where goopg's time goes, ms of CPU per run (`perf`, user mode, all aggregates of the query, without the nodes below). `state` is copying the states out and in, `lookup` has the hash of the key:

| Query | sum | evaluate keys | build key | lookup | state | arguments | transition | allocation | rest |
|---|---|---|---|---|---|---|---|---|---|
| DS Q4 | 1504 | 171 | 205 | 157 | 28 | 422 | 236 | 179 | 106 |
| DS Q23 | 1752 | 360 | 109 | 483 | 128 | 178 | 58 | 183 | 253 |
| DS Q39 | 580 | 54 | 58 | 164 | 54 | 32 | 44 | 35 | 138 |
| DS Q59 | 481 | 30 | 31 | 40 | 47 | 268 | 59 | 1 | 6 |
| DS Q31 | 232 | 42 | 58 | 55 | 21 | 20 | 15 | 4 | 18 |
| H Q1 | 4984 | 312 | 254 | 118 | 0 | 3288 | 838 | 0 | 175 |
| H Q13 | 866 | 49 | 0 | 464 | 236 | 33 | 33 | 12 | 39 |
| H Q18 | 1636 | 209 | 0 | 557 | 132 | 153 | 150 | 97 | 337 |
| H Q9 | 327 | 94 | 36 | 20 | 0 | 105 | 38 | 11 | 23 |

**(a) Go.** Prototype of about 200 lines in a private build, wall time in ms, minimum of 6 runs in 2 servers each; results equal. The state layout was only in the second build (Q13, Q18, Q44).

| Query | now | prototype | |
|---|---|---|---|
| DS Q59 | 849 | 608 | 0.72 |
| DS Q2 | 190 | 158 | 0.83 |
| DS Q31 | 819 | 688 | 0.84 |
| DS Q39 | 860 | 725 | 0.84 |
| DS Q23 | 2478 | 2103 | 0.85 |
| DS Q11 | 1505 | 1394 | 0.93 |
| DS Q44 | 233 | 217 | 0.93 |
| DS Q67 | 1403 | 1318 | 0.94 |
| DS Q74, Q22, Q4 | 373, 368, 3085 | 365, 372, 3176 | 0.98, 1.01, 1.03 |
| H Q13 | 2027 | 1704 | 0.84 |
| H Q1 | 1248 | 1096 | 0.88 |
| H Q18 | 3015 | 2692 | 0.89 |
| H Q9 | 556 | 530 | 0.95 |

Q4 is no measure of the idea: the prototype evaluates an argument twice if its scale differs from that of the sum, which happens there in many rows.

**(b) K3 over scans** (ee36a867c, without (a)), off and force, ms: Q1 1337 and 142, Q15 3458 and 337, Q10 593 and 497, Q13 2021 and 1815, Q3 279 and 260, Q4 129 and 125, Q16 287 and 275, Q18 2471 and 2437.
Before, Q1 took 991 ms with force. Compiling, before and after 61b433cea, ms: DS Q41 137 and 93, Q53 43 and 28, Q63 48 and 31, Q85 42 and 36, Q13 42 and 36, Q48 39 and 38.

**(c) Batches of rows from Go**, on top of (a) and (b), force, median of 3 runs, ms. Without a kernel for them, and with it:

| TPC-DS | without | with |
|---|---|---|
| Q59 | 456 | 340 |
| Q2 | 153 | 119 |
| Q97 | 234 | 197 |
| Q23 | 1793 | 1686 |

That is what had been estimated from the profile (at most 190, 35 and 130 ms for Q59, Q2 and Q23). All queries, median of 3 runs, 6c7f5c459 against 466ecb90d with force (TPC-H without Q15): the sum of TPC-DS goes from 26.1 to 25.7 s and
that of TPC-H from 8.6 to 8.4 s. No query is slower by more than the differences between the two with `off`, where they run the same code.

**Q1 since K2.** Real, but smaller than it looked: 5 servers each, alternating, 8 runs per server, median: 991 ms before K2, 1035 with it, 1000 with K2 and the old `jitDatum`. K2 moved the cases of
`jitDatum` into `jitScalar`, which is too large to be inlined, so K1 makes one more call and one more copy of a `Datum` per cell, 7 per row. With `jit = off` both binaries execute the same number of instructions. No kernel is offered or refused per page.

### T8.6, quiet machine, 750179111, GOAMD64=v3, sum of the minimum of 5 runs (PG: TPC-H 3, TPC-DS 2), s

`on` has the default thresholds. The results of all arms are equal. PG on TPC-H is the measurement of T5.7.

| Engine, workload | off | on | force | slower than 1.05x with `on` |
|---|---|---|---|---|
| goopg, TPC-H SF1 | 13.01 | 8.85 | 8.58 | none |
| goopg, TPC-DS SF0.25 | 27.00 | 25.54 | 24.93 | none |
| PG 18.3, TPC-H SF1 | 9.04 | 8.90 | 12.94 | Q3 1.06, Q10 1.06 |
| PG 18.3, TPC-DS SF0.25 | 85.64 | 87.11 | | Q10 4.78, Q35 3.08, Q28 1.38, Q88 1.36, Q9 1.31, Q41 1.29, Q23 1.08 |

- PG's sum on TPC-DS comes mostly from a few queries (Q74, Q6, Q4, Q1, Q14: 64 of the 87 s), whose plans it chooses badly on this data. By count PG is faster than goopg in 57 of the 99 queries. PG is built with -O2, without assertions.
- With `force` slower than 1.05x: TPC-DS Q92 and Q93, 1.07 each, minimum of 5.
- `on` against `off`: TPC-H Q15 0.10, Q1 0.13, Q6 0.66, Q21 0.79, Q12 0.80, Q10 0.81; TPC-DS Q41 0.14, Q6 0.42, Q9 0.46, Q28 0.59.
- First run of a query, where the kernels are compiled, sum: TPC-H 13.39 off, 9.35 on; TPC-DS 28.31 and 26.68. The slowest first runs (Q72, Q18, Q86) have no kernel with `on`.

`jit = off`, sum of the minimum of 2 x 3 runs, s:

| Binary | TPC-H | TPC-DS |
|---|---|---|
| before the JIT work (9b8b50af7) | 14.92 | 40.23 |
| default build | 13.70 | 28.56 |

No query of TPC-H is slower than 1.05x; of TPC-DS Q24 (15 to 16 ms), Q40 (20 to 22), Q82 (3 to 4) and Q90 (20 to 22).

**TPC-H Q2.** In these runs the JIT build needed 466 ms with `jit = off`, the default build 340 to 370, with equal plans and no kernel. The cause is neither the build nor Go 1.27 (T8.9): it is the price of fresh memory.
With `GOGC=off` nothing is reused, so each run of Q2 touches 200 MB of new pages (52,000 faults). After a process has used some GB, the kernel needs twice as long for each of them. A C program that only touches pages shows it too: 90 to
100 ms per 256 MB at first, 180 to 235 after about 4 GB. Why the kernel does so is not shown; it can be that the WSL2 host has to back the pages first.

| Servers, `jit = off`, `GOGC=off` | go1.26.8 default | go1.27.5 default | go1.27.5 JIT | JIT build of the runs above |
|---|---|---|---|---|
| Q2 14 times in a fresh server, 5 servers each | 350 to 360 | 350 to 360 | 350 to 360 | 345 to 360 |
| Q2 after 7 times Q1, 3 servers each: first runs, then after 9 to 13 runs | 345, 475 | 345, 480 | 350, 480 | 340, 485 |

With `GOGC=100` the runs that reuse memory take 265 to 280 ms. Comparisons of binaries have to alternate them, and take the minimum of several servers.

### T8.10, hash join on integer keys with a stride

1,000,000 probe rows, `jit = off`, no workers, minimum of 3, ms. "hit": all probes find a row; "miss": none does. PG 18.3 for comparison; before the JIT work (9b8b50af7) the times are those of "old". The third column is the mean number of entries
that a probe passes, old and new.

| Keys | probes | entries passed | old | new | PG |
|---|---|---|---|---|---|
| 2730, k * 1600000000 | hit | 424, 1 | 538 | 248 | 130 |
| 2730, k * 615 | hit | 90, 1 | 300 | 237 | 122 |
| 174762, k * 4300000 | hit | 295, 1 | 606 | 326 | 174 |
| 174762, k * 43000000 | hit | 112, 1 | 420 | 329 | 178 |
| 699050, k * 4300000 | hit | 936, 1 | 1730 | 573 | 346 |
| 699050, k * 4300000 | miss | 1.5, 4 | 847 | 526 | 303 |
| 699050, k | hit | 0, 8 | 573 | 493 | 319 |
| 174762, k * 165 | hit | 3, 1 | 291 | 317 | 168 |
| 174762, k * 165 | miss | 0.7, 4 | 230 | 275 | 132 |
| 699050, k * 3200000000 | hit | 0, 1 | 508 | 613 | 361 |

The last three are the price: strides that Fibonacci hashing spreads almost perfectly are mostly 5 to 10 % slower now, at worst 21 %. The usual joins are not slower: median of 12 runs in 3 servers each, new / old: TPC-H Q3 0.98,
Q9 0.96, Q18 1.01, TPC-DS Q23 1.00, Q59 1.02; the minima of Q18, Q23 and Q59 are within 1 %.

### T5.7, quiet machine, 773bc7e30, GOAMD64=v3, sum of the minimum of 5 runs (PG: 3), s

`on` has the default thresholds.

| Engine, workload | off | on | force | JIT used by `on` | slower than 1.05x with `on` |
|---|---|---|---|---|---|
| goopg, TPC-H SF1 | 13.58 | 10.11 | 12.39 | 11 of 22 | Q9 1.09, Q3 1.08, Q14 1.05 |
| goopg, TPC-DS SF0.25 | 29.27 | 28.69 | 36.30 | 12 of 99 | Q35 2.42, Q28 1.83, Q88 1.53, Q10 1.37, Q9 1.22, Q94 1.07 |
| PG 18.3, TPC-H SF1 | 9.04 | 8.90 | 12.94 | 11 of 22 | Q3 1.06, Q10 1.06 |

Largest gains: TPC-H Q15 0.10, Q18 0.82, Q1 0.85; TPC-DS Q41 0.23, Q6 0.52. Without Q15 the gain on TPC-H is 6 %.

`jit = off`, sum of the minimum of 2 x 3 runs, s:

| Binary | TPC-H | TPC-DS |
|---|---|---|
| before the JIT work (9b8b50af7) | 14.77 | 40.45 |
| default build | 14.36 | 30.70 |
| JIT build (go1.27.5) | 14.09 | 29.89 |

The numbers of P5 and P6 below are older; other work ran at the same time.

### T5.9, `on` / `off` with default thresholds, minimum of 15 runs, load 6 to 7

| Query | T5.7 | background compilation |
|---|---|---|
| TPC-DS Q35 | 2.42 | 0.98 |
| TPC-DS Q28 | 1.83 | 0.71 |
| TPC-DS Q88 | 1.53 | 1.01 |
| TPC-DS Q10 | 1.37 | 1.01 |
| TPC-DS Q9 | 1.22 | 0.65 |
| TPC-DS Q94 (no kernel) | 1.07 | 1.01 |
| TPC-H Q9 | 1.09 | 0.97 |
| TPC-H Q3 | 1.08 | 0.97 |
| TPC-H Q14 | 1.05 | 0.92 |

Compile time: 16 fixed-length columns 9.0 to 3.4 ms, 16 mixed columns 31 to 9.8 ms; 90 % of the rest is emission.

### P5, compile time and scan kernel (micro-benchmark)

Compile 3.4 to 28 ms up to 16 columns. Kernel with deforming of 16 columns about 4.8 ns a row; the Go page qual 152 ns, on other data (order of magnitude only).

### P6, TPC-DS SF0.25, minimum of 3 rounds of 2 runs, ms

Compare only the first two columns with each other, and the last two: `goopg-jit` is built with go1.27.5 and GOAMD64=v3, the others with go1.26.8 and v1.

| Query | before | hash filter | `goopg-jit`, `jit = off` | `goopg-jit`, forced |
|---|---|---|---|---|
| Q74 | 8503 | 449 | 336 | 371 |
| Q4 | 4067 | 3318 | 3207 | 3229 |
| Q11 | 2083 | 1852 | 1405 | 1400 |
| Q95 | 1246 | 934 | 922 | 995 |
| all 99, one run each | 51.4 s | 42.1 s | 30.7 s | 38.3 s |

### P6, joins of 20,000 x 2,000 rows without a usable equality, s

| Join filter | off | forced |
|---|---|---|
| range | 2.4 | 0.07 |
| OR | 3.2 | 0.16 |
| arithmetic | 8.4 | 0.12 |
| numeric(12,2) | 8.4 | 0.26 |
| date range | 2.6 | 0.10 |
| text | 2.6 | 0.21 |
| NOT EXISTS | 1.5 | 0.07 |
| range and `length()` | 2.7 | 0.13 |
