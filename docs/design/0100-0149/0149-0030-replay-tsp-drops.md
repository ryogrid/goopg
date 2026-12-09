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
