# M0149-0038 — Port recovery/t/046\_checkpoint\_logical\_slot.pl

046 has two halves.

1. **Single node.** A checkpoint is held at `checkpoint-before-old-wal-removal`.
   The logical slot's SQL decoding (`pg_logical_slot_get_changes`) is held at
   `logical-replication-slot-advance-segment`, the point where
   LogicalConfirmReceivedLocation saves a restart\_lsn that moved into a new
   WAL segment. The physical slot is advanced, the checkpoint is released
   and the server is stopped immediately. After the restart,
   `pg_logical_slot_get_changes` must still succeed ("Logical slot still
   valid").
2. **Standby.** A failover logical slot is synchronized to a standby by
   `sync_replication_slots` while the standby's restartpoint is held at
   `restartpoint-before-slot-invalidation`. The synced slot must not be
   invalidated.

Both halves are ported. The test runs all-goopg and, as the reference,
all-PG 18.3 (`tmp/pg183-inj`, with injection\_points and test\_decoding).
Both pass. The first half landed in 17d97d49e; the second half (failover
slots and the slot sync worker) in the following commit.

## What landed

- **`logical-replication-slot-advance-segment`.** SQL decoding
  (`replication.Handler.runSQLDecoding`) runs a `beforeSave` hook before it
  moves the slot, when the new position lies in a different WAL segment from
  the slot's restart\_lsn. The postmaster's hook
  (`slotAdvanceSegmentHook`) runs the injection point:
  - a `wait` action shows the point as the backend's wait event in
    pg\_stat\_activity (`wait_for_event('client backend', …)`);
  - an error from the hook aborts the call before the slot is saved.
- **Interruptible injection waits.** `injection.Reporter.Interrupt` ends a
  `wait` early with `ErrInterrupted`. PG's injection\_wait sleeps on a
  condition variable whose CHECK\_FOR\_INTERRUPTS lets a terminated backend
  die. Without this, the backend held at the point blocked
  `goopg stop -m immediate` indefinitely, since nothing would wake it. The
  SQL decoding hook passes the statement context.
- **Physical slot reservation before the first checkpoint.**
  ReplicationSlotReserveWal reserves a physical slot at GetRedoRecPtr. In
  PG, StartupXLOG seeds that pointer from pg\_control, so it exists before
  this run's first checkpoint. goopg's checkpointer only knew the redo
  pointer of checkpoints it had run itself, so it fell back to the WAL
  insert position. That position can lie ahead of `pg_current_wal_lsn()`
  (the write position), so 046's first
  `pg_replication_slot_advance('slot_physical', pg_current_wal_lsn())`
  failed with "minimum is". Both reservation paths now fall back to
  `control.StartupRedoLSN1` (checkPointCopy.redo):
  - `pg_create_physical_replication_slot`;
  - the walsender's `CREATE_REPLICATION_SLOT … RESERVE_WAL`.

## Second half: failover slots and the slot sync worker

- **Failover slots on the primary.** `pg_create_logical_replication_slot`'s
  fifth argument, `CREATE_REPLICATION_SLOT … (FAILOVER)` and
  `ALTER_REPLICATION_SLOT ( FAILOVER b )` set `Slot.Failover`
  (`Slots.SetFailover`).
  - A standby refuses it: "cannot enable failover for a replication slot
    created on the standby".
- **State file.** `Slot.Failover`, `Slot.Synced` and `Slot.Temporary`
  (persistency `RS_TEMPORARY`) use PG's own bytes in
  ReplicationSlotPersistentData. `OpenSlots` drops a slot that is not
  `RS_PERSISTENT`, as RestoreSlotFromDisk does.
- **pg\_replication\_slots** reports `temporary`, `failover` and `synced`
  from the slot. `temporary` is now typed bool, as in PG. Before, it was
  text, and the slot sync query's `NOT temporary` failed on a goopg primary
  with "operator NOT requires a boolean operand".
- **Slot sync worker** (`internal/replication/slotsync.go`, a port of
  slotsync.c):
  - **Launcher.** `RunSlotSyncLauncher` is MaybeStartSlotSyncWorker. It runs
    on a hot standby, which `startStandby` launches on the receiver context,
    so promotion ends it. While `sync_replication_slots` is on and
    ValidateSlotSyncParams passes (wal\_level logical, primary\_slot\_name,
    hot\_standby\_feedback, primary\_conninfo), it keeps one worker
    running. Restarts are throttled to 10 s; a parameter change restarts the
    worker at once.
  - **Worker.** It connects with primary\_conninfo's dbname
    (application\_name `<cluster_name>_slotsync worker`), then runs
    validate\_remote\_info.
  - **Each cycle.** It runs PG's `synchronize_slots` query against the
    primary and `drop_local_obsolete_slots`, then `synchronize_one_slot` for
    each slot.
  - **Naptime.** 200 ms, doubling to 30 s while nothing changes. GUCs are
    re-read every 200 ms in place of SIGHUP.
- **reserve\_wal\_for\_local\_slot.** `Slots.CreateSynced` creates the copy
  `RS_TEMPORARY` and synced. Its restart\_lsn is the larger of the remote
  restart\_lsn and the oldest LSN the standby keeps (the redo pointer, or
  the slots' minimum when that is older). This is the part 046 checks: the
  remote restart\_lsn precedes the redo pointer of the restartpoint held at
  the point. A copy reserved there would be invalidated once the
  restartpoint resumed with its earlier horizon.
- **The remote slot behind the reservation.** update\_local\_synced\_slot
  logs "could not synchronize replication slot", and the copy stays
  temporary. Once the remote slot catches up, the copy is persisted ("newly
  created replication slot … is sync-ready now").
- **Matches PG.** In 046 goopg and PG 18.3 end in the same state: the
  standby's copy sits at the restartpoint's redo (`0/xx000028`, one segment
  past the primary slot), with NULL confirmed\_flush, temporary, synced and
  failover set.
- **`restartpoint-before-slot-invalidation`.** The point runs in the
  restartpoint arm (`Config.BeforeRestartpointSlotInvalidation`), after the
  new redo pointer is adopted and before the slot-aware WAL retention.

## Divergences (deferral ledger, M0149-0038)

- **No consistent-snapshot check.** goopg's decoder keeps no snapbuild state,
  so update\_local\_synced\_slot copies the remote positions directly (PG's
  SnapBuildSnapshotExists branch). PG would otherwise run
  LogicalSlotAdvanceAndCheckSnapState and persist only on a consistent
  snapshot.
- **Promotion leaves synced slots alone.** It does not reset `synced`, does
  not drop not-yet-ready copies, and does not stamp inactive\_since
  (update\_synced\_slots\_inactive\_since).
- **Not implemented:**
  - pg\_sync\_replication\_slots();
  - the worker's pg\_stat\_activity row (backend\_type "slotsync worker");
  - the primary's synchronized\_standby\_slots wait.
- **Other pg\_replication\_slots columns are still typed text** (`active`,
  `xmin`, `catalog_xmin`, the LSNs, `two_phase`).
