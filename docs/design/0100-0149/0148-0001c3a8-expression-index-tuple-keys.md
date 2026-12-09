# M0148-0001c3a8 — expression index keys in the tuple key format

Status: slice 1 landed 2026-12-09. Planner admission of the remaining ordered
plans (slice 3) is open.

## Problem

`buildPGIndexKeyDesc` refused an expression key ("key N is an expression").
Every expression index therefore kept goopg's blob key format, and the blob
format stores no NULL-keyed entries. `catalog.IndexHasNullKeyedEntries` was
false for these indexes, so the planner's full ordered scans
(`indexUnboundKeysNotNull`) refused them. PG stores every heap row in an
expression index, NULL results included (FormIndexDatum +
index_form_tuple). Its ordered Append and Merge Append over
`mcrparted_a_abs_c_idx (a, abs(b), c)` return every row.

Witness: regress inherit, `select * from mcrparted order by a, abs(b), c`
(and DESC) after `create index mcrparted_a_abs_c_idx on mcrparted (a, abs(b), c)`.

## PG behaviour ported

- **Key typing.** An index's pg_attribute row for an expression key takes
  `exprType` of the expression (index.c ConstructTupleDescriptor). goopg
  gives each expression key a synthetic `*catalog.Column` typed by
  `optimizer.ExprResultType(ResolveIndexPredicate(ColExprs[i], table))`, with
  Ordinal -1 and no name (`pgIndexExprKey`, `pgindex_exprkey.go`). Both
  `pgIndexKeyColumns` and `buildPGIndexKeyDesc` use it.
- **Key values.** FormIndexDatum evaluates each expression over the heap row:
  - `indexRowKey` does this through `indexRowKeyValuesWithExprs`, which
    returns the expression's error instead of answering "no entry".
  - The bulk build's tuple branch uses the resolved `keyExprs`.
  - The ON CONFLICT arbiter key evaluates `ArbiterExprs[i]`.
- **Arbiter expressions in index order.** `OnConflictPlan.ArbiterColumns`
  follows the arbiter index's key order, but `ArbiterExprs` was taken from the
  inference target, whose order may differ (`ON CONFLICT (lower(fruit), key)`
  infers `(key, lower(fruit))`). The executor now evaluates the index's own
  key expression for each -1 slot, as ExecCheckIndexConstraints does. Before
  this, the blob path silently skipped the conflict check.
- **Opclass normalisation by expression type.** CREATE INDEX drops an explicit
  opclass spelling equal to the type's default. That check now uses the
  expression's type for an expression key (ComputeIndexAttrs uses exprType),
  so `((f1 || f2) text_ops)` takes the tuple format like a plain text key.
- **23505 DETAIL.** BuildIndexValueDescription renders each key with
  `pg_get_indexdef_columns_extended(..., PRETTYFLAG_PAREN)`. An expression key
  prints as `lower(k)` or `(f1 || f2)`, and its value comes from evaluating
  the expression. `buildUniqueConstraintDetail` and `nndDetail` used to print
  `Key ()=()` for expression keys. They now use `expressionKeyDetail`.
  `prettyIndexColumn` drops the redundant outer pair that the non-pretty
  deparse plus the column wrap produce.

## Data safety: the cluster capability

A blob-format expression index already on disk must keep its format. The new
`expression_index_tuple_keys` capability works like `null_keyed_index_entries`:

- initdb writes it to `global/pg_goopg_features`.
- `initdb.Open` sets `catalog.SetExpressionIndexTupleKeys`.

`pgIndexExprKey` answers only when the capability is on. Older clusters keep
the blob format for every expression index.

## Restart: expression keys were dropped (fixed)

`loadUserIndexesFromHeap` (initdb/open.go) rebuilt each index's key list from
`pg_index.indkey` and skipped every attnum 0. In PG, attnum 0 means "the next
entry of indexprs" (RelationGetIndexExpressions). As a result, on HEAD:

- An index built only of expressions (`u (lower(k))`) disappeared at the next
  restart. A UNIQUE one stopped enforcing.
- A mixed index `(a, abs(b), c)` would reload as `(a, c)`. Under the tuple
  format that misreads every entry.

The reload now parses the heap-persisted indexprs text
(`executor.ParseIndexExprsText`) and consumes one expression per attnum 0. It
restores `ColExprs` / `ColExprStrings`, typing each expression for the
opclass reverse-resolution. If indkey and indexprs disagree, the index is
skipped with a WARN rather than registered with wrong keys.

## Tests

- `internal/postmaster/expression_index_restart_test.go`
  (`TestExpressionIndexSurvivesRestart`) covers a real data-directory round
  trip:
  - pg_get_indexdef of an all-expression UNIQUE index and a mixed index;
  - enforcement with PG's DETAIL `Key (lower(k))=(ab) already exists.`;
  - inserts after the restart;
  - a full ordered index scan returning every row, NULL abs(b) included,
    identical to the seq-scan result.

  This scenario fails on HEAD; the index is gone after the restart.
- `internal/executor/pgindex_exprkey_test.go` (`TestPrettyIndexColumn`).
- `internal/initdb/goopg_features_test.go`: the marker now lists ten features.

## Measurements (regress, one case per run; HEAD 9fcc327cb measured the same day)

| case | HEAD | after |
|---|---|---|
| inherit | 622 | 604 |
| create_index | 636 | 634 |
| partition_prune | 1674 | 1672 |
| expressions | 45 | 44 |
| insert_conflict | 112 | 112 |
| alter_table | 614 | 614 |
| btree_index | 90 | 90 |
| collate | 152 | 152 |
| indexing | 234 | 237 |

indexing +3 is a newly exposed gap, not a wrong result:

- HEAD's blob build swallowed `division by zero` in `parted_isvalid_idx_11 ((a/b))`
  and built the index silently.
- goopg now raises PG's error at CREATE INDEX CONCURRENTLY.
- PG then leaves the failed concurrent index INVALID, and the parent's
  `create index parted_isvalid_idx` attaches it. goopg drops the index
  instead, so the parent build evaluates `a/b` again and errors too.
- Filed as M0148-0001c3a8a.

## Residue

- Slice 3 (planner):
  - Merge Append over expression-key child paths when a default partition
    exists;
  - the mixed Append + Merge Append for a sub-partitioned member;
  - `select a, abs(b) …` projections;
  - single-relation pathkeys from an expression key. `ORDER BY a, abs(b), c`
    on a plain table plans `Incremental Sort (Presorted Key: a)` over the
    index scan, where PG uses the index order directly (build_index_pathkeys
    on expression index columns).
  - The `where a < 20` form needs plan-time pruning (M0148-0001k1).
- Expression index quals (`where lower(k) = 'ab'`) are not generated as index
  paths. `indexProbeKey` and the probe form still match key attributes by
  column name.
- INSERT-time index maintenance (`maintainUniqueIndexesForInsert` and its
  upsert siblings) still `continue`s on a key error, so an expression that
  raises leaves the row out of the index where PG aborts the INSERT.
- `textcat` is missing from goopg's functions. create_index's
  `func_index_heap (textcat(f1,f2))` therefore enforces nothing.
