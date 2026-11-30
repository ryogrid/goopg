# 0149-0081 — Re-port subscription/t/004\_sync.pl

Status: in progress. 0081a is done; 0081b is open.

## Why a re-port

`TestPort_Subscription004Sync` starts no server. It sends a batch of INSERT messages through `PgOutput` and
`ApplyWorker` in place of the initial COPY, so no table sync worker runs. It stays the must-pass function, and its
inventory row stays `port`, until the faithful port passes and replaces it (milestone re-port rules 2 and 3).

`TestPort_Subscription004SyncWire` (`internal/testport/subscription_004_sync_test.go`, gated by `GOOPG_TAP_004`) has
all 9 upstream assertions, in order, on one publisher and one subscriber. A failed assertion does not stop the run; a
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

| pairing | first run | after 0081a | stops at |
|---|---|---|---|
| all-goopg | 2 | 8 | `pg_replication_origin_status` does not exist (0081b) |
| PG 18.3 publisher → goopg subscriber | 2 | 8 | `pg_replication_origin_status` does not exist (0081b) |
| goopg publisher → PG 18.3 subscriber | 9 | 9 | nothing: complete in two runs |

That is 25 of 27, up from 13. Only assertion 9 is left, in both goopg-subscriber pairings.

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

## 0081b — pg\_replication\_origin\_status (open)

Assertion 9 reads this view after the subscriptions are dropped, and goopg does not have it. PG defines it as `SELECT *
FROM pg_show_replication_origin_status()` (`system_views.sql`, `origin.c`) and revokes it from public.
