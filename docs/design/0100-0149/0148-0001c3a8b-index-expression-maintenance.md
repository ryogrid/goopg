# M0148-0001c3a8b — expression-index maintenance: errors, HOT, textcat

Status: landed 2026-12-09.

## Problem

Three defects in maintaining expression indexes, found while c3a8 moved
expression keys to the tuple format:

1. **Key errors were swallowed.** The INSERT-time index maintenance loops
   (`maintainUniqueIndexesForInsert`, and the upsert siblings
   `maintainNonArbiterIndexesCapture` and `maintainNonArbiterIndexesForUpdate`)
   `continue`d on any key-build error. An expression that raises (`(a/b)`
   with b = 0) therefore left the row out of the index. PG's FormIndexDatum
   ereports and the statement aborts.
2. **HOT ignored expression columns.** `hotUpdateEligible` blocked HOT for
   key columns, INCLUDE columns and predicate columns, but not for the
   columns an index expression reads. `UPDATE u SET k = 'A'` over an index
   on `lower(k)` was HOT: the index kept the old key, and an ordered scan
   returned the rows in their pre-update order. PG's
   RelationGetIndexAttrBitmap pulls the expression's Vars into the
   HOT-blocking set.
3. **`textcat` was missing.** `textcat(text, text)` (pg_proc 1258, the
   function behind `text || text`) did not exist. create_index's unique
   index on `textcat(f1, f2)` therefore enforced nothing.

## Changes

- The three maintenance functions now return an error. Every call site
  returns it: INSERT, the UPDATE paths, COPY, MERGE, ON CONFLICT, logical
  apply, and the ALTER TABLE rewrite. `indexKeyEvaluationError` picks out
  the errors that must abort: an `*ExecError` raised by a key expression,
  with any SQLSTATE except XX000. Internal key-encoding failures keep the
  old skip-the-index behaviour.
- `indexRowKeyValuesWithExprs` returns the expression's error (from c3a8
  slice 1). `indexRowKey` passes it on.
- `indexExpressionColumns` (partial_index_maintain.go) lists the columns
  each key expression reads. `hotUpdateEligible` adds them to the
  HOT-blocking set. An expression that cannot be resolved blocks HOT for
  every column.
- `textcat` is implemented as a strict concatenation in the executor's
  function dispatch.

## Tests

`internal/postmaster/index_expression_maintenance_test.go`
(`TestIndexExpressionMaintenance`):

- INSERT and UPDATE abort on `division by zero` from the key expression;
- a non-HOT update keeps an ordered `lower(k)` scan correct;
- create_index's `func_index_heap` enforces its unique index;
- `textcat` NULL handling.

## Measurements (regress, one case per run; HEAD 1dbfe60c2 measured the same day)

- create_index 619→617: the `textcat` DETAIL lines now match.
- Unchanged: indexing, insert_conflict, inherit, alter_table, collate,
  foreign_key, update, triggers, updatable_views, strings, text, arrays,
  expressions, copy2 and merge.

## Residue

- The blob-format fallback (`encodeExprIndexKey`, used only by clusters
  without `expression_index_tuple_keys`) still swallows evaluation errors.
- `updateChangesIndexKeys` (the KEY attribute set behind lock strength and
  HEAP_KEYS_UPDATED) still leaves out expression columns. PG puts them in
  INDEX_ATTR_BITMAP_KEY for unique indexes.
- Filed separately:
  - M0148-0001c3a8d: ON CONFLICT ((a\*2)) does not infer the expression
    index;
  - M0148-0001c3a8e: `pg_typeof` of a built-in call over literals reports
    `unknown`.
