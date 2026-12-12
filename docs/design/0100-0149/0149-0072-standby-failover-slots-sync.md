# M0149-0072: port recovery/t/040_standby_failover_slots_sync.pl

Upstream: `postgres/src/test/recovery/t/040_standby_failover_slots_sync.pl`. It covers failover logical slots
synchronized to a standby and used after promotion. The owner split the port by test section into M0149-0072a..f.

The Go port is `TestPort_Recovery040StandbyFailoverSlotsSync`
(`internal/testport/recovery_040_standby_failover_slots_sync_test.go`), gated by `GOOPG_TAP_040=1` until every
section passes. It runs in four pairings: all-goopg, a PG 18.3 publisher with a goopg subscriber, a goopg publisher
with a PG 18.3 subscriber, and all-PG 18.3 as the port's own reference. PG nodes use the test-module toolchain.

## 0072a (2026-12-12): the failover flag on CREATE / ALTER SUBSCRIPTION

- **Symptom.** `CREATE SUBSCRIPTION … WITH (failover = true)` on a goopg subscriber created the publisher slot without
  `failover`. ALTER SUBSCRIPTION already toggled it correctly (M0149-0068b).
- **Fix.** `CreateSubscription` hands the subscription's failover option to `walrcv_create_slot`, and
  `libpqrcv_create_slot` sends it as `CREATE_REPLICATION_SLOT "s" LOGICAL pgoutput (FAILOVER, SNAPSHOT 'nothing')`.
  goopg's `executor.Context.CreateSubscriptionSlot` hook now carries the flag through
  `ApplyLauncher.CreatePublisherSlot` to `replication.CreateRemoteLogicalSlot`.
- **Already worked.** An enabled subscription refuses `SET (failover)` with PG's message.
- **Movement.** Section a passes in 4/4 pairings.

## 0072b (2026-12-12): pg_sync_replication_slots()

- **Symptom.** The function did not exist on goopg, so its call failed both on the primary and on the standby.
- **Fix.** `executor.evalPgSyncReplicationSlots` mirrors `slotfuncs.c`.
  - Off a standby it raises 55000 "replication slots can only be synchronized to a standby server".
  - On a standby it calls the hook `goopg start` installs, `replication.SyncReplicationSlotsOnce`, which reuses the slot
    sync worker's code:
    - `ValidateSlotSyncParams` (22023);
    - the `primary_conninfo` dbname check (`CheckAndGetDbnameFromConninfo`, 22023);
    - a connection to the primary named `<cluster_name>_slotsync` (08006 on failure);
    - `validate_remote_info`, then one `synchronize_slots` pass (`SyncReplicationSlots`).
- **Already worked.** Synced slots are `synced`, not temporary, and carry their own `inactive_since` (M0149-0038's
  worker code).
- **Movement.** Section b passes in 4/4 pairings.

## 0072c (2026-12-12): synced-slot lifecycle and protections

- **`max_slot_wal_keep_size = 0`.**
  - 040 sets `64kB` on the standby; the MB GUC rounds it to 0.
  - In PG, 0 is a limit that keeps no slot WAL: `KeepLogSeg` caps slots whenever `max_slot_wal_keep_size_mb >= 0`, and
    only -1 is unlimited. goopg's retainer read 0 as no limit, so the synced slot was never invalidated at the
    restartpoint.
  - `SlotAwareRetainer.Retain` now passes a signed segment cap (`slotKeepSegs`, < 0 = none) to `keepLogSegSegs` on the
    Settings path. A struct-literal `MaxSlotKeepBytes` keeps its `<= 0` = unlimited meaning.
- **Synced-slot protections.** In recovery, a synced slot is refused as in PG, each with the DETAIL "This replication
  slot is being synchronized from the primary server.":
  - decoding: `SQLSlotChanges`, after the database check, as in `CreateDecodingContext`;
  - `ALTER_REPLICATION_SLOT`: `ReplicationSlotAlter`, which also refuses to enable failover on a standby;
  - `DROP_REPLICATION_SLOT` and `pg_drop_replication_slot()`: `ReplicationSlotDrop`.
  - The walsender learns recovery state from the new `replication.Config.IsStandby`.
- **Already worked.** A synced slot whose remote slot was dropped is dropped by the next sync. An invalidated synced
  slot is dropped ("dropped replication slot … of database with OID …") and re-created. The dbname and
  cascading-standby refusals were already in `SyncReplicationSlotsOnce` and `validateSlotSyncRemote`.
- **Movement.** Section c passes in 4/4 pairings.

## 0072d (2026-12-12): snapbuild sync, malicious search_path, worker GUC restart

- Section d (040 lines 389-595) passed as soon as it was ported. No engine change was needed:
  - the snapbuild slot's `confirmed_flush_lsn` reaches the standby through `pg_sync_replication_slots()`;
  - the sync queries resist a `search_path` that redirects `=`;
  - the slot sync worker logs the restart on a parameter change and the `hot_standby_feedback` requirement, then starts
    again;
  - the worker syncs `lsub1_slot`'s `confirmed_flush_lsn`.
- **Port fix.** Section a's port created `repl_role`, which upstream does not do. The PG pairings exposed it at
  line 475's `CREATE ROLE`. goopg accepting the duplicate is filed as M0149-0139.

## 0072e (2026-12-12): synchronized_standby_slots

- **Symptom.** The GUC was not even registered, so a logical failover slot never waited for any standby.
- **Fix.** It is now registered as in `guc_tables.c`: PGC_SIGHUP, list input, boot value `''`.
- **`replication/standby_slots.go`.**
  - `standbySlotsWaiter.caughtUp` is `StandbySlotsHaveCaughtup`. Each listed slot must exist, be physical, be valid
    and have `restart_lsn >= target`. On the first slot that fails, it logs PG's WARNING for that reason: does not
    exist, logical slot, invalidated, or "does not have active_pid" when the slot is behind with no walsender.
  - It keeps `ss_oldest_flush_lsn` and never waits on a standby.
  - `wait` re-checks every second, the timed sleep of `WaitForStandbyConfirmation`. It re-reads the GUC each time, so
    a reload that empties it releases the waiter.
- **Callers.** All of them act only for failover slots:
  - the logical walsender, via `SlotDecoder.SetRecordGate`, run before each record is decoded. This is `WalSndWaitForWal`
    → `NeedToWaitForStandbys`. The target is the WAL flushed when the wait began and stays fixed while waiting, as
    `RecentFlushPtr` does.
  - `SQLSlotChanges`: `WaitForStandbyConfirmation(end of WAL)`, from `pg_logical_slot_get_changes_guts`;
  - `SQLSlotAdvance`: `WaitForStandbyConfirmation(moveto)`, from `LogicalSlotAdvanceAndCheckSnapState`.
- **Movement.** Section e passes in 4/4 pairings.

## 0072f (2026-12-12): two_phase sync, promotion, switchover

- **Crash replay past a later TRUNCATE.**
  - Standby1 restarts after section e. Its crash replay from the last restartpoint crosses inserts into `tab_int`,
    which the primary TRUNCATEd (in place, to 0 blocks) before the standby stopped.
  - `redoHeapPageForBlock` zero-extended the relation and handed the insert an empty page. The start then failed with
    "slot 11 out of range [1,1]".
  - In PG, a heap insert or multi-insert without `XLOG_HEAP_INIT_PAGE` reads its page with RBM_NORMAL. A block past
    EOF is then `BLK_NOTFOUND` and the redo is skipped (`XLogReadBufferExtended`).
  - The new `redoInsertBlockNotFound` gates both routines that way. Heap update still extends, because goopg's
    update emitter never sets INIT. goopg also keeps no invalid-page table. Both deviations are in the ledger.
- **`pg_replication_slots` typing.** `two_phase` and `active` are now `bool`, as in PG. The `two_phase AND ...` poll
  used to fail with "operator AND requires boolean operands".
- **inactive_since at promotion.** `runPromote` calls `Slots.UpdateSyncedSlotsInactiveSince` once the receiver
  context has ended. That context also stops the slot sync launcher, so this is PG's `ShutDownSlotSync` →
  `update_synced_slots_inactive_since`.
- **Already worked.** `two_phase` and `two_phase_at` reach the standby. The promoted standby keeps both synced slots,
  serves the subscriber switched to it, and replicates the prepared transaction once it is committed there.
  `snap_test_slot` decodes the logical message.
- **Movement.** The whole port passes in 4/4 pairings. 040 is promoted to port/yes.

## Not yet

- **Concurrent synchronization.** `pg_sync_replication_slots()` does not refuse to run while the slot sync worker is
  active. PG raises "cannot synchronize replication slots concurrently" (`SyncReplicationSlots` / `SlotSyncCtx`).
- **Replay deviations.** goopg's heap update emitter never sets `XLOG_HEAP_INIT_PAGE`, so update redo still
  extends past EOF. No invalid-page table is kept. Both are in the ledger.
- **Nearby, filed.** M0146-0163 (already open): `now()` is typed timestamp. M0149-0141: the `twophase` argument of
  `pg_create_logical_replication_slot` is ignored.
- **two_phase at creation.** goopg still enables two_phase on a new subscription's slot with a follow-up
  `ALTER_REPLICATION_SLOT`, where `libpqrcv_create_slot` passes `TWO_PHASE` in the same `CREATE_REPLICATION_SLOT`
  (M0149-0068b's design).
