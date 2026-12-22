# M0146-0205 — COPY inside a transaction block belongs to the block

Status: done (2026-12-14). This is a correctness fix (S2, wrong results), not plan-parity work. No planner change.

## The defect

A COPY sent as its own message ran in a transaction of its own, also inside `BEGIN`. So:

- `ROLLBACK` and `ROLLBACK TO` kept its rows;
- it did not see the block's uncommitted rows and tables, and an error in it did not abort the block;
- it ran in an aborted block and in a read-only one, and ignored the block's snapshot.

A COPY that shared its message with other statements (`BEGIN; COPY ...; COMMIT` in one string) was right: the statement dispatcher runs it
inline, in the current transaction.

## What goopg does now

`handleQueryOrCopy` sends every COPY inside a block to the dispatcher, which already handles the block's transaction, snapshot,
savepoints, aborted and read-only state. The standalone path keeps the autocommit COPY.

The inline path reads the client's data itself, so it now also does what the connection's main loop does when a read fails: on a fast or
immediate shutdown, or after `pg_terminate_backend`, the client is told why the connection ends. Such a COPY now shows as `active` in
pg_stat_activity and can be terminated. The standalone path shows neither.

## Found on the way and fixed, because a COPY in a block now depends on it

**A rolled-back TRUNCATE could lose a page of committed rows (S1, data loss; older than this change).** `BEGIN; TRUNCATE t; INSERT or COPY;
ROLLBACK` restores the old pages of `t` from a copy. About once in 200 to 400 tries one restored page was replaced by the
rolled-back one. Two causes:

- The bgwriter, the checkpointer and an evicting backend write a page under its content lock, without a pin. `InvalidateRel`
  discarded the buffer and returned while such a write was under way, so the old page landed on the rebuilt file. It now waits
  for the write, as `InvalidateBuffer` does (`WaitIO`, bufmgr.c). This protects every caller that drops or rebuilds a relation's file.
- A cursor of the aborted transaction pins a page of the relation, and the undo skipped pinned buffers. Cursors declared in the
  (sub)transaction are now closed before any other undo step (`AtAbort_Portals`, `AtSubAbort_Portals`, portalmem.c), and the undo
  waits for the transient pins that remain.

A page that cannot be read for the copy is now an error of the TRUNCATE. It was skipped, which would have shifted the pages after it.

**The inserted / updated / deleted counts of a block were not counted at COMMIT.** They waited for the next autocommit write, and those of a
rolled-back block were then counted as committed. Autovacuum works from these numbers. `endExplicitBlock` now adds them up.

## Not covered

- COPY never checks foreign keys, with or without a block, so a deferred one is not checked at COMMIT either (M0150-0037).
- COPY over the extended protocol is refused with an error (M0150-0038).
- `pg_cancel_backend` does not interrupt a COPY that waits for data (M0150-0038).

## Verification

- `TestPort_CopyInTransactionBlock` runs the same script on goopg and on PG 18.3: rollback, commit, savepoints, errors, a read-only block, a
  server file, a table made or truncated in the block, REPEATABLE READ, a second session, and a backend terminated while its COPY waits.
- `TestPort_RolledBackTruncateRestoresRows` (goopg and PG 18.3): ROLLBACK and ROLLBACK TO, with and without a cursor, and a rewritten table.
- `TestInvalidateRelWaitsForWriter` stops the bgwriter and the checkpointer in mid-write. `make race-gate` passes.
- A loop of TRUNCATE + COPY + ROLLBACK: 8,500 rounds without a loss; about 5 in 900 before.
- By hand: 13 groups of statements compared with PG 18.3; what still differs is listed above or is the text of COPY's error messages.
- `pgbench -i`, which loads inside a block, uses the same CPU time as before.
