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
parent are analysed with it only in a tree with a foreign member. Differences: several tables are analysed in one transaction; `default_statistics_target` counts for foreign tables and their trees,
and is still ignored for others; a column list is checked, but all columns are analysed.

## 3. TRUNCATE

`postgresExecForeignTruncate` (:3005): foreign relations are grouped by server and sent as one statement each. PostgreSQL does that after truncating the local ones; goopg does it before, because an error could not always bring back a truncated local table; `truncatable` is honoured; `RESTART IDENTITY`, `CASCADE` passed on.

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

`async_capable` + `enable_async_append`. New `asyncAppendOp` over flattened UNION ALL, partition and inheritance members, never for an ordered append: per connection one request in flight, and readiness by `Conn.Ready()`.
Two scans that share a connection are serialised through `pendingAreq` (`process_pending_request` :7529); before any other command is sent on a connection the pending request is completed.
No goroutine other than the client's reader touches a connection. EXPLAIN shows `Async Foreign Scan`. Off by default upstream, therefore the last feature phase.
