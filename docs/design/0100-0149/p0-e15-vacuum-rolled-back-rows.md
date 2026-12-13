# P0-E15 — VACUUM removes rolled-back rows instead of reviving them

Status: done (2026-12-13). This is a correctness fix (S2, wrong results), not plan-parity work. No planner change.

## The defect

After `BEGIN; INSERT ...; ROLLBACK; VACUUM;` the rolled-back row was visible to every scan, for good. Autovacuum did the
same. Three decisions looked only at whether the inserting transaction was old, never at whether it had committed:

| decision | goopg before | PG 18.3 |
| --- | --- | --- |
| prune | kept the tuple | an aborted inserter makes it dead at once (`HeapTupleSatisfiesVacuumHorizon`, heapam_visibility.c) |
| freeze | rewrote its xmin to the frozen XID | refuses an xmin that did not commit (`heap_prepare_freeze_tuple`, heapam.c) |
| all-visible | set the bit | needs a committed xmin and no LP_DEAD item (`heap_page_is_all_visible`, vacuumlazy.c) |

The freeze cutoff hid behind a fourth: `nextXID - freeze_min_age` wrapped on a young cluster and was clamped to
OldestXmin, so a plain VACUUM froze everything.

## What goopg does now

- `storage.XidAborted` answers whether an XID is **recorded** as aborted, itself or through a parent. An unrecorded one
  counts as neither aborted nor committed, so its tuple is kept, not frozen, and keeps the page from being all-visible.
  `TupleDeadToAll` uses it, so VACUUM, on-access pruning and the index kill list agree.
- `vacuum.FreezeCutoff` is `vacuum_get_cutoffs` with its modular arithmetic, shared by VACUUM and autovacuum.
- A page with LP_DEAD items is marked all-visible by the second heap pass, as in `lazy_vacuum_heap_page`. That pass now
  runs before `relallvisible` is counted.

## What pruning these rows makes possible

A rolled-back HOT update leaves HEAP_HOT_UPDATED and `t_ctid` on the old version. Its new version can now be pruned, and
the slot given to another row. So:

- deleting or replacing a tuple clears the bit and any old forward link (`heap_delete`, heapam.c);
- an index scan follows a HOT link only if the next version's xmin is the xmax that made the link
  (`heap_hot_search_buffer`, heapam_handler.c / heapam.c).

## Found on the way: savepoint rows lost after a crash (S1, data loss)

A commit stamped only the top-level XID in pg_xact. VACUUM could therefore not tell that a savepoint's rows had
committed. Worse, after a crash, when the commit record lay before the last checkpoint, the startup sweep stamped those
subtransactions **aborted** and their rows disappeared. The commit now stamps its subtransactions too
(`TransactionIdCommitTree`, transam.c). For a cluster an older binary wrote, the sweep stamps an unrecorded
subtransaction committed if its parent is.

## Not covered

- A row an older binary has already revived cannot be told from a real one.
- On a cluster without the `heap_lp_lifecycle` capability the second heap pass does not run, so a page that had a
  deleted row is no longer marked all-visible.

## Verification

- The repro's output equals `analysis/p0e15/pg18.out`.
- `TestPort_VacuumDropsRolledBackRows`: plain and FREEZE, each scan type, savepoints, a restart, slot reuse, and a row
  still being inserted. `TestPort_SavepointRowsSurviveCrash` fails without the commit stamping.
- By hand: a cluster written by the previous build and opened by this one, after a clean stop and after a crash, with and
  without the commit's WAL.
- Regress: no case changed against the previous build (`join` flaps on both). `brin`, `brin_bloom` and `brin_multi` time
  out on both builds and were not compared: `brin.sql` loops for ever on a NULL `ctid` (M0149-0001h1a84).
