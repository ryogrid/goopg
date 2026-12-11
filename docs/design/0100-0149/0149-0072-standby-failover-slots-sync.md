# M0149-0072: port recovery/t/040_standby_failover_slots_sync.pl

Upstream: `postgres/src/test/recovery/t/040_standby_failover_slots_sync.pl`. It covers failover logical slots
synchronized to a standby and used after promotion. The owner split the port by test section into M0149-0072a..f.

The Go port is `TestPort_Recovery040StandbyFailoverSlotsSync`
(`internal/testport/recovery_040_standby_failover_slots_sync_test.go`), gated by `GOOPG_TAP_040=1` until every
section passes. It runs in four pairings: all-goopg, a PG 18.3 publisher with a goopg subscriber, a goopg publisher
with a PG 18.3 subscriber, and all-PG 18.3 as the port's own reference. PG nodes use the test-module toolchain.

## 0072a (2026-12-12): the failover flag on CREATE / ALTER SUBSCRIPTION

- **Symptom.** `CREATE SUBSCRIPTION … WITH (failover = true)` on a goopg subscriber created the publisher slot without
  `failover`. ALTER SUBSCRIPTION already toggled it correctly (M0149-0068b).
- **Fix.** `CreateSubscription` hands the subscription's failover option to `walrcv_create_slot`, and
  `libpqrcv_create_slot` sends it as `CREATE_REPLICATION_SLOT "s" LOGICAL pgoutput (FAILOVER, SNAPSHOT 'nothing')`.
  goopg's `executor.Context.CreateSubscriptionSlot` hook now carries the flag through
  `ApplyLauncher.CreatePublisherSlot` to `replication.CreateRemoteLogicalSlot`.
- **Already worked.** An enabled subscription refuses `SET (failover)` with PG's message.
- **Movement.** Section a passes in 4/4 pairings.

## Not yet

- **Sections b to f** (slot sync, synced-slot lifecycle, the slot sync worker, `synchronized_standby_slots`, promotion
  and switchover) are 0072b..f.
- **two_phase at creation.** goopg still enables two_phase on a new subscription's slot with a follow-up
  `ALTER_REPLICATION_SLOT`, where `libpqrcv_create_slot` passes `TWO_PHASE` in the same `CREATE_REPLICATION_SLOT`
  (M0149-0068b's design).
