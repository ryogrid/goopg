# M0149-0124 — a unique key is checked and inserted in one step

Status: done (2026-12-15). Data corruption (S2), not plan-parity work. No planner change beyond one flag on the ON CONFLICT plan.

## The defect

The task reported two subscriptions storing a duplicate primary key. The cause was not in the apply worker: **any two sessions** could. goopg checked a
unique key before writing the heap row and inserted the index entry after it, with nothing in between. Two sessions that passed the check at the same
time both inserted. With 8 sessions inserting the same 3000 keys, goopg stored 4129 rows (PG 18.3: 3000). INSERT, COPY, MERGE, ON CONFLICT DO UPDATE,
an expression index, a NULLS NOT DISTINCT index and an exclusion constraint all let duplicates in.

PG's `_bt_doinsert` checks and inserts under one lock on the leaf page (`_bt_check_unique`), so the second of two inserters always sees the first.

## Design

`unique_insert.go`. Every entry of a unique index (or of an exclusion constraint's btree) is inserted under the lock of its key's **stripe**, one of
1024, and each insert advances the stripe's counter.

- The check (`checkUniqueIndex`, the exclusion check) notes the counter **before** it searches the index, and keeps the passed check for the row
  (`keepUniqueProbe`).
- `insertIndexEntry` takes the check back (`takeUniqueProbe`). Under the stripe lock: if the counter has not moved, nobody inserted the key since the
  search, and the check still holds. Otherwise the lock is released, the check runs again (waiting for an open holder, as before) and the insert is
  retried. After three lost races the check runs under the lock without waiting, so a busy stripe cannot starve an insert.
- An index without a passed check for the row (a key that did not change in an UPDATE) is inserted under the lock too: the counter must move for
  every new entry.

The stripe is a hash of the key's bytes when equal keys always have equal bytes (integers, text without a collation, numeric with a scale, dates,
uuid, …). Otherwise — INCLUDE columns, expressions, NULLS NOT DISTINCT, numeric without a scale, a collation — the whole index has one stripe, which is
still correct, only coarser. The common path costs one uncontended mutex: instructions per INSERT, ON CONFLICT and COPY row moved by about 1% on an
A/B against the previous commit.

### ON CONFLICT

The arbiter entry is always inserted under the stripe lock, as PG inserts the speculative entry. Only if the counter moved since the probe is the index
searched again, after the row's other entries are in (PG's check after `ExecInsertIndexTuples`); a conflict withdraws the row. Before, every
insert searched again and two sessions could each withdraw their row because of the other's. A withdrawn row (xmax = xmin) is dead to every session,
as PG makes it invisible; waiting for its inserter had made two such sessions wait for each other forever, and that wait now joins the wait-for graph.
ON CONFLICT DO UPDATE checks under the page lock that the conflicting row was not updated or deleted since it was read (`heap_lock_tuple`'s
TM_Updated), and starts the conflict over instead of keeping two live versions.

## Duplicates one session could store

Found by the same test, fixed here because they are the same defect:

| case | before | now (PG) |
|---|---|---|
| a row that was only locked (`SELECT ... FOR UPDATE`), then INSERT of its key | duplicate | 23505: a row lock is no deletion (`tupleHoldsUniqueKey`) |
| a key whose deleter rolled back after the snapshot | duplicate | 23505 (`ClassifyXID`) |
| ON CONFLICT (a) with a duplicate in another unique index | duplicate | 23505; a bare DO NOTHING skips the row (`ExecCheckIndexConstraints`) |
| `UPDATE ... FROM` onto an existing key | duplicate | 23505 |
| `DEFERRABLE INITIALLY DEFERRED` outside a transaction block | never checked | checked at the end of the statement |
| a deferred check on a table outside the default schema or database | never checked | checked (the table is found by OID) |

Rechecks of deferred constraints and NULLS NOT DISTINCT checks wait for an open transaction that holds the key (`waitForKeyHolders`), as PG does, instead
of failing both transactions.

The apply worker turns a duplicate found while inserting the entry into its insert_exists / update_exists conflict (`applyLateConflict`).

## Tests

- `TestPort_UniqueUnderConcurrency`: 8 sessions, 1000 keys, 14 ways of writing them; a PG 18.3 arm.
- `TestPort_UniqueOneSession`: the cases in the table; a PG 18.3 arm.
- `TestPort_TwoSubscriptionsOneTable`: the reported case, with a PG 18.3 subscriber.
- The isolation suite, including `insert-conflict-specconflict`, which pins PG's order of speculative insertion.

## Not covered

- The GiST `&&` exclusion check scans the heap and is not atomic with the insert.
- A unique check that meets a key whose deleter is still open fails at once; PG waits for the deleter.
