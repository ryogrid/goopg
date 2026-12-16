# ALTER DATABASE / ROLE … SET reaches new sessions (M0122-0008a)

Status: done 2026-12-16.

## Problem

`pg_db_role_setting` rows were stored and survived restarts, but nothing
applied them when a session started. `ALTER DATABASE postgres SET work_mem =
'9MB'` still showed `512MB` in a new connection.

Testing against PG 18.3 found four storage defects behind the same feature:

- **Every database keyed as `postgres`.** ALTER DATABASE keyed its row as
  postgres (oid 5) whichever database it named, and ignored any database
  other than the connection's own.
- **`IN DATABASE` dropped.** `ALTER ROLE … IN DATABASE <other>` was silently
  dropped.
- **`ALTER ROLE ALL SET` lost on restart.** The reload filed the cluster-wide
  `(0, 0)` row as a database setting for oid 0, which nothing read.
- **One row, two stores.** `ALTER ROLE ALL IN DATABASE d SET` is the same PG
  row as `ALTER DATABASE d SET` (setdatabase = d, setrole = 0), but goopg kept
  it in the role store. Each store re-synced the one heap row from its own
  half, so a restart kept only the last writer's settings.

## What PG does

- `process_settings` (utils/init/postinit.c) calls `ApplySetting`
  (catalog/pg_db_role_setting.c) for four rows:
  - (db, role), source PGC\_S\_DATABASE\_USER;
  - (0, role), source PGC\_S\_USER;
  - (db, 0), source PGC\_S\_DATABASE;
  - (0, 0), source PGC\_S\_GLOBAL.
- Each of these sources ranks below the startup packet's PGC\_S\_CLIENT, and
  each value becomes the RESET value.
- `ApplySetting` runs `ProcessGUCArray` at PGC\_SUSET, because the value was
  validated by the ALTER.
- `AlterDatabaseSet` and `AlterRoleSet` key the row by the named database's
  oid (`get_database_oid`; a missing database is 3D000).
- `dropdb` removes the database's rows (`DropSetting`).

## Design

- **Session start** (internal/postmaster/db\_role\_settings.go
  `applyDbRoleSettings`, called from the startup path in server.go):
  - The four rows are applied with `SessionRegistry.SetStartup`, lowest
    priority first: (0, 0), (db, 0), (0, role), (db, role).
  - The startup packet's options are applied after them, so they win.
  - Because every value goes through `SetStartup`, it also becomes the RESET
    target.
  - This runs before the SET-privilege hook is installed, matching
    ApplySetting's PGC\_SUSET. An entry the session rejects is skipped, as
    PG's WARNING-and-continue does.
- **Storage:**
  - `settingDatabaseOid` resolves the named database to the oid
    pg\_database displays. ALTER DATABASE and ALTER ROLE … IN DATABASE now
    write any existing database and raise 3D000 for a missing one.
  - The pg\_db\_role\_setting view renders a row for every database's
    settings.
  - `dropDatabaseSettings` clears a dropped database's rows from the
    registry and the heap.
  - `isDatabaseSettingKey` (catalog) routes the role-config methods for
    key (role 0, db ≠ 0) to the database store, so one PG row has one store
    and one heap tuple.
  - The reload keeps (0, 0) as a role row.
  - The legacy 16384→postgres fold now applies only when no real database
    owns oid 16384.

## Verification

- `TestPort_DbRoleSettingsAppliedAtSessionStart` (PG 18.3 arm; fails on HEAD)
  covers:
  - seven sessions over three databases and two roles, one of them with
    PGOPTIONS;
  - SHOW and RESET for each session;
  - the pg\_db\_role\_setting listing, before and after a restart;
  - DROP DATABASE followed by a restart;
  - the 3D000 errors.
- Postmaster unit tests: the two that pinned the retired "other database is a
  no-op" behaviour now pin PG's.

## Not done

- `pg_settings.source` can't show `database` / `user` / `database user`.
  goopg's pg\_settings is a static view without these parameters
  (M0149-0085), and its session layer records no per-value source.
- An invalid stored entry is skipped silently; PG reports a WARNING.
