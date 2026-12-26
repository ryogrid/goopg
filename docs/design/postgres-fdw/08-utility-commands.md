# 08 — EXPLAIN, utilities, partitions, async

- Status: accepted
- Date: 2026-12-22

## 1. EXPLAIN

`postgresExplainForeignScan` (:2852), `...ForeignModify` (:2959), `...DirectModify` (:2987) through a small emitter with text and structured back ends.

- Labels: `Foreign Scan on s.t alias`, `Foreign Scan` (join/upper), `Foreign Update/Delete/Insert`.
- `Relations: ((public.ft1) INNER JOIN (public.ft2))`, `Aggregate on (...)`: the numeric relation names are replaced as in :2875.
- `Remote SQL:` with VERBOSE, `Batch Size:` for inserts.
- `Output:` for a pushed join lists `fdw_scan_tlist` columns, so the relations covered by the scan must be registered in the name collector.

## 2. ANALYZE

`postgresAnalyzeForeignTable` (:4953), `postgresAcquireSampleRowsFunc` (:5088): page count and row count queries, `analyze_sampling` off/auto/random/system/bernoulli,
reservoir sampling on top. `analyzeRelationWith` is split so that sample acquisition and column statistics are separate; the foreign path uses the second half.
Bare `ANALYZE`/`VACUUM` and autovacuum skip foreign tables; they are analysed when named or as children.

Status: done (`executor/foreign_analyze.go`, `postgresfdw/analyze.go`). A wrapper implements `FdwAnalyzeRoutine`; its acquisition function offers rows to a `SampleReservoir`,
which never holds more than the wanted rows. For an inheritance tree or partitioned table with a foreign member goopg now does `acquire_inherited_sample_rows`: the result is stored
with `stainherit` and shown by `pg_stats`, and is not used by the planner yet. Trees without a foreign member still get the summed sizes only, and children of a plain inheritance
parent are analysed with it only in a tree with a foreign member. Difference: `default_statistics_target` counts for foreign tables and their trees,
and is still ignored for others.

As in `vacuum()`, `ANALYZE` and `VACUUM` commit after each relation outside a transaction block (`Context.CommitBetweenRelations`). A column list limits the columns:
the others count as columns with the statistics target 0 (`columnsToAnalyze`) and keep the statistics they have.

## 3. TRUNCATE

`postgresExecForeignTruncate` (:3005): foreign relations are grouped by server and sent as one statement each. That comes after the local ones, as in `ExecuteTruncateGuts`; `truncatable` is honoured; `RESTART IDENTITY`, `CASCADE` passed on.

## 4. COPY

COPY FROM into a foreign table or a foreign partition uses the INSERT path with batching (`postgresBeginForeignInsert`; partitions: 06 §6). COPY TO raises 42809.

## 5. IMPORT FOREIGN SCHEMA

`ImportForeignSchema` (`foreigncmds.c`) + `postgresImportForeignSchema` (:5466): two remote queries (schema exists, else HV00Q; then `pg_class`/`pg_attribute`), options
`import_collate`, `import_generated`, `import_not_null` (on) and `import_default` (off); `LIMIT TO`/`EXCEPT`. Partitions are skipped unless named in `LIMIT TO`. The generated `CREATE FOREIGN TABLE` strings run through the normal
parser and executor; errors get upstream's CONTEXT line, and the internal query with the position in it.

Status: done (`postgresfdw/import.go`, `FdwImportRoutine`). `CREATE FOREIGN TABLE` refuses types that do not exist, which `CREATE TABLE` in goopg still accepts.

## 6. Partitions and inheritance

Foreign leaves in scans come from 05 §2, routing and modification from 06 §4 and §6. `appendChildRel` accepts foreign members so that merge-append and partitionwise joins keep working.

## 7. Asynchronous append

Options `async_capable` (server, table; a join is capable if one side is) and the setting `enable_async_append` (on). `async_capable` is off by default, so nothing changes without it: costs are the
same, as in PostgreSQL, and an Append without an asynchronous member still runs as `setOp`.

**Planning** (`optimizer/asyncappend.go`). `markAsyncAppends` runs last, only for a statement with foreign tables. It marks the scans directly below an Append (UNION, UNION ALL, partitions, inheritance
children) with `ForeignScan.Async` and the top link of the chain with `SetOp.AsyncAppend`. Never for a Merge Append or a parallel Append. `asyncCapableScan` is `mark_async_capable_plan`: projections and
conditions between Append and scan belong to the scan in PostgreSQL; a one-time filter, a subquery with a volatile target list, and every other node make the member synchronous. An inlined CTE is no node.

**Execution** (`executor/append_async.go`). `asyncAppendOp` is a port of `execAsync.c` and the `ExecAppendAsync*` functions, with the same order of requests, waits and results. It calls the wrapper through
`ForeignAsyncScanState` (request, configure wait, notify). In an asynchronous scan `Next` returns `ErrNoAsyncRow` when the rows at hand are used up; projections and filters pass it on and can go on
afterwards. The Append waits on the channels of `Conn.Ready()` and the statement's context, with the wait event `AppendReady`. All of it runs in the session's goroutine; no other goroutine than the
client's reader touches a connection.

**postgres_fdw** (`postgresfdw/scan_async.go`). At most one FETCH is in process on a connection, in `RemoteConn.PendingAreq`. Whoever wants to send another command first reads its result
(`ProcessPending`); rows found then wait in the scan until the Append comes to it. A rescan and the end of a scan do so too. After an error, or when the statement is cancelled, `End` does not wait:
the abort cancels the FETCH. `Context.StatementFailed` tells `End` about an error elsewhere in the plan. An error of the FETCH that is found only by `End` (`LIMIT`) is the error of the statement, as in
PostgreSQL; `ForeignScanState.End` returns an error for that. `RELEASE SAVEPOINT` with a FETCH in process fails with "another command is already in progress", also as in PostgreSQL.

Differences:

- Synchronous members are opened after the first requests, not before, because `Open` of a goopg operator can do much of the work (sort, hash). A nested Append with a scan on the same connection
  therefore completes the outer request when it is opened.
- The foreign members of a partitioned or inherited target of UPDATE or DELETE are read one after the other (06 §4), so EXPLAIN shows `Foreign Scan` there and not `Async Foreign Scan`.
- There is no pruning when the Append starts, so no `Subplans Removed` and no member that is `never executed`.
- The formats JSON, XML and YAML of EXPLAIN have no `Async Capable`, as they have no `Parallel Aware`. The node type is `Foreign Scan`.
