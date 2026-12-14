# M0149\-0068 — Port subscription/t/021\_twophase.pl: two\-phase logical replication

Status: 0068a \(publisher\) and 0068b \(subscriber\) done 2026\-11\-29. Test: `TestPort_Subscription021TwoPhase`.

- all\-goopg and goopg publisher → PG 18.3 subscriber pass in full.
- PG 18.3 publisher → goopg subscriber is skipped unless `GOOPG_TAP_021` is set. It runs up to the crash sections, then
  needs replication\-origin progress \(M0149\-0056d\).

## 0068a — the goopg publisher decodes prepared transactions

PG references: logical.c \(CreateDecodingContext: `twophase &= slot two_phase || option given`, enabling sets
two\_phase\_at = start point\), pgoutput.c \(`two_phase` option, `*_prepare*` callbacks\), proto.c
\(`logicalrep_write_begin_prepare` / `_prepare` / `_commit_prepared` / `_rollback_prepared`\), decode.c
\(DecodePrepare\), reorderbuffer.c \(ReorderBufferPrepare / ReorderBufferFinishPrepared\).

- **Slot.** `Slot.TwoPhase` / `TwoPhaseAt` are stored at PG's ReplicationSlotPersistentData offsets and shown in
  `pg_replication_slots.two_phase` / `two_phase_at` \(new column\).
  - `CREATE_REPLICATION_SLOT … (TWO_PHASE)` sets them.
  - `ALTER_REPLICATION_SLOT name (TWO_PHASE b)` \(new; a PG subscriber sends it for ALTER SUBSCRIPTION SET
    two\_phase\) changes them.
  - `Slots.SetTwoPhase` writes the state file.
- **Session.** The walsender turns two\-phase decoding on when the slot has `two_phase` *or* START\_REPLICATION
  passes `two_phase 'on'` \(proto ≥ 3\). A PG subscriber sends the option only on the start that moves it from pending
  to enabled, and relies on the slot afterwards.
- **Decoder** \(`xlog/twophase_decode.go`\). The classifier now decodes `XLOG_XACT_PREPARE` \(gid, subxacts and
  prepare time from the two\-phase state\), and COMMIT / ABORT PREPARED with their `xact_time`.
  - PREPARE at or after two\_phase\_at: begin\_prepare, the changes, prepare. The changes are then dropped, but the
    reorder\-buffer entry stays so restart\_lsn cannot pass the transaction.
  - PREPARE before two\_phase\_at: skipped, and its COMMIT PREPARED replays it before commit\_prepared.
  - PREPARE at or below the resume point \(already sent\): not resent; commit\_prepared still goes out.
  - Finish of an unknown transaction: nothing.
  - Without two\-phase decoding, behaviour is as before: the transaction decodes at COMMIT PREPARED.
- **pgoutput** \(`pgoutput_twophase.go`\): the four messages, byte\-for\-byte PG's.

### Defects found on 021's path and fixed

- `CREATE_REPLICATION_SLOT … LOGICAL` stored no plugin. The state file derives the kind from the plugin, so after a
  publisher restart the slot came back as physical \("replication slot kind mismatch"\). It now uses
  `Slots.CreateLogical` with the connection's database.
- After a restart, a key inserted by a rolled\-back \(or crashed\) transaction blocked every later insert of it. The
  unique check consulted only the in\-memory aborted list, which a restart empties. Its aborted arm now uses
  `Manager.ClassifyXID`, which also reads clog, as `_bt_check_unique`'s dirty snapshot does.
- `ROLLBACK PREPARED ''` ran as a plain ROLLBACK, because the same\-backend shortcut matched `PreparedGid() == ""`
  on a connection with no prepared transaction. `connTxState` now has an explicit `isPrepared` flag.

Tests: TestDecoderTwoPhase, TestPgOutputTwoPhaseMessages, TestSlotStateKeepsTwoPhase.

## 0068b — the goopg subscriber applies prepared transactions

PG references: subscriptioncmds.c \(CreateSubscription / AlterSubscription two\_phase, CheckAlterSubOption\),
worker.c \(run\_apply\_worker, apply\_handle\_begin\_prepare / prepare / commit\_prepared / rollback\_prepared,
TwoPhaseTransactionGid\), tablesync.c \(process\_syncing\_tables\_for\_apply restarting the worker for two\_phase\).

- **Catalog.** `Subscription.TwoPhaseState` \(d / p / e\) is pg\_subscription.subtwophasestate. It is in the heap row,
  the restart reload and both virtual builders.
  - CREATE `two_phase = on` → `p`. With `copy_data = false` and tables, the slot gets two\_phase at once \(create,
    then `ALTER_REPLICATION_SLOT … (TWO_PHASE true)`\) and the state is `e`.
  - ALTER SET `two_phase` / `failover` follows CheckAlterSubOption: the subscription must be disabled and have a
    slot; `slot_name` cannot be altered with it; two\_phase cannot be disabled while prepared transactions
    `pg_gid_<subid>_*` exist. The state becomes `p` / `d`. Disabling two\_phase or setting failover sends
    `ALTER_REPLICATION_SLOT` to the publisher \(new executor hook `AlterSubscriptionSlot`\).
- **Launcher.** When the state is `p` and every table is ready, the worker starts with the receiver's
  `two_phase 'on'` \(proto ≥ 3\) and sets the state to `e`. `PersistSubscription` writes the row in its own
  transaction. A worker started while tables were still syncing is restarted once they are ready \(reconcile logs
  PG's "will restart so that two\_phase can be enabled"\).
- **Apply** \(`applyworker_twophase.go`\).
  - `b` begins the transaction.
  - `P` prepares it under `pg_gid_<subid>_<xid>` through `ApplyPreparedHooks`. Before that, max\_prepared\_transactions =
    0 → "prepared transactions are disabled", and the changes roll back.
  - `K` / `r` finish it by gid; an unknown gid is skipped \(LookupGXact\).
  - The postmaster implements the hooks: `writePrepareRecord` \(shared with PREPARE TRANSACTION\), then
    `DetachToDedicatedSlot`. The transaction is parked like one a restart restored, so COMMIT / ROLLBACK PREPARED —
    from the apply worker or from SQL, also after a restart — finish it.
- **Decoder.** `DecodeMessage` reads `b` / `P` / `K` / `r`.
- **pg\_replication\_origin** is now a virtual table: one origin `pg_<subid>` per subscription, roident as the apply
  worker assigns it.

Tests: TestApplyWorkerTwoPhase.

## M0149\-0069: two\-phase with streaming \(022\_twophase\_cascade\)

022 runs two\-phase through a cascade A → B → C. Its second half sets `streaming = on` with
`logical_decoding_work_mem = 64kB`, so a large prepared transaction is streamed before its PREPARE.

- **Publisher** \(`twophase_decode.go` `sendPrepared`\). A prepared transaction that was already streamed
  \(ReorderBufferPrepare of an `rbtxn_is_streamed` transaction\) does not get `b` / changes / `P`. The changes queued
  since its last segment go out as one more segment, and then `stream_prepare` `p`. `PgOutput.StreamPrepare` writes
  it with the same layout as `P` \(logicalrep\_write\_prepare\_common\). The plugin opts in through
  `StreamPreparePlugin`. A transaction that was never streamed still gets `b` / `P`. COMMIT / ROLLBACK PREPARED are
  unchanged.
- **Subscriber** \(`applyStreamPrepare`\). The `p` handler is apply\_handle\_stream\_prepare. On the leader, the
  spool replays as one transaction and then goes through the same `applyPrepare` as `P`. Under
  `streaming = parallel`, the parallel apply worker prepares the transaction it applied. The worker now inherits the
  leader's `ApplyPreparedHooks` and its two\_phase flag. The applied position is the prepare's end\_lsn.
- **ORIGIN `O`** \(apply\_handle\_origin\). A PG node in the middle of the cascade sends it before forwarded
  changes. The decoder reads it; the apply worker accepts it and applies nothing.

Tests: TestDecoderStreamPrepare, TestPgOutputTwoPhaseMessages \(stream\_prepare row\), TestApplyWorkerStreamPrepare
\(serial and parallel\). TAP: TestPort\_Subscription022TwoPhaseCascade passes on all three cascades.

Ledgered: the goopg publisher never sends `O`; `O` outside a transaction is not an error; a streamed prepare before
two\_phase\_at is untested.

### 022 is not stable yet \(reopened 2026\-11\-30\)

022 was closed on single passing runs. Three consecutive runs at 1d9fec30b failed once, on pg18\-B\-goopg\-A\-C: C
copied tab\_full, then applied the same transaction from the stream and looped on insert\_exists. The recorded sync
LSN was lower than the copy's snapshot. goopg reads `pg_current_wal_lsn()` in a REPEATABLE READ transaction; PG copies
in its slot's snapshot \(CRS\_USE\_SNAPSHOT\). Why the LSN was low is still a hypothesis. See M0149\-0069a, including
why using the insert LSN instead would risk data loss.

## M0149\-0070: two\-phase with streaming = parallel \(023\_twophase\_stream\)

023 runs 2PC with a publisher that streams every change \(debug\_logical\_replication\_streaming = immediate\), first
with `streaming = on` and then with `streaming = parallel`. The 0069 stream\_prepare work covers both modes. One gap was
left: the error path for a parallel apply worker whose prepare fails \(max\_prepared\_transactions = 0\).

- **Parallel worker error** \(`applyworker_parallel.go`\). PG's worker `ereport(ERROR)`s and logs the error itself. The
  leader then reads the worker's ErrorResponse \(ProcessParallelApplyMessage\) and raises 55000
  "logical replication parallel apply worker exited due to error". Its CONTEXT is the worker's context plus
  "logical replication parallel apply worker". goopg's `finishParallel` now wraps the worker's error the same way
  \(`paExitedError`\). The worker logs the errors it raises outside `ApplyMessage` \(the commit / prepare arms,
  `logOwnError`\); `ApplyMessage` already logs the per\-change errors. When the leader is the deadlock victim, it is
  detected before anything is forwarded, so that path still returns 40P01 itself.
- The apply worker restarts and receives the transaction again. Once max\_prepared\_transactions is fixed, the
  prepare succeeds.

Tests: TestApplyWorkerParallelPrepareFailure, TestApplyWorkerStreamPrepare \(now on `streamPrepareFixture`\). TAP:
TestPort\_Subscription023TwoPhaseStream — all\-goopg and goopg publisher → PG 18.3 subscriber pass.

The PG 18.3 publisher → goopg subscriber pairing stops at the crash\-restart section; it is gated by GOOPG\_TAP\_023.
After the crash, the PG publisher resends the already\-prepared streamed transaction from its lazily saved slot
position. PG's own subscriber would start past it, at its replication origin's remote\_lsn. The goopg subscriber
re\-applies the transaction, its inserts wait on the recovered prepared transaction's keys, and the walsender times
out. This is M0149\-0056d, the same blocker as 021's PG\-publisher pairing.

## Open

- **M0149\-0056d** \(S2, owner placement\): goopg has no replication\-origin progress. After a crash, a PG publisher
  resends what the goopg subscriber already applied. This blocks 021's PG\-publisher pairing.
- Ledger 2026\-11\-29:
  - stream\_prepare: sent since M0149\-0069;
  - prepared transactions are not origin\-filtered;
  - FAILOVER is parsed but not stored;
  - subscriber: ALTER SET two\_phase does not check for a still\-running worker; a re\-sent prepare whose gid
    exists is discarded; subfailover is not stored; pg\_replication\_origin has no pg\_replication\_origin\_status
    \(remote\_lsn\).

## M0149\-0069a: the sync LSN must match the copy's snapshot

022's pg18\-B\-goopg\-A\-C pairing sometimes loops on `insert_exists`. Node C
copies a table, then the apply worker replays a transaction that the copy
already holds.

### Cause, proven on PG 18.3

goopg's table sync opens `BEGIN READ ONLY ISOLATION LEVEL REPEATABLE READ` and
records `pg_current_wal_lsn()` as the sync LSN. That function returns the WAL
*write* pointer (`GetXLogWriteRecPtr`).

`tmp/synclsn-probe.sh` commits a row with `synchronous_commit = off`, then opens
a new REPEATABLE READ transaction. That transaction sees the row while
`pg_current_wal_lsn()` is still before the commit record: 20 of 20 tries. Node B's
apply workers commit in exactly this way, so the recorded LSN can be too low.

### No single LSN read is exact

- **The write pointer** gives duplicates: a visible commit can lie after it.
- **The insert pointer** (`pg_current_wal_insert_lsn()`) gives a loss window. A
  commit whose record is already in WAL but whose xid has not yet left the
  proc array is invisible to the snapshot, yet lies before the LSN.

PG avoids both. `LogicalRepSyncTableStart` (tablesync.c) creates the sync
slot with `CREATE_REPLICATION_SLOT ... LOGICAL pgoutput (SNAPSHOT 'use')` inside
the REPEATABLE READ transaction. The walsender then installs
`SnapBuildInitialSnapshot` (walsender.c `CreateReplicationSlot`), so the
transaction sees exactly the commits before the slot's consistent point. That
consistent point becomes the sync LSN.

### Plan

**0069a1, publisher.** The goopg walsender currently ignores `SNAPSHOT`. It must
honour `SNAPSHOT 'use'`.
- Check PG's preconditions, each with PG's error text:
  - inside a transaction block
  - REPEATABLE READ
  - read\-only
  - before any query
  - not in a subtransaction
- Capture the snapshot and the consistent point together under a *commit
  fence*. `transam.Manager` counts commits that have started (before the
  commit WAL insert) and commits that have finished (after the xid leaves the
  proc array).
- With no commit in flight, take the snapshot, then read the WAL insert
  position P. Retry if a commit started in between.
- Every visible commit then lies before P, and every commit that starts later
  lies after P.
- P must be covered by `WrittenLSN`, because goopg's WAL insertion is striped.
- The snapshot becomes the transaction's first snapshot.
- `HandleCommand` needs a hook from `server.go` to reach the session's
  transaction.

**0069a2, subscriber.** `RunTableSync` creates
`pg_<suboid>_sync_<relid>_<sysid>` with `SNAPSHOT 'use'` in place of the
`pg_current_wal_lsn()` read. It records the slot's consistent point as the sync
LSN and drops the slot when the sync ends (PG: `ReplicationSlotDropAtPubNode`).

### Order

0069a1 must land first. Without it, a goopg publisher would take the copy's
snapshot at COPY time, after the consistent point, and the copy would hold
commits the stream also sends.

### 0069a1, done 2026\-12\-03

The goopg walsender now honours `SNAPSHOT 'use'` and checks `SNAPSHOT
'export'`. It also covers a PG 18.3 subscriber's table sync against a goopg
publisher, which always sends `SNAPSHOT 'use'`.

- **Preconditions** (`replication/txn_session.go`, `snapshotActionError`).
  They use walsender.c's order and texts, SQLSTATE XX000 (a bare `ereport`).
  They run once the slot name is known to be free, so a duplicate name is
  reported first, as PG's ephemeral `ReplicationSlotCreate` does.
  - `'use'`: inside a transaction block, REPEATABLE READ, read\-only, before
    any query, not in a subtransaction.
  - `'export'` (the default): not inside a transaction block.
- **Session hook.** `server.go` attaches the connection's transaction to the
  command's context (`replication.WithTxnSession`, adapter
  `postmaster/repl_txn_session.go`). An ERROR from any replication command
  now aborts an open transaction block, as in PG.
- **Commit fence** (`transam.Manager.PinSnapshotAtCommitFence`).
  - Two counters bracket every end of a transaction that has an XID: started
    before the xact\-marker hook writes the commit or abort record, finished
    after the proc\-array slot is cleared.
  - The pin waits until they are equal, captures the snapshot, reads
    `WAL.WrittenLSN()`, and keeps the result only if no end started
    meanwhile.
  - `WrittenLSN` is a max\-store made by each append before it returns, so a
    commit whose hook has returned is covered. A commit that starts later
    reserves its record after it.
  - The snapshot becomes the transaction's first snapshot, and the position
    is the slot's start and consistent point.
- **No starvation, no deadlock.** A plain retry loop starved under a steady
  stream of commits, as the unit test showed.
  - While a pin waits, `fencePending` makes a transaction about to end pause,
    for at most 100 ms.
  - A pin that cannot drain in 100 ms steps aside and retries. An exclusive
    lock was rejected because a synchronous commit waiting on a local apply
    worker's commit would deadlock against it.
  - Like PG's initial snapshot build, the pin waits for the commits in flight.
- **Found on the way.**
  - The `SELECT 1` string fast path skipped the transaction snapshot, so
    `BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT 1` did not freeze it.
    Fixed.
  - The duplicate\-slot error now names the slot, on both the SQL and the
    wire path.
- **Still different from PG.** goopg's `SAVEPOINT` takes the REPEATABLE READ
  snapshot and PG's does not. A later commit is then invisible in goopg, and
  `SNAPSHOT 'use'` after a `SAVEPOINT` reports "before any query" instead of
  "in a subtransaction". This is filed as M0149\-0130 (tmp/spsnap\-probe.sh).
- **Tests.**
  - Unit tests: `TestPinSnapshotAtCommitFence` (4 concurrent committers; the
    pinned snapshot sees a commit exactly when its record ends at or before
    the fence) and `TestSnapshotActionError`.
  - tmp/snapuse\-probe.sh: 13 of 14 steps identical to PG 18.3; the
    exception is the SAVEPOINT case.
  - Port runs: 022 passes in all three pairings, and so do 001, 004, 013,
    024, 028 and 030.
- **Movement: none.** No TAP assertion moved, because 022 already passed
  when run alone. The 0069a lineage has now had two `none` results in a row,
  so it is parked for the owner (banner stop rule), with 0069a2 not started.

### 0069a2, done 2026-12-14

The goopg table sync now follows `LogicalRepSyncTableStart` (tablesync.c):

1. Set the table's state to `d`. If it was `d` already, an earlier attempt failed, so its slot is dropped first (missing is fine).
2. `BEGIN READ ONLY ISOLATION LEVEL REPEATABLE READ`, then
   `CREATE_REPLICATION_SLOT "pg_<suboid>_sync_<relid>_<sysid>" LOGICAL pgoutput (SNAPSHOT 'use')`. The slot's consistent point is the sync LSN.
3. `COPY`, `COMMIT`, commit the rows locally, set the state to `s` with the sync LSN, drop the slot.

`DROP SUBSCRIPTION` and `ALTER SUBSCRIPTION ... REFRESH PUBLICATION` drop the slots of tables that are not synchronized yet, also with
`slot_name = NONE`. The connection's application_name is the slot name.

**An exact sync LSN was not enough: rows were lost (S2, reproduced).** The apply worker could run during a copy. It skips the changes of a
table in state `d`, but confirms their LSN, so the publisher never sends the changes between the sync LSN and that position again. With a steady
stream of inserts a PG publisher had 1,511,797 rows and the goopg subscriber 1,506,102 in one table and 1,508,802 in the other, and it stayed so.

PG closes that gap with a catch-up phase: the table sync worker streams from its own slot up to the apply worker's position, which waits for it
(`SUBREL_STATE_CATCHUP`). goopg runs no apply worker while tables are copied (`ApplyLauncher.HoldWorker`, for the statement's copies and for
retries). The subscription's slot then stands before every sync LSN taken under the hold, and the worker started afterwards applies each change at or
after the table's sync LSN. The result is the same; the difference is that other tables wait while one is copied, and a table whose copy
always fails interrupts them every `wal_retrieve_retry_interval`.

Tests: `TestRunTableSyncUsesSyncSlotSnapshot`, `TestRunTableSyncSlotFailureLeavesStateD`, `TestApplyLauncherHoldWorker`,
`TestPort_TableSyncWithConcurrentWrites` (PG 18.3 and goopg publishers, asynchronous commits; the code before this change loses 1 to 4 percent of
the rows). 022 passed 3 of 3 runs in a row in all pairings and is now a required test.
