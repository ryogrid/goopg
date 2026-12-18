# M0149\-0029 — Port recovery/t/032\_relfilenode\_reuse.pl

Status: in progress \(selectable again under the owner's 2026\-12\-10 TAP\-unblocking rule\). 0029a, 0029b and
0029c are done \(0029c slice 1, 2026\-12\-16\), and 0029d and 0029e are done \(2026\-12\-19; the all\-goopg and
goopg\-primary/PG\-standby pairings pass\); 0029f, 0029g and 0029h are done \(2026\-12\-19\): all three pairings pass,
and only the close\-out \(ungate, inventory promotion\) remains. TestPort\_Recovery032RelfilenodeReuse is
written and gated \(`GOOPG_TAP_032`\).

## Path\-to\-TAP

032 ← \(A\) PG nodes need `pg_prewarm` ← \(B\) goopg `pg_prewarm` ← \(C\) faithful `pg_relation_filenode` for every
`pg_class` row ← \(D\) M0149\-0029a ← \(E\) M0149\-0029b.

## Landed

- \(A\) The PG 18.3 test\-module toolchain. `scripts/build-pg183-toolchain.sh` extracts `postgres/` \(git archive of the
  submodule HEAD\) into `tmp/pg183-src` and configures it as `local_install` is \(`--enable-cassert
  --enable-tap-tests`\), plus `--enable-injection-points`. It installs into `tmp/pg183-inj` with `contrib/pg_prewarm`,
  `contrib/test_decoding` and `src/test/modules/injection_points`. `postgres/` and `postgres/local_install` stay
  untouched. In tapnode, `NewPGModules`, `InitFromBackupPGModules` and `ModulesBinDir` run PG nodes from it, and a
  missing toolchain fails the test with the build command.
- \(B\) `pg_prewarm(regclass, mode text, fork text, first_block int8, last_block int8) → int8`
  \(`internal/executor/operators_pg_prewarm.go`\). It follows contrib/pg\_prewarm.c's argument checks and messages:
  null relation, type and fork; invalid prewarm type; fork name; missing fork; block range. It pins and releases every
  block in range \('buffer'\) and returns the count. `CREATE EXTENSION pg_prewarm` installs version 1.2.
- \(C\) `relationStorageForOID` asks the seeded `pg_class` row first for system OIDs. goopg's catalog models system
  views and shared catalogs as ordinary tables of the current database, so `pg_relation_filenode` / `filepath` named
  `base/<db>/<oid>` files that do not exist. A view now has no storage \(NULL\), and a shared catalog maps to
  `global/<filenode>`. regress alter\_table 672 → 652 mismatched lines.

## Not done

- M0149\-0029a: `CREATE DATABASE … TEMPLATE` of a template with indexes \(goopg primaries\).
- M0149\-0029b: nonzero XLogRecord padding from a PG primary stops goopg standby replay.
- `pg_prewarm` 'read' reads through shared buffers, and 'prefetch' only counts blocks. There is no SELECT privilege
  check and no autoprewarm.

## M0149\-0029b — a standby must not write WAL at startup

The filed symptom ("padding bytes nonzero" on a PG primary's WAL) was not a decoding bug: PG zeroes the padding
\(InitXLogInsert: hdr\_scratch from MemoryContextAllocZero\). A byte comparison of segment 3 showed a 25\-byte
XLOG\_FPW\_CHANGE record of the standby's own at 0/3000028. goopg's startup logged XLOG\_FPW\_CHANGE whenever
full\_page\_writes differed from the buffer pool's flag, including on a standby. The walreceiver then trimmed the
primary's first 0x48 bytes of the segment as already present, splicing the primary's record after the standby's.
`logFPWChange` now applies UpdateFullPageWrites' condition: log only with wal\_level replica or logical, and only
outside recovery \(neither standby.signal nor recovery.signal\). 032's PG\-primary pairing now replays; it next fails on
M0149\-0029c \(pg\_prewarm finds a pg\_class row with no main\-fork file on the standby\).

## M0149\-0029d — XLOG\_FPW\_CHANGE carries its bool as main data

A standby restored from a base backup of a goopg primary with full\_page\_writes = off stopped at startup:
"incorrect resource manager data checksum in record at 0/10000A0". The record at 0/10000A0 was the primary's own
XLOG\_FPW\_CHANGE, written at startup because the GUC differed from the initdb checkpoint's `fpw true`. It was 25
bytes: `EncodeXLogFPWChangePG` handed the bare bool to `framePGAssembled`, which expects an already\-assembled body.
PG's UpdateFullPageWrites \(xlog.c\) registers the bool with `XLogRegisterData`, so the record is the 24\-byte header \+
XLR\_BLOCK\_ID\_DATA\_SHORT \+ length 1 \+ the byte = 27 bytes. pg\_waldump rejected the primary's own segment at that
record, and goopg's standby treated it as the end of local WAL, then failed the same bytes again when streamed.
The 25 bytes noted under 0029b were this same defect.

- Fix: the encoder assembles the bool as main data through `framedAssemble`. The other `framePGAssembled` callers
  already pass assembled bodies \(XLOG\_SWITCH has none, as in PG\).
- Verification: `TestEncodeXLogFPWChangePGLayout` pins the 27\-byte layout; `TestPGWaldumpParsesEmittedWAL` now has
  pg\_waldump decode both FPW\_CHANGE states. Both fail on the old encoder. 032 all\-goopg passes \(2 of 2 runs\); the
  other two pairings fail at 0029e and 0029f as before.

## M0149\-0029e — CREATE EXTENSION writes the script's C functions to pg\_proc

A PG 18.3 standby of a goopg primary failed 032's cause\_eviction with "function pg\_prewarm\(oid\) does not exist".
Two defects stood between them.

- **No pg\_proc row.** goopg implements pg\_prewarm natively and only journaled the pg\_extension row. PG's
  CREATE EXTENSION runs the script, whose `CREATE FUNCTION ... LANGUAGE C` makes a pg\_proc row and a pg\_depend
  `e` row \(recordDependencyOnCurrentExtension\). `writeExtensionMemberProcs`
  \(internal/executor/sys\_pg\_extension\_members.go\) now writes that row in PG's layout: prolang c,
  probin `$libdir/pg_prewarm`, prosrc the C symbol, proparallel `s` \(the 1.0→1.1 script\), argument names, and
  `proargdefaults` as a real pg\_node\_tree List \(`nodes.OutList` of the coerced Consts: `'buffer'::text`,
  `'main'::text`, two NULL int8\). Both pg\_proc index entries and the pg\_depend row are written too.
  `deleteExtensionMemberProcs` stamps the rows on DROP EXTENSION \(matched by probin and the `e` rows'
  refobjid\). goopg's own routine reload expects its JSON in `proargdefaults`, so it now skips C\-language rows
  that have a probin.
- **The index entries never reached the WAL.** With full\_page\_writes = off \(032's setting\) the standby still
  failed. goopg logs catalog btree edits only as forced page images \(`Pool.MarkDirtyForceFPI`\), and that method
  skipped the image when full\_page\_writes was off, so the pg\_proc index inserts were in no WAL record at all.
  PG's REGBUF\_FORCE\_IMAGE / log\_newpage take the image whatever `doPageWrites` is \(XLogRecordAssemble\), and
  so does `MarkDirtyForceFPI` now.
- Verification: `TestPort_ExtensionCFunctionPGProcRow` \(CREATE / DROP / CREATE across goopg restarts, then a
  cold\-started PG 18.3 on the data directory resolves `pg_prewarm(1259::oid)`, shows the defaults and one pg\_depend
  row\); `TestMarkDirtyForceFPIIgnoresFullPageWrites`. 032 goopg\-primary\-pg18\-standby passes.
- Not done \(ledger\): the autoprewarm functions of the 1.1→1.2 script, member rows from a table instead of the
  script, pg\_depend index entries, and btree insert records instead of page images.

## M0149\-0029h — posting\-list updates are overwritten in place, PageIndexTupleOverwrite

After 032's UPDATE following VACUUM FULL, the PG primary deduplicated the unique index's leaf \(five XLOG\_BTREE\_DEDUP
records\) and then ran a bottom\-up deletion that shrank 179 posting lists \(XLOG\_BTREE\_DELETE, ndeleted 0, nupdated
179\). The goopg standby then failed the next INSERT\_LEAF: "not enough free space in page". Its page held ~4968 bytes
of items with pd\_upper at 864: `ReplayPostingUpdates` wrote each shrunken posting list through `PageReplaceItemRaw`,
whose in\-place branch shortens the line pointer and leaves the freed bytes as a hole.

PG's `btree_xlog_updates` uses `PageIndexTupleOverwrite` \(bufpage.c\): when the MAXALIGNed size changes, the tuple data
stored below the item moves by the difference, pd\_upper follows, and the affected line pointers are adjusted, so the
data area stays compact. `storage.PageIndexTupleOverwrite` ports it, including its corruption checks and the
LP\_NORMAL reset, and `ReplayPostingUpdates` calls it.

- Tests: `TestPageIndexTupleOverwriteCompacts`; the nupdated\-only redo test now asserts a compact page.
- TestPort\_Recovery032RelfilenodeReuse passes in all three pairings.

## M0149\-0029g — a standby follows VACUUM FULL: new relfilenode, frozen tuples visible

After `VACUUM FULL large` on the PG primary, the goopg standby read the table as empty. Two defects:

- **Relfilenode not refreshed.** The live catalog refresh \(`RefreshCatalogAfterReplay` →
  `loadUserTablesFromHeapForDBMode` in replay mode\) registered new tables but left a known table's entry untouched
  \(`TryRegisterUserTable` is idempotent\), so the relfilenode that `swap_relation_files` wrote never reached it and
  the standby kept reading the removed file. In replay mode a known table now takes the row's relfilenode and TOAST
  identity through `catalog.SetRelFileNodeDuringRecovery` \(the relcache invalidation of the swap\); a relfilenode
  equal to the OID clears the override.
- **Frozen tuples read as aborted.** PG's rewrite \(and VACUUM FREEZE\) freezes in place: xmin is kept and both xmin
  hint bits are set, `HEAP_XMIN_FROZEN`. goopg tested the INVALID bit alone and hid the tuple. `TupleVisible` and
  `TupleVisibleSubxact` now follow `HeapTupleHeaderXminFrozen` \(visible to every snapshot\) and
  `HeapTupleHeaderXminInvalid` \(INVALID without COMMITTED\); the prune conflict horizon and `xminVisibleToAll` use
  the same `storage.HeapXminIsFrozen` / `HeapXminIsInvalid` helpers.
- Tests: `TestTupleVisibleXminFrozenHint`, `TestSetRelFileNodeDuringRecovery`. 032's PG\-primary pairing passes
  `verify(3)` and next stops replay on a btree insert after the tablespace moves \(M0149\-0029h\).
- Filed nearby: the standby does not register the primary's indexes \(M0150\-0089\); its pg\_class.relfilenode cell
  ignores the override \(M0150\-0090\).

## M0149\-0029f — XLOG\_DBASE\_DROP replay releases the database's buffers and files

On a goopg standby of a PG 18.3 primary, 032's first verify counted 7926 rows where PG had 4000. The UPDATE replay
was correct; the wrong count appeared only after `DROP DATABASE conflict_db` and its re\-creation from the template
under the same OID, which reuses every relfilenode. goopg's drop replay removed the directory and did nothing else. An
open relation file handle kept the removed file alive and cached its length, so the new database's relation was read
through the dropped one's file \(the 4000 updated rows in the tail blocks, plus the fresh copy's\). A standby restart
gave 4000.

`dbase_redo`'s drop arm, in order: conflict resolution, slot drop, `DropDatabaseBuffers`, `ForgetDatabaseSyncRequests`,
`PROCSIGNAL_BARRIER_SMGRRELEASE` \(close every smgr fd\), then rmtree. goopg's `applyDbaseDrop` now does the buffer drop
\(`DbaseRedoState.DropDatabaseBuffers` → `Pool.DropDatabaseBuffers`\) and the fd release
\(`storage.Manager.CloseDatabaseRelations`, shared by every goopg backend\) before removing the directories. The
FILE\_COPY create arm flushes the source database's dirty buffers first, as `dbase_redo` does with
`FlushDatabaseBuffers` \(new `Pool.FlushDatabaseBuffers`\); 032 moves the database between tablespaces later.

- Test: `TestApplyDbaseDropReleasesDatabaseFilesAndBuffers` \(drop, re\-create a shorter file under the same OID, read
  it back\); it fails without the fd release.
- 032's PG\-primary pairing passes its first two verifies and fails next after `VACUUM FULL` \(M0149\-0029g: the standby
  keeps the old relfilenode\).
- Not ported: `ForgetDatabaseSyncRequests` \(goopg has no deferred fsync request queue to clean\).

## M0149\-0029a — CREATE DATABASE … TEMPLATE copies indexes

032 copies `conflict_db_template`, whose `large` table has a serial primary key. goopg refused any template
holding an index \(0A000\), and its table copy carried only the name and the columns. PG copies every relation
file and catalog row of the template \(CreateDatabaseUsingWalLog / CreateDatabaseUsingFileCopy, dbcommands.c\),
keeping relation OIDs.

- `copyTemplateTables` \(internal/postmaster/database\_ddl.go\):
  - `cloneTemplateTable` copies the whole catalog.Table: owner, NOT NULL and CHECK constraints, relfilenode,
    reloptions, triggers, policies and rules. Slices are copied, and the statistics are dropped.
  - The relation file is copied by relfilenode.
  - Each index of the table is then cloned with `cloneTemplateIndex`, keeping its OID.
  - The clone is registered in the new database with `InMemory.RegisterClonedIndex`.
  - Its main\-fork file is copied and WAL\-logged as FPIs, like the table's.
  - Its pg\_class / pg\_index rows go to the new database's catalog heap through
    `executor.SyncIndexToCatalogHeap`, in the same short internal transaction the table rows use
    \(`runCopiedCatalogHeapTxn`\). So the index survives a restart.
- `resolveCreateDatabaseTemplate` refuses only an index on something other than a plain user table: a
  materialized view or a typed table.
- Test: `TestPort_CreateDatabaseTemplateWithIndexes` \(PG 18.3 arm; fails on HEAD\). It covers index scans,
  primary\-key / unique / NOT NULL / CHECK enforcement, and pg\_index / pg\_constraint, before and after a restart.
- 032 after this: all three pairings pass the template copy and fail later. Each later failure is filed as its
  own task:
  - all\-goopg: the standby fails to start, with "incorrect resource manager data checksum in record at
    0/10000A0" right after the base backup \(M0149\-0029d\).
  - goopg primary / PG standby: `pg_prewarm(oid)` does not exist on the PG standby \(M0149\-0029e\).
  - PG primary / goopg standby: M0149\-0029c.
- Not done:
  - TOAST relations, the visibility and free\-space maps, and the template's pg\_statistic rows are not copied.
  - The copy is not one WAL\_LOG / FILE\_COPY strategy record stream.

## M0149\-0029c — a table's TOAST relation comes from its pg\_class row

On a goopg standby of a PG 18.3 primary, a table the primary created has a real TOAST relation, with PG's own
OID and relfilenode. Its `pg_class` row names it in `reltoastrelid`, and PG's TOAST tuples replay into that file.
goopg exposed and used a synthetic TOAST relation \(parent OID \+ 100M\) instead. That synthetic relation's file
never exists, so 032's `pg_prewarm` over every relation with a filenode failed with "fork main does not exist",
and detoasting a PG\-origin value read the wrong file.

Slice 1 \(the owner approved replacing the synthetic relation on 2026\-12\-12\):

- **Catalog fields.** `catalog.Table` gains `PGToastRelOID` / `PGToastRelFileNode`.
  - The heap reload \(`loadUserTablesFromHeapForDBMode`\) sets them from the row's `reltoastrelid` \(now
    decoded into `PGClassRow.RelToastRelid`\) and the relfilenode of that `relkind 't'` row.
  - It does so only when the named relation is not the synthetic one.
  - The same loader runs at startup and after replay \(`RefreshCatalogAfterReplay`\), so a standby picks the
    identity up as the primary's DDL arrives.
- **Accessors.** `Table.ToastOID` / `Table.ToastFileOID` return the recorded identity, or the synthetic one when
  none is recorded. Their consumers:
  - the pg\_class builder \(`reltoastrelid`, the TOAST row's OID and relfilenode\);
  - the pg\_index builder;
  - `ToastRelName`, `ToastParentTable`, `ToastRelFileNode` and `ToastRelFileNodeByOID`, which find the parent
    through the recorded OID first.
  - pg\_relation\_filepath / pg\_prewarm reach the right file through these.
- **Executor.** `ToastRelFor` consults a registry \(`RegisterToastRelOverride`, keyed by database and main
  relfilenode\) that the loader fills. TOAST chunks of such a table are read from PG's file.
- **Verification.**
  - `TestToastRelationUsesPGClassIdentity` covers the catalog rows, the lookups and `ToastRelFor`, plus a table
    that keeps the synthetic identity.
  - 032's PG\-primary/goopg\-standby pairing now passes cause\_eviction and reaches `verify()`.
  - Its next failure is filed as M0149\-0029f: after replaying the primary's UPDATE, the standby counts 7926 rows
    where PG has 4000, and replay later stalls.
- **Remaining** \(ledger, M0150\-0088\):
  - goopg's own tables still use the synthetic identity;
  - the TOAST index keeps a synthetic OID;
  - logical decoding still recognises TOAST changes by the synthetic OID range;
  - the override registry is not cleared on DROP.
