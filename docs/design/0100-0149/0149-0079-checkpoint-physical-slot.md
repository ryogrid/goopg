# 0149-0079 — Re-port recovery/t/047\_checkpoint\_physical\_slot.pl

Upstream: `postgres/src/test/recovery/t/047_checkpoint_physical_slot.pl`; `src/backend/utils/misc/injection_point.c`;
`src/test/modules/injection_points/injection_points.c`; `xlog.c` CreateCheckPoint.

## What the test checks

A physical slot advanced while a checkpoint is held just before it removes old WAL must still find the segment of its
`restart_lsn` in `pg_wal` after an immediate stop and restart. The test holds the checkpoint with an injection point:

1. `CREATE EXTENSION injection_points`, create `slot_physical`, write WAL, checkpoint, `advance_wal(20)`.
2. A background session attaches `wait` to `checkpoint-before-old-wal-removal` and runs `CHECKPOINT`.
3. `wait_for_event('checkpointer', 'checkpoint-before-old-wal-removal')` polls `pg_stat_activity`.
4. `pg_replication_slot_advance('slot_physical', pg_current_wal_lsn())`, then `injection_points_wakeup`.
5. Immediate stop, start, and the WAL segment of the slot's `restart_lsn` must exist.

The current port (`TestPort_Recovery047CheckpointPhysicalSlot`) is a shortcut: no injection point, no slot advance, no
crash check. It stays until the faithful port (0079c) replaces it.

## 0079a — injection points

- `internal/utils/injection` is PG's injection-point registry plus the injection\_points module's actions. goopg is
  one process, so the shared-memory registry is a package value.
  - `Attach(name, action)`: `error`, `notice` or `wait`; otherwise "incorrect action \"%s\" for injection point
    creation". A second attach of a name is "injection point \"%s\" already defined".
  - `Detach(name)`: "could not detach injection point \"%s\"" when nothing is attached.
  - `Run(name, reporter)` is `INJECTION_POINT(name)`. A `wait` takes one of 8 wait slots
    (INJ\_MAX\_WAIT), reports its wait, and sleeps until the slot's counter changes.
  - `Wakeup(name)` bumps the counter of the slot waiting at `name`; "could not find injection point %s to wake up"
    when nobody waits there.
- SQL: `injection_points_attach`, `injection_points_detach`, `injection_points_wakeup` (STRICT, void; errors carry
  XX000 because PG raises them with elog). `CREATE EXTENSION injection_points` is accepted (version 1.0).
- The checkpointer runs `checkpoint-before-old-wal-removal` after the checkpoint record and before WAL retention, the
  place of `INJECTION_POINT("checkpoint-before-old-wal-removal")` in CreateCheckPoint. Restartpoints have no such
  point, as in PG.
- Wait reporting: a waiting point shows wait\_event\_type `InjectionPoint` and the point's name. PG registers the name
  as a custom wait event (WaitEventInjectionPointNew); goopg's activity registry packed wait events through fixed
  tables, so it gained `RegisterCustomWaitEvent`, whose codes start at 1000 and are never released, like PG's.

## Not covered

- The functions exist whether or not the extension was created, as for pg\_prewarm.
- `injection_points_run`, `_cached`, `_load`, `_set_local` and the statistics functions are not implemented; no
  point other than `checkpoint-before-old-wal-removal` exists in goopg's code.
- An `error` action on the checkpointer's point is logged, not raised: goopg's checkpoint has no ERROR path to abort
  through.
