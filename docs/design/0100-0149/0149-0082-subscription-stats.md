# 0149-0082 — Re-port subscription/t/026\_stats.pl

Status: in progress. The faithful port is written and has a baseline; 0082a and 0082b are open.

## Why a re-port

`TestPort_Subscription026Stats` starts no server. It registers a worker in an in-process `xlog.Subscribers` registry
and checks that registry, not `pg_stat_subscription_stats`, which is what upstream tests. It stays the must-pass
function, and its inventory row stays `port`, until the faithful port passes and replaces it (milestone re-port rules 2
and 3).

`TestPort_Subscription026StatsWire` (`internal/testport/subscription_026_stats_test.go`, gated by `GOOPG_TAP_026`) has
every upstream assertion, in order, on one publisher and one subscriber. The `.pl` makes 13: there are 12 `is` calls in
the file, and the one in `create_sub_pub_w_errors` runs twice. A failed assertion does not stop the run; a timeout does,
like upstream's `die`. It logs the passed count, and a run that otherwise passes still fails if it did not reach all 13.

## Assertion map

| # | assertion | what it exercises |
|---|---|---|
| 1 | no subscription errors before starting | the view has no rows |
| 2, 6 | the table has 1 row | after a wait for `sync_error_count`, the copy succeeds once the table is truncated |
| 3, 7 | errors and conflicts are > 0, `stats_reset` is NULL | after waits for `apply_error_count`, `confl_insert_exists` and `confl_delete_missing` |
| 4 | one subscription's counters are 0 after a reset | `pg_stat_reset_subscription_stats(oid)` |
| 5 | a second reset is newer | `stats_reset` |
| 8, 9 | both subscriptions' counters are 0 after a reset | `pg_stat_reset_subscription_stats(NULL)` |
| 10, 11 | a second reset of both is newer | `stats_reset` |
| 12, 13 | the statistics are gone after DROP SUBSCRIPTION | `pg_stat_have_stats('subscription', 0, oid)`, with a slot and with `slot_name = NONE` |

After assertion 13, the test waits until the publisher's slot has a NULL `active_pid`, then drops the slot. A pairing is
complete only when that works too.

## Assertions passed (of 13)

| pairing | first run | stops at |
|---|---|---|
| all-goopg | 1 | the wait for `sync_error_count > 0` (0082a) |
| PG 18.3 publisher → goopg subscriber | 1 | the wait for `sync_error_count > 0` (0082a) |
| goopg publisher → PG 18.3 subscriber | 13 | not complete: the wait for `active_pid IS NULL` after the last assertion (0082b) |

That is 15 of 39. The goopg-subscriber pairings have not run past the stop, so more blockers may appear.

## 0082a — subscription statistics are constants (open)

The failed copy is logged (`duplicate key value violates unique constraint "test_tab1_pkey"`), but the counter stays 0.
From reading the code, `registerStatSubscriptionStatsView` returns a constant 0 for every counter and an empty
`stats_reset`. PG keeps an entry for each subscription (`pgstat_subscription.c`).

`pg_stat_have_stats('subscription', ...)` also always returns false (`haveStats`, `pgstat_file.go`), so **assertions 12
and 13 would pass without checking anything**. The fix must make it true before the drop, and a test must check that.

## 0082b — pg\_replication\_slots.active\_pid is never NULL (open)

On a scratch pair of goopg servers (`tmp/slot-probe.sh`), the publisher's `active` column became false within 2 seconds
of the worker stopping, and the slot could then be dropped, so it really is released. `active_pid` is a `text` column
that always holds an empty string. It was empty even while the walsender with pid 8 was streaming, when PG shows that
pid, and an empty string is not NULL. `Slots.SetActive` records only whether the slot is active, not the owner's pid.
