# 0149-0071 — Port subscription/t/029\_on\_error.pl: disable\_on\_error and ALTER SUBSCRIPTION … SKIP

Status: done 2026-11-30 (0071a disable\_on\_error, 0071b SKIP). 029 passes on all three pairings.

029 creates a subscription `WITH (disable_on_error = true, streaming = on, two_phase = on)` on a table whose
subscriber copy already holds a conflicting primary key. It then expects:

1. the initial table sync to fail and disable the subscription;
2. after TRUNCATE + ENABLE, the sync to succeed;
3. each conflicting transaction (plain, PREPARE / COMMIT PREPARED, streamed) to disable the subscription again;
4. `ALTER SUBSCRIPTION … SKIP (lsn = …)`, using the finish LSN from the conflict's CONTEXT, to skip that
   transaction.

Port: `internal/testport/subscription_029_on_error_test.go`. The goopg publisher → PG 18.3 subscriber pairing passes.
The other two pairings, all-goopg and PG 18.3 publisher → goopg subscriber, pass as well. The test is no longer gated.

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

## 0071b — SKIP (done)

- **Catalog.** `Subscription.SkipLSN` is `subskiplsn`. It is heap row column 2 and is reloaded. Both virtual views show
  it as `%X/%X` text, in PG's column position (`catalog.FormatLSN`).
- **`ALTER SUBSCRIPTION … SKIP (lsn = 'X/Y' | NONE)`.**
  - Parser: `AlterSubscriptionSkipStmt`, in the hand parser in `internal/parser/ddl.go`.
  - Executor: `execAlterSubscriptionSkip`, the ALTER\_SUBSCRIPTION\_SKIP arm of `parse_subscription_options`. NONE
    resets the LSN, `0/0` is "invalid WAL location (LSN): 0/0", and any other option is "unrecognized subscription
    parameter".
  - PG 18 has no superuser check here.
  - Not implemented: the check against the origin's remote\_lsn (needs M0149-0056d).
- **Skipping** (`internal/executor/applyworker_skip.go`).
  - `maybeStartSkipping` runs in `applyBegin`, so it covers BEGIN's final\_lsn, BEGIN PREPARE's prepare\_lsn and a
    streamed transaction's commit or prepare LSN at replay. It logs `logical replication starts skipping transaction
    at LSN …`.
  - While skipping, INSERT / UPDATE / DELETE / TRUNCATE are dropped; Relation messages still apply.
  - At the commit, prepare or finish-prepared, `stopSkipping` logs `… completed skipping …` and `clearSkipLSN` clears
    and persists subskiplsn. A skip LSN that named another transaction is still cleared, with the WARNING "skip-LSN of
    subscription … cleared".
  - The skipped transaction still commits, or prepares empty, so COMMIT PREPARED finds its gid.
  - While subskiplsn is set, the leader starts no parallel apply worker (`pa_can_start`).
- **Apply error CONTEXT** (`applyErrorContext`, apply\_error\_callback). Example: `processing remote data for
  replication origin "pg_N" during message type "INSERT" for replication target relation "s.t" in transaction X,
  finished at A/B`. `pgServerLogText` now renders `CONTEXT:`.
- **Conflict DETAIL** (`conflictKeyExistsDetail`, errdetail\_apply\_conflict). With track\_commit\_timestamp on, the
  DETAIL says whether the local row was modified locally, by origin "name", or by a non-existent origin, and when.
- **Table-sync origin.** The copy commits under `TableSyncOrigin()`, standing in for PG's `pg_<subid>_<relid>`, which
  is dropped once the table is READY. So a later conflict with a copied row reports "modified by a non-existent
  origin", as PG does.
- **Prompt two\_phase restart** (`promoteSyncedRels` → `onSyncReady` → launcher `Wake`). When the last table turns
  READY and two\_phase is pending, the worker is restarted at once (process\_syncing\_tables\_for\_apply). Before
  this, the launcher noticed only at its next poll. A PREPARE arriving in between was first sent as a plain
  transaction (finish LSN = COMMIT PREPARED) and, after the restart, as a prepared one (finish LSN = PREPARE). So
  the LSN given to SKIP never matched.

Tests: TestApplyWorkerSkipTransaction, TestConflictKeyExistsDetailOrigins, TestAlterSubscriptionSkipAndDisableOnError,
TestParseAlterSubscriptionSkip. Regress: subscription 162 → 121 mismatch lines.

Ledgered:

- the origin-LSN check;
- subskiplsn is cleared after the applied commit, not inside it;
- the subskiplsn column is text, not pg\_lsn;
- table-sync origin ids can collide;
- the column-level CONTEXT variant is not produced.
