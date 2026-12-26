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
type ForeignScanState interface { Next() (Row, storage.ItemPointer, error); ReScan() error; End() error }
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

The target's joins stay local in these cases (`joinsOfTargetOK`):

- The target would be on the nullable side of an outer join. Upstream cannot get there either, as the target is only inner-joined.
- Semi joins (`EXISTS`, `IN`). Upstream does not send them in UPDATE and DELETE either.
- The target is a member of a partitioned or inherited target. The append of the members is joined, as upstream (§6).

`ctid` and `tableoid` of the target in RETURNING are those of the row. Upstream returns an invalid `ctid` and `tableoid` 0 from a direct modify of a join.

## 6. Mixed partitioned and inheritance targets

**Routing** (`foreign_route.go`). INSERT, COPY FROM, MERGE and an UPDATE that moves a row give a row for a foreign partition to a `foreignRouter`. It opens the
partition at the first row for it, fires its row triggers (its own and those of the partitioned tables above it), computes stored generated columns and collects batches as
`ExecInsert` does: a partition's full batch is sent alone; everything is sent before a BEFORE ROW trigger and at the end. COPY keeps rows until its buffer is full and then
sends all partitions' rows. Partition bound, NOT NULL and CHECK are the server's. What is refused is what PostgreSQL refuses: `ON CONFLICT` with an inference or DO UPDATE,
a trigger with transition tables on the parent, a BEFORE ROW trigger of the parent that changes the partition (goopg does not check the last one for tables with local
partitions only).

**MERGE.** A foreign target is refused before the statement is analysed further, a foreign child only at the end, if the condition of `Merge.TargetCondition` does not exclude
it (`checkMergeChildren`, as `make_modifytable`); the executor leaves out members by the same condition. The INSERT and UPDATE actions share one `foreignRouter`. Deviation:
PostgreSQL deparses the INSERT for a routed row of MERGE with the range table index of the parent, while RETURNING and the check option of a view have that of the first
partition, so it does not ask the server for the stored row: they see the values that were sent, also if a trigger or default of the server changed them, and a check option lets
such rows pass. goopg reads the stored row, as both do for INSERT and UPDATE.

**UPDATE and DELETE** (`foreigntree.go`, `foreign_tree.go`). A target with foreign members is planned once, like a foreign target (§5): the internal SELECT reads the tree under
`FOR UPDATE`, so its Append takes part in the join search, other tables are read once, and conditions are sent to the members and exclude partitions as in a SELECT.
`Update.Tree`/`Delete.Tree` (`ModifyTree`) has the members that are left (`List`) and says where a plan row has the new values, the columns for RETURNING, `tableoid`, `ctid` and the
old row of a foreign member. There is no `LockRows` in the plan; it is kept in the tree (`Locked`), because EvalPlanQual and EXPLAIN need what it knows of the row marks.

One loop (`changeTree.change`) reads the plan and gives each row to its member by `tableoid`: a local member is changed by the row functions of the loops for local tables, a foreign one by
`foreignChangeOp`. Row counts, RETURNING, triggers and remote commands so come in PostgreSQL's order. A foreign member whose rows need nothing else is changed directly, member by member: its scan in
the Append runs the statement at its first row. A row of a local member that was changed meanwhile is computed again with the newest version (§7); one that was moved to another partition is an error 40001.

Every UPDATE and DELETE of a table goes this way, also of one table alone; only system catalogs and views with triggers do not. `WHERE CURRENT OF` of a foreign table is refused before a scan starts, and children are not excluded by their CHECK constraints.

**Which partitions are members** matters, because moving a row into a foreign partition that the statement also changes is an error (`cannot route tuples into foreign table to be
updated`, `postgresBeginForeignInsert` :2162). A partition that was excluded when the statement was planned is no member. A foreign row never moves: the server's CHECK decides.

**Virtual generated columns** (`foreignvirtual.go`) are never the server's value. PostgreSQL replaces them by their expression before planning; goopg stores those of its own
tables, so it does this for foreign tables only. The wrapper fetches the columns the expression reads, `foreignScanOp` (or, for RETURNING, the modification) computes the
column, and `rexpr` resolves a reference to the column as its expression, so conditions, sort keys and SET values that use it are pushed down. EXPLAIN shows the column's name
where PostgreSQL shows the expression, if it is evaluated here.

## 7. EvalPlanQual

If a row that `SELECT … FOR UPDATE/SHARE` wants to lock was changed meanwhile, `lockRowsOp` locks the newest version of every locked table's row and computes the plan below it again for
that one combination of rows (`rowRecheck`, `executor/epq.go`): conditions, joins, null-extension and target list. Before, goopg only checked the scan's own filter with the new row, for local tables too.

- The rows come from junk columns, as upstream: the ctid of a heap row (`ROW_MARK_REFERENCE`), for a foreign table a copy of the row (`ROW_MARK_COPY`). A foreign base scan makes the copy itself;
  in a join it is upstream's `CASE WHEN (rN.*)::text IS NOT NULL THEN ROW(…) END`.
- A foreign base scan checks `fdw_recheck_quals` (`ForeignScan.RecheckQuals`), a foreign join computes its local plan (`LocalJoin`, `postgresRecheckForeignScan`). EXPLAIN prints that plan.
- A ctid mark is an integer (`rowMarkDatum`), not text, because every scanned row has one, also of tables that are not locked. `rebaseRowMarkPlan` passes the marks through each `Project` while it moves
  the references of the plan, so that they agree with the final widths. A `ctid` in the query is text, and after a recheck that of the new version.
- An anti join holds without a check, as upstream, where the inner row of the joined row is none. The inner side of a semi join is read again. Upstream marks it too and checks only the inner row that
  was found first: if that one no longer matches the new version but another one does, goopg returns the row and PostgreSQL does not.
- `LockRows.Recheck` is set only if every node of the plan is known (`recheckChildren`, `optimizer/epqplan.go`). Other plans keep the old check: scans of system catalogs, partitioned tables, subqueries that
  are not pulled up, functions, VALUES and CTEs, index-only scans, index scans with skip prefixes or IS NULL keys, semi and anti joins as an index nested loop, null-aware anti joins.
- If one foreign scan answers the whole statement there is no `LockRows` (05 §6) and nothing to compute again.

`RefetchForeignRow` has no caller, as postgres_fdw does not implement it either.

## 8. Failure atomicity

A remote error aborts the local statement; the remote transaction is rolled back through 04. A local error after a successful remote write must roll the remote back as well — tested in both
autocommit and explicit blocks, on both protocols.
