# 0149-0009 — Port recovery/t/008\_fsm\_truncation.pl (and M0149-0016h: PG-layout FSM forks)

Status: done (2026-12-10). The port passes 1/1 in all three pairings: all-goopg, PG 18.3 primary → goopg standby, and
goopg primary → PG 18.3 standby.

## The test

The test builds the following sequence on a primary with `wal_log_hints = on`:

1. A VACUUM that updates the FSM.
2. With a prepared transaction holding a lock, so the heap cannot be truncated: a checkpoint, and more VACUUMs.
3. A restartpoint on the standby.
4. `ROLLBACK PREPARED`, after which VACUUM truncates the heap, and with it the FSM and VM forks.

The standby replays everything, is promoted, takes a checkpoint and restarts, which drops its in-memory FSM. An
INSERT guided by the replayed FSM must then succeed.

## What failed

`TestPort_Recovery008FsmTruncation` (`internal/testport/recovery_008_fsm_truncation_test.go`) passed all-goopg and
goopg → PG at once. In PG → goopg, the promoted goopg standby could not restart:

    fsm load: ... base/5/16384_fsm: 2 pages is not a well-formed FSM tree

On that standby the FSM fork was written by replaying the PG primary's FSM pages. With `wal_log_hints = on`, an FSM
change is WAL-logged as `XLOG_FPI_FOR_HINT`, and the truncation is replayed too. The file therefore had PG's layout.
goopg's loader assumed goopg's own leaves-first layout (leaf pages, then each upper level, root last), sized as an
exact tree. This was the open task M0149-0016h, filed as "not a 009 requirement"; 008 is the TAP test that requires
it.

## The fix: the FSM fork in PG's layout (freespace.c)

- **Writer.** `buildFSMTree` (`internal/storage/fsm_fork.go`) places each page at
  `fsm_logical_to_physical(level, logpageno)`. That puts the root at block 0, then depth-first, each upper page
  before the pages below it, across `FSM_TREE_DEPTH` = 3 levels. The fork ends at the last leaf page, as
  `fsm_extend` leaves it. Upper pages hold the maxima of the pages below them.
- **Reader.** `ReadFSMFork` reads every leaf page that exists at its physical block, and treats a missing page as
  empty (`fsm_readbuf` without extend). A truncated fork, or one rebuilt from hint FPIs, can end anywhere. It is never
  an error.
- **Check against PG.** For a real PG 18.3 fork (`internal/storage/testdata/pg18_fsm_fork.bin`: a 26-page heap
  after DELETE + VACUUM), goopg reads the leaf values. Writing them back reproduces PG's three pages node for node:
  `fp_nodes` match, while `pd_lsn`, the checksum and `fp_next_slot` are runtime state.

## Residuals (deferral ledger 2026-12-10, M0149-0009)

- **Old-layout forks.** An existing goopg cluster's FSM forks in the old layout are read as PG's once, until the next
  save rewrites them.
  - A single-leaf old fork (one page) reads as empty.
  - A larger one can yield misplaced free-space hints.
  - The insert path already discards an FSM candidate past the relation's end (M0149-0016g), and PG treats the FSM as
    advisory.
- **Tablespaces.** `FSMLoadForks` scans only `base/` and `global/`, so forks under `pg_tblspc` are not loaded.

## Tests

- `storage` `TestFSMForkUsesPGLayout`: reads PG's fixture, rewrites it byte-for-byte, reads a fork cut short, and
  round-trips a two-leaf fork.
- `TestPort_Recovery008FsmTruncation`, three pairings.
- Recovery ports 015, 016, 018 and 036 still pass.
