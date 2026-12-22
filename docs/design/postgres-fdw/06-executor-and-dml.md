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

`internal/executor/foreign_modify.go` (and `internal/optimizer/foreignmodify.go` for the planner's side):

```go
type FdwModifyPlanRoutine interface {
    IsForeignRelUpdatable(*catalog.ForeignServer, *catalog.Table) (ins, upd, del bool, err error)
    PlanForeignModify(*FdwEnv, *ForeignTarget) error
    PlanDirectModify(*FdwEnv, *ForeignTarget, *ForeignDirect) (*ForeignPlan, error) // nil: not possible
}
type FdwModifyRoutine interface {
    BeginForeignModify(*Context, *optimizer.ForeignTarget) (ForeignModifyState, error)
    BeginDirectModify(*Context, *optimizer.ForeignScan, *optimizer.ForeignTarget) (ForeignDirectState, error)
    ExplainForeignModify(*optimizer.ForeignTarget, *ForeignExplain) error
    ExecForeignTruncate(ctx *Context, srv *catalog.ForeignServer, tbls []*catalog.Table, cascade, restartSeqs bool) error
}
type ForeignModifyState interface {
    BatchSize() int
    Insert([]Row) ([]Row, error); Update(Row, tid Datum) (Row, error); Delete(tid Datum) (Row, error)
    End() error
}
```

There is no separate `BeginForeignInsert`: `optimizer.NewForeignInsertTarget` makes the target that COPY uses, and tuple routing can use, and `BeginForeignModify` takes it.
A row given back is the server's: the table's columns, then the ctid. `End` is not called after an error of the change itself.

The callbacks of P11 (ANALYZE, IMPORT FOREIGN SCHEMA) are added together with the code that calls them; until then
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

`Insert`, `Update` and `Delete` have a field `Foreign *ForeignTarget` for a foreign target, and operators of their own for it (`foreignInsertOp`, `foreignChangeOp`), so that the local
operators stay as they are. `foreignInsertOp` repeats the per-row steps before the write (defaults, BEFORE triggers, stored generated columns) and calls the FDW.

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
The result is the child of the `Update` or `Delete`; `ForeignTarget` says where in its rows the values, the ctid and the old row are. Join search, pushdown and parameterised paths therefore apply without extra code.

This cannot be a parser-AST SELECT: view expansion inside `planUpdate` yields resolved `optimizer.Expr` quals and a proxy table, and some SET forms
(array subscripts) have no target-list equivalent. So the SELECT is only a skeleton with the FROM items and WHERE, and `planState.change` (`foreignChange`) makes
`planSelectWithSettings` bind the target under the view's column names, add the view's quals, and take its target list from `applyUpdateAssign`. Privileges are those of the original statement: the internal SELECT must not add a
SELECT requirement on the target beyond what PostgreSQL asks for (columns read in WHERE, SET or RETURNING).

There is no new node type, so the places that switch on `*Update`/`*Delete` need nothing. (An earlier version of this design had a node `ForeignModify`.)

The remote statement is `UPDATE t SET c = $2 WHERE ctid = $1` / `DELETE FROM t WHERE ctid = $1`, one per row.
Sent columns are the assigned ones plus dependent generated columns as `DEFAULT`; with a BEFORE ROW UPDATE trigger, all columns.
Row count, `RETURNING old/new` (PG 18), BEFORE/AFTER triggers and check options follow `ExecUpdate`/`ExecDelete`.
A join that yields the same target row twice sends one statement per join row. When a statement affects no row, that join row is skipped: no RETURNING row, no AFTER
trigger, not counted (two source rows for one target give `UPDATE 1` for that target).

**Direct modify** (`postgresPlanDirectModify` :2453): if the source is a bare foreign scan (or such a scan as a direct child of an Append) with no local quals, no row triggers, no
transition tables, no stored generated columns, no check options, a RETURNING list without OLD/NEW references (`createplan.c:7321-7368`), and all SET expressions are shippable, the whole statement is sent (`Foreign Update`/`Foreign Delete`), including pushed joins and RETURNING.

**Joins of the target** (`internal/optimizer/foreigndirect.go`). `UPDATE ... FROM` and `DELETE ... USING` push the join of the target with other tables of
its server. Without direct modify the pushed join returns the target's `ctid` (and its row, for UPDATE) under `FOR UPDATE OF rN`, and the rows are changed one by one.
With direct modify the other tables become the `FROM`/`USING` of the remote statement. For it `ForeignDirect` describes the join: the new values and the
columns RETURNING reads, both as columns of the join, and a synthetic table for the returned rows (the target's columns, `ctid`, then the other tables' columns).

A wrong row here changes data, so the target's joins stay local in more cases than upstream's (`targetJoinsSafe`, `onlyInnerJoins`):

- FROM has an outer join, or a subquery or view that was pulled up. For some of these goopg places a condition at the wrong join, or takes a column of the
  nullable side for not NULL, with local tables too. Only the target's join is held back: joins among the other tables are pushed as in a SELECT.
- Semi joins (`EXISTS`, `IN`). Upstream does not send them in UPDATE and DELETE either.

`ctid` and `tableoid` of the target in RETURNING are those of the row. Upstream returns an invalid `ctid` and `tableoid` 0 from a direct modify of a join.

## 6. Mixed partitioned and inheritance targets

UPDATE/DELETE over a parent whose leaves are partly foreign: each foreign leaf runs its own `ForeignModify` with column-mapped expressions; local leaves
keep the existing loops. Moving a row into a foreign partition is a remote INSERT; the restrictions of `postgresBeginForeignInsert` (:2162) are raised with the same texts.
This is the largest single DML item and comes last.

## 7. Not consumed

`RefetchForeignRow`, `RecheckForeignScan` and `fdw_recheck_quals` have no caller because goopg does not re-run plans for EvalPlanQual. They are not implemented; the consequence is listed in the README.

## 8. Failure atomicity

A remote error aborts the local statement; the remote transaction is rolled back through 04. A local error after a successful remote write must roll the remote back as well — tested in both
autocommit and explicit blocks, on both protocols.
