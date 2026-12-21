# Built-in `postgres_fdw` (and the FDW framework under it)

- Status: accepted (reviewed 2026-12-22 for oracle fidelity and for feasibility in goopg; all findings are incorporated)
- Date: 2026-12-22
- Supersedes: none
- Task list: [`TODO-PFDW.md`](../../../TODO-PFDW.md) (repository root)

## What this bundle designs

A Go port of `postgres/contrib/postgres_fdw` compiled into the goopg binary,
together with as much of PostgreSQL's foreign-data-wrapper framework
(`postgres/src/backend/foreign/`, `postgres/src/include/foreign/fdwapi.h`,
`nodeForeignscan.c`, the FDW branches of `nodeModifyTable.c`) as the port
needs. Seen from SQL it is an ordinary extension: the user names the library in
`postgresql.conf`, runs `CREATE EXTENSION postgres_fdw`, and then creates
servers, user mappings and foreign tables exactly as on PostgreSQL 18.3.

## Requirements (owner, 2026-12-22)

| # | Requirement | Where it is met |
|---|---|---|
| R1 | Port `fdw` and `postgres_fdw` in Go, built into the server | 01, 05, 06 |
| R2 | Both look like ordinary extensions to views and extension functions; dummy values are fine | 01 |
| R3 | Enabled by naming them in `postgresql.conf`; file paths may be dummies | 01 |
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
| [appendix/](appendix/) | Survey of goopg at 63f27f2eb with `file:line` references (inputs to this design) |

Line numbers of goopg files are as of commit 63f27f2eb and will drift; function
names are the stable reference. `CONTRIB` below means
`postgres/contrib/postgres_fdw`.

## Architecture in one picture

```
 postgresql.conf: shared_preload_libraries = 'postgres_fdw'
        │ (01) module registry: library name → Go Module{Init, C symbols}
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
2. **Foreign UPDATE/DELETE are planned as an internal SELECT (06).** goopg's
   local UPDATE/DELETE operators scan the heap themselves and have no child
   plan. A foreign target takes a separate path that produces the PostgreSQL
   shape (scan with `ctid` + modify) and leaves the local operators untouched.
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
| Availability | extension usable whenever its files are installed | usable when the library is named in `postgresql.conf` | R3; "named" plays the role of "installed" |
| `fdw` extension | does not exist; the framework is core | listed as an extension with no members | R2 |
| EvalPlanQual recheck of a foreign join | re-runs the outer path / recheck quals | not re-run; the local join subtree EXPLAIN prints under a `Foreign Scan` that is locked or updated non-directly is missing too, and the `eval_plan_qual` spec cannot pass | goopg has no plan re-execution for EPQ |
| Partitionwise aggregate over foreign partitions | supported | not produced | goopg has no partitionwise aggregate at all |
| GSSAPI connections | supported | refused with a clear error | the oracle build has no GSS either |

Everything else that turns out not to match is recorded in
`.ralph/deferral_ledger.md` and in the "Open differences" section of
`TODO-PFDW.md`, not silently dropped.
