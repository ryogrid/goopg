# M0149-0098 — every row gets its index entries, or the statement fails

Status: done (2026-12-14). This is a correctness fix (S2), not plan-parity work. No planner change.

## The defect

The three loops that file index entries (`maintainUniqueIndexesForInsert`, `maintainNonArbiterIndexesCapture`,
`maintainNonArbiterIndexesForUpdate`) skipped an index when its key could not be built, and ignored the result of the btree insert. The row
was stored without an entry, with no error. An index scan then missed it, and a unique index let a duplicate in.

The enum case that led to this task was fixed earlier (M0149-0046c). The case that remained is common: **a text, varchar or bytea value over
2704 bytes**, btree's limit. `SELECT ... WHERE v >= ''` through the index did not return the row, `WHERE v = <the value>` was an error, and
`CREATE INDEX` or `INSERT ... ON CONFLICT` on such data failed.

## What goopg does now

- **An error is returned.** `insertIndexEntry` is the one place that files an entry. A row that is too large raises PG's error: SQLSTATE 54000
  `index row size N exceeds btree version 4 maximum 2704 for index "i"`, with DETAIL and HINT (`_bt_check_third_page`, nbtutils.c). Only an
  index without btree storage is skipped (GIN, a GiST exclusion constraint, a partitioned index).
- **Long values are compressed** (`TOAST_INDEX_HACK`, `index_form_tuple`, indextuple.c). Without this, returning the error would have refused rows
  that PG stores. `FormPGIndexTuple` compresses a varlena over 510 bytes when its type allows it; the comparators decompress, as PG's do.
- **Out-of-line values are fetched** before a key is formed (`detoastIndexRow`). An UPDATE of another column carries the TOAST pointer of the
  value it does not change.
- **A search value has no size limit.** goopg's search key is an index tuple, whose size field has 13 bits. A string that does not fit, even
  compressed, is replaced by a long prefix that no stored entry can have, so it compares with every entry as the full value would
  (`shortenProbeValues`).

Entries written before this change stay valid: compressed and plain values compare by content. A row that an older goopg left out of an
index gets its entry from `REINDEX`.

## Not covered

- Indexes that keep goopg's own key format (an explicit operator class such as `text_pattern_ops`, a collation that does not order by bytes) do
  not compress. A value over 2704 bytes is refused there although PG stores it when it compresses. Before, the entry was silently missing.
- A hash index is stored as a btree, so it has the same limit; PG's has none, it stores only the hash code.
- INCLUDE columns are not stored in the index, so a long one is accepted where PG refuses it.

## Checks

- `TestPort_LongIndexKeys`, on goopg and PG 18.3: INSERT, COPY, UPDATE of the key and of another column, ON CONFLICT, expression keys, REINDEX, a
  restart, and refused rows. Unit tests in `nbtree/pgtuple_test.go` and `executor/pgindex_tuplekey_test.go`.
- A probe of 45 column types through INSERT, COPY, UPDATE and INSERT ... SELECT: no type loses an entry.
- Regress, 57 cases: no change.
