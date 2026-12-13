# 0149\-0006 — recovery/t/018\_wal\_optimize.pl: crash recovery after WAL\-skipping operations

Status: in progress \(2026\-11\-23\). TestPort\_Recovery018WalOptimize passes 40/42 assertions, 20/21 at each
wal\_level. Only check\_orphan\_relfilenodes fails. The test is listed in ci/batch/expected\-failures.csv.

## The test

It runs one sequence at wal\_level = minimal and again at replica, each step followed by a crash and a check:

- SET TABLESPACE;
- TRUNCATE alone, with INSERT, with COPY, with triggers, and with PREPARE TRANSACTION;
- savepoints around SET TABLESPACE, rolled back, released and nested;
- a hint\-bit case on a unique index after ROLLBACK TO;
- triggers firing during COPY.

At the end it checks that every file under base/<db> is a pg\_class relation, and the reverse.

## Fixes \(each named by a failing assertion or a startup failure\)

- **GUCs.** `wal_log_hints` \(bool, postmaster\) and `wal_skip_threshold` \(kB, user\) are registered with PG's
  defaults. goopg WAL\-logs every relation change at every wal\_level and never skips WAL, so minimal behaves like
  replica.
- **COPY DELIMITER.** The text reader split on tab whatever DELIMITER said, in every syntax and both from a file and
  from STDIN.
  - `DecodeCopyTextRowDelim` splits on the option.
  - The writer, its sibling, uses `EncodeCopyTextRowDelim`: it separates fields with the delimiter, escapes the
    delimiter inside values \(CopyAttributeOutText\) and writes the NULL string. Verified byte for byte against PG.
- **Subtransactions in commit and abort records.** Commit records listed no subxacts, so a subtransaction's writes
  had no committed status after a crash. Catalog rows written by an ALTER inside a released savepoint vanished.
  - `Manager.SubxidsOf` now feeds XACT\\_XINFO\\_HAS\\_SUBXACTS: the commit lists the committed children, the abort
    all of them.
  - ROLLBACK TO writes an abort record for the subtransaction and stamps it aborted in clog
    \(RecordTransactionAbort with isSubXact\).
- **Aborted subtransactions after a restart.** The rolled\\-back set lived in memory, but the parent links persist, so
  a rolled\\-back subxid resolved to its committed parent and its rows came back. `Manager.IsAborted` now also trusts
  clog, as TransactionIdDidCommit does.
- **Catalog row stamps inside a savepoint.** `stampCatalogRowsTuple` stamped the superseded row with the top\\-level
  xid while the new version carried the subxid. A ROLLBACK TO therefore left the old row deleted by a committed
  transaction, and the table disappeared after a restart.
  - It now stamps with `effectiveWriterXID`.
  - It no longer sets HEAP\\_XMAX\\_COMMITTED for a subtransaction's stamp, since PG trusts hint bits.
- **Unique checks after ROLLBACK TO.** `isLiveForUniqueCheck` treated a row inserted by our own rolled\\-back
  subtransaction as live, so re\\-inserting the key failed with 23505. A delete by a rolled\\-back subtransaction now
  leaves the row live; a delete by our own live subtransaction removes it.
- **PL/pgSQL `NEW.col` substitution** matched `NEW.id` inside `NEW.id2`. `replaceRecordRef` now requires identifier
  boundaries.
- **SET TABLESPACE is transactional.**
  - The old file is removed at commit and listed in the commit record.
  - A ROLLBACK, or a ROLLBACK TO the savepoint that made the move, restores the tablespace in memory and removes the
    copy \\(`deferTablespaceMove`, `BasicSession.RecordSavepointUndo`\\).
- **`pg_relation_filepath` / `pg_relation_filenode` for system relations.** They returned NULL for every seeded
  relation; they now read its pg\\_class seed row \\(`catalog.SeedRelationStorage`\\).

## Orphan check: fixed in slice 2

- **`base/<db>/0`.** The planner's relation sizer called `pool.NBlocks` with relfilenode 0 for a function scan, and the
  smgr open \(O\_CREATE\) created the file. `SetRelationSizer` now returns "unknown" for RelOid 0.
- **Shared-catalog indexes under base/<db>.** The per-database index loop wrote 2697, 2698, 6114 and 6115 into every
  database directory. It now skips every OID in the global relmap \(`isSharedRelOID`\).
- **Stale placeholder heaps.** 2614, 3765, 3768, 6003, 6101, 6137 and 9400 were removed from
  `mappedLocalCatalogPlaceholderOIDs`; none is a relfilenode PG 18 keeps in base/<db>. A fresh goopg base/5 now holds
  exactly PG's 224 files, and PG 18.3 still cold\-starts on the directory \(014/034/036/037 pass\).
- **TOAST heaps at CREATE TABLE.** `createToastStorage` creates the empty TOAST heap file with the table, as PG's
  `heap_create` does, and DROP TABLE removes it. It is skipped for temporary tables \(see below\).

## Temporary relations: slice 3 \(M0149-0006a\)

- **File names.** A temporary relation's forks are named `t<backend>_<relfilenode>[_<fork>]`, as `relpathbackend`
  \(common/relpath.c\) names them. The storage manager keeps a temp\-relation map \(`Manager.SetRelTemp`\) that
  `relPath` / `RelPath` consult; `Pool.SetRelTemp` also marks the relation as written without WAL, since
  `RelationNeedsWAL` is false for RELPERSISTENCE\_TEMP. The backend number is the session id of the table's
  temp\-owner token, the number its `pg_temp_<id>` namespace carries.
- **Registration before the first open.** The manager caches open files by RelFileNode, so the mark must precede the
  first open. CREATE TABLE creates the main\-fork file before the table is marked temporary; `adoptTempStorage`
  removes that empty file and recreates it under the temp name. The TOAST heap \(`createToastStorage`\) and btree
  indexes \(`markIndexUnlogged`\) are marked before their files are created.
- **Startup sweep.** `storage.RemovePgTempRelationFiles` ports the relation\-file half of RemovePgTempFiles
  \(storage/file/fd.c\), with `looksLikeTempRelName` = `looks_like_temp_rel_name`. It runs on every startup before redo,
  over base/<db> and every pg\_tblspc/<oid>/<version>/<db>.
- **pg\_relation\_filepath** now reports the temp name.

## Remaining: check\_orphan\_relfilenodes

Only `base/5/9410` is still an orphan, at both wal\_levels. It is the goopg\-private relation\-stats sidecar
\(`catalog.GoopgRelStatsRelationId`\), stored in base/<db> under owner waiver M0125-0029; moving it is owner\-gated
\(M0149-0006b\).

## Not yet ported \(filed\)

- PG removes a temporary relation's files when its backend exits \(RemoveTempRelations at backend exit\); goopg keeps
  them until the next startup.
- Only btree indexes are marked temporary; hash, GiST, GIN, SP\-GiST and BRIN indexes on a temporary table, and
  temporary sequences, still get permanent names and WAL.
- `pg_relation_filepath` reports `base/<db>/<n>` for shared catalogs such as pg\_database, where PG reports
  `global/<n>`. This predates the slice.

## M0149-0104: volatile target entries beside a set-returning function

018 creates `ins_trunc`, `trunc_copy` and `spc_abort` with
`INSERT … VALUES (DEFAULT, generate_series(1, N))` on a serial primary key.
goopg's ProjectSet (`openSelectSrfMode`, operators_project_set.go) evaluated
the non-SRF target entries, here the serial column's `nextval()` default,
once per input row and copied the value into every expanded row. The second
row therefore raised 23505 and `safe_psql` aborted the test.

PG's ExecProjectSRF (nodeProjectSet.c) evaluates every non-SRF entry once
per output row. goopg now re-evaluates them for each output row after the
first. A plain `SELECT nextval('s'), generate_series(1,3)` had the same bug
and now gives 1, 2, 3.

Residue (ledgered): goopg materialises each SRF's whole result before
emitting rows. Side effects therefore happen in a different order than PG's
row-by-row interleaving of SRF and non-SRF entries. Results are identical
unless an SRF and a volatile entry share a side channel.

## M0149-0006b — the relation-size sidecar leaves base/<db> (2026-12-10, port complete)

The last two 018 assertions (`check_orphan_relfilenodes` at both wal\_levels) listed `base/5/9410`. That file is
goopg's private relation-size sidecar, which holds reltuples, relpages and relallvisible because goopg renders
`pg_class` virtually. It has no `pg_class` row. The owner lifted the M0125-0029 waiver on 2026-12-10, and the sidecar
now lives outside `base/`:

- `storage.relDir` maps relation 9410 of any database to `pg_goopg_relstats/<db>/`, in every tablespace
  configuration, so the buffer pool, WAL replay and the startup reader are unchanged. Its WAL records still name
  `{db, 9410}`.
- `storage.MigrateGoopgRelStatsSidecar` runs at startup before the storage manager opens anything, and before WAL
  replay can recreate the file. It moves an older cluster's `base/<db>/9410[_fsm|_vm]`, or the copy in the
  database's tablespace directory. If the new file already exists, the stale old one is removed.
- CREATE DATABASE (`initdb.CopyDatabaseDirectory`) and its `XLOG_DBASE_CREATE_FILE_COPY` redo copy the sidecar
  with the database. DROP DATABASE (`initdb.RemovePerDatabaseScaffolding`) and `XLOG_DBASE_DROP` redo remove it.
  Base backups walk the whole data directory, so they include it.
- Movement: tap 018 40/42 → 42/42 at both wal\_levels. The inventory row R-018 is `port`, and the
  expected-failures row was removed.

Residue (ledgered, 2026-12-10 M0149-0006b):

- PG keeps these counts in `pg_class` (`vac_update_relstats`, in-place). goopg's `pg_class` heap rows still carry
  relpages = reltuples = 0, so a PG node reading goopg's `pg_class` sees no sizes.
- A PG standby replaying goopg's WAL still creates `base/<db>/9410`, because PG maps the relation by its ids.

Test: `storage` `TestGoopgRelStatsSidecarLivesOutsideBase` covers the path mapping, migration, copy and remove. A
manual check confirmed reltuples 1234 across a restart, and across a migration from the old layout.

Operational note: `scripts/tpcds-sf025-regression.sh sweep` runs goopg directly on
`bench/tpcds/runtime_goopg/data-sf025`. The 2026-12-10 gate run of this change migrated that corpus's sidecar into
`pg_goopg_relstats/`; the contents are unchanged and the candidate's plans match PG 99/99. A binary older than this
change cannot read the new location: it plans that corpus without relation sizes. The fire-set gate's HEAD-baseline
arm showed this as 40 shape differences on SF0.25. Other corpora migrate the first time a binary containing this
change starts on them.

Follow-up (2026-12-10, found by re-running recovery/t/033): ALTER DATABASE SET TABLESPACE (movedb) copies a database
onto itself in another tablespace, then logs an `XLOG_DBASE_DROP` naming only the old tablespace. The sidecar is not
part of either step:

- `CopyGoopgRelStatsSidecar` with the same source and destination is a no-op. It had removed its own source.
- Drop redo calls `RemoveGoopgRelStatsSidecarIfDatabaseGone`, which keeps the sidecar while any directory of the
  database remains (`base/<db>` or `pg_tblspc/*/*/<db>`).

033 passes 9/9 again.
