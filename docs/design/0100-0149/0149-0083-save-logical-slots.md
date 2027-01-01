# 0149-0083 — Re-port recovery/t/038\_save\_logical\_slots\_shutdown.pl

Status: done (2026-12-19). The owner un-held the close-out (2026-12-12). The faithful port took the
`TestPort_Recovery038SaveLogicalSlots` name, the offline-slot shortcut is deleted, the GOOPG\_TAP\_038 gate is gone,
and row R-038 names the new test and its pairings. Before the swap the port was checked step by step against the
.pl (same steps and both assertions, in order); it then passed 3 runs in a row, 2/2 in each pairing.

## Why a re-port

`TestPort_Recovery038SaveLogicalSlots` makes a logical slot offline through the Go API, then checks that it is still
listed after a clean restart. It has no subscriber and never compares the slot's position with the control file, which
is what upstream tests. Its comment also says that slot files are JSON, which is out of date. It stays the must-pass
function, and its inventory row stays `port`, until the faithful port passes and replaces it (milestone re-port rules 2
and 3).

`TestPort_Recovery038SaveLogicalSlotsWire` (`internal/testport/recovery_038_save_logical_slots_test.go`, gated by
`GOOPG_TAP_038`) runs a real publisher and subscriber, and makes both upstream assertions in order. The goopg nodes use
the durable settings (`SyncInit` and `SyncRuntime`). PG's own `pg_controldata` reads the publisher's control file,
whichever server wrote it. A failed assertion does not stop the run; a timeout does, like upstream's `die`.

## Assertion map

| # | assertion | what it exercises |
|---|---|---|
| 1 | the initial copy is done (5 rows) | table sync from the publisher |
| 2 | the slot's `confirmed_flush` is the latest checkpoint location | the shutdown checkpoint saves the slot |

Between them, the publisher restarts. The test then waits for its log to say "Streaming transactions committing after
X/X, reading WAL from X/X." The first position is the slot's `confirmed_flush` that assertion 2 compares with "Latest
checkpoint location". Before the insert, `advance_wal(1)` starts a new WAL segment, so that the shutdown checkpoint
record does not fall into a new page.

## Assertions passed (of 2)

| pairing | first run | after 0083a |
|---|---|---|
| all-goopg | 1, stopped at the wait for the log line | 2, complete (1 run) |
| PG 18.3 publisher → goopg subscriber | 2, complete | 2, complete (1 run) |
| goopg publisher → PG 18.3 subscriber | 1, stopped at the wait for the log line | 2, complete (1 run) |

That is 6 of 6, up from 4, but assertion 2 failed sometimes until 0083b. In the first run, assertion 2 never ran
with a goopg publisher. The close-out still needs 3 runs of the final test in a row, the comparison with the `.pl`, and the
shortcut replaced.

## 0083a — the publisher logs where decoding starts (done)

The last step of `CreateDecodingContext` (`logical.c`), once the output plugin has accepted its options, is to log
`starting logical decoding for slot "..."`. Its DETAIL gives the slot's `confirmed_flush` and `restart_lsn`.
`logDecodingStart` does this for logical walsenders and for the SQL decoding functions. The caller holds the slot, so
the positions cannot change. A start refused because of its options logs nothing. The walsender also logs
`X/X has been already streamed, forwarding to X/X`, which comes from the same PG function.

**The SQL functions had no start point.** They read from `restart_lsn` and returned everything, so when
`confirmed_flush` was ahead of it, they returned confirmed transactions again, and the new message would have been
false. They now set `SetSkipThrough(confirmed_flush)`, as the walsender already did.

`tmp/decstart-probe.sh` compares goopg with a private PG 18.3: SQL peek and get, streaming, a slot whose
`confirmed_flush` is ahead of its `restart_lsn`, an old start point and a bad option. The log text, positions and timing
are the same, and so are all the row counts except one. If a transaction is open while `get` runs, its changes are lost,
because goopg moves `restart_lsn` past its first record. The build before this change (41da664ac) does the same, so it
is filed as M0149-0127 (S2) and was not worked here.

Assertion 2 passed the first time it could run. That was one run, and it was not enough: it failed sometimes (0083b, fixed).

Tests: TestSQLDecodingStart, which fails without the start point. The walsender's line is tested by 038.

## Slot state files — M0149-0125 (done)

No 038 assertion reads `pg_replslot/<slot>/state`, but 038 is about saving these files, contract C2 names them, and 0083
lists a byte-identical file as a prerequisite. So under the milestone's rules this is a child of 0083, not a question
for the owner. The proof comes from a PG node (`tmp/slotpg-probe.sh`): started on a copy of goopg's data directory,
PG 18.3 saw every logical slot as physical and refused to decode it. PG decides that from the database OID
(`SlotIsLogical`, `slot.h`), and goopg always wrote 0.

| | PG 18.3 | goopg before | goopg now |
|---|---|---|---|
| database OID of a logical slot | `pg_database.oid` | 0 | `pg_database.oid` |
| file size | 200 | 264 with CREATE\_REPLICATION\_SLOT | 200 |
| slot made with SQL, after a restart | logical | physical (M0149-0126) | logical |
| logical slot without a database connection | error 55000 | made in `postgres` | error 55000 |

- **One source:** the OID. The kind comes from it when a file is read. `datoid` and `database` in the view come from it
  too, so a renamed database shows its new name. `DatabaseDisplayOIDByName` returns the `pg_database` OID, because
  goopg's namespace OID for `template1` is different.
- **Every creator:** `CREATE_REPLICATION_SLOT` and `pg_create_logical_replication_slot` both use
  `CreateLogical(name, plugin, dbOID, lsn)`. The SQL function used to save neither a plugin nor a database. `Create` now
  makes only physical slots.
- **Files from older builds:** OID 0, with the name after PG's 200 bytes. `ResolveLegacyDatabases` converts them at
  startup, after the databases are loaded and before anything can save a slot, because a saved file has no name. A slot
  whose database is gone stays logical and is logged. A slot that an older build made with SQL has neither a name nor a
  plugin, so it stays physical and must be made again.

**What PG still cannot do:** it accepts the slots, but returns none of goopg's changes. PG logs a `RUNNING_XACTS` record
when it creates a slot, and its decoding needs one to start. goopg does not log it (M0149-0129, `tmp/slotwal-probe.sh`).
TestPort_LogicalSlotFilesOnPG therefore checks that PG sees logical slots and can decode them without an error, not what
it returns. It fails with the old format. goopg was not started on a PG data directory that has a logical slot.

The comparison (`tmp/slotdb-probe.sh`) also found that a renamed database gets its old name back after a restart
(M0149-0128).

Tests: TestLogicalSlotStateFile, TestLegacyLogicalSlotFile (the old file is built byte by byte),
TestReplicationCreateLogicalSlotNeedsDatabase, the slot view test and TestPort_LogicalSlotFilesOnPG.

## 0083b — a confirmation during shutdown was saved too late (done)

038 failed in 1 of 10 all-goopg runs: the saved `confirmed_flush` was 0/2000708, the end of the shutdown checkpoint
record, not its start, 0/2000690. Walsenders stay connected to send that record, the subscriber can confirm it, and goopg
saves a slot on every confirmation. A temporary 1-second delay after the checkpoint proved it. Without the fix,
assertion 2 failed in 6 of 6 pairing runs, in **both** goopg-publisher pairings. With the fix and the same delay, 6 of 6
passed.

**Fix:** before it writes its record, the shutdown checkpoint calls `Slots.LimitSavedLSNs` with the record's position.
From then on, a logical slot is never saved with `confirmed_flush` or `restart_lsn` past it. The values in memory are
not limited, and an online checkpoint sets no limit.

**This is not PG's mechanism.** In PG, `LogicalConfirmReceivedLocation` changes only memory unless `restart_lsn` or
`catalog_xmin` moves. `CheckPointReplicationSlots`, in `CheckPointGuts`, saves the slots before the checkpoint record is
written. PG can lose a confirmation because its subscribers keep their own origin progress. A goopg subscriber does not:
a new apply worker starts from position 0, so only the publisher's saved position stops it from applying a transaction
again. With PG's delayed saves, a publisher crash and a subscriber restart could cause a second apply. That comes from
reading the code; no crash test was run. So goopg still saves every confirmation, up to the limit. Nothing decodable
follows the limit, because the regular backends have gone, so no transaction's confirmation is lost. If a subscriber
confirms a transaction after the checkpoint, goopg saves a later position than PG would. PG's rules, including WAL
retention by `last_saved_restart_lsn`, need M0149-0056d first.

After the fix, 038 passed 20 of 20 runs with no delay: all 60 pairing runs were 2/2.

Test: TestShutdownCheckpointLimitsSavedSlots. It checks that the limit is set before the record is written, that a
confirmation past it is not saved, and that a late one below it is. It fails without the limit.

## Lazy saves of confirmations \(2027\-01\-02, AI\-20270102\-000001\-005\)

M0149\-0056d gave goopg subscribers durable origin progress, so the reason above for saving every confirmation is
gone. `Slots.AdvanceLogicalFeedback` now follows `LogicalConfirmReceivedLocation`:

- A confirmation that moves only `confirmed_flush_lsn` changes memory and sets the slot's `dirty` flag.
- A move of `restart_lsn` or `catalog_xmin` is saved at once, as before.
- Every checkpoint calls `Slots.SaveDirty` \(`Checkpointer.SetSaveSlotsFn`, the `CheckPointReplicationSlots` step of
  `CheckPointGuts`\); the shutdown checkpoint calls it after `LimitSavedLSNs`, so the limit above still holds.

Why it mattered: while no transaction is pending, a PG apply worker reports flush = its receive position
\(`get_flush_position`\), so during a streamed transaction every reply moved `confirmed_flush_lsn`. With fsync on, one
slot save per reply held a PG subscriber's catch\-up back by tens of seconds \(32 s → 0\.3 s by hand;
TestPort\_Subscription015Stream goopg\-publisher\-pg18\-subscriber 310 s → 9 s\).

Still not ported \(ledger\): `last_saved_confirmed_flush` / `last_saved_restart_lsn`, the restartpoint's call of
`CheckPointReplicationSlots`, and the decoder commit path and physical feedback \(`AdvanceConfirmedFlushLSN`\), which
still save on every change. Test: TestConfirmationSavedAtCheckpoint.
