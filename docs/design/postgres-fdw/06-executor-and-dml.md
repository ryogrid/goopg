# 06 — Executor and data modification

- Status: accepted
- Date: 2026-12-22

Oracle: `CONTRIB/postgres_fdw.c`, `nodeForeignscan.c`, `nodeModifyTable.c`, `execMain.c` (`CheckValidResultRel`).
Current state: [appendix a3](appendix/a3-current-planner-executor.md) §3–4.

## 1. Interface

`internal/executor/fdwapi.go`:

```go
type FdwExecRoutine interface {
    BeginForeignScan(*Context, *optimizer.ForeignScan) (ForeignScanState, error)
    ExplainForeignScan(*optimizer.ForeignScan, *ForeignExplain) error
}
type ForeignScanState interface { Next() (Row, storage.ItemPointer, error); ReScan() error; End() }
```

The callbacks of P8 (modification, direct modification, TRUNCATE) and P11 (ANALYZE, IMPORT FOREIGN SCHEMA) are added together with the code that calls them; until then
the statements raise what PostgreSQL raises for a wrapper without the callback. `End` returns nothing: it runs after errors too, when there is nobody to report to.

The handler function's module symbol selects the routine (01 §5): plan-side and exec-side
objects are registered together under the symbol `postgres_fdw_handler`.

## 2. Scans

Port of :1500–1750 and :3749–3990. `DECLARE cN CURSOR FOR <sql>` with parameters through the extended protocol, then `FETCH n FROM cN`.
Cursors rather than one streamed result are required because several scans interleave on one connection.

- Connection, remote `START TRANSACTION` and the *cursor number* are taken in Begin (:1537-1546), as upstream; only `DECLARE` waits for the first `Next`.
- Rescan: parameters unchanged and only one batch fetched → replay the batch; otherwise `MOVE BACKWARD ALL` or close and re-create,
  following :1650.  The second `Open` of the operator means rescan; `classifySubPlan` treats it as `rescanReOpen`. Whether parameters changed is found by comparing their texts. A lateral join
  leaves its foreign scan open between outer rows; other rescans close it first and so get a new cursor number.
- `EXPLAIN` without ANALYZE does not run the scan (with `use_remote_estimate` planning itself sends remote EXPLAINs).
- `End` closes the cursor. goopg calls `Close` on operators after an error too, without saying so; `End` must look at the connection's state and the
  statement context, do nothing if either has failed, and never block.
- A portal that goes away with an aborted transaction closes its scan without talking to the server.
- Portals keep the scan open across statements; the statement context is read again at every fetch.

### Value conversion

Remote session settings (`configure_remote_session`) make text output canonical. Input uses
`copyTextToDatum` + `coerceRowForConstraintChecks`, the pair COPY uses, behind `executor.ForeignInput`; conversion errors get the CONTEXT line of `conversion_error_callback` (:7753).
Parameters use `executor.ForeignOutput`, which is `datumToCopyText` with ISO date style, postgres interval style and `extra_float_digits` 3 regardless of the local session (`set_transmission_modes` :3928).
A table-driven round-trip test covers every built-in type, arrays, enums, ranges, domains and composites, in both directions.

## 3. Which foreign tables can be modified

`IsForeignRelUpdatable` honours `updatable` on server and table (55000 `foreign table "ft" does not allow inserts` and siblings) and feeds
`pg_relation_is_updatable`. Views over foreign tables work through the existing view expansion.

## 4. INSERT

`insertOp` keeps its per-row pipeline (defaults, BEFORE triggers, stored generated columns, routing). The heap write and
index maintenance are replaced by a call to the FDW for a direct foreign target or a routed foreign partition.

- **Local NOT NULL, CHECK and partition-bound constraints are not enforced on a foreign target**, for INSERT and UPDATE alike: `ExecConstraints` and
  `ExecPartitionCheck` are in the non-FDW branch (`nodeModifyTable.c:922` versus `:1096`). They are planner hints only.
- View CHECK OPTIONs are checked after the remote call, on the row the remote returned.
- Target columns: all non-dropped columns (`postgresPlanForeignModify` :1781). Generated columns are written as `DEFAULT` and use no parameter.
- Prepared statement `pgsql_fdw_prep_N`, deallocated at end; statement text rebuilt when the batch size changes (`rebuildInsertSql`).
- Batching by `batch_size` under the rules of `postgresGetForeignModifyBatchSize` (:2039): none with RETURNING, BEFORE/AFTER ROW *INSERT* triggers, check options or a table without columns, and
  at most 65535 parameters.
- RETURNING and AFTER ROW triggers see the row *returned by the remote server*.
- `ON CONFLICT DO NOTHING` without a target is shipped; any other form raises upstream's error.

## 5. UPDATE and DELETE

For a foreign target `planUpdate`/`planDelete` plan an internal SELECT: new column values, the old row (always for UPDATE; for DELETE only with row DELETE triggers, `appendinfo.c:960` — RETURNING does not cause it), and `ctid`; FROM/USING items and WHERE are taken over; the target is locked `FOR UPDATE`.
The result is wrapped in `ForeignModify`. Join search, pushdown and parameterised paths therefore apply without extra code.

This cannot be a parser-AST SELECT: view expansion inside `planUpdate` yields resolved `optimizer.Expr` quals and a proxy table, and some SET forms
(array subscripts) have no target-list equivalent. The planner gets an internal entry point `planPrebuiltSelect(bindings, extraQuals, targets, locks)` that
starts after name resolution; targets come from the existing `applyUpdateAssign`. Privileges are those of the original statement: the internal SELECT must not add a
SELECT requirement on the target beyond what PostgreSQL asks for (columns read in WHERE, SET or RETURNING).

`ForeignModify` is added wherever `*Update`/`*Delete` are switched on (`dispatch.go:3949`, `plpgsql_runtime.go:3853`, `parallel.go:468`, `planner.go:3406`/`:3653`, `copy.go:202`,
`subplan_lower.go:176`, `walk_export.go:338`, `createplanroot.go:481`, `pulledsublink.go:467`, `appendrel_pushdown.go:72`); the guard test of 05 §2 covers these too.

The remote statement is `UPDATE t SET c = $2 WHERE ctid = $1` / `DELETE FROM t WHERE ctid = $1`, one per row.
Sent columns are the assigned ones plus dependent generated columns as `DEFAULT`; with a BEFORE ROW UPDATE trigger, all columns.
Row count, `RETURNING old/new` (PG 18), BEFORE/AFTER triggers and check options follow `ExecUpdate`/`ExecDelete`.
A join that yields the same target row twice sends one statement per join row. When a statement affects no row, that join row is skipped: no RETURNING row, no AFTER
trigger, not counted (two source rows for one target give `UPDATE 1` for that target).

**Direct modify** (`postgresPlanDirectModify` :2453): if the source is a bare foreign scan (or such a scan as a direct child of an Append) with no local quals, no row triggers, no
transition tables, no stored generated columns, no check options, a RETURNING list without OLD/NEW references (`createplan.c:7321-7368`), and all SET expressions are shippable, the whole statement is sent (`Foreign Update`/`Foreign Delete`), including pushed joins and RETURNING.

## 6. Mixed partitioned and inheritance targets

UPDATE/DELETE over a parent whose leaves are partly foreign: each foreign leaf runs its own `ForeignModify` with column-mapped expressions; local leaves
keep the existing loops. Moving a row into a foreign partition is a remote INSERT; the restrictions of `postgresBeginForeignInsert` (:2162) are raised with the same texts.
This is the largest single DML item and comes last.

## 7. Not consumed

`RefetchForeignRow`, `RecheckForeignScan` and `fdw_recheck_quals` have no caller because goopg does not re-run plans for EvalPlanQual. They are not implemented; the consequence is listed in the README.

## 8. Failure atomicity

A remote error aborts the local statement; the remote transaction is rolled back through 04. A local error after a successful remote write must roll the remote back as well — tested in both
autocommit and explicit blocks, on both protocols.
