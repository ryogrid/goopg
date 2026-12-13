# 0149-0056d — Durable replication-origin progress and the apply start position

Status: done (2026-12-10). The PG-publisher → goopg-subscriber pairings of
`subscription/t/021_twophase.pl` and `023_twophase_stream.pl` pass, as does the
`origin-advance` section of `100_bugs.pl` in every pairing. All three gates
were removed, and all 36 `TestPort_Subscription*` ports pass.

## The defect

After an apply error or a crash, a goopg apply worker started streaming from
position 0/0. `DefaultLaunchApplyWorker` looked up a slot of the subscription's
name on the subscriber, and that slot normally exists only on the publisher.
The publisher then resent from its saved slot position, and PG saves that
position lazily, so the worker applied committed transactions a second time.

In 021 this appeared as an `insert_exists` loop on `tab_full` after both nodes
crashed. In 023 it appeared as inserts waiting on a recovered prepared
transaction's keys. Origin progress (M0149-0081b) was held only in memory, so
even a correct start position would have been lost at a restart.

## What PG does, and what goopg now does

| PG 18.3 | goopg |
|---|---|
| `run_apply_worker`: `origin_startpos = replorigin_session_get_progress(false)`, passed to `START_REPLICATION` | `DefaultLaunchApplyWorker` sets `startLSN` from `Manager.ReplOriginProgress(ReplOriginID(sub.OID))`. If the origin has no progress yet, it falls back to a slot of the same name on this node, which happens when a node subscribes to itself |
| `CheckPointReplicationOrigin`: `pg_logical/replorigin_checkpoint` holds the magic `0x1257DADE`, one 16-byte `ReplicationStateOnDisk {roident, pad, remote_lsn}` per origin, and a CRC-32C. Each origin's `local_lsn` is flushed with `XLogFlush` first. The file is a temporary file followed by `durable_rename` | `Manager.CheckPointReplicationOrigin` writes the same bytes. It runs in the checkpointer's `CheckPointGuts` hook, ahead of `CheckPointTwoPhase` (both checkpoints and restartpoints). The flush is `Writer.FlushUpTo`, retried on `ErrLSNNotWritten` |
| `StartupReplicationOrigin` runs before redo. It restores each `remote_lsn`, leaves `local_lsn` invalid, and checks the magic and the CRC | `Manager.StartupReplicationOrigin` runs in `initdb.Open` before `replayCLogFromWAL`, with PG's error texts |
| `xact_redo_commit` / `xact_redo_abort` / `PrepareRedoAdd`: `replorigin_advance(origin_id, origin_lsn, EndRecPtr, false, false)`, which takes a free slot when the origin has none | `replayXactOrigin` (in `initdb/xact_recovery.go`) handles commit, abort, commit-prepared, abort-prepared and prepare records. It calls `Manager.RedoAdvanceReplOrigin`, which creates the entry and never moves backwards |
| `ParseCommitRecord` / `ParseAbortRecord`: `xl_xact_twophase`, then the GID if `XACT_XINFO_HAS_GID`, then the unaligned `xl_xact_origin` | `ParseXactRecord` now skips the GID and reads `xl_xact_origin` into `HasOrigin`, `OriginLSN` and `OriginTimestamp` |
| `StartPrepare` writes `origin_lsn` / `origin_timestamp` into the header, and `EndPrepare` sets `XLOG_INCLUDE_ORIGIN` | `TwoPhaseState.OriginLSN` / `OriginTimestamp` occupy `xl_xact_prepare` bytes 56–71, and `EncodeXactPreparePGWithOrigin` names the origin. `writePrepareRecord` takes both from `TxnOriginOfXID` |
| `RecordTransactionCommitPrepared` / `AbortPrepared` write `XACT_XINFO_HAS_ORIGIN` + `xl_xact_origin` when the session has an origin | `EncodeXactCommitPreparedPGWithOriginAt` / `EncodeXactAbortPreparedPGWithOriginAt`. These records now carry the origin, as item (8) of M0149-0081b asked. Whether the goopg publisher's origin = none filter then drops them was not tested |

## Residuals (deferral ledger, 2026-12-10, M0149-0056d)

- `XLOG_REPLORIGIN_DROP` is not written. If an origin is dropped after the last
  checkpoint and the server then crashes, the origin comes back from the file
  with its old progress. No subscription uses it, but
  `pg_replication_origin_status` shows it until the next checkpoint rewrites
  the file.
- `XLOG_REPLORIGIN_SET` has no emitter: goopg has no
  `pg_replication_origin_advance()`. A physical standby's continuous replay
  does not advance origins; only startup redo does.
- The origin-id derivation (subscription OID modulo 65534, plus 1) can still
  collide (M0149-0081b item 6). No `max_active_replication_origins` limit is
  enforced.

## Tests

- `TestReplOriginCheckpointRoundTrip` (`internal/access/transam`) checks:
  - the file's byte layout;
  - that `local_lsn` is flushed before the write and no temporary file is left behind;
  - that a restart restores each `remote_lsn` with no `local_lsn`;
  - that redo advances an origin forward only and creates a missing one;
  - that a bad CRC and a bad magic are refused;
  - that an empty set is an 8-byte file.
- `TestXactRecordsCarryOriginForRedo` (`internal/access/transam/xlog`) checks that:
  - commit, commit-prepared, abort-prepared and prepare records carry the origin through encode and decode;
  - local records carry none;
  - the origin is read correctly after a GID.
- TAP: `TestPort_Subscription021TwoPhase`, `023TwoPhaseStream` and
  `100Bugs/origin-advance` pass, ungated, in all three pairings.
