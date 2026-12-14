# M0149-0111 — the physical walsender sends only flushed WAL

Status: done (2026-12-14). This is a durability fix (S2), not plan-parity work. No planner change.

## The defect, reproduced

The physical walsender sent WAL up to the write position, which includes WAL that exists only in memory. With `synchronous_commit = off`, a
standby applied 8 rows, the primary was killed, and after its restart the primary did not have them. The primary then wrote other
records at the same positions. A PG 18.3 standby went on with a different table content and later ended with `PANIC: failed to add tuple`.

## What goopg does now

| place | before | now (PG) |
|---|---|---|
| physical stream | write position | flush position (`XLogSendPhysical`, `GetFlushRecPtr`); a flush wakes the sender |
| `START_REPLICATION` past the flush position | waited | error `requested starting point X/X is ahead of the WAL flush position of this server X/X` (`StartReplication`) |
| `IDENTIFY_SYSTEM` xlogpos | write position | flush position |
| keepalive | write position | position sent so far (`WalSndKeepalive`) |
| `pg_logical_slot_get_changes` and its family, `pg_replication_slot_advance` on a logical slot | write position | flush position; in recovery the received WAL as before |
| logical failover slots (`synchronized_standby_slots`) | wait for the write position | wait for the flush position |
| synchronous commit | wait for the write position | wait for the flush position |

The last two follow from the first: a standby can no longer confirm WAL that is not flushed. The flush position read after a commit covers the commit
record, so nothing is released too early. Waiting for the write position would have lasted until the WAL writer's next round whenever
another session had written something.

`RecordIterator.SetFlushedReads` is the physical counterpart of `SetFlushedPageReads`: the same limit and wake-up, but it may take the WAL
from memory. An asynchronous commit reaches a standby once the WAL writer has flushed it, at most `wal_writer_delay` later.

## WAL that was never flushed on purpose

The limit showed two places that wrote WAL and left the flush to chance. Both follow PG now:

- **`nextval`, `setval` and `ALTER SEQUENCE` take a transaction ID** before they log (`nextval_internal`, sequence.c), so the commit flushes the WAL and
  waits for synchronous standbys. Before, a session that only called `nextval` flushed nothing, and after a crash the sequence handed out the same
  values again (reproduced: 5 values used, then 1).
- **Creating a logical slot flushes the WAL** up to its start, which `DecodingContextFindStartpoint` has read by then.

## pg_stat_io

The walsender's `reads` counted every chunk it sent. It now counts reads of segment files only, as PG's `WALRead` does. goopg keeps the last 16 MB of
WAL in a buffer for its walsenders (`goopg.wal_sender_memory_buffer`), so a standby that keeps up causes no reads. The port of
001\_stream\_rep.pl waits for such reads and turns that buffer off, because PG has none.

## Checks

- `TestPort_StandbyNeverAheadOfPrimaryCrash`: three crashes (SIGKILL) of a primary with asynchronous commits; goopg and PG 18.3 standbys, and PG with
  PG as the reference. The code before this change fails it with both standbys.
- `TestPort_NextvalSurvivesCrash`, on goopg and PG 18.3.
- `TestNextRawFlushedReads`, and the wire tests in `internal/replication`, which now flush what they append.
