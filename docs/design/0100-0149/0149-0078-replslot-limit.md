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

| pairing | first run | after 0078a | after 0078b | after 0078h | after 0078i | after 0078j | after 0078k | after 0078o | after 0078c | after 0078d | after 0078e | after 0078f | stops at (after 0078f) |
|---|---|---|---|---|---|---|---|---|---|---|
| all-goopg | 3 | 7 | 11 | 11 | 12 | 13 | 15 | 15 | 16 | 22 | 23 | 24 | all 24 ported assertions pass; 19 and 20 are not ported (0078g) |
| goopg primary → PG 18.3 standby | 3 | 7 | 12 | 13 | 14 | 15 | 15 | 16 | 18 | 24 | 24 | 24 | all 24 ported assertions pass |
| PG 18.3 primary → goopg standby | 22 | 22 | 22 | 22 | 22 | 22 | 22 | 22 | 22 | 23 | 24 | all 24 ported assertions pass; 19 and 20 are not ported (0078g) |

That was 28 of 78 at first, 36 after 0078a, 45 after 0078b, 46 after 0078h, 48 after 0078i, 50 after 0078j, 52 after 0078k, 53 after 0078o, 56 after 0078c, 68 after 0078d, 70 after 0078e and 72 after 0078f (the
0078h to 0078j columns reran only the two limit sections with a goopg primary; nothing else can reach the changed code). Assertion 15 has not run with a goopg
primary yet.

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

## WAL availability and invalidation by segment (0078b)

`xlog/walavail.go` ports `GetWALAvailability`, `KeepLogSeg` and `XLogMBVarToSegs` (xlog.c), and the `safe_wal_size`
arithmetic of `pg_get_replication_slots` (slotfuncs.c). The four states come from the slot's `restart_lsn`, the write
position, the slots' oldest `restart_lsn`, the last removed segment and the live `max_wal_size`, `wal_keep_size` and
`max_slot_wal_keep_size`:

- **reserved**: the slot's segment is kept, and is within `max_wal_size` of the write position;
- **extended**: kept, but only because of the slots or `wal_keep_size`;
- **unreserved**: not kept, but still on disk; the next checkpoint removes it;
- **lost**: removed, or the slot was invalidated.

`safe_wal_size` is an `int8`: `(restart segment + max(slot limit, wal_keep_size) + 1) × segment size − write position`.
It can be negative, and is NULL for a lost slot or while `max_slot_wal_keep_size` is -1.

- **The last removed segment.** `Writer.LastRemovedSegNo` (PG: `XLogCtl->lastRemovedSegNo`) is raised before each segment
  is removed or recycled, so a reader never sees a file as present after it is gone. It is 0 after a restart, as in PG.
- **Invalidation.** PG invalidates at the checkpoint, after `KeepLogSeg`, every slot whose `restart_lsn` is before the
  first kept segment (`InvalidateObsoleteReplicationSlots`, `RS_INVAL_WAL_REMOVED`), and clears its `restart_lsn`.
  `Slots.InvalidateWALRemoved` does the same; it replaces `InvalidateLagging`, which compared byte lag with the limit
  and so dropped a slot exactly at the limit, where PG keeps it for the rest of its segment.
- **Live settings.** `Slots.KeepSettings` (set by `applyCheckpointGUCs` at startup and on every reload) feeds both the
  view and the retainer, so a reload of any of the three settings reaches the WAL removal too.

`tmp/avail-probe.sh` runs the same steps on goopg and a private PG 18.3 with 1MB segments. `wal_status` matches at every
step; `safe_wal_size` differs only by goopg's write position inside the segment. `TestPort_SlotWALAvailability` checks the
same sequence on both.

The race this exposed in `TestPort_PgReceivewal020` is a test fix: pg_receivewal now streams from the current position,
because its slot has no `restart_lsn` (0078a), and the drop right after the kill can reach the server before the
walsender has seen the EOF. PG also frees the slot only when the walsender exits; upstream avoids the race with `--endpos`.

Not ported (ledger): `max_slot_wal_keep_size = 0` is still no limit for the retainer, where PG keeps no slot WAL; the
view ignores the WAL summarizer's kept LSN; there is no `invalidation_reason` column. Filed as children: the log lines
(0078h, 0078i), the record from `pg_create_physical_replication_slot` (0078j), the early volume checkpoint (0078k), the
walsender of an invalidated slot (0078l) and temporary slots that outlive their session (0078m).

## The invalidation message (0078h)

PG's checkpoint logs each slot it invalidates (`ReportSlotInvalidation`, slot.c):

```
LOG:  invalidating obsolete replication slot "rep1"
DETAIL:  The slot's restart_lsn 0/1600000 exceeds the limit by 1048576 bytes.
HINT:  You might need to increase "max_slot_wal_keep_size".
```

The byte count is the first byte the checkpoint keeps minus the slot's old `restart_lsn`, singular for one byte.
`Slots.InvalidateWALRemoved` now returns each slot with the `restart_lsn` it had, and `SlotAwareRetainer.Retain` logs
the message at INFO (LOG) with `detail` and `hint` attributes, which the tapnode log reader renders as PG's lines. The
goopg-only WARN per slot is gone; the retention summary line stays (ledger).

With a goopg standby, 019 still misses the message: the slot is invalidated one CHECKPOINT early, before the test starts
watching the log. After the last `reconnect()` the slot's `restart_lsn` is still more than six segments behind, where
a PG standby leaves it at the current segment (0078n).

## Checkpoint log lines (0078i)

`LogCheckpointStart` and `LogCheckpointEnd` (xlog.c) are ported for checkpoints, behind `log_checkpoints` (default on,
applied at start and on every reload):

```
checkpoint starting: immediate force wait
checkpoint complete: wrote 258 buffers (1.6%), wrote 0 SLRU buffers; 0 WAL file(s) added, 1 removed, 2 recycled; write=0.008 s, sync=0.085 s, total=0.112 s; sync files=0, longest=0.000 s, average=0.000 s; distance=0 kB, estimate=0 kB; lsn=0/44A9D8, redo lsn=0/44A980
```

The flags come from the request, as PG's callers set them: the `CHECKPOINT` command is `immediate force wait`
(utility.c), shutdown `shutdown immediate`, end of recovery `end-of-recovery immediate wait`, the timeout `time`,
`max_wal_size` `wal`, and a plain request `force`. The complete line counts the buffers the pool's checkpoint flush
wrote (a delta of its running counter, against `Capacity()` as NBuffers), the WAL files the retainer removed and
recycled, the flush (`write`), data-file sync (`sync`) and whole-checkpoint times, the last redo distance and the
moving estimate, and the record and redo positions written to pg_control.

`tmp/ckptlog-probe.sh` runs the same steps on goopg and a private PG 18.3; the lines match field for field. Fields
goopg does not measure print 0: SLRU buffers, added WAL files and the sync-file statistics. Restartpoints still log
goopg's own lines. Both are in the ledger.

## Slot functions as FROM items (0078j)

`SELECT pg_walfile_name(lsn) FROM pg_create_physical_replication_slot('s2', true)` failed with "column "lsn" does not
exist", although `SELECT *` from the same call worked. goopg resolves a FROM item's columns twice: the analyzer checks
column references against its own table of function result columns, then the planner builds the scan
(`planRecordFuncScan`, M0149-0060). The slot-creation functions were in the planner's table only. Both
`pg_create_physical_replication_slot` and `pg_create_logical_replication_slot` are now in the analyzer's too, with PG's
OUT parameters (`slot_name name`, `lsn pg_lsn`) and alias lists. `TestPort_PhysicalSlotReservesOnlyOnRequest` checks
the forms on goopg and PG 18.3.

The two tables are a sibling pair that must agree; PG has one source, the function's OUT parameters in pg_proc, which
goopg's pg_proc seed also has (ledger). In the select list goopg still types the call as text, not record (ledger,
2026-08-10).

Assertion 15 now runs with a goopg primary and fails: the primary accepts START_REPLICATION on the invalidated slot
instead of refusing it with PG's "can no longer access replication slot" error (0078o).

## The volume checkpoint trigger (0078k)

PG requests a checkpoint for WAL volume only when a segment is finished (`XLogWrite`, the `finishing_seg` arm; on a
standby `XLogPageRead` when replay leaves a segment), and asks `XLogCheckpointNeeded` about the finished segment:

```
finished_segno >= redo_segno + (CheckPointSegments - 1)
```

goopg's checkpointer polls a position instead (`volumeTriggerFires`). A position in segment N means segment N-1 is
the last finished one, so the same rule is `N - redo_segno >= CheckPointSegments`. goopg compared against
`CheckPointSegments - 1` and so fired one segment early. In 019 (1MB segments, `max_wal_size = 4MB`, so
CheckPointSegments = 2) the primary started a `wal` checkpoint as soon as the redo segment was finished. That
checkpoint invalidated rep1 while the standby of the last `reconnect()` was still connected, before the test's own
CHECKPOINT: assertion 11 found the message before `logstart`, and the still-running walsender set `restart_lsn`
again (12). With the fix both pass with a goopg standby, and the slot is inactive when it is invalidated.

The instrumented run also showed that after every `reconnect()` the slot's `restart_lsn` equals the primary's
current LSN with a goopg standby, which disproves 0078n's hypothesis for 019. A second, redundant `wal` checkpoint
still runs when the poll reads the old redo point while a CHECKPOINT command is running; PG rereads `RedoRecPtr`
before requesting (filed as 0078p, not on 019's path).

## Using an invalidated slot (0078o)

PG acquires a slot with `ReplicationSlotAcquire(name, nowait, error_if_invalid)` (slot.c). Every caller that uses the
slot passes `error_if_invalid = true`: START_REPLICATION in both modes (walsender.c), `pg_logical_slot_get_changes`
and its variants (logicalfuncs.c), `pg_replication_slot_advance` (slotfuncs.c) and ALTER_REPLICATION_SLOT. After the
slot is taken (so after the "is active for PID" check) an invalidated slot raises

```
ERROR:  can no longer access replication slot "rep1"
DETAIL:  This replication slot has been invalidated due to "wal_removed".
```

with SQLSTATE 55000, and the error path frees the slot again. goopg's `Slots.Acquire` took an invalidated slot
without looking, so a standby streamed from it: the PG 18.3 standby of 019 hung until the primary stopped. `Acquire`
now returns `SlotInvalidatedError` (cause `wal_removed`, the only one goopg records), the walsender sends its DETAIL,
and the SQL decoding functions and `pg_replication_slot_advance` report the same error; the advance used to say
"cannot be advanced", because it checked restart_lsn first. `tmp/inv-probe.sh` compares all of these with a private
PG 18.3. With a PG standby assertion 15 now passes; a goopg standby does not log the DETAIL yet (0078e).

Not done (ledger): ALTER_REPLICATION_SLOT does not check invalidation; the textual `pg_logical_slot_get_changes`
does not exist in goopg, and the binary one is not supported in the select list.

## The walsender in pg_stat_activity (0078c)

019 finds the walsender with `SELECT pid FROM pg_stat_activity WHERE backend_type = 'walsender'` (assertion 17). In PG a
connection whose startup packet asks for replication is a walsender from then on (`am_walsender`, `B_WAL_SENDER`), and
pg_stat_activity shows it with backend_type `walsender`. goopg registered every connection as a client backend. The
row now has:

- backend_type `walsender`, with the same pid as pg_stat_replication and the slot's active_pid;
- datname NULL for a physical walsender (`replication=true` connects to no database) and the database for a logical
  one (`replication=database`);
- state idle before the first replication command (PostgresMain reports `STATE_IDLE` before it reads one), then the
  command text and active while it runs (already done in 0077l);
- NULL, not an empty string, for datname, xact_start, query_start, wait_event_type, wait_event, backend_xid and
  backend_xmin when the registry has no value (`pg_stat_get_activity`); this applies to every backend.

`TestPort_WalsenderActivity` checks the idle row, the row after IDENTIFY_SYSTEM, and the streaming row (pid equal to
pg_stat_replication and active_pid, removed on disconnect) on goopg and PG 18.3; `tmp/wsact-probe.sh` compares the
whole row. The buffer pool's FlushAll guard accepts a walsender caller, since BASE_BACKUP and SQL on a logical
walsender request checkpoints.

Not done (filed as 0078q): the wait events while streaming. PG shows `Activity`/`WalSenderMain` for a caught-up
physical walsender (WalSndLoop) and `Client`/`WalSenderWaitForWal` for a logical one (WalSndWaitForWal); goopg shows
`Client`/`ClientRead`, because the goroutine that reads standby replies runs the connection's read hooks, and nothing
for a logical walsender.

## inactive_since (0078d)

PG keeps `ReplicationSlot.inactive_since` in memory only (slot.c). It is set when a
slot is created (through the release at the end of creation), when it is released,
including the release on the error path when an invalidated slot is refused, and
around `pg_replication_slot_advance`. It is cleared while a process holds the slot.
At startup `RestoreSlotFromDisk` sets it for every slot it loads, each with its own
`GetCurrentTimestamp()`. goopg's `Slot.InactiveSince` follows the same points
(`slotsNow` is the clock, at microsecond precision) and is not written to the state
file. `pg_replication_slots.inactive_since` is a `timestamptz`, NULL while the slot
is active.

The section's `validate_slot_inactive_since` compares the value with
`to_timestamp(0)`. goopg had only the two-argument text form, so the one-argument
`to_timestamp(double precision)` was added as PG's `float8_timestamptz`. As in PG,
the value is shifted to the Postgres epoch before it is scaled and rounded, which
matters for halfway cases such as `to_timestamp(1.0000005)`. It also reports PG's
NaN and range errors.

Known gaps, ledgered and not on the 019 path:
- The planner still types `now()`, `current_timestamp` and the two-argument
  `to_timestamp` as `timestamp`, so they print without an offset.
- A `timestamptz` view cell ignores the session TimeZone.

## A refused START_REPLICATION in the standby log (0078e)

PG's walreceiver raises `could not start WAL streaming: %s` with
`pchomp(PQerrorMessage(conn))` when the primary answers START_REPLICATION with an
error (libpqrcv_startstreaming). The walreceiver has no exception handler, so the
ERROR becomes FATAL. libpq's message (pqBuildErrorMessage3, default verbosity)
carries the primary's severity and message, then its DETAIL, HINT, QUERY and, for
an error, CONTEXT lines. Assertion 15 looks for the invalidation DETAIL there.

goopg's walreceiver now returns a `StartStreamingError` that holds both the old
summary (`Error()`, still matched by the logical receiver's retry rules) and
`pqErrorMessage`. The launcher logs `LogMessage()` at `xlog.LogLevelFatal` in
place of its "dial failed; will retry" warning. Unlike PG, goopg retries in the
same goroutine instead of exiting and being restarted. The logical apply worker
and the other `summariseErrorResponse` users still log only the code and message.

## The walreceiver in pg\_stat\_activity (0078f)

PG's walreceiver is an auxiliary process with a pg\_stat\_activity row
(B\_WAL\_RECEIVER, pgstat\_bestart). A private PG 18.3 standby
(tmp/walrcv-probe.sh) shows these columns:
- pid, the same as in pg\_stat\_wal\_receiver, and backend\_start.
- An empty application\_name and query.
- The wait event Activity/WalReceiverMain.
- NULL in every other column, state and state\_change included (STATE\_UNDEFINED).

The row goes when streaming stops and is gone after a promotion.

goopg's walreceiver now takes the background activity slot `WalReceiverIdx` once
it streams. The row uses the pid it reports in pg\_stat\_wal\_receiver, which is
the server's process id. The receiver releases the slot in `Close`, so the row
lives as long as the `xlog.Receivers` entry. `activity.StateUndefined` gives
state and state\_change as NULL.

The view now returns NULL rather than an empty string for unset datid,
usesysid, usename, client\_addr and client\_port. pg\_stat\_wal\_receiver.pid is
int4, as in PG. `TestPort_WalreceiverActivity` runs the same steps with a PG
standby and a goopg standby of a PG primary.

Still different from PG, and ledgered:
- The registry never fills datid or usesysid, so a client backend shows NULL
  there instead of an oid.
- The checkpointer and other background workers still show state active.
- The walreceiver row appears only once streaming starts. PG's process has its
  row while it connects.
