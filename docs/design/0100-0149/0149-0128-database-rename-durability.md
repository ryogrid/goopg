# M0149-0128 — a renamed database keeps its new name

Status: done (2026-12-15). Lost catalog change (S2), not plan-parity work. No planner change.

## The defect

`ALTER DATABASE app RENAME TO app2` renamed only the in-memory database registry. The shared `pg_database` heap row kept `app`, and startup reads
the databases from that row (`reloadDatabasesFromHeap`), so after a restart the database was `app` again and connections to `app2` failed. A PG 18.3
standby never saw the new name.

## What goopg does now

`renameDatabase` (postmaster) first writes the row in a catalog transaction of its own (`runPgDatabaseHeapTxn`), as `movedb` does:
`executor.RenamePgDatabaseCatalogRow` marks the old row version deleted and writes a new one with the new `datname`, with entries in
`pg_database_oid_index` and `pg_database_datname_index` (RenameDatabase's `CatalogTupleUpdate`). Only then is the registry renamed.

## Test

`TestPort_RenamedDatabaseSurvivesRestart`: rename, a PG 18.3 standby, two restarts, the old name unused and taken again by another rename.

## Not covered

The rename is committed by itself: inside `BEGIN ... ROLLBACK` it is not undone, as for goopg's other database DDL (ledger).
