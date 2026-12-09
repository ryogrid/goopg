# M0148-0001c3a8a — pg_index.indisvalid: invalid indexes

Status: landed 2026-12-09.

## Problem

goopg rendered `indisvalid = true` and `indisready = true` for every index.
c3a8 made expression-key evaluation raise PG's errors, which exposed the
gap on regress indexing's `parted_isvalid` block:

- PG's failed `CREATE INDEX CONCURRENTLY … ((a/b))` leaves an INVALID index;
  the later partitioned `CREATE INDEX` attaches it and is invalid itself.
- goopg dropped the failed index, so the parent build evaluated `a/b` again
  and failed too.

Related witnesses:

- `parted_replica`: an index created ON ONLY a partitioned table is invalid
  until ATTACH PARTITION completes it.
- `parted_inval`: ATTACH PARTITION must not adopt an invalid index.
- create_index's `concur_reindex_tab4`: REINDEX behaviour on invalid indexes.

## PG behaviour ported

| PG | goopg |
|---|---|
| `pg_index.indisvalid` / `indisready` | `catalog.Index.Invalid` / `NotReady`, rendered by the virtual pg_index rows and the heap row (`buildUserPGIndexRow`); decoded at restart (`DecodePGIndexPhysicalRow` offsets 18 and 20, `loadUserIndexesFromHeap`) |
| DefineIndex commits a concurrent index before building it; a build error leaves it `!indisready && !indisvalid` | `createBTreeIndex` with `btreeIndexProps.Concurrent`: on a build error the partial storage is replaced by an empty tree, the index stays registered with `Invalid` and `NotReady`, and the error is returned |
| get_relation_info / infer_arbiter_indexes skip `!indisvalid` | `optimizer.plannerIndexes` replaces every optimizer `IndexesOnTable` call |
| DefineIndex on a partitioned table attaches a partition's matching unattached index, an invalid one included (`invalidate_parent`) | `createPartitionChildIndexes` → `matchingUnattachedIndex` (`attachIndexMatches`); the parent becomes invalid when any child is |
| `INDEX_CREATE_INVALID` for `ON ONLY` with partitions | `execCreateIndex` marks the index invalid |
| validatePartitionedIndex after ALTER INDEX … ATTACH PARTITION | `validatePartitionedIndex`: valid once every partition has a valid attached index; then the index it is a partition of is checked |
| AttachPartitionEnsureIndexes skips invalid candidates and clones through DefineIndex, which recurses into a partitioned partition | the ATTACH clone branch skips `Invalid`, and the clone recurses through `createPartitionChildIndexes` |
| reindex_index sets `indisvalid`/`indisready` on a full rebuild | `markRebuiltIndexValid` after REINDEX INDEX/TABLE, including the CONCURRENTLY swaps |
| ReindexRelationConcurrently skips an invalid index: `WARNING: skipping reindex of invalid index "s.i"` + HINT, then the "no indexes that can be reindexed concurrently" NOTICE | `concurrentlyReindexableIndexes`; the WARNING goes out inline (`Context.AddWarningWithHintInline` / `WarningFieldsFlush`) so it precedes the inline NOTICE |
| A failed REINDEX CONCURRENTLY leaves `<index>_ccnew` invalid and names it in the error | `leaveFailedConcurrentCopy` runs a concurrent build of the same definition under the `_ccnew` name, which fails the same way and leaves the copy |

## Tests

`internal/postmaster/index_validity_test.go` (`TestIndexValidity`) covers:

- the failed CIC index: invalid and not ready, never planned, then repaired
  by REINDEX;
- the `parted_isvalid` and `parted_replica` pg_index states, verbatim from
  indexing.out;
- `concur_reindex_tab4`: the `_ccnew` leftover, REINDEX TABLE CONCURRENTLY
  skipping the invalid index, and REINDEX INDEX CONCURRENTLY validating it.

## Measurements (regress, one case per run; HEAD a686f4f54 measured the same day)

Moved, with no new mismatch line:

- indexing 237→196;
- create_index 634→619;
- insert_conflict 112→111.

Unchanged:

- alter_table, cluster, constraints, event_trigger, index_including,
  index_including_gist, matview, partition_info, privileges, tablespace,
  triggers, stats, inherit, partition_prune, partition_join,
  replica_identity, create_index_spgist;
- foreign_key at 786. Its inventory figure 796 was stale, and the re-record
  corrects it.

brin times out at 300 s.

## Residue (ledgered)

- **Durability of a failed concurrent build.** PG commits phase 1, so the
  invalid index survives a restart. goopg's catalog rows belong to the
  failing statement's transaction, so the index lasts for the server's life
  only. An autonomous catalog commit is needed.
- **`NotReady` indexes are still maintained.** INSERT maintenance and
  unique checks still write to them, where PG skips `!indisready` indexes in
  ExecOpenIndices. They hold an empty tree, so reads are unaffected, but
  uniqueness among rows inserted after the failure is enforced where PG's
  is not.
- **Warning timing.** Only the reindex WARNING is flushed inline. Other
  `AddWarningWithHint` users are still sent at CommandComplete.
