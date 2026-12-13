# 0149-0080 — Re-port subscription/t/001\_rep\_changes.pl

Status: done (2026-12-01). All 38 assertions pass in all three pairings, three runs in a row.

## Why a re-port

The old `TestPort_Subscription001RepChanges` started no server. It passed hand-built tuples through `PgOutput`,
`DecodeMessage` and `ApplyWorker` in one process, and covered 3 operations.

The faithful port replaced it on 2026-12-01 and kept its name (milestone re-port rule 3). While it was in progress it
was `TestPort_Subscription001RepChangesWire`, gated by `GOOPG_TAP_001`. Before the swap, its SQL, waits, log checks and
expected values were compared with the whole `.pl`.

`TestPort_Subscription001RepChanges` (`internal/testport/subscription_001_rep_changes_test.go`) has all 38 upstream assertions, in order, on one publisher and one subscriber. A failed assertion
does not stop the run; a timeout does, like upstream's `die`. It logs the passed count, and a run that otherwise
passes still fails if it did not reach all 38.

## Assertions passed (of 38)

| pairing | first run | after 0080a | after 0080c | after 0080b | after 0080d | after 0080e | after 0080f | after 0080g | after 0080h | after 0080i | still failing |
|---|---|---|---|---|---|---|---|---|---|---|---|
| all-goopg | 0 | 9 | 9 | 20 | 20 | 20 | 27 | 28 | 37 | 38 | nothing |
| PG 18.3 publisher → goopg subscriber | 0 | 23 | 25 | 25 | 32 | 38 | 38 | 38 | 38 | 38 | nothing |
| goopg publisher → PG 18.3 subscriber | 9 | 9 | 9 | 20 | 20 | 20 | 27 | 28 | 37 | 38 | nothing |

Three runs in a row passed all 114 assertions after 0080i, and three more did so with the final, ungated test.

## 0080a — COPY FROM a table with no columns (done)

`CopyReadAttributesText` and `CopyReadAttributesCSV` (`copyfromparse.c`) both start with a special case for
`max_fields <= 0`. An empty line is a row; anything else is "extra data after last expected column". goopg split the
empty line into one empty field and failed with "row has 1 fields, expected 0", so the table sync of `tab_no_col`
never finished. Both readers now share `decodeZeroColumnCopyRow`. Test: TestCopyFromZeroColumnTable.

## 0080c — the apply worker follows local DDL (done)

PG marks a relation map entry invalid on any relcache change (`logicalrep_relmap_invalidate_cb`). On the next change,
`logicalrep_rel_open` finds the local table by name again and rebuilds the map. goopg kept the table pointer and the
column map until the next Relation message. Tests on the unfixed code showed three failures:

- `DROP COLUMN`: a position past the end of the row. The panic was in the apply goroutine, so the server stopped.
- `DROP` then `ADD`: the column count is unchanged, so a value went to the wrong column. It failed only because the
  types differed. With matching types it would have been stored there without an error.
- A dropped and re-created table: the row was written through the old catalog entry and lost without an error.

goopg has no relcache callback for this, so `openRel` looks the name up for every INSERT, UPDATE, DELETE and
TRUNCATE. `columnMapValid` checks the cached map against the live columns before each use. Names are unique, so
comparing each mapped name and the column count is enough. Together they cost 54, 89 and 253 ns for 4, 16 and 64
columns, with no allocations. Test: TestApplyWorkerFollowsLocalDDL.

Not covered: PG also holds a table lock from `logicalrep_rel_open` to the end of the transaction. The apply worker
takes none, so DDL running at the same time as a change can still race with it. That comes from reading the code and
has not been reproduced (M0149-0110).

## 0080b — the logical walsender reads flushed WAL from the segment files (done)

001 polls `pg_stat_io` for walsender reads of object `wal`. A goopg publisher never reported any, and that was a
correct count for a small workload: the decoder took its WAL from the sender ring (16 MB by default) or the WAL
buffer, and read the file only when both missed. Counting those memory copies would have passed the poll with numbers
that do not describe any read.

PG's logical walsender never uses the WAL buffers. `logical_read_xlog_page` waits for the flush position
(`WalSndWaitForWal`), then reads one page from the segment file with `WALRead`, which counts the read. goopg also had
no flush limit, so it could send a transaction that a publisher crash would then lose.

`RecordIterator.SetFlushedPageReads` ports this, and the logical walsender turns it on:

- Nothing past `FlushedLSN` is returned.
- Pages come from the segment files. Each `pread` is passed to `executor.CountWALSenderRead`.
- The last two pages are kept. The check for an overwritten continuation looks at the next page's header before the
  record is read, and with a one-page cache 13 pages took 37 reads. With two it takes 13. A record spanning three or
  more pages can still read its pages twice.
- A timeline change, or a flush position that moves back, drops the cached pages.
- `Writer.notifyFlush` wakes the decoder after each flush. These iterators no longer wake on appends, because an
  append alone gives them nothing new to read.

Test: TestRecordIteratorFlushedPageReads, which runs with the ring and the WAL buffer on.

Remaining differences: PG's walsender flushes its statistics at most once a second, while goopg's counts show at once.
`read_time` is not recorded. On a standby, PG stops at the replay position and goopg at the flush position. The
physical walsender and the SQL decoding functions are unchanged (M0149-0111).

## 0080f — external TOAST values from a goopg publisher (done)

A row with a large value holds only a pointer. The value is in chunks: rows that the same transaction inserts into the
table's TOAST relation before the row itself. goopg decoded the chunks, dropped them as changes of an unknown table,
and then failed on the pointer. Every reconnect met the same record, so replication on that slot stopped for good.

`internal/access/transam/xlog/toast_decode.go` ports `ReorderBufferToast*`:

- **Collecting.** Every replay path (commit, stream segment, streamed commit, prepare) used `foldChanges`. They now
  use `txn.replay`, which moves the chunks into a `toastSet`, gives the rows a reference to it, and then folds.
  Removing the chunks first keeps a DELETE next to its INSERT when chunks were logged between them.
- **Rebuilding.** pgoutput looks a pointer up by TOAST relation and value ID. It checks the number, order and total
  size of the chunks, so an incomplete value is an error and is never sent short. Then it decompresses the value if
  needed. `bytea` goes out as hex.
- **Unchanged values.** An UPDATE pointer without chunks goes out as `u`.
- **Dropping.** PG clears its hash after each row, except inside a multi-insert. goopg logs batches row by row, with
  the chunks of several rows first. So a value is dropped when its own row has been handled, whether or not the row
  was published. A later change of that row in the same transaction sends `u`, as in PG.
- **Streaming.** The set belongs to the transaction, so a segment can end between a value's chunks and its row, and
  `mergeChild` merges a subtransaction's set. Chunks alone never produce a segment. `takeStreamable` holds back a
  DELETE that is followed only by chunks.

PG logs old tuples with their values inline (`toast_flatten_tuple`); goopg logs the pointers. In a key-only old tuple,
an out-of-line column outside the key is now NULL, as in PG. It used to be an error, so deleting such a row stopped
replication. These stay errors, because anything else would lose data without a trace:

- an out-of-line value in a `REPLICA IDENTITY FULL` old row or in an old key, and an unchanged out-of-line identity
  column in an UPDATE. With `u`, the subscriber would find no row, and a row filter would test NULL (M0149-0118).
- an INSERT without chunks, because a subscriber stores `u` as NULL. An UPDATE that a row filter turns into an INSERT
  does send `u`, as in PG.

Tests: `toast_decode_test.go` runs the real decoder and pgoutput together. It covers value types, batched order,
streaming after every change, subtransactions, unpublished rows, old tuples and each error. With a real PG 18.3
subscriber, all 10 checksum comparisons matched, including COPY, savepoints, two-phase and a publisher restart.
Streaming was checked on the wire with `pg_recvlogical` while the transaction was still open.

## 0080g — log\_statement\_stats (done)

`internal/postmaster/statement_usage.go` ports `ResetUsage` and `ShowUsage`. The behaviour was recorded from a private
PG 18.3 server, and goopg gave the same answers to the same questions:

- A simple query logs `QUERY STATISTICS`, even when it is empty. `COPY FROM STDIN` logs once, when its data ends.
- Parse, Bind and Execute log `PARSE MESSAGE`, `BIND MESSAGE` and `EXECUTE MESSAGE STATISTICS`. Executing an empty
  statement logs nothing (from `postgres.c`; not part of the comparison).
- A message that fails logs nothing.
- A message uses the setting it started with, so the statement that turns the setting off is logged and the one that
  turns it on is not.
- A non-superuser needs `SET` privilege on the parameter. Without it, `SET` fails, and a startup option refuses the
  connection with `FATAL: permission denied to set parameter "log_statement_stats"`.

The one difference is the conflict with `log_parser_stats`, `log_planner_stats` and `log_executor_stats`, which goopg
does not have.

**Limit.** PG's figures are for one backend process. goopg runs every session in one process, and a session is not
tied to a thread. So everything except the elapsed time includes other sessions' work.

### The superuser check

The test sets the parameter through the connection's `options`, so the permission check had to work there. For a
direct login, neither path checked anything:

- `SetStartup` had no check. It now has one, and the hook is installed before the options are applied, because an
  uninstalled hook allows everything.
- `SET` read `connTx.NonSuperuserRole`. An empty value means "superuser", and a login never fills it. `settingsRole`
  now uses the session user when no other role is set, and a role the catalog does not know is not a superuser.

This covers every superuser-only parameter. Other checks read the same empty field: a directly logged-in
non-superuser can read any table. That is older than this task, needs its own task and is filed as M0149-0119.

Tests: TestFormatUsage, TestShowUsageUsesTheStartingSetting, TestSettingsRole, TestSetStartupPrivilege.

TestApplyLauncherStopAllOnShutdown had been flaky since 0080e, because it took a registered worker for a running one.
It now waits until the workers have started.

## 0080h — REPLICA IDENTITY is lost at a restart (open)

`relreplident` goes from `f` to `d` when goopg restarts. 001 restarts the publisher and then deletes from `tab_ins`,
which goopg refuses because the table no longer has a replica identity.

## 0080d — ALTER SUBSCRIPTION … CONNECTION (done)

It parsed to `CompatNoopStmt`, so the client was told it worked and nothing changed.

- **Command.** `execAlterSubscriptionConnection` checks the conninfo, writes `subconninfo` and wakes the launcher.
- **Worker restart.** `remoteParamsChanged` ports the comparison in `maybe_reread_subscription`: conninfo, slot name,
  binary, streaming, origin, owner and publications. The launcher used to compare three of these. PG also compares
  the name, which keys goopg's worker map, and `password_required`, which goopg does not model.
- **One conninfo parser.** `ParseConninfo` ports `conninfo_parse`. The DDL check and the workers both use it. The
  workers used to split on spaces, which broke quoted values.
- **Startup options.** As in `libpqrcv_connect`, the conninfo's `options` come first, followed by
  `-c datestyle=ISO -c intervalstyle=postgres -c extra_float_digits=3`, so PG's settings win.
- **Secure search path.** Each connection then runs `SELECT pg_catalog.set_config('search_path', '', false);`. 001
  depends on it: replication commands do not go through `exec_simple_query`, so this is the query that makes a PG
  publisher log `QUERY STATISTICS`.
- **Qualified names.** With that empty path, table sync failed for every table in `public`, because goopg sent the
  local name with no schema. `publisherRelName` now sends the publisher's schema and name, as `copy_table` does.
  Before, the publisher's own `search_path` decided which table was copied.
- **Table sync retries** read the current conninfo, so they follow a CONNECTION change.

Tests: TestParseAlterSubscriptionConnection, TestAlterSubscriptionConnection, TestParseConninfoValues,
TestApplyLauncherRestartsOnParameterChange, TestPublisherConnSendsDatabase, TestPublisherRelName.

goopg does not implement `log_statement_stats`. The goopg-publisher pairings will need it at that assertion, but they
stop earlier, at 0080f.

One run crashed the goopg publisher with `slice bounds out of range [44:39]`. The cause is unknown and the crash has
not been reproduced (M0149-0113). The port now logs the whole panic stack.

## 0080e — ALTER SUBSCRIPTION … RENAME TO (done)

It parsed to `CompatNoopStmt`. `RenameSubscription` now changes the registry entry's name, the `pg_subscription` row is
rewritten under the same OID, and the launcher restarts the worker under the new name. The slot keeps its name.

### Subscription state is keyed by OID

PG's workers hold a `subid`, and `pg_subscription_rel` is keyed by `srsubid`. goopg used the name for both. Changing
only the registry key would have left three failure modes until the worker restarted. They come from reading the code:

- **Lost rows.** `shouldApplyChangesForRel` skips a table it finds no row for, and the commit is still confirmed, so
  the publisher never sends those changes again.
- **Wrong owner.** `applySubscriptionOwner` falls back to the bootstrap superuser.
- **Duplicate copy.** `RunTableSync` commits its rows before it records the state. If that update fails, the retry
  copies every row again.

Stopping the worker first was rejected. The rename would have to wait for it, and the worker can be waiting for a lock
that the renaming session holds. Instead, `subRels`, `ApplyWorker.subOID`, `TableSyncConfig.SubOID`, the retry timers
and the launcher's worker map all use the OID. The `PubSub` sync-state functions take a `uint32`, so the compiler found
every production caller. `remoteParamsChanged` now compares the name as well, as PG does.

`StopWorker` also waited forever for a worker that was removed before it started. `runWorker` now always closes `done`.

### Permissions

While the command did nothing, its missing permission check had no effect. The `subscription` regress case exposed it:
a non-owner's rename succeeded, and the case went from 119 to 130 mismatch lines. The rename now makes the checks in
`AlterObjectRename_internal`: the owner's privileges, then `CREATE` on the database (`databasePrivHeld`, shared with
`has_database_privilege`), both before the new name is checked. The case is now at 118.

`CONNECTION` had the same gap: 0080d made it effective without an ownership check. Both commands now use
`checkSubscriptionOwner`. The other subscription commands, and `DROP`, still have no check (M0149-0116).

Tests: TestRenameSubscription, TestParseAlterSubscriptionRename, TestAlterSubscriptionRename,
TestAlterSubscriptionRenamePermission, TestApplyWorkerKeepsApplyingAfterRename, TestRunTableSyncSurvivesRename,
TestApplyLauncherRestartsOnParameterChange, TestApplyLauncherNameSwap, TestApplyLauncherStopBeforeStart. The
permission rules were also checked through real sessions in two databases. With two servers, replication continued
after a rename and after a subscriber restart.

## 0080h — the replica identity and the indexes survive a restart (done)

Two bugs, both reproduced before the fix:

- The startup reload never read `pg_class.relreplident` or `pg_index.indisreplident`. ALTER TABLE had written both, but
  every identity came back as DEFAULT. `DecodePGClassPhysicalRow` and `DecodePGIndexPhysicalRow` now decode them, and
  the table and index loaders restore them.
- `resyncIndexHeapRow` removed the old `pg_index` row from the session's database and always wrote the new one to the
  default database. CREATE INDEX runs this function, so **in any other database every index it made, unique ones
  included, was gone after a clean restart**. It dates from 29daeb725 (2026-08-04). The new row now goes to the same
  database as the old one. Indexes already lost this way do not come back and have to be created again.

Test: TestPort_ReplicaIdentitySurvivesRestart (durable harness). In the default database and another one, it covers
FULL, NOTHING, DEFAULT and USING INDEX, with a switch between two indexes, a plain index and a refused duplicate key.
It checks after two clean restarts and after a kill that follows more changes.

Not covered: after a rolled-back ALTER, the value in memory stays changed until a restart (M0149-0121). A running
standby does not refresh tables it already knows; that comes from reading the code and was not tested.

## 0080i — empty transactions are not sent (done)

The missing DEBUG1 line was a symptom. A goopg publisher sent BEGIN and COMMIT for every transaction, even when nothing
in between was published, so adding only the line would have logged something untrue. `PgOutput` now works like
`pgoutput.c`:

- `Begin` only remembers the transaction (`pgoTxn`, PG's `PGOutputTxnData`). `sendBegin` sends the BEGIN before the
  first row change, TRUNCATE or transactional message that goes out. `Commit` logs the line and sends nothing if no
  BEGIN went out. Streamed and two-phase transactions have no `pgoTxn`, so they are never held back.
- A DELETE without an old tuple is not sent. goopg sent a `K` tuple with no columns, which would also have made the
  transaction count as non-empty.
- `SetSkippedHook` is `OutputPluginUpdateProgress(skipped_xact)`. Under synchronous replication, the walsender sends a
  keepalive with the commit's end (`WalSndUpdateProgress`), so the committing session does not wait for the 200 ms
  keepalive check. Unpublished inserts took about 5 ms with a synchronous PG 18.3 subscriber and 10 ms with a goopg one.
- `pg_logical_slot_*_binary_changes` had its own copy of the rule. It now uses the plugin's, and a BEGIN row has the LSN
  of the change that caused it. That matched a private PG 18.3 server for inserts and messages.
- The plugin logs to the server's logger. `log_min_messages` has no effect on a plain `slog.Debug`, because the server
  never installs its logger as the `slog` default.

Tests: TestPgOutputSkipsEmptyTransactions and TestSQLChangesEmptyTransaction. The synchronous replication times come
from `tmp/skip-probe.sh` and `tmp/skip2-probe.sh`; no automated test covers that keepalive.
