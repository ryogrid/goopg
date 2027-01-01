# Built-in `postgres_fdw` (and the FDW framework under it)

- Status: accepted (reviewed 2026-12-22 for oracle fidelity and for feasibility in goopg; all findings are incorporated)
- Date: 2026-12-22
- Supersedes: none
- User guide: [`docs/reference/postgres-fdw.md`](../../reference/postgres-fdw.md)
- Task list: [`TODO-PFDW.md`](../../../TODO-PFDW.md) (repository root)

## What this bundle designs

A Go port of `postgres/contrib/postgres_fdw` compiled into the goopg binary,
together with as much of PostgreSQL's foreign-data-wrapper framework
(`postgres/src/backend/foreign/`, `postgres/src/include/foreign/fdwapi.h`,
`nodeForeignscan.c`, the FDW branches of `nodeModifyTable.c`) as the port
needs. Seen from SQL, `postgres_fdw` is an ordinary extension: the user runs
`CREATE EXTENSION postgres_fdw` and then creates servers, user mappings and
foreign tables exactly as on PostgreSQL 18.3, with no configuration needed
beforehand. The framework itself is core functionality, as upstream.

## Requirements (owner, 2026-12-22)

| # | Requirement | Where it is met |
|---|---|---|
| R1 | Port the FDW framework and `postgres_fdw` in Go, built into the server | 01, 05, 06 |
| R2 | `postgres_fdw` looks like an ordinary extension to views and extension functions, with dummy values where needed. The framework is core and *not* an extension (owner, clarified 2026-12-22) | 01 |
| R3 | Settings in `postgresql.conf` work as upstream; whatever upstream does not require is not required here either, in particular no preload entry and no dummy values (owner, clarified 2026-12-22). A file path, where given, may be a dummy | 01 |
| R4 | The framework only has to be complete enough to run `postgres_fdw` | 05 §1 |
| R5 | Internals may differ from PostgreSQL if the outside behaviour is right | 05, 06 |
| R6 | `postgres_fdw` must interoperate with a real PostgreSQL server | 03, 04, 09 |
| R7 | `CREATE EXTENSION` etc. are issued as for the original extension | 01 |
| R8 | Follow the oracle source, never guess | every section cites it |

## Documents

| File | Content |
|---|---|
| [01-extension-and-preload.md](01-extension-and-preload.md) | Module registry, preload GUCs, `CREATE/ALTER/DROP EXTENSION`, visibility, C functions, custom GUC |
| [02-foreign-ddl-and-catalogs.md](02-foreign-ddl-and-catalogs.md) | FDW/SERVER/USER MAPPING/FOREIGN TABLE DDL, dependencies, privileges, refusals |
| [03-libpq-client.md](03-libpq-client.md) | New outbound wire client `internal/libpq/client` |
| [04-connections-and-transactions.md](04-connections-and-transactions.md) | Transaction callbacks, subtransactions, connection cache, cleanup |
| [05-planner.md](05-planner.md) | Plan-side FDW interface, `ForeignScan`, paths, costs, join/upper pushdown |
| [06-executor-and-dml.md](06-executor-and-dml.md) | Exec-side interface, scans, INSERT/UPDATE/DELETE, direct modify, batching |
| [07-expressions-and-deparse.md](07-expressions-and-deparse.md) | Resolved expression IR, shippability, remote SQL generation |
| [08-utility-commands.md](08-utility-commands.md) | EXPLAIN, ANALYZE, TRUNCATE, COPY, IMPORT, partitions, async append |
| [09-testing-and-rollout.md](09-testing-and-rollout.md) | Oracle setup, differential tests, gates, phase order |
| [10-core-durability-ddl-triggers.md](10-core-durability-ddl-triggers.md) | Part two: restart and crash safety of DDL, triggers, locks, exact names (P14) |
| [11-core-types-functions-expressions.md](11-core-types-functions-expressions.md) | Part two: function resolution, domains, folding, inlining, text search, messages (P15) |
| [12-planner-joins-and-upper.md](12-planner-joins-and-upper.md) | Part two: sublinks, outer joins, UPDATE and DELETE as joins, aggregates (P16) |
| [13-planner-partitions-and-appends.md](13-planner-partitions-and-appends.md) | Part two: routing, pruning, constraint exclusion, partitionwise plans (P17) |
| [14-target-lists-and-explain.md](14-target-lists-and-explain.md) | Part two: evaluation order, target lists, Inner Unique, EXPLAIN (P18) |
| [15-roadmap-part-two.md](15-roadmap-part-two.md) | Order, owners, coupling and data of old clusters for P14 to P18 |
| [16-sharding.md](16-sharding.md) | Tables divided over several servers: what the original plans and sends, its limits, the acceptance test (S) |
| [17-expression-indexes.md](17-expression-indexes.md) | Indexes on expressions: statistics, conditions, join clauses, and what they are worth on a shard (P16-60) |
| [18-regular-expressions.md](18-regular-expressions.md) | The port of the regular expression engine, and what it means for pushed conditions |
| [19-stored-user-types.md](19-stored-user-types.md) | How values of the user's enum, composite and range types are stored, their index keys, and how decoders get the type (P18-79) |
| [20-plpgsql-expressions.md](20-plpgsql-expressions.md) | Expressions of PL/pgSQL functions are analyzed and planned once and evaluated with parameters (P18-179 to P18-182, P17-197) |
| [21-reading-wal.md](21-reading-wal.md) | Start and recovery read `pg_wal` record by record from the redo point |
| [22-toast.md](22-toast.md) | Values out of line are stored, read and deleted as in PostgreSQL (P17-131, P14-66); TOAST relations have OIDs of their own (M0150-0088) |
| [appendix/](appendix/) | Survey of goopg at 63f27f2eb with `file:line` references (inputs to this design); [a5](appendix/a5-postgresql-pruned-foreign-modify.md), [a6](appendix/a6-postgresql-limit-over-one-time-filter.md) is a defect of PostgreSQL 18.3 that goopg does not have |

Line numbers of goopg files are as of commit 63f27f2eb and will drift; function
names are the stable reference. `CONTRIB` below means
`postgres/contrib/postgres_fdw`.

## Architecture in one picture

```
 module registry (01): library name → Go Module{Init, C symbols}
        │ loaded into a session on first use (or preloaded)
        ▼
 CREATE EXTENSION ─► pg_extension, 5 pg_proc rows, 1 FDW row, pg_depend 'e'
        │
 pg_foreign_data_wrapper.fdwhandler ─► Routine.Probin/Symbol ─► Go FdwRoutine
        │
 optimizer ──(FdwPlanRoutine, 05)──►┐              ┌─► deparse (07)
 executor  ──(FdwExecRoutine, 06)──►├ internal/contrib/postgresfdw ─┤
 postmaster ─(XactCallbacks, 04)───►┘              └─► connection cache (04)
                                                          │
                                         internal/libpq/client (03) ─► real PostgreSQL
```

Import direction is `catalog → optimizer → executor → contrib/postgresfdw →
cmd/goopg`; the plan-side and exec-side interfaces are separate because
`executor` imports `optimizer` and not the reverse.

## Decisions that shape everything else

1. **A resolved expression IR (07).** goopg's `optimizer.Expr` has no operator
   OIDs, function OIDs, collations or literal types, and `CONTRIB/deparse.c`
   depends on all of them. We translate each expression into a small IR that
   mirrors PostgreSQL's `Var/Const/Param/FuncExpr/OpExpr/...`, and port
   `foreign_expr_walker` and the deparser over that IR nearly line by line.
   Anything that does not resolve unambiguously is *not shippable* and is
   evaluated locally, so the failure mode is a slower plan, never a wrong one.
   This only holds if type information survives until then; today constant
   folding erases it, so preserving it is a prerequisite (07 §2).
2. **Foreign UPDATE/DELETE are planned as an internal SELECT (06).** Local
   targets are planned the same way since P16-11 (12 §6).
3. **Transaction hooks fire from one object on the connection state (04)**,
   not from `CommitTransaction`, because aborts and some commits bypass it.
4. **No local storage behind a foreign table.** Until a code path supports
   foreign tables it must raise PostgreSQL's error; none may fall through to the
   heap (02 §6). This closes today's silent local writes first. An executor
   backstop refuses relkind `f` at heap scan open and heap insert.
5. **Every foreign leaf is planned by the FDW, whatever the query shape (05 §2).**
   goopg's join search declines some shapes; a finalize pass covers them.

## Known deviations accepted by this design

| Area | PostgreSQL | goopg | Reason |
|---|---|---|---|
| EvalPlanQual | re-runs the plan for the new row, a foreign join through its outer path | done (06 §7), but not for the plans 06 §7 names; there the local join subtree under the `Foreign Scan` is missing in EXPLAIN too | goopg's UPDATE and DELETE check a changed row with their own code |
| Partitionwise aggregate over foreign partitions | supported | not produced | goopg has no partitionwise aggregate at all |
| GSSAPI connections | supported | refused with a clear error | the oracle build has no GSS either |

Everything else that turns out not to match is recorded in
`.ralph/deferral_ledger.md` and in the "Open differences" section of
`TODO-PFDW.md`, not silently dropped.
