# TPC-DS Benchmark on goopg — Workflow

> **Location note (2026-07-27):** everything TPC-DS lives under `bench/tpcds/`
> — clusters in `runtime_goopg/` (goopg SF=1 :65436, SF=0.25 :65437) and
> `runtime/pgdata` (PostgreSQL reference :65438, dbs `tpcds`/`tpcds025`).
> Env: `bench/tpcds/env_tpcds.sh`. Lifecycle:
> `bench/tpcds/server.sh {start|stop|status} [sf1|sf025|pg|all]`.
> Port map + cross-benchmark picture: repo-root `CLAUDE.md`.

## Prerequisites

```bash
# 1. Clone the TPC-DS toolkit (if not already done)
git clone https://github.com/celuk/tpcds-postgres.git third-party/tpcds-postgres

# 2. Python 3 available (for data conversion and query splitting)
python3 --version
```

## State machine

```
State 1                   State 2                       State 3
(clean clone)             (tools + data + queries)      (DB loaded + analyzed)
     │                         │                            │
     ├─ tpcds-setup.sh ───────►│                            │
     │                         ├─ tpcds-load.sh ───────────►│
     │                         │                            ├─ tpcds-run.sh ──► results
     │                         │                            │
     ▼                         ▼                            ▼
  third-party/             bench/tpcds/runtime_goopg/    bench/tpcds/runtime_goopg/
  tpcds-postgres/          tpcds-data/                   tpcds-results/
  (repo cloned)            ├── *.tsv (COPY-ready)        └── results.txt
                           └── queries/
                               └── query*.sql (PG-fixed)
```

## Step-by-step

### State 1 → State 2: Setup

```bash
# One-time: compile TPC-DS toolkit, generate SF=1 data,
# convert to COPY-ready TSV, generate & fix 99 queries
scripts/tpcds-setup.sh
```

**What it does:**
1. Compiles `dsdgen` + `dsqgen` (with `-fcommon` for GCC>=10)
2. Generates SF=1 `.dat` files (pipe-delimited) via `dsdgen`
3. Converts each `.dat` → `.tsv` (tab-delimited, `\N` for NULL) via `convert_tpcds.py`
4. Fixes `customer.dat` UTF-8 encoding corruption
5. Generates `query_0.sql` (all 99 queries) via `dsqgen` (netezza dialect)
6. Splits into `query1.sql`..`query99.sql` via `tpcds_split_queries.py`
7. Applies PG compatibility fixes:
   - `N days` → `INTERVAL 'N days'` (netezza → PG interval syntax)
   - Query 30: `c_last_review_date_sk` → `c_last_review_date`
   - Queries 36, 70, 86: wrap in `SELECT * FROM (...) AS sub`

**Output:**
- `bench/tpcds/runtime_goopg/tpcds-data/*.tsv` (25 COPY-ready files)
- `bench/tpcds/runtime_goopg/tpcds-data/queries/query*.sql` (99 PG-fixed queries)

### State 2 → State 3: Load Data

```bash
# Requires goopg running:
bench/tpcds/server.sh start sf1

# Load TSV data into goopg + ANALYZE
scripts/tpcds-load.sh
```

**What it does:**
1. Creates TPC-DS schema (25 tables) via `tpcds.sql`
2. TRUNCATE + COPY each table from `.tsv` file
3. ANALYZE each table
4. CHECKPOINT — flushes all data to disk so WAL replay is not needed on restart

**Expect:** 25 tables loaded with row counts shown. Server can be restarted without WAL replay error.

> **The shipped corpora (`:65436` `data`, `:65437` `data-sf025`) are NOT built this way
> any more.** Since 2026-10-19 (owner decision, M0146-0215 / M0146-0216) they are loaded on
> the current engine and carry the **PG reference's own statistics** instead of goopg's
> ANALYZE — see "Rebuilding the shipped corpora" below. Running `ANALYZE` on them (or
> `tpcds-load.sh`, which ANALYZEs) replaces the imported statistics; don't.

### Rebuilding the shipped corpora (owner-only)

`scripts/tpcds-corpus-rebuild.sh <sf025|sf1> <staging-dir> <port> [goopg-bin]` builds a
staging data dir: `goopg init` + the shipped confs, `tpcds.sql` (keys inline, so indexes are
insert-built like the reference's), server-side COPY from the same TSVs, per-table `VACUUM`
(truncates COPY's bulk-extension heap tail, as the reference's autovacuum did), then — with
no ANALYZE — the `pg_dump --statistics-only` calls of `:65438` (`tpcds025` / `tpcds`, minus the
stray `bt` table) through `pg_restore_relation_stats` / `pg_restore_attribute_stats`. PG's
import merges into existing statistics, so it must land on never-analyzed tables (as
pg_restore does). `scripts/tpcds-sf025-regression.sh load-goopg` follows the same procedure.

Before swapping a staging dir in, verify it against the reference: row counts, heap
`relpages`/`reltuples`/`relallvisible` (identical), index pages (±2), and `pg_stats`
(identical except wide text columns, which goopg's in-row `pg_statistic` thins — ledger).
Swap only with both servers stopped, the nightly lock held
(`~/.ralph/locks/goopg-nightly-run.lock`), and no sf025 gate / fire-set / capture /
estimate-parity process running; keep the old dir as `<dir>.pre-reload-<date>`. Then remove
`tmp/c20a/data-sf025` (the EA ratchet's private clone) so it re-clones.
2026-10-19 result: SF0.25 PLAN-PARITY 92 → 97/99, SF1 82 → 94/99; sf025 sweep PASS=99;
all 64 SF1 row anchors hold (`analysis/m0146/owner-ops-20261019/`).
2026-10-20 rebuild (after the M0146-0216 internal-split and COPY-FSM ports): all 24 pkeys and
the fact tables' per-block heap row counts equal PG's at both scales; same-binary census unchanged
(98/99, 96/99); also run `bt_index_parent_check(<pkey>, true, false, true)` on every pkey and remove
the stale `tmp/gate-stamps/tpcds-{sf025,fireset}.json` after a swap (`analysis/m0146/owner-ops-20261020/`).

### State 3 → Results: Run Queries

```bash
# Requires goopg running with data loaded

# Run all 99 queries (default 600s timeout each)
scripts/tpcds-run.sh

# Run single query
scripts/tpcds-run.sh 14

# Run specific queries
scripts/tpcds-run.sh 1,3,5-10
```

**Output:**
- `bench/tpcds/runtime_goopg/tpcds-results/results.txt` — per-query timing + status
- `bench/tpcds/runtime_goopg/tpcds-results/qN_output.txt` — per-query full output

**Recovery:** If goopg crashes mid-query, the script auto-restarts it and continues.

## Individual scripts

| Script | Purpose |
| --- | --- |
| `tpcds-setup.sh` | Compile + generate + convert + fix (State 1→2) |
| `tpcds-load.sh` | Schema + COPY + ANALYZE (State 2→3) — scratch clusters only, not the shipped corpora |
| `tpcds-corpus-rebuild.sh` | Owner-only: rebuild a shipped corpus into staging with the PG reference's statistics |
| `tpcds-run.sh` | Execute queries + record results (State 3→results) |
| `tpcds-bench-compare.sh` | SF=1 goopg + PG side-by-side sweep with EXPLAIN capture, per-timeout goopg restarts |
| `tpcds-sf025-regression.sh` | **SF 0.25 fast regression gate** — see the dedicated section below |
| `convert_tpcds.py` | Pipe-delimited `.dat` → tab-delimited `.tsv` |
| `tpcds_split_queries.py` | Split `query_0.sql` → individual `queryN.sql` |

## PG compatibility notes

goopg uses PostgreSQL-compatible SQL syntax. The following netezza-isms are fixed:
- `N days` → `INTERVAL 'N days'` (interval arithmetic)
- `c_last_review_date_sk` → `c_last_review_date` (query 30 column name)
- Column-alias-in-WHERE for queries 36, 70, 86 → subquery wrapper

## Known goopg gaps

- **COPY `DELIMITER`/`CSV` options not supported** — use tab-delimited TEXT format with `\N` NULLs
- **Per-database catalog scoping incomplete** — use `postgres` database only
- **Some queries may crash goopg** — script auto-restarts and continues
- **Complex queries may exceed 600s timeout** — increase with `TPCDS_TIMEOUT=1200`

## Environment

| Variable | Default | Description |
| --- | --- | --- |
| `TPCDS_DB` | `postgres` | Database name |
| `TPCDS_TIMEOUT` | `600` | Per-query timeout (seconds) |
| `TPCDS_SCALE` | `1` | Scale factor (GB) |

All other variables inherited from `bench/tpch/env_goopg.sh` (goopg SF=1 on port 65436; see env table).

---

# SF 0.25 fast regression gate (`tpcds-sf025-regression.sh`)

## Why it exists

A full SF=1 goopg-vs-PG sweep costs **4–5 hours**, almost all of it waiting out
the ~16 known 600 s planner timeouts, and it needs both engines run per query.
The SF 0.25 gate restructures the cost:

- the dataset is quarter-size, so completing queries run ~4× faster;
- PostgreSQL executes each query **once** as a plain run, yielding result
  rows that are checksummed into a value oracle alongside the row count;
  the result is cached in an *oracle file* and reused forever after;
- the recurring cost is therefore **one goopg pass against the cached oracle**
  (~6 min at quarter scale, 2026-09-11, at the default 300 s timeout).

Maiden run (2026-07-27, half-scale era): oracle capture for 95/96 queries
took **20 minutes**; goopg load took **2.5 minutes**. Quarter-scale figures
(2026-09-11): oracle 96/96 in **~3 min**, goopg load **~2 min**, validation
sweep **~5 min** + plan capture. The gate also produced two
discoveries the SF=1 sweep structurally could not: Q39's long-mysterious crash
finally landed in a logged window (variance-of-constant-group `big.Float`
panic), and Q51 — which always timed out at SF=1, so its rows were never
verifiable — completed and revealed a 0-vs-100 wrong answer that had been
hiding behind its timeout.

## What "SF 0.25" means here (read before trusting comparisons)

`dsdgen` cannot generate fractional scales — its `scale` parameter is
`OPT_INT`, integer gigabytes (DSGen `r_params.c:63`). The dataset is instead
derived **deterministically from the SF=1 TSVs**: the 7 fact tables keep the
rows whose shared key is divisible by 4, dimensions are copied whole:

| table | sampling predicate |
| --- | --- |
| `store_sales`, `store_returns` | `ss_/sr_ticket_number % 4 == 0` |
| `catalog_sales`, `catalog_returns` | `cs_/cr_order_number % 4 == 0` |
| `web_sales`, `web_returns` | `ws_/wr_order_number % 4 == 0` |
| `inventory` | `inv_item_sk % 4 == 0` |
| all 18 dimension tables | full copy |

Parity on the *shared* key keeps every sales↔returns pair intact: a kept ticket
keeps all its line items and all its returns, so join semantics stay realistic.
Column ordinals are parsed from `tpcds.sql` at run time, never hardcoded.

Official-scale fidelity is irrelevant to correctness testing because the ground
truth is **PostgreSQL 18.3 executing the identical sampled data**. Result rows
differ from SF=1 — that is expected and fine.

Queries are the **same 99 PG-fixed files** as SF=1
(`tpcds-data/queries/query*.sql`), so per-query knowledge transfers across
scales. Skip policy is identical: Q36/Q70/Q86 (dsqgen artefacts that fail on PG
too) plus anything that errors on PG during oracle capture.

## Load procedure (one-time, ~10 min end to end at quarter scale)

Prerequisite: State 2 of the SF=1 flow (`scripts/tpcds-setup.sh` has produced
the SF=1 TSVs and queries), and the PG 18.3 instance on :65438 is running
(`bench/tpcds/server.sh start pg`).

```bash
# 1. Sample the SF=1 TSVs -> tpcds-data-sf025/   (~20 s, pure text processing)
scripts/tpcds-sf025-regression.sh build-data

# 2. Load PostgreSQL: drops+recreates db 'tpcds025' on :65438, schema, COPY,
#    ANALYZE (PG keeps stats persistently, so this is one-time)   (~1 min)
scripts/tpcds-sf025-regression.sh load-pg

# 3. Capture the oracle: every non-skipped query once on PG as a plain run +
#    value checksum; writes tpcds-results-sf025/oracle.txt
#    (~3 min at quarter scale 2026-09-11; ORACLE_TIMEOUT=600 default)
scripts/tpcds-sf025-regression.sh oracle

# 4. Init + load a dedicated goopg cluster at bench/tpcds/runtime_goopg/data-sf025 on
#    port 65437 (cgroup-capped via goopg-test-run.sh, scope goopg-tpcds-sf025),
#    then stop it — the gate always starts its own fresh server   (~3 min)
scripts/tpcds-sf025-regression.sh load-goopg
```

`all` chains build-data → load-pg → oracle → load-goopg → sweep.

## The recurring gate

```bash
scripts/tpcds-sf025-regression.sh sweep            # default 300 s/query
TIMEOUT_SEC=120 scripts/tpcds-sf025-regression.sh sweep   # quick mode
```

Each query is classified **PASS / MISMATCH / ERROR / TIMEOUT / SKIP** against
the oracle. Reports land in `tpcds-results-sf025/sweep-<timestamp>.txt`. Exit
status is non-zero iff any MISMATCH or ERROR occurred — TIMEOUTs are reported
but non-fatal, so the gate is a *correctness* gate and perf is tracked, not
enforced. Run it after any planner/executor change, alongside (not instead of)
`scripts/tpch-spotcheck.sh`.

## Status-delta channel (named victims, non-blocking)

```bash
scripts/tpcds-sf025-regression.sh delta            # last two reports, runs nothing
scripts/tpcds-sf025-regression.sh delta OLD NEW    # any two archived reports
SF025_NO_DELTA=1 scripts/…-regression.sh sweep     # skip the tail stage
```

The SUMMARY line is a set of **counts**, and `TIMEOUT=1` is invariant to *which*
query timed out. On 2026-08-04/05 one commit traded Q72's timeout for Q47's
(31 s → 523 s) and the summary stayed byte-identical for four sweeps; it took a
bisect against a copy of the cluster to find. So every sweep also diffs its
per-query status/runtime vector against the previous **full** report (subset
probes are skipped as baselines) and prints what moved, by name:

```
TIMEOUT    +Q47  -Q72
SLOWER     Q57 15s->81s (5.4x)
TOTAL      1115s -> 1152s (+3.3%)  <== aggregate move; no single query need cross 2.0x for this to matter
=== STATUS-DELTA: compared=99 verdict-changes=yes runtime-moves=20 total-delta=+3.3% (>=2.0x, floor 5s, total band 2.0%, TIMEOUT readings excluded) ===
```

The `TOTAL` arm exists because the per-query arm cannot see a **broad, shallow**
regression. A change can move sixty plans, slow ten queries by 3–5 s each, and
report `runtime-moves=0` because no single query crossed 2×. That is not
hypothetical: planner_refactor_take2's per-tuple index qual cost did exactly
this (1115 s → 1152 s, +3.3 %, `runtime-moves=0`) and was caught only by summing
the sweep by hand. The 2 % band is set against measured noise — three sweeps on
this harness in one day spanned 1110 / 1115 / 1119 s, ±0.4 %. Both totals sum
the SAME query set: a row is excluded when either side is missing or clipped.

The input is the report itself, so **every archived report is a valid baseline**
— `delta` answers "what actually moved between those two sweeps?" for runs that
predate the channel. A runtime move needs ≥2× *and* ≥5 s on the larger side
(reports carry integer seconds, so 1 s → 3 s is noise); TIMEOUT readings are the
cap rather than a runtime and are excluded from that arm, since the verdict arm
already names them. Non-blocking, exactly like the plan channel below.

## Plan-shape channel (second column, non-blocking)

```bash
scripts/tpcds-sf025-regression.sh plans        # capture + diff on its own, ~14 s
SF025_NO_PLANS=1 scripts/…-regression.sh sweep # skip the tail stage
```

Every sweep now ends with one `EXPLAIN`-only pass over all 99 queries on a
freshly started server, written to `tpcds-results-sf025/plans-<timestamp>.txt`
(same timestamp as its `sweep-` report), plus a per-query diff against the
previous capture appended to the report:

```
=== PLAN-SHAPE: queries=99 same=95 changed=4 added=0 removed=0 ===
changed (4): Q13 Q41 Q48 Q85
```

Why it exists: on 2026-08-05 one commit re-ordered **74 of 99** TPC-DS plans
while the gate reported a verdict identical to the previous baseline line for
line. Row counts and checksums are still the *only* thing that can fail the gate
— a plan that moves is information about a planner change, not an error, and the
channel is engineered so a failure inside it cannot change the exit status.

Nothing is executed (`EXPLAIN` without `ANALYZE`, every statement prefixed, so
Q14/23/24/39's second statement never runs), which is what makes the file
byte-stable; the measured noise floor is zero. The capture is always the full
corpus even under `QUERIES=`, so any two captures are comparable. Diff two by
hand — including the committed baselines under `analysis/leftdeep-joins/` — with
`scripts/tpcds-plan-diff.py OLD NEW [--verbose]`.

## Oracle file format

`tpcds-results-sf025/oracle.txt`, one line per query: `q|status|rows|ck|secs`
where status ∈ `OK | TIMEOUT | PG_ERROR | SKIP_QUERYGEN | SKIP_ENGINE_GAP | MISSING`.
Only `OK` entries are compared; everything else is skipped with the reason echoed.
`SKIP_ENGINE_GAP` (the script's `ENGINE_GAP` list) keeps PG's `rows`/`ck` for a
query goopg cannot run yet, so its fix flips the row to `OK` without a new PG
run. `SKIP_QUERYGEN` no longer occurs: Q36/Q70/Q86 failed on PG only because
`tpcds-setup.sh` wrapped the whole query, `limit 100;` included, in
`select * from (...) as sub`; `scripts/tpcds_fix_loch_queries.py` now moves the
final ORDER BY/LIMIT outside the wrapper, and the sweep re-applies it to an
older generated tree (M0146-0140).
Multi-statement templates (Q14/Q23/Q24/Q39) sum the per-statement top-node
`actual rows=` — the parser matches `actual rows=` specifically because the
same plan line carries the planner's *estimated* `rows=` first.

## Operational hazards the script codifies (all hit on 2026-07-27)

- **Sweep-tail collapse**: with `GOGC=off` + `GOMEMLIMIT`, one timeout query
  parks the heap at the limit and every later query thrashes GC, mimicking a
  code regression (Q6/Q7 measured 70 s→TIMEOUT this way). The gate restarts
  goopg after every goopg TIMEOUT (`RESTART_AFTER_TIMEOUT=0` to disable).
- **Orphaned PG backends**: `timeout N psql` kills the *client*; the server
  keeps executing until it next writes to the socket. After a PG-side timeout
  the script reaps backends older than the timeout — with the victim set
  **materialised** (`WITH … AS MATERIALIZED`) before `pg_terminate_backend`,
  because SQL guarantees no WHERE evaluation order and the naive single-WHERE
  form killed a healthy backend.
- **Contamination guard**: refuses to run while the SF=1 sweep harness is
  active (`FORCE=1` to override).
- **Determinism**: the gate always runs goopg **S-cold** (fresh server, no
  same-session ANALYZE). Statistics persist across restarts (M0125-0029), and
  since 2026-10-19 the corpus carries the PG reference's imported statistics.

## Known limitations

- **Weak-signal queries**: an oracle of 0 rows passes trivially against a
  goopg 0 (the historical empty-btree bug hid behind exactly this). The oracle
  step prints the list — 17 queries at the quarter-scale capture
  (Q4 Q8 Q10 Q11 Q17 Q24 Q25 Q29 Q37 Q54 Q58 Q73 Q74 Q82 Q85 Q91 Q93).
- Quartering data does **not** rescue the planner-timeout queries — they are
  join-order failures, not volume failures (though Q4 now completes on both
  engines at quarter scale, so the timeout set itself can move with scale).
- Generated artefacts (`tpcds-data-sf025/`, `data-sf025/`, the plan captures,
  the `tpcds025` PG database) are runtime state, **not** git-tracked; they are
  fully reproducible from the tracked script + the SF=1 TSVs. **The one
  exception is `tpcds-results-sf025/oracle.txt`, which IS git-tracked** as a
  pinned fixture (~2 KB): the row counts are deterministic given the dataset
  and queries, so tracking it lets other machines and CI run the goopg sweep
  without the ~3 min PG capture. Re-run `oracle` (and commit the diff) only
  when the dataset or the query files change — a row diff there is itself a
  signal that ground truth moved.

## Environment knobs

| Variable | Default | Description |
| --- | --- | --- |
| `SF025_PORT` | `65437` | goopg SF0.25 port (see env_tpcds.sh port map) |
| `SF025_PG_DB` | `tpcds025` | PostgreSQL database name |
| `ORACLE_TIMEOUT` | `600` | per-query timeout for the one-time PG capture |
| `TIMEOUT_SEC` | `300` | per-query timeout for the goopg sweep |
| `RESTART_AFTER_TIMEOUT` | `1` | bounce goopg after each goopg TIMEOUT |
| `FORCE` | unset | run even while the SF=1 sweep harness is active |
| `SF025_NO_PLANS` | unset | skip the plan-shape channel appended to a sweep |
| `SF025_NO_DELTA` | unset | skip the status-delta channel appended to a sweep |
| `SF025_SWEEP_BASELINE` | newest non-probe `sweep-*.txt` | report to diff the status/runtime vector against; `none` skips it |
| `PLAN_TIMEOUT` | `180` | per-query timeout for the EXPLAIN-only plan capture |
| `SF025_PLANS_BASELINE` | newest `plans-*.txt` | capture to diff against; `none` skips the diff |

## Buffer residency — read before publishing any TPC-DS timing

Measured 2026-09-06. goopg converts `shared_buffers` into pool slots as
`shared_buffers / 8` (`internal/goopgmain/main.go`, `poolSlotsFromGUC`), and both
TPC-DS `postgresql.conf` files had **left `shared_buffers` commented out**, so
the clusters ran on the `128MB` GUC BootVal — **16,384 slots** — against
working sets of **~0.6 GiB (SF0.25, 75 relations — halved from the 2026-09-06 half-scale measurement of 1.113 GiB; re-measure before publishing timings)** and **2.2 GiB (SF1)**.

The consequence was measured with `pg_stat_io`, not assumed:

| | slots | pool | working set | 2 scans of `store_sales` |
|---|---:|---:|---:|---|
| before | 16,384 | 128 MiB | 1.113 GiB | reads 59,522 / **evictions 43,138** |

`store_sales` alone is **232 MiB**, 1.8x the entire pool, so nothing was ever
resident and every scan re-read from the OS. For contrast the TPC-H goopg
cluster has been at `2048MB` = 262,144 slots since `bench/tpch/setup_goopg.sh`
was written, and three consecutive scans of its 6M-row `lineitem` show
**reads 136,393 / evictions 0**, unchanged from the second scan onward — fully
resident, which is what a hot benchmark is supposed to look like.

Both TPC-DS configs are now set to `shared_buffers = 2048MB`, matching TPC-H
and the PG TPC-DS reference (`bench/tpcds/runtime/pgdata` runs `2GB`). At
128MB the goopg-vs-PG comparison was silently **16x unfair on memory**.

Two things follow, and they are different:

- **Values gates were never affected.** `scripts/tpcds-sf025-regression.sh`
  compares row values against a git-tracked PG oracle; residency does not
  change an answer. Every `PASS=95 CKMISMATCH=0` recorded before this change
  stands.
- **Any TPC-DS timing taken before 2026-09-06 is I/O-bound and must not be
  compared against PG.** That includes the per-query wall times in
  `analysis/planner-refactor-take3/c13a-limit-sort-census-20260906/`, whose own
  conclusion (sorting is a negligible share of runtime) is *strengthened* by
  this, not weakened — the denominator was inflated by I/O the fix removes.

`bench/tpcds/server.sh` now warns at start if `shared_buffers` is unset, so the
cluster cannot silently return to 128MB.

## work_mem — measurement convention (owner decision 2026-09-24)

All measurement clusters carry `work_mem = 512MB` written explicitly in
`postgresql.conf`, on **both** engines, and no session `SET` may override it
afterwards — the capture scripts verify via `SHOW` (`want_guc`) and refuse
to run otherwise. This supersedes the previous arrangement (capture scripts
pinned `SET work_mem='64MB'` in-session while the PG TPC-DS reference ran
its 4MB default underneath).

Current state of the conf files:

| cluster | conf | effective `work_mem` |
|---|---|---|
| goopg SF1 `runtime_goopg/data` (:65436) | `work_mem = 512MB` | 512MB |
| goopg SF0.25 `runtime_goopg/data-sf025` (:65437) | `work_mem = 512MB` | 512MB |
| PG reference `runtime/pgdata` (:65438) | `work_mem = 512MB` | 512MB |

`server.sh` warns at start when a TPC-DS goopg conf lacks an explicit
`work_mem` line. The SF0.25 cluster's conf is regenerated by `goopg init`
inside `scripts/tpcds-sf025-regression.sh` — the convention survives
rebuilds because `internal/utils/misc/postgresql.conf.sample` carries the
`work_mem = 512MB` line uncommented.
