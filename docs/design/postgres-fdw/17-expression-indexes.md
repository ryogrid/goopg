# 17 — Indexes on expressions in the planner

- Status: accepted (reviewed 2026-12-25 for fidelity to the original and for feasibility; the findings are incorporated)
- Date: 2026-12-25
- Task: P16-60 in `TODO-PFDW.md`

An index on `(a * 2)` or `(lower(t))` serves `ORDER BY` and `ON CONFLICT` today, and nothing else: `WHERE a * 2 = 20` is a Seq Scan, and the
number of its rows is a guess. PostgreSQL treats a key that is an expression as a key like any other in every place. The storage is ready:
entries hold the value of the expression as PostgreSQL stores it (`pgIndexExprKey`, design M0148-0001c3a8).

## 1. What it is worth for sharding

The coordinator has no indexes on foreign tables, so nothing here changes which work is pushed. The gain is on a shard that runs goopg:
the statement that arrives there has conditions on expressions (`lower(name) = $1`), and a parameterized scan sends one such statement per
outer row. With `use_remote_estimate` the coordinator also plans by the shard's estimates. The steps in section 6 are in that order:
statistics, conditions and join conditions first; what only a local plan uses is last.

## 2. What PostgreSQL does

| Part | Source | Rule |
|---|---|---|
| Match | `match_index_to_operand`, indxpath.c:4413 | The whole operand must equal the key's expression, after RelabelTypes are taken off both: casts between binary-compatible types (varchar to text), not int4 to int8. A part of an operand is no match. Both sides are constant-folded (`RelationGetIndexExpressions`), so an index on `a * (1 + 1)` serves `a * 2`. |
| Which clauses | `match_clause_to_indexcol`, `match_opclause_to_indexcol` | The same as for a column: operator in the key's family, same collation (`IndexCollMatchesExprColl`), other side without the relation and not volatile. `IS NULL`, `= ANY`, the elements of a row comparison, boolean keys (`e`, `NOT e`, `e IS TRUE`), an OR of equalities on one key (`match_orclause_to_indexcol` makes `= ANY` of it, for plain scans too) and the support functions go the same way. |
| Print and execute | `fix_indexqual_operand`, createplan.c:5272 | The operand becomes a Var of the index column; EXPLAIN shows the expression again. |
| Statistics | `do_analyze_rel` (analyze.c:440), `compute_index_stats` (:865) | Computed from the rows sampled for the table, over the rows that satisfy a partial index's predicate; `stadistinct` is relative to the index's rows. Stored under the **index's** OID, `staattnum` = position, `stainherit` false. Not with `ANALYZE t (cols)`, not for an inheritance tree. `ALTER INDEX ... SET STATISTICS` gives the target, 0 skips the key. Without a sampled row in the index the old rows stay. The index gets `reltuples` and `relpages` too. The expressions run as the owner of the table with a restricted search_path. |
| Use of statistics | `examine_variable`, selfuncs.c:5397 | An expression over one relation equal to a key takes that key's statistics, from non-partial indexes only. A unique index of this key alone gives `isunique`, partial ones only with `predOK`. The nulling relations are removed first: above an outer join the statistics still apply, though the operand no longer matches the index. |
| The index's own costs | `btcostestimate`, `examine_indexcol_variable`, selfuncs.c:6155 | Correlation and the distinct values of skip arrays come from the key's own statistics, for partial indexes too. |
| Lifetime | index.c:1801, heap.c `RemoveStatistics` | Dropped with the index; REINDEX CONCURRENTLY copies them to the new index, a plain REINDEX keeps the OID. |
| Uniqueness proofs | `relation_has_unique_index_ext`, indxpath.c:4164 | A unique index on an expression makes the inner side of a join unique. |
| Order | `build_index_pathkeys` | Exists already (`addQueryPathkeyIndexExprs`), for the query's pathkeys but not for those of merge joins. |
| Min and max | `build_minmax_path`, planagg.c | The aggregate's argument is a pathkey; the qual `expr IS NOT NULL` is added. |
| Index-only | `check_index_only`, indxpath.c | Expression columns are never counted as covering, though the entries hold them. An index on `(a * 2, a)` does serve an Index Only Scan for a query that needs `a`. |

## 3. The central choice: a view of the relation with one column more

About 137 functions in the producers (`pathindex*.go`, `pathbitmap*.go`, `pathparamindex.go`, `costindex.go`, `createplan*.go`) find a key by the
**name** in `Index.Columns[i]` and look type and statistics up in `Table.Columns` by the same name. Giving each of them a second case for
expressions means 137 chances to forget one, and a forgotten one that treats `""` as a name can lose a condition.

Instead the search sees the expression as a column. For a base relation with a usable expression key (section 5) that occurs in one of its conditions or
join clauses, `exprKeyView` builds once per relation and statement:

- a copy of the `catalog.Table` with one more column per distinct key expression, appended after the real ones. Its name is
  `indexExprColumnKey` (`"\x00expr:" + text`; no SQL name contains NUL), its type is the expression's, its statistics are the
  index's (section 4), or none;
- a copy of each `catalog.Index` with these names in `Columns`, and a pointer to the original (`ViewOf`);
- each restriction conjunct and join clause with the operands that equal a key replaced by a `ColumnRef` to the new column, together with
  the clause it came from.

The producers match and build over the view. The rest of the planner never sees it:

1. **One way in.** The producers fetch their inputs in about 25 places (`plannerIndexes`, `extractFilterConjuncts(rel.baseLeaf)`, `relInfos[i].table`,
   `clauses.all`). These become fields of one `indexInputs` per relation, which is either the originals or the view. `addConstEquatedColumns` and
   `addChildIndexPaths` (children of a partitionwise join, each with its own column order and so its own view) read it too.
2. **One way out.** The producers find a used clause by comparing pointers with the list they were given, some in loops that end only when it is
   found (`restrictionNullTestsOnColumn`), so the clauses of a path under construction are the view's. When the path is finished, one function,
   `leaveExprKeyView`, replaces the index, `local`, the `local` of each `saopColQuals` entry, `ri`, `innerKey` and the pathkeys by the originals; key
   operands (the constant side) are never copied. Everything that sees a path in a pathlist, `searchRelIndexPathCost` with its comparison of index
   pointers included, sees the catalog's index. The finished plan needs no second translation.
3. **Estimates and proofs use the originals.** Selectivities are computed against the leaf (`rangeIndexSelectivity`, `baseColumnOfTable`), and a partial
   index is proven by the clauses as written: `WHERE a * 2 > 0` proves the predicate `a * 2 > 0` only if nothing was replaced.
4. **Positions.** Matchers compare `cr.Index` with the position in `Table.Columns`, and a `ctid` or `tableoid` that a plan reads as a column has the
   position after the last one. The view therefore keeps unnamed places for the system columns before its own columns; no key of a view has an
   empty name, so nothing can bind to them.
5. **Only whole operands are replaced**: the sides of a comparison, the elements of a row comparison, the argument of a null or boolean test, the left side of `= ANY`,
   and a clause that is a key itself. The collation of the clause must be the key's; for `lower(t) = 'x' COLLATE "other"` the operand matches and
   the clause does not. A rewritten `restrictInfo` copies relids, `ecID` and the outer join flags; computing them again would be wrong.
6. **Refusals that today rest on the empty name** are written out: skip scans over an expression key, and index-only scans of an index with one (until step 6). The checks are
   `indexSkipNullSafe`, `restrictionSkipRun`, `restrictionSkipRange`, `skipRunFor`, `indexUnboundKeysNotNull` and both index-only producers.
7. **No view, no change.** Without a matching expression the producers receive the originals. TPC-H and TPC-DS have no expression indexes, so
   their plans must not change by one byte.

Rejected: expressions as real, hidden catalog columns (everything that copies a table would carry them, and `SELECT *`, COPY and the relcache
count columns); and a method `KeyOperand(i)` at all call sites (137 of them, see above).

## 4. Statistics

- ANALYZE evaluates the keys over the sample (`indexRowKeyValuesWithExprs`) and calls `computeSampleStats` on the values. An error
  raised by an expression ends ANALYZE, as in the original. The size of the sample takes the targets of the index's keys into account.
- `catalog.Index` gets `KeyStats []ColumnStats`, parallel to `Columns`. Rows go to `pg_statistic` with `starelid` = index OID. The loader
  (`loadStatisticsFromHeapForDB`) drops rows of an index today and must keep them; `pg_restore_attribute_stats` returns early for an index and must
  not. `pg_stats` shows the index as `tablename` and its column's name as `attname`.
- DROP INDEX, also through its table, removes the rows. `adoptShadow` (REINDEX) gives a new OID in goopg, so it moves them, for the
  concurrent and the plain form.
- Reading: `ColumnRef` gives the column, an expression over one relation the first non-partial index with this key and statistics. That
  is needed in `examineJoinVar`, the restriction selectivities, `estimate_num_groups` and the hash bucket estimate. A join above the relation counts positions over its
  whole row, so the expression is rebound to the relation's own columns before it is compared; this also covers the case above an outer join.
- `isunique` follows section 2 and gives an equality one row, also without statistics.

## 5. Which indexes take part, and wrong rows

An index takes part if `plannerIndexes` accepts it and its entries are in PostgreSQL's format. `pgIndexExprKey` alone does not say so: `buildPGIndexKeyDesc`
refuses an explicit operator class or a collation that is not bytewise, and such an index keeps the old format, without entries for NULL. The test is
`catalog.IndexHasNullKeyedEntries`. An index with `text_pattern_ops` on an expression therefore stays unused, unlike in PostgreSQL.

The resolved expressions and the predicate are kept with the index (`Index.Relcache`, as `rd_indexprs` and `rd_indpred`): they are resolved with the
catalog, once per version of it (`indexExprsOf`). Without the catalog the operators of ranges, the functions and the types of users were unknown there. Callers
without a catalog ask the handle that made the index. An expression that no longer resolves is an error of the statement that writes or builds, not a missing entry.

Wrong rows are the risk of this task: until now a missing or stale entry of such an index changed an order or a uniqueness check at most, now it loses a
row. In the executor:

- The probes look a key up by name (operators_index.go, operators_bitmap.go, index_trailing_saop.go, and EXPLAIN in three files). They take the key from
  `indexKeyColumnAt`, which exists.
- `indexScanColumnRef` returns the resolved expression for an expression key. It is what EvalPlanQual, UPDATE, DELETE and `FOR UPDATE` build the condition
  from. Where it fails, `operators_lockrows.go` leaves the condition out of the recheck without a word, and a row that another transaction changed would be returned.
- `indexScanCondition` must refuse a scan whose only condition is a null test that it cannot rebuild. For columns this is right today: UPDATE, DELETE, MERGE
  and `FOR UPDATE` over `a IS NULL`, alone and against a concurrent change of `a`, were tried on 2026-12-25 and gave the right rows.
- The recheck of a parameterized bitmap scan (paramjoin.go) looks for the key's name in the scan's output and panics; it is built from the original clause.

The test for this compares index and sequential scans after INSERT, UPDATE of a column inside the expression (never HOT), of another column (HOT), COPY,
`ON CONFLICT`, MERGE, a rolled-back savepoint, VACUUM, REINDEX and a restart, and calls `bt_index_check(…, heapallindexed)`. Further cases: the null tests above on
expressions; a partial index on the same expression; `ctid` and `tableoid` next to an expression; a partition with another order of columns; an index on
`(a * 2, a)`; `coalesce(b.t, '') = c.x` above `a LEFT JOIN b`; statistics after REINDEX CONCURRENTLY and a restart.

## 6. Steps

Each can be merged alone and is tested against plans of 18.3 (`testdata/expression_index.sql/.txt`).

1. **Statistics**: all of section 4.
2. **Executor**: probes, the rebuilt conditions and EXPLAIN take expression keys. No plan uses them yet; the tests build the nodes.
3. **Conditions of one relation**, plain Index Scan: `=`, ranges, `= ANY`, OR on one key, null tests, several keys, partial indexes, children of partitionwise joins.
4. **Bitmap scans** of the same conditions, with BitmapAnd and BitmapOr.
5. **Join clauses**: parameterized plain and bitmap scans, Memoize above them, uniqueness of the inner side. Then `max(a * 2)` from the index: an aggregate that was pushed
   down runs on the shard.
6. **Local plans**: merge joins over the order of an expression key, ordered paths of partitions, index-only scans of `(a * 2, a)`, `20 = a * 2` printed commuted, equalities implied
   by a class with a function call (`lower(b.t) = a.x AND a.x = 'foo'`; `ecMemberIdent` refuses calls).

State on 2026-12-25: steps 1 to 5 are done, `max(a * 2)` included, and of step 6 the merge joins and the ordered paths of partitions and of the members of
UNION ALL. Open are index-only scans that return or test an expression key, and the equalities implied by a class with a function call. Neither sends anything
else to a shard. (An index-only scan that returns only plain columns of such an index, `count(b)` with an index on `(a + b, b)`, exists.)

Not in this task: support functions for `LIKE` on expressions (only if the column case has it already it comes by itself), extended statistics on
expressions (`CREATE STATISTICS … ON (a * 2)`), skip scans over an expression key.
