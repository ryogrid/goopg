# M0149-0037 — Port recovery/t/044\_invalidate\_inactive\_slots.pl

044 sets `idle_replication_slot_timeout`, attaches the `slot-timeout-inval`
injection point and runs CHECKPOINT. An idle physical slot and an idle
logical slot are invalidated:
- the log says `invalidating obsolete replication slot "…"`;
- `pg_replication_slots.invalidation_reason` is `idle_timeout`;
- acquiring the logical slot fails with `can no longer access replication
  slot "logical_slot"`.

The injection\_points extension (M0149-0037a's shared prerequisite) already
existed from M0149-0079a. What was missing is the idle-timeout cause itself.

## Implementation (2026-12-10)

- **GUC.** `idle_replication_slot_timeout` (seconds, SIGHUP, default 0) is
  registered (defaults.go, postgresql.conf.sample) and read into
  `KeepSettings.IdleSlotTimeoutSec` at startup.
- **Invalidation.** `Slots.InvalidateIdle` is InvalidateObsoleteReplicationSlots
  with RS\_INVAL\_IDLE\_TIMEOUT. It applies CanInvalidateIdleSlot:
  - the timeout is set, the slot reserves WAL, and it is not in use and has
    an inactive\_since;
  - the slot has been idle longer than the timeout, or the
    `slot-timeout-inval` point is attached (`injection.Attached`; idle since
    the beginning of time).

  Only RS\_INVAL\_WAL\_REMOVED clears restart\_lsn, so an idle\_timeout
  invalidation keeps it. The checkpoint's retention pass runs it after the
  WAL-removed pass and logs ReportSlotInvalidation's text:
  `invalidating obsolete replication slot "s"`, DETAIL
  `The slot's idle time of Ns exceeds the configured "idle_replication_slot_timeout" duration of Ms.`,
  HINT `You might need to increase "idle_replication_slot_timeout".`.
- **Cause.** `Slot.InvalidationCause` ("wal\_removed", "idle\_timeout") is
  written to the state file as PG's ReplicationSlotInvalidationCause value
  (RS\_INVAL\_IDLE\_TIMEOUT = 8) and read back. The acquire error's DETAIL
  names it.
- **pg\_replication\_slots** gains PG 17+'s last four columns:
  - `conflicting`: NULL for a physical slot; for a logical slot, true for
    rows\_removed / wal\_level\_insufficient;
  - `invalidation_reason`;
  - `failover` and `synced`: false.

## Result

`TestPort_Recovery044InvalidateInactiveSlots` passes on goopg and on the
PG 18.3 reference node (pg183-inj). It is promoted to `port` /
pass-required.

Ledgered:
- the timeout is read at startup, not on SIGHUP;
- a walsender holding a slot being invalidated is not terminated;
- the rows\_removed and wal\_level\_insufficient causes are never raised.
