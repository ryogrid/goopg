# 0149-0080 — Re-port subscription/t/001\_rep\_changes.pl

Status: in progress. 0080a is done; 0080c and 0080b are open.

## Why a re-port

`TestPort_Subscription001RepChanges` starts no server. It passes hand-built tuples through `PgOutput`,
`DecodeMessage` and `ApplyWorker` in one process, and covers 3 operations. It stays the must-pass function, and its
inventory row stays `port`, until the faithful port passes and replaces it (milestone re-port rules 2 and 3).

`TestPort_Subscription001RepChangesWire` (`internal/testport/subscription_001_rep_changes_test.go`, gated by
`GOOPG_TAP_001`) has all 38 upstream assertions, in order, on one publisher and one subscriber. A failed assertion
does not stop the run; a timeout does, like upstream's `die`. It logs the passed count, and a run that otherwise
passes still fails if it did not reach all 38.

## Assertions passed (of 38)

| pairing | first run | after 0080a | stops at |
|---|---|---|---|
| all-goopg | 0 | 9 | walsender `pg_stat_io` poll (0080b) |
| PG 18.3 publisher → goopg subscriber | 0 | 23 | subscriber panic after DROP COLUMN (0080c) |
| goopg publisher → PG 18.3 subscriber | 9 | 9 | walsender `pg_stat_io` poll (0080b) |

Every assertion reached so far passes. The ones after each stop have not run, so more blockers may appear.

## 0080a — COPY FROM a table with no columns (done)

`CopyReadAttributesText` and `CopyReadAttributesCSV` (`copyfromparse.c`) both start with a special case for
`max_fields <= 0`. An empty line is a row; anything else is "extra data after last expected column". goopg split the
empty line into one empty field and failed with "row has 1 fields, expected 0", so the table sync of `tab_no_col`
never finished. Both readers now share `decodeZeroColumnCopyRow`. Test: TestCopyFromZeroColumnTable.

## 0080c — stale apply column map (open, S2)

`applyRel` caches its remote-to-local column map until the next Relation message. After a local `DROP COLUMN`, the
next UPDATE indexes past the row and panics in the apply goroutine, which stops the whole server. PG marks the entry
invalid on any relcache change (`logicalrep_relmap_invalidate_cb`), and `logicalrep_rel_open` rebuilds it. Drop then
add keeps the column count, so it could write to the wrong column. That case is untested.

## 0080b — walsender WAL reads in pg\_stat\_io (open)

001 polls `pg_stat_io` for walsender reads of object `wal`. A goopg publisher never reports any.
