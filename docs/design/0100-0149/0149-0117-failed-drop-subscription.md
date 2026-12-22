# M0149-0117 — a DROP SUBSCRIPTION that fails or is rolled back

Status: done (2026-12-15). Lost changes in logical replication (S2), not plan-parity work. No planner change.

## The defect, reproduced

`DROP SUBSCRIPTION` with the publisher down fails, as in PG: the slot there cannot be dropped. The subscription stayed, but after the next restart of
the subscriber `pg_subscription_rel` was empty. The apply worker skips the changes of a table without a row in it, and confirms them, so the
publisher never sends them again. New rows were lost with no error or log message. A PG 18.3 subscriber loses nothing.

Two causes:

1. **The rows were deleted in a transaction of their own.** `PubSub.DropSubscription` called the hook that writes `pg_subscription_rel`, and the hook
   commits by itself. So neither a failed `DROP` nor `BEGIN; DROP SUBSCRIPTION; ROLLBACK` brought them back. In memory they came back with the undo journal
   (M0149-0001h1a25), which hid the loss until a restart.
2. **The subscription came back before its table states.** On failure the command restored only the subscription and woke the launcher; the undo journal
   restored the table states a moment later. A worker started in between would have skipped changes. This was found by reading the code and is pinned by a unit
   test; it was not seen on a live server.

## What goopg does now

`execDropSubscription` follows the order of PG's `DropSubscription`:

1. remove the subscription and its table states from the registry;
2. stop the apply worker (`StopSubscriptionWorker`), also for a subscription without a slot;
3. delete the `pg_subscription` and `pg_subscription_rel` rows in the statement's own transaction;
4. drop the slots on the publisher, last, because that cannot be rolled back.

An error is simply returned. The rollback keeps the rows, and the undo journal restores the registry in one step. The wake-up of the launcher is recorded
as the first undo, so it runs last.

`PubSub.DropSubscription` no longer calls the hook. The hook still writes the state changes that table syncs and the apply worker make, which belong to no
user transaction.

`ALTER SUBSCRIPTION ... SET PUBLICATION` and `REFRESH` had a narrow variant: the rows of tables that leave the subscription were deleted before their table sync
slots were dropped on the publisher, and that can fail. The slots are dropped first now. This path has no test of its own.

## Tests

- `TestPort_FailedDropSubscriptionKeepsReplicating`: a failed DROP, a rolled-back DROP, each followed by a restart, and a failed DROP followed by a crash;
  with a PG 18.3 and a goopg subscriber.
- `TestSubscriptionPublisherSlotHooks`: the launcher is woken once, with all table states back.

## Not covered

`ALTER SUBSCRIPTION ... REFRESH` still writes `pg_subscription_rel` outside the statement's transaction, and a rolled-back `DROP SUBSCRIPTION` still loses the
subscription's counters in `pg_stat_subscription_stats` (ledger).
