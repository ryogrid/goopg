# 0149-0081 — Re-port subscription/t/004\_sync.pl

Status: in progress. The faithful port is written and has a baseline; 0081a is open.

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

| pairing | first run | stops at |
|---|---|---|
| all-goopg | 2 | the wait for `tap_sub2`'s apply worker (0081a) |
| PG 18.3 publisher → goopg subscriber | 2 | the wait for `tap_sub2`'s apply worker (0081a) |
| goopg publisher → PG 18.3 subscriber | 9 | nothing: complete in one run |

That is 13 of 27. The goopg-subscriber pairings have not run past the stop, so more blockers may appear.

## 0081a — pg\_stat\_subscription has no rows (open)

On a scratch pair of goopg servers (`tmp/sub2-probe.sh`), two subscriptions were streaming according to the publisher's
`pg_stat_replication`, but the subscriber's `pg_stat_subscription` was empty. From reading the code:

- `initdb/open.go` creates the registry behind the view (`xlog.Subscribers`), but only tests register workers in it.
- The view has only registry rows. PG's view (`system_views.sql`) is `pg_subscription` LEFT JOIN
  `pg_stat_get_subscription(NULL)`, so a subscription without a worker still has a row, with a NULL `pid`.
- The registry's worker types are `leader` and `tablesync`. `pg_stat_get_subscription` (`launcher.c`) returns `apply`,
  `parallel apply` and `table synchronization`, and 004 filters on `apply`.
- Every column is declared as `text`, and missing values are empty strings instead of NULL.
