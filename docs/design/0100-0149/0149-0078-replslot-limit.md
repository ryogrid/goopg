# 0149-0078 — Re-port recovery/t/019\_replslot\_limit.pl

Status: in progress. Baseline 28/78; 0078a to 0078f are open and 0078g is `[!]` (owner: architecture).

## Why a re-port

`TestPort_Recovery019ReplslotLimit` makes two slots offline through the Go API and checks that they are listed after a
start. It has no standby, no `max_slot_wal_keep_size` and no `wal_status`. It stays the must-pass function, and its
inventory row stays `port`, until the faithful port passes and replaces it (milestone re-port rules 2 and 3).

`TestPort_Recovery019ReplslotLimitWire` (`internal/testport/recovery_019_replslot_limit_test.go`, gated by
`GOOPG_TAP_019`) uses real servers. Its goopg nodes use the durable settings. A failed assertion does not stop a section;
a timeout does, like upstream's `die`. Each section of the `.pl` with its own servers is a subtest, so one that stops
does not hide the others. The two `inactive_since` sections share a primary, so they are one subtest.

Upstream makes 26 assertions, not the \~24 in the audit: 16 `is`, 6 `ok`, 2 `like`, and the `is` in
`validate_slot_inactive_since`, which runs twice. The port has 24 of them. The other two, 19 and 20, come after a step
that is not ported (see "The SIGSTOP step").

## Pairings

The primary and the standby are goopg and goopg, goopg and PG 18.3, and PG 18.3 and goopg. The subscriber in the last
section is the same kind of server as the standby.

## Assertion map

| # | section | what it exercises |
|---|---|---|
| 1 | limit | a slot that has not reserved WAL: NULL `restart_lsn`, `wal_status` and `safe_wal_size` |
| 2–4 | limit | `reserved`, with a NULL `safe_wal_size` while `max_slot_wal_keep_size` is not set |
| 5, 6 | limit | `reserved` after a reload sets `max_slot_wal_keep_size` |
| 7 | limit | `extended`: `wal_keep_size` overrides `max_slot_wal_keep_size` |
| 8, 9 | limit | `extended`, then `unreserved` with `safe_wal_size <= 0` |
| 10 | limit | the standby could still get its WAL |
| 11–13 | limit | the invalidation is logged, the slot is `lost`, and the checkpoint ends |
| 14 | limit | a lost slot does not hold WAL back |
| 15 | limit | the standby logs why its slot cannot be used |
| 16 | checkpoint-not-blocked | CHECKPOINT returns with `max_slot_wal_keep_size = 0` |
| 17, 18 | terminate-walsender | the walsender's and the walreceiver's pids in `pg_stat_activity` |
| 19, 20 | terminate-walsender | the paused walsender is terminated, then its slot is invalidated (**not ported**) |
| 21–23 | inactive-since | `inactive_since` of a standby's slot: after creation, in use, after a restart |
| 24–26 | inactive-since | the same for a logical subscriber's slot |

## Assertions passed (of 26)

| pairing | first run | after 0078a | stops at |
|---|---|---|---|
| all-goopg | 3 | 7 | assertion 9 (0078b), before 17 (0078c) and before 21 (0078d) |
| goopg primary → PG 18.3 standby | 3 | 7 | the same |
| PG 18.3 primary → goopg standby | 22 | 22 | fails 15 (0078e) and 18 (0078f), and stops before 19 (0078g) |

That was 28 of 78 at first, and 36 after 0078a. With a goopg primary, 5, 6 and 16 pass. Assertion 1 (0078a), and 2, 3, 4, 7 and 8 (0078b) fail.
Assertions 10 to 15 have not run there, so slot invalidation and its messages are not tested yet, and more blockers may
appear.

## The SIGSTOP step (0078g, owner: architecture)

Upstream pauses the walsender on the primary and the walreceiver on the standby with `kill 'STOP'`, and continues them
one at a time. A goopg pid is a made-up number. It has no process behind it, and it can be the pid of an unrelated
process on the same machine, so **the port contains no code that sends a signal**. Every required pairing has a goopg
node, so at least one of the two pids is always such a number. The port makes assertions 17 and 18, then stops with a
message. Without an owner decision, at most 72 of 78 can pass, and 0078 cannot close.

## Slots that have not reserved WAL (0078a)

PG reserves WAL for a new physical slot only when asked: `immediately_reserve` in
`pg_create_physical_replication_slot` (slotfuncs.c) or `RESERVE_WAL` in `CREATE_REPLICATION_SLOT` (walsender.c, the
legacy keyword or the option, with an optional boolean). Otherwise `restart_lsn` is `InvalidXLogRecPtr` until the first
standby reply (`PhysicalConfirmReceivedLocation`). goopg now does the same, with restart_lsn 0.

- **WAL retention.** `ReplicationSlotsComputeRequiredLSN` (slot.c) skips an invalid `restart_lsn`. `Slots.MinRestartLSN`
  now does too. Counting it would return 0, which `SlotAwareRetainer.Retain` reads as "no slot needs WAL", so one
  unreserved slot would have released the WAL of every other slot. `InvalidateLagging` and the lag warning skip it as
  well: it has no lag.
- **The view.** NULL `restart_lsn` and `wal_status` (`WALAVAIL_INVALID_LSN`). `confirmed_flush_lsn` is NULL for every
  physical slot. `safe_wal_size` is NULL for a lost slot and while `max_slot_wal_keep_size` is negative; the view reads
  the live value from `Slots.MaxWALKeepSizeMB`, which `applyCheckpointGUCs` sets at startup and on every reload. Under a
  limit PG shows a byte count; goopg does not compute it yet (0078b).
- **The wire reply.** `consistent_point` is the slot's `confirmed_flush`, so it is `0/0` for a physical slot, reserved
  or not.

`tmp/unres-probe.sh` runs the same steps on goopg and a private PG 18.3; the outputs are identical.
`TestPort_PhysicalSlotReservesOnlyOnRequest` checks the view on both, across a reload and a restart.

Not ported (ledger): a reserving slot starts at the current write position, where PG starts at the last checkpoint's redo
pointer; goopg still saves a physical slot's `confirmed_flush` in its state file; repeated options are not rejected.
