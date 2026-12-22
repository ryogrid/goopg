# 09 — Verification and phase order

- Status: accepted
- Date: 2026-12-22

## 1. Oracle

`postgres/local_install` contains no contrib modules, and `./postgres` must not be modified. `scripts/pgfdw-oracle.sh` copies it to `tmp/pgfdw/inst`, builds a copy of
`CONTRIB` against it with PGXS and installs it there. It can start two throwaway PostgreSQL clusters: *remote* (the target of both engines) and *reference* (PostgreSQL + original `postgres_fdw`).
Ports are taken from the free range, never from the 6543x block.

## 2. Test layers

1. **Unit tests** beside each package.
2. **Wire tests** of the client against real PostgreSQL (03 §6).
3. **Differential tests** (`scripts/pgfdw-diff.sh case.sql`, cases in `internal/testport/testdata/pgfdw/`): the same local script runs on goopg and on the reference, each against its own copy of the same remote database;
   compared are psql output (rows, tags, error texts, EXPLAIN VERBOSE with `Remote SQL`) and the statement log of the remote server.
4. **Upstream regression** `CONTRIB/sql/postgres_fdw.sql`, in two set-ups: loopback goopg→goopg as upstream does, and goopg→real PostgreSQL. `TestPort_PostgresFdwUpstream` runs every statement in both. With goopg as the remote server the original expected output is the reference; with PostgreSQL as the remote server a run of PostgreSQL is, because the script then changes tables on two servers. Each difference is listed in `internal/testport/testdata/fdwupstream/` with the reasons that `fdwUpstreamReasons` explains; a new, a changed and a vanished difference fail. Only for a query without ORDER BY whose rows come in another order the order is not compared. After a look at the changes, `GOOPG_FDW_UPSTREAM_UPDATE=1` rewrites the lists and keeps the reasons; a new entry gets `?`, which the test refuses. goopg as its own remote server is covered by `TestPostgresFdwLoopback`. What it needs from the server side: cursors through the extended protocol (`cursor_stmt.go`), parameters that get their type from their use at Parse, as in parse_param.c, and their value from that type's input function (`optimizer/paramdeduce.go`, `postmaster/param_deduce.go`), and the operator spellings of LIKE.
   Also `query_cancel.sql` (`TestPort_PostgresFdwQueryCancel`), `t/001_auth_scram.pl` (`TestPort_PostgresFdwAuthScram`, with goopg and PostgreSQL on either side) and the isolation spec `eval_plan_qual`
   (`TestPort_PostgresFdwEvalPlanQual`), whose plans are compared too. The same test runs `postgres_fdw_recheck.spec`, more cases with PostgreSQL's output.
5. **Reverse direction**: `TestPort_PostgresFdwRemote` (statements in `internal/testport/testdata/fdwreverse/`) runs the original postgres_fdw in PostgreSQL with goopg, then PostgreSQL, as the remote server; the answers must be equal.
6. **`foreign_data`** core regression case (02 §8).

Tests that need PostgreSQL skip with a message when `postgres/local_install` is absent; in this repository's normal set-up a skip counts as a failure to verify.

## 3. Expression corpus

A generator produces `WHERE`, `ORDER BY`, aggregate and `SET` expressions over all built-in types and operators, runs `EXPLAIN VERBOSE` on both engines and diffs `Remote SQL`; then executes the query and diffs the rows.
A difference where goopg ships less is listed; a difference where goopg ships *more* or ships something different is a bug that blocks the phase.

## 4. Gates

The owner's instruction for this project (2026-12-22) is that commits use `git commit -n` except those that close a substantial block of work, which run the full gates. This overrides the general rule
in `CLAUDE.md`/`AGENT.md` for this task list only. At each phase end: `RALPH_PRECOMMIT_SCOPE=units scripts/ralph-precommit-test.sh`; for phases that touch planner or executor
also `scripts/tpch-spotcheck.sh` and the TPC-DS SF0.25 sweep, then a commit through the hook. `internal/postmaster` is outside the units gate and is run by hand.
Never `-count=1` in a gate. Servers run under `scripts/goopg-test-run.sh`.

## 5. Phases

| Phase | Content | Depends on |
|---|---|---|
| P1 | Foreign DDL grammar and semantics, no local storage, password masking, privileges, dependencies (02) | – |
| P2 | Preload GUCs, module registry, extension framework, C-function dispatch (01) | P1 (grammar, dependencies) |
| P3 | Wire client (03) | – |
| P4 | Portal ordering, wire ordering, transaction callbacks, `RETURN` fix, EXCEPTION subtransactions, extended-protocol fixes (04 §1) | – |
| P5 | Connection cache, options, validator, SQL functions (04 §2–4) | P2, P3, P4 |
| P6 | Typed constants and parameters; IR, shippability, base-relation deparser with unit tests (07) | – |
| P7a | `ForeignScan` node, finalize pass, all quals local, cursor execution, EXPLAIN | P5 |
| P7b | WHERE pushdown, sizes and costs, expression corpus against the oracle | P6, P7a |
| P7c | Sorted paths, row locks, remote estimates | P7b |
| P8 | INSERT, batching, single-table UPDATE/DELETE, direct modify, COPY, TRUNCATE (06, 08 §3–4) | P7c |
| P9 | Joins, declined shapes, parameterised paths; then UPDATE/DELETE and direct modify over joins (05 §4) | P8 |
| P10 | Aggregates, ORDER BY, LIMIT (05 §5) | P9 |
| P11 | ANALYZE, IMPORT, partitions (08) | P8 |
| P12 | Async append, SCRAM pass-through, wait events | P9, P11 |
| P13 | User-defined operators in the parser, `CREATE DATABASE TEMPLATE` cloning, upstream regression burn-down, documentation, ledger | all |

P1, P3, P4 and P6 are independent and run in parallel worktrees. P1 and P2 are sequential: both change `grammar/*.y`, whose generated `yacc_parser.go` and
`parity_goldens.txt` cannot be merged, only regenerated. After P7a every phase ends in a state that is usable from SQL.

## 6. Risks

| Risk | Mitigation |
|---|---|
| Wrong operator/function resolution ships a different meaning | unresolved = local; corpus diff (§3) |
| Remote transaction left open or committed after a local abort | statement-log comparison (04 §5); fire-once guards |
| A `*SeqScan` switch forgotten | guard test (05 §2) |
| Planner changes disturb local plans | no branch without a foreign table; TPC gates at phase end |
| Password exposure | 02 §5, 04 §2 tests; no secrets in logs |
| Holding CommandComplete back changes protocol timing | own commit with the full postmaster suite |
