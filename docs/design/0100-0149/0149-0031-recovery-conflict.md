# 0149-0031 — Port recovery/t/031\_recovery\_conflict.pl (hot-standby recovery conflicts)

Status: in progress. `TestPort_Recovery031RecoveryConflict`
(`internal/testport/recovery_031_recovery_conflict_test.go`) is written and gated by `GOOPG_TAP_031`. The 2026-11-25
detour classification was lifted by the owner's amendment of 2026-12-10: a long chain of fixable defects is no longer
a detour for a TAP port.

## The test

A hot standby with `max_standby_streaming_delay = 50ms` must cancel the session that blocks replay, log PG's DETAIL
text, and count the conflict in `pg_stat_database_conflicts.confl_*` and `pg_stat_database.conflicts`. There is one
section per conflict type:

| section | standby session | primary action | DETAIL |
|---|---|---|---|
| buffer pin | cursor FETCH holds a heap page pin | `VACUUM FREEZE` (cleanup lock on replay) | User was holding shared buffer pin for too long |
| snapshot | cursor snapshot | UPDATE + `VACUUM FREEZE` (prune with a conflict horizon) | User query might have needed to see row versions that must be removed |
| lock | `LOCK TABLE … IN ACCESS SHARE MODE` in a transaction | `DROP TABLE` (replayed AccessExclusiveLock) | User was holding a relation lock for too long |
| tablespace | cursor with a temp file (`temp_tablespaces`) | `DROP TABLESPACE` | User was or might have been using tablespace that must be dropped |
| startup deadlock | pin held while waiting for a lock a prepared transaction holds | `VACUUM FREEZE` | User transaction caused buffer deadlock with recovery. |
| database | connected to `test_db` | `DROP DATABASE` | User was connected to a database that must be dropped |

## State on 2026-12-10

- **Fixed in this slice:**
  - goopg would not start with 031's `postgresql.conf`. `max_standby_streaming_delay`, `max_standby_archive_delay`,
    `log_recovery_conflict_waits`, `log_temp_files` and `temp_tablespaces` are now registered with PG's boot values
    and contexts, and appear in the sample file.
  - A goopg standby refused `LOCK TABLE … IN ACCESS SHARE MODE` ("cannot execute LOCK TABLE during recovery"). The
    M0149-0009a classifier compared the lock mode against words, but the parser stores the lock name
    (`AccessShareLock`), so every mode counted as stronger than ROW EXCLUSIVE.
- **Remaining failures:**
  - goopg standby (both pairings): none of the six conflicts fires. Replay never waits on or cancels a standby
    session, and nothing counts. `pg_stat_database.conflicts` = 2 comes from unrelated counting.
  - goopg primary → PG 18.3 standby: the tablespace and database sections pass. Buffer pin, snapshot, lock and
    startup deadlock never fire on the PG standby, because goopg's WAL lacks the records that trigger them:
    - a `VACUUM FREEZE` prune/freeze record needing a cleanup lock, with `snapshotConflictHorizon`;
    - `XLOG_STANDBY_LOCK` for the AccessExclusiveLock of `DROP TABLE`.

## Slices (M0149-0031a)

1. goopg primary WAL: `XLOG_STANDBY_LOCK` for AccessExclusiveLocks (`LogAccessExclusiveLock`), and
   `XLOG_HEAP2_PRUNE_VACUUM_SCAN` / freeze records carrying `snapshotConflictHorizon` and the cleanup-lock flag. Both
   are proven by the goopg → PG pairing.
2. goopg standby: `ResolveRecoveryConflictWithVirtualXIDs`, i.e. cancel the conflicting sessions after
   `max_standby_streaming_delay`. The FATAL/ERROR text has DETAIL, SQLSTATE 40001 (57P04 for a database), and
   `pgstat_report_recovery_conflict` counters. This is shared by every conflict type.
3. One goopg-standby trigger per type: replay waits for a buffer pin (`LockBufferForCleanup`), the prune conflict
   horizon against standby snapshots, replayed AccessExclusive locks against session locks, temp files against a
   tablespace drop, startup deadlock detection, and database drop.

## Slice 1a (2026-12-10): XLOG\_STANDBY\_LOCK from a goopg primary

Following `LockAcquireExtended`'s `log_lock` step (lock.c): a relation AccessExclusiveLock taken outside recovery at
`wal_level >= replica` assigns the transaction an xid and writes `XLOG_STANDBY_LOCK`, via `LogAccessExclusiveLock`
(standby.c).

- **Encoder.** `xlog.EncodeStandbyLockPG` writes `xl_standby_locks {nlocks; {xid, dbOid, relOid}}`, with the header
  xid set to the locking transaction. `pg_waldump` shows `Standby LOCK xid 753 db 5 rel 16385`, 42 bytes as in PG.
- **Where it is logged.** `Context.logAccessExclusiveLock` runs where the lock is requested: `acquireDDLLockTxn`,
  `acquireRelLockTxn` (LOCK TABLE) and `acquireRelLockMaybeTransient`. goopg's lock bookkeeping is a no-op in
  autocommit, but PG logs the lock in every transaction.
- **Scope.** Each relation is logged once per statement. System catalogs are skipped, as the lock helpers skip them.
- **Movement.** goopg primary → PG 18.3 standby goes from 2/7 to 5/7 sections; lock conflict and buffer pin now pass.
- **Next on this pairing.**
  - snapshot: prune/freeze records carrying `snapshotConflictHorizon`;
  - startup deadlock: the PG standby's `SELECT` never waits on the prepared transaction's lock. Check that the
    replayed lock survives `RUNNING_XACTS` (`StandbyReleaseOldLocks` drops locks of xids it does not see running,
    and prepared xids must be listed) and the PREPARE record.
- goopg standbys still ignore the record (slice 2).

## Slices 1b–1d (2026-12-10): goopg primary → PG 18.3 standby passes 7/7

- **1b, prune conflict horizon.** `pagePruneCore` accumulates `PruneResult.ConflictHorizon`, pruneheap.c's
  `latest_xid_removed`, via `HeapTupleHeaderAdvanceConflictHorizon`: the newest update or delete xmax of a removed
  tuple, skipping aborted inserters, lock-only and multixact xmax, and self-deletes.
  - `EncodeHeapPruneOptPG` sets `XLHP_HAS_CONFLICT_HORIZON` and writes the horizon after the flags; the prune log hook
    carries it.
  - `pg_waldump`: `PRUNE_ON_ACCESS snapshotConflictHorizon: 755`. The PG standby now raises the snapshot conflict.
- **1c, the create record at creation.** `XLOG_SMGR_CREATE` used to be written only when block 0 was first extended,
  so an empty table never had a file on a standby ("could not open file …"). `Pool.LogRelationCreate`, called from
  `createdRelationStorage` (goopg's `RelationCreateStorage`), now logs it when the relation is created.
  - Unlogged and temporary relations are skipped, as is a relation already extended (an index build writes its
    metapage first).
  - `PinNew` does not log the create again for that relation's first block.
- **1d, standby lock correctness.**
  - The `XLOG_STANDBY_LOCK` database is the session's (`MyDatabaseId`). `LOCK TABLE` built its lock RelFileNode with
    the catalog's default database, so the standby locked a different relation.
  - Commit and abort records of a transaction that logged an AccessExclusiveLock carry `XACT_XINFO_HAS_AE_LOCKS`
    (`xlog.XactAELocks`; `transam.Manager.MarkAccessExclusiveLocked` / `TakeAccessExclusiveLocked`). COMMIT /
    ROLLBACK PREPARED always carry it, as twophase.c does. Without it, PG's `xact_redo_commit` never releases the
    replayed lock and the standby blocks every later reader.

All seven sections now pass on the goopg-primary → PG 18.3 standby pairing. The goopg-standby pairings remain at 0/7
and need slice 2: conflict resolution on a goopg standby.

## Slice 2a (2026-12-10): conflict resolution on a goopg standby — database and lock

A goopg standby replays WAL in a goroutine of the server process, so PG's procsignal to a conflicting backend
becomes a call into the server's cancel registry.

- **Signal and FATAL.** `cancelEntry.conflictReason` is PG's `RecoveryConflictPendingReasons`.
  `backendCancelRegistry.signalRecoveryConflict` (`Server.SignalRecoveryConflict`) records the reason, then cancels
  the backend's connection context.
  - The serve loop's termination path (`writeTerminationFatal`) then follows `ProcessRecoveryConflictInterrupt` for a
    session waiting for client input. It sends and logs FATAL "terminating connection due to conflict with recovery"
    with `errdetail_recovery_conflict`'s DETAIL and the reconnect HINT.
  - The SQLSTATE is 57P04 for a dropped database, 40001 otherwise.
  - It counts the conflict (`catalog.ReportRecoveryConflict`, `pgstat_report_recovery_conflict`; a database conflict
    is not counted).
- **Counters.** `pg_stat_database_conflicts.confl_*` and `pg_stat_database.conflicts`
  (`pg_stat_get_db_conflict_all`) read the per-database counters. Replaying the database drop discards them.
- **Database conflict.** `xlog.DbaseRedoState.ResolveConflictWithDatabase` runs first in `XLOG_DBASE_DROP` replay.
  It is `Server.ResolveRecoveryConflictWithDatabase`: every backend connected to the database is signalled every
  10 ms until none remain, with no delay grace, as in `ResolveRecoveryConflictWithDatabase`.
- **Lock conflict.** `StreamReplayer.SetStandbyLockHooks` covers both directions:
  - before an `XLOG_STANDBY_LOCK` is applied, each lock goes to `executor.StandbyAcquireAccessExclusiveLock`;
  - after a commit or abort record, the transaction tree goes to `executor.StandbyReleaseLockTree`.
  - Each replayed xid holds its locks in `tableLockMgr` (the table standby sessions lock relations in) under its own
    identity, `1<<31 | xid`.
  - The wait runs until `GetStandbyLimitTime`: now + `max_standby_streaming_delay`, or forever for -1. Then every
    session holding a lock on the relation is cancelled with the lock reason, re-signalled every 10 ms until the lock
    is granted.
  - Promotion releases every replayed lock (`StandbyReleaseAllLocks`).
- **LOCK TABLE's tag.** `LOCK TABLE` tagged its relation lock with the catalog's default database (5), not the
  session's. It never conflicted with a replayed lock, nor with the implicit locks of the session's own scans, which
  are tagged by the RelFileNode database. It now uses `CurrentDatabaseOid`.
- **Movement.** Both goopg-standby pairings go from 0/7 to 2/7: lock conflict and database conflict pass. The
  goopg-primary → PG pairing stays at 7/7.
- **Not yet (ledger).**
  - A conflict that interrupts a running statement at top level should end in ERROR (canceling statement), not FATAL.
  - The limit time counts from the replay start, not the last WAL receipt time.
  - Archive replay should use `max_standby_archive_delay`.
  - `log_recovery_conflict_waits` messages are not written.
  - `RUNNING_XACTS` does not release the locks of transactions no longer running (`StandbyReleaseOldLocks`).
  - Prepared transactions' replayed locks are not handed over at promotion (`lock_twophase_recover`).
- **Next.** Snapshot conflict (prune horizon vs. standby snapshots), then buffer pin, tablespace and startup deadlock.

## Slice 2b (2026-12-10): snapshot conflict on a goopg standby; conflict counters survive restart

- **Snapshot conflict.** `xlog.SnapshotConflictOf` reads the `snapshotConflictHorizon` a heap redo routine passes
  to `ResolveRecoveryConflictWithSnapshot`, with the database of block 0's relation:
  - `XLOG_HEAP2_PRUNE_ON_ACCESS`, `PRUNE_VACUUM_SCAN` and `PRUNE_VACUUM_CLEANUP` with `XLHP_HAS_CONFLICT_HORIZON`;
  - `XLOG_HEAP2_VISIBLE`.
  - An invalid (0) horizon is no conflict.
- **Who conflicts.** `StreamReplayer.SetSnapshotConflictHook` calls `Server.ResolveRecoveryConflictWithSnapshot`
  before the record is applied.
  - It is `GetConflictingVirtualXIDs`: the proc slots whose snapshot xmin is set and at or before the horizon
    (`transam.Manager.ProcsWithXminAtOrBefore`), limited to backends of the record's database.
  - Cancel entries now carry the backend's proc slot and database (`cancelEntry.setBackend`).
- **Waiting and cancelling.** Replay waits for those backends until the standby limit time, then cancels them with
  the snapshot reason. It re-checks every 5 ms until none conflict (`ResolveRecoveryConflictWithVirtualXIDs`).
  - A read-committed goopg session's slot xmin is the lowest xmin of any snapshot it took in the transaction, and it
    holds that until the transaction ends. PG instead uses the oldest snapshot still registered. goopg's choice is
    conservative: it cancels the same 031 cursor session.
- **Counters across a restart.** The conflict counters are written into the statistics file's
  `PgStat_StatDBEntry.conflict_*` fields at offsets 80–127. They are restored at a clean start and discarded with
  the rest of the statistics. A database with counters gets a database entry. 031's startup-deadlock section restarts
  the standby, and `pg_stat_database.conflicts` now keeps the counts from before the restart.
- **Movement.** Both goopg-standby pairings go from 2/7 to 3/7; the snapshot conflict passes.
- **Observed on the goopg primary.** In one all-goopg run, the primary's `VACUUM FREEZE` wrote only a freeze record
  for the snapshot section's dead HOT versions, with no prune and no horizon; normally a `PRUNE_ON_ACCESS` record
  carries the horizon. Re-check if the snapshot section flakes.
- **Not yet (ledger).**
  - Index deletion records' horizons (btree, hash, gist, spgist) and the freeze half of a prune record.
  - `pg_stat_reset()` does not clear the database's conflict counters.
  - The logical-slot invalidation for catalog relations (`InvalidateObsoleteReplicationSlots` with
    `RS_INVAL_HORIZON`).

## Remaining sections (2026-12-10 recon): cursor execution state must outlive DECLARE

Buffer pin, tablespace and startup deadlock are still failing on the goopg-standby pairings. All three conflict
with state that a PG cursor keeps between FETCHes:

- In PG, `DECLARE` opens the portal and each `FETCH` pulls rows (`PortalRunFetch`). The 031 cursor's heap scan sits
  on block 0 with the buffer pinned.
  - That pin is what `heap_xlog_prune_freeze`'s cleanup lock waits for (buffer pin).
  - In the startup-deadlock section, the session holding the pin also waits for a lock that replay holds.
  - The `generate_series` function scan's tuplestore spills past `work_mem = 64kB` into a temp file under
    `temp_tablespaces`. That file makes `destroy_tablespace_directories` fail during `XLOG_TBLSPC_DROP` replay
    (tablespace).
- goopg's `materializeCursor` (`postmaster/dispatch.go`) runs the plan to completion at `DECLARE`, buffers every
  row and closes the plan. No pin and no temp file survive the statement. goopg's seq scan also unpins each page
  before it returns the page's tuples. Replay applies records without consulting buffer pins, and temp files ignore
  `temp_tablespaces`.

The rest is filed as ordered children of M0149-0031a:

- **0031b**: lazy cursor portals — keep the operator open, use a cursor-scoped executor context and spill registry,
  and fill `Rows` on demand.
- **0031c**: scan pins held while a page's tuples are returned, per-backend pin tracking, and a cleanup-lock wait
  (`ResolveRecoveryConflictWithBufferPin`) in replay.
- **0031d**: temp files in `temp_tablespaces` that live as long as the cursor, and the tablespace conflict in drop
  replay.
- **0031e**: the startup-deadlock signal from the cleanup-lock wait.

`pg_stat_database.conflicts = 5` follows once all five counted sections pass.

## M0149-0031b (2026-12-10): lazy cursor portals

- **Portal.** A cursor declared in a transaction block keeps its plan open as a `cursorPortal`
  (`postmaster/cursor_portal.go`), PG's Portal between `PortalStart` and `PortalDrop`. `DECLARE` opens the plan;
  `FETCH` pulls only the rows it reaches (`fillCursor`, PG's `PortalRunFetch`). Pulled rows stay in
  `cursorEntry.Rows`, which serves as the portal's tuplestore for backward `FETCH` and `WHERE CURRENT OF`.
- **Executor context.** The portal runs under `executor.NewPortalContext`, a copy of the `DECLARE` statement's
  context. Later statements in the transaction refresh their snapshot and command counter without changing the
  cursor's.
  - It owns its spill-file registry, sublink plan handles and memory context.
  - It owns a cursor-lifetime cancel context, so operators that keep the context they were opened with are not
    cancelled when the `DECLARE` message ends.
  - Each pull runs under the `FETCH` statement's context, and notices raised during the pull go to that `FETCH`.
- **Planning.** A cursor's plan is not parallel: `PerformCursorOpen` does not pass `CURSOR_OPT_PARALLEL_OK`.
- **Lifetime.** `CLOSE` and `DISCARD ALL` drop the portal. At transaction end the portal is drained and dropped, so
  goopg's existing behaviour — a cursor survives `COMMIT` with the rows it would have returned — is unchanged.
  PG instead drops a non-holdable cursor and persists a `WITH HOLD` one (ledger).
- **Eager path.** Cursors outside a transaction block still materialise at `DECLARE`.
- **Verification.**
  - `TestCursorPortalPullsOnFetch`: an error at the fifth row surfaces at the `FETCH` that reaches it, and the
    `DECLARE` snapshot holds across an `UPDATE`.
  - Isolation ports: 202 pass, 0 fail.
  - The 13 cursor-using regress cases are unchanged against the HEAD baseline.
- **Next for 031.** 0031c: the seq scan must keep its page pinned while that page's tuples are returned (now
  observable through a suspended portal), and replay must wait for the cleanup lock.

## M0149-0031c (2026-12-10): buffer pin conflict on a goopg standby

- **The pin.** The seq scan already holds its current page pinned while returning that page's rows. With lazy
  portals (0031b) a suspended cursor keeps that pin between FETCHes, as PG's heap scan keeps `rs_cbuf`.
- **Finding the holder.** goopg's buffer pool counts pins but has no owners, so a standby's seq scans register the
  page they pin by proc slot (`executor/standby_pins.go`). PG finds holders differently: each backend checks its
  private refcount (`HoldingBufferPinThatDelaysRecovery`). Only standbys track, so a primary pays nothing.
- **The wait.** `xlog.CleanupLockOf` returns block 0 of a heap prune record carrying `XLHP_CLEANUP_LOCK`. That is
  the page `heap_xlog_prune_freeze` reads with a cleanup lock, after it has resolved the snapshot conflict.
  - Before such a record is applied, `Server.ResolveRecoveryConflictWithBufferPin` waits for the pin holders until
    the standby limit time.
  - It then cancels them with the buffer-pin reason and re-checks every 5 ms (`ResolveRecoveryConflictWithBufferPin`
    / `SendRecoveryConflictWithBufferPin`).
- **Movement.** PG 18.3 primary → goopg standby goes from 3/7 to 4/7; buffer pin passes.
- **The all-goopg pairing still fails buffer pin, because of the primary.** When a page needs a full-page image
  (first change after a checkpoint), `storage.Pool.MarkDirtyChangeRecord` writes a bare `XLOG_FPI` instead of the
  change record. 031's `VACUUM FREEZE` right after the base backup's checkpoint therefore reaches the standby as FPI +
  VISIBLE only. PG attaches the image to the prune record itself, so the record still means "cleanup lock" and
  "horizon".
  - The same substitution explains the intermittent all-goopg snapshot section.
  - Filed as M0149-0031f.
- **Not yet (ledger).**
  - Pins held by index, bitmap and TID scans are not registered.
  - Index access-method cleanup locks (btree vacuum, hash) do not wait.
  - The startup-deadlock signal after `deadlock_timeout` is 0031e.
  - An active statement is not cancelled with ERROR instead of FATAL.

## M0149-0031d (2026-12-11): tablespace conflict

- **The temp file.** A FROM-clause `generate_series` now fills a `work_mem`-bounded tuplestore (`materialBuffer`)
  before returning its first row, as `FunctionScan` does through `ExecMakeTableFunctionResult`. Past `work_mem` the
  store spills to one temp file, which lives until the scan closes. Through a lazy portal (0031b), that is until the
  cursor closes.
- **Where it goes.** `Context.tempTablespaceOid` follows `PrepareTempTablespaces` / `GetNextTempTableSpace`.
  - It takes the `temp_tablespaces` entries that name an existing tablespace and picks one at random; an empty entry
    means the default tablespace, and `pg_global` is never used.
  - `file.EnsureTablespaceDir` is `TempTablespacePath`: `base/pgsql_tmp` or
    `pg_tblspc/<oid>/<version dir>/pgsql_tmp`.
- **Teardown.** A terminated backend's portals are dropped before its transaction is rolled back, so their temp
  files are unlinked rather than drained (`AtAbort_Portals` at proc exit).
- **Replay.** `XLOG_TBLSPC_DROP` replay uses `storage.DestroyTablespaceDirectoriesRedo`, which is
  `destroy_tablespace_directories(redo)`: it removes only empty directories and fails while temp files remain.
  - On failure, replay calls `Server.ResolveRecoveryConflictWithTablespace`. It finds every backend running a
    transaction (`GetConflictingVirtualXIDs(InvalidTransactionId, InvalidOid)` → `transam.ProcsInTransaction`),
    waits until the standby limit time, cancels them with the tablespace reason, and retries.
  - If something still remains, PG only LOGs. goopg LOGs and then removes the rest, as it always has.
- **Movement.** PG primary → goopg standby goes from 4/7 to 5/7; all-goopg from 3/7 to 4/7.
- **Regress check.** The 65 regress cases marked pass, run sequentially, match the HEAD baseline case for case
  (30/65 on both).

## Related fix (2026-12-11, nightly AI-20261211-003156-001): will-init records are never replaced by an FPI

- **Same root as 0031f, applied to sequences.** `storage.Pool.MarkDirtyChangeRecord` writes a bare `XLOG_FPI`
  *instead of* the change record when the page needs a full-page image (the first change after a checkpoint).
- **The failure.** A checkpoint between `CREATE SEQUENCE` and `nextval` turned `nextval`'s `XLOG_SEQ_LOG` into an
  FPI. The standby's sequence refresh hook fires only on `XLOG_SEQ_LOG`, so the standby kept the creation-time state.
  This was recovery 001's intermittent all-goopg failure.
- **Why PG never images it.** `XLOG_SEQ_LOG`'s block is `REGBUF_WILL_INIT`, which implies `REGBUF_NO_IMAGE`: redo
  rebuilds the page from the record alone.
- **The fix.** `MarkDirtyWillInitRecord` always writes the record and makes it the page's image watermark; sequences
  use it.
- **Still open.** Non-will-init records (prune/freeze) still need PG's attached image: 0031f.

## M0149-0031e (2026-12-11): startup deadlock

- **What PG does.** While `LockBufferForCleanup` waits during replay, `ResolveRecoveryConflictWithBufferPin` arms
  `STANDBY_DEADLOCK_TIMEOUT` after `deadlock_timeout`. When it fires it sends
  `PROCSIG_RECOVERY_CONFLICT_STARTUP_DEADLOCK`. A backend that holds the delaying pin and is itself waiting for a lock
  (`GetAwaitedLock`) may be waiting for a lock that replay holds, so it is cancelled: "User transaction caused buffer
  deadlock with recovery."
- **goopg.** `Server.ResolveRecoveryConflictWithBufferPin` now takes `deadlock_timeout`. Past it, the pin holders
  whose activity shows a `Lock` wait get the startup-deadlock reason. The standby limit still cancels every holder
  with the buffer-pin reason.
- **031's case.** The standby is restarted with `max_standby_streaming_delay = 180s`, so only this path resolves
  it. The session's cursor holds table1's page and its `SELECT` waits for table2's lock, held by a replayed prepared
  transaction.
- **Movement.** PG 18.3 primary → goopg standby passes 7/7. All-goopg stays 4/7 until the goopg primary writes the
  prune/freeze record with its image attached (0031f).

## M0149-0031f (2026-12-11): change records carry their full-page image; 031 promoted

- **The defect.** When a page needed a full-page image (its first change since the checkpoint's redo pointer),
  `storage.Pool.MarkDirtyChangeRecord` wrote a bare `XLOG_FPI` *instead of* the change record. PG's
  `XLogRecordAssemble` attaches the image to the change record's block reference. The record keeps its rmgr, info
  and main data — the `snapshotConflictHorizon` and `XLHP_CLEANUP_LOCK` a standby's conflict handling reads — and
  redo restores the image (`BKPIMAGE_APPLY`) instead of re-running the change.
- **The new path.** `Pool.MarkDirtyChangeRecordImage` hands the emitter a copy of the page when a full-page write is
  due, and nil otherwise. The emitter attaches the copy to block 0 (`xlog.withFullPageImage`), dropping the block's
  data as for a `REGBUF_STANDARD` buffer.
  - It is used by heap prune (on access, index-only prune, VACUUM), freeze and VACUUM's cleanup records. Their Pool
    hooks and encoders take the image.
  - goopg's replay already restored an attached image.
- **Movement.** After a checkpoint, `VACUUM FREEZE` writes `PRUNE_VACUUM_CLEANUP … blk 0 FPW`. 031 all-goopg goes
  from 4/7 to 7/7.
- **031 is now a required port.** `TestPort_Recovery031RecoveryConflict` is ungated and passes all 7 sections in
  all three pairings (21/21). Its inventory row is `port`, `pass_required yes`.
- **Still on the old path (ledger).** The other `MarkDirtyChangeRecord` callers — btree insert/split/vacuum and the
  row-lock record — still substitute an FPI for their record.
- **Regression fixed in the same change (recovery 009).** A goopg standby re-replayed lock records of a transaction
  whose commit it had already replayed, and took locks nothing would ever release; recovery 009's standby `SELECT`
  then blocked forever. `StandbyAcquireAccessExclusiveLock`'s "Already processed?" test
  (`TransactionIdDidCommit || TransactionIdDidAbort`) is now applied through `transam.Manager.TransactionFinished`.
