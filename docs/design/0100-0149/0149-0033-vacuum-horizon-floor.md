# M0149-0033 — port recovery/t/048_vacuum_horizon_floor.pl

Upstream: `postgres/src/test/recovery/t/048_vacuum_horizon_floor.pl`. VACUUM must not remove tuples that a
reconnected standby's `hot_standby_feedback` xmin still needs: the horizon floor moves back while VACUUM runs.

## The test's mechanics

1. The primary holds a cursor whose seq scan is suspended on heap page 0 (index scans disabled).
2. `VACUUM (VERBOSE, FREEZE, PARALLEL 0)` must wait for that page's cleanup lock, showing
   `wait_event = BufferPin`, after it has computed OldestXmin.
3. The standby reconnects and pushes the horizon back through feedback.
4. The cursor moves to the relation's last page. VACUUM proceeds, runs an index-vacuum pass
   (`pg_stat_progress_vacuum.index_vacuum_count > 0`, forced by `maintenance_work_mem = 64`) and waits again.
5. After COMMIT, the dead tuples that are still visible to the standby must survive.

## Path-to-TAP

048 ← io\_combine\_limit (landed) ← 0033b, connecting to a post-backup database on a goopg standby (landed by
0032f) ← **0033c**, the cleanup-lock wait with `wait_event BufferPin` ← 0033d, live `index_vacuum_count` ← the
`GlobalVisState` / OldestXmin floor under `hot_standby_feedback`.

## M0149-0033c (2026-12-11)

- **The pin.** Lazy cursor portals (M0149-0031b) keep a suspended seq scan's current page pinned, as PG's heap scan
  keeps `rs_cbuf`.
- **The wait.** goopg's VACUUM already took an aggressive pass's cleanup lock with `Pool.LockForCleanup` (a retry
  loop until the caller's pin is the only one). It now reports the wait as PG's `LockBufferForCleanup` does
  (`pgstat_report_wait_start(WAIT_EVENT_BUFFER_PIN)`): `wait_event_type BufferPin` / `wait_event BufferPin` on the
  vacuuming backend, through the goroutine's activity slot (`lockForCleanupReportingWait`).
- **Missing GUCs.** `effective_io_concurrency` / `maintenance_io_concurrency` are registered (default 16, 0–1000,
  USERSET; declared for parity, unconsumed). 048 sets `maintenance_io_concurrency = 0` before its VACUUM, and
  goopg's error stopped the session.
- **Movement.** 048's goopg-primary pairings now pass the BufferPin wait and the standby reconnect, and stop at
  "an index vacuum pass happened" (0033d). PG 18.3 primary → goopg standby already passed.
- **Not yet (ledger).**
  - goopg's seq scan over a relation larger than a quarter of the buffer pool reads through a private ring copy and
    holds no shared pin, so VACUUM does not wait for such a cursor. PG's ring buffers are shared buffers, so its
    pin does block.
  - The wait is a retry loop, not PG's `BM_PIN_COUNT_WAITER` signal.

## M0149-0033d (2026-12-11): live pg_stat_progress_vacuum and the dead-item budget

- **Live view.** `pg_stat_progress_vacuum` was a static empty view. A running VACUUM now registers a row under its
  backend pid (`catalog.StartCommandProgress`, PG's `pgstat_progress_start_command`). The row reads a
  `vacuum.Progress` that carries the `PROGRESS_VACUUM_*` parameters: phase, heap blocks total/scanned/vacuumed,
  `index_vacuum_count`, max/current dead-item bytes and dead item ids.
- **Dead-item budget.** `VacuumOptions.MaxDeadItemBytes` is `maintenance_work_mem`. At the top of each block,
  `lazy_scan_heap` runs `lazy_vacuum` when the dead-item store is over budget: the index pass and the second heap
  pass for what it holds (`VacuumOptions.FlushDeadItems`, the executor's `vacuumDeadItemsPass`). Each pass increments
  `index_vacuum_count`.
- **The budget estimate is not `TidStoreMemoryUsage`.** It is 2176 bytes per heap block holding dead items,
  calibrated against PG 18.3: 048's table (92 pages, 667 dead items) at `maintenance_work_mem = 64` takes 3 index
  passes on both.
- **Regclass equality.** `oid::regclass` used to become the relation-name string, so it never compared equal to
  `'name'::regclass`, whose value is the OID. 048's `relid::regclass = '…'::regclass` filter matched nothing. The
  cast is now a relabel that keeps the OID (pg_cast `b`), and the value renders as the name on output, in text casts,
  `||`, `concat` and aggregates.
- **Movement.** 048's goopg-primary pairings pass the `index_vacuum_count` check and stop at `vacuum_count` (0033e).

## M0149-0033e (2026-12-11): pg_stat_all_tables.vacuum_count

- **Symptom.** 048 polls `pg_stat_all_tables.vacuum_count` until the VACUUM (FREEZE) is counted. The VACUUM did
  finish, and `pg_stat_get_vacuum_count(oid)` returned 1, but the view's virtual row builder hard-coded column 22 to 0.
- **Fix.** The row builder reads `catalog.UserTableVacuumCountFunc`, which the executor installs over the shared
  relation-stats entry. That entry is the one `pgstat_report_vacuum` writes when the VACUUM finishes, so every session
  sees the count straight away, as on PG.
- **Not here.** The view's other zeroed counters (`seq_scan`, `n_tup_*`, `autovacuum_count`, `analyze_count`) are
  M0149-0032g.
- **Movement.** 048's all-goopg pairing passes. With pg18-primary→goopg-standby that is 2 of 3 pairings.
  goopg-primary→pg18-standby gets past `vacuum_count`, then the PG standby dies replaying goopg's Btree/VACUUM record
  ("incorrect index offsets supplied"). That is filed as M0149-0033f.

## M0149-0033f (2026-12-11): partly-dead posting lists shrink in place

- **Symptom.** With a goopg primary, the PG 18.3 standby's startup process died on a Btree/VACUUM record:
  "incorrect index offsets supplied" (ndeleted 227).
- **Cause.** CREATE INDEX deduplicates, so 048's leaf 1 holds one posting list of the 666 `col1 = 0` TIDs. With
  `maintenance_work_mem = 64`, the first index pass covers only 227 of them.
  - `VacuumIndexPages` re-marshalled the 439 survivors as separate tuples. They do not fit on one page, so
    `PageAddItemRaw` failed after about 406.
  - The half-refilled page stayed in the buffer with no WAL record, and 33 index entries were lost on the primary.
    `vacuumIndexesImpl` swallowed the error.
  - The next pass logged 227 deletions against a page the standby had never seen.
- **Fix (PG's `btvacuumpage`).** Each line pointer is decided on its own:
  - an item whose every heap TID is dead (or that is LP_DEAD) is deleted by offset;
  - a posting list with only some dead TIDs is rewritten in place over its survivors (`_bt_update_posting`, one
    `xl_btree_update`).
  - The page changes through `nbtree.ReplayDeletePage`, the same redo the standby runs. `LogBtreeVacuumFunc` and
    `xlog.EncodeBtreeVacuumPG` carry the updates (`storage.BtreePostingUpdate`, aliased as `nbtree.PostingUpdate`),
    and the record sets `nupdated` in the `_bt_delitems_vacuum` block-data layout. `CheckVacuumDelete` replays
    updates as well as deletions before the encoder picks the incremental form.
- **Movement.** 048 passes in all three pairings and is promoted to `port` (ungated).
- **Not yet (ledger).**
  - A `VacuumIndexPages` error is still swallowed rather than failing the VACUUM.
  - A leaf that goes empty is still logged as a full-page image carrying BTDeleted and BTHalfDead.
