# M0148-0001c3a8 — expression index keys in the tuple key format

Status: slice 1 landed 2026-12-09 (a135c52ac); slice 3 (planner) landed
2026-12-09. Sub-partitioned members and expression index quals are open.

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

## Slice 3: ordered plans over expression keys

PG's query_pathkeys hold every sort expression
(make_pathkeys_for_sortclauses), and build_index_pathkeys matches an
expression index column to them through the index tlist. goopg's planner
stopped at each of these steps; slice 3 opens them in order.

- **Query pathkeys (querypathkeys.go).** `resolvePresearchSortExprTree` admits
  a sort, group, distinct or window item that is an expression over the
  searched relations' columns. The written form must be function calls,
  operators, casts or COLLATE over columns and literals, and the resolved
  form must be non-volatile with no sublink. Ordered-aggregate keys
  (adjust_group_pathkeys_for_groupagg) stay columns-only, because their
  aggregate-stage twin `presortedAggKeysOrAbsent` still names columns only
  and the two must elect the same set.
- **Index pathkeys (pathkeysindex.go).** `buildIndexPathkeys` names an
  expression column through `colExprs[indexExprColumnKey(idx, i)]`.
  `addQueryPathkeyIndexExprs` fills that key for each index when a query
  pathkey equals the index expression resolved over the table
  (`keyMatchesTableColumn`, the comparison the ordered partition Append
  already used). Only a pathkey over this one relation, in the table's own
  column layout, is compared: planner ColumnRefs compare by schema position,
  so a joined layout would need rebinding. Both the base-rel producer
  (`addOrderedIndexPaths`) and the appendrel child producer
  (`addChildIndexPaths`) call it.
- **Search boundary (upperorderedinput.go).** `validatedSearchPathkeys` used
  to stop at the first non-column key. It now keeps an expression key that
  is deterministic and whose every column is confirmed in the published
  schema. `orderPreservingExpr` accepts a FuncCall to a built-in whose every
  overload is non-volatile and scalar.
- **Expression-keyed partitioned tables (partscheme.go).** `newPartScheme`
  returned nil for an expression partition key, so `partition by range (a,
  abs(b), c)` never got child rels and therefore no Merge Append. The scheme
  now carries such a table, with `keyPos = -1` for expression keys and
  `exprKey` set.
  - `samePartitionScheme`, `partkeyEquiJoined` and `rangePartitionsOrderedOn`
    decline an expr-key scheme (no partitionwise join, no
    partitions_are_ordered).
  - The no-default case keeps `addOrderedPartitionAppendPaths`' plain
    Append.
  - `addOrderedAppendRelChildPath` accepts expression query keys over the
    appendrel and files the Merge Append arm.
- **Executor (operators_index.go).** `indexRangeBounds` resolved its column
  by name. A full ordered scan of an index whose leading key is an
  expression (`u (lower(k))`) therefore failed with `indexed column ""`. It
  now takes the expression key's synthetic column (`indexKeyColumnAt`).

Witnesses (all now plan as PG and return the sorted seq scan's rows):

- `select * from t order by a, abs(b), c` and its DESC form: a single
  `Index Scan [Backward]`.
- `select * from u order by lower(k)`, also under LIMIT, GROUP BY lower(k)
  and a WHERE filter.
- inherit's `mcrparted` with `mcrparted_def`: `Merge Append` of seven
  `Index Scan using mcrparted*_a_abs_c_idx`.

Tests: `internal/postmaster/expression_index_ordered_plans_test.go`. Unit
tests updated: `TestDeriveQueryPathkeys` (expression, volatile and sublink
keys) and `TestPartSchemeMatching` (an expr-key scheme matches no
partitionwise join).

Regress, one case per run, against HEAD 7676aa4d0 measured the same day:

- inherit 604→594;
- unchanged: create_index, indexing, partition_prune, aggregates (PASS),
  select, union, window, groupingsets, select_distinct, limit,
  incremental_sort, partition_join, collate, subselect, with,
  partition_aggregate, tsrf and rangefuncs. join times out at 300 s on both
  builds.

TPC-H and TPC-DS plan channels: fire-set has no changed query.

## M0148-0001c3a8c slice 1: a sub-partitioned member in the ordered Append

`addOrderedPartitionAppendPaths` (orderedpartitionappend.go) refused any
multi-level hierarchy. PG's accumulate_append_subpath pulls an ordered
child Append's subpaths into the parent Append. A sub-partitioned member with
a single partition is ordered trivially, so it is flattened. The producer
now does the same:

- the appendrel's table is the leaves' lowest common partitioned ancestor
  (`partitionCommonAncestor`);
- each leaf is ordered by its top-level partition's bound in that table
  (`topPartitionOf`);
- `rangeLowerBound` reads the partition's own bound (`ownPartitionBound`): a
  sub-partitioned partition also carries its children's bounds;
- a sub-partitioned member with more than one leaf still declines. PG puts
  a Merge Append of its leaves under the Append there.

Witness: inherit `select a, abs(b) from mcrparted order by a, abs(b), c`
after `drop table mcrparted5_def`. It now plans PG's flattened Append of six
Index Scans; DESC gives the reversed Backward form. inherit 594→585.
Test: `TestOrderedAppendFlattensSingleLeafSubpartition`.

## M0148-0001c3a8c slice 2: the nested Merge Append

A sub-partitioned member with several leaves (a default partition included)
cannot be flattened. accumulate\_append\_subpath keeps its MergeAppend as
one subpath of the parent's ordered Append. `addOrderedPartitionAppendPaths`
now groups the leaves by top-level partition:

- a group with one leaf is a plain member;
- a larger group becomes a left-deep `MergeKeys` SetOp chain over the
  leaves' ordered scans, in PartitionDesc order, costed by
  `mergeAppendCost`.

EXPLAIN parity needed three pieces:

- **Range-table position.** expand\_partitioned\_rtentry gives the
  intermediate partition its own RTE just before its partitions. Expansion
  (planner.go, the partition-aware scan) now allocates that RTID in the same
  depth-first position, keeps it in `SetOp.subpartRTIDs`, and puts it on
  the nested merge. The intermediate is then named `mcrparted_6` and its
  leaves `_7`/`_8`. An unused intermediate RTID names nothing, so a plain
  Append's aliases are unchanged.
- **Key deparsing.** `SetOp.SubpartitionMerge`: the nested merge's Sort Key
  deparses through its first subplan (set\_deparse\_plan), giving
  `mcrparted_7.a`. It registers a name but binds no column source
  (explain\_names.go collect / scopeSources), and `appendRelMergeKeyParts`
  skips it.
- **The rebuilt chain's top link.** `rebuildUnionAllChain` always tops the
  chain with the original top link, which carries the appendrel's RTID and
  name, also when the rebuilt chain has fewer members.

Witness: inherit's mcrparted with mcrparted5 (LIST) = {mcrparted5a,
mcrparted5\_def} now prints PG's plan verbatim. inherit 585→574.
Test: `TestOrderedAppendNestedSubpartitionMergeAppend`, alias numbering
included.

## Residue

- Sub-partitioned expression-keyed tables:
  - The single-leaf flattened form landed in c3a8c slice 1.
  - The mixed `Append + Merge Append` landed in c3a8c slice 2, on the
    ORDERED upper rel.
  - The search side still has no nested-appendrel scheme. `newPartScheme`
    declines a leaf whose parent is a sub-partitioned member, so restricted
    or join queries over such tables get no child rels.
  - PG builds nested appendrels with their own schemes
    (accumulate_append_subpath).
- The `where a < 20` form needs plan-time pruning (M0148-0001k1).
- Joins: an expression pathkey is matched only over one relation in the
  table's own column layout.
- `SELECT DISTINCT lower(k)` keeps a Sort above the ordered index scan.
- Expression index quals (`where lower(k) = 'ab'`) are not generated as index
  paths. `indexProbeKey` and the probe form still match key attributes by
  column name.
- INSERT-time index maintenance (`maintainUniqueIndexesForInsert` and its
  upsert siblings) still `continue`s on a key error, so an expression that
  raises leaves the row out of the index where PG aborts the INSERT.
- `textcat` is missing from goopg's functions. create_index's
  `func_index_heap (textcat(f1,f2))` therefore enforces nothing.

## Follow-up: ON CONFLICT DO UPDATE unique-check order (AI-20261210-000429-001, 2026-12-10)

Once expression keys became probeable, `insert-conflict-do-update-2` broke:
`ON CONFLICT (lower(key)) DO UPDATE SET key = EXCLUDED.key` raised 23505 on
its own arbiter. `upsertOp` checked unique indexes for the new version before
`applyUpdate` stamped the old version deleted. `indexKeyColumnsChanged`
cannot fingerprint an expression key without an executor context, so the
probe ran and found the still-live old version.

The check now runs inside `applyUpdate`, after the stamp and after the
BEFORE UPDATE trigger. This is ExecUpdate's order: heap\_update, then
ExecInsertIndexTuples with `_bt_check_unique`, which treats a version
deleted by its own transaction as dead.

No extra expression evaluation is added, so the side-effect counts in
`insert-conflict-specconflict` are unchanged. Regress triggers moved
784→783 because the check now sees the post-trigger row. Test:
`TestUpsertExpressionArbiterUpdatesOwnRow`.
