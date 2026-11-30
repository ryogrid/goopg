# 0149-0080 — Re-port subscription/t/001\_rep\_changes.pl

Status: in progress. 0080a and 0080c are done; 0080b, 0080d and 0080e are open.

## Why a re-port

`TestPort_Subscription001RepChanges` starts no server. It passes hand-built tuples through `PgOutput`,
`DecodeMessage` and `ApplyWorker` in one process, and covers 3 operations. It stays the must-pass function, and its
inventory row stays `port`, until the faithful port passes and replaces it (milestone re-port rules 2 and 3).

`TestPort_Subscription001RepChangesWire` (`internal/testport/subscription_001_rep_changes_test.go`, gated by
`GOOPG_TAP_001`) has all 38 upstream assertions, in order, on one publisher and one subscriber. A failed assertion
does not stop the run; a timeout does, like upstream's `die`. It logs the passed count, and a run that otherwise
passes still fails if it did not reach all 38.

## Assertions passed (of 38)

| pairing | first run | after 0080a | after 0080c | stops at |
|---|---|---|---|---|
| all-goopg | 0 | 9 | 9 | walsender `pg_stat_io` poll (0080b) |
| PG 18.3 publisher → goopg subscriber | 0 | 23 | 25 | `ALTER SUBSCRIPTION … CONNECTION` (0080d) |
| goopg publisher → PG 18.3 subscriber | 9 | 9 | 9 | walsender `pg_stat_io` poll (0080b) |

Every assertion reached so far passes. The ones after each stop have not run, so more blockers may appear.

## 0080a — COPY FROM a table with no columns (done)

`CopyReadAttributesText` and `CopyReadAttributesCSV` (`copyfromparse.c`) both start with a special case for
`max_fields <= 0`. An empty line is a row; anything else is "extra data after last expected column". goopg split the
empty line into one empty field and failed with "row has 1 fields, expected 0", so the table sync of `tab_no_col`
never finished. Both readers now share `decodeZeroColumnCopyRow`. Test: TestCopyFromZeroColumnTable.

## 0080c — the apply worker follows local DDL (done)

PG marks a relation map entry invalid on any relcache change (`logicalrep_relmap_invalidate_cb`). On the next change,
`logicalrep_rel_open` finds the local table by name again and rebuilds the map. goopg kept the table pointer and the
column map until the next Relation message. Tests on the unfixed code showed three failures:

- `DROP COLUMN`: a position past the end of the row. The panic was in the apply goroutine, so the server stopped.
- `DROP` then `ADD`: the column count is unchanged, so a value went to the wrong column. It failed only because the
  types differed. With matching types it would have been stored there without an error.
- A dropped and re-created table: the row was written through the old catalog entry and lost without an error.

goopg has no relcache callback for this, so `openRel` looks the name up for every INSERT, UPDATE, DELETE and
TRUNCATE. `columnMapValid` checks the cached map against the live columns before each use. Names are unique, so
comparing each mapped name and the column count is enough. Together they cost 54, 89 and 253 ns for 4, 16 and 64
columns, with no allocations. Test: TestApplyWorkerFollowsLocalDDL.

Not covered: PG also holds a table lock from `logicalrep_rel_open` to the end of the transaction. The apply worker
takes none, so DDL running at the same time as a change can still race with it. That comes from reading the code and
has not been reproduced (M0149-0110).

## 0080b — walsender WAL reads in pg\_stat\_io (open)

001 polls `pg_stat_io` for walsender reads of object `wal`. A goopg publisher never reports any.

## 0080d and 0080e — ALTER SUBSCRIPTION … CONNECTION and RENAME TO (open)

Both parse to `CompatNoopStmt`, so the client is told the command worked and nothing changes. 001 needs both. After
CONNECTION, the conninfo's `options` must also reach the publisher's walsender.
