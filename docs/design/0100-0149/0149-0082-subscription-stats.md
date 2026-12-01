# 0149-0082 — Re-port subscription/t/026\_stats.pl

Status: in progress. 0082a is done; 0082b and 0082c are open.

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

| pairing | first run | after 0082a | stops at |
|---|---|---|---|
| all-goopg | 1 | 3 | `pg_stat_reset_subscription_stats` does not exist (0082c) |
| PG 18.3 publisher → goopg subscriber | 1 | 3 | `pg_stat_reset_subscription_stats` does not exist (0082c) |
| goopg publisher → PG 18.3 subscriber | 13 | 13 | not complete: the wait for `active_pid IS NULL` after the last assertion (0082b) |

That is 19 of 39, up from 15. The goopg-subscriber pairings have not run past the stop, so more blockers may appear.

## 0082a — subscription statistics (done)

`executor/pgstat_subscription.go` keeps PG's `PgStat_StatSubEntry` for each subscription:

- **Life:** CREATE SUBSCRIPTION makes the entry and DROP SUBSCRIPTION removes it, once the drop can no longer fail.
  `pg_stat_have_stats('subscription', 0, oid)` is true in between, so assertions 12 and 13 now check something. A worker
  that is still stopping cannot bring a dropped entry back: a missing entry is made again only while the subscription
  exists, and that check holds the lock that the drop needs.
- **File:** the entry uses PG's 80-byte layout in `pg_stat/pgstat.stat`. goopg used to skip these entries when it read
  the file and never wrote them. A clean restart keeps the counts, and crash recovery discards them, as in PG.
- **Conflicts:** all seven types are counted where they are reported (`ReportApplyConflict`).
- **Table sync errors:** each failed sync counts (`start_table_sync`).
- **Apply errors:** only a failure inside the streaming loop counts (`start_apply`), once. A failure to connect or to
  start streaming does not, nor does a worker that restarts because its owner lost superuser.
- **`stats_reset`** is NULL until the first reset. It was an empty string, which is not NULL.

**How a stream ends matters.** CopyDone is a clean end. A dropped connection and an ErrorResponse are errors. The
comparison with PG showed one more case. A walsender that shuts down sends only CommandComplete. PG logs "data stream
from publisher has ended", but `walrcv_endstreaming` then fails with "no COPY in progress", still inside the apply loop,
so PG counts an error. goopg now does too. The receive loop also used to choose at random between frames it had already
received and the closed connection, so it could miss a CopyDone. It now handles every received frame first.

`tmp/substats-probe.sh` ran 20 steps with a PG 18.3 publisher, and goopg and then a private PG 18.3 as the subscriber:
the failed copy, all seven conflict types, the publisher stopped, unreachable and killed, the walsender terminated,
RENAME, DISABLE, a clean restart, a crash and DROP. Each step compared which counters changed, not by how much, because
the number of retries varies. All 20 were the same.

Tests: TestSubscriptionStatsEntry, TestSubscriptionStatsFile, TestStreamEndIsApplyError (300 runs of each case),
TestApplyErrorCountedOnce and TestStatSubscriptionStatsRendersPerSubscription. TestPort_ReplicationOriginStatus checks
the entry on real servers: there after CREATE, counting a failed apply, gone after DROP.

## 0082b — pg\_replication\_slots.active\_pid is never NULL (open)

On a scratch pair of goopg servers (`tmp/slot-probe.sh`), the publisher's `active` column became false within 2 seconds
of the worker stopping, and the slot could then be dropped, so it really is released. `active_pid` is a `text` column
that always holds an empty string. It was empty even while the walsender with pid 8 was streaming, when PG shows that
pid, and an empty string is not NULL. `Slots.SetActive` records only whether the slot is active, not the owner's pid.

## 0082c — pg\_stat\_reset\_subscription\_stats (open)

After assertion 3, both goopg-subscriber pairings stop because this function does not exist. In PG
(`pgstatfuncs.c`), it resets one subscription, or all of them when its argument is NULL, and sets `stats_reset`. OID 0
is an error, and EXECUTE is revoked from PUBLIC (`system_functions.sql`).
