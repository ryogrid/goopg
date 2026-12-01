# 0149-0083 — Re-port recovery/t/038\_save\_logical\_slots\_shutdown.pl

Status: in progress. 6/6 (1 run); 0083a is done. The close-out is open.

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

That is 6 of 6, up from 4. In the first run, assertion 2 never ran with a goopg publisher. The close-out still needs
3 runs in a row, the comparison with the `.pl`, and the shortcut replaced.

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

Assertion 2 passed as soon as it could run, so the shutdown checkpoint already saved the right position.

Tests: TestSQLDecodingStart, which fails without the start point. The walsender's line is tested by 038.

## Slot state files

No 038 assertion reads `pg_replslot/<slot>/state`, but the task asks for it to be checked against contract C2. On goopg
(918849a14) and a private PG 18.3 (`tmp/slotfile-probe.sh`, `tmp/slotkind-probe.sh`):

| | PG 18.3 | goopg |
|---|---|---|
| database OID of a logical slot | 5 (the database) | 0 |
| file size, slot made with SQL | 200 | 200 |
| file size, slot made with CREATE\_REPLICATION\_SLOT | 200 | 264 (the database name is added) |
| slot made with SQL, after a clean restart | logical | **physical**, so it cannot be decoded |
| slot made with CREATE\_REPLICATION\_SLOT, after a clean restart | logical | logical |

The magic number, version and length are the same. PG treats a slot as physical when its database OID is 0
(`SlotIsPhysical`), but no PG server was started on goopg's files. These are filed as M0149-0125 (the file format) and
M0149-0126 (S2, the slot that changes kind). Neither was worked here. Whether 0083 can close while 0125 is open is for
the owner to decide.
