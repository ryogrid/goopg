# 0149-0081 — Re-port subscription/t/004\_sync.pl

Status: done (2026-12-01). All 9 assertions pass in all three pairings, three runs in a row.

## Why a re-port

The old `TestPort_Subscription004Sync` started no server. It sent a batch of INSERT messages through `PgOutput` and
`ApplyWorker` in place of the initial COPY, so no table sync worker ran.

The faithful port replaced it on 2026-12-01 and kept its name (milestone re-port rule 3). While it was in progress it
was `TestPort_Subscription004SyncWire`, gated by `GOOPG_TAP_004`. Before the swap, a script compared it with the `.pl`:
all 52 steps (SQL, waits, expected values, assertions and stops) are the same and in the same order.

`TestPort_Subscription004Sync` (`internal/testport/subscription_004_sync_test.go`) has all 9 upstream assertions, in order, on one publisher and one subscriber. A failed assertion does not stop the run; a
timeout does, like upstream's `die`. It logs the passed count, and a run that otherwise passes still fails if it did
not reach all 9. `waitForSubscriptionSync` now accepts a nil publisher and then skips the catch-up wait, as
`Cluster.pm` does: 004 calls it that way three times.

## Assertion map

| # | assertion | what it exercises |
|---|---|---|
| 1 | initial data synced for first sub | the initial COPY |
| 2 | initial data synced for second sub | the copy fails on a unique violation, then is retried once the rows are deleted |
| 3 | second and third sub are dropped | after a wait for `tap_sub2`'s apply worker in `pg_stat_subscription` |
| 4 | initial data synced for fourth sub | the subscription is created again |
| 5 | no data for table added after subscription initialized | a table that the subscription does not know yet |
| 6 | data for table added after subscription initialized are now synced | `REFRESH PUBLICATION` |
| 7 | changes for table added after subscription initialized replicated | changes after that sync |
| 8 | DROP SUBSCRIPTION during error can clean up the slots on the publisher | table sync slots |
| 9 | all replication origins have been cleaned up | table sync origins |

## Assertions passed (of 9)

| pairing | first run | after 0081a | after 0081b | still failing |
|---|---|---|---|---|
| all-goopg | 2 | 8 | 9 | nothing |
| PG 18.3 publisher → goopg subscriber | 2 | 8 | 9 | nothing |
| goopg publisher → PG 18.3 subscriber | 9 | 9 | 9 | nothing |

Three runs in a row passed all 27 assertions after 0081b, and three more did so with the final, ungated test.

## 0081a — pg\_stat\_subscription shows subscriptions and workers (done)

The server never registered its workers in the registry behind the view (`xlog.Subscribers`); only tests did.

- **View:** `pg_subscription` LEFT JOIN the registered workers, as in `system_views.sql`. A subscription without a
  worker has one row with NULL worker columns. The name comes from the subscription, so a rename shows. Column types,
  NULLs and `worker_type` names (`apply`, `parallel apply`, `table synchronization`) are PG's. Until a worker receives
  a message, its LSNs are NULL and its times are `-infinity` (`TIMESTAMP_NOBEGIN`).
- **Apply worker:** PG's worker exits on any error and is started again with a new pid. goopg's receiver reconnects
  inside one goroutine, so each connection attempt is registered as one worker, with a new pid
  (`LogicalReceiverConfig.OpenStat`). During the wait before the next attempt, the subscription has a NULL pid.
- **Statistics:** `Subscriber.UpdateStats` is `UpdateWorkerStats`. Every frame updates the received position and the
  message times. Only a keepalive updates `latest_end_lsn` and `latest_end_time`.
- **Parallel apply worker:** `SetParallelWorkerHook` registers it with its leader's pid. It is removed on every exit,
  before the leader sees the worker as done.
- **Table sync worker:** it is registered before it connects. As in PG, it has no `leader_pid`, and the copy does not
  update its statistics.
- **pids** come from the backends' sequence, so a worker and a backend never share one.

Comparison with a private PG 18.3 (`tmp/statsub-probe.sh`): running, disabled, unconnected, renamed and dropped
subscriptions gave the same rows, types and NULLs, with one explained difference. Both subscriptions in that probe
write to the same table. On PG the renamed one's worker stopped with `insert_exists`, so its row had a NULL pid. goopg
stored a duplicate primary key instead (M0149-0124). The `-infinity` values come from PG's code and a unit test; the
probe did not catch a worker before its first message.

Tests: TestStatSubscriptionJoinsWorkers, TestLogicalReceiverWorkerStat, TestLogicalReceiverUpdatesStat and
TestParallelWorkerHook. They and the worker tests around them pass with `-race`.

## 0081b — pg\_replication\_origin\_status (done)

goopg had no origin progress to show: only commit records carried the origin's position. `transam/replorigin.go` now
keeps PG's `replication_states`, in memory, and the view shows them:

- **Setup:** starting an apply worker makes the origin's entry at `0/0` (`replorigin_session_setup`). The entry stays
  while the worker is stopped. A subscription whose worker never started has none.
- **Progress:** it moves when the record of a commit, PREPARE, COMMIT PREPARED or ROLLBACK PREPARED has been written
  (`replorigin_session_advance`). `remote_lsn` is the end of the remote transaction and `local_lsn` the end of that
  local record. Neither moves backwards. Any other abort is a failed apply, whose changes must be sent again, so it
  never moves them; `start_apply` resets the origin first for the same reason.
- **Finishing a prepared transaction:** the session that finishes it supplies the origin. `FinishPreparedApply` now
  takes it.
- **DROP SUBSCRIPTION** removes the entry once the drop can no longer fail. A worker that starts during the drop removes
  an entry it has just made if its subscription is gone.
- **Permissions:** SELECT on the view is revoked from PUBLIC, and so is EXECUTE on `pg_show_replication_origin_status`,
  which PG checks next. `pg_read_all_data` passes only the first check.

This also fixed a bug. `DetachToDedicatedSlot`, which parks a prepared transaction, left the origin on the released
transaction slot. The next transaction in that slot, even a local one, could commit with the subscription's origin. An
`origin = none` subscriber would then skip that transaction, and it would now also have moved the origin's progress.

`tmp/origin-probe.sh` ran the same steps with goopg and a private PG 18.3 as the subscriber: start, inserts, local
inserts, PREPARE, COMMIT and ROLLBACK PREPARED, a failed apply and its retry, DISABLE and DROP. The positions moved or
stayed the same in every step, and `remote_lsn` was exactly the publisher's commit end. `tmp/origin-perm2.sh` compared
the permissions, with one difference: goopg does not record a GRANT EXECUTE on a built-in function, so it still refuses.

Progress is **not** kept across a restart, and it is not used to choose where streaming starts. PG does both
(`pg_logical/replorigin_checkpoint`, commit record redo, `replorigin_session_get_progress`). Using it to start
streaming is part of M0149-0056d, which is owner-gated. Table sync origins are not shown: in goopg, the copy commits
under a temporary id without a name.

Tests: TestReplOriginProgress, TestDetachClearsTxnOrigin (it fails without the fix), TestApplyWorkerSetupReplOrigin,
TestReplicationOriginStatusView and TestPublicRevokedCatalogs. TestPort_ReplicationOriginStatus checks the same steps
and the two permission errors on real goopg servers.
