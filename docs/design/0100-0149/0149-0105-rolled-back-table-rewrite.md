# 0149-0105 — A rolled-back DROP COLUMN / ALTER COLUMN TYPE keeps the table's rows

Status: done (2026-12-10). This is a correctness fix (S2, data loss), not a TAP port.

## The defect

On a fresh cluster:

```sql
CREATE TABLE d1 (a int, c int);
INSERT INTO d1 VALUES (1,10),(2,20);
BEGIN; ALTER TABLE d1 DROP COLUMN c; ROLLBACK;
SELECT * FROM d1;
```

PG 18.3 returns both rows with `c` intact. goopg returned no rows, and column `c` was gone. The same happened with
`ALTER COLUMN TYPE`, with `ROLLBACK TO` a savepoint taken before either statement, and with `TRUNCATE` inside a
rolled-back savepoint.

`dropColumn` and `execAlterColumnType` (`internal/executor/operators_ddl.go`) rewrite the table in place:

1. They read every visible row.
2. They truncate the heap and its indexes.
3. They re-insert the rows under the current (sub)transaction.

Nothing undid this. After the rollback the old tuples were physically gone and the new ones belonged to an aborted
transaction. `tbl.Columns` and the indexes dropped with the column stayed changed in memory.

## PG's mechanism, and what goopg does instead

PG never removes the old rows inside the transaction:

- `ATRewriteTable` writes into a new relfilenode (`make_new_heap` / `finish_heap_swap`). The old file is removed only
  at commit (`RelationDropStorage`).
- `DROP COLUMN` does not rewrite at all. It sets `attisdropped`.

goopg derives a relation's relfilenode from its OID. `Table.RelFileNodeOID` is set only when a base backup is loaded,
so a live relfilenode swap would need catalog and durability work (see the ledger). This fix keeps the in-place
rewrite and makes it undoable with the machinery TRUNCATE already used:

- **`recordRewriteUndo`.** It runs before any mutation. It records the before-image of the heap and of every index
  (`snapshotRelPages` → `RecordTruncate`). It also records a savepoint undo that restores the old column list and
  re-registers the indexes `DROP COLUMN` drops (`InMemory.RestoreIndex`). The empty-table `ALTER TYPE` path records
  only the column undo.
- **Depth-keyed truncate undos.** `TruncateUndoEntry.Depth` is the savepoint depth at record time.
  - `ROLLBACK TO` restores the entries at or above its level (`TakePendingTruncatesToDepth`). Before this,
    `TRUNCATE` inside a rolled-back savepoint was never restored either.
  - `ROLLBACK` restores all of them, newest first. Oldest-first restored `TRUNCATE; INSERT; TRUNCATE; ROLLBACK` to
    the state after the `INSERT`.
- **RELEASE.** `RELEASE` lowers the depth of the depth-keyed undos (both lists) to the parent's level. A released
  subtransaction's changes belong to its parent, so a later sibling savepoint's `ROLLBACK TO` must not undo them.
  The `SET TABLESPACE` undo (M0149-0006) had the same flaw.
- **Catalog rows.** The `pg_class` / `pg_attribute` rows need no undo. They are deleted and re-inserted under the
  (sub)transaction's xid, so MVCC hides the change once it aborts.

## Residuals (deferral ledger 2026-12-10, M0149-0105)

- **Not PG's mechanism.** The rewrite still truncates in place rather than writing a new relfilenode, and the
  transaction holds a full in-memory page copy of the table and its indexes.
- **No crash safety.** The in-place truncate is not WAL-logged, so a crash before commit loses the old rows.
- **Autocommit failures.** An autocommit rewrite that fails in its re-insert phase has no undo.
- **TRUNCATE.** It is also in place (`RelationSetNewRelfilenode` is not ported).

## Tests

- `internal/postmaster` `TestRolledBackTableRewriteKeepsRows` covers:
  - `ROLLBACK`, and `ROLLBACK TO`, of `DROP COLUMN` and of `ALTER COLUMN TYPE`, including the dropped index coming
    back;
  - `TRUNCATE` inside a rolled-back savepoint, and two `TRUNCATE`s followed by `ROLLBACK`;
  - a released `DROP COLUMN` surviving a sibling savepoint's `ROLLBACK TO`.

  With the undo disabled it fails: the table is empty, the index is lost and the column is gone.

## M0149-0067 (2026-12-12): a rolled-back ADD COLUMN

- **Symptom.** `BEGIN; ALTER TABLE t ADD COLUMN z int; ROLLBACK` left `z` in goopg's in-memory column list, so
  `SELECT *` showed it. The same held under `ROLLBACK TO` a savepoint taken before the ADD.
  - The `pg_attribute` heap rows died with the aborted (sub)xid, but the catalog the executor and logical decoding read
    did not change back.
  - Recovery test `019_stream_subxact_ddl_abort` decoded its final INSERT with the rolled-back columns, and the
    subscriber's apply worker rejected it.
- **Fix.** `addColumnRecursive` records a savepoint undo before each table's `AddColumn`, for the root and every
  inherited or partition child (`recordAddColumnUndo`). The undo restores the column list and the NOT NULL constraint
  list.
  - It uses the same `RecordSavepointUndo` path as the DROP COLUMN / ALTER TYPE undos, so ROLLBACK, ROLLBACK TO and
    RELEASE behave alike.
  - ADD COLUMN writes no tuples (a constant default is the column's missing value), so no heap before-image is
    needed.
- **Decoding.** `xlog.ColumnDef` carries `Dropped` (`attisdropped`). pgoutput's published-column mask and test_decoding
  skip dropped columns, as `logicalrep_write_attrs` / `logicalrep_write_tuple` and `tuple_to_stringinfo` do.
- **Not PG's mechanism.** PG reloads the relation's tuple descriptor at abort through relcache invalidation. goopg
  replays explicit undos; see the M0149-0105 ledger row.
