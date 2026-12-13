# 0149-0082 — Re-port subscription/t/026\_stats.pl

Status: done (2026-12-01). 0082a, 0082b and 0082c are done, and the faithful port replaced the shortcut.

## Why a re-port

The first `TestPort_Subscription026Stats` started no server. It registered a worker in an in-process `xlog.Subscribers`
registry and checked that registry, not `pg_stat_subscription_stats`, which is what upstream tests. Under milestone
re-port rules 2 and 3, it stayed the must-pass function until the faithful port passed and took its name.

`TestPort_Subscription026Stats` (`internal/testport/subscription_026_stats_test.go`) has every upstream assertion, in
order, on one publisher and one subscriber. The `.pl` makes 13: there are 12 `is` calls in the file, and the one in
`create_sub_pub_w_errors` runs twice. A failed assertion does not stop the run; a timeout does,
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

| pairing | first run | after 0082a | now |
|---|---|---|---|
| all-goopg | 1 | 3 | 13, complete (3 runs in a row) |
| PG 18.3 publisher → goopg subscriber | 1 | 3 | 13, complete (3 runs in a row) |
| goopg publisher → PG 18.3 subscriber | 13 | 13 | 13, complete (3 runs in a row); before 0082b it timed out waiting for `active_pid IS NULL` |

That was 15 of 39, then 19 after 0082a, and is 39 of 39 after 0082c. No other blocker appeared after the reset.

## Close-out

- **Comparison:** `026_stats.pl` runs one function twice, so comparing the text was not enough. `tmp/cmp026.py` ran both
  tests against stubs that record each step: the `.pl` itself with stubbed Perl modules, and the Go body converted to
  Python. All 69 steps (servers, SQL, waits, expected values and assertion names) are the same and in the same order.
  Five errors put into a copy of the port on purpose were all caught. Server settings are not part of the comparison:
  the port sets `wal_level`, `max_wal_senders` and `max_replication_slots` from `allows_streaming => 'logical'`.
- **Runs:** the final test, without its gate, passed 3 runs in a row, 13/13 in each pairing.
- **Replaced:** the shortcut and its helpers were all of `subscription_port_test.go`, so that file is gone. Row S-026
  names the new test and its pairings.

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

## 0082b — pg\_replication\_slots.active\_pid (done)

`active_pid` was a `text` column that always held an empty string, which is not NULL, even while a walsender streamed.
The slot store knew only that a slot was active, not who held it.

`Slots.Acquire(name, pid)` and `Slots.Release(name, pid)` now replace `SetActive`. As in PG, the pid is the only record
that a slot is in use (`ReplicationSlot.active_pid`, 0 when free):

- **Not saved:** every slot is free after a restart. Only the holder's own `Release` frees a slot, and pid 0 is refused.
- **Holders:** logical and physical walsenders hold the slot while they stream. The SQL decoding functions hold it for
  the whole call, where they used to check it only once. Both release it with `defer`, on every exit.
- **View:** `active_pid` is `int4`: the holder's pid, or NULL.
- **Messages:** `SlotInUseError` gives PG's text, `replication slot "..." is active for PID ...`, for SQL and
  replication commands alike. The SQL error has no statement position, as in PG.

**The subscriber depended on the old text.** `isPermanent` retried only if the rejection contained "replication slot is
active". PG's message never matched, and goopg's new one would not have either. It now checks for SQLSTATE 55006 in a
START\_REPLICATION rejection, so translated messages work too. The same code in an apply error is still permanent.

`tmp/slotpid-probe.sh` runs the same steps on goopg and a private PG 18.3: idle, with `pg_recvlogical` and
`pg_receivewal` streaming (pids joined to `pg_stat_replication`), each refused command, after `kill -9` of both clients,
and after SQL decoding. Two differences remain, both older than this change: `ALTER_REPLICATION_SLOT` fails at once
where PG waits for the holder, and `pg_drop_replication_slot` returns NULL instead of void.

Tests: TestSlotsAcquireRelease, TestSQLSlotChangesHoldsSlot, TestIsPermanentClassifier and the slot view test.

## 0082c — pg\_stat\_reset\_subscription\_stats (done)

`evalPgStatResetSubscriptionStats` (`executor/pgstat_subscription.go`) follows `pgstatfuncs.c` and `pgstat_reset_entry`:

- **What it resets:** an OID resets one entry. NULL resets all of them, with the same reset time. OID 0 is an error
  (22023). A reset zeroes the counters and sets `stats_reset`, at microsecond resolution as in PG.
- **What it doesn't do:** it never makes an entry, so an unknown OID, or a subscription without an entry after a crash,
  stays as it is. A rollback doesn't undo a reset.
- **Permission:** EXECUTE is revoked from PUBLIC and is checked before the argument is evaluated. That works for SET
  ROLE and for a direct login. `checkRevokedFunctionExecute` is shared with `pg_replication_origin_status` (0081b).

The view stores times as text in UTC, so the comparison in 026 (`stats_reset > '...'::timestamptz`) needed its own
check. `tmp/subreset-probe.sh` runs the same steps on goopg and a private PG 18.3: valid and invalid arguments, repeated
resets compared in Asia/Tokyo and America/New\_York, a rollback, permissions, a clean restart and a crash. All of them
are the same except these, which are in the ledger: `pg_typeof` gives text, not void; `-1::int` is out of range, where PG
wraps it; wrong argument types and counts give a less detailed error, or none for a text argument; and
`GRANT EXECUTE` on a built-in function isn't recorded, while `has_function_privilege` still says everyone has it.

In the regress case `subscription`, 11 more lines match (118 to 107). An A/B against the previous commit shows that they
are exactly this function's output.

Tests: TestPgStatResetSubscriptionStats, and a reset in TestPort_ReplicationOriginStatus on a real server, compared
across time zones.
