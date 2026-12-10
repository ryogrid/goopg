# M0149-0038 — Port recovery/t/046\_checkpoint\_logical\_slot.pl (first half)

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

This task ports the first half. It runs on a goopg node and on a PG 18.3
reference node (`tmp/pg183-inj`, with injection\_points and test\_decoding).
Both pass.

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

## Not ported (deferral ledger, M0149-0038)

The second half needs pieces goopg does not have:
- the slot sync worker (`sync_replication_slots`, failover slots,
  `synced = t`);
- the standby restartpoint's `restartpoint-before-slot-invalidation` point.

The inventory row stays `failed` ("port in progress") until then.
