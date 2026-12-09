# M0149\-0030 — Port recovery/t/033\_replay\_tsp\_drops.pl

Status: skipped as a detour. TestPort\_Recovery033ReplayTspDrops is written and gated \(`GOOPG_TAP_033`\).

## Result of the first run

- The FILE\_COPY and WAL\_LOG sub\-tests pass on all three pairings. The standby replays creating and dropping
  databases and tablespaces, then restarts from an immediate stop.
- missing\-directory fails on all three pairings. The standby whose `pg_tblspc/<ts1>` was removed must log
  `WARNING: creating missing directory: pg_tblspc/…` when it replays `CREATE DATABASE db2 WITH TABLESPACE ts1
  STRATEGY=FILE_COPY`.
- Even with a PG 18.3 standby a goopg primary fails. pg\_waldump: goopg writes `CREATE_WAL_LOG create dir
  1663/16386` plus FPIs, where PG writes `CREATE_FILE_COPY copy dir 1663/1 to 16384/16385`.

## Path\-to\-TAP

missing\-directory ← M0149\-0030a database default tablespaces \(architecture\-sized: catalog dattablespace, routing
relations with reltablespace 0, template copy into the tablespace, movedb\) ← M0149\-0030b STRATEGY=FILE\_COPY and
XLOG\_DBASE\_CREATE\_FILE\_COPY ← M0149\-0030c dbase\_redo's recovery\_create\_dbdir. 0030c alone would fix the
PG\-primary pairing.

## M0149\-0030c — dbase\_redo's FILE\_COPY arm \(landed\)

goopg read XLOG\_DBASE\_CREATE\_FILE\_COPY as a WAL\_LOG body and only created `base/<db>`. A PG primary's FILE\_COPY
CREATE DATABASE therefore left the goopg standby with an empty database in the wrong place.
`applyDbaseCreateFileCopy` \(`internal/access/transam/xlog/dbase_redo_file_copy.go`\) follows dbcommands.c:

- It decodes xl\_dbase\_create\_file\_copy\_rec \{db\_id, tablespace\_id, src\_db\_id, src\_tablespace\_id\}.
- Paths come from `databasePath` \(GetDatabasePath: global, base/<db>, or pg\_tblspc/<spc>/<version dir>/<db>\).
- An existing target directory is removed first \(WARNING "some useless files may be left behind…" on failure\).
- `recoveryCreateDBDir` is recovery\_create\_dbdir. A missing parent of the target is accepted only under pg\_tblspc/.
  Once recovery is consistent it is created with WARNING "creating missing directory: <path>" when
  allow\_in\_place\_tablespaces is on, and is a fatal "missing directory" when it is off; before consistency it is
  created with DEBUG1. A missing source is created empty.
- The source directory's regular files are copied \(copydir without recursion\). Replay writes through the storage
  manager, so the files are current without a FlushDatabaseBuffers step.

The standby supplies reachedConsistency and the GUC through `xlog.SetDbaseRedoState`. 033's PG\-primary pairing now
passes all three sub\-tests.

## M0149-0030b slice 1: STRATEGY and TABLESPACE are parsed (2026-12-09)

CREATE DATABASE ignored both options silently.
`postmaster/database_ddl.go` now reads them the way createdb does:

- `createDatabaseOptionValue` reads an option's value after the new
  database's name, like the TEMPLATE / ENCODING helpers;
- `createDatabaseFileCopy` validates STRATEGY. It accepts `wal_log` or
  `file_copy` in any case; anything else raises 22023 `invalid create
  database strategy "x"` with PG's HINT;
- a TABLESPACE other than pg\_default must exist: 42704
  `tablespace "x" does not exist`.

Both strategies still build the database the WAL\_LOG way under pg\_default.
Next:

- slice 2, the FILE\_COPY copy itself (copydir, then
  `xl_dbase_create_file_copy_rec`, then a catalog reload from the copied
  heap);
- M0149-0030a, the database's own tablespace.

Test: `TestCreateDatabaseStrategyAndTablespaceOptions`.

## M0149-0030b slice 2: STRATEGY=FILE\_COPY copies the template (2026-12-10)

When the template holds no user relations or schemas, as in 033's case of a
pristine template1, createdb now follows CreateDatabaseUsingFileCopy:

1. a checkpoint (`createDatabaseByFileCopy`);
2. copydir `base/<template>` → `base/<new>` (`initdb.CopyDatabaseDirectory`,
   regular files, fsynced);
3. one `XLOG_DBASE_CREATE_FILE_COPY` record
   (`xlog.EncodeDbaseCreateFileCopyPG`) in place of CREATE\_WAL\_LOG, the
   catalog FPIs and the relmap record;
4. a second checkpoint.

pg\_waldump prints PG's own `CREATE_FILE_COPY copy dir 1663/1 to
1663/16385`. 033's FILE\_COPY sub-test passes on every pairing, so a goopg
standby and a PG 18.3 standby both replay the record (applyDbaseCreateFileCopy
on goopg).

A template with user objects keeps the WAL\_LOG-style build. Registering the
new database's user catalog from its copied heap needs a per-database
version of the startup reload passes (ledgered). The tablespace destination
is M0149-0030a.

Test: `TestCreateDatabaseFileCopy` (create, use, restart).

## M0149-0030a: the database lives in its tablespace (2026-12-10)

PG keeps a database's files in `GetDatabasePath(db, dattablespace)`. A
relation with reltablespace 0 lives in the database's tablespace
(MyDatabaseTableSpace in relpath). goopg now does the same for databases
created with STRATEGY=FILE\_COPY.

**Registry.** `storage.SetDatabaseTablespace` / `DatabaseTablespace` hold
the database → tablespace map for databases outside pg\_default.
`RelFileNode.Canonical()` resolves TblOid 0 through it. Buffer tags, smgr
paths and `RelMainPath` all canonicalise, so a relation in such a database
opens `pg_tblspc/<spc>/PG_18_<catver>/<db>/<relfilenode>`. The WAL
RelFileLocator encoders write that tablespace for TblOid 0 instead of 1663:
- block references (xlog\_assemble);
- xact and two-phase rel lists;
- smgr create and truncate.

PG emits the same, and goopg's redo decode keeps any non-1663 spcOid. The
map is copy-on-write behind an atomic pointer; it is nil while every
database is in pg\_default, so the hot path costs one load. It is
process-wide (the WAL encoders are free functions). A server rebuilds it at
startup: `reloadDatabasesFromHeap` resets it and loads `dattablespace` from
each pg\_database row. A standby's replay refresh adds and removes entries
as databases come and go.

**createdb.** `TABLESPACE ts` resolves to `dst_deftablespace`. pg\_global is
refused with PG's 22023. On the FILE\_COPY path:
- the copy goes to `pg_tblspc/<ts>/<version>/<oid>`;
- the record names `{oid, ts, template, template's tablespace}`;
- the pg\_database row is inserted with `dattablespace = ts`, and the
  virtual pg\_database view reads the registry.

This is 033's `copy dir 1663/1 to 16384/16385`. The WAL\_LOG-style build
still lays the database out under pg\_default (ledgered).

**dropdb.** The database directory is removed from its tablespace, and
XLOG\_DBASE\_DROP lists that tablespace.

**DROP TABLESPACE.** destroy\_tablespace\_directories finds a database
directory and fails, so goopg raises 55000 `tablespace "ts" is not empty`
while a database lives there.

**movedb** (`ALTER DATABASE d SET TABLESPACE ts` and the
`[WITH] TABLESPACE [=] ts` form, `database_movedb.go`). The checks run in
PG's order:
- 3D000 if the database does not exist;
- the owner check;
- 55006 `cannot change the tablespace of the currently open database`;
- 42704 if the tablespace does not exist, 22023 for pg\_global;
- a no-op when the tablespace is unchanged;
- 55006 if other sessions are connected.

The move itself:
1. a checkpoint;
2. `Pool.DropDatabaseBuffers` and `Manager.CloseDatabaseRelations`;
3. 55000 `some relations of database … are already in tablespace …` when
   the destination directory is non-empty;
4. copydir and XLOG\_DBASE\_CREATE\_FILE\_COPY `{db, dst, db, src}`;
5. the registry and `dattablespace` are updated;
6. a second checkpoint;
7. the old directory is removed and XLOG\_DBASE\_DROP `{db, [src]}` is
   logged.

Before this, goopg accepted the statement as a silent no-op. Regress
`database.sql` now really moves `regression_utf8`: still 0 mismatch lines,
and tablespace stays at 164.

**Result.** TestPort\_Recovery033ReplayTspDrops passes all nine sub-tests
(FILE\_COPY, WAL\_LOG and missing-directory on all three pairings) and is
no longer gated by `GOOPG_TAP_033`.

Ledgered gaps:
- WAL\_LOG createdb with a TABLESPACE still builds under pg\_default.
- In a database outside pg\_default, an explicit `TABLESPACE pg_default` is
  stored as reltablespace 0 (resolveTablespaceClause compares against
  pg\_default, not the database's tablespace), so that relation lands in
  the database's tablespace.
- movedb writes `dattablespace` in place without WAL (as datconnlimit
  does); PG heap\_updates the row, so a standby keeps the old value until
  restart.
- `pg_relation_filepath` is NULL for user tables outside the default
  database (pre-existing; recorded under M0149-0030a, to be filed once the
  lineage guard accepts new M0149 tasks).

Test: `TestCreateDatabaseInTablespace` covers create, the file placement,
the DROP TABLESPACE refusal, movedb out and back, the current-database
refusal, restart, and drop.
