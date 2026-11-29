# 0149-0071 — Port subscription/t/029\_on\_error.pl: disable\_on\_error and ALTER SUBSCRIPTION … SKIP

Status: 0071a done 2026-11-30; 0071b (SKIP) open.

029 creates a subscription `WITH (disable_on_error = true, streaming = on, two_phase = on)` on a table whose
subscriber copy already holds a conflicting primary key. It then expects:

1. the initial table sync to fail and disable the subscription;
2. after TRUNCATE + ENABLE, the sync to succeed;
3. each conflicting transaction (plain, PREPARE / COMMIT PREPARED, streamed) to disable the subscription again;
4. `ALTER SUBSCRIPTION … SKIP (lsn = …)`, using the finish LSN from the conflict's CONTEXT, to skip that
   transaction.

Port: `internal/testport/subscription_029_on_error_test.go`. The goopg publisher → PG 18.3 subscriber pairing passes.
The two goopg-subscriber pairings pass steps 1–3 and are gated by `GOOPG_TAP_029` until 0071b lands.

## 0071a — disable\_on\_error (done)

- **Storage.** `catalog.Subscription.DisableOnErr` is `pg_subscription.subdisableonerr`.
  - CREATE and `ALTER … SET (disable_on_error = …)` set it.
  - It goes into the heap row (`buildPGSubscriptionRow`), is reloaded (`catalog_heap_reload.go`), and both virtual
    view builders show it (`initdb/replication_views.go`, `postmaster/dispatch.go`).
- **DisableSubscriptionAndExit** (`replication.ApplyLauncher.DisableOnError`).
  - Applies only to a subscription that has disable\_on\_error and is still enabled.
  - Sets `subenabled = false` and writes the row through `PersistSubscription`.
  - Logs `subscription "…" has been disabled because of an error`. The worker's own ERROR has already been logged.
  - Callers: `runWorker`, when an apply worker exits with an error (start\_apply's PG\_CATCH), and
    `runSubscriptionTableSyncs`, when a table sync fails (start\_table\_sync's PG\_CATCH). The retry timer then finds
    the subscription disabled and stops.
  - After `ALTER SUBSCRIPTION … ENABLE`, the launcher starts the worker again. A rel left at `i` is copied again.

Three defects on the path were fixed:

- **COPY FROM had no unique check on a plain table.** Only the partition-routing path called
  `checkUniqueIndexesForInsert`, so `COPY` stored duplicate primary keys. The table sync uses COPY, so it copied over
  the existing row instead of failing. PG runs `ExecInsertIndexTuples` with `UNIQUE_CHECK_YES` for every COPY row.
  goopg now checks in `storeCopyRow` (CIM\_SINGLE) and in `flushBatch` (CIM\_MULTI). The batch check runs row by row
  after the heap placement, so each row sees the index entries of the rows before it; this catches a duplicate inside
  one buffer.
- **A failed table sync committed its partial copy.** `syncOneRel`'s deferred `closeWriter` committed after
  `RunTableSync` failed. `WriterPair.Abort` now rolls the copy's transaction back, as the tablesync worker's ERROR does.
- **The virtual pg\_subscription flag columns were text.** So `subenabled = false` failed with "text = bool". The flag
  columns are now `bool`. oid, subdbid and subowner are still text (ledgered).

Tests: TestCopyFromUniqueViolationRejected, TestRunTableSyncManagerFailedCopyAborts, TestApplyLauncherDisableOnError.
Regress: copy 67 → 49 mismatch lines.

Ledgered:

- `pgstat_report_subscription_error` is not bumped.
- There is no `ApplyLauncherForgetWorkerStartTime`.
- The remaining view columns are untyped.
- COPY FROM errors lose DETAIL / CONTEXT on the wire (M0149-0106).

## 0071b — SKIP (open)

- The conflict log's CONTEXT must name the transaction and its finish LSN (apply\_error\_callback: `processing remote
  data for replication origin "pg_N" during message type "INSERT" for replication target relation "public.tbl" in
  transaction X, finished at A/B`).
- `ALTER SUBSCRIPTION … SKIP (lsn = …)` stores subskiplsn, which the virtual view must show.
- The apply worker skips the transaction whose finish LSN matches (maybe\_start\_skipping\_changes /
  stop\_skipping\_changes). It logs `logical replication completed skipping transaction at LSN …` and clears
  subskiplsn. This covers plain, prepared (the skip happens at PREPARE; COMMIT PREPARED then finds no gid) and
  streamed transactions.
